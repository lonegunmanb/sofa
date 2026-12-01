# Implementation Plan — Slice 047: `dynamic_worker` → `workers = list(object)`

**Input**: `specs/047-dynamic-worker-list-schema-and-runtime/spec.md`
**Blueprint**: `docs/stage5/047-dynamic-worker-list-schema-and-runtime.md` §3 (package map A–L)

## 1. Constitution check

| Principle | Gate | Evidence in this slice |
| --- | --- | --- |
| I — Spec-First | `spec.md`, `plan.md`, `data-model.md`, `contracts/`, `tasks.md` land before any production code | this directory; `tasks.md` lists the RED tests ahead of each implementation task |
| II — Anti-Monolith | one frozen HCL block family only | grammar + plan→apply contract of `dynamic_worker` only; `action`/`after`/`trap`/`serialized_worker` untouched |
| III — TDD | every story has failing tests first | `tasks.md` phase 2/3 pairs RED→GREEN per package; RED runs captured in `.sofa/artifacts/summary.md` |
| IV — Two-Tier tests | pure, deterministic Tier 1 only | no new integration fixtures; all decoding/expansion tests are pure |
| V — Runtime safety | epoch/branch invariants unchanged | dispatch still goes through the existing epoch-checked instance runner; only the *order source* changes |
| VI — `golden` not re-implemented | no custom `for_each`/`depends_on`/`precondition`/`dynamic` handling | block decoding delegates meta attributes to `golden.MetaAttributeNames`/`MetaNestedBlockNames`; the `006` `dynamic "worker"` exception is deleted from `AGENTS.md` |

## 2. Design decision — decode each element with the *existing* worker decoder

The blueprint asks for one decoding path so that "all other fields are 1:1 with the
top-level `worker`" and "`artifact()`/`import_artifact` resolve inside the same object".

Rather than re-implementing ~900 lines of nested-block decoding (`artifacts`, `imports`,
`qc`, `gatekeepers`, `fallbacks`, `retry`, `tool_uses`, `skill_directories`, policies) as
value-based code — which would duplicate (and eventually drift from) `WorkerBlock` and
violate *one decoding path* — every `workers` element is **re-materialized as an HCL block
body and decoded by `WorkerBlock.Decode` itself**:

1. `internal/worker/spec/object_source.go` converts one `workers` element (a `cty.Value`
   object) into HCL source: worker attributes stay attributes; `artifacts`/`imports`
   maps and `qc`/`retry` objects and `fallbacks`/`gatekeepers`/`tool_uses` lists become the
   nested blocks the existing schema expects.
2. Every *leaf* value is emitted as a reference to a generated eval-context variable
   (`__sofa_leaf_N`) bound to the original `cty.Value`, so unknown values and
   `golden.SensitiveMark` marks survive evaluation untouched.
3. The generated source is parsed twice (once with `hclsyntax`, once with `hclwrite`) and
   assembled with `golden.NewHclBlock`, exactly like the existing `worker_test.go`
   helper; `WorkerBlock.Decode(block, ctx)` then performs the real decode.
4. `planned.UpstreamExpr` is cleared for synthesized elements (there is no per-element
   source expression); the *dynamic* block's own `workers_expr` is the expression that is
   re-evaluated at apply time, so nothing is lost.

Because the whole element object is already evaluated before the block is synthesized, the
`artifact("x")` / `import_artifact.x` locals cannot be resolved by `WorkerBlock` (they are
locals of the *block*, created during decode). They are therefore resolved **before**
decoding, with a two-pass evaluation of the `workers` expression:

* pass A evaluates `workers` with a stub `artifact()` returning
  `cty.UnknownVal(artifactValueType)` and `import_artifact = cty.DynamicVal`; the element
  structure (`name`, `artifacts`, `imports`) is still known, so the declared artifact/import
  maps can be decoded and merged per name (conflicts rejected);
* pass B re-evaluates `workers` with real `artifact()`/`import_artifact` bound to the merged
  maps, and the resulting elements are decoded as above.

## 3. Package-by-package change map

### A. `internal/worker/spec/object_decode.go` (new)

```go
type InheritedWorkerDefaults struct {
    Sandbox, Harness, ModelProvider cty.Value // NilVal when no module singleton exists
    SandboxCandidates              int
    HarnessCandidates              int
    ModelProviderCandidates        int
}
type NamedWorkerItem struct { Name string; Config Config; Value cty.Value }

func ResolveInheritedWorkerDefaults(ctx *hcl.EvalContext) InheritedWorkerDefaults
func DecodeWorkerObject(val cty.Value, defaults InheritedWorkerDefaults, scope string) (NamedWorkerItem, error)
func DecodeWorkerObjects(listVal cty.Value, defaults InheritedWorkerDefaults, scope string) ([]NamedWorkerItem, error)
func EvalWorkerList(ctx *hcl.EvalContext, expr hcl.Expression, defaults InheritedWorkerDefaults, scope string) ([]NamedWorkerItem, error)
```

* inherited defaults are injected into the element object before synthesis (only where the
  key is absent or `null`), so `WorkerBlock` still validates the final reference;
* `DecodeWorkerObject` is pure and reusable by slice 054 (`serialized_worker`, with an
  `AllowOmitUpstream` option that is *not* wired into `dynamic_worker`);
