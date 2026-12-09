import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { nextTick } from 'vue'
import type { WorkerView } from '../api/types'
import WorkersView from './WorkersView.vue'

const GiB = 1024 * 1024 * 1024

function workersFixture() {
  return {
    workers: [
      {
        process_id: 'cpu-1',
        app_id: 'sofa-worker',
        status: 'HEALTHY',
        allow_host_sandbox: true,
        attributes: {
          os: 'linux',
          arch: 'amd64',
          hostname: 'cpu-1-host',
          ip: '10.0.0.11',
          runtime: 'docker,podman',
          'meta.pool': 'cpu-ci'
        },
        resources: {
          total_milli_cpu: 16000,
          allocatable_milli_cpu: 16000,
          used_milli_cpu: 3500,
          total_memory_bytes: 16 * GiB,
          allocatable_memory_bytes: 16 * GiB,
          used_memory_bytes: 3 * GiB,
          active_slots: 2,
          max_concurrency: 8
        },
        active_leases: [
          {
            lease_key: 'merge-run-1',
            run_id: 'run-1',
            node_addr: 'worker.merge',
            milli_cpu: 2000,
            memory_bytes: 2 * GiB
          },
          {
            lease_key: 'node-run-1',
            run_id: 'run-1',
            node_addr: 'worker.build',
            milli_cpu: 1500,
            memory_bytes: 1 * GiB
          }
        ],
        devices: []
      },
      {
        process_id: 'gpu-1',
        app_id: 'sofa-worker',
        status: 'SUSPECT',
        allow_host_sandbox: false,
        attributes: {
          os: 'linux',
          arch: 'amd64',
          hostname: 'gpu-1-host',
          runtime: 'docker',
          'meta.pool': 'gpu-ci'
        },
        resources: {
          total_milli_cpu: 8000,
          allocatable_milli_cpu: 8000,
          used_milli_cpu: 2000,
          total_memory_bytes: 32 * GiB,
          allocatable_memory_bytes: 32 * GiB,
          used_memory_bytes: 8 * GiB,
          active_slots: 1,
          max_concurrency: 2
        },
        active_leases: [
          {
            lease_key: 'node-run-1',
            run_id: 'run-1',
            node_addr: 'dynamic_worker.s["01"]',
            milli_cpu: 2000,
            memory_bytes: 8 * GiB,
            device_ids: ['GPU-aaaa']
          }
        ],
        devices: [
          {
            vendor: 'nvidia',
            type: 'gpu',
            model: 'A100',
            id: 'GPU-aaaa',
            memory_bytes: 40 * GiB,
            is_mig: false,
            healthy: true,
            leased_by_key: 'node-run-1',
            run_id: 'run-1',
            node_addr: 'dynamic_worker.s["01"]'
          },
          {
            vendor: 'nvidia',
            type: 'gpu',
            model: 'A100',
            id: 'GPU-bbbb',
            memory_bytes: 40 * GiB,
            is_mig: false,
            healthy: false,
            health_desc: 'ecc error'
          }
        ],
        reserved_for_drain: {
          lease_key: 'drain-run-2',
          run_id: 'run-2',
          node_addr: 'worker.seed',
          milli_cpu: 2000,
          memory_bytes: 4 * GiB,
          requested_gpu_count: 1
        }
      }
    ],
    pending_queue_depth: 1,
    pending_claims: [
      {
        lease_key: 'claim-run-3',
        run_id: 'run-3',
        node_addr: 'worker.train',
        milli_cpu: 8000,
        memory_bytes: 4 * GiB,
        requested_gpu_count: 2,
        required_arch: 'amd64',
        require_host_sandbox: false,
        requested_at: '2026-01-01T00:00:00Z',
        attempts: 3,
        last_rejections: {
          unhealthy_or_dead: 0,
          host_disabled: 1,
          constraint: 2,
          cpu_memory: 0,
          device: 1,
          active_drain: 1
        }
      }
    ],
    active_drain: {
      lease_key: 'drain-run-2',
      run_id: 'run-2',
      node_addr: 'worker.seed',
      target_process_id: 'gpu-1',
      milli_cpu: 2000,
      memory_bytes: 4 * GiB,
      requested_gpu_count: 1,
      reserved_at: '2026-01-01T00:00:00Z'
    }
  }
}

function jsonResponse(body: unknown, status = 200): Response {
  return {
    ok: status >= 200 && status < 300,
    status,
    headers: new Headers({ 'Content-Type': 'application/json' }),
    json: async () => body,
    text: async () => JSON.stringify(body)
  } as unknown as Response
}

function stubHoverCapability(hasHover: boolean): void {
  vi.stubGlobal(
    'matchMedia',
    vi.fn((query: string) => ({
      matches: query.includes('hover: hover') ? hasHover : false,
      media: query,
      onchange: null,
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
      addListener: vi.fn(),
      removeListener: vi.fn(),
      dispatchEvent: vi.fn()
    }))
  )
}

const mounted: VueWrapper[] = []

async function mountView(body: unknown = workersFixture()) {
  const fetchMock = vi.fn(async (_input: RequestInfo | URL, _init?: RequestInit) => jsonResponse(body))
  vi.stubGlobal('fetch', fetchMock)
  const wrapper = mount(WorkersView)
  mounted.push(wrapper)
  await flushPromises()
  return { wrapper, fetchMock }
}

// A view that is never unmounted keeps its `visibilitychange` listener, so a later test's dispatch
// would reach stale instances and count their polls against the current fetch spy.
afterEach(() => {
  while (mounted.length) {
    mounted.pop()?.unmount()
  }
})

function card(wrapper: VueWrapper, processId: string) {
  return wrapper.get(`[data-testid="worker-card-${processId}"]`)
}

async function settle(): Promise<void> {
  await nextTick()
  await Promise.resolve()
  await Promise.resolve()
  await nextTick()
}

function capabilityWorker(overrides: Partial<WorkerView> & { process_id: string }): WorkerView {
  return {
    app_id: 'sofa-worker',
    status: 'HEALTHY',
    allow_host_sandbox: false,
    attributes: {
      os: 'linux',
      arch: 'amd64',
      hostname: `${overrides.process_id}-host`,
      ip: '10.0.0.10'
    },
    resources: {
      total_milli_cpu: 8000,
      allocatable_milli_cpu: 8000,
      used_milli_cpu: 0,
      total_memory_bytes: 8 * GiB,
      allocatable_memory_bytes: 8 * GiB,
      used_memory_bytes: 0,
      active_slots: 0,
      max_concurrency: 4
    },
    active_leases: [],
    devices: [],
    ...overrides
  }
}

