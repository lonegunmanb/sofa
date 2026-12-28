import { describe, expect, it, vi } from 'vitest'
import { ApiError, onUnauthorized } from './client'
import { streamEvents, streamInteractTask } from './sse'
import type { InteractTaskRequest, JournalEvent } from './types'

const encoder = new TextEncoder()
const sseHeaders = { 'Content-Type': 'text/event-stream' }
const journal: JournalEvent = {
  cursor: 41, event_id: 'e-41', type: 'task.status_changed', namespace: 'n/一',
  timestamp: '2026-01-01T00:00:00Z', payload: { message: '完成' },
}

function streamOf(...chunks: Array<string | Uint8Array>) {
  return new ReadableStream<Uint8Array>({
    start(controller) {
      for (const chunk of chunks) controller.enqueue(typeof chunk === 'string' ? encoder.encode(chunk) : chunk)
      controller.close()
    },
  })
}

function mockFetch(response: Response) {
  const fetcher = vi.fn<typeof fetch>().mockResolvedValue(response)
  vi.stubGlobal('fetch', fetcher)
  return fetcher
}

function fetchRequest(input: RequestInfo | URL, init?: RequestInit) {
  return new Request(input instanceof Request ? input : new URL(String(input), location.origin), init)
}

describe('fetch SSE', () => {
  it('throws ApiError for a non-2xx response before consuming frames', async () => {
    const payload = { code: 'EVENT_JOURNAL_ERROR', message: 'journal unavailable' }
    mockFetch(Response.json(payload, { status: 503 }))
    const onEvent = vi.fn()
    const error = await streamEvents({}, { onEvent }).catch((err: unknown) => err)
    expect(error).toBeInstanceOf(ApiError)
    expect(error).toMatchObject({ status: 503, code: payload.code, message: payload.message, payload })
    expect(onEvent).not.toHaveBeenCalled()
  })

  it('notifies unauthorized listeners for a 401 on the streaming request', async () => {
    mockFetch(Response.json({ code: 'UNAUTHORIZED', message: 'missing token' }, { status: 401 }))
    const listener = vi.fn()
    const off = onUnauthorized(listener)
    try {
      await expect(streamEvents({}, { onEvent: vi.fn() })).rejects.toMatchObject({ status: 401, code: 'UNAUTHORIZED' })
      expect(listener).toHaveBeenCalledTimes(1)
    } finally {
      off()
    }
  })

  it('rejects a successful response when there is no body', async () => {
    mockFetch(new Response(null, { status: 200, headers: sseHeaders }))
    const onEvent = vi.fn()
    await expect(streamEvents({}, { onEvent })).rejects.toBeInstanceOf(Error)
    expect(onEvent).not.toHaveBeenCalled()
  })

  it('sends auth and cursor headers and decodes Chinese split across chunks and CRLF', async () => {
    const prefix = `: keepalive\r\nevent: ${journal.type}\r\ndata: `
    const bytes = encoder.encode(`${prefix}${JSON.stringify(journal)}\r\n\r\n`)
    const split = encoder.encode(`${prefix}${JSON.stringify(journal).split('完')[0]}`).length
    const body = streamOf(bytes.slice(0, 12), bytes.slice(12, split + 1), bytes.slice(split + 1, split + 2),
      bytes.slice(split + 2, -1), bytes.slice(-1))
    const fetcher = mockFetch(new Response(body, { headers: sseHeaders }))
    const onEvent = vi.fn()
    sessionStorage.setItem('nib_api_token', 'stream-fixture')
    await streamEvents({ namespace: 'n/一', types: ['task.status_changed', 'worker.drained'] }, { onEvent }, { lastEventId: '40' })
    expect(fetcher).toHaveBeenCalledTimes(1)
    const req = fetchRequest(...fetcher.mock.calls[0])
    const url = new URL(req.url)
    expect(url.pathname).toBe('/api/v1/events')
    expect(Object.fromEntries(url.searchParams)).toEqual({ follow: 'true', namespace: 'n/一', types: 'task.status_changed,worker.drained' })
    expect(req.method).toBe('GET')
    expect(req.headers.get('Accept')).toBe('text/event-stream')
    expect(req.headers.get('Authorization')).toBe('Bearer stream-fixture')
    expect(req.headers.get('Last-Event-ID')).toBe('40')
    expect(onEvent).toHaveBeenCalledExactlyOnceWith(journal)
    expect(body.locked).toBe(false)
  })

  it('joins data lines with LF and strips exactly one optional space before decoding', async () => {
    const json = JSON.stringify(journal)
    const first = json.slice(0, json.indexOf(',') + 1)
    const rest = json.slice(first.length)
    const body = streamOf(`data:  ${first}\r\n: comment inside frame\r\ndata:${rest}\r\n\r\n`)
    mockFetch(new Response(body, { headers: sseHeaders }))
    // Both JSON values would decode equally after over-stripping; observe the parser input too.
    const parse = vi.spyOn(JSON, 'parse')
    const onEvent = vi.fn()
    await streamEvents({}, { onEvent })
    expect(parse.mock.calls.some(([raw]) => raw === ` ${first}\n${rest}`)).toBe(true)
    expect(onEvent).toHaveBeenCalledExactlyOnceWith(journal)
  })

  it('dispatches gap, error, dynamic names and a nameless frame at EOF in order', async () => {
    const gap = { earliest_cursor: 41, requested_after_cursor: 1 }
    const error = { code: 'EVENT_JOURNAL_ERROR', message: 'journal fixture error' }
    const drained = { ...journal, cursor: 42, event_id: 'e-42', type: 'worker.drained' }
    const trailing = { ...journal, cursor: 43, event_id: 'e-43' }
    const frames = streamOf(
      `event: gap\ndata: ${JSON.stringify(gap)}\n\n`,
      `event: ${journal.type}\ndata: ${JSON.stringify(journal)}\n\n`,
      `event: error\ndata: ${JSON.stringify(error)}\n\n`,
      `event: ${drained.type}\ndata: ${JSON.stringify(drained)}\n\n`,
      `data: ${JSON.stringify(trailing)}`,
    )
    mockFetch(new Response(frames, { headers: sseHeaders }))
    const seen: unknown[] = []
    await streamEvents({}, {
      onGap: (value) => seen.push(value), onEvent: (value) => seen.push(value), onError: (value) => seen.push(value),
    })
    expect(seen).toHaveLength(5)
    expect(seen.slice(0, 2)).toEqual([gap, journal])
    expect(seen[2]).toBeInstanceOf(ApiError)
    expect(seen[2]).toMatchObject(error)
    expect(seen.slice(3)).toEqual([drained, trailing])
  })

  it('rejects an error frame when no error callback is registered', async () => {
    const body = streamOf(`event: error\ndata: {"code":"EVENT_JOURNAL_ERROR","message":"fixture failed"}\n\n`)
    mockFetch(new Response(body, { headers: sseHeaders }))
    const onEvent = vi.fn()
    await expect(streamEvents({}, { onEvent })).rejects.toMatchObject({ code: 'EVENT_JOURNAL_ERROR' })
    expect(onEvent).not.toHaveBeenCalled()
    expect(body.locked).toBe(false)
  })

  it('POSTs an interaction and delivers its synthetic terminal failure frame', async () => {
    const update = { interaction_id: 'i-1', event_type: 'delta', payload: { text: 'starting' } }
    const failed = { interaction_id: 'i-1', event_type: 'failed', terminal: true, error_code: 'WORKER_UNAVAILABLE' }
    const body = streamOf(`event: interact\ndata: ${JSON.stringify(update)}\n\n`,
      `event: interact\ndata: ${JSON.stringify(failed)}\n\n`)
    const fetcher = mockFetch(new Response(body, { headers: sseHeaders }))
    sessionStorage.setItem('nib_api_token', 'interact-fixture')
    const request: InteractTaskRequest = { generation: 7, method: 'inspect', payload: { key: '值' } }
    const onEvent = vi.fn()
    await streamInteractTask('a/b 雪', request, { onEvent })
    expect(fetcher).toHaveBeenCalledTimes(1)
    const req = fetchRequest(...fetcher.mock.calls[0])
    expect(new URL(req.url).pathname).toBe('/api/v1/tasks/a%2Fb%20%E9%9B%AA/interact')
    expect(new URL(req.url).search).toBe('')
    expect(req.method).toBe('POST')
    expect(req.headers.get('Authorization')).toBe('Bearer interact-fixture')
    expect(req.headers.get('Accept')).toBe('text/event-stream')
    expect(req.headers.get('Content-Type')).toContain('application/json')
    expect(await req.json()).toEqual(request)
    expect(onEvent.mock.calls).toEqual([[update], [failed]])
  })

  it('releases the reader if the consumer callback throws', async () => {
    const cancel = vi.fn()
    const body = new ReadableStream<Uint8Array>({
      start(controller) { controller.enqueue(encoder.encode(`data: ${JSON.stringify(journal)}\n\n`)) },
      cancel,
    })
    mockFetch(new Response(body, { headers: sseHeaders }))
    const failure = new Error('consumer failed')
    await expect(streamEvents({}, { onEvent() { throw failure } })).rejects.toBe(failure)
    expect(cancel).toHaveBeenCalledTimes(1)
    expect(body.locked).toBe(false)
  })

  it('forwards AbortSignal to fetch and releases an in-flight reader', async () => {
    const abort = new AbortController()
    let controller!: ReadableStreamDefaultController<Uint8Array>
    const body = new ReadableStream<Uint8Array>({
      start(value) {
        controller = value
        controller.enqueue(encoder.encode(`data: ${JSON.stringify(journal)}\n\n`))
      },
    })
    const error = new DOMException('fixture abort', 'AbortError')
    vi.stubGlobal('fetch', vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const signal = init?.signal ?? (input instanceof Request ? input.signal : undefined)
      expect(signal).toBeDefined()
      signal!.addEventListener('abort', () => controller.error(error), { once: true })
      return new Response(body, { headers: sseHeaders })
    }))
    let frameSeen!: () => void
    const gotFrame = new Promise<void>((resolve) => { frameSeen = resolve })
    const done = streamEvents({}, { onEvent: frameSeen }, { signal: abort.signal })
    const settled = done.catch((err: unknown) => err)
    try {
      await Promise.race([gotFrame, settled.then((result) => {
        throw new Error('stream ended before reading the fixture frame', { cause: result })
      })])
      expect(body.locked).toBe(true)
    } finally {
      abort.abort()
    }
    const result = await settled
    if (result !== undefined) expect(result).toMatchObject({ name: 'AbortError' })
    expect(body.locked).toBe(false)
  })

  it('stops dispatching buffered frames immediately when a callback aborts the stream', async () => {
    const abort = new AbortController()
    const second = { ...journal, cursor: 42, event_id: 'e-42' }
    const body = streamOf(
      `event: ${journal.type}\ndata: ${JSON.stringify(journal)}\n\n` +
        `event: ${second.type}\ndata: ${JSON.stringify(second)}\n\n`,
    )
    mockFetch(new Response(body, { headers: sseHeaders }))
    const onEvent = vi.fn(() => abort.abort())
    await streamEvents({}, { onEvent }, { signal: abort.signal })
    expect(onEvent).toHaveBeenCalledExactlyOnceWith(journal)
    expect(body.locked).toBe(false)
  })
})
