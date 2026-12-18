# Spec: Issue #104 — Transition running nib tasks out of `QUEUED_SLOT` immediately and project live nib logs/session runtime

## Problem

A `nib` task bound to a worker lease stays in `LAUNCHING` until the worker persists its first checkpoint. Both the REST node projection and the WebSocket board map `LAUNCHING` to `QUEUED_SLOT`, so an actively executing worker remains visually queued (up to the checkpoint window) even though it is already running.

In addition, the legacy control plane serves node logs from `BlobStore` shards only (`GET /api/v1/runs/{run_id}/nodes/{node_id}/logs`, `MCPNodeLogs`) and derives `NodeDetailResponse` session runtime from the legacy `NodeActor` + archived log shard. When a node is backed by a nib `TaskID`, live task events are invisible to the Web UI and `NodeDetailResponse` lacks `active_phase`, `worker_session.runtime`, and `qc_session.runtime`.

## Goals

1. Transition a bound nib task from `LAUNCHING` to `RUNNING` immediately when the worker begins executing the claimed lease, fenced by `(Generation, Attempt, LeaseID)` and idempotent on retry.
2. Project `TaskStatusRunning` to legacy `RUNNING` immediately in the control-plane REST/board projection and invalidate stale cached `QUEUED_SLOT` task snapshots when nib task events arrive.
3. Project nib task events into:
   - `GET /api/v1/runs/{run_id}/nodes/{node_id}/logs` (NDJSON `LogEvent` lines, honoring `?tail_lines=N`, falling back to legacy `BlobStore` shards when no nib task exists, and also used by `MCPNodeLogs`);
   - live `WSHub` node-log broadcasts so the Web UI inspector renders live logs;
   - `GET /api/v1/runs/{run_id}/nodes/{node_id}` fields `active_phase`, `worker_session.runtime`, and `qc_session.runtime` (round, session_id, token usage) derived from nib task events.

## Non-Goals

- Do not modify `internal/actor/run/work_promotion.go`, `internal/actor/run/nib_terminal_ack.go`, `internal/actor/run/nib_task_bridge.go`, or merge executor files (sibling slice ownership).
- Do not change the legacy `NodeActor` behavior when no nib task exists.
- Do not add new Actors or relax `nibboundary` / `hookspurity` boundaries.

## Frozen Behavior / Acceptance Criteria

### S1: Execution start fence (`LAUNCHING -> RUNNING`)
- A `TaskActor` RPC transitions a task from `LAUNCHING` to `RUNNING` when `(Generation, Attempt, LeaseID)` matches the active lease.
- Repeating the same transition for the same active lease is accepted idempotently without changing `UpdatedAt` or regressing a later status.
- Stale generation, stale attempt, wrong/empty lease, terminal status, `PAUSING`, `PAUSED`, `WAITING_HUMAN`, `DECISION_ANSWERED`, or mismatched status is rejected (or safely accepted as duplicate only when already `RUNNING` on the exact active lease).
- The worker invokes the transition at the start of `nib/worker/execute.go` before executor execution and before the first checkpoint.

### S2: Immediate node status projection
- `TaskStatusRunning` projects to `node.StatusRunning`.
- Control-plane task caches and board state are invalidated/refreshed when nib task events arrive so a previously cached `QUEUED_SLOT` snapshot cannot mask the running state.
- Existing JSON response field names remain unchanged.

### S3: Nib logs projection
- When a node has a nib `TaskID` and the nib client is configured, `GET /api/v1/runs/{run_id}/nodes/{node_id}/logs` returns NDJSON `daemon.LogEvent` records derived from nib task events.
- `?tail_lines=N` returns only the newest `N` events, validates non-positive/invalid values with 400 as before.
- When no nib task exists (no `TaskID`, no nib client, or task not found), the endpoint falls back to the legacy `BlobStore` shard behavior unchanged.
- `MCPNodeLogs` uses the same nib event projection (subject to its existing authorization/scope semantics).
- Live nib task events are broadcast over `WSHub` in the existing node-log event shape so the Web UI inspector updates in real time.

### S4: Node detail session runtime projection
- `GET /api/v1/runs/{run_id}/nodes/{node_id}` derives `active_phase`, `worker_session.runtime`, and `qc_session.runtime` (`session_id`, `round`, token usage) from nib task events when the node is backed by a nib task.
- Legacy `NodeActor` / `sessionRuntimeDigest` behavior remains unchanged for non-nib nodes and as a fallback when no nib runtime events are available.
- Existing response fields remain backward compatible.

## Negative / Edge Cases

- Cross-task/node isolation: events for task A never appear in task B's logs or runtime.
- Cross-epoch / stale event rejection: events from an older generation or stale attempt/lease never overwrite a newer running task projection.
- Idempotent duplicate start calls and duplicate/replayed task events do not duplicate log lines or double-count token usage.
- Missing task, 404 nib task, nil task client, and `tail_lines` invalid inputs behave cleanly.

## Out-of-Scope Compatibility

- Legacy `BlobStore` log shards remain the fallback source when no nib task is present.
- Existing REST JSON fields (`status`, `active_phase`, `worker_session`, `qc_session`, `runtime`) retain their names and types.
