# Data Model: MergeActor Async Outbox and Fast Intake

## 1. `Options` additions

```go
type Options struct {
    // ... existing fields unchanged ...
    // RelayPublisher, when non-nil, enables async outbox delivery and fast intake.
    RelayPublisher relay.Publisher
}
```

`relay.Publisher` exposes `PublishOutbox(ctx, protocol.OutboxEnvelope) error` and
`PublishWake(ctx, protocol.WakeEnvelope) error`. `nil` keeps legacy mode; it is never synthesized
inside `NewMergeActor` (slice 112 wires the Dapr bus).

## 2. New wire types

```go
// TryDispatchReq is the empty request of the wake-driven dispatch turn.
type TryDispatchReq struct{}

// TryDispatchResp reports that the dispatch turn ran.
type TryDispatchResp struct {
    Dispatched bool `json:"dispatched"`
}
```

`WakeEnvelope{TargetActorType: ActorType, TargetActorID: <id>, TargetMethod: "TryDispatch",
Reason: <reason>}` is the only wake shape used.

## 3. `mergeOutboxMessageID` determinism

```go
func mergeOutboxMessageID(notice MergeCandidateNotification) string
// => "merge-to-run:" + notice.RequestID
```

Properties required by the contract:

- **Stable across re-publishes** of the same durable `PendingAcks` row (the row's `RequestID` is
  created once when the ticket is enqueued and never changes).
- **Distinct per ticket** — two tickets never share a `RequestID`, so their acknowledgements can
  never clear one another.
- Independent of `OccurredAt`, `LatestTargetSHA`, and payload contents, so an epoch-fenced
  republish of the same head settles the same durable row.

Fallback: when `RequestID` is blank (malformed row), the identifier is derived from
`RunID|MergeNodeAddr|MergeEpoch|SourceNodeAddr|SourceEpoch`, which is still deterministic.

## 4. `buildMergeOutboxEnvelope` mapping

| `OutboxEnvelope` field | Value |
| --- | --- |
| `MessageID` | `mergeOutboxMessageID(notice)` |
| `Boundary` | `protocol.BoundaryMergeToRun` |
| `SenderActorType` | `ActorType` (`"MergeActor"`) |
| `SenderActorID` | actor ID |
| `TargetActorType` | `"RunActor"` |
| `TargetActorID` | `notice.RunID` |
| `TargetMethod` | `"OnMergeCandidateResult"` |
| `Payload` | `json.Marshal(notice)` after the epoch-fenced SHA refresh |
| `CreatedAt` | `notice.OccurredAt` |

The input `notice` is a value copy; the durable `PendingAcks[0]` row is never mutated.

## 5. `persistedMergeState` fields touched

| Field | Read | Written | Notes |
| --- | --- | --- | --- |
| `PendingAcks` | head read, full removal by `MessageID` | `AckOutbox` removal | Ordered FIFO; only the head is published. |
| `LatestTargetSHA` | envelope refresh + legacy stamp | `ReportCandidateResult` (existing logic) | Authoritative tip. |
| `LatestTargetEpoch` | epoch fence | `ReportCandidateResult` | Generation of the tip. |
| `Queue` / `InFlight` / `History` | dispatch decisions | intake paths (existing logic) | Unchanged semantics. |
| `RegisteredMergeBranches` | dispatch decision | `EnqueueCandidate` when pre-registered | Ledger key is still recorded, but async dispatch never calls the registration RPC. |
