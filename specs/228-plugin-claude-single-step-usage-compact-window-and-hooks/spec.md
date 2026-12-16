# Slice 228 — Claude Harness Single-Step Context Pressure, Compact Window, and Hooks

## Overview

Upgrade the Claude Agent Harness plugin (`plugins/sofa-harness-claude`) to support the
Stage 12b anti-amnesia protocol: lock the Claude auto-compact window, report main-session
single-step context pressure from the latest Anthropic API call, detect compaction
completion from both the SDK hook and stream messages without double emission, classify
tool categories with command previews, and forward host post-tool additional context.

This slice changes only `plugins/sofa-harness-claude/**` (plus this specification). It
does not rebuild Claude sessions in the plugin, relax read-only gating, alter
`strict_mcp_config`, or change credential boundaries.

## Requirements

### Functional Requirements

1. **Window and compact-limit propagation**
   - `SessionOpenParams` carries `context_window_tokens: int` and
     `auto_compact_token_limit: int` (default `0`).
   - `OpenSession` forwards `OpenSessionRequest.context_window_tokens` and
     `OpenSessionRequest.auto_compact_token_limit` into `SessionOpenParams`.
   - A pure helper `resolve_claude_compact_limits(params)` resolves:
     - `window`: `params.context_window_tokens`, falling back to
       `params.harness_options["context_window"]`.
     - `compact_limit`: `params.auto_compact_token_limit`, falling back to
       `params.harness_options["auto_compact_token_limit"]`.
     - When `compact_limit > 0`: inject `CLAUDE_CODE_AUTO_COMPACT_WINDOW=str(compact_limit)`
       and set `effective_auto_compact_limit = compact_limit`.
     - Otherwise, when `window > 0`: inject `CLAUDE_CODE_AUTO_COMPACT_WINDOW=str(window)` and
       set `effective_auto_compact_limit = int(window * 0.95)`.
     - Otherwise, when `params.harness_env["CLAUDE_CODE_AUTO_COMPACT_WINDOW"]` is a positive
       integer, use it as the effective limit (and reported window).
     - Otherwise the effective limit is `0` (unknown denominator).
   - `build_claude_runtime` injects the resolved environment override into the child
     environment and records `reported_window_tokens` and `effective_auto_compact_limit`
     on `ClaudeRuntime`.

2. **Main-session single-step context pressure**
   - Only `AssistantMessage` records whose `parent_tool_use_id` is `None` may emit
     `SESSION_EVENT_KIND_CONTEXT_PRESSURE`. Sub-agent messages with a non-`None`
     `parent_tool_use_id` must emit zero context-pressure events.
   - The pressure numerator is the single-step usage sum
     `input_tokens + cache_creation_input_tokens + cache_read_input_tokens` extracted from
     that message's `usage` (dict or object attribute access).
   - `ResultMessage.usage` must never emit `CONTEXT_PRESSURE`; it retains only the existing
     `SESSION_EVENT_KIND_ASSISTANT_USAGE` billing log behavior.
   - The emitted `ContextPressure` carries `known = effective_auto_compact_limit > 0`,
     `current_context_tokens`, `reported_window_tokens`,
     `effective_auto_compact_limit`, and `fill_ratio` (current / effective when known,
     otherwise `0.0`).

3. **Compaction completion detection and deduplication**
   - Register a `PostCompact` hook in the SDK options hook map.
   - Also recognize streamed `SystemMessage` records with `subtype == "compact_boundary"`.
   - Emit `SESSION_EVENT_KIND_COMPACTION_COMPLETED` at most once per turn when both
     channels fire, with text `"claude context compaction completed"`.

