# Contract: `wontonsched` core API (frozen)

**Package**: `github.com/lonegunmanb/sofa/internal/third_party/wontonsched`
**Import path alias**: `wontonsched`
**Feature Directory**: `specs/058-wontonsched-constraints-and-scoring/`

This contract is **frozen**. Slices `059` (device accounter), `060` (HCL decoding) and `066`
(registry scheduler) are written against it; any change requires a new slice.

**Import rule**: the package imports only the standard library plus
`github.com/hashicorp/go-version`. It MUST NOT import any
`github.com/lonegunmanb/sofa/...` package.

## 1. `units.go`

```go
const (
	DefaultFloorMilliCPU    int64 = 500
	DefaultFloorMemoryBytes int64 = 1024 * 1024 * 1024
)

func ParseMilliCPU(raw string) (int64, error)
func ParseMemoryBytes(raw string) (int64, error)
```

### `ParseMilliCPU`

- Surrounding spaces are trimmed. Accepted grammar: optional `+`/`-` sign, digits, optional
  single `.` followed by digits.
- Result is `ceil(cores * 1000)` with a floor of `1` milli-CPU.
- `"4"` → `4000`, `"0.25"` → `250`, `"0.0001"` → `1`, `"4.999"` → `4999`.
- Errors: empty/whitespace-only input, zero, negative value, non-decimal text (`"abc"`,
  `"NaN"`, `"Inf"`, `"1g"`, `"1g extra"`), and any input whose **exact** ceiled milli-CPU
  result exceeds `int64` (`"9223372036854775.808"`, `"9223372036854775.8071"`,
  `"9223372036854776"`).
- The ceiling is validated on the exact decimal product, never on a pre-computed headroom
  bound, so the whole representable range is reachable:
  `"9223372036854775"` → `9223372036854775000`,
  `"9223372036854775.807"` → `math.MaxInt64`,
  `"9223372036854774.999999"` → `9223372036854775000`.

### `ParseMemoryBytes`

- Surrounding spaces are trimmed; the suffix is case-insensitive; **binary** (1024) units:

  | Suffix | Multiplier |
  |--------|-----------|
  | *(none)*, `b` | 1 |
  | `k`, `kb`, `kib` | 1024 |
  | `m`, `mb`, `mib` | 1024² |
  | `g`, `gb`, `gib` | 1024³ |

- Integers and decimals accepted; result is `ceil(value * multiplier)` in whole bytes,
  decided by exact integer/decimal arithmetic (`math/big`) rather than a `float64`
  round-trip, so the `int64` boundary is judged on the exact ceiled result:
  `"9223372036854775807"` and `"9223372036854775806.5"` are accepted as `math.MaxInt64`,
  `"9223372036854775808"` and `"8589934592g"` overflow.
- `"16g"` → `17179869184`, `"1024MiB"` → `1073741824`, `"1.5g"` → `1610612736`,
  `"512mb"` → `536870912`, `"1kb"` → `1024`, `"1024"` → `1024`.
- Errors: empty, zero, negative, unknown suffix (`"16t"`, `"16gi"`), non-numeric text,
  trailing junk after the suffix (`"1g extra"`), and overflow.

## 2. `cpuset.go`

```go
type CPUSet map[int]struct{}

func NewCPUSet(ids ...int) CPUSet
func ParseCPUSet(raw string) (CPUSet, error)
func (c CPUSet) String() string
func (c CPUSet) Add(ids ...int)
func (c CPUSet) Remove(ids ...int)
func (c CPUSet) Contains(id int) bool
func (c CPUSet) Len() int
func (c CPUSet) Clone() CPUSet
func (c CPUSet) Slice() []int
func (c CPUSet) Equals(other CPUSet) bool
func (c CPUSet) Union(other CPUSet) CPUSet
func (c CPUSet) Intersection(other CPUSet) CPUSet
func (c CPUSet) Difference(other CPUSet) CPUSet
```

- `ParseCPUSet("0-3,8,10-11")` → `{0,1,2,3,8,10,11}`; spaces around items are tolerated;
  `""` (or whitespace-only) → empty set, nil error; duplicates and overlapping ranges are
  de-duplicated.
