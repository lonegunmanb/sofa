# Plan: Strict `approve_e2` Checkpoint Binding

## Design

- Extend `runner.ArbitrationDecisionPayload`, `runner.ArbitrationResumeDirective` and
  `node.ArbitrationDecisionContext` with the four fingerprint fields and JSON tags.
- Capture the pause record in `worker_runner.go` when the arbitration loop writes its pause
  checkpoint, and fill the payload before returning `StatusWaitingHuman`.
- Copy the fields through `buildArbitrationDecisionContext`, `buildArbitrationResumeDirective`,
  `cloneArbitrationContext`, and the persisted node state.
- Add `ArbitrationResumeDirective.ValidateApproveE2Fingerprint` and call it in both
  `SubmitDecision` (legacy/corrupt cards fail fast) and `WorkerRunner.Run`.
- Carry the checkpoint-branch base SHA on `checkpoint.CheckpointRecord` (`BaseSHA`) so exact
  verification can compare it with the resumed dispatch base.
- Add `checkpoint.Manager.RecoverCheckpointExact`, which restores only the requested Seq and never
  falls back.
- In `WorkerRunner.Run`, for `approve_e2`: validate the fingerprint, list checkpoints, locate the
  exact record, verify base/final/remote-branch/artifact-snapshot invariants, clear staging when
  there are no artifacts, and restore the exact record before the existing fast publish path.

## Guardrails

- No changes to unrelated actors, IM gateway types, `wontonsched`, or suspended Stage 7 Track A.
- Artifact publication and work-branch push remain after exact restoration; every pre-publish
  failure returns `StatusFailed` without either side effect.

## Verification

- Red tests first for the control fallback, the `approve_e2` zero-publication failure, the
  no-artifact success, and the rejected legacy fingerprint.
- `go test` on the affected packages, then `go run ./scripts/check-go-quality.go`.
