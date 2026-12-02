# Tasks — Slice 101: Merge-rework dispatch base pair

TDD order: every user story lists its failing test tasks **before** its implementation tasks.
`[P]` marks tasks that may run in parallel (they touch distinct files).

## Legend

- **RED** = the task is expected to fail before the implementation lands.
- **GREEN** = the task is expected to pass after the implementation lands.

## Story US-1 — Re-dispatched worker keeps `(BasedSource, BaseSHA)` atomic

Maps to blueprint §2.1 and §4 test cases 1/2.

### Tests first (RED)

- [x] **T1.1** In `internal/actor/run/run_test.go`, add the `shaMerge2` constant plus the
      `mergeReworkBasepairHCL`, `implementInstanceAddr`, `startMergeReworkRun`,
      `deliverMergeSuccess`, `deliverMergeRework`, `loadPersistedRunStateMap`,
      `persistedNodeRecord`, `patchPersistedRunState` helpers.
- [x] **T1.2** Add `TestRunActor_MergeConflictReworkPreservesMergeTargetBranchAndBaseSHA` (SC-1 /
      blueprint §4.1). Asserts epoch 2 dispatch carries exactly `(mergeBranch, shaMerge)` for both
      `advanceCalls[0]` and the re-dispatched `StartOrResumeReq`.
- [x] **T1.3** Add `TestRunActor_MergeConflictReworkTwiceKeepsLatestMergeBasePair` (SC-2 /
      blueprint §4.2). A separate dynamic instance (`048e`) advances the merge target to `shaMerge2`,
      so `048d`'s epoch-2 candidate reports exactly one outcome (conflict) and the epoch-3 dispatch
      asserts `(mergeBranch, shaMerge2)` with no bleed-through of `shaMerge` or the plan branch.
      Fixture order follows the merge queue FIFO exactly — `048b` completes and merges, then `048d`
      epoch 1 completes and is enqueued, then `048e` completes and merges to `shaMerge2`, then `048d`
      epoch 2 completes — and `enqueueIndexOf` asserts the recorded enqueue order and epochs so the
      outcome sequence can never contradict the queue.
- [x] **T1.4** Run the targeted selection and confirm RED:

```
$ go test ./internal/actor/run -run 'MergeConflictRework|LegacyPersistedBaseWithoutBasedSource|FallsBackToEffectiveTargetBranch' -count=1

--- FAIL: TestRunActor_MergeConflictReworkPreservesMergeTargetBranchAndBaseSHA (0.02s)
    run_test.go:2440:
         Error: Not equal:
         expected: "sofa/work/run-merge-rework-basepair/merge_integrate_e2709402"
         actual  : "sofa/work/run-merge-rework-basepair/worker_plan_slices_b3749231"
         Messages: re-dispatch must keep the merge target branch, not worker_plan_slices
--- FAIL: TestRunActor_MergeReworkFallsBackToEffectiveTargetBranchWhenTargetBranchBlank (0.02s)
    run_test.go:2566:
         Messages: persisted pair must not be half-written
--- FAIL: TestRunActor_MergeConflictReworkTwiceKeepsLatestMergeBasePair (0.02s)
    run_test.go:2478:
         expected: "sofa/work/run-merge-rework-twice/merge_integrate_e2709402"
         actual  : "sofa/work/run-merge-rework-twice/worker_plan_slices_b3749231"
FAIL
```

RED summary: **three failures, one passing regression guard.** The three failures are the SC-1
re-dispatch torn pair, the SC-2 repeated-conflict bleed-through, and the SC-4 half-written pair; the
one pass is deliberate.

`TestRunActor_LegacyPersistedBaseWithoutBasedSourceFallsBackToUpstreamRef` passes before the fix by
design: legacy `BaseSHA != "" && BasedSource == ""` already resolved to `mat.UpstreamRef`, and the
fix must preserve that exact behaviour (no `"upstream must resolve to a branch/tag ref or commit
SHA"` error). Its real value is regression protection against an over-eager fix that would clear the
locked `BaseSHA`.

