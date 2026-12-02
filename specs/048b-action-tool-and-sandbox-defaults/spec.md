# Feature Specification — Slice 048b: `action "tool"` IO wiring and sandbox defaults

**Feature directory**: `specs/048b-action-tool-and-sandbox-defaults/`
**Status**: Implemented by this slice
**Blueprint**: `docs/stage5/048-two-label-addressing-and-action-schema.md` §1.2, §3.2, §4
**Parent slice**: 048a (`specs/048a-action-spec-registry-and-decoding/`, merged `c2cdd0b`)
**Sibling slices**: 048c (`applyeval` three-segment addressing), 048d (actor ref extraction / preflight), 048e/048f (`after = [...]`), 048g (`docs/hcl-contract.md`)

## 1. Summary

048a froze the `action "<type>" "<name>"` declaration surface and always published
`result = cty.DynamicVal` for `action "tool"`. This slice wires the two missing planning
behaviours that make a tool action statically useful:

1. **Tool registry lookup + output typing** — `tool = <id>` is resolved against the module's
   registered `go_tool` / `external_tool` blocks; the published `result` becomes
   `cty.UnknownVal(<OutputType>)`. An id that does not resolve is a plan error.
2. **Static `config {}` / `Input` validation** — every `config {}` attribute is checked against
   the resolved tool's `InputType` (extra attribute, missing required attribute, non-convertible
   value type).
3. **Orthogonal `sandbox` default injection** — `action "tool"` participates in the same
   `0 / 1 / >=2` sandbox resolution as `worker`, using the existing shared resolver.

`action "git_push"` and `action "github_pr"` are untouched: they reject `sandbox` at decode and
never receive an injected default.

This slice is a single-purpose increment: no new HCL surface, no new registry type, no runtime
execution, no changes to `.sofaplan` encoding.

## 2. User stories

### US1 — `action "tool"` publishes the referenced tool's output type

**As** a workflow author **I want** `action.tool.<name>.result` to carry the referenced tool's
`OutputType` **so that** downstream expressions (`worker.prompt`, `merge`, later `after` chains)
type-check against the real tool output at plan time instead of an untyped dynamic.

Acceptance:
- `tool = go_tool.list.id` resolving to a tool whose `OutputType` is `string` publishes
  `result = cty.UnknownVal(cty.String)` (unknown, concrete type).
- An unresolvable `tool` id fails planning with the frozen diagnostic D1 (§5.1).
- When no registry is reachable (schema-level unit tests) or the id is unknown/blank at plan
  time, `result` stays `cty.DynamicVal` and planning succeeds.
- All other `Values()` attributes stay byte-identical to 048a (`id`, `address`, `kind`, `type`,
  `name`).

### US2 — `config {}` is statically validated against the tool `Input` type

**As** a workflow author **I want** a typo or wrong-typed config attribute to fail at
`sofa plan` **so that** I never discover an invalid tool input at runtime.

Acceptance:
- Config attributes not declared by the tool's `InputType` fail with detail
  `unsupported attribute "<name>"`.
- Required (`InputType` attributes not marked optional) attributes absent from `config {}` fail
  with detail `missing attribute "<name>"`.
- A present attribute whose evaluated **type** cannot be converted to the declared input type
  fails with detail `attribute "<name>" is not assignable to <type>` where `<type>` is
  `cty.Type.FriendlyName()` of the declared input attribute type.
- Multiple details are sorted by attribute name and joined with `"; "`.
- Validation is skipped entirely when `InputType` is not an object type (mirrors worker
  behaviour) or when no tool resolved.
- Only *types* are captured at decode time; values are never evaluated to concrete values.

### US3 — `action "tool"` inherits the module `sandbox` default

**As** a workflow author **I want** to omit `sandbox` on a tool action when the module declares
exactly one `sandbox` **so that** actions follow the same orthogonal defaulting rules as workers.

Acceptance:
- 0 sandbox blocks → plan error with the shared message (§5.3 M1).
- exactly 1 sandbox block (local or inherited) → `sandbox = sandbox.<name>` is injected and the
  exported node config carries `sandbox.address == "sandbox.<name>"`.
- >= 2 sandbox blocks → plan error with the shared ambiguity message (§5.3 M2/M3).
- An explicit `sandbox` attribute always wins and is never rewritten.
- `git_push` / `github_pr` never receive an injected `sandbox`.

## 3. Typing rules (frozen before tests)

### 3.1 `result` typing rule

