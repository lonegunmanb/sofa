import type { LogEvent, WSEvent } from '../api/types'

// logEventFromWSEvent maps a live `sofa-events` frame onto the historical `LogEvent` shape so live
// and archived lines render identically. Returns null when the frame names no node.
export function logEventFromWSEvent(
  ev: WSEvent,
  fallbackRunId: string,
  now: () => string = () => new Date().toISOString()
): LogEvent | null {
  const payload = (ev.payload ?? {}) as Record<string, unknown>
  const nodeAddr = String(ev.node_addr || payload.node_addr || '')
  if (!nodeAddr) return null
  return {
    timestamp: String(payload.timestamp || ev.timestamp || now()),
    run_id: String(payload.run_id || ev.run_id || fallbackRunId),
    node_addr: nodeAddr,
    epoch: Number(payload.epoch ?? ev.epoch ?? 0),
    process_id: String(payload.process_id || ''),
    event_id: payload.event_id ? String(payload.event_id) : undefined,
    kind: String(payload.kind || ev.type || 'log'),
    tool_call_id: payload.tool_call_id ? String(payload.tool_call_id) : undefined,
    tool_name: payload.tool_name ? String(payload.tool_name) : undefined,
    text: payload.text !== undefined ? String(payload.text) : undefined,
    error: payload.error !== undefined ? String(payload.error) : undefined,
    session_role: payload.session_role ? String(payload.session_role) : undefined,
    round: payload.round !== undefined ? Number(payload.round) : undefined,
    session_id: payload.session_id ? String(payload.session_id) : undefined,
    model: payload.model ? String(payload.model) : undefined,
    usage: payload.usage as LogEvent['usage']
  }
}