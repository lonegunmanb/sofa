# Plan: Issue #104 — Immediate running status and live nib log/session projection

## Constitution Check

- Spec-first delivery: this spec/plan/tasks set precedes production edits.
- TDD: failing unit/contract tests will be added before production changes.
- Pure core boundaries: task state transition lives in `nib/actor/task/domain` (pure, hookspurity-safe); generated wire/RPC plumbing stays in `nib/actor/gen/task`; worker and server projections stay behind existing boundaries.
- `nibboundary`: `nib/**` must not import `sofa/internal|cmd|tools`; the legacy control-plane projection lives under `internal/server/**`.
- No modifications to sibling-owned `internal/actor/run/work_promotion.go`, `nib_terminal_ack.go`, `nib_task_bridge.go`, or merge executor files.

## Technical Approach

1. **Task domain + actor RPC**
   - Add `StartExecutionReq` / `StartExecutionResp` DTOs to `nib/actor/task/types.go`.
   - Add pure `StartExecution` transition in `nib/actor/task/domain` with exact active fence `(Generation, Attempt, LeaseID)`, idempotent duplicate handling when already `RUNNING`, and rejection for stale/terminal/non-launching states.
   - Add `StartExecution` to `TaskLogic` and the actor contract spec; regenerate generated actor files via the repository codegen tool. Add `DaprTaskClient.StartExecution` and worker client wiring.
   - Invoke `StartExecution` from `nib/worker/execute.go` before executor execution, retrying transient transport failures idempotently and refusing to run a stale/rejected fenced lease.

2. **Immediate status projection and event-driven cache invalidation**
   - Keep `nibTaskStatusToNodeStatus` mapping `TaskStatusRunning -> node.StatusRunning`.
   - Bridge nib task events into the control-plane server: invalidate `TaskStateCache` for affected `task_id` and refresh/broadcast node status so stale `QUEUED_SLOT` snapshots cannot persist.
   - Preserve cache key scoping by `(namespace, task/generation)` and never cross-contaminate nodes.

3. **Nib task event projection for logs and runtime**
   - Introduce a bounded, task-scoped event projection/cache in the control plane fed by the nib event stream, reusing `nib/worker/executor.Event`/`daemon.LogEvent` field shapes without importing `nib/worker` into `nib/server` unlawfully.
   - For `handleGetNodeLogs` and `MCPNodeLogs`: if node has a nib `TaskID` and `nibProxy().hasClient()`, read/replay projected task events, honoring `?tail_lines=N`; otherwise fall back to existing `BlobStore` shard code.
   - Broadcast live node log events on `WSHub` in the same event shape consumed by the Web UI (`NodeInspectorDrawer`).
   - For `NodeDetailResponse`, compute `active_phase` and per-role `runtime` (`session_id`, `round`, token usage) from the same nib event digest as S4; fall back to legacy `sessionRuntimeDigest` when absent.

## Old-Path Parity Table

| Old flag / caller / field | Old destination | New destination |
| --- | --- | --- |
| `TaskActor.BindLease` (`LAUNCHING`) | `nib/actor/task/domain/bind.go` -> status `LAUNCHING` -> internal status `QUEUED_SLOT` | Keep bind unchanged; new `StartExecution` (`LAUNCHING -> RUNNING`) called by `nib/worker/execute.go` before executor start; `TaskStatusRunning` already maps to `RUNNING` |
| `TaskActor.Checkpoint` implicit first transition | `nib/actor/task/domain/checkpoint.go:31` sets `RUNNING` | Kept for backward compatibility; `StartExecution` moves task to `RUNNING` earlier; checkpoint still updates seq/digest and remains idempotent for already-running tasks |
| `nib/worker/execute.go` `runTask` executor start | Direct `w.executors.Execute(...)` | Calls fenced `StartExecution` (via worker TaskClient) before `Execute`; transient errors retried idempotently |
| `internal/server/nib_proxy.go` `nibTaskStatusToNodeStatus` | `LAUNCHING/CLAIMING/QUEUED -> QUEUED_SLOT`, `RUNNING -> RUNNING` | Unchanged mapping; `TaskStatusRunning` now arrives immediately. Add event-driven `invalidateTask` / WS status refresh on `nib.task.events` |
| `internal/server/handlers.go` `handleGetNodeLogs` | Only `BlobStore` shards | If node `TaskID` + `nibProxy().hasClient()`: project nib task events (with `?tail_lines=N`); otherwise fall back to existing `BlobStore` shards |
| `internal/server` `MCPNodeLogs` | Only `BlobStore` shards / existing read path | Same nib event projection helper with fallback to legacy path |
| `internal/server/handlers.go` `applyNodeActorState` session runtime | `sessionRuntimeDigest` from legacy log shard | For nib task nodes, derive `active_phase` / `worker_session.runtime` / `qc_session.runtime` from nib task events; fall back to legacy digest |
| `internal/server/ws_hub.go` live node logs | Legacy `daemon` log events only | Also project nib task events into the existing WSHub node-log broadcast event shape (no field renames) |
| `internal/server/state_cache.go` `TaskStateCache` | TTL cache of task snapshots | Invalidate task on nib task events so stale `QUEUED_SLOT` is dropped immediately; preserve `(taskID,generation)` fence |
| `internal/cli/server_cmd.go` embedded nib wiring | Wiring creates embedded nib server/client (if present) | Only touch if needed to connect nib event stream/hub bridge; keep all existing flags and defaults |
| `internal/server/nib_task_events.go` `nibTaskQueryFromResponse` remote-only history | Raw `ListTaskEventsResp.Events` passed to `filterTaskEventsForNode`, `taskEventLogLines`, and `runtimeDigestFromTaskEvents` | Revalidate response/event `TaskID`, fence to the latest active generation/attempt/lease, and deduplicate event IDs via the canonical task-event buffer before both log and runtime projection |