4. **Capabilities and hook protocol**
   - `GetCapabilities` reports `deny_feedback_mode = DENY_FEEDBACK_MODE_INLINE` and
     `supports_post_tool_context = True`.
   - `PreToolUse` classifies tools through `classify_claude_tool`:
     - `Read`, `NotebookRead`, `Glob`, `Grep`, `LS` -> `TOOL_CATEGORY_READ`, empty preview.
     - `Write`, `Edit`, `MultiEdit`, `NotebookEdit`, `NotebookWrite` ->
       `TOOL_CATEGORY_WRITE`, empty preview.
     - `Bash` -> `TOOL_CATEGORY_EXEC`, `command_preview` from `tool_input["command"]`,
       truncated to 4096 characters.
     - All other tools -> `TOOL_CATEGORY_UNSPECIFIED`, empty preview.
   - `PreToolUseRequest` carries the computed `tool_category` and `command_preview`.
   - `TurnCallbacks.post_tool_use` returns the host `PostToolUseAck.additional_context`
     string (empty when absent).
   - For hooked tools, the explicit post-tool acknowledgement is awaited before
     emitting `SESSION_EVENT_KIND_TOOL_EXECUTION_COMPLETE`, so the host's event-based
     fallback reconciliation never runs the one-time context hook before the
     acknowledgement carries its result. The stream-only completion fallback and
     existing per-call event deduplication remain unchanged.
   - When the acknowledged context is non-empty, the SDK `PostToolUse` hook returns
     `{"hookSpecificOutput": {"hookEventName": "PostToolUse", "additionalContext": <scrubbed text>}}`;
     otherwise it returns `{}`.
   - Failed tools follow the same ack-before-completion order and return non-empty
     scrubbed context through `PostToolUseFailure`
     (`{"hookSpecificOutput": {"hookEventName": "PostToolUseFailure", "additionalContext": <scrubbed text>}}`),
     or `{}` when empty.

### Non-Functional Requirements

- Keep every plugin change inside `plugins/sofa-harness-claude/**` and this spec folder.
- Preserve append-only interaction semantics; no historical message rewriting is introduced.
- Do not rebuild sessions inside the plugin; the host owns handoff rotation.
- Preserve all existing read-only tool denials, `strict_mcp_config=True`, host-tool
  anti-double-interception, and credential isolation invariants.
- All new behavior is covered by deterministic offline unit/contract tests.

## Acceptance Scenarios

1. A turn with three `AssistantMessage` steps of `input=5000, cache_read=90000` and a
   trailing `ResultMessage` with accumulated `cache_read=270000` emits a peak
   `CONTEXT_PRESSURE.current_context_tokens` of exactly `95000`, never `275000`.
2. After a main-session `180000` pressure sample, a `parent_tool_use_id="toolu_sub1"`
   message with `12000` tokens produces zero `CONTEXT_PRESSURE` events.
3. Opening with `context_window_tokens=1000000, auto_compact_token_limit=800000` sets
   `env["CLAUDE_CODE_AUTO_COMPACT_WINDOW"] == "800000"` and
   `effective_auto_compact_limit == 800000`.
4. Receiving both a `compact_boundary` system message and a `PostCompact` hook callback
   in the same turn emits exactly one `SESSION_EVENT_KIND_COMPACTION_COMPLETED` event.
5. `Bash` reports `TOOL_CATEGORY_EXEC` with its command preview, `Edit` reports
   `TOOL_CATEGORY_WRITE`, and a non-empty `PostToolUseAck.additional_context` returned by
   the host is wrapped into the SDK `PostToolUse` `hookSpecificOutput.additionalContext`
   only after the acknowledgement resolves and before `TOOL_EXECUTION_COMPLETE` is
   emitted. A one-time advisory reaches Claude once; a failed tool forwards its
   non-empty acknowledgement through `PostToolUseFailure` and returns `{}` when empty.
6. `GetCapabilities` reports `INLINE` feedback and post-tool context support, and
   `OpenSession` forwards the window fields to the backend.

## Out of Scope

- Host-side watermark handoff, read-only token buckets, or workspace fingerprinting.
- Any changes to Codex, Copilot, or AGY plugins.
- Changes to Go runtime/protobuf code (already delivered by Slice 219).
