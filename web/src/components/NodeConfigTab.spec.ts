import { beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import type { NodeDetailResponse, WorkerConfigSummary } from '../api/types'

const apiMocks = vi.hoisted(() => ({
  getNodeHCL: vi.fn(),
  grantNodeWritablePaths: vi.fn()
}))

vi.mock('../api/client', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../api/client')>()
  return {
    ...actual,
    getNodeHCL: apiMocks.getNodeHCL,
    grantNodeWritablePaths: apiMocks.grantNodeWritablePaths
  }
})

import NodeConfigTab from './NodeConfigTab.vue'

function workerConfig(overrides: Partial<WorkerConfigSummary> = {}): WorkerConfigSummary {
  return {
    source: 'dispatch',
    model: 'gpt-5',
    profile: 'work-profile',
    reasoning_effort: 'high',
    required_arch: 'linux/amd64',
    permission: 'workspace-write',
    writable_paths: ['src'],
    timeout: '45m',
    checkpoint_tool_calls: 25,
    checkpoint_interval: '5m0s',
    sandbox: {
      address: 'sandbox.work',
      runtime: 'podman',
      image: 'ubuntu:24.04',
      network: 'none',
      resources: { cpus: '2', memory: '4g' },
      mounts: [{ source: '/host/cache', target: '/cache', read_only: true }],
      container_nesting: { runtime: 'podman', image: 'nested:1', privileged: true }
    },
    harness: {
      address: 'harness.copilot',
      name: 'copilot',
      version: '1.2.0',
      signature: 'auto',
      env_refs: { GITHUB_TOKEN: 'GITHUB_TOKEN' },
      options: { region: 'us-east-1', auth_token: '[REDACTED]' }
    },
    model_provider: {
      address: 'model_provider.openai',
      type: 'openai',
      endpoint: 'https://api.example/v1',
      api_key_ref: 'OPENAI_API_KEY',
      has_inline_api_key: true,
      header_keys: ['X-Tenant'],
      retry: { lifecycle_retries: 5 }
    },
    retry: { lifecycle_retries: 2, interval: '30s' },
    tool_ids: ['tool.read'],
    skills: ['review'],
    artifacts: [{ name: 'patch', type: 'diff' }],
    imports: [{ name: 'input', desc: 'upstream patch' }],
    system_prompt: 'system prompt text',
    prompt: '[REDACTED]',
    prompt_masked: true,
    qc: {
      model: 'qc-model',
      max_qc_rounds: 3,
      criteria: { correctness: 'tests pass' },
      gatekeepers: [
        {
          name: 'lint',
          command: ['go', 'vet', './...'],
          working_dir: 'src',
          timeout: '5m',
          require_clean_worktree: true
        }
      ]
    },
    fallbacks: [
      { name: 'retry', on: ['qc_failed'], target: 'worker.b', max_reworks: 2, artifacts: ['summary'] }
    ],
    ...overrides
  }
}

function nodeDetail(overrides: Partial<NodeDetailResponse> = {}): NodeDetailResponse {
  return {
    run_id: 'run-1',
    node_addr: 'worker.a',
    current_epoch: 1,
    status: 'PENDING',
    manual_paused: false,
    worker_config: workerConfig(),
    worker_session: {
      configured: true,
      model: 'gpt-5',
      harness: 'harness.copilot',
      sandbox: 'sandbox.work',
      runtime: {
        active_phase: 'work',
        session_id: 'sess-1',
        round: 2,
        usage: {
          input_tokens: 1234,
          output_tokens: 56,
          reasoning_tokens: 7,
          cache_read_tokens: 8
        }
      }
    },
    qc_session: {
      configured: true,
      model: 'qc-model',
      max_qc_rounds: 3,
      runtime: { active_phase: 'qc', session_id: 'sess-qc', round: 1 }
    },
    ...overrides
  }
}

function mountTab(detail: NodeDetailResponse | null = nodeDetail(), props: Record<string, unknown> = {}) {
  return mount(NodeConfigTab, {
    props: { runId: 'run-1', nodeAddr: 'worker.a', detail, ...props }
  })
}

function openHcl(wrapper: ReturnType<typeof mount>) {
  const disclosure = wrapper.find('[data-testid="inline-raw-hcl-disclosure"]')
  ;(disclosure.element as HTMLDetailsElement).open = true
  return disclosure.trigger('toggle')
}

