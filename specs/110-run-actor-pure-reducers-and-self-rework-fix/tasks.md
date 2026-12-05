# Tasks: slice 110 — RunActor pure reducers + self-rework guard fix + `GetMergeState` removal

**Feature**: `specs/110-run-actor-pure-reducers-and-self-rework-fix/`
**Blueprint**: `docs/stage7/110-run-actor-pure-reducers-and-self-rework-fix.md`

Legend: `[x]` done. TDD order: every test task precedes its implementation task.

Scope is limited to exactly four Go files plus this spec directory:

- `internal/actor/run/types.go`
- `internal/actor/run/run_actor.go`
- `internal/actor/run/operator_actor.go`
- `internal/actor/run/run_actor_test.go`

## Phase 1 — Spec-first artifacts

- [x] T001 Author `spec.md` (H0/H2 + P0-3/P0-5/P1-5/P2-1/P2-2/P2-4 problem, US1–US4, in/out-of-scope files, FR-001..FR-009, success criteria).
- [x] T002 Author `plan.md` (Constitution Check I–VI, exact files, helper signatures, async data flow, legacy-vs-async matrix, D1–D5).
- [x] T003 Author `research.md` (R1–R8: `GetMergeState` rationale, reachable `target` values, guard lifecycle, wake transport, publication rules, harness shape, idempotency keys, poison pill).
- [x] T004 Author `data-model.md` (`RunOptions.RelayPublisher`, `OperatorOptions.RelayPublisher`/`ReminderScheduler`, `OnNodeEventResp.Duplicate`, `nodeStateRecord.LastAckedTrapCardID`, `trapAnswerActions.sourceEpoch`, invariants, transitions).
- [x] T005 Author `contracts/actor-contract.md` (C1 async reducer, C2 wake, C3 idempotency, C4 poison pill, C5 publication, C6 merge tip).
- [x] T006 Author `quickstart.md` (focused RED/GREEN + full gates).
- [x] T007 Author `tasks.md` (this file).

## Phase 2 — RED: failing tests before production edits

- [x] T008 Add harness fakes in `run_actor_test.go`: `relayAsyncPublisher` (records `protocol.WakeEnvelope`), `countingOperatorIndex` (counts `UpsertRun`), `runProjectionFrames` (filters `sofa.run.events` frames), `(*runHarness).useRelayAsyncMode`, `(*runHarness).pumpAsync`, `guardedNodeController` (fails on Node RPC while armed), `answerTrap`, `selfReworkRoots`.
- [x] T009 Add `TestRunActor_OnMergeCandidateResultNeverCallsGetMergeState` (bomb `GetMergeState` stub; merge `COMPLETED` candidate through `OnMergeCandidateResult` **and** `Reconcile`; assert accepted + merge node `LatestTargetSHA` fallback).
- [x] T010 Add `TestRunActor_AsyncSelfReworkInBothHumanTrapAndPRClosedPersistsGuard` (subtests `human_rework_caller`, `pr_closed_continue_rework_resets_suffix`; armed node controller must never see `AdvanceForRework`/`ResetForRerun` in the callback; persisted guard drives exactly one reset per suffix + one advance after `Reconcile`; redelivered `CardID` is idempotent).
- [x] T011 Add `TestRunActor_OnNodeEventProtectsWaitingHumanAndPausedFromLateRunningWhileAllowingTrapPass` (same epoch: late `RUNNING` → `Duplicate: true` + card still `PENDING`; `PAUSED` → applied; `RUNNING` with `TrapAnswer` → applied).
- [x] T012 Add `TestRunActor_NodeProgressPublishesRunEventOutsideLockWithoutCallingOperatorUpsert` (async mode: run-level frame published, `UpsertRun` count unchanged; `Reconcile` mutation publishes too).
- [x] T013 Add `TestOperatorActor_RecoverActiveRunsDualWakesAsyncRuns` (one `PublishWake` + one `EnsureReconcileReminder` per active run, `RecoveredRunIDs` populated; `RelayPublisher == nil` keeps legacy recycler path).
- [x] T014 Run the focused RED gate and record the failure evidence below.

