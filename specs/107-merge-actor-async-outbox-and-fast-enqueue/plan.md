# Implementation Plan: MergeActor Async Outbox and Fast Intake

## 1. Constitution Check

| Gate | Status | Evidence |
| --- | --- | --- |
| Spec-first (§3) | PASS | `spec.md`, this plan, `research.md`, `data-model.md`, `contracts/`, `tasks.md` authored before production edits. |
| Anti-monolith (§2) | PASS | Single package `internal/actor/merge`, three files, one concern: intake/outbox decoupling. |
| TDD Red→Green (§4) | PASS | New tests written first; failure captured in `tasks.md`; implementation follows. |
| Tier 1 zero external deps | PASS | Tests use `relay.NewInMemoryBus` + in-memory state manager only. |
| No `golden` re-implementation | PASS | Untouched. |
| Write boundary | PASS | Only `internal/actor/merge/{types,actor,merge_test}.go` + this spec dir. |

## 2. Technical Context

- Language: Go 1.27, Dapr Actors (`actor.ServerImplBaseCtx`).
- New dependency surface: none. `internal/actor/relay` already exists (slice 106) and imports only
  `internal/protocol`, so `merge -> relay` introduces no import cycle.
- Existing protocol primitives consumed: `OutboxEnvelope`, `AckOutboxReq/Resp`,
  `AckOutboxResp`, `WakeEnvelope`, `BoundaryMergeToRun`, `OutboxPendingAck`,
  `LookupOutboxTransition`.

## 3. File Map

| File | Change |
| --- | --- |
| `internal/actor/merge/types.go` | Add `Options.RelayPublisher`, `TryDispatchReq/Resp`, `mergeOutboxMessageID`, `buildMergeOutboxEnvelope`. |
| `internal/actor/merge/actor.go` | Add `relayPublisher`, `isAsyncMode`, `wakeTryDispatchAsync`, `deliverPendingMergeAcks`, `AckOutbox`, `TryDispatch`; async branches in all four intake paths; epoch guard in `flushPendingAcks`; suppress `RegisterManagedBranch` in async mode. |
| `internal/actor/merge/merge_test.go` | Add async rig + 4 required tests (append only). |

## 4. Dual-Mode Compatibility Matrix

| Behaviour | Legacy (`clientProvider == nil && relayPublisher == nil`) | Async (`relayPublisher != nil` or `clientProvider != nil`) |
| --- | --- | --- |
| `EnqueueCandidate` | persist + `tryDispatchNext` (unchanged) | persist + wake; `BranchPreRegistered` required |
| `ReportCandidateResult` | `flushPendingAcks` + `tryDispatchNext` | head publish + wake |
| `CancelByRun` | `tryDispatchNext` | head publish + wake when cancelled in-flight & queue non-empty |
| `OnWorkerDead` | `tryDispatchNext` | persist requeue + wake |
| `ReminderCall(ack)` | `flushPendingAcks` loop | one head publish |
| `RegisterManagedBranch` | called when key absent | never called from dispatch |
| SHA refresh | success + non-blank | success + non-blank + same `MergeEpoch` |

## 5. Risk Register

| Risk | Mitigation |
| --- | --- |
| Legacy regression | `isAsyncMode` gate on every branch; full existing suite re-run. |
| Ack reminder storm | `scheduleAckRetry` registered before publish; reminder performs one head publish. |
| Duplicate/partial ack | Clearing is by exact deterministic `MessageID`, not `RequestID` alone. |
| Cross-epoch SHA contamination | `MergeEpoch == LatestTargetEpoch` fence in both async and legacy paths. |
| Publisher failure | Publish errors are ignored (best effort); the 5 s ack reminder re-publishes the head. |
| Lost wake | `wakeTryDispatchAsync` always registers the slot retry reminder as a fallback. |
