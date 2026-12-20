# Issue #137 Implementation Plan

## Investigated paths

- `nib/actor/task/domain/control.go`, `bind.go`: TaskActor pause/cancel/bind.
- `nib/actor/registry/domain/logic.go`, `scheduler.go`: registry claim, release,
  `PendingClaim`, and `ActiveDrain`.
- `nib/server/dispatcher.go`: lease keys and dispatcher claim/release calls.
- `contracts/actors/task_spec.go`, `registry_spec.go`: generated actor source.
- `verification/tla/generated/`: generated TLA+ models and proofs lock.

## Old-Path Parity Table

| Old path | New behavior | Production caller | Test |
| --- | --- | --- | --- |
| Task pause while queued drops pending claim | Record durable pending claim before `ClaimSlot`; pause/cancel enqueues release and converges via `PAUSING`/`ConfirmRelease` | `nib/server/dispatcher.go:306` `ensurePendingClaimRecorded`; `nib/actor/task/domain/control.go:214` `applyPause`; `nib/actor/task/domain/state.go:82` `releaseActiveClaim` | `TestIssue137PauseQueuedPendingClaimReleasesExactKeyAndConverges`, `TestIssue137CancelAndWaitHumanQueuedPendingClaimRelease`, `TestIssue137DispatcherRecordsPendingClaimBeforeClaimSlot`, `TestQC137Consolidated` |
| New generation claim co-exists with old pending claim | Evict older same-`(run_id,node_addr)` pending claim on newer generation and clear its drain | `nib/actor/registry/domain/logic.go:436` `Claim`; `nib/actor/registry/domain/scheduler.go:550` `supersedePendingClaims` | `TestIssue137NewGenerationSupersedesQueuedPendingClaimAndClearsDrain`, `TestIssue137GeneratedActorSupersedingGenerationGrantsAndClearsDrain`, `TestIssue137GeneratedActorSupersedeWhilePoolFullSyncsControlDrain` |
| Release only cleans active lease | Release removes matching pending claim and matching `ActiveDrain` without a lease | `nib/actor/registry/domain/logic.go:855` `releaseQueuedOrClosed` | `TestIssue137PausedQueuedClaimReleaseThenResumeGetsSlot`, `TestIssue137GeneratedActorPauseReleaseClearsDrainProjection` |
| Zombie claim holds `ActiveDrain` | Drain TTL renewal only by retrying head; healthy-capacity grant clears drain; projection syncs retarget/clear | `nib/actor/registry/domain/scheduler.go:660` `ensureDrainReservation`; `nib/actor/gen/registry/logic.go` `ClaimSlot`/`ReleaseSlot` | `TestIssue137PendingClaimDrain_Adversarial`, `TestIssue137ZombieDrainIsNotRenewedByUnrelatedTrafficAndExpires`, `TestIssue137ExpiredDrainIsNotRecreatedByUnrelatedTraffic`, `TestIssue137GeneratedActorIndependentGrantKeepsDrainProjection`, `TestIssue137GeneratedActorReleaseRetargetSyncsControlDrain` |

## Formal verification

- `contracts/actors/task_spec.go` models queued pending claim release; `contracts/actors/registry_spec.go`
  adds `Inv_DrainHolderNotLeased` and drain-ownership projection branches.
- `nib/specgen/gen_compose_template.go` extends `TaskRegistryCluster` with
  queued/paused/drain_holder/superseded state, `ClaimOwner`/`ClaimGen`/`SameOwner`/`Supersedes`
  (`c1` = `s025:g3`, `c2` = `s025:g4`, `c3` = `s026:g1`), `TaskPause`,
  `RegistryQueueClaim` (durable tombstone of the evicted `drain_holder` into
  `closed` with reason `Superseded`), `RegistryPromoteQueued`,
  `RegistryCloseQueued`, `ClusterInv_DrainOwnership`,
  `ClusterInv_SupersededStaysClosed`, and `ClusterLive_DrainEventuallyClears`.
- Generated TLA/Go files were regenerated via `sofa-spec-gen`; TLC verified
  `ProcessRegistry` (54,864 states), `Task` (879 states), and
  `TaskRegistryCluster` (1,336,435 states), with `proofs.lock.json` updated by
  the cache-aware runner (no `--force`).
- QC-001 lint repairs merged identical `OnClaimSlot` outcome branches
  (`gocognit` <=30) and cleaned up the consolidated test selector/helper;
  `golangci-lint` reports 0 issues on affected packages.

## Steps

1. Add pending-claim tracking/release behavior in the TaskActor domain/spec.
2. Add same-`(run_id,node_addr)` generation superseding and drain guard in the
   registry domain/spec.
3. Regenerate generated Go/TLA+ files via `sofa-spec-gen`; verify TLC and
   update `proofs.lock.json` with the normal cache-aware runner.
4. Add regression tests for the `max_concurrency = 4` scenario and adversarial
   stale/out-of-order cases.
5. Run targeted `go test`, `go vet`, and `golangci-lint` checks; write the
   required `summary.md` slots.
