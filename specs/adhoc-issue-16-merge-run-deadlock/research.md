# Research: `MergeActor` → `RunActor` deadlock (Issue #16)

## 1. Exact pre-fix call graph

```
MergeActor.ReportCandidateResult / failHeadTicket / tryDispatchNext(failure)
  └─ appendPendingAckLocked(state, notice) + saveStateLocked   (durable outbox)
  └─ if clientProvider != nil: scheduleAckRetry()              (merge-ack-retry reminder)
     else:                     flushPendingAcks(ctx)           (unit / direct mode)
        │
        └─ MergeActor.flushPendingAcks [MergeActor turn held on the Dapr side]
             ├─ state.PendingAcks[0]
             ├─ if notifier != nil:
             │    notifier.OnMergeCandidateResult(stepCtx, notice)
             │      └─ RunActor.OnMergeCandidateResult           <-- Run turn
             │           ├─ a.mu.Lock() / loadStateLocked
             │           ├─ a.mu.Unlock()
             │           ├─ MergeController.GetMergeState(...)   <-- ***cycle***
             │           │     └─ dapr stub GetState -> MergeActor turn
             │           │        (queued behind the blocked MergeActor turn)
             │           └─ a.mu.Lock() / applyMergeCompletedLocked / saveStateLocked
             ├─ ClassifyMergeAck -> LookupOutboxTransition
             └─ clear PendingAcks[RequestID] / unregister reminder
```

`MergeActor.flushPendingAcks` runs inside the caller's turn. In Dapr the outer
`MergeActor` invocation cannot release its turn until the `RunActor` invocation returns, and the
`RunActor` invocation cannot return until its nested `GetMergeState` obtains a `MergeActor` turn.
Both sides time out, the ack row is retried on every 5s `merge-ack-retry` tick, and the Run never
progresses — the permanent stall in issue #16.

`ReminderCall(DefaultAckRetryReminderName, ...)` enters the same `flushPendingAcks` cycle, so the
deadlock also reproduces from the reminder path.

## 2. Post-fix call graph (unidirectional)

```
MergeActor.flushPendingAcks
  ├─ notice := state.PendingAcks[0]
  ├─ outgoing := notice
  ├─ if outgoing.Result.Status == SUCCEEDED && state.LatestTargetSHA != "":
  │      outgoing.Result.LatestTargetSHA = state.LatestTargetSHA   (stamped under a.mu)
  ├─ a.mu.Unlock()
  └─ notifier.OnMergeCandidateResult(stepCtx, outgoing)
        └─ RunActor.OnMergeCandidateResult
             └─ authoritativeTip := notice.Result.LatestTargetSHA ?: notice.Result.MergedCommitSHA
                (local, zero RPC)
```

`RunActor` therefore never enters `MergeActor` while consuming a notification, and `MergeActor`
remains the sole owner of the authoritative target tip.

## 3. `applyMergeCompletedLocked` tip-writing semantics

`internal/actor/run/run_actor.go`:

```go
func applyMergeCompletedLocked(st, rec, source, sourceEpoch, requestID, latestTip, mergedSHA string, sameEpoch bool)
```

1. Applies `protocol.LookupMergeTransition(track.State, MergeEvTicketCompleted, sameEpoch)` through
   `applyMergeTrackTransition`.
2. If `!transition.AdvanceTargetTipSHA` it returns without touching the tip (stale epoch / duplicate
   protection).
3. Otherwise tip precedence is `latestTip` → `mergedSHA` → existing `rec.LatestTargetSHA`.
4. The chosen tip is written to **both** `rec.LatestTargetSHA` and `rec.CommitSHA`, and
   `rec.ErrorMessage` is cleared.

Because step 3 already ends at the existing record tip, `RunActor` only has to feed step 1 with the
locally derived `notice.Result.LatestTargetSHA`/`MergedCommitSHA` pair. For `SUCCEEDED`,
`completedTip := authoritativeTip; if completedTip == "" { completedTip = rawNoticeLatest }` and
`applyMergeCompletedLocked` performs the merged-SHA and record-tip fallbacks.

## 4. Why a verbatim selection helper instead of `nonEmptyString`

The issue brief suggests `authoritativeTip := nonEmptyString(notice.Result.LatestTargetSHA, notice.Result.MergedCommitSHA)`.
`nonEmptyString` (run_actor.go) **trims** its result. `TestRunActor_MergeSuccessKeepsNotificationMetadataVerbatim`
pins the opposite contract: a padded `Result.LatestTargetSHA` must be persisted byte-for-byte
(`"  " + shaMerge2 + "\t"`), because `MergeActor` — the single source of truth — stamps exactly the
SHA it persisted. Trimming in the consumer would silently mutate the authoritative tip and regress
that pinned test.

Therefore the implementation derives the tip with a blank-check that preserves bytes:

```go
authoritativeTip := notice.Result.LatestTargetSHA
if strings.TrimSpace(authoritativeTip) == "" {
    authoritativeTip = notice.Result.MergedCommitSHA
}
```

This satisfies the required precedence (`LatestTargetSHA` → `MergedCommitSHA`) while preserving the
verbatim-success invariant. All other code in the notification path is unchanged.

## 5. Out-of-order recovery test semantics

`TestRunActor_OutOfOrderMergeRecoveryPreservesLatestTargetSHA` previously relied on the removed
callback: every success notice (out of order) was overwritten by the fake `MergeActor` tip
(`shaMerge2`) read at delivery time. With the invariant, that job belongs to the producer: the test
is rewritten so each notice carries the tip `MergeActor` would have stamped at delivery time
(`shaMerge2` for the notices delivered after the queue reached that tip), and it additionally
asserts `getStateCalls == 0`.

Final tip is unchanged (`shaMerge2`), so the strongest existing assertion is preserved: a late
out-of-order notice still cannot regress the tip, because it is stamped with the newest tip by the
producer before delivery.

## 6. MergeActor stamping ownership

`persistedMergeState.LatestTargetSHA` is written only inside `MergeActor` (`ReportCandidateResult`,
`CancelByRun`/`OnWorkerDead` accounting paths). `flushPendingAcks` reads it under `a.mu`, builds a
copy of the outbox row, and stamps the copy — the durable `PendingAcks` row is never mutated, so the
frozen outbox transition table and `RequestID` clearing semantics are untouched. Initial delivery
(`ReportCandidateResult`, `failHeadTicket`, dispatcher-failure rows) also flows through
`flushPendingAcks`, so a single stamping point covers every delivery path.

The producer must use `strings.TrimSpace(state.LatestTargetSHA) != ""` **only** as the blank guard and
then assign `state.LatestTargetSHA` verbatim: trimming at the producer would strip whitespace from the
authoritative SHA before delivery and regress the consumer's verbatim-tip invariant
(`TestRunActor_MergeSuccessKeepsNotificationMetadataVerbatim`,
`TestMergeActor_FlushPendingAcksPreservesPaddedLatestTargetSHA`).

## 7. Other RunActor → MergeActor calls in notification paths

`grep -n "MergeController\." internal/actor/run/run_actor.go` shows enqueue/cancel calls in
`Reconcile`, `PauseRun`, `ResumeRun`, cascade reset, and resume paths. None of them run inside
`OnMergeCandidateResult` any more: the handler's tail no longer calls `a.Reconcile` on *any*
branch, so no `EnqueueCandidate`/`GetMergeState` callback can nest inside a merge delivery turn.

### 7.1 The direct-mode reconcile used to be an indirect callback

Before this repair the handler ended with:

```go
if a.opts.ClientProvider != nil {
    if !isTerminalRunStatus(st.Status) && st.Status != RunStatusDeleted {
        a.scheduleReconcileReminder(ctx)   // Dapr: detached
    }
    return &OnMergeCandidateResultResp{...}, nil
}
...
if shouldReconcile {
    _, _ = a.Reconcile(ctx, &ReconcileReq{Reason: "merge_result"})   // direct mode: inline
}
```

The Dapr branch was already detached, but the `ClientProvider == nil` branch reconciled
*synchronously inside the notification turn*: `Reconcile` calls `MergeController.EnqueueCandidate`
(≈L1600) and can then call `MergeController.GetMergeState` (≈L1605). FR-001 and
`contracts/merge-notification.md` consumer obligation 1 forbid **any** `MergeActor` method call
while a notification is in flight and contain **no direct-mode exception**, so the inline reconcile
is a contract violation even though direct mode has no Dapr turn lock to deadlock on. A
deadlock-mechanism argument ("no turn lock, therefore harmless") is not a valid exemption.

### 7.2 Accepted boundary

* The post-notification reconcile is now **always** deferred through
  `scheduleReconcileReminder` → `ReminderScheduler.EnsureReconcileReminder`, for every
  configuration. The reminder is still registered even when the run is about to finish, because
  terminal-status finalization happens *inside* `Reconcile`.
* The **independent** reconcile-time `GetMergeState` (≈L1605, reached when a synchronous
  `EnqueueCandidate` returns a deduplicated `COMPLETED` ticket) is preserved unchanged — it runs on
  its own actor invocation, not nested inside a delivery turn.
* `TestRunActor_MergeNotificationDefersEveryMergeActorCall` seeds ready enqueue work plus an
  instrumented `MergeController` and asserts `enqueueCallCount()`/`getStateCallCount()` are
  unchanged across `OnMergeCandidateResult`, then pumps the reconcile reminder and asserts both
  grow and the run still converges.
* Direct-mode tests no longer observe the reconcile inline; the harness helper
  `pumpReconcile(t)` plays the reminder tick explicitly, which is exactly what the Dapr runtime
  does for the registered reminder.
