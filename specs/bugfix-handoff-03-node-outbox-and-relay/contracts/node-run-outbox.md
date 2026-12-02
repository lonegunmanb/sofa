# Contract: NodeActor to RunActor Outbox

## Scope

This contract defines delivery from NodeActor to RunActor only. WorkerDaemon to NodeActor delivery is outside this slice.

## Notifier Contract

```go
NotifyNodeEvent(ctx context.Context, event NodeEventNotification) AckVerdict
```

The implementation returns:

- `AckAccepted` when `OnNodeEventResp.Accepted` is true and no duplicate marker is available.
- `AckDuplicateNoOp` when the response explicitly represents duplicate no-op behavior.
- `AckStaleOrDeleted` when the event is fenced or the Run is absent/deleted.
- `AckRetryableError` when invocation, decoding, or transport fails.

The Dapr adapter must accept both an `OnNodeEventResp` payload and a payload with error metadata sufficient to identify `NOT_FOUND` or `DELETED`.

## NodeActor Send Behavior

1. Persist the generated node event in `PendingEventAcks` before attempting delivery.
2. Deduplicate by `(Epoch, Status)` and preserve order.
3. In Dapr mode, register `node-ack-retry` with due time `10ms` and period `5s`, then return.
4. In direct mode, create one `protocol.NewStepContext(ctx, 30s)` and attempt to flush the queue.
5. For each attempt, classify the verdict and look up `BoundaryNodeToRun` in `OutboxPendingAck`.
6. On a settling verdict, remove the acknowledged entry, persist, and unregister the reminder if the queue is empty.
7. On a retryable verdict, leave state unchanged and ensure the reminder.
8. Stop flushing after the first retryable verdict to preserve ordering.

## Reminder Contract

`NodeActor.ReminderCall("node-ack-retry", ...)`:

- Loads and persists the outbox through normal actor state.
- Uses a new independent 30-second step context per outbound hop.
- Flushes pending events in order until the queue is empty or a retryable verdict is returned.

`NodeActor.ReminderCall("node-slot-retry", ...)`:

- Retains existing queued-slot behavior.

## RunActor Event Handling Contract

For a received node event:

1. Load Run state and resolve the node record.
2. Reject stale epochs and missing nodes/runs without mutation.
3. Detect whether `(notice.Epoch, notice.Status)` was already acknowledged.
4. For the first event, apply existing successful, waiting-human, failed, and fallback transitions exactly once and persist the watermark.
5. For duplicate successful/human/failed events, return accepted without downstream resets.
6. For duplicate fallback events, do not increment `FallbackCounts`; if the guarded source advancement remains incomplete, call `AdvanceForRework` with `ExpectedEpoch`.
7. In Dapr mode, if reconciliation is required, persist first, call `EnsureReconcileReminder` with due time `10ms` and the configured reconcile period, then return acknowledgement.
8. In direct mode, execute required controller work with independent 30-second step contexts and then reconcile.

## Responses

```json
{"accepted": true, "run_status": "RUNNING"}
```

```json
{"accepted": false, "stale_epoch": true, "run_status": "RUNNING"}
```

```json
{"accepted": false, "error_code": "NOT_FOUND", "error_message": "run not found"}
```

## Invariants

- Duplicate notification delivery never increases fallback counts more than once per event.
- Duplicate notification delivery never repeats downstream reset or merge cancellation.
- A persisted pending event is never removed on retryable failure.
- An empty outbox leaves no active acknowledgement retry reminder.
- An active Run reminder is scheduled only after the Run state that necessitates reconciliation is persisted.
