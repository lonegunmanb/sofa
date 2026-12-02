# Implementation Plan — Slice 048b

**Feature**: `specs/048b-action-tool-and-sandbox-defaults/`
**Blueprint authority**: `docs/stage5/048-two-label-addressing-and-action-schema.md` §1.2, §3.2, §4
**Parent**: 048a registry/decoding (`c2cdd0b`)

## 1. Package / file layout

```
internal/action/spec/
  tool_action.go     # NEW: ToolAction + ToolRegistry (moved verbatim, then extended)
  builtins.go        # ToolAction removed; GitPushAction / GitHubPRAction untouched
  schema.go          # ActionConfig.ConfigType; decodeConfigBlock returns (source, type, has)
  schema_test.go     # registry-aware + registry-less unit tests
internal/planner/
  defaults.go        # case "action": injectToolActionModuleDefaults
  action_test.go     # acceptance, sandbox matrix, compile-time ToolRegistry assertion
specs/048b-action-tool-and-sandbox-defaults/
  spec.md, plan.md, data-model.md, tasks.md, contracts/action-tool-io.md
```

## 2. Dependency direction

`internal/planner` already imports `internal/action/spec` (`export.go`). Therefore
`internal/action/spec` MUST NOT import `internal/planner`; the registry contract is declared
locally:

```go
// internal/action/spec/tool_action.go
type ToolRegistry interface {
    LookupRegisteredTool(id string) (workerspec.ModuleToolInfo, bool)
}
```

`*planner.SofaConfig` already implements this method (`internal/planner/config.go:274`).
`internal/planner/action_test.go` pins it with
`var _ actionspec.ToolRegistry = (*SofaConfig)(nil)`.

## 3. `tool_action.go`

### 3.1 Move first (behaviour-preserving)

Move `ToolAction` and its methods from `builtins.go` verbatim (including the package-level
`_ golden.Block = (*ToolAction)(nil)` style assertions; those stay in `builtins.go` or move with
the type — the final file set must compile). No GitPush/GitHubPR change.

### 3.2 `ExecuteDuringPlan`

```go
func (a *ToolAction) ExecuteDuringPlan() error {
    result := cty.DynamicVal
    if registry, ok := a.Config().(ToolRegistry); ok {
        if id := a.planned.ToolID; strings.TrimSpace(id) != "" {
            info, found := registry.LookupRegisteredTool(id)
            if !found {
                return fmt.Errorf("action %q %q references unregistered tool_id %q",
                    TypeTool, a.Name(), id)
            }
            resultType := info.OutputType
            if resultType != cty.NilType {
                result = cty.UnknownVal(resultType)
            }
            if err := validateToolActionConfig(a.planned, info); err != nil {
                return err
            }
        }
    }
    a.plannedValue = newActionValue(a.Address(), a.Name(), TypeTool, map[string]cty.Value{
        "result": result,
    })
    a.plannedSet = true
    return nil
}
```

Notes
- `Config()` is nil for blocks constructed outside `golden.InitConfig`; the type assertion
  fails, which is the documented "no registry" path.
- `ToolID` is `""` whenever the `tool` expression is not known at plan time; lookup is skipped
  and `result` stays dynamic (048a decoding paths such as `schema_test.go` keep working).
- Config validation runs only after a successful lookup, so D1 preempts D2.

### 3.3 `validateToolActionConfig`

```go
func validateToolActionConfig(cfg ActionConfig, info workerspec.ModuleToolInfo) error
```

1. Return nil when `info.InputType == cty.NilType` or `!info.InputType.IsObjectType()`.
2. Treat `cfg.ConfigType == cty.NilType` as an empty object type.
3. Collect `attributeDetail{name, detail}`:
   - config attr ∉ `InputType` → `unsupported attribute "<name>"`.
   - `InputType` attr present in config, `cfgType != cty.DynamicPseudoType`, and
     `!cfgType.Equals(inputAttrType) && convert.GetConversion(cfgType, inputAttrType) == nil` →
     `attribute "<name>" is not assignable to <FriendlyName>`. The `Equals` fast path is
     required because `convert.GetConversion` returns `nil` for identical primitive types.
   - `InputType` attr absent from config and `!InputType.AttributeOptional(name)` →
     `missing attribute "<name>"`.
4. Sort by name, join with `"; "`, wrap:
   `action "tool" <name> config does not match tool <toolID> input type: <details>`.

`convert` is `github.com/zclconf/go-cty/cty/convert` (already a module dependency used by
`internal/tool/spec` and `internal/worker/spec`). No new dependency.

## 4. `schema.go`

- `ActionConfig` gains `ConfigType cty.Type` documented as the static type of `config {}`
  attributes (`cty.NilType` when absent).
- `decodeConfigBlock` currently returns `(source string, has bool, err error)`. Extend to also
  return the object type built from `attributes[name].Expr.Value(configCtx).Type()`.
  Attribute ordering (`sortedKeys`) and `ExprString()` rendering stay untouched, so
  `ConfigExpr` is byte-stable and `TestActionConfigExprIsDeterministic` stays green.
