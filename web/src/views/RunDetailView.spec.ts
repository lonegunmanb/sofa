import { afterEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import type { NodeRunSummary, RunDetailResponse } from '../api/types'

const apiMocks = vi.hoisted(() => ({
  getRun: vi.fn(),
  connectWS: vi.fn(() => ({ close: vi.fn() })),
  deleteRun: vi.fn(),
  pauseRun: vi.fn(),
  resumeRun: vi.fn(),
  getNodeHCL: vi.fn(),
  divergeNode: vi.fn()
}))

vi.mock('../api/client', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../api/client')>()
  return { ...actual, ...apiMocks }
})

const routerMocks = vi.hoisted(() => ({ navigateTo: vi.fn() }))

vi.mock('../router', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../router')>()
  return { ...actual, ...routerMocks }
})

import RunDetailView from './RunDetailView.vue'

function runDetail(overrides: Partial<RunDetailResponse> = {}): RunDetailResponse {
  return {
    run_id: 'run-1',
    namespace: 'default',
    status: 'RUNNING',
    manual_paused: false,
    created_at: '2026-12-05T00:00:00Z',
    updated_at: '2026-12-05T00:00:00Z',
    nodes: [],
    ...overrides
  }
}

afterEach(() => {
  apiMocks.getRun.mockReset()
  apiMocks.connectWS.mockClear()
  apiMocks.getNodeHCL.mockReset()
  apiMocks.divergeNode.mockReset()
  apiMocks.pauseRun.mockReset()
  apiMocks.resumeRun.mockReset()
  routerMocks.navigateTo.mockReset()
})

