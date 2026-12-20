# Slice 239 — `nib/session` budget/handoff settlement & `Runner` five-phase `TurnGate` wiring

## Goal

Close the `TurnGate` full-lifecycle wiring between `nib/session/gates_read_budget.go` and
`nib/session/runner.go`:

1. **Single-settlement & escalation rollback (`gates_read_budget.go`)**:
   - Under multi-channel observation (HOOK + PERMISSION) a tool call charges the read-only
     bucket at most once and samples the workspace snapshot at most once.
   - A PERMISSION-channel category escalation that is denied rolls back the pre-reserved quota
     ticket exactly once.
   - Fix the advisory-preservation defect where `!SupportsPostToolContext && EffectiveInline()`
     allows a successful `PreToolUse` to swallow `pendingAdvisoryContext`; retain the advisory
     until the next host-tool return or single `PreToolUse` deny delivery.
   - Fix `#97` RC4: when `HandoffCheckpointReady() == true`, the `HANDOFF_DRAINING` deny reason
     clearly states the checkpoint is saved and the model must finish its response now to switch
     to the fresh context; once `TurnGate` drains to `activeNonHost == 0` (including after `Flush`
     reclaims a previous-step pre-check orphan) immediately emit `TurnPreemptContextHandoff`.
2. **Runner five-phase injection (`runner.go`)**:
   - After opening a session, extract `Capabilities.BuiltinTools`, dynamic
     `HostToolNamespace`, and `session.Flush` (when the session implements `runtime.Flusher`) and
     inject them into `GateController`.
   - Explicitly configure `ReadOnlyExecMode: ReadOnlyExecAllow` for QC and Arbitrator phases
     (outer `QCGuard` / `hostQC` / container `:ro` provides the real isolation), allowing
     `go test ./...` EXEC but hard-denying any WRITE or unregistered tool.
   - Feed `SESSION_EVENT_KIND_MODEL_STEP_STARTED`, `TOOL_EXECUTION_START`, and
     `TOOL_EXECUTION_COMPLETE` into `GateController` in real time across all five phases
     (Work, QC, Arbitrator, Work Negotiation, QC Negotiation).

## Non-goals / Forbidden

- Never trigger `OnObserveModelStep` on `ASSISTANT_USAGE` or `ASSISTANT_MESSAGE`; only the main
  session `MODEL_STEP_STARTED` event advances the model step sequence (iron rule 8).
- Never break `RetryExecutor` controlled-preemption retry-count invariants
  (`PreemptContextHandoff` / `PreemptBlindGateDeny` do not consume retry attempts).

## Acceptance Criteria

1. `context_handoff_test.go` reproduces Issue `#97` Incident A: before the 80% watermark an
   `apply_patch` is approved with no `STREAM_START` and no `PostToolUse`; then
   `MODEL_STEP_STARTED` fires and `sofa_checkpoint` is called. Assert `sofa_checkpoint` is called
   exactly **once**, `Flush` reclaims the orphan, and `TurnPreemptContextHandoff` rotates to a
   fresh session immediately.
2. QC `go test` compatibility: registered EXEC `Bash`/`shell` running `go test ./...` is allowed
   under `ReadOnlyExecAllow`; registered WRITE tools and unregistered `EnterWorktree` /
   `write_to_file` are 100% denied.
3. Quality gates: all new/modified functions `funlen <= 80`, `gocognit <= 30`;
   `TestProductionFilesNeverInvokeGit`, `go test -race ./nib/session/... ./internal/worker/runner/...`,
   `go run ./cmd/nibboundary ./nib/...`, `go run ./cmd/hookspurity ./nib/...`, and
   `go run ./scripts/check-go-quality.go` all green.
