# Research — Slice 051b

All findings were verified against `github.com/lonegunmanb/golden@v0.0.0-20261125162047-059cc8cb0d1d`
and the repository at `feat(051a)` HEAD. They are proven by the tests in
`internal/planner/trap_test.go`, `internal/worker/spec/worker_test.go` and
`internal/merge/spec/schema_test.go`.

## R-1 — The trap registry is already idempotent

`trapspec.Register()` wraps `golden.RegisterBlock` calls in `sync.Once` and registers
`human → timer → probe → github_pr`. The planner's own `registerBlocksOnce` therefore only needs one
`trapspec.Register()` line; repeated `RegisterBlocks()` calls stay safe, and `NewSofaConfig` keeps
working for tests that never plan a trap.

## R-2 — Trap blocks satisfy a local structural interface

`051a` freezes `TrapConfig() TrapConfig` on every trap struct. Adding a *planner-local* interface

```go
type trapPlannedBlock interface {
    golden.Block
    TrapConfig() trapspec.TrapConfig
}
```

lets `exportPlan`/`exportNode` recognize traps without exporting planner concepts from
`internal/trap/spec`. Concrete type cases still come first in the type switch; the interface case is
added next to `actionspec.PlannedBlock` and matches only traps.

## R-3 — `exportNode` ordering is safe

`exportPlan`'s first switch only collects nodes; the second dispatch happens in `exportNode`. A
`trap` case cannot shadow an `action`, `worker`, `merge` or `source`, because those concrete types do
not implement `TrapConfig()`. `blockEachValue(block)` already walks `EvalContext()` for `each`, so
`for_each` trap instances export their key without new code.

## R-4 — `cty.NilVal` normalization

The existing encoders normalize `cty.NilVal` field-by-field. Trap config has more optional fields,
so `encodeTrapConfig` uses a small `normalizeTrapValue(value, nullType)` helper. Unknown values are
returned untouched, which matters for `prompt` (`cty.UnknownVal(cty.String)`), `input`
(`cty.UnknownVal(cty.EmptyObject)` from probe) and `pr_number` (unknown number).

`TrapConfig` lists (`PassOn`, `Reworks`, `Options`) are Go slices, so `nil` becomes a typed empty
list. `stringListVal` already emits `cty.ListValEmpty(cty.String)`.

## R-5 — `OptionalAfterList` is shared by worker, dynamic_worker and merge

`mergespec.Decode` and `dynamic_worker`'s `DecodeWorkerObject` both call
`workerspec.OptionalAfterList`. Generalizing the shared function therefore enables trap references
everywhere at once; no merge-specific or dynamic-worker-specific schema change is needed.
`object_decode.go` re-renders each workers element to HCL and parses it again, so a
`after = [trap.human.review]` element needs no semantic change — the new regression test proves it.

## R-6 — Trap references behave exactly like action references

Golden's reference iterator is installed per `BlockType()` at `AddressLength()` by
`RegisterBlock`; trap addresses are 3-part. `ValidateBlockReference` only needs
`kind`/`address`, so passing `kind` as `expectedKind` works for both `action` and `trap`.

## R-7 — Frozen action diagnostics must survive

These files are **outside** the 051b edit list and assert historical wording:

| File | Assertion |
| --- | --- |
| `internal/planner/action_test.go` | `worker "w" after element 0 must reference an action block` |
| `internal/worker/spec/dynamic_test.go` | `worker "impl" after element 0 must reference an action block` |
| `internal/applyeval/after_test.go` | `must reference an action block, got kind "worker"`, `must be an action block reference, got string`, `must be a list or tuple` |

Consequences frozen in `contracts/after-and-rework.md`:

- the non-list message changes to `… action or trap block references …` (still contains
  `must be a list or tuple`, so the applyeval assertion keeps passing);
- the wrong-kind message keeps `must reference an action block, got kind %q` and appends
  `; only action and trap block references are accepted`;
- the non-object and missing-kind messages stay unchanged.

This is the only way to honor both the strict file allowlist and the “all gates green” requirement.

## R-8 — Mixed planner `after` validation stays a static AST pass

`validateActionAfterChains` runs before `golden.InitConfig` and only inspects static tuples
(including parenthesised and conditional branches). Generalizing it means:

- `afterBlocksByAddress` indexes `action` and `trap` blocks by `type.type.name`;
- `afterAddressFromTraversal` accepts both roots;
- `afterBlockOutputReads` collects `<root>.<type>.<name>[.<attr>|[key].<attr>]` from any block
  passed in (callers pass action and trap blocks);
- `rejectAfterOutputReadsOutsideAfter` returns early for `action` and `trap` hosts, and otherwise
  rejects both roots;
- the R1 error strings are reused verbatim, so action tests keep their exact substrings.

`dynamic_worker` workers elements already get their own scope (`dynamic_worker "x" workers element i`)
from `staticAfterChains`, so mixed chains there need no extra code.

## R-9 — `ValidateWorkerFallbackTargets` already supports `merge` hosts

The function builds `dependencies` for **every** golden block: dynamic workers use
`walkDynamicWorkerTraversals`, workers use `walkPositiveBlockTraversals(skipFallback=true)`, and
everything else (including `merge`) uses `walkPositiveBlockTraversals(false)`. A merge's
`upstream`/`sources` traversals therefore become positive ancestors, and
`workerAncestor("merge.integrate", "worker.<name>", …)` works. Reusing it avoids duplicating DAG
logic. The only new code is `validateReworkTargetAncestor`, a thin wrapper.

## R-10 — Host discovery for rework validation

`c.GetVertices()` exposes decoded `*mergespec.MergeBlock`, `*workerspec.WorkerBlock` and
`*workerspec.DynamicWorkerBlock` values. Host discovery reads:

- `MergeConfig().After` / `WorkerConfig().After` decoded tuples;
- `DynamicWorkerConfig().Items[i].Config.After` for workers elements.

Wholly unknown `after` values are skipped, and `staticAfterChainReferences(block.HclBlock())` is
used as a literal fallback so a static trap reference is still validated when the decoded value is
unknown.

Trap addresses may carry a golden `[<key>]` suffix; the lookup strips it with the existing
`baseWorkerAddress` helper before indexing trap configs.

## R-11 — Trap decoding happens during `RunPlan`, not `Init`

`internal/trap/spec` blocks return `CanExecutePrePlan() == false`, so `golden.InitConfig` only
builds the DAG (`RunPrePlan`); `Decode` / `ExecuteDuringPlan` run inside
`golden.BaseConfig.RunPlan` → `runDag(dagPlan)`. Validating rework chains at the end of `Init`
therefore always sees an empty `TrapConfig()`.

Resolution: `(*SofaConfig).RunPlan` delegates to `c.BaseConfig.RunPlan()` and then calls
`validateTrapReworkChains()`. Both test helpers (`planActionError`, `exportActionPlan`) and the
production plan path call `RunPlan`, so the rule is enforced exactly once per plan and `Init`-only
unit tests keep their previous behavior.

## R-12 — Explicit rework targets are always positive ancestors

`walkPositiveBlockTraversals` also visits nested `rework` blocks, so a trap's
`target = worker.<name>` traversal itself contributes a dependency edge
(`trap → worker.<name>`), and every host that mounts the trap inherits it transitively. A target
that exists therefore always satisfies `workerAncestor`; the negative branch that survives is a
target that does not exist, producing `worker <host> fallback target <target> does not exist`
wrapped by `trap rework target <target> is not a positive ancestor of <host>: ...`. No custom
ancestry logic is added — the frozen rule is "reuse `ValidateWorkerFallbackTargets` and wrap".
