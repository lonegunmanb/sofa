# Tasks: Advance the serialized_worker publishing slice epoch on merge rework (Issue #50)

**Feature Directory**: `specs/fix-issue50-serialized-merge-rework-epoch/`

All tasks are complete and verified.

## Phase 1 — Red: reproduce the epoch-1 collision

- [x] T001 `internal/actor/run/serialized_worker_repair_test.go`: add `mergeReworkChainHCL`,
      `startMergeReworkChain`, and `registerCheckpoint` (real `git.Ledger` via
      `RunActor.RegisterManagedBranch`).
- [x] T002 Add `TestRunActor_SerializedWorkerMergeReworkAdvancesPublishingSliceEpoch` asserting the
      publishing slice reaches epoch 2, its `NodeActor` receives exactly one
      `AdvanceForRework{ExpectedEpoch: 2, ClearCheckpoints: true}`, the coordinator receives none,
      `sofa/ckpt/.../e2` registers while `e1` with the new SHA is rejected with "already registered
      at epoch 1", and the persisted ledger holds both entries.
- [x] T003 Add `TestRunActor_SerializedWorkerMergeReworkReenqueuesWithAdvancedEpoch` asserting the
      re-published chain re-enqueues into `MergeActor` with `SourceEpoch == 2` and the publishing
      slice's work branch.
- [x] T004 Confirm both tests fail against the pre-fix behaviour (simulated by skipping the slice
      advance): "the publishing slice must advance to epoch 2" and the slice never returns to
      `RUNNING`.

## Phase 2 — Green: plan / RPC / apply pipeline (FR-1 … FR-6)

- [x] T005 `internal/actor/run/run_actor.go`: introduce `serializedMergeReworkPlan` and
      `planSerializedMergeReworkLocked`, deriving the publishing slice as
      `dynamicInstanceCanon(coordinator, last DynamicKey)` and
      `expectedEpoch = inst.CurrentEpoch + 1` (`1` when unset).
- [x] T006 Add `applySerializedMergeReworkLocked`: revalidate the `ReworkAdvancing` track, reject
      `reportedEpoch < plan.expectedEpoch`, transition via `MergeEvSourceEpochAdvanced`, set
      `inst.CurrentEpoch` to the reported epoch, keep `srcRec.CurrentEpoch >= plan.targetEpoch`, then
      `resetWorkerRecordForCascade(inst, true)` and `updateDynamicAggregateStatus`.
- [x] T007 Add `(*RunActor).advanceSerializedMergeRework`: plan under `a.mu`, call
      `NodeController.AdvanceForRework` on the publishing slice with the mutex released, re-load the
      state, apply, save and set `a.reconcileWake`.
- [x] T008 Replace the `Reconcile` `reworkAdvances` serialized branch with
      `advanceSerializedMergeRework` and reload `lastSt` after a successful advance.
- [x] T009 Replace `OnMergeCandidateResult`'s serialized `advanceAction` branch with
      `advanceSerializedMergeRework`, reloading `st` afterwards and clearing `advanceAction`.
- [x] T010 Delete the obsolete `advanceSerializedMergeReworkLocked` helper and confirm no remaining
      references.

## Phase 3 — Refactor & verify

- [x] T011 `gofmt`/`go vet ./internal/actor/run/` clean; targeted tests green; full
      `go test ./internal/actor/run/ -count=1` green (13.6s).
- [x] T012 `go run ./scripts/check-go-quality.go` passes.
- [x] T013 Write `/.sofa/artifacts/summary.md` with the implementation and verification evidence.
