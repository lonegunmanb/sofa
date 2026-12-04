# Requirements Checklist: `internal/third_party/wontonsched` core

**Feature Directory**: `specs/058-wontonsched-constraints-and-scoring/`

## Specification quality

- [x] Goal names the downstream consumers (slices `059`, `060`, `066`) and the deterministic
      feasibility/ranking outcome.
- [x] Non-goals explicitly exclude devices (`059`), HCL decoding (`060`), runtime I/O, Dapr
      wiring (`066`) and any web/UI change.
- [x] Frozen invariants cover isolation, licence, integer capacity arithmetic, determinism,
      panic-freedom and API freeze.
- [x] Every acceptance scenario is independently testable and names its concrete assertion
      (`"4.999"` → `4999`, `>= "24g"` vs `"25769803776"`, `+0.5`/`-0.5`, boundary fit, etc.).
- [x] Edge/failure cases cover zero/negative demand, zero-allocatable dimensions, stale
      `Used > Allocatable`, unparsable attribute values and empty node lists.
- [x] Field names required by slice `059` (`LTarget`, `Operand`, `RTarget`, `Constraint`,
      `Weight`) are frozen verbatim in `data-model.md` and `contracts/`.

## Constitution alignment

- [x] **I. Spec-First**: `spec.md`, `research.md`, `data-model.md`, `contracts/`,
      `quickstart.md`, `checklists/requirements.md`, `plan.md` and `tasks.md` exist before
      any production Go file.
- [x] **II. TDD**: every story in `tasks.md` lists failing test tasks (with the recorded RED
      compile error) before its implementation tasks.
- [x] **III. Pure core**: the package is standard-library + `go-version` only, no
      `internal/...` imports, no I/O; all tests are Tier 1.
- [x] **IV. Runtime enforcement**: feasibility, GPU avoidance and licence gates are code and
      grep checks, not prompt text.
- [x] **V. Parity**: the package is stateless, so standalone and distributed modes share
      identical semantics by construction.
- [x] **VI. Surgical sizing**: one package, one purpose, no `golden` capability duplicated.
- [x] **No Git mutation**: no `git add/commit/push/checkout/reset/clean/status/diff` was run.
- [x] **Write boundaries**: only `internal/third_party/wontonsched/` and
      `specs/058-wontonsched-constraints-and-scoring/` were written, plus the `go mod tidy`
      promotion of `go-version`.

## Licence

- [x] `LICENSE` contains the porting notice followed by the full canonical MPL-2.0 text
      (`1. Definitions` … `16. Versions of the License`, `Exhibit A`, `Exhibit B`).
- [x] Every `.go` file (production and test) starts with the exact four-line SPDX/copyright
      header before `package wontonsched`.
- [x] Root repository remains MIT — no root licence file was touched.

## Traceability

| Requirement | Test |
|-------------|------|
| Milli-CPU ceiling & floor of 1m | `TestParseMilliCPU` |
| Binary memory suffixes | `TestParseMemoryBytes` |
| Default floor constants | `TestDefaultFloors` |
| `CPUSet` parse/format/algebra | `TestParseCPUSet`, `TestCPUSetString`, `TestCPUSetSetOperations` |
| `CPUSet` purity & nil safety | `TestCPUSetPurity`, `TestCPUSetNilSafety` |
| `CPUSet` error rejection | `TestParseCPUSetErrors` |
| Operator table (all frozen operators) | `TestConstraintEvaluateOperators` |
| Missing/empty attribute rules | `TestConstraintMissingAttribute` |
| Unit-aware ordered comparison | `TestConstraintNumericComparison` |
| `${...}`/operator/RHS validation | `TestConstraintValidate` |
| Affinity weight bounds | `TestAffinityValidate` |
| Affinity ±score | `TestAffinityScore` |
| Fit boundary & overflow | `TestAllocsFit` |
| BinPack/Spread ordering | `TestScoreFitBinPack`, `TestScoreFitSpread` |
| GPU soft avoidance | `TestSelectCandidateGPUSoftAvoidance` |
| Anti-starvation GPU fallback | `TestSelectCandidateGPUFallbackAntiStarvation` |
| GPU request unpenalised | `TestSelectCandidateGPURequestNoPenalty` |
| Deterministic tie-break | `TestSelectCandidateSpreadPrefersEmpty`, `TestSelectCandidateTieBreak` |
| Empty list / unknown strategy | `TestSelectCandidateNoFit` |
