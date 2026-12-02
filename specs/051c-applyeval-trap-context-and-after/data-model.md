# Data Model — Slice 051c

## 1. Published `trap` objects (from `BuildEvalContext`)

Shape mirrors `trapspec.TrapConfig.Value()` (no `id`, no `*_expr`). Values come from
`plan.NodeSpec.Config` produced by `encodeTrapConfig`.

### Common keys

| Key | cty type | Notes |
| --- | --- | --- |
| `address` | known `string` | `Config["address"]` (bracketed for instances), else `node.Address` |
| `kind` | `"trap"` | constant |
| `type` | known `string` | `human`/`timer`/`probe`/`github_pr` |
| `name` | known `string` | `nodeSimpleName(node, Config["name"])` |

### Per-type runtime leaves

| Type | Extra keys |
| --- | --- |
| `human` | `outcome` unknown string; `feedback` unknown string |
| `timer` | `completed_at` unknown string |
| `probe` | `outcome` unknown string; `summary` unknown string; `payload` `cty.DynamicVal` |
| `github_pr` | `pr_number` planned number (known/unknown) or `cty.UnknownVal(cty.Number)`; `outcome`, `state`, `merge_commit_sha`, `url`, `branch`, `commit_sha` unknown strings |

Never published: `id`, `prompt_expr`, `bind_sha_expr`, `artifacts_expr`, `input_expr`,
`source_expr`, `pr_number_expr`, `pass_on`, `reworks`, `options`, `env_refs`.

### Instance shape

`trap.<type>.<name>[<key>]` nodes publish:

```
trap.<type>.<name> = { <key> = <instance object>, ... }
```

Each instance object carries its own bracketed `address`.

## 2. `AfterStepSpec` (extended usage)

| Field | Type | Source |
| --- | --- | --- |
| `Index` | `int` | chain position; preserved verbatim |
| `Kind` | `string` | `"action"` or `"trap"` |
| `Address` | `string` | `action.<type>.<name>([key])` / `trap.<type>.<name>([key])` |

## 3. Trap step output (`EvalAfterStepConfig` for `Kind == "trap"`)

| Key | Type | Present |
| --- | --- | --- |
| `address` | known string | always |
| `kind` | `"trap"` | always |
| `type` | known string | always |
| `name` | known string | always |
| `prompt` | known non-empty string | `human` |
| `bind_sha` | known string \| null string | `human` |
| `artifacts` | tuple of object (`name`, `path`, plus original attrs); empty tuple when unset | `human` |

The object is wholly known. `timer`/`probe`/`github_pr` return metadata only in this slice.

## 4. `AfterStepOutput` (unchanged)

| Field | Type | Notes |
| --- | --- | --- |
| `Step` | `AfterStepSpec` | predecessor; `0 <= Step.Index < step.Index`, `Step.Kind` matches address root |
| `Output` | `cty.Value` | inserted into the `action` or `trap` tree per `Step.Kind` |

## 5. Tree patching (generalized from 050a)

`splitAfterTree(raw, kind)` partitions a published root into:

```
direct  map[typeLabel]map[name]cty.Value
indexed map[typeLabel]map[name]map[key]cty.Value
```

- a value with `kind == <kind>` → `direct`;
- an object/map without that marker → its keys are instance keys → `indexed`;
- anything else → `direct` defensively.

Predecessors are inserted with `insertBlockValue` under the matching kind dimension and the
root is rebuilt with `mergeKindValues` → `cty.ObjectVal`, or `cty.EmptyObjectVal` when empty.

## 6. Child context variables

| Variable | Source |
| --- | --- |
| `caller` | `CallerValue(caller)` |
| `action` | parent `ctx.Variables["action"]` patched with `action` predecessors |
| `trap` | parent `ctx.Variables["trap"]` patched with `trap` predecessors |

Everything else resolves through the parent `hcl.EvalContext`.