function fleetFixture(workers: WorkerView[]) {
  return { workers, pending_queue_depth: 0, pending_claims: [] }
}

function runtimePillText(wrapper: VueWrapper, processId: string): string[] {
  return card(wrapper, processId)
    .get('[data-testid="runtime-pills"]')
    .findAll('.runtime-pill')
    .map((pill) => pill.text())
}

function workerCardExists(wrapper: VueWrapper, processId: string): boolean {
  return wrapper.find(`[data-testid="worker-card-${processId}"]`).exists()
}

describe('WorkersView.vue — proportional bars', () => {
  beforeEach(() => {
    stubHoverCapability(true)
    window.history.replaceState({}, '', '/')
  })
  afterEach(() => {
    vi.unstubAllGlobals()
    vi.restoreAllMocks()
  })

  it('renders one proportional CPU and memory segment per lease', async () => {
    const { wrapper } = await mountView()
    const gpu = card(wrapper, 'gpu-1')

    const cpuSegments = gpu.findAll('.bar-seg.cpu')
    expect(cpuSegments).toHaveLength(1)
    expect((cpuSegments[0].element as HTMLElement).style.width).toBe('25%')

    const memSegments = gpu.findAll('.bar-seg.memory')
    expect(memSegments).toHaveLength(1)
    expect((memSegments[0].element as HTMLElement).style.width).toBe('25%')

    const cpu = card(wrapper, 'cpu-1')
    const cpuWidths = cpu.findAll('.bar-seg.cpu').map((seg) => (seg.element as HTMLElement).style.width)
    expect(cpuWidths).toEqual(['12.5%', '9.375%'])

    const css = Array.from(document.querySelectorAll('style'))
      .map((style) => style.textContent ?? '')
      .join('\n')
    expect(css).toContain('min-width: 6px')
  })

  it('draws the drain ghost as min(remaining, reserved) for CPU and memory', async () => {
    const { wrapper } = await mountView()
    const gpu = card(wrapper, 'gpu-1')

    const cpuGhost = gpu.get('[data-testid="drain-ghost-cpu"]')
    expect((cpuGhost.element as HTMLElement).style.width).toBe('25%')

    const memGhost = gpu.get('[data-testid="drain-ghost-memory"]')
    expect((memGhost.element as HTMLElement).style.width).toBe('12.5%')

    // No reservation → no ghost segment anywhere on that card.
    expect(card(wrapper, 'cpu-1').find('[data-testid="drain-ghost-cpu"]').exists()).toBe(false)
  })

  it('never renders the bare word Draining and labels the reservation for Queue #1', async () => {
    const { wrapper } = await mountView()

    expect(wrapper.text()).toContain('Reserved for Queue #1')
    expect(wrapper.text()).not.toContain('Draining')
    expect(card(wrapper, 'gpu-1').get('[data-testid="reserved-for-drain"]').text()).toBe(
      'Reserved for Queue #1'
    )
  })
})

describe('WorkersView.vue — GPU group and capabilities', () => {
  beforeEach(() => {
    stubHoverCapability(true)
    window.history.replaceState({}, '', '/')
  })
  afterEach(() => {
    vi.unstubAllGlobals()
    vi.restoreAllMocks()
  })

  it('shows occupancy, health, queue-#1 demand and borrowable headroom in the GPU header', async () => {
    const { wrapper } = await mountView()
    const gpu = card(wrapper, 'gpu-1')

    expect(gpu.get('[data-testid="gpu-header"]').text()).toContain(
      '已占 1 / 健康 1 · 队首预留需 1 卡（顺风车可借余量: 0 卡）'
    )

    const healthyTile = gpu.get('[data-device-id="GPU-aaaa"]')
    expect(healthyTile.classes()).toContain('is-leased')
    expect(healthyTile.text()).toContain('run-1')

    const unhealthyTile = gpu.get('[data-device-id="GPU-bbbb"]')
    expect(unhealthyTile.classes()).toContain('is-unhealthy')
    expect(unhealthyTile.text()).toContain('Unhealthy')
    expect(unhealthyTile.text()).toContain('ecc error')

    // Only registry-reported UUIDs are ever rendered.
    const ids = gpu
      .findAll('[data-device-id]')
      .map((tile) => tile.attributes('data-device-id'))
    expect(new Set(ids)).toEqual(new Set(['GPU-aaaa', 'GPU-bbbb']))
  })

  it('separates runtime capability pills from meta.* pills', async () => {
    const { wrapper } = await mountView()
    const cpu = card(wrapper, 'cpu-1')

    const runtimePills = cpu.get('[data-testid="runtime-pills"]').findAll('.runtime-pill')
    const runtimeText = runtimePills.map((pill) => pill.text())
    expect(runtimeText).toEqual(['docker', 'podman', 'host-sandbox'])

    const metaText = cpu.get('[data-testid="meta-pills"]').text()
    expect(metaText).toContain('gpu-ci'.replace('gpu', 'cpu'))
    expect(cpu.get('[data-testid="runtime-pills"]').text()).not.toContain('cpu-ci')
  })

  it('filters by keyword and runtime, and reloads when Include Dead is toggled', async () => {
    const { wrapper, fetchMock } = await mountView()

    await wrapper.get('[data-testid="keyword-filter"]').setValue('gpu-1-host')
    expect(wrapper.find('[data-testid="worker-card-gpu-1"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="worker-card-cpu-1"]').exists()).toBe(false)

    await wrapper.get('[data-testid="keyword-filter"]').setValue('')
    await wrapper.get('[data-testid="runtime-filter"]').setValue('podman')
    expect(wrapper.find('[data-testid="worker-card-cpu-1"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="worker-card-gpu-1"]').exists()).toBe(false)

    await wrapper.get('[data-testid="runtime-filter"]').setValue('')
    expect(fetchMock).toHaveBeenCalledTimes(1)
    await wrapper.get('[data-testid="include-dead"]').setValue(true)
    await flushPromises()
    expect(fetchMock).toHaveBeenCalledTimes(2)
    expect(fetchMock.mock.calls[1][0]).toBe('/api/v1/workers?include_dead=true')
  })
})

