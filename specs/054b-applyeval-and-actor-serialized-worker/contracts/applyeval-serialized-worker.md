# Contract — `internal/applyeval` `serialized_worker` apply-time API

## 1. Runtime state input

```go
type SerializedWorkerRuntimeResult struct {
    Address      string
    Name         string
    URL          string
    InitialURL   string
    WorkBranch   string
    CommitSHA    string
    WorkBranches []string
    Workers      map[string]WorkerRuntimeResult
    Completed    bool
}

type RuntimeState struct {
    Sources            map[string]SourceRuntimeState
    Workers            map[string]WorkerRuntimeResult
    DynamicWorkers     map[string]DynamicWorkerRuntimeResult
    SerializedWorkers  map[string]SerializedWorkerRuntimeResult // additive, nil-safe
    Merges             map[string]MergeRuntimeResult
    Modules            map[string]ModuleRuntimeResult
}
```

A `nil` `SerializedWorkers` map MUST behave exactly like an empty map (`completed == false` for every
`serialized_worker` node).

## 2. Runtime value produced by `BuildEvalContext`

For every planned `serialized_worker.<name>` node, `vars["serialized_worker"]` contains `<name>`
mapped to **exactly** these 8 attributes:

| Attribute | Type | Value before completion | Value after completion |
|---|---|---|---|
| `address` | `string` | `serialized_worker.<name>` | same |
| `kind` | `string` | `"serialized_worker"` | same |
| `name` | `string` | `<name>` | same |
| `url` | `string` | initial upstream URL, else unknown | same |
| `work_branch` | `string` | unknown | last slice's published work branch |
| `commit_sha` | `string` | unknown | last slice's published commit SHA |
| `workers` | `map(object)` | unknown | map `<slice>` → `{address, kind = "worker", name, url, work_branch, commit_sha}` |
| `work_branches` | `list(string)` | unknown | ordered per-slice work branches |

`url` resolution order: `res.URL` → `res.InitialURL` → `readStringAttr(node.Config, "url")` →
`upstreamURLValue(node.Config)`; when nothing is resolvable the attribute is
`cty.UnknownVal(cty.String)`.

`workers` element type (also used to type the unknown map before completion):

```hcl
object({
  address     = string
  kind        = string   # always "worker"
  name        = string
  url         = string
  work_branch = string
  commit_sha  = string
})
```

`work_branches` elements are unknown until their slice publishes; the whole list is unknown before
dispatch. Order is exactly the declaration order of `workers`.

Exported constructor:

```go
func SerializedWorkerRuntimeValue(node plan.NodeSpec, res SerializedWorkerRuntimeResult) cty.Value
```

Equivalent to `buildSerializedWorkerValue(node, res, true)`; mirrors `DynamicWorkerRuntimeValue`.

## 3. `EvalSerializedWorker`

```go
type NamedWorkerEval struct {
    Name   string
    Config workerspec.Config
}

type SerializedWorkerEval struct {
    Address   string   // node.Address, e.g. serialized_worker.impl
    Name      string
    URL       string   // initial upstream URL
    Ref       string   // initial upstream ref (branch/tag)
    CommitSHA string   // initial upstream commit SHA (may be "" for a branch ref)
    Workers   []NamedWorkerEval
}

func EvalSerializedWorker(
    ctx *hcl.EvalContext,
    node plan.NodeSpec,
    defaults workerspec.InheritedWorkerDefaults,
    opts ...EvalOption,
) (SerializedWorkerEval, error)
```

Behaviour:

1. `node.Kind != "serialized_worker"` → `applyeval: expected serialized_worker node, got "<kind>" (<addr>)`.
2. `ctx == nil` → `applyeval: eval context is nil`.
3. Initial upstream is resolved with the existing `evalApplyUpstream(evalCtx, node.Config, node.Address)`
   path, i.e. `upstream_expr` is parsed/re-evaluated first and the planned `upstream` value is the
   fallback. The result must be wholly known; otherwise the standard
   `"<addr> upstream must be wholly known during apply"` error is returned.
4. The `workers` expression is resolved by a `dynamic_worker` analogue (`workers_expr` string parsed
   with `hclsyntax.ParseExpression`, else the planned `workers` value, else
   `"<addr> serialized_worker missing workers"`).
5. The ordered list is decoded with `workerspec.EvalSerializedWorkerList(ctx, expr, defaults.WithContext(ctx),
   node.Address, readStringAttr(node.Config, "upstream_expr"))`. `workerspec` enforces the frozen 054a
   rules (element-level `upstream` rejected, unique names).
6. Every element is materialized with the **existing** `materializeDynamicWorkerItem(ctx, node, item,
   evalOpts)` path — no duplicated decode/deferred logic. `upstream` is inherited by the parent's
   `upstream_expr` through `DefaultUpstreamExpr`; deferred element expressions are re-evaluated here.
7. Declaration order is preserved. `workers = []` yields `len(Workers) == 0` and no error.

## 4. `EvalSerializedWorkerItem`

```go
func EvalSerializedWorkerItem(
    ctx *hcl.EvalContext,
    node plan.NodeSpec,
    name string,
    defaults workerspec.InheritedWorkerDefaults,
    opts ...EvalOption,
) (workerspec.Config, error)
```

Re-materializes a single slice at dispatch time (the chain may need the element's deferred value
re-evaluated after an upstream slice published). Errors with
`serialized_worker <addr>: worker "<name>" is missing from the evaluated workers list` when the slice
name is not declared.

## 5. After-chain host contract

`AfterHost{Node: <serialized_worker node>, Instance: "<slice>"}` resolves the slice's `after` chain:

- `afterChainScope` → `serialized_worker "<name>" workers element "<slice>"`.
- `resolveAfterValue` reads `workers[<instance>].after` from the planned `workers` value (deferred
  `workers` is handled by the caller through `AfterExpr`).
- A missing instance errors with
  `applyeval: serialized_worker "<name>" has no workers element "<slice>"`, which the RunActor uses to
  fall back to the deferred `workers_expr` (`expandedInstanceAfterExpr`).

## 6. Merge-source contract (unchanged behaviour)

A `serialized_worker.<name>` reference used as a merge source contributes **one** branch: the parent's
`work_branch`, which is unknown until the whole chain succeeded. `work_branches` is deliberately not
flattened (blueprint §6).
