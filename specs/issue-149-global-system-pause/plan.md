# Implementation Plan — Issue #149 Global System Pause/Resume

## 1. Scope & Goals

Implement a durable, provenance-aware global system pause/resume across the control plane:

- Persist global pause state and per-run `pause_source` (`manual` vs `global`) in `OperatorActor` durable state so it survives `sofa server` restarts.
- Freeze new scheduling while globally paused and reject single-run resume with `409 SYSTEM_PAUSED`.
- Cooperatively pause active runs (`RUNNING`, `QUEUED`, `PAUSING`, non-terminal, non-manual-paused), leaving manually `PAUSED` runs and terminal (`FAILED`/`SUCCEEDED`/`CANCELED`) runs untouched.
- Resume only runs whose provenance is `global`, including queued resume while `PAUSING`; never resume manual pauses or failed runs.
- Expose REST, WebSocket, MCP, CLI, and WebUI surfaces.

## 2. Architecture & Persistence

### 2.1 Durable Operator State (`internal/actor/run/operator_actor.go`)

`persistedOperatorState` persists:

- `Runs map[string]RunSummary` — authoritative per-run projection including `ManualPaused`, `PauseSource`, `SystemGeneration`, `ResumeQueued`, `ResumeQueuedSource`, and a monotonic per-run `Revision`.
- `SystemPause *SystemPauseState` — durable global lock (`Paused`, `Reason`, `GraceSeconds`, `Immediate`, `PausedAt`, `Generation`, `Revision`, `UpdatedAt`).
- `SystemTransition *SystemPauseTransition` — in-flight global transition with `Generation`, `DesiredPaused`, target list, retry attempt/due time, and completion timestamp.
- `PendingSystemPause *PendingSystemPauseState` — a pause request that arrived while scheduling admission leases were still active. The effective admission guard treats `PendingSystemPause != nil` as paused so new side effects cannot slip through during deferred lock finalization.
- `SchedulingLeases map[string]SchedulingAdmissionLease` — short-lived leases serializing fresh side effects with pause commit/finalization.

### 2.2 Serialized Scheduling Admission (`internal/actor/run/operator_system_admission.go`)

- `OperatorActor.BeginSchedulingAdmission` prunes expired leases, denies with `ErrCodeSystemPaused` when the durable pause lock or a pending pause is active, and otherwise grants a lease.
- `OperatorActor.EndSchedulingAdmission` releases the lease and finalizes a pending pause when no leases remain.
- `RunActor` uses this gate for fresh scheduling side effects (`run_scheduling_admission.go`).
- The server's automatic nib task resume after a decision answer is fenced with the same admission mechanism so answering a card while globally paused keeps the answer durable while the worker remains parked.

### 2.3 RunActor Provenance (`internal/actor/run/run_actor.go`)

- `PauseRun` records provenance (`manual` or `global`) and generation fencing; `canGlobalPause` excludes terminal, deleting, and manually paused runs.
- `ResumeRun` resumes only matching provenance; while `PAUSING`, a global resume is queued and applied by `applyQueuedResume` once the run settles.
- `saveStateLocked` increments a monotonic per-run state revision; `summaryFromState` projects it to the Operator.
- `PauseRunResp`/`ResumeRunResp` carry the revision so Operator receipts can be fenced against newer per-run projections.

### 2.4 Transition Orchestration (`internal/actor/run/operator_system_pause.go`)

- `SystemPause`/`SystemResume` are idempotent and return the current summary (`paused`, `global_paused_count`, `manual_paused_count`, affected/resumed/queued/failed run IDs).
- `runSystemTransition` drives per-run `PauseRun`/`ResumeRun` RPCs, records results, and arms a generation-fenced retry reminder with bounded backoff when retryable target failures remain.
- `applyTransitionResultToSummary` applies receipts only when they are not older than the stored per-run revision, so a late global reply cannot overwrite a newer manual pause provenance.
- `OperatorActor.UpsertRun` advances a queued global resume target from `Queued` to `Resumed` once the RunActor projection confirms the run actually resumed, fenced by run ID and transition generation.

### 2.5 Server Surfaces (`internal/server`)