describe('WorkersView.vue — runtime capabilities and nested virtualization', () => {
  beforeEach(() => {
    stubHoverCapability(true)
    window.history.replaceState({}, '', '/')
  })
  afterEach(() => {
    vi.unstubAllGlobals()
    vi.restoreAllMocks()
  })

  it('renders supported_runtimes (including katacontainer) and nested virtualization badge', async () => {
    const { wrapper } = await mountView(
      fleetFixture([
        capabilityWorker({
          process_id: 'kata-1',
          allow_host_sandbox: false,
          supported_runtimes: ['katacontainer', 'nerdctl', 'podman'],
          nested_virt: true
        }),
        capabilityWorker({
          process_id: 'cpu-1',
          allow_host_sandbox: true,
          supported_runtimes: ['docker', 'host', 'podman'],
          nested_virt: false,
          attributes: {
            os: 'linux',
            arch: 'amd64',
            hostname: 'cpu-1-host',
            ip: '10.0.0.11',
            runtime: 'docker,podman'
          }
        }),
        capabilityWorker({
          process_id: 'bare-1',
          allow_host_sandbox: false,
          supported_runtimes: [],
          nested_virt: false,
          attributes: {
            os: 'linux',
            arch: 'amd64',
            hostname: 'bare-1-host',
            ip: '10.0.0.12',
            runtime: 'podman'
          }
        })
      ])
    )

    expect(runtimePillText(wrapper, 'kata-1')).toEqual(['katacontainer', 'nerdctl', 'podman'])
    // `host` is folded into the trailing `host-sandbox` pill, never duplicated.
    expect(runtimePillText(wrapper, 'cpu-1')).toEqual(['docker', 'podman', 'host-sandbox'])

    const onBadge = card(wrapper, 'kata-1').get('[data-testid="nested-virt-badge"]')
    expect(onBadge.text()).toBe('Nested Virt: On')
    expect(onBadge.classes()).toContain('virt-pill')
    expect(onBadge.classes()).toContain('is-enabled')
    expect(onBadge.classes()).not.toContain('runtime-pill')

    const offBadge = card(wrapper, 'cpu-1').get('[data-testid="nested-virt-badge"]')
    expect(offBadge.text()).toBe('Nested Virt: Off')
    expect(offBadge.classes()).toContain('is-disabled')
    expect(offBadge.classes()).not.toContain('runtime-pill')

    // An explicit empty array is authoritative: the stale legacy attribute must not revive a pill.
    expect(runtimePillText(wrapper, 'bare-1')).toEqual([])
  })

  it('filters workers by Nested Virt Only toggle and runtime dropdown for katacontainer', async () => {
    const { wrapper } = await mountView(
      fleetFixture([
        capabilityWorker({
          process_id: 'kata-1',
          supported_runtimes: ['katacontainer', 'nerdctl', 'podman'],
          nested_virt: true
        }),
        capabilityWorker({
          process_id: 'cpu-1',
          allow_host_sandbox: true,
          supported_runtimes: ['docker', 'host', 'podman'],
          nested_virt: false
        })
      ])
    )

    expect(workerCardExists(wrapper, 'kata-1')).toBe(true)
    expect(workerCardExists(wrapper, 'cpu-1')).toBe(true)

    await wrapper.get('[data-testid="nested-virt-filter"]').setValue(true)
    expect(workerCardExists(wrapper, 'kata-1')).toBe(true)
    expect(workerCardExists(wrapper, 'cpu-1')).toBe(false)

    await wrapper.get('[data-testid="nested-virt-filter"]').setValue(false)
    expect(workerCardExists(wrapper, 'cpu-1')).toBe(true)

    const runtimeOptions = wrapper
      .get('[data-testid="runtime-filter"]')
      .findAll('option')
      .map((option) => option.text())
    expect(runtimeOptions).toContain('katacontainer')
    expect(runtimeOptions).not.toContain('gvisor')

    await wrapper.get('[data-testid="runtime-filter"]').setValue('katacontainer')
    expect(workerCardExists(wrapper, 'kata-1')).toBe(true)
    expect(workerCardExists(wrapper, 'cpu-1')).toBe(false)

    await wrapper.get('[data-testid="runtime-filter"]').setValue('')
    await wrapper.get('[data-testid="keyword-filter"]').setValue('nested-virt')
    expect(workerCardExists(wrapper, 'kata-1')).toBe(true)
    expect(workerCardExists(wrapper, 'cpu-1')).toBe(false)

    await wrapper.get('[data-testid="keyword-filter"]').setValue('katacontainer')
    expect(workerCardExists(wrapper, 'kata-1')).toBe(true)
    expect(workerCardExists(wrapper, 'cpu-1')).toBe(false)
  })
})

describe('WorkersView.vue — desktop interaction', () => {
  beforeEach(() => {
    stubHoverCapability(true)
    window.history.replaceState({}, '', '/')
  })
  afterEach(() => {
    vi.unstubAllGlobals()
    vi.restoreAllMocks()
  })

  it('highlights every lease sharing a run_id across cards on hover', async () => {
    const { wrapper } = await mountView()

    const cpuMerge = card(wrapper, 'cpu-1').get('[data-lease-key="merge-run-1"].bar-seg.cpu')
    await cpuMerge.trigger('mouseenter')

    expect(card(wrapper, 'cpu-1').get('[data-lease-key="node-run-1"].bar-seg.cpu').classes()).toContain(
      'is-run-active'
    )
    expect(card(wrapper, 'gpu-1').get('[data-lease-key="node-run-1"].bar-seg.cpu').classes()).toContain(
      'is-run-active'
    )

    await cpuMerge.trigger('mouseleave')
    expect(
      card(wrapper, 'gpu-1').get('[data-lease-key="node-run-1"].bar-seg.cpu').classes()
    ).not.toContain('is-run-active')
  })

  it('navigates to the encoded run node on click', async () => {
    const { wrapper } = await mountView()
    const pushSpy = vi.spyOn(window.history, 'pushState')

    const gpuSegment = card(wrapper, 'gpu-1').get('[data-lease-key="node-run-1"].bar-seg.cpu')
    expect(gpuSegment.attributes('title')).toContain('run-1')
    await gpuSegment.trigger('click')

    expect(pushSpy).toHaveBeenCalled()
    const target = pushSpy.mock.calls[pushSpy.mock.calls.length - 1][2]
    expect(target).toBe('/runs/run-1?node=dynamic_worker.s%5B%2201%22%5D')
  })
})