* `EvalWorkerList` returns `(nil, nil)` when the list is unknown at plan time.

### B. `internal/worker/spec/dynamic.go` (rewrite)

```go
type DynamicConfig struct {
    Name        string
    Parallelism *int
    Workers     cty.Value // plan-time evaluated list, may be unknown
    WorkersExpr string
    Items       []NamedWorkerItem
    Inherited   InheritedWorkerDefaults
}
```

Deletions: `Serial`, `ForEach`, `ForEachExpr`, `IteratorName`, `Content`,
`ContentTemplate`, `virtualWorker`, `reservedDynamicWorkerIterators`,
`buildVirtualWorkerBlock`, `cloneWriteBlockAs`, `extractDynamicWorkerIterator`,
`deriveDynamicWorkerElementVal`, `buildDynamicWorkerEvalContext`.

`ExecuteDuringPlan` value:
`{address, kind = "dynamic_worker", name, workers = map(worker_item_type), work_branches = list(string)}`,
with `workers`/`work_branches` unknown; `worker_item_type` is the union of decoded item
artifact names (plus `result` when any item declares a terminating tool). When the list is
unknown, the item type is derived from the *type* of the evaluated `workers` value.

### C. `internal/planner/export.go`

`encodeDynamicWorkerConfig` emits exactly `name`, `parallelism`, `workers` (list of
plan-shape worker objects in index order), `workers_expr`. Unknown leaves are encoded as
`null` so the `.sofaplan` archive stays valid JSON/msgpack.

### D. `internal/plan/display.go`
`stripInternalExprFields` deletes `workers_expr` for `dynamic_worker` (replacing the
`content_template`/`for_each_expr` handling).

### E. `internal/plan/skills.go`
`normalizePlan` applies `normalizeWorkerConfig` to **each `workers` element** (and to its
`qc`), preserving list order and sensitivity marks.

### F. `internal/planner/defaults.go`
`injectDynamicWorkerModuleDefaults` no longer rewrites `content`; object contents are
expression-generated, so the planner instead injects implicit `depends_on` edges to the
module-unique `sandbox`/`harness`/`model_provider` singletons so they are applied before the
list is evaluated.

### G. `internal/planner/worker_fallback.go`
Fallback ancestry validation iterates `workers` elements instead of `dynamic "worker"` /
`content`. Static validation is best-effort (skipped when the target cannot be evaluated at
plan time); the authoritative check stays in `WorkerBlock.ExecuteDuringPlan`
(`reg.ValidateWorkerFallbackTargets`). Exact `worker` error texts unchanged.

### H. `internal/planner/config.go`
Only dependency-edge and known-branch collection alignment for the new attribute shape; no
new exported API.

### I. `internal/applyeval/eval.go`

```go
func EvalDynamicWorkerList(ctx *hcl.EvalContext, node plan.NodeSpec,
    defaults workerspec.InheritedWorkerDefaults) ([]workerspec.NamedWorkerItem, error)
```

Replaces `EvalDynamicWorkerKeys`, `EvalDynamicWorkerCollection`, `ProjectDynamicInstance`,
`extractForEachCollection`, `bindDynamicIteratorContext`. Re-evaluates `workers_expr` when
present, otherwise decodes the stored plan-shape `workers` list; returns items strictly in
index order, and `(nil, nil)` for an empty list.

### J. `internal/applyeval/context.go`
`buildDynamicWorkerValue` reads the ordered `workers` list instead of `content`;
`dynamicWorkerItemType`, `buildWorkerArtifactsObject` and terminating-tool detection derive
from the decoded items.

### K. `internal/actor/config/plan_refs.go`
`collectNodeRefs` walks every `workers` element (replacing the `content` walk).

### L. `internal/actor/run/run_actor.go`, `types.go`
Uses `EvalDynamicWorkerList`; `rec.DynamicKeys` = names in index order;
`rec.DynamicElements` keyed by name; the dispatch loop iterates `DynamicKeys` (no lexical
assumption); empty list ⇒ 0 instances ⇒ `SUCCEEDED`; rehydration keeps the persisted order;
`serial` disappears from `plannedDynamicParallelism`/`dynamicWorkerDispatchLimit`.

## 4. Complexity tracking

| Risk | Mitigation |
| --- | --- |
| Synthesized-source decoding diverges from real block decoding | it *is* the real decoder; only the syntax is generated |
| Generated source loses marks/unknowns | every leaf is a variable reference bound to the original value |
| `workers` type unknown at plan time | item type derived from the value *type*; instances re-decoded at apply |
| Partitioned `artifact()` support | two-pass evaluation with merged, conflict-checked artifact maps |
| Large fixture migration | every fixture is mechanically rewritten to the list form |

## 5. Rollout / migration

1. `AGENTS.md` §5: delete the `006` `dynamic "worker"` exception sentence.
2. `docs/hcl-contract.md` §4: document `workers = list(object)`, index-order dispatch,
   empty-list semantics, singleton inheritance, object-form structured members and the
   deferral of `[for ...]`.
3. `examples/copilot-agy-self-host/main.sofa.hcl`: migrate to `workers = [for ...]` and keep
   `merge.sources = dynamic_worker.implement_slices`.
4. Migrate every Go fixture that still uses `dynamic "worker"` (13 files).
