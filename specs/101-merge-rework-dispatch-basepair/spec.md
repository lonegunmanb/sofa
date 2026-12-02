# Feature Specification: Merge-Conflict Rework Keeps `(BasedSource, BaseSHA)` Atomic

**Feature Branch**: `101-merge-rework-dispatch-basepair`
**Created**: 2026-12-02
**Status**: Draft
**Blueprint**: `docs/stage5/bugfix-merge-conflict-retry-ref-alignment.md` §1, §2.1, §2.2, §4 items 1/2/5
**Input**: Production trace `pinned sha <merge_sha> is not a valid commit in fetched branch "<plan_branch>"`.

## Problem Statement

When a worker loses an incremental merge (`runner.MergeStatusReworkSource`), `RunActor.OnMergeCandidateResult`
correctly rewrites the source node record to the merge target branch and its latest commit
(`BasedSource = merge_integrate_*`, `BaseSHA = <merge_sha>`) and asks `NodeActor.AdvanceForRework` to
re-run the node at the next epoch. The very next `Reconcile` then calls
`prepareWorkerDispatchLocked`, which unconditionally overwrites `rec.BasedSource` with the static
`mat.UpstreamRef` (the *original* `worker_plan_slices_*` branch) while preserving the locked
`rec.BaseSHA` (the merge commit). The dispatched `StartOrResumeReq` therefore carries a torn pair:

```
BasedSource = sofa/work/<run>/worker_plan_slices_<hash>
BaseSHA     = <merge_sha>      // only exists on merge_integrate_<hash>
```

`WorkerRunner` → `git.PrepareWorkspace` fetches only `worker_plan_slices_<hash>`, cannot find
`<merge_sha>`, and fails the node:

```
pinned sha <merge_sha> is not a valid commit in fetched branch
  "sofa/work/<run>/worker_plan_slices_<hash>"
```

The pinned-SHA guard in `internal/git/cli.go` is a **safety invariant** and MUST NOT be weakened.
The defect is in the control-plane state/dispatch layer, not in the Git boundary.

## Actors

- **Operator**: expects a conflict-reworked worker to re-run against the merge target branch, not to
  fail with an inscrutable "pinned sha is not a valid commit" error.
- **RunActor**: owns `nodeStateRecord`, `prepareWorkerDispatchLocked`, and merge-result handling; must
  persist and dispatch `(BasedSource, BaseSHA)` as one atomic pair.
- **NodeActor / WorkerRunner**: consume `StartOrResumeReq.{BasedSource, BaseSHA}` and pass them to the
  Git adapter; they are unchanged by this slice.

## Frozen Invariant

> **`(BasedSource, BaseSHA)` is an atomic pair.** Never retain one while overwriting or clearing the
> other. Both fields are evaluated **trimmed**, so a whitespace-only persisted value counts as absent.
> A locked pair (from merge-conflict rework, same-epoch resume, or persisted state) is preserved after
> trimming; an unlocked pair (first dispatch, or a record whose trimmed `BaseSHA` is empty) is derived
> from the upstream ref/SHA; a legacy record that has a non-blank `BaseSHA` but a blank `BasedSource`
> falls back to the resolved upstream ref while keeping the locked SHA.

## Rework Target Resolution (required precedence)

When a `MergeStatusReworkSource` notification arrives, the pair is resolved from these sources in order,
every value trimmed:

- **Base SHA**: `notice.Result.LatestTargetSHA` → `mRec.LatestTargetSHA` → `mRec.BaseSHA`.
- **Target branch**: `notice.Result.TargetBranch` → `notice.TargetBranch` → `mRec.TargetBranch` →
  `merge.EffectiveTargetBranch(runID, mergeNodeAddr, nil)` (only when a base SHA is known).

The fallback is derived only after the `max_reworks` verdict allows the rework, and only its success
permits any record write.

## User Stories

### US-1 — Conflict rework re-dispatches against the merge target branch (P0)

As an operator, after a worker hits a merge conflict, I want the re-dispatched worker pinned to the
merge target branch and its exact latest commit, so the retry can check out the commit that triggered
the conflict instead of failing on a stale branch.

**Acceptance scenarios**

- **SC-1 (blueprint §4.1)** — Worker `plan_slices` completes at `shaBase`; dynamic instances `048b`/`048d`
  are initially dispatched with `(planBranch, shaBase)`. `048b` merges into `merge.integrate` advancing it
  to `shaMerge`; `048d` then receives `MergeStatusReworkSource(LatestTargetSHA = shaMerge,
  TargetBranch = mergeBranch)`.
  **Then** the epoch-2 `StartOrResumeReq` for `048d` has `BasedSource == mergeBranch` and
  `BaseSHA == shaMerge`, and `AdvanceForReworkReq` carries the same pair.
- **SC-2 (blueprint §4.2)** — Continuing the same run, `048d` completes at epoch 2 (`shaRew`); a
  *different* dynamic instance (`048e`) merges cleanly and advances the target to `shaMerge2`; then
  `048d`'s epoch-2 candidate reports `MergeStatusReworkSource`.
  **Then** the epoch-3 dispatch carries exactly `(mergeBranch, shaMerge2)` — no bleed-through of
  `shaMerge` or `planBranch`. Every candidate reports exactly one outcome: no candidate is both merged
  and reworked.