describe('WorkersView.vue — touch interaction', () => {
  beforeEach(() => {
    stubHoverCapability(false)
    window.history.replaceState({}, '', '/')
  })
  afterEach(() => {
    vi.unstubAllGlobals()
    vi.restoreAllMocks()
  })

  it('selects the lease and expands an ownership strip instead of navigating on first tap', async () => {
    const { wrapper } = await mountView()
    const pushSpy = vi.spyOn(window.history, 'pushState')

    const gpuSegment = card(wrapper, 'gpu-1').get('[data-lease-key="node-run-1"].bar-seg.cpu')
    await gpuSegment.trigger('click')

    expect(pushSpy).not.toHaveBeenCalled()
    const strip = card(wrapper, 'gpu-1').get('[data-testid="touch-lease-strip"]')
    expect(strip.text()).toContain('run-1')
    expect(strip.text()).toContain('dynamic_worker.s["01"]')
    const jump = strip.get('button')
    expect(jump.text()).toBe('跳转节点 ↗')
    expect((strip.element as HTMLElement).style.minHeight || '36px').toBe('36px')

    await jump.trigger('click')
    expect(pushSpy).toHaveBeenCalled()
    const target = pushSpy.mock.calls[pushSpy.mock.calls.length - 1][2]
    expect(target).toBe('/runs/run-1?node=dynamic_worker.s%5B%2201%22%5D')
  })

  it('expands the compact Active Leases list for precise selection', async () => {
    const { wrapper } = await mountView()
    const gpu = card(wrapper, 'gpu-1')

    const toggle = gpu.get('[data-testid="lease-toggle"]')
    expect(toggle.text()).toBe('Active Leases (1)')
    expect(gpu.find('[data-testid="lease-list"]').exists()).toBe(false)

    await toggle.trigger('click')
    expect(gpu.get('[data-testid="lease-list"]').findAll('[data-testid="lease-row"]')).toHaveLength(1)

    await gpu.get('[data-testid="lease-row"]').trigger('click')
    expect(gpu.find('[data-testid="touch-lease-strip"]').exists()).toBe(true)
  })
})

describe('WorkersView.vue — placement failures funnel', () => {
  beforeEach(() => {
    stubHoverCapability(true)
    window.history.replaceState({}, '', '/')
  })
  afterEach(() => {
    vi.unstubAllGlobals()
    vi.restoreAllMocks()
  })

  it('lists each queued node with its six-dimension rejection badges', async () => {
    const { wrapper } = await mountView()
    const funnel = wrapper.get('[data-testid="placement-funnel"]')

    expect(funnel.text()).toContain('Placement Failures Funnel')
    expect(funnel.text()).toContain('run-3')
    expect(funnel.text()).toContain('worker.train')

    const badges = funnel.findAll('[data-testid="rejection-badge"]').map((badge) => badge.text())
    expect(badges).toContain('1 宿主机未启用')
    expect(badges).toContain('2 节点约束不匹配')
    expect(badges).toContain('1 节点空闲显卡不足')
    expect(badges).toContain('1 队首预留跳过')
    expect(badges).toHaveLength(4)

    const pushSpy = vi.spyOn(window.history, 'pushState')
    await funnel.get('[data-testid="funnel-run"]').trigger('click')
    const target = pushSpy.mock.calls[pushSpy.mock.calls.length - 1][2]
    expect(target).toBe('/runs/run-3?node=worker.train')
  })

  it('hides the funnel when the pending queue is empty', async () => {
    const body = workersFixture()
    body.pending_queue_depth = 0
    body.pending_claims = []
    const { wrapper } = await mountView(body)
    expect(wrapper.find('[data-testid="placement-funnel"]').exists()).toBe(false)
  })
})

describe('WorkersView.vue — visibility-aware polling', () => {
  const originalHidden = Object.getOwnPropertyDescriptor(document, 'hidden')
  let hidden = false
  let wrapper: VueWrapper | undefined

  beforeEach(() => {
    hidden = false
    Object.defineProperty(document, 'hidden', {
      configurable: true,
      get: () => hidden
    })
    stubHoverCapability(true)
    window.history.replaceState({}, '', '/')
    vi.useFakeTimers()
  })

  afterEach(() => {
    wrapper?.unmount()
    wrapper = undefined
    vi.useRealTimers()
    vi.unstubAllGlobals()
    vi.restoreAllMocks()
    if (originalHidden) {
      Object.defineProperty(document, 'hidden', originalHidden)
    } else {
      delete (document as unknown as Record<string, unknown>).hidden
    }
  })

  it('polls every 5s, pauses while hidden, refreshes once on restore and cleans up', async () => {
    const fetchMock = vi.fn(async () => jsonResponse(workersFixture()))
    vi.stubGlobal('fetch', fetchMock)
    const wsSpy = vi.fn()
    vi.stubGlobal('WebSocket', wsSpy)

    wrapper = mount(WorkersView)
    await settle()
    expect(fetchMock).toHaveBeenCalledTimes(1)

    await vi.advanceTimersByTimeAsync(5000)
    expect(fetchMock).toHaveBeenCalledTimes(2)

    hidden = true
    document.dispatchEvent(new Event('visibilitychange'))
    await vi.advanceTimersByTimeAsync(15000)
    expect(fetchMock).toHaveBeenCalledTimes(2)

    hidden = false
    document.dispatchEvent(new Event('visibilitychange'))
    await settle()
    expect(fetchMock).toHaveBeenCalledTimes(3)

    await vi.advanceTimersByTimeAsync(5000)
    expect(fetchMock).toHaveBeenCalledTimes(4)

    wrapper.unmount()
    wrapper = undefined
    await vi.advanceTimersByTimeAsync(15000)
    expect(fetchMock).toHaveBeenCalledTimes(4)

    // No unfiltered global sofa-events WebSocket in this view.
    expect(wsSpy).not.toHaveBeenCalled()
  })

  it('never overlaps polls while a request is in flight', async () => {
    let release: ((response: Response) => void) | undefined
    const fetchMock = vi.fn(
      () =>
        new Promise<Response>((resolve) => {
          release = resolve
        })
    )
    vi.stubGlobal('fetch', fetchMock)

    wrapper = mount(WorkersView)
    await settle()
    expect(fetchMock).toHaveBeenCalledTimes(1)

    await vi.advanceTimersByTimeAsync(15000)
    expect(fetchMock).toHaveBeenCalledTimes(1)

    release?.(jsonResponse(workersFixture()))
    await settle()
    await vi.advanceTimersByTimeAsync(5000)
    expect(fetchMock).toHaveBeenCalledTimes(2)
  })
})

function hostMetaFixture(hostname?: string, ip?: string, workerIndex = 0) {
  const body = workersFixture()
  const attrs = body.workers[workerIndex].attributes as Record<string, string>
  delete attrs.hostname
  delete attrs.ip
  if (hostname !== undefined) {
    attrs.hostname = hostname
  }
  if (ip !== undefined) {
    attrs.ip = ip
  }
  return body
}

