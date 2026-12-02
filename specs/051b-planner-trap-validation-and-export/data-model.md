# Data Model — Slice 051b

No new production types are introduced. `051b` consumes the frozen `051a` model and adds planner
projections.

## 1. Input model (frozen by 051a, unchanged)

### `trapspec.TrapConfig`

| Field | Type | Export key |
| --- | --- | --- |
| `Address` | `string` | `address` |
| `Type` | `string` | `type` |
| `Name` | `string` | `name` |
| `Timeout` | `*time.Duration` | `timeout_nanoseconds` |
| `TimeoutRaw` | `string` | `timeout_raw` |
| `PassOn` | `[]string` | `pass_on` |
| `Reworks` | `[]ReworkConfig` | `reworks` |
| `Prompt` | `cty.Value` | `prompt` |
| `PromptExpr` | `string` | `prompt_expr` |
| `BindSHA` | `cty.Value` | `bind_sha` |
| `BindSHAExpr` | `string` | `bind_sha_expr` |
| `Artifacts` | `cty.Value` | `artifacts` |
| `ArtifactsExpr` | `string` | `artifacts_expr` |
| `Options` | `[]TrapOption` | `options` |
| `Duration` | `*time.Duration` | `duration_nanoseconds` |
| `DurationRaw` | `string` | `duration_raw` |
| `Tool` | `string` | `tool` |
| `Sandbox` | `cty.Value` | `sandbox` |
| `Input` | `cty.Value` | `input` |
| `InputExpr` | `string` | `input_expr` |
| `EnvRefs` | `map[string]string` | `env_refs` |
| `PollInterval` | `*time.Duration` | `poll_interval_nanoseconds` |
| `PollIntervalRaw` | `string` | `poll_interval_raw` |
| `Source` | `cty.Value` | `source` |
| `SourceExpr` | `string` | `source_expr` |
| `PRNumber` | `cty.Value` | `pr_number` |
| `PRNumberExpr` | `string` | `pr_number_expr` |
| `ChecksFailFast` | `bool` | `checks_fail_fast` |

### `trapspec.ReworkConfig`

| Field | Type | Meaning |
| --- | --- | --- |
| `Name` | `string` | `rework` label |
| `On` | `[]string` | outcomes that schedule a rework |
| `Target` | `string` | `"caller"` or `"worker.<name>[<key>]"` (normalized by 051a) |
| `TargetRaw` | `string` | original source text; `""` when omitted |
| `MaxReworks` | `int` | default `5` |
| `MaxReworksSet` | `bool` | whether `max_reworks` was declared |

### `trapspec.TrapOption`

| Field | Type |
| --- | --- |
| `ID` | `string` |
| `Label` | `string` |
| `RequireFeedback` | `bool` |

## 2. Plan projection

### `plan.NodeSpec` (trap variant)

| Field | Value |
| --- | --- |
| `Address` | `trap.<type>.<name>[<key>]` |
| `CanonicalAddress` | module-prefixed address |
| `Kind` | `"trap"` |
| `Dependencies` | exported trap/action/source ancestors |
| `Config` | `encodeTrapConfig(...)` — 29 keys (see `contracts/trap-plan-export.md`) |
| `Origin` | HCL origin |
| `Module` | `nil` |

### `trapHostChain` / `afterChainReference` (planner-internal)

Transient values used only by `validateTrapReworkChains`, never exported or serialized:

```go
type afterChainReference struct{ kind, address string }
type trapHostChain struct {
    address string
    kind    string
    refs    []afterChainReference
}
```

Host address is `merge.<name>`, `worker.<name>[<key>]` or `dynamic_worker.<name>[<key>]` as produced
by `golden.Block.Address()`.

## 3. `After` element object (unchanged shape)

| Attribute | Type | Notes |
| --- | --- | --- |
| `kind` | `string` | `action` or `trap` |
| `address` | `string` | block address, `[<key>]` preserved |
| other attributes | any | block-specific published values (`id`, `type`, `name`, outputs) |

## 4. State transitions

There are no runtime state transitions in this slice. `051b` only validates and projects:

```
HCL trap block
  → trapspec.Register/Decode (051a)
  → golden.InitConfig DAG
  → golden.RunPlan (trap blocks decode here: CanExecutePrePlan == false)
  → validateTrapReworkChains (host ∩ rework)
  → exportNode(Kind="trap", encodeTrapConfig)
  → plan.Marshal / plan.Unmarshal
```
