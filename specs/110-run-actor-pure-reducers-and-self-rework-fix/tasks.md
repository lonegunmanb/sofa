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

See "Verification evidence" section appended below after the gates run.
