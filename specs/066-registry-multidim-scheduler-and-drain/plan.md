# Plan: 066 Registry Multi-Dimensional Scheduler and Drain

## Technical Context

- Go 1.25, module `github.com/lonegunmanb/sofa`.
- Domain package: `internal/actor/registry` (pure; no `os/exec`, container CLI, Dapr transport,
  HTTP or filesystem I/O; all state is `ProcessRegistryActor` state).
- Reused engine: `internal/third_party/wontonsched` (`ScoringStrategy`, `ScoreCandidate`,
  `AllocsFit`, `DeviceAccounter`, `Constraint.Evaluate`, `Affinity.Score`, `ParseMilliCPU`,
  `ParseMemoryBytes`, `DefaultFloorMilliCPU`, `DefaultFloorMemoryBytes`).
- Callers updated: `internal/actor/node`, `internal/actor/merge`, `internal/cli`.
- No new dependencies, no persisted-state schema version bump.

## Constitution Check

| Gate | Result |
|------|--------|
| Spec-first (spec/plan/research/data-model/contracts/tasks before code) | PASS |
| Reuse `golden` / `wontonsched` primitives instead of re-implementing | PASS — every scoring, fit, constraint, affinity, parsing and device primitive is imported |
| Anti-monolith (single subsystem, single-purpose slice) | PASS — registry placement only |
| Strict TDD (RED before GREEN, one story at a time) | PASS — see `tasks.md` |
| Backward compatibility (legacy JSON decodes with zero values) | PASS — additive optional fields only |
| No secret material / no untrusted HTML surface | N/A |

## File Allowlist (and actual touch list)

| File | Change |
|------|--------|
| `internal/actor/registry/types.go` | new request/response/lease fields, `PendingClaim`, `DrainReservation`, `PlacementRejections`, constants, `Options.Now`/`SchedulerAlg` |
| `internal/actor/registry/scheduler.go` (new) | demand resolution, six-dimension funnel, scoring, drain feasibility, queue helpers, dead-record eviction helpers |
| `internal/actor/registry/actor.go` | `ClaimSlot`/`ReleaseSlot`/`RegisterProcess`/`Heartbeat`/`ReportSuspect`/`ListProcesses`/reminder integration |
| `internal/actor/registry/registry_test.go` | extend `TestRegistryCapacityWireNames`, add dead-record retention test |
| `internal/actor/registry/scheduler_test.go` (new) | scheduler RED/GREEN tests |
| `internal/sandbox/spec/demand.go` (new; QC-001/QC-002) | single shared `SandboxConfig` → `SchedulerDemand` mapper (`SchedulerDemandFor`, `MapRequestedDevices`, `MapConstraints`, `MapAffinities`, `Operator`) |
| `internal/actor/node/actor.go` | claim demand via shared mapper, `RetryAfter` clamp, `AllocatedDevices` state + dispatch payload, queued-claim release on pause |
| `internal/actor/node/node_test.go` | claim-demand, queued-cancel and device-forwarding tests |
| `internal/actor/merge/actor.go` | claim demand via shared mapper, `AllocatedDevices` commit + dispatch payload, queued-claim release on `CancelByRun` |
| `internal/actor/merge/types.go` | `CandidateTicket.AllocatedDevices` |
| `internal/actor/merge/merge_test.go` | queued-cancel and device-forwarding tests |
| `internal/worker/daemon/daemon.go` | `StartNodeRequest.AllocatedDevices`, `RunMergeCandidateRequest.AllocatedDevices` (dispatch payload wire fields) |
| `internal/cli/server_cmd.go` | `--scheduler-alg`, `ResolveSchedulerAlg`, plumbing |
| `internal/cli/server_cmd_test.go` | flag exposure + rejection tests |
| `internal/sandbox/runtime/devices.go` (new; QC-009/QC-018) | `NormalizeAllocatedDevices`, `HostDeviceVisibilityEnv`, `ApplyHostDeviceVisibility` |
| `internal/sandbox/runtime/devices_test.go` (new; QC-018) | ID validation, environment pinning and real-subprocess visibility tests |
| `internal/sandbox/runtime/{spec.go,host.go}` (QC-009/QC-018) | strict device args, gatekeeper visibility pinning |
| `internal/sandbox/runtime/{podman_test.go,host_test.go,podman_integration_test.go}` (QC-018) | invalid-assignment rejection, gatekeeper visibility, real-runtime CDI boundary |
| `internal/worker/runner/host_launcher.go` (+ test) (QC-018) | host harness subprocess visibility pinning |
| `internal/actor/node/{actor.go,types.go}` (QC-017) | actor-owned claim-release-retry reminder + sweep |
| `internal/actor/merge/{actor.go,types.go}` (QC-016/QC-017) | dispatch-ownership fix, claim-release-retry reminder + sweep |
| `specs/066-registry-multidim-scheduler-and-drain/**` | this artifact set |

