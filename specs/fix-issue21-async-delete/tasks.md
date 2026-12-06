# Tasks: `fix-issue21-async-delete`

**Input**: `spec.md`, `plan.md`

## Phase 1 — RED (tests first, must fail before production edits)

- [x] T001 Add `internal/actor/run/async_delete_test.go`:
      `TestRunActor_DeleteRunNoWaitReturnsDeletingThenCompletes` (async response `DELETING`, delete
      reminder registered, `DELETING` projection published, gated cleanup finishes to `DELETED`,
      every reminder unregistered).
- [x] T002 Add `TestRunActor_DeleteRunSyncUnregistersDeleteReminder` (sync delete succeeds and drops
      a pre-registered delete reminder; a repeated `NoWait` delete is idempotent `DELETED`).
- [x] T003 Add `TestRunActor_DeleteReminderRetriesFailedCleanup` (first branch delete fails, reminder
      retry reaches `DELETED` and unregisters the reminder).
- [x] T004 Add `TestRunActor_ReminderSelfUnregistersWhenRunMissing` (reconcile + delete reminders on a
      vanished Run unregister instead of firing forever).
- [x] T005 Add `TestRunActor_DeletingRunRejectsRestartPaths` (`ResumeRun`, `PauseRun`, `RerunNode`,
      `WakeFailedNode`, `OnNodeEvent`, `Reconcile` never resurrect `DELETING` → `RUNNING`).
- [x] T006 Add server tests: `no_wait=true` query plumbing, MCP `no_wait`, and `DELETING` → `DELETED`
      ingestion via `EventIngestor` with stale-cache invalidation.
- [x] T007 Add CLI tests: `--no-wait` sends `no_wait=true`, `--timeout` overrides the 30s client
      timeout, and the default request carries no `no_wait`.
- [x] T008 Run the new tests and confirm they fail for the expected reason (missing
      `RunStatusDeleting`, `NoWait`, delete reminder methods, server/CLI plumbing).

## Phase 2 — GREEN (minimal production change)

- [x] T009 `internal/actor/run/types.go`: add `RunStatusDeleting`, delete reminder constants,
      `DeleteRunReq.NoWait`, and `ReminderScheduler` delete-reminder methods + Dapr implementation.
- [x] T010 `internal/actor/run/run_actor.go`: add `deleteInFlight`, `finishDelete` extraction,
      `NoWait` fast path, idempotent `DELETED`, mandatory delete-reminder unregistration.
- [x] T011 `internal/actor/run/run_actor.go`: `ReminderCall` delete branch + `!exists`
      self-unregistration + `DELETING` handling.
- [x] T012 `internal/actor/run/run_actor.go`: add the `DELETING` fence to `Reconcile`,
      `OnNodeEvent`, `StartRun`, `PauseRun`, `ResumeRun`, `RerunNode`, `WakeFailedNode`,
      `SubmitTrapDecision`.
- [x] T013 `internal/server/`: `Backend.DeleteRun` noWait parameter, `no_wait` query parsing,
      cache forwarding, MCP `no_wait`, and `DELETING`/`DELETED` cache invalidation in `ws_hub.go`.
- [x] T014 `internal/mcpserver/`: `RunLifecycleQuery.NoWait` and `delete_run` argument forwarding.
- [x] T015 `internal/cli/`: `--no-wait` / `--timeout` flags, HTTP timeout override, `no_wait` query.
- [x] T016 Update test fakes/signatures (`fakeReminderScheduler`, `memBackend`, gated
      `fakeGitAdapter`).

## Phase 2b — QC ROUND 1 REPAIRS

- [x] T021 RED `TestRunActor_DeleteRunNoWaitArmsReminderOnDetachedContext`: a caller cancellation in
      the middle of the acknowledgement must not stop the delete reminder from being armed.
- [x] T022 RED `TestRunActor_DeleteRunNoWaitSurfacesReminderArmFailure` (fake scheduler arming hooks:
      gate, failure injection, recorded context errors).
- [x] T023 GREEN: arm the reminder on a detached bounded context, log + return arming failures, add
      `DeleteRunResp.Warning`, and print it on stderr from `sofa delete`.
- [x] T024 CLI `TestDeleteCommandNoWaitSurfacesDegradedWarning` for the degraded acknowledgement.
- [x] T025 `internal/mcpserver/async_delete_sep3415_test.go`:
      `TestAsyncDeleteRunStateReachesSEP3415Wire` drives the `DELETING`/`DELETED` run frames through
      `HandlePubSubEvent` -> `EventIngestor` and reads them back over the real `/mcp` `events/poll`
      wire protocol, asserting `prev_status` for both transitions.

## Phase 3 — VERIFICATION

- [x] T017 `gofmt -l internal cmd` and `go vet ./...`.
- [x] T018 `go test ./internal/actor/run ./internal/server ./internal/cli ./internal/mcpserver -count=1`.
- [x] T019 `go run ./scripts/check-go-quality.go`.
- [x] T026 Re-run T017–T019 after the QC repairs.
- [x] T020 Write `/.sofa/artifacts/summary.md`.
