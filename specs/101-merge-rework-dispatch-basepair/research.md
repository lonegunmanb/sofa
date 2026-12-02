# Research: Merge-Conflict Rework Dispatch Pair

**Feature**: `101-merge-rework-dispatch-basepair`
**Evidence sources**: `docs/stage5/bugfix-merge-conflict-retry-ref-alignment.md` §1.1, current
`internal/actor/run/run_actor.go`, `internal/git/cli.go`, `internal/applyeval/{eval,context}.go`,
`internal/planner/export.go`, `internal/spec/upstream_ref.go`, `internal/actor/merge/types.go`.

## R1 — Why `mat.UpstreamRef` must not overwrite a locked `rec.BasedSource`

For `dynamic_worker "implement_slices"` with `upstream = worker.plan_slices`, apply-time evaluation
produces `mat.UpstreamRef = sofa/work/<run>/worker_plan_slices_<hash>` and
`mat.UpstreamSHA = <plan commit>` (from `buildWorkerValue(...completed=true)` →
`corespec.ParseUpstreamValue`). These values are **static for the lifetime of the run**: the upstream
block did not change, only the node's own merge baseline did.

`OnMergeCandidateResult` (`MergeStatusReworkSource`) writes the *dynamic* baseline
`merge_integrate_<hash>` / `<merge_sha>` into `srcRec` because the conflict is against the merge target,
not the original upstream. The merge commit `<merge_sha>` exists only on `merge_integrate_<hash>`.
Overwriting `BasedSource` with `mat.UpstreamRef` while keeping `BaseSHA = <merge_sha>` produces a pair
that cannot be fetched; `git.PrepareWorkspace` correctly rejects it.

Hence the dispatch layer must treat `(rec.BasedSource, rec.BaseSHA)` as the authoritative locked pair
when `rec.BaseSHA != ""`, and only use `mat.UpstreamRef` as the derivation source for an unlocked node
(first dispatch) or a legacy record with a missing ref.

## R2 — Why the pinned-SHA guard in `internal/git/cli.go:395` must stay untouched

`PrepareWorkspace` fetches only `fetchBranch`, asserts `pinSHA` is a commit, and asserts
`pinSHA` is an ancestor of the fetched remote ref. This is the deterministic safety boundary that
prevents a worker from checking out a commit that does not belong to the branch it claims. Weakening it
would allow arbitrary/nonexistent SHAs to reach the sandbox and would hide control-plane corruption.
The production failure is evidence that the guard *works*; the fix belongs upstream in the dispatch
pair. No change is made to `internal/git`.

## R3 — Why `OnMergeCandidateResult` needs an `EffectiveTargetBranch` fallback

The rework branch previously did:

```go
targetBranch := mRec.TargetBranch
if targetBranch == "" { targetBranch = notice.TargetBranch }
```

If both are empty (persisted merge record lost `target_branch`/`work_branch`, or a terse notification),
`srcRec.BasedSource` becomes `""` while `srcRec.BaseSHA` is a real SHA — a torn pair that re-creates the
same class of failure. `merge.EffectiveTargetBranch(runID, mergeNodeAddr, nil)` deterministically derives
`git.WorkBranchName(runID, mergeNodeAddr)` (the run-exclusive merge branch). It only errors when `runID`
or the merge node address is empty, in which case there is no safe target and the error is returned
before any state mutation.

There is **no** `firstNonBlank` helper in package `run`; import cycles forbid pulling one from
`internal/worker/runner` (the runner package is a consumer of run types). The precedence is inlined.

## R4 — Test observability constraints

- `fakeNodeController.StartOrResume` stores `lastReq` and only bumps the epoch when the prior status is
  `Paused`/`Failed`/`WaitingHuman`; `AdvanceForRework` bumps the epoch and sets `Pending`. Therefore the
  epoch-2 dispatch after a rework is deterministic and observable via `snapshot(addr).lastReq`.
- `saveStateLocked` calls `Set` then `Save`; the test-local `memoryStateManager` therefore exposes the
  latest state in `persisted["run_actor_v1"]`, and tests may patch it and re-stage with `Set`+`Save`.
- `Reconcile` returns early when the run status is terminal. Test B must keep the run non-terminal until
  the second rework notification; a third never-completed dynamic instance keeps the DAG open (faithful
  to the production run, which had `048b`–`048g`). This is a test-only observability requirement, not a
  production behaviour change.
