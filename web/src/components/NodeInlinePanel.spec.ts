import { beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { defineComponent, h, nextTick, reactive } from 'vue'
import type {
  ConversationEntry,
  DecisionCard,
  LogEvent,
  NodeDetailResponse
} from '../api/types'

const apiMocks = vi.hoisted(() => ({
  getNode: vi.fn(),
  apiRequest: vi.fn(),
  listDecisions: vi.fn(),
  postBoardMessage: vi.fn(),
  rerunNode: vi.fn(),
  resumeNode: vi.fn(),
  forceSucceedNode: vi.fn(),
  respondDecision: vi.fn(),
  mintPreviewUrl: vi.fn(),
  getNodeHCL: vi.fn()
}))

vi.mock('../api/client', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../api/client')>()
  return { ...actual, ...apiMocks }
})

import { listDecisions } from '../api/client'
import NodeInlinePanel from './NodeInlinePanel.vue'
import DecisionCardItem from './DecisionCardItem.vue'
import LogTable from './LogTable.vue'

function logEvent(index: number, overrides: Partial<LogEvent> = {}): LogEvent {
  return {
    timestamp: `2026-12-04T10:00:${String(index % 60).padStart(2, '0')}Z`,
    run_id: 'run-1',
    node_addr: 'worker.a',
    epoch: 2,
    process_id: 'proc-1',
    kind: 'system',
    text: `history ${index}`,
    ...overrides
  }
}

function delta(text: string): LogEvent {
  return logEvent(0, {
    kind: 'assistant_message_delta',
    session_role: 'worker',
    session_id: 'sess-1',
    tool_call_id: 'call-1',
    text
  })
}

function logsResponse(events: LogEvent[], truncated = false) {
  return {
    headers: {
      get: (name: string) =>
        name.toLowerCase() === 'x-sofa-logs-truncated' && truncated ? 'true' : null
    },
    text: async () => events.map((event) => JSON.stringify(event)).join('\n')
  } as unknown as Response
}

function conversationEntry(
  partial: Partial<ConversationEntry> & { id: string; timeline_seq: number }
): ConversationEntry {
  return {
    epoch: 2,
    kind: 'human_message',
    created_at: '2026-12-04T10:00:00Z',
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
    created_at: '2026-12-04T10:00:00Z',
    updated_at: '2026-12-04T10:00:00Z',
    ...overrides
  }
}

function nodeDetail(overrides: Partial<NodeDetailResponse> = {}): NodeDetailResponse {
  return {
    run_id: 'run-1',
    node_addr: 'worker.a',
    current_epoch: 2,
    status: 'WAITING_HUMAN',
    manual_paused: false,
    checkpoints: [
      {
        seq: 1,
        epoch: 1,
        branch: 'sofa/run-1/worker.a',
        initial_sha: 'aaaa111',
        final_sha: 'bbbb222',
        status: 'COMPLETE',
        diary: { completed: ['wired the panel'], next_steps: ['wire the canvas'] }
      }
    ],
    outcome: { status: 'WAITING_HUMAN', work_branch: 'sofa/run-1/worker.a' },
    artifacts: [],
    decision_cards: [decisionCard()],
    conversation: [
      conversationEntry({ id: 'c2', timeline_seq: 2, kind: 'agent_reply', text: 'on it' }),
      conversationEntry({ id: 'c1', timeline_seq: 1, kind: 'human_message', text: 'hello' }),
      conversationEntry({
        id: 'c3',
        timeline_seq: 3,
        kind: 'decision_request',
        card_id: 'dec-1',
        question: 'Ship this revision?'
      })
    ],
    ...overrides
  }
}

function deferred<T>() {
  let resolve!: (value: T) => void
  const promise = new Promise<T>((res) => {
    resolve = res
  })
  return { promise, resolve }
}

function logLines(wrapper: ReturnType<typeof mount>) {
  const table = wrapper.findComponent(LogTable)
  const lines = table.exists() ? (table.props('lines') as Array<{ text: string }>) : []
  return lines.length ? lines : wrapper.findAll('.log-message').map((node) => ({ text: node.text() }))
}

function mountPanel(props: Record<string, unknown> = {}) {
  return mount(NodeInlinePanel, {
    props: { runId: 'run-1', nodeAddr: 'worker.a', ...props }
  })
}

