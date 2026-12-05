# Tasks: MergeActor Async Outbox and Fast Intake

Legend: every RED test task precedes its GREEN implementation task. All tasks completed.

## Phase 1 — RED (failing tests first)

- [x] T001 Add async test rig (`mergeRigInvoker`, `recordingRelayPublisher`, `slowSlotManager`,
      `newAsyncMergeActorRig`, `invokeMergeMethod`) plus `relay`/`protocol` imports to
      `internal/actor/merge/merge_test.go`. Existing tests untouched.
- [x] T002 RED `TestMergeActor_AsyncOutboxSettlesViaTurnLockedRelayWithoutDeadlock` — the
      `RunActor` stub re-enters `MergeActor.GetState` from inside the delivery handler.
- [x] T003 RED `TestMergeActor_RetryRefreshesLatestTargetSHAOnlyForMatchingMergeEpoch`.
- [x] T004 RED `TestMergeActor_AsyncAllIntakePathsReturnWithoutBlockingOnSlowSlotManager`
      (`SlotManager.ClaimSlot` blocks 300 ms).
- [x] T005 RED `TestMergeActor_AsyncModeRejectsUnpreRegisteredBranchAndNeverCallsRunActor`.
- [x] T006 Run the new tests and record the real failure output.

  Real RED output (`go test ./internal/actor/merge/... -run 'TestMergeActor_(Async|Retry)'`):

  ```
  # github.com/lonegunmanb/sofa/internal/actor/merge [github.com/lonegunmanb/sofa/internal/actor/merge.test]
  internal/actor/merge/merge_test.go: a.AckOutbox undefined (type *merge.MergeActor has no field or method AckOutbox)
  internal/actor/merge/merge_test.go: undefined: merge.TryDispatchReq
  internal/actor/merge/merge_test.go: a.TryDispatch undefined
  internal/actor/merge/merge_test.go: unknown field RelayPublisher in struct literal of type merge.Options
  FAIL	github.com/lonegunmanb/sofa/internal/actor/merge [build failed]
  ```

## Phase 2 — GREEN

- [x] T007 `actor.go` (`Options`) + `types.go`: add `RelayPublisher relay.Publisher`,
      `TryDispatchReq`/`TryDispatchResp`, `mergeOutboxMessageID`, `buildMergeOutboxEnvelope`.
- [x] T008 `actor.go`: add `relayPublisher`, `isAsyncMode`, `wakeTryDispatchAsync`,
      `deliverPendingMergeAcks`, `AckOutbox`, `TryDispatch`.
- [x] T009 `actor.go`: async branches for `EnqueueCandidate` (pre-registration gate + wake) and
      `ReportCandidateResult` (ack head + wake).
- [x] T010 `actor.go`: async branches for `CancelByRun` and `OnWorkerDead`.
- [x] T011 `actor.go`: epoch-fenced `LatestTargetSHA` refresh inside `buildMergeOutboxEnvelope`
      and legacy `flushPendingAcks`; async `ReminderCall(DefaultAckRetryReminderName)` performs a
      single head delivery; `failHeadTicket` and the dispatcher-unavailable path route through
      `deliverPendingMergeAcks` in async mode.
- [x] T012 `actor.go`: suppress `RegisterManagedBranch` inside `tryDispatchNext` when async
      (`needRegisterBranch := !a.isAsyncMode() && ...`).
- [x] T013 Re-run the four new tests until green:
      `ok github.com/lonegunmanb/sofa/internal/actor/merge 0.914s`.

## Phase 3 — REFACTOR / Regression

- [x] T014 Refactor for readability without behaviour change (extracted `isAsyncMode`,
      `deliverPendingMergeAcks`, and the envelope builder; no signature churn).
- [x] T015 `go test ./internal/actor/merge/... -count=1` — full pre-existing suite green with zero
      pre-existing tests modified.
- [x] T016 Repo gates: `gofmt -l .` (empty), `go vet ./...` (clean), `go test ./... -count=1`
      (all packages ok), `go build -tags integration ./internal/actor/merge/` (compiles).