describe('WorkersView.vue — worker host identity', () => {
  beforeEach(() => {
    stubHoverCapability(true)
    window.history.replaceState({}, '', '/')
  })
  afterEach(() => {
    vi.unstubAllGlobals()
    vi.restoreAllMocks()
    vi.useRealTimers()
    Reflect.deleteProperty(navigator, 'clipboard')
  })

  it('renders hostname and IP in the worker card header', async () => {
    const { wrapper } = await mountView()
    const meta = card(wrapper, 'cpu-1').get('[data-testid="worker-host-meta"]')

    expect(meta.get('[data-testid="worker-hostname"]').text()).toBe('cpu-1-host')
    const button = meta.get('[data-testid="worker-ip"]')
    expect(button.text()).toBe('10.0.0.11')
    expect(meta.text()).toContain('·')

    // C5: the IP is an actionable control, not plain text.
    expect(button.element.tagName).toBe('BUTTON')
    expect(button.attributes('type')).toBe('button')
    expect(button.attributes('title')).toBe('Copy IP 10.0.0.11')
  })

  it('titles the copy control with the address of its own worker', async () => {
    const { wrapper } = await mountView(hostMetaFixture('solo-host', '192.168.7.42'))
    const button = card(wrapper, 'cpu-1').get('[data-testid="worker-ip"]')

    // Interpolated rather than a constant string shared by every card.
    expect(button.attributes('title')).toBe('Copy IP 192.168.7.42')
  })

  it('omits the separator when only one identity value exists', async () => {
    const hostnameOnly = await mountView(hostMetaFixture('solo-host', undefined))
    const hostnameMeta = card(hostnameOnly.wrapper, 'cpu-1').get('[data-testid="worker-host-meta"]')
    expect(hostnameMeta.text()).toContain('solo-host')
    expect(hostnameMeta.text()).not.toContain('·')
    expect(hostnameMeta.find('[data-testid="worker-ip"]').exists()).toBe(false)

    const ipOnly = await mountView(hostMetaFixture(undefined, '10.9.9.9'))
    const ipMeta = card(ipOnly.wrapper, 'cpu-1').get('[data-testid="worker-host-meta"]')
    expect(ipMeta.get('[data-testid="worker-ip"]').text()).toBe('10.9.9.9')
    expect(ipMeta.text()).not.toContain('·')
    expect(ipMeta.find('[data-testid="worker-hostname"]').exists()).toBe(false)
  })

  it('omits worker-host-meta when both are missing', async () => {
    const body = hostMetaFixture('cpu-1-host', '10.0.0.11')
    delete (body.workers[1].attributes as Record<string, string>).hostname
    const { wrapper } = await mountView(body)

    expect(card(wrapper, 'gpu-1').find('[data-testid="worker-host-meta"]').exists()).toBe(false)
    expect(card(wrapper, 'cpu-1').find('[data-testid="worker-host-meta"]').exists()).toBe(true)
  })

  it('filters workers by IP fragment', async () => {
    const { wrapper } = await mountView()

    const search = wrapper.get('[data-testid="keyword-filter"]')
    // C5/US4: the placeholder advertises what the search actually matches.
    expect(search.attributes('placeholder')).toBe('hostname, ip, runtime, pool…')

    await search.setValue('0.0.1')
    await settle()

    expect(wrapper.find('[data-testid="worker-card-cpu-1"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="worker-card-gpu-1"]').exists()).toBe(false)
  })

  it('copies the IP and resets the label after 1.5s', async () => {
    const writeText = vi.fn(async () => undefined)
    Object.defineProperty(navigator, 'clipboard', { value: { writeText }, configurable: true })
    vi.useFakeTimers()

    const { wrapper } = await mountView()
    const button = card(wrapper, 'cpu-1').get('[data-testid="worker-ip"]')

    await button.trigger('click')
    await flushPromises()
    await nextTick()

    expect(writeText).toHaveBeenCalledWith('10.0.0.11')
    expect(button.text()).toBe('Copied')

    vi.advanceTimersByTime(1500)
    await nextTick()

    expect(button.text()).toBe('10.0.0.11')
  })

  it('does nothing when the clipboard API is unavailable', async () => {
    Reflect.deleteProperty(navigator, 'clipboard')
    vi.useFakeTimers()

    const { wrapper } = await mountView()
    const button = card(wrapper, 'cpu-1').get('[data-testid="worker-ip"]')

    await button.trigger('click')
    await flushPromises()
    await nextTick()

    // The label stays the raw IP and no reset timer is scheduled (only the poll interval).
    expect(button.text()).toBe('10.0.0.11')
    expect(vi.getTimerCount()).toBe(1)

    vi.advanceTimersByTime(2000)
    await nextTick()
    expect(button.text()).toBe('10.0.0.11')
  })

  it('restarts the confirmation window when the IP is copied again', async () => {
    const writeText = vi.fn(async () => undefined)
    Object.defineProperty(navigator, 'clipboard', { value: { writeText }, configurable: true })
    vi.useFakeTimers()

    const { wrapper } = await mountView()
    const button = card(wrapper, 'cpu-1').get('[data-testid="worker-ip"]')

    await button.trigger('click')
    await flushPromises()
    await nextTick()
    expect(button.text()).toBe('Copied')

    vi.advanceTimersByTime(1000)
    await nextTick()

    await button.trigger('click')
    await flushPromises()
    await nextTick()
    expect(writeText).toHaveBeenCalledTimes(2)

    // Crossing the first deadline must not revert: the first reset was cancelled.
    vi.advanceTimersByTime(600)
    await nextTick()
    expect(button.text()).toBe('Copied')

    // The second copy earned a full new 1500 ms window.
    vi.advanceTimersByTime(1000)
    await nextTick()
    expect(button.text()).toBe('10.0.0.11')
  })

  it('ignores a clipboard write that settles after unmount', async () => {
    let resolveWrite: (() => void) | undefined
    const writeText = vi.fn(
      () =>
        new Promise<void>((resolve) => {
          resolveWrite = resolve
        }),
    )
    Object.defineProperty(navigator, 'clipboard', { value: { writeText }, configurable: true })
    vi.useFakeTimers()

    const { wrapper } = await mountView()
    const button = card(wrapper, 'cpu-1').get('[data-testid="worker-ip"]')

    await button.trigger('click')
    expect(writeText).toHaveBeenCalledTimes(1)

    wrapper.unmount()
    resolveWrite?.()
    await flushPromises()
    await nextTick()

    // No state write and no reset timer may happen after disposal; only a live view
    // would keep a timer here.
    expect(vi.getTimerCount()).toBe(0)
    expect(button.text()).toBe('10.0.0.11')
  })

  it('clears an already-scheduled reset timer on unmount', async () => {
    const writeText = vi.fn(async () => undefined)
    Object.defineProperty(navigator, 'clipboard', { value: { writeText }, configurable: true })
    vi.useFakeTimers()

    const { wrapper } = await mountView()
    const button = card(wrapper, 'cpu-1').get('[data-testid="worker-ip"]')

    await button.trigger('click')
    await flushPromises()
    await nextTick()
    expect(button.text()).toBe('Copied')
    // poll interval + the 1500 ms copy reset.
    expect(vi.getTimerCount()).toBe(2)

    wrapper.unmount()

    // Removing `clearTimeout(copyResetTimer)` from the unmount hook must fail here.
    expect(vi.getTimerCount()).toBe(0)
    vi.advanceTimersByTime(5000)
    await nextTick()
    expect(button.text()).toBe('Copied')
  })

  it('keeps the label confirmed while a second copy is still pending', async () => {
    const resolvers: Array<() => void> = []
    const writeText = vi.fn(
      () =>
        new Promise<void>((resolve) => {
          resolvers.push(resolve)
        }),
    )
    Object.defineProperty(navigator, 'clipboard', { value: { writeText }, configurable: true })
    vi.useFakeTimers()

    const { wrapper } = await mountView()
    const button = card(wrapper, 'cpu-1').get('[data-testid="worker-ip"]')

    await button.trigger('click')
    resolvers.shift()?.()
    await flushPromises()
    await nextTick()
    expect(button.text()).toBe('Copied')

    vi.advanceTimersByTime(1000)
    await nextTick()

    // Second copy starts at t=1000 and stays in flight past the original deadline.
    await button.trigger('click')
    expect(writeText).toHaveBeenCalledTimes(2)
    expect(vi.getTimerCount()).toBe(1) // only the poll interval: the reset was pre-cleared

    vi.advanceTimersByTime(1000)
    await nextTick()
    // t=2000, past the first deadline: the stale reset must not have reverted the label.
    expect(button.text()).toBe('Copied')

    resolvers.shift()?.()
    await flushPromises()
    await nextTick()
    expect(button.text()).toBe('Copied')

    // The second copy earned a full new 1500 ms window from its own completion.
    vi.advanceTimersByTime(1499)
    await nextTick()
    expect(button.text()).toBe('Copied')
    vi.advanceTimersByTime(1)
    await nextTick()
    expect(button.text()).toBe('10.0.0.11')
  })

  it('keeps a single reset when overlapping clipboard writes settle', async () => {
    const resolvers: Array<() => void> = []
    const writeText = vi.fn(
      () =>
        new Promise<void>((resolve) => {
          resolvers.push(resolve)
        }),
    )
    Object.defineProperty(navigator, 'clipboard', { value: { writeText }, configurable: true })
    vi.useFakeTimers()

    const { wrapper } = await mountView()
    const button = card(wrapper, 'cpu-1').get('[data-testid="worker-ip"]')

    // Two writes are in flight at once: neither has settled when the second starts.
    await button.trigger('click')
    await button.trigger('click')
    expect(writeText).toHaveBeenCalledTimes(2)

    // The superseded write is the first to settle: it must publish nothing at all.
    resolvers[0]?.()
    await flushPromises()
    await nextTick()
    expect(button.text()).toBe('10.0.0.11')
    expect(vi.getTimerCount()).toBe(1) // the poll interval only

    vi.advanceTimersByTime(500)
    await nextTick()

    resolvers[1]?.()
    await flushPromises()
    await nextTick()
    expect(button.text()).toBe('Copied')
    // poll interval + exactly one copy reset; an orphaned second handle must not exist.
    expect(vi.getTimerCount()).toBe(2)

    // t=1500 is where the superseded copy's own deadline would have fired.
    vi.advanceTimersByTime(1000)
    await nextTick()
    expect(button.text()).toBe('Copied')

    // The surviving reset belongs to the newest completion, which settled at t=500.
    vi.advanceTimersByTime(499)
    await nextTick()
    expect(button.text()).toBe('Copied')
    vi.advanceTimersByTime(1)
    await nextTick()
    expect(button.text()).toBe('10.0.0.11')
  })

  it('keeps no orphan reset when a stale write settles after the newest one', async () => {
    const resolvers: Array<() => void> = []
    const writeText = vi.fn(
      () =>
        new Promise<void>((resolve) => {
          resolvers.push(resolve)
        }),
    )
    Object.defineProperty(navigator, 'clipboard', { value: { writeText }, configurable: true })
    vi.useFakeTimers()

    const { wrapper } = await mountView()
    const button = card(wrapper, 'cpu-1').get('[data-testid="worker-ip"]')

    await button.trigger('click')
    await button.trigger('click')
    expect(writeText).toHaveBeenCalledTimes(2)

    // The newest write settles first and owns the confirmation window.
    resolvers[1]?.()
    await flushPromises()
    await nextTick()
    expect(button.text()).toBe('Copied')
    expect(vi.getTimerCount()).toBe(2)

    // The older write settles afterwards: it must not re-arm or replace the reset.
    vi.advanceTimersByTime(500)
    await nextTick()
    resolvers[0]?.()
    await flushPromises()
    await nextTick()
    expect(vi.getTimerCount()).toBe(2)

    // Unmounting before the deadline must leave nothing behind, orphan included.
    wrapper.unmount()
    expect(vi.getTimerCount()).toBe(0)
    vi.advanceTimersByTime(5000)
    await nextTick()
    expect(button.text()).toBe('Copied')
  })

  it('cancels the previous reset even when the second copy is rejected', async () => {
    const writeText = vi
      .fn<() => Promise<void>>()
      .mockResolvedValueOnce(undefined)
      .mockRejectedValueOnce(new Error('denied'))
    Object.defineProperty(navigator, 'clipboard', { value: { writeText }, configurable: true })
    vi.useFakeTimers()

    const { wrapper } = await mountView()
    const button = card(wrapper, 'cpu-1').get('[data-testid="worker-ip"]')

    await button.trigger('click')
    await flushPromises()
    await nextTick()
    expect(button.text()).toBe('Copied')

    vi.advanceTimersByTime(1000)
    await nextTick()

    await button.trigger('click')
    await flushPromises()
    await nextTick()
    expect(writeText).toHaveBeenCalledTimes(2)

    // The failed second write still cleared the first deadline, so nothing re-arms
    // a reset and the label keeps the state it had.
    expect(vi.getTimerCount()).toBe(1) // the poll interval only
    vi.advanceTimersByTime(2000)
    await nextTick()
    expect(button.text()).toBe('Copied')
  })
})

