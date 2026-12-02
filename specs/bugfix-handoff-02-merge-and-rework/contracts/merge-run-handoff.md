# Contract: Merge Actor to Run Actor Handoff

## Scope

This contract covers only `MergeActor` candidate notices and enqueue responses consumed by `RunActor`, plus `AdvanceForRework` epoch fencing. Ordinary node events and worker delivery retries are excluded.

## Acknowledgement

`RunMergeNotifier.OnMergeCandidateResult` returns a merge-owned `MergeAckResult` or a transport error.

Classification:

| Receiver result | Sender verdict |
| --- | --- |
| `Accepted == true` | `protocol.AckAccepted` |
| duplicate/idempotent success | `protocol.AckDuplicateNoOp` |
| `IgnoredStale`, `NOT_FOUND`, or Run status `DELETED` | `protocol.AckStaleOrDeleted` |
| transport/RPC error, timeout, or unknown non-settling result | `protocol.AckRetryableError` |

The verdict is always resolved through:

```go
protocol.LookupOutboxTransition(
    protocol.BoundaryMergeToRun,
    protocol.OutboxPendingAck,
    verdict,
)
```

## Merge Tracking

All enqueue responses and notifications are mapped to a `protocol.MergeEvent` and resolved through:

```go
protocol.LookupMergeTransition(currentState, event, sameEpoch)
```

The actor may not directly invent a next merge state.

## Ticket Status Mapping

| Ticket/result status | Event |
| --- | --- |
| `PENDING`, `IN_FLIGHT` | `MergeEvTicketActive` |
| `COMPLETED`, runtime succeeded | `MergeEvTicketCompleted` |
| `REWORK_REQUIRED`, runtime rework-source | `MergeEvTicketReworkRequired` |
| `FAILED` | `MergeEvTicketFailed` |
| `CANCELLED` | `MergeEvTicketCancelled` |
| RPC error | `MergeEvEnqueueRPCFailed` |

## Rework Advancement

The first accepted conflict notice:

1. Sets `State = REWORK_ADVANCING`.
2. Sets `TargetSourceEpoch = SourceEpoch + 1`.
3. Increments `ReworkCounts[source]` exactly once, unless quota is exceeded.
4. Persists the target base pair and reason.
5. Does not make the source dispatchable.

After persistence, `AdvanceForRework` is called with:

```go
&node.AdvanceForReworkReq{
    BaseSHA:       targetSHA,
    BasedSource:   targetSource,
    Reason:        reason,
    ExpectedEpoch: targetEpoch,
}
```

Only a successful response at or beyond `TargetSourceEpoch` may consume `MergeEvSourceEpochAdvanced`, clear the track, update the source to `PENDING`, and allow redispatch.

## Timeouts and Relays

- Every outbound node, merge, and advancement call receives `protocol.NewStepContext(_, 30*time.Second)`.
- Dapr mode registers `merge-ack-retry` with `DueTime = 10ms`, `Period = 5s` after persisting a notice.
- Dapr mode registers the Run reconcile reminder with `DueTime = 10ms` after persisting a merge notification.
- In-memory mode synchronously drains pending notices once with a 30-second step context.
