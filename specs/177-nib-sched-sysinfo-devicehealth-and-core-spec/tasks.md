# Tasks — Slice 177: `nib/sched` + `nib/sysinfo` + `nib/devicehealth` + core `nib/spec`

TDD order: pure package moves carry their existing (already failing-if-broken) tests with them, so
the red step is the pre-move suite run in its new location. Every task is complete and verified.

## Phase 1 — Red: prove the moved suites compile and pass in their new home

- [x] T001 Copy the whole `internal/third_party/wontonsched` suite (480 lines of assertions across
      `constraints_test.go`, `cpuset_test.go`, `device_accounter_test.go`, `devices_test.go`,
      `scoring_test.go`, `units_test.go`) into `nib/sched` and confirm it fails only on the missing
      package clause / path, pinning the frozen scheduler semantics.
- [x] T002 Copy `internal/devicehealth/devicehealth_test.go` and the six `internal/sysinfo` test
      files (including `cdi_nonregular_unix_test.go` under `//go:build unix`) into `nib/`, pinning
      clone/overlay, probe, GPU/MIG, CDI, IP, nested-virt and reserve behavior.
- [x] T003 Copy `internal/spec`'s `condition_test.go`, `cty_test.go`, `response_test.go`,
      `taints_test.go` into `nib/spec`, pinning `Condition.Evaluate`, sensitivity marks,
      `ValidateType`, `Issue`/`ToolResponse` invariants, and the taint/toleration grammar.

## Phase 2 — Green: `nib/sched`

- [x] T004 Move all `wontonsched` `.go` sources into `nib/sched/` and rewrite only the package
      clause byte to `package sched`; no algorithm, comment or SPDX header changes.
- [x] T005 Copy `LICENSE` (MPL-2.0) into `nib/sched/LICENSE` so the openwonton derivation stays
      licensed correctly.
- [x] T006 Verify `go build ./nib/sched/` and `go test ./nib/sched/ -count=1` (all six suites) pass.

## Phase 3 — Green: `nib/devicehealth` and `nib/sysinfo`

- [x] T007 Move `devicehealth.go` and `devicehealth_test.go` into `nib/devicehealth/`, rewriting the
      `wontonsched` qualifier and import path to `sched` / `nib/sched`, and the external test's
      implementation import to `github.com/lonegunmanb/sofa/nib/devicehealth`.
- [x] T008 Move all 16 `internal/sysinfo` files (`cdi.go`, `cpumodel.go`, `gpu_apple.go`,
      `gpu_nvidia.go`, `ip.go`, `nested_virt.go`, `probe.go`, `reader_gopsutil.go`,
      `reader_stub.go`, `reserve.go` + tests) into `nib/sysinfo/`, rewriting the `wontonsched`
      qualifier and import path to `sched` / `nib/sched`; per-OS build tags preserved.
- [x] T009 Verify `go build ./nib/devicehealth/ ./nib/sysinfo/` and
      `go test ./nib/devicehealth/ ./nib/sysinfo/ -count=1` pass.

## Phase 4 — Green: `nib/spec`

- [x] T010 Move `condition.go`, `cty.go`, `response.go`, `taints.go` and their four tests into
      `nib/spec/` unchanged apart from the external tests' import path
      (`internal/spec` → `nib/spec`).
- [x] T011 Confirm the moved files contain no Git branch / `upstream` type or validator text.
- [x] T012 Verify `go build ./nib/spec/` and `go test ./nib/spec/ -count=1` pass.

## Phase 5 — Alias facades in `internal/`

- [x] T013 Replace `internal/third_party/wontonsched` with `wontonsched_alias.go`: 12 real type
      aliases (`Affinity`, `CPUSet`, `Constraint`, `DeviceAccounter`, `DeviceAssignment`,
      `DeviceInstance`, `NodeCandidate`, `NodeDeviceGroup`, `RequestedDevice`, `ResourceRequest`,
      `ResourceTuple`, `ScoringStrategy`), 5 consts, `SupportedOperators`, and 10 function forwards.
- [x] T014 Replace `internal/devicehealth` with `devicehealth_alias.go`: `Clone` and `OverlayHealth`
      forwards over `nib/devicehealth` (no exported types to alias).
- [x] T015 Replace `internal/sysinfo` with `sysinfo_alias.go`: 13 real type aliases, 4 consts,
      `DefaultCDISearchDirs`, and 12 function forwards.
- [x] T016 Replace the four moved `internal/spec` files with `spec_alias.go`: real aliases for
      `Condition`, `Issue`, generic `ToolResponse[T]`, `const MaxTaintsPerEntity`,
      `var TaintTokenPattern`, and forwards for `MarkSensitive`, `IsSensitive`, `ValidateType`,
      `ValidateTaintToken`, `NormalizeTaintSet`, `ToleratesAll`, `EvalTolerationsValue`.
- [x] T017 Keep `internal/spec/branch_ref.go`, `branch_ref_test.go`, `upstream_ref.go`,
      `upstream_ref_test.go` byte-identical (Git branch / `upstream` vocabulary stays sofa-only).

## Phase 6 — Verify

- [x] T018 `gofmt -l .` reports no files.
- [x] T019 `go build ./...` succeeds with zero call-site edits outside the four facade packages.
- [x] T020 `go vet ./nib/... ./internal/spec/... ./internal/sysinfo/... ./internal/devicehealth/...
      ./internal/third_party/...` succeeds.
- [x] T021 `go run ./cmd/nibboundary ./nib/...` exits 0 with no `[NIB001]` finding across
      `nib/sched`, `nib/devicehealth`, `nib/sysinfo`, `nib/spec`.
- [x] T022 `go test ./nib/... ./internal/spec/... ./internal/sysinfo/... ./internal/devicehealth/...
      ./internal/third_party/... ./internal/actor/registry/... ./internal/actor/gen/registry/...
      ./internal/sandbox/spec/... ./internal/cli/... ./internal/server/...
      ./internal/worker/daemon/... ./internal/uidemo/... -count=1` passes.
- [x] T023 `go run ./scripts/check-go-quality.go` passes end to end (`gofmt`, `go vet ./...`,
      `nibboundary ./nib/...`, `go test ./... -count=1 -p 1`).
- [x] T024 Confirm the forbidden areas are untouched: no diff under `web/**`, `verification/**`,
      `contracts/**`, `internal/actor/**`, `internal/daprhost/**`, `internal/actor/relay/**`,
      `internal/actorspec/**`, `internal/actorrt/**`, or `internal/specgen/**`.

## Phase 7 — Documentation

- [x] T025 Write the slice summary with verification evidence to `/.sofa/artifacts/summary.md`.
