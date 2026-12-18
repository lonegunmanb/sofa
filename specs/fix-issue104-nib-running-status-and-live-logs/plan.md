# Implementation Plan: Fix Issue #104 — Nib Running Status and Live Logs

## Scope

Allowed production paths:
- `contracts/actors/task_spec.go` (source of generated task actor contract)
- `nib/actor/task/**`
- `nib/actor/gen/task/**`
- `nib/worker/**`
- `nib/client/**`
- `nib/server/**`
- `internal/server/**`
- `internal/cli/server_cmd.go` (only if server wiring needs nib event stream/hub bridging)
- `specs/fix-issue104-nib-running-status-and-live-logs/**`

Read-only sibling-owned paths (never modify):
- `internal/actor/run/work_promotion.go`
- `internal/actor/run/nib_terminal_ack.go`
- `internal/actor/run/nib_task_bridge.go`
- merge executor files

## Old-Path Parity Table

| Old flag / caller / field | Old behavior | New destination |
| --- | --- | --- |
| `nib/actor/task/domain/bind.go` `BindLease` | `QUEUED/CLAIMING -> LAUNCHING` | Unchanged; worker calls new fenced `MarkRunning` when execution begins |
| `nib/actor/task/domain/checkpoint.go` `Checkpoint` | First checkpoint is the only `LAUNCHING -> RUNNING` transition | Preserved as an idempotent convergence path; new `MarkRunning` transitions immediately |
| `nib/worker/execute.go` `runTask` | Starts executor without reporting task status | Calls fenced, retry-safe `MarkRunning` before executing the assignment |
| `nib/worker.Options.EventSink` | Optional executor event sink | Preserved; scrubbed executor events are also projected into the fenced nib task event ledger when the task client supports event reporting |
| `nib/worker.TaskClient` | Bind/checkpoint/complete/wait/decision/get methods | Existing methods unchanged; optional `TaskEventReporter` capability added so existing fakes remain compatible |
| `internal/server/nib_proxy.go` `nibTaskStatusToNodeStatus` | `LAUNCHING -> QUEUED_SLOT`, `RUNNING -> RUNNING` | Unchanged mapping; immediate `RUNNING` comes from `MarkRunning` plus task-event cache invalidation |
| `internal/server/state_cache.go` `TaskStateCache` | TTL cache invalidated only by explicit `fresh` requests and writes | Also invalidated when nib task status/log events arrive over the nib event bridge |
| `internal/server/handlers.go` `handleGetNodeLogs` | Reads only legacy `BlobStore` shards | When node has nib `TaskID` and nib event reader exists, project nib task events with identical NDJSON headers/`tail_lines`/`epoch` behavior; otherwise legacy shard path unchanged |
| `internal/server/mcp_port.go` `MCPNodeLogs` | Reads only legacy `BlobStore` shards | Reuses the nib projection when node has a nib `TaskID`; falls back to legacy shards otherwise |
| `internal/server/handlers.go` `applyNodeActorState` / `sessionRuntimeDigest` | Reads legacy `NodeActor` state and current-epoch JSONL shard | Keeps legacy NodeActor state, but skips legacy archive digest for nib-backed nodes and derives `active_phase`, `worker_session.runtime`, `qc_session.runtime` from nib task events; legacy path unchanged |
| `internal/server/ws_hub.go` `sofa-events` frames | Legacy daemon PubSub frames only | Nib task log events are projected into the same `sofa-events` `WSEvent` + `LogEvent` JSON contract and fanned out by the control-plane `WSHub` |
| `nib/server` task lifecycle events | Publishes submit/pause/resume/cancel frames | TaskActor commits also notify the nib hub for `task_running` and task log events; status frames carry `run_id`/`node_addr`/`epoch` for scoped subscribers |
| `nib/server` REST task surface | `GET /tasks/{task_id}` | Adds `GET /tasks/{task_id}/events` (and matching `nib/client.GetTaskEvents`) for fenced, bounded event reads |

## Old-Path Parity Table (QC Round 1 Rework)

