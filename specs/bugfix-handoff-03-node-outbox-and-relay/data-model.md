# Data Model: Node-to-Run Outbox and Relay Recovery

## PendingEventAcks

**Location**: `internal/actor/node/actor.go`, `persistedNodeState.PendingEventAcks`

**Type**: Ordered list of `NodeEventNotification`

**Persistence**: `json:"pending_event_acks,omitempty"`

**Rules**:

- Order is insertion order across epoch groups.
- The pair `(Epoch, Status)` is unique.
- A newer terminal status for an epoch replaces any unsent `QUEUED_SLOT` or `RUNNING` event for that epoch.
- Repeating the same `(Epoch, Status)` updates the stored payload in place without duplicating it.
- When `CurrentEpoch` advances, unsent intermediate events from epochs below the new current epoch are removed.
- An empty list requires no `node-ack-retry` reminder.
- A non-empty list requires a periodic five-second retry reminder.

## NodeEventNotification

**Type**: Existing `internal/actor/node.NodeEventNotification`

**Fields Used for Identity**: `Epoch`, `Status`

**Durability Requirements**: The full notification payload, including outcome, decision card, error, and occurrence time, is persisted while awaiting acknowledgement.

## Acknowledgement Verdict

**Type**: `protocol.AckVerdict`

**Mapping**:

- Transport/adapter error: `AckRetryableError`
- `OnNodeEventResp.Accepted == true`: `AckAccepted`; duplicate response is classified as `AckDuplicateNoOp` when distinguishable
- `OnNodeEventResp.StaleEpoch == true`: `AckStaleOrDeleted`
- `OnNodeEventResp.ErrorCode == "NOT_FOUND"`: `AckStaleOrDeleted`
- `OnNodeEventResp.RunStatus == "DELETED"`: `AckStaleOrDeleted`

## LastAckedEventEpoch

**Location**: `internal/actor/run.nodeStateRecord.LastAckedEventEpoch`

**Type**: `uint64`

**Persistence**: `json:"last_acked_event_epoch,omitempty"`

**Rules**:

- Stores the epoch of the most recently accounted terminal or fallback node event.
- Zero means no event has been accounted for in a legacy or newly created record.
- A duplicate is recognized together with `LastAckedEventStatus`.

## LastAckedEventStatus

**Location**: `internal/actor/run.nodeStateRecord.LastAckedEventStatus`

**Type**: `node.NodeStatus`

**Persistence**: `json:"last_acked_event_status,omitempty"`

**Rules**:

- Identifies the status already accounted for at `LastAckedEventEpoch`.
- Supported duplicate-sensitive statuses include `SUCCEEDED`, `WAITING_HUMAN`, `FAILED`, and `FALLBACK_TRIGGERED`.

## FallbackAdvancing

**Location**: `internal/actor/run.nodeStateRecord.FallbackAdvancing`

**Type**: Persisted fallback advancement record

**Persistence**: `json:"fallback_advancing,omitempty"`

**Rules**:

- Records the fallback name, source epoch, target canonical node, and expected target epoch while source advancement is in progress.
- Persists pending `ResetNodeAddrs` and `CancelMerges` actions so Dapr relay mode can defer all downstream controller calls to a later Reconcile turn.
- Duplicate fallback events may only reattempt advancement for this record.
- Completed reset/cancel actions are cleared before a possibly retryable advancement so a later reminder does not repeat the cascade.
- The record is cleared after advancement is confirmed.
- It never authorizes a second fallback count increment or a second downstream reset cascade.

## Node Event Watermark Transition

| Current condition | Incoming event | Side effects | Response |
| --- | --- | --- | --- |
| No matching watermark | First terminal/human/fallback event | Apply normal transitions once; persist watermark | `Accepted: true` |
| Matching epoch/status | Exact duplicate | No count increment or cascade repeat; optional guarded advancement retry | `Accepted: true` |
| Matching epoch/FALLBACK_TRIGGERED | Duplicate fallback | Reattempt only incomplete idempotent advancement | `Accepted: true` |
| Older epoch | Stale event | No mutation | `Accepted: false, StaleEpoch: true` |
| Run deleted | Any event | No mutation | `Accepted: false, ErrorCode: NOT_FOUND` or status `DELETED` |
