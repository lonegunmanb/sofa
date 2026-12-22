import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { mount, flushPromises, type VueWrapper } from '@vue/test-utils'
import App from '../App.vue'
import { navigateTo } from '../router'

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

  emitMessage(data: unknown) {
    this.onmessage?.(new MessageEvent('message', { data: JSON.stringify(data) }))
  }
}

function json(body: unknown, status = 200): Response {
  return {
    ok: status >= 200 && status < 300,
    status,
    json: async () => body,
    text: async () => JSON.stringify(body)
  } as unknown as Response
}

interface RecordedRequest {
  url: string
  method: string
  body: unknown
}

function installFetch(router: (req: RecordedRequest) => Response) {
  const recorded: RecordedRequest[] = []
  const mock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const req: RecordedRequest = {
      url: String(input),
      method: init?.method ?? 'GET',
      body: typeof init?.body === 'string' ? JSON.parse(init.body) : init?.body
    }
    recorded.push(req)
    return router(req)
  })
  globalThis.fetch = mock as unknown as typeof fetch
  return { mock, recorded }
}

const mountedWrappers: VueWrapper<unknown>[] = []

function mountTracked(component: unknown): VueWrapper<unknown> {
  const wrapper = mount(component as never) as unknown as VueWrapper<unknown>
  mountedWrappers.push(wrapper)
  return wrapper
}

function baseRouter(systemState: () => Record<string, unknown>) {
  return (req: RecordedRequest): Response => {
    if (req.url === '/api/v1/system/pause' && req.method === 'GET') {
      return json(systemState())
    }
    if (req.url === '/api/v1/system/emergency-stop' && req.method === 'POST') {
      const body = req.body as { reason?: string } | undefined
      return json({
        paused: true,
        estop: true,
        pause_source: 'estop',
        reason: body?.reason ?? '',
        killed_leases: 3,
        global_paused_count: 2,
        manual_paused_count: 1,
        affected_run_ids: ['run-a', 'run-b'],
        worker_acks: [
          { worker_app_id: 'worker-1:6800', process_id: 'w1', killed_leases: 2 },
          { worker_app_id: 'worker-2:6800', process_id: 'w2', killed_leases: 1 }
        ],
        unreachable_workers: ['worker-3:6800']
      })
    }
    if (req.url === '/api/v1/system/resume' && req.method === 'POST') {
      return json({
        paused: false,
        estop: false,
        global_paused_count: 0,
        manual_paused_count: 1,
        resumed_run_ids: ['run-a', 'run-b']
      })
    }
    if (req.url.startsWith('/api/v1/decisions')) return json({ count: 0, decisions: [] })
    if (req.url.startsWith('/api/v1/runs')) return json({ runs: [] })
    if (req.url.startsWith('/api/v1/envs')) return json({ envs: [] })
    if (req.url.startsWith('/api/v1/secrets')) return json({ secrets: [] })
    return json({})
  }
}

