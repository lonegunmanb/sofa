import { describe, it, expect, vi, beforeEach } from 'vitest'
import { mount, flushPromises } from '@vue/test-utils'
import NodeInspectorDrawer from '../components/NodeInspectorDrawer.vue'
import type { QCRoundVerdictSummary } from '../api/types'

const apiMocks = vi.hoisted(() => ({
  getNode: vi.fn(),
  getNodeLogs: vi.fn(),
  postDiaryMessage: vi.fn(),
  rerunNode: vi.fn(),
  mintPreviewUrl: vi.fn(),
  listDecisions: vi.fn()
}))

vi.mock('../api/client', () => apiMocks)

function baseDetail(overrides: Record<string, unknown> = {}) {
  return {
    run_id: 'run-1',
    node_addr: 'worker.a',
    current_epoch: 2,
    status: 'RUNNING',
    manual_paused: false,
    checkpoints: [],
    artifacts: [],
    ...overrides
  }
}

function verdict(overrides: Partial<QCRoundVerdictSummary> = {}): QCRoundVerdictSummary {
  return {
    round: 1,
    decision: 'pass',
    summary: 'All criteria satisfied.',
    blocker_count: 0,
    nit_count: 0,
    issues: [],
    timestamp: '2026-11-30T10:00:00Z',
    ...overrides
  }
}

function mountDrawer() {
  return mount(NodeInspectorDrawer, {
    props: { runId: 'run-1', nodeAddr: 'worker.a', liveLogs: [] }
  })
}

