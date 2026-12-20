# Issue #137 Tasks

- [x] Inspect TaskActor, ProcessRegistryActor, dispatcher, actor specs, and TLA+ generation workflow.
- [x] Add pending-claim tracking and release on pause/cancel/abort in TaskActor domain/spec.
- [x] Add same-`(run_id,node_addr)` generation superseding and `ActiveDrain` guard in ProcessRegistryActor domain/spec.
- [x] Regenerate generated Go/TLA+ artifacts via `sofa-spec-gen`.
- [x] Verify formal models with containerized TLC and update `proofs.lock.json` via the cache-aware runner.
- [x] Add regression tests for the `s025` `g3` -> pause/resume `g4` scenario and adversarial stale claim cases.
- [x] Run targeted tests, vet, and lint verification; write `/.sofa/artifacts/summary.md` with required sections.
- [x] QC-001: consolidate `OnClaimSlot` outcome cases to satisfy `gocognit <= 30`; fix QF1008 selector and remove unused `qc137TaskClient.counts`.
- [x] QC-002: model durable supersede tombstone (`superseded`, `ClusterInv_SupersededStaysClosed`) and regenerate/re-verify TLA with cache-aware TLC (`--update-lock`).