## Delivery Order

1. Artifacts (this directory).
2. RED tests for stories 1–7 (registry), 8 (node), 9 (merge), 10 (CLI).
3. GREEN: `types.go` → `scheduler.go` → `actor.go` → node/merge → CLI.
4. Gates: `gofmt -l .`, `go vet ./...`, `go test ./... -count=1`; record output below.

## Complexity Tracking

| Deviation | Rationale |
|-----------|-----------|
| `Options.SchedulerAlg` zero value falls back to `spread`; only the CLI default is `binpack` | The blueprint fixes the CLI default (`binpack`); it is silent about direct `registry.Options` constructors. Pre-slice registry tests pin least-loaded selection; `spread` keeps that ordering for equal-capacity homogeneous workers while the product default stays `binpack`. Documented in `research.md`. |
| Anonymous/unknown strategies defensively fall back to the default instead of erroring in the actor | `ClaimSlot` must stay total; the CLI is the validating boundary (FR-017). Naming an invalid algorithm through `Options` degrades to the default and is covered by a test. |
| Required merge test lives in `internal/actor/merge/merge_test.go` (not `actor_test.go`) | `internal/actor/merge/actor_test.go` does not exist; the package's tests live in `merge_test.go`. Additive test only. |
| `TestRegistryCapacityWireNames` is extended rather than re-declared | The name already exists in `registry_test.go`; a second function with the same name would not compile. |
| Queue `Reason` uses the prompt's machine-parseable funnel string (`queued: no fit (dim=n ...)`) rather than the blueprint illustration | Operators/UI can parse counters; the blueprint's example is illustrative, not a frozen wire contract. Host-sandbox denials keep the legacy `host sandbox` phrase so pre-slice messages still match. |
| Node demand is taken from `spec.Sandboxes[spec.Worker.Sandbox]` | That is the sandbox the node actually dispatches with; all other sandbox blocks are planning-time only for this node. Aggregation itself happens in node/merge callers (registry never imports `sandboxspec`). |
| Anti-starvation test releases the granted head lease before expecting newcomers to place | A granted head holds all four GPUs; no other interpretation can place newcomers until that lease is released. |
| GPU counts for scoring use healthy instances only and devices used by leases are derived from `SlotLease.DeviceIDs` | Single source of truth; no mirrored counters that can drift. |
| **QC-001/QC-002 (allowlist expansion)**: new `internal/sandbox/spec/demand.go` and the node/merge dispatch-payload edits | The blueprint fixes the *demand* semantics (§3.1: each main dimension resolves to its explicit value **or** the floor **before** explicit nesting is added) but does not say where the `SandboxConfig` → scheduler-demand conversion lives. Keeping one copy per caller (node + merge) reproduced the floor bug twice and let the two dispatch surfaces drift. Extracting the mapper into `internal/sandbox/spec` (the package that owns `SandboxConfig`) and calling it from both actors is the minimal shared home; the registry stays free of `sandboxspec`. |
| **QC-009 (allowlist expansion)**: `internal/worker/daemon/daemon.go` `AllocatedDevices` fields | The blueprint requires the scheduler to *select* devices and echo them on `SlotLease`/`ClaimSlotResp`; runtime NVIDIA CDI injection and host CUDA visibility assignment are slice 065's frozen deliverable and are **not** re-implemented here. The QC-mandated minimal repair is the handoff: capture the granted `DeviceIDs` into node/merge lease bookkeeping and surface them as `AllocatedDevices` on the worker/merge dispatch payloads, so a grant is no longer a dead end. |
| **QC-006**: advertised `retry_after` is `25s` (`DefaultClaimRetryInterval` = `DefaultPendingClaimTTL` 30s − `DefaultDrainRenewalMargin` 5s) | The blueprint's "expire after 30s without a retry" is preserved as the *expiry* contract; the node/merge reminder is scheduled strictly inside that window so a renewal always lands before expiry and ordinary reminder jitter cannot erase FIFO age. Expiry (`>= 30s`) and queue pruning (`> 30s`) are unchanged. |
| **QC-004 (round 2)**: drain-target ranking is *static affinity first*, then `ScoreCandidate`, then `ProcessID` | Blueprint 066 §3.2 freezes "按最高静态亲和度挑定": the highest-static-affinity feasible target must always win. Ranking by the additive `affinityBonus` (0.01 × Σ`Affinity.Score`) let `ScoreCandidate`'s `GPUSoftAvoidancePenalty` of 0.5 outvote a weight-100 affinity, reserving a lower-affinity worker. Affinity is therefore the primary key only for drain-target choice; ordinary placement keeps binpack/spread ordering, because the blueprint's rule is about the protected head, not about admission. |
| **QC-007 (round 2, allowlist expansion)**: `internal/actor/node/{actor.go,types.go}` and `internal/actor/merge/{actor.go,types.go}` gain durable pending-release bookkeeping (`PendingReleaseKeys`) | FR-019 cannot be met by a fire-and-forget release: a transient registry write failure would leave a cancelled head denying capacity until the pending TTL, and the local cancellation is already persisted. Retrying immediately (3 attempts) and retaining the key in actor state on failure converts an unbounded leak into a one-sweep delay. The second half of the finding — a cancellation that lands while `ClaimSlot` is in flight — is repaired at the post-claim re-check: node `enterQueuedSlot` releases the just-created key on *every* cancellation-shaped early return (epoch fenced, `ManualPaused`, paused, terminal), and merge's failed-claim branch releases it when the ticket is no longer queued. |
| **QC-009 (round 2, allowlist expansion)**: `internal/sandbox/runtime/{spec.go,podman.go}`, `internal/worker/runner/{types.go,node_container.go,merge_primitive.go,worker_runner.go}` and their tests | QC upheld twice that a daemon payload field with no production consumer does not hand the grant to the runtime. The remaining 066-reachable half is the transport of the *assigned* device IDs down to the container arg builder: `BuildRunArgs` now emits one `--device nvidia.com/gpu=<id>` per assigned ID and **fails loudly** when a workload requests devices but was assigned none (or fewer than requested), so an unenforced grant can never silently run without its devices. NVIDIA CDI enablement and host CUDA visibility assignment remain slice 065's frozen deliverable and are deliberately not re-implemented here. |
| **QC-013**: merge consumes the registry's `RetryAfter` hint through `mergeSlotRetryDelay`, clamped to `[1s, DefaultClaimRetryInterval]` | Node and merge must not disagree about the renewal-inside-TTL contract QC-006 established. Clamping (rather than erroring) keeps the actor total while guaranteeing the cadence can never exceed the pending TTL; the configured interval is only a fallback for a registry that advertises nothing. |
| **QC-014**: `reconcileDrain` keeps a still-feasible reservation instead of clearing it when another target scores higher | Blueprint §3.2's anti-starvation guarantee is an invariant, not a preference: dropping the reservation between "a better target appeared" and "the head is retried" opens exactly the unprotected window a newcomer can exploit. The reservation is now kept while its target remains healthy and can host the head, and retargeted atomically inside `reconcileDrain` (before `ClaimSlot` ranks any newcomer) when it cannot. |
| **QC-015**: `leaseUsage` resolves absent lease demand through the same accounting floors | A pre-066 lease has no demand fields and decodes as zero, so summing it charged nothing and the funnel admitted work onto physically occupied capacity. Floors apply only when a dimension is absent, so live leases with explicit demand are unaffected; no schema version bump is needed. |
| **QC-003**: drain eligibility is the oldest **satisfiable** pending claim, not the oldest pending claim | Blueprint §3.2 says the head of the satisfiable subset. A permanently unsatisfiable oldest entry must not monopolise the reservation; it still occupies its FIFO queue position until its TTL, but reservations are granted to the oldest claim some single healthy worker can host on empty capacity. |
| **QC-009 (round 3, allowlist expansion)**: `internal/sandbox/runtime/devices.go` (new), `internal/sandbox/runtime/{spec.go,host.go}`, `internal/worker/runner/host_launcher.go` (+ tests) | QC upheld three times that "the selected devices are never passed to the worker **or enforced by the runtime**". The first half was already repaired (claim → actor → daemon → runner → container spec → `BuildRunArgs`); the second half is the *enforcement* hole in the tree: `deviceRunArgs` accepted any non-empty trimmed string, and no host execution path pinned `CUDA_VISIBLE_DEVICES`, so an assigned host lease could still see every node GPU and a malformed CDI ID was passed straight through. The repair stays strictly at slice 066's boundary: **validation** of the assignment (charset/uniqueness/blank → loud failure) and **lease-scoped host visibility** (pin assigned IDs, mask accelerators for CPU-only). CDI enablement, driver/toolkit negotiation and physical isolation are still slice 065's frozen deliverable and are not re-implemented; where 065 must supply a CDI spec we fail loudly instead of silently degrading. `HostEngine.Exec` has no device context and is deliberately left unpinned rather than invented. |
| **QC-016**: the `!stillQueued` branch releases the cancelled ticket's claim and continues, but no longer clears `a.dispatching` | `dispatching` is the *only* re-entrancy guard for `tryDispatchNext`; clearing it mid-loop let an enqueue/cancel/reminder start a second loop that requests the same idempotent merge lease key (`merge/<actor>/<request>/a<n>`) and then hits the `InFlight` branch and releases the lease the winning loop is using. Ownership is now held until the single deferred release, which is the minimal correct invariant. |
| **QC-017 (allowlist expansion)**: `internal/actor/node/{actor.go,types.go}`, `internal/actor/merge/{actor.go,types.go}` gain a dedicated claim-release-retry reminder | The 3-attempt in-call retry from QC-007 only proves retry-within-the-call; while the actor is cancelled and idle there was **no driver** for a retained key — node's `PauseNode` unregisters the slot reminder and the slot reminder branch holds on a paused node, and merge's queues branch returns when the queue is empty. A separately named reminder (2 s due + period, far inside the 30 s pending TTL) armed from `retainPendingRelease` and disarmed when the retained set empties is the smallest mechanism that satisfies FR-019 without inventing a background goroutine inside the actor. |

