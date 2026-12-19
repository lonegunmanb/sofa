# Slice 238 — `nib/session/gates.go` In-Flight Slot & Graded Read-Only Cutover to `TurnGateMachine`

## Goal

Cut `nib/session/gates.go`'s hand-written concurrent in-flight reservation ledger,
multi-channel merging, graded read-only gating, and host-tool drain barrier over to
the TLC-verified `TurnGateMachine` generated in slice 236 (`nib/session/gen/turngate`).

## In Scope

1. New `nib/session/turn_gate_adapter.go` wrapping `TurnGateActor` lifecycle and
   `TurnGateEffects`:
   - connects `runtime.FlushFunc` (`GateControllerConfig.FlushHook`);
   - dispatches queued host tool execution to the actual host tool handler;
   - samples physical fingerprints through `WorkspaceProbe`;
   - maps `HostToolBarrierPolicy` strictly from registered host tool metadata
     (`HostToolSpec.RequiresNonHostDrain`) with no hardcoded tool names.
2. Refactor `nib/session/gates.go`:
   - delete hand-written ledger maps (`inFlightNonHost`, `inFlightReadMeta`,
     `anonReadMeta`, `onlyCurrentToolActiveLocked`, etc.);
   - add `BuiltinTools`, `ReadOnlyExecMode`, `FlushHook` to `GateControllerConfig`;
   - route `PreToolUse`, `PostToolUse`, `STREAM` events and `InvokeHostTool` through
     `turn_gate_adapter.go`.
3. `nib/session/protocol_tools.go` annotates registered host tools with generic
   `RequiresNonHostDrain` metadata (terminal/archive/pause/decision tools → drain;
   pure read-only queries and board message tools → none).
4. Legacy v1 compatibility: when `ProtocolVersion < 2 && len(BuiltinTools) == 0`,
   an isolated transitional default classification table is used
   (`TODO(slice-251): delete`). For v2 plugins the handshake tool manifest is
   strictly enforced, and unregistered unknown tools default deny under `read_only`.

## Out of Scope / Forbidden

- Do NOT modify or relax `session.IsReadOnlyBuiltInTool` host-local pure-read set
  (Stage 11 `sidecar_executor.go` host safety boundary).
- Do NOT introduce any `"git"` literal or `os/exec` in `nib/session`
  (`git_free_guard_test.go` must stay green).
- Do NOT touch `runner.go` five-phase assembly or `HANDOFF_DRAINING` handoff loop
  (deferred to slice 239).

## Acceptance

1. Non-barrier host tools are never falsely blocked with
   `"other tool calls are still in flight"` while read-only non-host commands are in
   flight (they still obey `pauseRequested`/`checkpointPending` synchronous front
   gates). Barrier host tools (`sofa_complete_work`, `sofa_qc_submit_verdict`, etc.)
   strictly go through `Flush` + `activeNonHost == 0`.
2. All reverse-dependency tests (`internal/worker/runner`, `internal/server`,
   `internal/actor/run`) pass under the transitional default table.
3. `funlen <= 80`, `gocognit <= 30`; `go test -race` on `nib/session`, targeted
   reverse deps; `hookspurity`, `nibboundary`, and `check-go-quality.go` green.