describe('global emergency stop UI', () => {
  const originalFetch = globalThis.fetch
  const originalWS = globalThis.WebSocket

  beforeEach(() => {
    MockWebSocket.instances = []
    window.sessionStorage.clear()
    window.localStorage.clear()
    window.history.replaceState({}, '', '/')
    navigateTo('/settings')
    globalThis.WebSocket = MockWebSocket as unknown as typeof WebSocket
  })

  afterEach(() => {
    mountedWrappers.splice(0).forEach((wrapper) => {
      try {
        wrapper.unmount()
      } catch {
        // ignore double-unmount
      }
    })
    globalThis.fetch = originalFetch
    globalThis.WebSocket = originalWS
    vi.restoreAllMocks()
  })

  it('confirms E-Stop in a modal, posts the reason, and shows the E-Stop banner until resume', async () => {
    let systemState: Record<string, unknown> = {
      paused: false,
      estop: false,
      global_paused_count: 0,
      manual_paused_count: 1
    }
    const { recorded } = installFetch(baseRouter(() => systemState))

    const wrapper = mountTracked(App)
    await flushPromises()

    const button = wrapper.find('[data-testid="system-estop-button"]')
    expect(button.exists()).toBe(true)
    expect(wrapper.find('[data-testid="system-estop-banner"]').exists()).toBe(false)

    await button.trigger('click')
    await flushPromises()
    expect(wrapper.find('[data-testid="system-estop-modal"]').exists()).toBe(true)

    await wrapper.find('[data-testid="system-estop-reason"]').setValue('runaway tokens')
    await wrapper.find('[data-testid="system-estop-confirm"]').trigger('click')
    await flushPromises()

    const estopRequest = recorded.find(
      (r) => r.url === '/api/v1/system/emergency-stop' && r.method === 'POST'
    )
    expect(estopRequest).toBeTruthy()
    expect(estopRequest!.body).toEqual({ reason: 'runaway tokens' })
    expect(wrapper.find('[data-testid="system-estop-modal"]').exists()).toBe(false)

    const banner = wrapper.find('[data-testid="system-estop-banner"]')
    expect(banner.exists()).toBe(true)
    expect(banner.text()).toContain('EMERGENCY STOP ACTIVE')
    expect(banner.text()).toContain('runaway tokens')
    expect(wrapper.find('[data-testid="system-estop-killed-leases"]').text()).toContain('3')
    expect(banner.text()).toContain('worker-1:6800')
    expect(wrapper.find('[data-testid="system-estop-unreachable"]').text()).toContain(
      'worker-3:6800'
    )

    await wrapper.find('[data-testid="system-estop-resume-button"]').trigger('click')
    await flushPromises()
    expect(recorded.some((r) => r.url === '/api/v1/system/resume' && r.method === 'POST')).toBe(
      true
    )
    expect(wrapper.find('[data-testid="system-estop-banner"]').exists()).toBe(false)
  })

  it('cancels the E-Stop modal without posting', async () => {
    const { recorded } = installFetch(
      baseRouter(() => ({ paused: false, estop: false, global_paused_count: 0, manual_paused_count: 0 }))
    )

    const wrapper = mountTracked(App)
    await flushPromises()

    await wrapper.find('[data-testid="system-estop-button"]').trigger('click')
    await flushPromises()
    await wrapper.find('[data-testid="system-estop-cancel"]').trigger('click')
    await flushPromises()

    expect(wrapper.find('[data-testid="system-estop-modal"]').exists()).toBe(false)
    expect(recorded.some((r) => r.url === '/api/v1/system/emergency-stop')).toBe(false)
  })

  it('shows the E-Stop banner from a system_pause_changed websocket broadcast', async () => {
    installFetch(
      baseRouter(() => ({ paused: false, estop: false, global_paused_count: 0, manual_paused_count: 0 }))
    )

    const wrapper = mountTracked(App)
    await flushPromises()
    expect(wrapper.find('[data-testid="system-estop-banner"]').exists()).toBe(false)

    const socket = MockWebSocket.instances[0]
    expect(socket).toBeTruthy()
    socket.emitMessage({
      topic: 'sofa.system.events',
      type: 'system_pause_changed',
      timestamp: '2026-12-22T10:00:00Z',
      payload: {
        paused: true,
        estop: true,
        pause_source: 'estop',
        killed_leases: 2,
        global_paused_count: 2,
        manual_paused_count: 1,
        unreachable_workers: ['worker-9:6800']
      }
    })
    await flushPromises()

    const banner = wrapper.find('[data-testid="system-estop-banner"]')
    expect(banner.exists()).toBe(true)
    expect(wrapper.find('[data-testid="system-estop-killed-leases"]').text()).toContain('2')
    expect(wrapper.find('[data-testid="system-estop-unreachable"]').text()).toContain(
      'worker-9:6800'
    )
    expect(wrapper.find('[data-testid="system-estop-button"]').attributes('disabled')).toBeDefined()
  })

  it('retains unconfirmed worker discovery and registry latch warnings after a reload', async () => {
    const systemState = {
      paused: true,
      estop: true,
      pause_source: 'estop',
      reason: 'reload estop',
      killed_leases: 0,
      global_paused_count: 1,
      manual_paused_count: 0,
      generation: 4,
      worker_estop_status: 'discovery_failed',
      worker_discovery_error: 'registry actor unavailable',
      registry_latch_error: 'registry write timed out'
    }
    installFetch(baseRouter(() => systemState))

    const wrapper = mountTracked(App)
    await flushPromises()

    const banner = wrapper.find('[data-testid="system-estop-banner"]')
    expect(banner.exists()).toBe(true)
    const discovery = wrapper.find('[data-testid="system-estop-discovery-failed"]')
    expect(discovery.exists()).toBe(true)
    expect(discovery.text()).toContain('UNCONFIRMED')
    expect(discovery.text()).toContain('registry actor unavailable')
    const latch = wrapper.find('[data-testid="system-estop-registry-latch-error"]')
    expect(latch.exists()).toBe(true)
    expect(latch.text()).toContain('registry write timed out')
    expect(wrapper.find('[data-testid="system-estop-confirmed-zero"]').exists()).toBe(false)
  })

  it('shows pending worker fan-out instead of confirming zero', async () => {
    installFetch(
      baseRouter(() => ({
        paused: true,
        estop: true,
        pause_source: 'estop',
        reason: 'pending estop',
        worker_estop_status: 'pending',
        generation: 2
      }))
    )

    const wrapper = mountTracked(App)
    await flushPromises()

    const pending = wrapper.find('[data-testid="system-estop-pending"]')
    expect(pending.exists()).toBe(true)
    expect(pending.text()).toContain('unconfirmed')
  })

})
