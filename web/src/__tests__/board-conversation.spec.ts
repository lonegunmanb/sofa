import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { mount, flushPromises } from '@vue/test-utils'
import RunDetailView from '../views/RunDetailView.vue'
import { setApiToken } from '../api/client'
import type { ConversationEntry, DecisionCard, NodeDetailResponse } from '../api/types'

class MockWebSocket {
  static instances: MockWebSocket[] = []
  url: string
  protocols: string | string[] | undefined
  onopen: ((ev: Event) => void) | null = null
  onmessage: ((ev: MessageEvent) => void) | null = null
  onerror: ((ev: Event) => void) | null = null
  onclose: ((ev: CloseEvent) => void) | null = null
  close = vi.fn()

  constructor(url: string, protocols?: string | string[]) {
    this.url = url
    this.protocols = protocols
    MockWebSocket.instances.push(this)
  }

  emitOpen() {
    this.onopen?.(new Event('open'))
  }

  emitMessage(data: unknown) {
    this.onmessage?.(new MessageEvent('message', { data: JSON.stringify(data) }))
  }
}

function entry(partial: Partial<ConversationEntry> & { id: string; timeline_seq: number }): ConversationEntry {
  return {
    epoch: 1,
    kind: 'human_message',
    created_at: '2026-12-01T10:00:00Z',
    ...partial
  }
}

function pendingCard(partial: Partial<DecisionCard> = {}): DecisionCard {
  return {
    card_id: 'dec-pending',
    run_id: 'run-board',
    node_addr: 'worker.a',
    epoch: 2,
    kind: 'request_decision',
    status: 'PENDING',
    question: 'Ship this revision?',
    options: ['approve', 'rework'],
    created_at: '2026-12-01T10:00:00Z',
    updated_at: '2026-12-01T10:00:00Z',
    ...partial
  }
}

function runDetail() {
  return {
    run_id: 'run-board',
    namespace: 'default',
    status: 'WAITING_HUMAN',
    manual_paused: false,
    created_at: '2026-12-01T09:59:00Z',
    updated_at: '2026-12-01T10:00:00Z',
    nodes: [
      {
        address: 'worker.a',
        canonical_address: 'worker.a',
        kind: 'worker',
        status: 'WAITING_HUMAN',
        current_epoch: 2
      }
    ]
  }
}

function jsonResponse(payload: unknown): Response {
  return {
    ok: true,
    status: 200,
    json: async () => payload,
    text: async () => JSON.stringify(payload)
  } as Response
}

function ndjsonResponse(body: string): Response {
  return { ok: true, status: 200, text: async () => body } as Response
}

async function waitForBoardRefresh() {
  // The drawer refresh is debounced by 150ms after a board/human WS frame.
  await new Promise((resolve) => setTimeout(resolve, 220))
  await flushPromises()
}

