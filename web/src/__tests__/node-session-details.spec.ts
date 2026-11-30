import { describe, it, expect, vi, beforeEach } from 'vitest'
import { mount, flushPromises } from '@vue/test-utils'
import NodeInspectorDrawer from '../components/NodeInspectorDrawer.vue'

const apiMocks = vi.hoisted(() => ({
  getNode: vi.fn(),
  getNodeLogs: vi.fn(),
  postDiaryMessage: vi.fn(),
  rerunNode: vi.fn(),
  mintPreviewUrl: vi.fn()
}))

vi.mock('../api/client', () => apiMocks)

function baseDetail(overrides: Record<string, unknown> = {}) {
  return {
    run_id: 'run-1',
    node_addr: 'worker.a',
    current_epoch: 3,
    status: 'RUNNING',
    manual_paused: false,
    checkpoints: [],
    artifacts: [],
    ...overrides
  }
}

const fullWorkerSession = {
  configured: true,
  model: 'gpt-5',
  profile: 'work-profile',
  reasoning_effort: 'high',
  model_provider: 'model_provider.openai',
  harness: 'harness.copilot',
  sandbox: 'sandbox.work',
  runtime: {
    active_phase: 'work',
    session_id: 'work-sess-1',
    round: 2,
    usage: {
      input_tokens: 1200,
      output_tokens: 340,
      reasoning_tokens: 90,
      cache_read_tokens: 55
    }
  }
}

const fullQCSession = {
  configured: true,
  model: 'gemini-2.5-pro',
  profile: 'qc-profile',
  reasoning_effort: 'low',
  model_provider: 'model_provider.gemini',
  harness: 'harness.antigravity',
  sandbox: 'sandbox.qc',
  max_qc_rounds: 3,
  runtime: {
    active_phase: 'qc',
    session_id: 'qc-sess-1',
    round: 1,
    usage: {
      input_tokens: 400,
      output_tokens: 60,
      reasoning_tokens: 5,
      cache_read_tokens: 7
    }
  }
}

function mountDrawer() {
  return mount(NodeInspectorDrawer, {
    props: { runId: 'run-1', nodeAddr: 'worker.a', liveLogs: [] }
  })
}

describe('NodeInspectorDrawer session details', () => {
  beforeEach(() => {
    apiMocks.getNode.mockReset()
    apiMocks.getNodeLogs.mockReset()
    apiMocks.postDiaryMessage.mockReset()
    apiMocks.rerunNode.mockReset()
    apiMocks.getNodeLogs.mockResolvedValue([])
  })

  it('renders configured worker and QC session cards with runtime status and usage', async () => {
    apiMocks.getNode.mockResolvedValue(
      baseDetail({
        active_phase: 'qc',
        worker_session: fullWorkerSession,
        qc_session: fullQCSession
      })
    )

    const wrapper = mountDrawer()
    await flushPromises()

    const workerCard = wrapper.find('[data-testid="worker-session-card"]')
    expect(workerCard.exists()).toBe(true)
    const workerText = workerCard.text()
    expect(workerText).toContain('gpt-5')
    expect(workerText).toContain('work-profile')
    expect(workerText).toContain('high')
    expect(workerText).toContain('model_provider.openai')
    expect(workerText).toContain('harness.copilot')
    expect(workerText).toContain('sandbox.work')
    expect(workerText).toContain('work-sess-1')
    expect(workerText).toContain('2')
    expect(workerText).toContain('work')

    const workerUsage = wrapper.find('[data-testid="worker-session-usage"]')
    expect(workerUsage.exists()).toBe(true)
    expect(workerUsage.text()).toContain('1,200')
    expect(workerUsage.text()).toContain('340')
    expect(workerUsage.text()).toContain('90')
    expect(workerUsage.text()).toContain('55')

    const qcCard = wrapper.find('[data-testid="qc-session-card"]')
    expect(qcCard.exists()).toBe(true)
    const qcText = qcCard.text()
    expect(qcText).toContain('gemini-2.5-pro')
    expect(qcText).toContain('qc-profile')
    expect(qcText).toContain('low')
    expect(qcText).toContain('model_provider.gemini')
    expect(qcText).toContain('harness.antigravity')
    expect(qcText).toContain('sandbox.qc')
    expect(qcText).toContain('qc-sess-1')
    expect(qcText).toContain('3')

    const qcUsage = wrapper.find('[data-testid="qc-session-usage"]')
    expect(qcUsage.exists()).toBe(true)
    expect(qcUsage.text()).toContain('400')
    expect(qcUsage.text()).toContain('60')
    expect(qcUsage.text()).toContain('5')
    expect(qcUsage.text()).toContain('7')

    const phase = wrapper.find('[data-testid="session-phase"]')
    expect(phase.exists()).toBe(true)
    expect(phase.text()).toContain('qc')
  })

  it('omits the QC card entirely when qc_session is absent', async () => {
    apiMocks.getNode.mockResolvedValue(
      baseDetail({ worker_session: fullWorkerSession })
    )

    const wrapper = mountDrawer()
    await flushPromises()

    expect(wrapper.find('[data-testid="worker-session-card"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="qc-session-card"]').exists()).toBe(false)
    expect(wrapper.text()).not.toContain('max_qc_rounds')
  })

  it('renders configured fields without runtime status or usage when the log is unavailable', async () => {
    apiMocks.getNode.mockResolvedValue(
      baseDetail({
        worker_session: {
          configured: true,
          model: 'gpt-5',
          harness: 'harness.copilot',
          sandbox: 'sandbox.work'
        }
      })
    )

    const wrapper = mountDrawer()
    await flushPromises()

    const workerCard = wrapper.find('[data-testid="worker-session-card"]')
    expect(workerCard.exists()).toBe(true)
    expect(workerCard.text()).toContain('gpt-5')
    expect(workerCard.text()).toContain('harness.copilot')
    expect(workerCard.text()).toContain('sandbox.work')
    expect(wrapper.find('[data-testid="worker-session-usage"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="qc-session-usage"]').exists()).toBe(false)
  })

  it('renders no session cards when the node exposes no session details', async () => {
    apiMocks.getNode.mockResolvedValue(baseDetail())

    const wrapper = mountDrawer()
    await flushPromises()

    expect(wrapper.find('[data-testid="worker-session-card"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="qc-session-card"]').exists()).toBe(false)
  })
})
