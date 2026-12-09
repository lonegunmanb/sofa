import { beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { nextTick } from 'vue'
import type { ConversationEntry, DecisionCard, LogEvent, NodeDetailResponse } from '../api/types'

const apiMocks = vi.hoisted(() => ({
  getNode: vi.fn(),
  apiRequest: vi.fn(),
  getNodeLogs: vi.fn(),
  listDecisions: vi.fn(),
  postBoardMessage: vi.fn(),
  postDiaryMessage: vi.fn(),
  rerunNode: vi.fn(),
  respondDecision: vi.fn(),
  mintPreviewUrl: vi.fn(),
  getNodeHCL: vi.fn()
}))

vi.mock('../api/client', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../api/client')>()
  return { ...actual, ...apiMocks }
})

import NodeInlinePanel from './NodeInlinePanel.vue'
import NodeInspectorDrawer from './NodeInspectorDrawer.vue'

function conversationEntry(
  partial: Partial<ConversationEntry> & { id: string; timeline_seq: number }
): ConversationEntry {
  return {
    epoch: 2,
    kind: 'human_message',
    created_at: '2026-12-08T10:00:00Z',
    ...partial
  }
}

function decisionCard(overrides: Partial<DecisionCard> = {}): DecisionCard {
  return {
    card_id: 'dec-1',
    run_id: 'run-1',
    node_addr: 'worker.a',
    epoch: 2,
    kind: 'request_decision',
    status: 'PENDING',
    question: 'Ship this revision?',
    options: ['approve', 'rework'],
    created_at: '2026-12-08T10:00:00Z',
    updated_at: '2026-12-08T10:00:00Z',
    ...overrides
  }
}

function longConversation(): ConversationEntry[] {
  const entries: ConversationEntry[] = []
  for (let i = 1; i <= 8; i += 1) {
    entries.push(
      conversationEntry({
        id: `c${i}`,
        timeline_seq: i,
        kind: i % 2 === 0 ? 'agent_reply' : 'human_message',
        text: `board message ${i}`
      })
    )
  }
  entries.push(
    conversationEntry({
      id: 'c9',
      timeline_seq: 9,
      kind: 'decision_request',
      card_id: 'dec-1',
      question: 'Ship this revision?'
    })
  )
  return entries
}

function nodeDetail(overrides: Partial<NodeDetailResponse> = {}): NodeDetailResponse {
  return {
    run_id: 'run-1',
    node_addr: 'worker.a',
    current_epoch: 2,
    status: 'WAITING_HUMAN',
    manual_paused: false,
    checkpoints: [],
    outcome: { status: 'WAITING_HUMAN', work_branch: 'sofa/run-1/worker.a' },
    artifacts: [],
    decision_cards: [decisionCard()],
    conversation: longConversation(),
    ...overrides
  }
}

function logsResponse() {
  return {
    headers: { get: () => null },
    text: async () => ''
  } as unknown as Response
}

function logEvent(index: number): LogEvent {
  return {
    timestamp: `2026-12-08T10:00:0${index}Z`,
    run_id: 'run-1',
    node_addr: 'worker.a',
    epoch: 2,
    process_id: 'proc-1',
    kind: 'system',
    text: `history ${index}`
  }
}

async function mountActionsTab() {
  const wrapper = mount(NodeInlinePanel, { props: { runId: 'run-1', nodeAddr: 'worker.a' } })
  await flushPromises()
  // WAITING_HUMAN with a PENDING card opens Actions; click defensively so the test does not
  // depend on the Issue #19 default-tab latch.
  const tab = wrapper.find('[data-testid="inline-tab-actions"]')
  if (tab.attributes('aria-selected') !== 'true') {
    await tab.trigger('click')
    await nextTick()
  }
  return wrapper
}

