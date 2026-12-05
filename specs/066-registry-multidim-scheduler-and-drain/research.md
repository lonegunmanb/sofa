# Research: 066 Registry Multi-Dimensional Scheduler and Drain

## R1. Which wontonsched primitive is reused where

| Need | Primitive | File |
|------|-----------|------|
| CPU parsing | `wontonsched.ParseMilliCPU` | `units.go` |
| Memory parsing | `wontonsched.ParseMemoryBytes` | `units.go` |
| Floors | `DefaultFloorMilliCPU` (500m), `DefaultFloorMemoryBytes` (1 GiB) | `units.go` |
| Fit check | `wontonsched.AllocsFit(allocatable, used, req)` | `scoring.go` |
| Candidate score | `wontonsched.ScoreCandidate(ResourceRequest, NodeCandidate, ScoringStrategy)` | `scoring.go` |
| Strategy enum | `ScoringBinPack`, `ScoringSpread` | `scoring.go` |
| GPU soft penalty | `GPUSoftAvoidancePenalty` inside `ScoreCandidate` | `scoring.go` |
| Device projection | `wontonsched.NewDeviceAccounter(groups, allocatedIDs).Assign(requests)` | `device_accounter.go` |
| Device naming | `NodeDeviceGroup.MatchesName` / `Satisfies` | `devices.go` |
| Hard constraints | `wontonsched.Constraint.Evaluate(attrs)` | `constraints.go` |
| Soft affinities | `wontonsched.Affinity.Matches/Score` | `constraints.go` |

No operator, regexp/version comparison, unit parser or scoring formula is re-implemented in the
registry.

## R2. Demand resolution and the virtual-capacity fallback

`ClaimSlotReq.MilliCPU`/`MemoryBytes` are the caller's aggregated demand. Both callers (node and
merge) derive it through the single shared mapper `sandboxspec.SchedulerDemandFor`
(`internal/sandbox/spec/demand.go`), which resolves **each main dimension to its explicit value or
the wontonsched floor first** and only then adds explicitly declared container-nesting resources.
An omitted nesting dimension never contributes another floor, and an omitted main dimension never
loses its floor. Blueprint 066 §3.1 therefore charges main-empty + nesting
`cpus = "2", memory = "4g"` as `2500m` / `5 GiB`.

The registry never imports `sandboxspec`; it only sees the numeric aggregate. It still applies the
floors defensively when an aggregate is missing:

- `MilliCPU <= 0` → `DefaultFloorMilliCPU`.
- `MemoryBytes == 0` → `DefaultFloorMemoryBytes`.

Worker capacity:

- `AllocatableMilliCPU == 0` → `MaxConcurrency * DefaultFloorMilliCPU`.
- `AllocatableMemoryBytes == 0` → `MaxConcurrency * DefaultFloorMemoryBytes`.
- `MaxConcurrency == 0` on a legacy record → `DefaultWorkerMaxConcurrency`.

This keeps every pre-`065`/stub worker schedulable, which is why no persisted-state version bump is
needed.

Aggregation deliberately does **not** live in the registry: the earlier per-caller
`AggregateMilliCPU`/`AggregateMemoryBytes` pair reproduced the floor bug twice (once per dispatch
surface) and could drift. One mapper in the package that owns `SandboxConfig` is the single source
of truth, and the registry stays a pure domain package.

## R3. Six-dimension funnel and where the slot cap lives

The blueprint freezes the funnel at six counters, so the pre-existing slot safety cap
(`ActiveSlots >= MaxConcurrency`) is evaluated as part of `cpu_memory` immediately after
`AllocsFit`. Ordering matters for explainability and is covered by tests:

`unhealthy_or_dead` → `host_disabled` → `constraint` → `cpu_memory` → `device` → `active_drain`.

Each candidate increments exactly one counter (its first failure). `PlacementRejections` is therefore
a partition of all registered processes for that attempt.

## R4. Derived usage instead of mirrored counters

Per-process usage is the sum of its active `SlotLease` rows:

- CPU = Σ `SlotLease.MilliCPU`
- memory = Σ `SlotLease.MemoryBytes`
- devices = concatenation of `SlotLease.DeviceIDs`

`ActiveSlots` remains the lease count (existing wire field). No second counter is persisted, so a
failed or replayed release cannot leave usage permanently skewed. Legacy leases (all new fields
zero) contribute zero usage: an in-flight pre-066 lease is therefore slightly optimistic after a
restart, which is the same trade-off the pre-066 registry already made for capacity fields.

## R5. Strategy default and validation

- CLI: `--scheduler-alg` defaults to `binpack` (blueprint §4.6), accepts exactly `binpack`,
  `spread`; anything else fails fast with the valid list.
- `registry.Options.SchedulerAlg` empty → `spread`. The blueprint only pins the CLI default; direct
  constructors (including pre-existing unit tests) relied on least-loaded ordering. `spread` on
  homogeneous workers reproduces that ordering exactly because virtual capacity makes utilisation
  proportional to `ActiveSlots/MaxConcurrency`.
- Unknown non-empty value → fall back to `spread` (never error from `ClaimSlot`, which must stay
  total). The CLI never forwards an unknown value.

## R6. Why the drain reservation is registry-internal

A reservation is scheduling state, not worker state: it constrains *future admissions* on one
worker and must be evaluated inside the same actor critical section as placement, otherwise two
concurrent claims could both consume the capacity the head is waiting for. Keeping it inside
`ProcessRegistryActor` state also means:

- it survives a Dapr actor reactivation with the rest of the registry state;
- clearing it (head granted/expired, target suspect/dead/gone) is atomic with the mutation that
  caused it;
- no cross-actor coordination, no new RPC, no worker daemon change.

## R7. Exact drain-admission test

For candidate `C` and reservation head `H`:

1. Require `C == H.TargetProcessID` and `H.LeaseKey != S.LeaseKey` (the head bypasses its own
   reservation).
2. Simulate admitting `S` on `C`: post-CPU = used+`S`, post-memory = used+`S`, post-devices =
   used ∪ `S.DeviceIDs`.
3. Require a free post-`S` slot (`ActiveSlots+1 < MaxConcurrency`).
4. Require `AllocsFit(C.capacity, post, H.demand)`.
5. Require `NewDeviceAccounter(C.Devices, postDevices).Assign(H.RequestedDevices)` to succeed.

If all hold, `S` is admitted even though `C` is reserved; otherwise `S` counts as `active_drain`.

Reservation creation is symmetric: `H` is recorded only when some single registered, healthy,
constraint/host-capable worker fits `H` on an **empty** node (ignoring current leases). That is the
"can ever satisfy" predicate, so an 8-GPU request on a 4-GPU cluster never reserves.

Target selection ranks every *feasible* empty worker by `ScoreCandidate` plus a small
`affinityBonus` (`0.01 × Σ Affinity.Score`, i.e. at most ±0.01 per affinity), so the blueprint's
"pick the highest static affinity" rule decides between otherwise-equal candidates while the
binpack/spread strategy still governs the primary ordering. Ties break deterministically by
`ProcessID`, never by map iteration order.

## R8. Reservation lifecycle

Created for the oldest **satisfiable** pending claim (the head of the satisfiable subset, per
blueprint §3.2) after a failed attempt, rebuilt in full from the current queue entry on every
retry, and cleared when:

- the head is granted (pending entry removed);
- `DefaultPendingClaimTTL` (30 s) passes without a retry (`LastAttemptAt`);
- `DefaultDrainReservationTTL` (30 s) passes since `ReservedAt`;
- the target process is missing, not `HEALTHY`, or unregistered;
- no registered worker fits the *current* demand any more (a retried claim may have grown);
- the queued claim is cancelled through `ReleaseSlot` (node pause / merge `CancelByRun`).

The reservation is a full rebuild, never a partial update: `ReservedAt` alone is not refreshed,
because a same-key retry can change the demand and the target. If no target fits the revised
demand the reservation is dropped rather than left stale.