RED evidence — `go vet ./internal/actor/run/` (new symbols do not exist yet):

```
internal/actor/run/run_actor_test.go:3042:3: unknown field RelayPublisher in struct literal of type run.RunOptions
```

## Phase 3 — Green: minimal implementation

- [x] T015 `run_actor.go`: add `RelayPublisher relay.Publisher` to `RunOptions` (+ `relay` import).
- [x] T016 `run_actor.go`: add `isAsyncMode()`, `wakeReconcileAsync()`, `isSupersededSameEpochProgressEvent()`.
- [x] T017 `types.go`: add `OnNodeEventResp.Duplicate`.
- [x] T018 `run_actor.go`: add `nodeStateRecord.LastAckedTrapCardID` and `trapAnswerActions.sourceEpoch`.
- [x] T019 `run_actor.go`: remove the `GetMergeState` block in `Reconcile`; derive `latestTip` from `Ticket.LatestTargetSHA` / `MergedCommitSHA`. Keep the interface method for bomb stubs.
- [x] T020 `run_actor.go`: `routeTrapReworkLocked` caller branch persists `FallbackAdvancing` + `act.sourceEpoch`/`act.resetActs`; targeted branch sets `act.sourceEpoch`.
- [x] T021 `run_actor.go`: `applyTrapPRClosedAnswerLocked` `continue_rework` resets the `serialized_worker` suffix, persists the guard, sets `act.sourceEpoch`/`act.resetActs`.
- [x] T022 `run_actor.go`: `applyTrapAnswerActions` passes `act.sourceEpoch` to `completeFallbackAdvance`.
- [x] T023 `run_actor.go`: `OnNodeEvent` same-epoch superseded guard, per-card trap-answer idempotency, `Succeeded`/`Failed` step no-op, async poison-pill absorption, async `FALLBACK_TRIGGERED` duplicate branch.
- [x] T024 `run_actor.go`: `OnNodeEvent` async tail (publish projection, wake Reconcile, return before any Node/Merge/Reconcile call).
- [x] T025 `run_actor.go`: `SubmitTrapDecision` async tail (poll unregister, terminal publish, wake).
- [x] T026 `run_actor.go`: `OnMergeCandidateResult` async tail (wake instead of reminder, projection publish, no inline Node RPC).
- [x] T027 `run_actor.go`: bound `syncOperatorAndEvents` RPC; add lock-free `publishRunProjectionEvent`.
- [x] T028 `operator_actor.go`: `OperatorOptions.RelayPublisher`/`ReminderScheduler`; `RecoverActiveRuns` dual wake with legacy fallback.
- [x] T029 Re-run the focused gate → GREEN.

## Phase 4 — Refactor & gates

- [x] T030 `gofmt -l .` (empty).
- [x] T031 `go vet ./...` (clean).
- [x] T032 `go test ./internal/actor/run/ -count=1 -race`.
- [x] T033 `go test ./... -count=1` (full Tier 1).
- [x] T034 `grep -rn "GetMergeState" internal/actor/run/*.go` shows no production call site.
- [x] T035 Confirm only the four allowed Go files + this spec directory changed; no git commands run by the agent.

## Verification evidence

### Commands and results

```text
$ gofmt -l .
(no output)

$ go vet ./...
(no output; exit 0)

$ go test ./internal/actor/run/ -run 'TestRunActor_OnMergeCandidateResultNeverCallsGetMergeState|TestRunActor_AsyncSelfRework|TestRunActor_OnNodeEventProtectsWaitingHuman|TestRunActor_NodeProgressPublishes|TestOperatorActor_RecoverActiveRuns' -count=1
ok  	github.com/lonegunmanb/sofa/internal/actor/run	0.034s
```

