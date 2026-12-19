# Slice 238 Plan

## Architecture

- `nib/session/turn_gate_adapter.go` owns a `turngate.TurnGateActor` built from
  `turngate.NewTurnGateActor(turnrt.Config{...}, logic, fx)` with
  `logic = turngate.NewTurnGateLogicWithConfig(domain.TurnGateDomain{...})`.
- Effects implementation calls `FlushHook(ctx)` when a drain barrier is requested
  and executes the head host tool handler for queued host tools.
- `GateController` keeps only serialized domain/session state (quota, read budget,
  checkpoints, interjections, handoff) and delegates slot accounting, correlation,
  graded read-only policy and drain barriers to the adapter.
- `GateControllerConfig` gains:
  - `BuiltinTools []runtime.BuiltinToolSpec`
  - `ReadOnlyExecMode domain.ReadOnlyExecMode` (graded: `deny` default, `allow`,
    `pure_read_only`; also accepts string-like types)
  - `FlushHook runtime.FlushFunc`

## Old-Path Parity Table

| Existing behavior / field | Production caller | New owner | Parity test |
| --- | --- | --- | --- |
| `PreToolUse` admission, duplicate/round/handoff/checkpoint/pause gates | `nib/session/runner.go` session config | `gates.go` front gates + `turn_gate_adapter.go` slot | existing `gates_test.go` + `TestSlice238NonBarrierHostToolKeepsFrontGates` |
| `PostToolUse` / `PostToolUseContext` release + read budget settlement | `nib/session/runner.go`, `gates_read_budget.go` | `turn_gate_adapter.go` `OnObservePost` + existing settlement | existing `issue74_reconcile_test.go`, `gates_read_budget_test.go` |
| `WrapHostTool` host admission/completion & barrier | `gates.go`, `protocol_tools.go`, `runner.go` | adapter `OnAdmitHostTool`/`OnFlushHostBarrier`/`OnRunHostTool` | `issues92_94_gates_test.go` |
| `inFlightNonHost` non-host reservations | internal ledger | generated `TurnGateCtrl.Slots/Accounted/InFlightNonHost` | `TestIssue74TurnGateFlushReclaimsOrphanButKeepsConcurrentCallBlocking`, `TestIssue82TurnGateStreamStartedCallNotReclaimedAsOrphan` |
| `inFlightReadMeta`/`anonReadMeta` read metadata | `gates_read_budget.go` | adapter slot metadata / guarded map | read budget tests updated |
| `onlyCurrentToolActiveLocked` concurrent guard | `gates.go` pre-tool | snapshot-based `inFlightNonHost`/slot query | `TestIssue82_PersistentOrphanedToolOutputStopsAtBound`, `TestIssue74AmbiguousMismatchedPostToolUseDoesNotReleaseConcurrentTool` |
| `HostToolBarrierPolicy` mapping | `protocol_tools.go` registration | `HostToolSpec.RequiresNonHostDrain` metadata → domain `HostToolBarrierPolicyFor` | `TestSlice238NonBarrierHostToolNotBlocked`, `TestSlice238NonBarrierHostToolKeepsFrontGates` |
| v2 handshake `BuiltinTools` | `runner.go` capabilities | `TurnGateDomain.Manifest` | `TestSlice238V2UnregisteredToolDeniedInReadOnly`, `TestSlice238DualObserverEscalationFlip` |
| Legacy v1 stubs without `BuiltinTools` | existing tests | transitional default table (`ProtocolVersion < 2 && len(BuiltinTools)==0`) | full `go test ./nib/session/...` + reverse deps |
| `ReadOnlyExecMode` grading | HCL/session config | domain `EvaluateReadOnlyPolicy` | `TestSlice238ReadOnlyExecModes` |
| Orphan reclaim four conditions | `gates.go` cleanup | `ReclaimOrphansAfterFlushAck` on `OnFlushHostBarrier` | `TestIssue74TurnGateFlushReclaimsOrphanButKeepsConcurrentCallBlocking`, `TestIssue82TurnGateStreamStartedCallNotReclaimedAsOrphan` |

## Compatibility Notes

- `GateControllerConfig` zero value remains valid: legacy default manifest is
  selected when `ProtocolVersion < 2 && len(BuiltinTools) == 0`.
- `session.IsReadOnlyBuiltInTool` is untouched.
- No `"git"` literal or `os/exec` in `nib/session`.
- All new/changed functions stay within `funlen <= 80`, `gocognit <= 30`.
