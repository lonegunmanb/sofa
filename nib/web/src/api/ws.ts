import type { WSEvent } from './types'

export interface EventStreamOptions {
  topics: string[]
  onEvent: (event: WSEvent) => void
  onStatusChange?: (status: 'connecting' | 'open' | 'closed' | 'error') => void
  autoReconnect?: boolean
}

export function base64UrlEncode(_input: string): string {
  throw new Error('Pending WebSocket implementation')
}

export function buildWSUrl(_topics: string[]): string {
  throw new Error('Pending WebSocket implementation')
}

export function buildWSProtocols(_token: string): string[] {
  throw new Error('Pending WebSocket implementation')
}

export function connectEventStream(_options: EventStreamOptions): { close(): void } {
  throw new Error('Pending WebSocket implementation')
}
