# Feature Specification — Slice 054a: `serialized_worker` schema & upstream reference

**Feature directory**: `specs/054a-serialized-worker-spec-and-upstream-ref/`
**Status**: Implemented by this slice
**Blueprint**: `docs/stage5/054-serialized-worker-schema-and-rolling-runtime.md` §1.1, §1.2, §2, §3.1, §4 (schema/planner/export/doc parts only)

## 1. Summary

Add a new code-producing block type, `serialized_worker "<name>"`, whose `workers` list is
executed **strictly one slice after another**. Each slice is a full `worker` body (the same
`list(object)` grammar introduced for `dynamic_worker` in slice 047), except that a slice
element may not declare its own `upstream`: the slice chain inherits the ordered base from
the preceding slice.

This slice (054a) delivers only the **declarative** half:

- HCL decoding, validation, plan-time evaluation and public block `Value()`;
- `serialized_worker` accepted as an `upstream` source by `worker`, `dynamic_worker`,
  `merge` and `preserve` blocks;
- planner registration, module-default injection, fallback ancestry, `.sofaplan` export
  and lossless round-trip, plan display redaction;
- host env-ref extraction for actor dispatch.

**Runtime serialization is explicitly out of scope.** `internal/applyeval/**` and
`internal/actor/run/**` are untouched by 054a. A plan containing `serialized_worker` is
*plannable, exportable, inspectable* after this slice but **not yet runnable**; strict
serial dispatch, rerun cascades and the real-Git rolling tests land in slice 054b.

## 2. Operator stories

### Story A — declare a serialized slice chain

As a workflow author I write:

```hcl
serialized_worker "implement" {
  upstream = worker.plan

  workers = [
    {
      name          = "slice-0"
      sandbox       = sandbox.go_env
      harness       = harness.copilot
      model         = "gpt-5"
      system_prompt = "Implement slice 0"
      prompt        = "Slice 0 ..."
    },
    {
      name          = "slice-1"
      sandbox       = sandbox.go_env
      harness       = harness.copilot
      model         = "gpt-5"
      system_prompt = "Implement slice 1"
      prompt        = "Slice 1 ..."
    },
  ]
}
```

so that each slice starts from the previous slice's final commit instead of the original
`upstream`, without me spelling out an explicit `upstream = worker.slice-0` chain.

### Story B — consume the serialized result

As a workflow author I write any of:

```hcl
worker "review" {
  upstream = serialized_worker.implement
  ...
}

merge "integrate" {
  upstream = source.repo
  sources  = [serialized_worker.implement, worker.review]
}

preserve "kept" {
  upstream = serialized_worker.implement
}
```

and the reference resolves to the resolved `(url, work_branch, commit_sha)` triple, exactly
like `worker.<name>` / `merge.<name>`.

### Story C — `.sofaplan` fidelity

As an operator running `sofa plan` / `sofa apply -plan` the exported node config keeps the
`workers` list in index order (slice order), the raw `workers_expr` and `upstream_expr`,
and the fully-evaluated `upstream` object, so the plan is reproducible without re-reading
the HCL.

## 3. Acceptance scenarios

1. **Happy path**: `upstream = source.repo` + two `workers` elements decode into two
   `NamedWorkerItem`s in index order. `Value()` exposes
   `{ address, kind = "serialized_worker", name, url, work_branch, commit_sha, workers, work_branches }`
   with `address`/`kind`/`name` known and `work_branch`/`commit_sha`/`workers`/`work_branches` unknown at plan time.
2. **Element upstream inheritance**: an element that omits `upstream` decodes with the
   serialized block's resolved `UpstreamURL`/`UpstreamRef`, even when that upstream is a
   deferred `module.*` or `local.*` expression (the raw expression text is spliced back,
   never a fabricated placeholder).
3. **Element upstream is forbidden**: any element that *sets* `upstream` (even `null`)
   fails with
   `serialized_worker "<name>" workers[<i>] must not set upstream; slices automatically chain from the preceding slice`.
4. **No parallelism / no serial**: `parallelism = 2` fails with
   `serialized_worker "<name>" does not accept parallelism; slices always run strictly one after another`;
   `serial = true` fails analogously.
5. **Schema rejection matrix**:
   - unknown attribute → `unsupported argument "<name>" in serialized_worker block`
   - unknown nested block (`fallback`, `qc`, ...) → `unsupported block type "<type>" in serialized_worker block`
   - legacy `dynamic "worker" { ... }` → `serialized_worker "<name>" no longer supports dynamic "worker" blocks; declare workers = [for ... : { ... }] instead`
   - missing `upstream` → `serialized_worker "<name>" upstream is required`
   - missing `workers` → `serialized_worker "<name>" workers is required`
   - `workers = null` → `serialized_worker "<name>" workers must not be null`
   - `workers = {}` → list-of-objects error
   - empty `name` → `... name must not be empty`
   - duplicate `name` → `serialized_worker "<name>" declares duplicate worker name "<dup>"`
6. **Golden meta constructs**: `for_each` and `depends_on` are accepted, and
   `precondition { condition = ..., error_message = ... }` is evaluated by golden; a failing
   precondition surfaces `error_message`.
7. **Deferred list**: `workers = [for s in local.deferred : { ... }]` with an unknown
   input yields no error, zero items, and a recorded `workers_expr`.
8. **Downstream references**: `upstream = serialized_worker.impl` resolves `URL/Ref/CommitSHA`
   in `ParseUpstreamValue`, `MergeBlock`, `WorkerBlock` and `PreserveBlock`; malformed
   objects (missing `work_branch`/`commit_sha`) are rejected.
9. **Plan round-trip**: `ExportPlan → plan.Marshal → plan.Unmarshal` preserves
   `{ name, upstream, upstream_expr, workers, workers_expr }`; display drops
   `workers_expr`/`upstream_expr`/`deferred_expression` but keeps `workers`.
10. **Module defaults**: like `dynamic_worker`, implicit `depends_on` edges to the
    module-unique `sandbox`/`harness`/`model_provider` singletons exist.
11. **Actor refs**: `ExtractPlanEnvRefs` / `ExtractNodeEnvRefs` return the
    harness/sandbox/model_provider env refs of both known `workers` and deferred `workers_expr`.

## 4. Out of scope

- Strict serial dispatch, base-SHA chaining, empty-list pass-through, rerun cascades and
  real-Git integration tests (slice 054b).
- Any edit to `internal/applyeval/**` or `internal/actor/run/**`.