- Errors: negative ids (`"-1"`), reversed ranges (`"3-1"`), half-empty ranges (`"1-"`),
  empty tokens (`"1,,2"`), non-numeric tokens (`"a-b"`), control characters, and a single
  range whose **inclusive cardinality** exceeds `1 << 20` ids, i.e. `end-start+1 > 1 << 20`,
  so `"0-1048575"` is the widest accepted range and `"0-1048576"` is rejected (guards against
  allocating an unbounded set, and makes the expansion loop overflow-safe).
- `String()` prints ascending ids, merging consecutive runs into `a-b`, no spaces; the empty
  set prints `""`.
- `Slice()` returns ascending ids; the empty/nil set returns an empty slice.
- nil receiver and nil/empty argument are safe for **every** method. `Add`/`Remove` on a nil
  receiver are no-ops (a `map` cannot be allocated behind a value receiver).
- `Union`/`Intersection`/`Difference` are pure: neither operand is mutated and the result is
  always non-nil (possibly empty).

## 3. `constraints.go`

```go
type Constraint struct {
	LTarget string
	Operand string
	RTarget string
}

type Affinity struct {
	Constraint
	Weight int
}

var SupportedOperators = []string{
	"=", "!=", ">", ">=", "<", "<=",
	"regexp", "set_contains", "version", "is_set", "is_not_set",
}

func (c Constraint) Validate() error
func (c Constraint) Evaluate(attrs map[string]string) bool
func (a Affinity) Validate() error
func (a Affinity) Matches(attrs map[string]string) bool
func (a Affinity) Score(attrs map[string]string) float64
```

### 3.1 `Validate`

Rejects, in any order, with a descriptive error:

| Condition | Applies to |
|-----------|-----------|
| `Operand` not in `SupportedOperators` | both |
| empty `LTarget` | both |
| `"${"` or `"}"` present in `LTarget` or `RTarget` | both |
| whitespace inside `LTarget` | both |
| `is_set`/`is_not_set` with non-empty (after trim) `RTarget` | both |
| `set_contains` with empty (after trim) `RTarget` | both |
| `regexp` whose `RTarget` does not compile | both |
| `version` whose `RTarget` is not a valid `go-version` constraint | both |
| `Weight == 0` or `|Weight| > 100` | `Affinity` only |

### 3.2 Evaluation semantics (frozen)

Let `val, ok := attrs[LTarget]` and `present := ok && val != ""`.

| Operand | Result |
|---------|--------|
| `is_not_set` | `!present` |
| `is_set` | `present` |
| any other | `false` when `!present` |
| `=` | `val == RTarget` (byte-for-byte, no trimming, case-sensitive) |
| `!=` | `val != RTarget` — **`false` when the key is missing/empty** |
| `>`, `>=`, `<`, `<=` | compare via §3.3 |
| `regexp` | `regexp.MustCompile`-equivalent compiled pattern's **unanchored** `MatchString(val)` |
| `set_contains` | `val` split on `,`, each element `TrimSpace`d, exact match against `TrimSpace(RTarget)` |
| `version` | `go-version` constraint `RTarget` checked against `val`; unparsable `val` → `false` |

- `Evaluate` is a **total function**: it calls `Validate` first and returns `false` on any
  error. It never panics for any input, including `nil` attribute maps.

### 3.3 Ordered comparison (frozen)

1. If **both** sides parse as finite `float64` (`strconv.ParseFloat`), compare numerically.
2. Otherwise, if **either** side carries a memory/byte suffix, parse both with
   `ParseMemoryBytes` and compare `int64` byte counts when both succeed.
3. Otherwise compare with `strings.Compare` (lexicographic, byte order).

Consequences: `memory.total >= "24g"` is `true` for `"25769803776"` (exactly 24 GiB) and
`false` for `"25g"`; `"zz" > "aa"` is `true`. Unparsable numeric-looking input falls
through; `Evaluate` never returns an error.

### 3.4 Affinity scoring