Reconciliation runs at the start of every `ClaimSlot`, `ReleaseSlot`, `ReportSuspect`, `Heartbeat`
and reminder sweep, inside the existing mutex, so a wedged reservation cannot outlive one
interaction. The liveness sweep clears the reservation on **every** transition that leaves
`HEALTHY` (including the reminder-driven `HEALTHY → SUSPECT` path), so a successful probe that
restores `HEALTHY` cannot revive a reservation whose eligibility was never revalidated.

## R8b. Retry cadence versus expiry

The blueprint's "expire after 30 s without a retry" is preserved as the *expiry* contract, but the
advertised `retry_after` is deliberately shorter:

- `DefaultPendingClaimTTL = 30s` (expiry / queue pruning boundary, unchanged);
- `DefaultDrainRenewalMargin = 5s`;
- `DefaultClaimRetryInterval = DefaultPendingClaimTTL - DefaultDrainRenewalMargin = 25s`.

The node/merge reminder is scheduled at `retry_after`, i.e. strictly inside the 30 s window, so
renewal always lands before expiry and ordinary reminder jitter cannot erase the head's FIFO age.
Expiry still uses `>= 30s` and pruning `> 30s`, so no claim is renewed after it has already
expired.

## R8c. Cancelling a queued claim

A queued attempt owns a registry **pending claim** (a `LeaseKey` with no `LeaseID`), so pausing or
cancelling it must release that claim or the cancelled head keeps denying capacity until the pending
TTL expires. Both dispatch surfaces derive the key instead of persisting it:

- node: `"<run_id>/<node_addr>/e<epoch>"`, stored in `persistedNodeState.LeaseKey` while queued;
- merge: `"merge/<actor_id>/<request_id>/a<attempt+1>"` via `mergePendingLeaseKey`.

`NodeActor.PauseNode` (planned and immediate) and `MergeActor.CancelByRun` both release the derived
key through `ReleaseSlot`, which also re-selects the next drain-eligible head.

A fire-and-forget release is not enough, because the local cancellation is already persisted: the
release is retried (`releaseClaimAttempts` / `mergeReleaseClaimAttempts` = 3) and, when it still
fails, the key is retained in `PendingReleaseKeys` and retried at the start of every slot path
(`flushPendingReleases`). The mirror-image race — cancellation landing while `ClaimSlot` is in
flight — is repaired at the post-claim re-check, because the cancellation then released a key that
did not exist yet: node `enterQueuedSlot` releases the just-created key on every cancellation-shaped
early return, and merge's failed-claim branch releases it when `mergeTicketQueued` says the ticket is
gone.

## R8d. Device handoff

The registry scheduler selects device IDs and echoes them on `SlotLease.DeviceIDs` /
`ClaimSlotResp.DeviceIDs`. Slice 066's handoff obligation is that a grant is not a dead end: both
`NodeActor` and `MergeActor` capture the granted IDs into their lease bookkeeping
(`AllocatedDevices`) and forward them on the worker/merge dispatch payloads
(`StartNodeRequest.AllocatedDevices`, `RunMergeCandidateRequest.AllocatedDevices`), so the runtime
receives exactly the assigned devices. QC upheld that a payload field with no consumer is not a
handoff, so the IDs continue through `runner.NodeExecutionRequest`/`MergeCandidateRequest` into the
runtime container spec, where `BuildRunArgs` emits one `--device nvidia.com/gpu=<id>` per assigned
ID and refuses to start a workload that requested devices but was assigned none or fewer. NVIDIA CDI
enablement and host CUDA visibility assignment remain slice 065's frozen deliverable and are not
re-implemented here.

## R9. Bounded dead-record eviction

`ProcessRecord.DeadAt` is additive; for legacy records the sweep falls back to
`LastHeartbeatAt`. On every registration, state restore and liveness sweep:

1. delete DEAD records whose `deadSince` is older than `DeadRecordRetention` (24 h);
2. while more than `MaxDeadRecords` (32) DEAD records remain, delete the oldest by
   `(deadSince, ProcessID)`.

