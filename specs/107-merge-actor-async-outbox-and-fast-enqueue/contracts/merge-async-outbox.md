# Contract: merge → run async outbox and fast intake

Slice 107 only changes *how* `MergeActor` hands a candidate result to `RunActor`. Wire
shapes of the existing `EnqueueCandidate`, `ReportCandidateResult`, `CancelByRun`,
`OnWorkerDead` and `ReminderCall` methods are unchanged apart from the documented
pre-registration gate and return-immediately semantics.

## 1. `protocol.AckOutbox` (invoked on `MergeActor`)

Request: `protocol.AckOutboxReq{ MessageID, Verdict }`
Response: `protocol.AckOutboxResp{ Cleared, Empty }`

Rules:

1. `req == nil` ⇒ error (`merge: ack outbox request is nil`).
2. `directive := protocol.LookupOutboxTransition(protocol.BoundaryMergeToRun, protocol.OutboxPendingAck, req.Verdict)`.
   * `!directive.ClearOutboxItem` (e.g. `retryable`) ⇒ leave the durable row untouched, emit **no**
     publish, but honour `directive.EnsureRetryTimer` by calling `scheduleAckRetry` so a consumed
     reminder can never strand the head; return `{Cleared:false, Empty:<len(PendingAcks)==0>}`.
3. On clear: reload state under the actor lock and remove the entry whose
   `mergeOutboxMessageID(notice) == req.MessageID`. Matching is **exact MessageID** — never
   `RequestID` alone, because several tickets of the same run share a `RunID` prefix and the
   message id embeds epoch/source identity.
4. Persist only when something changed (`saveStateLocked`).
5. `Empty = len(state.PendingAcks) == 0`.
6. Empty ⇒ unregister `DefaultAckRetryReminderName`; non-empty and changed ⇒ re-publish the new
   head via `deliverPendingMergeAcks` (never a loop, one head publish).
7. Always return `{Cleared: changed, Empty: empty}`.

Verdict → directive table (source of truth: `internal/protocol/table.go`):

| Verdict | `ClearOutboxItem` | `EnsureRetryTimer` | MergeActor action |
|---|---|---|---|
| `accepted` | true | false | remove head, relay next or unregister |
| `duplicate` | true | false | remove head (idempotent replay), relay next |
| `stale` | true | false | remove head (target already advanced, superseded) |
| `retryable` | false | true | keep head, `scheduleAckRetry` only (no clear, no publish) |

## 2. `merge.TryDispatch`

Request: `merge.TryDispatchReq{}` (empty; tolerates empty body)
Response: `merge.TryDispatchResp{ Dispatched bool }`

Semantics: `TryDispatch` is a wake target only. It runs `tryDispatchNext(ctx,false)` inside the
actor turn and reports `Dispatched:true` meaning "dispatch attempt performed". It is never used
by the sender turn, so a slow `SlotManager.ClaimSlot` only delays the wake turn.

Wake envelope:

```go
protocol.WakeEnvelope{
    TargetActorType: merge.ActorType,
    TargetActorID:   a.effectiveActorID(),
    TargetMethod:    "TryDispatch",
    Reason:          reason, // "enqueue" | "candidate_done" | "worker_dead" | "cancel_by_run"
}
```

`wakeTryDispatchAsync` also calls `scheduleSlotRetryWake(ctx)` so a lost wake still retries.

## 3. `protocol.OutboxEnvelope` mapping (`BoundaryMergeToRun`)

| Field | Value |
|---|---|
| `Boundary` | `protocol.BoundaryMergeToRun` |
| `SenderActorType` | `merge.ActorType` (`"MergeActor"`) |
| `SenderActorID` | `a.effectiveActorID()` |
| `TargetActorType` | `"RunActor"` |
| `TargetActorID` | `notice.RunID` |
| `TargetMethod` | `"OnMergeCandidateResult"` |
| `MessageID` | `mergeOutboxMessageID(notice)` |
| `Payload` | `json.Marshal(notice)` |
| `CreatedAt` | `notice.OccurredAt` |

`MessageID` determinism: `"merge-to-run:" + notice.RequestID` when the request id is present,
otherwise `"merge-to-run:" + RunID|MergeNodeAddr|MergeEpoch|SourceNodeAddr|SourceEpoch`.
Stable across re-publishes of the same durable row and distinct across tickets.

## 4. SHA refresh fence

`buildMergeOutboxEnvelope` (and the legacy `flushPendingAcks` sync path) rewrite
`notice.Result.LatestTargetSHA` only when all hold:

1. `notice.Result.Status == runner.MergeStatusSucceeded`;
2. `strings.TrimSpace(latestTargetSHA) != ""`;
3. `notice.MergeEpoch == latestTargetEpoch`.

Condition 3 prevents an epoch-1 head from being stamped with an epoch-2 tip after a merge-node
restart.

## 5. Intake guarantees (`isAsyncMode()` true)

| Entry | Must return without | Must do |
|---|---|---|
| `EnqueueCandidate` | `tryDispatchNext`, slot claim | persist `PENDING`, publish wake `enqueue` |
| `ReportCandidateResult` | `tryDispatchNext` | persist, publish outbox head, wake `candidate_done` when queued |
| `CancelByRun` | `tryDispatchNext` | release slots, publish ack head, wake `cancel_by_run` when queue remains |
| `OnWorkerDead` | `tryDispatchNext` | requeue head, publish wake `worker_dead` |
| `ReminderCall(ack)` | repeated inline delivery | `relayPublisher != nil` ⇒ exactly one head publish; otherwise (`clientProvider`-only shipped config or pure legacy) ⇒ one `flushPendingAcks` pass in this fresh reminder turn, which is out-of-turn with respect to the sender and therefore restores delivery without reviving the reverse under-turn RPC |

`EnqueueCandidate` additionally requires `req.BranchPreRegistered`; otherwise it returns an
error wrapping `merge.ErrInvalidTarget` and mutates no state.

No async path may invoke `RegisterManagedBranch` on `RunActor`.
