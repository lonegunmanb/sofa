# Tasks: `adhoc-issue-16-merge-run-deadlock`

**Input**: `spec.md`, `plan.md`, `research.md`, `data-model.md`, `contracts/merge-notification.md`

## Phase 1 — RED (tests first, must fail before any production edit)

- [x] T001 Extend `fakeMergeController` in `internal/actor/run/run_test.go` with a `getStateCalls`
      counter and an optional blocking `getStateHook` (no production code touched yet).
- [x] T002 Add `TestRunActor_MergeCandidateNotificationNeverCallsMergeActor` in
      `internal/actor/run/run_test.go`: blocking `GetMergeState` hook, 2s promptness guard,
      `Accepted == true`, persisted merge-node tip equals notice tip, `getStateCalls == 0`.
- [x] T003 Add `TestRunActor_MergeCandidateTipPrecedence` in `internal/actor/run/run_test.go`:
      `MergedCommitSHA` fallback when `LatestTargetSHA` is blank, `LatestTargetSHA` wins when both
      are set, `getStateCalls == 0` in both cases.
- [x] T004 Rewrite `TestRunActor_OutOfOrderMergeRecoveryPreservesLatestTargetSHA` so notices carry
      the MergeActor-stamped tip, keep the "no tip regression" assertion, add `getStateCalls == 0`.
- [x] T005 Add `seedPersistedMergeState` / `loadPersistedMergeStateMap` helpers plus
      `TestMergeActor_FlushPendingAcksStampsLatestTargetSHA` and
      `TestMergeActor_FlushPendingAcksPreservesPaddedLatestTargetSHA` (byte-for-byte verbatim tip)
      in `internal/actor/merge/merge_test.go`.
- [x] T006 Add `TestMergeActor_FlushPendingAcksClearsOnAccepted` in
      `internal/actor/merge/merge_test.go` (empty `PendingAcks`, reminder unregistered).
- [x] T007 Run the targeted tests and record the intended RED failures in the checkpoint.

## Phase 2 — GREEN (minimal production change)

- [x] T008 `internal/actor/run/run_actor.go`: delete the `GetMergeState` callback block and its
      `repoURL` / `targetBranch` locals; derive the tip locally from `Result.LatestTargetSHA` →
      `Result.MergedCommitSHA`; add the unidirectional-invariant comment.
- [x] T009 `internal/actor/merge/actor.go`: `flushPendingAcks` builds `outgoing := notice`, stamps
      `Result.LatestTargetSHA` from `state.LatestTargetSHA` for `SUCCEEDED`, and notifies with
      `outgoing`, keeping `RequestID` clearing and reminder unregistration intact.
- [x] T010 Re-run T001–T006 tests → green.

## Phase 3 — REFACTOR & VERIFICATION

- [x] T011 (optional) `stampOutgoingTip` helper evaluated: the 5-line inline stamp in `flushPendingAcks` is already the single delivery point, so no helper was added.
- [x] T012 `gofmt -l .` and `go vet ./...`.
- [x] T013 `go test -race ./internal/actor/run/ ./internal/actor/merge/ -count=1`.
- [x] T014 `go test ./... -count=1`.
- [x] T015 `grep -n "GetMergeState" internal/actor/run/run_actor.go` shows only the `Reconcile`
      call site; paste both contexts into the checkpoint.
- [x] T016 `git status --porcelain` lists only allowlisted files; write
      `/.sofa/artifacts/summary.md`.

## Phase 4 — QC Round 2 rework (QC-002 / QC-003 / QC-004)

- [x] T017 RED — add `TestRunActor_MergeCandidateBlankTipKeepsPersistedTarget` in
      `internal/actor/run/run_test.go` with subtests `("   ", "")` and `("", "\t")` seeded over an
      existing `latest_target_sha`/`commit_sha`; assert both persisted SHAs retain the prior tip
      and `getStateCalls == 0`. Verified discriminating: reverting the blank-checked selection
      persists `"   "` / `"\t"`.
- [x] T018 RED — add `TestRunActor_MergeNotificationDefersEveryMergeActorCall` in
      `internal/actor/run/run_test.go`: ready enqueue work plus an instrumented
      `fakeMergeController` (`enqueueCallCount()` / `getStateCallCount()`); assert no growth during
      `OnMergeCandidateResult`, then pump the reconcile reminder and assert both grow and
      `merge.pre` still streams into `merge.integrate`. Verified discriminating: restoring the
      inline `a.Reconcile` fails with `expected: 2, actual: 3`.
- [x] T019 RED — add `stagedTwoAckMergeState` + `TestMergeActor_FlushPendingAcksClearsOnlyAcknowledgedRequestID`
      in `internal/actor/merge/merge_test.go`: two rows (`req-a`, `req-b`), accept `req-a` and
      return a retryable error for `req-b`; assert only `req-b` survives with its original
      un-stamped payload, the persisted tip is untouched, and the retry reminder stays registered;
      then accept `req-b` on redelivery and assert the outbox drains and the reminder is
      unregistered. Verified discriminating: clearing by row instead of `RequestID` fails with
      `expected: 1, actual: 0`.
- [x] T020 GREEN — `internal/actor/run/run_actor.go`: add `firstNonBlankVerbatim` (blank-checks
      but returns raw bytes) and use it for `authoritativeTip` / `noticeMergedTip`; drop the
      `completedTip = rawNoticeLatest` reinjection; blank-filter the rework-exhausted and
      failure-branch tips.
- [x] T021 GREEN — `internal/actor/run/run_actor.go`: add `scheduleReconcileReminder` and replace
      the inline `a.Reconcile(...)` in `OnMergeCandidateResult` so the post-notification reconcile
      is deferred for **every** configuration; the independent reconcile-time `GetMergeState`
      (≈L1605) is untouched.
- [x] T022 GREEN — `internal/actor/run/run_test.go`: add `pumpReconcile` to `runHarness` (plays
      the reminder tick for `RunActorType + "/" + runID + "/" + DefaultReconcileReminderName`) and
      pump it in the delivery helpers plus the six tests that previously relied on the inline
      reconcile.
- [x] T023 Update `research.md` §7 (7.1 pre-fix indirect path, 7.2 accepted boundary) — the
      direct-mode follow-up exception is removed.
- [x] T024 `gofmt -l .`, `go vet ./...`, `go test -race ./internal/actor/run/ ./internal/actor/merge/ -count=1`,
      `go test ./... -count=1`, `grep -n "GetMergeState" internal/actor/run/run_actor.go`,
      `git status --porcelain`; refresh `/.sofa/artifacts/summary.md`.
