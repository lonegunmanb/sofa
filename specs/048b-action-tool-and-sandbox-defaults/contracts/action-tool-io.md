# Contract — `action "tool"` IO wiring and sandbox defaults

**Slice**: 048b
**Authority**: `docs/stage5/048-two-label-addressing-and-action-schema.md` §3.2
**Parent contract**: `specs/048a-action-spec-registry-and-decoding/contracts/action-values.md`

This contract only adds behaviour to `action "tool"`. `action "git_push"` and
`action "github_pr"` remain exactly as specified by 048a.

## 1. Resolving `tool`

`tool = <id>` is decoded verbatim in 048a (`ActionConfig.ToolID`). At plan time
(`ExecuteDuringPlan`):

| condition | behaviour |
|-----------|-----------|
| block config does not implement `spec.ToolRegistry` | publish `result = cty.DynamicVal`, no error |
| `ToolID` blank (`""`, unknown expression) | publish `result = cty.DynamicVal`, no lookup |
| `LookupRegisteredTool(ToolID)` returns `(info, false)` | error D1 |
| `(info, true)` and `info.OutputType == cty.NilType` | publish `result = cty.DynamicVal` |
| `(info, true)` and `info.OutputType != cty.NilType` | publish `result = cty.UnknownVal(info.OutputType)` |

```go
type ToolRegistry interface {
    LookupRegisteredTool(id string) (workerspec.ModuleToolInfo, bool)
}
```

## 2. Static `config {}` validation

Runs only after a successful lookup. Skipped when `info.InputType` is `cty.NilType` or not an
object type.

Inputs to the comparison:
- `config` attribute types = `ActionConfig.ConfigType` (`cty.NilType` treated as empty object).
- `input` attribute types = `info.InputType`.

Rules (details sorted by attribute name, joined with `"; "`):

| rule | detail |
|------|--------|
| config attr not declared in input | `unsupported attribute "<name>"` |
| required input attr missing from config | `missing attribute "<name>"` |
| `!cfgAttrType.Equals(inputAttrType) && convert.GetConversion(cfgAttrType, inputAttrType) == nil` (skipped when `cfgAttrType` is dynamic) | `attribute "<name>" is not assignable to <inputAttrType.FriendlyName()>` |

"A required input attr" is an `InputType` attribute for which
`InputType.AttributeOptional(name)` is `false`.

Wrapper:

```
action "tool" <name> config does not match tool <toolID> input type: <detail>[; <detail>...]
```

Examples:

```
action "tool" "list_files" config does not match tool "tool_go_tool_list_<uuid>" input type: unsupported attribute "bogus"
action "tool" "list_files" config does not match tool "tool_go_tool_list_<uuid>" input type: missing attribute "path"
action "tool" "list_files" config does not match tool "tool_go_tool_list_<uuid>" input type: attribute "path" is not assignable to string
```

No value is ever evaluated to a concrete value; only types are compared. `caller`-derived
values keep `cty.DynamicPseudoType` and always convert.

## 3. Sandbox default

`action "tool"` enters the shared `sandbox` default resolution exactly like `worker`.

| condition | result |
|-----------|--------|
| explicit `sandbox` attribute | unchanged |
| exactly 1 sandbox in the effective module scope | inject `sandbox = sandbox.<name>` |
| 0 sandbox (root) | error `action.tool.<name> requires a sandbox, but the root module declares no sandbox block` |
| 0 sandbox (nested) | error `... requires a sandbox, but neither <module> nor any ancestor module declares a sandbox block` |
| >= 2 local | error `action.tool.<name> encounters multiple sandbox blocks in <module> (<a>, <b>); set sandbox explicitly` |
| >= 2 inherited | error `action.tool.<name> encounters multiple sandbox blocks inherited from <origin> (<a>, <b>); set sandbox explicitly` |

`git_push` / `github_pr` are never injected.

Exported `plan.NodeSpec.Config.sandbox` for a bound action is the resolved sandbox object
(`address`, `kind`, …), matching `worker`.

## 4. Invariants

1. 048a diagnostics E1–E29 are byte-identical.
2. `Values()` keys for `action "tool"` stay `address, kind, type, name, result` (+ golden `id`).
3. `config_expr` rendering and ordering are unchanged.
4. `internal/action/spec` never imports `internal/planner`.
5. No runtime behaviour is added; this is plan-time only.

## 5. Assertions

- `TestToolActionPublishesRegisteredOutputType`
- `TestToolActionRejectsUnregisteredToolID`
- `TestToolActionConfigMatchesInputType`
- `TestToolActionConfigRejectsTypeMismatch`
- `TestToolActionConfigRejectsExtraAttribute`
- `TestToolActionConfigMissingRequiredInputAttribute`
- `TestToolActionDynamicResultWithoutRegistry`
- `TestToolActionEmptyConfigValidWhenInputIsEmptyObject`
- `TestPlanAutoBindsSingleRootSandboxToToolAction`
- `TestPlanErrorsWhenToolActionHasNoSandbox`
- `TestPlanErrorsWhenToolActionSandboxIsAmbiguous`
- `TestPlanToolActionExplicitSandboxWins`
- `TestPlanDoesNotInjectSandboxIntoGitPushOrGitHubPRAction`
- `TestPlanNestedModuleInheritsParentSandboxForToolAction`
- `var _ actionspec.ToolRegistry = (*SofaConfig)(nil)`
