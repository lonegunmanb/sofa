# Feature Specification — Slice 054b: `serialized_worker` apply/eval + RunActor rolling runtime

**Slice key**: `054b-applyeval-and-actor-serialized-worker`
**Blueprint**: `docs/stage5/054-serialized-worker-schema-and-rolling-runtime.md` §3.2, §3.3, §4
**Upstream contract (frozen, already merged)**: `specs/054a-serialized-worker-spec-and-upstream-ref/`

This slice implements the **runtime half** of Stage 5 Slice 054. The schema / planner / export half
(`054a`) is already merged on `main`. This slice consumes it and MUST NOT modify
`internal/worker/spec/serialized.go`, `internal/worker/spec/object_decode.go`,
`internal/planner/export.go`, or `specs/054a-*`.

## 1. Problem statement

`serialized_worker` declares an **ordered chain** of worker slices that must run strictly one after
another, each slice rooted at the previous slice's *published final commit*. `054a` froze the
declaration shape (`upstream` + `workers`, elements must not declare `upstream`) and the exported
`.sofaplan` node (`Kind == "serialized_worker"`, keys `upstream`, `upstream_expr`, `workers`,
`workers_expr`).

Nothing executes that node yet: `internal/applyeval` has no `serialized_worker` runtime value and no
apply-time evaluator, and `internal/actor/run` never seeds, dispatches, aggregates, or reruns the
chain. Downstream nodes that write `upstream = serialized_worker.impl` therefore cannot run today.

## 2. User stories

### US1 — Sequential rolling chain over a real Git repository (P1)

As a workflow author, when I declare

```hcl
serialized_worker "impl" {
  upstream = source.project
  workers = [
    { name = "slice-0", model = "gpt-5", system_prompt = "...", prompt = "..." },
    { name = "slice-1", model = "gpt-5", system_prompt = "...", prompt = "..." },
    { name = "slice-2", model = "gpt-5", system_prompt = "...", prompt = "..." },
  ]
}
```

the three slices run strictly one at a time, in declaration order, and each slice starts from the
exact commit the previous slice published. `serialized_worker.impl.commit_sha` is the last slice's
published commit and `serialized_worker.impl.work_branch` is the last slice's published branch.

**Acceptance criteria**

1. At most one slice is active (`QUEUED_SLOT`/`RUNNING`/`WAITING_HUMAN`) at any time; later slices stay
   `PENDING` until every earlier slice — **including its `after` chain** — is `SUCCEEDED`.
2. `slice-0` is dispatched with `(InitialRepoURL, InitialRef, InitialBaseSHA)` derived from the block's
   `upstream`.
3. `slice-k` (`k > 0`) is dispatched with `BasedSource = slice-(k-1).WorkBranch` and
   `BaseSHA = slice-(k-1).CommitSHA`. No independent branch-name resolution happens for a serialized
   slice (`GitAdapter.ResolveBranchSHA` is not consulted when the pair is already locked).
4. The parent `serialized_worker` record is a pure coordinator: it is never dispatched to a NodeActor,
   never owns a NodeActor epoch, and never owns a work branch of its own.
5. The parent becomes `SUCCEEDED` only after the last slice (and its `after` chain) succeeded, and then
   copies the last slice's `(RepoURL, WorkBranch, CommitSHA)`.

### US2 — `after` / trap `merge_commit_sha` chaining (P2)

As a workflow author, when a slice declares `after = [trap.github_pr.ship]` and the PR is merged, the
next slice must start from the **merge commit** on the PR's base branch, not from the pre-merge slice
commit.

**Acceptance criteria**

1. While a slice's `trap` step is `ARMED` or `WAITING_HUMAN`, the next slice stays `PENDING`.
2. Once the trap step succeeds and adopts `(UpdatedBranch, UpdatedSHA)`, the next slice's dispatch
   carries `BasedSource == UpdatedBranch` and `BaseSHA == UpdatedSHA`.
3. The parent's final `commit_sha` is the **last slice's own** published commit, never the merge SHA of
   an earlier slice.

### US3 — Empty `workers = []` pass-through (P2)

With `workers = []` the chain is a no-op: the parent copies the initial upstream triple
(`RepoURL = InitialRepoURL`, `WorkBranch = InitialRef`, `CommitSHA = InitialBaseSHA`), becomes
`SUCCEEDED`, creates **zero** instance records, and the run reaches `SUCCEEDED`.

### US4 — Partial rerun cascade (P3)

Rerunning slice `k` preserves slices `0..k-1` byte-for-byte, re-runs slice `k` from slice `k-1`'s
published output (or the initial upstream triple when `k == 0`), and resets slices `k+1..N-1` back to
`PENDING` with cleared `BaseSHA`/`BasedSource`/`WorkBranch`/`CommitSHA`/`AfterSteps` so the normal
reconcile re-serializes them. Rerunning the **parent** restarts the whole chain while keeping the
initial triple.

**Acceptance criteria**

1. Slices `0..k-1` receive no `NodeController.ResetForRerun` call and their records are unchanged.
2. Slices `k+1..N-1` are `PENDING` with empty `BaseSHA`, `BasedSource`, `WorkBranch`, `CommitSHA` and
   `AfterSteps == nil`.
3. The parent returns to `SUCCEEDED` with the new final pair once the chain re-completes.
4. The existing `anyMergedIntoSharedBranch` refusal still applies.

