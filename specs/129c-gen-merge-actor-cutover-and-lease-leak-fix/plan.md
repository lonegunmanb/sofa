# Plan: Slice 129c — `MergeActor` production cutover + durable lease compensation

**Spec**: [`spec.md`](./spec.md)
**Blueprint**: `docs/stage9/129c-gen-merge-actor-cutover-and-lease-leak-fix.md`
**Design**: `docs/stage9/model-driven-actor-codegen-design.md`

## 1. Strategy

Keep the legacy package and replace only the *program*, never the *protocol*:

1. `contracts/actors/merge_spec.go` stops being a `//sofa:compose_only` model and becomes the single
   source of truth for `MergeActor`, still consuming the frozen `internal/actor/merge` DTOs so no
   downstream package changes a type.
2. `cmd/sofa-spec-gen` compiles that spec into `internal/actor/gen/merge` (Go) and
   `verification/tla/generated/Merge.{tla,cfg}` (TLA+).
3. Hand-written code in `internal/actor/gen/merge` is limited to what a pure state machine cannot own:
   the out-of-lock staging table, the Dapr boundary adapters and the DTO facades.
4. Three hosts are re-pointed at `genmerge.NewMergeActor` at five call sites; the legacy package and its
   own suites stay byte-identical.

## 2. Architecture

### 2.1 Controller projection (`MergeCtrl`)

`Queue`, `TicketClaims`, `DispatchPhase`, `InFlight`, `InFlightClaim`, `LatestEpoch`,
`PendingReleases`, `TicketRuns`. `PendingReleases` is the compensation backlog: a claim key reaches it on
every post-claim failure, and only `SweepReleases` removes it after the registry confirms the release.

### 2.2 Three single-cut actions

| Action | Guard | Sole cut point |
| --- | --- | --- |
| `OnTryDispatch` | `IDLE && InFlight == none && SeqLen(Queue) > 0` | `eff.ClaimSlot(pinned claimKey)` |
| `OnLaunchClaimed` | `CLAIMED && InFlight != none && InFlightClaim != none` | `eff.LaunchWorker(ticketID, claimKey)` |
| `OnSweepReleases` | `SetLen(PendingReleases) > 0` | `eff.ReleaseClaim(peeked claimKey)` |

Every `ClaimSaturated`/`ClaimGranted` that loses its ticket, every `LaunchRejected`/`NoDispatcher`, and
every settle/cancel/dead-worker path does `SetAdd(&ctrl.PendingReleases, claimKey)` + arms
`merge-claim-release-retry` (and `WakeSelf("SweepReleases")` where the spec allows a follow-up wake).
That is the structural replacement for the six `_ = ReleaseSlot(...)` calls in
`internal/actor/merge/actor.go` (`1113`, `1119`, `1124`, `1143`, `1149`, `1191`).

### 2.3 Zero-cut fast actions

`AdmitTicket`, `ReportOutcome`, `CancelTicket`, `WorkerDeadTicket`, `GetMergeState` validate through the
domain and return `error`, never `s.Require`, so their messages survive to the RPC caller.

### 2.4 Purity boundary (`HP001`–`HP005`)

`internal/actor/gen/merge/domain` holds pure data plus pure transition functions (`Clone()`, no `sync`,
no mutable receiver fields). Everything impure — resolved env, granted `*registry.ClaimSlotResp`, prep
fault messages — lives in `effects.go`'s concurrent staging table and is handed to the domain as values
inside `a.turnMu`.

### 2.5 Dapr runtime bridges

`SetStateManager` binds `daprhost.NewActorStateManager` whenever a `ClientProvider` is present;
`ReminderCall` routes `merge-ack-retry` → `flushOutbox`, `merge-claim-release-retry` →
`DispatchReminder` (+ unregister when the backlog is empty), `merge-slot-retry` → `DispatchReminder`
**and** `LaunchClaimed(ctx, nil)` so a crash parked in `CLAIMED` self-heals; `TransformOutgoing`
refreshes `LatestTargetSHA` for the same merge epoch; `Fallback.DeliverOutbox` delivers
`OnMergeCandidateFinished` synchronously when no `RelayPublisher` is configured.

