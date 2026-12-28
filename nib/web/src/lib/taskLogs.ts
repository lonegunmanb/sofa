import type { TaskEvent } from '../api/types'

export const MAX_LOG_ENTRIES = 2000

export interface AttributedTaskEvent {
  event: TaskEvent
  stageId: string
  formattedPayload: string
}

export interface TaskLogState {
  entries: AttributedTaskEvent[]
  activeStages: Record<string, string>
  evicted: boolean
}

const LEADING_STAGES: unique symbol = Symbol('leadingStages')

type InternalTaskLogState = TaskLogState & {
  [LEADING_STAGES]?: Record<string, string>
}

function getLeadingStages(state: TaskLogState): Record<string, string> | undefined {
  const value = (state as InternalTaskLogState)[LEADING_STAGES]
  return value === undefined ? undefined : { ...value }
}

function setLeadingStages(state: TaskLogState, stages: Record<string, string>): void {
  Object.defineProperty(state, LEADING_STAGES, {
    value: { ...stages },
    enumerable: false,
    configurable: true,
    writable: true,
  })
}

export function createTaskLogState(): TaskLogState {
  const state: TaskLogState = { entries: [], activeStages: {}, evicted: false }
  setLeadingStages(state, {})
  return state
}

function parsePayloadObject(payload: unknown): Record<string, unknown> | null {
  let value: unknown = payload
  if (typeof payload === 'string') {
    const trimmed = payload.trim()
    if (trimmed === '') return null
    try {
      value = JSON.parse(trimmed) as unknown
    } catch {
      return null
    }
  }
  if (value === null || typeof value !== 'object' || Array.isArray(value)) return null
  return value as Record<string, unknown>
}

function extractStageId(payload: Record<string, unknown> | null): string | undefined {
  if (payload === null) return undefined
  const raw = payload.stage_id
  if (typeof raw !== 'string') return undefined
  const trimmed = raw.trim()
  return trimmed === '' ? undefined : trimmed
}

function eventIdentity(event: TaskEvent, formattedPayload: string): string {
  if (typeof event.event_id === 'string' && event.event_id !== '') return event.event_id
  return `${event.generation}:${event.attempt ?? 0}:${event.type}:${event.created_at}:${formattedPayload}`
}

function cloneTaskLogState(state: TaskLogState): TaskLogState {
  const clone: TaskLogState = {
    entries: [...state.entries],
    activeStages: { ...state.activeStages },
    evicted: state.evicted,
  }
  const leadingStages = getLeadingStages(state)
  if (leadingStages !== undefined) setLeadingStages(clone, leadingStages)
  return clone
}

function finalizeTaskLogState(state: TaskLogState, maxEntries: number): TaskLogState {
  if (maxEntries >= 0 && state.entries.length > maxEntries) {
    const trimCount = state.entries.length - maxEntries
    const trimmed = state.entries.slice(0, trimCount)
    const leadingStages = getLeadingStages(state) ?? {}
    for (const entry of trimmed) applyStageEvent(leadingStages, entry.event)
    state.entries = state.entries.slice(trimCount)
    state.evicted = true
    setLeadingStages(state, leadingStages)
  }
  return state
}

function stageTransition(
  activeStages: Record<string, string>,
  event: TaskEvent,
  parsed: Record<string, unknown> | null,
  explicitStage: string | undefined,
): void {
  if (event.type !== 'nib.task.stage' || explicitStage === undefined) return
  const stageKey = `${event.generation}:${event.attempt ?? 0}`
  const status = typeof parsed?.status === 'string' ? parsed.status.trim() : ''
  if (status === 'RUNNING') {
    activeStages[stageKey] = explicitStage
  } else if (activeStages[stageKey] === explicitStage) {
    delete activeStages[stageKey]
  }
}

function applyStageEvent(activeStages: Record<string, string>, event: TaskEvent): void {
  if (event.type !== 'nib.task.stage') return
  const parsed = parsePayloadObject(event.payload)
  stageTransition(activeStages, event, parsed, extractStageId(parsed))
}

function applyEventAttribution(
  state: TaskLogState,
  event: TaskEvent,
  formattedPayload: string,
): AttributedTaskEvent {
  const parsed = parsePayloadObject(event.payload)
  const explicitStage = extractStageId(parsed)
  const stageKey = `${event.generation}:${event.attempt ?? 0}`
  let stageId = ''
  if (event.type === 'nib.task.stage') {
    if (explicitStage !== undefined) {
      stageId = explicitStage
      stageTransition(state.activeStages, event, parsed, explicitStage)
    }
  } else if (explicitStage !== undefined) {
    stageId = explicitStage
  }
  if (stageId === '') stageId = state.activeStages[stageKey] ?? ''
  return { event, stageId, formattedPayload }
}