## Verification Gate Output

```
$ gofmt -l .
(no output)

$ go vet ./...
(no output)

$ go test ./internal/actor/registry/... ./internal/actor/node/... ./internal/actor/merge/... ./internal/sandbox/spec/... -count=1
ok  	github.com/lonegunmanb/sofa/internal/actor/registry	0.023s
ok  	github.com/lonegunmanb/sofa/internal/actor/node	0.028s
ok  	github.com/lonegunmanb/sofa/internal/actor/merge	0.013s
ok  	github.com/lonegunmanb/sofa/internal/sandbox/spec	0.029s

$ go test ./internal/cli/ -count=1
ok  	github.com/lonegunmanb/sofa/internal/cli	10.420s

$ go test ./... -count=1
(exit code 0, no FAIL lines)

$ go test ./... -count=1   # after the QC round 2 repairs
ok  	... (55 packages, exit code 0, no FAIL lines)
```

## QC Round 3 Repair Evidence

Round 3 opened with four accepted blockers (QC-009 third uphold, QC-016, QC-017, QC-018). Every
repair is again driven by a test confirmed RED by reverting the production change:

| QC | Test | RED evidence (repair temporarily reverted) |
|----|------|--------------------------------------------|
| QC-009/QC-018 | `TestNormalizeAllocatedDevicesRejectsInvalidAssignments`, `TestBuildRunArgsRejectsInvalidDeviceAssignments`, `TestHostDeviceVisibilityEnvPinsAssignment`, `TestApplyHostDeviceVisibilityOverridesInheritedValue`, `TestHostEngineRunGatekeepersPinAllocatedDeviceVisibility`, `TestHostHarnessEnvPinsAllocatedDevices`, `TestHostDeviceVisibilityInSubprocessEnvironment` | trim-only validation forwards `GPU-1 --privileged`, `../../etc`, `GPU 1` and duplicated IDs to the runtime; the gatekeeper and host-harness subprocesses inherit `CUDA_VISIBLE_DEVICES=0,1,2,3` instead of the granted `GPU-111,MIG-222` (and CPU-only work keeps seeing every accelerator) |
| QC-016 | `TestMergeDispatchOwnershipHeldAcrossCancelledClaim` | with the mid-loop `dispatching = false`, the re-entered loop commits the second ticket and the outer `!stillQueued` release deletes the winner's lease (`active leases: map[]`) |
| QC-017 | `TestNodeActorIdleCancelledNodeReleasesRetainedClaim`, `TestMergeIdleCancelledQueueReleasesRetainedClaim` | all 8 immediate release attempts fail, the actor is left idle, and the retained key + its drain reservation survive to the pending TTL because nothing arms a sweep |
| QC-018 | `TestPodmanIntegrationAssignedDeviceReachesRuntime` (`//go:build integration`, podman-gated) | runtime rejects the exact granted CDI reference instead of silently substituting a device set |

