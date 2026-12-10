# Implementation Plan: Advance the serialized_worker publishing slice epoch on merge rework (Issue #50)

**Feature Directory**: `specs/fix-issue50-serialized-merge-rework-epoch/`
**Branch**: `main` (single-actor change, no schema/API surface)
**Scope**: `internal/actor/run/run_actor.go` + `internal/actor/run/serialized_worker_repair_test.go`

## Context

`serialized_worker` merge sources are tracked on the merge host as
`mergeRec.MergeCandidates[source]`. On `MergeStatusReworkSource` the track moves to
`ReworkAdvancing` and `collectMergeReworkAdvanceLocked` produces a `reworkAdvances` entry carrying
`targetEpoch = sourceEpoch + 1`. Both consumers (the `Reconcile` replay loop and the synchronous
`OnMergeCandidateResult` tail) previously called `advanceSerializedMergeReworkLocked`, which:

1. transitioned the track via `MergeEvSourceEpochAdvanced`,
2. set `srcRec.CurrentEpoch = targetEpoch`,
3. `resetWorkerRecordForCascade(inst, true)` on the publishing slice.

Because step 3 never touched `inst.CurrentEpoch` and no `NodeActor` RPC was issued, the slice restarted
at its already-published epoch and the worker re-registered `sofa/ckpt/.../eN` with a new commit,
which `git.Ledger.Register` rejects ("already registered at epoch N").

## Design

Split the old locked helper into a plan / RPC / apply pipeline so the `NodeActor` call can run with
`a.mu` released:

1. `planSerializedMergeReworkLocked(st, mergeAddr, source, targetEpoch)` — pure validation; resolves
   the publishing slice as `dynamicInstanceCanon(srcRec.CanonicalAddress, last DynamicKey)`, requires
   the track to be `MergeTrackReworkAdvancing` with a transition that allows source dispatch, and
   derives `expectedEpoch = inst.CurrentEpoch + 1` (or `1` when the record epoch is still unset).
   Captures `track.ReworkReason` for the RPC.
2. `advanceSerializedMergeRework(ctx, runID, mergeAddr, source, targetEpoch)` — plan under `a.mu`,
   release, call
   `NodeController.AdvanceForRework(stepCtx, runID, sliceAddr, {Reason, ExpectedEpoch, ClearCheckpoints: true})`
   with `protocol.NewStepContext(ctx, protocol.DefaultStepRPCTimeout)`, then re-lock, reload the state
   and apply.
3. `applySerializedMergeReworkLocked(st, plan, reportedEpoch)` — revalidates the track (a concurrent
   pass may already have advanced it), rejects `reportedEpoch < plan.expectedEpoch` so a refused
   advance retries instead of publishing on the old epoch, transitions the track through
   `MergeEvSourceEpochAdvanced`, sets `inst.CurrentEpoch = max(inst.CurrentEpoch, reportedEpoch)`,
   keeps `srcRec.CurrentEpoch = max(srcRec.CurrentEpoch, plan.targetEpoch)`, then
   `resetWorkerRecordForCascade(inst, true)` + `WorkBranch = ""` +
   `updateDynamicAggregateStatus(st, srcRec)`, and sets `a.reconcileWake`.

`resetWorkerRecordForCascade` deliberately does not touch `CurrentEpoch`, so the epoch written just
before it survives the reset. Both entry points now delegate to `advanceSerializedMergeRework`, so the
behaviour is identical whether the advance happens synchronously or is replayed by `Reconcile`.

## Test strategy (Tier 1, Red → Green → Refactor)

`internal/actor/run/serialized_worker_repair_test.go` (package `run_test`, real `RunActor` +
`fakeNodeController` + `fakeMergeController`):

- `startMergeReworkChain` drives a two-slice chain (`slice-0`, `slice-1`) to one enqueued merge
  candidate and returns its `SourceEpoch` (1).
- `registerCheckpoint` records `sofa/ckpt/<run>/<slice>/eN` through
  `h.runActor.RegisterManagedBranch` — the production `NodeActor → RunActor` path backed by the real
  `git.Ledger`, so the issue #50 collision is exercised against the real registration code rather
  than a mock.
- `TestRunActor_SerializedWorkerMergeReworkAdvancesPublishingSliceEpoch` registers `e1`, delivers
  `MergeStatusReworkSource`, then asserts slice `CurrentEpoch == 2`, one `AdvanceForRework` with
  `ExpectedEpoch == 2` on the slice (none on the coordinator), `e2` registers successfully, `e1`
  with the new SHA is rejected with "already registered at epoch 1", and the persisted
  `GetRunStateResp.Ledger` holds both the `e1` and `e2` entries with epochs 1 and 2.
- `TestRunActor_SerializedWorkerMergeReworkReenqueuesWithAdvancedEpoch` completes the reworked slice
  and asserts the second enqueued candidate carries `SourceEpoch == 2`,
  `SourceNodeAddr == serialized_worker.impl`, and the slice's work branch.

Red was verified by temporarily disabling the slice advance (pre-fix behaviour): both tests fail
("the publishing slice must advance to epoch 2" / the slice never returns to `RUNNING`). The
temporary patch was then removed and the suite re-run green.

## Verification

- `go test ./internal/actor/run/ -run 'TestRunActor_SerializedWorkerMergeRework' -count=1`
- `go test ./internal/actor/run/ -count=1`
- `go run ./scripts/check-go-quality.go`
