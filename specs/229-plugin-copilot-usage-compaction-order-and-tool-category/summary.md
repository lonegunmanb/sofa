# Slice 229 — Copilot Usage, Compaction Ordering, and Tool Category

## Summary

- Added Copilot telemetry in `plugins/sofa-harness-copilot/internal/server/telemetry.go`:
  - `classifyCopilotTool` maps built-in read/write/exec tools, extracts `command`/`cmd`/`script` previews for exec tools, and truncates previews to 4096 bytes on a valid UTF-8 boundary.
  - Main-session `SessionUsageInfoData` emits `CONTEXT_PRESSURE` using configured `context_window_tokens` / `auto_compact_token_limit` with reported `TokenLimit` fallbacks.
  - Main-session `AssistantUsageData` falls back to `InputTokens + CacheReadTokens + CacheWriteTokens` until `SessionUsageInfoData` is observed, preserving `Known=false` when no denominator is configured.
  - Sub-agent usage is detected from active sub-agent lifecycle tracking, `AgentID`, `ParentToolCallID`, `Initiator`, `InteractionType`, and raw SDK metadata, and never emits `CONTEXT_PRESSURE` while normal usage billing events remain intact.
  - Pending compaction notices survive turn boundaries and are replayed as the first frame of the next turn.
  - Compaction attribution is scoped strictly to the root/main session: explicit child attribution (`SessionEvent.AgentID`) is ignored on both active-turn and inter-turn delivery, while root completions remain intact even when a sub-agent is active.
- Updated `plugins/sofa-harness-copilot/internal/server/server.go`:
  - Attached a persistent session-level SDK event listener across session open/resume/close and turn boundaries so inter-turn events are retained.
  - Added `managedSession.eventMu` to serialize SDK event routing with turn activation and completion; `activateTurn` reserves the first send for any pending compaction notice before exposing the new turn to callbacks.
  - Added send-serialized turn completion guards so compaction events trailing `session.idle` are forwarded in turn or retained as pending after completion.
  - Mapped `SessionCompactionCompleteData` to `SESSION_EVENT_KIND_COMPACTION_COMPLETED`, filtering explicit child attribution, and replayed pending notices at the start of `RunTurn`.
  - Reported `DENY_FEEDBACK_MODE_INLINE`, `SupportsPostToolContext=true`, and preserved `SupportsSessionFork=false`.
  - Populated `ToolCategory` and `CommandPreview` on non-host pre-tool requests, appended deny `AdditionalContext` when not already present, and propagated post-tool/failure `AdditionalContext` from host acknowledgements.
- Extended `plugins/sofa-harness-copilot/internal/server/server_test.go` with coverage for main/sub-agent pressure isolation, configured-limit overrides, assistant-usage fallback and precedence, late and same-batch compaction ordering, overlapping inter-turn compaction callbacks at next-turn startup, child-attributed compaction filtering during and between turns, root compaction preservation with an active child, tool classification/preview truncation, post-tool/failure context propagation, deny-context fallback, and capabilities.

## Verification

- `(cd plugins/sofa-harness-copilot && go test ./... -count=1)` — passed (`internal/server` ok).
- `(cd plugins/sofa-harness-copilot && go test -race ./... -count=1)` — passed.
- `(cd plugins/sofa-harness-copilot && go vet ./...)` — passed.
- `go run ./scripts/check-go-quality.go` — passed with exit code 0; `golangci-lint` reported 0 issues and all test suites passed.
