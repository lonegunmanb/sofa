# Feature Specification: Slice 210 — Pure Resource-Driven Scheduling, Billing Floor Guard, and Property Tests

## Summary

Upgrade the `nib` ProcessRegistry scheduler from fixed concurrency slots to
pure resource-driven scheduling while keeping a bounded system-handle guard.
Undeclared or tiny task demand is billed at a 50m CPU / 64 MiB minimum
explicit floor, `--max-concurrency` defaults to `0` (resource-driven), a
single-node hard guard of `DefaultSafetyMaxLeases = 256` prevents unbounded
leases, and fallback capacity for workers that do not report hardware
capacity is decoupled at `DefaultFallbackCapacityUnits = 10` so the 256 guard
is never multiplied into fallback CPU/RAM capacity. A deterministic property
test exercises 10,000+ mixed scheduler operations and proves accounting
invariants, hard filters, and zero resource drift after release.

## User Stories

### US1 — Resource-driven `nib worker` concurrency default

As a `nib` operator, I can run `nib worker` without passing
`--max-concurrency` and have CPU, memory, and GPU resource accounting decide
admission rather than a fixed 10-slot ceiling, while still being protected by
a 256-lease single-node hard guard.

**Acceptance criteria**:
- `cmd/nib/worker` registers `--max-concurrency` with default `0`.
- A `0` value is resolved to `DefaultSafetyMaxLeases` (256) as the effective
  worker slot guard so the TLA+ `WorkerMaxSlots` projection still receives a
  positive bound and the worker is marked ready.
- Explicit positive `--max-concurrency` values continue to cap slots, and
  values above `DefaultSafetyMaxLeases` are clamped to 256 by the scheduler
  hard guard.
- `DefaultWorkerMaxConcurrency` remains `10` for legacy compatibility and
  existing consumers that explicitly rely on it.

### US2 — 50m CPU / 64 MiB minimum explicit billing floor

As a cluster operator, undeclared or sub-floor task resource requests are
never charged zero cost, preventing zero-resource tasks from monopolizing
node capacity.

**Acceptance criteria**:
- `nib/sched/units.go` exposes the minimum billing floor of `50m` CPU and
  `64 MiB` memory via the scheduler floor constants (`DefaultFloorMilliCPU = 50`,
  `DefaultFloorMemoryBytes = 64 * 1024 * 1024`).
- `nib/sched/units.go` provides pure normalization (`ApplyBillingFloor`) that
  raises negative, zero, or below-floor dimensions to the floor and preserves
  explicit values above the floor.
- The registry scheduler applies the billing floor to every claim before
  placement, persists the normalized values on the granted lease, reports
  them on granted/queued/no-fit responses, and uses the same normalization
  when deriving live lease usage.

### US3 — Safety guard and decoupled fallback capacity

As a `nib` cluster operator, a single worker can never exceed 256 live leases,
and a worker that reports no hardware capacity receives predictable fallback
capacity independent of that guard.

**Acceptance criteria**:
- `nib/actor/registry/domain/scheduler.go` defines
  `DefaultSafetyMaxLeases = 256` and `DefaultFallbackCapacityUnits = 10`.
- `effectiveMaxConcurrency` returns `DefaultSafetyMaxLeases` for
  non-positive worker limits and clamps explicit limits above 256 to 256.
- `processCapacity` resolves missing allocatable CPU to
  `DefaultFallbackCapacityUnits * 50m` (500m) and missing allocatable memory
  to `DefaultFallbackCapacityUnits * 64 MiB` (640 MiB), independent of
  `MaxConcurrency` and never multiplied by `DefaultSafetyMaxLeases`.
- Workers that report explicit allocatable CPU/memory continue to use the
  reported values.
- The legacy hand-written registry scheduler mirrors the same semantics so
  both registry implementations remain consistent.

### US4 — Ten-thousand-operation multi-dimensional accounting property test

As a Stage 13 gatekeeper, I can run a deterministic randomized property suite
that drives the pure registry domain through mixed scheduling operations and
asserts accounting invariants on every step.

**Acceptance criteria**:
- `nib/actor/registry/domain/scheduler_prop_test.go` defines
  `TestSchedulerProperty` with deterministic pseudo-random sequences totaling
  at least 10,000 operations, mixing:
  - `Register` (including refresh and `SupportedExecutors` changes),
  - `Claim` (zero/tiny/exact/above-floor demand, GPUs, executors, tolerations,
    host-sandbox, `NoQueue`, and saturated queueing),
  - release through all three closure paths (`ReleaseFreed`,
    `ReleaseReservation`, `ReleaseClosed`),
  - heartbeats that drop and restore GPU health,
  - taint/toleration updates, and
  - queue replenishment and cleanup.
- Every step asserts:
  1. Allocated CPU/RAM/GPU are non-negative and never exceed node capacity;
     device IDs are unique, belong to the worker, and new grants only use
     healthy devices.
  2. After all outstanding leases and queued claims are released, all
     dimensions return to exactly zero (zero drift) and `ActiveSlots` is zero.
  3. Active leases per node never exceed `DefaultSafetyMaxLeases` (256).
  4. `SupportedExecutors` is a hard filter: no grant ever lands on a worker
     that does not advertise the requested executor.
  5. The `50m / 64 MiB` billing floor is enforced on every lease, pending
     claim, and eligible response.
- Dedicated subtests deterministically pin the 256-lease guard, fallback
  capacity decoupling, billing floor normalization, and saturated-queue
  behavior.

## Non-Goals and Boundaries

- No changes to `contracts/actors/**`, generated `*.gen.go` actor files, or
  `verification/tla/generated/proofs.lock.json`; existing TLA+ proofs must
  remain green and unchanged.
- No changes to `nib/llmproxy/**`, `pkg/nibexecutor/**`, `nib/artifact/**`,
  `internal/cli/**`, or any package outside the slice's writable scope.
- No test backdoors (for example `FAKE_GPU` or environment switches) in
  production code.
- The domain package remains pure and must pass `hookspurity` with zero
  warnings.

## Acceptance Gates

1. `go test ./nib/actor/registry/domain/... -run TestSchedulerProperty -count=1`
   executes 10,000+ randomized operations and proves zero-drift accounting.
2. A worker without reported hardware capacity receives
   `DefaultFallbackCapacityUnits = 10` units of capacity and is never
   multiplied by `DefaultSafetyMaxLeases = 256`.
3. `go run ./cmd/hookspurity ./nib/...` reports zero warnings and
   `bash scripts/verify-tla.sh` stays green.
4. `go run ./scripts/check-go-quality.go` passes all gates (gofmt, vet,
   `nibboundary`, `golangci-lint` with `funlen <= 80` and `gocognit <= 30`,
   and full `go test ./... -count=1 -p 1`).