### Implementation (GREEN)

- [x] **T1.5** `internal/actor/run/run_actor.go` — add the unexported `resolveWorkerBasePair`
      helper returning `(basedSource, baseSHA, error)` (see `contracts/dispatch-basepair.md` C1).
- [x] **T1.6** `prepareWorkerDispatchLocked` — delegate pair resolution to `resolveWorkerBasePair` so
      a locked `rec.BaseSHA` keeps `rec.BasedSource`, and both `rec.*` fields are assigned only after
      the pair resolves. `resolveBranchBaseSHA` is still used verbatim for the unlocked case.
- [x] **T1.7** Re-run the targeted selection plus the QC-added coverage; all slice tests pass:

```
$ go test ./internal/actor/run -run \
    'MergeConflictRework|LegacyPersistedBaseWithoutBasedSource|FallsBackToEffectiveTargetBranch|FallbackErrorLeavesStateUntouched|ExhaustedBudgetSkipsTargetFallback' \
    -count=1 -v

--- PASS: TestRunActor_MergeReworkFallbackErrorLeavesStateUntouched (0.02s)
--- PASS: TestRunActor_MergeReworkExhaustedBudgetSkipsTargetFallback (0.02s)
--- PASS: TestRunActor_MergeConflictReworkPreservesMergeTargetBranchAndBaseSHA (0.02s)
--- PASS: TestRunActor_MergeReworkFallsBackToEffectiveTargetBranchWhenTargetBranchBlank (0.02s)
--- PASS: TestRunActor_LegacyPersistedBaseWithoutBasedSourceFallsBackToUpstreamRef (0.02s)
--- PASS: TestRunActor_MergeConflictReworkTwiceKeepsLatestMergeBasePair (0.02s)
ok  	github.com/lonegunmanb/sofa/internal/actor/run	0.031s

$ go test ./internal/actor/run -run 'ResolveWorkerBasePair' -count=1 -v

--- PASS: TestResolveWorkerBasePair_LockedPairIgnoresBlankUpstreamRefs (0.00s)
--- PASS: TestResolveWorkerBasePair_LegacyLockedBaseFallsBackToUpstreamSHA (0.00s)
--- PASS: TestResolveWorkerBasePair_UnlockedWithoutUpstreamFailsBeforeMutation (0.00s)
--- PASS: TestResolveWorkerBasePair_UnlockedPinnedUpstreamSHA (0.00s)
--- PASS: TestResolveWorkerBasePair_UnlockedUpstreamRefResolvesTrimmedRef (0.00s)
ok  	github.com/lonegunmanb/sofa/internal/actor/run	0.009s
```

## Story US-2 — Blank merge target branch falls back to the effective target branch

Maps to blueprint §2.2 and §4 test case 5 (SC-4), with the ordering guarantees SC-5/SC-6.

### Tests first (RED)

- [x] **T2.1** Add `TestRunActor_MergeReworkFallsBackToEffectiveTargetBranchWhenTargetBranchBlank`
      (SC-4, blueprint §2.2). Patches persisted `merge.integrate` so `target_branch` and `work_branch`
      are empty, then delivers `MergeStatusReworkSource` with both `Result.TargetBranch` and
      `notice.TargetBranch` blank and a non-empty `LatestTargetSHA`.
- [x] **T2.2** Add `TestRunActor_MergeReworkFallbackErrorLeavesStateUntouched` (SC-5). Blanks the
      persisted `run_id` (so `merge.EffectiveTargetBranch` rejects the derivation) and seeds
      `base_sha`, then asserts the sentinel `merge.ErrInvalidTarget`/`run_id is required` error, a
      byte-identical persisted state (`persistJSON` before/after), no `AdvanceForRework`, and an
      unchanged dispatched pair.
