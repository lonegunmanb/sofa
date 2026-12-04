# Feature Specification: `internal/third_party/wontonsched` Units, `CPUSet`, Constraint/Affinity Evaluator, `AllocsFit` + BinPack/Spread/GPU Soft-Avoidance Scoring

**Feature Directory**: `specs/058-wontonsched-constraints-and-scoring/`

**Created**: 2026-12-03

**Status**: Implemented by this slice

**Blueprint**: `docs/stage6/058-wontonsched-constraints-and-scoring.md` (verbatim authority)

## Goal

Provide an **isolated, pure-compute** Go package that gives the multi-dimensional
`ProcessRegistryActor` scheduler (slice `066`) and the device accounter (slice `059`) the
deterministic primitives they need:

1. **Unit normalisation** — cores → integer milli-CPU and human memory strings → integer
   bytes, with binary (1024) semantics matching the `sandbox` block, plus the default
   bookkeeping floor constants (`500m`, `1 GiB`).
2. **`CPUSet`** — a canonical, parseable, set-algebra-capable CPU-id collection so the
   scheduler can materialise/merge CPU pinning ranges.
3. **`Constraint` / `Affinity`** — a Nomad-style hard-feasibility evaluator and soft
   preference scorer over a flat `map[string]string` attribute table, supporting exactly the
   full frozen operator set.
4. **Capacity + ranking** — `AllocsFit` feasibility, `ScoreFitBinPack` / `ScoreFitSpread`
   normalised utilisation scores in `[0, 1]`, and GPU soft-avoidance so a CPU-only workload
   never burns a healthy GPU node while a suitable CPU node is free, yet is still scheduled
   onto a GPU node rather than starved when nothing else fits.

The scheduler therefore becomes **deterministic**: identical inputs always yield the same
feasibility verdict and the same ranked choice.

## Non-Goals

- **No device accounting.** `DeviceAccounter`, `NodeDeviceGroup`, MIG instances and
  device-level constraint filtering are slice `059`.
- **No HCL decoding.** Registering `constraint`/`affinity` blocks or `resources.device` on
  the `sandbox` block is slice `060`; this package only consumes already-decoded values.
- **No runtime I/O.** No `os/exec`, no container runtime, no Dapr, no filesystem access, no
  goroutines, no clocks, no randomness.
- **No registry wiring.** `ProcessRegistryActor`, `--scheduler-alg` plumbing, drain
  reservation and host probing are slices `061`/`062`/`066`.
- **No `golden` re-implementation.** No HCL schema, DAG, `for_each`/`depends_on`/`dynamic`
  behaviour is touched.
- **No web/UI change.** No `web/` file is modified.

## User / Operator Stories

### Story 1 — Operators get trustworthy numbers from configuration text

As an operator writing `resources { cpu = "0.25" memory = "1.5g" }` I need the scheduler to
see exactly `250` milli-CPU and `1610612736` bytes so reservations are never silently
rounded down and a node is never oversubscribed.

**Acceptance scenarios**

1. `ParseMilliCPU("4")` → `4000`; `"0.25"` → `250`; `"0.0001"` → `1` (never `0`);
   `"4.999"` → `4999` (no float rounding drift).
2. `ParseMilliCPU` returns an error (never a partial value) for `""`, `"0"`, `"-1"`,
   `"abc"`, `"1g extra"`, `"NaN"`, `"Inf"`, and for any input whose **exact** ceiled
   milli-CPU result exceeds `int64` (`"9223372036854775.808"`, `"9223372036854776"`).
   The ceiling is validated on the exact result, so the maximum representable value is
   reachable: `"9223372036854775"` → `9223372036854775000` and `"9223372036854775.807"`
   → `math.MaxInt64`.
3. `ParseMemoryBytes("16g")` → `17179869184`; `"1024MiB"` → `1073741824`;
   `"1.5g"` → `1610612736`; `"512mb"` → `536870912`; `"1kb"` → `1024`;
   `"1024"` → `1024`.
