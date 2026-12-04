# Implementation Plan: `internal/third_party/wontonsched` core

**Feature Directory**: `specs/058-wontonsched-constraints-and-scoring/`

**Blueprint**: `docs/stage6/058-wontonsched-constraints-and-scoring.md`

**Input**: `specs/058-wontonsched-constraints-and-scoring/spec.md`

## Summary

Create one new, self-contained package `internal/third_party/wontonsched` under MPL-2.0
licence isolation, containing four source files and four matching test files: unit parsing
(`units.go`), CPU-id sets (`cpuset.go`), the constraint/affinity evaluator
(`constraints.go`) and capacity/ranking (`scoring.go`). Nothing outside the package and
`specs/058-*` changes, except the `go mod tidy` promotion of
`github.com/hashicorp/go-version` from indirect to direct.

## Technical Context

- **Language**: Go 1.27.3 (`module github.com/lonegunmanb/sofa`).
- **New package**: `internal/third_party/wontonsched` (package name `wontonsched`).
- **Dependencies**: standard library + `github.com/hashicorp/go-version v1.7.0`
  (already in `go.sum`).
- **Testing**: Tier 1 only — `testing` package, table-driven, zero processes, zero network.
- **Untouched**: `golden`, HCL schema, DAG planner, `internal/sandbox`, `internal/actor`,
  `internal/scheduler`, `web/`, `docs/`, `README.md`.

## File Plan

| File | Contents | ~LoC |
|------|----------|------|
| `LICENSE` | openwonton porting notice + full canonical MPL-2.0 text (verbatim from `go-version@v1.7.0/LICENSE`, leading HashiCorp copyright line dropped) | 360 |
| `units.go` | `DefaultFloorMilliCPU`, `DefaultFloorMemoryBytes`, `ParseMilliCPU`, `ParseMemoryBytes`, shared strict-decimal scanner, suffix table, overflow guards | 170 |
| `cpuset.go` | `CPUSet` type + 13 methods, `parseCPURangeToken`, canonical range formatter | 190 |
| `constraints.go` | `Constraint`, `Affinity`, `SupportedOperators`, `Validate`, `Evaluate`, `Matches`, `Score`, ordered comparison, set/version/regexp helpers | 240 |
| `scoring.go` | `ResourceTuple`, `ResourceRequest`, `NodeCandidate`, `ScoringStrategy`, constants, `AllocsFit`, `ScoreFitBinPack`, `ScoreFitSpread`, `ScoreCandidate`, `SelectCandidate` | 170 |
| `units_test.go` | `TestParseMilliCPU`, `TestParseMemoryBytes`, `TestDefaultFloors` | 130 |
| `cpuset_test.go` | parse/format/algebra/purity/nil-safety/error tables | 190 |
| `constraints_test.go` | operator table, missing-attribute table, numeric-comparison table, `Validate` rejection table, affinity scoring table | 260 |
| `scoring_test.go` | fit boundaries, binpack/spread ordering, GPU soft avoidance, anti-starvation, determinism, immutability | 240 |

## TDD Order (Constitution II)

1. RED `units_test.go` → GREEN `units.go`.
2. RED `cpuset_test.go` → GREEN `cpuset.go`.
3. RED `constraints_test.go` → GREEN `constraints.go` (+ `go mod tidy` promotion).
4. RED `scoring_test.go` → GREEN `scoring.go`.
5. REFACTOR shared numeric/clamp helpers only while every test stays green.

Each RED step is executed and its compile error recorded in `tasks.md` before the
corresponding implementation file is created.

## Constitution Check

| Principle | Verdict | Evidence |
|-----------|---------|----------|
| **I. Spec-First Delivery** | PASS | `spec.md`, `research.md`, `data-model.md`, `contracts/wontonsched-core.md`, `quickstart.md`, `checklists/requirements.md`, `plan.md` and `tasks.md` are written before any production Go file. Every frozen semantic is quoted from `docs/stage6/058-*.md` and the slice brief. |
| **II. Strict TDD** | PASS | `tasks.md` places a failing-test task before each implementation task; the RED compile errors are recorded verbatim; no production file is created before its test file. |
| **III. Pure Core & Real-Dependency Boundaries** | PASS | The package is pure compute: no `os/exec`, no filesystem, no network, no Dapr, no `golden`; it imports no `internal/...` package, so it cannot reach an infrastructure boundary. All tests are Tier 1. |
| **IV. Runtime Enforcement Over Prompt Trust** | PASS | GPU soft-avoidance, feasibility and licence/SPDX checks are deterministic code and grep gates, not prompt instructions. |
| **V. Single-Node & Distributed Parity** | PASS | Both execution modes will call the same in-process function; this slice stores no state, so there is nothing mode-specific to diverge. |
| **VI. Research-First & Surgical Sizing** | PASS | `research.md` records the upstream/licence/`go-version` investigations; the slice is one package with no HCL, device, registry or UI surface, and slice `059`/`060`/`066` remain untouched. |

**Complexity Tracking**: no violations, no exceptions requested.

## Verification Gates

```bash
gofmt -l .                                        # must print nothing
go vet ./...                                      # must exit 0
go test ./internal/third_party/wontonsched/... -count=1 -race
go test ./... -count=1                            # full Tier 1 suite
grep -L 'SPDX-License-Identifier: MPL-2.0' internal/third_party/wontonsched/*.go   # must print nothing
wc -l internal/third_party/wontonsched/LICENSE    # >= 350
```

Plus: no non-test import outside stdlib + `github.com/hashicorp/go-version`; every task in
`tasks.md` ticked.

## Risk Register

| Risk | Mitigation |
|------|-----------|
| Float rounding makes `"4.999"` → `5000` | integer milli-CPU arithmetic on a strict decimal scanner (`research.md` R4) |
| `used + req` overflows `int64` | `AllocsFit` compares `req <= allocatable - used` only |
| MPL files leak into MIT scope | one directory, per-file SPDX header, directory `LICENSE`, grep gate |
| `go mod tidy` pulls new modules | diff the module graph; only the `go-version` indirect marker may change |
| Ties make scheduling non-deterministic | explicit `HealthyGPUCount` then `ID` tie-break, index iteration only |