| Old flag / caller / field | Old behavior | New destination |
| --- | --- | --- |
| `internal/worker/runner/sofa_worker_executor.go` `harnessEventPayloadFor` | Serialized `session_role`/`round`/`text` only; dropped `event.Usage`, `event.SessionID`, and `event.Model` before `forwardHarnessEvents` enqueued the event | Add scrubbed `session_id`, `model`, and `usage` fields (all token counters plus scrubbed usage `model`/`api_call_id`) to `harnessEventPayload`; `forwardHarnessEvents` continues to serialize through `harnessEventPayloadFor` |
| `nib/worker/task_events.go` `taskEventMapper.sessionAttribution` | Always resolved `SessionRegistry` and filled missing session id/model from the latest registry entry at report time | Use explicit producer attribution when present; consult `SessionRegistry` only when both source `session_id` and `model` are absent, preserving legacy fallback for unattributed payloads |
| `nib/actor/gen/task/actor.go` `notifyTaskStatus` | Dedup key `task_id|generation|status` suppressed `task_running` after a same-generation resume/failover incremented `Attempt` | Key on `task_id|generation|attempt|lease_id|status` so each execution attempt notifies once and duplicate `MarkRunning` within an attempt stays idempotent |
| `internal/server/nib_runtime.go` `applyNibNodeRuntime` | Queried events with `detail.CurrentEpoch`, which `applyNodeActorState` overwrote with the legacy `NodeActor` epoch | Query with the authoritative nib/run epoch (`sum.CurrentEpoch`, falling back to `detail.CurrentEpoch` only when the run summary has no epoch) and project that epoch into the response |
| `internal/server/handlers.go` `applyNodeActorState` | Overwrote nib-backed `detail.CurrentEpoch`, then skipped the legacy digest solely because a nib event reader existed; 404/not-found then produced no runtime | Preserve the run epoch for nib-backed nodes, and choose nib vs legacy runtime after checking whether nib event projection is authoritative: 404/not-found/unsupported/error falls back to legacy digest; a successful `Found:true` ledger (including empty) suppresses legacy; `projection=board` still reads neither |
| `nib/worker/events.go` `scrubbingEventSink` | Stream-buffered every JSON string field by path, so a metadata value that was a prefix of a secret (for example `session_role:"worker"`) was emptied from the original event and emitted alone at finalization | Scrub structured event metadata fields atomically (`ScrubStrict`) without stream holdback while keeping streaming redaction for freeform text chunks; finalized tails remain bounded, idempotent, and secret-free |

## Architecture

### 1. Fenced `LAUNCHING -> RUNNING`

- Add `MarkRunning` to `contracts/actors/task_spec.go` and implement the pure domain decision in `nib/actor/task/domain/mark_running.go`.
- The decision requires the exact active `(TaskID, Generation, Attempt, LeaseID)` fence and an active `LAUNCHING` or `RUNNING` status. A duplicate `RUNNING` call is idempotent; stale fences, paused/waiting/terminal states, and mismatched leases are rejected.
- Regenerate `nib/actor/gen/task`; keep `Checkpoint`'s existing convergence behavior so out-of-order checkpoint calls still converge.
- Call `MarkRunning` from `nib/worker/execute.go` before `executors.Execute`, retrying transient errors with the same fence and treating rejected/stale responses as non-fatal so abort/pause/terminal authority is never overwritten.

### 2. Bounded Task Event Ledger

- Define `TaskLogEvent` in `nib/actor/task` with the exact legacy `LogEvent` JSON shape (`timestamp`, `run_id`, `node_addr`, `epoch`, `process_id`, `event_id`, `kind`, `tool_call_id`, `tool_name`, `text`, `error`, `usage`, `session_role`, `round`, `session_id`, `model`).
- Store retained events in `nib/actor/task/domain.State` with a bounded ring (both event count and byte budget) so an actor document cannot grow without limit.
- Add fenced, idempotent actor RPCs (implemented in hand-written `nib/actor/gen/task` event logic, not TLA control state):
  - `ReportTaskEvent` / batch variant: requires active `(Generation, Attempt, LeaseID)`, deduplicates by `event_id`, skips oversized events, and returns accepted/duplicate/dropped counts.
  - `GetTaskEvents`: requires matching `TaskID`/`Generation`, supports optional `Epoch` and `TailLines`, and returns raw JSON lines plus `total`/`truncated`.
