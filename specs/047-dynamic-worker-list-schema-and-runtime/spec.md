# Feature Specification — Slice 047: `dynamic_worker` → `workers = list(object)`

**Feature directory**: `specs/047-dynamic-worker-list-schema-and-runtime/`
**Status**: Implemented by this slice
**Blueprint**: `docs/stage5/047-dynamic-worker-list-schema-and-runtime.md` §1–§4 (verbatim authority)

## 1. Summary

`dynamic_worker` currently copies Terraform's `dynamic` block grammar:

```hcl
dynamic_worker "implement_slices" {
  parallelism = var.parallelism
  dynamic "worker" {
    for_each = local.slices
    iterator = slice
    content { ... }
  }
}
```

That grammar forces the planner to synthesize a *virtual* `worker` block from `content`,
to bake an `iterator` name into the expression scope, and to carry a `serial` flag that the
run actor must special-case. This slice freezes the simpler, value-shaped grammar:

```hcl
dynamic_worker "implement_slices" {
  parallelism = var.parallelism

  workers = [
    for key, prompt in jsondecodewithtype(
      worker.plan_slices.result,
      object({ slices = map(string) })
    ).slices : {
      name             = key
      upstream         = worker.plan_slices
      sandbox          = sandbox.go_dev
      harness          = harness.copilot
      model_provider   = model_provider.work
      model            = var.work_model
      reasoning_effort = var.work_reasoning_effort
      writable_paths   = var.writable_paths
      human_approval   = var.human_approval
      system_prompt    = "..."
      prompt           = "Slice Key: ${key}\n\n${prompt}"
      artifacts = {
        summary = { type = "file", path = "summary.md", description = "...", required = true, non_empty = true }
      }
      qc = {
        sandbox        = sandbox.qc_audit
        harness        = harness.agy
        model_provider = null
        max_qc_rounds  = 3
        gatekeepers    = [{ name = "go_quality", command = ["go", "run", "./scripts/check-go-quality.go"], working_dir = ".", timeout = "10m", expect_exit_code = 0, require_clean_worktree = true }]
        criteria       = { spec_and_contracts = "...", tdd_and_tests = "...", code_quality_scope = "..." }
      }
    }
  ]
}
```

`serial`, `for_each`, `iterator`, `content`, `content_template` and nested `dynamic "worker"`
blocks are removed and rejected with dedicated diagnostics. Dispatch order becomes the
**list index order**, not a lexicographic key order.

## 2. User stories

### US-1 — Static list (plan-time known)
An operator declares `workers = [{ name = "slice-2", ... }, { name = "slice-10", ... }]`.
The planner decodes both elements at plan time, validates them exactly like top-level
`worker` blocks (artifacts, imports, qc, fallbacks, retry, tool_uses), and records
two instances whose plan-time order is `["slice-2", "slice-10"]`.

### US-2 — `[for ...]` over Apply-time inputs
An operator declares `workers = [for key, prompt in jsondecodewithtype(worker.plan_slices.result, ...).slices : { name = key, prompt = "Slice Key: ${key}\n\n${prompt}", ... }]`.
At plan time the collection is unknown (`worker.plan_slices.result` is unknown), so the
block must **not** fail: the planner stores the source expression (`workers_expr`),
produces an unknown `workers` map of the projected item type, and defers element decoding
to apply time. At apply time the expression is re-evaluated with the real upstream result
and expanded into N instances.

### US-3 — Singleton inheritance
`sandbox`, `harness` and `model_provider` may be omitted inside a `workers` element and are
then inherited from the module-unique singleton declarations:

* omitted or `null` `sandbox` → the single module `sandbox`; zero sandboxes → `sandbox is required`; two or more → explicit ambiguity error;
* omitted or `null` `harness` → the single module `harness`; zero → `harness is required`; two or more → explicit ambiguity error;
* omitted `model_provider` → the single module `model_provider`; zero → no provider (equivalent to `null`); two or more → explicit ambiguity error;
* an explicit `model_provider = null` always opts out, matching the top-level `worker` block.

### US-4 — Ordered dispatch
`dynamic_worker.<name>.work_branches` and the run-actor dispatch loop follow the list index
order of `workers`, never lexical order. With `workers = [{name="2-second"},{name="10-tenth"}]`
and `parallelism = 1`, `2-second` must start first.

### US-5 — Empty list
`workers = []` yields zero instances and the block completes immediately as `SUCCEEDED`
without contacting a sandbox, harness, or model provider.

## 3. Deterministic invariants

