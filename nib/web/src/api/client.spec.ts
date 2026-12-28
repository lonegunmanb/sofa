import { describe, expect, it, vi } from 'vitest'
import * as api from './client'
import { base64UrlEncode, buildWSProtocols, buildWSUrl, connectEventStream } from './ws'
import type { RunSummary, WorkersResponse, WorkerTaintsResponse, WSEvent } from './types'

function mockFetch(response: Response) {
  const fetcher = vi.fn<typeof fetch>().mockResolvedValue(response)
  vi.stubGlobal('fetch', fetcher)
  return fetcher
}

function fetchRequest(input: RequestInfo | URL, init?: RequestInit) {
  return new Request(input instanceof Request ? input : new URL(String(input), location.origin), init)
}

const id = 'a/b 雪?%2F'
const encoded = 'a%2Fb%20%E9%9B%AA%3F%252F'
const task = `/api/v1/tasks/${encoded}`
const run: RunSummary = {
  run_id: id, namespace: 'example', status: 'RUNNING',
  created_at: '2026-01-01T00:00:00Z', updated_at: '2026-01-01T00:00:00Z',
}
const taints = { process_id: id, taints: ['maintenance'], tainted: true, updated: true }
const workerListWithNulls: WorkersResponse = {
  workers: [{
    process_id: id, app_id: 'worker-app', status: 'HEALTHY', active_slots: 0, max_concurrency: 1,
    total_milli_cpu: 1000, allocatable_milli_cpu: 1000,
    total_memory_bytes: 1048576, allocatable_memory_bytes: 1048576, allow_host_sandbox: false,
    supported_executors: null, taints: null, used_milli_cpu: 0, used_memory_bytes: 0, active_leases: [],
  }],
  pending_queue_depth: 0, pending_claims: [],
}
const workerListWithDeviceGroups: WorkersResponse = {
  workers: [{
    process_id: id, app_id: 'worker-app', status: 'HEALTHY', active_slots: 0, max_concurrency: 1,
    total_milli_cpu: 1000, allocatable_milli_cpu: 1000,
    total_memory_bytes: 1048576, allocatable_memory_bytes: 1048576, allow_host_sandbox: false,
    supported_executors: ['shell'], taints: [], used_milli_cpu: 0, used_memory_bytes: 0, active_leases: [],
    devices: [
      { vendor: 'nvidia', type: 'gpu', model: 'empty', attributes: null, instances: null },
      {
        vendor: 'nvidia', type: 'gpu', model: 'h100', attributes: { memory: '80g' },
        instances: [{ id: 'GPU-1', healthy: true }],
      },
    ],
  }],
  pending_queue_depth: 0, pending_claims: [],
}
const lastTaintRemoved: WorkerTaintsResponse = { process_id: id, taints: null, tainted: false, updated: true }
const answer = { answer: { choice: 'continue' } }

interface Contract {
  name: string
  call: () => Promise<unknown>
  path: string
  method?: string
  query?: Record<string, string>
  body?: object
  response: object
}

