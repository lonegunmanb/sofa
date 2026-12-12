# Feature Specification: `nib/sched` / `nib/devicehealth` / `nib/sysinfo` + core `nib/spec` primitives

**Feature Branch**: `177-nib-sched-sysinfo-devicehealth-and-core-spec`

**Created**: 2026-12-12

**Status**: Approved

**Input**: `docs/stage12/README.md`, `docs/stage12/nib-substrate-extraction-design.md` (§3.1, §5),
`docs/stage12/177-nib-sched-sysinfo-devicehealth-and-core-spec.md`, `scripts/check-go-quality.go`,
`tools/linters/nibboundary/analyzer.go`.

## Scope

Slice 177 is a pure structural extraction that relocates the zero-`sofa`-coupled hardware probing
and multi-dimensional scheduling layer into the `nib` substrate, and splits `internal/spec` into a
domain-agnostic part (`nib/spec`) and a software-engineering Git part (`internal/spec`):

- `internal/third_party/wontonsched` → `nib/sched`
- `internal/devicehealth` → `nib/devicehealth`
- `internal/sysinfo` → `nib/sysinfo`
- `internal/spec` (`condition.go`, `cty.go`, `response.go`, `taints.go`) → `nib/spec`

`branch_ref.go` and `upstream_ref.go` (and their tests) **stay** in `internal/spec`, because Git
branch and `upstream` reference validation is sofa-specific.

Every vacated `internal/` package keeps a **real Go type alias** facade (`type X = nibpkg.X`) plus
constant / variable / function forwarding, so all existing callers compile unchanged and behavior
is byte-for-byte identical. Slice 191 deletes these facades.

It does **not** change scheduling algorithms, GPU/MIG/Apple-GPU probing rules, CDI validation,
reserve formulas, taint/toleration grammar, CLI output, REST/WebSocket JSON, `.sofaplan`
semantics, MCP tool contracts, TLA+ contracts, or any UI code.

## Definitions

- **nib**: the domain-agnostic distributed-DAG substrate at `github.com/lonegunmanb/sofa/nib/...`.
  It must never import `sofa/internal/...`, `sofa/cmd/...`, or `sofa/tools/...` (`[NIB001]`).
- **Real type alias**: `type X = nibpkg.X` — an identity alias, never a defined type
  (`type X nibpkg.X`), so method sets, interface satisfaction, and struct literals are preserved.
- **Facade package**: an `internal/...` package that only re-exports nib symbols.

## User Scenarios & Testing

### User Story 1 — Scheduling policy is reusable outside sofa (Priority: P1)

A downstream DAG engine (for example `r42`) needs Constraint / Affinity evaluation, CPUSet
arithmetic, device accounting, and bin-pack/spread scoring without importing anything from
`sofa/internal`. `nib/sched` provides exactly those primitives, byte-identical to the frozen
openwonton-derived implementation.

**Acceptance**: `nib/sched` contains every `.go` file of `internal/third_party/wontonsched` plus the
`LICENSE` file; `go test ./nib/sched/` runs the full original suite (constraints, cpuset,
device_accounter, devices, scoring, units) green.

### User Story 2 — Hardware probing is reusable outside sofa (Priority: P1)

`nib/sysinfo` probes CPU/memory/IP/nested-virt/CDI/GPU and derives the node attribute dictionary;
`nib/devicehealth` owns the GPU device-group clone and health-overlay rules shared by the worker
daemon and the process registry. Both depend only on `nib/sched` and third-party modules.

**Acceptance**: `nib/sysinfo` and `nib/devicehealth` compile with imports pointing at `nib/sched`;
`go test ./nib/sysinfo/ ./nib/devicehealth/` runs the full original suites green, including the
`//go:build unix` and per-OS reader files.

### User Story 3 — Callers keep compiling against `internal/*` (Priority: P1)

Existing sofa packages (`internal/actor/registry`, `internal/actor/gen/registry`,
`internal/cli`, `internal/server`, `internal/sandbox/spec`, `internal/worker/daemon`,
`internal/uidemo`, `internal/applyeval`, `internal/plan`, `internal/tool/*`, …) continue to import
`internal/third_party/wontonsched`, `internal/devicehealth`, `internal/sysinfo`, and
`internal/spec` with zero source changes.