describe('NodeInspectorDrawer Board Conversation', () => {
  const originalFetch = globalThis.fetch
  const originalWS = globalThis.WebSocket

  beforeEach(() => {
    MockWebSocket.instances = []
    window.sessionStorage.clear()
    window.localStorage.clear()
    globalThis.WebSocket = MockWebSocket as unknown as typeof WebSocket
    setApiToken('board-token')
  })

  afterEach(() => {
    globalThis.fetch = originalFetch
    globalThis.WebSocket = originalWS
    vi.restoreAllMocks()
  })

  it('renders human/agent bubbles, inline decision cards, and the rerun divider in timeline_seq order', async () => {
    const conversation: ConversationEntry[] = [
      entry({ id: 'c4', timeline_seq: 4, epoch: 2, kind: 'rerun_divider', text: 'rerun after QC' }),
      entry({ id: 'c1', timeline_seq: 1, kind: 'human_message', text: 'please implement' }),
      entry({
        id: 'c3',
        timeline_seq: 3,
        kind: 'decision_response',
        card_id: 'dec-answered',
        selected_option: 'approve',
        text: 'approve'
      }),
      entry({ id: 'c2', timeline_seq: 2, kind: 'agent_reply', text: 'implemented' }),
      entry({
        id: 'c5',
        timeline_seq: 5,
        epoch: 2,
        kind: 'decision_request',
        card_id: 'dec-pending',
        question: 'Ship this revision?',
        options: ['approve', 'rework']
      })
    ]

    const detail: NodeDetailResponse = {
      run_id: 'run-board',
      node_addr: 'worker.a',
      current_epoch: 2,
      status: 'WAITING_HUMAN',
      manual_paused: false,
      summary: {
        address: 'worker.a',
        canonical_address: 'worker.a',
        kind: 'worker',
        status: 'WAITING_HUMAN',
        current_epoch: 2
      },
      conversation,
      decision_cards: [pendingCard()],
      pending_unreplied_human_count: 1,
      artifacts: []
    }

    globalThis.fetch = vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input)
      if (url.startsWith('/api/v1/runs/run-board/nodes/worker.a/logs')) {
        return ndjsonResponse(
          JSON.stringify({
            timestamp: '2026-12-01T10:00:00Z',
            run_id: 'run-board',
            node_addr: 'worker.a',
            epoch: 1,
            process_id: 'proc-1',
            kind: 'assistant_message',
            text: 'epoch one history'
          }) + '\n'
        )
      }
      if (url === '/api/v1/runs/run-board/nodes/worker.a') {
        return jsonResponse(detail)
      }
      if (url.startsWith('/api/v1/runs/run-board')) {
        return jsonResponse(runDetail())
      }
      return jsonResponse({})
    }) as unknown as typeof fetch

    const wrapper = mount(RunDetailView, { props: { runId: 'run-board' } })
    await flushPromises()

    const nodeCard = wrapper.find('[data-node-addr="worker.a"]')
    expect(nodeCard.exists()).toBe(true)
    await nodeCard.trigger('click')
    await flushPromises()

    expect(wrapper.find('[data-testid="board-conversation"]').exists()).toBe(true)

    const human = wrapper.find('[data-testid="conversation-human"]')
    const agent = wrapper.find('[data-testid="conversation-agent"]')
    expect(human.text()).toContain('[Human]')
    expect(human.text()).toContain('please implement')
    expect(agent.text()).toContain('[Agent]')
    expect(agent.text()).toContain('implemented')

    // Answered decision requests render the selected answer inline.
    const answered = wrapper.find('[data-testid="conversation-decision-dec-answered"]')
    expect(answered.exists()).toBe(true)
    expect(answered.text()).toContain('approve')

    // The pending card is rendered inline as a live DecisionCardItem.
    expect(wrapper.find('[data-decision-id="dec-pending"]').exists()).toBe(true)

    const divider = wrapper.find('[data-testid="rerun-divider"]')
    expect(divider.exists()).toBe(true)
    expect(divider.text()).toContain('rerun after QC')

    const text = wrapper.text()
    expect(text.indexOf('please implement')).toBeLessThan(text.indexOf('implemented'))
    expect(text.indexOf('implemented')).toBeLessThan(text.indexOf('rerun after QC'))
  })

  it('keeps e1 history and streams the agent reply live after answering a decision into e2', async () => {
    let conversation: ConversationEntry[] = [
      entry({ id: 'c1', timeline_seq: 1, epoch: 1, kind: 'human_message', text: 'please implement' }),
      entry({
        id: 'c2',
        timeline_seq: 2,
        epoch: 1,
        kind: 'decision_request',
        card_id: 'dec-1',
        question: 'Ship this revision?',
        options: ['approve', 'rework']
      })
    ]

    const detail = (): NodeDetailResponse => ({
      run_id: 'run-board',
      node_addr: 'worker.a',
      current_epoch: conversation.some((e) => e.epoch === 3) ? 3 : 2,
      status: 'WAITING_HUMAN',
      manual_paused: false,
      summary: {
        address: 'worker.a',
        canonical_address: 'worker.a',
        kind: 'worker',
        status: 'WAITING_HUMAN',
        current_epoch: 2
      },
      conversation: [...conversation],
      decision_cards: [pendingCard({ card_id: 'dec-1' })],
      pending_unreplied_human_count: 0,
      artifacts: []
    })

    globalThis.fetch = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input)
      const method = init?.method ?? 'GET'
      if (url === '/api/v1/decisions/dec-1/respond' && method === 'POST') {
        conversation = [
          ...conversation,
          entry({
            id: 'c3',
            timeline_seq: 3,
            epoch: 1,
            kind: 'decision_response',
            card_id: 'dec-1',
            selected_option: 'approve',
            text: 'approve'
          })
        ]
        return jsonResponse({})
      }
      if (url.startsWith('/api/v1/runs/run-board/nodes/worker.a/logs')) {
        // e2 is not archived yet: the seamless endpoint answers 200 with the e1 shard only.
        return ndjsonResponse(
          JSON.stringify({
            timestamp: '2026-12-01T10:00:00Z',
            run_id: 'run-board',
            node_addr: 'worker.a',
            epoch: 1,
            process_id: 'proc-1',
            kind: 'assistant_message',
            text: 'epoch one history'
          }) + '\n'
        )
      }
      if (url === '/api/v1/runs/run-board/nodes/worker.a') {
        return jsonResponse(detail())
      }
      if (url.startsWith('/api/v1/runs/run-board')) {
        return jsonResponse(runDetail())
      }
      return jsonResponse({})
    }) as unknown as typeof fetch

    const wrapper = mount(RunDetailView, { props: { runId: 'run-board' } })
    await flushPromises()

    await wrapper.find('[data-node-addr="worker.a"]').trigger('click')
    await flushPromises()

    expect(wrapper.text()).toContain('epoch one history')

    // Answer the pending decision: the node moves to e2, whose log shard is still unarchived.
    await wrapper.find('[data-testid="submit-decision-dec-1"]').trigger('click')
    await flushPromises()

    expect(wrapper.find('.error-banner').exists()).toBe(false)
    expect(wrapper.find('.error-text').exists()).toBe(false)
    expect(wrapper.text()).toContain('epoch one history')

    // The agent posts back over the board; the drawer refreshes and shows the live reply.
    conversation = [
      ...conversation,
      entry({ id: 'c4', timeline_seq: 4, epoch: 2, kind: 'human_message', text: 'status?' }),
      entry({ id: 'c5', timeline_seq: 5, epoch: 2, kind: 'agent_reply', text: 'agent live reply' })
    ]
    const ws = MockWebSocket.instances[0]
    ws.emitOpen()
    ws.emitMessage({
      topic: 'sofa-events',
      type: 'board_message',
      run_id: 'run-board',
      node_addr: 'worker.a',
      epoch: 2,
      timestamp: '2026-12-01T10:00:05Z',
      payload: {
        timestamp: '2026-12-01T10:00:05Z',
        run_id: 'run-board',
        node_addr: 'worker.a',
        epoch: 2,
        process_id: 'proc-1',
        kind: 'board_message',
        text: 'status?'
      }
    })
    ws.emitMessage({
      topic: 'sofa-events',
      type: 'assistant_message_delta',
      run_id: 'run-board',
      node_addr: 'worker.a',
      epoch: 2,
      timestamp: '2026-12-01T10:00:06Z',
      payload: {
        timestamp: '2026-12-01T10:00:06Z',
        run_id: 'run-board',
        node_addr: 'worker.a',
        epoch: 2,
        process_id: 'proc-1',
        kind: 'assistant_message_delta',
        text: 'agent live reply'
      }
    })
    await waitForBoardRefresh()

    expect(wrapper.find('.error-banner').exists()).toBe(false)
    expect(wrapper.text()).toContain('epoch one history')
    expect(wrapper.text()).toContain('agent live reply')
    expect(wrapper.find('[data-testid="conversation-agent"]').text()).toContain('agent live reply')
  })
})
