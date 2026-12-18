# Research: 213c QC Rework

## QC-001 — Diverge is helper-only

- `DispatchDivergeCandidates`, `SelectBestDivergeCandidate`, and
  `ApplyBestDivergePromotion` live in `internal/actor/run/work_promotion.go`, but no production
  `RunActor` path invokes them.
- Normal dispatch goes through `prepareWorkerDispatchLocked` -> `newWorkerDispatchAction` ->
  `startNibTaskNode` -> `NibTaskBridge.DispatchWorker`, which always builds one worker task with
  `CandidateID` empty.
- The slice requires `RunActor` itself to submit each Diverge candidate as an independent nib
  `TaskSpec` (distinct `OwnerRef.SubID`), adopt terminal receipts independently, and promote the
  winning candidate commit.

## QC-002 — Production ArtifactPinner is nil

- `RunOptions.ArtifactPinner` is only assigned by `nib_terminal_ack_test.go`.
- `nibTerminalAdopter.pinArtifacts` returns `ErrNibArtifactPinnerMissing` whenever a terminal
  receipt carries artifacts and no pinner is configured.
- Production `RunActor` construction must supply a sofa-owned pinner so terminal receipt adoption
  can complete pin -> persist -> ACK.

## Next investigation

- Locate the existing nib artifact pin boundary and production `RunActor` factory wiring.
- Locate the intended Diverge runtime trigger (plan field / run request / candidate fan-out) so
  the wiring is driven by real inputs rather than an uncalled helper.

## Verified artifact-pin boundary

- `nib/artifact` provides `PinStore` plus `MemoryPinStore` and durable `FilePinStore`
  (`NewFilePinStore(path)`); `nib/server` wraps it with `taskPinAdapter` using
  `artifact.Pin` (`Scope: PinScopeSystem`, `TaskID`, `Generation`, `BlobKeys`, `CreatedAt`).
- `cmd/nib/server_cmd.go` creates the durable shared pin store at
  `<state-dir>/artifact-pins.json` and passes it to `server.ActorHostConfig.PinStore`.
- `RunOptions.ArtifactPinner` has the same two-method shape (`PinArtifacts` / `UnpinArtifacts`)
  as `task.ArtifactPinner`; `RunActor` needs a sofa-owned adapter over the same shared
  `artifact.PinStore`, supplied by the production control-plane wiring.
- Production `RunActor` construction is `registerControlPlaneActors` in
  `internal/cli/server_cmd.go`, which currently sets neither `ArtifactPinner` nor a `PinStore`.
