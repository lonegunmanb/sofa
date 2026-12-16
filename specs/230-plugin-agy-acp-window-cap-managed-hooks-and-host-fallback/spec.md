# Slice 230 — `sofa-harness-agy` ACP 512K Window Cap, Managed Hooks, and Host Fallback

## Overview

Implement Stage 12b anti-amnesia support in `plugins/sofa-harness-agy` only. The
plugin must report calibrated ACP `usage_update` context pressure for the root
conversation, install managed fail-closed `hooks.json` hooks when running in an
isolated container HOME, never touch the operator's real `~/.gemini` in host
mode, classify tools for the host gate, and propagate `PostToolUse` additional
context without aborting concurrent tool calls.

## Requirements

1. **ACP window calibration and root-session filtering**
   - Parse ACP `usage_update` (`used`, `size`) and emit
     `SESSION_EVENT_KIND_CONTEXT_PRESSURE` only for the active ACP session
     (`sessionId` / `conversationId` must match `self._acp_session_id` or be
     the root conversation).
   - `compute_agy_context_pressure(update, params)` resolves the effective
     auto-compact limit in priority order:
     explicit `auto_compact_token_limit`, explicit `context_window_tokens`,
     512,000 when `agy acp` reports a fake `size >= 1,000,000`, else the
     reported size. Emit `known=False` when no positive denominator exists.
   - Preserve existing `ASSISTANT_USAGE` emission and never use sub-agent
     usage updates for `CONTEXT_PRESSURE`.
   - Honor harness-options fallbacks (`context_window_tokens`,
     `context_window`, `auto_compact_token_limit`, and Codex-style alias keys)
     and inject `AGY_CLI_AUTO_COMPACT_OVERRIDE` when an explicit window is
     configured for non-ACP/headless `stream-json` compatibility.

2. **Container-isolated managed hooks vs host-mode zero pollution**
   - Detect isolated home environments via container markers (`/.dockerenv`,
     `/run/.containerenv`), `HOME == "/tmp/sofa-home"`, or
     `SOFA_ISOLATED_HOME=1`.
   - In isolated mode, write managed `PreToolUse` / `PostToolUse` hook config to
     `$HOME/.gemini/antigravity/hooks.json` and
     `$HOME/.gemini/config/hooks.json` pointing to
     `python -m sofa_harness_agy.hook_bridge`. Never write under the workspace
     (`/workspace/.agents/hooks.json` is forbidden).
   - In host mode, do not create or modify any file under `$HOME/.gemini`; rely
     on ACP `session/request_permission` `reject-once` and report
     `DENY_FEEDBACK_MODE_BLIND`.
   - In isolated mode, report `DENY_FEEDBACK_MODE_INLINE` and
     `supports_post_tool_context=True`.

3. **Fail-closed `hook_bridge.py`**
   - `python -m sofa_harness_agy.hook_bridge` reads stdin (capped at 4 MiB),
     parses PreToolUse/PostToolUse payloads, and talks to the existing loopback
     bridge with `SOFA_MCP_BRIDGE_TOKEN` and `op` values `pre_tool_use` /
     `post_tool_use`.
   - Every branch exits with code `0`; invalid JSON, socket errors, timeouts,
     and any internal exception print `{"decision":"deny","reason":"..."}`.
   - Host tools (`mcp_sofa_*`, `sofa_*`, and names listed in
     `SOFA_HOST_TOOL_NAMES`) bypass hooks and return `{"decision":"allow"}`.
   - Allowed PreToolUse calls return `{"decision":"allow"}` and include
     `additionalContext` when provided; denied calls return
     `{"decision":"deny","reason":"..."}`.
   - PostToolUse forwards host `additional_context` by appending it to the tool
     output through `overwriteResult` when present.

4. **Tool classification and hook tail notes**
   - Map AGY built-in tools and ACP `kind` values to `ToolCategory`:
     `read_file`/`view_file`/`grep_search`/`find_by_name`/`list_dir` -> READ;
     `write_file`/`edit_file`/`create_file`/`delete_file`,
     `kind in {edit, delete, move}` -> WRITE;
     `run_command`/`bash`/`sh`, `kind == execute` -> EXEC with
     `command_preview` extracted from `CommandLine`/`command`.
   - Extend `SessionOpenParams` with `context_window_tokens` and
     `auto_compact_token_limit`; extend `TurnCallbacks.pre_tool_use` with
     `tool_category`/`command_preview` and `post_tool_use` to return the
     `PostToolUseAck.additional_context` string.
   - Servicer `OpenSession`/`RunTurn` forwards window fields, tool category,
     command preview, and `PostToolUseAck.additional_context` end-to-end.

5. **Dual-stack dedup and concurrency safety**
   - When managed hooks and ACP `session/request_permission` both observe the
     same tool call, call the host `pre_tool_use` only once (per `toolCallId` or
     adjacent identical signature).
   - Never call `abort_turn()` for a normal single-tool deny in either managed
     hook or host fallback mode, so concurrent allowed tools are not cancelled.
   - Dedup `post_tool_use` per tool call so the host receives one post hook.

## Non-Goals

- Do not modify any Go production code, `nib/**`, other harness plugins, or
  `proto/**`.
- Do not change the GoogleAntigravity SDK key-mode public behavior beyond using
  the extended callback signatures.
- Do not implement plugin-side session replacement/handoff.

## Acceptance Criteria

- `test_hook_bridge_always_exits_zero_and_fails_closed_on_socket_error` proves
  return code 0 and fail-closed JSON for closed port, invalid stdin JSON, and
  host `allow=False`.
- `test_hook_bridge_timeout_exits_zero_and_fails_closed` proves a hanging
  loopback bridge still exits 0 with fail-closed deny JSON.
- `test_acp_usage_update_caps_1m_at_512k_and_filters_other_session_id` proves
  the 1M -> 512K cap, `fill_ratio == 0.80`, and sub-session filtering.
- `test_acp_managed_hooks_signature_dedup_with_different_ids` proves hook and
  ACP observations with different tool-call IDs share one decision by adjacent
  signature without suppressing a separate identical later invocation.
- `test_host_mode_never_writes_gemini_hooks_and_reports_blind_mode` proves zero
  files created under host `$HOME/.gemini` and `DENY_FEEDBACK_MODE_BLIND`.
- `test_parallel_tool_calls_single_deny_does_not_abort_turn` proves concurrent
  `read_file` (denied) and `edit_file` (allowed) return `reject-once` /
  `allow-once` with zero `abort_turn()` calls.
- `(cd plugins/sofa-harness-agy && uv run pytest -v)` and
  `go run ./scripts/check-go-quality.go` both pass.
