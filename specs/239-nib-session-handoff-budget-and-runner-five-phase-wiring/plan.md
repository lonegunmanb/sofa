# Slice 239 — Implementation Plan

## Architecture

- `nib/session/gates_read_budget.go` stays the single owner of read-budget settlement,
  pending-advisory delivery, and handoff-drain preemption decisions. Helpers funnel
  multi-channel completions through one guarded settlement path and one rollback path.
- `nib/session/runner.go` prepares gates before opening sessions, then a shared post-open
  binding step applies `runtime.Capabilities` (`BuiltinTools`, `ProtocolVersion`),
  `HostToolNamespace`, and the session `Flush` method into the `GateController`. All five
  phases (Work, QC, Arbitrator, Work Negotiation, QC Negotiation) share one emitter
  event-forwarding helper so `MODEL_STEP_STARTED`, `TOOL_EXECUTION_START`, and
  `TOOL_EXECUTION_COMPLETE` reach `ObserveSessionEvent` in real time.
- QC and Arbitrator phases pass `ReadOnlyExecMode: domain.ReadOnlyExecAllow`.

## Old-Path Parity Table

| Existing behavior | Production caller | New owner | Parity test |
| --- | --- | --- | --- |
| `SetCapabilities` applied only `SupportsPostToolContext` / `DenyFeedbackMode` in Work phase | `nib/session/runner.go:openWorkPhaseSession` | `GateController.SetCapabilities` + post-open session binding applies caps, builtin manifest, protocol version, host namespace, flush hook | `TestRunner_FivePhaseTurnGateWiring` |
| QC phase gates had `PermissionMode: readOnlyPermissionMode`, no `ReadOnlyExecMode`, no event observation | `nib/session/runner.go:prepareQCPhase` / `openQCPhaseSession` | `ReadOnlyExecMode: domain.ReadOnlyExecAllow` + shared emitter observing stream/model events | `TestQCPhase_ReadOnlyExecAllowAllowsGoTestDeniesWriteAndUnknown` |
| Arbitrator phase gates same gap | `nib/session/runner.go:prepareArbitratorPhase` / `openArbitratorPhaseSession` | same allow exec mode + shared emitter | `TestRunner_FivePhaseTurnGateWiring` |
| Work/QC Negotiation phases had no capabilities/flush/event wiring | `nib/session/runner.go:prepareWorkNegotiation` / `prepareQCNegotiation` / `openNegotiationSession` | post-open binding + shared emitter | `TestRunner_FivePhaseTurnGateWiring` |
| Pending advisory consumed on PreToolUse allow when inline mode active and harness does not support PostToolUse context | `nib/session/gates_read_budget.go:consumePendingForAllowLocked` | Preserve `pendingAdvisoryContext` until next host tool output or single PreToolUse deny | `TestGateController_PendingAdvisoryPreservedWithoutPostToolContext` |
| PERMISSION escalation deny in duplicate PreTool path rolled back quota only for keyed duplicate | `nib/session/gates.go:duplicatePreToolOutputLocked` | Unified escalation deny helper rolls back reserved quota exactly once and removes correlated slot | `TestGateController_DualChannelSingleChargeAndEscalationRollback` |
| `HANDOFF_DRAINING` checkpoint-ready deny text | `nib/session/gates.go:handoffCheckpointReadyDenyReason` | Explicit "checkpoint saved; finish response now to switch context" message; preempt emitted immediately when drained after Flush | `TestContextHandoff_Issue97IncidentAFlushReclaimImmediatePreempt` |
| Legacy v1 session behavior (`ProtocolVersion < 2`, no builtin manifest, nil Flush hook) | `nib/session/turn_gate_adapter.go:newTurnGateAdapter` | Unchanged | existing v1 budget tests |
| Missing/differing native-ID HOOK READ -> PERMISSION WRITE escalation | `nib/session/gates.go:PreToolUse` + `nib/session/gates_read_budget.go:preToolExistingSlot` | `turnGateAdapter.escalationExistingSlotLocked` unique cross-channel category-agnostic subject match (ambiguity fail-closed), merge in `addPreToolSlot` preserving admitted category, single rollback via `removeSlotForPreToolDeny` even on the last quota ticket | `TestGateController_AnonymousPermissionEscalationRollback`, `TestGateController_AnonymousPermissionEscalationAmbiguityFailsClosed`, `TestGateController_AllowedEscalationMergesAdmission` |
| Anonymous stream completion before definitive PostToolUse left slot active and workspace/read settlement skipped | `nib/session/turn_gate_adapter.go:completeTool` | `completedSubjectSlotLocked` resolves unique completed subject for definitive PostToolUse, settling workspace/read budget once in either channel order; duplicate/late events no-op | `TestGateController_AnonymousStreamCompletionSettlement` |

## Compatibility Notes

- No public REST/gRPC/NDJSON/HCL schema changes.
- `SetCapabilities` keeps its existing signature and behavior; new session binding is additive.
- `GateControllerConfig.ReadOnlyExecMode` remains optional; v1 fallback stays `ReadOnlyExecAllow`.
- Existing `handoffCheckpointReadyDenyReason` constant references are updated to the clarified text.
- Missing-ID escalation correlation stays fail-closed: only a single cross-channel candidate with the same canonical tool family and primary subject is merged; distinct known native IDs or multiple candidates never steal an admission.
- Anonymous stream completion retains the slot until a definitive PostToolUse (or Flush/preempt reclaim) settles it exactly once; with explicit native IDs the existing event-fallback settlement path remains unchanged.

## Verification

- `go test -race -count=1 ./nib/session/... ./internal/worker/runner/...`
- `go run ./cmd/nibboundary ./nib/...`
- `go run ./cmd/hookspurity ./nib/...`
- `go run ./scripts/check-go-quality.go`
