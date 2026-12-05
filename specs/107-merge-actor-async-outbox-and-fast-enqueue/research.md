# Research: MergeActor Async Outbox and Fast Intake

## 1. How `RelayBus` settles the sender

`relay.InMemoryBus` accepts an `OutboxEnvelope` from a sending actor and delivers it on a worker
goroutine (`RelayBus.dispatchOutbox`). It never runs inside the sender's turn. After the target
returns, `DefaultClassifyVerdict` maps the response to a `protocol.AckVerdict`; the frozen table
`LookupOutboxTransition(MERGE_TO_RUN, PENDING_ACK, verdict)` decides whether the sender may clear
the item. When `ClearOutboxItem` is true the bus invokes the sender's `AckOutbox` method with the
original `MessageID` and the verdict (`settleOutbox` → `ClearOutboxItem` ⇒ `AckOutbox`). The
sender therefore never needs to know which target handler ran and never blocks on it.

A retryable verdict leaves the item in place and the sender's durable `merge-ack-retry` reminder
re-publishes the same head. Because `AckOutbox` is invoked with the deterministic `MessageID`,
at-least-once redelivery is idempotent.

## 2. Why `PendingAcks` must stay head-of-line ordered

`RunActor` consumes merge outcomes as an ordered stream: a rework/success for ticket *n* moves the
merge node's tracked epoch forward, and delivering ticket *n+1* first can make the node observe a
target tip that has not yet been acknowledged. Keeping one durable FIFO and publishing **only**
`PendingAcks[0]` preserves the same ordering guarantee the legacy synchronous loop had, while
removing the loop from the turn. `AckOutbox` therefore clears the head (or a harmless duplicate)
and immediately relays the *new* head; it never walks the queue.

## 3. Why `LatestTargetSHA` must not cross `MergeEpoch`

`state.LatestTargetEpoch` records which merge generation produced `state.LatestTargetSHA`. A late
`PendingAcks` row from `MergeEpoch=1` that is still unacknowledged while the node has been reset to
`MergeEpoch=2` must not be stamped with the epoch-2 tip: `RunActor` would then believe the
*old* candidate integrated the *new* generation's commit. The refresh is therefore guarded by:

```go
notice.Result.Status == runner.MergeStatusSucceeded &&
strings.TrimSpace(latestTargetSHA) != "" &&
notice.MergeEpoch == latestTargetEpoch
```

The legacy `flushPendingAcks` path previously stamped the tip unconditionally; slice 107 applies
the same epoch fence there too, so both modes agree.

## 4. How existing tests construct the actor

`newTestMergeActor` / `newTestMergeActorWithStore` call `merge.NewMergeActor(merge.Options{...})`
with `ConfigResolver`, `SlotManager`, `WorkerDispatcher`, `RunNotifier`, `ReminderScheduler`,
`SlotRetryInterval`, optional `BlobStore` — and crucially **no `ClientProvider` and no
`RelayPublisher`**. `NewMergeActor` only synthesizes Dapr boundary implementations when
`ClientProvider != nil`, so `a.relayPublisher == nil && a.clientProvider == nil` holds for every
legacy test. `isAsyncMode()` consequently returns false and every intake path keeps the historical
synchronous behaviour unchanged.

## 5. Turn-lock fidelity in unit tests

`relay.NewTurnLockedInvoker` serializes per `(actorType, actorID)` and is non-reentrant. Routing
both `MergeActor` intake calls and `RelayBus` deliveries through the same locked invoker reproduces
the Dapr turn lock: if `ReportCandidateResult` synchronously delivered the outbox (the old bug),
the bus worker would block on the merge turn and the `RunActor` stub could never complete. With the
async outbox the intake call returns and releases the turn before the bus delivers, so a `RunActor`
handler that calls `MergeActor.GetState` succeeds.

## 6. Failure signatures recorded during TDD

The RED run is captured in `tasks.md`; the new async tests reference symbols
(`Options.RelayPublisher`, `TryDispatchReq`, `TryDispatchResp`, `AckOutbox`, `TryDispatch`) that do
not exist before implementation, and the intake-latency assertions observe the inline
`tryDispatchNext` blocking on the 300 ms slot manager.