- [x] **T2.3** Add `TestRunActor_MergeReworkExhaustedBudgetSkipsTargetFallback` (SC-6). Pre-seeds
      `rework_counts[048d] = max_reworks (3)` and a blank target branch, and sends a **fresh** SHA
      (`shaMerge2`, distinct from the persisted `shaMerge`), then asserts the run/merge fail,
      `target_branch`/`work_branch` are **absent** from the persisted merge record (no fallback was
      derived), `latest_target_sha` equals the fresh SHA (the incoming write is verbatim), the counter
      increments to 4, and the source keeps its original pair with no advance.
- [x] **T2.4** Capture RED for the two ordering tests. The selector **must** name both ordering
      tests; the T1.4 selector above does **not** match them (`MergeConflictRework` matches only the
      conflict tests, `FallsBackToEffectiveTargetBranch` only the SC-4 test). Because each ordering
      guarantee was broken by a *different* pre-repair revision, RED is captured against two
      baselines:

```
$ go test ./internal/actor/run -run \
    'FallbackErrorLeavesStateUntouched|ExhaustedBudgetSkipsTargetFallback' -count=1 -v
```

- [x] **T2.4a** Against `a2047ff:internal/actor/run/run_actor.go` (true pre-fix: no
      `EffectiveTargetBranch` fallback at all), `TestRunActor_MergeReworkFallbackErrorLeavesStateUntouched`
      is RED — the handler silently returns `nil` instead of surfacing the resolution error:

```
--- PASS: TestRunActor_MergeReworkExhaustedBudgetSkipsTargetFallback (0.01s)
    run_test.go:2666:
         Error:       An error is expected but got nil.
         Messages:    an unresolvable fallback target must surface the resolution error
--- FAIL: TestRunActor_MergeReworkFallbackErrorLeavesStateUntouched (0.01s)
```

      (`ExhaustedBudget` passes on this baseline only because no fallback exists, so there is nothing
      to derive — it is RED on T2.4b instead.)

- [x] **T2.4b** Against `225ec1c:internal/actor/run/run_actor.go` (round-1: fallback present but
      derived and written *before* the budget check), `TestRunActor_MergeReworkExhaustedBudgetSkipsTargetFallback`
      is RED — the exhausted rework takes the fallback path instead of the exhaustion path, so the
      premature `EffectiveTargetBranch` derivation returns its error to the caller (which the test
      sees as an unexpected error) and the merge/run are never failed:

```
    run_test.go:2728:
         Error:       Received unexpected error:
                      merge: invalid merge target: run_id is required when target_branch is unset
         Messages:    exhaustion must be decided before the fallback target is derived
--- FAIL: TestRunActor_MergeReworkExhaustedBudgetSkipsTargetFallback (0.01s)
--- PASS: TestRunActor_MergeReworkFallbackErrorLeavesStateUntouched (0.01s)
```

      (`FallbackError` passes here because the round-1 derive already preceded every write inside the
      rework branch; what it did not prevent was the pre-`switch` metadata write, which T2.4a's
      no-fallback baseline cannot express either — the guarantee is now structural: no record field is
      written until resolution succeeds, so there is no ordering left to regress.)

      GREEN on the repaired candidate is the T2.9 run below.

### Implementation (GREEN)

- [x] **T2.5** `OnMergeCandidateResult` / `case runner.MergeStatusReworkSource:` — stage `newBaseSHA`,
      `targetBranch` (trimmed precedence `notice.Result.TargetBranch` → `notice.TargetBranch` →
      `mRec.TargetBranch`), and `reason` from the notification without touching any record. The
      notification metadata is captured in an `applyNoticeMetadata` closure that is only called from a
      branch's apply step, so no pre-switch write exists at all.
