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

## Phase 4 — QC round 1 repairs (revise)

- [x] T017 **RED (QC-002)** `TestMergeActor_AckOutboxReArmsRetryTimerForRetryableVerdict` — a
      `retryable` ack must keep the durable row and re-arm `DefaultAckRetryReminderName`.
      Reverting the `EnsureRetryTimer` branch reproduces, for real:
      ```
      merge_test.go:2461: Error: "2" is not greater than "2"
      Messages: a retryable verdict must re-arm the ack retry reminder
      ```
- [x] T018 **GREEN (QC-002)** `AckOutbox` non-clearing branch honours
      `directive.EnsureRetryTimer` via `scheduleAckRetry`, publishes nothing, and reports
      `Empty` from the durable `PendingAcks` length.
- [x] T019 **RED (QC-001)** `TestMergeActor_ProviderOnlyReminderDeliversAndSettlesAck` — the shipped
      `ClientProvider`-only configuration (no `RelayPublisher`) must still deliver and settle the
      durable head. Reverting the reminder branch reproduces, for real:
      ```
      merge_test.go:2379: Error: "[]" should have 1 item(s), but has 0
      Messages: the reminder turn must deliver the durable head
      ```
- [x] T020 **GREEN (QC-001)** `ReminderCall(DefaultAckRetryReminderName)` branches on the
      publisher: with one it republishes exactly one head; without one it runs a single
      `flushPendingAcks` pass inside the fresh reminder turn (out-of-turn, no reverse under-turn
      RPC). `NewMergeActor` already synthesises `daprRunMergeNotifier` from `ClientProvider`, so the
      shipped config now settles durably.
- [x] T021 **GREEN (QC-003)** Rewrote `TestMergeActor_AsyncAllIntakePathsReturnWithoutBlockingOnSlowSlotManager`:
      a distinct successor ticket is queued before the measured `ReportCandidateResult`, a
      different-`RunID` successor (`run-async-fast-other`) survives `CancelByRun`'s run-wide prune and
      proves the `cancel_by_run` wake, and `OnWorkerDead` compares `slotsStarted()` snapshots taken
      immediately before/after so a reused dispatch observation can no longer pass.
- [x] T022 **GREEN (QC-004)** Added `TestMergeActor_AsyncOutboxSettlesMultipleRowsAndHandsOffHead`
      driving two pending rows through `retryable` → unknown MessageID → accepted head →
      replayed head → final accepted head, asserting exact durable removal, immediate next-head
      publication, single-head reminder replay, and unregistration on empty.
- [x] T023 **GREEN (QC-005)** Tier 2 fixture (`merge_integration_test.go`) now performs RunActor-owned
      `RegisterManagedBranch` before enqueue and sets `BranchPreRegistered: true`, so the async
      pre-registration gate admits every fixture ticket.
- [x] T024 Re-ran gates: `gofmt -l .` empty, `go vet ./...` clean,
      `go test ./internal/actor/merge/... -count=1` ok, `go test ./... -count=1` all ok,
      `go vet -tags integration ./internal/actor/merge/` clean. Tier 2 execution remains
      environment-blocked (no `podman` in this environment); only compilation is claimed.