- **SC-3 (blueprint §4.5)** — A legacy persisted record has `BaseSHA == shaMerge` but
  `BasedSource == ""`.
  **Then** the next dispatch preserves `BaseSHA == shaMerge`, derives `BasedSource` from the resolved
  upstream ref (`planBranch`), and never surfaces
  `"<addr> upstream must resolve to a branch/tag ref or commit SHA"`.
- **SC-4 (blueprint §2.2)** — The persisted merge record has empty `target_branch` / `work_branch`, and
  a rework notification arrives with empty `Result.TargetBranch` and empty `notice.TargetBranch` but a
  non-empty `LatestTargetSHA`.
  **Then** `merge.EffectiveTargetBranch` supplies the target, and both the persisted source record and
  the `AdvanceForReworkReq` carry that same non-empty `BasedSource` with `BaseSHA == LatestTargetSHA` —
  no half-written state.
- **SC-5 (ordering, blueprint §2.2)** — `Result.LatestTargetSHA` is fresh and non-empty, but every
  branch candidate is blank (`Result.TargetBranch`, `notice.TargetBranch`, `mRec.TargetBranch`), so the
  fallback derivation runs — and fails (e.g. `EffectiveTargetBranch` rejects the identifiers).
  **Then** the handler returns that error, persists nothing (including the notification-supplied
  latest SHA and any branch metadata), sends no `AdvanceForRework`, and leaves the source's previous
  `(BasedSource, BaseSHA)` untouched — including the decoded record objects.
- **SC-6 (ordering, blueprint §2.2)** — `max_reworks` is already exhausted where every branch candidate
  is blank, `Result.LatestTargetSHA` is fresh, and the fallback identifiers would make
  `EffectiveTargetBranch` fail.
  **Then** exhaustion wins: the handler returns no error, the notification-supplied metadata is applied
  verbatim exactly as before this slice, and the merge node and run fail exactly as before. No
  fallback-derived target is derived, and none is written into `target_branch`/`work_branch`.

## Failure & Legacy-Compatibility Cases

All comparisons use the **trimmed** value; a whitespace-only field behaves exactly like an empty one.

| Case | Behaviour |
| --- | --- |
| Locked pair (`TrimSpace(BaseSHA) != ""`, `TrimSpace(BasedSource) != ""`) | Preserve both after trimming on re-dispatch; no ref resolution attempt, so a failing resolver cannot disturb the pair. |
| Legacy pair (`TrimSpace(BaseSHA) != ""`, `TrimSpace(BasedSource) == ""`) | Keep the locked `BaseSHA`; derive `BasedSource` from `mat.UpstreamRef` then `mat.UpstreamSHA`. |
| Whitespace-only persisted pair (`BaseSHA == "  "`, `BasedSource == "  "`) | Treated as unlocked: derive both from `mat.UpstreamRef`/`mat.UpstreamSHA`. |
| Unlocked pair (`TrimSpace(BaseSHA) == ""`) | Derive both from `mat.UpstreamRef`/`mat.UpstreamSHA`, resolving the SHA via `resolveBranchBaseSHA` when not pinned. |
| No resolvable upstream ref/SHA | Return the pre-existing `"<addr> upstream must resolve to a branch/tag ref or commit SHA"` error **before** mutating `rec`; no dispatch action is staged. |
| Dispatch: locked pair with whitespace-only upstream ref/SHA | Keep the locked pair; the resolver is not called. |
| Dispatch: legacy pair with whitespace-only upstream ref but a pinned upstream SHA | Keep `BaseSHA`; `BasedSource` falls back to the trimmed `mat.UpstreamSHA`. |
| Dispatch: unlocked record with whitespace-only upstream ref and SHA | Return the pre-existing upstream error; `BasedSource`, `BaseSHA`, `RepoURL` and `WorkBranch` stay untouched. |
| Dispatch: upstream branch cannot be resolved | Propagate the resolver error; `BasedSource`, `BaseSHA`, `RepoURL` and `WorkBranch` stay untouched and no dispatch action is staged. |
| Merge rework with non-empty SHA and no target branch anywhere | Fall back to `merge.EffectiveTargetBranch(runID, mergeNodeAddr, nil)`; if it errors, return the error before mutating `srcRec`/`mRec`/state — no notification metadata is written either. |
| Merge rework that would exceed `max_reworks` | Exhaustion is decided before the fallback is derived; the merge/run fail and no fallback target is derived or written (notification-supplied branch metadata is still recorded, as before). |
| `git.PrepareWorkspace` guard | Untouched; remains the last line of defence. |

## Out of Scope

- Cascade clears in `resetWorkerRecordForCascade` / `resetMergeRecordForCascade` (slice 102) and
  `NodeActor.ResetForRerun` (slice 103).
- Real-Git end-to-end proof (slice 104).