- [x] **T2.6** Decide budget exhaustion from the prospective count *before* deriving the fallback:
      apply the incoming notification metadata verbatim (`applyNoticeMetadata(noticeBranchRaw,
      noticeLatestSHARaw)`, the pre-slice behaviour), increment the counter, fail the merge node and
      run, and `break` — identical to the pre-existing outcome, with no *fallback-derived*
      `target_branch`/`work_branch` write.
- [x] **T2.7** For an allowed rework only, derive `merge.EffectiveTargetBranch(st.RunID,
      notice.MergeNodeAddr, nil)` when the target is blank and a base SHA exists; on error unlock and
      return `(nil, err)` before the apply block.
- [x] **T2.8** Apply all mutations in one block (`applyNoticeMetadata`, counter increment,
      `delete(mRec.EnqueuedSources, ...)`, the derived `mRec.TargetBranch`/`mRec.WorkBranch`, `srcRec`
      pair write, `updateDynamicAggregateStatus`, `AdvanceForReworkReq`, `shouldReconcile`), and call
      `applyNoticeMetadata` from `MergeStatusSucceeded` and `default` separately so every non-rework
      branch keeps its previous behaviour.
- [x] **T2.9** Re-run the targeted selection — green:

```
$ go test ./internal/actor/run -run \
    'MergeConflictRework|LegacyPersistedBaseWithoutBasedSource|FallsBackToEffectiveTargetBranch|FallbackErrorLeavesStateUntouched|ExhaustedBudgetSkipsTargetFallback|ResolveWorkerBasePair|PrepareWorkerDispatchLocked' \
    -count=1 -v
--- PASS: TestRunActor_MergeConflictReworkPreservesMergeTargetBranchAndBaseSHA (0.02s)
--- PASS: TestRunActor_MergeReworkExhaustedBudgetSkipsTargetFallback (0.02s)
--- PASS: TestRunActor_MergeReworkFallbackErrorLeavesStateUntouched (0.02s)
--- PASS: TestRunActor_LegacyPersistedBaseWithoutBasedSourceFallsBackToUpstreamRef (0.02s)
--- PASS: TestRunActor_MergeReworkFallsBackToEffectiveTargetBranchWhenTargetBranchBlank (0.02s)
--- PASS: TestRunActor_MergeConflictReworkTwiceKeepsLatestMergeBasePair (0.03s)
ok  	github.com/lonegunmanb/sofa/internal/actor/run	0.037s
```

## Regression guard — legacy persisted state

- [x] **T3.1** `TestRunActor_LegacyPersistedBaseWithoutBasedSourceFallsBackToUpstreamRef` (SC-3,
      blueprint §4.5) covers `BaseSHA != "" && BasedSource == ""`: the locked SHA survives and the
      source is re-derived by ref resolution, with no upstream-resolution error.
- [x] **T3.2** `internal/actor/run/basepair_internal_test.go` (same-package) pins the dispatch-side
      precedence of `resolveWorkerBasePair`, including refs that are missing or whitespace-only:
      locked pair ignores blank upstream refs, legacy pair falls back to a trimmed `UpstreamSHA`,
      unlocked-with-no-refs returns the exact pre-existing error before mutating `rec`, a pinned
      `UpstreamSHA` requires no resolution, and an unlocked `UpstreamRef` is passed trimmed to
      `resolveBranchBaseSHA` (5 tests).
- [x] **T3.3** Add the whitespace-only normalization cases: a pair whose `BaseSHA` is `"  \t "` is
      treated as unlocked (both fields re-derived), and a pair whose `BasedSource` is `" \t "` with a
      real `BaseSHA` is treated as legacy (SHA kept, ref re-derived). Together with T3.2 this makes
      trimmed-nonblank normalization executable.