Because transition to DEAD stamps `DeadAt = now`, a worker marked dead in the current sweep is the
newest record and is never deleted by that same sweep; it still answers `Heartbeat` with
`Status=DEAD`, `FenceRequired=true` for 24 h (or until 32 newer dead workers appear).

Pruning runs **before** marking in the sweep, which preserves same-sweep fencing. `pruneDeadRecords`
reports whether it removed anything, and the sweep seeds its `changed` flag with that report, so an
otherwise idle prune-only sweep is still persisted instead of being silently discarded on the next
load. `loadState`/`ListProcesses` reconcile restored state (pruning expired/over-cap DEAD records)
and persist the reconciled snapshot, so a reopened actor never exposes records that should already
be gone.

## R10. Rejection reason format

`Reason = "queued: no fit (unhealthy_or_dead=a host_disabled=b constraint=c cpu_memory=d device=e active_drain=f)"`.
Unsatisfiable-in-principle claims are prefixed with `insufficient cluster capacity; `. A
host-sandbox denial additionally keeps the pre-slice phrase `host sandbox` so existing operator
runbooks and assertions keep matching.

## R11. Drain-target ranking: affinity is the primary key

Blueprint §3.2 freezes "按最高静态亲和度挑定" (choose by highest static affinity). The round-1
implementation added affinity as an *additive tiebreaker*: `affinityBonus = 0.01 × Σ Affinity.Score`
(capped at ±0.01 per affinity because `wontonsched.Affinity.Score` is ±`Weight/100` clamped to
±1), while `wontonsched.ScoreCandidate` applies `GPUSoftAvoidancePenalty = 0.5` to a GPU worker for a
CPU-only request. A feasible GPU target carrying a weight-100 affinity (+0.01) therefore still lost
to a feasible CPU-only target with no affinity (0.0), reserving the lower-affinity worker. The fix
makes the raw static-affinity sum the *primary* key (`staticAffinityScore`), then `ScoreCandidate`,
then `ProcessID`; `affinityBonus` now delegates to the same function so the two cannot drift. The
rule is scoped to drain-target choice — ordinary admission keeps its binpack/spread ordering,
because the blueprint's constraint is about the protected head, not about placement in general.

## R12. A reservation is an invariant, not a preference

Round 1's `reconcileDrain` cleared `ActiveDrain` whenever the head's ranked-preferred target differed
from the recorded one, and a replacement was only installed on an unsuccessful placement — leaving
an unprotected window in which a newcomer could take the newly available capacity. Blueprint §3.2's
anti-starvation guarantee cannot tolerate that window, so the reservation is now kept while its
target is still healthy and can host the head (`hostsClaimOnEmpty`) and retargeted atomically inside
`reconcileDrain` — which `ClaimSlot` runs before `rankCandidates` evaluates any newcomer. Because
`drainBlocks` only gates the reservation's target, the regression test confines the newcomer to the
reserved worker (`meta.pool` constraint) so a dropped reservation is observable rather than
harmlessly absorbed by a second free worker.

## R13. Legacy leases are charged the accounting floors

A pre-066 `SlotLease` has no `milli_cpu`/`memory_bytes` fields and decodes both as zero. Summing that
literally (`leaseUsage`) charged nothing, so the funnel's `AllocsFit` saw free capacity that was
physically occupied — a worker reporting `1000m`/2 GiB with a slot cap of 3 and two legacy leases
admitted a third default `500m`/1 GiB claim even though flooring the existing leases already
saturates both dimensions. Each absent dimension now resolves through the same `resolveDemand`
helper a fresh claim uses (`DefaultFloorMilliCPU` 500 / `DefaultFloorMemoryBytes` 1 GiB), applied in
one place so leases with explicit demand are charged exactly that. No version bump: the stored
schema is unchanged and the correction happens on read.

## R14. Registry-advertised retry cadence for both callers

