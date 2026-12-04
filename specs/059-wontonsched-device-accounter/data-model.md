# Data Model: `internal/third_party/wontonsched` Device Models + `DeviceAccounter`

**Feature Directory**: `specs/059-wontonsched-device-accounter/`

All models live in package `wontonsched` and are pure value types. None holds a channel, a
mutex, a clock or an I/O handle. `NodeDeviceGroup` holds a map and a slice, so it is
copyable but not comparable; every accessor that exposes its data returns a fresh copy.

## 1. `NodeDeviceGroup` — one physical card model (or one MIG profile) on a node

| Field | Type | JSON | Meaning |
|-------|------|------|---------|
| `Vendor` | `string` | `vendor` | `"nvidia"` \| `"apple"` |
| `Type` | `string` | `type` | `"gpu"` |
| `Model` | `string` | `model` | e.g. `"NVIDIA H100 80GB HBM3"`, `"Apple M4 Max"` |
| `Attributes` | `map[string]string` | `attributes` | `"memory"` (byte string), `"is_mig"` (`"true"`/`"false"`), … |
| `Instances` | `[]DeviceInstance` | `instances` | the individual allocatable devices |

- **Grouping rule (slice `063`)**: same `(Vendor, Type, Model, memory, is_mig)` → one
  group with N instances; heterogeneous cards split into separate groups.
- **Invariant**: `Attributes` is caller-owned; `DeviceAttributes()` never aliases it.

## 2. `DeviceInstance` — one allocatable device UUID

| Field | Type | JSON | Meaning |
|-------|------|------|---------|
| `ID` | `string` | `id` | `GPU-…`, `MIG-…` or `apple-gpu-0` |
| `Healthy` | `bool` | `healthy` | `false` ⇒ never allocated |
| `HealthDesc` | `string` | `health_desc,omitempty` | e.g. `"ecc error"`; omitted when empty |

- **Invariant**: `ID` is globally unique across groups; a duplicate ID is one logical
  device and is allocated at most once.
- **Health flaps (slice `064`)** only flip `Healthy`/`HealthDesc`; they never change `ID`.

## 3. `RequestedDevice` — one device demand

| Field | Type | JSON | Meaning |
|-------|------|------|---------|
| `Name` | `string` | `name` | hierarchical device name (grammar below) |
| `Count` | `int` | `count` | number of instances; must be `> 0` |
| `Constraints` | `[]Constraint` | `constraints,omitempty` | hard feasibility predicates |
| `Affinities` | `[]Affinity` | `affinities,omitempty` | soft ranking preferences |

### Hierarchical name grammar (1–3 segments)

| Shape | Example | Matches |
|-------|---------|---------|
| `<type>` | `"gpu"` | any vendor with that type |
| `<vendor>/<type>` | `"nvidia/gpu"`, `"apple/gpu"` | that vendor + type |
| `<vendor>/<type>/<model>` | `"nvidia/gpu/NVIDIA H100 80GB HBM3"` | exact model string |

- **Rejected (never match, never panic)**: empty string, 4+ segments, any empty segment
  (`"/gpu"`, `"nvidia//gpu"`, `"gpu/"`, `"nvidia/gpu/"`).
- **Note**: `"nvidia"` is a 1-segment name, i.e. the *type* `"nvidia"`; it matches a group
  whose `Type == "nvidia"`, not a group whose `Vendor == "nvidia"`.

## 4. `DeviceAssignment` — one fulfilled request

| Field | Type | JSON | Meaning |
|-------|------|------|---------|
| `Name` | `string` | `name` | echoes `RequestedDevice.Name` |
| `DeviceIDs` | `[]string` | `device_ids` | chosen instance IDs, sorted ascending |

## 5. `DeviceAccounter` — the allocator

| Field | Type | Meaning |
|-------|------|---------|
| `groups` | `[]NodeDeviceGroup` | private deep copy of the node's device groups |
| `allocated` | `map[string]struct{}` | private set of occupied instance IDs |

- **Constructor**: `NewDeviceAccounter(groups, allocatedDeviceIDs)` deep-copies the groups
  and marks every `allocatedDeviceIDs` entry occupied.
- **No exported fields**: all state is private; the only read accessor is
  `Allocated() []string` (sorted ascending, fresh slice).

## 6. Built-in attribute precedence

`DeviceAttributes()` builds a **new** map per call:

1. copy every `g.Attributes` entry;
2. overwrite `"vendor"`, `"type"`, `"model"` with the group's fields.

The built-ins are authoritative, so a node cannot spoof `vendor`/`type`/`model` through
`Attributes`. Callers may mutate the returned map freely; the group and other callers are
unaffected.

## 7. `Assign` state machine

```
idle
  └─> validate request (Count > 0, Name parses)
        ├─ invalid ──────────────────────────────> REJECT (nil, false)   [no mutation]
        └─ valid
             └─> eligible set: inst.Healthy && ID ∉ allocated && group.Satisfies(req)
                   ├─ |eligible| < Count ────────> REJECT (nil, false)   [no mutation]
                   └─ |eligible| >= Count
                        └─> rank: group affinity desc, group index asc, ID asc
                              └─> take first Count, mark in local plan
                                   ├─ more requests ──> loop (plan carries forward)
                                   └─ no more requests
                                        └─> COMMIT plan into allocated
                                              └─> return assignments, true
```

- **Atomic commit | atomic reject**: the shared `allocated` set is written only after every
  request in the call succeeds. A reject leaves `Allocated()` unchanged.
- **Cross-request occupancy**: IDs chosen by an earlier request in the same call are
  occupied for later requests (no double allocation).
- **Cross-call occupancy**: IDs chosen by earlier `Assign` calls are occupied for later
  calls.
- **Cross-group uniqueness**: the allocated set is keyed by ID, so a duplicate ID in two
  groups is one logical device.