Focused gate, verbose (all five stories + all subtests):

```text
--- PASS: TestRunActor_OnMergeCandidateResultNeverCallsGetMergeState (0.01s)
--- PASS: TestRunActor_AsyncSelfReworkInBothHumanTrapAndPRClosedPersistsGuard (0.00s)
    --- PASS: .../human_rework_caller
    --- PASS: .../pr_closed_continue_rework_resets_suffix
--- PASS: TestRunActor_OnNodeEventProtectsWaitingHumanAndPausedFromLateRunningWhileAllowingTrapPass (0.00s)
    --- PASS: .../late_running_is_duplicate
    --- PASS: .../paused_applies
    --- PASS: .../trap_pass_applies
--- PASS: TestRunActor_NodeProgressPublishesRunEventOutsideLockWithoutCallingOperatorUpsert (0.01s)
--- PASS: TestOperatorActor_RecoverActiveRunsDualWakesAsyncRuns (0.00s)
ok  	github.com/lonegunmanb/sofa/internal/actor/run	0.031s
```

```text
$ go test ./internal/actor/run/ -count=1
ok  	github.com/lonegunmanb/sofa/internal/actor/run	1.046s

$ go test ./internal/actor/run/ -count=1 -race
ok  	github.com/lonegunmanb/sofa/internal/actor/run	6.030s

$ go test ./... -count=1
exit=0; 57 packages reported ok; zero FAIL / --- FAIL lines.

$ grep -rn "GetMergeState" internal/actor/run/*.go
internal/actor/run/types.go:946   (interface method, kept for bomb stubs)
internal/actor/run/types.go:1389  (daprMergeController adapter, kept for the interface)
internal/actor/run/types.go:1394  (adapter body)
```

No production **call site** remains: the only `a.opts.MergeController.GetMergeState` invocation
(the `Reconcile` completed-ticket enqueue branch) was replaced by
`strings.TrimSpace(resp.Ticket.LatestTargetSHA)`. The interface method and the Dapr adapter are
intentionally retained so tests can still inject a `t.Fatal` bomb stub.

### Changed files

Production (3):

- `internal/actor/run/types.go`
- `internal/actor/run/run_actor.go`
- `internal/actor/run/operator_actor.go`

Test (1):

- `internal/actor/run/run_actor_test.go`

Spec directory: `specs/110-run-actor-pure-reducers-and-self-rework-fix/`.

Nothing outside the allowlist was touched, and no Git command was run by the agent.

### Documented deviation from the blueprint (D6)

The blueprint's `isSupersededSameEpochProgressEvent` ends with `return rec.AfterChainResolved`.
That fall-through is unsatisfiable together with the "legacy behaviour stays byte-compatible"
constraint: `applyAfterChain` latches `AfterChainResolved = true` as soon as the chain is
*evaluated/materialized* (an empty `after` chain latches it immediately, even while the node is
still `QUEUED_SLOT`). Returning it therefore marks every live host node as "parked", and a
legitimate `QUEUED_SLOT -> RUNNING` progress event is swallowed. Measured evidence:

```text
--- FAIL: TestRunActor_DynamicWorkerQueuedSlotSiblingsHoldSlotsAcrossReconciles
    expected: "RUNNING"
    actual  : "QUEUED_SLOT"
    Messages: unexpected persisted status for dynamic_worker.checks[k1]
```

The helper originally fell through to a bare `return false`. QC-003 (round 1) showed that this
drops protection for a host whose own work SUCCEEDED and whose `after` chain is still running:
`OnNodeEvent` keeps such a host `RUNNING`, so a delayed same-epoch `QUEUED_SLOT` rolled it back and a
delayed same-epoch `RUNNING` was accepted as fresh progress. `AfterChainResolved` cannot discriminate
it (eager materialization latch), but `AfterChainArmed` can: only
`resolveAfterChainLocked`/`seedExpandedInstanceChainLocked` set it, and only after a SUCCEEDED host
with a real chain, so it means exactly "this host finished its own work and is draining its chain".

