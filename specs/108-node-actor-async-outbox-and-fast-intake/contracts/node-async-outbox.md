# Contract: `NodeActor` outbox relay and fast intake

Write scope: `internal/actor/node/{types.go,actor.go,node_test.go}`. Boundary: `protocol.BoundaryNodeToRun`.

## 1. `NodeOutboxMessageID` (deterministic identity)

```go
NodeOutboxMessageID(ev) = ev.RunID | "|" | ev.NodeAddr | "|" | itoa(ev.Epoch) | "|" |
                          ( "TRAP|"  + trim(ev.TrapAnswer.CardID)   when ev.TrapAnswer != nil
                          | "STATE|" + ev.Status                     otherwise )
```

- Pure function of persisted fields; identical events always produce identical IDs.
- Distinct trap cards in one epoch produce distinct IDs; the same card re-answered produces the same
  ID (producers replace in place rather than appending a duplicate).

## 2. Outbox mutation rules

| Producer event | Behaviour |
| --- | --- |
| `TrapAnswer != nil`, same `(Epoch, CardID)` pending | replace that entry in place |
| `TrapAnswer != nil`, no such pending | append at the tail |
| `TrapAnswer == nil`, same `(Epoch, Status)` trap-less pending | replace in place |
| `TrapAnswer == nil`, epoch has a trap-less terminal pending, new event intermediate | drop the new plain event (unchanged legacy rule) |
| `TrapAnswer == nil`, terminal | insert where a same-epoch trap-less intermediate entry was, replacing it; **every trap entry is copied through untouched** |
| Epoch prune (`event.Epoch < epoch`) | prune only trap-less intermediate entries |

## 3. `AckOutbox` contract

```go
func (a *NodeActor) AckOutbox(ctx context.Context, req *protocol.AckOutboxReq) (*protocol.AckOutboxResp, error)
```

Preconditions: none; `req == nil` returns `(nil, error)`.

Algorithm

1. `directive := protocol.LookupOutboxTransition(BoundaryNodeToRun, OutboxPendingAck, req.Verdict)`.
2. If `!directive.ClearOutboxItem` → `{Cleared: false, Empty: current outbox emptiness}` and no write.
3. Otherwise, under `a.mu`: reload state, `changed := removePendingEventAckByID(&state, req.MessageID)`,
   `saveStateLocked` only when `changed`, capture `empty := len(state.PendingEventAcks) == 0`.
4. If `empty && directive.UnregisterTimer` → unregister `node-ack-retry`.
5. Else if `changed && !empty && relayPublisher != nil` → `publishPendingNodeEventsAsync` (relay the
   next head).
6. Return `{Cleared: changed, Empty: empty}`.

Guarantees

- Removal is by exact message ID. A duplicate/replayed `AckOutbox` for an already-cleared ID is a
  no-op (`Cleared: false`) and can never remove a later entry, including a `TrapAnswer`.
- A retryable verdict (`EnsureRetryTimer`) clears nothing and lets the reminder re-publish the head.

## 4. Head-of-line publish

```go
func (a *NodeActor) publishPendingNodeEventsAsync(ctx context.Context)
```

1. Under `a.mu`: load the state.
   - **Load error** → unlock and return **without touching the reminder**. A failed read says
     nothing about the durable outbox, and this reminder is the only thing that republishes a
     pending head in async mode; disarming it strands the row (QC-001).
   - **Successful read, `PendingEventAcks` empty** → unlock, `unregisterEventAckReminder(ctx)`,
     return. Only a confirmed-empty outbox may retire the retry.
2. Clone `head := PendingEventAcks[0]`, unlock.
3. `ensureEventAckReminder(ctx, protocol.DefaultOutboxRetryPeriod)` (5 s fallback cadence).
4. Publish:

```go
protocol.OutboxEnvelope{
    MessageID:       NodeOutboxMessageID(head),
    Boundary:        protocol.BoundaryNodeToRun,
    SenderActorType: ActorType,
    SenderActorID:   a.effectiveActorID() or EncodeNodeActorID(head.RunID, head.NodeAddr),
    TargetActorType: "RunActor",
    TargetActorID:   head.RunID,
    TargetMethod:    "OnNodeEvent",
    Payload:         json.Marshal(head),
    CreatedAt:       head.OccurredAt,
}
```

5. Return immediately; publish errors are ignored (the reminder owns retry).

## 5. `TryDispatch` contract

```go
func (a *NodeActor) TryDispatch(ctx context.Context, _ *TryDispatchReq) (*TryDispatchResp, error)
```

Precondition (checked under `a.mu`): `state.Status == StatusQueuedSlot && !state.ManualPaused && state.Dispatch != nil`.
The current epoch is captured under the same lock.

- Eligible → `dispatchCurrentEpoch(ctx, targetEpoch, true)`; return `{Dispatched: true}` plus its error.
- Not eligible → `{Dispatched: false}, nil`; no state mutation, no worker call.

## 6. Wake paths (async mode only, `relayPublisher != nil`)

| Entry | Persisted state | Side effects before returning | Response |
| --- | --- | --- | --- |
| `StartOrResume` | `QUEUED_SLOT`, dispatch merged, epoch possibly bumped | `deliverPendingNodeEvents`, slot-retry reminder, `PublishWake("TryDispatch","start_or_resume")` | `{Accepted:true, Epoch, Status: QUEUED_SLOT}` |
| `OnWorkerDead` | epoch++, lease cleared, `QUEUED_SLOT` + `QUEUED_SLOT` event | `deliverPendingNodeEvents`, reminder, `PublishWake(..., "worker_dead")` | `{Handled:true, Epoch:newEpoch, Status: QUEUED_SLOT}, nil` |
| `SubmitDecision` (auto-resume) | epoch++, lease cleared, `QUEUED_SLOT` + answered card event | `deliverPendingNodeEvents`, reminder, `PublishWake(..., "submit_decision")` | `{Accepted:true, Card, Epoch:newEpoch, Status: QUEUED_SLOT, AutoResumed:true}` |
| `EnqueueInterjection` (wake) | `QUEUED_SLOT` via `prepareHumanWakeLocked` | `deliverPendingNodeEvents`, reminder, `PublishWake(..., "interjection_wake")` | unchanged response |

Manual-pause guard: `StartOrResume` still returns `StatusPaused` and wakes nothing. `OnWorkerDead`
with a non-matching lease still returns `Handled: false`.

## 7. FIFO invariants

| # | Invariant | Falsified by |
| --- | --- | --- |
| F1 | Delivery order equals `PendingEventAcks` order (index 0 first) | any target receiving entry *i+1* before *i* |
| F2 | Every ack clears exactly the entry with the acked `MessageID` | a duplicate ack removing a different row |
| F3 | No entry is lost while acknowledged-unconsumed | a plain event absorbing an unacked trap |
| F4 | A trap entry never mutates shape under later status upserts | status upsert replacing a trap row |
| F5 | Outbox empty ⇒ ack reminder unregistered | reminder left armed with an empty outbox |
| F6 | Outbox non-empty after a clear ⇒ head re-published immediately | next head waiting a full 5 s retry |
| F7 | A failed state read never unregisters the ack reminder | reminder disarmed while `PendingEventAcks` is still durable |
