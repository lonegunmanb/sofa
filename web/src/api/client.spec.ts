import { afterEach, describe, expect, it, vi } from 'vitest'
import {
  ApiError,
  apiRequest,
  deleteRun,
  divergeNode,
  getNodeHCL,
  listWorkers,
  pauseRun,
  resumeRun
} from './client'

function jsonResponse(body: unknown, status: number): Response {
  return {
    ok: status >= 200 && status < 300,
    status,
    headers: new Headers({ 'Content-Type': 'application/json' }),
    json: async () => body,
    text: async () => JSON.stringify(body)
  } as unknown as Response
}

describe('ApiError payload', () => {
  afterEach(() => {
    vi.unstubAllGlobals()
  })

  it('exposes the parsed JSON body on a 422', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () =>
        jsonResponse({ error: 'invalid', diagnostics: [{ line: 1, column: 1, summary: 'x' }] }, 422)
      )
    )
    await expect(apiRequest('/api/v1/x')).rejects.toMatchObject({
      status: 422,
      payload: { error: 'invalid' }
    })
  })

  it('never throws a parse error on a non-JSON body', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => ({
        ok: false,
        status: 500,
        headers: new Headers(),
        json: async () => {
          throw new SyntaxError('not json')
        },
        text: async () => 'not json'
      } as unknown as Response))
    )
    const err = await apiRequest('/api/v1/x').catch((e: unknown) => e)
    expect(err).toBeInstanceOf(ApiError)
    expect((err as ApiError).status).toBe(500)
    expect((err as ApiError).payload).toBeUndefined()
  })
})

describe('getNodeHCL / divergeNode', () => {
  afterEach(() => {
    vi.unstubAllGlobals()
  })

  it('GETs the node hcl url', async () => {
    const fetchMock = vi.fn(
      async (_input: RequestInfo | URL, _init?: RequestInit) =>
        jsonResponse(
          { run_id: 'r1', node_addr: 'worker.a', kind: 'worker', hcl: 'x', has_work_head: true },
          200
        )
    )
    vi.stubGlobal('fetch', fetchMock)

    const data = await getNodeHCL('r1', 'worker.a')
    expect(data.hcl).toBe('x')
    expect(fetchMock.mock.calls[0][0]).toBe('/api/v1/runs/r1/nodes/worker.a/hcl')
  })

  it('POSTs the bound override to the node-scoped diverge url', async () => {
    const fetchMock = vi.fn(
      async (_input: RequestInfo | URL, _init?: RequestInit) =>
        jsonResponse(
          {
            run_id: 'r2',
            parent_run_id: 'r1',
            diverged_from_node: "worker['impl']",
            base_mode: 'work_head',
            namespace: 'default',
            status: 'PENDING'
          },
          201
        )
    )
    vi.stubGlobal('fetch', fetchMock)

    const data = await divergeNode('r1', "worker['impl']", {
      namespace: 'default',
      base_mode: 'work_head',
      override_mode: 'replace',
      inline_hcl: 'x'
    })

    expect(data.run_id).toBe('r2')
    expect(data.diverged_from_node).toBe("worker['impl']")
    expect(fetchMock.mock.calls[0][0]).toBe(
      "/api/v1/runs/r1/nodes/worker%5B'impl'%5D/diverge"
    )
    expect(fetchMock.mock.calls[0][1]?.method).toBe('POST')
    expect(JSON.parse(String(fetchMock.mock.calls[0][1]?.body))).toEqual({
      namespace: 'default',
      base_mode: 'work_head',
      override_mode: 'replace',
      inline_hcl: 'x'
    })
  })

  it('encodes both the run id and a dynamic node address', async () => {
    const fetchMock = vi.fn(
      async (_input: RequestInfo | URL, _init?: RequestInit) => jsonResponse({ run_id: 'r2' }, 201)
    )
    vi.stubGlobal('fetch', fetchMock)

    await divergeNode('run/1', 'dynamic_worker.s["01"]', {
      namespace: 'default',
      base_mode: 'base',
      override_mode: 'replace'
    })

    expect(fetchMock.mock.calls[0][0]).toBe(
      '/api/v1/runs/run%2F1/nodes/dynamic_worker.s%5B%2201%22%5D/diverge'
    )
  })
})

