# Implementation Plan: Stage 14 Slice 236

## Old-Path Parity Table
| Existing behavior / contract | Source of truth | Preserved by |
| --- | --- | --- |
| Slice 235 pure domain functions & signatures | `nib/session/gen/turngate/domain/*.go` | Wired unchanged from `service.go`; no domain API edits |
| Specgen memory backend contract | `nib/specgen/gen_go.go` (`runtime=memory`) | `turn_gate_spec.go` uses supported DSL only; generated files untouched |
| TLA generator SingleFlight semantics | `nib/specgen/gen_tla.go` | Two independent SingleFlight actions each with exactly one Effects call |
| Incremental TLA proof ledger | `scripts/verify-tla.sh`, `verification/tla/generated/proofs.lock.json` | Run `--update-lock` without `--force`; existing 9 models SKIP |
| `nib/tlcrunner` formal test API | `nib/tlcrunner/*.go` | `formal_turn_gate_test.go` uses only `nib/tlcrunner` |
| Zero `"sofa_*"` coupling & hookspurity | Stage 14 iron rules 4/7 | Spec and service use generic manifest types only |
| Existing generated package exports | `nib/session/gen/turngate` | New package files only; generated names from specgen |
| Existing actorspec/actorrt marker helpers | `nib/actorspec/markers.go`, `nib/actorrt/envelope.go` | Added `MapTrueCount` as an additive helper; existing markers unchanged |
| Existing TLA/Go marker lowering | `nib/specgen/gen_tla.go`, `nib/specgen/gen_go.go` | Added `MapTrueCount` lowering (TLA bounded `Cardinality`, Go `actorrt.MapTrueCount`); existing lowering unchanged |

## Design
1. Create `nib/contracts/turngate/turn_gate_spec.go` with `//sofa:actor name=TurnGate type=TurnGateActor package=turngate domain_type=TurnGateDomain runtime=memory`, bounded model sets (`//tla:model_set`, `//tla:bound`), control struct `TurnGateCtrl`, request/response DTOs, outcome enum, `TurnGateDomain`/`TurnGateEffects` interfaces, nine `//sofa:rpc` actions, and invariant/liveness predicates.
2. Regenerate via `go run ./cmd/sofa-spec-gen --spec nib/contracts/turngate/turn_gate_spec.go --go-out nib/session/gen/turngate` producing `domain_iface.gen.go` and `turn_gate_machine.gen.go`.
3. Implement `nib/session/gen/turngate/service.go` (`TurnGateLogic`) matching generated `TurnGateDomainLogic`, delegating to slice 235 `domain` functions (`LookupTool`, `EvaluateReadOnlyPolicy`, `EvaluateReadOnlyEscalation`, `CorrelateObservation`, `ReclaimOrphansAfterFlushAck`, `CanReclaimOrphan`, `HostToolBarrierPolicyFor`, `DeliverPendingAdvisory`, `HandoffDenialReason`, etc.).
4. Add `machine_test.go` covering concurrency, blocked Flush observations, orphan reclaim, and adversarial cases.
5. Run `bash scripts/verify-tla.sh --update-lock`; verify second run SKIP and drift rejection.
6. Add `nib/specgen/formal_turn_gate_test.go` (`//go:build formal`) negative mutations with `nib/tlcrunner`.

## QC Rework
- QC-001: `TurnGateCtrl.Accounted` tracks per-call in-flight ownership; `OnObservePost` decrements only on first terminal transition for that call; `Inv_InFlightAccounting` checks aggregate consistency; duplicate post tests cover two parallel calls.
- QC-002: `ObservePreOutcome` drives the generated `OnObservePre` transition/response; service evaluates read-only policy/escalation and rollback clears held reservation/quota exactly once.
- QC-003: `OnTurnResult` now requires `len(PendingHostTools) == 0` so turn-end observations cannot disable an armed `READY_TO_EXEC` handoff execution. `Live_OrphanReclaimAndHandoffProgress` asserts handoff preemption from enabled `READY_TO_EXEC` queued/drained state without host-phase or pending-queue trigger-negation escape (only allowing new in-flight non-host arrival), plus per-slot orphan reclamation. Formal negative controls prove TLC rejects both suppressed handoff preemption and suppressed orphan reclamation.

## Constraints
- Specgen/runtime helper extensions are additive (`MapTrueCount`); all blueprint files and required tests are created/updated. No hand-editing `*.gen.go` or `verification/tla/generated/TurnGate.*`.
- Every SingleFlight action contains exactly one Effects call and `s.SingleFlight()` is first.
- No `++` statements; no bound identifiers inside `s.Require` ([SPEC007]); exhaustive `actorspec.Eval` switches without default.