The helper now ends with `return rec.Status == node.StatusRunning && rec.AfterChainArmed`, after the
explicit `Succeeded | Failed | FallbackTriggered | WaitingHuman | Paused` status set (all four P0-3
protections intact). A pre-seeded `QUEUED_SLOT` host is still dispatchable because its
`AfterChainArmed` is false.

### Final re-verification after the Step 4 refactor

```text
$ gofmt -l .
(no output)

$ go vet ./...
(no output; exit 0)

$ go test ./internal/actor/run/ -count=1
ok  	github.com/lonegunmanb/sofa/internal/actor/run	0.958s

$ go test ./... -count=1
exit=0; 57 packages ok; zero FAIL / --- FAIL lines
```

Step 4 cleanup applied inside the four allowed files only: the redundant nested
`if publisher != nil` inside `OperatorActor.RecoverActiveRuns` is gone (the outer branch already
guarantees a publisher), and `wakeReconcileAsync` relies on `applyDefaults` having normalized
`RunOptions.ReconcileReminder` to `DefaultReconcileReminderName` instead of re-defaulting it.

## QC round 1 — blocker repairs (all six accepted, all repaired)

Round 1 returned `revise` with six accepted blockers. Each one was repaired inside the same four
production/test files, and each repair is pinned by a test that was **mutation-verified** — the test
was run against the pre-fix behaviour and confirmed to fail.

### Red tasks (written/strengthened before the repair where the repair was behavioural)

- [x] `T-QC-001` Red: `TestRunActor_AsyncTerminalNodeDeliveryDefersReminderTeardown` — a terminal
      node delivery in async mode performs **zero** `UnregisterReconcileReminder` calls on the intake
      turn and at least one after the woken `Reconcile`.
- [x] `T-QC-002a` Red: `TestRunActor_PayloadOnlyAfterStepProgressPublishesRunProjection` — one
      after step settles while the host stays `RUNNING`; exactly one extra run frame, operator
      upsert count unchanged.
- [x] `T-QC-002b` Red: `TestRunActor_MultiSourceMergeCompletionPublishesProjectionWithinBudget` —
      one source of a two-source merge completes; the merge stays `RUNNING`, the candidate track and
      `LatestTargetSHA` move, and the run frame is still published.
- [x] `T-QC-003` Red: `TestRunActor_ArmedAfterChainHostRejectsLateSameEpochProgress` (three
      subtests: `late_queued_slot_is_duplicate`, `late_running_is_duplicate`,
      `first_dispatch_still_applies`).
- [x] `T-QC-004` Red: `TestRunActor_SelfReworkSuffixResetFailureKeepsGuardPending` — second of two
      suffix resets fails; the caller is not advanced, only the failed address stays pending, the
      retry resets exactly that one, and the advance happens exactly once.
- [x] `T-QC-005` Red: `TestOperatorActor_RecoverActiveRunsKeepsIndependentWakeContexts` — two
      recovered runs, one publish + one reminder each, publish and reminder contexts are distinct
      objects and both are live (sampled in flight) with their own deadline.
- [x] `T-QC-006a` Red: `TestRunActor_AsyncInvalidTrapAnswerIsAbsorbedAsPoisonPill` — the invalid
      answer is answered twice with `Accepted:false` / `ErrorCode: ErrCodeInvalidInput` / `err == nil`
      and the card is still discoverable through `ListDecisions(PENDING)`.
- [x] `T-QC-006b` Red: `TestRunActor_DuplicateTrapCardReplayPreservesReworkBudget` — the exact
      captured envelope is redelivered; `Duplicate`, and the persisted `TrapReworkCounts` and the
      per-suffix reset counts are unchanged.
