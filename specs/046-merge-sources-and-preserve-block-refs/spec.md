# Feature Specification: `merge.sources` block references + `preserve.upstream` shorthand

Feature branch: `046-merge-sources-and-preserve-block-refs`
Input: Stage 5 blueprint `docs/stage5/046-merge-sources-and-preserve-block-refs.md`
Depends on: `045-upstream-block-references`

## Summary

`merge` currently accepts `sources` as a list of **branch-name strings**, forcing operators to write
`dynamic_worker.impl.work_branches` or `[worker.a.work_branch]`. That spelling breaks the
"code-producing blocks are first-class values" model introduced by slice `045` and makes
`dynamic_worker` convergence impossible to stream (the whole list must be known up-front).

This slice replaces the branch-string grammar with **direct block references** and adds a
`preserve { upstream = <block> }` shorthand that derives `url` and `branch` from a
code-producing block.

## User Stories

### US1 — Operator references a whole `dynamic_worker` as merge candidates

```hcl
merge "integrate" {
  upstream = source.repo
  sources  = dynamic_worker.verify_notifications
}
```

* The `dynamic_worker` block object is accepted as-is; zero instances at Apply time is legal and
  the merge converges immediately at `BaseSHA`.
* Instances are expanded in the frozen `Keys` (DynamicKeys) order, one candidate per instance,
  each contributing its own `work_branch`.
* The merge does not wait for all instances: it starts as soon as `upstream` is satisfied and
  enqueues each candidate as it succeeds.

**Acceptance**: `internal/merge/spec` accepts the value; `applyeval.EvalMergeBase` flattens to the
instance branch names in `Keys` order; `run` streams per-instance enqueues.

### US2 — Operator references a mixed list of blocks

```hcl
merge "integrate" {
  upstream = source.repo
  sources  = [worker.a, worker.b, merge.pre]
}
```

* `worker` contributes `work_branch`; `merge` contributes `work_branch`; each `dynamic_worker`
  expands to its instances.
* Declaration order of the list is preserved in the flattened candidate order.

**Acceptance**: ordered flattening test in `internal/applyeval/eval_test.go`.

### US3 — Operator writes the `preserve` shorthand by block reference

```hcl
preserve "keep" {
  upstream = worker.impl
}
```

* `url` is derived from `<upstream>.url`; `branch` from `<upstream>.work_branch`.
* Declaring `branch` **and** `upstream` is rejected.
* Declaring neither is rejected.
* Declaring an explicit `url` together with `upstream` is validated for equality at Plan.

**Acceptance**: `internal/source` + `internal/planner` tests; multi-`source` modules work without
repeating `url`.

## Deterministic Invariants

| # | Invariant |
|---|-----------|
| I1 | `sources` is always a **code-producing block value** or a collection thereof; branch strings are never accepted. |
| I2 | Flattened candidate order = declaration order; a `dynamic_worker` element expands in `Keys` order in place. |
| I3 | While any element is not wholly known: `SourcesKnown == false`, `Sources == nil`, no error. |
| I4 | Zero resolved candidates with `SourcesKnown == true` ⇒ merge succeeds at `BaseSHA` with no `EnqueueCandidate` calls. |
| I5 | `preserve` sets exactly one of `branch` / `upstream`. |
| I6 | `preserve.upstream` accepts `worker` / `merge` block values only. |
| I7 | Meta-attributes / meta-nested-blocks continue to delegate to `golden.MetaAttributeNames` / `golden.MetaNestedBlockNames`. |
| I8 | `dynamic_worker.work_branches` remains exported for slice `047`; it is only forbidden **inside `sources`**. |

## Plan-Time Failure Catalog (exact message texts)

| Condition | Message |
|---|---|
| `sources = null`, `sources = []`, `sources = "b"`, `sources = [worker.a.work_branch]`, `sources = dynamic_worker.x.work_branches` | `merge %q sources must reference worker, dynamic_worker, or merge blocks directly, not branch strings` |
| known `merge.upstream` URL differs from a known `sources` element URL, or two known `sources` element URLs differ | `merge %q references multiple distinct source repositories` |
| two distinct URLs *inside* `upstream` | `merge %q upstream references multiple distinct source repositories` (unchanged) |
| `preserve` declares both `branch` and `upstream` | `preserve %q cannot set both branch and upstream` |
| `preserve` declares neither | required-attribute error naming `branch` and `upstream` |
| `preserve.upstream = source.repo` | rejects source blocks (source branches are protected by the `source` block itself) |
| `preserve.upstream = { source = ..., ref = ... }` | rejects fallback literals |
| explicit `preserve.url` != `upstream.url` | Plan-time equality error |

## Out of Scope (anti-monolith boundary)

`dynamic_worker` `workers = list(object)` schema, removal of `dynamic "worker"`, `serial`,
`action`, `after`, `trap`, `serialized_worker`, `human_approval` removal, sandbox/container work.

## Measurable Acceptance Criteria

1. `sources = dynamic_worker.impl` decodes with `kind == "dynamic_worker"`.
2. `sources = [worker.a, worker.b]` and `sources = [worker.a, dynamic_worker.impl, merge.pre]` decode.
3. Every row of the failure catalog is asserted with `require.ErrorContains` and the exact text.
4. Ordered flattening of `[worker.a, dynamic_worker.impl, merge.pre]` yields declaration order with
   the `dynamic_worker` block expanded in place.
5. `SourcesKnown == false` while one sibling instance is still unknown; zero-instance ⇒ known empty.
6. `run` with `sources = dynamic_worker.impl` and 2 instances enqueues candidate 1 while candidate 2
   is still `RUNNING`; empty `dynamic_worker` ⇒ `CommitSHA == BaseSHA`, zero `EnqueueCandidate`.
7. `preserve "keep" { upstream = worker.impl }` derives `(url, work_branch)` in single- and
   multi-`source` configs.
8. `preserve "main" { branch = "main" }` still satisfies `merge.target_branch = "main"` protection.
9. Zero `sources = ...work_branches` / `sources = [*work_branch*]` occurrences remain outside
   frozen `docs/stage*` blueprints and historical `specs/0xx` archives.
10. `gofmt -l .` prints nothing, `go vet ./...` clean, `go test ./... -count=1` all green.