beforeEach(() => {
  vi.clearAllMocks()
  apiMocks.getNode.mockResolvedValue(nodeDetail())
  apiMocks.apiRequest.mockResolvedValue(logsResponse())
  apiMocks.getNodeLogs.mockResolvedValue([logEvent(0)])
  apiMocks.listDecisions.mockResolvedValue([])
  apiMocks.postBoardMessage.mockResolvedValue({ id: 'msg-1' })
  apiMocks.postDiaryMessage.mockResolvedValue(undefined)
  apiMocks.rerunNode.mockResolvedValue(undefined)
  apiMocks.respondDecision.mockResolvedValue(undefined)
  apiMocks.mintPreviewUrl.mockResolvedValue('/preview/ticket')
  apiMocks.getNodeHCL.mockResolvedValue({
    run_id: 'run-1',
    node_addr: 'worker.a',
    kind: 'worker',
    hcl: 'worker "a" {}',
    has_work_head: false
  })
})

describe('NodeInlinePanel Actions tab flex contract (issue #27)', () => {
  it('keeps the board stream at its intrinsic height instead of shrinking over the forms', async () => {
    const wrapper = await mountActionsTab()

    const stream = wrapper.find('[data-testid="inline-board-stream"]')
    expect(stream.exists()).toBe(true)
    const style = getComputedStyle(stream.element as HTMLElement)
    expect(style.flexShrink).toBe('0')
    expect(style.flexBasis).toBe('auto')
    // `min-height: 0` is what let the flex algorithm compress the stream below its content.
    expect(style.minHeight).not.toBe('0px')

    wrapper.unmount()
  })

  it('pins the actions bar and lets the tab body own the single vertical scroll', async () => {
    const wrapper = await mountActionsTab()

    const actionsBar = wrapper.find('.inline-actions-bar')
    expect(actionsBar.exists()).toBe(true)
    expect(getComputedStyle(actionsBar.element as HTMLElement).flexShrink).toBe('0')

    const body = wrapper.find('[data-testid="inline-panel-actions"]')
    const bodyStyle = getComputedStyle(body.element as HTMLElement)
    expect(bodyStyle.display).toBe('flex')
    expect(bodyStyle.flexDirection).toBe('column')
    expect(bodyStyle.overflowY).toBe('auto')

    const stream = wrapper.find('[data-testid="inline-board-stream"]')
    expect(getComputedStyle(stream.element as HTMLElement).overflowY).not.toBe('auto')

    wrapper.unmount()
  })

  it('makes every direct child of a scroll-owning tab body non-shrinkable', async () => {
    const wrapper = await mountActionsTab()

    const body = wrapper.find('[data-testid="inline-panel-actions"]')
    const children = Array.from(body.element.children) as HTMLElement[]
    expect(children.length).toBeGreaterThanOrEqual(4)
    for (const child of children) {
      expect(getComputedStyle(child).flexShrink).toBe('0')
    }
    // The decision card stays reachable: it renders inside the non-shrinking stream.
    expect(wrapper.find('[data-testid="inline-decision-dec-1"]').exists()).toBe(true)

    wrapper.unmount()
  })
})

describe('NodeInspectorDrawer board stream audit (issue #27)', () => {
  it('keeps .board-stream as an independently bounded scroller inside an unclamped column', async () => {
    const wrapper = mount(NodeInspectorDrawer, {
      props: { runId: 'run-1', nodeAddr: 'worker.a', liveLogs: [] }
    })
    await flushPromises()

    const stream = wrapper.find('[data-testid="board-stream"]')
    expect(stream.exists()).toBe(true)
    const streamStyle = getComputedStyle(stream.element as HTMLElement)
    expect(streamStyle.overflowY).toBe('auto')
    expect(streamStyle.maxHeight).toBe('340px')
    expect(streamStyle.minHeight).not.toBe('0px')

    const drawer = wrapper.find('.inspector-drawer')
    const drawerStyle = getComputedStyle(drawer.element as HTMLElement)
    expect(drawerStyle.flexDirection).toBe('column')
    // The drawer is a page-flow column: it must never clamp/shrink its sections into each other.
    expect(drawerStyle.overflow).not.toBe('hidden')
    expect(drawerStyle.minHeight).not.toBe('0px')

    wrapper.unmount()
  })
})