beforeEach(() => {
  vi.clearAllMocks()
  apiMocks.getNodeHCL.mockResolvedValue({
    run_id: 'run-1',
    node_addr: 'worker.a',
    kind: 'worker',
    hcl: 'worker "a" {\n  model = "gpt-5"\n}',
    has_work_head: false
  })
  apiMocks.grantNodeWritablePaths.mockResolvedValue({
    initial_writable_paths: ['src/**'],
    granted_writable_paths: ['docs/**'],
    effective_writable_paths: ['src/**', 'docs/**']
  })
})

describe('NodeConfigTab rendering', () => {
  it('renders the effective dispatch summary, sessions, infrastructure, tools, prompts and QC', async () => {
    const wrapper = mountTab()
    await flushPromises()

    expect(wrapper.find('[data-testid="config-source-dispatch"]').text()).toBe('Effective dispatch')
    expect(wrapper.find('[data-testid="config-source-plan"]').exists()).toBe(false)

    const workerCard = wrapper.find('[data-testid="inline-worker-session-card"]')
    expect(workerCard.exists()).toBe(true)
    expect(workerCard.text()).toContain('gpt-5')
    expect(workerCard.text()).toContain('work-profile')
    expect(workerCard.text()).toContain('input 1,234 · output 56 · reasoning 7 · cache read 8')
    expect(workerCard.text()).toContain('sess-1')

    const sandbox = wrapper.find('[data-testid="config-sandbox-details"]')
    expect(sandbox.text()).toContain('Sandbox · podman · ubuntu:24.04')
    expect(sandbox.text()).toContain('/host/cache')
    expect(sandbox.text()).toContain('nested:1')

    const harness = wrapper.find('[data-testid="config-harness-details"]')
    expect(harness.text()).toContain('GITHUB_TOKEN')
    expect(harness.text()).toContain('[REDACTED]')

    const provider = wrapper.find('[data-testid="config-provider-details"]')
    expect(provider.text()).toContain('inline secret configured')
    expect(provider.text()).toContain('X-Tenant')
    expect(provider.text()).not.toContain('sk-inline')

    expect(wrapper.text()).toContain('workspace-write')
    expect(wrapper.text()).toContain('tool.read')
    expect(wrapper.text()).toContain('review')
    expect(wrapper.text()).toContain('patch')

    const prompts = wrapper.find('[data-testid="config-prompts-disclosure"]')
    expect(prompts.text()).toContain('Masked (sensitive)')
    expect(prompts.text()).toContain('system prompt text')

    const qcCard = wrapper.find('[data-testid="inline-qc-session-card"]')
    expect(qcCard.exists()).toBe(true)
    expect(qcCard.text()).toContain('qc-model')
    expect(qcCard.text()).toContain('tests pass')
    expect(qcCard.text()).toContain('lint')
    expect(qcCard.text()).toContain('go vet ./...')

    const fallbacks = wrapper.find('[data-testid="config-fallbacks"]')
    expect(fallbacks.text()).toContain('retry')
    expect(fallbacks.text()).toContain('qc_failed')
    expect(fallbacks.text()).toContain('worker.b')

    expect(apiMocks.getNodeHCL).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it('shows the static plan badge for a plan projection', async () => {
    const wrapper = mountTab(nodeDetail({ worker_config: workerConfig({ source: 'plan' }) }))
    await flushPromises()

    expect(wrapper.find('[data-testid="config-source-plan"]').text()).toBe(
      'Static plan · not dispatched yet'
    )
    expect(wrapper.find('[data-testid="config-source-dispatch"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('renders a gentle empty state for a node kind without a worker config', async () => {
    const wrapper = mountTab({
      run_id: 'run-1',
      node_addr: 'merge.a',
      current_epoch: 0,
      status: 'PENDING',
      manual_paused: false
    })
    await flushPromises()

    expect(wrapper.text()).toContain('No worker configuration for this node kind.')
    expect(wrapper.find('[data-testid="inline-worker-session-card"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="inline-raw-hcl-disclosure"]').exists()).toBe(true)
    wrapper.unmount()
  })
})

describe('NodeConfigTab lazy effective HCL', () => {
  it('never calls getNodeHCL before the disclosure is opened', async () => {
    const wrapper = mountTab()
    await flushPromises()
    expect(apiMocks.getNodeHCL).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it('loads the HCL exactly once after a manual expand', async () => {
    const wrapper = mountTab()
    await flushPromises()

    await openHcl(wrapper)
    await flushPromises()

    expect(apiMocks.getNodeHCL).toHaveBeenCalledTimes(1)
    expect(apiMocks.getNodeHCL).toHaveBeenCalledWith('run-1', 'worker.a')
    expect(wrapper.find('[data-testid="inline-raw-hcl-code"]').text()).toContain('model = "gpt-5"')

    await openHcl(wrapper)
    await flushPromises()
    expect(apiMocks.getNodeHCL).toHaveBeenCalledTimes(1)
    wrapper.unmount()
  })

  it('resets state and fences a late response when the node changes', async () => {
    let resolveOld!: (value: unknown) => void
    apiMocks.getNodeHCL.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          resolveOld = resolve
        })
    )
    const wrapper = mountTab()
    await flushPromises()
    await openHcl(wrapper)
    await flushPromises()
    expect(apiMocks.getNodeHCL).toHaveBeenCalledTimes(1)

    await wrapper.setProps({ nodeAddr: 'worker.b', detail: nodeDetail({ node_addr: 'worker.b' }) })
    await flushPromises()

    resolveOld({
      run_id: 'run-1',
      node_addr: 'worker.a',
      kind: 'worker',
      hcl: 'worker "stale" {}',
      has_work_head: false
    })
    await flushPromises()

    expect(wrapper.find('[data-testid="inline-raw-hcl-code"]').exists()).toBe(false)
    expect(wrapper.text()).not.toContain('worker "stale"')
    expect(wrapper.find('[data-testid="inline-raw-hcl-disclosure"]').attributes('open')).toBeUndefined()
    wrapper.unmount()
  })

  it('renders a friendly gray notice for a 422 without HCL', async () => {
    const { ApiError } = await import('../api/client')
    apiMocks.getNodeHCL.mockRejectedValueOnce(new ApiError(422, 'node has no editable HCL'))
    const wrapper = mountTab()
    await flushPromises()

    await openHcl(wrapper)
    await flushPromises()

    const notice = wrapper.find('[data-testid="inline-raw-hcl-notice"]')
    expect(notice.exists()).toBe(true)
    expect(notice.text()).toContain('No editable HCL is available for this node.')
    expect(wrapper.find('[data-testid="inline-raw-hcl-code"]').exists()).toBe(false)
    wrapper.unmount()
  })
})

describe('NodeConfigTab writable_paths display and ad-hoc grant (Issue #167)', () => {
  it('displays initial, temporary granted and effective writable paths distinctly', async () => {
    const wrapper = mountTab(
      nodeDetail({
        status: 'RUNNING',
        initial_writable_paths: ['src/**'],
        granted_writable_paths: ['docs/**'],
        effective_writable_paths: ['src/**', 'docs/**']
      })
    )
    await flushPromises()

    expect(wrapper.find('[data-testid="initial-writable-paths"]').text()).toContain('src/**')
    expect(wrapper.find('[data-testid="granted-writable-paths"]').text()).toContain('docs/**')
    expect(wrapper.find('[data-testid="effective-writable-paths"]').text()).toContain('docs/**')
    expect(wrapper.find('[data-testid="ad-hoc-writable-grant-form"]').exists()).toBe(true)
    wrapper.unmount()
  })

  it('renders the tri-state initial scope for read-only and unrestricted nodes', async () => {
    const readOnly = mountTab(
      nodeDetail({
        status: 'RUNNING',
        initial_writable_paths: [],
        granted_writable_paths: [],
        effective_writable_paths: []
      })
    )
    await flushPromises()
    expect(readOnly.find('[data-testid="initial-writable-paths"]').text()).toContain('Read-only')
    expect(readOnly.find('[data-testid="granted-writable-paths"]').text()).toContain('None')
    readOnly.unmount()

    const unrestricted = mountTab(
      nodeDetail({
        status: 'RUNNING',
        initial_writable_paths: null,
        granted_writable_paths: [],
        effective_writable_paths: null
      })
    )
    await flushPromises()
    expect(unrestricted.find('[data-testid="initial-writable-paths"]').text()).toContain(
      'Unrestricted'
    )
    expect(unrestricted.find('[data-testid="effective-writable-paths"]').text()).toContain(
      'Unrestricted'
    )
    unrestricted.unmount()
  })

  it('grants ad-hoc writable paths inline and refreshes the displayed granted set', async () => {
    const wrapper = mountTab(
      nodeDetail({
        status: 'RUNNING',
        initial_writable_paths: ['src/**'],
        granted_writable_paths: [],
        effective_writable_paths: ['src/**']
      })
    )
    await flushPromises()

    const submit = wrapper.find('[data-testid="ad-hoc-writable-grant-submit"]')
    expect(submit.attributes('disabled')).toBeDefined()
    await wrapper.find('[data-testid="ad-hoc-writable-path-input"]').setValue('docs/**\nconfig/**')
    await wrapper.find('[data-testid="ad-hoc-writable-path-reason"]').setValue('need docs')
    expect(submit.attributes('disabled')).toBeUndefined()

    await submit.trigger('click')
    await flushPromises()

    expect(apiMocks.grantNodeWritablePaths).toHaveBeenCalledWith('run-1', 'worker.a', {
      paths: ['docs/**', 'config/**'],
      reason: 'need docs'
    })
    expect(wrapper.find('[data-testid="granted-writable-paths"]').text()).toContain('docs/**')
    expect(wrapper.find('[data-testid="ad-hoc-writable-grant-success"]').text()).toContain(
      'Granted docs/**, config/**'
    )
    expect(wrapper.emitted('writable-paths-granted')).toBeTruthy()
    wrapper.unmount()
  })

  it('hides the ad-hoc grant form for terminal and fallback-settled nodes', async () => {
    for (const status of ['SUCCEEDED', 'FAILED', 'FALLBACK_TRIGGERED'] as const) {
      const wrapper = mountTab(
        nodeDetail({
          status,
          initial_writable_paths: ['src/**'],
          granted_writable_paths: [],
          effective_writable_paths: ['src/**']
        })
      )
      await flushPromises()

      expect(wrapper.find('[data-testid="ad-hoc-writable-grant-form"]').exists()).toBe(false)
      expect(wrapper.find('[data-testid="ad-hoc-writable-grant-terminal"]').exists()).toBe(true)
      wrapper.unmount()
    }
  })

  it('shows pending scope without an active form while detail is unavailable', async () => {
    const wrapper = mountTab(null)
    await flushPromises()

    expect(wrapper.find('[data-testid="initial-writable-paths"]').text()).toContain('Pending')
    expect(wrapper.find('[data-testid="initial-writable-paths"]').text()).not.toContain(
      'Unrestricted'
    )
    expect(wrapper.find('[data-testid="ad-hoc-writable-grant-form"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="ad-hoc-writable-grant-pending"]').exists()).toBe(true)
    wrapper.unmount()
  })

  it('suppresses grants for a pre-dispatch plan projection', async () => {
    const wrapper = mountTab(
      nodeDetail({
        status: 'PENDING',
        worker_config: workerConfig({ source: 'plan' }),
        initial_writable_paths: null,
        granted_writable_paths: [],
        effective_writable_paths: null
      })
    )
    await flushPromises()

    expect(wrapper.find('[data-testid="initial-writable-paths"]').text()).toContain('Pending')
    expect(wrapper.find('[data-testid="ad-hoc-writable-grant-form"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="ad-hoc-writable-grant-pending"]').exists()).toBe(true)
    wrapper.unmount()
  })

  it('surfaces API rejection errors and leaves the granted set unchanged', async () => {
    const { ApiError } = await import('../api/client')
    apiMocks.grantNodeWritablePaths.mockRejectedValueOnce(
      new ApiError(400, 'writable_paths entry ".git/config" is not allowed')
    )
    const wrapper = mountTab(
      nodeDetail({
        status: 'RUNNING',
        initial_writable_paths: [],
        granted_writable_paths: [],
        effective_writable_paths: []
      })
    )
    await flushPromises()

    await wrapper.find('[data-testid="ad-hoc-writable-path-input"]').setValue('.git/config')
    await wrapper.find('[data-testid="ad-hoc-writable-grant-submit"]').trigger('click')
    await flushPromises()

    expect(wrapper.find('[data-testid="ad-hoc-writable-grant-error"]').text()).toContain(
      '.git/config'
    )
    expect(wrapper.find('[data-testid="granted-writable-paths"]').text()).toContain('None')
    expect(wrapper.emitted('writable-paths-granted')).toBeFalsy()
    wrapper.unmount()
  })
})
