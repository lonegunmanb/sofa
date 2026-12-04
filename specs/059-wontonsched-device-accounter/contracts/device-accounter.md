# Contract: `wontonsched` Device Models + `DeviceAccounter` (frozen)

**Package**: `github.com/lonegunmanb/sofa/internal/third_party/wontonsched`
**Import path alias**: `wontonsched`
**Feature Directory**: `specs/059-wontonsched-device-accounter/`

This contract is **frozen**. Slice `060` (HCL decoding), `063` (host probe), `064` (health
flaps) and `066` (`ClaimSlot`) are written against it; any change requires a new slice.

**Import rule**: the new files import only the standard library. They MUST NOT import any
`github.com/lonegunmanb/sofa/...` package, `os/exec`, `os`, `net`, `time` or `math/rand`,
and MUST NOT use CGo.

## 1. `devices.go`

```go
type NodeDeviceGroup struct {
	Vendor     string            `json:"vendor"`
	Type       string            `json:"type"`
	Model      string            `json:"model"`
	Attributes map[string]string `json:"attributes"`
	Instances  []DeviceInstance  `json:"instances"`
}

type DeviceInstance struct {
	ID         string `json:"id"`
	Healthy    bool   `json:"healthy"`
	HealthDesc string `json:"health_desc,omitempty"`
}

type RequestedDevice struct {
	Name        string       `json:"name"`
	Count       int          `json:"count"`
	Constraints []Constraint `json:"constraints,omitempty"`
	Affinities  []Affinity   `json:"affinities,omitempty"`
}

func (g NodeDeviceGroup) MatchesName(name string) bool
func (g NodeDeviceGroup) DeviceAttributes() map[string]string
func (g NodeDeviceGroup) Satisfies(req RequestedDevice) bool
```

### `MatchesName`

- **Pre**: none. **Post**: reports whether `name` resolves to this group.
- Grammar (1–3 segments, `/`-separated):
  - 1 segment `<type>` ⇒ `g.Type == segment`.
  - 2 segments `<vendor>/<type>` ⇒ `g.Vendor == s0 && g.Type == s1`.
  - 3 segments `<vendor>/<type>/<model>` ⇒ `g.Vendor == s0 && g.Type == s1 && g.Model == s2`.
- **Total**: empty string, 4+ segments, any empty segment ⇒ `false`; never panics.
- **Case**: exact, case-sensitive comparison.

### `DeviceAttributes`

- **Pre**: none. **Post**: returns a **new** map containing every `g.Attributes` entry plus
  the built-ins `"vendor"`, `"type"`, `"model"`.
- **Precedence**: built-ins win over colliding `g.Attributes` entries.
- **Aliasing**: the returned map is independent; mutating it never affects `g.Attributes`
  or any other call's result.

### `Satisfies`

- **Pre**: none. **Post**: `g.MatchesName(req.Name) && ∀ c ∈ req.Constraints: c.Evaluate(g.DeviceAttributes())`.
- **Total**: a malformed constraint evaluates `false` (guaranteed by `058`), so it never
  satisfies.

## 2. `device_accounter.go`

```go
type DeviceAssignment struct {
	Name      string   `json:"name"`
	DeviceIDs []string `json:"device_ids"`
}

type DeviceAccounter struct { /* unexported: groups, allocated set */ }

func NewDeviceAccounter(groups []NodeDeviceGroup, allocatedDeviceIDs []string) *DeviceAccounter
func (a *DeviceAccounter) Assign(requests []RequestedDevice) ([]DeviceAssignment, bool)
func (a *DeviceAccounter) Allocated() []string
```

### `NewDeviceAccounter`

- **Pre**: none. **Post**: stores a deep-enough copy of `groups` (slice, instances, attribute
  maps) and marks every `allocatedDeviceIDs` entry occupied.
- **Total**: nil/empty inputs are safe; later caller mutation of `groups` or
  `allocatedDeviceIDs` cannot corrupt accounting.

### `Assign`

- **Pre**: none. **Post (success)**: returns one `DeviceAssignment` per request, in request
  order, with `Name == req.Name` and `DeviceIDs` sorted ascending; every chosen ID is now
  occupied.
- **Post (failure)**: returns `(nil, false)` and **mutates no state** — a later call sees
  the same free capacity.
- **Eligibility**: `inst.Healthy == true` ∧ `inst.ID ∉ occupied` ∧ `group.Satisfies(req)`.
- **Ranking**: sort eligible instances by group affinity score **descending** (sum of
  `Affinity.Score(attrs)` over `req.Affinities`; invalid affinities contribute `0`), then
  group index **ascending**, then instance `ID` **lexicographic ascending**; take the first
  `req.Count`. Cross-group fill is allowed as long as every chosen instance satisfies
  `Name` and every `Constraint`.
- **Reject**: `req.Count <= 0`, empty `req.Name`, unparsable `req.Name`, or fewer than
  `req.Count` eligible instances ⇒ `(nil, false)`.
- **Atomicity**: a reject anywhere in the request list discards every reservation made by
  earlier requests in the same call.
- **Uniqueness**: the global occupied set is keyed by ID, so an ID shared by two groups is
  handed out at most once.
- **Total**: nil/empty slices, duplicate IDs, empty `Instances` and malformed names never
  panic.

### `Allocated`

- **Pre**: non-nil receiver. **Post**: returns a fresh slice of every occupied ID, sorted
  ascending. Mutating the result never affects the accounter.

## 3. Required test cases (quoted from blueprint §4)

1. **Partial lease**: 8-card node with `GPU-0, GPU-1` allocated, `count = 2` ⇒ exactly
   `GPU-2, GPU-3`; never overlaps in-flight leases.
2. **Mixed models + hard constraint**: `RTX 4090 (24g)` + `H100 (80g)`, `memory >= 40g` ⇒
   only an `H100` ID.
3. **Mixed models + affinity**: no hard constraint,
   `affinity { attribute = "model", operator = "regexp", value = "H100", weight = 80 }` ⇒
   `H100` preferred over lexicographically-earlier `RTX` IDs.
4. **MIG + full card**: `is_mig = "true"` and `is_mig = "false"` requests each yield their
   own class, disjoint from already-allocated IDs.
5. **Unhealthy**: `GPU-2` marked `Healthy = false` ⇒ skip it and allocate `GPU-3`; if the
   healthy free count is below `Count`, return `fit = false`.
