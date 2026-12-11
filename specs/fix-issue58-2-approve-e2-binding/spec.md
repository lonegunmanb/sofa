# Fix Issue #58 Track 2: Strict `approve_e2` Checkpoint Binding

## Problem

`approve_e2` currently restores the newest aligned checkpoint through `RecoverLatestAligned`. When
the newest arbitration-pause checkpoint (Seq 2) loses its artifact blob, recovery silently falls
back to an older checkpoint (Seq 1) and publishes the wrong code/artifacts as the human-approved e2
tree.

## Required Behavior

1. **Persist the pause-point fingerprint end-to-end**
   - At the arbitration pause checkpoint, keep the `CheckpointRecord` returned by `saveCheckpoint`.
   - Persist `CheckpointSeq` (`pauseRec.Seq`), `FinalSHA` (`pauseRec.FinalSHA`),
     `HasArtifacts` (`pauseRec.ArtifactsSnapshot != nil`) and `ArtifactsSHA256`
     (`pauseRec.ArtifactsSnapshot.SHA256` when present, otherwise empty) on
     `ArbitrationDecisionPayload` -> `DecisionCard.Arbitration` (`ArbitrationDecisionContext`) ->
     `SubmitDecision` -> `ArbitrationResumeDirective`.
2. **Reject missing or malformed fingerprints immediately**
   - `CheckpointSeq == 0`, invalid `FinalSHA`, `!HasArtifacts && ArtifactsSHA256 != ""`, or
     `HasArtifacts && !isValidSHA256Hex(ArtifactsSHA256)` is a hard failure. Never backfill from
     the latest checkpoint.
3. **Bind `approve_e2` to the exact Seq**
   - Locate the record with `rec.Seq == directive.CheckpointSeq` in `ListCheckpoints`.
   - Require `rec.BaseSHA == currentBaseSHA`, `rec.FinalSHA == directive.FinalSHA`, and the remote
     checkpoint branch to contain `rec.FinalSHA`.
   - Restore exactly that record; never fall back to an older or newer checkpoint.
4. **Verify binary artifacts exactly**
   - `HasArtifacts == false`: require `rec.ArtifactsSnapshot == nil`, clear local staging, check out
     `FinalSHA`.
   - `HasArtifacts == true`: require a matching non-nil snapshot digest, then download, verify and
     extract that exact artifact zip. Any failure terminates the run before artifact publication or
     work-branch push.
5. **Regression coverage**
   - Control: ordinary crash recovery still falls back from a Seq 2 with a missing artifact blob to
     Seq 1.
   - Experiment: `approve_e2` bound to Seq 2 fails with zero artifact publication and zero branch
     push.
   - `approve_e2` without artifacts succeeds; legacy/corrupt cards missing the fingerprint are
     rejected.

## Acceptance Scenarios

- A paused duo_review card carries the exact pause checkpoint Seq, final SHA and artifact digest.
- Deleting only the Seq 2 artifact blob makes ordinary recovery restore Seq 1, but an `approve_e2`
  bound to Seq 2 fails before publishing anything.
- A no-artifact pause checkpoint can be approved normally.
- An old arbitration card with no fingerprint can no longer approve e2.
