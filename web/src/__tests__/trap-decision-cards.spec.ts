import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { mount, flushPromises } from '@vue/test-utils'
import DecisionCardItem from '../components/DecisionCardItem.vue'
import NodeInspectorDrawer from '../components/NodeInspectorDrawer.vue'
import ArtifactSandboxPreview from '../components/ArtifactSandboxPreview.vue'
import ArtifactTextPreview from '../components/ArtifactTextPreview.vue'
import type {
  DecisionCard,
  NodeDetailResponse,
  PublishedArtifact,
  RunAfterStepRecord
} from '../api/types'

const apiMocks = vi.hoisted(() => ({
  getNode: vi.fn(),
  getNodeLogs: vi.fn(),
  postDiaryMessage: vi.fn(),
  rerunNode: vi.fn(),
  mintPreviewUrl: vi.fn(),
  apiRequest: vi.fn(),
  listDecisions: vi.fn(),
  respondDecision: vi.fn(),
  connectWS: vi.fn(() => ({ close: vi.fn() })),
  getApiToken: vi.fn(() => ''),
  setApiToken: vi.fn(),
  clearApiToken: vi.fn()
}))

vi.mock('../api/client', () => apiMocks)

function artifact(partial: Partial<PublishedArtifact> & { id: string }): PublishedArtifact {
  return {
    name: 'file.txt',
    type: 'file',
    rel_path: 'file.txt',
    container_path: '/workspace/file.txt',
    blob_key: partial.id,
    sha256: 'sha',
    size_bytes: 10,
    ...partial
  }
}

function trapHumanCard(overrides: Partial<DecisionCard> = {}): DecisionCard {
  return {
    card_id: 'dec-trap-1',
    run_id: 'run-1',
    node_addr: 'worker.a',
    epoch: 2,
    kind: 'trap_human',
    status: 'PENDING',
    question: 'Ship this revision?',
    commit_sha: 'sha-commit-1',
    trap_type: 'human',
    trap_name: 'review',
    trap_options: [
      { id: 'approve', label: 'Approve' },
      { id: 'rework', label: 'Rework', require_feedback: true }
    ],
    created_at: '2026-12-01T10:00:00Z',
    updated_at: '2026-12-01T10:00:00Z',
    ...overrides
  }
}

function trapPRClosedCard(overrides: Partial<DecisionCard> = {}): DecisionCard {
  return {
    card_id: 'dec-pr-1',
    run_id: 'run-1',
    node_addr: 'worker.a',
    epoch: 3,
    kind: 'trap_pr_closed',
    status: 'PENDING',
    question:
      'GitHub PR #42 was closed without being merged (https://github.com/acme/repo/pull/42): ' +
      'superseded. Continue with another rework round or abort the run?',
    context: 'upstream closed the PR',
    trap_type: 'github_pr',
    trap_name: 'gate',
    options: ['continue_rework', 'abort_run'],
    trap_options: [
      { id: 'continue_rework', label: 'Continue with another rework round' },
      { id: 'abort_run', label: 'Abort the run' }
    ],
    created_at: '2026-12-01T10:00:00Z',
    updated_at: '2026-12-01T10:00:00Z',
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
    artifacts: [],
    ...overrides
  }
}

function step(overrides: Partial<RunAfterStepRecord> = {}): RunAfterStepRecord {
  return {
    index: 0,
    address: 'action.tool.publish',
    kind: 'action',
    status: 'SUCCEEDED',
    ...overrides
  }
}

function resetMocks() {
  for (const mock of Object.values(apiMocks)) {
    if (typeof (mock as { mockReset?: () => void }).mockReset === 'function') {
      ;(mock as unknown as { mockReset: () => void }).mockReset()
    }
  }
  apiMocks.connectWS.mockImplementation(() => ({ close: vi.fn() }))
  apiMocks.getApiToken.mockReturnValue('')
  apiMocks.getNodeLogs.mockResolvedValue([])
  apiMocks.listDecisions.mockResolvedValue([])
  apiMocks.mintPreviewUrl.mockResolvedValue('/ticketed')
  apiMocks.apiRequest.mockResolvedValue('# summary')
}

function mountDrawer() {
  return mount(NodeInspectorDrawer, {
    props: { runId: 'run-1', nodeAddr: 'worker.a', liveLogs: [] }
  })
}

