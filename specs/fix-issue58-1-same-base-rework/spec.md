# Fix Issue #58 Track 1: Same-Base Rework Preserves Checkpoints

## Problem

`NodeActor.AdvanceForRework` currently treats any `BasedSource` ref change as a base change. When
`merge.integrate` rewrites a node's source from `main` to `sofa/work/<run>/merge_integrate` while
the pinned `BaseSHA` stays identical, the rework wipes `Checkpoints` and the QC ledger even though
the code tree has not moved. The worker then restarts from scratch instead of resuming its prior
code and staged artifacts. The idempotent `ExpectedEpoch == CurrentEpoch && StatusPending` retry
path also fails to persist an explicit `ClearCheckpoints` when neither the SHA nor ref changed.

## Required Behavior

1. **Same `BaseSHA`, ref-only change**
   - When `Dispatch.BaseSHA != ""` and `req.BaseSHA` is empty or equal to `Dispatch.BaseSHA`, update
     `Dispatch.BasedSource` but never mark the baseline changed.
   - Preserve `Checkpoints` and any checkpoint/staging artifact snapshots.
   - When preserving the `QCLedgerSnapshot`, validate it and clear only the arbitration bits
     (`arbitration_executed`, `pending_fresh_qc`) while preserving `history` and `next_seq`.
2. **Real `BaseSHA` change**
   - When `req.BaseSHA` is non-empty and differs from `Dispatch.BaseSHA`, or the dispatch has no
     `BaseSHA` and the `BasedSource` changes, mark the baseline changed.
   - Update `BaseSHA`, clear `Checkpoints` and `QCLedgerSnapshot`, and clear the cached
     `Dispatch.BaseAnchorRef`.
3. **Explicit `ClearCheckpoints` on the idempotent branch**
   - Even when neither the SHA nor the ref changes, an idempotent `ExpectedEpoch` retry with
     `ClearCheckpoints == true` must persist an empty checkpoint list and QC snapshot.
4. **Corrupt QC snapshot fault boundary**
   - A snapshot that fails `QCLedger.Restore` validation must remain byte-identical in the state
     store. `AdvanceForRework` must still succeed; only persistence failures may return an RPC
     error.
5. **Stale expected epoch**
   - `ExpectedEpoch < CurrentEpoch` is a pure no-op: no fields and no epoch change.

## Acceptance Scenarios

- A same-SHA ref rename (`main` -> managed merge branch) preserves completion checkpoints and their
  artifact snapshots through the first advance and the idempotent pending retry; a resumed worker
  can bootstrap those checkpoints and artifacts.
- A fresh actor loaded after an idempotent `ClearCheckpoints` retry observes no checkpoints and no
  QC snapshot.
- Clearing QC arbitration state preserves issue history and the next issue sequence number while
  zeroing both arbitration flags.
- A corrupt snapshot (invalid JSON or duplicate issue IDs) survives unchanged, the advance does not
  error, the retry does not advance the epoch, and a `WorkerRunner` configured with QC criteria
  fails closed when restoring it.
- A real base change from `B0` to `M1` clears checkpoints, the QC snapshot, and `BaseAnchorRef`.
