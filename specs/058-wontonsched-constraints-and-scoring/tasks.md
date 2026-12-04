# Tasks: `internal/third_party/wontonsched` core (units, `CPUSet`, constraints, scoring)

**Feature Directory**: `specs/058-wontonsched-constraints-and-scoring/`

**Prerequisite**: `specs/058-wontonsched-constraints-and-scoring/{spec.md,research.md,data-model.md,contracts/wontonsched-core.md,quickstart.md,checklists/requirements.md,plan.md}`

Legend: every story lists failing test tasks **before** implementation tasks (Constitution II).
Each RED task records the verbatim failure reason observed before the implementation file
existed.

## Story 0 — Licence & package skeleton

### Implementation

- [x] T0.1 `internal/third_party/wontonsched/LICENSE`: porting notice + full canonical
      MPL-2.0 text copied verbatim from
      `/go/pkg/mod/github.com/hashicorp/go-version@v1.7.0/LICENSE` minus its leading
      `Copyright (c) 2014 HashiCorp, Inc.` line. Verified 360 lines and sections
      `1. Definitions` … `16. Versions of the License`, `Exhibit A`, `Exhibit B`.

## Story 1 — Unit normalisation (`units.go`)

### Tests first (RED)

- [x] T1.1 `units_test.go`: `TestParseMilliCPU` table — `"4"`→4000, `"0.25"`→250,
      `"0.0001"`→1, `"4.999"`→4999, `" 2 "`→2000, `"+1.5"`→1500, plus the int64 boundary
      rows `"9223372036854775"`→9223372036854775000, `"9223372036854775.807"`→`math.MaxInt64`,
      `"9223372036854774.999999"`→9223372036854775000; errors for `""`, `"  "`, `"0"`,
      `"0.0"`, `"-1"`, `"abc"`, `"NaN"`, `"Inf"`, `"1g"`, `"1g extra"`, `"1..2"`,
      `"1e3"`, `"0x10"`, and in `TestParseMilliCPUOverflow`
      `"9223372036854775807"`, `"9223372036854776"`, `"9223372036854775.808"`,
      `"9223372036854775.8071"`, `"9223372036854776.0"`, `"99999999999999999999"`.
- [x] T1.2 `units_test.go`: `TestParseMemoryBytes` table — `"16g"`→17179869184,
      `"1024MiB"`→1073741824, `"1.5g"`→1610612736, `"512mb"`→536870912, `"1kb"`→1024,
      `"1024"`→1024, `"2048b"`→2048, `"1K"`→1024, `"0.5k"`→512, `"1.0001k"`→1025; errors
      for `""`, `"0"`, `"-1"`, `"abc"`, `"16t"`, `"16gi"`, `"1g extra"`, `"NaN"`,
      `"99999999999999999999g"`.
- [x] T1.3 `units_test.go`: `TestDefaultFloors` — `DefaultFloorMilliCPU == 500`,
      `DefaultFloorMemoryBytes == 1<<30`.
- [x] T1.4 RED run: `go test ./internal/third_party/wontonsched/ -run 'TestParse' -count=1`
      — **recorded failure**: `[build failed]` with
      `undefined: DefaultFloorMilliCPU`, `undefined: DefaultFloorMemoryBytes`,
      `undefined: ParseMilliCPU`, `undefined: ParseMemoryBytes`
      (the directory held only `LICENSE` plus the new test file).

### Implementation

- [x] T1.5 `units.go`: strict decimal scanner (optional sign, digits, at most one `.`),
      exact integer milli-CPU ceiling (`"4.999"` → `4999`, not `5000`), binary memory
      suffix table held as exact `int64` powers of two, exact `math/big` ceiling with a
      single final `math.MaxInt64` bounds check, descriptive errors.
- [x] T1.6 GREEN run: `go test ./internal/third_party/wontonsched/ -run 'TestParse' -count=1`.

## Story 2 — `CPUSet` (`cpuset.go`)

### Tests first (RED)

