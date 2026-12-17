# Slice 223 Implementation Plan

## Touched Files

| Action | Path | Purpose |
| :---: | :--- | :--- |
| Create | `nib/session/context_governor.go` | Pure generation-fenced watermark, compaction dedup, and blind-deny state machine |
| Modify | `nib/session/gates.go` | Wire governor/ledger, handoff gate, checkpoint handoff preemption, blind-deny preemption, prompt getters |
| Modify | `nib/session/gates_read_budget.go` | Ledger read/action/snapshot recording, handoff snapshot sampling, compaction recovery enqueue |
| Modify | `nib/session/protocol_tools.go` | Notify `Gates.OnCheckpointPersisted()` after a successful `sofa_checkpoint` |
| Modify | `nib/session/runner.go` | Capabilities wiring, generation-aware event emitter, preemption orchestration, handoff/blind prompts |
| Create | `nib/session/context_handoff_test.go` | Required red/green state-machine and end-to-end orchestration tests |

## Design

- `ContextGovernor` is a pure state machine (no I/O or timers) embedded in `GateController` and
  always accessed while holding `GateController.mu`. `GateController` keeps its existing
  `handoffDraining` field synchronized with the governor so existing watchdog and tests continue
  to observe a single authority.
- The preemption channel is a buffered `chan TurnPreemptReason` owned by `GateController` and
  drained at `BeginTurn`/generation advance to prevent stale signals from aborting a later turn.
- A successful handoff checkpoint schedules `TurnPreemptContextHandoff` through
  `time.AfterFunc(10ms, ...)` guarded by generation, draining, and `roundComplete`, allowing the
  checkpoint tool response frame to return before the turn is aborted.
- Each opened Work session captures its own `sessionGeneration` in its event emitter, so events
  delivered late by an old session after rotation are fenced without mutating the new emitter.
- `ExecutionFactLedger` stays thread-safe on its own; `GateController` updates it while holding
  `GateController.mu` for allowed reads, completed non-host actions, and resolved snapshots.
- `rotateSessionForContextHandoff` owns the serialized `CloseSession -> AdvanceGeneration ->
  SampleHandoffWorkspaceSnapshot -> OpenFreshSession -> buildWatermarkHandoffPrompt` sequence and
  keeps every function under the `funlen <= 80` / `gocognit <= 30` gates by extracting small
  helpers for gate evaluation and prompt construction.

## Test Strategy

1. Red: add `nib/session/context_handoff_test.go` with the six named required tests and run
   `go test ./nib/session/... -count=1` to confirm missing-symbol/behavior failures.
2. Green: implement the governor and wire gates, protocol checkpoint notification, and runner.
3. Refactor: keep every production function under `funlen <= 80` and `gocognit <= 30`, run
   `gofmt`, `go test ./nib/session/... ./internal/session/... -count=1`,
   `go run ./cmd/hookspurity ./nib/...`, and `go run ./scripts/check-go-quality.go`.
4. Write factual verification evidence to the slice `summary.md` and `/.sofa/artifacts/summary.md`.

## Risks & Mitigations

- **Premature preemption before checkpoint response**: use the guarded 10ms async timer.
- **Extra empty session after completion**: check `Gates.Outcome()` before any rotation and guard
  the timer on `roundComplete`.
- **Generation fence regressions**: capture generation per emitter and reject mismatched
  generations in every governor entry point.
- **Compaction double-reinjection**: share `sampleSeq`/`reinjectedAtSample` across explicit and
  inferred compaction triggers and clear `highWaterTokens` on explicit completion.
- **Read-loop escape via rotation**: do not reset read-only tokens or snapshot dedup on rotation.
- **NIB/Git boundary**: no `os/exec`, `sofa/internal`, HCL/cty/golden imports, or exact `"git"`
  literals in production `nib/session` code.
