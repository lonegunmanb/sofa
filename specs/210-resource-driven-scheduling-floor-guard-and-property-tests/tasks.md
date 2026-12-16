# Tasks: Slice 210

## Spec-First Artifacts

- [x] T001 Author `spec.md`, `plan.md`, and `tasks.md` for Slice 210.

## Red — Failing Tests First

- [x] T002 Update `nib/sched/units_test.go` to require `50m CPU / 64 MiB`
  floor constants and `ApplyBillingFloor` normalization for zero, negative,
  tiny, exact-floor, and above-floor requests.
- [x] T003 Create `nib/actor/registry/domain/scheduler_prop_test.go` with
  deterministic 10,000+ operation property tests covering invariants 1–5,
  plus dedicated subtests for the 256 lease guard, fallback capacity
  decoupling, billing floor enforcement, and saturated queueing.
- [x] T004 Run focused tests and confirm they fail for the expected old
  behavior (500m/1GiB floor, fallback scaled by max concurrency, no 256 guard).

## Green — Production Implementation

- [x] T005 Update `nib/sched/units.go`: set `50m` CPU / `64 MiB` billing
  floor constants and add pure `ApplyBillingFloor`.
- [x] T006 Update `nib/actor/registry/domain/scheduler.go`: add
  `DefaultSafetyMaxLeases = 256` and `DefaultFallbackCapacityUnits = 10`,
  enforce the billing floor in `resolveDemand`, decouple fallback capacity
  from `MaxConcurrency`, clamp `effectiveMaxConcurrency`, and fix
  `hostsClaimOnEmpty` for resource-driven (`MaxConcurrency <= 0`) workers.
- [x] T007 Update `nib/actor/registry/domain/logic.go`,
  `nib/actor/gen/registry/logic.go`, and
  `nib/actor/registry/actor.go` registration normalization to resolve
  non-positive concurrency to `DefaultSafetyMaxLeases` (256) and clamp larger
  explicit limits to 256 while keeping the generated control projection's
  `WorkerMaxSlots` positive and bounded.
- [x] T008 Mirror the billing floor, safety guard, fallback capacity units,
  and resource-driven drain eligibility in the hand-written
  `nib/actor/registry/scheduler.go`, and adapt legacy-lease floor regression
  fixtures to the new constants.
- [x] T009 Update `cmd/nib/worker_cmd.go`: `--max-concurrency` defaults to
  `0`; `buildWorkerCapacity` resolves non-positive values to
  `DefaultSafetyMaxLeases` (256) and clamps explicit values above 256, with
  focused CLI tests in `cmd/nib/worker_cmd_test.go`.

## Refactor & Verification

- [x] T010 Run `gofmt`, `gopls check`, `go vet`, focused unit tests, and
  `go test ./nib/actor/registry/domain/... -run TestSchedulerProperty -count=1`
  confirming 10,000+ operations execute and all invariants pass.
- [x] T011 Run `go run ./cmd/hookspurity ./nib/...`,
  `go run ./cmd/nibboundary ./nib/...`, and `bash scripts/verify-tla.sh`
  (specgen `--check-lock` matched 9/9 models; TLC container mode hit Podman
  short-name resolution in this sandbox, so formal tests were compiled with
  `go test -tags=formal -c` and passed via `SOFA_TLC_RUNNER=java`), and record
  exact evidence.
- [x] T012 Run `go run ./scripts/check-go-quality.go` and confirm all gates
  pass (gofmt, `go vet`, `nibboundary`, `golangci-lint` with
  `funlen <= 80`/`gocognit <= 30`, and full `go test ./... -count=1`).
- [x] T013 Write the factual implementation summary to
  `specs/210-resource-driven-scheduling-floor-guard-and-property-tests/summary.md`
  and `/.sofa/artifacts/summary.md`, and mark all tasks complete.