- `Matches(attrs)` == `Constraint.Evaluate(attrs)`.
- `Score(attrs)` = `+Weight/100.0` on match, `-Weight/100.0` on non-match, always within
  `[-1.0, 1.0]` (`Weight == 100` → exactly `1.0`, `Weight == -100` → exactly `-1.0`).
- An affinity that fails `Validate` scores `0`.

## 4. `scoring.go`

```go
type ResourceTuple struct {
	MilliCPU    int64
	MemoryBytes int64
}

type ResourceRequest struct {
	ResourceTuple
	RequestsGPU bool
}

type NodeCandidate struct {
	ID              string
	Allocatable     ResourceTuple
	Used            ResourceTuple
	HealthyGPUCount int
}

type ScoringStrategy string

const (
	ScoringBinPack          ScoringStrategy = "binpack"
	ScoringSpread           ScoringStrategy = "spread"
	GPUSoftAvoidancePenalty float64         = 0.5
)

func AllocsFit(allocatable, used, req ResourceTuple) bool
func ScoreFitBinPack(allocatable, used ResourceTuple) float64
func ScoreFitSpread(allocatable, used ResourceTuple) float64
func ScoreCandidate(req ResourceRequest, node NodeCandidate, strategy ScoringStrategy) (float64, bool)
func SelectCandidate(req ResourceRequest, nodes []NodeCandidate, strategy ScoringStrategy) (NodeCandidate, bool)
```

### 4.1 `AllocsFit`

- `false` if any of `allocatable.MilliCPU`, `allocatable.MemoryBytes`, `used.MilliCPU`,
  `used.MemoryBytes`, `req.MilliCPU`, `req.MemoryBytes` is negative.
- `false` if `used_d > allocatable_d` for any dimension (which also covers
  "`allocatable_d == 0` while `used_d > 0`").
- `false` if `req_d > allocatable_d - used_d` (overflow-safe; never computes `used + req`).
  This also covers "`allocatable_d == 0` while `req_d > 0`".
- Exactly equal to allocatable is a **fit**.

### 4.2 Utilisation scores

- Per dimension `u_d = clamp(used_d / float64(allocatable_d), 0, 1)`.
- Dimensions with `allocatable_d <= 0` are excluded; the remaining weights are renormalised
  (CPU and memory each contribute `0.5` when both are present).
- `ScoreFitBinPack` = weighted mean `u_d` ∈ `[0, 1]` (fuller = higher).
- `ScoreFitSpread` = `1 - weighted mean u_d` ∈ `[0, 1]` (emptier = higher).
- Both allocations zero: `ScoreFitBinPack == 0`, `ScoreFitSpread == 1`.

### 4.3 `ScoreCandidate`

1. `AllocsFit(node.Allocatable, node.Used, req.ResourceTuple)` is `false` → `(0, false)`.
2. Unknown `strategy` → `(0, false)`.
3. `score = ScoreFitBinPack(...)` or `ScoreFitSpread(...)`.
4. If `!req.RequestsGPU && node.HealthyGPUCount > 0` → `score -= GPUSoftAvoidancePenalty`.
   The result is **not clamped** and may be negative; the candidate **remains eligible**.
5. Return `(score, true)`.

### 4.4 `SelectCandidate`

- Considers only candidates with `ok == true` from `ScoreCandidate`.
- Picks the highest score; exact ties break **deterministically** by:
  1. for `!req.RequestsGPU` requests, prefer `HealthyGPUCount == 0`;
  2. then the lower `ID` (`<`, byte order).
- If only GPU nodes fit, the best GPU node is returned with `ok == true` (anti-starvation),
  even when its score is negative.
- `nil`/empty input, or no fitting candidate → `(NodeCandidate{}, false)`.
- The input slice is never mutated; iteration is index-based, not map-based.

## 5. Licence contract

- `internal/third_party/wontonsched/LICENSE`: full canonical MPL-2.0 text preceded by the
  openwonton porting notice.
- Every `.go` file in the directory begins with:

  ```go
  // SPDX-License-Identifier: MPL-2.0
  // Copyright (c) openwonton/openwonton contributors
  // Portions ported and trimmed from github.com/openwonton/openwonton.
  // See the LICENSE file in this directory for the full license text.
  ```
