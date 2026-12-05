# Tasks: MergeActor Async Outbox and Fast Intake

Legend: every RED test task precedes its GREEN implementation task.

## Phase 1 — RED (failing tests first)

- [ ] T001 Add async test rig (`asyncRigInvoker`, `recordingRelayPublisher`, `slowSlotManager`) to `internal/actor/merge/merge_test.go`.
- [ ] T002 RED `TestMergeActor_AsyncOutboxSettlesViaTurnLockedRelayWithoutDeadlock`.
- [ ] T003 RED `TestMergeActor_RetryRefreshesLatestTargetSHAOnlyForMatchingMergeEpoch`.
- [ ] T004 RED `TestMergeActor_AsyncAllIntakePathsReturnWithoutBlockingOnSlowSlotManager`.
- [ ] T005 RED `TestMergeActor_AsyncModeRejectsUnpreRegisteredBranchAndNeverCallsRunActor`.
- [ ] T006 Run the new tests and record the real failure output.

## Phase 2 — GREEN

- [ ] T007 `types.go`: add `Options.RelayPublisher`, `TryDispatchReq/Resp`, `mergeOutboxMessageID`, `buildMergeOutboxEnvelope`.
- [ ] T008 `actor.go`: add `relayPublisher`, `isAsyncMode`, `wakeTryDispatchAsync`, `deliverPendingMergeAcks`, `AckOutbox`, `TryDispatch`.
- [ ] T009 `actor.go`: async branches for `EnqueueCandidate` (pre-registration gate) and `ReportCandidateResult`.
- [ ] T010 `actor.go`: async branches for `CancelByRun` and `OnWorkerDead`.
- [ ] T011 `actor.go`: epoch-fenced SHA refresh in `flushPendingAcks`; async `ReminderCall(ack)` single head delivery.
- [ ] T012 `actor.go`: suppress `RegisterManagedBranch` inside `tryDispatchNext` when async.
- [ ] T013 Re-run the four new tests until green.

## Phase 3 — REFACTOR / Regression

- [ ] T014 Refactor for readability without behaviour change.
- [ ] T015 `go test ./internal/actor/merge/... -count=1` (all pre-existing tests unmodified).
- [ ] T016 `gofmt -l .`, `go vet ./...`, `go test ./... -count=1`.