- Worker-side reporting: a `taskEventSink` wraps the existing optional `Options.EventSink`, scrubs through the existing secret scrubber, maps executor `harness.<kind>`/`sofa.worker.outcome` events into `TaskLogEvent`, enriches `run_id`/`node_addr`/`epoch` from `TaskSpec.Payload` and `session_id` from `SessionRegistry`, and batches/flushes through `Tasks` when it implements `TaskEventReporter`. Existing sinks still receive every event.
- `TaskActor` notifies `nib/server` after commit so live events do not require polling.

### 3. Nib Server API & Live Fan-out

- Add `TaskEventNotifier` to `nib/server.ActorHostConfig` / TaskActor options; `nib/server` publishes them on `nib.task.events` (status and log frames include `run_id`, `node_addr`, `epoch`).
- Add `GET /api/v1/tasks/{task_id}/events` backed by `GetTaskEvents`; enforce bearer auth, `generation`/`epoch`/`tail_lines` parsing, and bounded output.
- Add `nib/client.GetTaskEvents` with the same option validation and an optional `NibEventWatcher` surface implemented by `*nib/client.Client.WatchEvents`.

### 4. Control-Plane Projection

- Add an optional `NibTaskEventReader` interface in `internal/server` (implemented by `nib/client.Client`) and a `nibProxy` helper that fetches raw event lines by `TaskID`/`Generation`.
- `handleGetNodeLogs` and `MCPNodeLogs`:
  - Resolve run/node first, then choose nib events when the node has a `TaskID` and the reader is available; otherwise use the unchanged legacy `BlobStore` path.
  - Preserve invalid `tail_lines` validation, explicit `epoch` single-shard semantics, NDJSON headers, and truncation headers.
  - Feed nib raw lines through the existing `tailRecordWindow`/`summarizeSessionRuntime` helpers where possible so malformed, oversized, and unattributed records behave identically to legacy logs.
- `NodeDetailResponse`:
  - Skip the legacy `sessionRuntimeDigest` blob read for nib-backed nodes.
  - After `applyStaticWorkerConfig` and `applyTaskStateToNodeDetail`, summarize nib task events into `active_phase` and per-role `session_id`/`round`/accumulated `usage`; `boardOnly` skips nib event reads too.
- Live bridge:
  - Control-plane `Server` starts a best-effort nib WebSocket bridge when the configured client implements `NibEventWatcher` (and exposes a testable `HandleNibEvent` entry point).
  - On `task_running` / any task lifecycle event, invalidate `TaskStateCache` for `task_id`.
  - On task log events, re-publish a `sofa-events` `WSEvent` with the `LogEvent` JSON payload so the existing WebUI live log path works unchanged.

## Constitution Check

- Spec-first: these artifacts are updated before production edits.
- Pure core: `MarkRunning` and event ledger reduction are deterministic domain functions with no IO.
- Real-dependency boundaries: worker → TaskActor uses `TaskClient`; nib/control-plane tests use real HTTP/WS fakes and in-memory actor state, not CLI mocks.
- Runtime enforcement: every execution-start and event write is fenced by monotonic `(Generation, Attempt, LeaseID)`.
- Single-node/distributed parity: embedded `--dev` and `--nib-endpoint` modes use the same nib HTTP/WS/client and TaskActor projection.
- Backward compatibility: legacy `BlobStore` logs, REST JSON fields, `NodeStatus` mapping, and optional `EventSink` behavior remain intact.

## Formal Verification

- `contracts/actors/task_spec.go` `OnMarkRunning` guards the control projection with
  `TerminalStatus == "none" && LeaseHeld && (Status == "LAUNCHING" || Status == "RUNNING")`,
  matching the domain fence and preventing `PAUSING`/terminal states from being overwritten.
- `verification/tla/generated/Task.tla` and `proofs.lock.json` were regenerated and verified
  incrementally via `scripts/verify-tla.sh` (no `--force`); `Task`, `ControllerTask`, and
  `TaskRegistryCluster` all pass TLC safety/liveness checks.
