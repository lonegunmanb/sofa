# Contract — RunActor `serialized_worker` rolling state machine

## 1. Records

- **Parent coordinator**: `Kind = "serialized_worker"`, `Status = PENDING`, `CurrentEpoch = 0`.
  It is created by `seedPlanNodesRecursive` and NEVER dispatched (`NodeController.StartOrResume` is
  never called for it) and never owns a `work_branch`.
- **Slice instance**: `Kind = "worker"`, `Address = serialized_worker.<name>[<slice>]`,
  `ParentDynamicAddr = serialized_worker.<name>`, `DynamicKey = <slice>`. Created once per declared
  slice on first readiness.

## 2. Dispatch ordering invariant (NON-NEGOTIABLE)

```
for idx := 0; idx < len(DynamicKeys); idx++ {
    inst := instances[idx]
    if inst == nil            { break }
    if inst.Status == SUCCEEDED { continue }
    if inst.Status == PENDING {
        dispatch(inst, baseline(idx))
        break                      // ← at most ONE dispatch per reconcile pass
    }
    break                          // QUEUED_SLOT / RUNNING / WAITING_HUMAN / PAUSED / FAILED / …
}
```

Consequences:

1. Slice `idx+1` can never be dispatched while slice `idx` is `PENDING`/`QUEUED_SLOT`/`RUNNING`/
   `WAITING_HUMAN`/`PAUSED`/`FAILED`, or while slice `idx`'s `after` chain is armed and incomplete.
2. Losing the `break` must fail the negative-ordering tests in both tiers.
3. Removing an `if inst.Status == SUCCEEDED { continue }` must fail the chain test.

## 3. Base derivation table

| idx | `inst.RepoURL` | `inst.BasedSource` | `inst.BaseSHA` |
|---|---|---|---|
| `0` | `parent.InitialRepoURL` | `parent.InitialRef` | `parent.InitialBaseSHA` |
| `k > 0` | `inst[k-1].RepoURL` | `inst[k-1].WorkBranch` | `inst[k-1].CommitSHA` |

Rules:

1. The triple is written onto the instance record **before** `prepareWorkerDispatchLocked` is called,
   so `resolveWorkerBasePair` sees a locked `BaseSHA` and takes its short-circuit
   (`basedSource = rec.BasedSource`, `baseSHA = rec.BaseSHA`) — `resolveBranchBaseSHA` /
   `GitAdapter.ResolveBranchSHA` is never consulted.
2. `inst.WorkBranch` is always `git.WorkBranchName(runID, instCanon)`. A slice never reuses its
   predecessor's work branch.
3. When slice `k-1` merged its PR through `after = [trap.github_pr.ship]`,
   `applyFinalAfterStepOutcome` has already overwritten `inst[k-1].WorkBranch`/`CommitSHA` with
   `(UpdatedBranch, UpdatedSHA)` = `(base branch, merge_commit_sha)`. The table therefore chains the
   merge commit with **no special-casing** in the dispatch loop.
4. If `inst[k-1].WorkBranch` or `inst[k-1].CommitSHA` is empty, the dispatch fails with
   `<instCanon> upstream must resolve to a branch/tag ref or commit SHA` (inherited from
   `resolveWorkerBasePair`); a slice is never dispatched from an unknown baseline.

## 4. Empty list

`len(DynamicKeys) == 0` (i.e. `workers = []`):

1. `parent.RepoURL = InitialRepoURL`, `parent.WorkBranch = InitialRef`,
   `parent.CommitSHA = InitialBaseSHA`.
2. `parent.Status = SUCCEEDED`.
3. Zero instance records; the parent is not dispatched.

## 5. Parent adoption / status aggregation

| Condition | Parent status |
|---|---|
| not yet expanded and deps unsatisfied | `PENDING` |
| any slice `WAITING_HUMAN` | `WAITING_HUMAN` |
| any slice non-terminal, or the last slice's `AfterChainArmed`/incomplete chain | `RUNNING` |
| every slice `SUCCEEDED` (each with a complete `after` chain) | `SUCCEEDED` + copy `inst[N-1].RepoURL`, `inst[N-1].WorkBranch`, `inst[N-1].CommitSHA` |

The parent never writes a result on behalf of an instance and never mutates an instance's
`CurrentEpoch`.

## 6. Rerun cascade

### 6.1 Target is the parent (`serialized_worker.<name>`)