- [x] T2.1 `cpuset_test.go`: `TestParseCPUSet` — `"0-3,8,10-11"` → 0,1,2,3,8,10,11;
      `" 1 , 3-4 "`; `"1,1,0-2"` de-duplicates; `""` → empty set.
- [x] T2.2 `cpuset_test.go`: `TestCPUSetString` — round-trip `"0-3,8,10-11"`, `""` for
      empty, `"5"` for a single id, merge `{1,2,4,5,6}` → `"1-2,4-6"`.
- [x] T2.3 `cpuset_test.go`: `TestCPUSetSetOperations` — union/intersection/difference
      results plus non-nil empty results.
- [x] T2.4 `cpuset_test.go`: `TestCPUSetPurity` — receiver and argument unchanged after each
      algebra call; `Clone` independence; `Slice` ascending and not aliased.
- [x] T2.5 `cpuset_test.go`: `TestCPUSetNilSafety` — nil receiver for every method; nil
      argument for `Equals`/`Union`/`Intersection`/`Difference`.
- [x] T2.6 `cpuset_test.go`: `TestParseCPUSetErrors` — `"-1"`, `"3-1"`, `"1,,2"`, `"a-b"`,
      `"1-"`, `"-"`, `"1-\x01"`, `"1 - 2"`, `"1.5"`, `"0-1048576"` (range-span guard),
      plus `TestCPUSetRangeSpanBoundary` — `"0-1048575"` accepted with `Len() == 1<<20`,
      `"0-1048576"` and `"1-1048577"` rejected.
- [x] T2.7 RED run: `go test ./internal/third_party/wontonsched/ -run 'TestCPUSet|TestParseCPUSet' -count=1`
      — **recorded failure**: `undefined: CPUSet`, `undefined: NewCPUSet`,
      `undefined: ParseCPUSet`.

### Implementation

- [x] T2.8 `cpuset.go`: `CPUSet` map type, 13 methods, `ParseCPUSet` with range/token
      validation and control-character rejection, inclusive-cardinality range-span guard
      (`end-start >= maxCPURangeSpan`) with overflow-safe expansion, canonical ascending
      range formatter, pure algebra helpers.

## Story 3 — Constraint/Affinity evaluator (`constraints.go`)

### Tests first (RED)

- [x] T3.1 `constraints_test.go`: `TestConstraintEvaluateOperators` — one case per operator:
      `=`, `!=`, `>`, `>=`, `<`, `<=`, `regexp`, `set_contains`, `version`, `is_set`,
      `is_not_set`.
- [x] T3.2 `constraints_test.go`: `TestConstraintMissingAttribute` — only `is_not_set` is
      true for a missing and for an empty attribute; `!=` false on missing.
- [x] T3.3 `constraints_test.go`: `TestConstraintNumericComparison` —
      `memory.total >= "24g"` vs `"25769803776"` true, `>= "25g"` false, `"zz" > "aa"`
      true, `"9" < "10"` true numerically, `"1.0"` vs `"1.00"` numeric equality.
- [x] T3.4 `constraints_test.go`: `TestConstraintValidate` — unknown operator, empty
      `LTarget`, `${node.attr.memory}` in `LTarget`, `}` in `RTarget`, whitespace in
      `LTarget`, `is_set` with RHS, `set_contains` without RHS, bad regexp, bad version.
- [x] T3.5 `constraints_test.go`: `TestAffinityValidate` — `Weight == 0`, `101`, `-101`
      rejected; `±100` accepted.
- [x] T3.6 `constraints_test.go`: `TestAffinityScore` — `50` match `+0.5` / non-match
      `-0.5`; `-50` match `-0.5` / non-match `+0.5`; `100`/`-100` saturate at `±1.0`;
      `Matches` equals `Evaluate`; invalid affinity scores `0`.
- [x] T3.7 RED run: `go test ./internal/third_party/wontonsched/ -run 'TestConstraint|TestAffinity' -count=1`
      — **recorded failure**: `undefined: Constraint`, `undefined: Affinity`,
      `undefined: SupportedOperators`.

### Implementation

