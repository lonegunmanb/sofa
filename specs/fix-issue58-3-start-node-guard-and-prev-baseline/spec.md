# Fix Issue #58 Track 3a: StartNode Failure Fencing and Previous-Baseline Isolation

## Problem

`StartNode` shares its failure fallback with the initial `ClaimSlot` rejection path. A failed or
rejected daemon start therefore falls through `enterQueuedSlot` and can overwrite a node that has
already completed, paused, entered `WAITING_HUMAN`, or been superseded by a newer epoch. The same
parallel path also treats an unknown RPC outcome and an explicit daemon rejection identically, so a
possibly-running daemon is never aborted while the epoch is bumped.

Separately, a real `BaseSHA` change discards the previous epoch's completion checkpoints. The
resumed agent has no read-only way to inspect what the previous attempt changed, what its files
looked like, or which staging artifacts it produced.

## Required Behavior

### 1. `StartNode` failure triple guard

- `StartNode` failures are handled by a dedicated path, not `enterQueuedSlot`.
- Release `claimResp.LeaseID` / `claimResp.LeaseKey`, call `ReportSuspect`, then re-lock and reload
  the persisted state.
- Proceed only when `state.CurrentEpoch == expectedEpoch && state.Status == StatusRunning &&
  state.LeaseID == claimResp.LeaseID`.
- On any mismatch (completed, `StatusFailed`, `StatusWaitingHuman`, paused/reset, superseded
  lease), leave persisted state byte-identical: no status change, no epoch bump, no event, no
  `slot-retry` reminder.
- `startErr != nil`: increment `state.CurrentEpoch`, preserve `PendingArbitrationDirective`, prune
  stale intermediate events below the new epoch, and send best-effort
  `AbortNode(Epoch: expectedEpoch)` to `claimResp.AppID` after the lock is released.
- `startErr == nil && !startResp.Accepted`: keep `CurrentEpoch`, do not send `AbortNode`.
- A cooperative `PausePending` still wins: persist `StatusPaused`, `ManualPaused = true`,
  `PausePending = false`, clear the lease, emit `StatusPaused`, and register no slot retry.
- Otherwise persist `StatusQueuedSlot` with a cleared lease (never re-store the released
  `claimResp.LeaseKey`) and schedule the slot retry reminder.

### 2. `PreviousBaselineCheckpoints` isolation

- Persist a bounded `PreviousBaselineCheckpoints []checkpoint.CheckpointRecord` slice on node state,
  deep-copied by `clone()`.
- On a real `BaseSHA` change with `!req.ClearCheckpoints`, move `state.Checkpoints` into
  `PreviousBaselineCheckpoints` and clear `state.Checkpoints`. `ClearCheckpoints: true` and
  `ResetForRerun` clear both slices.
- `NextCheckpointSeq` and `NextTimelineSeq` must always be
  `max(persistedNext, maxAcross(Checkpoints, PreviousBaselineCheckpoints) + 1)` so a rework can never
  reuse an object-store key or timeline position.
- Include `PreviousBaselineCheckpoints` artifact keys in `historicalCheckpointBlobKeys` and therefore
  in the `PresignedGetURLs` minted by `StartNode`. `MintScopedBlobURL` already permits GET/HEAD of
  any node checkpoint object under the canonical prefix.
- Checkpoint recovery verifies artifact blobs with a direct digest-verified `Get` stream instead of
  `Stat`/HEAD, so a zero-credential store without a `HeadURLMinter` can still recover. A remote
  `ErrNotFound` remains a skip/fallback signal; an unauthorized key or digest mismatch remains a
  hard error.

### 3. Read-only previous-epoch reference

- On the host, extract the newest restorable previous-baseline checkpoint into fresh empty
  `execRoot/attempt-seq-<N>/{workspace,artifacts}` directories without calling
  `RegisterCheckpointBranch`. On success rename the attempt to `execRoot/prev-epoch-ref`; failed
  candidates leave no partially materialized directory behind.
- Container mode bind-mounts `execRoot/prev-epoch-ref` read-only at `/.sofa/prev_epoch` so the agent
  can inspect `/.sofa/prev_epoch/{workspace,artifacts}`.
- Host and container sessions receive read-only protocol tools that use
  `SourceBaseSHA..SourceFinalSHA` to list changed files, read previous file contents, read the
  unified diff, and list/read previous staging artifacts. The tools never write, never traverse
  outside the extracted reference, and are unavailable when no previous reference exists.

## Acceptance Scenarios

- A `StartNode` failure after a concurrent completion/pause/newer epoch leaves the persisted state
  untouched and registers no retry.
- An unknown `StartNode` RPC outcome bumps the epoch and aborts the old epoch; an explicit rejection
  does not.
- A cooperative pause during `StartNode` failure still ends `PAUSED`.
- A real base change preserves the old checkpoints in a bounded previous slice, and the resumed
  worker can fetch their artifact URLs from a cold cache.
- Checkpoint recovery succeeds against a zero-credential store that has GET URLs but no HEAD minter.
- A previous-epoch reference is extracted without branch registration and is readable through the
  protocol tools.
