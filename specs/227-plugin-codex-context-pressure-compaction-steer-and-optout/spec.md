# Slice 227 — Codex Context Pressure, Compaction Fence, Steer Guard & Reasoning Opt-Out

## Scope

Implement Stage 12b Slice 227 strictly inside `plugins/sofa-harness-codex/**` (plus this spec directory). The Codex plugin is a thin telemetry/adapter layer: it pushes configured context-window limits into Codex, reports main-thread context pressure and compaction events, classifies tools and forwards hook context, and reduces raw reasoning notification noise without changing Codex reasoning effort or replacing sessions.

## Functional Requirements

1. **Context-window configuration**
   - Resolve `context_window_tokens` and `auto_compact_token_limit` from `OpenSessionRequest` first, then fall back to `harness_options_json` keys `model_context_window` and `model_auto_compact_token_limit` (integer or numeric string).
   - Render `model_context_window` and `model_auto_compact_token_limit` into generated `CODEX_HOME/config.toml` and host-mode `-c key=value` override arguments.
   - Keep existing `CODEX_HOME` symlink normalization and `hookTrustHash` semantics unchanged.

2. **Context pressure telemetry**
   - Parse `thread/tokenUsage/updated` payloads carrying both camelCase (`last`, `total`, `modelContextWindow`) and snake_case (`last_token_usage`, `model_context_window`) labels.
   - Filter to the main thread (`threadId == ""` or `threadId == session.id`); ignore notifications from child/sidecar threads.
   - Compute `CurrentContextTokens` from `last.totalTokens`, falling back to `last.inputTokens + last.outputTokens` only when `totalTokens == 0`; never use `total` and never add `cachedInputTokens` on top of `inputTokens`.
   - Compute `EffectiveAutoCompactLimit` as explicit `auto_compact_token_limit` when present, otherwise `reportedWindow * 0.90`.
   - Treat third-party providers with an unconfigured window reporting the hard-coded `272000` default as `Known=false` so the host disables proactive handoff instead of trusting the fake default.
   - Emit `SESSION_EVENT_KIND_CONTEXT_PRESSURE` with a populated `ContextPressure` payload.

3. **Compaction lifecycle and steer guard**
   - On `item/started` of `type == "contextCompaction"`, set session compaction state `compacting = true` without emitting `COMPACTION_COMPLETED`.
   - On `item/completed` of `type == "contextCompaction"`, set `compacting = false` and emit exactly one `SESSION_EVENT_KIND_COMPACTION_COMPLETED` event.
   - Reset compaction state on turn boundaries and never send `turn/steer` while `compacting == true`.
   - Add `TurnSteerParams` to the app-server protocol payload set.

4. **Capabilities and hook alignment**
   - Report `DenyFeedbackMode: DENY_FEEDBACK_MODE_INLINE` and `SupportsPostToolContext: true` from `GetCapabilities`.
   - Hook bridge: classify `apply_patch`/`fileChange` as `WRITE`, `shell`/`commandExecution`/`exec_command` as `EXEC` with `command_preview`, known read-only built-ins as `READ`, and forward `CommandPreview`/`ExitCode`/`HasExitCode` on the control socket.
   - Hook bridge: forward non-empty `PostToolUseAck.additional_context` as `{"hookSpecificOutput":{"hookEventName":"PostToolUse","additionalContext":...}}`; keep empty context response `{}`.
   - PreToolUse allow with no argument rewrite must not add `permissionDecision`, `permissionDecisionReason`, or `updatedInput`.
   - Propagate `PostToolUseAck.additionalContext` through the server router back to the hook bridge.

5. **Reasoning stream noise reduction**
   - `initialize` sends `capabilities.optOutNotificationMethods: ["item/reasoning/textDelta"]` by default; disable this opt-out only when `harness_options_json.stream_raw_reasoning_deltas` is explicitly `"true"` (or boolean `true`).
   - Continue consuming `item/reasoning/textDelta` when emitted and add `item/reasoning/summaryTextDelta` mapping to `SESSION_EVENT_KIND_ASSISTANT_REASONING_DELTA`.
   - Emit `SESSION_EVENT_KIND_ASSISTANT_REASONING` for completed `reasoning` items with non-empty `Text`.

## Non-Goals and Forbidden Changes

- Do not call `thread/start` inside the plugin to replace sessions; session handoff is host-owned.
- Do not send any `turn/steer` during an active Codex context compaction.
- Do not alter `reasoning_effort`, model selection, session-fork behavior, or host credential mode semantics.
- Do not modify files outside `plugins/sofa-harness-codex/**` and this spec directory.

## Acceptance Criteria

- `TestCodexConfig_ContextWindowAndAutoCompactLimitRenderAndOverrideArgs`
- `TestCodexServer_ContextPressureUsesLastNotTotalAndApplies090Factor`
- `TestCodexServer_ContextCompactionFenceStartedVsCompleted`
- `TestCodexHookBridge_PostToolUseAdditionalContextAndCleanPreToolAllow`
- `TestCodexServer_ReasoningCompletedWireShape`
- `TestCodexServer_PostToolContextSharedWithHookAfterItemCompletion`
- `TestExitCodeFromToolResponseTreatsNullAsAbsent`
- `TestCodexServer_SteerFenceSerializesQueuedSendWithCompaction`
- `TestCallLockedAdmissionRunsUnderWriterLock`
- `TestCodexServer_CompactionIgnoresChildThread`
- `(cd plugins/sofa-harness-codex && go test ./... -count=1)` passes.
- `go run ./scripts/check-go-quality.go` passes.

## QC Repair Clarifications (Round 1)

- Completed `reasoning` items use the pinned app-server wire shape (`summary` and `content` string arrays); the handler must emit `ASSISTANT_REASONING` from available text while preserving the legacy `text` field.
- A single `PostToolUse` host post must be shared by item-completion fallback and the hook bridge: pending or received `additionalContext` is delivered to the matching hook exactly once for both item-first and hook-first ordering, without duplicate posts or reservation leaks.
- Unavailable exit codes encoded as JSON `null` under either `exit_code` or `exitCode` must report `HasExitCode=false`; an explicit numeric zero must still report `HasExitCode=true`.
- Compaction state transitions and `turn/steer` dispatch must be serialized at the app-server writer boundary so a steer already queued before compaction cannot be written once `compacting` becomes true.
- `contextCompaction` notifications must be filtered by the active main thread (`threadId == ""` or `session.id`), so child-thread compaction cannot clear the fence or emit a false main-session `COMPACTION_COMPLETED` event.