describe('DecisionCardItem trap_human options', () => {
  afterEach(() => vi.restoreAllMocks())

  it('renders every trap option with its answer id and label', () => {
    const wrapper = mount(DecisionCardItem, { props: { card: trapHumanCard() } })

    const approve = wrapper.find('[data-testid="trap-option-dec-trap-1-approve"]')
    const rework = wrapper.find('[data-testid="trap-option-dec-trap-1-rework"]')
    expect(approve.exists()).toBe(true)
    expect(rework.exists()).toBe(true)
    expect(approve.attributes('value')).toBe('approve')
    expect(rework.attributes('value')).toBe('rework')
    expect(wrapper.find('[data-testid="trap-option-label-dec-trap-1-approve"]').text()).toContain(
      'Approve'
    )
    expect(wrapper.find('[data-testid="trap-option-label-dec-trap-1-rework"]').text()).toContain(
      'Rework'
    )
  })

  it('submits the selected option id through the decision API payload', async () => {
    const wrapper = mount(DecisionCardItem, { props: { card: trapHumanCard() } })

    await wrapper.find('[data-testid="trap-option-dec-trap-1-approve"]').setValue()
    await wrapper.find('[data-testid="submit-decision-dec-trap-1"]').trigger('click')

    const emitted = wrapper.emitted('respond')
    expect(emitted).toBeTruthy()
    expect(emitted![0]).toEqual([
      'dec-trap-1',
      {
        run_id: 'run-1',
        node_addr: 'worker.a',
        selected_option: 'approve',
        answer_text: ''
      }
    ])
  })

  it('disables submit and shows the required hint while the gated feedback is blank', async () => {
    const wrapper = mount(DecisionCardItem, { props: { card: trapHumanCard() } })

    await wrapper.find('[data-testid="trap-option-dec-trap-1-rework"]').setValue()
    const submit = wrapper.find('[data-testid="submit-decision-dec-trap-1"]')
    expect(submit.attributes('disabled')).toBeDefined()
    expect(wrapper.find('[data-testid="feedback-required-dec-trap-1"]').exists()).toBe(true)
    expect(wrapper.emitted('respond')).toBeFalsy()

    await wrapper.find('[data-testid="feedback-dec-trap-1"]').setValue('needs another pass')
    expect(submit.attributes('disabled')).toBeUndefined()
    expect(wrapper.find('[data-testid="feedback-required-dec-trap-1"]').exists()).toBe(false)

    await submit.trigger('click')
    expect(wrapper.emitted('respond')![0]).toEqual([
      'dec-trap-1',
      {
        run_id: 'run-1',
        node_addr: 'worker.a',
        selected_option: 'rework',
        answer_text: 'needs another pass'
      }
    ])
  })

  it('keeps the sandboxed HTML and safe text previews for bound artifacts', async () => {
    const wrapper = mount(DecisionCardItem, {
      props: {
        card: trapHumanCard({
          artifacts: [
            artifact({ id: 'art-html', name: 'report.html', rel_path: 'report.html' }),
            artifact({ id: 'art-md', name: 'summary.md', rel_path: 'summary.md' })
          ]
        })
      }
    })

    const buttons = wrapper.findAll('button')
    const htmlBtn = buttons.find((b) => b.text().includes('Preview Sandbox HTML'))
    const textBtn = buttons.find((b) => b.text().includes('Preview summary.md'))
    expect(htmlBtn).toBeTruthy()
    expect(textBtn).toBeTruthy()

    await htmlBtn!.trigger('click')
    expect(wrapper.findComponent(ArtifactSandboxPreview).exists()).toBe(true)

    await textBtn!.trigger('click')
    expect(wrapper.findComponent(ArtifactTextPreview).exists()).toBe(true)
  })
})

describe('DecisionCardItem trap_pr_closed', () => {
  afterEach(() => vi.restoreAllMocks())

  it('shows the closed PR context and link', () => {
    const wrapper = mount(DecisionCardItem, { props: { card: trapPRClosedCard() } })

    const banner = wrapper.find('[data-testid="pr-closed-card-dec-pr-1"]')
    expect(banner.exists()).toBe(true)
    expect(banner.text()).toContain('#42')
    const link = wrapper.find('[data-testid="pr-closed-link-dec-pr-1"]')
    expect(link.exists()).toBe(true)
    expect(link.attributes('href')).toBe('https://github.com/acme/repo/pull/42')
    expect(link.attributes('rel')).toContain('noopener')
  })

  it('sends continue_rework and abort_run through explicit actions', async () => {
    const wrapper = mount(DecisionCardItem, { props: { card: trapPRClosedCard() } })

    await wrapper.find('[data-testid="pr-action-dec-pr-1-continue_rework"]').trigger('click')
    expect(wrapper.emitted('respond')![0]).toEqual([
      'dec-pr-1',
      {
        run_id: 'run-1',
        node_addr: 'worker.a',
        selected_option: 'continue_rework',
        answer_text: ''
      }
    ])

    await wrapper.find('[data-testid="pr-action-dec-pr-1-abort_run"]').trigger('click')
    expect(wrapper.emitted('respond')![1]).toEqual([
      'dec-pr-1',
      {
        run_id: 'run-1',
        node_addr: 'worker.a',
        selected_option: 'abort_run',
        answer_text: ''
      }
    ])
  })
})

