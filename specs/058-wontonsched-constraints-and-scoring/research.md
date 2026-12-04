# Research: `internal/third_party/wontonsched` core

**Feature Directory**: `specs/058-wontonsched-constraints-and-scoring/`

## R1. Licence isolation under MPL-2.0

- **Decision**: place all ported code under `internal/third_party/wontonsched/` with a full
  canonical MPL-2.0 `LICENSE` (copied verbatim from
  `/go/pkg/mod/github.com/hashicorp/go-version@v1.7.0/LICENSE`, itself MPL-2.0, minus its
  leading `Copyright (c) 2014 HashiCorp, Inc.` line) plus a per-file
  `SPDX-License-Identifier: MPL-2.0` header.
- **Rationale**: openwonton is MPL-2.0; the root repository is MIT. MPL-2.0 is file-scoped
  (see §3.3/§3.4 of the licence), so keeping every derived file in one directory is
  sufficient to keep the rest of the tree MIT. A directory-local `LICENSE` plus a header in
  every file makes the scope unambiguous to both humans and tooling, and the SPDX tag is
  what `go-licenses`/SCAN heuristics pick up.
- **Section count**: the canonical MPL-2.0 body has **10** numbered sections plus
  `Exhibit A`/`Exhibit B`; the slice brief's "sections 1–16" is a miscount. Since inventing
  text is prohibited, the vendored copy is the verbatim canonical text (diffed against
  `hashicorp/cap@v0.6.0/LICENSE`: only typography and line wrapping differ).