- [x] `T-QC-006c` Red: `TestRunActor_ProjectionPublishHoldsNoActorLock` — a re-entrant
      `EventPublisher` calls back into the actor (`GetRunState`/`ListDecisions`) from inside
      `PublishEvent`; a publish under `a.mu` would deadlock, so the test is run under
      `runWithTimeout`.

### Green tasks

- [x] `T-QC-001` Green: `OnNodeEvent` and `OnMergeCandidateResult` gate the terminal
      `UnregisterReconcileReminder` on `!a.isAsyncMode()`; the follow-up `Reconcile` turn owns the
      teardown through the new `teardownTerminalReminders` helper (`context.WithoutCancel`, so an
      inbound-call deadline cannot skip it), invoked from `Reconcile`'s terminal fast path and
      reached because the async tail now wakes on terminal status too.
- [x] `T-QC-002` Green: added `nodeProjectionFingerprint` (cheap `strings.Builder` over
      `LatestTargetSHA`, `TargetBranch`, `Result`, artifact ids/SHAs, sorted `TrapReworkCounts`,
      sorted `MergeCandidates`, sorted `EnqueuedSources`, and every after step). `OnNodeEvent` and
      `OnMergeCandidateResult` now publish the run frame on a **projection** change instead of only
      on a status/error change, still outside `a.mu`, still without `UpsertRun`.
- [x] `T-QC-003` Green: see D6 above; `AfterChainArmed` is cleared wherever
      `AfterChainResolved` is cleared so a reworked host is dispatchable again.
- [x] `T-QC-004` Green: the fallback executor resets suffix nodes **one by one**, calls
      `confirmFallbackReset` to prune-and-persist each confirmed address (fenced by
      `sourceEpoch`/`targetNodeAddr` so a retry cannot redo it, which matters because
      `ResetForRerun` bumps the NodeActor epoch), and on any failure keeps the guard, does **not**
      call `clearFallbackCascadeActions`, does **not** advance the caller, and schedules the retry
      through `wakeReconcileAsync` (never `a.reconcileWake`, which would re-run this turn and spin
      against a persistently failing NodeActor). The legacy `OnNodeEvent` reset loop and
      `applyTrapAnswerActions` use the same checkpoint-then-advance ordering.
- [x] `T-QC-005` Green: `RecoverActiveRuns` builds an **independent** `protocol.NewStepContext` for
      the relay publish and for the reminder fallback, so an exhausted publish can never hand the
      fallback an expired context; the reminder-only and legacy-reconciler branches are unchanged.
- [x] `T-QC-006` Green: tests only; no production change was required beyond the above.

### Mutation verification (each row was observed, then the source was restored)

```text
# QC-001: drop the !a.isAsyncMode() gate on both terminal unregisters
--- FAIL: TestRunActor_AsyncTerminalNodeDeliveryDefersReminderTeardown

# QC-002a: drop `!statusChanged && nodeEventChanged != nil`
--- FAIL: TestRunActor_PayloadOnlyAfterStepProgressPublishesRunProjection
    a payload-only after-step change must publish exactly one run projection frame

# QC-002b: restrict mergeChanged to status/error only
--- FAIL: TestRunActor_MultiSourceMergeCompletionPublishesProjectionWithinBudget
    a same-status merge progress mutation must still invalidate the run projection cache

# QC-003: `return false`                              -> ArmedAfterChain... FAILS
# QC-003: `return true`                               -> ArmedAfterChain... (first_dispatch) FAILS
#                                                       + DynamicWorkerQueuedSlot... FAILS
# QC-003: `return rec.Status == QUEUED_SLOT && ...`   -> ArmedAfterChain... FAILS
# QC-003: `return rec.AfterChainResolved`             -> DynamicWorkerQueuedSlot... FAILS (D6)

# QC-004: remove the `resetFailures > 0` keep-guard branch
--- FAIL: TestRunActor_SelfReworkSuffixResetFailureKeepsGuardPending
    a partial reset cascade must never advance the caller

# QC-006a: disable the async poison-pill absorption
--- FAIL: TestRunActor_AsyncInvalidTrapAnswerIsAbsorbedAsPoisonPill

# QC-006b: disable the LastAckedTrapCardID duplicate check
--- FAIL: TestRunActor_DuplicateTrapCardReplayPreservesReworkBudget
```