Let `a` be a `ToolAction` with decoded `ActionConfig`.

| condition | published `result` |
|-----------|--------------------|
| `a.Config()` does not implement `ToolRegistry` | `cty.DynamicVal` |
| `ToolID` is `""` (blank or plan-time unknown) | `cty.DynamicVal` (no lookup attempted) |
| registry resolves `ToolID`, `OutputType != cty.NilType` | `cty.UnknownVal(OutputType)` |
| registry resolves `ToolID`, `OutputType == cty.NilType` | `cty.DynamicVal` |
| registry does not resolve `ToolID` | plan error D1, no value published |

The `ToolRegistry` contract is declared **locally** in `internal/action/spec`:

```go
type ToolRegistry interface {
    LookupRegisteredTool(id string) (workerspec.ModuleToolInfo, bool)
}
```

`internal/planner` already imports `internal/action/spec`; `internal/action/spec` MUST NOT
import `internal/planner`. `*planner.SofaConfig` satisfies `ToolRegistry` (compile-time
assertion lives in `internal/planner/action_test.go`).

### 3.2 `ConfigType` capture

`ActionConfig` gains `ConfigType cty.Type`:

- `cty.NilType` when the block declares no `config {}`.
- otherwise `cty.Object` mapping every `config {}` attribute name to the **type** of its value
  evaluated against the `caller` placeholder. Values are discarded; unknown-ness is preserved
  by using `cty.UnknownVal(cfgType)` only at validation time.

`ConfigExpr` rendering, attribute ordering and `Clone` semantics are unchanged (the type is a
value type and is copied with the struct). `ConfigType` is a plan-time-only snapshot and is not
part of `.sofaplan` export (the exporter is out of scope for this slice).

### 3.3 `config` vs `InputType` comparison

Executed only when `ToolID != ""`, the registry resolves, and `InputType.IsObjectType()`.
Order of detail production is irrelevant because the final slice is sorted by attribute name.

1. For every `config {}` attribute not present in `InputType`: `unsupported attribute "<name>"`.
2. For every `InputType` attribute that is not optional and not present in `config {}`:
   `missing attribute "<name>"`. Optional attributes (`cty.Type.AttributeOptional`) may be
   omitted.
3. For every `config {}` attribute present in `InputType`, require
   `convert.GetConversion(cfgType, inputAttrType) != nil`; otherwise
   `attribute "<name>" is not assignable to <inputAttrType.FriendlyName()>`.

`convert.GetConversion` takes *types* (`in cty.Type, out cty.Type`), not values; the
placeholder value is therefore unnecessary. Two deliberate consequences are frozen here:

- **Dynamic config attributes are always accepted.** `caller.result` and other
  `caller`-derived values evaluate to `cty.DynamicPseudoType`, and
  `convert.GetConversion(cty.DynamicPseudoType, X)` returns `nil` for every `X`. A dynamic
  config attribute type therefore skips the conversion check (its shape was already
  type-checked against the `caller` placeholder in 048a).
- **Safe conversions only.** `number -> string` and `bool -> string` are safe go-cty
  conversions and are accepted; `string -> number` is not safe and is rejected. The
  type-mismatch test therefore declares an `Input` attribute of type `number` and a config
  string value (`attribute "count" is not assignable to number`), not the other way round.
- **Exact type equality is assignable.** `convert.GetConversion` returns `nil` for identical
  *primitive* types (its `primitiveConversionsSafe` table only holds non-identity entries), so
  the check is `!configType.Equals(inputType) && convert.GetConversion(configType, inputType) == nil`.
  Without the equality fast path every matching primitive attribute would be reported as
  unassignable.

## 4. Sandbox default resolution matrix (frozen)

`injectToolActionModuleDefaults` reuses `resolveDimensionDefault("sandbox", …)` exactly as
`injectWorkerModuleDefaults` does (`required = true`, `allowNull = false`).

| local sandboxes | inherited sandbox | explicit `sandbox` | outcome |
|-----------------|-------------------|--------------------|---------|
| any | any | present | unchanged (explicit wins, including explicit `null`, which decode then rejects) |
| 1 | any | absent | bind local `sandbox.<name>` |
| 0 | `SingletonUnique` | absent | bind inherited `sandbox.<name>` |
| 0 | `SingletonAmbiguous` | absent | error M3 |
| 0 | none (`SingletonNone`) | absent | error M1 (root) / M4 (nested) |
| >= 2 | any | absent | error M2 |