- **Alternatives rejected**: a rewrite-from-scratch clean-room implementation (loses upstream
  behavioural parity the blueprint requires); a whole-repo licence change (forbidden —
  the root repo stays MIT); a `NOTICE`-only marker (does not satisfy the "full canonical
  text" requirement).

## R2. `version` operator via `github.com/hashicorp/go-version`

- **Decision**: depend on `github.com/hashicorp/go-version v1.7.0` (already present in
  `go.sum` as an indirect dependency) for `version.NewConstraint` / `NewVersion`.
- **Rationale**: it is already in the module graph (no new download), it is tiny
  (a few hundred lines), and it supports exactly the Nomad/HCL constraint syntax operators
  (`>=`, `~>`, `!=`, comma-joined conjunctions) that the blueprint references. Hand-rolling
  semver would re-invent pruning rules (`~> 1.4` → `>= 1.4, < 2.0`) incorrectly.
- **Dependency promotion**: the only module-metadata change allowed by this slice is
  `go mod tidy` moving `github.com/hashicorp/go-version` from the `// indirect` block to the
  direct requires. `go.mod`/`go.sum` are never hand-edited.
- **Alternatives rejected**: `Masterminds/semver` and `blang/semver` (new transitive deps);
  `strconv`-based hand-rolled comparison (cannot express `~>`, easily wrong on pre-release
  ordering).

## R3. Comparison order for `>`, `>=`, `<`, `<=`

- **Decision**: (1) if **both** sides parse as finite `float64`, compare numerically;
  (2) else if **either** side carries a memory/byte suffix (`b`, `k|kb|kib`, `m|mb|mib`,
  `g|gb|gib`), parse both with `ParseMemoryBytes` and compare byte counts when both succeed;
  (3) otherwise `strings.Compare` (lexicographic).
- **Rationale**: node attributes arrive as strings; `memory.total` is emitted as a plain
  byte count (`"25769803776"`) while operators write `"24g"`. Step 1 alone cannot compare a
  suffixed value, so step 2 supplies the unit-aware path that makes `>= "24g"` true at
  exactly 24 GiB. Falls through rather than erroring so `Evaluate` stays total.
- **Non-finite guard**: `NaN`/`Inf` attribute values are excluded from the numeric step
  (their comparisons are not a total order).
- **Alternatives rejected**: always parse bytes first (`"1.4"` versions like `"1.4"` would be
  read as bytes); always lexicographic (`"9" > "10"`); returning `error` from `Evaluate`
  (breaks the total-function invariant).

## R4. Numeric parsing of core counts — exact decimal, not float

- **Decision**: `ParseMilliCPU` scans a strict decimal (`[+-]?digits[.digits]`) and computes
  `ceil((intPart + fracPart/10^n) * 1000)` with the shared exact helper
  `ceilScaledDecimal(d, 1000)` (`math/big` integer arithmetic), rejecting only when the
  **exact** result exceeds `math.MaxInt64`; the result is then floored at `1` milli-CPU.
- **Rationale**: `4.999 * 1000` is `4999.0000000000009` in IEEE-754 and would `ceil` to
  `5000`, violating the frozen `"4.999"` → `4999` expectation and silently over-reserving
  a node. Validating the exact product (rather than a hand-rolled pre-multiplication
  headroom guard) also keeps the whole representable range reachable:
  `9223372036854775 * 1000 = 9223372036854775000`, so `"9223372036854775"` and even
  `"9223372036854775.807"` (→ `math.MaxInt64`) are valid, while `"9223372036854775.808"`
  (exactly `math.MaxInt64 + 1`) is the first rejection. An earlier
  `cores > (math.MaxInt64-1000)/1000` guard was discarded because its floored bound
  `9223372036854774` narrowed the accepted range by up to 1000 milli-CPU.
- **Alternatives rejected**: `strconv.ParseFloat` + `math.Ceil` (rounding drift, and
  accepts `NaN`/`Inf`/`0x1p3`); a hand-rolled fixed-point path with a `-1000` headroom
  guard (safe against wrap but rejects valid boundary inputs); `big.Rat` (would work, but
  `big.Int` over a decimal denominator is simpler and shares code with `ParseMemoryBytes`).

## R5. `ParseMemoryBytes` uses exact integer arithmetic, not `float64`

- **Decision**: parse a decimal prefix, map the case-insensitive suffix to an exact power of
  two (`2^0`, `2^10`, `2^20`, `2^30`) held as an `int64`, then compute
  `ceil((int + frac/10^n) * multiplier)` with `math/big` integer arithmetic and compare the
  exact result against `math.MaxInt64` before converting.
- **Rationale**: a `float64` round-trip cannot represent every `int64`. `"9223372036854775807"`
  converts to `2^63` and would be rejected by a `value >= 2^63` guard even though its exact
  ceiled result does not exceed `int64`; the same lossiness mis-ceils values adjacent to the
  boundary. Deciding on the exact rational result makes the contract rule — *only values whose
  exact ceiled byte result exceeds `int64` are errors* — literally true, and it accepts
  `"9223372036854775806.5"` → `math.MaxInt64` while rejecting `"9223372036854775808"`.
- **Alternatives rejected**: `strconv.ParseFloat` + `math.Ceil` (lossy at the `int64`
  boundary, as above); manual decimal shifting into fixed-point (correct, but needs its own
  overflow bookkeeping at every digit and is harder to audit than one exact `big.Int` division
  with a single final bounds check).

## R6. Dimensional zero-denominator handling in scoring

- **Decision**: a dimension with `Allocatable == 0` is **excluded** and the remaining
  weights are renormalised (each present dimension carries `0.5`, so one present dimension
  carries the full `1.0`). With **both** dimensions zero, BinPack is `0` and Spread is `1`.
- **Rationale**: `used / 0` is `+Inf`/`NaN`. Treating a missing resource dimension as "fully
  packed" (BinPack 0) and "fully free" (Spread 1) keeps the two strategies symmetric and
  keeps every score inside `[0, 1]`, which slice `066` can then compare without sentinels.
- **Utilisation clamp**: `used/allocatable` is clamped to `[0, 1]` so a stale `Used` larger
  than `Allocatable` cannot push a score outside the documented range.

## R7. GPU soft-avoidance as a post-strategy penalty

- **Decision**: `ScoreCandidate` subtracts the constant `GPUSoftAvoidancePenalty = 0.5` when
  `!req.RequestsGPU && node.HealthyGPUCount > 0`, and does **not** clamp the result, so the
  score can go negative but the candidate stays eligible.
- **Rationale**: a penalty (not a filter) is exactly what "soft avoidance" means: it makes a
  CPU node win whenever the score difference is < 0.5, and guarantees that a GPU node is
  still chosen when it is the only feasible candidate (anti-starvation). Keeping the value
  unclamped preserves useful ordering among GPU nodes.
- **Deterministic tie-break**: `SelectCandidate` breaks exact ties by preferring a node with
  `HealthyGPUCount == 0` for non-GPU requests, then by lowest `ID`. Under `spread` an idle
  GPU node (score `1 - 0.5 = 0.5`) and a half-loaded CPU node (`1 - 0.5 = 0.5`) tie, so the
  tie-break is what realises the blueprint's "prefer the CPU node under both strategies".

## R8. Regexp anchoring

- **Decision**: `regexp` uses unanchored `Regexp.MatchString`.
- **Rationale**: upstream parity — Nomad's `regexp` constraint is `MatchString`, and
  anchoring would silently break existing patterns. Documented in the contract so downstream
  callers anchor explicitly (`^...$`) when required.

## R9. No compiled-regexp cache field

- **Decision**: `Constraint` stays a plain three-field struct; `Validate` compiles the
  regexp and discards it, `Evaluate` recompiles after validating.
- **Rationale**: `Constraint` is copied, compared and constructed by literal in slices
  `059`/`060`/`066`. An unexported cache field would change equality semantics and make
  struct literals incomplete. Compilation cost is irrelevant at scheduler scale.
