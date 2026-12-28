import { describe, expect, it } from 'vitest'
import type { TaskEvent } from '../api/types'
import {
  createTaskLogState,
  formatEventPayload,
  MAX_LOG_ENTRIES,
  mergeTaskEvents,
  mergeTaskSnapshotWithLive,
  mergeTaskSnapshots,
} from './taskLogs'

const stamp = '2026-01-02T00:00:00Z'
function event(id: string, fields: Partial<TaskEvent> = {}): TaskEvent {
  return { event_id: id, task_id: 'task-a', generation: 3, attempt: 1, type: 'log', created_at: stamp, payload: id, ...fields }
}

// Probe 1: Stage completion and log merging share the same active stage ledger.
// Probe 2: Replay IDs, per-attempt keys, and the exact buffer limit.
// Probe 3: Check ordered retained IDs and attribute another batch after eviction.
// Probe 4: Replays and mismatched stage completions must preserve attribution.
// Probe 5: Use object and JSON string payloads; this module has no transport.
describe('taskLogs: adversarial merge and attribution', () => {
  it('deduplicates event IDs within a batch and across snapshot/live batches, without deduping distinct IDs', () => {
    const a = event('a')
    const b = event('b', { payload: a.payload })
    const snapshot = mergeTaskEvents(createTaskLogState(), [a, b])
    const state = mergeTaskEvents(snapshot, [a, event('c'), event('c')])
    expect(state.entries.map(({ event }) => event.event_id)).toEqual(['a', 'b', 'c'])
  })

  it('deduplicates empty event IDs using the fallback tuple', () => {
    const a = event('', { payload: { line: 'same line' } })
    const distinct = [a,
      { ...a, attempt: 2 },
      { ...a, generation: 4 },
      { ...a, type: 'stderr' },
      { ...a, created_at: '2026-01-02T00:00:01Z' },
      { ...a, payload: { line: 'other line' } },
    ]
    const snapshot = mergeTaskEvents(createTaskLogState(), distinct)
    const replayed = mergeTaskEvents(snapshot, distinct.map((entry) => ({ ...entry })))
    expect(replayed.entries.map(({ event }) => event)).toEqual(distinct)
  })

  it('rejects a replayed stage start before it can reopen a completed stage', () => {
    const start = event('start', { type: 'nib.task.stage', payload: { stage_id: 'render', status: 'RUNNING' } })
    const done = event('done', { type: 'nib.task.stage', payload: { stage_id: 'render', status: 'SUCCEEDED' } })
    const snapshot = mergeTaskEvents(createTaskLogState(), [start, done])
    expect(snapshot.activeStages).toEqual({})
    const state = mergeTaskEvents(snapshot, [{ ...start }, event('implicit')])
    expect(state.entries.map(({ event, stageId }) => [event.event_id, stageId])).toEqual([
      ['start', 'render'], ['done', 'render'], ['implicit', ''],
    ])
    expect(state.activeStages).toEqual({})
  })

  it('evicts the oldest entry past 2000 but keeps independent active stages for later batches', () => {
    expect(MAX_LOG_ENTRIES).toBe(2000)
    const atLimit = mergeTaskEvents(createTaskLogState(), [
      event('start', { type: 'nib.task.stage', payload: JSON.stringify({ stage_id: 'render', status: 'RUNNING' }) }),
      event('parallel-start', { attempt: 2, type: 'nib.task.stage', payload: { stage_id: 'encode', status: 'RUNNING' } }),
      ...Array.from({ length: 1998 }, (_, i) => event(`line-${i}`)),
    ])
    expect(atLimit.entries).toHaveLength(2000)
    expect(atLimit.evicted).toBe(false)
    const overflow = mergeTaskEvents(atLimit, [event('overflow')])
    expect(overflow.entries).toHaveLength(2000)
    expect(overflow.entries[0].event.event_id).toBe('parallel-start')
    expect(overflow.evicted).toBe(true)
    const state = mergeTaskEvents(overflow, [event('late'), event('parallel', { attempt: 2 }), event('new-gen', { generation: 4 })])
    expect(state.entries[0].event.event_id).toBe('line-2')
    expect(state.activeStages).toEqual({ '3:1': 'render', '3:2': 'encode' })
    expect(state.entries.slice(-3).map(({ stageId }) => stageId)).toEqual(['render', 'encode', ''])
    expect(state.evicted).toBe(true)
  })

  it('attributes stage completion to its own stage and only clears a matching active stage', () => {
    const state = mergeTaskEvents(createTaskLogState(), [
      event('start', { type: 'nib.task.stage', attempt: undefined, payload: { stage_id: 'render', status: 'RUNNING' } }),
      event('other-done', { type: 'nib.task.stage', attempt: 0, payload: { stage_id: 'prepare', status: 'SUCCEEDED' } }),
      event('during', { attempt: 0 }),
      event('done', { type: 'nib.task.stage', attempt: 0, payload: { stage_id: 'render', status: 'SUCCEEDED' } }),
      event('after', { attempt: undefined }),
    ])
    expect(state.entries.map(({ stageId }) => stageId)).toEqual(['render', 'prepare', 'render', 'render', ''])
    expect(state.activeStages).toEqual({})
  })

  it('prefers explicit payload stage IDs without replacing the active stage', () => {
    const state = mergeTaskEvents(createTaskLogState(), [
      event('start', { type: 'nib.task.stage', payload: { stage_id: 'render', status: 'RUNNING' } }),
      event('explicit', { payload: JSON.stringify({ stage_id: 'prepare', message: 'other stage' }) }),
      event('invalid-explicit', { payload: { stage_id: 42 } }),
      event('implicit', { payload: 'plain line' }),
    ])
    expect(state.entries.map(({ stageId }) => stageId)).toEqual(['render', 'prepare', 'render', 'render'])
    expect(state.activeStages).toEqual({ '3:1': 'render' })
  })

  it('formats plain text and structured values and tolerates unserializable values', () => {
    const cyclic: Record<string, unknown> = {}
    cyclic.self = cyclic
    expect(formatEventPayload('plain line')).toBe('plain line')
    expect(formatEventPayload({ message: 'rendered ½' })).toContain('rendered ½')
    for (const value of [null, undefined, cyclic, 10n]) {
      expect(typeof formatEventPayload(value)).toBe('string')
    }
  })

  it('stitches overlapping snapshot tails into chronological order without duplicates', () => {
    const a = [event('a'), event('b'), event('c')]
    const b = [event('b'), event('c'), event('d')]
    expect(mergeTaskSnapshots(a, b).map(({ event_id }) => event_id)).toEqual(['a', 'b', 'c', 'd'])
    expect(mergeTaskSnapshots(b, a).map(({ event_id }) => event_id)).toEqual(['a', 'b', 'c', 'd'])
  })

  it('preserves active live stage attribution when merging a snapshot tail whose stage start was evicted', () => {
    const start = event('start', { type: 'nib.task.stage', payload: { stage_id: 'render', status: 'RUNNING' } })
    const live = mergeTaskEvents(createTaskLogState(), [
      start,
      ...Array.from({ length: MAX_LOG_ENTRIES }, (_, index) => event(`row-${index}`)),
    ])
    expect(live.evicted).toBe(true)
    expect(live.activeStages).toEqual({ '3:1': 'render' })
    const snapshot = Array.from({ length: 500 }, (_, index) =>
      event(`row-${MAX_LOG_ENTRIES - 500 + index}`))
    const merged = mergeTaskSnapshotWithLive(snapshot, live)
    expect(merged.activeStages).toEqual({ '3:1': 'render' })
    expect(merged.entries.every(({ stageId }) => stageId === 'render')).toBe(true)
    const next = mergeTaskEvents(merged, [event('next-row')])
    expect(next.entries.at(-1)?.stageId).toBe('render')
  })

  it('replays retained stage markers from an empty state so earlier rows are not attributed to a later stage', () => {
    const before = event('before')
    const start = event('start', { type: 'nib.task.stage', payload: { stage_id: 'render', status: 'RUNNING' } })
    const during = event('during')
    const live = mergeTaskEvents(createTaskLogState(), [start, during])
    const merged = mergeTaskSnapshotWithLive([before, start, during], live)
    expect(merged.entries.map(({ event: item, stageId }) => [item.event_id, stageId])).toEqual([
      ['before', ''], ['start', 'render'], ['during', 'render'],
    ])
    expect(merged.activeStages).toEqual({ '3:1': 'render' })
  })

  it('applies evicted stage context only from the retained live boundary', () => {
    const start = event('start', { type: 'nib.task.stage', payload: { stage_id: 'render', status: 'RUNNING' } })
    const live = mergeTaskEvents(createTaskLogState(), [
      start,
      ...Array.from({ length: MAX_LOG_ENTRIES }, (_, index) => event(`row-${index}`)),
    ])
    const older = event('older-before-stage')
    const snapshot = [older, ...Array.from({ length: 500 }, (_, index) =>
      event(`row-${MAX_LOG_ENTRIES - 500 + index}`))]
    const merged = mergeTaskSnapshotWithLive(snapshot, live, MAX_LOG_ENTRIES + 100)
    expect(merged.entries.find(({ event: item }) => item.event_id === 'older-before-stage')?.stageId).toBe('')
    expect(merged.entries
      .filter(({ event: item }) => item.event_id?.startsWith('row-') === true)
      .every(({ stageId }) => stageId === 'render')).toBe(true)
    expect(merged.activeStages).toEqual({ '3:1': 'render' })
  })

  it('honors stage completion markers while merging an earlier snapshot tail with a newer tail', () => {
    const start = event('start', { type: 'nib.task.stage', payload: { stage_id: 'render', status: 'RUNNING' } })
    const earlier = [start, event('a')]
    const done = event('done', { type: 'nib.task.stage', payload: { stage_id: 'render', status: 'SUCCEEDED' } })
    const later = [event('b'), done, event('after')]
    const merged = mergeTaskSnapshotWithLive(mergeTaskSnapshots(earlier, later), createTaskLogState())
    expect(merged.entries.map(({ event, stageId }) => [event.event_id, stageId])).toEqual([
      ['start', 'render'], ['a', 'render'], ['b', 'render'], ['done', 'render'], ['after', ''],
    ])
    expect(merged.activeStages).toEqual({})
  })
})