beforeEach(() => {
  vi.clearAllMocks()
  apiMocks.getNode.mockResolvedValue(nodeDetail())
  apiMocks.apiRequest.mockResolvedValue(logsResponse([logEvent(1), logEvent(2)]))
  apiMocks.postBoardMessage.mockResolvedValue({ id: 'msg-1' })
  apiMocks.rerunNode.mockResolvedValue(undefined)
  apiMocks.resumeNode.mockResolvedValue({
    resumed: true,
    run_id: 'run-1',
    node_addr: 'worker.a',
    status: 'QUEUED_SLOT',
    generation: 3,
    qc_round_budget: 8,
    checkpoint_ref: 'ckpt/worker.a/2'
  })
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

describe('NodeInlinePanel request surface', () => {
  it('requests only getNode and the node tail logs', async () => {
    const wrapper = mountPanel()
    await flushPromises()

    expect(apiMocks.getNode).toHaveBeenCalledTimes(1)
    expect(apiMocks.getNode).toHaveBeenCalledWith('run-1', 'worker.a')
    expect(apiMocks.apiRequest).toHaveBeenCalledTimes(1)
    expect(String(apiMocks.apiRequest.mock.calls[0][0])).toContain(
      '/api/v1/runs/run-1/nodes/worker.a/logs?tail_lines=500'
    )

    expect(listDecisions).not.toHaveBeenCalled()
    const urls = [
      ...apiMocks.apiRequest.mock.calls.map((call) => String(call[0])),
      ...apiMocks.getNode.mock.calls.map((call) => String(call[0]))
    ]
    expect(urls.some((url) => url.includes('/api/v1/decisions'))).toBe(false)
    wrapper.unmount()
  })

  it('offers a full-archive load only when the tail fetch was truncated', async () => {
    apiMocks.apiRequest.mockResolvedValue(logsResponse([logEvent(1)], true))
    const wrapper = mountPanel()
    await flushPromises()

    const button = wrapper.find('[data-testid="log-load-all"]')
    expect(button.exists()).toBe(true)

    await button.trigger('click')
    await flushPromises()
    expect(apiMocks.apiRequest).toHaveBeenCalledTimes(2)
    expect(String(apiMocks.apiRequest.mock.calls[1][0])).not.toContain('tail_lines')
    wrapper.unmount()
  })
})

describe('NodeInlinePanel conversation stream', () => {
  it('renders conversation by timeline_seq with an inline decision card', async () => {
    const wrapper = mountPanel()
    await flushPromises()

    const humans = wrapper.findAll('[data-testid="inline-conversation-human"]')
    const agents = wrapper.findAll('[data-testid="inline-conversation-agent"]')
    expect(humans).toHaveLength(1)
    expect(agents).toHaveLength(1)
    expect(humans[0].text()).toContain('hello')
    expect(agents[0].text()).toContain('on it')

    const html = wrapper.html()
    expect(html.indexOf('hello')).toBeLessThan(html.indexOf('on it'))

    const card = wrapper.find('[data-decision-id="dec-1"]')
    expect(card.exists()).toBe(true)
    expect(card.text()).toContain('Ship this revision?')
    // The frozen DOM contract also requires the `inline-decision-<card_id>` selector.
    expect(wrapper.find('[data-testid="inline-decision-dec-1"]').exists()).toBe(true)
    wrapper.unmount()
  })

  it('keeps archived entries in a collapsed details disclosure outside the stream', async () => {
    apiMocks.getNode.mockResolvedValue(
      nodeDetail({
        conversation: [
          conversationEntry({ id: 'c1', timeline_seq: 1, kind: 'human_message', text: 'hello' }),
          conversationEntry({ id: 'c2', timeline_seq: 2, kind: 'agent_reply', text: 'on it' }),
          conversationEntry({
            id: 'c4',
            timeline_seq: 4,
            kind: 'agent_reply',
            text: 'archived note',
            archived: true
          })
        ]
      })
    )
    const wrapper = mountPanel()
    await flushPromises()

    const details = wrapper.find('details[data-testid="inline-archived-toggle"]')
    expect(details.exists()).toBe(true)
    // Collapsed by default: no `open` attribute means the disclosure is shut on mount.
    expect(details.attributes('open')).toBeUndefined()

    const mainStream = wrapper.findAll('.conversation-stream')[0]
    expect(mainStream.text()).not.toContain('archived note')
    expect(mainStream.findAll('[data-testid="inline-conversation-agent"]')).toHaveLength(1)
    expect(details.text()).toContain('archived note')
    expect(details.find('[data-testid="inline-conversation-agent"]').exists()).toBe(true)
    wrapper.unmount()
  })

  it('renders an unmatched decision_request as a read-only bubble', async () => {
    apiMocks.getNode.mockResolvedValue(
      nodeDetail({
        decision_cards: [],
        conversation: [
          conversationEntry({ id: 'c1', timeline_seq: 1, kind: 'human_message', text: 'hi' }),
          conversationEntry({
            id: 'c9',
            timeline_seq: 2,
            kind: 'decision_request',
            card_id: 'missing-card',
            question: 'Legacy question'
          })
        ]
      })
    )
    const wrapper = mountPanel()
    await flushPromises()

    expect(wrapper.find('[data-decision-id="missing-card"]').exists()).toBe(false)
    const readonly = wrapper.find('[data-testid="inline-decision-readonly"]')
    expect(readonly.exists()).toBe(true)
    expect(readonly.text()).toContain('Legacy question')
    wrapper.unmount()
  })
})

describe('NodeInlinePanel generation fence', () => {
  it('discards stale responses after unmount', async () => {
    const pending = deferred<NodeDetailResponse>()
    apiMocks.getNode.mockReturnValue(pending.promise)
    // Vue logs an "update after unmount" style error if a fenced write ever reaches the renderer.
    const errorSpy = vi.spyOn(console, 'error').mockImplementation(() => undefined)

    const wrapper = mountPanel()
    await nextTick()
    const before = wrapper.html()
    wrapper.unmount()

    pending.resolve(nodeDetail())
    await flushPromises()

    expect(wrapper.html()).toBe(before)
    expect(wrapper.html()).not.toContain('hello')
    expect(errorSpy).not.toHaveBeenCalled()
    errorSpy.mockRestore()
  })

  it('keeps the newest load when an older detail response resolves late', async () => {
    const first = deferred<NodeDetailResponse>()
    const second = deferred<NodeDetailResponse>()
    apiMocks.getNode.mockReturnValueOnce(first.promise).mockReturnValueOnce(second.promise)

    const wrapper = mountPanel()
    await nextTick()

    await wrapper.setProps({ nodeAddr: 'worker.b' })
    second.resolve(
      nodeDetail({
        node_addr: 'worker.b',
        conversation: [
          conversationEntry({ id: 'b1', timeline_seq: 1, kind: 'human_message', text: 'second node' })
        ]
      })
    )
    await flushPromises()

    first.resolve(
      nodeDetail({
        conversation: [
          conversationEntry({ id: 'a1', timeline_seq: 1, kind: 'human_message', text: 'stale node' })
        ]
      })
    )
    await flushPromises()

    expect(wrapper.html()).toContain('second node')
    expect(wrapper.html()).not.toContain('stale node')
    wrapper.unmount()
  })
})

describe('NodeInlinePanel incremental log aggregation', () => {
  it('aggregates 100 delta frames without reprocessing the baseline', async () => {
    const wrapper = mountPanel({ liveLogs: [] })
    await flushPromises()
    expect(wrapper.findAll('.log-message')).toHaveLength(2)
    const historyNodes = wrapper.findAll('.log-message').map((node) => node.text())

    let frames: LogEvent[] = []
    for (let i = 0; i < 100; i += 1) {
      frames = [...frames, delta('x')]
      await wrapper.setProps({ liveLogs: frames })
      await nextTick()
    }
    await flushPromises()

    const messages = wrapper.findAll('.log-message').map((node) => node.text())
    expect(messages.slice(0, historyNodes.length)).toEqual(historyNodes)
    expect(messages[messages.length - 1]).toBe('x'.repeat(100))
    expect(apiMocks.apiRequest).toHaveBeenCalledTimes(1)
    expect(apiMocks.getNode).toHaveBeenCalledTimes(1)
    wrapper.unmount()
  })
})

describe('NodeInlinePanel log gating', () => {
  it('does not auto-scroll when the panel itself is inactive', async () => {
    const wrapper = mountPanel({ active: false, liveLogs: [] })
    await flushPromises()

    const viewer = wrapper.find('[data-testid="node-log-viewer"]').element as HTMLElement
    Object.defineProperty(viewer, 'scrollHeight', { value: 1000, configurable: true })
    Object.defineProperty(viewer, 'clientHeight', { value: 100, configurable: true })
    viewer.scrollTop = 0

    await wrapper.setProps({ liveLogs: [logEvent(3), logEvent(4)] })
    await nextTick()
    await new Promise((resolve) => setTimeout(resolve, 20))

    expect(viewer.scrollTop).toBe(0)
    wrapper.unmount()
  })

  it('pauses the embedded table while the fullscreen terminal is open', async () => {
    // Not waiting on a human: the embedded LogTable must be the active follower for this assertion.
    apiMocks.getNode.mockResolvedValue(nodeDetail({ status: 'RUNNING', decision_cards: [] }))
    const wrapper = mountPanel({ liveLogs: [] })
    await flushPromises()

    const viewer = wrapper.find('[data-testid="node-log-viewer"]').element as HTMLElement
    Object.defineProperty(viewer, 'scrollHeight', { value: 1000, configurable: true })
    Object.defineProperty(viewer, 'clientHeight', { value: 100, configurable: true })
    viewer.scrollTop = 0

    await wrapper.find('[data-testid="log-fullscreen"]').trigger('click')
    await nextTick()

    await wrapper.setProps({ liveLogs: [logEvent(3)] })
    await nextTick()
    await new Promise((resolve) => setTimeout(resolve, 20))

    // The fullscreen terminal is the only live follower; the panel table must not move.
    expect(viewer.scrollTop).toBe(0)

    // Close the modal before unmounting so no teleported node leaks into the next test's `body`.
    const close = document.body.querySelector(
      '[data-testid="log-fullscreen-close"]'
    ) as HTMLButtonElement | null
    close?.click()
    await nextTick()
    wrapper.unmount()
    expect(document.body.querySelector('[data-testid="log-fullscreen-modal"]')).toBeNull()
  })

  it('auto-scrolls the embedded table when the panel is active', async () => {
    // A waiting node now opens on Actions, so pin the follow-the-log contract on a plain run.
    apiMocks.getNode.mockResolvedValue(nodeDetail({ status: 'RUNNING', decision_cards: [] }))
    const wrapper = mountPanel({ liveLogs: [] })
    await flushPromises()

    const viewer = wrapper.find('[data-testid="node-log-viewer"]').element as HTMLElement
    Object.defineProperty(viewer, 'scrollHeight', { value: 1000, configurable: true })
    Object.defineProperty(viewer, 'clientHeight', { value: 100, configurable: true })
    viewer.scrollTop = 0

    await wrapper.setProps({ liveLogs: [logEvent(3)] })
    await nextTick()
    await new Promise((resolve) => setTimeout(resolve, 20))

    expect(viewer.scrollTop).toBe(1000)
    wrapper.unmount()
  })
})

describe('NodeInlinePanel actions', () => {
  it('shows provenance badges and opens the reused source node', async () => {
    apiMocks.getNode.mockResolvedValue(
      nodeDetail({
        summary: {
          address: 'worker.a',
          canonical_address: 'worker.a',
          kind: 'worker',
          status: 'SUCCEEDED',
          current_epoch: 1,
          reused_from: { source_run_id: 'run-0', source_epoch: 2 },
          overridden: true
        }
      })
    )
    const wrapper = mountPanel()
    await flushPromises()

    expect(wrapper.find('[data-testid="inline-node-overridden"]').exists()).toBe(true)

    const reused = wrapper.find('[data-testid="inline-node-reused"]')
    expect(reused.text()).toContain('Reused')

    await reused.trigger('click')
    expect(wrapper.emitted('open-reused-node')?.[0]).toEqual([
      { runId: 'run-0', nodeAddr: 'worker.a' }
    ])
    wrapper.unmount()
  })

  it('asks the parent to open the diverge modal for the current node', async () => {
    const wrapper = mountPanel()
    await flushPromises()

    await wrapper.find('[data-testid="inline-diverge"]').trigger('click')

    expect(wrapper.emitted('diverge')?.[0]).toEqual(['worker.a'])
    wrapper.unmount()
  })

  it('submits the interject form through postBoardMessage with the wait flag', async () => {
    const wrapper = mountPanel()
    await flushPromises()

    await wrapper.find('[data-testid="inline-message-input"]').setValue('please retry the merge')
    await wrapper.find('[data-testid="inline-wait-for-confirmation"]').setValue(true)
    await wrapper.find('form.interject-form').trigger('submit')
    await flushPromises()

    expect(apiMocks.postBoardMessage).toHaveBeenCalledWith(
      'run-1',
      'worker.a',
      'please retry the merge',
      true,
      'worker'
    )
    expect(
      (wrapper.find('[data-testid="inline-message-input"]').element as HTMLTextAreaElement).value
    ).toBe('')
    wrapper.unmount()
  })

  it('defaults the interject target selector to worker', async () => {
    const wrapper = mountPanel()
    await flushPromises()

    const select = wrapper.find('[data-testid="inline-interject-target"]')
    expect(select.exists()).toBe(true)
    expect((select.element as HTMLSelectElement).value).toBe('worker')
    wrapper.unmount()
  })

  it('forwards an explicit non-worker interject target', async () => {
    const wrapper = mountPanel()
    await flushPromises()

    await wrapper.find('[data-testid="inline-message-input"]').setValue('audit the guard')
    await wrapper.find('[data-testid="inline-interject-target"]').setValue('qc')
    await wrapper.find('form.interject-form').trigger('submit')
    await flushPromises()

    expect(apiMocks.postBoardMessage).toHaveBeenCalledWith(
      'run-1',
      'worker.a',
      'audit the guard',
      false,
      'qc'
    )
    wrapper.unmount()
  })

  it('badges a human board message whose target is not worker', async () => {
    apiMocks.getNode.mockResolvedValue(
      nodeDetail({
        conversation: [
          conversationEntry({
            id: 'c1',
            timeline_seq: 1,
            kind: 'human_message',
            text: 'qc only instruction',
            target: 'qc'
          }),
          conversationEntry({ id: 'c2', timeline_seq: 2, kind: 'human_message', text: 'plain' })
        ]
      })
    )
    const wrapper = mountPanel()
    await flushPromises()

    expect(wrapper.find('[data-testid="inline-target-badge-qc"]').text()).toContain('qc only')
    expect(wrapper.find('[data-testid="inline-target-badge-worker"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('reruns with clearConversation and a required reason', async () => {
    const wrapper = mountPanel()
    await flushPromises()

    const rerunButton = wrapper.find('[data-testid="inline-rerun"]')
    expect((rerunButton.element as HTMLButtonElement).disabled).toBe(true)

    await wrapper.find('[data-testid="inline-rerun-reason"]').setValue('tests were flaky')
    await wrapper.find('[data-testid="inline-clear-conversation"]').setValue(true)
    await wrapper.find('form.rerun-form').trigger('submit')
    await flushPromises()

    expect(apiMocks.rerunNode).toHaveBeenCalledWith('run-1', 'worker.a', {
      reason: 'tests were flaky',
      clearConversation: true
    })
    wrapper.unmount()
  })

  it('shows Resume from Checkpoint only when the server marks the node eligible', async () => {
    apiMocks.getNode.mockResolvedValue(nodeDetail({ status: 'WAITING_HUMAN' }))
    const waiting = mountPanel()
    await flushPromises()
    expect(waiting.find('[data-testid="inline-resume-open"]').exists()).toBe(false)
    waiting.unmount()

    apiMocks.getNode.mockResolvedValue(nodeDetail({ status: 'FAILED', checkpoints: [], resume_eligible: false }))
    const noCkpt = mountPanel()
    await flushPromises()
    expect(noCkpt.find('[data-testid="inline-resume-open"]').exists()).toBe(false)
    noCkpt.unmount()

    apiMocks.getNode.mockResolvedValue(
      nodeDetail({
        status: 'FAILED',
        // Retained diary history from an earlier generation is not resume-eligible after a full rerun.
        checkpoints: [
          {
            seq: 1,
            epoch: 1,
            branch: 'sofa/run-1/worker.a',
            initial_sha: 'aaaa111',
            final_sha: 'bbbb222',
            status: 'COMPLETE',
            diary: { completed: ['older generation'], next_steps: ['discarded by full rerun'] }
          }
        ],
        resume_eligible: false
      })
    )
    const historical = mountPanel()
    await flushPromises()
    expect(historical.find('[data-testid="inline-resume-open"]').exists()).toBe(false)
    historical.unmount()

    apiMocks.getNode.mockResolvedValue(nodeDetail({ status: 'FAILED', resume_eligible: true }))
    const failed = mountPanel()
    await flushPromises()
    expect(failed.find('[data-testid="inline-resume-open"]').exists()).toBe(true)
    failed.unmount()
  })

  it('submits resume with guidance message and extra QC rounds then reloads status', async () => {
    apiMocks.getNode.mockResolvedValueOnce(nodeDetail({ status: 'FAILED', resume_eligible: true }))
    const wrapper = mountPanel()
    await flushPromises()
    expect(wrapper.find('[data-testid="inline-resume-open"]').exists()).toBe(true)

    apiMocks.getNode.mockResolvedValue(nodeDetail({ status: 'QUEUED_SLOT' }))
    await wrapper.find('[data-testid="inline-resume-open"]').trigger('click')
    await nextTick()
    const modal = document.body.querySelector('[data-testid="resume-node-modal"]')
    expect(modal).not.toBeNull()
    const messageInput = modal?.querySelector('[data-testid="resume-message-input"]') as HTMLTextAreaElement
    expect(messageInput).not.toBeNull()
    messageInput.value = 'focus on the failing QC check'
    messageInput.dispatchEvent(new Event('input'))
    const extraInput = modal?.querySelector('[data-testid="resume-extra-qc-rounds"]') as HTMLInputElement
    extraInput.value = '2'
    extraInput.dispatchEvent(new Event('input'))
    await nextTick()

    const form = modal?.querySelector('form.resume-form') as HTMLFormElement
    form.dispatchEvent(new Event('submit', { cancelable: true }))
    await flushPromises()

    expect(apiMocks.resumeNode).toHaveBeenCalledWith('run-1', 'worker.a', {
      resetQcRounds: true,
      extraQcRounds: 2,
      message: 'focus on the failing QC check'
    })
    expect(apiMocks.getNode).toHaveBeenCalledTimes(2)
    expect(document.body.querySelector('[data-testid="resume-node-modal"]')).toBeNull()
    wrapper.unmount()
  })

  it('shows Approve & Mark Succeeded only when the node is FAILED with a valid checkpoint', async () => {
    apiMocks.getNode.mockResolvedValue(nodeDetail({ status: 'RUNNING', force_succeed_eligible: true }))
    const active = mountPanel()
    await flushPromises()
    expect(active.find('[data-testid="inline-force-succeed-open"]').exists()).toBe(false)
    active.unmount()

    apiMocks.getNode.mockResolvedValue(
      nodeDetail({ status: 'FAILED', resume_eligible: true, force_succeed_eligible: false })
    )
    const noCkpt = mountPanel()
    await flushPromises()
    expect(noCkpt.find('[data-testid="inline-force-succeed-open"]').exists()).toBe(false)
    noCkpt.unmount()

    apiMocks.getNode.mockResolvedValue(
      nodeDetail({
        status: 'FAILED',
        force_succeed_eligible: true,
        force_succeed_checkpoint_sha: 'cafebabe1234',
        gatekeeper_verified: true
      })
    )
    const eligible = mountPanel()
    await flushPromises()
    expect(eligible.find('[data-testid="inline-force-succeed-open"]').exists()).toBe(true)
    eligible.unmount()
  })

  it('requires explicit risk acknowledgement and reason when gatekeeper is unverified', async () => {
    apiMocks.getNode.mockResolvedValueOnce(
      nodeDetail({
        status: 'FAILED',
        force_succeed_eligible: true,
        force_succeed_checkpoint_sha: 'cafebabe1234',
        gatekeeper_verified: false
      })
    )
    apiMocks.forceSucceedNode.mockResolvedValue({
      succeeded: true,
      force_accepted: true,
      run_id: 'run-1',
      node_addr: 'worker.a',
      status: 'SUCCEEDED',
      work_branch: 'sofa/run-1/worker.a',
      commit_sha: 'cafebabe1234',
      awakened_downstream: ['worker.w3'],
      gatekeeper_verified: false
    })
    const wrapper = mountPanel()
    await flushPromises()

    await wrapper.find('[data-testid="inline-force-succeed-open"]').trigger('click')
    await nextTick()
    const modal = document.body.querySelector('[data-testid="force-succeed-node-modal"]')
    expect(modal).not.toBeNull()
    expect(modal?.querySelector('[data-testid="force-succeed-checkpoint-sha"]')?.textContent).toContain(
      'cafebabe1234'
    )
    expect(modal?.querySelector('[data-testid="force-succeed-gatekeeper-status"]')?.textContent).toContain(
      'unverified'
    )

    apiMocks.getNode.mockResolvedValue(
      nodeDetail({
        status: 'SUCCEEDED',
        summary: {
          canonical_address: 'worker.a',
          address: 'worker.a',
          status: 'SUCCEEDED',
          force_accepted: true
        } as never
      })
    )
    const submitButton = modal?.querySelector('[data-testid="force-succeed-submit"]') as HTMLButtonElement
    expect(submitButton.disabled).toBe(true)

    const reasonInput = modal?.querySelector('[data-testid="force-succeed-reason-input"]') as HTMLTextAreaElement
    reasonInput.value = 'downstream blocked by flaky QC'
    reasonInput.dispatchEvent(new Event('input'))
    await nextTick()
    expect(submitButton.disabled).toBe(true)

    const riskCheckbox = modal?.querySelector(
      '[data-testid="force-succeed-allow-unverified"]'
    ) as HTMLInputElement
    expect(riskCheckbox).not.toBeNull()
    riskCheckbox.checked = true
    riskCheckbox.dispatchEvent(new Event('change'))
    await nextTick()
    expect(submitButton.disabled).toBe(false)

    const form = modal?.querySelector('form.resume-form') as HTMLFormElement
    form.dispatchEvent(new Event('submit', { cancelable: true }))
    await flushPromises()

    expect(apiMocks.forceSucceedNode).toHaveBeenCalledWith('run-1', 'worker.a', {
      reason: 'downstream blocked by flaky QC',
      allowUnverifiedGatekeeper: true,
      expectedCheckpointSha: 'cafebabe1234'
    })
    expect(wrapper.emitted('force-succeeded')?.[0]?.[0]).toMatchObject({
      nodeAddr: 'worker.a',
      response: { succeeded: true, force_accepted: true }
    })
    expect(apiMocks.getNode).toHaveBeenCalledTimes(2)
    expect(document.body.querySelector('[data-testid="force-succeed-node-modal"]')).toBeNull()
    wrapper.unmount()
  })

  it('force-succeeds a verified checkpoint without requiring the risk checkbox', async () => {
    apiMocks.getNode.mockResolvedValueOnce(
      nodeDetail({
        status: 'FAILED',
        force_succeed_eligible: true,
        force_succeed_checkpoint_sha: 'deadbeef9999',
        gatekeeper_verified: true
      })
    )
    apiMocks.forceSucceedNode.mockResolvedValue({
      succeeded: true,
      force_accepted: true,
      run_id: 'run-1',
      node_addr: 'worker.a',
      status: 'SUCCEEDED',
      work_branch: 'sofa/run-1/worker.a',
      commit_sha: 'deadbeef9999',
      awakened_downstream: [],
      gatekeeper_verified: true
    })
    const wrapper = mountPanel()
    await flushPromises()

    await wrapper.find('[data-testid="inline-force-succeed-open"]').trigger('click')
    await nextTick()
    const modal = document.body.querySelector('[data-testid="force-succeed-node-modal"]')
    expect(modal).not.toBeNull()
    expect(
      modal?.querySelector('[data-testid="force-succeed-allow-unverified"]')
    ).toBeNull()
    expect(modal?.querySelector('[data-testid="force-succeed-gatekeeper-status"]')?.textContent).toContain(
      'verified'
    )
    apiMocks.getNode.mockResolvedValue(nodeDetail({ status: 'SUCCEEDED' }))

    const reasonInput = modal?.querySelector('[data-testid="force-succeed-reason-input"]') as HTMLTextAreaElement
    reasonInput.value = 'QC quota exhausted'
    reasonInput.dispatchEvent(new Event('input'))
    await nextTick()
    const form = modal?.querySelector('form.resume-form') as HTMLFormElement
    form.dispatchEvent(new Event('submit', { cancelable: true }))
    await flushPromises()

    expect(apiMocks.forceSucceedNode).toHaveBeenCalledWith('run-1', 'worker.a', {
      reason: 'QC quota exhausted',
      allowUnverifiedGatekeeper: false,
      expectedCheckpointSha: 'deadbeef9999'
    })
    wrapper.unmount()
  })

  it('teleports the fullscreen terminal into document.body', async () => {
    const wrapper = mountPanel()
    await flushPromises()

    expect(document.body.querySelector('[data-testid="log-fullscreen-modal"]')).toBeNull()
    await wrapper.find('[data-testid="log-fullscreen"]').trigger('click')
    await nextTick()

    const modal = document.body.querySelector('[data-testid="log-fullscreen-modal"]')
    expect(modal).not.toBeNull()
    expect(modal?.querySelector('table.log-table')).not.toBeNull()
    wrapper.unmount()
    expect(document.body.querySelector('[data-testid="log-fullscreen-modal"]')).toBeNull()
  })

  it('debounces a board projection refresh for human interjections', async () => {
    const wrapper = mountPanel({ liveLogs: [] })
    await flushPromises()

    await wrapper.setProps({
      liveLogs: [logEvent(9, { kind: 'human_interjection', text: 'hello agent' })]
    })
    await nextTick()

    expect(apiMocks.getNode).toHaveBeenCalledTimes(1)
    await new Promise((resolve) => setTimeout(resolve, 220))
    await flushPromises()

    expect(apiMocks.getNode).toHaveBeenCalledTimes(2)
    expect(apiMocks.getNode).toHaveBeenLastCalledWith('run-1', 'worker.a', {
      projection: 'board'
    })
    wrapper.unmount()
  })
})

describe('NodeInlinePanel archive retention', () => {
  it('keeps every row of an explicitly loaded archive reachable', { timeout: 30000 }, async () => {
    apiMocks.apiRequest.mockResolvedValueOnce(logsResponse([logEvent(1)], true))
    const archive = Array.from({ length: 5001 }, (_, i) => logEvent(i))

    const wrapper = mountPanel()
    await flushPromises()
    apiMocks.apiRequest.mockResolvedValueOnce(logsResponse(archive))
    await wrapper.find('[data-testid="log-load-all"]').trigger('click')
    await flushPromises()

    // The explicit archive is unbounded: the oldest row survives the load even though the live tail
    // accumulator caps at 5,000.
    const published = logLines(wrapper)
    expect(published).toHaveLength(5001)
    expect(published[0].text).toBe('history 0')

    // ... and the windowed table can still walk all the way back to it.
    for (let i = 0; i < 40 && wrapper.find('[data-testid="log-load-older"]').exists(); i += 1) {
      await wrapper.find('[data-testid="log-load-older"]').trigger('click')
      await nextTick()
    }
    const texts = wrapper.findAll('.log-message').map((node) => node.text())
    expect(texts[0]).toBe('history 0')
    expect(texts).toHaveLength(5001)
    wrapper.unmount()
  })
})

describe('NodeInlinePanel archive live reconciliation', () => {
  it('deduplicates events the fetch and the live buffer both delivered', async () => {
    const shared = [logEvent(1), logEvent(2)]
    apiMocks.apiRequest.mockResolvedValue(logsResponse(shared))
    const wrapper = mountPanel({ liveLogs: shared })
    await flushPromises()

    const texts = wrapper.findAll('.log-message').map((node) => node.text())
    expect(texts).toEqual(['history 1', 'history 2'])
    wrapper.unmount()
  })

  it('deduplicates the overlap during a full-archive reload', async () => {
    const shared = [logEvent(1), logEvent(2)]
    apiMocks.apiRequest.mockResolvedValueOnce(logsResponse([logEvent(2)], true))
    const wrapper = mountPanel({ liveLogs: shared })
    await flushPromises()

    apiMocks.apiRequest.mockResolvedValueOnce(logsResponse(shared))
    await wrapper.find('[data-testid="log-load-all"]').trigger('click')
    await flushPromises()

    const texts = wrapper.findAll('.log-message').map((node) => node.text())
    expect(texts).toEqual(['history 1', 'history 2'])
    wrapper.unmount()
  })

  it('consumes an in-place push into a reactive live bucket', async () => {
    const bucket = reactive<LogEvent[]>([])
    const wrapper = mountPanel({ liveLogs: bucket })
    await flushPromises()

    bucket.push(logEvent(7))
    await nextTick()
    await flushPromises()

    expect(wrapper.findAll('.log-message').map((node) => node.text())).toContain('history 7')
    wrapper.unmount()
  })

  it('consumes a batch announced only by a revision bump on a shallow bucket', async () => {
    const bucket: LogEvent[] = []
    const wrapper = mountPanel({ liveLogs: bucket, liveLogsRevision: 0 })
    await flushPromises()

    bucket.push(logEvent(8))
    await wrapper.setProps({ liveLogsRevision: 1 })
    await flushPromises()

    expect(wrapper.findAll('.log-message').map((node) => node.text())).toContain('history 8')
    wrapper.unmount()
  })

  it('publishes into a stable array so a live frame never re-copies retained history', async () => {
    apiMocks.apiRequest.mockResolvedValue(
      logsResponse(Array.from({ length: 50 }, (_, i) => logEvent(i)))
    )
    const wrapper = mountPanel({ liveLogs: [] })
    await flushPromises()

    const published = wrapper.findComponent(LogTable).props('lines') as Array<{ text: string }>
    const retained = published.slice()
    expect(retained).toHaveLength(50)

    await wrapper.setProps({ liveLogs: [delta('a')] })
    await nextTick()
    await flushPromises()
    const firstFrame = (wrapper.findComponent(LogTable).props('lines') as Array<{ text: string }>).slice()
    expect(firstFrame).toHaveLength(51)

    await wrapper.setProps({ liveLogs: [delta('a'), delta('b')] })
    await nextTick()
    await flushPromises()

    const after = wrapper.findComponent(LogTable).props('lines') as Array<{ text: string }>
    // Same published array, retained rows keep their identity and only the streaming tail row is
    // re-created, so a frame costs O(new rows) instead of O(history) copies.
    expect(after).toBe(published)
    expect(after).toHaveLength(51)
    expect(after.slice(0, 50)).toEqual(retained)
    for (let i = 0; i < 50; i += 1) expect(after[i]).toBe(retained[i])
    expect(after[50]).not.toBe(firstFrame[50])
    expect(after[50].text).toBe('ab')
    wrapper.unmount()
  })
})

describe('NodeInlinePanel decision answers', () => {
  it('renders one card and one read-only answer for a request/response pair', async () => {
    apiMocks.getNode.mockResolvedValue(
      nodeDetail({
        conversation: [
          conversationEntry({
            id: 'req',
            timeline_seq: 1,
            kind: 'decision_request',
            card_id: 'dec-1',
            question: 'Ship this revision?'
          }),
          conversationEntry({
            id: 'ans',
            timeline_seq: 2,
            kind: 'decision_response',
            card_id: 'dec-1',
            selected_option: 'approve',
            text: 'approved by operator'
          })
        ]
      })
    )
    const wrapper = mountPanel()
    await flushPromises()

    // The actor stamps the same card_id on the answer, so only the request may render the card.
    expect(wrapper.findAll('[data-testid="inline-decision-dec-1"]')).toHaveLength(1)
    const answers = wrapper.findAll('[data-testid="inline-conversation-decision-response"]')
    expect(answers).toHaveLength(1)
    expect(answers[0].text()).toContain('approve')

    const html = wrapper.html()
    expect(html.indexOf('Ship this revision?')).toBeLessThan(html.indexOf('approve'))
    expect(html.match(/inline-decision-dec-1/g)?.length).toBe(1)
    wrapper.unmount()
  })
})

describe('NodeInlinePanel checkpoint diary groups', () => {
  it('exposes recorded decisions and test evidence per checkpoint', async () => {
    apiMocks.getNode.mockResolvedValue(
      nodeDetail({
        checkpoints: [
          {
            seq: 1,
            epoch: 1,
            branch: 'sofa/run-1/worker.a',
            initial_sha: 'aaaa111',
            final_sha: 'bbbb222',
            status: 'COMPLETE',
            diary: {
              completed: ['wired the panel'],
              decisions: ['kept the bounded window'],
              test_evidence: ['vitest 12/12 green'],
              next_steps: ['wire the canvas']
            }
          }
        ]
      })
    )
    const wrapper = mountPanel()
    await flushPromises()

    expect(wrapper.find('[data-testid="diary-completed"]').text()).toContain('wired the panel')
    expect(wrapper.find('[data-testid="diary-decisions"]').text()).toContain(
      'kept the bounded window'
    )
    expect(wrapper.find('[data-testid="diary-test-evidence"]').text()).toContain(
      'vitest 12/12 green'
    )
    expect(wrapper.find('[data-testid="diary-next-steps"]').text()).toContain('wire the canvas')
    wrapper.unmount()
  })
})

describe('NodeInlinePanel load errors', () => {
  it('keeps a log failure when the node detail succeeds afterwards', async () => {
    apiMocks.apiRequest.mockRejectedValue(new Error('logs exploded'))
    const wrapper = mountPanel()
    await flushPromises()

    expect(wrapper.find('[data-testid="inline-log-error"]').text()).toContain('logs exploded')
    expect(wrapper.find('[data-testid="inline-detail-error"]').exists()).toBe(false)
    expect(wrapper.html()).toContain('hello')
    wrapper.unmount()
  })

  it('keeps a detail failure when the logs succeed afterwards', async () => {
    apiMocks.getNode.mockRejectedValue(new Error('detail exploded'))
    const wrapper = mountPanel()
    await flushPromises()

    expect(wrapper.find('[data-testid="inline-detail-error"]').text()).toContain('detail exploded')
    expect(wrapper.find('[data-testid="inline-log-error"]').exists()).toBe(false)
    expect(wrapper.findAll('.log-message')).toHaveLength(2)
    wrapper.unmount()
  })

  it('clears the log error when a full-archive retry succeeds', async () => {
    apiMocks.apiRequest.mockResolvedValueOnce(logsResponse([logEvent(1)], true))
    apiMocks.apiRequest.mockRejectedValueOnce(new Error('archive failed'))
    const wrapper = mountPanel()
    await flushPromises()

    await wrapper.find('[data-testid="log-load-all"]').trigger('click')
    await flushPromises()
    expect(wrapper.find('[data-testid="inline-log-error"]').text()).toContain('archive failed')

    apiMocks.apiRequest.mockResolvedValueOnce(
      logsResponse([logEvent(1), logEvent(2), logEvent(3)])
    )
    await wrapper.find('[data-testid="log-load-all"]').trigger('click')
    await flushPromises()

    expect(wrapper.find('[data-testid="inline-log-error"]').exists()).toBe(false)
    expect(wrapper.findAll('.log-message')).toHaveLength(3)
    wrapper.unmount()
  })
})

describe('NodeInlinePanel board refresh debounce', () => {
  it('waits a full 150ms after the last event of a burst', async () => {
    const wrapper = mountPanel({ liveLogs: [] })
    await flushPromises()

    vi.useFakeTimers()
    try {
      await wrapper.setProps({
        liveLogs: [logEvent(11, { kind: 'human_interjection', text: 'first' })]
      })
      await nextTick()
      await vi.advanceTimersByTimeAsync(100)
      await wrapper.setProps({
        liveLogs: [
          logEvent(11, { kind: 'human_interjection', text: 'first' }),
          logEvent(12, { kind: 'human_interjection', text: 'second' })
        ]
      })
      await nextTick()
      await vi.advanceTimersByTimeAsync(100)
      // 200ms after the first event: a throttle armed by the first event would already have fired.
      expect(apiMocks.getNode).toHaveBeenCalledTimes(1)

      await vi.advanceTimersByTimeAsync(60)
      expect(apiMocks.getNode).toHaveBeenCalledTimes(2)
      expect(apiMocks.getNode).toHaveBeenLastCalledWith('run-1', 'worker.a', {
        projection: 'board'
      })
    } finally {
      vi.useRealTimers()
    }
    wrapper.unmount()
  })

  it('cancels a pending refresh when the selection changes', async () => {
    const interjection = logEvent(13, { kind: 'human_interjection', text: 'switch now' })
    apiMocks.apiRequest.mockResolvedValueOnce(logsResponse([]))
    const wrapper = mountPanel({ liveLogs: [] })
    await flushPromises()

    vi.useFakeTimers()
    try {
      // The frame arms a timer for worker.a.
      await wrapper.setProps({ liveLogs: [interjection] })
      await nextTick()

      // The new selection's archive already contains the frame, so it is consumed as archived and
      // cannot arm a second timer: any board read from here on would be the stale one.
      apiMocks.apiRequest.mockResolvedValueOnce(logsResponse([interjection]))
      await wrapper.setProps({ nodeAddr: 'worker.b' })
      await nextTick()
      await vi.advanceTimersByTimeAsync(400)

      const boardCalls = apiMocks.getNode.mock.calls.filter(
        (call) => (call[2] as { projection?: string } | undefined)?.projection === 'board'
      )
      expect(boardCalls).toHaveLength(0)
    } finally {
      vi.useRealTimers()
    }
    wrapper.unmount()
  })
})

describe('NodeInlinePanel stale log responses', () => {
  it('ignores a late tail response for the previous node', async () => {
    const stale = deferred<Response>()
    apiMocks.apiRequest.mockReturnValueOnce(stale.promise)
    apiMocks.apiRequest.mockResolvedValueOnce(logsResponse([logEvent(4)]))

    const wrapper = mountPanel()
    await flushPromises()
    await wrapper.setProps({ nodeAddr: 'worker.b' })
    await flushPromises()

    stale.resolve(logsResponse([logEvent(1, { text: 'stale worker a line' })]))
    await flushPromises()

    const texts = wrapper.findAll('.log-message').map((node) => node.text())
    expect(texts).toContain('history 4')
    expect(texts).not.toContain('stale worker a line')
    wrapper.unmount()
  })

  it('ignores a late full-archive response for the previous node', async () => {
    apiMocks.apiRequest.mockResolvedValueOnce(logsResponse([logEvent(1)], true))
    const stale = deferred<Response>()
    apiMocks.apiRequest.mockReturnValueOnce(stale.promise)
    apiMocks.apiRequest.mockResolvedValueOnce(logsResponse([logEvent(5)]))

    const wrapper = mountPanel()
    await flushPromises()
    await wrapper.find('[data-testid="log-load-all"]').trigger('click')
    await flushPromises()
    await wrapper.setProps({ nodeAddr: 'worker.b' })
    await flushPromises()

    stale.resolve(logsResponse([logEvent(1, { text: 'stale archive line' })]))
    await flushPromises()

    const texts = wrapper.findAll('.log-message').map((node) => node.text())
    expect(texts).toContain('history 5')
    expect(texts).not.toContain('stale archive line')
    wrapper.unmount()
  })
})

describe('NodeInlinePanel artifact previews', () => {
  function artifact(id: string, relPath: string) {
    return {
      id,
      name: relPath,
      type: 'file',
      rel_path: relPath,
      container_path: `/workspace/${relPath}`,
      blob_key: `blob-${id}`,
      sha256: 'deadbeef',
      size_bytes: 12
    }
  }

  it('routes html, text and link artifacts into the teleported modal', async () => {
    apiMocks.apiRequest.mockImplementation(async (url: string) => {
      if (String(url).includes('/logs')) return logsResponse([logEvent(1)])
      return {
        body: null,
        headers: { get: () => null },
        text: async () => 'preview body text'
      } as unknown as Response
    })
    apiMocks.getNode.mockResolvedValue(
      nodeDetail({
        artifacts: [
          artifact('a-html', 'report.html'),
          artifact('a-text', 'notes.md'),
          artifact('a-link', 'bundle.zip')
        ]
      })
    )

    const wrapper = mountPanel()
    await flushPromises()
    expect(wrapper.findAll('.artifact-item')).toHaveLength(3)

    // The modal is teleported to `body`, so it is queried there rather than through the wrapper.
    async function openAndClose(itemIndex: number) {
      await wrapper.findAll('.artifact-item')[itemIndex].find('button').trigger('click')
      await flushPromises()
      const open = document.body.querySelector('[data-testid="artifact-preview-modal"]')
      expect(open).not.toBeNull()
      return open as HTMLElement
    }

    async function closeModal() {
      const button = document.body.querySelector(
        '[data-testid="artifact-preview-close"]'
      ) as HTMLButtonElement | null
      expect(button).not.toBeNull()
      button?.click()
      await nextTick()
    }

    const htmlModal = await openAndClose(0)
    const frame = htmlModal.querySelector('iframe.sandbox-frame') as HTMLIFrameElement | null
    expect(frame).not.toBeNull()
    // Untrusted agent HTML runs only in a null-origin sandbox inside the body-level modal.
    expect(frame?.getAttribute('sandbox')).toBe('allow-scripts')
    expect(frame?.getAttribute('sandbox')).not.toContain('allow-same-origin')
    await closeModal()

    const textModal = await openAndClose(1)
    expect(textModal.querySelector('[data-testid="artifact-text-preview"]')).not.toBeNull()
    await closeModal()

    const linkModal = await openAndClose(2)
    expect(linkModal.querySelector('[data-testid="artifact-link-actions"]')).not.toBeNull()
    await closeModal()
    expect(document.body.querySelector('[data-testid="artifact-preview-modal"]')).toBeNull()

    wrapper.unmount()
  })
})

describe('NodeInlinePanel layout contract (issue #17)', () => {
  it('makes each tab body the only vertical scroller inside the panel', async () => {
    const wrapper = mountPanel()
    await flushPromises()

    expect(wrapper.find('[data-testid="inline-panel-diary"]').classes()).toContain('custom-scroll')
    expect(wrapper.find('[data-testid="inline-panel-actions"]').classes()).toContain(
      'custom-scroll'
    )
    expect(wrapper.find('[data-testid="inline-panel-logs"]').classes()).toContain(
      'inline-panel-logs-body'
    )
    wrapper.unmount()
  })

  it('keeps every tab mounted (v-show) and the interject form always in the DOM', async () => {
    const wrapper = mountPanel()
    await flushPromises()

    const actions = wrapper.find('[data-testid="inline-panel-actions"]')
    expect(actions.exists()).toBe(true)
    const form = wrapper.find('form.interject-form')
    expect(form.exists()).toBe(true)
    expect(actions.element.contains(form.element)).toBe(true)

    await wrapper.find('[data-testid="inline-tab-logs"]').trigger('click')
    await nextTick()
    // Switching tabs must not unmount the form or its confirmation switch.
    expect(wrapper.find('[data-testid="inline-wait-for-confirmation"]').exists()).toBe(true)
    expect(wrapper.find('form.interject-form').exists()).toBe(true)
    wrapper.unmount()
  })

  it('renders the decision_response answer together with its annotation', async () => {
    apiMocks.getNode.mockResolvedValue(
      nodeDetail({
        conversation: [
          conversationEntry({
            id: 'response-1',
            timeline_seq: 1,
            kind: 'decision_response',
            card_id: 'dec-1',
            selected_option: 'rework',
            text: 'needs another test'
          })
        ]
      })
    )
    const wrapper = mountPanel()
    await flushPromises()

    const bubble = wrapper.find('[data-testid="inline-conversation-decision-response"]')
    expect(bubble.exists()).toBe(true)
    expect(bubble.text()).toContain('rework')
    expect(bubble.text()).toContain('needs another test')
    wrapper.unmount()
  })

  it('never drops the annotation when it repeats the selected option', async () => {
    apiMocks.getNode.mockResolvedValue(
      nodeDetail({
        conversation: [
          conversationEntry({
            id: 'response-2',
            timeline_seq: 1,
            kind: 'decision_response',
            card_id: 'dec-1',
            selected_option: 'approve',
            text: 'approve'
          })
        ]
      })
    )
    const wrapper = mountPanel()
    await flushPromises()

    const bubble = wrapper.find('[data-testid="inline-conversation-decision-response"]')
    expect(bubble.text()).toContain('approve')
    expect(bubble.text()).not.toContain('approve — approve')
    wrapper.unmount()
  })

  it('re-reads the board projection on refreshSeq without re-fetching logs', async () => {
    const wrapper = mountPanel()
    await flushPromises()
    expect(apiMocks.getNode).toHaveBeenCalledTimes(1)
    expect(apiMocks.apiRequest).toHaveBeenCalledTimes(1)

    vi.useFakeTimers()
    try {
      await wrapper.setProps({ refreshSeq: 1 })
      await vi.advanceTimersByTimeAsync(200)
    } finally {
      vi.useRealTimers()
    }
    await flushPromises()

    expect(apiMocks.getNode).toHaveBeenCalledTimes(2)
    expect(apiMocks.getNode).toHaveBeenLastCalledWith('run-1', 'worker.a', {
      projection: 'board'
    })
    expect(apiMocks.apiRequest).toHaveBeenCalledTimes(1)
    wrapper.unmount()
  })

  it('scrolls the board stream to the bottom on refreshSeq only when already pinned', async () => {
    const wrapper = mountPanel()
    await flushPromises()
    await wrapper.find('[data-testid="inline-tab-actions"]').trigger('click')

    const stream = wrapper.find('[data-testid="inline-board-stream"]').element as HTMLElement
    Object.defineProperty(stream, 'scrollHeight', { value: 1000, configurable: true })
    Object.defineProperty(stream, 'clientHeight', { value: 200, configurable: true })

    stream.scrollTop = 800
    vi.useFakeTimers()
    try {
      await wrapper.setProps({ refreshSeq: 1 })
      await vi.advanceTimersByTimeAsync(200)
    } finally {
      vi.useRealTimers()
    }
    await flushPromises()
    expect(stream.scrollTop).toBeGreaterThanOrEqual(800)

    // A reader who scrolled up must never be yanked back to the tail.
    stream.scrollTop = 100
    vi.useFakeTimers()
    try {
      await wrapper.setProps({ refreshSeq: 2 })
      await vi.advanceTimersByTimeAsync(200)
    } finally {
      vi.useRealTimers()
    }
    await flushPromises()
    expect(stream.scrollTop).toBe(100)
    wrapper.unmount()
  })
})

const panelSource =
  (Object.values(
    import.meta.glob('./NodeInlinePanel.vue', { query: '?raw', import: 'default', eager: true }) as Record<
      string,
      string
    >
  )[0] ?? '')

// Probe standing in for the real table so the fullscreen call site's props can be asserted without
// reaching into teleported DOM.
const LogTableProbe = defineComponent({
  name: 'LogTable',
  props: {
    lines: { type: Array, default: () => [] },
    active: { type: Boolean, default: true },
    compact: { type: Boolean, default: false },
    windowSize: { type: Number, default: 300 }
  },
  setup(props) {
    return () =>
      h('div', {
        class: 'log-table-probe',
        'data-active': String(props.active),
        'data-compact': String(props.compact)
      })
  }
})

describe('NodeInlinePanel ring buffer (issue #17b)', () => {
  it('keeps ingesting frames after the 2000-frame live bucket starts splicing', async () => {
    const wrapper = mountPanel({ liveLogs: [] })
    await flushPromises()

    const bucket: LogEvent[] = []
    const push = (event: LogEvent) => {
      bucket.push(event)
      if (bucket.length > 2000) bucket.splice(0, bucket.length - 2000)
    }

    for (let index = 1; index <= 2000; index += 1) {
      push(logEvent(index, { text: `frame ${index}` }))
    }
    await wrapper.setProps({ liveLogs: bucket.slice(), liveLogsRevision: 1 })
    await nextTick()

    for (let index = 2001; index <= 2100; index += 1) {
      push(logEvent(index, { text: `frame ${index}` }))
      await wrapper.setProps({ liveLogs: bucket.slice(), liveLogsRevision: index })
      await nextTick()
    }
    await flushPromises()

    const messages = wrapper.findAll('[data-testid="log-message"]').map((node) => node.text())
    expect(messages).toContain('frame 2001')
    expect(messages).toContain('frame 2050')
    expect(messages).toContain('frame 2100')
    expect(apiMocks.apiRequest).toHaveBeenCalledTimes(1)
    wrapper.unmount()
  }, 60000)
})

describe('NodeInlinePanel compact terminal wiring (issue #17b)', () => {
  it('drops the legacy logs toolbar and feeds a compact inline table', async () => {
    // The embedded table's `active` flag only holds while Logs is the visible tab.
    apiMocks.getNode.mockResolvedValue(nodeDetail({ status: 'RUNNING', decision_cards: [] }))
    const wrapper = mountPanel()
    await flushPromises()

    expect(wrapper.find('.logs-toolbar').exists()).toBe(false)
    const inline = wrapper.findAllComponents(LogTable)
    expect(inline.length).toBe(1)
    expect(inline[0].props('compact')).toBe(true)
    expect(inline[0].props('active')).toBe(true)
    wrapper.unmount()
  })

  it('never unmounts the fullscreen button while the Logs tab is active', async () => {
    const wrapper = mountPanel()
    await flushPromises()

    expect(wrapper.find('[data-testid="log-fullscreen"]').exists()).toBe(true)
    await wrapper.find('[data-testid="inline-tab-diary"]').trigger('click')
    await nextTick()
    expect(wrapper.find('[data-testid="log-fullscreen"]').exists()).toBe(true)
    await wrapper.find('[data-testid="inline-tab-logs"]').trigger('click')
    await nextTick()
    expect(wrapper.find('[data-testid="log-fullscreen"]').exists()).toBe(true)
    wrapper.unmount()
  })

  it('keeps all three tab bodies mounted and only toggles their display', async () => {
    apiMocks.getNode.mockResolvedValue(nodeDetail({ status: 'RUNNING', decision_cards: [] }))
    const wrapper = mountPanel()
    await flushPromises()

    const logs = wrapper.find('[data-testid="inline-panel-logs"]')
    const diary = wrapper.find('[data-testid="inline-panel-diary"]')
    const actions = wrapper.find('[data-testid="inline-panel-actions"]')
    expect(logs.exists()).toBe(true)
    expect(diary.exists()).toBe(true)
    expect(actions.exists()).toBe(true)

    const displayOf = (selector: string) =>
      (wrapper.find(selector).element as HTMLElement).style.display
    expect(displayOf('[data-testid="inline-panel-logs"]')).not.toBe('none')
    expect(displayOf('[data-testid="inline-panel-diary"]')).toBe('none')

    await wrapper.find('[data-testid="inline-tab-diary"]').trigger('click')
    await nextTick()
    expect(displayOf('[data-testid="inline-panel-logs"]')).toBe('none')
    expect(displayOf('[data-testid="inline-panel-diary"]')).not.toBe('none')
    wrapper.unmount()
  })

  it('activates the fullscreen table in non-compact mode and pauses the inline one', async () => {
    apiMocks.getNode.mockResolvedValue(nodeDetail({ status: 'RUNNING', decision_cards: [] }))
    const wrapper = mount(NodeInlinePanel, {
      props: { runId: 'run-1', nodeAddr: 'worker.a' },
      global: { stubs: { LogTable: LogTableProbe } }
    })
    await flushPromises()

    const inlineProbe = wrapper.find('[data-testid="inline-panel-logs"] .log-table-probe')
    expect(inlineProbe.exists()).toBe(true)
    expect(inlineProbe.attributes('data-active')).toBe('true')
    expect(inlineProbe.attributes('data-compact')).toBe('true')

    await wrapper.find('[data-testid="log-fullscreen"]').trigger('click')
    await nextTick()

    const modalProbe = document.body.querySelector(
      '[data-testid="log-fullscreen-modal"] .log-table-probe'
    )
    expect(modalProbe).not.toBeNull()
    expect(modalProbe?.getAttribute('data-active')).toBe('true')
    expect(modalProbe?.getAttribute('data-compact')).toBe('false')
    expect(wrapper.find('[data-testid="inline-panel-logs"] .log-table-probe').attributes('data-active')).toBe('false')

    const close = document.body.querySelector('[data-testid="log-fullscreen-close"]') as HTMLButtonElement | null
    close?.click()
    await nextTick()
    wrapper.unmount()
  })

  it('ships no legacy toolbar or deep .log-table display override', () => {
    expect(panelSource).not.toContain('logs-toolbar')
    expect(panelSource).not.toMatch(/:deep\(\.log-table\)\s*\{[^}]*display\s*:/)
  })
})

describe('NodeInlinePanel config tab surfacing', () => {
  const workerDetail = () =>
    nodeDetail({
      worker_session: {
        configured: true,
        model: 'gpt-5',
        harness: 'harness.copilot',
        sandbox: 'sandbox.work'
      },
      worker_config: {
        source: 'dispatch',
        model: 'gpt-5',
        harness: { address: 'harness.copilot' },
        sandbox: { address: 'sandbox.work' }
      }
    })

  it('renders compact model, harness and sandbox chips', async () => {
    apiMocks.getNode.mockResolvedValue(workerDetail())
    const wrapper = mountPanel()
    await flushPromises()

    const chips = wrapper.find('[data-testid="inline-config-chips"]')
    expect(chips.exists()).toBe(true)
    expect(wrapper.find('[data-testid="inline-chip-model"]').text()).toContain('gpt-5')
    expect(wrapper.find('[data-testid="inline-chip-harness"]').text()).toContain(
      'harness.copilot'
    )
    expect(wrapper.find('[data-testid="inline-chip-sandbox"]').text()).toContain('sandbox.work')

    const chip = wrapper.find('[data-testid="inline-chip-model"]').element as HTMLElement
    expect(chip.style.flex || getComputedStyle(chip).flex).toContain('0 0 auto')
    wrapper.unmount()
  })

  it('switches to the Config tab when a chip is clicked', async () => {
    apiMocks.getNode.mockResolvedValue(workerDetail())
    const wrapper = mountPanel()
    await flushPromises()

    await wrapper.find('[data-testid="inline-chip-harness"]').trigger('click')
    await nextTick()

    expect(wrapper.find('[data-testid="inline-tab-config"]').attributes('aria-selected')).toBe(
      'true'
    )
    const panel = wrapper.find('[data-testid="inline-panel-config"]')
    expect(panel.exists()).toBe(true)
    expect((panel.element as HTMLElement).style.display).toBe('')
    expect(wrapper.find('[data-testid="config-source-dispatch"]').exists()).toBe(true)
    wrapper.unmount()
  })

  it('keeps four v-show panels and defaults to Logs when the node is not waiting', async () => {
    apiMocks.getNode.mockResolvedValue(
      nodeDetail({ status: 'RUNNING', decision_cards: [] })
    )
    const wrapper = mountPanel()
    await flushPromises()

    const selectors = [
      '[data-testid="inline-panel-logs"]',
      '[data-testid="inline-panel-config"]',
      '[data-testid="inline-panel-diary"]',
      '[data-testid="inline-panel-actions"]'
    ]
    for (const selector of selectors) expect(wrapper.find(selector).exists()).toBe(true)

    const displayOf = (selector: string) =>
      (wrapper.find(selector).element as HTMLElement).style.display
    expect(wrapper.find('[data-testid="inline-tab-logs"]').attributes('aria-selected')).toBe('true')
    expect(displayOf(selectors[0])).not.toBe('none')
    expect(displayOf(selectors[1])).toBe('none')
    expect(displayOf(selectors[2])).toBe('none')
    expect(displayOf(selectors[3])).toBe('none')

    expect(apiMocks.getNodeHCL).not.toHaveBeenCalled()
    expect(listDecisions).not.toHaveBeenCalled()
    wrapper.unmount()
  })
})

describe('NodeInlinePanel waiting-human default tab (issue #19)', () => {
  function panelDisplay(wrapper: ReturnType<typeof mountPanel>, selector: string) {
    return (wrapper.find(selector).element as HTMLElement).style.display
  }

  function selectedTabIds(wrapper: ReturnType<typeof mountPanel>) {
    return wrapper
      .findAll('[role="tab"][aria-selected="true"]')
      .map((tab) => tab.attributes('data-testid'))
  }

  it('opens on Actions and badges the pending count for a WAITING_HUMAN node', async () => {
    apiMocks.getNode.mockResolvedValue(nodeDetail())

    const wrapper = mountPanel()
    await flushPromises()

    expect(wrapper.find('[data-testid="inline-tab-actions"]').attributes('aria-selected')).toBe(
      'true'
    )
    expect(selectedTabIds(wrapper)).toEqual(['inline-tab-actions'])
    expect(panelDisplay(wrapper, '[data-testid="inline-panel-actions"]')).not.toBe('none')
    expect(panelDisplay(wrapper, '[data-testid="inline-panel-logs"]')).toBe('none')

    const badge = wrapper.find('[data-testid="inline-actions-badge"]')
    expect(badge.exists()).toBe(true)
    expect(badge.text()).toBe('1')
    wrapper.unmount()
  })

  it('opens on Actions for a RUNNING node carrying a RunActor-owned trap card', async () => {
    // Issue #18 projects merge-host / closed-PR trap gates into `detail.decision_cards`; the node
    // itself is not parked in WAITING_HUMAN, so only the pending card can select the tab.
    apiMocks.getNode.mockResolvedValue(
      nodeDetail({
        status: 'RUNNING',
        summary: {
          address: 'worker.a',
          canonical_address: 'worker.a',
          kind: 'worker',
          status: 'RUNNING',
          current_epoch: 2
        },
        decision_cards: [
          decisionCard({
            card_id: 'trap-1',
            kind: 'trap_human',
            trap_type: 'human',
            trap_name: 'release_gate',
            question: 'Approve the release?'
          })
        ]
      })
    )

    const wrapper = mountPanel()
    await flushPromises()

    expect(wrapper.find('[data-testid="inline-tab-actions"]').attributes('aria-selected')).toBe(
      'true'
    )
    expect(wrapper.find('[data-testid="inline-actions-badge"]').text()).toBe('1')
    wrapper.unmount()
  })

  it('counts only PENDING cards in the badge', async () => {
    apiMocks.getNode.mockResolvedValue(
      nodeDetail({
        decision_cards: [
          decisionCard({ card_id: 'dec-1' }),
          decisionCard({ card_id: 'dec-2', kind: 'trap_human' }),
          decisionCard({ card_id: 'dec-3', status: 'ANSWERED', selected_option: 'approve' }),
          decisionCard({ card_id: 'dec-4', status: 'INVALIDATED', invalidated_reason: 'rerun' })
        ]
      })
    )

    const wrapper = mountPanel()
    await flushPromises()

    expect(wrapper.find('[data-testid="inline-actions-badge"]').text()).toBe('2')
    wrapper.unmount()
  })

  it('keeps Logs and renders no badge when the node is not waiting', async () => {
    apiMocks.getNode.mockResolvedValue(
      nodeDetail({
        status: 'SUCCEEDED',
        decision_cards: [
          decisionCard({ card_id: 'dec-1', status: 'ANSWERED', selected_option: 'approve' })
        ]
      })
    )

    const wrapper = mountPanel()
    await flushPromises()

    expect(wrapper.find('[data-testid="inline-tab-logs"]').attributes('aria-selected')).toBe('true')
    expect(panelDisplay(wrapper, '[data-testid="inline-panel-logs"]')).not.toBe('none')
    expect(wrapper.find('[data-testid="inline-actions-badge"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('lets an explicit tab choice survive a refresh that is still waiting', async () => {
    apiMocks.getNode.mockResolvedValue(nodeDetail())

    const wrapper = mountPanel()
    await flushPromises()
    expect(wrapper.find('[data-testid="inline-tab-actions"]').attributes('aria-selected')).toBe(
      'true'
    )

    await wrapper.find('[data-testid="inline-tab-logs"]').trigger('click')
    await nextTick()
    await wrapper.find('[data-testid="inline-refresh"]').trigger('click')
    await flushPromises()

    expect(wrapper.find('[data-testid="inline-tab-logs"]').attributes('aria-selected')).toBe('true')
    expect(wrapper.find('[data-testid="inline-tab-actions"]').attributes('aria-selected')).toBe(
      'false'
    )
    // The count keeps reporting the still-pending question even while Logs is shown.
    expect(wrapper.find('[data-testid="inline-actions-badge"]').text()).toBe('1')
    wrapper.unmount()
  })

  it('re-arms the default when a different node is selected', async () => {
    apiMocks.getNode.mockResolvedValue(nodeDetail({ status: 'SUCCEEDED', decision_cards: [] }))

    const wrapper = mountPanel()
    await flushPromises()
    await wrapper.find('[data-testid="inline-tab-diary"]').trigger('click')
    await nextTick()
    expect(wrapper.find('[data-testid="inline-tab-diary"]').attributes('aria-selected')).toBe('true')

    apiMocks.getNode.mockResolvedValue(nodeDetail({ node_addr: 'worker.b' }))
    await wrapper.setProps({ nodeAddr: 'worker.b' })
    await flushPromises()

    expect(wrapper.find('[data-testid="inline-tab-actions"]').attributes('aria-selected')).toBe(
      'true'
    )
    expect(wrapper.find('[data-testid="inline-actions-badge"]').text()).toBe('1')
    wrapper.unmount()
  })

  it('still allows free switching between every tab after the default', async () => {
    apiMocks.getNode.mockResolvedValue(nodeDetail())

    const wrapper = mountPanel()
    await flushPromises()

    await wrapper.find('[data-testid="inline-tab-diary"]').trigger('click')
    await nextTick()
    expect(wrapper.find('[data-testid="inline-tab-diary"]').attributes('aria-selected')).toBe('true')
    expect(panelDisplay(wrapper, '[data-testid="inline-panel-diary"]')).not.toBe('none')

    await wrapper.find('[data-testid="inline-tab-config"]').trigger('click')
    await nextTick()
    expect(wrapper.find('[data-testid="inline-tab-config"]').attributes('aria-selected')).toBe(
      'true'
    )

    await wrapper.find('[data-testid="inline-tab-actions"]').trigger('click')
    await nextTick()
    expect(wrapper.find('[data-testid="inline-tab-actions"]').attributes('aria-selected')).toBe(
      'true'
    )
    expect(panelDisplay(wrapper, '[data-testid="inline-panel-actions"]')).not.toBe('none')
    wrapper.unmount()
  })

  it('keeps the board open after the operator answers the pending card', async () => {
    apiMocks.getNode.mockResolvedValueOnce(nodeDetail())
    apiMocks.getNode.mockResolvedValue(
      nodeDetail({
        status: 'RUNNING',
        decision_cards: [decisionCard({ status: 'ANSWERED', selected_option: 'approve' })]
      })
    )
    const response = {
      accepted: true,
      auto_resumed: true,
      status: 'QUEUED_SLOT',
      epoch: 2
    }
    apiMocks.respondDecision.mockResolvedValue(response)

    const wrapper = mountPanel()
    await flushPromises()
    expect(wrapper.find('[data-testid="inline-tab-actions"]').attributes('aria-selected')).toBe(
      'true'
    )

    const item = wrapper.findAllComponents(DecisionCardItem)[0]
    item.vm.$emit('respond', 'dec-1', { selected_option: 'approve' })
    await flushPromises()

    expect(apiMocks.respondDecision).toHaveBeenCalledWith('dec-1', {
      selected_option: 'approve'
    })
    expect(wrapper.emitted('decision-answered')).toEqual([
      [{ nodeAddr: 'worker.a', response }]
    ])
    // Answering is an operator interaction with the board: the resumed node must not yank Logs
    // into view underneath the click that just answered the question.
    expect(wrapper.find('[data-testid="inline-tab-actions"]').attributes('aria-selected')).toBe(
      'true'
    )
    wrapper.unmount()
  })

  it('shows a rejected decision grant error, retains the draft and allows a corrected retry', async () => {
    apiMocks.getNode.mockResolvedValue(
      nodeDetail({
        decision_cards: [
          decisionCard({
            requested_writable_paths: ['docs/**'],
            recommended: 'approve'
          })
        ]
      })
    )
    apiMocks.respondDecision.mockRejectedValueOnce(new Error('Use a workspace-relative path'))
    apiMocks.respondDecision.mockResolvedValueOnce({
      accepted: true,
      auto_resumed: true,
      status: 'QUEUED_SLOT',
      epoch: 2
    })

    const wrapper = mountPanel()
    await flushPromises()

    const customInput = wrapper.find('[data-testid="writable-path-custom-dec-1"]')
    await customInput.setValue('/etc/passwd')
    await wrapper.find('[data-testid="submit-decision-dec-1"]').trigger('click')
    await flushPromises()

    const error = wrapper.find('[data-testid="inline-decision-error-dec-1"]')
    expect(error.exists()).toBe(true)
    expect(error.text()).toContain('Use a workspace-relative path')
    expect(
      (wrapper.find('[data-testid="writable-path-custom-dec-1"]').element as HTMLTextAreaElement)
        .value
    ).toBe('/etc/passwd')
    expect(wrapper.find('[data-testid="submit-decision-dec-1"]').exists()).toBe(true)

    await wrapper.find('[data-testid="writable-path-custom-dec-1"]').setValue('config/**')
    await wrapper.find('[data-testid="submit-decision-dec-1"]').trigger('click')
    await flushPromises()

    expect(apiMocks.respondDecision).toHaveBeenCalledTimes(2)
    expect(apiMocks.respondDecision).toHaveBeenLastCalledWith('dec-1', {
      run_id: 'run-1',
      node_addr: 'worker.a',
      selected_option: 'approve',
      answer_text: '',
      grant_writable_paths: ['docs/**', 'config/**']
    })
    expect(wrapper.find('[data-testid="inline-decision-error-dec-1"]').exists()).toBe(false)
    wrapper.unmount()
  })
})

// Issue #41: a manual Refresh replaces every rendered row (fresh keys) while the tail signature can
// stay identical, so the embedded table must be told to re-pin its active follower explicitly.
describe('NodeInlinePanel log refresh pinning (issue #41)', () => {
  it('re-pins the embedded viewer to the newest row after a manual Refresh', async () => {
    apiMocks.getNode.mockResolvedValue(nodeDetail({ status: 'RUNNING', decision_cards: [] }))
    const wrapper = mountPanel()
    await flushPromises()

    const viewer = wrapper.find('[data-testid="node-log-viewer"]').element as HTMLElement
    Object.defineProperty(viewer, 'scrollHeight', { value: 1000, configurable: true })
    Object.defineProperty(viewer, 'clientHeight', { value: 100, configurable: true })
    viewer.scrollTop = 1000
    await wrapper.find('[data-testid="node-log-viewer"]').trigger('scroll')
    expect(wrapper.find('[data-testid="log-jump-latest"]').exists()).toBe(false)

    // The replacement remounts the rows and drops the offset to the top before a follow frame ran.
    // The refreshed payload is byte-identical, so the tail signature cannot reveal the replacement.
    viewer.scrollTop = 0
    await wrapper.find('[data-testid="inline-refresh"]').trigger('click')
    await flushPromises()
    await nextTick()
    await new Promise((resolve) => setTimeout(resolve, 20))

    expect(viewer.scrollTop).toBe(1000)
    expect(wrapper.find('[data-testid="log-jump-latest"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('passes the full-replacement revision to both embedded and fullscreen tables', () => {
    expect(panelSource).toContain(':revision="logRevision"')
  })
})