- [x] **T3.4** Add the two dispatch-record-level tests that protect the *real* mutation surface rather
      than the helper alone:
      `TestPrepareWorkerDispatchLocked_ResolverErrorLeavesRecordUntouched` (unlocked record + a
      `stubGitAdapter.resolveErr` from `ResolveBranchSHA`) asserts the resolver error propagates
      unchanged (`require.Equal`, not `ErrorIs`), `out` stays empty, and
      `BasedSource`/`BaseSHA`/`RepoURL`/`WorkBranch`/`CurrentEpoch` are untouched;
      `TestPrepareWorkerDispatchLocked_UnresolvableUpstreamLeavesRecordUntouched` asserts the exact
      `"worker.demo upstream must resolve to a branch/tag ref or commit SHA"` text for a
      whitespace-only upstream ref/SHA, with the same untouched-record (including an empty
      `WorkBranch` and zero `CurrentEpoch`) and no-dispatch guarantees.

## Refactor

- [x] **T4.1** Extract `resolveWorkerBasePair` inside the touched `run_actor.go` region only. No
      formatting churn, no changes to `internal/git/cli.go`, `internal/actor/node/*`,
      `resetWorkerRecordForCascade`, or `resetMergeRecordForCascade`.
- [x] **T4.2** Parameterise `applyNoticeMetadata(branch, latestSHA)` and keep two staged inputs:
      `noticeBranchRaw`/`noticeLatestSHARaw` (verbatim, pre-slice) for `MergeStatusSucceeded`,
      exhaustion and `default`; `noticeBranch`/`noticeLatestSHA` (trimmed) only for an allowed
      rework. This restores byte-for-byte non-rework metadata semantics (QC-008).

## QC revise round (QC-008 … QC-012)

### Tests first (RED)

- [x] **T6.1 (QC-011)** Add seven precedence tests with *distinct competing values* so a swapped or
      dropped link is observable, each asserting the persisted source record, the
      `AdvanceForReworkReq` pair and the re-dispatched `StartOrResumeReq`:
      `PrefersResultTargetBranchOverNotificationBranch`,
      `FallsBackToNotificationBranchWhenResultBlank`, `FallsBackToPersistedBranchWhenNotificationBlank`,
      `WhitespaceOnlyResultBranchFallsThrough`,
      `PrefersResultSHAOverPersisted`, `WhitespaceOnlyResultSHAFallsBackToPersistedLatest`,
      `FallsBackToPersistedBaseSHAWhenLatestBlank`. Shared fixtures:
      `prepareConflictRework`, `deliverMergeReworkNotice`, `assertReworkPair`.
- [x] **T6.2 (QC-011, branch RED)** Swap the branch chain
      (`notice.TargetBranch` before `notice.Result.TargetBranch`) and run
      `go test ./internal/actor/run -run TestRunActor_MergeReworkPrefersResultTargetBranchOverNotificationBranch -count=1 -v`:

```
    run_test.go:2548:
         Error:       Not equal:
                      expected: "refs/heads/result-wins"
                      actual  : "refs/heads/notice-loses"
         Messages:    persisted BasedSource
    run_test.go:2553: ... Messages: AdvanceForReworkReq.BasedSource
    run_test.go:2556: ... Messages: re-dispatched BasedSource
--- FAIL: TestRunActor_MergeReworkPrefersResultTargetBranchOverNotificationBranch (0.01s)
```

- [x] **T6.3 (QC-011, SHA RED)** Remove both persisted SHA fallbacks (`mRec.LatestTargetSHA`,
      `mRec.BaseSHA`) and run the two SHA-chain tests:

```
    run_test.go:2548: expected: ".../merge_integrate_*" actual: ".../worker_plan_slices_*"   (no re-dispatch)
    run_test.go:2549: expected: "7777…" actual: "1111…"
    run_test.go:2554 / 2556: expected non-empty SHA, actual: ""
--- FAIL: TestRunActor_MergeReworkWhitespaceOnlyResultSHAFallsBackToPersistedLatest
--- FAIL: TestRunActor_MergeReworkFallsBackToPersistedBaseSHAWhenLatestBlank
```