const contracts: Contract[] = [
  { name: 'listRuns', call: () => api.listRuns({ namespace: 'n&1', service: 's+1', run_kind: 'batch /', status: 'RUNNING', limit: 13 }),
    path: '/api/v1/runs', query: { namespace: 'n&1', service: 's+1', run_kind: 'batch /', status: 'RUNNING', limit: '13' }, response: { runs: [run] } },
  { name: 'getRun', call: () => api.getRun(id), path: `/api/v1/runs/${encoded}`, response: run },
  { name: 'getRunTopology', call: () => api.getRunTopology(id), path: `/api/v1/runs/${encoded}/topology`,
    response: { run, nodes: [{ task_id: 'next', planned: true, status: 'PLANNED' }], edges: [] } },
  { name: 'getCatalog', call: () => api.getCatalog({ service: 's&1', executor: 'e/雪' }), path: '/api/v1/catalog',
    query: { service: 's&1', executor: 'e/雪' }, response: { schemas: [] } },
  { name: 'listWorkers', call: () => api.listWorkers({ include_dead: true }), path: '/api/v1/workers',
    query: { include_dead: 'true' }, response: { workers: [], pending_queue_depth: 1, pending_claims: [] } },
  { name: 'listWorkers preserves null executor and taint fields on a worker', call: () => api.listWorkers(),
    path: '/api/v1/workers', response: workerListWithNulls },
  { name: 'listWorkers accepts null device group collections', call: () => api.listWorkers(),
    path: '/api/v1/workers', response: workerListWithDeviceGroups },
  { name: 'updateWorkerTaints defaults to PUT', call: () => api.updateWorkerTaints(id, { taints: ['maintenance'] }),
    path: `/api/v1/workers/${encoded}/taints`, method: 'PUT', body: { taints: ['maintenance'] }, response: taints },
  { name: 'updateWorkerTaints can PATCH', call: () => api.updateWorkerTaints(id, { mode: 'add', add: ['maintenance'] }, 'PATCH'),
    path: `/api/v1/workers/${encoded}/taints`, method: 'PATCH', body: { mode: 'add', add: ['maintenance'] }, response: taints },
  { name: 'updateWorkerTaints preserves null after PATCH removes the last taint',
    call: () => api.updateWorkerTaints(id, { mode: 'remove', remove: ['maintenance'] }, 'PATCH'),
    path: `/api/v1/workers/${encoded}/taints`, method: 'PATCH',
    body: { mode: 'remove', remove: ['maintenance'] }, response: lastTaintRemoved },
  { name: 'getTask', call: () => api.getTask(id, { generation: 7 }), path: task, query: { generation: '7' },
    response: { found: true, generation: 7, status: 'RUNNING' } },
  { name: 'listTaskEvents', call: () => api.listTaskEvents(id, { generation: 7, tail_lines: 15 }), path: `${task}/events`,
    query: { generation: '7', tail_lines: '15' }, response: { task_id: id, generation: 7, events: [], truncated: true } },
  { name: 'pauseTask', call: () => api.pauseTask(id, { generation: 7, control_version: 8, reason: 'pause now' }),
    path: `${task}/pause`, method: 'POST', body: { generation: 7, control_version: 8, reason: 'pause now' }, response: { accepted: true, status: 'PAUSING' } },
  { name: 'resumeTask', call: () => api.resumeTask(id, { generation: 7, control_version: 9, decision_id: 'd/1' }),
    path: `${task}/resume`, method: 'POST', body: { generation: 7, control_version: 9, decision_id: 'd/1' }, response: { accepted: true, status: 'QUEUED' } },
  { name: 'cancelTask', call: () => api.cancelTask(id, { reason: 'fixture cancel' }),
    path: `${task}/cancel`, method: 'POST', body: { reason: 'fixture cancel' }, response: { accepted: true, status: 'CANCELED' } },
  { name: 'listDecisions', call: () => api.listDecisions({ owner_namespace: 'n&2', owner_kind: 'service', owner_id: 'o/1',
      owner_sub_id: 's+1', task_id: id, status: 'PENDING' }), path: '/api/v1/decisions',
    query: { owner_namespace: 'n&2', owner_kind: 'service', owner_id: 'o/1', owner_sub_id: 's+1', task_id: id, status: 'PENDING' }, response: { decisions: [] } },
  { name: 'answerDecision', call: () => api.answerDecision(id, answer), path: `/api/v1/decisions/${encoded}/answer`,
    method: 'POST', body: answer, response: { accepted: true, decision: { id, owner_ref: { namespace: 'n', kind: 'k', id: 'o' }, status: 'ANSWERED', ...answer } } },
  { name: 'listEvents', call: () => api.listEvents({ after_cursor: 23, limit: 17, namespace: 'n&1', service: 's+1',
      owner_kind: 'service', owner_id: 'o/1', run_id: 'r/1', task_id: id, types: ['task.status_changed', 'worker.drained'] }), path: '/api/v1/events',
    query: { after_cursor: '23', limit: '17', namespace: 'n&1', service: 's+1', owner_kind: 'service',
      owner_id: 'o/1', run_id: 'r/1', task_id: id, types: 'task.status_changed,worker.drained' },
    response: { events: [], next_cursor: 23, earliest_cursor: 7, gap: false } },
]

