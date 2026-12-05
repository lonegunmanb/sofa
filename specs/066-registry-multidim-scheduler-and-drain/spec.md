# Spec: 066 Registry Multi-Dimensional Scheduler and Drain

Feature: `066-registry-multidim-scheduler-and-drain`
Blueprint: `docs/stage6/066-registry-multidim-scheduler-and-drain.md` (frozen; wins every conflict)

## Why

`internal/actor/registry` still places leases one-dimensionally (`ActiveSlots < MaxConcurrency`
then least-loaded). Slice `065` already taught `ProcessRecord` about CPU, memory, labels and GPU
inventory, so the registry now has enough information to make real placement decisions. Without
multi-dimensional placement a 16 GiB node can be handed five 8 GiB tasks and a GPU-heavy request
can be queued behind CPU-only work forever.

## User Scenarios

1. **Multi-dimensional placement.** As a scheduler I want a claim to be admitted only when CPU,
   memory, devices, architecture, labels and host capability all fit on the selected worker, so a
   cluster never over-commits a scarce dimension.
2. **Explainable rejection.** As an operator I want a queued claim to tell me *which* dimension
   rejected every healthy worker, so I can size workers or relax constraints without reading logs.
3. **Head-of-line drain (anti-starvation).** As an operator I want a large request that no worker
   can satisfy *today* (but can satisfy once running work finishes) to reserve exactly one worker,
   so newcomers cannot keep nibbling the capacity the large request is waiting for.
4. **Bounded dead-record retention.** As an operator I want DEAD worker records retained just long
   enough for a late heartbeat to be fenced, and evicted afterwards, so the registry map cannot
   grow without bound.
5. **Operator-selected strategy.** As an operator I want `sofa server --scheduler-alg binpack|spread`
   to choose the placement preference and reject typos.

## Functional Requirements

- **FR-001** `ClaimSlotReq` accepts an additive, backward-compatible demand vector: `RunID`,
  `NodeAddr`, `MilliCPU`, `MemoryBytes`, `RequestedDevices`, `Constraints`, `Affinities`. Existing
  fields keep their names and meanings.
- **FR-002** `SlotLease` records the granted `RunID`, `NodeAddr`, `MilliCPU`, `MemoryBytes` and
  `DeviceIDs`; per-process usage is derived by summing active leases (no duplicated counters).
- **FR-003** A missing/zero CPU or memory demand falls back to `wontonsched.ParseMilliCPU` /
  `ParseMemoryBytes` of the sandbox resources, then to `DefaultFloorMilliCPU` (500m) /
  `DefaultFloorMemoryBytes` (1 GiB). Both callers derive the aggregate through the single shared
  `sandboxspec.SchedulerDemandFor` mapper, which resolves **each main dimension to its explicit
  value or the floor first** and only then adds explicitly declared container-nesting resources.
  A nesting-only declaration is therefore charged `2500m`/`5 GiB`, and an omitted main dimension
  never loses its floor.
- **FR-004** A worker that reports `AllocatableMilliCPU == 0` / `AllocatableMemoryBytes == 0` is
  schedulable using virtual capacity `MaxConcurrency * floor`, so legacy and stub workers keep
  working with no persisted-state version bump.
- **FR-005** Placement evaluates exactly six ordered dimensions and counts the first failure per
  candidate: `unhealthy_or_dead`, `host_disabled`, `constraint`, `cpu_memory`, `device`,
  `active_drain`. The slot safety cap (`ActiveSlots >= MaxConcurrency`) is folded into
  `cpu_memory`.
- **FR-006** Hard constraints (`RequiredArch` and every `wontonsched.Constraint`) are evaluated with
  wontonsched primitives; affinities are soft bonuses/penalties and never rejections.
- **FR-007** Devices are assigned all-or-nothing per request with `wontonsched.DeviceAccounter`;
  the exact assigned device IDs are stored on the lease.
- **FR-008** Surviving candidates are ranked by `wontonsched.ScoreCandidate` using the configured
  `ScoringStrategy`, plus affinity bonuses, with deterministic ties by process ID.
- **FR-009** A failed claim is queued (`Granted=false`, `Pending=true`,
  `RetryAfter=DefaultClaimRetryInterval` (25 s, strictly inside the 30 s pending TTL so renewal
  lands before expiry),
  `Rejections`, `PendingQueueLen`, compact funnel `Reason`) and never busy-spins.
- **FR-010** The pending queue is FIFO by `(RequestedAt, LeaseKey)`; re-claiming an existing
  `LeaseKey` replaces its entry in place (idempotent) and refreshes `LastAttemptAt`/`Attempts`.
- **FR-011** If the oldest **satisfiable** pending claim cannot be placed now but some single
  worker could satisfy it once its leases release, exactly one `DrainReservation` is created for
  that claim. A permanently unsatisfiable older entry keeps its FIFO queue position until its TTL
  but never owns the reservation, so a later blocked-but-satisfiable claim still acquires one.
  Later queued claims may not create reservations.
