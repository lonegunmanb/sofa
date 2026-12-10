# Tasks: Same-Base Rework Checkpoint Preservation

## Red

- [x] Add `ClearQCLedgerArbitrationState` tests for history/`next_seq` preservation, flag clearing, and validation errors.
- [x] Add a same-SHA ref-rename actor test preserving checkpoints/artifacts through the first advance and pending retry, including worker bootstrap resume.
- [x] Add an idempotent `ClearCheckpoints` test against a freshly re-instantiated `NodeActor`.
- [x] Add corrupt-snapshot actor tests (invalid JSON and duplicate IDs) plus a fail-closed `WorkerRunner` restore test.
- [x] Add a real `BaseSHA` change test clearing checkpoints, QC snapshot, and `BaseAnchorRef`; assert stale expected epochs are no-ops.

## Green

- [x] Implement `session.ClearQCLedgerArbitrationState`.
- [x] Extract and use a shared baseline-change helper in both `AdvanceForRework` branches.
- [x] Keep corrupt QC snapshots byte-identical and non-fatal.

## Verify

- [x] Run targeted `go test` packages.
- [x] Run `go run ./scripts/check-go-quality.go`.
- [x] Write the artifact summary and complete the slice.