describe('REST client', () => {
  it.each(contracts)('sends the $name wire contract', async ({ call, path, method, query, body, response }) => {
    const fetcher = mockFetch(Response.json(response))
    sessionStorage.setItem('nib_api_token', 'rest-fixture')
    await expect(call()).resolves.toEqual(response)
    expect(fetcher).toHaveBeenCalledTimes(1)
    const req = fetchRequest(...fetcher.mock.calls[0])
    const url = new URL(req.url)
    expect(url.origin).toBe(location.origin)
    expect(url.pathname).toBe(path)
    expect([...url.searchParams].sort()).toEqual(Object.entries(query ?? {}).sort())
    expect(req.method).toBe(method ?? 'GET')
    expect(req.headers.get('Authorization')).toBe('Bearer rest-fixture')
    if (body) {
      expect(req.headers.get('Content-Type')).toContain('application/json')
      expect(await req.json()).toEqual(body)
    } else {
      expect(req.body).toBeNull()
    }
  })

  it('throws ApiError with HTTP status and decoded error payload', async () => {
    const payload = { code: 'NOT_FOUND', message: 'missing run' }
    mockFetch(Response.json(payload, { status: 404 }))
    const listener = vi.fn()
    const off = api.onUnauthorized(listener)
    try {
      const error = await api.getRun(id).catch((err: unknown) => err)
      expect(error).toBeInstanceOf(api.ApiError)
      expect(error).toMatchObject({ status: 404, code: 'NOT_FOUND', message: 'missing run', payload })
      expect(listener).not.toHaveBeenCalled()
    } finally {
      off()
    }
  })

  it('notifies on each 401, including non-JSON bodies, and supports unsubscribe', async () => {
    const first = { code: 'UNAUTHORIZED', message: 'sign in' }
    const fetcher = mockFetch(Response.json(first, { status: 401 }))
    fetcher.mockResolvedValueOnce(Response.json(first, { status: 401 }))
    fetcher.mockResolvedValueOnce(new Response('unauthorized', { status: 401 }))
    const removed = vi.fn()
    const remaining = vi.fn()
    const offRemoved = api.onUnauthorized(removed)
    const offRemaining = api.onUnauthorized(remaining)
    try {
      await expect(api.listRuns()).rejects.toMatchObject({ status: 401, code: 'UNAUTHORIZED', payload: first })
      offRemoved()
      await expect(api.listWorkers()).rejects.toBeInstanceOf(api.ApiError)
      expect(removed).toHaveBeenCalledTimes(1)
      expect(remaining).toHaveBeenCalledTimes(2)
    } finally {
      offRemaining()
    }
  })

  it('narrows nullable device group collections before use', () => {
    const worker = workerListWithDeviceGroups.workers[0]
    const devices = worker.devices ?? []
    const projected = devices.map((group) => ({
      model: group.model,
      attributes: group.attributes === null ? {} : group.attributes,
      instances: group.instances === null ? [] : group.instances,
    }))
    expect(projected).toEqual([
      { model: 'empty', attributes: {}, instances: [] },
      { model: 'h100', attributes: { memory: '80g' }, instances: [{ id: 'GPU-1', healthy: true }] },
    ])
  })

  it('omits unset filters and never puts the token in the URL', async () => {
    api.setApiToken('first-fixture')
    const fetcher = mockFetch(Response.json({ runs: [] }))
    await api.listRuns({ service: undefined })
    const req = fetchRequest(...fetcher.mock.calls[0])
    expect(new URL(req.url).search).toBe('')
    expect(req.headers.get('Authorization')).toBe('Bearer first-fixture')
    api.clearApiToken()
    expect(api.getApiToken()).toBe('')
    fetcher.mockResolvedValueOnce(Response.json({ runs: [] }))
    await api.listRuns()
    expect(fetchRequest(...fetcher.mock.calls[1]).headers.has('Authorization')).toBe(false)
  })
})