describe('NodeInspectorDrawer after-step progress', () => {
  beforeEach(resetMocks)
  afterEach(() => vi.restoreAllMocks())

  it('renders the after chain in order with statuses and polling/wait summaries', async () => {
    apiMocks.getNode.mockResolvedValue(
      nodeDetail({
        summary: {
          address: 'worker.a',
          canonical_address: 'worker.a',
          kind: 'worker',
          status: 'RUNNING',
          current_epoch: 2,
          after_steps: [
            step({ index: 0, address: 'action.tool.publish', kind: 'action', status: 'SUCCEEDED' }),
            step({
              index: 1,
              address: 'trap.human.review',
              kind: 'trap',
              status: 'WAITING_HUMAN',
              trap_type: 'human',
              trap_card_id: 'trap-human-abc-1-2'
            }),
            step({
              index: 2,
              address: 'trap.timer.bake',
              kind: 'trap',
              status: 'ARMED',
              trap_type: 'timer',
              deadline_at: new Date(Date.now() + 10 * 60_000).toISOString()
            })
          ]
        }
      })
    )

    const wrapper = mountDrawer()
    await flushPromises()

    expect(wrapper.find('[data-testid="after-steps-panel"]').exists()).toBe(true)
    const rows = wrapper.findAll('[data-testid^="after-step-row-"]')
    expect(rows).toHaveLength(3)
    expect(rows[0].text()).toContain('action.tool.publish')
    expect(rows[0].text()).toContain('SUCCEEDED')
    expect(rows[1].text()).toContain('trap.human.review')
    expect(rows[1].text()).toContain('WAITING_HUMAN')
    expect(wrapper.find('[data-testid="after-step-summary-1"]').text()).toContain(
      'trap-human-abc-1-2'
    )
    expect(rows[2].text()).toContain('ARMED')
    expect(wrapper.find('[data-testid="after-step-summary-2"]').text()).toContain('Deadline')
  })

  it('renders the remaining wait time beside the absolute deadline of an armed timer', async () => {
    vi.useFakeTimers({ toFake: ['Date'] })
    vi.setSystemTime(new Date('2026-12-03T12:00:00Z'))
    try {
      apiMocks.getNode.mockResolvedValue(
        nodeDetail({
          summary: {
            address: 'worker.a',
            canonical_address: 'worker.a',
            kind: 'worker',
            status: 'ARMED',
            current_epoch: 2,
            after_steps: [
              step({
                index: 0,
                address: 'trap.timer.bake',
                kind: 'trap',
                status: 'ARMED',
                trap_type: 'timer',
                deadline_at: '2026-12-03T12:10:00Z'
              })
            ]
          }
        })
      )

      const wrapper = mountDrawer()
      await flushPromises()

      const summary = wrapper.find('[data-testid="after-step-summary-0"]').text()
      // The absolute deadline stays for clock correlation; the remaining time is what an
      // operator acts on while the run is parked.
      expect(summary).toContain('Deadline')
      expect(summary).toContain('in 10m')
    } finally {
      vi.useRealTimers()
    }
  })

  it('marks an armed timer whose deadline has already elapsed as expired', async () => {
    vi.useFakeTimers({ toFake: ['Date'] })
    vi.setSystemTime(new Date('2026-12-03T12:00:00Z'))
    try {
      apiMocks.getNode.mockResolvedValue(
        nodeDetail({
          summary: {
            address: 'worker.a',
            canonical_address: 'worker.a',
            kind: 'worker',
            status: 'ARMED',
            current_epoch: 2,
            after_steps: [
              step({
                index: 0,
                address: 'trap.timer.bake',
                kind: 'trap',
                status: 'ARMED',
                trap_type: 'timer',
                deadline_at: '2026-12-03T11:57:00Z'
              })
            ]
          }
        })
      )

      const wrapper = mountDrawer()
      await flushPromises()

      const summary = wrapper.find('[data-testid="after-step-summary-0"]').text()
      expect(summary).toContain('Deadline')
      expect(summary).toContain('expired 3m ago')
    } finally {
      vi.useRealTimers()
    }
  })

  it('summarizes an in-flight polling trap and its cadence', async () => {
    apiMocks.getNode.mockResolvedValue(
      nodeDetail({
        summary: {
          address: 'worker.a',
          canonical_address: 'worker.a',
          kind: 'worker',
          status: 'RUNNING',
          current_epoch: 2,
          after_steps: [
            step({
              index: 0,
              address: 'trap.github_pr.gate',
              kind: 'trap',
              status: 'ARMED',
              trap_type: 'github_pr',
              poll_interval: 60_000_000_000,
              poll_in_flight: true,
              last_observed: 'pending'
            })
          ]
        }
      })
    )

    const wrapper = mountDrawer()
    await flushPromises()

    const summary = wrapper.find('[data-testid="after-step-summary-0"]').text()
    expect(summary).toContain('1m')
    expect(summary).toContain('in flight')
    expect(summary).toContain('pending')
  })
})
