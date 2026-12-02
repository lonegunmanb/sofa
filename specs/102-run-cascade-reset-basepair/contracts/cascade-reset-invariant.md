# Contract: Cascade Reset Base-Pair Invariant

**Feature**: `102-run-cascade-reset-basepair`
**Blueprint**: `docs/stage5/bugfix-merge-conflict-retry-ref-alignment.md` §2.3 items 1–2
**Source of truth**: `internal/actor/run/run_actor.go`

## Invariant (scoped)

> For the two cascade-reset branches that clear a pinned base — `resetMergeRecordForCascade` and
> `resetWorkerRecordForCascade(rec, clearBase=true)` — after the reset returns:
> `rec.BaseSHA == ""` **and** `rec.BasedSource == ""`.
>
> `resetWorkerRecordForCascade(rec, clearBase=false)` is the explicit exception: it must write neither
> field, leaving the pinned pair byte-identical.
>
> `resetDynamicParentForCascade` and `resetModuleRecordForCascade` hold no base pair and are
> unconstrained by this contract (unchanged by this slice).

`(BasedSource, BaseSHA)` is one atomic pair. A persisted `BaseSHA` without its `BasedSource` (or the
reverse) makes `git.PrepareWorkspace` reject the pinned SHA in the fetched ref.

## Reset functions

| # | Function | Call sites | `clearBase` semantics | Post-state required |
|---|---|---|---|---|
| 1 | `resetMergeRecordForCascade(rec)` | fallback cascade (~L1751), `RerunNode` cascade (~L2279) | always clears — no flag | `BaseSHA == ""` **and** `BasedSource == ""`; `Status == PENDING`; `MergeEpoch` incremented; `CommitSHA/LatestTargetSHA/ExpectedSources/SourcesKnown/EnqueuedSources/ErrorMessage` reset as before |
| 2 | `resetWorkerRecordForCascade(rec, true)` | `RerunNode` cascade for every downstream worker (`clearBase := addr != targetAddr`) | clears the pair | `BaseSHA == ""` **and** `BasedSource == ""`; `Status == PENDING`; `CommitSHA/Result/Artifacts/ErrorMessage` reset as before |
| 3 | `resetWorkerRecordForCascade(rec, false)` | fallback cascade for every downstream worker (~L1763), plus the rerun target itself | keeps the pair | `BaseSHA` and `BasedSource` unchanged (byte identical); `Status == PENDING`; `CommitSHA/Result/Artifacts/ErrorMessage` reset as before |

Out of scope for this contract (sibling slices): `NodeActor.ResetForRerun` (`state.Dispatch` pair —
slice 103) and `prepareWorkerDispatchLocked` (derivation order — slice 101).

## Required helper

```go
func clearBasePair(rec *nodeStateRecord) {
	rec.BasedSource = ""
	rec.BaseSHA = ""
}
```

Only these two reset helpers may call it. No other clear may be added in this slice.

## Executable checks

| Scenario | Test | Cascade | Expected |
|---|---|---|---|
| Merge-conflict pair cleared by rerun | `TestRunActor_CascadeResetClearsBothBaseSHAAndBasedSource` | `RerunNode(worker.upstream)` | pre-cascade pairs pinned (downstream `(mergeBranch, shaMerge)`, merge `(upstreamBranch, shaW1)`); `worker.downstream` and `merge.integrate` both `("", "")` afterwards; `worker.downstream` receives exactly one more `StartOrResume` carrying `(upstreamBranch, shaUpstream2)` |
| Rerun target retains its pair | `TestRunActor_CascadeResetClearsBothBaseSHAAndBasedSource` | `RerunNode(worker.upstream)` | target pair observed at `ResetForRerun` (post-reset, pre-Reconcile) equals the pre-rerun pair, and still equals it after the rerun |
| Merge pair cleared, worker pair preserved | `TestRunActor_FallbackCascadeClearsMergeRecordBasePair` | `OnNodeEvent(StatusFallbackTriggered)` | `merge.integrate` `("", "")`; `worker.step2` pair unchanged |
| Persisted decoder rejects malformed values | `TestDecodePersistedStringStrict` | n/a (assertion surface) | absent key → `""`; present JSON string decoded verbatim (including `""`); present `null`, number, boolean, object or array rejected |

## Red/green contract

- RED: with `reset*ForCascade` clearing only `BaseSHA`, the `based_source` assertions fail while
  `base_sha` assertions pass.
- GREEN: after `clearBasePair` is wired into both helpers, both tests pass and the whole suite
  (`go test ./... -count=1`) stays green.
- Assertion surface: both tests decode through `decodePersistedStringValue`, which treats only an
  absent key as "not pinned"; a present non-string token (notably `null`, which `encoding/json`
  silently decodes to `""`) is an error.