class SocketFixture extends EventTarget {
  static opened: SocketFixture[] = []
  static CONNECTING = 0
  static OPEN = 1
  static CLOSING = 2
  static CLOSED = 3
  readyState = SocketFixture.CONNECTING
  onclose?: (event: CloseEvent) => void
  onmessage?: (event: MessageEvent) => void
  onopen?: (event: Event) => void

  constructor(readonly url: string | URL, readonly protocols: string[]) {
    super()
    SocketFixture.opened.push(this)
  }

  close = vi.fn(() => this.disconnect(1000))

  disconnect(code: number) {
    this.readyState = SocketFixture.CLOSED
    const event = new CloseEvent('close', { code })
    this.onclose?.(event)
    this.dispatchEvent(event)
  }

  deliver(data: WSEvent) {
    this.readyState = SocketFixture.OPEN
    const open = new Event('open')
    this.onopen?.(open)
    this.dispatchEvent(open)
    const event = new MessageEvent('message', { data: JSON.stringify(data) })
    this.onmessage?.(event)
    this.dispatchEvent(event)
  }
}

describe('WebSocket client', () => {
  it('encodes UTF-8 with the unpadded URL-safe alphabet and uses the bearer subprotocol', () => {
    expect(base64UrlEncode('࠾࠿!')).toBe('4KC-4KC_IQ')
    expect(buildWSProtocols('')).toEqual(['nib.v1'])
    expect(buildWSProtocols('✓?')).toEqual(['nib.v1', 'nib.bearer.4pyTPw'])
    const url = new URL(buildWSUrl(['topic.one', 'topic.two']))
    expect(url.protocol).toBe(location.protocol === 'https:' ? 'wss:' : 'ws:')
    expect(url.host).toBe(location.host)
    expect(url.pathname).toBe('/api/v1/ws')
    expect([...url.searchParams]).toEqual([['topics', 'topic.one,topic.two']])
  })

  it('reads the latest stored token on each reconnect and stops after close', async () => {
    vi.useFakeTimers()
    SocketFixture.opened = []
    vi.stubGlobal('WebSocket', SocketFixture)
    sessionStorage.setItem('nib_api_token', 'first')
    const onEvent = vi.fn()
    const connection = connectEventStream({ topics: ['task.events'], onEvent, autoReconnect: true })
    try {
      const [first] = SocketFixture.opened
      expect(first.protocols).toEqual(['nib.v1', 'nib.bearer.Zmlyc3Q'])
      first.disconnect(1006)
      sessionStorage.setItem('nib_api_token', 'second')
      await vi.advanceTimersToNextTimerAsync()
      expect(SocketFixture.opened).toHaveLength(2)
      const second = SocketFixture.opened[1]
      expect(second.protocols).toEqual(['nib.v1', 'nib.bearer.c2Vjb25k'])
      expect([...new URL(second.url).searchParams]).toEqual([['topics', 'task.events']])
      const event: WSEvent = { topic: 'task.events', namespace: 'ns', timestamp: '2026-01-01T00:00:00Z', payload: { ready: true } }
      second.deliver(event)
      expect(onEvent).toHaveBeenCalledExactlyOnceWith(event)
      second.disconnect(1006)
    } finally {
      connection.close()
    }
    await vi.runOnlyPendingTimersAsync()
    expect(SocketFixture.opened).toHaveLength(2)
  })

  it('does not construct a replacement socket when closed from the connecting callback', async () => {
    vi.useFakeTimers()
    SocketFixture.opened = []
    vi.stubGlobal('WebSocket', SocketFixture)
    let connection: ReturnType<typeof connectEventStream> | undefined
    connection = connectEventStream({
      topics: ['task.events'],
      onEvent: vi.fn(),
      autoReconnect: true,
      onStatusChange(status) {
        if (status === 'connecting') connection?.close()
      },
    })
    try {
      expect(SocketFixture.opened).toHaveLength(1)
      SocketFixture.opened[0].disconnect(1006)
      expect(vi.getTimerCount()).toBe(1)
      await vi.advanceTimersToNextTimerAsync()
      expect(SocketFixture.opened).toHaveLength(1)
      expect(vi.getTimerCount()).toBe(0)
    } finally {
      connection.close()
    }
  })
})