**Acceptance**: `go build ./...` and `go vet ./...` pass with no edits outside the four facade
packages and the moved implementations.

### User Story 4 — `nib/spec` carries no Git branch or upstream vocabulary (Priority: P1)

The generic HCL primitives (`Condition`, sensitivity marks, `ValidateType`, `Issue`,
`ToolResponse[T]`, and the taint/toleration grammar) become substrate-level, while
`BranchRef`, `UpstreamSpec`, and `ParseUpstream*` remain sofa-only.

**Acceptance**: no file under `nib/spec` declares or references a Git branch / `upstream` type or
validator; `internal/spec` still declares `BranchRef`, `NewBranchRef`, `ValidateBranchName`,
`UpstreamSpec`, `ResolvedUpstream`, `ParseUpstreamValue`, `ParseUpstreamExpr`, and
`ValidateBlockReference`, and its tests pass unchanged.

## Functional Requirements

- **FR-001**: `nib/sched` MUST contain the moved `internal/third_party/wontonsched` sources and tests
  with unchanged algorithm bodies, and MUST ship the MPL-2.0 `LICENSE` plus the
  `SPDX-License-Identifier` / copyright headers.
- **FR-002**: `nib/sched` MUST keep the exported API of `wontonsched` (`Constraint`, `Affinity`,
  `CPUSet`, `DeviceAccounter`, `NodeDeviceGroup`, `NodeCandidate`, `ResourceRequest`,
  `ResourceTuple`, `ScoringStrategy`, `ScoreCandidate`, `SelectCandidate`, `AllocsFit`,
  `ParseMilliCPU`, `ParseMemoryBytes`, `SupportedOperators`, …), with the package name aligned to
  its import path (`package sched`).
- **FR-003**: `nib/devicehealth` MUST contain `Clone` and `OverlayHealth` unchanged, importing
  `nib/sched` instead of `internal/third_party/wontonsched`.
- **FR-004**: `nib/sysinfo` MUST contain the probe, GPU, CDI, IP, nested-virt, capacity and reserve
  code plus all per-OS and per-build-tag files, importing `nib/sched`.
- **FR-005**: `nib/spec` MUST contain `Condition`, `MarkSensitive`, `IsSensitive`, `ValidateType`,
  `Issue`, `ToolResponse[T]`, `MaxTaintsPerEntity`, `TaintTokenPattern`, `ValidateTaintToken`,
  `NormalizeTaintSet`, `ToleratesAll`, and `EvalTolerationsValue` unchanged.
- **FR-006**: `internal/spec` MUST keep `branch_ref.go` and `upstream_ref.go` (and their tests)
  untouched and MUST NOT re-export any Git branch / `upstream` symbol from `nib/spec`.
- **FR-007**: `internal/third_party/wontonsched`, `internal/devicehealth`, `internal/sysinfo`, and
  `internal/spec` MUST remain compilable facades built exclusively from real type aliases plus
  const/var/function forwarding for the migrated symbols.
- **FR-008**: No package under `nib/` (including `_test` files) may import `sofa/internal/...`,
  `sofa/cmd/...`, or `sofa/tools/...`.
- **FR-009**: `web/**`, `MergeActor` business semantics, and the parallel-sibling-owned packages
  `internal/daprhost`, `internal/actor/relay`, `internal/actorspec`, `internal/actorrt`,
  `internal/specgen` MUST be untouched.
- **FR-010**: Every test that previously pinned behavior in the moved packages MUST move with its
  implementation so coverage is preserved.

## Success Criteria

- **SC-001**: `go build ./...`, `go vet ./...`, and `go test ./... -count=1 -p 1` pass.
- **SC-002**: `go run ./cmd/nibboundary ./nib/...` exits 0 with no `[NIB001]` findings.
- **SC-003**: `go run ./scripts/check-go-quality.go` passes end to end.
- **SC-004**: `gofmt -l .` is empty.
- **SC-005**: No diff under `web/`, `verification/`, `contracts/`, `internal/actor/`,
  `internal/daprhost/`, `internal/actor/relay/`, `internal/actorspec/`, `internal/actorrt/`, or
  `internal/specgen/`.

## Out of Scope

- Call-site migration away from the `internal/*` facades (slice 191).
- Moving `branch_ref.go` / `upstream_ref.go` into `nib/spec`.
- Any behavioral fix, performance change, or wire-format change.
