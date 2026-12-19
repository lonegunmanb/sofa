# Feature Specification: TurnGate Single-Spec Dual SingleFlight Formal Model & TLC Verification

## Overview
Slice 236 authors `nib/contracts/turngate/turn_gate_spec.go` as the single source of truth for the TurnGate in-memory state machine (`runtime=memory`) and its TLA+ model. The spec models the full turn lifecycle and a dual independent single-cut SingleFlight host-tool pipeline (`OnAdmitHostTool` -> `OnFlushHostBarrier` -> `OnRunHostTool`), generates `nib/session/gen/turngate/{domain_iface.gen.go,turn_gate_machine.gen.go}` with `cmd/sofa-spec-gen`, wires slice 235 pure domain functions through `service.go`, and proves five properties with containerized TLC through incremental `proofs.lock.json`.

## Functional Requirements
- FR-1: The spec is zero-`"sofa_*"` coupled; host barrier policy derives only from manifest `requires_non_host_drain` / `HostToolSpec`.
- FR-2: Observation actions: `OnObservePre` (dual-channel HOOK/PERMISSION merge + strict Deny flip; the domain policy outcome drives the generated response/transition), `OnObserveStreamStart`, `OnObserveStreamComplete`, `OnObservePost` (per-call `Accounted` map so duplicate posts cannot decrement another call's in-flight count), `OnObserveModelStep` (`ctrl.ModelStepSeq = ctrl.ModelStepSeq + 1`, bound `MaxModelStepSeq = 2`), `OnTurnResult` (requires an empty `PendingHostTools` queue so a turn-end observation cannot abort a queued host-tool pipeline).
- FR-3: Host tool pipeline:
  - `OnAdmitHostTool`: non-blocking FIFO enqueue into `PendingHostTools`; head without drain need wakes `RunHostTool`; head needing drain sets `HostPhase="NEED_FLUSH"` and wakes `FlushHostBarrier`.
  - `OnFlushHostBarrier`: independent `SingleFlight` whose only Effects call is `eff.Flush()`; after ack reclaim only four-condition `ABANDONED_PRE_EXEC` orphans (`Approved && ExpectsStreamStart && !StreamStarted && ApprovedStep < ModelStepSeq`), clearing matching `Accounted` entries and recomputing `InFlightNonHost` via `MapTrueCount`; reject head with `"other tool calls are still in flight"` when real non-host in-flight remains, otherwise set `HostPhase="READY_TO_EXEC"` and wake `RunHostTool`.
  - `OnRunHostTool`: independent `SingleFlight` whose only Effects call is `eff.ExecuteHostTool(...)`; pops head and sets handoff preempt flag when `handoff_checkpoint_ready && active_non_host == 0`; wakes next queued item.
- FR-4: Six TLC properties are generated and checked: `Inv_NoReservationStealing`, `Inv_DualObserverMonotonicDeny`, `Inv_AtMostOnceQuotaCharge`, `Inv_HostToolCausalBarrier`, `Inv_InFlightAccounting`, `Live_OrphanReclaimAndHandoffProgress` (handoff preemption from enabled `READY_TO_EXEC` queued/drained state without host-phase or pending-queue escape, allowing only new in-flight non-host arrival, plus per-slot orphan reclamation without IDLE/phase escape).
- FR-5: Generated Go compiles and a production `service.go` implements generated `TurnGateDomainLogic` over slice 235 `domain` pure functions, including read-only policy denial and at-most-once escalation rollback of reservations/quota.
- FR-6: `machine_test.go` verifies concurrent `OnAdmitHostTool` queueing without loss, observations returning while `eff.Flush()` is blocked, four-condition orphan reclaim, duplicate post across two parallel calls leaving the other call's in-flight count/barrier intact, read-only WRITE denial, and ALLOW-to-DENY escalation rollback applied exactly once.
- FR-7: `nib/specgen/formal_turn_gate_test.go` (`//go:build formal`, uses `nib/tlcrunner` only) proves negative controls (skip Flush / cross-arg reservation stealing / duplicate quota charge as invariant violations, and suppression of handoff preemption / orphan slot reclamation as temporal-property violations) yield TLC counterexamples.
- FR-8: `verification/tla/generated/TurnGate.tla`, `.cfg`, and incremental `proofs.lock.json` are generated via `scripts/verify-tla.sh --update-lock` (no `--force`).

## Non-Functional Requirements
- Zero `[NIB001]`/`[NIB002]`/`hookspurity` violations; `funlen <= 80`, `gocognit <= 30`.
- Generated files are never hand-edited.
- Re-running `scripts/verify-tla.sh` hits the `artifact_sha256` cache and SKIPs TurnGate; drift without lock update fails `--check-lock`.

## Acceptance Criteria
1. Concurrent host tool admits + concurrent Pre/Post during blocked Flush return promptly, both host tools execute in order.
2. Incremental lock verification: first `--update-lock` proves TurnGate; second check-lock SKIPs; drift check fails.
3. All quality gates green: hookspurity, nibboundary, race tests, golangci-lint, check-go-quality.