`ClaimSlotResp.RetryAfter` is the registry's advice on when to retry a `Pending` claim
(`DefaultClaimRetryInterval` = 30 s TTL − 5 s renewal margin = 25 s). `NodeActor` already consumed
and clamped it, but `MergeActor` scheduled its own `slotRetryInterval` (1 s by default, and any
configured period ≥ 30 s would lose the pending claim and its FIFO age). `mergeSlotRetryDelay` now
mirrors the node policy: use `RetryAfter` when the claim is `Pending`, floor 1 s, ceiling
`DefaultClaimRetryInterval`, and fall back to the configured interval only when the registry
advertises nothing — so the two dispatch surfaces cannot disagree about the renewal-inside-TTL
contract.

## R15. Device assignments are validated before dispatch

QC upheld that the runtime must *enforce* the grant, not merely receive it. The enforcement gap in
the delivered tree had two halves.

The first is validation. `deviceRunArgs` originally accepted any non-empty trimmed string, so a
malformed CDI reference (or an injection payload such as `GPU-1 --privileged`) was forwarded verbatim
to the container runtime. The frozen 065 semantics are now enforced once, in
`NormalizeAllocatedDevices`: a granted ID must be non-blank after trimming, must match
`^[A-Za-z0-9_.:-]+$` (the character class real CDI device names use: vendor, class and name segments
joined by `.`/`:`/`-`/`_`), and must be unique within the assignment. Duplicates are rejected rather
than de-duplicated because a duplicated grant is a scheduler/ledger defect, and silently collapsing it
would hide the defect while changing the requested device count. The helper preserves allocation
order so the emitted flags are deterministic and match the ledger. Both node and merge paths reach it
through the same `BuildRunArgs` call, so neither dispatch surface can drift.

## R16. Host visibility is lease-scoped, and pins replace inherited values

The second half is host visibility. Host-launched work (gatekeepers via `RunGatekeepers` and the host
harness subprocess via `HostSessionLauncher`) inherited the daemon's environment, which on a GPU node
carries `CUDA_VISIBLE_DEVICES=0,1,2,3`; a lease assigned `GPU-111` therefore *selected* one device and
still saw all four. `HostDeviceVisibilityEnv` fixes the contract by deciding from the assignment
alone:

- assigned → `CUDA_VISIBLE_DEVICES=<ids in allocation order>`, so the workload sees exactly its grant;
- none → `CUDA_VISIBLE_DEVICES=` (empty, which CUDA/HIP read as "no devices") **and**
  `NVIDIA_VISIBLE_DEVICES=none`, which masks the driver-level view for toolkits that ignore the
  first variable.

`ApplyHostDeviceVisibility` appends those pins **last** and drops any inherited occurrence
case-insensitively, so the result is order-independent and cannot be re-overridden by the parent
environment (`os/exec` keeps the last duplicate). Pinning rather than "only unset when empty" is
deliberate: inheriting a superset is precisely the leak being repaired, and a CPU-only lease must
mask accelerators explicitly rather than rely on the variable being absent.

`HostEngine.Exec` has no device context on its call path and is left unpinned instead of inventing a
parameter no caller can supply; the two paths that do carry `AllocatedDevices` are pinned. CDI
enablement and driver negotiation stay slice 065's deliverable, and where a CDI spec is required but
unavailable the runtime fails loudly rather than degrading.

## R17. The retained-release sweep must be actor-owned

QC-017 observed that the 3-attempt in-call retry proved retry-within-the-call only: after those
attempts the actor retained the key and then nothing drove it, because every existing flush site is
reached from *new work*. Node's `PauseNode` unregisters the slot reminder before releasing, and the
slot-reminder branch itself holds on a paused node; merge's queue branch returns as soon as the queue
is empty. A cancelled idle actor therefore kept denying capacity until `DefaultPendingClaimTTL`.

The repair adds a separately named reminder per actor
(`node-claim-release-retry` / `merge-claim-release-retry`) armed from `retainPendingRelease` and
handled *before* the slot-name guard and the paused/queued holds in `ReminderCall`. Cadence is 2 s
(well inside the 30 s TTL, far longer than the immediate retry loop) and the reminder unregisters
itself once the retained set drains, so an actor with nothing to release is not left polling. The
alternative — a background goroutine or ticker inside the actor — was rejected because actors must
stay single-threaded over `ReminderCall` and a goroutine would need its own locking discipline.
