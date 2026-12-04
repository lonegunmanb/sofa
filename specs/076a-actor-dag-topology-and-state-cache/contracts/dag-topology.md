# Contract: DAG Topology Export

Package: `internal/actor/run`. Function: `RunActor.GetRunState`.

## Edge derivation table

`n` is the `plan.NodeSpec` being seeded; `planNodes` is the enclosing (sub-)plan's node index;
`modulePrefix` is `""` for the root plan and the parent `module.*` canonical address for a child
plan.

| Node kind | Primary edge source | Extra rule |
|---|---|---|
| `worker` | filtered `n.Dependencies` | — |
| `dynamic_worker` | filtered `n.Dependencies` | each expanded instance gets `DependsOn = [canonicalForNode(n, modulePrefix)]` and `ParentDynamicAddr = same` |
| `serialized_worker` | filtered `n.Dependencies` | slice `i == 0` → `[canonicalForNode(n, modulePrefix)]`; slice `i > 0` → `[dynamicInstanceCanon(canon, keys[i-1])]`; `ParentDynamicAddr` unchanged |
| `merge` | filtered `n.Dependencies` (plus its `sources` when planner already added them) | — |
| `module` | filtered `n.Dependencies` | — |
| `preserve` | filtered `n.Dependencies` | — |
| `source`, `sandbox`, `harness`, `model_provider`, `go_tool`, `external_tool`, `mcp_server`, `action`, `trap` | **none** | these are declarative resources; they never own a `nodeStateRecord` and must never appear in any `DependsOn` |

## Canonicalization

For each raw dependency address `d` in `n.Dependencies`:

1. Resolve to `dep := planNodes[d]`; skip when absent (external/unknown address).
2. Skip when `dep.Kind` is not in `{worker, dynamic_worker, serialized_worker, merge, module, preserve}`.
3. Canonical address = `canonicalForNode(dep, modulePrefix)` (i.e. `dep.CanonicalAddress` when set,
   otherwise module-prefixed).
4. Drop any canonical address equal to the node's own canonical address.

Then `sort.Strings`; then dedupe adjacent duplicates.

## Module-root parent injection

When `modulePrefix != ""` and the filtered edge list is empty, `DependsOn = []string{modulePrefix}`
so a child-module root still anchors under its `module.*` parent. Root-plan nodes with no DAG
upstream keep `nil` (true roots).

## Dynamic expansion

Set in the `dynamic_worker` expansion site (one record per key) and in
`attachSerializedSlices`-driven serialized expansion:

| Instance | `DependsOn` | `ParentDynamicAddr` |
|---|---|---|
| `dynamic_worker.fanout[key]` | `[canonicalForNode(n, modulePrefix)]` | `canonicalForNode(n, modulePrefix)` |
| `serialized_worker.chain[keys[0]]` | `[canonicalForNode(n, modulePrefix)]` | `canonicalForNode(n, modulePrefix)` |
| `serialized_worker.chain[keys[i>0]]` | `[dynamicInstanceCanon(canon, keys[i-1])]` | `canonicalForNode(n, modulePrefix)` |

## Export

`GetRunState` projects each `nodeStateRecord` into `NodeRunSummary` with
`slices.Clone(rec.DependsOn)` and `rec.ParentDynamicAddr` so the caller never aliases actor state.

## Idempotence

Reseeding (`StartRun` retries, cold reactivation) recomputes the same edge list — derivation is a
pure function of the frozen plan plus the expansion keys.
