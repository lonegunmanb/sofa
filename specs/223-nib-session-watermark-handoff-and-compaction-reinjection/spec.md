# Slice 223 — `nib/session` 80% Watermark Handoff, Compaction Reinjection, and Blind-Deny Preemption

## Overview

Orchestrate the active 80% context-watermark handoff, passive silent-compaction reinjection,
and blind-deny two-strike preemption inside `nib/session` so a long-running Worker can hand its
persisted facts to a fresh 0%-load session without losing exact code coordinates, without
resetting the read-only progress budget, and without opening an empty session after the phase
has already reached a terminal outcome.

## Requirements

1. **Context governor state machine (`nib/session/context_governor.go`)**
   - Encapsulate `sessionGeneration` fencing starting at generation `1`; stale events from an
     older generation are ignored.
   - Track the 80% watermark (`DefaultHandoffWatermarkRatio = 0.80`), a five-call non-read grace
     window (`DefaultHandoffGraceToolCalls = 5`), and a per-Work-attempt cap of four rotations
     (`DefaultMaxHandoffRotations = 4`).
   - Track `highWaterTokens` and zero-timer compaction deduplication for both explicit
     `EventCompactionCompleted` events and same-generation `>50%` token drops whose peak is at
     least `max(32000, 0.35 * EffectiveAutoCompactLimit)`.
   - Ignore sub-agent events (`SubagentName != ""`) and exempt read-only sessions from the
     active 80% watermark.
   - Provide the L1 black-box fallback that derives raw input tokens from non-sub-agent
     `EventAssistantUsage` events.
   - Count blind-deny strikes and deduplicate deny reasons by gate category in order.

2. **Gate integration (`nib/session/gates.go`, `nib/session/gates_read_budget.go`)**
   - Wire `ContextGovernor` and `ExecutionFactLedger` into `GateController`.
   - Enter `HANDOFF_DRAINING` at the 80% watermark and queue the exact high-priority handoff
     advisory into `pendingAdvisoryContext`.
   - During `HANDOFF_DRAINING`, always allow protocol control tools, deny read-only built-in,
     read-category, pure-read `EXEC`, and `HostToolReadOnly` calls without spending grace, and
     allow write/verifier/unknown calls only while the five-call grace remains.
   - After the fifth non-protocol allowed call completes without a handoff checkpoint, force a
     `TurnPreemptContextHandoff` signal.
   - On a successful `sofa_checkpoint` during draining, increment `handoffRotations`, mark the
     handoff checkpoint ready, and send `TurnPreemptContextHandoff` asynchronously so the tool
     response frame can return first.
   - Skip `consecutiveNoChangeCheckpoints` accounting while draining and do not penalize a
     clean-worktree checkpoint; expose `HandoffRotations()`.
   - For `DenyFeedbackBlind`, record every `PreToolUse` denial by category and preempt the turn
     on the first drain deny or the second read-denial strike while tokens are zero.
   - Feed the `ExecutionFactLedger` with allowed reads, completed write/verifier actions, and
     workspace snapshots, and enqueue `FormatSnapshot() + RecentDiarySummary()` when compaction
     recovery is requested.
   - Capture `Opener.Capabilities` in `openWorkPhaseSession` and apply
     `SupportsPostToolContext` and `DenyFeedbackMode` to the gates.

3. **Runner orchestration (`nib/session/runner.go`, `nib/session/protocol_tools.go`)**
   - Observe `EventContextPressure`, `EventCompactionCompleted`, and `EventAssistantUsage`
     through a generation-capturing event emitter; when compaction recovery is requested, enqueue
     the physical fact snapshot and recent diary summary.
   - `driveTurnLoop` uses `RunTurnWithPreemption` and handles both controlled preemptions.
   - Check `Gates.Outcome()` before rotating so a terminal `sofa_complete_work` / `sofa_pause` /
     `sofa_request_decision` during draining exits immediately without an extra session.
   - `TurnPreemptContextHandoff` closes the old session, advances the generation, samples a
     handoff `WorkspaceSnapshot` with details, opens a fresh session with empty `SessionID` and
     `ResumeSessionID`, invokes `OnSessionOpened`, and starts the new session with a four-part
     handoff prompt (original task, 16 KiB handoff diary or ledger fallback, diffstat/recent
     commits, and status/pending human interjections).
   - `TurnPreemptBlindGateDeny` keeps the session open and sends the deduplicated deny reasons
     in the next turn prompt.
   - Neither controlled preemption consumes `protocolAttempts`; both remain bounded by
     `MaxTurns`.
   - Invoke `Gates.OnCheckpointPersisted()` after a successful `sofa_checkpoint` persistence.

## Non-Goals

- No Harness plugin changes, HCL attributes, log-pipeline changes, or UI changes.
- No Git or `os/exec` usage in `nib/session`; `[NIB001]` / `[NIB002]` / Git-free guards remain
  intact.
- No reset of the read-only token bucket or snapshot dedup state across a context rotation.

## Acceptance Criteria

- `TestWatermarkHandoff_80PercentDrainsToCheckpointAndOpensFreshSession`
- `TestWatermarkHandoff_CleanWorktreeCheckpointSucceedsWithoutNoChangePenalty`
- `TestWatermarkHandoff_CompleteWorkDuringDrainingExitsWithoutExtraSession`
- `TestWatermarkHandoff_StaleGenerationHighWatermarkIgnoredAfterRotation`
- `TestPassiveCompaction_ExplicitAndTokenDropIdempotentDedupAndSubagentFilter`
- `TestBlindDenyFeedback_TwoStrikesPreemptsTurnAndDeliversDeduplicatedPrompt`
- `go test ./nib/session/... ./internal/session/... -count=1` passes.
- `go run ./cmd/hookspurity ./nib/...` passes.
- `go run ./scripts/check-go-quality.go` passes.
