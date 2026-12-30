import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import type { RunDetailResponse, RunSummary } from '../api/types'
import RunDetailView from './RunDetailView.vue'
import RunsView from './RunsView.vue'

const RUN_ID = 'run-resync'
const NODE_ADDR = 'worker.build'
const CREATED_AT = '2026-12-01T00:00:00Z'
const FIRST_RETRY_MS = 500
// Allow either an immediate refresh or the views' existing short debounce window.
const REFRESH_WINDOW_MS = 1000

type SnapshotStatus = 'RUNNING' | 'PAUSING' | 'PAUSED'

// Keep the API client and its retry timers real; only the browser transport is simulated.
class BrowserSocket {
  static instances: BrowserSocket[] = []
  onopen: ((event: Event) => void) | null = null
  onclose: ((event: CloseEvent) => void) | null = null
  close = vi.fn()

  constructor(readonly url: string) {
    BrowserSocket.instances.push(this)
  }

  open() {
    this.onopen?.(new Event('open'))
  }

  drop() {
    this.onclose?.(new CloseEvent('close', { code: 1006 }))
  }
}

function snapshot(detail: boolean, status: SnapshotStatus) {
  const run: RunSummary = {
    run_id: RUN_ID,
    namespace: 'default',
    status,
    created_at: CREATED_AT,
    updated_at: {
      PAUSING: CREATED_AT,
      PAUSED: '2026-12-01T00:01:00Z',
      RUNNING: '2026-12-01T00:02:00Z'
    }[status]
  }
  if (!detail) return { runs: [run] }
  const payload: RunDetailResponse = {
    ...run,
    manual_paused: status === 'PAUSED',
    nodes: [
      {
        address: NODE_ADDR,
        canonical_address: NODE_ADDR,
        kind: 'worker',
        status: status === 'PAUSED' ? 'PAUSED' : 'RUNNING',
        current_epoch: 1
      }
    ]
  }
  return payload
}

function jsonResponse(payload: unknown) {
  return new Response(JSON.stringify(payload), { headers: { 'Content-Type': 'application/json' } })
}

async function elapse(ms = REFRESH_WINDOW_MS) {
  await vi.advanceTimersByTimeAsync(ms)
  await flushPromises()
}

function captureFlag(options?: boolean | EventListenerOptions) {
  return typeof options === 'boolean' ? options : Boolean(options?.capture)
}

