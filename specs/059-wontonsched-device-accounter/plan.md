# Implementation Plan: `internal/third_party/wontonsched` Device Models + `DeviceAccounter`

**Feature Directory**: `specs/059-wontonsched-device-accounter/`

**Blueprint**: `docs/stage6/059-wontonsched-device-accounter.md`

**Input**: `specs/059-wontonsched-device-accounter/spec.md`

## Summary

Add two source files and two matching test files to the existing, MPL-2.0-isolated
`internal/third_party/wontonsched` package:

- `devices.go` — `NodeDeviceGroup`, `DeviceInstance`, `RequestedDevice`, hierarchical
  name matching, built-in/group attribute merge, and constraint filtering.
- `device_accounter.go` — `DeviceAssignment`, `DeviceAccounter`, `NewDeviceAccounter`,
  `Assign` (atomic, affinity-ranked, health-aware) and `Allocated`.

Nothing outside the package and `specs/059-*` changes. No new module dependency, no
`go.mod`/`go.sum` churn, no `LICENSE` change, no `web/` change.

## Technical Context

- **Language**: Go 1.27.3 (`module github.com/lonegunmanb/sofa`).
- **Package**: `internal/third_party/wontonsched` (existing).
- **Dependencies**: standard library only (`sort`, `strings`); reuses `058`'s
  `Constraint`, `Affinity` and their `Evaluate`/`Score` methods.
- **Testing**: Tier 1 only — `testing`, table-driven, `reflect.DeepEqual`, zero processes,
  zero network, zero clocks, zero randomness.
- **Untouched**: `golden`, HCL schema, DAG planner, `internal/sandbox`, `internal/actor`,
  `internal/scheduler`, `web/`, `docs/`, `README.md`, `LICENSE`, `go.mod`, `go.sum`.

## File Plan

| File | Contents | ~LoC |
|------|----------|------|
| `devices.go` | `NodeDeviceGroup`, `DeviceInstance`, `RequestedDevice`, `parseDeviceName`, `MatchesName`, `DeviceAttributes`, `Satisfies` | 110 |
| `device_accounter.go` | `DeviceAssignment`, `DeviceAccounter`, `NewDeviceAccounter`, `Assign`, `Allocated`, candidate ranking | 150 |
| `devices_test.go` | name grammar, `MatchesName` table, attribute merge/aliasing, `Satisfies`, JSON round-trip | 220 |
| `device_accounter_test.go` | partial lease, mixed models (constraint/affinity), MIG coexistence, unhealthy skip, insufficient count, no double allocation, atomic failure, invalid count/name, determinism, nil safety | 330 |

## TDD Order (Constitution II)

1. RED `devices_test.go` → GREEN `devices.go`.
2. RED `device_accounter_test.go` → GREEN `device_accounter.go`.
3. REFACTOR shared helpers (name parsing, candidate ranking) only while every test stays
   green.

Each RED step is executed and its compile error recorded in `tasks.md` before the
corresponding implementation file is created.

## Constitution Check

| Principle | Verdict | Evidence |
|-----------|---------|----------|
| **I. Spec-First Delivery** | PASS | `spec.md`, `research.md`, `data-model.md`, `contracts/device-accounter.md`, `quickstart.md`, `checklists/requirements.md`, `plan.md` and `tasks.md` are written before any production Go file. Every frozen semantic is quoted from `docs/stage6/059-*.md` and the slice brief. |
| **II. Strict TDD** | PASS | `tasks.md` places a failing-test task before each implementation task; the RED compile errors are recorded verbatim; no production file is created before its test file. |
| **III. Pure Core & Real-Dependency Boundaries** | PASS | The package is pure compute: no `os/exec`, no filesystem, no network, no Dapr, no `golden`; it imports no `internal/...` package. All tests are Tier 1. |
| **IV. Runtime Enforcement Over Prompt Trust** | PASS | Healthy-instance filtering, constraint feasibility, affinity ranking and atomicity are deterministic code and grep gates, not prompt instructions. |
| **V. Single-Node & Distributed Parity** | PASS | Both execution modes call the same in-process allocator; this slice stores no mode-specific state. |
| **VI. Research-First & Surgical Sizing** | PASS | `research.md` records the upstream/licence/`058`-reuse investigations; the slice is two files in one package with no HCL, probe, CDI, registry or UI surface. |

**Complexity Tracking**: no violations, no exceptions requested.

## Verification Gates

```bash
gofmt -l .                                        # must print nothing
go vet ./...                                      # must exit 0
go test ./internal/third_party/wontonsched/ -count=1 -race
go test ./... -count=1                            # full Tier 1 suite
grep -L 'SPDX-License-Identifier: MPL-2.0' internal/third_party/wontonsched/devices*.go internal/third_party/wontonsched/device_accounter*.go   # prints nothing
git diff --stat go.mod go.sum internal/third_party/wontonsched/LICENSE   # empty
grep -nE '"(os/exec|net|time|math/rand)"' internal/third_party/wontonsched/devices*.go internal/third_party/wontonsched/device_accounter*.go   # prints nothing
go test ./internal/third_party/wontonsched/ -cover -count=1   # >= 90%
```

Plus: every task in `tasks.md` ticked.

## Risk Register

| Risk | Mitigation |
|------|-----------|
| Affinity ties make selection non-deterministic | explicit group-score desc → group-index asc → ID asc tie-break (`research.md` R4) |
| A failed request list reserves capacity | plan against a local occupied-set copy and commit once (`research.md` R5) |
| Caller mutates probe snapshot after construction | deep copy at construction (`research.md` R6) |
| Group `Attributes` spoof `vendor`/`type`/`model` | built-ins written last and authoritative (`data-model.md` §6) |
| Duplicate IDs across groups double-allocate | global occupied set keyed by ID |
| MPL files leak into MIT scope | one directory, per-file SPDX header, directory `LICENSE` untouched, grep gate |
| Malformed name panics | `parseDeviceName` returns `ok == false`; total function |