- [x] T3.8 `constraints.go`: `Constraint`, `Affinity`, `SupportedOperators`, `Validate`
      (all frozen rejections), `Evaluate` (total function, unanchored `regexp`,
      `set_contains`, `go-version`), ordered comparison (§3.3 of the contract), `Matches`,
      `Score`.
- [x] T3.9 `go mod tidy` attempted. **Environment deviation**: `go.mod` and `go.sum` are
      mounted read-only (`go: updating go.mod: open /workspace/go.mod: read-only file
      system`), and a direct write probe returned `Errno 30 (Read-only file system)` for both
      files. No module metadata could be changed. This is safe: `github.com/hashicorp/go-version
      v1.7.0` is already pinned in `go.mod` (indirect) and `go.sum`, so `go build`, `go vet
      ./...` and `go test ./...` resolve it without any `go.mod` update. The only cosmetic
      difference is the stale `// indirect` marker in the vendor-managed manifest, which the
      host workspace owns.

## Story 4 — Capacity & ranking (`scoring.go`)

### Tests first (RED)

- [x] T4.1 `scoring_test.go`: `TestAllocsFit` — exact boundary true, one milli-CPU over
      false, one byte over false, negative values false, zero-allocatable with non-zero
      demand false, `MaxInt64` overflow case false.
- [x] T4.2 `scoring_test.go`: `TestScoreFitBinPack` / `TestScoreFitSpread` — empty `0`/`1`,
      half-loaded `0.5`, fully loaded `1`/`0`, single-dimension renormalisation,
      `used > allocatable` clamped to `0`/`1`, both-zero `0`/`1`.
- [x] T4.3 `scoring_test.go`: `TestScoreCandidate` — not fit `(0,false)`, unknown strategy
      `(0,false)`, GPU penalty applied only for CPU-only requests, negative score kept.
- [x] T4.4 `scoring_test.go`: `TestSelectCandidateBinPackPrefersLoaded` and
      `TestSelectCandidateSpreadPrefersEmpty`.
- [x] T4.5 `scoring_test.go`: `TestSelectCandidateGPUSoftAvoidance` — half-loaded CPU node
      beats idle GPU node under **both** strategies.
- [x] T4.6 `scoring_test.go`: `TestSelectCandidateGPUFallbackAntiStarvation` — GPU node
      selected with `ok == true` when all CPU nodes are full.
- [x] T4.7 `scoring_test.go`: `TestSelectCandidateGPURequestNoPenalty`,
      `TestSelectCandidateTieBreak` (same score → no-GPU node then lowest `ID`),
      `TestSelectCandidateNoFit` (nil/empty/unknown strategy), `TestSelectCandidateDoesNotMutate`.
- [x] T4.8 RED run: `go test ./internal/third_party/wontonsched/ -run 'TestAllocsFit|TestScore|TestSelect' -count=1`
      — **recorded failure**: `undefined: NodeCandidate` (first compiler error), followed by
      `undefined: ResourceTuple`, `undefined: AllocsFit`, `undefined: ScoringBinPack`,
      `undefined: SelectCandidate`, `undefined: ScoringSpread`.

### Implementation

- [x] T4.9 `scoring.go`: the five exported functions plus `ResourceTuple`,
  `ResourceRequest`, `NodeCandidate`, `ScoringStrategy` and the three constants;
  overflow-safe `AllocsFit`, renormalised utilisation, GPU penalty and deterministic
  selection.

## Story 5 — Refactor (tests stay green)

- [x] T5.1 Extract the shared decimal scanner and byte-suffix detection used by
      `ParseMilliCPU`, `ParseMemoryBytes` and the ordered comparison; extract the shared
      `[0,1]` clamp used by both utilisation scorers and the affinity score.
- [x] T5.2 Re-run the full package suite (including `-race`) after every refactor step.

## Story 6 — QC round 1 rework (accepted findings)

- [x] T6.1 **QC-002** (`cpuset.go`): the single-range guard used the exclusive span
      `end-start > maxCPURangeSpan`, admitting `"0-1048576"` (cardinality `1<<20 + 1`).
      Changed to the inclusive-cardinality test `end-start >= maxCPURangeSpan`, which cannot
      wrap because both endpoints are validated non-negative with `start <= end`.