## QC Round 2 Repair Evidence

Round 2 opened with three upheld blockers (QC-004, QC-007, QC-009) plus three new ones (QC-013,
QC-014, QC-015). Every repair is again driven by a test confirmed RED by reverting the production
change:

| QC | Test | RED evidence (repair temporarily reverted) |
|----|------|--------------------------------------------|
| QC-004 | `TestSchedulerDrainTargetPrefersHighestStaticAffinity`, `TestSchedulerDrainTargetPrefersAffinityOverGPUAvoidancePenalty` | affinity-as-tiebreaker reserves the CPU-only target even though the GPU target carries a weight-100 affinity |
| QC-007 | `TestNodeActor_PauseRetriesQueuedClaimReleaseAfterTransientRegistryFailure`, `TestNodeActor_RetainsAndFlushesQueuedClaimRelease`, `TestNodeActor_PauseDuringInFlightClaimReleasesLatePendingClaim` (planned + immediate), `TestMergeCancelByRunRetriesQueuedTicketClaimRelease`, `TestMergeRetainsAndFlushesQueuedTicketClaimRelease`, `TestMergeCancelDuringInFlightClaimReleasesLatePendingClaim` | `"[...]" should have 2 item(s), but has 1` (no retry); retained-key assertion empty (no durability); `"[]" should have 1 item(s), but has 0` (late claim leaked); merge registry end state leaves `merge/<actor>/<request>/a1` pending |
| QC-009 | `TestBuildRunArgsInjectsOnlyAssignedDevices`, `TestNodeContainerSpecForCarriesAssignedDevices`, `TestMergeCandidateForwardsAssignedDevicesToGatekeepers`, `TestDaemonForwardsAssignedDevicesToExecutors` (+ the round-1 dispatch-payload tests) | `deviceRunArgs` returning `nil, nil` drops every `--device` flag while the container still starts |
| QC-013 | `TestMergeUsesRegistryRetryHintForPendingClaim` | `expected: 25s actual: 50ms` (the local cadence ignored `retry_after`) |
| QC-014 | `TestSchedulerDrainSurvivesNewlyPreferredTarget` | clearing on a newly preferred target lets the newcomer be granted on the reserved worker (`Granted:true ... ProcessID:aaa-node`) and leaves `ActiveDrain` nil |
| QC-015 | `TestSchedulerLegacyLeasesChargeAccountingFloors` | `a floored legacy ledger must not admit a third claim: &{Granted:true ... MilliCPU:500}` |

