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

export function createTaskLogState(): TaskLogState {
  return { entries: [], activeStages: {}, evicted: false }
}

export function mergeTaskEvents(
  state: TaskLogState, _incoming: readonly TaskEvent[], _maxEntries = MAX_LOG_ENTRIES,
): TaskLogState {
  return state
}

export function formatEventPayload(_payload: unknown): string {
  return ''
}