4. `ParseMemoryBytes` errors for `""`, `"0"`, `"-1"`, `"16t"`, `"16gi"`, `"1g extra"`,
   `"abc"`, and any input whose **exact** ceiled byte result exceeds `int64`
   (`"9223372036854775808"`, `"8589934592g"`); `"9223372036854775807"` and
   `"9223372036854775806.5"` are valid and equal `math.MaxInt64` (the boundary is decided
   on exact integer arithmetic, never a `float64` round-trip).

### Story 2 — The scheduler can express and merge CPU pinning ranges

As the scheduler I need to parse `"0-3,8,10-11"`, merge sets and print them back
canonically, without ever mutating inputs.

**Acceptance scenarios**

1. `ParseCPUSet("0-3,8,10-11").Slice()` → `[0 1 2 3 8 10 11]`, and `.String()` on it →
   `"0-3,8,10-11"`.
2. Duplicate ids and overlapping ranges are de-duplicated (`"1,1,0-2"` → `{0,1,2}`); spaces
   are tolerated (`" 1 , 3-4 "`); the empty string yields the empty set with no error.
3. `Union`/`Intersection`/`Difference` are pure: receiver and argument are unchanged and
   the result is always non-nil; nil receivers and nil arguments are safe.
4. `ParseCPUSet` errors for `"-1"`, `"3-1"`, `"1,,2"`, `"a-b"`, `"1-"`, `"-"`, any token
   containing a control character, and any single range whose inclusive cardinality exceeds
   `1 << 20` ids (`"0-1048575"` is the widest accepted range; `"0-1048576"` is rejected).

### Story 3 — Hard feasibility from node attributes

As an operator I declare `constraint { attribute = "os" operator = "=" value = "linux" }` and
expect infeasible nodes to be rejected deterministically, with no interpolation shells.

**Acceptance scenarios**

1. Every frozen operator is evaluated exactly as specified (see
   `contracts/wontonsched-core.md` §3): `=`, `!=`, `>`, `>=`, `<`, `<=`, `regexp`,
   `set_contains`, `version`, `is_set`, `is_not_set`.
2. `memory.total >= "24g"` is **true** for `"25769803776"`; `>= "25g"` is false; `"zz" > "aa"`
   is true lexicographically.
3. `runtime = "podman, host"` satisfies `set_contains "host"` but not `set_contains "nvidia"`.
4. `version >= 1.2.0` is true for `"1.4.0"`; an attribute that is not a version yields
   `false` (no panic).
5. Missing or empty attribute values: **only** `is_not_set` is true; `!=` is `false` for a
   missing key.
6. `Validate` rejects `${...}` in `LTarget`/`RTarget`, whitespace in `LTarget`, unknown
   operators, `is_set` with a non-empty `RTarget`, `set_contains` with an empty `RTarget`,
   an uncompilable `regexp` and an unparsable `version` constraint.
7. `Evaluate` never panics: an unvalidated or malformed constraint simply returns `false`.

### Story 4 — Soft preferences rank feasible nodes

As an operator I add `affinity { attribute = "meta.pool" operator = "=" value = "gpu-ci"
weight = 80 }` and expect feasible nodes to be ordered, not excluded.

**Acceptance scenarios**

1. `Affinity.Score` is `+Weight/100` on match and `-Weight/100` on non-match:
   `+0.5`/`-0.5` for weight `50`, `-0.5`/`+0.5` for weight `-50`, exactly `±1.0` at
   weight `±100`; always within `[-1, 1]`.
2. `Affinity.Matches` is identical to `Constraint.Evaluate`.
3. `Affinity.Validate` rejects `Weight == 0` and `|Weight| > 100` in addition to every
   `Constraint` rule.

### Story 5 — Capacity fit, bin-pack/spread ranking and GPU soft-avoidance

As an operator with mixed CPU-only and GPU nodes I expect CPU-only jobs to prefer CPU
nodes, GPU jobs to be allowed on GPU nodes, and no job to starve.

**Acceptance scenarios**

1. `AllocsFit` is true exactly at the boundary (`used + req == allocatable`) and false one
   byte/milli-CPU over; negative values and a zero-allocatable dimension with non-zero
   demand are never a fit.
