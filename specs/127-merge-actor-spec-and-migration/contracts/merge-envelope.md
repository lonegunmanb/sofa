# Contract: `MergeActor` persistence envelope

One state key, one document:

```go
actorrt.PersistedEnvelope[mergeCtrl, persistedMergeState] // at actorrt.KeyActorEnvelope
```

| Part | Type | Authority |
| --- | --- | --- |
| `Control` | `mergeCtrl` | derived, replay-visible projection; never authoritative |
| `Domain` | `persistedMergeState` | authoritative ticket ledger; **never** carries acknowledgements |
| `Outbox` | `[]protocol.OutboxEnvelope` | **authoritative** durable acknowledgement queue |

## Guarantees

1. **Atomicity.** `saveStateLocked` stages `Control`, `Domain` and `Outbox` in a
   single `Set`+`Save`. No code path writes one part without the others, so a
   snapshot can never tear.
2. **Single ack source.** `persistedMergeState.PendingAcks` is `json:"-"`.
   `loadStateLocked` fills it from `Outbox` (`mergeNoticesFromOutbox`) and
   `saveStateLocked` clears it before persisting. A domain blob that still
   carries `pending_acks` is ignored, so there is no dual-read ambiguity.
3. **Total, stable identity.** Each row's `MessageID` is
   `merge-to-run:<requestID>`, or `merge-to-run:<run>|<merge>|<epoch>|<source>|<epoch>`
   when the request id is blank. Same notice ⇒ same id ⇒ an acknowledgement can
   only ever clear its own row.
4. **Boundary shape.** `Boundary = BoundaryMergeToRun`,
   `TargetActorType = "RunActor"`, `TargetMethod = "OnMergeCandidateResult"`,
   `Payload` = notice JSON, `CreatedAt = notice.OccurredAt`.
5. **Order is delivery order.** Index 0 is the head the relay publishes next; a
   settled head unblocks the next row (`AckOutbox` re-delivers, the reminder path
   loops).
6. **Durable immutability.** Persisted rows are rendered by
   `mergeDurableOutboxRow`, which never stamps the target tip. Only the delivered
   copy is refreshed (`buildMergeOutboxEnvelope`), so redundancy never rewrites
   the row and issue #16's verbatim-tip contract holds.
7. **No resurrect.** Acknowledgement clears by `MessageID`; enqueue dedup keeps
   `RequestID` uniqueness, so a replayed notice after settlement cannot re-add a
   row.
8. **Fail-closed rehydration.** Every row must decode into a merge
   notification. An empty payload, a foreign `Boundary`, or an undecodable
   payload yields `ErrCorruptMergeOutbox` from `loadStateLocked`; the load path
   never writes, so the corrupt row survives byte-identically, and the
   delivery/flush retry paths keep the ack retry timer armed so the failure is
   surfaced on every turn. A nil or empty outbox is valid idle state.
9. **Control mirroring.** `mergeCtrl.OutboxLen` / `OutboxHead` describe the same
   rows, letting the model reason about owed acknowledgements without reading the
   domain blob.
