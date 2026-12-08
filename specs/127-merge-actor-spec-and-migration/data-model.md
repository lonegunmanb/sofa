# Data model: slice 127

## 1. Persisted envelope

One key per actor: `actorrt.KeyActorEnvelope` = `sofa:actor:envelope`.

```go
actorrt.PersistedEnvelope[mergeCtrl, persistedMergeState]{
    Control: mergeCtrl,            // replay-visible, derived, never authoritative
    Domain:  persistedMergeState,  // authoritative ticket ledger
    Outbox:  []protocol.OutboxEnvelope,
}
```

`Outbox` is the **authoritative** acknowledgement store. The domain blob's
`PendingAcks` field is `json:"-"`: `saveStateLocked` renders `Outbox` from the
pending notices (`mergeDurableOutboxRows`) and `loadStateLocked` rehydrates them
back (`mergeNoticesFromOutbox`).

`mergeCtrl` is a **derived projection**: `mergeCtrlFromState` recomputes it from
the domain blob on every save, so control and domain can never disagree. The
model and the generated state machine only ever look at `Control`; the domain
blob is opaque to them.

## 2. `mergeCtrl` (control)

| Field | JSON | Kind | Meaning |
| --- | --- | --- | --- |
| `Queue` | `queue` | `Seq<ID>` (`tla:"kind=Seq, elem=IDs"`) | queued request ids, head first |
| `InFlight` | `in_flight` | `Scalar` | dispatched request id, or the `"none"` sentinel |
| `InFlightClaim` | `in_flight_claim` | `Scalar` | committed claim key, or `"none"` |
| `LatestEpoch` | `latest_epoch` | `Scalar` | merge epoch that produced the current tip |
| `PendingReleases` | `pending_releases` | `Seq<ID>` | claim keys owed a registry release |
| `OutboxLen` | `outbox_len` | `Scalar` | number of durable acknowledgement rows |
| `OutboxHead` | `outbox_head` | `Scalar` | `merge-to-run:<requestID>` of the next row, or `"none"` |

Sentinels are used instead of nullable fields so the projection is a total
function (`mergeNoTicket = "none"`).

## 3. `persistedMergeState` (domain, unchanged shape)

`RepoURL`, `TargetBranch`, `LatestTargetSHA`, `LatestTargetEpoch`,
`InFlight *CandidateTicket`, `Queue []CandidateTicket`,
`History []CandidateTicket`, `RegisteredMergeBranches map[string]bool`,
`PendingAcks []MergeCandidateNotification` (`json:"-"`, in-memory projection of
`Outbox`), `PendingReleaseKeys []string`.

The JSON shape is unchanged except for `pending_acks`; only its **location**
moved one level down, under `domain`, inside the envelope.

## 3b. `Outbox` rows

`protocol.OutboxEnvelope` per pending notice: `MessageID`
`merge-to-run:<requestID>` (or a `run|merge|epoch|source|epoch` composite when the
request id is blank), `Boundary` = `BoundaryMergeToRun`, `TargetActorType`
`RunActor`, `TargetMethod` `OnMergeCandidateResult`, `Payload` = the notice JSON,
`CreatedAt` = `notice.OccurredAt`. Order is delivery order; index 0 is the head.

## 4. Pure domain value types (`internal/actor/merge/domain`)

| Type | Fields | Purpose |
| --- | --- | --- |
| `TicketKey` | `RunID`, `MergeNodeAddr`, `MergeEpoch`, `SourceNodeAddr`, `SourceEpoch` | candidate identity, comparable |
| `CancelFilter` | `RunID`, `MergeNodeAddr`, `SourceNodeAddr` | empty field = wildcard |

Functions: `NormalizeKey`, `TicketKey.Matches`, `CancelFilter.Matches`,
`ClaimKey`, `NextClaimKey`, `LatestStamp`, `AdvanceLatestTarget`.

### Invariants

- **I-1 (claim determinism)** `NextClaimKey(a, r, n) == ClaimKey(a, r, n+1)` for
  every `n`, and is stable for fixed inputs.
- **I-2 (no rewind)** `AdvanceLatestTarget(epoch, sha, _, candidate)` with a
  blank/whitespace `candidate` returns `(epoch, sha)` unchanged.
- **I-3 (stamp scoping)** `LatestStamp` returns `stamped=true` only when
  `succeeded && noticeEpoch == latestEpoch && trim(latestSHA) != ""`.
- **I-4 (trim symmetry)** `NormalizeKey` is idempotent and `Matches` is
  reflexively true after normalization.
- **I-5 (no clock/entropy)** the domain package imports only `fmt` and `strings`
  (hookspurity HP001–HP005 clean).
- **I-6 (single ack source, fail-closed)** a persisted domain blob never
  contains `pending_acks`; the acknowledgement queue exists only in `Outbox`, and
  every outbox row must rehydrate into a merge notification. An empty payload, a
  foreign boundary or an undecodable payload raises `ErrCorruptMergeOutbox` from
  `loadStateLocked`; the row is never dropped and never rewritten over. A nil or
  empty outbox is valid.
- **I-7 (durable immutability)** a durable row is never tip-stamped; only the
  delivered copy is (`buildMergeOutboxEnvelope` stamps, `mergeDurableOutboxRow`
  does not).