function appendAttributedEvent(
  state: TaskLogState,
  event: TaskEvent,
  seen: Set<string>,
  preformattedPayload?: string,
): void {
  const formattedPayload = preformattedPayload ?? formatEventPayload(event.payload)
  const identity = eventIdentity(event, formattedPayload)
  if (seen.has(identity)) return
  seen.add(identity)
  state.entries.push(applyEventAttribution(state, event, formattedPayload))
}

function eventTimestamp(event: TaskEvent): number | undefined {
  if (typeof event.created_at !== 'string' || event.created_at.trim() === '') return undefined
  const value = Date.parse(event.created_at)
  return Number.isFinite(value) ? value : undefined
}

interface SequencedEvent {
  event: TaskEvent
  formattedPayload: string
  identity: string
}

function toSequencedEvent(event: TaskEvent): SequencedEvent {
  const formattedPayload = formatEventPayload(event.payload)
  return { event, formattedPayload, identity: eventIdentity(event, formattedPayload) }
}

function snapshotPrecedes(first: SequencedEvent[], second: SequencedEvent[]): boolean {
  const firstHead = eventTimestamp(first[0].event)
  const secondHead = eventTimestamp(second[0].event)
  if (firstHead !== undefined && secondHead !== undefined && firstHead !== secondHead) {
    return firstHead < secondHead
  }
  const firstTail = eventTimestamp(first[first.length - 1].event)
  const secondTail = eventTimestamp(second[second.length - 1].event)
  if (firstTail !== undefined && secondTail !== undefined && firstTail !== secondTail) {
    return firstTail < secondTail
  }
  return true
}

function stitchSnapshotEvents(earlier: SequencedEvent[], later: SequencedEvent[]): SequencedEvent[] {
  const laterIndex = new Map<string, number>()
  for (let index = 0; index < later.length; index += 1) {
    if (!laterIndex.has(later[index].identity)) laterIndex.set(later[index].identity, index)
  }
  if (!earlier.some((item) => laterIndex.has(item.identity))) return [...earlier, ...later]

  const merged: SequencedEvent[] = []
  const seen = new Set<string>()
  const emit = (item: SequencedEvent): void => {
    if (seen.has(item.identity)) return
    seen.add(item.identity)
    merged.push(item)
  }
  let laterPos = 0
  for (const item of earlier) {
    const at = laterIndex.get(item.identity)
    if (at !== undefined && at >= laterPos) {
      while (laterPos < at) {
        emit(later[laterPos])
        laterPos += 1
      }
      emit(later[at])
      laterPos = at + 1
    } else if (at === undefined) {
      emit(item)
    }
  }
  while (laterPos < later.length) {
    emit(later[laterPos])
    laterPos += 1
  }
  return merged
}

export function mergeTaskSnapshots(
  first: readonly TaskEvent[],
  second: readonly TaskEvent[],
): TaskEvent[] {
  const firstEvents = first
    .filter((event): event is TaskEvent => event !== null && typeof event === 'object')
    .map(toSequencedEvent)
  const secondEvents = second
    .filter((event): event is TaskEvent => event !== null && typeof event === 'object')
    .map(toSequencedEvent)
  if (firstEvents.length === 0) return secondEvents.map((item) => item.event)
  if (secondEvents.length === 0) return firstEvents.map((item) => item.event)
  const ordered = snapshotPrecedes(firstEvents, secondEvents)
    ? stitchSnapshotEvents(firstEvents, secondEvents)
    : stitchSnapshotEvents(secondEvents, firstEvents)
  return ordered.map((item) => item.event)
}

export function mergeTaskEvents(
  state: TaskLogState, incoming: readonly TaskEvent[], maxEntries = MAX_LOG_ENTRIES,
): TaskLogState {
  const next = cloneTaskLogState(state)
  const seen = new Set<string>()
  for (const existing of next.entries) {
    seen.add(eventIdentity(existing.event, existing.formattedPayload))
  }
  for (const ev of incoming) {
    if (ev === null || typeof ev !== 'object') continue
    appendAttributedEvent(next, ev, seen)
  }
  return finalizeTaskLogState(next, maxEntries)
}

interface ReplayBoundary {
  identity: string
  stages: Record<string, string>
}

function replaySequence(
  sequence: readonly SequencedEvent[],
  boundary: ReplayBoundary | null,
  maxEntries: number,
  evicted: boolean,
): TaskLogState {
  const state = createTaskLogState()
  const seen = new Set<string>()
  const entries: AttributedTaskEvent[] = []
  const stagesBefore: Array<Record<string, string>> = []
  const boundaryStages = boundary === null ? {} : { ...boundary.stages }
  let boundaryApplied = boundary === null

  for (const item of sequence) {
    if (!boundaryApplied && boundary !== null && item.identity === boundary.identity) {
      state.activeStages = { ...boundaryStages }
      boundaryApplied = true
    }
    if (seen.has(item.identity)) continue
    seen.add(item.identity)
    stagesBefore.push({ ...state.activeStages })
    entries.push(applyEventAttribution(state, item.event, item.formattedPayload))
    if (!boundaryApplied && boundary !== null) applyStageEvent(boundaryStages, item.event)
  }

  const trimCount = maxEntries >= 0 && entries.length > maxEntries
    ? entries.length - maxEntries
    : 0
  state.entries = trimCount > 0 ? entries.slice(trimCount) : entries
  state.evicted = evicted || trimCount > 0
  setLeadingStages(state, state.entries.length > 0 ? stagesBefore[trimCount] : state.activeStages)
  return state
}

