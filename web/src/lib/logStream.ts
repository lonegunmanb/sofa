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

/** Blueprint alias: a rendered log line is exactly the existing `LogLine` shape. */
export type FormattedLogLine = LogLine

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

const DEFAULT_MAX_LINES = 5000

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

function sessionKeyOf(ev: LogEvent): string {
  return `${ev.epoch}|${ev.session_role ?? ''}|${ev.session_id ?? ''}`
}

function streamKeyOf(ev: LogEvent, kind: string): string {
  return `${sessionKeyOf(ev)}|${kind}|${ev.tool_call_id ?? ''}`
}

function familyKeyOf(ev: LogEvent, family: 'message' | 'reasoning'): string {
  return `${sessionKeyOf(ev)}|${family}`
}

function isBlankHousekeeping(kind: string, text: string): boolean {
  if (kind === 'assistant_usage') return !text
  if (kind === 'assistant_message' || kind === 'assistant_reasoning') return !text
  if (DELTA_KINDS.has(kind)) return !text
  return false
}

/** One still-open delta line plus its unclosed text chunks (`string[]`, never `text += chunk`). */
interface OpenLine {
  line: LogLine
  index: number
  chunks: string[]
  sessionKey: string
}

interface FamilyBuffer {
  text: string
  open: OpenLine | null
  streamKey: string
}

interface StreamState {
  lines: LogLine[]
  seq: number
  open: Map<string, OpenLine>
  buffers: Map<string, FamilyBuffer>
  lastSnapshot: Map<string, string>
  /** Records that received chunks since the last flush; each is materialized once per push. */
  dirty: Set<OpenLine>
}

function initialState(): StreamState {
  return {
    lines: [],
    seq: 0,
    open: new Map(),
    buffers: new Map(),
    lastSnapshot: new Map(),
    dirty: new Set()
  }
}

function closeOpenForSession(
  state: StreamState,
  sessionKey: string,
  exceptStreamKey?: string
): void {
  for (const [key, rec] of state.open) {
    if (rec.sessionKey === sessionKey && key !== exceptStreamKey) {
      state.open.delete(key)
    }
  }
}

// Streaming updates replace the single changed line object instead of mutating an already-emitted
// `LogLine.text` in place, so reference-based patching only touches the tail row.
function materialize(state: StreamState, rec: OpenLine): void {
  const next: LogLine = { ...rec.line, text: rec.chunks.join('') }
  if (state.lines[rec.index] === rec.line) state.lines[rec.index] = next
  rec.line = next
}

// Chunks are buffered while a push runs and joined exactly once per changed record, so a batch of k
// contiguous deltas costs O(k) instead of re-joining a growing buffer k times.
function flushDirty(state: StreamState): void {
  if (!state.dirty.size) return
  for (const rec of state.dirty) materialize(state, rec)
  state.dirty.clear()
}

function appendChunk(state: StreamState, rec: OpenLine, part: string): void {
  rec.chunks.push(part)
  state.dirty.add(rec)
}

function pushLine(
  state: StreamState,
  ev: LogEvent,
  kind: string,
  streamKey: string,
  sessionKey: string,
  text: string
): OpenLine {
  const role = ev.session_role || undefined
  const line: LogLine = {
    key: `${streamKey}#${state.seq++}`,
    streamKey,
    prefix: formatLogPrefix(ev.epoch, role, ev.round, kind),
    text,
    epoch: ev.epoch,
    kind,
    role,
    round: ev.round,
    toolName: ev.tool_name
  }
  state.lines.push(line)
  return { line, index: state.lines.length - 1, chunks: [text], sessionKey }
}

// Snapshot rows are line-buffered exactly like deltas: the leading segment may extend the still
// open line, and every following segment becomes its own record so no LogLine embeds a newline.
function emitSnapshotText(
  state: StreamState,
  ev: LogEvent,
  kind: string,
  sessionKey: string,
  text: string,
  appendTarget: OpenLine | null
): void {
  const streamKey = streamKeyOf(ev, kind)
  const parts = text.split('\n')
  for (let i = 0; i < parts.length; i++) {
    const part = parts[i]
    if (!part) continue
    if (i === 0 && appendTarget) {
      appendChunk(state, appendTarget, part)
      continue
    }
    pushLine(state, ev, kind, streamKey, sessionKey, part)
  }
}

