# Data Model — Slice 048b

**Feature**: `specs/048b-action-tool-and-sandbox-defaults/`

## 1. `spec.ToolRegistry` (new interface, `internal/action/spec`)

```go
type ToolRegistry interface {
    LookupRegisteredTool(id string) (workerspec.ModuleToolInfo, bool)
}
```

| field of `workerspec.ModuleToolInfo` | used for |
|--------------------------------------|----------|
| `ID` | not consumed by this slice |
| `InputType` | static `config {}` validation |
| `OutputType` | published `result` type |

Satisfied by `*planner.SofaConfig` (via `internal/planner/config.go:274`), which scans
`*toolspec.GoToolBlock` then `*toolspec.ExternalToolBlock`.

## 2. `spec.ActionConfig` (extended)

| field | type | change |
|-------|------|--------|
| `Type` | `string` | unchanged |
| `Name` | `string` | unchanged |
| `Timeout`, `TimeoutRaw` | `*time.Duration`, `string` | unchanged |
| `EnvRefs` | `map[string]string` | unchanged |
| `ToolID` | `string` | unchanged (verbatim decode; `""` when plan-time unknown) |
| `Sandbox` | `cty.Value` | unchanged |
| `Retry`, `HasRetry` | `provider.RetryOverride`, `bool` | unchanged |
| `ConfigExpr`, `HasConfig` | `string`, `bool` | unchanged (byte-stable) |
| **`ConfigType`** | `cty.Type` | **new**: `cty.NilType` when no `config {}`; else `cty.Object(map[string]cty.Type)` of attribute name → evaluated value type |

`Clone()` copies `ConfigType` implicitly (immutable `cty.Type` value). It stays a plan-time-only
snapshot; `.sofaplan` export is unchanged.

## 3. Published value — `action.tool.<name>`

```go
object({
  address = string   // known: action.tool.<name>[<key>]
  kind    = string   // known: "action"
  type    = string   // known: "tool"
  name    = string   // known: <name>
  result  = <state below>
})
```

| state | `result` type/value |
|-------|---------------------|
| no registry | `cty.DynamicVal` |
| blank/unknown `tool` id | `cty.DynamicVal` |
| resolved tool with `OutputType` | `cty.UnknownVal(OutputType)` |
| resolved tool with `NilType` output | `cty.DynamicVal` |
| unresolved tool id | error D1 (nothing published) |

Golden adds `id` via `BaseValues()`; `Values()` never emits it.

## 4. Diagnostic model

```go
type configAttributeDetail struct {
    name   string
    detail string
}
```

Collected, sorted by `name` ascending, joined with `"; "`, then wrapped:

```
action "tool" <name> config does not match tool <toolID> input type: <details>
```

Detail strings are exactly:

```
unsupported attribute "<name>"
missing attribute "<name>"
attribute "<name>" is not assignable to <inputAttrType.FriendlyName()>
```

## 5. Sandbox default state machine (`action "tool"`)

```
explicit sandbox attr? --yes--> [unchanged]
        |
        no
        v
local sandboxes == 1 -----------------> [bind sandbox.<local>]
local sandboxes >= 2 -----------------> error M2
local sandboxes == 0
        |
        +-- inherited SingletonUnique --> [bind sandbox.<inherited>]
        +-- inherited SingletonAmbiguous -> error M3
        +-- inherited SingletonNone
                |
                +-- root module ------> error M1
                +-- nested module ----> error M4
```

All texts come from `resolveDimensionDefault`; this slice authors none of them.

## 6. Ownership map

| file | status |
|------|--------|
| `internal/action/spec/tool_action.go` | new (move + extend) |
| `internal/action/spec/builtins.go` | shrink (ToolAction only) |
| `internal/action/spec/schema.go` | extend `ActionConfig` + `decodeConfigBlock` |
| `internal/action/spec/schema_test.go` | extend |
| `internal/planner/defaults.go` | extend dispatch |
| `internal/planner/action_test.go` | extend + reconcile fixtures |
| `specs/048b-action-tool-and-sandbox-defaults/**` | new |
| everything else | untouched |