function taintWorker(
  processId: string,
  options: { status?: string; taints?: string[]; activeSlots?: number } = {}
) {
  const activeSlots = options.activeSlots ?? 0
  return {
    process_id: processId,
    app_id: 'sofa-worker',
    status: options.status ?? 'HEALTHY',
    allow_host_sandbox: false,
    attributes: {
      os: 'linux',
      arch: 'amd64',
      hostname: `${processId}-host`,
      ip: '10.0.0.21',
      runtime: 'docker'
    },
    resources: {
      total_milli_cpu: 8000,
      allocatable_milli_cpu: 8000,
      used_milli_cpu: 0,
      total_memory_bytes: 8 * GiB,
      allocatable_memory_bytes: 8 * GiB,
      used_memory_bytes: 0,
      active_slots: activeSlots,
      max_concurrency: 4
    },
    active_leases: [],
    devices: [],
    taints: options.taints ?? []
  }
}

function taintFleet(workers: ReturnType<typeof taintWorker>[], pendingClaims: unknown[] = []) {
  return {
    workers,
    pending_queue_depth: pendingClaims.length,
    pending_claims: pendingClaims
  }
}

function taintedClaim(tainted: number) {
  return {
    lease_key: 'claim-tainted',
    run_id: 'run-tainted',
    node_addr: 'worker.tainted',
    milli_cpu: 1000,
    memory_bytes: GiB,
    requested_gpu_count: 0,
    require_host_sandbox: false,
    requested_at: '2026-01-01T00:00:00Z',
    attempts: 1,
    last_rejections: {
      unhealthy_or_dead: 0,
      host_disabled: 0,
      constraint: 0,
      cpu_memory: 0,
      device: 0,
      active_drain: 0,
      tainted
    }
  }
}