1. `DynamicKeys` is always `[element0.name, element1.name, ...]` — index order, never sorted.
2. `DynamicElements[name]` preserves the raw element value used to materialize the instance.
3. `workers` (map keyed by name) and `work_branches` (list, index order) remain the stable
   downstream contract consumed by `merge.sources` (slice 046) and `serialized_worker` (054).
4. Duplicate names in the list are a plan-time error; names must satisfy `validateSafeLabel`.
5. Every workers element is decoded by the *same* code path as a top-level `worker` block,
   so field defaults, validators, error texts and `artifact()` / `import_artifact` locals are
   identical.
6. `artifact()` and `import_artifact.<name>` resolve inside the same element's
   `system_prompt`, `prompt`, `qc.criteria`, and any other inherited string list.
7. Only `parallelism`, `workers` and `golden.MetaAttributeNames` (`depends_on`) are legal at
   block level; the only legal nested block is `golden.MetaNestedBlockNames`
   (`precondition`).
8. `serial` no longer influences dispatch: `plannedDynamicParallelism`/
   `dynamicWorkerDispatchLimit` continue to honour `parallelism` only.
9. Empty list ⇒ zero instances and `SUCCEEDED` (no apply-time evaluation error).

## 4. Plan-time failure catalog (exact texts)

| Condition | Message |
| --- | --- |
| block has zero or >1 labels | `dynamic_worker block must have exactly one name` |
| `parallelism` absent | allowed; defaults to unlimited |
| `parallelism <= 0` | `dynamic_worker %q parallelism must be positive` |
| attribute `serial` | `dynamic_worker %q no longer supports serial; declare workers = list(object) with parallelism instead` |
| attribute `for_each` / `iterator` | `dynamic_worker %q no longer supports %q; declare workers = [for ... : { ... }] instead` |
| attribute `content` / `content_template` | `dynamic_worker %q no longer supports %q; every workers element is the worker body` |
| nested block `dynamic` | `dynamic_worker %q no longer supports dynamic "worker" blocks; declare workers = [for ... : { ... }] instead` |
| any other unknown attribute | `unsupported argument %q in dynamic_worker block` |
| any nested block other than `precondition` | `unsupported block type %q in dynamic_worker block` |
| `workers` absent | `dynamic_worker %q workers is required` |
| `workers` is `null` | `dynamic_worker %q workers must not be null` |
| `workers` is a map/set/primitive | `dynamic_worker %q workers must be a list of objects; use [...] or [for ... : { ... }]` |
| element is not an object | `dynamic_worker %q workers element %d must be an object` |
| `name` absent/blank | `dynamic_worker %q workers element %d name must not be empty` |
| duplicate `name` | `dynamic_worker %q declares duplicate worker name %q` |
| unknown element attribute | `worker %q has unsupported argument %q` |
| `upstream` absent | `worker %q upstream is required` |
| `sandbox`/`harness` with zero module singletons | `worker %q sandbox is required` / `worker %q harness is required` |
| `sandbox`/`harness` with ≥2 module singletons | `worker %q must declare sandbox explicitly: the module declares 2 sandbox blocks` |
| `model_provider` with ≥2 module singletons | `worker %q must declare model_provider explicitly: the module declares 2 model_provider blocks` |

All other diagnostics (artifacts, imports, qc, gatekeepers, retry, tool_uses, fallbacks,
permission, human_approval, skill_directories) are inherited verbatim from the top-level
`worker` decoder and must not change.

## 5. Out of scope

`action`, `after`, `trap` (048–050), `serialized_worker` (054), removal of `human_approval`
(051–055), sandbox/container work, scheduler work, and any UI change. The stage-6/7
blueprints are untouched.

## 6. Acceptance criteria

* AC-1 `go build ./...`, `go vet ./...`, `go test ./... -count=1` are green.
* AC-2 `grep -rn 'dynamic "worker"' --include=*.go --include=*.hcl internal cmd examples web` returns nothing.
* AC-3 `grep -rn 'serial' internal/worker/spec/dynamic.go internal/planner/export.go internal/applyeval internal/actor/run` returns nothing.
* AC-4 A plan for `examples/copilot-agy-self-host` succeeds and the dynamic block expands to
  exactly the expected number of instances in list order.
* AC-5 Ordering test: `["2-second","10-tenth"]` with `parallelism = 1` dispatches `2-second` first.
* AC-6 Empty list plans, applies and completes `SUCCEEDED` with zero instances.
* AC-7 Cold-restart rehydration preserves the index order of `DynamicKeys`.
* AC-8 `merge.sources = dynamic_worker.implement_slices` still resolves (slice 046 contract).
