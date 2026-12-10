# Tasks: Strict `approve_e2` Checkpoint Binding

## Red

- [x] Add the control test proving `RecoverLatestAligned` still falls back from a missing Seq 2 artifact blob to Seq 1.
- [x] Add the `approve_e2` exact-Seq test proving a missing Seq 2 artifact blob fails with zero artifact publication and zero branch push.
- [x] Add the `approve_e2` no-artifact success test.
- [x] Add the legacy/corrupt missing-fingerprint rejection tests at the runner and node-card boundaries.
- [x] Add node arbitration card/directive propagation tests for all four fingerprint fields.

## Green

- [x] Add `CheckpointSeq`, `FinalSHA`, `HasArtifacts`, and `ArtifactsSHA256` to the runner payload/directive and node arbitration context with JSON tags and clone propagation.
- [x] Capture the arbitration pause `CheckpointRecord` and fill the payload fields without discarding the record.
- [x] Add `ValidateApproveE2Fingerprint` and reject malformed or legacy fingerprints in `SubmitDecision` and `WorkerRunner.Run`.
- [x] Add `CheckpointRecord.BaseSHA` population and an exact-Seq checkpoint restore path with no fallback.
- [x] Enforce base/final/remote-branch/artifact-snapshot verification and clear staging when `HasArtifacts == false`.
- [x] Keep file publication and work-branch push after exact restoration only.

## Verify

- [x] Run the targeted `go test` packages.
- [x] Run `go run ./scripts/check-go-quality.go`.
- [x] Write the artifact summary and complete the slice.
