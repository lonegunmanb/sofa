# Data Model — Slice 054a

## 1. `SerializedConfig`

```go
type SerializedConfig struct {
	Name         string
	Upstream     cty.Value   // fully-evaluated upstream object (may be unknown/deferred)
	UpstreamExpr string      // raw HCL text, re-evaluated at Apply time
	UpstreamURL  string      // resolved repository URL (empty when deferred)
	UpstreamRef  string      // resolved branch/tag ref (empty when deferred)
	UpstreamSHA  string      // resolved pinned commit (empty unless the upstream exposes one)
	Workers      cty.Value   // evaluated workers list/tuple, or unknown/deferred
	WorkersExpr  string      // raw HCL text of the workers list
	Items        []NamedWorkerItem
	Inherited    InheritedWorkerDefaults
}
```

`Clone()` deep-copies `Items` (name, config, cty value, synthesized block) and leaves the cty
values shared, exactly like `DynamicConfig.Clone()`.

## 2. `SerializedWorkerBlock`

| Method | Contract |
|--------|----------|
| `Type()` | `""` (root block) |
| `BlockType()` | `"serialized_worker"` |
| `AddressLength()` | `2` |
| `CanExecutePrePlan()` | `false` |
| `Decode(block, baseCtx)` | validates labels/schema, parses `upstream`, evaluates `workers` |
| `ExecuteDuringPlan()` | per-element tool/MCP/source-URL/fallback validation, publishes `plannedValue` |
| `SerializedWorkerConfig()` | `SerializedConfig` clone |
| `Value()` | `plannedValue`, or `cty.DynamicVal` before planning |

Compile-time assertions: `golden.CustomDecode`, `golden.PlanBlock`, `golden.SingleValueBlock`.

## 3. `WorkerObjectOptions` extension

```go
type WorkerObjectOptions struct {
	AllowOmitUpstream  bool
	DefaultUpstreamExpr string // raw upstream expression spliced into an element that omits it
	OwnerBlockType      string // "dynamic_worker" (default) or "serialized_worker"
}
```

- Zero value preserves the slice-047 `dynamic_worker` behavior.
- `DefaultUpstreamExpr` is used only by `serialized_worker`; it is emitted verbatim as the
  synthesized worker's `upstream = <expr>` so deferred module/local upstreams keep working.
- `OwnerBlockType` is recorded on the synthesized `WorkerBlock` so `import_artifact`
  self-reference validation reports the correct owner.

## 4. `Value()` object shape

```
{
  address       = "serialized_worker.<name>"       (known string)
  kind          = "serialized_worker"              (known string)
  name          = "<name>"                          (known string)
  url           = <resolved upstream URL | unknown string>
  work_branch   = unknown string
  commit_sha    = unknown string
  workers       = unknown map(worker_item)          # map(name => worker value)
  work_branches = unknown list(string)
}
```

`worker_item` is `dynamicWorkerItemType(Items, Workers)`, i.e. the same projection used by
`dynamic_worker.<name>.workers` (`work_branch`, `commit_sha`, `url`, `artifact`, optional `result`).

## 5. `.sofaplan` node config

```go
cty.ObjectVal({
	"name":          cty.StringVal(cfg.Name),
	"upstream":      cfg.Upstream (or NullVal(DynamicPseudoType)),
	"upstream_expr": cty.StringVal(cfg.UpstreamExpr),
	"workers":       cfg.Workers (or DynamicVal when unknown nil),
	"workers_expr":  cty.StringVal(cfg.WorkersExpr),
})
```

Keys are stable and lossless through `plan.Marshal` / `plan.Unmarshal`.

## 6. Element decoding rules

| Element state | Behavior |
|---------------|----------|
| omits `upstream` | inherit `upstream = <serialized upstream expression>` verbatim |
| sets `upstream` (even `null`) | `serialized_worker "<name>" workers[<i>] must not set upstream; slices automatically chain from the preceding slice` |
| duplicate `name` | `serialized_worker "<name>" declares duplicate worker name "<dup>"` |
| non-object | `<scope> must be an object` |
| empty `name` | `<scope> name must not be empty` |
