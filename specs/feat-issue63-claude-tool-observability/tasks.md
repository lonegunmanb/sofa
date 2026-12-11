# Tasks: Claude Harness Tool Observability

## Red

- [x] Add a Bash tool-call test asserting one scrubbed `TOOL_EXECUTION_START` with the command summary, one `TOOL_EXECUTION_COMPLETE`, and one `TOOL_SHELL_OUTPUT` with stdout/stderr.
- [x] Add a `Read` tool-call test asserting the file-path start summary and truncated result summary.
- [x] Add a host MCP tool test (success and `handler_error`) asserting restored name, one start/one complete, `error_message` on failure, and no shell output.
- [x] Add hook/stream deduplication tests (same `tool_use_id` via both paths → one start and one complete).
- [x] Add scrubbing and truncation tests for arguments, result text, and shell output.
- [x] Evaluate `input_json_delta` → `ASSISTANT_TOOL_CALL_DELTA`: rejected because a credential split across delta fragments is invisible to the `Scrubber` (documented in `spec.md`/`plan.md`); no delta test retained.

## Green

- [x] Add summary/extraction helpers and the `_tool_event` builder.
- [x] Add per-turn dedupe and pending-tool-use state to `ClaudeAgentSession`.
- [x] Emit start/complete/shell output from `_consume` (`ToolUseBlock`/`UserMessage`), `_on_pre_tool_use`, `_on_post_tool_use`, `_on_post_tool_use_failure`.
- [x] Emit start/complete from `HostToolBridge.make_handler` using the claimed `tool_use_id`.
- [x] Deliberately skip `ASSISTANT_TOOL_CALL_DELTA` (split-secret leak risk); keep `arguments_json` on the start event.
- [x] Keep every security gate and hook decision path unchanged.

## Verify

- [x] Run the Claude harness pytest suite in the isolated venv.
- [x] Write the artifact summary.
