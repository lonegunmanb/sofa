# Tasks — Issue #149 Global System Pause/Resume

TDD order: every story lists failing test tasks before implementation tasks.

## T001 — Durable provenance & manual-pause isolation

- [x] T001.1 Write failing test: Run A manual PAUSED, Run B RUNNING, Run C FAILED → global pause pauses only B (`pause_source=global`), keeps A manual and C failed; global resume resumes only B.
- [x] T001.2 Write failing test: restart persistence — global pause lock and per-run provenance survive actor/server restart; manual resume after restart resumes only globally paused runs.
- [x] T001.3 Implement durable `SystemPauseState` / `RunSummary` provenance in `OperatorActor` and `RunActor`.
- [x] T001.4 Implement `canGlobalPause` / `canGlobalResume` provenance guards.

## T002 — Freeze new runs & single-run resume guard

- [x] T002.1 Write failing test: new run submission while globally paused returns `409 SYSTEM_PAUSED`.
- [x] T002.2 Write failing test: single-run `POST /api/v1/runs/{id}/resume` while globally paused returns `409 SYSTEM_PAUSED`.
- [x] T002.3 Implement `rejectIfSystemPaused` on run start/resume handlers and durable admission gate.

## T003 — Serialized scheduling admission & decision auto-resume fence (QC-001)

- [ ] T003.1 Write failing REST/MCP-shared regression: globally paused run with a pending nib task decision; answering the decision keeps the answer durable (`DECISION_ANSWERED`), does not enqueue a new worker attempt, and the worker stays parked; after permitted global resume the worker resumes.
- [ ] T003.2 Add optional `SchedulingAdmissionBackend` interface and implement `BeginSchedulingAdmission`/`EndSchedulingAdmission` on `daprBackend` and `CachingBackend`.
- [ ] T003.3 Fence `answerNibDecision` automatic `resumeTaskAfterDecision` with a scheduling admission lease; fallback to durable pause status read when the backend lacks the optional interface.
- [ ] T003.4 Ensure denied admission leaves the decision answer durable and reports `autoResumed=false`.

## T004 — Durable retry for transient target failures (QC-002)

- [ ] T004.1 Write failing test: a per-run `ResumeRun`/`PauseRun` transport error records `SystemTargetFailed`; without a status read or repeated public mutation, driving the retry reminder converges the transition.
- [ ] T004.2 Arm a generation-fenced retry reminder with bounded backoff after a pass with retryable failed targets.
- [ ] T004.3 Preserve `RetryAttempt` across failed-target passes and reset only on completion.

## T005 — Revision-fenced transition projection (QC-003)

- [ ] T005.1 Write failing test: manual `PauseRun` completes after global `PauseRun` RPC completion and before `RecordSystemTransitionResult`; Operator index keeps manual provenance and counts.
- [ ] T005.2 Add monotonic per-run `Revision` to `persistedRunState`/`RunSummary` and propagate through `PauseRunResp`/`ResumeRunResp`/`RecordSystemTransitionResultReq`.
- [ ] T005.3 Fence `applyTransitionResultToSummary` and `UpsertRun` so older revisions cannot overwrite newer authoritative projections.

## T006 — Queued global resume completion reporting (QC-004)

- [ ] T006.1 Write failing test: global resume queued while `PAUSING`; once the run becomes `RUNNING`, status moves the run from `QueuedRunIDs` to `ResumedRunIDs` and clears `QueuedCount`.
- [ ] T006.2 Advance queued transition targets in `OperatorActor.UpsertRun`, fenced by run ID and transition generation.
- [ ] T006.3 Verify REST/MCP/CLI summaries use the advanced target flags.

## T007 — Full-stack surfaces

- [x] T007.1 REST endpoints `GET/POST /api/v1/system/pause`, `POST /api/v1/system/resume` + WS broadcast.
- [x] T007.2 MCP tools `sofa_system_pause`, `sofa_system_resume`, `sofa_system_pause_status` with `ToolAnnotations`.
- [x] T007.3 CLI `sofa pause --all [--grace|--immediate]`, `sofa resume --all`, status display.
- [x] T007.4 WebUI top-bar Pause/Resume button, global-paused banner with separate global/manual counts, live WS updates.
- [x] T007.5 REST, MCP, CLI, and Vue 3 Vitest tests.

## T008 — Traceability & verification

- [x] T008.1 `specs/issue-149-global-system-pause/spec.md` and `contracts/system-pause.md`.
- [ ] T008.2 `specs/issue-149-global-system-pause/plan.md` and `tasks.md` (this file).
- [ ] T008.3 Update `/.sofa/artifacts/summary.md` with frozen diff scope (`nib/daprhost/state_manager.go`, nib tests, `PendingSystemPause`/`SchedulingLeases`, deferred lock finalization admission guard) and final verification results.
- [ ] T008.4 Run `gofmt`, `go build ./...`, `go vet`, `go run ./cmd/nibboundary ./nib/...`, `golangci-lint`, targeted + `-race` Go tests, WebUI Vitest, and combined gatekeeper command.