## 3. Red → Green → Refactor sequence

1. **Red.** Write `internal/actor/gen/merge/merge_test.go` against the intended facade (enqueue,
   dispatch, launch, settle, cancel, dead-worker, restart, outbox ack, six rollback paths) before the
   adapter exists, and confirm it fails for the missing-behaviour reason.
2. **Green.** Implement `domain/`, `effects.go`, `logic.go`, `actor.go` and the generated pair until the
   suite passes, regenerating only through `cmd/sofa-spec-gen`.
3. **Refactor.** Remove debug scaffolding, keep generated files byte-identical to a fresh render, and
   pin the two generator/runtime defects the suite exposed with dedicated regression tests:
   * `internal/actorrt/envelope_regression_test.go` — a `json:"payload"`-without-`omitempty`
     `OutboxEnvelope` round-trips a nil payload as the literal `null`, defeating `len(Payload) == 0`;
     `LoadEnvelope` normalises it. Same file pins `LoadEnvelopeSeeded` never overwriting durable state.
   * `internal/specgen/gen_go_slice129c_test.go` — a `SingleFlight` facade must tolerate a guard
     rejection on a *re-driven* iteration (a committed turn whose follow-up wake re-enters a now-stale
     guard) while still propagating a first-pass rejection.

## 4. File inventory

| Op | Path |
| --- | --- |
| Modify | `contracts/actors/merge_spec.go` |
| Modify | `internal/specgen/{gen_go.go,gen_tla.go,ir.go,parser.go}` |
| Modify | `internal/actorrt/runtime.go`, `internal/actorrt/runtime_test.go` |
| Create | `internal/actorrt/envelope_regression_test.go` |
| Create | `internal/specgen/gen_go_slice129c_test.go`, `internal/specgen/testdata/tlaseqops/` |
| Generate | `internal/actor/gen/merge/{domain_iface.gen.go,merge_actor.gen.go}` |
| Create | `internal/actor/gen/merge/{domain/state.go,domain/logic.go,domain/support.go,effects.go,logic.go,actor.go,types.go}` |
| Create | `internal/actor/gen/merge/{merge_test.go,merge_integration_test.go,formal_tlc_test.go}` |
| Modify | `internal/cli/server_cmd.go`, `internal/server/server_integration_test.go`, `internal/actor/run/run_integration_test.go` |
| Generate | `verification/tla/generated/{Merge.tla,Merge.cfg,MergeRegistryCluster.tla,MergeRegistryCluster.cfg,proofs.lock.json}` |

## 5. Verification matrix

| Gate | Command |
| --- | --- |
| codegen + anti-drift | `go run ./cmd/sofa-spec-gen --spec contracts/actors/merge_spec.go --go-out internal/actor/gen/merge` |
| formal ledger | `bash scripts/verify-tla.sh --update-lock` (containerised TLC) |
| purity | `go run ./cmd/hookspurity ./internal/actor/gen/merge/...` |
| unit (Tier 1) | `go test -race ./internal/actor/gen/merge/... ./internal/actor/merge/...` |
| cross-package | `go test ./internal/actor/run/... ./internal/server/...` |
| with-model tracing | `go test -tags with_tla ./internal/actor/gen/merge/...` |
| repo gate | `go vet ./...`, `go test ./... -count=1`, `go run ./scripts/check-go-quality.go` |
| formal | `go test -tags formal ./internal/actor/gen/merge/...` |

## 6. Risks and mitigations

* **Model blow-up.** Three independent single-flight program counters multiply the reachable state space
  (measured: >2.9M distinct states for `Merge.tla`). Mitigation: the TLA bounds (`MaxQueue`, `MaxEpoch`,
  `MaxLatestEpoch`, `MaxFaults`) stay at the spec's minimums, and the formal test gets a 30-minute budget
  instead of the registry model's 10.
* **Reminder storms.** `merge-slot-retry` and `merge-claim-release-retry` are only armed on the error
  paths and cancelled once their condition clears, so a healthy actor arms neither.
* **Legacy divergence.** `internal/actor/merge` is untouched, so a behavioural regression in the new
  package cannot be masked by a shared edit.