### Documented deviation from the QC-006 hint

QC-006's hint offered a `testing.B` benchmark for the `<10ms` reducer budget. No benchmark was
added: the slice harness (`newRunHarness`) takes `*testing.T` and lives in the read-only
`run_test.go`, and `*testing.B` is not assignable to it, so a benchmark would either need a
harness-generalizing change outside this slice's allowlist or a second, hand-built actor fixture that
duplicates the harness. The budget is instead asserted **deterministically** — zero cross-actor RPC
and zero lock acquisition on the delivery turn — through the guarded `NodeController`, the guarded
`MergeController` counters (`TestRunActor_MultiSourceMergeCompletionPublishesProjectionWithinBudget`),
the `countingOperatorIndex`, and the re-entrant `EventPublisher`. The hint's own wording
("cover the reducer budget with a controlled test") is satisfied by that controlled test; a
wall-clock assertion would additionally contradict the slice's "no timing-based correctness
assertions" rule.

### Commands and results (after the QC repairs)

```text
$ gofmt -l internal/ cmd/
(no output)

$ go vet ./...
(no output; exit 0)

$ go test ./internal/actor/run/ -count=1 -race
ok  	github.com/lonegunmanb/sofa/internal/actor/run	3.675s

$ go test ./... -count=1
exit=0; 57 packages ok; zero FAIL / --- FAIL lines

$ grep -rn "GetMergeState" internal/actor/run/*.go
# only the interface declaration (types.go:946), its Dapr adapter (types.go:1389/1394) and test
# fakes/bombs remain: zero production call sites inside RunActor.
```

## QC round 2 — blocker repairs (all five accepted, all repaired)

Round-2 ledger: QC-001/003/006 resolved, QC-002/004/005 reopened, QC-007/008 opened. Every finding was
re-verified against the shipped source before editing; all five remaining blockers were genuine.

### Red tasks (written before the repair)

- [x] T-R2-01 `TestRunActor_CommitTipOnlyProgressPublishesRunProjection` — a second `SUCCEEDED` event at a
      new epoch on an already-materialized after chain changes only `CommitSHA`/`WorkBranch`, so the frame
      must come from the fingerprint rather than from a freshly materialized `AfterSteps` row (QC-002).
- [x] T-R2-02 `TestRunActor_LegacyAdvanceFailureDoesNotRepeatSuffixResets` — legacy `applyTrapAnswerActions`
      must checkpoint each confirmed suffix reset before the caller advance (QC-004).
- [x] T-R2-03 `TestOperatorActor_RecoverActiveRunsArmsReminderAfterBlockedPublish` — a publisher that blocks
      until its own deadline expires must not suppress the reminder fallback (QC-005).
- [x] T-R2-04 `TestRunActor_AsyncTrapAbortDefersReminderTeardown` — a relay-mode PR-closed abort performs zero
      reminder RPCs on the delivery turn and still wakes the teardown turn (QC-007).
- [x] T-R2-05 Assert a `fallback_reset_retry` wake in `TestRunActor_SelfReworkSuffixResetFailureKeepsGuardPending`
      (QC-008a).
- [x] T-R2-06 Parameterise `TestRunActor_AsyncSelfReworkInBothHumanTrapAndPRClosedPersistsGuard` over an
      omitted and an explicit `target = "caller"` (QC-008b).

### Green tasks

