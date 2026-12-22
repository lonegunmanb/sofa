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
    if (req.url === '/api/v1/system/pause' && req.method === 'POST') {
      return json({
        paused: true,
        global_paused_count: 3,
        manual_paused_count: 2,
        affected_run_ids: ['run-b', 'run-d', 'run-e']
      })
    }
    if (req.url === '/api/v1/system/resume' && req.method === 'POST') {
      return json({
        paused: false,
        global_paused_count: 0,
        manual_paused_count: 2,
        resumed_run_ids: ['run-b', 'run-d', 'run-e']
      })
    }
    if (req.url.startsWith('/api/v1/decisions')) return json({ count: 0, decisions: [] })
    if (req.url.startsWith('/api/v1/runs')) return json({ runs: [] })
    if (req.url.startsWith('/api/v1/envs')) return json({ envs: [] })
    if (req.url.startsWith('/api/v1/secrets')) return json({ secrets: [] })
    return json({})
  }
}

describe('global system pause UI', () => {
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

  it('shows paused status with separate global and manual counts and resumes via topbar button', async () => {
    let paused = true
    const { recorded } = installFetch((req) => baseRouter(() => ({ paused, global_paused_count: 2, manual_paused_count: 1, reason: 'maintenance' }))(req))

    const wrapper = mountTracked(App)
    await flushPromises()

    const banner = wrapper.find('[data-testid="system-pause-banner"]')
    expect(banner.exists()).toBe(true)
    expect(banner.text()).toContain('System paused')
    expect(banner.text()).toContain('maintenance')
    expect(wrapper.find('[data-testid="system-global-paused-count"]').text()).toContain('2')
    expect(wrapper.find('[data-testid="system-manual-paused-count"]').text()).toContain('1')

    const button = wrapper.find('[data-testid="system-pause-button"]')
    expect(button.text()).toBe('Resume All')

    await button.trigger('click')
    await flushPromises()
    paused = false

    expect(recorded.some((r) => r.url === '/api/v1/system/resume' && r.method === 'POST')).toBe(true)
    expect(wrapper.find('[data-testid="system-pause-banner"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="system-pause-button"]').text()).toBe('Pause All')
    // Manual paused count survives global resume.
    expect(wrapper.find('[data-testid="system-manual-paused-count"]').exists()).toBe(false)
  })

  it('pauses globally from the idle state and renders affected counts', async () => {
    const { recorded } = installFetch(baseRouter(() => ({ paused: false, global_paused_count: 0, manual_paused_count: 2 })))

    const wrapper = mountTracked(App)
    await flushPromises()
    expect(wrapper.find('[data-testid="system-pause-banner"]').exists()).toBe(false)
    const button = wrapper.find('[data-testid="system-pause-button"]')
    expect(button.text()).toBe('Pause All')

    await button.trigger('click')
    await flushPromises()

    const pauseRequest = recorded.find((r) => r.url === '/api/v1/system/pause' && r.method === 'POST')
    expect(pauseRequest).toBeTruthy()
    expect(pauseRequest!.body).toEqual({})
    expect(wrapper.find('[data-testid="system-pause-banner"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="system-global-paused-count"]').text()).toBe('Global paused: 3')
    expect(wrapper.find('[data-testid="system-manual-paused-count"]').text()).toBe('Manual paused: 2')
    expect(wrapper.find('[data-testid="system-pause-button"]').text()).toBe('Resume All')
  })

  it('updates live from a system_pause_changed websocket broadcast', async () => {
    installFetch(baseRouter(() => ({ paused: false, global_paused_count: 0, manual_paused_count: 1 })))

    const wrapper = mountTracked(App)
    await flushPromises()

    const socket = MockWebSocket.instances[0]
    expect(socket).toBeTruthy()
    expect(socket.url).toContain('sofa.system.events')
    expect(wrapper.find('[data-testid="system-pause-banner"]').exists()).toBe(false)

    socket.emitMessage({
      topic: 'sofa.system.events',
      type: 'system_pause_changed',
      timestamp: '2026-12-05T10:00:00Z',
      payload: { paused: true, global_paused_count: 4, manual_paused_count: 1 }
    })
    await flushPromises()

    expect(wrapper.find('[data-testid="system-pause-banner"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="system-global-paused-count"]').text()).toBe('Global paused: 4')
    expect(wrapper.find('[data-testid="system-manual-paused-count"]').text()).toBe('Manual paused: 1')
    expect(wrapper.find('[data-testid="system-pause-button"]').text()).toBe('Resume All')

    socket.emitMessage({
      topic: 'sofa.system.events',
      type: 'system_pause_changed',
      timestamp: '2026-12-05T10:00:05Z',
      payload: { paused: false, global_paused_count: 0, manual_paused_count: 1 }
    })
    await flushPromises()

    expect(wrapper.find('[data-testid="system-pause-banner"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="system-pause-button"]').text()).toBe('Pause All')
  })

  it('renders per-run transition failures from failed_runs', async () => {
    installFetch(
      baseRouter(() => ({
        paused: true,
        global_paused_count: 2,
        manual_paused_count: 1,
        reason: 'maintenance',
        failed_runs: { 'run-x': 'timeout while pausing', 'run-y': 'worker unavailable' }
      }))
    )

    const wrapper = mountTracked(App)
    await flushPromises()

    const failed = wrapper.find('[data-testid="system-pause-failed-runs"]')
    expect(failed.exists()).toBe(true)
    expect(failed.text()).toContain('run-x: timeout while pausing')
    expect(failed.text()).toContain('run-y: worker unavailable')
    expect(wrapper.find('[data-testid="system-global-paused-count"]').text()).toBe('Global paused: 2')
    expect(wrapper.find('[data-testid="system-manual-paused-count"]').text()).toBe('Manual paused: 1')
  })

  it('refreshes authoritative status on websocket open after missing a pause broadcast', async () => {
    let state: Record<string, unknown> = {
      paused: false,
      global_paused_count: 0,
      manual_paused_count: 1,
      generation: 1,
      updated_at: '2026-12-05T10:00:00Z'
    }
    const { recorded } = installFetch(baseRouter(() => state))

    vi.useFakeTimers()
    try {
      const wrapper = mountTracked(App)
      await flushPromises()
      expect(wrapper.find('[data-testid="system-pause-banner"]').exists()).toBe(false)

      const initial = MockWebSocket.instances[0]
      initial.onopen?.(new Event('open'))
      await flushPromises()
      const getsAfterOpen = recorded.filter(
        (r) => r.url === '/api/v1/system/pause' && r.method === 'GET'
      ).length
      expect(getsAfterOpen).toBeGreaterThanOrEqual(2)

      // The pause broadcast is missed while the socket is offline.
      state = {
        paused: true,
        reason: 'maintenance',
        global_paused_count: 3,
        manual_paused_count: 1,
        generation: 2,
        updated_at: '2026-12-05T10:00:05Z'
      }
      initial.onclose?.(new CloseEvent('close'))
      await vi.advanceTimersByTimeAsync(500)
      expect(MockWebSocket.instances).toHaveLength(2)

      const reconnected = MockWebSocket.instances[1]
      reconnected.onopen?.(new Event('open'))
      await flushPromises()

      expect(wrapper.find('[data-testid="system-pause-banner"]').exists()).toBe(true)
      expect(wrapper.find('[data-testid="system-global-paused-count"]').text()).toBe('Global paused: 3')
      expect(wrapper.find('[data-testid="system-manual-paused-count"]').text()).toBe('Manual paused: 1')
      const totalGets = recorded.filter(
        (r) => r.url === '/api/v1/system/pause' && r.method === 'GET'
      ).length
      expect(totalGets).toBeGreaterThanOrEqual(3)
    } finally {
      vi.useRealTimers()
    }
  })

  it('shows authoritative failed-target progress from a pending POST without reload', async () => {
    installFetch((req) => {
      if (req.url === '/api/v1/system/pause' && req.method === 'GET') {
        return json({ paused: false, global_paused_count: 0, manual_paused_count: 0 })
      }
      if (req.url === '/api/v1/system/pause' && req.method === 'POST') {
        return json({
          paused: true,
          reason: 'maintenance',
          generation: 6,
          revision: 1,
          updated_at: '2026-12-05T10:00:01Z',
          global_paused_count: 1,
          manual_paused_count: 0,
          affected_run_ids: ['run-ok'],
          applied_run_ids: ['run-ok'],
          pending_run_ids: ['run-pending'],
          pending_count: 1,
          failed_runs: {}
        })
      }
      if (req.url.startsWith('/api/v1/decisions')) return json({ count: 0, decisions: [] })
      if (req.url.startsWith('/api/v1/runs')) return json({ runs: [] })
      return json({})
    })

    const wrapper = mountTracked(App)
    await flushPromises()
    await wrapper.find('[data-testid="system-pause-button"]').trigger('click')
    await flushPromises()

    expect(wrapper.find('[data-testid="system-pause-banner"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="system-pending-count"]').text()).toBe('Pending: 1')
    expect(wrapper.find('[data-testid="system-pause-failed-runs"]').exists()).toBe(false)

    const socket = MockWebSocket.instances[0]
    socket.emitMessage({
      topic: 'sofa.system.events',
      type: 'system_pause_changed',
      timestamp: '2026-12-05T10:00:02Z',
      payload: {
        paused: true,
        reason: 'maintenance',
        generation: 6,
        revision: 2,
        updated_at: '2026-12-05T10:00:02Z',
        global_paused_count: 1,
        manual_paused_count: 0,
        affected_run_ids: ['run-ok'],
        applied_run_ids: ['run-ok'],
        pending_run_ids: [],
        pending_count: 0,
        failed_runs: { 'run-pending': 'sidecar unavailable' }
      }
    })
    await flushPromises()

    expect(wrapper.find('[data-testid="system-pending-count"]').exists()).toBe(false)
    const failed = wrapper.find('[data-testid="system-pause-failed-runs"]')
    expect(failed.exists()).toBe(true)
    expect(failed.text()).toContain('run-pending: sidecar unavailable')
    expect(wrapper.find('[data-testid="system-global-paused-count"]').text()).toBe('Global paused: 1')
  })

  it('polls authoritative progress while transition targets remain pending', async () => {
    let authoritative = false
    let statusGets = 0
    installFetch((req) => {
      if (req.url === '/api/v1/system/pause' && req.method === 'GET') {
        statusGets += 1
        if (!authoritative) {
          return json({ paused: false, global_paused_count: 0, manual_paused_count: 0 })
        }
        return json({
          paused: true,
          reason: 'maintenance',
          generation: 7,
          revision: 2,
          updated_at: '2026-12-05T10:01:02Z',
          global_paused_count: 2,
          manual_paused_count: 0,
          affected_run_ids: ['run-a'],
          applied_run_ids: ['run-a'],
          pending_run_ids: [],
          pending_count: 0,
          failed_runs: { 'run-b': 'run actor unreachable' }
        })
      }
      if (req.url === '/api/v1/system/pause' && req.method === 'POST') {
        return json({
          paused: true,
          reason: 'maintenance',
          generation: 7,
          revision: 1,
          updated_at: '2026-12-05T10:01:01Z',
          global_paused_count: 2,
          manual_paused_count: 0,
          affected_run_ids: ['run-a', 'run-b'],
          applied_run_ids: ['run-a'],
          pending_run_ids: ['run-b'],
          pending_count: 1,
          failed_runs: {}
        })
      }
      if (req.url.startsWith('/api/v1/decisions')) return json({ count: 0, decisions: [] })
      if (req.url.startsWith('/api/v1/runs')) return json({ runs: [] })
      return json({})
    })

    vi.useFakeTimers()
    try {
      const wrapper = mountTracked(App)
      await flushPromises()
      await wrapper.find('[data-testid="system-pause-button"]').trigger('click')
      await flushPromises()
      expect(wrapper.find('[data-testid="system-pending-count"]').text()).toBe('Pending: 1')

      authoritative = true
      await vi.advanceTimersByTimeAsync(1000)
      await flushPromises()

      expect(statusGets).toBeGreaterThanOrEqual(2)
      expect(wrapper.find('[data-testid="system-pending-count"]').exists()).toBe(false)
      expect(wrapper.find('[data-testid="system-pause-failed-runs"]').text()).toContain(
        'run-b: run actor unreachable'
      )
    } finally {
      vi.useRealTimers()
    }
  })

  it('renders resume failures outside the paused banner using revision ordering', async () => {
    installFetch((req) => {
      if (req.url === '/api/v1/system/pause' && req.method === 'GET') {
        return json({
          paused: true,
          reason: 'maintenance',
          generation: 6,
          revision: 1,
          updated_at: '2026-12-05T10:00:01Z',
          global_paused_count: 1,
          manual_paused_count: 0,
          affected_run_ids: ['run-b']
        })
      }
      if (req.url === '/api/v1/system/resume' && req.method === 'POST') {
        return json({
          paused: false,
          generation: 6,
          revision: 2,
          updated_at: '2026-12-05T10:00:02Z',
          global_paused_count: 0,
          manual_paused_count: 0,
          resumed_run_ids: ['run-b']
        })
      }
      if (req.url.startsWith('/api/v1/decisions')) return json({ count: 0, decisions: [] })
      if (req.url.startsWith('/api/v1/runs')) return json({ runs: [] })
      return json({})
    })

    const wrapper = mountTracked(App)
    await flushPromises()
    expect(wrapper.find('[data-testid="system-pause-banner"]').exists()).toBe(true)

    await wrapper.find('[data-testid="system-resume-banner-button"]').trigger('click')
    await flushPromises()
    expect(wrapper.find('[data-testid="system-pause-banner"]').exists()).toBe(false)

    const socket = MockWebSocket.instances[0]
    socket.emitMessage({
      topic: 'sofa.system.events',
      type: 'system_pause_changed',
      timestamp: '2026-12-05T10:00:03Z',
      payload: {
        paused: false,
        generation: 6,
        revision: 3,
        updated_at: '',
        global_paused_count: 0,
        manual_paused_count: 0,
        failed_runs: { 'run-b': 'worker refused resume' }
      }
    })
    await flushPromises()

    expect(wrapper.find('[data-testid="system-pause-banner"]').exists()).toBe(false)
    const failed = wrapper.find('[data-testid="system-pause-failed-runs"]')
    expect(failed.exists()).toBe(true)
    expect(failed.text()).toContain('run-b: worker refused resume')
  })

  it('rejects a stale status snapshot that resolves after a newer broadcast', async () => {
    const deferred: { resolve?: (resp: Response) => void } = {}
    const fallback = baseRouter(() => ({
      paused: false,
      global_paused_count: 0,
      manual_paused_count: 0
    }))
    globalThis.fetch = vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input)
      const method = init?.method ?? 'GET'
      if (url === '/api/v1/system/pause' && method === 'GET') {
        return new Promise<Response>((resolve) => {
          deferred.resolve = resolve
        })
      }
      return Promise.resolve(fallback({ url, method, body: undefined }))
    }) as unknown as typeof fetch

    const wrapper = mountTracked(App)
    await flushPromises()
    expect(deferred.resolve).toBeTruthy()

    const socket = MockWebSocket.instances[0]
    socket.emitMessage({
      topic: 'sofa.system.events',
      type: 'system_pause_changed',
      timestamp: '2026-12-05T10:00:05Z',
      payload: {
        paused: true,
        global_paused_count: 4,
        manual_paused_count: 1,
        generation: 2,
        updated_at: '2026-12-05T10:00:05Z'
      }
    })
    await flushPromises()
    expect(wrapper.find('[data-testid="system-pause-banner"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="system-global-paused-count"]').text()).toBe('Global paused: 4')

    // The delayed GET snapshot is older than the broadcast and must not roll the banner back.
    deferred.resolve?.(
      json({
        paused: false,
        global_paused_count: 0,
        manual_paused_count: 1,
        generation: 1,
        updated_at: '2026-12-05T10:00:00Z'
      })
    )
    await flushPromises()

    expect(wrapper.find('[data-testid="system-pause-banner"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="system-global-paused-count"]').text()).toBe('Global paused: 4')
    expect(wrapper.find('[data-testid="system-pause-button"]').text()).toBe('Resume All')
  })
  it('updates manual and global counts when manual provenance changes after Pause All settles', async () => {
    installFetch(
      baseRouter(() => ({
        paused: true,
        reason: 'maintenance',
        generation: 9,
        revision: 4,
        updated_at: '2026-12-05T10:00:04Z',
        global_paused_count: 2,
        manual_paused_count: 0,
        affected_run_ids: ['run-a', 'run-b'],
        pending_run_ids: [],
        pending_count: 0
      }))
    )

    const wrapper = mountTracked(App)
    await flushPromises()
    expect(wrapper.find('[data-testid="system-global-paused-count"]').text()).toBe('Global paused: 2')
    expect(wrapper.find('[data-testid="system-manual-paused-count"]').text()).toBe('Manual paused: 0')

    const socket = MockWebSocket.instances[0]
    socket.emitMessage({
      topic: 'sofa.system.events',
      type: 'system_pause_changed',
      timestamp: '2026-12-05T10:00:30Z',
      payload: {
        paused: true,
        reason: 'maintenance',
        generation: 9,
        revision: 5,
        updated_at: '2026-12-05T10:00:30Z',
        global_paused_count: 1,
        manual_paused_count: 1,
        affected_run_ids: ['run-a', 'run-b'],
        pending_run_ids: [],
        pending_count: 0
      }
    })
    await flushPromises()

    expect(wrapper.find('[data-testid="system-global-paused-count"]').text()).toBe('Global paused: 1')
    expect(wrapper.find('[data-testid="system-manual-paused-count"]').text()).toBe('Manual paused: 1')
  })

  it('re-arms the pending status poll with bounded backoff after transient failures', async () => {
    let statusGets = 0
    let paused = false
    installFetch((req) => {
      if (req.url === '/api/v1/system/pause' && req.method === 'GET') {
        statusGets += 1
        if (statusGets === 1) {
          return json({ paused: false, global_paused_count: 0, manual_paused_count: 0 })
        }
        if (statusGets <= 3) {
          return json({ error: 'temporarily unavailable' }, 503)
        }
        return json({
          paused: true,
          reason: 'maintenance',
          generation: 11,
          revision: 2,
          updated_at: '2026-12-05T10:01:02Z',
          global_paused_count: 1,
          manual_paused_count: 0,
          affected_run_ids: ['run-a'],
          pending_run_ids: [],
          pending_count: 0
        })
      }
      if (req.url === '/api/v1/system/pause' && req.method === 'POST') {
        paused = true
        return json({
          paused: true,
          reason: 'maintenance',
          generation: 11,
          revision: 1,
          updated_at: '2026-12-05T10:01:01Z',
          global_paused_count: 1,
          manual_paused_count: 0,
          affected_run_ids: ['run-a', 'run-b'],
          applied_run_ids: ['run-a'],
          pending_run_ids: ['run-b'],
          pending_count: 1
        })
      }
      if (req.url.startsWith('/api/v1/decisions')) return json({ count: 0, decisions: [] })
      if (req.url.startsWith('/api/v1/runs')) return json({ runs: [] })
      return json({})
    })

    vi.useFakeTimers()
    try {
      const wrapper = mountTracked(App)
      await flushPromises()
      await wrapper.find('[data-testid="system-pause-button"]').trigger('click')
      await flushPromises()
      expect(paused).toBe(true)
      expect(wrapper.find('[data-testid="system-pending-count"]').text()).toBe('Pending: 1')
      const afterOptimistic = statusGets

      await vi.advanceTimersByTimeAsync(1000)
      await flushPromises()
      expect(statusGets).toBe(afterOptimistic + 1)

      await vi.advanceTimersByTimeAsync(1000)
      await flushPromises()
      expect(statusGets).toBe(afterOptimistic + 2)

      // The second consecutive failure backs off to 2000ms, so no request fires after only 1000ms.
      await vi.advanceTimersByTimeAsync(1000)
      await flushPromises()
      expect(statusGets).toBe(afterOptimistic + 2)

      await vi.advanceTimersByTimeAsync(1000)
      await flushPromises()
      expect(statusGets).toBe(afterOptimistic + 3)
      expect(wrapper.find('[data-testid="system-pending-count"]').exists()).toBe(false)
    } finally {
      vi.useRealTimers()
    }
  })

})
