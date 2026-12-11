# Plan: Claude Harness Tool Observability

## Design

- Add pure helpers in `sdk_backend.py`:
  - `tool_argument_summary(tool_name, arguments)` — per-tool readable one-line summary with a
    compact-JSON fallback.
  - `tool_result_summary(tool_name, result)` — normalize `ToolResultBlock.content`,
    `PostToolUse.tool_response`, and MCP handler output into one bounded scrubbed summary.
  - `bash_shell_output(result)` — extract `stdout`/`stderr` (or result text) for
    `TOOL_SHELL_OUTPUT`.
  - `_tool_event(...)` — build a `SessionEvent` carrying call id, name, text, arguments and error.
- Track per-turn state on `ClaudeAgentSession`:
  - `_emitted_tool_starts` / `_emitted_tool_completes` / `_emitted_shell_outputs` sets keyed by
    `tool_use_id` for strict dedupe.
  - `_tool_names_by_id` for completion events that only carry a result block.
  - `_pending_tool_use_ids` queue so the in-process host MCP bridge (which receives only
    `handler(args)`) can claim the same `tool_use_id` the `ToolUseBlock` recorded.
  - Reset all of the above at `run_turn` start and in `finally`.
- Wire emission:
  - `_consume`: `ToolUseBlock` → `_emit_tool_start`; `UserMessage` `ToolResultBlock` →
    `_emit_tool_complete`.
  - `_on_pre_tool_use`: emit start after the host allows the call (deduped).
  - `_on_post_tool_use` / `_on_post_tool_use_failure`: emit complete with `tool_response` / error.
  - `HostToolBridge.make_handler`: claim the pending id, emit start before `invoke_host_tool`,
    emit complete (success or `handler_error`) afterwards.
- Every text/JSON payload passes through `self._scrubber`.

## Security Note: no `ASSISTANT_TOOL_CALL_DELTA`

`input_json_delta` arrives in arbitrary fragments and the `Scrubber` matches whole registered
literals and whole token shapes. A credential split across two fragments is clean in each half, so
per-delta emission would leak it. Because Issue #63 makes this event optional, it is not emitted;
`TOOL_EXECUTION_START.arguments_json` carries the fully scrubbed arguments instead.

## Guardrails

- No behavior change to `PreToolUse`, `can_use_tool`, read-only denial, hook skipping for host
  tools, `_registered_tool_calls`, pause/abort, or the fork/handshake path.
- Bounded `text` summaries, bounded shell output, and bounded argument JSON prevent log explosion.
- Only the plugin source and its tests plus spec artifacts change; no Go or unrelated files.

## Verification

- Red tests first in `plugins/sofa-harness-claude/tests/test_sdk_backend.py` covering Bash, Read,
  host MCP success/failure, dedupe between hook and stream paths, scrubbing, and truncation.
- Run `pytest` in an isolated `/tmp` venv with `cache_dir` under `/tmp`.