## Verification

- Targeted unit tests for domain transition, generated actor RPC, worker start call/retry, status mapping/cache invalidation, log projection + fallback + tail_lines, WS broadcast, and node detail runtime parity.
- `go test -race -count=1 ./nib/actor/task/... ./nib/actor/gen/task/... ./nib/worker/... ./nib/client/... ./nib/server/... ./internal/server/...`
- `golangci-lint run` on changed packages; `go run ./cmd/nibboundary ./nib/...` if `nib/` changes.

## Sibling Boundary Matrix

| Path | Ownership | Allowed in this slice |
| --- | --- | --- |
| `internal/actor/run/work_promotion.go` | sibling worker | no |
| `internal/actor/run/nib_terminal_ack.go` | sibling worker | no |
| `internal/actor/run/nib_task_bridge.go` | sibling worker | no |
| `internal/worker/runner/sofa_merge_executor.go` | sibling worker (merge base ref handling) | no |
| `internal/worker/runner/sofa_worker_executor.go` | this slice (harness event payload enrichment only: `session_id`, `model`, `usage`) | yes |
| `nib/actor/task/**`, `nib/actor/gen/task/**` | this slice | yes |
| `nib/worker/**` | this slice | yes |
| `nib/client/**`, `nib/server/**` | this slice | yes |
| `internal/server/**` | this slice | yes |
| `internal/cli/server_cmd.go` | this slice (wiring only) | yes |

## Old-Path Parity Table — QC-001..QC-004 History Projection Rework

`rg`/`gopls symbols` blast-radius review covered every caller of the replaced helper
chain: `queryNibTaskEvents` -> `nibTaskQueryFromResponse` -> `mergeTaskEventHistories` /
`fenceTaskEventHistory` -> `projectNibNodeLogs` / `applyNibTaskRuntime`.

| Old flag / caller / field | Old behavior | New destination |
| --- | --- | --- |
| `Server.queryNibTaskEvents` (`internal/server/nib_task_events.go`) | Read remote history without durable task fence or node/run/epoch scope; `projectNibNodeLogs` and `applyNibTaskRuntime` filtered after retention | Delegates to shared `Server.queryNibTaskHistory` with `nibTaskHistoryScope`; durable `GetTask` supplies generation/attempt/lease when known; old signature retained as a wrapper for compatibility tests |
| `Server.projectNibNodeLogs` -> `filterTaskEventsForNode` | Node/generation/epoch filter ran after remote-only retention/dedup | Builds `nibTaskHistoryScope{TaskID, RunID, CanonicalAddr, OriginalAddr, Generation, Epoch}` and consumes normalized `query.Events` directly |
| `Server.applyNibTaskRuntime` -> `filterTaskEventsForNode` | Separate runtime filter path could diverge from logs | Uses the same `queryNibTaskHistory` scope path with epoch `0`, preserving legacy cross-epoch runtime projection |
| `nibTaskQueryFromResponse` | Rejected foreign `TaskID` envelope by dropping valid local history; merged/fenced without scope or active-fence validation; post-retention dedupe | Routes through `nibTaskQueryFromEnvelope`, independently validates the envelope, keeps eligible local history on an invalid envelope, and normalizes before retention; keeps the existing signature via a compatibility wrapper |
| `mergeTaskEventHistories` / `fenceTaskEventHistory` | Used `TaskEventBuffer` before scope/fence validation and dedupe, causing false clipping and replay admission | Route through `normalizeTaskEventHistory` (task/run/node/generation/epoch + active fence, inferred fence fallback, full-input dedupe, then 2,048-event retention); wrappers retain existing signatures |
| `task.GetTaskResp.{Generation,Attempt,LeaseID}` | Not consulted by the remote event reader projection path | `activeFenceFromSnapshot` enforces the durable generation/attempt/lease when known; otherwise the fence is inferred only from eligible events |
