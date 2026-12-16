# Slice 229 — Copilot Harness Context Pressure, Compaction Ordering, and Tool Category

## Overview

Implement the Stage 12b Copilot telemetry hardening inside
`plugins/sofa-harness-copilot`. The plugin must report main-session context
pressure, isolate sub-agent usage so sub-agent requests cannot look like a
main-session context drop, preserve `session.compaction_complete` even when it
arrives after `session.idle`, expose inline hook feedback and post-tool context,
and classify Copilot built-in tools for host-side gate decisions.

All changes are confined to `plugins/sofa-harness-copilot/**` plus this
specification directory. The plugin never rebuilds or swaps the underlying SDK
session; session replacement remains host-owned.

## Requirements

1. **Tool classification and command preview**
   - `classifyCopilotTool(toolName, argsBytes)` normalizes the tool name with
     `strings.ToLower(strings.TrimSpace(...))`.
   - `view`, `read`, `read_file`, `glob`, `grep`, `ls`, `list_dir` classify as
     `TOOL_CATEGORY_READ`.
   - `edit`, `create`, `write`, `write_file`, `multi_edit`, `apply_patch`,
     `patch` classify as `TOOL_CATEGORY_WRITE`.
   - `bash`, `sh`, `shell`, `powershell`, `pwsh`, `cmd`, `run_command`
     classify as `TOOL_CATEGORY_EXEC` and populate `command_preview` from JSON
     argument keys `command`, then `cmd`, then `script`, truncated to 4096
     bytes.
   - Unknown tools classify as `TOOL_CATEGORY_UNSPECIFIED` with an empty
     preview.
   - Every non-host `PreToolUseRequest` carries the computed category and
     command preview.

2. **Sub-agent usage isolation**
   - Track active sub-agents from `SubagentStartedData.ToolCallID` and remove
     them on `SubagentCompletedData` / `SubagentFailedData`.
   - Treat usage events as sub-agent usage when the event carries a non-empty
     `AgentID`, when an active sub-agent is tracked, when
     `AssistantUsageData` carries non-empty `ParentToolCallID`, `Initiator ==
     "sub-agent"`, or `InteractionType == "conversation-subagent"`, or when
     raw SDK event metadata carries `parentToolCallId` / `subagentName`.
   - Sub-agent usage must still emit ordinary `ASSISTANT_USAGE` billing events
     when applicable, but must never emit `SESSION_EVENT_KIND_CONTEXT_PRESSURE`.

3. **Main-session `ContextPressure` mapping**
   - `SessionUsageInfoData` reports `CurrentTokens` against the effective
     limit: configured `auto_compact_token_limit` when positive, otherwise
     `TokenLimit` (or configured `context_window_tokens` / reported window).
     When an effective limit and current tokens are positive, emit
     `SESSION_EVENT_KIND_CONTEXT_PRESSURE` with `Known=true`, current tokens,
     reported window, effective limit, and `FillRatio =
     CurrentTokens / EffectiveAutoCompactLimit`.
   - When no `SessionUsageInfoData` has been observed for the session, main
     session `AssistantUsageData` falls back to `CurrentContextTokens =
     InputTokens + CacheReadTokens + CacheWriteTokens`. If
     `context_window_tokens` or `auto_compact_token_limit` was configured, use
     it as the denominator (`Known=true`); otherwise emit `Known=false` with
     the current token count so the host L1 drop heuristic can still work.
   - Once a main-session `SessionUsageInfoData` is observed, the
     `AssistantUsageData` fallback does not emit duplicate pressure events.