- **FR-012** A drain reservation admits a newcomer only when the head still fits after the
  newcomer's simulated admission; the head itself bypasses its own reservation.
- **FR-013** A reservation for a request no single worker can ever satisfy is never created; the
  claim stays queued and reports the failing dimension.
- **FR-014** Reservations clear atomically when the head is granted, expires
  (`DefaultPendingClaimTTL`), exceeds `DefaultDrainReservationTTL`, its target becomes
  `SUSPECT`/`DEAD`/unregistered, no registered worker fits the *revised* demand of a retried
  claim, or the queued claim is cancelled through `ReleaseSlot`. The reservation is rebuilt in full
  from the current queue entry on every retry (never a partial `ReservedAt` refresh), and the
  liveness sweep clears it on **every** transition that leaves `HEALTHY`, so a successful probe
  that restores `HEALTHY` cannot revive it.
- **FR-015** `ListProcessesResp` exposes `pending_queue` and `active_drain` (optional) for slice
  `067`.
- **FR-016** DEAD transitions record `DeadAt`; DEAD records older than `DeadRecordRetention` are
  evicted and at most `MaxDeadRecords` newest DEAD records are retained on registration, restore
  and every liveness sweep. A just-dead worker is never evicted in the same sweep and still answers
  `Heartbeat` with `Status=DEAD` and `FenceRequired=true`.
- **FR-017** `sofa server --scheduler-alg` defaults to `binpack`, accepts only `binpack`/`spread`,
  and rejects anything else with an error listing valid values.
- **FR-018** Drain target selection picks the feasible empty worker with the **highest static
  affinity** for the head (`Σ Affinity.Score`), with `wontonsched.ScoreCandidate` as the next key
  and deterministic process-ID ties after that. Affinity is the primary key so a GPU worker
  carrying a high affinity is never outvoted by `ScoreCandidate`'s GPU soft-avoidance penalty.
  Ordinary placement keeps its binpack/spread ordering; the rule only governs the protected head.
- **FR-019** A queued attempt owns a registry pending claim (a `LeaseKey` with no `LeaseID`).
  `NodeActor.PauseNode` (planned and immediate) and `MergeActor.CancelByRun` release that claim
  through `ReleaseSlot`, so a cancelled head stops denying capacity immediately instead of at TTL.
  The release is retried, and a key whose release still fails is retained in persisted actor state
  and retired by the next slot path rather than lost. When the cancellation lands while `ClaimSlot`
  is in flight, the pending claim the registry just created is released on the actor's
  cancellation-shaped exit (node: epoch fenced, manual pause, paused or terminal; merge: ticket no
  longer queued).
- **FR-020** The device IDs the scheduler granted (`ClaimSlotResp.DeviceIDs`) are captured into
  node/merge lease bookkeeping (`AllocatedDevices`), forwarded on the worker/merge dispatch
  payloads, carried into the sandbox runtime container spec, and emitted as one
  `--device nvidia.com/gpu=<id>` per assigned ID, so a GPU grant is never a dead end. A workload
  that requests devices but was assigned none (or fewer than requested) fails loudly instead of
  running without them. Enabling NVIDIA CDI and assigning host CUDA visibility remain slice `065`'s
  deliverable.
- **FR-022** Both dispatch callers schedule their slot retry from the registry's advertised
  `retry_after` when the claim is `Pending`, clamped to `[1s, DefaultClaimRetryInterval]`, falling
  back to the actor's configured interval only when the registry advertises nothing. The merge and
  node retry cadences can therefore never diverge or exceed the pending-claim TTL.
- **FR-023** A live reservation is never dropped merely because another worker now scores higher:
  it is kept while its target is still healthy and can host the head, and retargeted atomically
  inside the same reconcile that runs before any newcomer is ranked. Newcomers are only gated by
  the reservation's current target.
- **FR-024** Restored pre-066 leases carry no demand fields; each absent dimension is charged the
  same accounting floor a fresh claim gets (`DefaultFloorMilliCPU`/`DefaultFloorMemoryBytes`), so
  an upgraded control plane cannot over-commit a worker under the slot cap. Leases with explicit
  demand are charged exactly that. No persisted-state version bump is required.
- **FR-021** An otherwise idle liveness sweep that only prunes DEAD records is still persisted,
  and restored state is reconciled (pruned) on load so `ListProcesses` never exposes expired or
  over-cap records.
- **FR-025** (QC-009/QC-018) Device assignments are strict before they reach a runtime: every
  granted ID must be non-blank after trimming, must match `^[A-Za-z0-9_.:-]+$` (no whitespace,
  shell metacharacters, `--device` argument injection, or path separators), and must be unique.
  A malformed or duplicated assignment fails the run loudly on **both** the node and the merge
  dispatch path instead of being forwarded to the container runtime.
