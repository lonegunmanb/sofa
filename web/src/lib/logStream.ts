import type { LogEvent } from '../api/types'

export interface LogLine {
  key: string
  streamKey: string
  prefix: string
  text: string
  epoch: number
  kind: string
  role?: string
  round?: number
  toolName?: string
}

const SEP = ' · '

const DELTA_KINDS = new Set([
  'assistant_message_delta',
  'assistant_reasoning_delta',
  'assistant_tool_call_delta',
  'tool_shell_output'
])

const FAMILY_BY_KIND: Record<string, 'message' | 'reasoning'> = {
  assistant_message_delta: 'message',
  assistant_message: 'message',
  assistant_reasoning_delta: 'reasoning',
  assistant_reasoning: 'reasoning'
}

function hasPositiveRound(round?: number): boolean {
  return typeof round === 'number' && Number.isInteger(round) && round > 0
}

// formatLogPrefix renders `[e<epoch> · <role>[#<round>] · <kind>]`, degrading legacy untagged
// events to `[e<epoch> · <kind>]`.
export function formatLogPrefix(epoch: number, role?: string, round?: number, kind = ''): string {
  if (!role) return `[e${epoch}${SEP}${kind}]`
  const roundSuffix = hasPositiveRound(round) ? `#${round}` : ''
  return `[e${epoch}${SEP}${role}${roundSuffix}${SEP}${kind}]`
}

function streamKeyOf(ev: LogEvent, kind: string): string {
  return `${ev.epoch}|${ev.session_role ?? ''}|${ev.session_id ?? ''}|${kind}|${ev.tool_call_id ?? ''}`
}

function familyKeyOf(ev: LogEvent, family: 'message' | 'reasoning'): string {
  return `${ev.epoch}|${ev.session_role ?? ''}|${ev.session_id ?? ''}|${family}`
}

function isBlankHousekeeping(kind: string, text: string): boolean {
  if (kind === 'assistant_usage') return !text
  if (kind === 'assistant_message' || kind === 'assistant_reasoning') return !text
  if (DELTA_KINDS.has(kind)) return !text
  return false
}

// buildLogLines coalesces streaming delta chunks into line-buffered, session-attributed log lines
// and reconciles trailing snapshots so no paragraph is printed twice. It is pure (no Vue/DOM).
export function buildLogLines(events: LogEvent[]): LogLine[] {
  const lines: LogLine[] = []
  let seq = 0
  const open = new Map<string, LogLine>()
  const buffers = new Map<string, { text: string; line: LogLine | null; streamKey: string }>()
  // Repeated identical snapshots are suppressed only until the next delta of that family starts a
  // new message; keeping this alive across messages would drop a legitimate later snapshot.
  const lastSnapshot = new Map<string, string>()
  let lastStreamKey: string | null = null

  const push = (
    ev: LogEvent,
    kind: string,
    streamKey: string,
    text: string,
    toolName?: string
  ): LogLine => {
    const role = ev.session_role || undefined
    const line: LogLine = {
      key: `${streamKey}#${seq++}`,
      streamKey,
      prefix: formatLogPrefix(ev.epoch, role, ev.round, kind),
      text,
      epoch: ev.epoch,
      kind,
      role,
      round: ev.round,
      toolName
    }
    lines.push(line)
    return line
  }

  // Snapshot rows are line-buffered exactly like deltas: the leading segment may extend the still
  // open line, and every following segment becomes its own record so no LogLine embeds a newline.
  const emitSnapshotText = (
    ev: LogEvent,
    kind: string,
    text: string,
    appendTarget: LogLine | null
  ): void => {
    const streamKey = streamKeyOf(ev, kind)
    const parts = text.split('\n')
    for (let i = 0; i < parts.length; i++) {
      const part = parts[i]
      if (!part) continue
      if (i === 0 && appendTarget) {
        appendTarget.text += part
        continue
      }
      push(ev, kind, streamKey, part, ev.tool_name)
    }
  }

  for (const ev of events) {
    const kind = ev.kind || 'log'
    const text = ev.text ?? ev.error ?? ''
    const family = FAMILY_BY_KIND[kind]

    if (DELTA_KINDS.has(kind)) {
      const streamKey = streamKeyOf(ev, kind)
      // Only directly contiguous chunks may coalesce: a different stream key always closes the run.
      if (lastStreamKey !== streamKey) open.clear()
      lastStreamKey = streamKey
      if (!text) continue

      let lastLine: LogLine | null = null
      const parts = text.split('\n')
      for (let i = 0; i < parts.length; i++) {
        if (i > 0) open.delete(streamKey)
        const part = parts[i]
        if (!part) continue
        const current = open.get(streamKey)
        if (current) {
          current.text += part
          lastLine = current
        } else {
          const line = push(ev, kind, streamKey, part, ev.tool_name)
          open.set(streamKey, line)
          lastLine = line
        }
      }
      if (family) {
        const fk = familyKeyOf(ev, family)
        const prev = buffers.get(fk)
        if (!prev) lastSnapshot.delete(fk)
        buffers.set(fk, { text: (prev?.text ?? '') + text, line: lastLine, streamKey })
      }
      continue
    }

    if (family) {
      const fk = familyKeyOf(ev, family)
      const buffered = buffers.get(fk)
      buffers.delete(fk)
      // A snapshot only extends a delta line that is still open; a line closed by an intervening
      // event or by a newline must never be reopened, which would reorder the rendered stream.
      const lineStillOpen =
        !!buffered && !!buffered.line && open.get(buffered.streamKey) === buffered.line
      // Clear all open streams so an interleaved snapshot from another family/session can never
      // leave a prior stream open and cause subsequent deltas to append out of chronological order.
      open.clear()
      lastStreamKey = null
      // A snapshot always terminates its family, even when it carries no text: chunks on either
      // side of an empty snapshot must never merge into one paragraph.
      if (!text) continue
      if (buffered && (text === buffered.text || buffered.text.startsWith(text))) {
        lastSnapshot.set(fk, text)
        continue
      }
      if (!buffered && lastSnapshot.get(fk) === text) continue

      if (buffered && text.startsWith(buffered.text)) {
        const suffix = text.slice(buffered.text.length)
        if (!suffix) {
          lastSnapshot.set(fk, text)
          continue
        }
        emitSnapshotText(ev, kind, suffix, lineStillOpen ? buffered.line : null)
        lastSnapshot.set(fk, text)
        continue
      }

      emitSnapshotText(ev, kind, text, null)
      lastSnapshot.set(fk, text)
      continue
    }

    if (isBlankHousekeeping(kind, text)) continue
    // Any non-coalescable event closes open delta lines so later deltas start a fresh line.
    open.clear()
    lastStreamKey = null
    const streamKey = streamKeyOf(ev, kind)
    if (!text) {
      push(ev, kind, streamKey, '', ev.tool_name)
    } else {
      for (const part of text.split('\n')) {
        if (!part) continue
        push(ev, kind, streamKey, part, ev.tool_name)
      }
    }
  }

  return lines
}
