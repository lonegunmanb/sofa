# Data Model: `sandbox` scheduling HCL

**Feature Directory**: `specs/060-sandbox-resources-devices-constraints-hcl/`

All models are plain value structs in `internal/sandbox/spec`. They are JSON-tagged so a
future API/CLI can expose them without another translation layer, and they hold no
`wontonsched` type, no pointer, map or I/O handle.

## 1. `ConstraintSpec` — one hard predicate

| Field | Type | JSON | Validation |
| --- | --- | --- | --- |
| `Attribute` | `string` | `attribute` | required, no whitespace, no `${`, node/device allowlist |
| `Operator` | `string` | `operator,omitempty` | default `"="`, must be a `wontonsched` operator |
| `Value` | `string` | `value,omitempty` | empty iff `is_set`/`is_not_set`, otherwise non-empty |

Derived defaults: `Operator == ""` is normalised to `"="` at block→spec conversion.

## 2. `AffinitySpec` — one soft preference

| Field | Type | JSON | Validation |
| --- | --- | --- | --- |
| `Attribute` | `string` | `attribute` | as `ConstraintSpec` |
| `Operator` | `string` | `operator,omitempty` | as `ConstraintSpec` |
| `Value` | `string` | `value,omitempty` | as `ConstraintSpec` |
| `Weight` | `int` | `weight` | required HCL attribute, non-zero, `[-100, 100]` |

## 3. `DeviceSpec` — one typed device request

| Field | Type | JSON | Validation |
| --- | --- | --- | --- |
| `Name` | `string` | `name` | non-empty, `gpu` / `<vendor>/gpu` / `<vendor>/gpu/<model>` |
| `Count` | `int` | `count` | `>= 1`; omitted default `1` |
| `Constraints` | `[]ConstraintSpec` | `constraints,omitempty` | device-scope allowlist |
| `Affinities` | `[]AffinitySpec` | `affinities,omitempty` | device-scope allowlist, weights |

## 4. `ResourcesSpec` — extended

| Field | Type | JSON | Note |
| --- | --- | --- | --- |
| `CPUs` | `string` | `cpus` | unchanged |
| `Memory` | `string` | `memory` | unchanged |
| `Devices` | `[]DeviceSpec` | `devices,omitempty` | **new**; only legal on the OUTER `sandbox.resources` |

Invariant: the same struct is reused by `container_nesting.resources`, where `Devices` MUST
stay empty; the HCL and struct validators both reject a non-empty `Devices` there.

## 5. `SandboxConfig` — extended

| Field | Type | JSON | Note |
| --- | --- | --- | --- |
| `Runtime` | `string` | — | unchanged |
| `Image` | `string` | — | unchanged |
| `Network` | `string` | — | unchanged |
| `Mounts` | `[]MountSpec` | — | unchanged |
| `Resources` | `*ResourcesSpec` | — | now carries `Devices` |
| `Constraints` | `[]ConstraintSpec` | `constraints,omitempty` | **new** |
| `Affinities` | `[]AffinitySpec` | `affinities,omitempty` | **new** |
| `ContainerNesting` | `*ContainerNestingSpec` | `ContainerNesting,omitempty` | unchanged |

## 6. HCL block structs

```go
type ConstraintBlock struct {
    Attribute string  `hcl:"attribute"`
    Operator  *string `hcl:"operator,optional"`
    Value     *string `hcl:"value,optional"`
}

type AffinityBlock struct {
    Attribute string  `hcl:"attribute"`
    Operator  *string `hcl:"operator,optional"`
    Value     *string `hcl:"value,optional"`
    Weight    int     `hcl:"weight"`
}

type DeviceBlock struct {
    Name             string            `hcl:",label"`
    Count            *int              `hcl:"count,optional"`
    ConstraintBlocks []ConstraintBlock `hcl:"constraint,block"`
    AffinityBlocks   []AffinityBlock   `hcl:"affinity,block"`
}
```

- `ResourcesBlock` gains `DeviceBlocks []DeviceBlock `hcl:"device,block"``.
- `DeviceBlock.Name` is filled exclusively from the mandatory block label; no `name`
  attribute exists, so `dynamic "device"` (which expands without a label) is unsupported
  and fails decoding. `dynamic "constraint"` / `dynamic "affinity"` stay supported.
- `SandboxBlock` gains `ConstraintBlocks` / `AffinityBlocks` with
  `hcl:"constraint,block"` / `hcl:"affinity,block"`.

## 7. Block → spec derivation (single source of truth)

| Helper | Contract |
| --- | --- |
| `constraintSpecs([]ConstraintBlock)` | preserve order; `nil` operator/`""` → `"="` |
| `affinitySpecs([]AffinityBlock)` | preserve order; same operator default; keep `Weight` |
| `deviceSpecs([]DeviceBlock)` | preserve order; `Count == nil` → `1`; keep explicit `0` |
| `resourcesSpec(*ResourcesBlock)` | `CPUs`/`Memory` verbatim + `deviceSpecs(DeviceBlocks)` |
| `sandboxConstraintsSpec(*SandboxBlock)` / `sandboxAffinitiesSpec(*SandboxBlock)` | wrap the two above |
| `containerNestingSpec(*SandboxBlock)` | rejects `DeviceBlocks`, otherwise unchanged |

`ExecuteDuringPlan` and `SandboxConfig()` BOTH call these helpers before validating — that
is what makes the defaults impossible to drift.

## 8. Plan (`cty`) representation

```text
constraintSpec    = object({ attribute=string, operator=string, value=string })
affinitySpec      = object({ attribute=string, operator=string, value=string, weight=number })
deviceSpec        = object({ name=string, count=number,
                             constraints=list(constraintSpec),
                             affinities=list(affinitySpec) })
outer resources   = object({ cpus=string, memory=string, devices=list(deviceSpec) })
nested resources  = object({ cpus=string, memory=string })
```

Top-level sandbox node config gains `constraints=list(constraintSpec)` and
`affinities=list(affinitySpec)`; the existing `container_nesting.resources` type is passed
explicitly as `nested resources` so it can never grow `devices`.

`sandbox.<name>.Value()` remains:

```text
object({ address=string, kind=string, name=string,
         runtime=string, image=string, network=string })
```

## 9. State transitions

None. This slice has no runtime state machine; it is pure decode → validate → encode.
