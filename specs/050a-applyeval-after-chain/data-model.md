# Data Model — Slice 050a

## 1. Exported types

### `AfterStepSpec`

| Field | Type | Source | Notes |
|-------|------|--------|-------|
| `Index` | `int` | loop position | 0-based; preserved verbatim, never sorted/deduped |
| `Kind` | `string` | element `kind` | `"action"` today; `"trap"` from Stage 8 `051` |
| `Address` | `string` | element `address` | `action.<type>.<name>` or `action.<type>.<name>[<key>]` |

### `AfterHost`

| Field | Type | Notes |
|-------|------|-------|
| `Node` | `plan.NodeSpec` | must be `worker`, `dynamic_worker`, or `merge` |
| `Instance` | `string` | `dynamic_worker` workers element name; ignored for the others |
| `AfterExpr` | `string` | optional raw `after` expression; preferred when non-blank |

### `CallerState`

| Field | Type | Notes |
|-------|------|-------|
| `Kind` | `string` | `worker` / `dynamic_worker` / `merge` |
| `Name` | `string` | node name, or dynamic instance name |
| `URL` | `string` | source URL (may be `""`) |
| `WorkBranch` | `string` | host work branch |
| `CommitSHA` | `string` | host commit SHA |
| `Result` | `*string` | nil → `result = null` |
| `Artifacts` | `map[string]ArtifactRuntimeState` | rendered via `buildWorkerArtifactsObject` |

### `AfterStepOutput`

| Field | Type | Notes |
|-------|------|-------|
| `Step` | `AfterStepSpec` | completed predecessor (its `Index` must be `< step.Index`) |
| `Output` | `cty.Value` | typed action output injected at `action.<type>.<name>[key]` |

## 2. `caller` object attributes (from `CallerValue`)

| Attribute | cty type | Null when | Source |
|-----------|----------|-----------|--------|
| `kind` | `string` | never | `CallerState.Kind` |
| `name` | `string` | never | `CallerState.Name` |
| `url` | `string` | never (`""` allowed) | `CallerState.URL` |
| `work_branch` | `string` | never | `CallerState.WorkBranch` |
| `commit_sha` | `string` | never | `CallerState.CommitSHA` |
| `result` | `string` | `Result == nil` | `*CallerState.Result` |
| `artifact` | object | never | `buildWorkerArtifactsObject(cty.NilVal, Artifacts, true)`; empty object when none |

The object is anonymous; no assertion against `actionspec.CallerPlaceholder().Type()`.

## 3. Patched action-tree shape

The `action` root is split into:

```
direct   map[typeLabel]map[name]cty.Value
indexed  map[typeLabel]map[name]map[key]cty.Value
```

- A value that is an action block (`hasAttr(kind) && kind == "action"`) → `direct`.
- An object/map value without that marker → its keys are instance keys → `indexed`.
- Anything else → `direct` defensively.

Predecessors are inserted with `insertBlockValue` under the `"action"` kind dimension
and the tree is rebuilt with `mergeKindValues` → `cty.ObjectVal`, or `cty.EmptyObjectVal`
when empty. This mirrors `BuildEvalContext`'s publication shape (`048c`).

## 4. Scope strings (diagnostic prefix)

| Host kind | Scope |
|-----------|-------|
| `worker` | `worker "<name>"` |
| `merge` | `merge "<name>"` |
| `dynamic_worker` | `dynamic_worker "<node name>" workers element "<instance>"` |

`<name>` is the last address segment via `nodeSimpleName`/`parseNodeAddress`.

## 5. Error table

See `contracts/after-eval.md` §4 for the verbatim messages (mirrors the slice §5.4).