## 3. Functional requirements

| ID | Requirement |
|----|-------------|
| FR-01 | `applyeval.RuntimeState` gains `SerializedWorkers map[string]SerializedWorkerRuntimeResult` (additive; nil map safe). |
| FR-02 | `BuildEvalContext` exports `serialized_worker.<name>` with exactly the 8 keys `address`, `kind`, `name`, `url`, `work_branch`, `commit_sha`, `workers`, `work_branches`. |
| FR-03 | `work_branch`/`commit_sha` are unknown until the whole chain is `SUCCEEDED`; then they equal the last slice's published pair. |
| FR-04 | `work_branches` is the ordered list of per-slice work branches, unknown as a whole before dispatch and unknown per element until that slice succeeds. |
| FR-05 | `workers` is a map name → minimal worker object `{address, kind = "worker", name, url, work_branch, commit_sha}`. |
| FR-06 | `applyeval.EvalSerializedWorker` resolves the initial upstream via the existing `evalApplyUpstream` path, then evaluates the ordered `workers` list via `workerspec.EvalSerializedWorkerList` and materializes each element with the existing `materializeDynamicWorkerItem` path. Declaration order is preserved. |
| FR-07 | `applyeval.EvalSerializedWorkerItem` re-materializes a single named slice at dispatch time. |
| FR-08 | `applyeval`'s after-chain host resolution supports kind `serialized_worker` with a non-empty instance name (both planned `workers` and deferred `workers_expr`). |
| FR-09 | `nodeStateRecord` gains `InitialRepoURL`, `InitialRef`, `InitialBaseSHA` and reuses `DynamicExpanded`, `DynamicKeys`, `DynamicElements`, `DynamicKey`, `ParentDynamicAddr`. |
| FR-10 | The reconcile loop dispatches **at most one** slice per pass and breaks immediately, so slice `idx+1` can never start before slice `idx` succeeded. |
| FR-11 | Parent status aggregation: any slice `WAITING_HUMAN` → parent `WAITING_HUMAN`; any slice non-terminal → parent `RUNNING`; every slice (including each `after` chain) `SUCCEEDED` → parent `SUCCEEDED` with the last slice's pair. |
| FR-12 | Rerunning the parent resets every slice, clears the expansion + after state + parent pair/status, and keeps the initial triple. |
| FR-13 | Rerunning slice `k` preserves `0..k-1`, re-derives slice `k`'s base and resets `k+1..N-1` to `PENDING` without dispatching them. |
| FR-14 | All kind-parity switches that today list `worker`/`dynamic_worker`/`merge` also recognise `serialized_worker` (`allDAGNodesSucceeded`, `areModuleChildrenSucceeded`, `hasInFlightExecution`, merge candidate enumeration, downstream collection, resume/trap-rework cascade). |
| FR-15 | `GetRunState`'s `NodeRunSummary` exposes the initial triple, `work_branches`, and per-slice summaries (additive, `lower_snake_case` JSON keys). |
| FR-16 | The parent appears as a merge source only when `SUCCEEDED` with a known final `(WorkBranch, CommitSHA)`. |

## 4. Non-goals

- **No schema changes.** `internal/worker/spec/serialized.go`, `object_decode.go`,
  `internal/planner/export.go`, and `specs/054a-*` are frozen and MUST NOT be edited.
- **No new HCL block or attribute.** `serialized_worker` accepts exactly `upstream`, `workers`, and
  `golden` meta attributes/nested blocks — already frozen by `054a`.
- **No `dynamic_worker` behaviour change.** Parallelism, sorted expansion keys, slot accounting, and
  sibling activity semantics stay exactly as they are.
- **No `work_branches` merge flattening.** Expanding a serialized parent's `work_branches` into a
  merge's candidate list is out of scope (blueprint §6); only the parent's single final
  `work_branch` is a legal candidate.
- **No re-implementation of `golden`.** HCL decode, variables/locals, meta attributes/nested blocks,
  and DAG plan/traverse continue to come from `golden`.
- **No new runtime-only HCL evaluation stack.** `serialized_worker` reuses `dynamic_worker`'s
  materialization, dispatch, and after-chain machinery.

## 5. Key entities

- **Serialized parent record** — `Kind = "serialized_worker"`, `CurrentEpoch = 0`, no NodeActor, no
  work branch; owns the ordered `DynamicKeys` and the frozen initial triple.
- **Slice instance record** — `Kind = "worker"`, canonical address
  `serialized_worker.<name>[<slice>]`, `ParentDynamicAddr = serialized_worker.<name>`,
  `DynamicKey = <slice>`; owns one NodeActor and one work branch.
- **Runtime value** — the 8-key `serialized_worker.<name>` cty object in the apply-time eval context.

## 6. Dependencies and assumptions

- `054a` is merged: `workerspec.EvalSerializedWorkerList` exists and element-level `upstream` is
  rejected there.
- The plan already emits `serialized_worker` nodes with `upstream_expr`/`workers_expr`, and downstream
  blocks can reference `serialized_worker.<name>`.
- Trap `after` steps already adopt the last non-empty `(UpdatedBranch, UpdatedSHA)` pair through
  `applyFinalAfterStepOutcome`; this slice relies on that and does not change it.