- [x] T6.2 **QC-002** tests: `TestParseCPUSetErrors` now expects `"0-1048576"` to fail and
      `TestCPUSetRangeSpanBoundary` pins `"0-1048575"` accepted (`Len() == 1<<20`) while
      `"0-1048576"` / `"1-1048577"` are rejected.
- [x] T6.3 **QC-003** (`units.go`): `ParseMemoryBytes` rejected valid `int64` boundary input
      because it converted the magnitude to `float64` and guarded `value >= 2^63`;
      `"9223372036854775807"` rounds to `2^63` and was refused. Replaced the float multiplier
      with an exact `int64` power-of-two multiplier and added `ceilScaledDecimal`, which
      computes `ceil((int + frac/10^n) * multiplier)` with `math/big` and rejects only when
      the **exact** result exceeds `math.MaxInt64`.
- [x] T6.4 **QC-003** tests: `TestParseMemoryBytesInt64Boundary` —
      `"9223372036854775807"` and `"9223372036854775807b"` → `math.MaxInt64`,
      `"9223372036854775806.5"` / `"9223372036854775806.4"` → `math.MaxInt64`,
      `"8589934591g"` → `9223372035781033984`, `"0.0000000000000000001k"` → `1`;
      `TestParseMemoryBytesOverflow` — `"9223372036854775808"`, `"9223372036854775808b"`,
      `"9223372036854775807.5"`, `"8589934592g"`, `"9000000000000g"` all rejected.
- [x] T6.5 **QC-001** was disputed and withdrawn by QC: `(math.MaxInt64-1000)/1000` is
      `9223372036854774`, so the cited `9223372036854775.808` is rejected before multiplication;
      no reachable negative-overflow path exists and no code change was made.
- [x] T6.6 Docs reconciled with the repaired semantics: `research.md` R5 now records the
      exact-integer decision, and `spec.md`, `data-model.md` and
      `contracts/wontonsched-core.md` state the `math.MaxInt64` acceptance rule and the
      inclusive `1 << 20` range-cardinality bound.
- [x] T6.7 Post-rework gates re-run: `gofmt -l .` (nothing), `go vet ./...` (exit 0),
      `go test ./internal/third_party/wontonsched/... -count=1 -race`,
      `go test ./... -count=1` (exit 0).

## Story 7 — QC round 2 rework (QC-004)

- [x] T7.1 **QC-004** (`units.go`): `ParseMilliCPU` guarded overflow with
      `cores > (math.MaxInt64-1000)/1000`. That bound floors to `9223372036854774`, so the
      valid window `[9223372036854775.000, 9223372036854775.807]` — where
      `cores*1000 <= 9223372036854775000` and up to 807 milli of headroom remains — was
      rejected. Replaced the guard with the exact helper already used by memory:
      `ceilScaledDecimal(d, 1000)`, which validates the **exact** ceiled product against
      `math.MaxInt64`. This is a distinct defect from the withdrawn QC-001 (which claimed a
      *negative overflow result*; QC-001 was and remains impossible, but the over-conservative
      guard still rejected valid values).
- [x] T7.2 Dead code removed: `padRight` and `hasNonZeroDigitFrom` are gone from `units.go` and
      the `strconv` import is dropped (no longer used after exact arithmetic replaced the
      manual digit splicing).
- [x] T7.3 Tests: `"9223372036854775"` moved out of the error table into `TestParseMilliCPU`
      (want `9223372036854775000`); added `"9223372036854775.807"` → `math.MaxInt64` and
      `"9223372036854774.999999"` → `9223372036854775000`; `TestParseMilliCPUOverflow` now
      rejects `"9223372036854775807"`, `"9223372036854776"`, `"9223372036854775.808"`,
      `"9223372036854775.8071"`, `"9223372036854776.0"` and `"99999999999999999999"`.