function node(address: string, overrides: Partial<NodeRunSummary> = {}): NodeRunSummary {
  return {
    address,
    canonical_address: address,
    kind: 'worker',
    status: 'SUCCEEDED',
    current_epoch: 1,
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

describe('RunDetailView lineage badge', () => {
  it('is hidden when the run carries no lineage', async () => {
    apiMocks.getRun.mockResolvedValue(runDetail())
    const wrapper = mount(RunDetailView, { props: { runId: 'run-1' } })
    await flushPromises()

    expect(wrapper.find('[data-testid="lineage-badge"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('links the diverged node back to its parent run and base mode', async () => {
    apiMocks.getRun.mockResolvedValue(
      runDetail({
        lineage: {
          parent_run_id: 'run-0',
          diverged_from_node: 'worker.impl',
          base_mode: 'work_head'
        }
      })
    )
    const wrapper = mount(RunDetailView, { props: { runId: 'run-1' } })
    await flushPromises()

    const link = wrapper.find('[data-testid="lineage-parent-link"]')
    expect(link.exists()).toBe(true)
    expect(link.text()).toContain('worker.impl')
    expect(link.text()).toContain('work_head')
    expect(link.attributes('href')).toBe('/runs/run-0')

    await link.trigger('click')
    expect(routerMocks.navigateTo).toHaveBeenCalledWith('/runs/run-0')
    wrapper.unmount()
  })
})

describe('RunDetailView node provenance badges', () => {
  it('shows a Reused badge linking to the source run node', async () => {
    apiMocks.getRun.mockResolvedValue(
      runDetail({
        nodes: [
          node('worker.a', { reused_from: { source_run_id: 'run-0', source_epoch: 3 } }),
          node('worker.b')
        ]
      })
    )
    const wrapper = mount(RunDetailView, { props: { runId: 'run-1' } })
    await flushPromises()

    const reused = wrapper.find('[data-testid="dag-node-reused"]')
    expect(reused.exists()).toBe(true)
    expect(reused.text()).toContain('Reused')

    await reused.trigger('click')
    expect(routerMocks.navigateTo).toHaveBeenCalledWith('/runs/run-0?node=worker.a')
    wrapper.unmount()
  })

  it('shows an Overridden badge for nodes replaced by a diverge override', async () => {
    apiMocks.getRun.mockResolvedValue(
      runDetail({
        nodes: [node('worker.a', { overridden: true }), node('worker.b')]
      })
    )
    const wrapper = mount(RunDetailView, { props: { runId: 'run-1' } })
    await flushPromises()

    const overridden = wrapper.findAll('[data-testid="dag-node-overridden"]')
    expect(overridden).toHaveLength(1)
    expect(overridden[0].text()).toContain('Overridden')
    expect(wrapper.find('[data-testid="dag-node-reused"]').exists()).toBe(false)
    wrapper.unmount()
  })
})

describe('RunDetailView reused-badge navigation', () => {
  it('opens the source run at the reusing node with a real route change and focuses it', async () => {
    const actualRouter = await vi.importActual<typeof import('../router')>('../router')
    routerMocks.navigateTo.mockImplementation(actualRouter.navigateTo)

    apiMocks.getRun.mockImplementation((runId: string) =>
      Promise.resolve(
        runId === 'run-0'
          ? runDetail({ run_id: 'run-0', nodes: [node('worker.a'), node('worker.z')] })
          : runDetail({
              run_id: 'run-1',
              nodes: [
                node('worker.a', { reused_from: { source_run_id: 'run-0', source_epoch: 3 } }),
                node('worker.b')
              ]
            })
      )
    )

    const source = mount(RunDetailView, { props: { runId: 'run-1' } })
    await flushPromises()

    await source.find('[data-testid="dag-node-reused"]').trigger('click')
    await flushPromises()

    // A real pushState-backed route change, not just a spy call.
    expect(routerMocks.navigateTo).toHaveBeenCalledWith('/runs/run-0?node=worker.a')
    expect(window.location.pathname).toBe('/runs/run-0')
    expect(window.location.search).toBe('?node=worker.a')
    expect(actualRouter.currentRoute.value).toMatchObject({
      name: 'run-detail',
      runId: 'run-0',
      nodeAddr: 'worker.a'
    })

    // The destination run lands on the focused, expanded source node rather than a bare graph.
    const destination = mount(RunDetailView, { props: { runId: 'run-0' } })
    await flushPromises()
    await flushPromises()

    // The focused node is the reusing one: a panel for any other card would defeat the deep link.
    const panels = destination.findAll('[data-testid="node-inline-panel"]')
    expect(panels).toHaveLength(1)
    expect(panels[0].attributes('data-node-addr')).toBe('worker.a')
    expect(panels[0].text()).toContain('worker.a')
    expect(panels[0].text()).not.toContain('worker.z')

    destination.unmount()
    source.unmount()
    actualRouter.navigateTo('/')
  })
})

describe('RunDetailView diverge modal ownership', () => {
  function nodeHcl(nodeAddr: string) {
    return {
      run_id: 'run-1',
      node_addr: nodeAddr,
      kind: 'worker',
      hcl: 'worker "impl" {\n  sandbox = "base"\n}\n',
      has_work_head: true,
      base_sha: 'aaa111',
      work_head_sha: 'bbb222',
      available_symbols: { sandboxes: ['sandbox.go_dev'] }
    }
  }

  it('closes the modal instead of retargeting it when the run changes', async () => {
    apiMocks.getNodeHCL.mockResolvedValue(nodeHcl('worker.impl'))
    apiMocks.getRun.mockImplementation((runId: string) =>
      Promise.resolve(runDetail({ run_id: runId, nodes: [node('worker.impl')] }))
    )

    const actualRouter = await vi.importActual<typeof import('../router')>('../router')
    routerMocks.navigateTo.mockImplementation(actualRouter.navigateTo)
    actualRouter.navigateTo('/runs/run-1?node=worker.impl')

    const wrapper = mount(RunDetailView, { props: { runId: 'run-1' } })
    await flushPromises()
    await flushPromises()

    await wrapper.find('[data-testid="inline-diverge"]').trigger('click')
    await flushPromises()

    expect(document.body.querySelector('[data-testid="node-diverge-modal"]')).not.toBeNull()
    expect(apiMocks.getNodeHCL).toHaveBeenCalledWith('run-1', 'worker.impl', expect.anything())

    // The same node address exists in the destination run, so only an explicit close can keep the
    // operator from launching a diverge for a node they never picked there.
    await wrapper.setProps({ runId: 'run-2' })
    await flushPromises()

    expect(document.body.querySelector('[data-testid="node-diverge-modal"]')).toBeNull()
    expect(apiMocks.getNodeHCL.mock.calls.filter((call) => call[0] === 'run-2')).toHaveLength(0)

    wrapper.unmount()
    actualRouter.navigateTo('/')
  })

  it('moves focus from the node action into the dialog and restores it on Escape', async () => {
    apiMocks.getNodeHCL.mockResolvedValue(nodeHcl('worker.impl'))
    apiMocks.getRun.mockResolvedValue(
      runDetail({ run_id: 'run-1', nodes: [node('worker.impl')] })
    )

    const actualRouter = await vi.importActual<typeof import('../router')>('../router')
    routerMocks.navigateTo.mockImplementation(actualRouter.navigateTo)
    actualRouter.navigateTo('/runs/run-1?node=worker.impl')

    const wrapper = mount(RunDetailView, { props: { runId: 'run-1' }, attachTo: document.body })
    await flushPromises()
    await flushPromises()

    // A keyboard user activates the real node action, so focus lives on that button.
    const trigger = wrapper.find('[data-testid="inline-diverge"]').element as HTMLElement
    trigger.focus()
    expect(document.activeElement).toBe(trigger)
    await wrapper.find('[data-testid="inline-diverge"]').trigger('click')
    await flushPromises()

    const modal = document.body.querySelector('[data-testid="node-diverge-modal"]')
    expect(modal).not.toBeNull()
    // The dialog owns the keyboard immediately: without this, Escape reaches the DAG canvas and
    // Tab walks back into the node panel behind the overlay.
    expect((modal as HTMLElement).contains(document.activeElement)).toBe(true)
    expect(document.activeElement).not.toBe(trigger)

    const escape = new KeyboardEvent('keydown', {
      key: 'Escape',
      bubbles: true,
      cancelable: true
    })
    ;(document.activeElement as HTMLElement).dispatchEvent(escape)
    await flushPromises()

    expect(document.body.querySelector('[data-testid="node-diverge-modal"]')).toBeNull()
    expect(document.activeElement).toBe(trigger)

    wrapper.unmount()
    actualRouter.navigateTo('/')
  })

  it('does not admit a stale node card while the destination run is still loading', async () => {
    const destination = deferred<RunDetailResponse>()
    apiMocks.getNodeHCL.mockResolvedValue(nodeHcl('worker.impl'))
    apiMocks.getRun.mockImplementation((runId: string) => {
      if (runId === 'run-2') return destination.promise
      return Promise.resolve(runDetail({ run_id: runId, nodes: [node('worker.impl')] }))
    })

    const actualRouter = await vi.importActual<typeof import('../router')>('../router')
    routerMocks.navigateTo.mockImplementation(actualRouter.navigateTo)
    actualRouter.navigateTo('/runs/run-1')

    const wrapper = mount(RunDetailView, { props: { runId: 'run-1' } })
    await flushPromises()

    await wrapper.setProps({ runId: 'run-2' })
    await flushPromises()

    // run-1's payload is still rendered while run-2's GET is in flight, so its cards are live.
    const staleToggle = wrapper.find(
      '[data-node-addr="worker.impl"] [data-testid="dag-node-expand-toggle"]'
    )
    expect(staleToggle.exists()).toBe(true)
    await staleToggle.trigger('click')
    await flushPromises()

    const staleDiverge = wrapper.find('[data-testid="inline-diverge"]')
    expect(staleDiverge.exists()).toBe(true)
    await staleDiverge.trigger('click')
    await flushPromises()

    expect(document.body.querySelector('[data-testid="node-diverge-modal"]')).toBeNull()
    expect(apiMocks.getNodeHCL).not.toHaveBeenCalled()

    // Once the destination payload owns the route the same action is legitimate again.
    destination.resolve(runDetail({ run_id: 'run-2', nodes: [node('worker.impl')] }))
    await flushPromises()

    wrapper.unmount()
    actualRouter.navigateTo('/')
  })

  it('discards a run payload that resolves after the route moved on', async () => {
    const first = deferred<RunDetailResponse>()
    apiMocks.getRun.mockImplementation((runId: string) =>
      runId === 'run-1'
        ? first.promise
        : Promise.resolve(runDetail({ run_id: runId, nodes: [node('worker.other')] }))
    )

    const wrapper = mount(RunDetailView, { props: { runId: 'run-1' } })
    await flushPromises()

    await wrapper.setProps({ runId: 'run-2' })
    await flushPromises()
    expect(wrapper.find('[data-node-addr="worker.other"]').exists()).toBe(true)

    // The abandoned run-1 response must never replace the run-2 payload.
    first.resolve(runDetail({ run_id: 'run-1', nodes: [node('worker.impl')] }))
    await flushPromises()

    expect(wrapper.find('[data-node-addr="worker.other"]').exists()).toBe(true)
    expect(wrapper.find('[data-node-addr="worker.impl"]').exists()).toBe(false)
    wrapper.unmount()
  })
})

/** Issue #17 — full run id, clipboard fallback, and debounced live topology refresh. */
describe('RunDetailView run header and live run events (issue #17)', () => {
  const RUN_ID = 'run-abcdef0123456789abcdef'

  async function mountWithRun(overrides: Partial<RunDetailResponse> = {}) {
    apiMocks.getRun.mockResolvedValue(runDetail({ run_id: RUN_ID, ...overrides }))
    const wrapper = mount(RunDetailView, { props: { runId: RUN_ID } })
    await flushPromises()
    return wrapper
  }

  function eventHandler(): (ev: unknown) => void {
    const call = apiMocks.connectWS.mock.calls.at(-1) as unknown as [
      string,
      { onEvent: (ev: unknown) => void }
    ]
    return call[1].onEvent
  }

  it('renders the complete run id and never truncates it on desktop', async () => {
    const wrapper = await mountWithRun()

    const header = wrapper.find('[data-testid="run-id-header"]')
    expect(header.exists()).toBe(true)
    expect(header.text()).toBe(RUN_ID)
    expect(header.attributes('title')).toBe(RUN_ID)
    wrapper.unmount()
  })

  it('copies the run id through navigator.clipboard when it exists', async () => {
    const writeText = vi.fn(async () => {})
    Object.defineProperty(navigator, 'clipboard', { value: { writeText }, configurable: true })

    const wrapper = await mountWithRun()
    const button = wrapper.find('[data-testid="copy-run-id"]')
    expect(button.exists()).toBe(true)
    await button.trigger('click')
    await flushPromises()

    expect(writeText).toHaveBeenCalledWith(RUN_ID)
    expect(wrapper.find('[data-testid="copy-run-id"]').text()).toBe('Copied')
    wrapper.unmount()
    Reflect.deleteProperty(navigator, 'clipboard')
  })

  it('falls back silently when the clipboard API is missing', async () => {
    Object.defineProperty(navigator, 'clipboard', { value: undefined, configurable: true })

    const wrapper = await mountWithRun()
    await expect(wrapper.find('[data-testid="copy-run-id"]').trigger('click')).resolves.toBeUndefined()
    await flushPromises()
    expect(wrapper.find('[data-testid="run-id-header"]').text()).toBe(RUN_ID)
    wrapper.unmount()
    Reflect.deleteProperty(navigator, 'clipboard')
  })

  it('subscribes to the run feed without a topics filter', async () => {
    const wrapper = await mountWithRun()
    const call = apiMocks.connectWS.mock.calls.at(-1) as unknown as [string, Record<string, unknown>]
    expect(Object.keys(call[1])).not.toContain('topics')
    wrapper.unmount()
  })

  it('coalesces a run-event burst into one refresh and stops after unmount', async () => {
    const wrapper = await mountWithRun({ nodes: [node('worker.a')] })
    expect(apiMocks.getRun).toHaveBeenCalledTimes(1)
    const onEvent = eventHandler()

    vi.useFakeTimers()
    try {
      for (let i = 0; i < 5; i += 1) {
        onEvent({
          topic: 'sofa.run.events',
          node_addr: 'dynamic_worker.fan["slice-1"]',
          payload: { kind: 'topology_changed', reason: 'dynamic_worker_expanded', epoch: 0 }
        })
      }
      await vi.advanceTimersByTimeAsync(100)
      expect(apiMocks.getRun).toHaveBeenCalledTimes(1)
      await vi.advanceTimersByTimeAsync(100)
    } finally {
      vi.useRealTimers()
    }
    await flushPromises()
    expect(apiMocks.getRun).toHaveBeenCalledTimes(2)

    vi.useFakeTimers()
    try {
      onEvent({
        topic: 'sofa.run.events',
        node_addr: 'dynamic_worker.fan["slice-2"]',
        payload: { kind: 'topology_changed', reason: 'dynamic_worker_expanded', epoch: 0 }
      })
      wrapper.unmount()
      await vi.advanceTimersByTimeAsync(400)
    } finally {
      vi.useRealTimers()
    }
    expect(apiMocks.getRun).toHaveBeenCalledTimes(2)
  })

  it('applies a node status event in place and refreshes on a terminal status', async () => {
    const wrapper = await mountWithRun({
      nodes: [node('worker.a', { status: 'RUNNING', current_epoch: 1 })]
    })
    const onEvent = eventHandler()

    vi.useFakeTimers()
    try {
      onEvent({
        topic: 'sofa.run.events',
        node_addr: 'worker.a',
        payload: {
          kind: 'node_status',
          node_addr: 'worker.a',
          status: 'SUCCEEDED',
          prior_status: 'RUNNING',
          epoch: 2
        }
      })
      await flushPromises()

      const card = wrapper.find('[data-node-addr="worker.a"]')
      expect(card.text()).toContain('SUCCEEDED')
      expect(card.text()).toContain('e2')

      await vi.advanceTimersByTimeAsync(200)
      await flushPromises()
    } finally {
      vi.useRealTimers()
    }
    // A terminal status re-reads the run so outputs and downstream cards catch up.
    expect(apiMocks.getRun).toHaveBeenCalledTimes(2)
    wrapper.unmount()
  })

  it('transitions WAITING_HUMAN -> QUEUED_SLOT immediately on a node_status event', async () => {
    const wrapper = await mountWithRun({
      nodes: [node('worker.a', { status: 'WAITING_HUMAN', current_epoch: 1 })]
    })
    const onEvent = eventHandler()

    vi.useFakeTimers()
    try {
      onEvent({
        topic: 'sofa.run.events',
        node_addr: 'worker.a',
        payload: {
          kind: 'node_status',
          node_addr: 'worker.a',
          status: 'QUEUED_SLOT',
          prior_status: 'WAITING_HUMAN',
          epoch: 2
        }
      })
      await flushPromises()

      const card = wrapper.find('[data-node-addr="worker.a"]')
      expect(card.text()).toContain('QUEUED_SLOT')
      expect(card.text()).toContain('e2')

      await vi.advanceTimersByTimeAsync(400)
      await flushPromises()
    } finally {
      vi.useRealTimers()
    }
    // A queued slot means the run left WAITING_HUMAN, so the snapshot refreshes too.
    expect(apiMocks.getRun).toHaveBeenCalledTimes(2)
    wrapper.unmount()
  })

  it('applies QUEUED_SLOT when an inline decision response confirms auto-resume', async () => {
    apiMocks.getRun.mockResolvedValue(
      runDetail({
        run_id: RUN_ID,
        nodes: [node('worker.a', { status: 'WAITING_HUMAN', current_epoch: 1 })]
      })
    )
    const InlinePanelStub = {
      name: 'NodeInlinePanel',
      emits: ['decision-answered', 'diverge', 'open-reused-node'],
      render: () => null
    }
    const wrapper = mount(RunDetailView, {
      props: { runId: RUN_ID },
      global: { stubs: { NodeInlinePanel: InlinePanelStub } }
    })
    await flushPromises()

    const canvas = wrapper.findComponent({ name: 'DagCanvas' })
    canvas.vm.$emit('toggle-expand', 'worker.a')
    await flushPromises()

    const panel = wrapper.findComponent({ name: 'NodeInlinePanel' })
    expect(panel.exists()).toBe(true)
    panel.vm.$emit('decision-answered', {
      nodeAddr: 'worker.a',
      response: { accepted: true, auto_resumed: true, status: 'QUEUED_SLOT', epoch: 2 }
    })
    await flushPromises()

    const card = wrapper.find('[data-node-addr="worker.a"]')
    expect(card.text()).toContain('QUEUED_SLOT')
    expect(card.text()).toContain('e2')
    wrapper.unmount()
  })

  it('applies SUCCEEDED and RUNNING immediately when an inline force-succeed succeeds', async () => {
    apiMocks.getRun.mockResolvedValue(
      runDetail({
        run_id: RUN_ID,
        status: 'FAILED',
        nodes: [
          node('worker.a', {
            status: 'FAILED',
            current_epoch: 1,
            error_message: 'worker failed'
          })
        ]
      })
    )
    const InlinePanelStub = {
      name: 'NodeInlinePanel',
      emits: ['decision-answered', 'diverge', 'open-reused-node', 'force-succeeded'],
      render: () => null
    }
    const wrapper = mount(RunDetailView, {
      props: { runId: RUN_ID },
      global: { stubs: { NodeInlinePanel: InlinePanelStub } }
    })
    await flushPromises()

    const canvas = wrapper.findComponent({ name: 'DagCanvas' })
    canvas.vm.$emit('toggle-expand', 'worker.a')
    await flushPromises()

    const panel = wrapper.findComponent({ name: 'NodeInlinePanel' })
    expect(panel.exists()).toBe(true)
    panel.vm.$emit('force-succeeded', {
      nodeAddr: 'worker.a',
      response: {
        succeeded: true,
        force_accepted: true,
        run_id: RUN_ID,
        node_addr: 'worker.a',
        status: 'SUCCEEDED',
        work_branch: 'sofa/work/run-1/worker.a',
        commit_sha: 'deadbeef1234',
        awakened_downstream: ['worker.b'],
        run_status: 'RUNNING'
      }
    })
    await flushPromises()

    const card = wrapper.find('[data-node-addr="worker.a"]')
    expect(card.text()).toContain('SUCCEEDED')
    wrapper.unmount()
  })

  it('preserves a newer live RUNNING status when the answer response arrives late', async () => {
    apiMocks.getRun.mockResolvedValue(
      runDetail({
        run_id: RUN_ID,
        nodes: [node('worker.a', { status: 'WAITING_HUMAN', current_epoch: 1 })]
      })
    )
    const InlinePanelStub = {
      name: 'NodeInlinePanel',
      emits: ['decision-answered', 'diverge', 'open-reused-node'],
      render: () => null
    }
    const wrapper = mount(RunDetailView, {
      props: { runId: RUN_ID },
      global: { stubs: { NodeInlinePanel: InlinePanelStub } }
    })
    await flushPromises()
    const onEvent = eventHandler()

    const canvas = wrapper.findComponent({ name: 'DagCanvas' })
    canvas.vm.$emit('toggle-expand', 'worker.a')
    await flushPromises()

    vi.useFakeTimers()
    try {
      onEvent({
        topic: 'sofa.run.events',
        node_addr: 'worker.a',
        payload: {
          kind: 'node_status',
          node_addr: 'worker.a',
          status: 'QUEUED_SLOT',
          prior_status: 'WAITING_HUMAN',
          epoch: 2
        }
      })
      await flushPromises()
      onEvent({
        topic: 'sofa.run.events',
        node_addr: 'worker.a',
        payload: {
          kind: 'node_status',
          node_addr: 'worker.a',
          status: 'RUNNING',
          prior_status: 'QUEUED_SLOT',
          epoch: 2
        }
      })
      await flushPromises()
      expect(wrapper.find('[data-node-addr="worker.a"]').text()).toContain('RUNNING')

      const panel = wrapper.findComponent({ name: 'NodeInlinePanel' })
      panel.vm.$emit('decision-answered', {
        nodeAddr: 'worker.a',
        response: { accepted: true, auto_resumed: true, status: 'QUEUED_SLOT', epoch: 2 }
      })
      await flushPromises()

      const card = wrapper.find('[data-node-addr="worker.a"]')
      expect(card.text()).toContain('RUNNING')
      expect(card.text()).not.toContain('QUEUED_SLOT')
      expect(card.text()).toContain('e2')
    } finally {
      wrapper.unmount()
      vi.useRealTimers()
    }
  })

  it('preserves a newer WebSocket status and rejects a stale epoch after the answer response', async () => {
    apiMocks.getRun.mockResolvedValue(
      runDetail({
        run_id: RUN_ID,
        nodes: [node('worker.a', { status: 'WAITING_HUMAN', current_epoch: 1 })]
      })
    )
    const InlinePanelStub = {
      name: 'NodeInlinePanel',
      emits: ['decision-answered', 'diverge', 'open-reused-node'],
      render: () => null
    }
    const wrapper = mount(RunDetailView, {
      props: { runId: RUN_ID },
      global: { stubs: { NodeInlinePanel: InlinePanelStub } }
    })
    await flushPromises()
    const onEvent = eventHandler()

    const canvas = wrapper.findComponent({ name: 'DagCanvas' })
    canvas.vm.$emit('toggle-expand', 'worker.a')
    await flushPromises()

    const panel = wrapper.findComponent({ name: 'NodeInlinePanel' })
    vi.useFakeTimers()
    try {
      panel.vm.$emit('decision-answered', {
        nodeAddr: 'worker.a',
        response: { accepted: true, auto_resumed: true, status: 'QUEUED_SLOT', epoch: 2 }
      })
      await flushPromises()
      expect(wrapper.find('[data-node-addr="worker.a"]').text()).toContain('QUEUED_SLOT')

      onEvent({
        topic: 'sofa.run.events',
        node_addr: 'worker.a',
        payload: {
          kind: 'node_status',
          node_addr: 'worker.a',
          status: 'RUNNING',
          prior_status: 'QUEUED_SLOT',
          epoch: 2
        }
      })
      await flushPromises()

      // A second, older answer response must not roll the card back either.
      panel.vm.$emit('decision-answered', {
        nodeAddr: 'worker.a',
        response: { accepted: true, auto_resumed: true, status: 'QUEUED_SLOT', epoch: 1 }
      })
      await flushPromises()

      const card = wrapper.find('[data-node-addr="worker.a"]')
      expect(card.text()).toContain('RUNNING')
      expect(card.text()).not.toContain('QUEUED_SLOT')
      expect(card.text()).toContain('e2')
    } finally {
      wrapper.unmount()
      vi.useRealTimers()
    }
  })

  it('keeps WAITING_HUMAN and refreshes the snapshot when the answer did not auto-resume', async () => {
    apiMocks.getRun.mockResolvedValue(
      runDetail({
        run_id: RUN_ID,
        nodes: [node('worker.a', { status: 'WAITING_HUMAN', current_epoch: 1 })]
      })
    )
    const InlinePanelStub = {
      name: 'NodeInlinePanel',
      emits: ['decision-answered', 'diverge', 'open-reused-node'],
      render: () => null
    }
    const wrapper = mount(RunDetailView, {
      props: { runId: RUN_ID },
      global: { stubs: { NodeInlinePanel: InlinePanelStub } }
    })
    await flushPromises()

    const canvas = wrapper.findComponent({ name: 'DagCanvas' })
    canvas.vm.$emit('toggle-expand', 'worker.a')
    await flushPromises()

    const panel = wrapper.findComponent({ name: 'NodeInlinePanel' })
    expect(panel.exists()).toBe(true)
    vi.useFakeTimers()
    try {
      panel.vm.$emit('decision-answered', {
        nodeAddr: 'worker.a',
        response: { accepted: true, auto_resumed: false, status: 'WAITING_HUMAN', epoch: 1 }
      })
      await flushPromises()

      const card = wrapper.find('[data-node-addr="worker.a"]')
      expect(card.text()).toContain('WAITING_HUMAN')
      expect(card.text()).not.toContain('QUEUED_SLOT')

      await vi.advanceTimersByTimeAsync(400)
      await flushPromises()
    } finally {
      vi.useRealTimers()
    }
    expect(apiMocks.getRun).toHaveBeenCalledTimes(2)
    wrapper.unmount()
  })

  it('refreshes when a status event names an unknown dynamic slice', async () => {
    const wrapper = await mountWithRun({ nodes: [node('worker.a')] })
    const onEvent = eventHandler()

    vi.useFakeTimers()
    try {
      onEvent({
        topic: 'sofa.run.events',
        node_addr: 'dynamic_worker.fan["new-slice"]',
        payload: { kind: 'node_status', status: 'RUNNING', epoch: 0 }
      })
      await vi.advanceTimersByTimeAsync(200)
    } finally {
      vi.useRealTimers()
    }
    await flushPromises()
    expect(apiMocks.getRun).toHaveBeenCalledTimes(2)
    wrapper.unmount()
  })

  it('honours an explicit epoch 0 instead of treating it as missing', async () => {
    const wrapper = await mountWithRun({
      nodes: [node('worker.a', { status: 'RUNNING', current_epoch: 2 })]
    })
    const onEvent = eventHandler()

    expect(wrapper.find('[data-node-addr="worker.a"]').text()).toContain('e2')

    onEvent({
      topic: 'sofa.run.events',
      node_addr: 'worker.a',
      payload: { kind: 'node_status', node_addr: 'worker.a', status: 'RUNNING', epoch: 0 }
    })
    await flushPromises()

    // e0 is a real epoch, not an absent field: the badge must roll back to it.
    expect(wrapper.find('[data-node-addr="worker.a"]').text()).toContain('e0')
    wrapper.unmount()
  })

  it('applies the live node error carried in the contract `error` field', async () => {
    const wrapper = await mountWithRun({
      nodes: [node('worker.a', { status: 'RUNNING', current_epoch: 1 })]
    })
    const onEvent = eventHandler()

    onEvent({
      topic: 'sofa.run.events',
      node_addr: 'worker.a',
      payload: {
        kind: 'node_status',
        node_addr: 'worker.a',
        status: 'FAILED',
        prior_status: 'RUNNING',
        epoch: 1,
        error: 'smoke test exploded'
      }
    })
    await flushPromises()

    // The publisher puts failure text in `error`; reading only the legacy `error_message` would
    // leave the card's error summary stale.
    expect(wrapper.find('[data-node-addr="worker.a"]').text()).toContain('smoke test exploded')
    wrapper.unmount()
  })

  it('clears a stale failure when a contract frame omits `error` after a status change', async () => {
    const wrapper = await mountWithRun({
      nodes: [
        node('worker.a', {
          status: 'FAILED',
          current_epoch: 2,
          error_message: 'smoke test exploded'
        })
      ]
    })
    const onEvent = eventHandler()

    expect(wrapper.find('[data-node-addr="worker.a"]').text()).toContain('smoke test exploded')

    onEvent({
      topic: 'sofa.run.events',
      node_addr: 'worker.a',
      payload: {
        kind: 'node_status',
        node_addr: 'worker.a',
        status: 'RUNNING',
        prior_status: 'FAILED',
        epoch: 3
      }
    })
    await flushPromises()

    // The worker woke up, so the publisher omits `error`: absence means the node is clean now.
    const card = wrapper.find('[data-node-addr="worker.a"]')
    expect(card.text()).toContain('RUNNING')
    expect(card.text()).not.toContain('smoke test exploded')
    wrapper.unmount()
  })

  it('clears a stale failure when a contract frame clears the error only', async () => {
    const wrapper = await mountWithRun({
      nodes: [
        node('worker.a', {
          status: 'FAILED',
          current_epoch: 2,
          error_message: 'smoke test exploded'
        })
      ]
    })
    const onEvent = eventHandler()

    onEvent({
      topic: 'sofa.run.events',
      node_addr: 'worker.a',
      payload: {
        kind: 'node_status',
        node_addr: 'worker.a',
        status: 'FAILED',
        prior_status: 'FAILED',
        epoch: 3
      }
    })
    await flushPromises()

    // Same status, new epoch, no `error`: this frame exists only because the failure text cleared.
    const card = wrapper.find('[data-node-addr="worker.a"]')
    expect(card.text()).toContain('FAILED')
    expect(card.text()).not.toContain('smoke test exploded')
    wrapper.unmount()
  })

  it('keeps the cached error for a legacy partial frame that predates the contract fields', async () => {
    const wrapper = await mountWithRun({
      nodes: [
        node('worker.a', {
          status: 'FAILED',
          current_epoch: 2,
          error_message: 'smoke test exploded'
        })
      ]
    })
    const onEvent = eventHandler()

    onEvent({
      topic: 'sofa.run.events',
      node_addr: 'worker.a',
      payload: { status: 'FAILED' }
    })
    await flushPromises()

    // A frame without `node_addr`/`prior_status`/`epoch` is not a contract node_status frame, so an
    // absent `error` cannot be read as "cleared" without wiping a real failure summary.
    expect(wrapper.find('[data-node-addr="worker.a"]').text()).toContain('smoke test exploded')
    wrapper.unmount()
  })
})


describe('RunDetailView pause and resume', () => {
  function actionButton(wrapper: ReturnType<typeof mount>, label: string) {
    return wrapper.findAll('button').find((b) => b.text() === label) ?? null
  }

  async function mountStatus(status: RunDetailResponse['status']) {
    apiMocks.getRun.mockResolvedValue(runDetail({ status }))
    const wrapper = mount(RunDetailView, { props: { runId: 'run-1' } })
    await flushPromises()
    return wrapper
  }

  it('shows Pause and Pause Immediate for RUNNING', async () => {
    const wrapper = await mountStatus('RUNNING')

    expect(actionButton(wrapper, 'Pause')).not.toBeNull()
    expect(actionButton(wrapper, 'Pause Immediate')).not.toBeNull()
    expect(wrapper.text()).not.toContain(['Pause', '(Planned)'].join(' '))
    expect(wrapper.text()).not.toContain(['Pause', '(Immediate)'].join(' '))
    wrapper.unmount()
  })

  it('leaves only Pause Immediate for PAUSING', async () => {
    const wrapper = await mountStatus('PAUSING')

    expect(actionButton(wrapper, 'Pause')).toBeNull()
    expect(actionButton(wrapper, 'Pause Immediate')).not.toBeNull()
    wrapper.unmount()
  })

  it('hides both pause buttons for PAUSED and SUCCEEDED', async () => {
    for (const status of ['PAUSED', 'SUCCEEDED'] as const) {
      const wrapper = await mountStatus(status)
      expect(actionButton(wrapper, 'Pause')).toBeNull()
      expect(actionButton(wrapper, 'Pause Immediate')).toBeNull()
      wrapper.unmount()
    }
  })

  it('handlePauseImmediate calls pauseRun with immediate', async () => {
    apiMocks.pauseRun.mockResolvedValue(undefined)
    const wrapper = await mountStatus('RUNNING')

    await actionButton(wrapper, 'Pause Immediate')!.trigger('click')
    await flushPromises()

    expect(apiMocks.pauseRun).toHaveBeenCalledWith('run-1', { immediate: true })
    wrapper.unmount()
  })

  it('keeps the queued resume notice after loadRun re-executes', async () => {
    apiMocks.resumeRun.mockResolvedValue({ queued: true })
    const wrapper = await mountStatus('PAUSING')

    await actionButton(wrapper, 'Resume')!.trigger('click')
    await flushPromises()

    expect(wrapper.find('.notice-banner').text()).toBe(
      'Resume queued: the run will resume automatically once it is paused'
    )

    // A run-level WebSocket frame schedules the debounced full snapshot reload.
    const call = apiMocks.connectWS.mock.calls.at(-1) as unknown as [
      string,
      { onEvent: (ev: unknown) => void }
    ]
    call[1].onEvent({
      topic: 'sofa.run.events',
      timestamp: '2026-12-10T00:00:00Z',
      payload: { kind: 'run_status', status: 'PAUSING' }
    })
    await new Promise((resolve) => setTimeout(resolve, 250))
    await flushPromises()

    expect(apiMocks.getRun.mock.calls.length).toBeGreaterThanOrEqual(3)
    expect(wrapper.find('.notice-banner').text()).toBe(
      'Resume queued: the run will resume automatically once it is paused'
    )
    expect(wrapper.find('.error-banner').exists()).toBe(false)
    wrapper.unmount()
  })
})