function processEvent(state: StreamState, ev: LogEvent): void {
  const kind = ev.kind || 'log'
  const text = ev.text ?? ev.error ?? ''
  const family = FAMILY_BY_KIND[kind]
  const sessionKey = sessionKeyOf(ev)

  if (DELTA_KINDS.has(kind)) {
    const streamKey = streamKeyOf(ev, kind)
    // Close any other open stream belonging to this same session so intra-session transitions
    // never reopen closed lines, while concurrent sessions (e.g. duo_review expert1/expert2)
    // each keep their own open delta line.
    closeOpenForSession(state, sessionKey, streamKey)
    if (!text) return

    let lastLine: OpenLine | null = null
    const parts = text.split('\n')
    for (let i = 0; i < parts.length; i++) {
      if (i > 0) state.open.delete(streamKey)
      const part = parts[i]
      if (!part) continue
      const current = state.open.get(streamKey)
      if (current) {
        appendChunk(state, current, part)
        lastLine = current
      } else {
        const created = pushLine(state, ev, kind, streamKey, sessionKey, part)
        state.open.set(streamKey, created)
        lastLine = created
      }
    }
    if (family) {
      const fk = familyKeyOf(ev, family)
      const prev = state.buffers.get(fk)
      if (!prev) state.lastSnapshot.delete(fk)
      state.buffers.set(fk, { text: (prev?.text ?? '') + text, open: lastLine, streamKey })
    }
    return
  }

  if (family) {
    const fk = familyKeyOf(ev, family)
    const buffered = state.buffers.get(fk)
    state.buffers.delete(fk)
    // A snapshot only extends a delta line that is still open; a line closed by an intervening
    // event or by a newline must never be reopened, which would reorder the rendered stream.
    const lineStillOpen =
      !!buffered && !!buffered.open && state.open.get(buffered.streamKey) === buffered.open
    // Close open streams for this session so an interleaved snapshot from another family within
    // the same session cannot leave a prior stream open, while concurrent sessions keep theirs.
    closeOpenForSession(state, sessionKey)
    // A snapshot always terminates its family, even when it carries no text: chunks on either
    // side of an empty snapshot must never merge into one paragraph.
    if (!text) return
    if (buffered && (text === buffered.text || buffered.text.startsWith(text))) {
      state.lastSnapshot.set(fk, text)
      return
    }
    if (!buffered && state.lastSnapshot.get(fk) === text) return

    if (buffered && text.startsWith(buffered.text)) {
      const suffix = text.slice(buffered.text.length)
      if (!suffix) {
        state.lastSnapshot.set(fk, text)
        return
      }
      emitSnapshotText(state, ev, kind, sessionKey, suffix, lineStillOpen ? buffered.open : null)
      state.lastSnapshot.set(fk, text)
      return
    }

    emitSnapshotText(state, ev, kind, sessionKey, text, null)
    state.lastSnapshot.set(fk, text)
    return
  }

  if (isBlankHousekeeping(kind, text)) return
  // Any non-coalescable event closes open delta lines for its session (or all open lines when
  // the event is an untagged epoch-level event with neither session_role nor session_id) so
  // later deltas start a fresh line.
  if (!ev.session_role && !ev.session_id) {
    state.open.clear()
  } else {
    closeOpenForSession(state, sessionKey)
  }
  const streamKey = streamKeyOf(ev, kind)
  if (!text) {
    pushLine(state, ev, kind, streamKey, sessionKey, '')
  } else {
    for (const part of text.split('\n')) {
      if (!part) continue
      pushLine(state, ev, kind, streamKey, sessionKey, part)
    }
  }
}

function truncateHistory(state: StreamState, maxLines: number): void {
  if (maxLines <= 0 || state.lines.length <= maxLines) return
  const dropped = state.lines.length - maxLines
  state.lines.splice(0, dropped)
  let orphaned: OpenLine[] | null = null
  for (const [streamKey, rec] of state.open) {
    const index = rec.index - dropped
    if (index < 0) {
      // A line trimmed away by the bound must never stay referenced as the open target: writing
      // through a detached index would silently swallow every following chunk of the stream.
      state.open.delete(streamKey)
      orphaned = orphaned ?? []
      orphaned.push(rec)
      continue
    }
    rec.index = index
  }
  // The stream's family buffer keeps accumulating text for snapshot de-duplication, but it must
  // no longer claim a (now removed) open line, or the next snapshot would append to a dead record.
  // Kept off the hot path: the branch above only fires if the open-line invariant ever breaks.
  if (!orphaned) return
  for (const [fk, buffer] of state.buffers) {
    if (buffer.open && orphaned.includes(buffer.open)) {
      state.buffers.set(fk, { ...buffer, open: null })
    }
  }
}

export interface LogStreamAccumulator {
  push(events: LogEvent[]): FormattedLogLine[]
  lines(): FormattedLogLine[]
  reset(): void
}

/**
 * Incremental streaming accumulator.
 *
 * The accumulator owns an already-materialized history baseline plus a cursor: `push(events)` only
 * consumes `events.slice(cursor)`, so feeding the full live array on every frame never reprocesses
 * the baseline. Open delta lines buffer plain text chunks and only the single changed line object is
 * re-created per flush. At most `maxLines` lines are retained; the oldest are spliced away in place.
 */
export function createLogStreamAccumulator(
  opts: { maxLines?: number } = {}
): LogStreamAccumulator {
  const maxLines = typeof opts.maxLines === 'number' ? opts.maxLines : DEFAULT_MAX_LINES
  let state = initialState()
  let cursor = 0

  return {
    push(events: LogEvent[]): FormattedLogLine[] {
      if (events.length < cursor) {
        // The caller replaced its source array (e.g. a log history refresh): start clean.
        state = initialState()
        cursor = 0
      }
      for (let i = cursor; i < events.length; i++) {
        processEvent(state, events[i])
      }
      cursor = events.length
      flushDirty(state)
      truncateHistory(state, maxLines)
      return state.lines
    },
    lines(): FormattedLogLine[] {
      return state.lines
    },
    reset(): void {
      state = initialState()
      cursor = 0
    }
  }
}

// buildLogLines coalesces streaming delta chunks into line-buffered, session-attributed log lines
// and reconciles trailing snapshots so no paragraph is printed twice. It stays a pure one-shot
// projection; the unbounded engine keeps its historical output byte-for-byte identical.
export function buildLogLines(events: LogEvent[]): LogLine[] {
  const accumulator = createLogStreamAccumulator({ maxLines: 0 })
  accumulator.push(events)
  return accumulator.lines()
}
