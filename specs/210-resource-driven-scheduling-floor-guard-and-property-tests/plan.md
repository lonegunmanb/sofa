# Implementation Plan: Slice 210

## Constitution Check

- **Spec-first**: `spec.md`, `plan.md`, and `tasks.md` are authored before any
  production code change.
- **Strict TDD**: failing tests for the floor normalization, 256 guard,
  fallback capacity decoupling, and randomized property invariants are added
  and observed red before implementing production changes.
- **Pure core**: `nib/actor/registry/domain` stays free of I/O, clocks,
  concurrency, and random sources; the property test uses a local
  deterministic PRNG rather than `math/rand` so `hookspurity` stays clean.
- **No test backdoors**: all behavior is exercised through real domain
  transitions and existing production constants; no environment or fake-GPU
  branches are added.
- **Complexity gates**: every production function stays within
  `funlen <= 80` and `gocognit <= 30` with no new `//nolint` directives.
- **Single-slice isolation**: only `nib/sched/**`,
  `nib/actor/registry/**`, `nib/actor/gen/registry/**` (hand-written
  `logic.go` projection normalization and affected scheduler tests; never
  `*.gen.go`), `cmd/nib/**` scheduler flag handling, and
  `specs/210-*/**` are modified.
- **TLA+ integrity**: `contracts/actors/**`, generated `*.gen.go`, and
  `verification/tla/generated/proofs.lock.json` are not edited;
  `DefaultSafetyMaxLeases = 256` is compatible with the existing positive
  `WorkerMaxSlots` abstraction.

## Architecture and Design

### 1. Billing floor and normalization (`nib/sched/units.go`)

- Change the existing shared floor constants to the Slice 210 billing floor:
  - `DefaultFloorMilliCPU int64 = 50` (50m CPU)
  - `DefaultFloorMemoryBytes int64 = 64 * 1024 * 1024` (64 MiB)
- Add a pure `ApplyBillingFloor(milliCPU int64, memoryBytes uint64) (int64, uint64)`
  that independently raises each dimension to its floor when the request is
  negative, zero, or below the floor, leaving explicit values above the floor
  untouched.
- Update `nib/sched/units_test.go` to pin the new floor values and table-test
  zero, negative, tiny, boundary, and above-floor normalization.

### 2. Registry scheduler guard and fallback decoupling (`nib/actor/registry/domain/scheduler.go`)

- Define:
  - `DefaultSafetyMaxLeases = 256`
  - `DefaultFallbackCapacityUnits = 10`
- `effectiveMaxConcurrency(proc)`:
  - non-positive `proc.MaxConcurrency` resolves to `DefaultSafetyMaxLeases`;
  - positive values above `DefaultSafetyMaxLeases` clamp to the safety guard.
- `processCapacity(proc)`:
  - use reported `AllocatableMilliCPU` / `AllocatableMemoryBytes` when
    positive;
  - for a missing dimension, charge
    `DefaultFallbackCapacityUnits * billing floor` for that dimension only;
  - never multiply fallback capacity by `proc.MaxConcurrency` or
    `DefaultSafetyMaxLeases`.
- `resolveDemand` delegates to `wontonsched.ApplyBillingFloor`.
- `hostsClaimOnEmpty` no longer rejects `MaxConcurrency <= 0`; resource-driven
  workers are valid drain targets as long as the claim fits on empty
  capacity. `drainBlocks` already uses `effectiveMaxConcurrency`.
- `Register` normalizes non-positive `MaxConcurrency` to
  `DefaultSafetyMaxLeases` (256) and clamps larger explicit values to 256 so
  the persisted record, lease cap, and TLA `WorkerMaxSlots` projection stay
  aligned.
- Mirror the same floor/guard/fallback semantics in the hand-written
  `nib/actor/registry/scheduler.go` and `validateRegisterProcess` so the
  legacy actor does not diverge from the generated domain actor.

### 3. `nib worker` flag default (`cmd/nib/worker_cmd.go`)

- Change the `--max-concurrency` flag default from
  `registry.DefaultWorkerMaxConcurrency` (10) to `0` with help text describing
  the resource-driven default and 256 safety guard.
