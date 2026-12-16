# Slice 228 Implementation Summary

Delivered Stage 12b Slice 228 in `plugins/sofa-harness-claude` with Spec-First
artifacts under `specs/228-plugin-claude-single-step-usage-compact-window-and-hooks/`.

## Delivered

- **Window propagation and compact limit:** `SessionOpenParams` carries
  `context_window_tokens` and `auto_compact_token_limit`; `OpenSession` forwards both;
  `build_claude_runtime` injects `CLAUDE_CODE_AUTO_COMPACT_WINDOW` and records
  `reported_window_tokens` / `effective_auto_compact_limit`.
- **Single-step context pressure:** only main-session `AssistantMessage` records emit
  `SESSION_EVENT_KIND_CONTEXT_PRESSURE` using that step's
  `input_tokens + cache_creation_input_tokens + cache_read_input_tokens`; sub-agent
  messages are filtered and `ResultMessage` usage never emits pressure.
- **Compaction completion:** both `PostCompact` hooks and `compact_boundary` system
  messages are detected, emitting at most one `SESSION_EVENT_KIND_COMPACTION_COMPLETED`
  event per turn.
- **Tool hooks and capabilities:** `GetCapabilities` reports `DENY_FEEDBACK_MODE_INLINE`
  and `supports_post_tool_context`; `PreToolUse` forwards `tool_category` and
  `command_preview`; post-tool additional context is scrubbed and returned through the
  matching SDK hook output.

## QC Rework

- **QC-001 (ack before completion):** `_on_post_tool_use` now awaits the explicit host
  acknowledgement (`_report_tool_use`) before emitting `TOOL_EXECUTION_COMPLETE`, so the
  host's event-fallback reconciliation cannot consume a one-time advisory first. The
  stream-only completion fallback and existing per-call event deduplication are
  unchanged.
- **QC-002 (failed-tool context):** `_on_post_tool_use_failure` now awaits the explicit
  acknowledgement before emitting the failed completion event and forwards scrubbed
  non-empty `additional_context` via
  `{"hookSpecificOutput": {"hookEventName": "PostToolUseFailure", "additionalContext": ...}}`,
  returning `{}` when the acknowledgement is empty.
- **Regression coverage:** added one-time advisory/order tests in
  `tests/test_sdk_backend.py`, the failed-tool branch in the existing hook test, and a
  `RunTurn` frame-order test in `tests/test_servicer.py`.

## Verification

- `(cd plugins/sofa-harness-claude && uv run pytest -v)` — **129 passed**.
- `go run ./scripts/check-go-quality.go` — **exit 0**, 0 issues.
- `(cd plugins/sofa-harness-agy && uv run pytest)` — **23 passed**; `uv lock --check`
  passes without rewriting the lockfile (approved one-line package-name repair already
  committed).
