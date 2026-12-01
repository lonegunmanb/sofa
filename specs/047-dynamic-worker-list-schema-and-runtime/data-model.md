# Data Model — Slice 047

## 1. `workerspec.InheritedWorkerDefaults`

Module-unique singletons a `workers` element inherits when it omits the key.

| Field | Type | Semantics |
| --- | --- | --- |
| `Sandbox` | `cty.Value` | the module's single `sandbox` block value; `cty.NilVal` when the module declares 0 or ≥2 sandboxes |
| `Harness` | `cty.Value` | the module's single `harness` block value; `cty.NilVal` when 0 or ≥2 |
| `ModelProvider` | `cty.Value` | the module's single `model_provider` block value; `cty.NilVal` when 0 or ≥2 |
| `SandboxCandidates` | `int` | number of module `sandbox` blocks (0, 1, N) |
| `HarnessCandidates` | `int` | number of module `harness` blocks |
| `ModelProviderCandidates` | `int` | number of module `model_provider` blocks |

Resolution rules when an element omits a key (`null` counts as "omitted" for
`sandbox`/`harness`, and as "opt out" for `model_provider`):

* `sandbox`/`harness`: 1 candidate → inherit; 0 → `worker %q sandbox|harness is required`;
  ≥2 → `worker %q must declare sandbox explicitly: the module declares N sandbox blocks`.
* `model_provider`: 1 candidate → inherit; 0 → no provider; ≥2 → ambiguity error;
  explicit `null` → no provider.

`ResolveInheritedWorkerDefaults(ctx)` reads the `sandbox`, `harness` and `model_provider`
objects already present in the golden eval context (produced by the module singletons).

## 2. `workerspec.NamedWorkerItem`

| Field | Type | Semantics |
| --- | --- | --- |
| `Name` | `string` | value of the element's `name` attribute; unique within the list, `validateSafeLabel`-clean |
| `Config` | `Configuration` (`Config`) | the plan-shape worker configuration produced by `WorkerBlock.Decode` |
| `Value` | `cty.Value` | the raw element object as evaluated, used to materialize the instance at apply time |

Order of a `[]NamedWorkerItem` **is** the list index order of `workers`.

## 3. `workerspec.DynamicConfig`

| Field | Type | Semantics |
| --- | --- | --- |
| `Name` | `string` | `dynamic_worker "<name>"` label |
| `Parallelism` | `*int` | `nil` = unlimited; otherwise > 0 |
| `Workers` | `cty.Value` | plan-time evaluated `workers` value (list/tuple, possibly unknown) |
| `WorkersExpr` | `string` | source text of the `workers` attribute, re-evaluated at apply when the value was unknown |
| `Items` | `[]NamedWorkerItem` | decoded items when `Workers` was known at plan time |
| `Inherited` | `InheritedWorkerDefaults` | defaults used for plan-time decoding; re-resolved at apply from the apply context |

Removed: `Serial`, `ForEach`, `ForEachExpr`, `IteratorName`, `Content`, `ContentTemplate`.

## 4. `.sofaplan` `dynamic_worker` config shape

```hcl
{
  name         = string             # block label
  parallelism  = number | null      # null when unlimited
  workers      = list(object(...))  # plan-shape worker configs, index order; [] when unknown
  workers_expr = string             # "" when the list was known at plan time
}
```

`workers` elements use the same plan shape as `encodeWorkerConfig` for a top-level worker
(`name`, `upstream`, `upstream_expr` (""), `sandbox`, `harness`, `model_provider`, `model`,
`system_prompt`, `prompt`, `artifacts`, `imports`, `qc`, `fallbacks`, `retry`,
`tool_uses`, ...). Unknown leaves are encoded as `null` so the archive stays JSON/msgpack
serializable.

## 5. Per-item runtime record

| Field | Where | Semantics |
| --- | --- | --- |
| `DynamicKeys` | `record.DynamicKeys` (`[]string`) | instance names in list index order; never sorted |
| `DynamicElements` | `record.DynamicElements` (`map[string]cty.Value`) | raw element value keyed by name |
| `DynamicExpanded` | `record.DynamicExpanded` (`bool`) | true once expansion happened (also true for an empty list) |
| `DynamicWorkBranches` | block value `work_branches` | `["<name0>", "<name1>", ...]` in index order |
| `workers` | block value map | `name -> worker item value` (artifact map, `url`, `work_branch`, `commit_sha`, optional `result`) |

## 6. State transitions

```text
PLANNED ──(workers known)──► items decoded at plan ──► DynamicKeys in index order
PLANNED ──(workers unknown)► workers_expr stored ──► apply: EvalDynamicWorkerList
                                                      ├─ 0 items ──► SUCCEEDED
                                                      └─ N items ──► dispatch 0..N-1
```