- In `buildWorkerCapacity`, resolve a non-positive configured value to
  `registry.DefaultSafetyMaxLeases` (256) through `registry.EffectiveMaxConcurrency`
  and clamp explicit values
  above 256 to 256 before constructing `worker.Capacity`. This prevents
  `nib/worker.NewTaskWorker` from silently rewriting `0` back to 10 and keeps
  the registration request positive for the generated actor's readiness
  projection.
- Normalize `req.MaxConcurrency` in `nib/actor/gen/registry/logic.go` before
  delegating to the domain so the generated control projection also records
  the bounded positive `WorkerMaxSlots` value for direct API registrations.

### 4. Property test (`nib/actor/registry/domain/scheduler_prop_test.go`)

- Build a deterministic `propPRNG` (splitmix64, no `math/rand`)
  and a simulation harness over a fresh `domain.State` with:
  - a mixed worker pool (explicit capacity, zero-capacity fallback worker,
    high-capacity resource-driven worker that can reach the 256 guard,
    heterogeneous executors, GPUs, arch, taints, host-sandbox capability);
  - operation mix covering `Register` refresh, `Claim` (new, pending retry,
    active retry, closed retry, `NoQueue`, zero/tiny/floor/above-floor/large
    demand, GPUs, tolerations, executors), `Release` (lease ID, lease key,
    pending key, closed key), `Heartbeat` GPU health toggles, `UpdateTaints`,
    and `Reconcile`.
- Capture the pre-claim lease ID set and verify worker capability, taints,
  architecture, host-sandbox, healthy device count, and demand floor
  enforcement immediately on every fresh grant.
- Assert all five invariants after every operation via a dedicated
  `assertSchedulerInvariants` helper (independent arithmetic, not reusing
  `resolveDemand`/`leaseUsage` for expected values).
- Run four seeds x 3,000 steps (12,000 randomized operations) and periodically
  drain all leases/queued claims with production `Release` calls to assert
  exact zero drift (`Leases`, `PendingQueue`, `ActiveDrain`, `ActiveSlots`,
  CPU/RAM usage, and allocated devices all zero).
- Add deterministic subtests under `TestSchedulerProperty`:
  - `safety-lease-guard`: 300 tiny claims on a huge resource-driven worker
    grant exactly 256 leases and queue the rest; release all and assert zero.
  - `fallback-capacity-decoupling`: zero-hardware workers get 10 floor units
    regardless of `MaxConcurrency` (0, 2, 256, 1000), never 256 units.
  - `billing-floor`: zero, negative, tiny, exact-floor, and above-floor
    demands normalize as specified and persist on lease/response.
  - `saturated-queue`: fill worker capacity, verify additional claims queue
    with pending demand, release reservations and leases, verify zero drift.

## Test Plan (Red → Green → Refactor)

1. **Red**:
   - Update `nib/sched/units_test.go` for 50m/64MiB floors and fill
     `TestSchedulerProperty` with the safety guard, fallback decoupling,
     billing floor, saturated queue, and randomized invariant checks. Run the
     targeted tests and confirm they fail against the current 500m/1GiB floor,
     10-slot zero default, and max-concurrency-multiplied fallback capacity.
2. **Green**:
   - Implement `ApplyBillingFloor` and new constants in `nib/sched/units.go`.
   - Implement constants, billing floor resolution, effective concurrency
     guard, and decoupled fallback capacity in
     `nib/actor/registry/domain/scheduler.go` (and mirror in
     `nib/actor/registry/scheduler.go`, `nib/actor/registry/domain/logic.go`,
     and `nib/actor/registry/actor.go`).
   - Change `cmd/nib/worker_cmd.go` flag default and capacity resolution.
3. **Refactor**:
   - Keep helpers small and pure; remove duplication where safe without
     violating `funlen`/`gocognit`.
   - Run `gofmt`, `gopls check`, `go vet`, `hookspurity`, focused tests, and
     the full quality gate.

## Complexity Tracking

All production changes are small constant/helper updates in existing
functions below the complexity thresholds. No production function is expected
to approach `funlen > 80` or `gocognit > 30`; no `//nolint` directives are
added. Property test helpers stay short and focused, with invariant checking
split by dimension.
