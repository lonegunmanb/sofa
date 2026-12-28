import type { ApiError, EventFilter } from './client'
import type { EventGap, InteractEvent, InteractTaskRequest, JournalEvent } from './types'

export async function streamEvents(
  _filter: EventFilter | undefined,
  _handlers: { onEvent: (ev: JournalEvent) => void; onGap?: (gap: EventGap) => void; onError?: (err: ApiError) => void },
  _opts?: { lastEventId?: string; signal?: AbortSignal },
): Promise<void> {
  throw new Error('Pending event stream implementation')
}

export async function streamInteractTask(
  _taskId: string, _req: InteractTaskRequest, _handlers: { onEvent: (ev: InteractEvent) => void }, _signal?: AbortSignal,
): Promise<void> {
  throw new Error('Pending interaction stream implementation')
}
