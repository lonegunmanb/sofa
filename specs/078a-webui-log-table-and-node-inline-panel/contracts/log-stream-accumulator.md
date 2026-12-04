# Contract — `createLogStreamAccumulator`

```ts
export type FormattedLogLine = LogLine

export interface LogStreamAccumulator {
  push(events: LogEvent[]): FormattedLogLine[]
  lines(): FormattedLogLine[]
  reset(): void
}

export function createLogStreamAccumulator(opts?: { maxLines?: number }): LogStreamAccumulator
```

## Semantics

1. The accumulator owns a private `LogLine[]` history baseline and a `cursor` (number of input
   events already consumed).
2. `push(events)` processes **only** `events[cursor..]`; it never re-derives earlier lines from the
   history prefix. If `events.length < cursor` (the caller replaced its source array), the
   accumulator resets itself first.
3. `push` returns the internal `LogLine[]` array. Its identity is stable across pushes; appending
   mutates the array by `push(...)` and truncation uses `splice(0, excess)`.
4. Streaming deltas (`assistant_message_delta`, `assistant_reasoning_delta`,
   `assistant_tool_call_delta`, `tool_shell_output`) accumulate their text in a plain
   `string[]` chunk buffer per stream key. No `text += chunk` repeated concatenation is performed on
   an emitted line.
5. When an open line grows, exactly one new shallow object is created and written back at its stored
   index: `lines[index] = { ...line, text }`. Already-emitted objects are never mutated in place, and
   all other entries keep their reference identity.
6. `lines()` returns the same array (read it after `push`).
7. `reset()` clears lines, cursor and every open/buffer map, restoring the initial state. Key
   generation restarts at `0`; the accumulator is intended for a new node selection.
8. `maxLines` defaults to `5000`. When `lines.length > maxLines`, the oldest
   `lines.length - maxLines` entries are spliced away. `key` uniqueness is guaranteed because keys
   embed a monotonically increasing sequence number, independent of position.
9. `buildLogLines(events)` MUST remain a pure one-shot function with identical output and is
   implemented as an unbounded engine run (`maxLines: 0`), preserving its existing callers.
10. `maxLines <= 0` disables truncation entirely (used by the panel's explicit full-archive load, so
   every fetched row stays reachable and the server truncation banner is only ever about the tail).
11. Work within one `push` MUST be proportional to the batch: open chunks are appended to the
   per-`streamKey` buffer and the changed tail row is materialised **once per `push`** (a dirty set
   flushed after the event loop), never re-joined per chunk. A single `push` of `k` contiguous deltas
   therefore performs exactly one `join` over the accumulated chunks.

## Complexity

| Operation | Cost |
|-----------|------|
| `push` with `k` new events | `O(k)` event processing + one tail re-materialization per push (`O(len(open line))`), i.e. no per-chunk re-join |
| history baseline | never re-processed (`O(0)` per push) |
| truncation | `O(dropped)` |
| `reset` | `O(1)` (drops references) |

## Invariants

- No emitted `LogLine.text` is mutated in place.
- Only lines changed by the new events are re-created.
- Unclosed stream chunks are never lost while the stream key and kind stay contiguous.
- Snapshot reconciliation (`assistant_message`, `assistant_reasoning`) keeps the
  duplicate-suppression behaviour of `buildLogLines`.
