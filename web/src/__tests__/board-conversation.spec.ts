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
      },
      {
        address: 'worker.b',
        canonical_address: 'worker.b',
        kind: 'worker',
        status: 'RUNNING',
        current_epoch: 1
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
      entry({ id: 'c6', timeline_seq: 6, epoch: 2, kind: 'rerun_divider', text: 'rerun after QC' }),
      entry({ id: 'c1', timeline_seq: 1, kind: 'human_message', text: 'please implement' }),
      entry({
        id: 'c2',
        timeline_seq: 2,
        kind: 'decision_request',
        card_id: 'dec-answered',
        question: 'Add the smoke test?',
        options: ['add', 'skip']
      }),
      entry({
        id: 'c3',
        timeline_seq: 3,
        kind: 'decision_response',
        card_id: 'dec-answered',
        selected_option: 'add',
        text: 'please also cover the retry path'
      }),
      entry({ id: 'c4', timeline_seq: 4, kind: 'agent_reply', text: 'implemented' }),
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

    const requestedURLs: string[] = []
    globalThis.fetch = vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input)
      requestedURLs.push(url)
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

    expect(wrapper.find('[data-testid="inline-panel-actions"]').exists()).toBe(true)

    const human = wrapper.find('[data-testid="inline-conversation-human"]')
    const agent = wrapper.find('[data-testid="inline-conversation-agent"]')
    expect(human.text()).toContain('you')
    expect(human.text()).toContain('please implement')
    expect(agent.text()).toContain('agent')
    expect(agent.text()).toContain('implemented')

    // The answered decision keeps the historical question, the chosen option and the operator's
    // supplemental explanation, all in timeline order.
    const answeredQuestion = wrapper.find('[data-testid="inline-decision-readonly"]')
    expect(answeredQuestion.exists()).toBe(true)
    expect(answeredQuestion.text()).toContain('Add the smoke test?')

    const answered = wrapper.find('[data-testid="inline-conversation-decision-response"]')
    expect(answered.exists()).toBe(true)
    expect(answered.text()).toContain('add')
    expect(answered.text()).toContain('please also cover the retry path')

    // The explanation must never be swallowed by the selected option.
    const answeredText = answered.text()
    expect(answeredText.indexOf('add')).toBeLessThan(answeredText.indexOf('please also cover the retry path'))

    // The pending card is rendered inline as a live DecisionCardItem.
    expect(wrapper.find('[data-decision-id="dec-pending"]').exists()).toBe(true)

    const divider = wrapper.find('[data-testid="inline-rerun-divider"]')
    expect(divider.exists()).toBe(true)
    expect(divider.text()).toContain('rerun after QC')

    const text = wrapper.text()
    expect(text.indexOf('please implement')).toBeLessThan(text.indexOf('Add the smoke test?'))
    expect(text.indexOf('Add the smoke test?')).toBeLessThan(text.indexOf('implemented'))
    expect(text.indexOf('implemented')).toBeLessThan(text.indexOf('rerun after QC'))

    // A worker node carries its own inline decision cards, so opening it must never enumerate the
    // run-wide pending decisions.
    expect(requestedURLs.filter((url) => url.startsWith('/api/v1/decisions?'))).toEqual([])
  })

  it('keeps e1 history, moves to e2 after answering, and refreshes lightly on board frames', async () => {
    let status = 'WAITING_HUMAN'
    let epoch = 1
    let cardsPending = true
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
      current_epoch: epoch,
      status: status as NodeDetailResponse['status'],
      manual_paused: false,
      summary: {
        address: 'worker.a',
        canonical_address: 'worker.a',
        kind: 'worker',
        status: status as NodeDetailResponse['status'],
        current_epoch: epoch
      },
      conversation: [...conversation],
      decision_cards: cardsPending ? [pendingCard({ card_id: 'dec-1', epoch: 1 })] : [],
      pending_unreplied_human_count: 0,
      artifacts: []
    })

    const logRequests: string[] = []
    const boardProjectionRequests: string[] = []
    let nodeRequests = 0
    const requestedURLs: string[] = []

    globalThis.fetch = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input)
      const method = init?.method ?? 'GET'
      requestedURLs.push(url)
      if (url === '/api/v1/decisions/dec-1/respond' && method === 'POST') {
        cardsPending = false
        status = 'QUEUED_SLOT'
        epoch = 2
        conversation = [
          ...conversation,
          entry({
            id: 'c3',
            timeline_seq: 3,
            epoch: 1,
            kind: 'decision_response',
            card_id: 'dec-1',
            selected_option: 'approve',
            text: 'ship it once the smoke test passes'
          })
        ]
        return jsonResponse({})
      }
      if (url.startsWith('/api/v1/runs/run-board/nodes/worker.a/logs')) {
        logRequests.push(url)
        // An explicit ?epoch= pin would re-introduce the e2-not-archived 404 the slice exists to
        // remove, so the seamless endpoint must always be called without one.
        if (url.includes('epoch=')) {
          throw new Error(`drawer must not pin an explicit epoch: ${url}`)
        }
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
      if (url.startsWith('/api/v1/runs/run-board/nodes/worker.a')) {
        nodeRequests += 1
        if (url.includes('projection=board')) boardProjectionRequests.push(url)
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
    const initialLogRequests = logRequests.length
    const initialNodeRequests = nodeRequests

    // Answer the pending decision: the node really transitions from e1 to e2.
    await wrapper.find('[data-testid="submit-decision-dec-1"]').trigger('click')
    await flushPromises()

    expect(wrapper.find('.error-banner').exists()).toBe(false)
    expect(wrapper.find('.error-text').exists()).toBe(false)
    expect(wrapper.text()).toContain('epoch one history')
    expect(wrapper.text()).toContain('ship it once the smoke test passes')
    expect(nodeRequests).toBeGreaterThan(initialNodeRequests)
    expect(logRequests.length).toBeGreaterThan(initialLogRequests)
    expect(logRequests.every((url) => !url.includes('epoch='))).toBe(true)

    // The run publishes the new node state over WS; the drawer refreshes lightly: one projection
    // read, no log re-download.
    const logsBeforeNodeEvent = logRequests.length
    const nodesBeforeNodeEvent = nodeRequests
    const ws = MockWebSocket.instances[0]
    ws.emitOpen()
    ws.emitMessage({
      topic: 'sofa.run.events',
      type: 'node_status',
      run_id: 'run-board',
      node_addr: 'worker.a',
      epoch: 2,
      timestamp: '2026-12-01T10:00:05Z',
      payload: {
        run_id: 'run-board',
        node_addr: 'worker.a',
        epoch: 2,
        status: 'RUNNING'
      }
    })
    await waitForBoardRefresh()

    expect(nodeRequests).toBeGreaterThan(nodesBeforeNodeEvent)
    expect(logRequests.length).toBe(logsBeforeNodeEvent)

    // Traffic for a node other than the one on screen must not invalidate the open drawer.
    const nodesBeforeUnrelated = nodeRequests
    ws.emitMessage({
      topic: 'sofa.run.events',
      type: 'node_status',
      run_id: 'run-board',
      node_addr: 'worker.b',
      epoch: 2,
      timestamp: '2026-12-01T10:00:05Z',
      payload: { run_id: 'run-board', node_addr: 'worker.b', epoch: 2, status: 'SUCCEEDED' }
    })
    ws.emitMessage({
      topic: 'sofa-events',
      type: 'board_message',
      run_id: 'run-board',
      node_addr: 'worker.b',
      epoch: 2,
      timestamp: '2026-12-01T10:00:05Z',
      payload: {
        timestamp: '2026-12-01T10:00:05Z',
        run_id: 'run-board',
        node_addr: 'worker.b',
        epoch: 2,
        process_id: 'proc-2',
        kind: 'board_message',
        text: 'unrelated chatter'
      }
    })
    await waitForBoardRefresh()
    expect(nodeRequests).toBe(nodesBeforeUnrelated)
    expect(wrapper.text()).not.toContain('unrelated chatter')

    // The agent posts back over the board; the drawer refreshes the conversation without a scan.
    conversation = [
      ...conversation,
      entry({ id: 'c4', timeline_seq: 4, epoch: 2, kind: 'human_message', text: 'status?' }),
      entry({ id: 'c5', timeline_seq: 5, epoch: 2, kind: 'agent_reply', text: 'agent live reply' })
    ]
    const logsBeforeBoard = logRequests.length
    ws.emitMessage({
      topic: 'sofa-events',
      type: 'board_message',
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
        kind: 'board_message',
        text: 'status?'
      }
    })
    // The board frame and the agent's streamed reply share the new epoch; the delta must reach the
    // log viewer through the live channel, never through a history re-download.
    ws.emitMessage({
      topic: 'sofa-events',
      type: 'assistant_message_delta',
      run_id: 'run-board',
      node_addr: 'worker.a',
      epoch: 2,
      timestamp: '2026-12-01T10:00:07Z',
      payload: {
        timestamp: '2026-12-01T10:00:07Z',
        run_id: 'run-board',
        node_addr: 'worker.a',
        epoch: 2,
        process_id: 'proc-1',
        kind: 'assistant_message_delta',
        text: 'epoch two live delta'
      }
    })
    await waitForBoardRefresh()

    expect(wrapper.find('.error-banner').exists()).toBe(false)
    expect(wrapper.text()).toContain('epoch one history')
    expect(wrapper.text()).toContain('agent live reply')
    expect(wrapper.find('[data-testid="inline-conversation-agent"]').text()).toContain('agent live reply')
    // The e2 delta is rendered from the streamed batch, not from the refreshed REST conversation.
    const logViewer = wrapper.find('[data-testid="node-log-viewer"]').text()
    expect(logViewer).toContain('epoch one history')
    expect(logViewer).toContain('epoch two live delta')
    // The human post lands in the transcript, and both frames were served without a log re-read.
    expect(wrapper.find('[data-testid="inline-board-stream"]').text()).toContain('status?')
    expect(logRequests.length).toBe(logsBeforeBoard)
    // Every refresh after the first load uses the archive-free board projection.
    expect(boardProjectionRequests.length).toBeGreaterThan(0)
    expect(requestedURLs.filter((url) => url.startsWith('/api/v1/decisions?'))).toEqual([])
  })

  it('keeps the in-flight log history and re-enables Refresh when a board frame lands mid-open', async () => {
    let answered = false
    let resolveLogs: ((resp: Response) => void) | null = null
    const pendingLogs = new Promise<Response>((resolve) => {
      resolveLogs = resolve
    })
    const logRequests: string[] = []

    const detail = (): NodeDetailResponse => ({
      run_id: 'run-slow',
      node_addr: 'worker.a',
      current_epoch: 1,
      status: 'RUNNING',
      manual_paused: false,
      summary: {
        address: 'worker.a',
        canonical_address: 'worker.a',
        kind: 'worker',
        status: 'RUNNING',
        current_epoch: 1
      },
      conversation: answered
        ? [entry({ id: 'c2', timeline_seq: 2, kind: 'agent_reply', text: 'agent answered while loading' })]
        : [],
      decision_cards: [],
      pending_unreplied_human_count: 0,
      artifacts: []
    })

    globalThis.fetch = vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input)
      if (url.startsWith('/api/v1/runs/run-slow/nodes/worker.a/logs')) {
        logRequests.push(url)
        return pendingLogs
      }
      if (url.startsWith('/api/v1/runs/run-slow/nodes/worker.a')) {
        return jsonResponse(detail())
      }
      if (url.startsWith('/api/v1/runs/run-slow')) {
        return jsonResponse({
          run_id: 'run-slow',
          namespace: 'default',
          status: 'RUNNING',
          manual_paused: false,
          created_at: '2026-12-03T09:59:00Z',
          updated_at: '2026-12-03T10:00:00Z',
          nodes: [
            {
              address: 'worker.a',
              canonical_address: 'worker.a',
              kind: 'worker',
              status: 'RUNNING',
              current_epoch: 1
            }
          ]
        })
      }
      return jsonResponse({})
    }) as unknown as typeof fetch

    const wrapper = mount(RunDetailView, { props: { runId: 'run-slow' } })
    await flushPromises()

    await wrapper.find('[data-node-addr="worker.a"]').trigger('click')
    await flushPromises()

    // The history download is still in flight, so the drawer is loading and Refresh is disabled.
    const refreshButton = () => wrapper.find('[data-testid="inline-refresh"]')
    expect(logRequests.length).toBe(1)
    expect(refreshButton().attributes('disabled')).toBeDefined()

    // A board frame arrives before the history resolves and refreshes the projection.
    answered = true
    const ws = MockWebSocket.instances[0]
    ws.emitOpen()
    ws.emitMessage({
      topic: 'sofa-events',
      type: 'board_message',
      run_id: 'run-slow',
      node_addr: 'worker.a',
      epoch: 1,
      timestamp: '2026-12-03T10:00:01Z',
      payload: {
        timestamp: '2026-12-03T10:00:01Z',
        run_id: 'run-slow',
        node_addr: 'worker.a',
        epoch: 1,
        process_id: 'proc-1',
        kind: 'board_message',
        text: 'status?'
      }
    })
    await waitForBoardRefresh()
    expect(wrapper.find('[data-testid="inline-board-stream"]').text()).toContain('agent answered while loading')

    // The deferred history still lands when it resolves, and the load finalizes its own loading
    // flag so the drawer is usable again.
    resolveLogs!(
      ndjsonResponse(
        JSON.stringify({
          timestamp: '2026-12-03T10:00:00Z',
          run_id: 'run-slow',
          node_addr: 'worker.a',
          epoch: 1,
          process_id: 'proc-1',
          kind: 'assistant_message',
          text: 'deferred history'
        }) + '\n'
      )
    )
    await flushPromises()

    expect(logRequests.length).toBe(1)
    expect(wrapper.find('[data-testid="node-log-viewer"]').text()).toContain('deferred history')
    expect(refreshButton().attributes('disabled')).toBeUndefined()
    // The refreshed projection must not be clobbered by the older, slower load.
    expect(wrapper.find('[data-testid="inline-board-stream"]').text()).toContain('agent answered while loading')
  })

  it('surfaces a non-worker trap card from the node projection without any run-wide decision scan', async () => {
    let decisionQueries = 0
    const detail: NodeDetailResponse = {
      run_id: 'run-board',
      node_addr: 'action.gate',
      current_epoch: 1,
      status: 'WAITING_HUMAN',
      manual_paused: false,
      summary: {
        address: 'action.gate',
        canonical_address: 'action.gate',
        kind: 'action',
        status: 'WAITING_HUMAN',
        current_epoch: 1
      },
      conversation: [
        entry({
          id: 'gate-c1',
          timeline_seq: 1,
          kind: 'decision_request',
          card_id: 'trap-1',
          question: 'Approve the gate?',
          options: ['approve', 'rework']
        })
      ],
      decision_cards: [
        pendingCard({ card_id: 'trap-1', node_addr: 'action.gate', kind: 'trap_human' })
      ],
      pending_unreplied_human_count: 0,
      artifacts: []
    }

    globalThis.fetch = vi.fn(async (input: RequestInfo | URL) => {
      const url = String(input)
      if (url.startsWith('/api/v1/decisions?')) {
        decisionQueries += 1
        return jsonResponse({ decisions: [] })
      }
      if (url.startsWith('/api/v1/runs/run-board/nodes/action.gate/logs')) {
        return ndjsonResponse('')
      }
      if (url === '/api/v1/runs/run-board/nodes/action.gate') {
        return jsonResponse(detail)
      }
      if (url.startsWith('/api/v1/runs/run-board')) {
        return jsonResponse({
          ...runDetail(),
          nodes: [
            {
              address: 'action.gate',
              canonical_address: 'action.gate',
              kind: 'action',
              status: 'WAITING_HUMAN',
              current_epoch: 1
            }
          ]
        })
      }
      return jsonResponse({})
    }) as unknown as typeof fetch

    const wrapper = mount(RunDetailView, { props: { runId: 'run-board' } })
    await flushPromises()

    await wrapper.find('[data-node-addr="action.gate"]').trigger('click')
    await flushPromises()

    // The trap card surfaces from the node's own projection; the panel never enumerates run-wide
    // pending decisions, so a worker/dynamic_worker/serialized_worker node cannot trigger a scan.
    expect(wrapper.find('[data-decision-id="trap-1"]').exists()).toBe(true)
    expect(decisionQueries).toBe(0)
  })
})
