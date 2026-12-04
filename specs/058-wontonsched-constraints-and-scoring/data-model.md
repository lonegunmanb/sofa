# Data Model: `internal/third_party/wontonsched` core

**Feature Directory**: `specs/058-wontonsched-constraints-and-scoring/`

All models are **value types** in package `wontonsched`. None of them holds a map, a
channel, a mutex, a clock or an I/O handle, so every one of them is copyable, comparable
(except `CPUSet`, which is a map type) and safe for concurrent reads.

## 1. `ResourceTuple` — a (CPU, memory) capacity vector

| Field | Type | Meaning | Validation |
|-------|------|---------|------------|
| `MilliCPU` | `int64` | thousandths of a core | must be `>= 0` to be usable in `AllocsFit`/scoring |
| `MemoryBytes` | `int64` | bytes | must be `>= 0` to be usable in `AllocsFit`/scoring |

- **Invariant**: negative values are representable but never feasible — `AllocsFit` returns
  `false` when any of the six inputs is negative.
- **Derived**: utilisation `u_d = clamp(used_d / allocatable_d, 0, 1)`; only dimensions with
  `allocatable_d > 0` participate.

## 2. `ResourceRequest` — a workload demand

| Field | Type | Meaning | Validation |
|-------|------|---------|------------|
| `ResourceTuple` | embedded | requested CPU/memory | as above |
| `RequestsGPU` | `bool` | workload explicitly wants a GPU | disables GPU soft-avoidance when `true` |

- **Invariant**: `RequestsGPU == false` means "CPU-only workload"; it does not forbid
  landing on a GPU node, it only applies the soft penalty.

## 3. `NodeCandidate` — a schedulable node snapshot

| Field | Type | Meaning | Validation |
|-------|------|---------|------------|
| `ID` | `string` | stable node identity, used as the final tie-break (ascending) | must be unique within one `SelectCandidate` call |
| `Allocatable` | `ResourceTuple` | total schedulable capacity | one or both dimensions may be `0` (dimension excluded) |
| `Used` | `ResourceTuple` | committed capacity from active leases | may exceed `Allocatable` for a stale snapshot → clamped in scoring, infeasible in `AllocsFit` when `Used + Req` overflows the total |
| `HealthyGPUCount` | `int` | number of healthy GPU instances | `> 0` triggers GPU soft-avoidance for CPU-only requests |

- **Invariant**: the struct carries **no** device identity data; slice `059` owns
  `DeviceInstance`/`DeviceAccounter`.
- **Derived**: score = `strategy_score(Allocatable, Used)` and, when applicable,
  `- GPUSoftAvoidancePenalty`.

## 4. `ScoringStrategy` — algorithm selector

| Constant | Value | Semantics |
|----------|-------|-----------|
| `ScoringBinPack` | `"binpack"` | weighted mean utilisation; fuller = higher |
| `ScoringSpread` | `"spread"` | `1 - weighted mean utilisation`; emptier = higher |

- **Validation**: any other value makes `ScoreCandidate`/`SelectCandidate` return
  `(zero, false)`. The type is a `string` so slice `066` can map `--scheduler-alg` directly.
- **Constant**: `GPUSoftAvoidancePenalty float64 = 0.5`.

## 5. `Constraint` — a hard feasibility predicate

| Field | Type | Meaning | Validation (all enforced by `Validate`) |
|-------|------|---------|------------------------------------------|
| `LTarget` | `string` | attribute key, e.g. `"os"`, `"memory.total"`, `"runtime"` | non-empty; no `"${"`; no `"}"`; no whitespace |
| `Operand` | `string` | one of `SupportedOperators` | must be an exact member |
| `RTarget` | `string` | right-hand literal | no `"${"`; no `"}"`; empty for `is_set`/`is_not_set`; non-empty for `set_contains`; compilable for `regexp`; parsable for `version` |

- **Attribute table**: `map[string]string`. Values are raw strings, never interpolated.
- **Presence rule**: an attribute is *present* when the key exists **and** its value is
  non-empty. A non-present attribute makes every operator except `is_not_set` evaluate to
  `false` (including `!=`).
- **Evaluation is total**: `Evaluate` calls `Validate` first and returns `false` on any
  error; it never panics and never propagates an error.

## 6. `Affinity` — a soft preference

| Field | Type | Meaning | Validation |
|-------|------|---------|------------|
| `Constraint` | embedded | the match predicate (same validation) | as above |
| `Weight` | `int` | preference strength | `[-100, 100]`, must be non-zero |

- **Score**: `+Weight/100` on match, `-Weight/100` on non-match; range `[-1, 1]`;
  `Matches` is identical to the embedded `Constraint.Evaluate`.
- **Invariant**: a failing `Validate` makes `Score` return `0` (it never contributes).

## 7. `CPUSet` — a CPU-id collection

```go
type CPUSet map[int]struct{}
```

- **Not** a value type to copy by assignment; use `Clone` for an independent copy.
- **Allowed elements**: non-negative `int` ids. Adding a negative id is ignored
  (defensive), while `ParseCPUSet` **errors** on a negative id so configuration typos are
  surfaced.
- **Canonical form**: ascending, consecutive runs collapsed to `a-b`, single ids printed
  alone, empty set prints `""`.
- **Parse grammar**: `item ("," item)*` where `item = int | int "-" int`, spaces tolerated
  around items; `""`/whitespace-only yields an empty set; duplicates/overlaps tolerated and
  de-duplicated; empty tokens, reversed or half-empty ranges, non-numeric tokens and control
  characters are errors; a single range whose inclusive cardinality exceeds `1 << 20` ids
  (`end-start+1 > 1 << 20`, so `"0-1048575"` is accepted and `"0-1048576"` rejected) is also
  an error so a typo cannot allocate an unbounded set (the expansion loop is overflow-safe).
- **Algebra purity**: `Union`, `Intersection`, `Difference` never mutate receiver or
  argument and always return non-nil sets.

## Validation Rules Summary

| Rule | Enforced by |
|------|-------------|
| No `${...}` interpolation shells in constraint targets | `Constraint.Validate` |
| Operand restricted to `SupportedOperators` | `SupportedOperators` + `Constraint.Validate` |
| `Affinity.Weight` in `[-100,100] \ {0}` | `Affinity.Validate` |
| Non-negative resources for feasibility | `AllocsFit` |
| Overflow-safe `used + req <= allocatable` | `AllocsFit` (subtraction form) |
| Scores inside their documented ranges | `ScoreFitBinPack`/`ScoreFitSpread` clamp; penalty may drive `ScoreCandidate` below `0` by design |
| Deterministic selection | `SelectCandidate` tie-break on `HealthyGPUCount`, then `ID` |
