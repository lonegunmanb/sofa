# Contract — `.sofaplan` `serialized_worker` node schema

## 1. Exported node

`ExportPlan` emits a `plan.NodeSpec` with:

- `Address`: `serialized_worker.<name>`
- `Kind`: `"serialized_worker"`
- `Dependencies`: the same ancestor set computed for every node
- `Config`: `encodeSerializedWorkerConfig`

The exported node set includes the new kind alongside `source`, `worker`, `dynamic_worker`,
`merge`, `module`, tools and traps.

## 2. Config keys

| Key | cty type | Meaning |
|-----|----------|---------|
| `name` | string | block name |
| `upstream` | unknown/object | evaluated upstream object; `NullVal(DynamicPseudoType)` when absent |
| `upstream_expr` | string | raw HCL expression text of `upstream` |
| `workers` | list/tuple or dynamic | evaluated workers list; `DynamicVal` when the list is deferred |
| `workers_expr` | string | raw HCL expression text of `workers` |

No `parallelism` key: `serialized_worker` has no parallelism.

## 3. Lossless round-trip guarantee

```
ExportPlan → plan.Marshal → plan.Unmarshal
```

must preserve `Config` byte-for-byte (cty `RawEquals`):

- `workers` keeps declaration (index) order, never lexical order;
- a deferred `workers` list stays unknown and its `workers_expr` is retained;
- `upstream`/`upstream_expr` survive so the chain base is reproducible without re-reading HCL.

`plan.Display` redacts the internal expression keys (`upstream_expr`, `workers_expr`) and
per-element `deferred_expression`, but keeps `workers`.

## 4. Module defaults

`serialized_worker` receives the same implicit `depends_on` edges to the module-unique
`sandbox`/`harness`/`model_provider` singletons as `dynamic_worker`, because its `workers`
list is expression-generated and cannot be rewritten in place.

## 5. Skills normalization

`plan`'s skill normalizer reuses `normalizeDynamicWorkerConfig` for `serialized_worker`, so
`skill_directories` and `qc.skill_directories` inside each element are rewritten relative to
the bundle exactly like `dynamic_worker`.

## 6. Actor env refs

`internal/actor/config` treats `serialized_worker` exactly like `dynamic_worker`:

- plan-time-known `workers` → collect each element's harness/sandbox/model_provider refs;
- deferred `workers_expr` → statically walk the expression and collect referenced block refs.

`referencedBlockAddress` recognizes the two-label root `serialized_worker.<name>`.
