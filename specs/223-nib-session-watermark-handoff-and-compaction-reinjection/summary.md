# Slice 223 Summary — Watermark Handoff, Compaction Reinjection, and Blind-Deny Preemption

## Implemented

- `nib/session/context_governor.go`: pure, generation-fenced state machine for the 80% watermark handoff, 5-call non-read grace window, 4-rotation cap, `highWaterTokens` zero-timer compaction deduplication (explicit `EventCompactionCompleted` and same-generation `>50%` token-drop inference with `max(32000, 0.35 * limit)` floor), sub-agent filtering, read-only-role active-handoff exemption, L1 raw assistant-usage fallback, and blind-deny strike/reason state.
- `nib/session/gates.go` and `nib/session/gates_read_budget.go`: wired `ContextGovernor` and `ExecutionFactLedger` into `GateController`. While `HANDOFF_DRAINING`, protocol tools pass unconditionally, read-category/read-only built-in/pure-read exec/host-read-only calls are denied without spending grace, write and non-pure-read exec/unknown calls spend the 5-call grace, and exhaustion arms a forced ledger handoff. Checkpoints during draining skip no-change penalties and trigger `TurnPreemptContextHandoff` through a generation/outcome-guarded 10 ms async timer after the response frame. Added capability configuration, generation/rotation accessors, compaction snapshot queuing, handoff workspace sampling with `IncludeHandoffDetails`, fact-ledger read/action/snapshot updates, and blind-deny recording with controlled preemption.
- `nib/session/protocol_tools.go`: `sofa_checkpoint` calls `Gates.OnCheckpointPersisted()` only after successful persistence.
- `nib/session/runner.go`: `openWorkPhaseSession` applies opener capabilities and installs per-generation event emitters observing pressure/compaction/usage events. `driveTurnLoop` uses `RunTurnWithPreemption`, checks terminal `Gates.Outcome()` before rotation, serializes `CloseSession -> AdvanceGeneration -> SampleHandoffWorkspaceSnapshot -> OpenWithRetry(fresh empty IDs) -> OnSessionOpened -> four-part handoff prompt`, and handles blind-deny preemption in-place with a deduplicated `[HARNESS GATE FEEDBACK]` prompt. Controlled preemptions do not consume protocol attempts or reset read-only tokens/snapshot dedup.
- `nib/session/context_handoff_test.go`: six required tests covering 80% handoff, clean-worktree rotation cap, terminal-outcome short circuit, stale-generation fencing, passive compaction dedup/subagent filtering, and blind-deny two-strike preemption.

## Verification

- `go test ./nib/session/... ./internal/session/... -count=1` — PASS
- `go test -race ./nib/session/... -run 'TestWatermarkHandoff|TestPassiveCompaction|TestBlindDenyFeedback|TestRunTurnWithPreemption|TestCheckpointWatchdog' -count=1` — PASS
- `go run ./cmd/hookspurity ./nib/...` — PASS
- `go vet ./nib/session/...` — PASS
- `golangci-lint run -c .golangci.yml ./nib/session/...` — 0 issues
- `go run ./scripts/check-go-quality.go` — PASS (exit 0; includes gofmt, go vet ./..., golangci-lint targets, nibboundary, and `go test ./... -count=1`)
- `TestProductionFilesNeverInvokeGit` — PASS as part of `nib/session` tests (no `os/exec`, `sofa/internal`, `hcl`/`cty`/`golden`, or `"git"` literal added).

Note: an initial full-gate run hit a parallel-load timeout in the unrelated `nib/server` `TestTaskWebSocketEventsNeverExposeSecretRefs`; that test passed in isolation and the rerun of `go run ./scripts/check-go-quality.go` passed completely.
