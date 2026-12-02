# Tasks: Watchdog Turn Cancellation

**Feature**: `100-watchdog-turn-cancel`
**TDD**: every implementation task is preceded by its failing (RED) test task.

## Phase 1 — Failing tests (RED)

- [x] T001 (RED) `TestWatchdog_CancelsTurnCtxWhenAbortIgnoresStall` in
      `internal/session/watchdog_cancel_test.go`: turn 1 ignores `Abort` and blocks on
      `<-turnCtx.Done()`; `AbortGracePeriod: 20ms`, `StallTimeout: 30ms`, `LifecycleRetries: 1`.
      Expects turn-2 summary, `Resume` once, `Abort` once, total `< 500ms`.
- [x] T002 (RED) `TestWatchdog_GracefulAbortReturnsBeforeHardCancel`: `Abort` releases the blocked
      turn; expects the flushed summary to come from exactly one stall recovery (one `Resume`, two
      `RunTurn` calls), the turn context not cancelled, and a return before `AbortGracePeriod`
      elapses. (First draft wrongly asserted zero `Resume`/one turn; corrected — see RED evidence.)
- [x] T003 (RED) `TestWatchdog_ParentContextCancelDoesNotResume`: parent cancel while `RunTurn`
      blocks; expects `errors.Is(err, context.Canceled)`, zero `Resume`, prompt return.
- [x] T004 (RED-RUN) Run `go test ./internal/session/ -run 'TestWatchdog_(CancelsTurnCtx|GracefulAbort|ParentContextCancel)' -count=1`
      against the pre-fix `watchdog.go` and record the failure evidence below.

### RED evidence (pre-fix, historical — captured before the shared-budget fix)

> **Historical.** The two runs below were captured before T015–T020. The first run is still valid
> evidence for the original deadlock; the second is the pre-review behaviour and is superseded by the
> QC-001 RED run recorded under T018.

Run 1 — tests reference the new API before it exists:

```
# github.com/lonegunmanb/sofa/internal/session [github.com/lonegunmanb/sofa/internal/session.test]
internal/session/watchdog_cancel_test.go:144:3: unknown field AbortGracePeriod in struct literal of type WatchdogTurnOptions
internal/session/watchdog_cancel_test.go:181:3: unknown field AbortGracePeriod in struct literal of type WatchdogTurnOptions
internal/session/watchdog_cancel_test.go:217:3: unknown field AbortGracePeriod in struct literal of type WatchdogTurnOptions
FAIL	github.com/lonegunmanb/sofa/internal/session [build failed]
```

Run 2 — field added only (no behaviour change), deadlock demonstrated:

```
--- FAIL: TestWatchdog_CancelsTurnCtxWhenAbortIgnoresStall (5.03s)
    watchdog_cancel_test.go:141: RunTurnWithRetryAndWatchdog did not return within 5s:
        the watchdog never cancelled the stalled turn context
--- FAIL: TestWatchdog_GracefulAbortReturnsBeforeHardCancel (0.02s)   # stale expectation, corrected in T002
FAIL	github.com/lonegunmanb/sofa/internal/session	5.037s
```

The core case only failed because the test's own 5s guard fired — proof that the turn stayed
blocked in `sess.RunTurn(ctx, …)` and `Resume` was never reached, exactly the production hang.
T002's first draft asserted zero `Resume`/one turn; that contradicts the pre-existing outer-loop
contract (a stalled turn with lifecycle budget left always costs one recovery turn, even when
`Abort` flushed it), so the expectation
was corrected to "returns before the grace timer + exactly one recovery + turn ctx not cancelled".

GREEN evidence after T005–T008:

```
=== RUN   TestWatchdog_CancelsTurnCtxWhenAbortIgnoresStall
--- PASS: TestWatchdog_CancelsTurnCtxWhenAbortIgnoresStall (0.05s)
=== RUN   TestWatchdog_GracefulAbortReturnsBeforeHardCancel
--- PASS: TestWatchdog_GracefulAbortReturnsBeforeHardCancel (0.02s)
=== RUN   TestWatchdog_ParentContextCancelDoesNotResume
--- PASS: TestWatchdog_ParentContextCancelDoesNotResume (0.00s)
ok  	github.com/lonegunmanb/sofa/internal/session	0.081s
```

Existing guards unchanged:

```
--- PASS: TestRetryExecutor_And_StallWatchdog (0.10s)
    --- PASS: TestRetryExecutor_And_StallWatchdog/StallWatchdog_aborts_stalled_turn,_waits_for_active_tools_to_drain,_resumes,_and_continues (0.07s)
    --- PASS: TestRetryExecutor_And_StallWatchdog/ErrorMessageRegex_retries_ERROR_CATEGORY_INTERNAL_and_StallWatchdog_exhausts_LifecycleRetries (0.03s)
--- PASS: TestWatchdog_StallMidBuiltInTool_CleansUpNonHostAndRollsBackQuota (0.04s)
```

## Phase 2 — Implementation (GREEN)

- [x] T005 (GREEN) `WatchdogTurnOptions.AbortGracePeriod time.Duration` added; resolve `<= 0` to
      `defaultAbortGracePeriod` (2s) inside `runSingleTurnWithWatchdog`.
- [x] T006 (GREEN) Derive `turnCtx, cancelTurn := context.WithCancel(ctx)`, `defer cancelTurn()`, and
      pass `turnCtx` to `sess.RunTurn`.
- [x] T007 (GREEN) Add `turnFinishedCh chan struct{}`; close it exactly once in the turn goroutine
      alongside `turnFinished.Store(true)` under `abortMu`.
- [x] T008 (GREEN) Watchdog stall branch: `stalled` (+ `stallStart`) → `Abort` with
      `min(5s, grace)` → wait only the remaining window (`graceLeft = max(0, grace - elapsed)`)
      on `turnFinishedCh` / `stopWatch` / `ctx.Done()` / timer → single ordered decision under
      `abortMu` (`ctx.Err() == nil && !turnFinished`) → `cancelTurn()` only if still running.
- [x] T009 (GREEN-RUN) Phase-1 tests pass; existing
      `TestRetryExecutor_And_StallWatchdog` + `TestWatchdog_StallMidBuiltInTool_…` still pass.

## Phase 2b — QC revision (T015–T020)

- [x] T015 (RED→GREEN) `TestWatchdog_GraceBudgetIsSharedWithAbort`: `Abort` blocks until its own
      context is done with `AbortGracePeriod: 200ms`. Asserts the `Abort` deadline ≈ `200ms`, total
      elapsed `<= 20ms + 200ms + 150ms`, `Resume` once. RED against the post-`Abort`-grace
      implementation, GREEN after the shared budget (evidence below).
- [x] T016 (GREEN, strengthened in T023) `TestWatchdog_TurnContextLiveThroughAbortAndUntilGrace`: the
      turn context is live while `Abort` runs, `grace/3` later and `2·grace/3` later; the hard cancel
      lands `>= grace/2` after `Abort` in the form written at that time (tightened to `3·grace/4`
      with three checkpoints in T023). Note on labelling: these QC-round-1 tests were written *after*
      the first fix, so unlike T001–T003 they have no pre-fix RED of their own; the shared-budget case
      (T015) is the one that was observed RED at T018.
- [x] T017 (GREEN, same labelling caveat as T016) `TestWatchdog_AbortDeadlineCappedAtFiveSeconds`,
      `TestWatchdog_DefaultAbortGracePeriodIsTwoSeconds`, `TestWatchdog_DisabledWatchdogReleasesTurnContext`,
      `TestWatchdog_ParentCancelInsideGraceWindow`: the `5s` cap, the `2s` default resolution, the
      disabled-watchdog cleanup path, and parent cancellation inside the window. These four passed
      immediately because they assert properties the pre-shared-budget code already satisfied (it
      cancelled *later* than required, never earlier); none of them was ever observed RED.
- [x] T018 (RED-RUN) Run the new suite against the post-`Abort`-grace code:

```
--- FAIL: TestWatchdog_GraceBudgetIsSharedWithAbort (0.42s)
    Error: "421.839543ms" is not less than or equal to "370ms"
    Messages: total elapsed: 421.839543ms is above the expected upper bound 370ms
FAIL	github.com/lonegunmanb/sofa/internal/session	0.867s
```

      Of the QC-round-1 tests that existed at that moment, only the shared-budget case failed — this
      isolated the stacked-grace defect (QC-001). (T016/T017 as they stand now are stronger and were
      written afterwards; see T023/T024 for the evidence that they bite.)
