# Global System Pause Wire Contract (Issue #149)

## Durable Actor State

`OperatorActor` (`global` ID) persists:

- `SystemPause`: `Paused`, `Reason`, `GraceSeconds`, `Immediate`, `PausedAt`,
  `Generation`, `Revision`, `UpdatedAt`.
- `SystemGeneration`: monotonically increasing lock/transition generation.
- `SystemTransition`: `Generation`, `DesiredPaused`, `StartedAt`, `CompletedAt`,
  `Targets[]`, `RetryAttempt`, `RetryDueAt`.
  - Target states: `pending`, `applied`, `failed`, `skipped`.
  - Target outcomes for resume: `queued` and `resumed` are independent flags,
    both confirmed only when state is `applied`.
- `StatusRevision` / `StatusUpdatedAt`: monotonic snapshot ordering used by the
  dashboard and WebSocket subscriber.
- `Runs`: durable `RunSummary` index including `Status`, `ManualPaused`,
  `PauseSource` (`global` or `manual`), `ResumeQueued`, and `SystemGeneration`.

`SystemPauseTransitionRetry` reminder name:
`operator-system-transition-retry`. Retry backoff starts at 1s, doubles, and caps
at 30s; a confirmed result resets `RetryAttempt`/`RetryDueAt` and unregisters
the reminder. Reminder callbacks are generation-fenced.

## Admission and Fence Errors

- Structured error code: `SYSTEM_PAUSED`.
- REST returns HTTP `409 Conflict` with `{ "error_code": "SYSTEM_PAUSED", ... }`.
- MCP returns the same protocol-level error code for early and late refusals.
- CLI exits non-zero and prints the structured error message.
- Refused fresh/recovered uploads release any partial persisted Run state and
  are retryable after `SystemResume`.
- Reconcile-side gates return `SYSTEM_PAUSED` without marking nodes failed.
- Every fresh task dispatch, merge enqueue, and after-action step checks the
  durable gate immediately before the side effect.

## REST / MCP / CLI Response Shape

`SystemPauseResp` fields:

```json
{
  "paused": true,
  "reason": "maintenance",
  "grace_seconds": 30,
  "immediate": false,
  "generation": 2,
  "revision": 7,
  "updated_at": "2026-12-22T00:00:00Z",
  "global_paused_count": 2,
  "manual_paused_count": 1,
  "affected_run_ids": ["run-a", "run-b"],
  "pending_run_ids": ["run-c"],
  "pending_count": 1,
  "applied_run_ids": ["run-a"],
  "queued_run_ids": [],
  "queued_count": 0,
  "resumed_run_ids": [],
  "failed_runs": {"run-d": "temporary worker outage"}
}
```

Rules:

1. Optimistic pause/resume responses place newly requested targets in
   `pending_run_ids` / `pending_count`. They never copy pending IDs into
   `resumed_run_ids`.
2. `resumed_run_ids` contains only targets confirmed with state `applied`,
   `desired_paused=false`, and `resumed=true` (including idempotent retry of an
   already-resumed target).
3. `queued_run_ids` contains only confirmed `queued=true` outcomes; queued is not
   reported as resumed.
4. `failed_runs` persists per-run failure messages in authoritative status.
5. Durable status counts (`global_paused_count`, `manual_paused_count`) derive
   from `RunSummary` pause provenance; terminal runs are excluded.
6. Upsert/removal publishes `system_pause_changed` only when displayed lock or
   provenance counts change, and bumps `revision`/`updated_at`.
7. WebUI accepts a snapshot only if newer by generation, revision, or
   `updated_at`, and re-arms pending polling with bounded backoff after errors.

## CLI Output

`sofa pause --all`, `sofa pause --status`, and `sofa resume --all` print:

- `Pending runs (<count>): <ids>` (or `Pending runs: <count>`).
- `Queued runs: <ids>`.
- `Resumed runs: <ids>` only for confirmed resumes.
- `Failed run <id>: <message>` per failed target, sorted by ID.

## Event Topic

- Topic: `sofa.system.events`.
- Event: `system_pause_changed` carrying the authoritative `SystemPauseResp`.
- WebSocket subscribers forward the event to connected dashboard clients.

## Traceability Tests

- Actor: `internal/actor/run/system_pause_test.go`,
  `system_pause_durable_test.go`, `system_pause_qc_rework_test.go`.
- REST/WS: `internal/server/system_pause_test.go`,
  `system_pause_qc_rework_test.go`.
- MCP: `internal/mcpserver/system_pause_tool_test.go`.
- CLI: `internal/cli/system_pause_cmd_test.go`,
  `mcp_cmd_test.go`.
- WebUI: `web/src/__tests__/system-pause.spec.ts`.
