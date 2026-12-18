# Tasks: Issue #104 — Immediate running status and live nib log/session projection

Each story lists failing tests before implementation (TDD). Negative, idempotency, and backward-compatibility tests are mandatory.

## Story 1: Fenced execution-start transition (`LAUNCHING -> RUNNING`)

- [x] T101 (red) Domain tests in `nib/actor/task/domain`: `StartExecution` transitions `LAUNCHING -> RUNNING` for exact `(Generation, Attempt, LeaseID)`; duplicate call is idempotent; stale generation/attempt/lease, terminal/paused/waiting/mismatched status are rejected.
- [x] T102 (red) Generated actor / consumer tests: `TaskActor.StartExecution` RPC and `DaprTaskClient.StartExecution` compile and round-trip; generated actor rejects stale fence without regression.
- [x] T103 (red) Worker tests in `nib/worker`: `runTask` invokes `StartExecution` with exact assignment fence before executor runs; transport failure retries idempotently; stale rejection skips execution; nil/legacy fake client compatibility.
- [x] T104 Implement `task.StartExecutionReq/Resp`, pure domain transition, `TaskLogic` wrapper, actor contract + generated code, client adapter, and `nib/worker/execute.go` invocation.

## Story 2: Immediate running-status projection & event-driven cache invalidation

- [x] T201 (red) `internal/server` tests: `TaskStatusRunning` projects to `RUNNING`; a nib task event invalidates cached `QUEUED_SLOT` snapshot for that task and not other tasks/nodes; existing REST response fields unchanged.
- [x] T202 Implement event-driven task state invalidation/refresh and WS status projection (preserving namespace/task/generation isolation and JSON compatibility).

## Story 3: Project nib task events into node logs, WS live logs, and MCP logs

- [x] T301 (red) Control-plane tests: `GET /api/v1/runs/{run_id}/nodes/{node_id}/logs` returns NDJSON `LogEvent` lines from nib task events; `?tail_lines=N` returns newest N; invalid tail returns 400 (compat); node without TaskID / without nib client / missing nib task falls back to legacy `BlobStore` shards; cross-node/task isolation.
- [x] T302 (red) `MCPNodeLogs` tests: nib-backed node returns projected events; legacy fallback unchanged; incompatible/forbidden scope handling preserved.
- [x] T303 (red) `WSHub` / live bridge tests: nib task log events broadcast on the existing node-log WS event shape to the matching run/node only; replayed/duplicate events are not duplicated.
- [x] T304 Implement bounded nib task event projection, log endpoint integration, MCP integration, and WS live broadcast.

## Story 4: Project nib task events into `NodeDetailResponse` session runtime

- [x] T401 (red) `internal/server` node detail tests: nib task events yield `active_phase` (`work`/`gatekeeper`/`qc`), `worker_session.runtime` and `qc_session.runtime` with `session_id`, `round`, and accumulated token usage; legacy shard fallback unchanged; stale generation/attempt events ignored.
- [x] T402 Implement nib runtime digest projection and wire into `NodeDetailResponse` without changing legacy response fields.

## Story 5: Spec artifacts, verification, and summary

- [x] T501 Write/update `spec.md`, `plan.md` (`## Old-Path Parity Table`), `tasks.md`, and `/.sofa/artifacts/summary.md` (`## Production Wiring`, `## Rerun & Compat Tests`).
- [x] T502 Run targeted tests, race tests, `golangci-lint`, and `nibboundary`; verify diff against Old-Path Parity Table and sibling file boundary.

## Story 6: QC-001 remote reader response fencing rework

- [x] T601 (red) Add `TestNibTaskEventReaderResponseIsFencedAndDeduplicated` and `TestNibTaskQueryRejectsMismatchedResponseTaskID` covering cross-task rejection, active attempt/lease fencing, duplicate event IDs, and stale/duplicate runtime usage.
- [x] T602 Normalize remote-only task event history through task-ID validation, canonical generation/attempt/lease fencing, and deduplication before log and runtime projection.

## Story 7: QC-001..QC-004 shared scoped history projection rework

- [x] T701 (red) Add table-driven `TestNibTaskHistoryProjection` covering valid baseline logs/runtime, cross-task/cross-run/cross-node/cross-generation/wrong-lease isolation, stale-attempt-only history, invalid remote envelope with and without local history, duplicate active usage, 1,025-event overlapping history without false clipping, 2,048-window replay retention, upstream truncation, and explicit tail behavior.
- [x] T702 Implement one shared `queryNibTaskHistory` path for logs and runtime: durable `GetTask` attempt/lease fence when known, scope validation before selection/ID reservation, eligible-event fence inference, envelope-independent local fallback, full-input deduplication before 2,048 retention, and preservation of upstream truncation/explicit tail semantics.
