# 213c QC rework notes

## Confirmed production gaps

- `RunOptions.ArtifactPinner` is required by `pinArtifacts` when a terminal receipt carries
  artifacts, but the production RunActor factory in `internal/cli/server_cmd.go` never sets it.
- `DispatchDivergeCandidates`, `SelectBestDivergeCandidate`, and
  `ApplyBestDivergePromotion` have no production call sites.
- `NibTaskRequest` already carries `CandidateID` and the bridge derives an isolated
  `OwnerRef.SubID` from `(nodeAddr, candidateID)`.
- Existing Stage 6 `Diverge` is a single-run clone, not multi-candidate fan-out. A runtime
  trigger must be added to persisted run state / start-run input and consumed by `RunActor`
  dispatch and reconciliation.

## Implementation sequence

1. Add a durable `artifact.PinStore`-backed `RunArtifactPinner` and wire one shared pin store
   through the production RunActor factory.
2. Add persisted Diverge candidate fan-out metadata to run/node state, submit candidates from
   the normal `RunActor` reconcile path, adopt their independent terminal receipts, and promote
   the selected candidate commit through the existing work-promotion state machine.
3. Add runtime-path tests covering artifact pin -> persist -> ACK and multi-candidate Diverge
   submission/adoption/promotion.

## Runtime findings

- `RunActor.Reconcile` plans `nibTerminalChecks` before dispatching nodes, executes them after the
  actor lock, and persists adoption before ACK. The existing terminal adoption only folds
  artifacts/status; worker `CommitSHA` arrives through `sofa.worker.outcome` (`OnNodeEvent`).
- `RunActor.planWorkPromotionsLocked` already advances the shared work-ref state machine for
  succeeded workers. Diverge must feed the selected candidate commit into that state machine.
- Production `registerControlPlaneActors` currently constructs `RunOptions` without a pin store;
  the embedded nib server builds its own pin store in `cmd/nib/server_cmd.go`.

## Resolution status

- Production `runDevServer` and `runDistributedServer` now build `openRunArtifactPinner`, carry it
  through `controlPlaneWiring.artifactPinner`, and construct the `RunActor` through the shared
  `newControlPlaneRunActorOptions` factory used by `registerControlPlaneActors`.
- `RunActor` now persists Diverge groups, submits each candidate through
  `DispatchDivergeCandidates` with its isolated synthetic node address and `OwnerRef.SubID`, polls
  and ACKs each candidate terminal receipt through the normal terminal-adoption path, selects the
  best succeeded candidate, and feeds its commit into the existing work-promotion state machine.
- `TestControlPlaneRunActorWiringPinsPersistsThenAcksArtifacts` and
  `TestRunActor_DivergeRuntimeSubmitsAdoptsAndPromotesBestCandidate` cover both QC blockers end to
  end.