4. **Compaction completion and `session.idle` ordering protection**
   - Map `SessionCompactionCompleteData` to
     `SESSION_EVENT_KIND_COMPACTION_COMPLETED`.
   - Scope compaction reporting to the root/main session: a
     `SessionCompactionCompleteData` carrying a non-empty explicit
     `SessionEvent.AgentID` is sub-agent attributed and must be dropped on
     both the active-turn and inter-turn paths. Root completions (absent or
     empty `AgentID`) must be preserved even while a sub-agent is active.
   - Keep a persistent session-level SDK event listener so events emitted in
     the gap between turns are not lost when a turn unsubscribes.
   - When `session.compaction_complete` arrives while a turn stream is active,
     forward it immediately (including when it trails `session.idle` in the
     same micro-batch).
   - When it arrives between turns (`activeTurn == nil`) or after the turn has
     completed, store a pending compaction notice. On the next `RunTurn`,
     immediately emit the pending `SESSION_EVENT_KIND_COMPACTION_COMPLETED`
     event as the first frame before driving the SDK turn.
   - Serialize SDK event routing (active-turn forwarding or inter-turn pending
     marking), turn activation, and turn completion through one session-level
     ordering gate. If an inter-turn compaction callback overlaps next-turn
     startup, `RunTurn` must wait for the callback's routing decision, reserve
     the first send for the pending compaction notice, and only then expose the
     new turn to other callbacks. No turn event (`SESSION_IDLE`, deltas, hooks,
     or tool frames) may be sent before that pending notice.
   - Receiving `session.idle` must never clear a pending compaction notice.

5. **Capabilities and hook context**
   - `GetCapabilities` reports `DenyFeedbackMode =
     DENY_FEEDBACK_MODE_INLINE`, `SupportsPostToolContext = true`, and keeps
     `SupportsSessionFork = false`.
   - When `PreToolUseDecision.Allow == false` and `AdditionalContext` is
     non-empty and not already contained in `DenyReason`, append it to
     `PermissionDecisionReason`.
   - When `PostToolUseAck.AdditionalContext` is non-empty, return it in
     `*sdk.PostToolUseHookOutput.AdditionalContext` (and the corresponding
     failure-hook output).

## Acceptance Scenarios

1. **Sub-agent filtering**: main session reports `SessionUsageInfoData` with
   `CurrentTokens=160000`, `TokenLimit=200000` (expected `FillRatio=0.80`);
   then `SubagentStarted(tc-sub)`, `AssistantUsageData(10000)`, and
   `SubagentCompleted(tc-sub)` occur. No `CONTEXT_PRESSURE` event with
   `CurrentContextTokens=10000` is emitted.
2. **Late compaction completion**: turn 1 receives `SessionIdleData` and ends;
   5 ms later `SessionCompactionCompleteData` arrives while no turn is active;
   starting turn 2 yields `SESSION_EVENT_KIND_COMPACTION_COMPLETED` as its
   first event frame.
3. **Tool category and post-tool tail**: a `bash` pre-tool hook sends
   `TOOL_CATEGORY_EXEC` with `command_preview="go test ./..."`; the host
   `PostToolUseAck.AdditionalContext` reaches the SDK post-tool hook output.
4. **Capabilities**: Copilot advertises inline deny feedback, post-tool
   context support, and no native session fork.
5. **Child compaction attribution**: a child-tagged
   `SessionCompactionCompleteData` (`AgentID="child"`) produces no
   `COMPACTION_COMPLETED` frame during a turn and no pending notice when
   emitted between turns. A root compaction emitted while a child is active is
   still forwarded during the turn or replayed as the first event of the next
   turn when received between turns.
6. **Overlapping callback ordering**: turn 2 starts while an inter-turn
   compaction callback is still in flight. Turn 2 must block until the callback
   records the pending notice, then emit `COMPACTION_COMPLETED` as its first
   frame rather than `SESSION_IDLE`.

## Non-Goals

- No in-plugin session replacement or `thread/start`/session rebuild.
- No changes outside `plugins/sofa-harness-copilot/**` and this spec folder.
- No changes to Stage 11 session-fork capability semantics beyond keeping
  `SupportsSessionFork=false`.

## Quality Gates

- `(cd plugins/sofa-harness-copilot && go test ./... -count=1)`
- `go run ./scripts/check-go-quality.go`
- All new or modified production Go functions satisfy `funlen <= 80` and
  `gocognit <= 30` without `//nolint` suppression.
