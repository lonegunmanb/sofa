# Data Model: Merge-Conflict Rework Dispatch Pair

**Feature**: `101-merge-rework-dispatch-basepair`
**Package**: `github.com/lonegunmanb/sofa/internal/actor/run`

## 1. `nodeStateRecord` (relevant fields, unchanged schema)

```go
type nodeStateRecord struct {
	CanonicalAddress string `json:"canonical_address"`
	Status           node.NodeStatus `json:"status"`
	CurrentEpoch     uint64 `json:"current_epoch"`
	BasedSource      string `json:"based_source,omitempty"` // ResolvedUpstream.Ref
	BaseSHA          string `json:"base_sha,omitempty"`
	TargetBranch     string `json:"target_branch,omitempty"` // merge-only
	WorkBranch       string `json:"work_branch,omitempty"`   // merge-only
	LatestTargetSHA  string `json:"latest_target_sha,omitempty"`
	// … other fields unchanged
}
```

`BasedSource` carries the resolved upstream ref (the legacy HCL attribute was removed in slice 045).
For workers it is the branch fetched by `git.PrepareWorkspace`; for merges it is the upstream ref of
the merge base. `BaseSHA` is the exact commit pinned inside that ref.

## 2. Dispatch pair state machine

State membership is decided on the **trimmed** values, so a whitespace-only persisted field counts as
absent and can never be mistaken for a locked pair.

| State | `TrimSpace(BaseSHA)` | `TrimSpace(BasedSource)` | Resolution in `prepareWorkerDispatchLocked` |
| --- | --- | --- | --- |
| **Unlocked** (first dispatch) | `""` | `""` | derive ref: `mat.UpstreamRef` → `mat.UpstreamSHA`; derive SHA: `mat.UpstreamSHA` → `resolveBranchBaseSHA(ref)` |
| **Locked** (merge rework / resume) | non-empty | non-empty | preserve both after trimming; never call the ref resolver |
| **Legacy** (pre-fix persisted) | non-empty | `""` | preserve `BaseSHA`; derive ref from `mat.UpstreamRef` → `mat.UpstreamSHA` |
| **Cleared** (cascade, slice 102) | `""` | `""` | behaves as Unlocked |

Transitions:

```
Unlocked --(dispatch/commit)--> Locked        (BaseSHA + BasedSource written together)
Locked   --(MergeStatusReworkSource)--> Locked (pair replaced atomically with merge target pair)
Locked   --(cascade clear, slice 102)--> Cleared (both fields cleared together)
Locked   --(legacy read)--> Legacy            (only observed, never produced)
Legacy   --(dispatch)--> Locked               (ref re-derived, SHA preserved)
```

Invariant: no transition may leave `BaseSHA != ""` together with a `BasedSource` that does not contain
that commit, and no transition may write one field without the matching write of the other.

## 3. `node.StartOrResumeReq` (consumer view)

```go
type StartOrResumeReq struct {
	// …
	BasedSource string // branch/tag ref to fetch
	BaseSHA     string // exact commit inside BasedSource
	// …
}
```

`prepareWorkerDispatchLocked` sets both from the resolved pair. `NodeActor.mergeDispatchSpec` copies
them into `Dispatch`, and `WorkerRunner` → `git.PrepareWorkspace(repo, BasedSource, BaseSHA, …)`.

## 4. `node.AdvanceForReworkReq` (rework instruction)

```go
type AdvanceForReworkReq struct {
	BaseSHA     string `json:"base_sha"`
	BasedSource string `json:"based_source"`
	Reason      string `json:"reason"`
}
```

`OnMergeCandidateResult` must populate both from the same resolved `(targetBranch, newBaseSHA)` pair.
For `MergeStatusSucceeded` there is no rework request.

## 5. Rework resolution order (`MergeStatusReworkSource`)

The branch is a four-phase pipeline so that the pair is never written partially:

Resolution precedence (all values trimmed):

- `newBaseSHA`: `notice.Result.LatestTargetSHA` → `mRec.LatestTargetSHA` → `mRec.BaseSHA`.
- `targetBranch`: `notice.Result.TargetBranch` → `notice.TargetBranch` → `mRec.TargetBranch` →
  `merge.EffectiveTargetBranch(st.RunID, notice.MergeNodeAddr, nil)` (used only when `newBaseSHA != ""`).

| Phase | Effect on records |
| --- | --- |
| **Stage** | none — `noticeBranch`, `noticeLatestSHA`, `newBaseSHA`, `targetBranch`, `reason` are local variables only; the notification metadata is captured in an `applyNoticeMetadata` closure that is not yet called. Non-rework outcomes and exhaustion use the **verbatim** `noticeBranchRaw`/`noticeLatestSHARaw`; only an allowed rework uses the trimmed values |
| **Verdict** | exhaustion (`reworkCount+1 > maxReworks`) fails the merge node and the run and stops. It applies the notification-supplied metadata **verbatim** (pre-slice behaviour: `TargetBranch`/`WorkBranch` are written when the notification supplies them, and `LatestTargetSHA` is written as supplied) but derives **no** fallback target, so `TargetBranch`/`WorkBranch` are never set from `merge.EffectiveTargetBranch` on a refused rework |
| **Derive** | for an allowed rework only: `merge.EffectiveTargetBranch(...)` when the pair's target is blank; an error returns `(nil, err)` before any record is touched — including `EnqueuedSources`, `LatestTargetSHA`, the incoming branch metadata, and the decoded record objects |
| **Apply** | one block: `applyNoticeMetadata` (trimmed values for rework), counter increment, `EnqueuedSources` delete, derived target write, `srcRec` pair, aggregate status, `AdvanceForReworkReq`, `shouldReconcile` |

Ordering guarantees: exhaustion always wins over the fallback derivation, while still applying
notification-supplied metadata verbatim; a derivation error leaves the persisted state byte-identical
(nothing is written and nothing is saved), leaves the decoded records unmutated, and dispatches
nothing; and `BasedSource`/`BaseSHA` are written together.

## 6. Worked example (production trace)

| Step | Node | BasedSource | BaseSHA |
| --- | --- | --- | --- |
| initial dispatch | `implement_slices[048d]` | `worker_plan_slices_b3749231` | `c2cdd0ba` |
| merge conflict rework | `implement_slices[048d]` | `merge_integrate_e2709402` | `ddc16d6a` |
| epoch-2 dispatch (fixed) | `implement_slices[048d]` | `merge_integrate_e2709402` | `ddc16d6a` |
| epoch-2 dispatch (buggy) | `implement_slices[048d]` | `worker_plan_slices_b3749231` | `ddc16d6a` → FAILED |