## QC Round 1 Repair Evidence

Every QC repair was driven by a test that was confirmed RED without the production change (by
temporarily reverting the repair) and GREEN with it:

| QC | Test | RED evidence |
|----|------|--------------|
| QC-001 | `TestSchedulerDemandForNestingOnlyAddsToFloor`, `TestSchedulerDemandForPartiallyOmittedMainDimensions`, `TestStartOrResumeChargesNestingOnlyDemandOnTopOfFloor`, `TestMergeClaimChargesNestingOnlyDemandOnTopOfFloor` | with the floor applied to the total: `expected: 5GiB actual: 4GiB`, `expected: 2500 actual: 2000` |
| QC-002 | same shared mapper used by both callers | (structural; covered by QC-001 tests on both surfaces) |
| QC-003 | `TestSchedulerDrainFollowsOldestSatisfiableClaim` | impossible 8-GPU head owns the reservation |
| QC-004 | `TestSchedulerDrainTargetPrefersHighestStaticAffinity` | `aaa-node` reserved over `zzz-node` |
| QC-005 | `TestSchedulerSweepSuspectTransitionClearsDrain`, `TestSchedulerSameKeyRetryRebuildsReservationFromCurrentDemand` | stale reservation survives reminder-driven SUSPECT / demand growth |
| QC-006 | `TestSchedulerRetryCadenceRenewsReservationInsideTTL` | newcomer consumes the head's capacity in the 30 s boundary window |
| QC-007 | `TestNodeActor_PauseReleasesQueuedRegistryClaim`, `TestMergeCancelByRunReleasesQueuedTicketClaim` | `"[]" should have 1 item(s), but has 0` |
| QC-008 | `TestSchedulerPruneOnlySweepAndRestoreArePersisted` | idle prune discarded on reload |
| QC-009 | `TestStartOrResumeForwardsGrantedDevicesToWorker`, `TestMergeDispatchForwardsGrantedDevicesToWorker` | `-([]string) ["GPU-1","GPU-3"] +([]string) <nil>` |
| QC-010 | `TestSchedulerBinPackKeepsCPUOnlyWorkloadsOffIdleGPUWorkers`, `TestSchedulerBinPackAndSpreadPickDifferentWorkers` | idle 4-GPU worker receives CPU-only work |
| QC-011 | `TestSchedulerFunnelCountsFirstFailureOncePerWorker`, `TestSchedulerRetriedPendingClaimKeepsFIFOPosition` | reordered funnel / double counting undetected; retry loses FIFO position |