- [x] **T6.4 (QC-012)** Strengthen SC-5 (`FallbackErrorLeavesStateUntouched`): `memoryStateManager`
      gains a `getHook` that captures each hydrated reply pointer; the test snapshots every decoded
      `persistedRunState` before the call and asserts `assert.JSONEq` after it, so an in-memory write
      that is never saved is detected. RED when `applyNoticeMetadata(noticeBranch, noticeLatestSHA)`
      is moved before the fallback derivation:

```
    run_test.go:2857:
         Messages:    a fallback error must leave the decoded run state untouched
         Diff:  "latest_target_sha": "5555…" → "7777…"
--- FAIL: TestRunActor_MergeReworkFallbackErrorLeavesStateUntouched (0.01s)
```

      The persisted-state and no-advance assertions remain in the same test. All mutations were
      reverted; `grep -n TEMP-RED internal/actor/run/run_actor.go` is empty.

### Implementation (GREEN)

- [x] **T6.5 (QC-008/QC-009)** Non-rework outcomes and exhaustion call
      `applyNoticeMetadata(noticeBranchRaw, noticeLatestSHARaw)`; an allowed rework calls the trimmed
      variant. Exhaustion still applies notification-supplied metadata verbatim (pre-slice), but no
      fallback target is derived for it.
- [x] **T6.6 (QC-010)** Remove the unused `fakeGitAdapter.resolveErr` field; the resolver-error test
      uses `stubGitAdapter` and `require.Equal` on the sentinel error. Add the empty-`WorkBranch` and
      zero-`CurrentEpoch` assertions to the unresolvable-upstream dispatch test.
- [x] **T6.7** Targeted GREEN:

```
$ go test ./internal/actor/run -count=1
ok  	github.com/lonegunmanb/sofa/internal/actor/run	0.121s
```

- [x] **T6.8 (QC-013)** Add verbatim-metadata regression tests that discriminate the pre-slice
      non-rework path from the trimmed rework path:
      `TestRunActor_MergeSuccessKeepsNotificationMetadataVerbatim` (competing `Result.TargetBranch` /
      `notice.TargetBranch`, padded SHA, `MergedCommitSHA` empty → `CommitSHA` falls back to the
      untrimmed SHA; the branch write is observed on the first post-apply decoded snapshot because
      `Reconcile` later re-normalises it),
      `TestRunActor_MergeFailureKeepsNotificationMetadataVerbatim` (default path, padded SHA), and
      `TestRunActor_MergeReworkExhaustionKeepsNotificationMetadataVerbatim` (padded SHA and competing
      branches written verbatim while no rework is dispatched). RED when the three non-rework calls are
      switched to the trimmed inputs:

```
    expected: " 5555…  "   actual: "5555…"    Messages: failure must not trim the SHA
    Messages: the actor must decode the post-apply merge record
    expected: "\t7777… "  actual: "7777…"    Messages: exhaustion must keep the verbatim SHA
--- FAIL: TestRunActor_MergeFailureKeepsNotificationMetadataVerbatim
--- FAIL: TestRunActor_MergeSuccessKeepsNotificationMetadataVerbatim
--- FAIL: TestRunActor_MergeReworkExhaustionKeepsNotificationMetadataVerbatim
```

## Verification gates

- [x] **T5.1** `gofmt -l .` → no output.
- [x] **T5.2** `go vet ./...` → clean.
- [x] **T5.3** `go build ./...` → `BUILD_OK`.
- [x] **T5.4** `go test ./internal/actor/run -count=1` → `ok github.com/lonegunmanb/sofa/internal/actor/run 0.123s`.
- [x] **T5.5** `go test ./... -count=1` → every package `ok`, no failures.

## Out of scope (owned by later slices)

- Cascade clears on rework (`resetWorkerRecordForCascade` / `resetMergeRecordForCascade`) — slices
  102/103.
- Real-Git proof against the pinned-SHA ancestry guard — slice 104.
- Any change to `internal/git/cli.go:395`; the guard is intentionally untouched.