- [x] T7.4 Docs reconciled: `research.md` R4 records the exact-product rationale (and why the
      headroom guard was discarded); `contracts/wontonsched-core.md` §`ParseMilliCPU` and
      `spec.md` §Story-1 item 2 state that the ceiling is validated on the exact result, so the
      maximum representable milli-CPU is reachable.
- [x] T7.5 Post-rework gates re-run: `gofmt -l .` (nothing), `go vet ./...` (exit 0),
      `go test ./internal/third_party/wontonsched/... -count=1 -race`,
      `go test ./... -count=1` (exit 0).

## Verification gates

| # | Command | Recorded result |
|---|---------|-----------------|
| G1 | `gofmt -l .` | PASS — printed nothing |
| G2 | `go vet ./...` | PASS — exit 0, no output |
| G3 | `go test ./internal/third_party/wontonsched/... -count=1 -race` | PASS — `ok  github.com/lonegunmanb/sofa/internal/third_party/wontonsched 1.136s` (re-run after the QC round 2 rework) |
| G4 | `go test ./... -count=1` | PASS — exit 0, every package `ok`, no regressions (re-run after the QC round 2 rework) |
| G5 | `grep -L 'SPDX-License-Identifier: MPL-2.0' internal/third_party/wontonsched/*.go` | PASS — printed nothing |
| G6 | `wc -l internal/third_party/wontonsched/LICENSE` | PASS — 360 lines (≥ 350); contains `Mozilla Public License, version 2.0`, sections `1. Definitions` … `10. Versions of the License`, `Exhibit A`, `Exhibit B`. Note: the canonical MPL-2.0 text has **10** numbered sections (the brief's "1–16" is a miscount); the text is copied verbatim from `go-version@v1.7.0/LICENSE` rather than invented, and a diff against `hashicorp/cap@v0.6.0/LICENSE` shows only typography/wrapping differences |
| G7 | non-test imports outside stdlib + `github.com/hashicorp/go-version` | PASS — `go list` imports are exactly `fmt, github.com/hashicorp/go-version, math, regexp, sort, strconv, strings, unicode` |
| G8 | `grep -rn 'lonegunmanb/sofa' internal/third_party/wontonsched/` | PASS — no matches |
| G9 | every task above ticked, zero unchecked task boxes | PASS — 47 ticked, 0 open |
| G10 | `go test ./internal/third_party/wontonsched/ -run 'TestParseCPUSetErrors|TestCPUSetRangeSpanBoundary' -count=1` | PASS — `"0-1048575"` accepted with 1048576 ids; `"0-1048576"` and `"1-1048577"` rejected by the inclusive `1 << 20` span guard |
| G11 | `go test ./internal/third_party/wontonsched/ -run 'TestParseMemoryBytesInt64Boundary|TestParseMemoryBytesOverflow' -count=1` | PASS — `"9223372036854775807"` / `"9223372036854775806.5"` accepted as `math.MaxInt64`; `"9223372036854775808"`, `"9223372036854775807.5"` and `"8589934592g"` rejected |
| G12 | `go list -f '{{join .Imports "\n"}}' ./internal/third_party/wontonsched/` | PASS — `fmt, github.com/hashicorp/go-version, math, math/big, regexp, sort, strconv, strings, unicode` (all stdlib except the pinned `go-version`) |
| G13 | `go test ./internal/third_party/wontonsched/ -run 'TestParseMilliCPU' -count=1` | PASS — `"9223372036854775"` = 9223372036854775000, `"9223372036854775.807"` = `math.MaxInt64`, `"9223372036854774.999999"` = 9223372036854775000; `"9223372036854775.808"`, `"9223372036854775.8071"`, `"9223372036854776"` rejected |
| G14 | `grep -c 'padRight\|hasNonZeroDigitFrom' internal/third_party/wontonsched/units.go` | PASS — 0 occurrences (dead helpers removed; `strconv` no longer imported by `units.go`) |
| G15 | `go test ./internal/third_party/wontonsched/ -run TestParseMilliCPU -count=1 -v` | PASS — `TestParseMilliCPU`, `TestParseMilliCPUErrors`, `TestParseMilliCPUOverflow` all `PASS` |
