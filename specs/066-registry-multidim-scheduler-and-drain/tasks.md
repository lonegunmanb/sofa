# Tasks: 066 Registry Multi-Dimensional Scheduler and Drain

Legend: every story lists **RED** (failing test) tasks before **GREEN** (implementation) tasks.
RED is confirmed by running the targeted command and recording the failure text; GREEN means the
same command passes. `[x]` = complete.

**Observed RED evidence (before implementation, `go test ./internal/actor/registry/... -count=1`):**

```
internal/actor/registry/scheduler_test.go: undefined: registry.PendingClaim
internal/actor/registry/scheduler_test.go: undefined: registry.DrainReservation
internal/actor/registry/scheduler_test.go: undefined: registry.PlacementRejections
internal/actor/registry/scheduler_test.go: unknown field MilliCPU in struct literal of type registry.ClaimSlotReq
internal/actor/registry/scheduler_test.go: resp.Pending undefined (type *registry.ClaimSlotResp has no field or method Pending)
FAIL	github.com/lonegunmanb/sofa/internal/actor/registry [build failed]
```

`go test ./internal/actor/cli/... -count=1` (CLI slice) failed with:

```
Error: unknown flag: --scheduler-alg
--- FAIL: TestServerHelpExposesSchedulerAlgFlag
--- FAIL: TestServerRejectsUnknownSchedulerAlg
```

All of the above turned GREEN after the implementation steps below.

## Story 1 — Demand, lease ledger and wire types

- [x] T1.1 RED: `internal/actor/registry/scheduler_test.go` —
      `TestSchedulerBinPackSaturates8Core16GiB`.
- [x] T1.2 RED: `TestSchedulerAppliesFloorAndNestingDemand`.
- [x] T1.3 RED: extend `TestRegistryCapacityWireNames` (existing function, cannot redeclare) with
      `ClaimSlotResp`/`ListProcessesResp` assertions for `pending_queue`, `active_drain`,
      `rejections.cpu_memory`, `retry_after`.
- [x] T1.4 Confirm RED: `go test ./internal/actor/registry/... -count=1` fails to build / fails
      assertions for the right reason.
- [x] T1.5 GREEN: `types.go` — additive `ClaimSlotReq`/`SlotLease`/`ClaimSlotResp` fields,
      `PendingClaim`, `DrainReservation`, `PlacementRejections`, constants, `Options.Now`,
      `Options.SchedulerAlg`, `ProcessRecord.DeadAt`, `ListProcessesResp.PendingQueue/ActiveDrain`.

## Story 2 — Capacity resolution and the six-dimension funnel

- [x] T2.1 RED: `TestSchedulerGPUPlacementBinPackVsSpread`.
- [x] T2.2 RED: `TestSchedulerConstraintAndArchRejectionsAreCounted`.
- [x] T2.3 GREEN: `scheduler.go` — `resolveDemand`, `processCapacity` (virtual-capacity fallback),
      `leaseUsage`, `evaluatePlacement` (six ordered dimensions), `ScoreCandidate` ranking with
      affinity bonuses, `processAttributes` (arch/os projection). Per-dimension demand aggregation
      (each main dimension resolved to its explicit value **or** the floor **before** explicit
      nesting is added) lives in the single shared `sandboxspec.SchedulerDemandFor` mapper
      (`internal/sandbox/spec/demand.go`); the registry never imports `sandboxspec`.

## Story 3 — Pending queue

- [x] T3.1 RED: `TestSchedulerUnsatisfiableRequestNeverDrains` (also asserts pending response and
      that a later small claim places).
- [x] T3.2 GREEN: FIFO `pending_queue` (ordered by `(requested_at, lease_key)`), idempotent
      in-place replace for an existing `lease_key`, TTL pruning, funnel summary `Reason`,
      `RetryAfter = DefaultPendingClaimTTL`.

## Story 4 — Head-of-line drain reservation

- [x] T4.1 RED: `TestSchedulerAntiStarvationDrainEndToEnd`.
- [x] T4.2 RED: `TestSchedulerDrainClearedOnSuspectOrExpiry`.
- [x] T4.3 GREEN: `findDrainTarget` (empty-node feasibility, never for unsatisfiable requests),
      reservation creation for the head of the satisfiable queue, exact simulated-admission
      check, head bypass, atomic clearing on grant/expiry/suspect/dead/unregister.
