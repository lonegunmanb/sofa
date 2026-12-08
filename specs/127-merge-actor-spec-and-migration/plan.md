# Plan: slice 127

## 1. Delivery decision

The blueprint's `merge_spec.go` is **not expressible** by the shipped
`internal/specgen` backends. Probe evidence (`research.md` §3) shows hard
generator errors for helper calls, effect-result locals and mutation responses.
Replacing `MergeActor` with generated code would therefore require a new
slice-sized specgen extension *first*.

Slice 127 is consequently delivered as the two increments that are independent of
that gap and that the eventual generation depends on anyway:

1. **P1 — pure domain extraction** (`internal/actor/merge/domain`), wired into the
   four decision sites that the generated state machine would have owned.
2. **P2 — envelope migration** onto `actorrt.PersistedEnvelope`, with the derived
   `mergeCtrl` control projection that the spec will need verbatim.

Plus a small, fully tested specgen capability the spec needs:
`//sofa:actor ... constructor=manual`, so a spec can coexist with a hand-written
constructor (`NewMergeActor(opts Options)`) instead of clashing with it.

## 2. P1 — domain extraction

- `domain.TicketKey` / `NormalizeKey` / `Matches` replace the inline
  `runID && mergeAddr && …` comparison in `findActiveOrTerminalTicket`.
- `domain.CancelFilter.Matches` replaces `matchesCancelFilter`'s three-branch body
  (identical semantics, wildcard on both addresses, run always pinned).
- `domain.NextClaimKey` replaces the `fmt.Sprintf("merge/%s/%s/a%d", …)` in
  `mergePendingLeaseKey` — the key is now computed before the claim, which is what
  makes a never-granted lease releasable.
- `domain.AdvanceLatestTarget` / `domain.LatestStamp` replace the two inline tip
  writes and the redelivery stamping guard.

All helpers take/return plain values; the actor keeps its Dapr-facing tickets.
No `merge` import exists in `domain`, so no cycle and no behaviour change.

## 3. P2 — envelope migration

- `mergeEnvelopeKey = actorrt.KeyActorEnvelope`; the legacy `merge_actor_v1` key
  and the field-flattened layout are dropped (no dual read — the slice ships in a
  single release, per FR-013).
- `saveStateLocked` builds `PersistedEnvelope{Control: mergeCtrlFromState(state),
  Domain: domainBlob, Outbox: mergeDurableOutboxRows(...)}` where `domainBlob` has
  `PendingAcks` cleared; `loadStateLocked` reads `env.Domain`, rehydrates
  `PendingAcks` from `env.Outbox` via `mergeNoticesFromOutbox`, and still applies
  `ensureDefaults()` so a cold start behaves exactly as before.
- `mergeDurableOutboxRow` is the non-stamping renderer used for persistence, so a
  durable row stays byte-identical while `buildMergeOutboxEnvelope` keeps stamping
  the delivered copy (issue #16).
- Rehydration is fail-closed: `mergeNoticesFromOutbox` returns
  `([]MergeCandidateNotification, error)` and reports `ErrCorruptMergeOutbox` for
  an empty payload, a foreign boundary, or an undecodable payload.
  `loadStateLocked` propagates it, so no `Set`/`Save` happens on that path and the
  corrupt row survives; the delivery/flush retry paths re-arm the ack retry timer
  so the failure keeps being surfaced instead of parking the outbox.
- `mergeCtrl` carries `Queue`, `InFlight`, `InFlightClaim`, `LatestEpoch`,
  `PendingReleases`, `OutboxLen`, `OutboxHead` with the shipped `tla:"kind=Seq, elem=IDs"` / `Scalar`
  syntax, `Clone()`, and the `needsWake` anti-starvation predicate.
- Tests: `seedPersistedMergeState` now stages `{"domain": …}` and
  `loadPersistedMergeStateMap` unwraps it; the server integration diagnostic reads
  `actorrt.KeyActorEnvelope`.

## 4. P3 — specgen `constructor=manual`

`internal/specgen` previously always emitted `New<T>(actorID, cfg, logic, fx)`,
colliding with the frozen `NewMergeActor(opts Options)`. The parser now accepts
`constructor=manual` (default `""` = automatic) and fails closed with
`specgen: //sofa:actor constructor=%s is unsupported (only constructor=manual is
accepted)` for anything else. `renderConstructor` keeps the `Type()` accessor and
the wrappers and emits no `New<T>`.

## 5. Verification

Tier 1 only: `go test ./internal/actor/merge/... -count=1`,
`go test ./internal/specgen/... -count=1`, `go run ./cmd/hookspurity
./internal/actor/merge/domain`, `go vet ./...`, `go run
./scripts/check-go-quality.go`. No TLC run: no model is emitted for `Merge` yet,
so `verification/tla/generated/proofs.lock.json` is intentionally unchanged.

## 6. Rollback

The two increments are independent of each other and of any caller: revert P2 to
restore the flat key (no data migration is involved because the slice ships
atomically), revert P1 by inlining the four predicates. Neither changes a public
signature.
