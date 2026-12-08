# Tasks: Slice 136 — Worker Startup Nested-Virt and Shim Probing

**Feature**: `specs/136-worker-nested-virt-and-shim-probing/`
**Legend**: `TDD` = the test was written and observed failing before the implementation task that follows it.

## Phase A — Red: pin the probing contract

- [x] **T001** (TDD) `internal/sysinfo/nested_virt_test.go`: add `TestParseNestedVirtMode` covering
  `""`/`"AUTO"` → auto, `"true"`/`"false"`, and non-nil errors for `"1"`, `"yes"`, `"bogus"`.
  (FR-001)
- [x] **T002** (TDD) `nested_virt_test.go`: add `TestProbeLinuxVirtMatrix` with an injected
  stat/read/lookPath triple covering Intel `Y`/`N`, AMD `1`/`0`, ARM64 `/proc/cpuinfo` `nv2` and
  no-`nv` cases, the `/opt/kata/bin` executable-regular-file fallback (hit, directory, no exec
  bit), and the fail-closed matrix where `/dev/kvm` is missing or a regular file. (FR-002, FR-003,
  US4)
- [x] **T003** (TDD) `nested_virt_test.go`: add `TestParseRdctlVMProbeOutput` asserting the all-true
  parse, the `rdctlProbeScript` ARM64 `/proc/cpuinfo` `nv|nv2` fallback and `/opt/kata/bin` checks,
  and all-false degradation for empty/garbage output. (FR-004, FR-005, US5)
- [x] **T004** (TDD) `nested_virt_test.go`: add `TestProbeNestedVirtWarningAndOverride` covering a
  `ProbeContainerVM` error degrading to `"false"` plus a warning, and `"true"`/`"false"` mode
  overrides beating a contradictory auto result. (FR-006)
- [x] **T005** (TDD) `nested_virt_test.go`: add `TestProbeEmitsNestedVirtAndDiscoversKataGVisor`
  covering the `gvisor,katacontainer,nerdctl` runtime attribute, the no-`nerdctl` suppression, and
  the mode override attribute. (FR-006, FR-007, US1, US2)
- [x] **T006** (TDD) `internal/cli/worker_cmd_test.go`: add `TestResolveWorkerNestedVirt`
  precedence table (flag > env > auto, invalid flag/env messages), the usage-error exit tests, the
  attribute-passthrough tests (worker flag/env and `server --dev`), the control-plane-ignores test,
  and the flag-registration test. (FR-009, FR-010, FR-011, US3, US6)
- [x] **T007** (TDD) Run `go test ./internal/sysinfo/ ./internal/cli/ -count=1` and record the Red
  failure (`undefined: NestedVirtMode`, `undefined: VirtReader`, `undefined: ResolveWorkerNestedVirt`,
  `[build failed]`).

## Phase B — Green: probing implementation

- [x] **T008** `internal/sysinfo/nested_virt.go`: add `NestedVirtMode` constants,
  `ParseNestedVirtMode`, `ContainerVMProbe`, `VirtReader`, `linuxNestedParamPaths`,
  `isExecutableRegularFile`, `probeLinuxContainerVM`, `rdctlProbeScript`,
  `parseRdctlVMProbeOutput`, and `(defaultHostReader) ProbeContainerVM`. (FR-001..FR-005)
- [x] **T009** `internal/sysinfo/probe.go`: add `ProbeOptions.NestedVirtMode`, consult the optional
  `VirtReader` before `detectRuntimes`, emit `attrs["cpu.nested_virt"]`, and pass the probe into
  probe-aware `detectRuntimes` that appends `gvisor`/`katacontainer` only behind `nerdctl`. (FR-006,
  FR-007)
- [x] **T010** `internal/sysinfo/cdi.go`: extend `HasContainerRuntime` with `katacontainer` and
  `gvisor`. (FR-008)
- [x] **T011** `internal/cli/worker_cmd.go`: add `EnvWorkerNestedVirt`, `ResolveWorkerNestedVirt`,
  the `--nested-virt` flag, `hostCapacityFlags.NestedVirtMode`, and pass it into `ProbeOptions`.
  (FR-009, FR-010)
- [x] **T012** `internal/cli/server_cmd.go`: register `--nested-virt` and resolve it strictly inside
  the `if dev` block. (FR-011)

## Phase C — Refactor & verification

- [x] **T013** `gofmt -s -w ./internal/sysinfo ./internal/cli` and confirm zero diff.
- [x] **T014** `go vet ./...`, `go test -race ./internal/sysinfo/... ./internal/cli/... -count=1`,
  `go test ./... -count=1`, and `go run ./scripts/check-go-quality.go` all pass.
- [x] **T015** Confirm `git diff --exit-code internal/actor internal/third_party/wontonsched
  internal/sandbox/runtime` is empty. (NFR-001)
