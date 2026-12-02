# Contract: `(BasedSource, BaseSHA)` Dispatch Base Pair

**Feature**: `101-merge-rework-dispatch-basepair`
**Applies to**: `RunActor.prepareWorkerDispatchLocked`, `RunActor.OnMergeCandidateResult`
(`runner.MergeStatusReworkSource` branch)

## C1 — `prepareWorkerDispatchLocked`

Preconditions: `rec != nil`, `mat` is the apply-evaluated worker config for `rec.CanonicalAddress`.
All persisted values are compared trimmed, so a whitespace-only `BaseSHA` counts as unlocked and a
whitespace-only `BasedSource` counts as legacy.

Algorithm (ordered):

```
repoURL := TrimSpace(mat.SourceURL) → TrimSpace(mat.UpstreamURL) → inferSingleSourceURL(st, currentPlan)

baseSHA     := strings.TrimSpace(rec.BaseSHA)      // trimmed: whitespace-only == unlocked
basedSource := ""
if baseSHA != "" {
    basedSource = strings.TrimSpace(rec.BasedSource)   // locked ref wins
}
if basedSource == "" {
    basedSource = strings.TrimSpace(mat.UpstreamRef)
}
if basedSource == "" {
    basedSource = strings.TrimSpace(mat.UpstreamSHA)
}
if basedSource == "" {
    return fmt.Errorf("%s upstream must resolve to a branch/tag ref or commit SHA",
        rec.CanonicalAddress)                          // before any rec mutation
}

if baseSHA == "" {
    if pinned := TrimSpace(mat.UpstreamSHA); pinned != "" {
        baseSHA = pinned
    } else {
        baseSHA, err = a.resolveBranchBaseSHA(ctx, st, currentPlan, parentPlans, repoURL, basedSource)
        if err != nil { return err }        // before any rec mutation
    }
}

rec.RepoURL     = repoURL
rec.BasedSource = basedSource               // atomic pair write
rec.BaseSHA     = baseSHA                   // atomic pair write
rec.WorkBranch  = git.WorkBranchName(st.RunID, rec.CanonicalAddress)
```

Then dispatch `node.StartOrResumeReq` with `BasedSource: basedSource`, `BaseSHA: baseSHA` (identical
values used for persistence and dispatch).

Error behaviour:
- Unresolvable ref → the exact pre-existing error text above; `rec` is untouched and no dispatch
  action is appended to `out`.
- `resolveBranchBaseSHA` failure → returned unwrapped; `rec.BasedSource`, `rec.BaseSHA`,
  `rec.RepoURL` and `rec.WorkBranch` are untouched and no dispatch action is appended.

Forbidden:
- Resetting `basedSource` to `mat.UpstreamRef` when `rec.BaseSHA` is locked and `rec.BasedSource` is set.
- Calling the ref resolver at all when the pair is already locked.
- Writing either field before both are resolved.
- Any change to `git.PrepareWorkspace` or its ancestry guard.

## C2 — `OnMergeCandidateResult`, `runner.MergeStatusReworkSource`

Preconditions: `mRec` exists, epoch guards passed.

All values used by an **allowed rework** are trimmed before comparison, so a whitespace-only value
counts as absent. Non-rework outcomes and budget exhaustion do **not** trim: they keep the pre-slice
behaviour byte-for-byte.

Algorithm (ordered). The notification metadata has two paths:

- **Non-rework outcomes** (`MergeStatusSucceeded`, `default`) and **budget exhaustion** keep the
  pre-slice behaviour **verbatim**: `Result.TargetBranch` wins byte-for-byte, otherwise
  `notice.TargetBranch`, and `Result.LatestTargetSHA` is written as supplied.
- **An allowed rework** additionally normalises every input with `TrimSpace`.

Every step before the "apply" block is pure staging: it reads the notification and `mRec` into
locals, and no record field is written until resolution has succeeded. Therefore any error return
leaves persisted state byte-identical — including `EnqueuedSources`, `LatestTargetSHA`, the decoded
record objects and any incoming branch metadata.

