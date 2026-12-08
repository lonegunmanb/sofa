# Feature Spec: M1 `MergeActor` spec extraction and state migration (slice 127)

**Status**: partially delivered — the pure domain extraction and the
`actorrt.PersistedEnvelope` migration shipped; the *generated* replacement of
`MergeActor` is blocked by proven `internal/specgen` limits (see
`research.md` §3 and `summary.md`).

## 1. Goal

Migrate the hand-written `MergeActor` (2 067-line state machine) onto the
model-driven pipeline frozen by slices `122`–`126`:

1. a `contracts/actors/merge_spec.go` spec with a `ClaimKey`-tracking control
   state and a `WakeSelf` anti-starvation wake predicate;
2. a pure `internal/actor/merge/domain` package that passes `hookspurity`;
3. a generated `internal/actor/merge` state machine with **zero public API
   break**;
4. a `Merge.tla` model recorded in `verification/tla/generated/proofs.lock.json`.

## 2. Non-negotiable compatibility surface (FR-001 … FR-010)

The following must keep its exact name, signature and observable behavior. Every
item is pinned by `internal/actor/merge/merge_test.go`.

| Item | Kind | Status |
| --- | --- | --- |
| `ActorType`, `EffectiveTargetBranch`, `MergeActorID` | const/helper | preserved |
| `ClassifyMergeAck`, `DefaultSlotRetryInterval` | helper/const | preserved |
| `DefaultSlotRetryReminderName`, `DefaultAckRetryReminderName`, `DefaultClaimReleaseRetryReminderName` | const | preserved |
| `Options`, `NewMergeActor(opts Options) *MergeActor` | constructor | preserved |
| `Type`, `SetStateManager` | method | preserved |
| `EnqueueCandidate(ctx, *EnqueueCandidateReq) (*EnqueueCandidateResp, error)` | RPC | preserved |
| `ReportCandidateResult(ctx, *daemon.MergeOutcomeReport) (*ReportCandidateResultResp, error)` | RPC | preserved |
| `CancelByRun(ctx, *CancelByRunReq) (*CancelByRunResp, error)` | RPC | preserved |
| `OnWorkerDead(ctx, *registry.WorkerDeadNotification) (*OnWorkerDeadResp, error)` | RPC (exact name) | preserved |
| `ReminderCall(name string, _, _, _ string)` | handwritten dapr hook, **not** an RPC | preserved |
| `TryDispatch(ctx, *TryDispatchReq) (*TryDispatchResp, error)` | reentrant RPC | preserved |
| `AckOutbox`, `GetState` | RPC | preserved |

## 3. Behavioral requirements

- **FR-011 Deterministic claim keys.** A dispatch attempt's registry lease key is
  `merge/<actorID>/<requestID>/a<attempt+1>`, computable *before* the registry
  answers, so a saturated or cancelled claim is always releasable
  (`domain.ClaimKey` / `domain.NextClaimKey`, `mergePendingLeaseKey`).
- **FR-012 WakeSelf anti-starvation.** A coalesced wake whose `SingleFlight`
  found an in-flight ticket must not swallow a non-empty queue
  (`needsWake`, `mergeCtrl.InFlight`, control.go).
- **FR-013 Single persisted envelope with an authoritative outbox.** Control
  projection, domain blob and the durable acknowledgement rows ship in one
  `actorrt.PersistedEnvelope` under `actorrt.KeyActorEnvelope`
  (`sofa:actor:envelope`); a snapshot can never tear across them.
  `PersistedEnvelope.Outbox` is the **only** persisted acknowledgement store:
  `saveStateLocked` derives the rows from the pending notices
  (`mergeDurableOutboxRows`, which never stamps the target tip so a durable row
  stays byte-identical) and clears them from the domain blob, while
  `loadStateLocked` rehydrates the in-memory queue from `env.Outbox`
  (`mergeNoticesFromOutbox`). Enqueue, delivery, acknowledgement, retry and
  reload therefore all read/write the envelope field. The domain blob's
  `PendingAcks` field is `json:"-"`. The legacy `merge_actor_v1` key is retired
  (no dual-read) and a domain blob that still carries `pending_acks` is ignored.
  Rehydration is **fail-closed**: an empty payload, a non-merge boundary, or an
  undecodable payload is an `ErrCorruptMergeOutbox` error from
  `loadStateLocked`, not a silent skip, so no caller can save a truncated outbox
  over the corrupt row; the retry timer stays armed so the failure keeps being
  reported. An empty outbox is normal idle state, not corruption.
- **FR-014 Same-epoch tip stamping.** A redelivered notice is re-stamped with the
  authoritative tip only for a successful result of the epoch that produced it
  (`domain.LatestStamp`), which keeps the issue-16 contract intact.
- **FR-015 Dedup identity.** `(run, merge addr, merge epoch, source addr, source
  epoch)` decides enqueue dedup, trimmed symmetrically
  (`domain.NormalizeKey` + `TicketKey.Matches`).
- **FR-016 Cancel wildcards.** `CancelByRun` always pins the run and treats the
  two node addresses as optional wildcards (`domain.CancelFilter`).

## 4. Acceptance

```bash
go run ./cmd/hookspurity ./internal/actor/merge/domain
go run ./scripts/check-go-quality.go
go test ./internal/actor/merge/... -count=1
```

All three pass. Success criteria SC-001…SC-005 (public API byte-identical, 24
legacy behaviors green, domain package hookspurity-clean, outbox rows round-trip
and settle through the envelope, and the domain blob carries no acknowledgements)
are met; SC-004
(generated state machine + `Merge.tla` verified by TLC) is **not** met and is
blocked, see `research.md` §3.