export function mergeTaskSnapshotWithLive(
  snapshot: readonly TaskEvent[],
  live: TaskLogState,
  maxEntries = MAX_LOG_ENTRIES,
): TaskLogState {
  const snapshotEvents = snapshot.filter((ev): ev is TaskEvent => ev !== null && typeof ev === 'object')
  if (snapshotEvents.length === 0) return cloneTaskLogState(live)
  if (live.entries.length === 0) {
    const sequence = snapshotEvents.map(toSequencedEvent)
    return replaySequence(sequence, null, maxEntries, live.evicted)
  }

  const liveIndex = new Map<string, number>()
  for (let index = 0; index < live.entries.length; index += 1) {
    const entry = live.entries[index]
    const identity = eventIdentity(entry.event, entry.formattedPayload)
    if (!liveIndex.has(identity)) liveIndex.set(identity, index)
  }
  const hasOverlap = snapshotEvents.some((event) =>
    liveIndex.has(eventIdentity(event, formatEventPayload(event.payload))))

  const sequence: SequencedEvent[] = []
  const queued = new Set<string>()
  const enqueue = (event: TaskEvent, formattedPayload?: string): void => {
    const payload = formattedPayload ?? formatEventPayload(event.payload)
    const identity = eventIdentity(event, payload)
    if (queued.has(identity)) return
    queued.add(identity)
    sequence.push({ event, formattedPayload: payload, identity })
  }

  if (hasOverlap) {
    let livePos = 0
    for (const snapshotEvent of snapshotEvents) {
      const identity = eventIdentity(snapshotEvent, formatEventPayload(snapshotEvent.payload))
      const liveAt = liveIndex.get(identity)
      if (liveAt !== undefined && liveAt >= livePos) {
        while (livePos < liveAt) {
          const entry = live.entries[livePos]
          livePos += 1
          enqueue(entry.event, entry.formattedPayload)
        }
        const entry = live.entries[liveAt]
        livePos = liveAt + 1
        enqueue(entry.event, entry.formattedPayload)
      } else if (liveAt === undefined) {
        enqueue(snapshotEvent)
      }
    }
    while (livePos < live.entries.length) {
      const entry = live.entries[livePos]
      livePos += 1
      enqueue(entry.event, entry.formattedPayload)
    }
  } else {
    const snapshotFirst = eventTimestamp(snapshotEvents[0])
    const snapshotLast = eventTimestamp(snapshotEvents[snapshotEvents.length - 1])
    const liveFirst = eventTimestamp(live.entries[0].event)
    const liveLast = eventTimestamp(live.entries[live.entries.length - 1].event)
    const liveBeforeSnapshot = liveLast !== undefined && snapshotFirst !== undefined
      && liveLast < snapshotFirst && !(snapshotLast !== undefined && liveFirst !== undefined && snapshotLast < liveFirst)
    if (liveBeforeSnapshot) {
      for (const entry of live.entries) enqueue(entry.event, entry.formattedPayload)
      for (const event of snapshotEvents) enqueue(event)
    } else {
      for (const event of snapshotEvents) enqueue(event)
      for (const entry of live.entries) enqueue(entry.event, entry.formattedPayload)
    }
  }

  const firstLive = live.entries[0]
  const leadingStages = getLeadingStages(live)
  const boundary: ReplayBoundary = {
    identity: eventIdentity(firstLive.event, firstLive.formattedPayload),
    stages: leadingStages ?? (live.evicted ? { ...live.activeStages } : {}),
  }
  return replaySequence(sequence, boundary, maxEntries, live.evicted)
}

export function formatEventPayload(payload: unknown): string {
  if (payload === null || payload === undefined) return ''
  if (typeof payload === 'string') return payload
  if (typeof payload === 'number' || typeof payload === 'boolean') return String(payload)
  if (typeof payload === 'bigint') return payload.toString()
  try {
    const seen = new WeakSet<object>()
    const encoded = JSON.stringify(payload, (_key, value: unknown) => {
      if (typeof value === 'bigint') return value.toString()
      if (value !== null && typeof value === 'object') {
        if (seen.has(value)) return '[Circular]'
        seen.add(value)
      }
      return value
    })
    if (typeof encoded === 'string') return encoded
  } catch {
    // Fall through to a safe string conversion.
  }
  try {
    return String(payload)
  } catch {
    return ''
  }
}
