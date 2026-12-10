# Feature Specification: Advance the serialized_worker publishing slice epoch on merge rework (Issue #50)

**Feature Directory**: `specs/fix-issue50-serialized-merge-rework-epoch/`

**Issue**: GitHub Issue #50 — `bug(actor,run): serialized_worker merge rework resets publishing
slice to epoch 1 and collides with registered ckpt/e1 ledger entry`

## Problem

When a `merge` host returns `MergeStatusReworkSource` for an upstream `serialized_worker` source,
`RunActor` resets the publishing (last) slice locally with `resetWorkerRecordForCascade(inst, true)`
while the slice keeps its current epoch. The reworked attempt therefore restarts at the epoch it
already published, so its worker re-registers `sofa/ckpt/<run>/<slice>/e1` with a brand-new
checkpoint commit. `git.Ledger.Register` rejects the same epoch with a different `base_sha`
(`branch ... already registered at epoch 1 with base_sha ...`), so the rework can never publish.

A `serialized_worker` coordinator owns no `NodeActor`, so the rework cannot be routed to it either:
only the publishing slice instance has an epoch to advance.

## Requirements

- **FR-1** A merge rework that targets a `serialized_worker` source MUST advance the publishing
  (last) slice instance to `nextEpoch = inst.CurrentEpoch + 1` before the local chain reset, and MUST
  synchronise that epoch with the slice's `NodeActor` via `AdvanceForRework` (reason, expected epoch,
  `ClearCheckpoints`), so the reworked attempt publishes `sofa/ckpt/.../e(n+1)`.
- **FR-2** The coordinator record MUST keep `CurrentEpoch = targetEpoch` (`>= 2`), so the
  re-published `serialized_worker` branch is re-enqueued into `MergeActor` under that positive
  `SourceEpoch` instead of deduplicating against the epoch-1 ticket.
- **FR-3** `AdvanceForRework` MUST NOT be sent to the pure coordinator (it has no `NodeActor`), and
  the RPC MUST run with the actor mutex released (no blocking RPC under `a.mu`).
- **FR-4** Both rework entry points MUST share one implementation: the `Reconcile` rework-advance
  replay and `OnMergeCandidateResult`'s synchronous advance.
- **FR-5** A failed/refused `AdvanceForRework` MUST leave the merge track untouched so the advance is
  retried on the next pass instead of publishing at the already-registered epoch.
- **FR-6** Earlier slices of the chain MUST stay exactly as published; only the publishing slice is
  reset (§3.3 of the rolling-chain contract).

## Acceptance evidence (Tier 1)

`internal/actor/run/serialized_worker_repair_test.go`:

- `TestRunActor_SerializedWorkerMergeReworkAdvancesPublishingSliceEpoch` — after
  `MergeStatusReworkSource`, the publishing slice reports `CurrentEpoch == 2`, its `NodeActor`
  received exactly one `AdvanceForRework` with `ExpectedEpoch == 2` + `ClearCheckpoints`, the
  coordinator received none, a real `git.Ledger` registration of `sofa/ckpt/.../e2` succeeds, and
  re-registering `e1` with the new checkpoint SHA is rejected with
  "already registered at epoch 1" (the exact issue #50 collision).
- `TestRunActor_SerializedWorkerMergeReworkReenqueuesWithAdvancedEpoch` — the re-published chain is
  re-enqueued into `MergeActor` with `SourceEpoch == 2`, `SourceNodeAddr == serialized_worker.impl`
  and the publishing slice's work branch as `CandidateBranch`.

Both tests fail against the pre-fix behaviour (no slice epoch advance) and pass with the fix.

## Out of scope

- No change to `internal/sandbox/**`, `internal/harness/**`, `internal/worker/runner/**`,
  `internal/session/**`, `internal/planner/**`, `internal/applyeval/**`, `internal/diverge/**`
  (owned by sibling issue slices #45–#48).
- No Stage 7 Track A (IM gateway `082`–`093`) coupling.
- No merge-host, scheduler or HCL schema change.