- [x] T4.4 GREEN: `TestSchedulerQueueCancelClearsDrainReservation` — `ReleaseSlot` by `lease_key`
      cancels a still-queued head and atomically drops its reservation (blueprint §3.2 "调用方取消
      （ReleaseSlot）").

## Story 5 — Bounded DEAD retention

- [x] T5.1 RED: `TestDeadRecordsAreBoundedAndRetainedForFencing`.
- [x] T5.2 GREEN: `DeadAt` stamping on transition to DEAD; `pruneDeadRecords` (O(n), retention
      24 h, cap 32 newest, newest-first ordering) wired into `RegisterProcess` restore and every
      liveness sweep, never evicting the record just marked dead.

## Story 6 — Callers propagate demand and honour retry

- [x] T6.1 RED: `internal/actor/node/node_test.go` —
      `TestStartOrResumePropagatesRunIDNodeAddrAndResourceDemand`.
- [x] T6.2 RED: `internal/actor/merge/merge_test.go` —
      `TestMergeClaimPropagatesRunIDNodeAddrAndResourceDemand`.
- [x] T6.3 GREEN: node `ClaimSlotReq` literal (`run_id`, `node_addr`, aggregated
      `milli_cpu`/`memory_bytes`, devices/constraints/affinities) + `RetryAfter` clamp into
      `enterQueuedSlot`.
- [x] T6.4 GREEN: merge `ClaimSlotReq` literal (`run_id`, `node_addr`, same demand mapping).

## Story 7 — CLI strategy flag

- [x] T7.1 RED: `internal/cli/server_cmd_test.go` — `TestServerHelpExposesSchedulerAlgFlag`,
      `TestServerRejectsUnknownSchedulerAlg`.
- [x] T7.2 GREEN: `--scheduler-alg` (default `binpack`), `ResolveSchedulerAlg`, plumb
      `Options.SchedulerAlg` through `registerControlPlaneActors` for dev and distributed modes.

## Story 8 — QC-mandated repairs (round 1)

Each repair below was driven by a RED test that fails without the production change and passes
with it; the RED evidence was re-verified by temporarily reverting the repair.

- [x] T8.1 RED+GREEN (QC-001): `TestSchedulerAppliesFloorAndNestingDemand` covers the nesting-only
      case (main empty + nesting `cpus = "2", memory = "4g"` ⇒ `2500m`/`5 GiB`) through the shared
      mapper; the node and merge caller tests exercise the same nesting-only and partially omitted
      cases end to end.
- [x] T8.2 RED+GREEN (QC-002): one shared `SandboxConfig` → `SchedulerDemand` conversion
      (`internal/sandbox/spec/demand.go`) is used by both `NodeActor` and `MergeActor`; each caller
      keeps only sandbox selection and run/node claim metadata.
- [x] T8.3 RED+GREEN (QC-003): `TestSchedulerDrainFollowsOldestSatisfiableClaim` — an impossible
      8-GPU claim older than a blocked 4-GPU head must not own the reservation.
- [x] T8.4 RED+GREEN (QC-004): `TestSchedulerDrainTargetPrefersHighestStaticAffinity` — two
      eligible targets where the higher-affinity one sorts last by process ID.
- [x] T8.5 RED+GREEN (QC-005): `TestSchedulerSweepSuspectTransitionClearsDrain` (reminder-driven
      HEALTHY → SUSPECT clears, recovery does not revive) and
      `TestSchedulerSameKeyRetryRebuildsReservationFromCurrentDemand` (full rebuild; cleared when no
      target fits).
- [x] T8.6 RED+GREEN (QC-006): `TestSchedulerRetryCadenceRenewsReservationInsideTTL` — on-time
      retry at 25 s renews inside the 30 s window; a slightly delayed retry keeps FIFO age and
      queue position; expiry still prunes.
- [x] T8.7 RED+GREEN (QC-007): `TestNodeActor_PauseReleasesQueuedRegistryClaim` (planned and
      immediate) and `TestMergeCancelByRunReleasesQueuedTicketClaim` cancel the queued attempt's
      registry pending claim through the real actor methods.
- [x] T8.8 RED+GREEN (QC-008): `TestSchedulerPruneOnlySweepAndRestoreArePersisted` — an idle
      prune-only sweep persists, and a reopened actor reconciles restored state.
- [x] T8.9 RED+GREEN (QC-009): `TestStartOrResumeForwardsGrantedDevicesToWorker` and
      `TestMergeDispatchForwardsGrantedDevicesToWorker` assert the granted device IDs reach the
      worker/merge dispatch payload (`AllocatedDevices`). Runtime CDI/CUDA visibility stays slice
      065's deliverable.
- [x] T8.10 RED+GREEN (QC-010): `TestSchedulerBinPackKeepsCPUOnlyWorkloadsOffIdleGPUWorkers` plus
      `TestSchedulerBinPackAndSpreadPickDifferentWorkers`.
- [x] T8.11 RED+GREEN (QC-011): `TestSchedulerFunnelCountsFirstFailureOncePerWorker` (mixed worker
      fixture, all six counters exactly 1) and `TestSchedulerRetriedPendingClaimKeepsFIFOPosition`
      (one entry, `RequestedAt` and position unchanged, retry metadata refreshed).

## Story 9 — QC round 2 repairs (TDD, RED verified by reverting each repair)

- [x] T9.1 RED+GREEN (QC-004): drain-target ranking uses static affinity as the *primary* key.
      `TestSchedulerDrainTargetPrefersHighestStaticAffinity` keeps the process-ID tie-break case and
      `TestSchedulerDrainTargetPrefersAffinityOverGPUAvoidancePenalty` proves a feasible GPU target
      carrying a weight-100 affinity is reserved over a feasible CPU-only target with no affinity,
      even though `ScoreCandidate` would apply the 0.5 GPU soft-avoidance penalty.
- [x] T9.2 RED+GREEN (QC-007a): the pending-claim release of a cancelled attempt is retried and, if
      still unconfirmed, retained in persisted actor state and retired by the next slot path —
      `TestNodeActor_PauseRetriesQueuedClaimReleaseAfterTransientRegistryFailure`,
      `TestNodeActor_RetainsAndFlushesQueuedClaimRelease`,
      `TestMergeCancelByRunRetriesQueuedTicketClaimRelease`,
      `TestMergeRetainsAndFlushesQueuedTicketClaimRelease`.
- [x] T9.3 RED+GREEN (QC-007b): a cancellation that lands while `ClaimSlot` is in flight releases
      the pending claim the registry just created — node `enterQueuedSlot` releases on every
      cancellation-shaped early return (planned *and* immediate pause, epoch fenced, paused,
      terminal) and merge's failed-claim branch releases when the ticket is no longer queued.
      `TestNodeActor_PauseDuringInFlightClaimReleasesLatePendingClaim` (both modes) and
      `TestMergeCancelDuringInFlightClaimReleasesLatePendingClaim` assert the registry end state.
- [x] T9.4 RED+GREEN (QC-009): the granted device IDs are carried past the daemon payload into the
      sandbox runtime container spec and emitted as one `--device nvidia.com/gpu=<id>` per assigned
      ID, failing loudly when a workload requests devices but was assigned none or fewer.
      `TestBuildRunArgsInjectsOnlyAssignedDevices`, `TestNodeContainerSpecForCarriesAssignedDevices`,
      `TestMergeCandidateForwardsAssignedDevicesToGatekeepers`,
      `TestDaemonForwardsAssignedDevicesToExecutors`.
- [x] T9.5 RED+GREEN (QC-013): `TestMergeUsesRegistryRetryHintForPendingClaim` asserts the merge
      retry reminder uses the registry's `retry_after` (25 s) rather than the local interval and
      never exceeds `DefaultClaimRetryInterval`.
- [x] T9.6 RED+GREEN (QC-014): `TestSchedulerDrainSurvivesNewlyPreferredTarget` registers a second
      feasible worker that becomes the preferred target while the head drains the first, then
      asserts a newcomer confined to the reserved worker is rejected with `ActiveDrain > 0`, the
      reservation is still on the original target, and the head still obtains its protected
      placement.
- [x] T9.7 RED+GREEN (QC-015): `TestSchedulerLegacyLeasesChargeAccountingFloors` seeds a persisted
      pre-066 lease document (no `milli_cpu`/`memory_bytes`), reopens the actor, and asserts the
      next claim is queued with `rejections.cpu_memory > 0` — admission, not JSON decoding.

## Story 10 — Round-3 QC repairs (device enforcement, dispatch ownership, idle release)

- [x] T10.1 RED+GREEN (QC-009/QC-018): device assignments are validated before dispatch.
      `internal/sandbox/runtime/devices_test.go` adds
      `TestNormalizeAllocatedDevicesAcceptsGrantedIDs` and
      `TestNormalizeAllocatedDevicesRejectsInvalidAssignments` (blank, argument injection, shell
      metacharacters, path separator, duplicate), `podman_test.go` adds
      `TestBuildRunArgsRejectsInvalidDeviceAssignments` for the same cases through `BuildRunArgs`.
      Production: new `internal/sandbox/runtime/devices.go` (`NormalizeAllocatedDevices`,
      `^[A-Za-z0-9_.:-]+$`, order-preserving), `deviceRunArgs` delegates to it and wraps failures
      as "container refuses to start". RED: trim-only validation forwards `GPU-1 --privileged`,
      `../../etc`, `GPU 1` and duplicated IDs to the runtime.
- [x] T10.2 RED+GREEN (QC-009/QC-018): host visibility is lease-scoped.
      `TestHostDeviceVisibilityEnvPinsAssignment`, `TestApplyHostDeviceVisibilityOverridesInheritedValue`
      and `TestHostDeviceVisibilityInSubprocessEnvironment` (real `sh` subprocess) pin the
      contract — assigned → `CUDA_VISIBLE_DEVICES=<ids in allocation order>`, CPU-only → empty
      `CUDA_VISIBLE_DEVICES` plus `NVIDIA_VISIBLE_DEVICES=none`; inherited values are replaced, not
      merged. `TestHostEngineRunGatekeepersPinAllocatedDeviceVisibility` asserts it for gatekeepers
      (assigned, CPU-only and duplicate-assignment error), `TestHostHarnessEnvPinsAllocatedDevices`
      for the host harness subprocess. Production: `HostDeviceVisibilityEnv` /
      `ApplyHostDeviceVisibility` wired into `RunGatekeepers` and `hostHarnessEnv`/`Launch` in
      `internal/worker/runner/host_launcher.go`. RED: both subprocesses inherited
      `CUDA_VISIBLE_DEVICES=0,1,2,3` instead of the granted set.
- [x] T10.3 RED+GREEN (QC-018): `internal/sandbox/runtime/podman_integration_test.go` adds
      `TestPodmanIntegrationAssignedDeviceReachesRuntime` (`//go:build integration`, gated on podman
      and the integration image) asserting the runtime receives exactly the granted CDI reference.
- [x] T10.4 RED+GREEN (QC-016): `TestMergeDispatchOwnershipHeldAcrossCancelledClaim` overlaps a
      cancellation race (hook cancels the head during its pending `ClaimSlot`, enqueues the next
      ticket, then frees capacity and drives one reminder) and asserts exactly one claim is
      outstanding and the winner's lease stays active. Production: the `!stillQueued` branch of
      `tryDispatchNext` releases the cancelled key and `continue`s without clearing
      `a.dispatching`, so dispatch ownership is held until the single deferred release. RED: the
      re-entered loop won the second ticket and the outer release deleted the winner's lease
      (`active leases: map[]`).
- [x] T10.5 RED+GREEN (QC-017): `TestNodeActorIdleCancelledNodeReleasesRetainedClaim` and
      `TestMergeIdleCancelledQueueReleasesRetainedClaim` fail every immediate release attempt
      (8 injected errors), restore the registry, leave the actor idle, and drive only the dedicated
      `DefaultClaimReleaseRetryReminderName` reminder; they assert the retained key and its drain
      reservation are gone well before `DefaultPendingClaimTTL`. Production: actor-owned
      claim-release-retry reminder (2 s due + period), armed from `retainPendingRelease`, handled
      in `ReminderCall` before the slot-name guard and the paused/queued holds, disarmed by
      `sweepPendingReleases` once the retained set empties. RED: nothing armed a sweep, so the key
      and drain survived to the TTL.

## Verification gates

- [x] V1 `gofmt -l .` prints nothing.
- [x] V2 `go vet ./...` passes.
- [x] V3 `go test ./... -count=1` passes.