describe('NodeInspectorDrawer QC verdicts bar', () => {
  beforeEach(() => {
    apiMocks.getNode.mockReset()
    apiMocks.getNodeLogs.mockReset()
    apiMocks.postDiaryMessage.mockReset()
    apiMocks.rerunNode.mockReset()
    apiMocks.mintPreviewUrl.mockReset()
    apiMocks.listDecisions.mockReset()
    apiMocks.getNodeLogs.mockResolvedValue([])
    apiMocks.listDecisions.mockResolvedValue([])
  })

  it('does not render the QC verdicts bar when qc_verdicts is absent', async () => {
    apiMocks.getNode.mockResolvedValue(baseDetail())

    const wrapper = mountDrawer()
    await flushPromises()

    expect(wrapper.find('[data-testid="qc-verdicts"]').exists()).toBe(false)
  })

  it('renders the newest verdict badge, counts, summary, and expandable issues', async () => {
    apiMocks.getNode.mockResolvedValue(
      baseDetail({
        qc_verdicts: [
          verdict({
            round: 1,
            decision: 'revise',
            summary: 'First round failed.',
            blocker_count: 1,
            nit_count: 1,
            issues: [
              {
                id: 'i1',
                criterion: 'quality',
                code: 'QC001',
                severity: 'blocker',
                message: 'Missing tests',
                path: 'internal/foo.go'
              }
            ]
          }),
          verdict({
            round: 2,
            decision: 'pass',
            summary: 'Rework resolved the blocker.',
            blocker_count: 0,
            nit_count: 2,
            issues: [
              {
                id: 'i2',
                criterion: 'style',
                code: 'QC002',
                severity: 'nit',
                message: 'Rename helper for clarity',
                path: 'internal/bar.go'
              }
            ]
          })
        ]
      })
    )

    const wrapper = mountDrawer()
    await flushPromises()

    const bar = wrapper.find('[data-testid="qc-verdicts"]')
    expect(bar.exists()).toBe(true)
    expect(wrapper.find('[data-testid="qc-verdict-badge"]').text()).toBe('PASS')
    expect(wrapper.find('[data-testid="qc-verdict-blockers"]').text()).toContain('0')
    expect(wrapper.find('[data-testid="qc-verdict-nits"]').text()).toContain('2')
    expect(bar.text()).toContain('round 2')
    expect(bar.text()).toContain('Rework resolved the blocker.')
    expect(bar.text()).not.toContain('Missing tests')

    await wrapper.find('[data-testid="qc-verdict-toggle"]').trigger('click')
    expect(bar.text()).toContain('Rename helper for clarity')
    expect(bar.text()).toContain('internal/bar.go')
    expect(bar.text()).not.toContain('Missing tests')
  })

  it('expands Details for a warm clean PASS with an empty issues array', async () => {
    apiMocks.getNode.mockResolvedValue(
      baseDetail({
        qc_verdicts: [verdict({ issues: [] })]
      })
    )

    const wrapper = mountDrawer()
    await flushPromises()

    expect(wrapper.find('[data-testid="qc-verdict-badge"]').text()).toBe('PASS')
    await wrapper.find('[data-testid="qc-verdict-toggle"]').trigger('click')
    expect(wrapper.find('[data-testid="qc-verdict-issues"]').exists()).toBe(false)
  })

  it('shows REVISE when the newest verdict is not pass', async () => {
    apiMocks.getNode.mockResolvedValue(
      baseDetail({
        qc_verdicts: [
          verdict({
            round: 3,
            decision: 'revise',
            summary: 'Still failing.',
            blocker_count: 1
          })
        ]
      })
    )

    const wrapper = mountDrawer()
    await flushPromises()

    expect(wrapper.find('[data-testid="qc-verdict-badge"]').text()).toBe('REVISE')
    expect(wrapper.find('[data-testid="qc-verdict-blockers"]').text()).toContain('1')
  })

  it('renders a compact triage badge when blockers were downgraded to pass', async () => {
    apiMocks.getNode.mockResolvedValue(
      baseDetail({
        qc_verdicts: [
          verdict({
            round: 4,
            decision: 'pass',
            original_decision: 'revise',
            triaged_downgrades: 2,
            triage_downgraded_ids: ['QC-001', 'QC-002'],
            blocker_count: 0,
            nit_count: 2
          })
        ]
      })
    )

    const wrapper = mountDrawer()
    await flushPromises()

    expect(wrapper.find('[data-testid="qc-verdict-badge"]').text()).toBe('PASS')
    const badge = wrapper.find('[data-testid="qc-verdict-triage"]')
    expect(badge.exists()).toBe(true)
    expect(badge.text()).toContain('triaged -2')
    expect(badge.text()).toContain('revise→pass')
  })

  it('renders only the triage count for a partial downgrade', async () => {
    apiMocks.getNode.mockResolvedValue(
      baseDetail({
        qc_verdicts: [
          verdict({
            round: 3,
            decision: 'revise',
            original_decision: 'revise',
            triaged_downgrades: 1,
            triage_downgraded_ids: ['QC-001'],
            blocker_count: 1,
            nit_count: 1
          })
        ]
      })
    )

    const wrapper = mountDrawer()
    await flushPromises()

    const badge = wrapper.find('[data-testid="qc-verdict-triage"]')
    expect(badge.exists()).toBe(true)
    expect(badge.text()).toContain('triaged -1')
    expect(badge.text()).not.toContain('→')
  })

  it('omits the triage badge when triaged_downgrades is absent or zero', async () => {
    apiMocks.getNode.mockResolvedValue(
      baseDetail({
        qc_verdicts: [
          verdict({
            round: 2,
            decision: 'revise',
            triaged_downgrades: 0,
            blocker_count: 1
          })
        ]
      })
    )

    const wrapper = mountDrawer()
    await flushPromises()

    expect(wrapper.find('[data-testid="qc-verdict-triage"]').exists()).toBe(false)
  })

  it('explains a circuit-breaker trip and streak count on the threshold-reaching verdict', async () => {
    apiMocks.getNode.mockResolvedValue(
      baseDetail({
        qc_verdicts: [
          verdict({
            round: 2,
            decision: 'pass',
            original_decision: 'revise',
            triaged_downgrades: 2,
            qc_circuit_broken: true,
            consecutive_pedantic_rounds: 2,
            summary: 'QC circuit breaker tripped after 2 consecutive all-pedantic rounds; skipping further QC rounds',
            blocker_count: 2,
            nit_count: 0
          })
        ]
      })
    )

    const wrapper = mountDrawer()
    await flushPromises()

    const badge = wrapper.find('[data-testid="qc-verdict-breaker"]')
    expect(badge.exists()).toBe(true)
    expect(badge.text()).toContain('breaker tripped')
    expect(badge.text()).toContain('2 round')
    expect(wrapper.find('[data-testid="qc-verdicts"]').text()).toContain('QC circuit breaker tripped after 2 consecutive all-pedantic rounds')
  })

  it('shows an active pedantic streak before the breaker trips', async () => {
    apiMocks.getNode.mockResolvedValue(
      baseDetail({
        qc_verdicts: [
          verdict({
            round: 1,
            decision: 'pass',
            original_decision: 'revise',
            triaged_downgrades: 2,
            qc_circuit_broken: false,
            consecutive_pedantic_rounds: 1,
            blocker_count: 2,
            nit_count: 0
          })
        ]
      })
    )

    const wrapper = mountDrawer()
    await flushPromises()

    const badge = wrapper.find('[data-testid="qc-verdict-breaker"]')
    expect(badge.exists()).toBe(true)
    expect(badge.text()).toContain('pedantic streak')
    expect(badge.text()).toContain('1 round')
  })

  it('omits the breaker badge when no pedantic streak is recorded', async () => {
    apiMocks.getNode.mockResolvedValue(
      baseDetail({
        qc_verdicts: [
          verdict({
            round: 1,
            decision: 'pass',
            qc_circuit_broken: false,
            consecutive_pedantic_rounds: 0
          })
        ]
      })
    )

    const wrapper = mountDrawer()
    await flushPromises()

    expect(wrapper.find('[data-testid="qc-verdict-breaker"]').exists()).toBe(false)
  })
})
