# Implementation Plan: Fix Issue #104 — Nib Running Status and Live Logs

## Scope

Allowed production paths:
- `nib/actor/task/**`
- `nib/actor/gen/task/**`
- `contracts/actors/task_spec.go` (source of generated task actor contract)
- `nib/worker/execute.go`, sibling `nib/worker/` files
- `nib/client/**`
- `nib/server/**`
- `internal/server/**`
- `internal/cli/server_cmd.go` (only if server wiring needs nib event stream/hub bridging)
- `specs/fix-issue104-nib-running-status-and-live-logs/**`

Explicitly out of scope:
- `internal/actor/run/work_promotion.go`
- `internal/actor/run/nib_terminal_ack.go`
- `internal/actor/run/nib_task_bridge.go`
- merge executor files

## Old-Path Parity Table

| Old flag / caller / field | Current behavior | New destination |
| --- | --- | --- |
| `nib/worker/execute.go` `runTask` execution start | Executes task without a TaskActor status update; status remains `LAUNCHING` until `Checkpoint` | Fenced `MarkRunning` (new task RPC) called at execution start with `(Generation, Attempt, LeaseID)` |
| `nib/actor/task/domain/bind.go` `BindLease` | Moves `QUEUED`/`CLAIMING` to `LAUNCHING` | Unchanged; `MarkRunning` performs `LAUNCHING -> RUNNING` |
| `nib/actor/task/domain/checkpoint.go` `Checkpoint` | Moves task to `RUNNING` only when first checkpoint arrives | Remains a valid fallback/idempotent transition from `LAUNCHING` or `RUNNING` |
| `internal/server/nib_proxy.go` `nibTaskStatusToNodeStatus` | `LAUNCHING -> QUEUED_SLOT`, `RUNNING -> RUNNING` | Unchanged mapping; immediate `RUNNING` comes from the worker's `MarkRunning` transition and task-event cache invalidation |
| `internal/server/handlers.go` `handleGetNodeLogs` | Reads only legacy `BlobStore` shards | When node has nib `TaskID` and nib client exists, project nib task events; otherwise legacy shard path unchanged |
| `internal/server/mcp_port.go` `MCPNodeLogs` | Reads only legacy `BlobStore` shards | Reuse the same nib task event projection, falling back to legacy shards |
| `internal/server/handlers.go` `applyNodeActorState` / `sessionRuntimeDigest` | Reads legacy `NodeActor` state and current-epoch JSONL log | Project `active_phase`, `worker_session.runtime`, `qc_session.runtime` from nib task events when node has a nib `TaskID`; legacy path unchanged |
| `internal/server/ws_hub.go` node log broadcasts | Only legacy PubSub/daemon frames | Bridge nib task events to the same WebSocket node-log topic/frame contract |
| `nib/server` TaskActor status events | Publishes task status lifecycle frames | Ensure task status + log/session events are persisted/projected and available to `nib/client` and `internal/server` |

## Design Steps

1. Add an idempotent, fenced `MarkRunning` task domain decision and RPC.
2. Call it from `nib/worker/execute.go` when execution begins, with retry-safe
   semantics and no impact on pause/abort/settlement.
3. Add a nib task event store/projection readable through `nib/client`, plus
   live event streaming, with bounded per-task event retention and JSONL
   formatting compatible with legacy `LogEvent`.
4. Project nib task events into:
   - `GET /api/v1/runs/{run_id}/nodes/{node_id}/logs`
   - `MCPNodeLogs`
   - live `WSHub` node-log frames
   - `NodeDetailResponse` `active_phase` and session runtime fields
5. Invalidate `TaskStateCache` on nib task status events.
6. Add focused unit/integration tests for isolation, rerun/idempotency, and
   backward compatibility.

## Constitution Check

- Spec-first: this directory is created before production edits.
- Pure core: `MarkRunning` lives in `nib/actor/task/domain` and is deterministic;
  the actor RPC is generated and transport-agnostic.
- Real-dependency boundaries: worker → TaskActor uses the existing
  `TaskClient`/Dapr client boundary; server tests use in-memory nib fakes.
- Runtime enforcement: execution start is fenced by
  `(Generation, Attempt, LeaseID)`.
- Single-node/distributed parity: both embedded and external nib modes use the
  same client/task event projection.
