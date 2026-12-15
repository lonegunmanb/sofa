# Slice 210 Summary — Resource-Driven Scheduling, Floor Guard, and Property Tests

## Implemented Behavior

- **Billing floor (`nib/sched/units.go`)**: `DefaultFloorMilliCPU = 50` and
  `DefaultFloorMemoryBytes = 64 * 1024 * 1024`; added pure
  `ApplyBillingFloor(milliCPU, memoryBytes)` that raises negative, zero, or
  below-floor dimensions independently and preserves explicit values above the
  floor.
- **Safety guard and fallback decoupling
  (`nib/actor/registry/domain/scheduler.go`, `nib/actor/registry/types.go`)**:
  added `DefaultSafetyMaxLeases = 256`,
  `DefaultFallbackCapacityUnits = 10`, and
  `EffectiveMaxConcurrency` (non-positive and `> 256` resolve to 256; explicit
  `1..256` preserved). `processCapacity` now falls back to `10 * 50m = 500m`
  CPU and `10 * 64 MiB = 640 MiB` per missing dimension, independent of
  `MaxConcurrency` and never multiplied by 256. `resolveDemand` delegates to
  `ApplyBillingFloor`, `hostsClaimOnEmpty` accepts resource-driven
  (`MaxConcurrency <= 0`) workers, and `drainBlocks` uses the effective guard.
- **Registration normalization**: domain `Register`, legacy
  `validateRegisterProcess`, and the hand-written generated-actor
  `RegistryLogic.RegisterProcess` normalize non-positive concurrency to 256
  and clamp larger explicit limits to 256, keeping persisted records and the
  generated `WorkerMaxSlots`/readiness projection positive and bounded.
  `DefaultWorkerMaxConcurrency = 10` and `DefaultDevMaxConcurrency = 2` remain
  unchanged.
- **Legacy scheduler parity (`nib/actor/registry/scheduler.go`)** mirrors the
  billing floor, 256 guard, 10-unit fallback capacity, and resource-driven
  drain eligibility.
- **CLI (`cmd/nib/worker_cmd.go`)**: `--max-concurrency` now defaults to `0`
  (resource-driven with a 256 safety guard); `buildWorkerCapacity` resolves
  non-positive values to 256 and clamps oversized values to 256.
- **Property test (`nib/actor/registry/domain/scheduler_prop_test.go`)**:
  deterministic splitmix64 `propPRNG` drives 4 seeds × 3,000 steps = 12,000
  randomized operations mixing `Register` refreshes, `Claim` (new, active,
  pending, closed, `NoQueue`, zero/tiny/floor/above-floor/large demand, GPUs,
  executors, tolerations, host-sandbox, arch), all three `Release` closure
  paths, `Heartbeat` GPU health toggles, `UpdateTaints`, and `Reconcile`.
  Every step asserts accounting bounds, billing floor, unique/owned/healthy
  devices, executor/taint/host-sandbox/arch hard filters, `ActiveSlots`
  consistency, the 256/effective lease guard, and lease-key/pending-queue
  consistency; periodic drains assert exact zero drift. Dedicated subtests pin
  the 256 lease guard (300 zero-demand claims → 256 granted, 44 queued),
  fallback capacity decoupling, billing floor normalization/persistence/legacy
  usage, and saturated queueing.

## Files Changed

- Production: `nib/sched/units.go`, `nib/actor/registry/types.go`,
  `nib/actor/registry/actor.go`, `nib/actor/registry/scheduler.go`,
  `nib/actor/registry/domain/scheduler.go`,
  `nib/actor/registry/domain/logic.go`, `nib/actor/gen/registry/logic.go`,
  `cmd/nib/worker_cmd.go`.
- Tests: `nib/sched/units_test.go`,
  `nib/actor/registry/domain/scheduler_prop_test.go` (new),
  `nib/actor/registry/scheduler_test.go`,
  `nib/actor/gen/registry/scheduler_test.go`,
  `cmd/nib/worker_cmd_test.go` (new).
- Spec-First: `specs/210-resource-driven-scheduling-floor-guard-and-property-tests/{spec.md,plan.md,tasks.md,summary.md}`.

No changes were made to `contracts/actors/**`, generated `*.gen.go`,
`verification/tla/generated/proofs.lock.json`, `nib/llmproxy/**`,
`pkg/nibexecutor/**`, `nib/artifact/**`, or `internal/cli/**`.

## Verification Evidence

- **Red**:
  - `go test ./nib/sched -run 'TestDefaultFloors|TestApplyBillingFloor' -count=1`
    failed to compile: undefined `ApplyBillingFloor`.
  - `go test ./nib/actor/registry/domain -run TestSchedulerProperty -count=1`
    failed to compile: undefined `DefaultSafetyMaxLeases` and
    `DefaultFallbackCapacityUnits`.
- **Green focused tests**:
  - `go test ./nib/actor/registry/domain -run TestSchedulerProperty -count=1 -v`
    passed (0.293s); all five subtests including
    `randomized-sequences` (12,000 operations) and `billing-floor` passed.
  - `go test ./nib/sched ./nib/actor/registry/... ./nib/actor/gen/registry ./cmd/nib -count=1`
    passed.
  - Dependent packages `./nib/sandbox/...`, `./internal/sandbox/...`, and
    `./nib/worker/...` passed.
- **Static checks**:
  - `gopls check` on all touched Go files: no diagnostics.
  - `golangci-lint run ./nib/sched/... ./nib/actor/registry/... ./nib/actor/gen/registry/... ./cmd/nib/...`:
    `0 issues`.
  - `go run ./cmd/hookspurity ./nib/...`: zero warnings (exit 0).
  - `go run ./cmd/nibboundary ./nib/...`: passed (exit 0).
- **Full quality gate**:
  - `go run ./scripts/check-go-quality.go`: exit 0; gofmt clean,
    `go vet ./...` passed, `nibboundary ./nib/...` passed, `golangci-lint`
    reported `0 issues` on all three lint targets, and full
    `go test ./... -count=1 -p 1` passed.
- **TLA+ / formal verification**:
  - `bash scripts/verify-tla.sh` fetched the pinned TLC jar
    (`sha256 d532ba31aafe17afba1130f92410d9257454ff7393d1eb2fe032f0c07f352da5`)
    and ran `sofa-spec-gen --verify --check-lock`:
    `check-lock: 9 model(s) match /workspace/verification/tla/generated/proofs.lock.json`
    and `verify: 0 model(s) verified, 9 skipped`.
  - The subsequent containerised TLC test invocation failed in this Podman
    sandbox with exit 125: `Error: short-name resolution enforced but cannot
    prompt without a TTY` while resolving the unqualified
    `eclipse-temurin:21-jre-alpine` image. This is a sandbox image-resolution
    limitation, not a model failure.
  - Formal test compilation succeeded:
    `go test -tags=formal ./internal/specgen/... -c -o /tmp/specgen.formal.test`.
  - Using the repository's supported host-Java fallback,
    `SOFA_TLC_RUNNER=java go test -tags=formal ./internal/specgen/... -run TestFormal -count=1 -v -timeout 60m`
    passed all 13 `TestFormal*` tests (including cluster safety/liveness,
    positive models, negative controls, and RegistryActor probe redispatch) in
    42.226s. Publication positive verification matched `proofs.lock.json` and
    skipped redundant TLC as designed; its negative controls passed.
  - Host-side Docker/Podman containerised TLC remains to be confirmed where a
    working container engine can resolve/pull the pinned image.