describe('WorkersView.vue — worker taints', () => {
  beforeEach(() => {
    stubHoverCapability(true)
    window.history.replaceState({}, '', '/')
  })
  afterEach(() => {
    vi.useRealTimers()
    vi.unstubAllGlobals()
    vi.restoreAllMocks()
  })

  it('renders worker taints, Draining vs Drained badge, and read-only DEAD taints', async () => {
    const { wrapper } = await mountView(
      taintFleet([
        taintWorker('w-draining', { taints: ['upgrading'], activeSlots: 2 }),
        taintWorker('w-drained', { taints: ['upgrading'], activeSlots: 0 }),
        taintWorker('w-dead', { status: 'DEAD', taints: ['upgrading'], activeSlots: 0 })
      ])
    )

    const draining = card(wrapper, 'w-draining')
    const drainingRegion = draining.get('[data-testid="worker-taints"]')
    const drainingPill = drainingRegion.get('.taint-pill')
    expect(drainingPill.text()).toContain('upgrading')
    expect(drainingRegion.find('.runtime-pill').exists()).toBe(false)
    expect(draining.get('[data-testid="worker-draining-badge"]').text()).toBe('Draining (2 active)')
    expect(draining.find('[data-testid="worker-drained-badge"]').exists()).toBe(false)

    const drained = card(wrapper, 'w-drained')
    expect(drained.get('[data-testid="worker-taints"]').text()).toContain('upgrading')
    expect(drained.get('[data-testid="worker-drained-badge"]').text()).toBe('Drained')
    expect(drained.text()).not.toContain('Draining')

    const dead = card(wrapper, 'w-dead')
    expect(dead.get('[data-testid="worker-taints"]').findAll('.taint-pill')).toHaveLength(1)
    expect(dead.find('[data-testid="open-add-taint"]').exists()).toBe(false)
    expect(dead.find('[data-testid="remove-taint-upgrading"]').exists()).toBe(false)
    expect(dead.find('[data-testid="clear-worker-taints"]').exists()).toBe(false)
    expect(dead.find('[data-testid="worker-drained-badge"]').exists()).toBe(false)
  })

  it('adds, removes, validates and clears taints', async () => {
    let currentTaints: string[] = []
    let patchCalls = 0
    let putCalls = 0
    const snapshot = () =>
      jsonResponse({
        process_id: 'gpu-1',
        status: 'HEALTHY',
        taints: [...currentTaints],
        previous_taints: [],
        active_slots: 0,
        max_concurrency: 4,
        drained: currentTaints.length > 0
      })
    const fetchMock = vi.fn(async (_input: RequestInfo | URL, init?: RequestInit) => {
      const method = (init?.method ?? 'GET').toUpperCase()
      if (method === 'GET') {
        return jsonResponse(taintFleet([taintWorker('gpu-1', { taints: [...currentTaints] })]))
      }
      const body = JSON.parse(String(init?.body ?? '{}')) as {
        add?: string[]
        remove?: string[]
        taints?: string[]
      }
      if (method === 'PATCH') {
        patchCalls += 1
        const add = body.add ?? []
        const remove = body.remove ?? []
        currentTaints = Array.from(
          new Set([...currentTaints.filter((token) => !remove.includes(token)), ...add])
        ).sort()
        return snapshot()
      }
      if (method === 'PUT') {
        putCalls += 1
        currentTaints = [...(body.taints ?? [])].sort()
        return snapshot()
      }
      return jsonResponse({ error: 'unexpected request' }, 404)
    })
    vi.stubGlobal('fetch', fetchMock)
    const wrapper = mount(WorkersView)
    mounted.push(wrapper)
    await flushPromises()

    expect(card(wrapper, 'gpu-1').get('[data-testid="worker-taints"]').text()).toContain('Untainted')

    await card(wrapper, 'gpu-1').get('[data-testid="open-add-taint"]').trigger('click')
    const input = () => card(wrapper, 'gpu-1').get('[data-testid="add-taint-input"]')

    await input().setValue('bad taint!')
    await card(wrapper, 'gpu-1').get('[data-testid="submit-add-taint"]').trigger('click')
    await flushPromises()
    expect(patchCalls).toBe(0)
    expect(card(wrapper, 'gpu-1').get('[data-testid="taint-validation-error"]').text()).toContain(
      'Invalid taint name'
    )

    await input().setValue('a,,b')
    await card(wrapper, 'gpu-1').get('[data-testid="submit-add-taint"]').trigger('click')
    await flushPromises()
    expect(patchCalls).toBe(0)
    expect(card(wrapper, 'gpu-1').get('[data-testid="taint-validation-error"]').text()).toContain(
      'empty segment'
    )

    await input().trigger('keydown', { key: 'Escape' })
    await nextTick()
    expect(card(wrapper, 'gpu-1').find('[data-testid="add-taint-input"]').exists()).toBe(false)

    await card(wrapper, 'gpu-1').get('[data-testid="open-add-taint"]').trigger('click')
    await input().setValue('upgrading, canary, upgrading')
    await input().trigger('keydown', { key: 'Enter' })
    await flushPromises()
    expect(patchCalls).toBe(1)
    const addCall = fetchMock.mock.calls.find(([, init]) => init?.method === 'PATCH')
    expect(addCall?.[0]).toBe('/api/v1/workers/gpu-1/taints')
    expect(JSON.parse(String(addCall?.[1]?.body))).toEqual({ add: ['canary', 'upgrading'] })
    expect(card(wrapper, 'gpu-1').get('[data-testid="worker-taints"]').text()).toContain('canary')

    await card(wrapper, 'gpu-1').get('[data-testid="remove-taint-canary"]').trigger('click')
    await flushPromises()
    expect(patchCalls).toBe(2)
    const removeCall = fetchMock.mock.calls.filter(([, init]) => init?.method === 'PATCH')[1]
    expect(JSON.parse(String(removeCall?.[1]?.body))).toEqual({ remove: ['canary'] })

    await card(wrapper, 'gpu-1').get('[data-testid="clear-worker-taints"]').trigger('click')
    await flushPromises()
    expect(putCalls).toBe(1)
    const putCall = fetchMock.mock.calls.find(([, init]) => init?.method === 'PUT')
    expect(putCall?.[0]).toBe('/api/v1/workers/gpu-1/taints')
    expect(JSON.parse(String(putCall?.[1]?.body))).toEqual({ taints: [] })
    expect(card(wrapper, 'gpu-1').get('[data-testid="worker-taints"]').text()).toContain('Untainted')
  })

  it('survives an in-flight poll without reverting optimistic taints', async () => {
    vi.useFakeTimers()
    let getCalls = 0
    let releaseStale!: (value: Response) => void
    const stale = new Promise<Response>((resolve) => {
      releaseStale = resolve
    })
    const fetchMock = vi.fn(async (_input: RequestInfo | URL, init?: RequestInit) => {
      const method = (init?.method ?? 'GET').toUpperCase()
      if (method === 'PATCH') {
        return jsonResponse({
          process_id: 'gpu-1',
          status: 'HEALTHY',
          taints: ['upgrading'],
          previous_taints: [],
          active_slots: 0,
          max_concurrency: 4,
          drained: true
        })
      }
      getCalls += 1
      if (getCalls === 1) {
        return jsonResponse(taintFleet([taintWorker('gpu-1')]))
      }
      if (getCalls === 2) {
        return stale
      }
      return jsonResponse(taintFleet([taintWorker('gpu-1', { taints: ['upgrading'] })]))
    })
    vi.stubGlobal('fetch', fetchMock)
    const wrapper = mount(WorkersView)
    mounted.push(wrapper)
    await settle()
    expect(getCalls).toBe(1)

    // The 5s poll starts and is left hanging, so `inFlight` stays true with a stale payload.
    await vi.advanceTimersByTimeAsync(5000)
    expect(getCalls).toBe(2)

    await card(wrapper, 'gpu-1').get('[data-testid="open-add-taint"]').trigger('click')
    await card(wrapper, 'gpu-1').get('[data-testid="add-taint-input"]').setValue('upgrading')
    await card(wrapper, 'gpu-1').get('[data-testid="submit-add-taint"]').trigger('click')
    await settle()
    expect(fetchMock.mock.calls.some(([, init]) => init?.method === 'PATCH')).toBe(true)
    expect(card(wrapper, 'gpu-1').get('[data-testid="worker-taints"]').text()).toContain('upgrading')

    // Releasing the stale poll (empty taints) must trigger the queued re-fetch, never a rollback.
    releaseStale(jsonResponse(taintFleet([taintWorker('gpu-1')])))
    await settle()
    await vi.advanceTimersByTimeAsync(0)
    await settle()

    expect(getCalls).toBe(3)
    const region = card(wrapper, 'gpu-1').get('[data-testid="worker-taints"]')
    expect(region.text()).toContain('upgrading')
    expect(region.text()).not.toContain('Untainted')
  })

  it('filters fleet by taint status (tainted / untainted / drained) and displays tainted rejection funnel', async () => {
    const { wrapper } = await mountView(
      taintFleet(
        [
          taintWorker('w-tainted', { taints: ['upgrading'], activeSlots: 1 }),
          taintWorker('w-drained', { taints: ['upgrading'], activeSlots: 0 }),
          taintWorker('w-clean', { taints: [], activeSlots: 2 })
        ],
        [taintedClaim(2)]
      )
    )

    const funnel = wrapper.get('[data-testid="placement-funnel"]')
    const summaryBadges = funnel
      .findAll('[data-testid="funnel-summary-badge"]')
      .map((badge) => badge.text())
    expect(summaryBadges).toContain('2 污点不匹配')
    const claimBadges = funnel
      .findAll('[data-testid="rejection-badge"]')
      .map((badge) => badge.text())
    expect(claimBadges).toContain('2 污点不匹配')

    const visibleIds = () =>
      wrapper
        .findAll('[data-testid^="worker-card-"]')
        .map((node) => node.attributes('data-testid'))
    const filter = wrapper.get('[data-testid="taint-filter"]')
    expect((filter.element as HTMLSelectElement).options).toHaveLength(4)

    await filter.setValue('tainted')
    expect(visibleIds()).toEqual(['worker-card-w-tainted', 'worker-card-w-drained'])

    await filter.setValue('untainted')
    expect(visibleIds()).toEqual(['worker-card-w-clean'])

    await filter.setValue('drained')
    expect(visibleIds()).toEqual(['worker-card-w-drained'])

    await filter.setValue('')
    expect(visibleIds()).toHaveLength(3)

    await wrapper.get('[data-testid="keyword-filter"]').setValue('upgrading')
    expect(visibleIds()).toEqual(['worker-card-w-tainted', 'worker-card-w-drained'])
  })
})