- **FR-026** (QC-009/QC-018) Host-executed work is lease-scoped in visibility: an assigned lease
  pins `CUDA_VISIBLE_DEVICES` to exactly the granted NVIDIA IDs (in allocation order, replacing any
  inherited value) on the gatekeeper and host-harness subprocess environments; a CPU-only lease
  explicitly masks accelerators (`CUDA_VISIBLE_DEVICES=` empty and `NVIDIA_VISIBLE_DEVICES=none`)
  and emits no `--device` args, so host work can never see the full node device set. CDI
  enablement, driver/toolkit negotiation, and physical device isolation remain slice `065`'s
  frozen deliverable.
- **FR-027** (QC-016) The merge dispatch loop holds dispatch ownership for its entire lifetime: a
  loop iteration that abandons a cancelled ticket releases that ticket's claim and continues, but
  never clears the `dispatching` guard mid-iteration, so no second loop can request the same
  idempotent merge lease key and release the lease a winning loop is actively using.
- **FR-028** (QC-017) An actor that stays cancelled/paused and idle still retires its retained
  pending-release keys: each actor owns a dedicated claim-release-retry reminder (independent of
  the slot reminder and of paused status) that flushes them with bounded 2 s cadence and disarms
  itself once the keys drain. A transient registry outage therefore delays the release by at most
  one sweep, well inside `DefaultPendingClaimTTL` (30 s), with no unrelated new work required.

## Acceptance Criteria

- `go test ./internal/actor/registry/... -count=1` covers: binpack saturation, floor/nesting
  demand, GPU binpack-vs-spread choice, anti-starvation drain end-to-end, unsatisfiable requests,
  drain clearing, constraint/arch/host rejections, wire names, dead-record retention, the
  oldest-satisfiable-head rule, affinity-weighted drain targets, reminder-driven SUSPECT clearing,
  reservation rebuild on demand growth, retry cadence inside the TTL, prune-only sweep
  persistence, idle-GPU binpack soft protection, ordered first-failure counting, idempotent FIFO
  retry, affinity-primary drain targets (including the GPU soft-avoidance case), reservation
  survival across a newly preferred target, and floored accounting for restored legacy leases.
- `go test ./internal/sandbox/spec/... -count=1` covers the shared demand mapper: nesting-only,
  partially omitted main dimensions, omitted nesting, empty config, and device/constraint/affinity
  operator defaults.
- `internal/actor/node`, `internal/actor/merge` propagate run/node identity and aggregated demand
  (including nesting-only and partially omitted cases), forward granted device IDs as
  `allocated_devices`, release a cancelled queued claim (retrying and retaining unconfirmed keys,
  and covering the cancel-then-claim race), and feed a `Pending` response into the queued-slot path
  with `RetryAfter` — the merge reminder's actual interval is asserted.
- `internal/sandbox/runtime` and `internal/worker/runner` carry the assigned device IDs into the
  container spec and emit exactly one `--device` flag per assigned ID, failing loudly when a
  requesting workload was assigned none or fewer, and additionally reject blank, malformed,
  argument-injecting or duplicated assignments before dispatch. Gatekeeper and host-harness
  subprocess environments see exactly the granted IDs (`CUDA_VISIBLE_DEVICES=<ids>`) for an
  assigned lease and an explicitly masked accelerator set (`CUDA_VISIBLE_DEVICES=` empty,
  `NVIDIA_VISIBLE_DEVICES=none`) for a CPU-only lease, asserted against real subprocess
  environments; a `//go:build integration` podman case covers the CDI runtime boundary when a
  runtime is available.
- `internal/actor/merge` holds dispatch ownership across a cancelled-ticket iteration
  (`TestMergeDispatchOwnershipHeldAcrossCancelledClaim` asserts the winner's lease stays active and
  only the cancelled key is released), and both actors retire retained claim releases while idle
  (`TestMergeIdleCancelledQueueReleasesRetainedClaim`,
  `TestNodeActorIdleCancelledNodeReleasesRetainedClaim` drive the dedicated sweep with a registry
  double that fails every immediate attempt, then recovers without unrelated new work).
- `internal/cli` exposes and validates `--scheduler-alg`.
- `gofmt -l .` empty, `go vet ./...` clean, `go test ./... -count=1` green.

## Non-Goals

- No control-plane DAG topology export or state cache (slice `076a`).
- No dashboard/UI work (`web/` untouched).
- No merge-branch/target-branch semantic changes (slice `056b` already froze those).
- No worker-side device probing or CDI enablement; NVIDIA CDI setup and host CUDA visibility
  assignment are slice `065`'s frozen deliverable, and slice `066` only guarantees the grant
  reaches the runtime layer as the container's device selection.
- No cross-worker preemption or lease migration: drain only gates *new* admissions.
- No persisted-state version bump: all new fields are additive and optional.