// Probe 1: Interleave reconnect/visibility with unmount and the client's retry loop.
// Probe 2: N/A — these triggers refresh a view's snapshot; there is no shared key space or quota.
// Probe 3: Check actual fetch counts and the rendered run badge, list row, and DAG node.
// Probe 4: Hold a visibility fetch through reconnect or repeated visibility transitions.
// Probe 5: Mount the real views and client; drive browser events and JSON HTTP responses.
describe.each([
  { view: 'RunDetailView', detail: true, path: `/api/v1/runs/${RUN_ID}` },
  { view: 'RunsView', detail: false, path: '/api/v1/runs' }
])('$view snapshot resync (Adversarial, #193)', ({ detail, path }) => {
  let dispose: (() => void) | undefined
  let visibility: DocumentVisibilityState
  let serverStatus: SnapshotStatus
  const fetchSnapshot = vi.fn<(input: RequestInfo | URL, init?: RequestInit) => Promise<Response>>()

  beforeEach(() => {
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout'] })
    BrowserSocket.instances = []
    vi.stubGlobal('WebSocket', BrowserSocket)
    visibility = 'visible'
    vi.spyOn(document, 'visibilityState', 'get').mockImplementation(() => visibility)
    vi.spyOn(document, 'hidden', 'get').mockImplementation(() => visibility === 'hidden')
    serverStatus = 'PAUSING'
    fetchSnapshot.mockReset().mockImplementation(async () => jsonResponse(snapshot(detail, serverStatus)))
    vi.stubGlobal('fetch', fetchSnapshot)
  })

  afterEach(() => {
    dispose?.()
    dispose = undefined
    vi.useRealTimers()
    vi.restoreAllMocks()
    vi.unstubAllGlobals()
  })

  function expectReads(count: number) {
    expect(fetchSnapshot).toHaveBeenCalledTimes(count)
    for (const [input, init] of fetchSnapshot.mock.calls) {
      const request = input instanceof Request ? input : undefined
      const url = new URL(request?.url ?? String(input), window.location.href)
      expect(init?.method ?? request?.method ?? 'GET').toBe('GET')
      expect(url.pathname).toBe(path)
    }
  }

  function holdNextSnapshot() {
    let release!: () => void
    const delay = new Promise<void>((resolve) => {
      release = resolve
    })
    fetchSnapshot.mockImplementationOnce(async () => {
      const response = jsonResponse(snapshot(detail, serverStatus))
      await delay
      return response
    })
    return release
  }

  function setVisibility(state: DocumentVisibilityState) {
    visibility = state
    document.dispatchEvent(new Event('visibilitychange'))
  }

  async function mountView(stubCanvas = false) {
    const wrapper = detail
      ? mount(RunDetailView, {
          props: { runId: RUN_ID },
          global: stubCanvas ? { stubs: ['DagCanvas'] } : undefined
        })
      : mount(RunsView)
    dispose = () => wrapper.unmount()
    await flushPromises()
    expectReads(1)
    expect(BrowserSocket.instances).toHaveLength(1)
    const socket = BrowserSocket.instances[0]
    const url = new URL(socket.url)
    expect(url.pathname).toBe('/api/v1/ws')
    expect(url.searchParams.get('run_id')).toBe(detail ? RUN_ID : null)

    function expectStatus(status: SnapshotStatus) {
      if (detail) {
        expect(wrapper.get('[data-testid=run-id-header]').text()).toBe(RUN_ID)
        expect(wrapper.get(`.workspace-ident .status-${status}`).text()).toBe(status)
        if (!stubCanvas) {
          const node = wrapper.get(`[data-testid=dag-node-card][data-node-addr='${NODE_ADDR}']`)
          expect(node.get('.status-badge').text()).toBe(status === 'PAUSED' ? 'PAUSED' : 'RUNNING')
        }
      } else {
        const row = wrapper.get('tbody tr')
        expect(row.get('.run-id-cell').text()).toBe(RUN_ID)
        expect(row.get('.status-cell').text()).toBe(status)
      }
    }

    expectStatus('PAUSING')
    socket.open()
    await elapse()
    expectReads(1)
    return { socket, expectStatus }
  }

  function unmount() {
    dispose?.()
    dispose = undefined
  }

  it('does not refresh on initial socket open or when the tab becomes hidden', async () => {
    const { expectStatus } = await mountView()
    serverStatus = 'PAUSED'
    setVisibility('hidden')
    await elapse()
    expectReads(1)
    expectStatus('PAUSING')
  })

  it.skip('refreshes stale statuses when a dropped socket reopens without any frames', async () => {
    const { socket, expectStatus } = await mountView()
    socket.drop()
    serverStatus = 'PAUSED'
    await elapse(FIRST_RETRY_MS)
    expect(BrowserSocket.instances).toHaveLength(2)
    expectReads(1)
    expectStatus('PAUSING')

    BrowserSocket.instances[1].open()
    await elapse()

    // PENDING_IMPL: Reopening the socket fetches the missed snapshot and updates the same view.
    expectReads(2)
    expectStatus('PAUSED')
  })

  it.skip('refreshes stale statuses when the tab becomes visible without a reconnect', async () => {
    const { expectStatus } = await mountView()
    setVisibility('hidden')
    serverStatus = 'PAUSED'
    await elapse()
    expectReads(1)
    expectStatus('PAUSING')

    setVisibility('visible')
    await elapse()
    expect(BrowserSocket.instances).toHaveLength(1)

    // PENDING_IMPL: Tab visibility alone fetches the snapshot and updates the same view.
    expectReads(2)
    expectStatus('PAUSED')
  })

  it.skip('reconciles a reconnect during a stale visibility request without rolling back', async () => {
    const { socket, expectStatus } = await mountView()
    socket.drop()
    const releaseStaleSnapshot = holdNextSnapshot()

    try {
      setVisibility('hidden')
      setVisibility('visible')
      await elapse()

      // PENDING_IMPL: The visibility read starts while the server is still PAUSING.
      expectReads(2)
      expectStatus('PAUSING')
      expect(BrowserSocket.instances).toHaveLength(2)

      serverStatus = 'PAUSED'
      BrowserSocket.instances[1].open()
      // A superseding read can settle first; a queued read can wait for the held response.
      await elapse()
    } finally {
      releaseStaleSnapshot()
    }

    await elapse()
    expectReads(3)
    expectStatus('PAUSED')
  })

  if (detail) {
    it.skip('deduplicates rapid visibility changes while a snapshot is in flight', async () => {
      const { expectStatus } = await mountView()
      const finishRefresh = holdNextSnapshot()
      serverStatus = 'PAUSED'
      setVisibility('hidden')
      setVisibility('visible')
      await elapse()

      // PENDING_IMPL: A visible event starts exactly one snapshot request.
      expectReads(2)
      expectStatus('PAUSING')

      for (let i = 0; i < 3; i += 1) {
        setVisibility('hidden')
        setVisibility('visible')
      }
      await elapse()
      expectReads(2)
      expectStatus('PAUSING')

      finishRefresh()
      await elapse()
      expectStatus('PAUSED')
      expectReads(2)

      serverStatus = 'RUNNING'
      setVisibility('hidden')
      setVisibility('visible')
      await elapse()
      expectReads(3)
      expectStatus('RUNNING')
    })
  }

  it('cancels the socket retry if the view unmounts during backoff', async () => {
    const { socket } = await mountView()
    socket.drop()
    unmount()
    await elapse()

    expect(BrowserSocket.instances).toHaveLength(1)
    expectReads(1)
  })

  it.each(['visibility', 'reconnect'] as const)(
    'does not start a snapshot after unmount when %s triggered a refresh before disposal',
    async (trigger) => {
      const { socket } = await mountView()
      if (trigger === 'visibility') {
        setVisibility('hidden')
        setVisibility('visible')
      } else {
        socket.drop()
        await elapse(FIRST_RETRY_MS)
        expect(BrowserSocket.instances).toHaveLength(2)
        expectReads(1)
        BrowserSocket.instances[1].open()
      }

      // Let queued Vue watchers run while mounted, with the refresh timers still frozen.
      await flushPromises()
      const readsAtUnmount = fetchSnapshot.mock.calls.length
      unmount()
      await elapse()

      // An immediate request that already started while mounted is allowed.
      expectReads(readsAtUnmount)
    }
  )

  it.skip('removes the visibility listener and ignores a late reconnect after unmount', async () => {
    const add = vi.spyOn(document, 'addEventListener')
    const remove = vi.spyOn(document, 'removeEventListener')
    // Stub the canvas to isolate visibility listeners owned by the view.
    const { socket } = await mountView(true)
    const registrations = add.mock.calls.filter(([event]) => event === 'visibilitychange')
    socket.drop()
    await elapse(FIRST_RETRY_MS)
    expect(BrowserSocket.instances).toHaveLength(2)
    const connectingSocket = BrowserSocket.instances[1]

    unmount()
    expect(connectingSocket.close).toHaveBeenCalledOnce()
    serverStatus = 'PAUSED'
    setVisibility('hidden')
    setVisibility('visible')
    // Force the callback to probe teardown; browsers do not open a closed socket.
    connectingSocket.open()
    await elapse()
    expectReads(1)

    // PENDING_IMPL: The view installs a listener and removes it with the same identity and capture.
    expect(registrations.length).toBeGreaterThan(0)
    for (const [event, listener, options] of registrations) {
      expect(
        remove.mock.calls.some(
          ([removedEvent, removedListener, removedOptions]) =>
            removedEvent === event &&
            removedListener === listener &&
            captureFlag(removedOptions) === captureFlag(options)
        )
      ).toBe(true)
    }
  })
})
