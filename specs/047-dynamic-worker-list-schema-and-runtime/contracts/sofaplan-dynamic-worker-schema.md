# Contract — `.sofaplan` `dynamic_worker` node config

`plan.NodeSpec.Config` for a `dynamic_worker` node is a `cty.ObjectVal` with exactly four
keys. Both the in-memory plan and the serialized `.sofaplan` archive use this shape.

| Key | Type | Notes |
| --- | --- | --- |
| `name` | `string` | block label |
| `parallelism` | `number` or `null` | `null` = unlimited |
| `workers` | `list(object(...))` | plan-shape worker configs, index order; `[]` when the plan could not decode elements |
| `workers_expr` | `string` | source text of the `workers` attribute; `""` when the plan decoded the elements |

## Element shape

Each element is the same object `encodeWorkerConfig` produces for a top-level `worker`
node (`upstream`, `upstream_expr` = `""`, `sandbox`, `harness`, `model_provider`, `model`,
`profile`, `reasoning_effort`, `system_prompt`, `prompt`, `writable_paths`,
`human_approval`, `checkpoint_every_rounds`, `permission`, `skill_directories`, `tool_ids`,
`terminate_tool_id`, `artifacts`, `imports`, `qc`, `fallbacks`, `retry`, `tool_uses`, ...).

Order matters: `workers[i]` is the plan-shape config of the instance named
`DynamicKeys[i]`.

## Unknown values

`export.go` recurses the value and replaces unknown leaves with `null` of the same type so
`ctyjson.MarshalType` + `ctymsgpack.Marshal` always succeed. Deferred elements are
re-decoded from `workers_expr` at apply time, so a `null` placeholder is never used to
configure a real instance.

## Display view

`internal/plan/display.go` removes `workers_expr` from the display projection (source text
of a worker body may contain secrets); the plan archive keeps it because the run actor
needs it to re-evaluate the list at apply time.

## Block runtime value

```hcl
{
  address      = "dynamic_worker.<name>"
  kind         = "dynamic_worker"
  name         = "<name>"
  workers      = map(object(...))   # unknown until apply
  work_branches = list(string)      # unknown until apply; index order
}
```

`work_branches` is consumed by `merge.sources` (slice 046) and by `serialized_worker`
(slice 054); `workers` stays a name-keyed map whose values carry the item artifact map,
`url`, `work_branch`, `commit_sha` and (when a terminating tool exists) `result`.
