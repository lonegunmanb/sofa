import { ApiError, getApiToken, parseApiError, type EventFilter } from './client'
import type { ApiErrorPayload, EventGap, InteractEvent, InteractTaskRequest, JournalEvent } from './types'

interface SSEMessage {
  event: string
  data: string
}

type FrameHandler = (message: SSEMessage) => void

function buildEventStreamUrl(filter: EventFilter = {}): string {
  const params = new URLSearchParams()
  params.set('follow', 'true')
  const append = (key: string, value: string | number | undefined): void => {
    if (value === undefined || value === '') return
    params.set(key, String(value))
  }
  append('after_cursor', filter.after_cursor)
  append('limit', filter.limit)
  append('namespace', filter.namespace)
  append('service', filter.service)
  append('owner_kind', filter.owner_kind)
  append('owner_id', filter.owner_id)
  append('run_id', filter.run_id)
  append('task_id', filter.task_id)
  if (filter.types !== undefined && filter.types.length > 0) {
    params.set('types', filter.types.join(','))
  }
  return `/api/v1/events?${params.toString()}`
}

function requestHeaders(accept: string, extra?: Record<string, string>): Headers {
  const headers = new Headers(extra)
  headers.set('Accept', accept)
  const token = getApiToken()
  if (token !== '') headers.set('Authorization', `Bearer ${token}`)
  return headers
}

function toApiError(raw: string): ApiError {
  const decoded = JSON.parse(raw) as Partial<ApiErrorPayload> & { status?: number }
  const payload: ApiErrorPayload = {
    code: typeof decoded.code === 'string' && decoded.code !== '' ? decoded.code : 'EVENT_STREAM_ERROR',
    message: typeof decoded.message === 'string' && decoded.message !== '' ? decoded.message : 'event stream error',
  }
  const status = typeof decoded.status === 'number' ? decoded.status : 0
  return new ApiError(status, payload)
}

async function consumeSSE(response: Response, onMessage: FrameHandler, signal?: AbortSignal): Promise<void> {
  if (response.body === null) {
    throw new Error('SSE response has no body')
  }
  const reader = response.body.getReader()
  const decoder = new TextDecoder('utf-8')
  let buffer = ''
  let eventName = ''
  let dataLines: string[] = []
  const isAborted = (): boolean => signal?.aborted === true

  const dispatch = (): void => {
    if (eventName !== '' || dataLines.length > 0) {
      onMessage({ event: eventName, data: dataLines.join('\n') })
    }
    eventName = ''
    dataLines = []
  }

  const processLine = (line: string): void => {
    if (line === '') {
      dispatch()
      return
    }
    if (line.startsWith(':')) return
    const colon = line.indexOf(':')
    const field = colon === -1 ? line : line.slice(0, colon)
    let value = colon === -1 ? '' : line.slice(colon + 1)
    if (value.startsWith(' ')) value = value.slice(1)
    if (field === 'event') eventName = value
    else if (field === 'data') dataLines.push(value)
  }

  const drain = (eof: boolean): boolean => {
    while (true) {
      if (isAborted()) return true
      let end = -1
      let next = 0
      for (let i = 0; i < buffer.length; i += 1) {
        const ch = buffer[i]
        if (ch === '\n') {
          end = i
          next = i + 1
          break
        }
        if (ch === '\r') {
          if (i + 1 === buffer.length && !eof) return isAborted()
          end = i
          next = buffer[i + 1] === '\n' ? i + 2 : i + 1
          break
        }
      }
      if (end === -1) break
      const line = buffer.slice(0, end)
      buffer = buffer.slice(next)
      processLine(line)
      if (isAborted()) return true
    }
    if (eof && buffer.length > 0 && !isAborted()) {
      processLine(buffer)
      buffer = ''
    }
    if (eof && !isAborted()) dispatch()
    return isAborted()
  }

  try {
    while (true) {
      if (isAborted()) break
      const { done, value } = await reader.read()
      if (done) {
        if (value !== undefined) buffer += decoder.decode(value, { stream: true })
        buffer += decoder.decode()
        drain(true)
        break
      }
      buffer += decoder.decode(value, { stream: true })
      if (drain(false)) break
    }
  } finally {
    await reader.cancel().catch(() => {})
    reader.releaseLock()
  }
}

export async function streamEvents(
  filter: EventFilter | undefined,
  handlers: { onEvent: (ev: JournalEvent) => void; onGap?: (gap: EventGap) => void; onError?: (err: ApiError) => void },
  opts?: { lastEventId?: string; signal?: AbortSignal },
): Promise<void> {
  const extra: Record<string, string> = {}
  if (opts?.lastEventId !== undefined && opts.lastEventId !== '') {
    extra['Last-Event-ID'] = opts.lastEventId
  }
  const response = await fetch(buildEventStreamUrl(filter), {
    method: 'GET',
    headers: requestHeaders('text/event-stream', extra),
    signal: opts?.signal,
  })
  if (!response.ok) throw await parseApiError(response)
  await consumeSSE(response, (message) => {
    if (message.event === 'gap') {
      handlers.onGap?.(JSON.parse(message.data) as EventGap)
      return
    }
    if (message.event === 'error') {
      const error = toApiError(message.data)
      if (handlers.onError !== undefined) {
        handlers.onError(error)
        return
      }
      throw error
    }
    handlers.onEvent(JSON.parse(message.data) as JournalEvent)
  }, opts?.signal)
}

export async function streamInteractTask(
  taskId: string, req: InteractTaskRequest, handlers: { onEvent: (ev: InteractEvent) => void }, signal?: AbortSignal,
): Promise<void> {
  const response = await fetch(`/api/v1/tasks/${encodeURIComponent(taskId)}/interact`, {
    method: 'POST',
    headers: requestHeaders('text/event-stream', { 'Content-Type': 'application/json' }),
    body: JSON.stringify(req),
    signal,
  })
  if (!response.ok) throw await parseApiError(response)
  await consumeSSE(response, (message) => {
    if (message.event === 'interact' || message.event === '') {
      handlers.onEvent(JSON.parse(message.data) as InteractEvent)
    }
  }, signal)
}