- `Clone` needs no code change: `cty.Type` is an immutable value copied by the struct copy.
- No diagnostic text changes.

## 5. `internal/planner/defaults.go`

Add to the `applyModuleDefaults` dispatch:

```go
case "action":
    if block.Labels[0] == actionspec.TypeTool {
        actionBlock, err := injectToolActionModuleDefaults(block, resolver)
        if err != nil {
            return nil, InheritedSingletons{}, err
        }
        result[index] = actionBlock
    }
```

`injectToolActionModuleDefaults(block, resolver)`:

1. Return `block` unchanged when `block.Body.Attributes["sandbox"]` exists.
2. `resolveDimensionDefault("sandbox", resolver.local.Sandboxes, resolver.inherited.Sandbox,
   resolver.moduleLabel, resolver.canonicalAddr("action."+block.Labels[0]+"."+block.Labels[1]),
   true, false)`.
3. On error, return it verbatim (shared text).
4. Otherwise `cloneBlockWithTraversalAttribute` with the worker traversal shape.

`git_push` / `github_pr` are skipped entirely (no default, no error) because they reject
`sandbox`. Nested modules need no extra plumbing: `applyModuleDefaults` runs per module.

## 6. Tests (Red first)

### 6.1 `internal/action/spec/schema_test.go`

A registry-aware harness keeps the default `actionTestConfig` **free of**
`LookupRegisteredTool` (so every 048a test keeps the no-registry dynamic path). New type:

```go
type actionToolRegistryConfig struct {
    *actionTestConfig
    tools map[string]workerspec.ModuleToolInfo
}
func (c *actionToolRegistryConfig) LookupRegisteredTool(id string) (workerspec.ModuleToolInfo, bool)
```

New tests (each fails before implementation for the stated reason):

| test | red reason |
|------|------------|
| `TestToolActionPublishesRegisteredOutputType` | `result` is dynamic, not `cty.UnknownVal(cty.String)` |
| `TestToolActionRejectsUnregisteredToolID` | no error is returned |
| `TestToolActionConfigMatchesInputType` | passes once validation exists (must fail as *no validation* first; asserted via a paired negative) |
| `TestToolActionConfigRejectsTypeMismatch` | no error is returned |
| `TestToolActionConfigRejectsExtraAttribute` | no error is returned |
| `TestToolActionConfigMissingRequiredInputAttribute` | no error is returned |
| `TestToolActionDynamicResultWithoutRegistry` | 048a path (must stay green) |
| `TestToolActionEmptyConfigValidWhenInputIsEmptyObject` | must be green after implementation |

`TestToolActionValueContract` gains an expectation update: with no registry, `result` stays
`cty.DynamicPseudoType` (unchanged).

### 6.2 `internal/planner/action_test.go`

| test | assertion |
|------|-----------|
| `TestPlanAutoBindsSingleRootSandboxToToolAction` | `node.Config.sandbox.address == "sandbox.dev"` |
| `TestPlanErrorsWhenToolActionHasNoSandbox` | shared M1 text |
| `TestPlanErrorsWhenToolActionSandboxIsAmbiguous` | shared M2 text with both names |
| `TestPlanToolActionExplicitSandboxWins` | explicit `sandbox.<other>` preserved |
| `TestPlanDoesNotInjectSandboxIntoGitPushOrGitHubPRAction` | git_push/github_pr plan with a sandbox present in module |
| `TestPlanNestedModuleInheritsParentSandboxForToolAction` | child config action sandbox == `sandbox.dev` |

Fixtures use a real `go_tool` block copied from `internal/planner/tools_test.go`
(`type Input struct { Path string }`, `type Output string`) and reference
`tool = go_tool.<name>.id`.

Existing fixtures updated (all in this file):
- `TestPlanAcceptsActionBlocks` — add `go_tool` + `sandbox`; count only `Kind == "action"` nodes.
- `TestPlanActionToolSandboxReferenceRoundTrip` — add `go_tool`.
- `TestPlanActionRoundTripLossless` — add `go_tool` + `sandbox`.
- `TestPlanActionToolRejectsInvalidSandbox` — unchanged (decode E25 precedes lookup; pinned in
  spec §5.3).

## 7. Verification gates

1. Red evidence recorded per test.
2. `gofmt -l .` → empty.
3. `go vet ./...`.
4. `go test ./... -count=1`.
5. `go test ./internal/action/... ./internal/planner/... -run 'Action|Tool' -count=1 -v`.

Tier 1 only. No integration tag, no containers/network. No `git` commands.

## 8. Follow-ups (documented, not implemented)

- `TestPlanNestedModuleInheritsParentSandboxForToolAction` uses existing
  `PlannedModules()["module.<name>"].ChildConfig` scaffolding; no helper outside owned files is
  required.
- `.sofaplan` export of `ConfigType` is intentionally out of scope (export.go not owned).