```
// ---- stage (no mutation) ----
noticeBranchRaw   := notice.Result.TargetBranch          // non-rework path: verbatim
if noticeBranchRaw == "" { noticeBranchRaw = notice.TargetBranch }
noticeLatestSHARaw := notice.Result.LatestTargetSHA

noticeBranch      := TrimSpace(notice.Result.TargetBranch)   // rework path: trimmed
if noticeBranch == "" { noticeBranch = TrimSpace(notice.TargetBranch) }
noticeLatestSHA   := TrimSpace(noticeLatestSHARaw)

applyNoticeMetadata := func(branch, latestSHA string) {    // invoked only from a branch's apply step
    ensure mRec.EnqueuedSources map exists
    if latestSHA != "" { mRec.LatestTargetSHA = latestSHA }
    if branch    != "" { mRec.TargetBranch = branch; mRec.WorkBranch = branch }
}

newBaseSHA := noticeLatestSHA
if newBaseSHA == "" { newBaseSHA = TrimSpace(mRec.LatestTargetSHA) }
if newBaseSHA == "" { newBaseSHA = TrimSpace(mRec.BaseSHA) }

targetBranch := noticeBranch                    // notification wins
if targetBranch == "" { targetBranch = TrimSpace(mRec.TargetBranch) }

reason := notice.Result.FailureReport; if "" { reason = notice.ErrorMessage }

// ---- budget verdict (before any fallback derivation) ----
maxReworks  := lookupMergeMaxReworks(loaded.Plan, notice.MergeNodeAddr)
reworkCount := mRec.ReworkCounts[src]           // 0 when the map is nil
if reworkCount+1 > maxReworks {
    applyNoticeMetadata(noticeBranchRaw, noticeLatestSHARaw)   // baseline metadata only
    mRec.ReworkCounts[src]++
    fail merge node and run; break             // no fallback-derived target is written
}

// ---- fallback derivation (only for an allowed rework) ----
derivedTarget := false
if targetBranch == "" && newBaseSHA != "" {
    derived, _, err := merge.EffectiveTargetBranch(st.RunID, notice.MergeNodeAddr, nil)
    if err != nil {
        a.mu.Unlock()
        return nil, err                        // before mutating srcRec/mRec/st
    }
    targetBranch = derived
    derivedTarget = true                       // recorded, applied below
}

// ---- apply (first rework mutation) ----
applyNoticeMetadata(noticeBranch, noticeLatestSHA)
mRec.ReworkCounts[src]++
delete(mRec.EnqueuedSources, src)               // unchanged
if derivedTarget {
    mRec.TargetBranch = targetBranch
    mRec.WorkBranch   = targetBranch
}
if srcRec != nil {
    srcRec.Status      = node.StatusPending
    srcRec.BasedSource = targetBranch           // atomic pair write
    srcRec.BaseSHA     = newBaseSHA             // atomic pair write
    srcRec.Result = nil; srcRec.Artifacts = nil; srcRec.CommitSHA = ""
    updateDynamicAggregateStatus(...)           // unchanged
}
advanceSource = AdvanceForReworkReq{ BaseSHA: newBaseSHA, BasedSource: targetBranch, Reason: reason }
shouldReconcile = !st.ManualPaused              // unchanged
```

Ordering guarantees:
- Budget exhaustion is decided **before** the fallback is derived. An exhausted rework applies the
  notification-supplied metadata verbatim (the pre-slice behaviour) but never derives or writes a
  fallback target, so the run fails exactly as it did before this slice, even when the fallback
  identifiers would make `EffectiveTargetBranch` fail.
- The fallback error returns **before** the apply block, so no field is written, nothing is saved, no
  `AdvanceForRework` is sent, and the source keeps its previous pair. Notification metadata is not
  applied on that path either.
- Notification metadata is applied only by the branch that actually owns the outcome
  (`MergeStatusSucceeded`, budget exhaustion, an allowed rework, or `default`), so it can never be
  written by a path that subsequently fails.
- Every non-rework branch (success, exhaustion, `default`) keeps its previous metadata behaviour
  byte-for-byte; trimming applies only to an allowed rework.

Postcondition: `srcRec.BasedSource == AdvanceForReworkReq.BasedSource` and
`srcRec.BaseSHA == AdvanceForReworkReq.BaseSHA`; `BasedSource` is non-empty whenever `newBaseSHA != ""`
because the fallback guarantees a resolved target branch.

## C3 — Non-goals

- Cascade clears (`resetWorkerRecordForCascade`, `resetMergeRecordForCascade`) — slice 102.
- `NodeActor.ResetForRerun` — slice 103.
- Real Git end-to-end proof — slice 104.