2. `ScoreFitBinPack` prefers the half-loaded node over the empty node; `ScoreFitSpread`
   prefers the empty node over the half-loaded node. Both are in `[0, 1]`; with both
   allocatable dimensions zero, BinPack is `0` and Spread is `1`.
3. A non-GPU request prefers a half-loaded CPU-only node over an idle healthy-GPU node
   under **both** strategies (under `spread` the tie is resolved in favour of the node
   without healthy GPUs).
4. When every CPU-only node is too full, the GPU node is still selected with
   `ok == true` and a possibly **negative** score (anti-starvation).
5. A GPU-requesting workload is not penalised.
6. Unknown strategies, nil/empty node lists and infeasible-everywhere inputs return
   `(zero, false)`; the input slice is never mutated.

## Frozen Invariants

1. **Isolation**: the package imports only the standard library plus
   `github.com/hashicorp/go-version` — it never imports another
   `github.com/lonegunmanb/sofa/...` package, and never performs I/O.
2. **Licence**: every `.go` file starts with the MPL-2.0 SPDX/copyright header; `LICENSE`
   carries the full canonical MPL-2.0 text; the root repository stays MIT.
3. **Integer capacity arithmetic**: milli-CPU and bytes are `int64`; feasibility uses
   overflow-safe comparison (`req <= allocatable - used`), never `used + req` addition.
4. **Determinism**: no maps are iterated for ordering decisions; ties break on
   `HealthyGPUCount` then lexicographic `ID`.
5. **Panic-freedom**: `Constraint.Evaluate`, `Affinity.Score`, `ScoreCandidate` and
   `SelectCandidate` are total functions over their declared domains.
6. **API freeze**: exported names/signatures match `contracts/wontonsched-core.md`
   exactly; slice `059` reuses `Constraint{LTarget, Operand, RTarget}` and
   `Affinity{Constraint, Weight}` verbatim.

## Measurable Acceptance Scenarios (from blueprint §4)

| # | Blueprint requirement | Verification |
|---|-----------------------|--------------|
| A1 | `"4"`→`4000`, `"0.25"`→`250` milli-CPU; decimals round **up** to ≥1m | `TestParseMilliCPU` |
| A2 | `"16g"`, `"1024MiB"`, `"1.5g"` exact binary bytes; invalid input errors | `TestParseMemoryBytes` |
| A3 | `CPUSet` parse/format/union/intersection/difference + purity | `TestParseCPUSet`, `TestCPUSetString`, `TestCPUSetSetOperations`, `TestCPUSetPurity` |
| A4 | Every frozen constraint operator table-tested | `TestConstraintEvaluateOperators` |
| A5 | `memory.total >= "24g"` vs `"25769803776"`, `runtime set_contains "host"`, `version >= 1.2.0`, `regexp`, `is_set`/`is_not_set` | `TestConstraintEvaluateOperators`, `TestConstraintNumericComparison` |
| A6 | `${...}` shell rejection, `Weight` bounds | `TestConstraintValidate`, `TestAffinityValidate` |
| A7 | Affinity ±weight scoring | `TestAffinityScore` |
| A8 | BinPack prefers loaded, Spread prefers empty | `TestScoreFitBinPack`, `TestScoreFitSpread`, `TestSelectCandidateBinPackPrefersLoaded`, `TestSelectCandidateSpreadPrefersEmpty` |
| A9 | CPU job prefers CPU node; GPU fallback still `ok == true` | `TestSelectCandidateGPUSoftAvoidance`, `TestSelectCandidateGPUFallbackAntiStarvation` |
| A10 | GPU request is not penalised | `TestSelectCandidateGPURequestNoPenalty` |

## Edge / Failure Cases

- Zero-byte and zero-milli-CPU allocations are legal requests (`req == 0`) as long as the
  dimension is not negative.
- A node with `Allocatable.MilliCPU == 0` contributes no CPU weight; if both dimensions are
  zero the candidate can never fit a non-zero request but its base score is still defined.
- Constraint attribute values may contain `,` (sets), spaces (trimmed per element) and
  version strings; they are never trimmed for `=`/`!=`.
- `regexp` is unanchored (`MatchString`), matching upstream behaviour.