The injection produces the same traversal + clone as workers:

```go
cloneBlockWithTraversalAttribute(block, "sandbox", hcl.Traversal{
    hcl.TraverseRoot{Name: "sandbox", SrcRange: block.TypeRange},
    hcl.TraverseAttr{Name: name, SrcRange: block.TypeRange},
})
```

Consumer canonical address is `resolver.canonicalAddr("action." + block.Labels[0] + "." + block.Labels[1])`,
e.g. `action.tool.list_files` in the root module and `module.audit.action.tool.list_files` in a
child module. Nested modules inherit automatically because `applyModuleDefaults` runs per
module plan.

## 5. Error catalogue (new diagnostics only)

Every 048a diagnostic E1–E29 remains byte-identical. This slice adds exactly:

### 5.1 D1 — unregistered tool id

```
action %q %q references unregistered tool_id %q
```

Example: `action "tool" "list_files" references unregistered tool_id "go_tool.missing"`.

Produced in `ExecuteDuringPlan` (exec error wrapping:
`action.tool.list_files exec error: …`).

### 5.2 D2 — config/input mismatch

```
action %q %q config does not match tool %q input type: %s
```

Detail templates:

| detail trigger | template |
|----------------|----------|
| extra config attribute | `unsupported attribute %q` |
| missing required input attribute | `missing attribute %q` |
| non-convertible value type | `attribute %q is not assignable to %s` |

Details are sorted ascending by attribute name and joined with `; `.

Example: `action "tool" "list_files" config does not match tool "tool_go_tool_list_x" input type: unsupported attribute "bogus"`.

### 5.3 M1–M4 — shared sandbox resolver messages (not re-authored here)

Produced by the existing shared resolver, verbatim:

- **M1** (root, none): `%s requires a sandbox, but the root module declares no sandbox block`
- **M2** (multiple local): `%s encounters multiple sandbox blocks in %s (%s); set sandbox explicitly`
- **M3** (multiple inherited): `%s encounters multiple sandbox blocks inherited from %s (%s); set sandbox explicitly`
- **M4** (nested, none): `%s requires a sandbox, but neither %s nor any ancestor module declares a sandbox block`

Example M1: `action.tool.list_files requires a sandbox, but the root module declares no sandbox block`.
Example M2: `action.tool.list_files encounters multiple sandbox blocks in root module (a, b); set sandbox explicitly`.

**Ordering pin**: `TestPlanActionToolRejectsInvalidSandbox` must keep failing with 048a E25
(`action sandbox must reference a sandbox object`). Sandbox reference validation happens inside
`Decode`, which always runs before `ExecuteDuringPlan`; the new registry lookup therefore
cannot preempt E25. No message change is required.

## 6. Non-goals and file-ownership boundary

In scope (only these files may change):

- `internal/action/spec/tool_action.go` (new: `ToolAction` moved verbatim out of `builtins.go`, then extended)
- `internal/action/spec/builtins.go` (delete only the moved `ToolAction`; `GitPushAction` /
  `GitHubPRAction` byte-identical)
- `internal/action/spec/schema.go` (`ActionConfig.ConfigType` + `decodeConfigBlock` returns the
  type; no diagnostic changes)
- `internal/action/spec/schema_test.go`
- `internal/planner/defaults.go` (`case "action"` + `injectToolActionModuleDefaults`)
- `internal/planner/action_test.go`
- `specs/048b-action-tool-and-sandbox-defaults/**`

Out of scope (MUST NOT change):

- `after = [...]` schema for `worker` / `merge` (048e/048f)
- `trap` (051)
- retry / merge semantics, `git_push` / `github_pr` behaviour
- `docs/hcl-contract.md` (048g)
- `internal/applyeval/**`, `internal/actor/**`, `internal/plan/**`, `internal/planner/export.go`,
  `internal/planner/config.go`, `internal/server/**`

If a non-owned file appears to need a change, stop and report instead of editing it.

## 7. Success criteria

1. Spec/plan/tasks/contracts authored before production code.
2. Each new test written first and observed failing for the intended reason.
3. `gofmt -l .` empty, `go vet ./...` clean, `go test ./... -count=1` green.
4. `go test ./internal/action/... ./internal/planner/... -run 'Action|Tool' -count=1 -v` green.
5. Every `action "tool"` fixture in `internal/planner` remains green.
6. All 048a diagnostics E1–E29 unchanged.
