# Implementation Plan: Merge-Conflict Rework Keeps `(BasedSource, BaseSHA)` Atomic

**Feature**: `101-merge-rework-dispatch-basepair`
**Blueprint**: `docs/stage5/bugfix-merge-conflict-retry-ref-alignment.md` §1, §2.1, §2.2, §4 items 1/2/5
**Scope**: `internal/actor/run/run_actor.go` (`prepareWorkerDispatchLocked`, `OnMergeCandidateResult`
`runner.MergeStatusReworkSource` branch) + `internal/actor/run/run_test.go`
**Depends on**: none. Slices 102/103 (cascade clears) and 104 (real-Git proof) are deliberately excluded.

## Architecture

```
OnMergeCandidateResult(MergeStatusReworkSource)
  # phase 1 — stage, no record mutation at all
  noticeBranchRaw/noticeLatestSHARaw = verbatim notification metadata     (non-rework/exhaustion)
  noticeBranch, noticeLatestSHA      = trimmed notification metadata      (allowed rework)
  all four are captured in an applyNoticeMetadata closure that is NOT yet called
  newBaseSHA   = noticeLatestSHA | mRec.LatestTargetSHA | mRec.BaseSHA     (all trimmed)
  targetBranch = noticeBranch | TrimSpace(mRec.TargetBranch)
  # phase 2 — budget verdict (exhaustion wins over any fallback derivation)
  if reworkCount+1 > maxReworks: applyNoticeMetadata(noticeBranchRaw, noticeLatestSHARaw),
                                 increment counter, fail merge + run, break
                    (incoming metadata is written verbatim; no FALLBACK target derived/written)
  # phase 3 — derive the fallback only for an allowed rework
  if newBaseSHA != "" && targetBranch == "":
      targetBranch = merge.EffectiveTargetBranch(st.RunID, notice.MergeNodeAddr, nil)
      on error: unlock and return (nil, err)      (before ANY mutation, incl. notice metadata)
  # phase 4 — single apply block
  applyNoticeMetadata()
  mRec.TargetBranch = mRec.WorkBranch = targetBranch    (only when derived)
  srcRec.BasedSource = targetBranch; srcRec.BaseSHA = newBaseSHA               (atomic pair write)
  AdvanceForReworkReq{BaseSHA: newBaseSHA, BasedSource: targetBranch, Reason}  (same pair)
        │
        ▼
Reconcile → prepareWorkerDispatchLocked
  baseSHA     = TrimSpace(rec.BaseSHA)
  basedSource = (baseSHA != "" ? TrimSpace(rec.BasedSource) : "")   ← prefer locked ref
  if basedSource == "": basedSource = mat.UpstreamRef → mat.UpstreamSHA
  if basedSource == "": return "<addr> upstream must resolve to ..."  (before mutation)
  if baseSHA == "": baseSHA = mat.UpstreamSHA → resolveBranchBaseSHA(...)
  rec.BasedSource = basedSource; rec.BaseSHA = baseSHA               (atomic write)
  StartOrResumeReq{BasedSource, BaseSHA}                             (same pair)
```

The only semantic change is replacing the unconditional `basedSource := mat.UpstreamRef` with
"locked ref wins, otherwise derive", using **trimmed** comparisons so a whitespace-only persisted
field counts as absent. `resolveBranchBaseSHA`, SHA precedence, error text, and the Git pinned-SHA
guard are untouched.

`OnMergeCandidateResult` additionally guarantees that **no record field is mutated before resolution
succeeds**: the notification metadata, `EnqueuedSources`, `LatestTargetSHA`, `TargetBranch` and
`WorkBranch` are all written only by the apply step of the branch that owns the outcome, so a fallback
derivation error leaves the persisted state byte-identical.

## Constitution Check

| Principle | Assessment |
| --- | --- |
| I. Spec-First Delivery | PASS — this spec/plan/research/data-model/contracts/tasks set is authored before code. |
| II. Strict TDD | PASS — RED captured in three rounds. Round 1 wall: **three failures plus one deliberate passing regression guard** (SC-1 torn re-dispatch, SC-2 repeated-conflict bleed-through, SC-4 half-written pair fail; the legacy SC-3 case passes by design and exists to catch an over-eager fix). Round 2 (ordering), two baselines because each guarantee was broken by a different revision: against `a2047ff` (no fallback) SC-5 fails; against `225ec1c` (fallback before the budget verdict) SC-6 fails while SC-5 passes. Round 3 (QC revise): SC-5's decoded-record probe fails when a metadata write is moved before the fallback, a swapped branch precedence fails `PrefersResultTargetBranchOverNotificationBranch`, and removing the persisted SHA fallbacks fails the two SHA-chain tests. Round 4 (QC round 2): switching the non-rework `applyNoticeMetadata` calls to the trimmed inputs fails all three verbatim-metadata tests (`MergeSuccess…`, `MergeFailure…`, `MergeReworkExhaustion…`), and SC-6 was strengthened to send and assert a fresh SHA. Precedence, dispatch-record and whitespace-normalization tests added with them. |
| III. Pure Core & Real-Dependency Boundaries | PASS — change is pure Actor state/dispatch logic; no `os/exec`/Dapr coupling added; Git boundary untouched. |
| IV. Runtime Enforcement Over Prompt Trust | PASS — fix strengthens deterministic ref/SHA alignment; the Git ancestry guard stays intact. |
| V. Single-Node & Distributed Parity | PASS — `RunActor` state is shared by both modes; no mode-specific branch added. |
| VI. Research-First & Surgical Task Sizing | PASS — root cause confirmed from production trace and code reading; slice is one function pair + tests; decomposition of the blueprint into 101–104 respected. |

No `Complexity Tracking` entries: no new dependency, no golden re-implementation, no cross-subsystem
coupling.

## Touched Files

- `internal/actor/run/run_actor.go` — `resolveWorkerBasePair`,
  `prepareWorkerDispatchLocked`, `OnMergeCandidateResult`.
- `internal/actor/run/run_test.go` — slice tests (SC-1…SC-6), the seven rework-precedence tests,
  the `shaMerge2` constant, the persisted-state inspection/patching helpers
  (`loadPersistedRunStateMap`, `persistedNodeRecord`, `patchPersistedRunState`, `persistJSON`), the
  FIFO merge-order helper `enqueueIndexOf`, the shared `prepareConflictRework`/`assertReworkPair`
  fixtures, the `memoryStateManager.getHook` used to observe the decoded record objects handed to
  `OnMergeCandidateResult` (SC-5, QC-012), the `captureDecodedRunStates` snapshot helper, and the
  success/failure/exhaustion verbatim-metadata tests (QC-013).
- `internal/actor/run/basepair_internal_test.go` — same-package tests: precedence of
  `resolveWorkerBasePair` (locked / legacy / unlocked / trimmed refs / missing refs), whitespace-only
  normalization, and two `prepareWorkerDispatchLocked` cases that protect the real dispatch record on
  resolver and upstream-resolution errors.
- `specs/101-merge-rework-dispatch-basepair/**` — this spec set.

## Explicitly NOT Touched

- `internal/git/cli.go` (pinned-SHA ancestry guard).
- `internal/actor/node/*`.
- `resetWorkerRecordForCascade` / `resetMergeRecordForCascade` (slice 102).
- Any HCL decoding or `golden` meta-attribute handling.
