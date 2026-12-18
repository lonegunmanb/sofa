# Feature Specification: Fix Issue #104 — Nib Running Status and Live Logs

## Problem

When a worker claims a `nib` task, `TaskActor` moves the task from `QUEUED` to
`LAUNCHING` in `BindLease`. The status only transitions to `RUNNING` on the
first `Checkpoint` call, which may be up to 30 minutes away. The control plane
currently maps `LAUNCHING` to `QUEUED_SLOT`, so the REST API and WebUI show an
actively executing worker as queued.

In addition, `GET /api/v1/runs/{run_id}/nodes/{node_id}/logs`,
`MCPNodeLogs`, the live WebSocket log fan-out, and `NodeDetailResponse` session
runtime fields are derived only from the legacy `BlobStore` shards and legacy
`NodeActor` state. Runs driven by `nib` `TaskActor` therefore have no live logs,
no live session runtime, and no immediate `RUNNING` projection.

## User Stories

### Story 1 — Immediate RUNNING status for claimed nib tasks

As an operator, when a `nib` worker starts executing a claimed task I want the
task and node to report `RUNNING` immediately, without waiting for the first
checkpoint.

Acceptance criteria:
1. When a worker begins executing a claimed lease, it issues a fenced
   execution-start transition to `TaskActor` that moves `LAUNCHING` to
   `RUNNING`.
2. The transition is fenced by `(Generation, Attempt, LeaseID)` and is
   idempotent on retry or duplicate delivery.
3. A stale generation, stale attempt, or stale lease cannot move the task to
   `RUNNING`, and `ConfirmRelease`, `CompleteTask`, `PauseTask`, `WaitHuman`,
   and terminal transitions remain authoritative.
4. The control-plane task status cache is invalidated when task events arrive,
   so a previously cached `QUEUED_SLOT` projection cannot mask the new
   `RUNNING` state.

### Story 2 — Project nib task events into node logs and WebSocket streams

As an operator, I want `GET /api/v1/runs/{run_id}/nodes/{node_id}/logs` to
return the nib task's JSONL log stream, with `tail_lines=N` support, and I want
the same records to arrive on the live WebSocket topic used by the WebUI
`NodeInspectorDrawer`.

Acceptance criteria:
1. When a node carries a nib `TaskID` and the server has a nib client, node
   logs are served from the nib task event projection instead of the legacy
   `BlobStore` shards.
2. `tail_lines=N` returns only the newest N records, preserving valid NDJSON
   framing and existing response headers.
3. The legacy `BlobStore` shard path remains intact and is used when no nib
   task exists.
4. `MCPNodeLogs` uses the same nib projection so REST and MCP parity holds.
5. Live nib task log events are broadcast on the same WebSocket node-log
   contract consumed by the WebUI.

### Story 3 — Project nib session runtime into NodeDetailResponse

As an operator, I want the `GET /api/v1/runs/{run_id}/nodes/{node_id}`
response to include `active_phase`, `worker_session.runtime`, and
`qc_session.runtime` (round, session_id, token usage) derived from nib task
events, with the same semantics as the legacy `NodeActor`.

Acceptance criteria:
1. `NodeDetailResponse.ActivePhase` reflects the latest nib task phase
   (`work`, `gatekeeper`, or `qc`).
2. `worker_session.runtime` and `qc_session.runtime` reflect the latest
   session id, round, and token usage for their role.
3. Malformed, unattributed, and oversized records are skipped without
   aborting the projection.
4. `boardOnly` (`?projection=board`) does not perform legacy archive reads,
   matching existing board behavior.

## Negative, Idempotency & Compatibility Cases

- Stale lease/attempt/generation execution-start calls are rejected or ignored
  and never overwrite `RUNNING`, `PAUSED`, `WAITING_HUMAN`, or terminal state.
- Replaying the exact execution-start request is idempotent.
- A node with no nib task, or a server without a nib client, falls back to the
  existing legacy `BlobStore` log path with unchanged status codes and headers.
- Existing `tail_lines` validation (empty, zero, negative, non-integer) remains
  unchanged.
- Existing REST `NodeDetailResponse` JSON field names and `node.Status` enum
  values remain unchanged.
- Cross-namespace/run isolation is preserved: a task event stream is read only
  through the node's own `TaskID` and generation.

## Out of Scope

- Changes to `internal/actor/run/work_promotion.go`,
  `internal/actor/run/nib_terminal_ack.go`,
  `internal/actor/run/nib_task_bridge.go`, or merge executor files (owned by a
  parallel sibling task).
- Changes to legacy `NodeActor` state semantics or removal of the legacy
  `BlobStore` fallback.
- New WebUI components; the existing `NodeInspectorDrawer` consumes the
  projected APIs and WebSocket frames.
