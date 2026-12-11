# feat(Issue #63): Claude Harness Tool Observability

## Problem

`plugins/sofa-harness-claude` never emits `SESSION_EVENT_KIND_TOOL_EXECUTION_START`,
`SESSION_EVENT_KIND_TOOL_EXECUTION_COMPLETE`, or `SESSION_EVENT_KIND_TOOL_SHELL_OUTPUT`.
The host projects only `SessionEvent.text` into `LogEvent` (`internal/worker/daemon/daemon.go`),
so every tool call in a Claude run is invisible in the WebUI log stream. Arguments and
results never reach the operator, and Bash shell output is missing entirely.

## Required Behavior

1. **Tool execution start**
   - Emit exactly one scrubbed `TOOL_EXECUTION_START` per `tool_use_id`, sourced from the first of
     `ToolUseBlock` / `PreToolUse` / host MCP invocation that observes the call.
   - Populate `tool_call_id`, `tool_name` (host tools restored from `mcp__sofa__<name>`), the
     scrubbed `arguments_json` snapshot, and a concise readable `text` summary:
     `command` for `Bash`, `file_path` for `Read`/`Edit`/`Write`/`MultiEdit`,
     `pattern` for `Grep`/`Glob`, compact JSON for every other/host tool.
2. **Tool execution complete**
   - Emit exactly one scrubbed `TOOL_EXECUTION_COMPLETE` per `tool_use_id`, sourced from the first of
     `PostToolUse` / `PostToolUseFailure` / `ToolResultBlock` / host tool return that observes it.
   - Populate `tool_call_id`, `tool_name`, a truncated scrubbed result summary in `text`, and
     `error_message` on failure.
   - For `Bash`, additionally emit scrubbed `TOOL_SHELL_OUTPUT` with truncated output text so shell
     observability matches the copilot harness.
3. **Optional argument streaming — intentionally omitted**
   - `input_json_delta` fragments are streamed incrementally, so a credential split across two
     deltas cannot be detected by the scrubber (each fragment looks clean). Emitting
     `ASSISTANT_TOOL_CALL_DELTA` would therefore create a secret-leak vector, so this optional
     event is deliberately not emitted; the scrubbed `arguments_json` on `TOOL_EXECUTION_START`
     already gives the UI the complete arguments.
4. **Security gates unchanged**
   - `PreToolUse` host decisions, `can_use_tool`, read-only write/sub-agent denial, secret scrubbing,
     pause/abort and `_registered_tool_calls` accounting must behave exactly as before.
5. **Strict deduplication**
   - Repeated observations of the same `tool_use_id` never emit duplicate start, complete, or shell
     output events. Hook-only observations (no `ToolUseBlock`) still emit once.

## Acceptance Scenarios

- A `Bash` call emits one scrubbed start (`text` = command), one complete, and one shell output with
  stdout/stderr; a secret in the command or output is `[REDACTED]`.
- A `Read` call emits one start (`text` = file path) and one complete (`text` = truncated content).
- A host `mcp__sofa__*` call emits one start and one complete under the restored name, including a
  failure path that carries `error_message` and no shell output.
- Feeding the same tool use through both the hook and the message-stream paths deduplicates to one
  start and one complete.
- `text` and shell output are truncated to bounded sizes.
