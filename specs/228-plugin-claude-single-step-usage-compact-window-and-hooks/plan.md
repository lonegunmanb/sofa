# Plan — Slice 228

## Technical Context

- Protocol source of truth: `proto/sofa/harness/v1/harness.proto` (Slice 219) and the
  generated `plugins/sofa-harness-claude/src/sofa_harness_claude/proto/sofa/harness/v1/harness_pb2.py`.
- Primary implementation files:
  - `plugins/sofa-harness-claude/src/sofa_harness_claude/backend.py`
  - `plugins/sofa-harness-claude/src/sofa_harness_claude/servicer.py`
  - `plugins/sofa-harness-claude/src/sofa_harness_claude/sdk_backend.py`
- Primary test files:
  - `plugins/sofa-harness-claude/tests/test_sdk_backend.py`
  - `plugins/sofa-harness-claude/tests/test_servicer.py`
  - Shared offline callback fixture: `plugins/sofa-harness-claude/tests/conftest.py`
- Claude SDK: `claude-agent-sdk==0.2.190` (locked in `uv.lock`). Its hook map is
  serialized generically, so registering `"PostCompact"` passes through to the CLI.

## Approach (Red → Green → Refactor)

1. **Red — tests first**
   - Add the five blueprint acceptance tests to `tests/test_sdk_backend.py`:
     - `test_single_step_context_pressure_ignores_result_message_cumulative_sum`
     - `test_subagent_parent_tool_use_id_filtered_from_context_pressure`
     - `test_auto_compact_window_env_injected`
     - `test_post_compact_emits_compaction_completed_once`
     - `test_tool_category_and_post_tool_additional_context`
     - `test_post_tool_ack_precedes_complete_event_and_preserves_one_time_advisory`
     - `test_failed_post_tool_ack_precedes_complete_event_and_returns_context`
   - Add servicer contract tests to `tests/test_servicer.py` covering:
     - `GetCapabilities` inline feedback + post-tool context support.
     - `OpenSession` forwarding `context_window_tokens` and `auto_compact_token_limit`.
     - `PreToolUseRequest.tool_category` / `command_preview` flowing from the backend.
     - `PostToolUseAck.additional_context` flowing back into `post_tool_use` return value.
     - `post_tool_use` frame emitted before `TOOL_EXECUTION_COMPLETE` for hooked tools.
   - Extend `RecordingCallbacks` (and, if needed, `ScriptedFakeSession`) with
     backward-compatible optional recording fields so existing assertions remain intact.
   - Run `uv run pytest -v` and confirm failures are due to missing fields/functions.

2. **Green — minimal implementation**
   - `backend.py`:
     - Add `context_window_tokens` and `auto_compact_token_limit` to `SessionOpenParams`.
     - Update `TurnCallbacks.pre_tool_use` with optional `tool_category` /
       `command_preview`, and `TurnCallbacks.post_tool_use` to return `str`.
   - `servicer.py`:
     - Report `DENY_FEEDBACK_MODE_INLINE` and `supports_post_tool_context=True`.
     - Forward the two window fields from `OpenSessionRequest` into `SessionOpenParams`.
     - Forward `tool_category` / `command_preview` in `PreToolUseRequest` and return
       `PostToolUseAck.additional_context` from `_StreamTurnCallbacks.post_tool_use`.
   - `sdk_backend.py`:
     - Add pure helpers `resolve_claude_compact_limits`, `classify_claude_tool`,
       `extract_single_step_context_tokens`, and hook-formatting helpers.
     - Extend `ClaudeRuntime` with `reported_window_tokens` and
       `effective_auto_compact_limit`; apply env override in `build_claude_runtime`.
     - In `_consume`, emit `CONTEXT_PRESSURE` only for main-session `AssistantMessage`
       usage and emit `COMPACTION_COMPLETED` from `compact_boundary` system messages;
       deduplicate with a per-turn flag also set by the `PostCompact` hook.
     - Register `PostCompact` in `_client_options`.
     - In both `_on_post_tool_use` and `_on_post_tool_use_failure`, await
       `_report_tool_use` (the explicit `PostToolUseAck`) before `_emit_tool_complete`,
       then forward scrubbed non-empty `additional_context` through the matching
       `PostToolUse` / `PostToolUseFailure` `hookSpecificOutput` and return `{}` when
       empty. Keep the stream-only completion fallback and event deduplication intact.

3. **Refactor — keep functions small and cohesive**
   - Extract small helpers rather than growing `_consume`, `_on_pre_tool_use`, or
     `build_claude_runtime`. Keep all production functions focused and readable, and
     preserve existing behavior for tool observability, read-only gating, fork/resume,
     and credential scrubbing.

4. **Verification**
   - `(cd plugins/sofa-harness-claude && uv run pytest -v)`
   - `go run ./scripts/check-go-quality.go`
   - Confirm no production Go file was modified and no out-of-scope paths were touched.
   - Write `/.sofa/artifacts/summary.md`.

## Constitution Check

- **Spec-first**: This `spec.md` + `plan.md` + `tasks.md` are authored before production
  code changes.
- **TDD**: Every story is covered by failing tests first, then minimal implementation,
  then refactor with tests kept green.
- **Pure core + real boundaries**: Resolution and classification helpers are pure;
  servicer streaming and SDK hook wiring are tested through offline contract tests with
  the real protobuf message types.
- **Runtime enforcement**: No prompt-only enforcement is introduced; window injection and
  context pressure telemetry are deterministic plugin behaviors, while host policy stays
  in `nib/session`.
- **Parallel isolation**: Changes are restricted to `plugins/sofa-harness-claude/**` and
  `specs/228-plugin-claude-single-step-usage-compact-window-and-hooks/**`.

## Complexity Tracking

No violations. Python plugin code is additionally kept small by separating the pure
resolution/classification/event helpers; the repository Go quality gate remains green.