describe('deleteRun', () => {
  afterEach(() => {
    vi.unstubAllGlobals()
  })

  it('DELETEs with no_wait=true and returns the acknowledgement payload', async () => {
    const fetchMock = vi.fn(
      async (_input: RequestInfo | URL, _init?: RequestInit) =>
        jsonResponse({ deleted: false, status: 'DELETING' }, 200)
    )
    vi.stubGlobal('fetch', fetchMock)

    const resp = await deleteRun('run/with space')

    expect(fetchMock.mock.calls[0][0]).toBe('/api/v1/runs/run%2Fwith%20space?no_wait=true')
    expect(fetchMock.mock.calls[0][1]?.method).toBe('DELETE')
    expect(resp).toEqual({ deleted: false, status: 'DELETING' })
  })

  it('returns deleted=true when the server finished cleanup synchronously', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async () => jsonResponse({ deleted: true, status: 'DELETED' }, 200))
    )

    const resp = await deleteRun('run-1')

    expect(resp.deleted).toBe(true)
    expect(resp.status).toBe('DELETED')
  })
})

describe('listWorkers', () => {
  afterEach(() => {
    vi.unstubAllGlobals()
  })

  it('GETs the workers endpoint without a filter by default', async () => {
    const fetchMock = vi.fn(
      async (_input: RequestInfo | URL, _init?: RequestInit) =>
        jsonResponse({ workers: [], pending_queue_depth: 0, pending_claims: [] }, 200)
    )
    vi.stubGlobal('fetch', fetchMock)

    const data = await listWorkers()

    expect(fetchMock.mock.calls[0][0]).toBe('/api/v1/workers')
    expect(fetchMock.mock.calls[0][1]?.method).toBeUndefined()
    expect(data.pending_queue_depth).toBe(0)
    expect(data.workers).toEqual([])
  })

  it('appends include_dead=true when requested', async () => {
    const fetchMock = vi.fn(
      async (_input: RequestInfo | URL, _init?: RequestInit) =>
        jsonResponse({ workers: [{ process_id: 'dead-1', status: 'DEAD' }], pending_queue_depth: 0 }, 200)
    )
    vi.stubGlobal('fetch', fetchMock)

    const data = await listWorkers(true)

    expect(fetchMock.mock.calls[0][0]).toBe('/api/v1/workers?include_dead=true')
    expect(data.workers).toHaveLength(1)
    expect(data.workers[0].process_id).toBe('dead-1')
    expect(data.pending_claims).toEqual([])
  })
})


describe('pauseRun / resumeRun', () => {
  afterEach(() => {
    vi.unstubAllGlobals()
  })

  it('pauseRun without grace sends an empty body and no query', async () => {
    const fetchMock = vi.fn(
      async (_input: RequestInfo | URL, _init?: RequestInit) => jsonResponse({}, 200)
    )
    vi.stubGlobal('fetch', fetchMock)

    await pauseRun('run-1')

    const url = String(fetchMock.mock.calls[0][0])
    expect(url.endsWith('/pause')).toBe(true)
    expect(url).not.toContain('?')
    expect(fetchMock.mock.calls[0][1]?.method).toBe('POST')
    expect(fetchMock.mock.calls[0][1]?.body).toBe('{}')
  })

  it('pauseRun with grace sends grace_seconds', async () => {
    const fetchMock = vi.fn(
      async (_input: RequestInfo | URL, _init?: RequestInit) => jsonResponse({}, 200)
    )
    vi.stubGlobal('fetch', fetchMock)

    await pauseRun('run-1', { graceSeconds: 30 })

    expect(fetchMock.mock.calls[0][1]?.body).toBe('{"grace_seconds":30}')
  })

  it('pauseRun immediate sends immediate', async () => {
    const fetchMock = vi.fn(
      async (_input: RequestInfo | URL, _init?: RequestInit) => jsonResponse({}, 200)
    )
    vi.stubGlobal('fetch', fetchMock)

    await pauseRun('run-1', { immediate: true })

    expect(fetchMock.mock.calls[0][1]?.body).toBe('{"immediate":true}')
  })

  it('resumeRun maps queued', async () => {
    const fetchMock = vi.fn(
      async (_input: RequestInfo | URL, _init?: RequestInit) =>
        jsonResponse({ queued: true }, 200)
    )
    vi.stubGlobal('fetch', fetchMock)

    await expect(resumeRun('run-1')).resolves.toEqual({ queued: true })
    expect(fetchMock.mock.calls[0][1]?.method).toBe('POST')

    const emptyFetch = vi.fn(
      async (_input: RequestInfo | URL, _init?: RequestInit) => jsonResponse({}, 200)
    )
    vi.stubGlobal('fetch', emptyFetch)
    await expect(resumeRun('run-1')).resolves.toEqual({ queued: false })
  })
})
