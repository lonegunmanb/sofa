# Research: RunActor Cascade Resets Clear the Base Pair Atomically

**Feature**: `102-run-cascade-reset-basepair`

## R1 — Where is the base pair written and cleared?

| Location | Writes / clears | Notes |
|---|---|---|
| `OnMergeCandidateResult` (`MergeStatusReworkSource`) | writes `srcRec.BasedSource = targetBranch`, `srcRec.BaseSHA = newBaseSHA` | source: merge-conflict rework |
| `prepareWorkerDispatchLocked` | writes `rec.BasedSource`, `rec.BaseSHA` | sibling slice 101 changes the derivation order |
| `reconcileMergeNodeLocked` | writes `rec.BasedSource`, pins `rec.BaseSHA` when empty | merge node upstream |
| `resetMergeRecordForCascade` | cleared `BaseSHA` only | **fixed here** |
| `resetWorkerRecordForCascade` | cleared `BaseSHA` only when `clearBase` | **fixed here** |
| `NodeActor.ResetForRerun` | clears `state.Dispatch.BaseSHA` when `ClearBaseSHA` | sibling slice 103 |

The four cascade call sites in `run_actor.go` are:

- fallback loop: `resetMergeRecordForCascade(dsRec)` (line ~1751)
- fallback loop: `resetWorkerRecordForCascade(dsRec, false)` (line ~1763)
- rerun loop: `resetMergeRecordForCascade(rec)` (line ~2279)
- rerun loop: `resetWorkerRecordForCascade(rec, addr != targetAddr)` (line ~2286)

## R2 — Why the fallback worker path must keep the base

The fallback cascade resets every node downstream of the fallback target. A downstream worker's
`(BasedSource, BaseSHA)` still points at its upstream's rework branch/SHA, which the re-run target
will re-produce (possibly at a new commit). Clearing it would force a branch re-resolution that is
correct but unnecessary — and would change the observable dispatch request. The blueprint (§1.2)
therefore only asks to make the *existing* clear (`clearBase=true`) atomic, leaving `false` as a
true no-op. `TestRunActor_FallbackCascadeClearsMergeRecordBasePair` locks this in.

## R3 — Test pre-state without slice 101

The blueprint's §4.3 scenario starts from `(mergeBranch, shaMerge)` on a reworked worker. In this
tree `prepareWorkerDispatchLocked` still overwrites `BasedSource` with the upstream ref during the
reconcile that follows `OnMergeCandidateResult` (that is precisely slice 101's bug). Depending on
101 would make this slice's test red for an unrelated reason and would couple two slices.

Instead the test pauses the run (`PauseRun{Mode: "planned"}`) before delivering
`MergeStatusReworkSource`. Checking `OnMergeCandidateResult`:

```go
shouldReconcile = !st.ManualPaused
...
if shouldReconcile {
    _, _ = a.Reconcile(ctx, &ReconcileReq{Reason: "merge_result"})
}
```

With `ManualPaused == true` the record keeps the pair exactly as written, and `RerunNode` clears
`ManualPaused` before cascading. No production behaviour is simulated or bypassed: the cascade runs
through the real `RerunNode` and the real `reset*ForCascade` helpers.

## R4 — Notification shape for the fallback test

`OnNodeEvent` dispatches on `notice.Status`. The fallback branch is entered only for
`node.StatusFallbackTriggered`; `notice.Outcome.Status` is never read by `RunActor`. The test reuses
the exact shape of `TestRunActor_FallbackCascadeAndMaxCyclesExceeded`
(`node.StatusFallbackTriggered` + `runner.NodeOutcome{Status: runner.StatusFallbackTriggered,
FallbackName, FallbackTarget, FallbackReason}`), which is the supported trigger contract. Using
`Outcome.Status = runner.StatusFailed` would be inert (no code path reads it) and would diverge from
the existing fallback tests the blueprint points at.

## R5 — Observability of the persisted pair in tests

`based_source` / `base_sha` are internal `nodeStateRecord` fields (`omitempty`) with no projection in
`GetRunStateResp`. Tests therefore unmarshal the raw `run_actor_v1` document (helper
`persistedRunStateRaw` from `run_actor_test.go`) and read the keys from `nodes[addr]`. Absent keys
mean `""`, which is exactly the post-reset state we assert.

## R6 — Scope check against the anti-monolith rule

This slice is a single invariant in a single file plus its guard tests. It deliberately excludes the
other two §1.2 sites (dispatch-time preservation → 101, `ResetForRerun` → 103) so that each slice is
independently testable and reviewable.