- REST: `GET /api/v1/system/pause`, `POST /api/v1/system/pause` (`grace_seconds`, `immediate`), `POST /api/v1/system/resume`.
- WebSocket: publish system pause state changes so the WebUI updates live.
- Decision path: `answerNibDecision` keeps the answer durable and fences automatic `ResumeTask` through `SchedulingAdmissionBackend` (with a durable-status fallback); denied admission skips auto-resume.
- MCP: `sofa_system_pause`, `sofa_system_resume`, `sofa_system_pause_status` with `ToolAnnotations`; decision write shares the REST handler.
- CLI: `sofa pause --all [--grace <duration> | --immediate]`, `sofa resume --all`, and status display.
- WebUI: top-bar Pause/Resume button, global-paused banner showing global vs manual counts separately, live WS updates.

## 3. Old-Path Parity Table

| Old path | New behavior | Production caller | Test |
|---|---|---|---|
| `POST /api/v1/runs/{id}/resume` while globally paused | `409 SYSTEM_PAUSED` | `handleResumeRun` / `rejectIfSystemPaused` | `internal/server/system_pause_test.go`, `system_pause_qc_rework_test.go` |
| New run submission while globally paused | `409 SYSTEM_PAUSED` | `handleStartRun` / `rejectIfSystemPaused` | `internal/server/system_pause_test.go` |
| Single-run `PauseRun` | Records `pause_source=manual` | `handlePauseRun` → `daprBackend.PauseRun` | `internal/actor/run/system_pause_test.go` |
| Global pause | Pauses active non-manual runs, leaves manual/terminal untouched | `handleSystemPause` → `OperatorActor.SystemPause` | `internal/actor/run/system_pause_test.go`, `system_pause_durable_test.go` |
| Global resume | Resumes only `pause_source=global`, including queued while `PAUSING` | `handleSystemResume` → `OperatorActor.SystemResume` | `internal/actor/run/system_pause_durable_test.go` |
| Nib decision answer auto-resume | Fenced by scheduling admission; answer durable; worker parked while paused | `answerNibDecision` (REST + MCP shared) | `internal/server/system_pause_qc_rework_test.go` |
| Transient per-run RPC failure during global transition | Durable retry reminder with bounded backoff | `runSystemTransition` / `ReminderCall` | `internal/actor/run/system_pause_durable_test.go` |
| Late global result receipt after manual pause | Revision-fenced; manual provenance preserved | `applyTransitionResultToSummary` | `internal/actor/run/system_pause_durable_test.go` |
| Queued global resume completion | Target advances `QueuedRunIDs` → `ResumedRunIDs` | `OperatorActor.UpsertRun` | `internal/actor/run/system_pause_durable_test.go` |

## 4. Test Plan

- **Tier 1 unit tests** (`go test ./internal/actor/run ./internal/server ./internal/cli ./internal/mcpserver`):
  - Manual-pause isolation: Run A manual PAUSED, Run B RUNNING, Run C FAILED → global pause → global resume → only B resumes; A stays PAUSED, C stays FAILED.
  - Restart persistence: global pause state and provenance survive actor/server restart; manual resume after restart resumes only globally paused runs.
  - Freeze-new-runs and `409 SYSTEM_PAUSED` single-run resume guard.
  - QC-001: answering a task decision while globally paused keeps answer durable and does not enqueue/ResumeTask; after permitted resume the worker resumes.
  - QC-002: transient per-run RPC failure records `SystemTargetFailed`, arms generation-fenced retry reminder, and converges when the reminder is driven without a status read or repeated public mutation.
  - QC-003: manual pause landing after global RPC completion and before result recording preserves manual provenance/counts.
  - QC-004: queued global resume moves from `QueuedRunIDs` to `ResumedRunIDs` once the run becomes `RUNNING`.
- **Tier 2 / frontend**: REST, MCP, CLI, and Vue 3 Vitest tests (`web/src/__tests__/system-pause.spec.ts`).
- **Quality gates**: `gofmt`, `go build ./...`, `go vet`, `go run ./cmd/nibboundary ./nib/...`, `golangci-lint`, targeted + `-race` tests, WebUI Vitest, and the combined gatekeeper command.

## 5. Risks & Mitigations

- **Late/stale projections**: monotonic per-run revision fences both transition receipts and `UpsertRun` projections.
- **Retry storms**: generation-fenced retry with bounded exponential backoff and reminder scheduling; no retry once superseded or complete.
- **Bypassing global pause**: all scheduling side effects (including decision auto-resume) pass through `BeginSchedulingAdmission`; REST single-run resume and new runs are rejected with `409 SYSTEM_PAUSED`.
- **Manual provenance loss**: `canGlobalPause`/`canGlobalResume` and revision fencing keep manual runs untouched.
