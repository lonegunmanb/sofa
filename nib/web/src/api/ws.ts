import { getApiToken } from './client'
import type { WSEvent } from './types'

export interface EventStreamOptions {
  topics: string[]
  onEvent: (event: WSEvent) => void
  onStatusChange?: (status: 'connecting' | 'open' | 'closed' | 'error') => void
  autoReconnect?: boolean
}

const RECONNECT_BASE_MS = 1000
const RECONNECT_MAX_MS = 30000
const BASE64URL_ALPHABET = 'ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_'

export function base64UrlEncode(input: string): string {
  const bytes = new TextEncoder().encode(input)
  let encoded = ''
  for (let i = 0; i < bytes.length; i += 3) {
    const first = bytes[i]
    const second = bytes[i + 1]
    const third = bytes[i + 2]
    encoded += BASE64URL_ALPHABET[first >> 2]
    encoded += BASE64URL_ALPHABET[((first & 3) << 4) | ((second ?? 0) >> 4)]
    if (second !== undefined) {
      encoded += BASE64URL_ALPHABET[((second & 15) << 2) | ((third ?? 0) >> 6)]
    }
    if (third !== undefined) {
      encoded += BASE64URL_ALPHABET[third & 63]
    }
  }
  return encoded
}

export function buildWSUrl(topics: string[]): string {
  const scheme = window.location.protocol === 'https:' ? 'wss:' : 'ws:'
  const url = new URL('/api/v1/ws', `${scheme}//${window.location.host}`)
  url.searchParams.set('topics', topics.join(','))
  return url.toString()
}

export function buildWSProtocols(token: string): string[] {
  if (token === '') return ['nib.v1']
  return ['nib.v1', `nib.bearer.${base64UrlEncode(token)}`]
}

export function connectEventStream(options: EventStreamOptions): { close(): void } {
  let socket: WebSocket | null = null
  let closed = false
  let reconnectAttempt = 0
  let reconnectTimer: ReturnType<typeof setTimeout> | null = null

  const emitStatus = (status: 'connecting' | 'open' | 'closed' | 'error'): void => {
    options.onStatusChange?.(status)
  }

  const clearReconnectTimer = (): void => {
    if (reconnectTimer !== null) {
      clearTimeout(reconnectTimer)
      reconnectTimer = null
    }
  }

  const scheduleReconnect = (): void => {
    if (closed || options.autoReconnect !== true || reconnectTimer !== null) return
    const delay =
      reconnectAttempt === 0
        ? 0
        : Math.min(RECONNECT_MAX_MS, RECONNECT_BASE_MS * 2 ** Math.min(reconnectAttempt - 1, 5))
    reconnectAttempt += 1
    reconnectTimer = setTimeout(() => {
      reconnectTimer = null
      if (!closed) open()
    }, delay)
  }

  const open = (): void => {
    if (closed) return
    clearReconnectTimer()
    emitStatus('connecting')
    if (closed) return
    const current = new WebSocket(buildWSUrl(options.topics), buildWSProtocols(getApiToken()))
    socket = current
    current.onopen = () => {
      if (closed || socket !== current) return
      reconnectAttempt = 0
      emitStatus('open')
    }
    current.onmessage = (event) => {
      if (closed || socket !== current) return
      try {
        options.onEvent(JSON.parse(String(event.data)) as WSEvent)
      } catch {
        // Ignore malformed frames and keep the stream alive.
      }
    }
    current.onerror = () => {
      if (closed || socket !== current) return
      emitStatus('error')
    }
    current.onclose = () => {
      if (socket === current) socket = null
      if (closed) return
      emitStatus('closed')
      scheduleReconnect()
    }
  }

  open()

  return {
    close(): void {
      if (closed) return
      closed = true
      clearReconnectTimer()
      const current = socket
      socket = null
      if (current !== null) {
        try {
          current.close()
        } catch {
          // Ignore close failures during teardown.
        }
      }
      emitStatus('closed')
    },
  }
}
