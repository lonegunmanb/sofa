# Contracts: Session-Attributed, Line-Buffered Execution Logs (`006-webui-execution-logs`)

## 1. Host-to-Daemon Metadata Contract

Every event forwarded through `runtime.Event.OnEvent` MAY carry host-only session metadata:

| Field | Type | Invariant |
| :--- | :--- | :--- |
| `SessionRole` / `session_role` | `string` | One of `worker`, `qc`, `gatekeeper`; absent/empty for legacy or host-only unrelated events. |
| `Round` / `round` | `int` | Optional positive integer (1-based attempt). `0` means absent and is omitted from JSON. |
| `SessionID` / `session_id` | `string` | Optional opened harness session id (`sess.ID()`); omitted when absent. |
| `Model` / `model` | `string` | Optional resolved model id; omitted when absent. |

- `internal/session` stamps role/round/model from `WorkSessionConfig` / `QCSessionConfig` plus `SessionID = sess.ID()` on every forwarded event **only when** at least one of role/round/model is non-zero, so legacy configurations keep byte-identical events.
- `internal/worker/daemon` copies these fields into BOTH the `sofa-events` PubSub payload and the archived JSONL line. Event ordering, blob keys, size caps, and checkpoint-upload behavior are unchanged.
- Neither metadata nor a label override may be attached to unrelated event kinds.

## 2. Session Roles & Lifecycle Kinds

- `worker`: emitted by the Work phase (`RunWorkPhase`), `round` = 1-based work attempt.
- `qc`: emitted by the QC phase (`RunQCPhase`), `round` = 1-based QC round, `model` = resolved QC model (inherits worker model/profile/effort/provider/harness/sandbox when unset).
- `gatekeeper`: host-emitted lifecycle events only — `gatekeeper_start`, `gatekeeper_failure`, `gatekeeper_result` — `round` = 1-based gatekeeper attempt. No agent session metadata (`session_id`/`model`) is fabricated.

## 3. Prefix Format

```
[e<epoch> · <role>[#<round>] · <kind>]
```

- `#<round>` is appended only when `round` is a positive integer.
- When `session_role` is absent (legacy logs): `[e<epoch> · <kind>]`.
- `·` is U+00B7 MIDDLE DOT.

## 4. Coalescing Contract (`web/src/lib/logStream.ts`)

- Coalescable kinds: `assistant_message_delta`, `assistant_reasoning_delta`, `assistant_tool_call_delta`, `tool_shell_output`.
- Coalescing key: `(epoch, session_role, session_id, kind, tool_call_id)`.
- Contiguous chunks with the same key append in place; a new line starts only:
  1. on `\n` inside a chunk (the remainder starts a new line), or
  2. when the key/kind changes (non-contiguous same-key chunks never merge).
- Empty coalescable chunks contribute nothing.

## 5. Snapshot Reconciliation Contract

Trailing `assistant_message` / `assistant_reasoning` snapshots reconcile with the buffered deltas of the same session (key `(epoch, session_role, session_id, family)` where `family ∈ {message, reasoning}`):

- `snapshot == buffered` → drop (exact duplicate).
- `snapshot.startsWith(buffered)` → emit only `snapshot.slice(buffered.length)` (suffix), appended to the open delta line when it belongs to the same session/family, else rendered as a new snapshot line.
- `buffered.startsWith(snapshot)` → drop (already printed).
- Otherwise (diverged) → emit the full snapshot once.
- A snapshot closes the family buffer; the next delta of that family resets the buffer, so the same paragraph is never printed twice.

Line-buffering invariants for snapshot rows:

- Snapshot rows are line-buffered exactly like deltas: `\n` inside a snapshot or snapshot suffix starts
  a new record. A rendered `LogLine.text` never contains a newline.
- For a suffix, the leading segment (before the first `\n`) may extend the open delta line; every
  following non-empty segment is emitted as its own snapshot line record.
- A diverged snapshot is split the same way into newline-delimited records.

Line-openness invariants:

- A buffered line is **open** only while no later event of a different key/kind has closed it. A suffix
  is appended only to an open line; a closed line is never mutated, because that would reorder the
  stream and could erase a `\n` boundary. When the line is closed, the suffix is emitted as a new
  snapshot line.
- Repeated-snapshot suppression is scoped to the current family buffer. Starting a new delta buffer
  for a family clears the suppression, so a legitimate snapshot in a later message is never dropped
  merely because it equals the previous message's snapshot. Suppression still applies to repeated
  snapshots with no intervening new deltas.

## 6. Empty Housekeeping Suppression

- `assistant_usage` rows with no text never render.
- `assistant_message` / `assistant_reasoning` rows with empty text never render.
- Empty coalescable deltas never render.

Suppression and lifecycle are independent: an empty `assistant_message` / `assistant_reasoning`
snapshot renders no row, but it still closes the family buffer and its open delta line. Chunks on
opposite sides of an empty snapshot therefore never merge into one paragraph.

## 7. Sticky Auto-Scroll Contract (`NodeInspectorDrawer.vue`)

- Distance from bottom = `scrollHeight - scrollTop - clientHeight`.
- Follow (auto-scroll to bottom) by default.
- Pause following when distance `> 24px` (user scrolled up).
- Resume following when distance `<= 24px` (user returned to the bottom).
- Auto-scroll after log updates via `nextTick`; the `scroll` listener is added on mount (and when the viewer appears) and removed on unmount.

## 8. Frontend Propagation Contract (`RunDetailView.vue`)

Live `sofa-events` payloads are mapped into `LogEvent` preserving `session_role`, `round`, `session_id`, `model`, `usage`, `tool_call_id`, and `tool_name` so live and historical lines render identically.