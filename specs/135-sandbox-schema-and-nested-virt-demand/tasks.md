# Tasks: Slice 135 — Sandbox Schema for Isolated-Kernel Runtimes and `cpu.nested_virt` Demand

**Feature**: `specs/135-sandbox-schema-and-nested-virt-demand/`
**Legend**: `TDD` = the test was written and observed failing before the implementation task that
follows it.

## Phase A — Red: pin the new contract

- [x] **T001** (TDD) `internal/sandbox/spec/schema_test.go`: update the four legacy
  `container_nesting is only supported with runtime ...` assertions (lines 449/458/710/715) to the
  five-runtime message that now includes `katacontainer` and `gvisor`. (FR-005)
- [x] **T002** (TDD) `schema_test.go`: add `TestSandboxKataAndGVisorValidation` covering
  (1) `katacontainer`/`gvisor` decode with default `network = "bridge"` and
  `IsIsolatedKernelRuntime` truth table, (2) Plan-time rejection of explicit `network = "host"`/`"none"`
  with the exact loopback message, (3) CDI `resources { device "nvidia/gpu" { count = 1 } }` accepted
  on both isolated kernels while `kirk` stays rejected, (4) `container_nesting {}` defaulting to
  `runtime = "docker"` / `image = "docker:27-dind"`, (5) Plan-time rejection of
  `container_nesting { runtime = "podman" }` with the exact message, (6) `cpu.nested_virt` accepted in
  both `constraint` and `affinity`. (FR-001..FR-008, US1..US3, US5)
- [x] **T003** (TDD) `internal/sandbox/spec/demand_test.go`: add
  `TestSchedulerDemandForImplicitRuntimeAndExplicitNestedVirtConstraints` covering (1) `podman` (with
  nesting) yields zero constraints, (2) `docker`/`nerdctl`/`katacontainer`/`katacontainer+nesting`/
  `gvisor+nesting` yield exactly one `runtime set_contains <runtime>` and never `cpu.nested_virt`,
  (3) an explicit `cpu.nested_virt = "true"` constraint appends after the implicit runtime constraint
  and `wontonsched.Constraint.Evaluate` rejects `cpu.nested_virt = "false"` / accepts `"true"` for a
  `runtime = "katacontainer,nerdctl"` node, (4) an exact duplicate `runtime set_contains` predicate is
  dropped while a different runtime predicate keeps its user order. (FR-009, FR-010, US4, US6)
- [x] **T004** (TDD) Run `go test ./internal/sandbox/spec/... -count=1` and record the Red failure
  (`undefined: KataRuntime`, `undefined: GVisorRuntime`, `undefined: IsIsolatedKernelRuntime`,
  `undefined: DefaultNestedIsolatedDockerImg`, `undefined: AttrCPUNestedVirt`,
  `[build failed]`).

## Phase B — Green: schema contract

- [x] **T005** `schema.go`: expose `PodmanRuntime`, `DockerRuntime`, `NerdctlRuntime`, `KataRuntime`,
  `GVisorRuntime`, `HostRuntime`, `AttrRuntime`, `AttrCPUNestedVirt`,
  `DefaultNestedIsolatedDockerImg = "docker:27-dind"` and the normalising
  `IsIsolatedKernelRuntime`. (FR-001, FR-002)
- [x] **T006** `schema.go` `SandboxConfig.Validate()`: accept `katacontainer`/`gvisor` in the container
  runtime branch, extend the message, and add the isolated-kernel `network == "bridge"` gate **after**
  the network enum switch. (FR-003, FR-004)
- [x] **T007** `schema.go` `nodeConstraintAttributes`: allowlist `cpu.nested_virt`. (FR-008)
- [x] **T008** `schema.go` `validateContainerNesting()`: accept both isolated-kernel outer runtimes,
  extend the message, and reject a non-`docker` nested engine for isolated kernels **after** the
  `podman|docker` nested enum switch. (FR-005, FR-006)
- [x] **T009** `schema.go` `containerNestingSpec()`: default the nested engine to `docker` and the image
  to `docker:27-dind` for isolated kernels, keeping `docker:27-dind-rootless` for plain `docker` and
  the podman image for `podman`/`nerdctl`; explicit values always win. (FR-007)

## Phase C — Green: scheduler demand

- [x] **T010** `demand.go`: `SchedulerDemandFor` merges `implicitSystemConstraints(cfg)` before
  `MapConstraints(cfg.Constraints)`; add both pure helpers (`implicitSystemConstraints`,
  `mergeConstraints`) with exact-struct dedup and order preservation. (FR-009, FR-010)
- [x] **T011** Confirm `podman`/`host`/empty/`kirk` produce no implicit constraint. (US6)

## Phase D — Refactor and verification

- [x] **T012** Refactor: replace the remaining runtime literals touched by this slice with the new
  exported constants; no behaviour change. `gofmt -s -l ./internal/sandbox/spec` is empty.
- [x] **T013** `go test -race -count=1 ./internal/sandbox/spec/...` passes.
- [x] **T014** `go vet ./...` passes and `go test ./... -count=1` passes (71 packages `ok`, 0 `FAIL`),
  proving zero regression outside the slice.
- [x] **T015** `go run ./scripts/check-go-quality.go` exits `0`.
- [x] **T016** Scope audit: only `internal/sandbox/spec/{schema,demand}{,_test}.go` changed; zero diffs
  under `internal/actor/` and `internal/third_party/wontonsched/`. (NFR-001)