- [x] T-R2-07 `nodeProjectionFingerprint(st *persistedRunState, rec *nodeStateRecord)` now hashes the caller's
      `CommitSHA`, `WorkBranch`, `DynamicKeys` and every derived instance child row
      (`Status:WorkBranch:CommitSHA:BaseSHA`) ahead of the previously covered fields; all four call sites pass
      the state (QC-002).
- [x] T-R2-08 `applyTrapAnswerActions` prunes each confirmed suffix address via `confirmFallbackReset` before
      `AdvanceForRework`, mirroring the `Reconcile` guard executor (QC-004).
- [x] T-R2-09 `RecoverActiveRuns` keeps two independent step contexts — already shipped in round 1 — now proven
      by a publisher that actually consumes its whole budget (QC-005).
- [x] T-R2-10 `publishTerminalRun(ctx context.Context, teardownReminders bool)`; the async `SubmitTrapDecision`
      tail calls it with `false`, drops the inline `UnregisterStepReminder`, and always wakes the follow-up
      turn, terminal included (QC-007).
- [x] T-R2-11 `useLegacyMode` harness helper (neither `RelayPublisher` nor `ClientProvider`), because
      `newRunHarness` is always async (`run_test.go` read-only, `ClientProvider` is a non-nil closure).
- [x] T-R2-12 Discovered while wiring T-R2-02: `SubmitTrapDecision` only resolves Run-owned cards
      (`st.TrapDecisions`), and the only Run-owned gate that can carry a non-empty serialized suffix is a
      PR-closed gate on the first rolling slice. The test therefore parks `trap "github_pr"` on slice one and
      answers `continue_rework` (`research.md` R12).

### Mutation verification (each row was observed, then the source was restored)

```text
# QC-002: drop CommitSHA/WorkBranch from the fingerprint
--- FAIL: TestRunActor_CommitTipOnlyProgressPublishesRunProjection
    expected: 4  actual: 3   (a commit-tip-only change must publish exactly one run projection frame)

# QC-004: drop confirmFallbackReset from applyTrapAnswerActions
--- FAIL: TestRunActor_LegacyAdvanceFailureDoesNotRepeatSuffixResets
    "[...] should have 1 item(s), but has 2"   (a confirmed suffix reset must never be repeated)

# QC-005: share one wakeCtx between PublishWake and EnsureReconcileReminder
--- FAIL: TestOperatorActor_RecoverActiveRunsArmsReminderAfterBlockedPublish
    context deadline exceeded   (an exhausted publish budget must never hand the reminder an expired context)

# QC-007: async tail passes publishTerminalRun(ctx, true)
--- FAIL: TestRunActor_AsyncTrapAbortDefersReminderTeardown
    expected: 0  actual: 1   (an async abort must not unregister the reconcile reminder on the delivery turn)

# QC-008a: delete wakeReconcileAsync(ctx, "fallback_reset_retry")
--- FAIL: TestRunActor_SelfReworkSuffixResetFailureKeepsGuardPending
    []string{"node_event:SUCCEEDED","node_event:RUNNING"} does not contain "fallback_reset_retry"

# QC-008b: narrow routeTrapReworkLocked to `target == ""`
--- FAIL: TestRunActor_AsyncSelfReworkInBothHumanTrapAndPRClosedPersistsGuard/human_rework_caller_explicit
    "[]" should have 1 item(s), but has 0   (a caller rework must advance the host exactly once)
```

### Commands and results (after the QC round-2 repairs)

```text
$ gofmt -l internal/ cmd/
(no output)

$ go vet ./...
(no output; exit 0)

$ go test ./internal/actor/run/ -count=1 -race
ok  	github.com/lonegunmanb/sofa/internal/actor/run	7.465s

$ go test ./... -count=1
exit=0; 57 packages ok; zero FAIL / --- FAIL lines

$ grep -rn "GetMergeState" internal/actor/run/*.go | grep -v _test.go
# only the interface declaration (types.go:946) and its Dapr adapter (types.go:1389/1394):
# zero production call sites inside RunActor.
```