- [x] T019 (MUTATION) Two regressions were re-injected and reverted to prove the assertions bite:
      (a) stacked grace (`graceLeft := abortGrace`) reproduces the T018 failure;
      (b) removing the grace wait (cancel straight after `Abort`) fails
      `TestWatchdog_TurnContextLiveThroughAbortAndUntilGrace` ("the turn context must not be
      cancelled before the grace window ends"; cancel delay `54.3ms < 80ms`) and
      `TestWatchdog_ParentCancelInsideGraceWindow` ("An error is expected but got nil").
- [x] T020 (BOUNDARY) Completion publication and the hard-cancel decision run in one `abortMu`
      critical section, with a final `ctx.Err() == nil` check on the expiry path (QC-002). The
      boundary is not externally observable because `cancelTurn` is also deferred on return; it is
      asserted structurally and by `-race`, and documented in
      `contracts/watchdog-turn-cancel.md` §2.4 and `data-model.md` §2 invariants.
- [x] T021 (GREEN-RUN, superseded by T031) `go test ./internal/session/ -run 'TestWatchdog_' -count=1 -v`
      → 10/10 pass at that time. Corrected count for the final state: **12/12 = 11 new tests** in
      `watchdog_cancel_test.go` **+ 1 pre-existing** `TestWatchdog_StallMidBuiltInTool_CleansUpNonHostAndRollsBackQuota`
      from `session_test.go`. The other pre-existing watchdog test,
      `TestRetryExecutor_And_StallWatchdog`, does **not** match the `TestWatchdog_` selector (it is
      covered by T012/T013/T014 instead).
- [x] T022 (DOCS) Reconciled spec/contract/research/data-model/plan/summary with the implemented
      behaviour (QC-001/QC-004): shared post-stall budget, completion boundary, the intentional
      `Abort` budget change (`5s` → `min(5s, 2s)`), cancellation while `RunTurn` is active vs. the
      deferred cleanup, and exactly one stall recovery. Historical RED evidence above is labelled
      historical; the current RED/GREEN/mutation transcripts are T018/T019/T021.

## Phase 2c — QC round 2 (T023–T032)

Frozen HEAD `2c61a67` closed QC-001 and QC-002, left QC-003/QC-004 open and opened QC-005/QC-006/QC-007.

- [x] T023 (QC-003) Strengthen the ordering test: `grace` raised to `300ms`; three liveness checkpoints
      (while `Abort` runs, `+grace/3`, `+2·grace/3`); the cancel-delay lower bound tightened from
      `grace/2` to `3·grace/4` and measured from the fake's recorded first-`Abort` timestamp. A
      half-grace cancel previously slipped through the `grace/2` bound.
- [x] T024 (QC-003) `TestWatchdog_CompletionBeforeGraceExpiryIsNotCancelled`: turn 1 returns
      `5·grace/6` after `Abort`; asserts turn 1's own summary is forwarded, `err == nil`, and
      `turnCtx.Err() == nil` at return — the behavioural half of the expiry arbitration.
- [x] T025 (QC-003/QC-004) `TestWatchdog_StallRecoveryRequiresLifecycleBudget`: `LifecycleRetries: 0`
      ⇒ `errors.Is(err, ErrStallRecoveryExhausted)`, zero `Resume`, one `RunTurn`. Pins that recovery
      is conditional.
- [x] T026 (QC-003) `TestWatchdog_GracefulAbortReturnsBeforeHardCancel` now captures turn 1's actual
      outcome (`summary`, `err`, `ctxErr`) and asserts `err == nil`,
      `FinalContent == "flushed tail gracefully"`, `ctxErr == nil` — previously it only asserted counts
      and elapsed time, so a turn-1 error would have gone unnoticed.
- [x] T027 (QC-007) The fake's recorded `Abort` timestamp is now consumed (`FirstAbortAt()` is used by
      T023's delay measurement) instead of being dead bookkeeping.
- [x] T028 (QC-005) Documented the shared budget as an **explicit deviation** from blueprint D.2
      (`contracts/watchdog-turn-cancel.md` §2.0, `spec.md` FR-3, `research.md` §3 and the rejected
      alternatives table, `plan.md`): D.2 orders `Abort` *then* a full `AbortGracePeriod` wait and
      never claims the watchdog cannot outlive the grace window, so the earlier attribution was wrong.
      Bounds restated as post-detection `grace + ε` and from-last-activity
      `StallTimeout + CheckInterval + grace + ε`, with the detection sampling delay named explicitly.
- [x] T029 (QC-006) Reduced the completion guarantee to mutex-ordered publication everywhere
      (`contracts` §2.2, `spec.md` FR-4, `plan.md`, `data-model.md`): a physical `RunTurn` return that
      has not yet acquired `abortMu` does not automatically win, there is no exact-timer-tie rule, and
      the turn's result is always forwarded verbatim — a hard-cancelled turn is **not** guaranteed to
      publish no summary. Removed "a cancelled turn never publishes a summary" and "a turn completing
      at the exact instant of expiry wins".
- [x] T030 (QC-004) Corrected the records: focused selector = 11 new + 1 pre-existing matched
      (`TestWatchdog_StallMidBuiltInTool_…`), retry test not matched; T016/T017/T023–T026 labelled
      GREEN (no pre-fix RED of their own) while T001–T003 keep their historical RED; recovery wording
      made conditional in spec/contract/summary.
- [x] T031 (GREEN-RUN) `go test ./internal/session/ -run 'TestWatchdog_' -count=1 -v` → **12/12 PASS**:
      `CancelsTurnCtxWhenAbortIgnoresStall`, `GracefulAbortReturnsBeforeHardCancel`,
      `TurnContextLiveThroughAbortAndUntilGrace`, `CompletionBeforeGraceExpiryIsNotCancelled`,
      `GraceBudgetIsSharedWithAbort`, `AbortDeadlineCappedAtFiveSeconds`,
      `DefaultAbortGracePeriodIsTwoSeconds`, `DisabledWatchdogReleasesTurnContext`,
      `ParentCancelInsideGraceWindow`, `ParentContextCancelDoesNotResume`,
      `StallRecoveryRequiresLifecycleBudget` (11 new) + `StallMidBuiltInTool_CleansUpNonHostAndRollsBackQuota`
      (pre-existing).
- [x] T032 (MUTATION, QC-003) Three further regressions injected into `internal/session/watchdog.go`,
      run, then reverted (`git diff --stat` empty for that file):

```
# (a) half-grace cancel: graceLeft := abortGrace / 2
--- FAIL: TestWatchdog_TurnContextLiveThroughAbortAndUntilGrace (0.20s)
    Messages: the turn context must not be cancelled two thirds into the grace window
    Messages: cancel delay after Abort: 200.762349ms is below the expected lower bound 225ms
--- FAIL: TestWatchdog_CompletionBeforeGraceExpiryIsNotCancelled (0.22s)
    Messages: the turn context must still be live when the turn returns inside the window

# (b) no grace wait: graceLeft := 0
--- FAIL: TestWatchdog_GracefulAbortReturnsBeforeHardCancel (0.02s)
    Messages: the watchdog must not cancel a turn that Abort released gracefully
--- FAIL: TestWatchdog_TurnContextLiveThroughAbortAndUntilGrace (0.22s)
    Messages: the turn context must still be live when Abort runs
    Messages: the turn context must not be cancelled a third into the grace window
    Messages: the turn context must not be cancelled two thirds into the grace window
    Messages: cancel delay after Abort: 200.557219ms is below the expected lower bound 225ms
--- FAIL: TestWatchdog_CompletionBeforeGraceExpiryIsNotCancelled (0.25s)
    Messages: the turn context must still be live when the turn returns inside the window
--- FAIL: TestWatchdog_ParentCancelInsideGraceWindow (0.02s)
FAIL	github.com/lonegunmanb/sofa/internal/session	0.935s
```

      (c) stacked grace (`graceLeft := abortGrace`) still reproduces T018's
      `421.839543ms > 370ms`. All three mutations are caught; `watchdog.go` was restored byte-identical
      to HEAD after each run.

## Phase 3 — Verification

- [x] T010 (VERIFY, re-run after the QC revision) `gofmt -l .` → empty.
- [x] T011 (VERIFY, re-run after the QC revision) `go vet ./...` → clean.
- [x] T012 (VERIFY, re-run after the QC revision) `go test ./internal/session/... -count=1` → pass.
- [x] T013 (VERIFY, re-run after the QC revision) `go test ./internal/session/... -race -count=1` → pass.
- [x] T014 (VERIFY, re-run after the QC revision) `go test ./... -count=1` → pass (full repo).

## Ownership

Only `internal/session/watchdog.go`, new `internal/session/watchdog_cancel_test.go`, and this spec
folder are touched. `runner.go`, `session_test.go`, `close_timeout_test.go`, CLI/server, harness
runtime, worker runner, and `plugins/sofa-harness-copilot/**` are untouched.