`resetSerializedParentForCascade`:

1. Delete **all** instance records and append their addresses to the reset list so the RunActor issues
   `ResetForRerun` for each.
2. `DynamicExpanded = false`, `DynamicKeys = nil`, `DynamicElements = nil`.
3. `AfterSteps = nil`, `AfterChainResolved = false`, `AfterChainArmed = false`.
4. `RepoURL = ""`, `WorkBranch = ""`, `CommitSHA = ""`, `Status = PENDING`, `ErrorMessage = ""`.
5. **Keep** `InitialRepoURL` / `InitialRef` / `InitialBaseSHA` so slice 0 re-derives its baseline after
   a cold start.

### 6.2 Target is a slice (`serialized_worker.<name>[<k>]`, `ParentDynamicAddr` is a
`serialized_worker`)

`resetSerializedSliceForCascade`:

1. `k` is the index of the target inside `parent.DynamicKeys`.
2. Slices `0..k-1`: **untouched**. Their `Status`, `RepoURL`, `WorkBranch`, `CommitSHA`, `AfterSteps`,
   `AfterChainResolved`, `AfterChainArmed` are preserved and **no** `NodeController.ResetForRerun` is
   issued for them.
3. Slice `k`: `Status = PENDING`, `Result = nil`, `Artifacts = nil`, `FallbackAdvancing = nil`,
   `ErrorMessage = ""`. Its `(BasedSource, BaseSHA)` pair is cleared so the baseline is re-derived from
   `inst[k-1]` (or the initial triple when `k == 0`), while `WorkBranch` is kept as
   `git.WorkBranchName(runID, instCanon)` (recomputed on dispatch anyway). The target keeps
   `clearBase = false` semantics for the reset RPC (it re-derives its own base).
4. Slices `k+1..N-1`: `Status = PENDING`, `BaseSHA = ""`, `BasedSource = ""`, `WorkBranch = ""`,
   `CommitSHA = ""`, `AfterSteps = nil`, `AfterChainResolved = false`, `AfterChainArmed = false`,
   `Result = nil`, `ErrorMessage = ""`. They are **never dispatched** here — the normal reconcile
   re-serializes them.
5. `anyMergedIntoSharedBranch` refusal is preserved: a merged slice (or downstream node) still aborts
   the rerun with `ErrCodeAlreadyMergedSharedBranch`.
6. The parent aggregate is recomputed (`updateSerializedAggregateStatus`), so the parent becomes
   `RUNNING` (or `WAITING_HUMAN`) and the run re-opens as today.

## 7. `after`-chain integration

1. `afterStepHostKind("serialized_worker") == true` so a parent-level chain (if any) is scheduled like a
   worker host.
2. `locateNodeScope` matches `serialized_worker.<name>[<slice>]` to the parent node spec.
3. `expandedInstanceAfterExpr` builds
   `try([for w in (<workers_expr>) : try(w.after, []) if w.name == "<slice>"][0], [])` for both
   `dynamic_worker` and `serialized_worker`, so a deferred `workers` expression still yields a
   per-slice chain.
4. `callerForHost` renders `kind = "serialized_worker"`, `name = <slice>` (or the block name for the
   parent), `url` = the slice's/initial upstream URL, and the record's current
   `(work_branch, commit_sha)`.
5. `applyFinalAfterStepOutcome` is **unchanged**: it adopts the last non-empty
   `(UpdatedBranch, UpdatedSHA)` pair onto the slice record before the next slice is dispatched.

## 8. Kind parity checklist

| Switch | Required behaviour |
|---|---|
| `seedPlanNodesRecursive` | create the `PENDING` parent record |
| `reconcilePlanScopeLocked` | §2–§5 |
| `allDAGNodesSucceeded` | the parent counts; the run cannot succeed with a half-finished chain |
| `areModuleChildrenSucceeded` | same, for module-scoped parents |
| `hasInFlightExecution` | the parent counts as in-flight while a slice is active |
| module `parallelism` accounting | one active slice occupies one slot |
| `collectMergeCandidateSources` | only a `SUCCEEDED` parent with a known pair is a candidate |
| `collectDownstreamNodes` | instances are downstream of the parent (and of the parent's upstream deps) |
| `ResumeRun` | recompute the parent aggregate |
| fallback / trap-rework cascades | reset the parent through `resetSerializedParentForCascade` |
