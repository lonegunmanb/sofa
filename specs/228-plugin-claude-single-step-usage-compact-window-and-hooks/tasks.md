# Tasks — Slice 228

- [x] T001 Create Spec-First artifacts (`spec.md`, `plan.md`, `tasks.md`) for Slice 228 under `specs/228-plugin-claude-single-step-usage-compact-window-and-hooks/`.
- [x] T002 Red: add failing tests in `plugins/sofa-harness-claude/tests/test_sdk_backend.py` for single-step context pressure (ignoring `ResultMessage`), sub-agent filtering, `CLAUDE_CODE_AUTO_COMPACT_WINDOW` injection, `PostCompact`/`compact_boundary` dedup, and tool category/`command_preview`/`PostToolUse.additionalContext`.
- [x] T003 Red: extend `plugins/sofa-harness-claude/tests/test_servicer.py` and/or `tests/conftest.py` to verify `GetCapabilities` (`INLINE` + `supports_post_tool_context`), `OpenSession` window forwarding, `PreToolUseRequest` category/preview, and `PostToolUseAck.additional_context` round-trip; run pytest and confirm expected failures.
- [x] T004 Implement `SessionOpenParams` window fields and `TurnCallbacks` protocol additions in `plugins/sofa-harness-claude/src/sofa_harness_claude/backend.py`.
- [x] T005 Implement capabilities, `OpenSession` forwarding, `PreToolUseRequest` category/preview, and `PostToolUseAck.additional_context` return in `plugins/sofa-harness-claude/src/sofa_harness_claude/servicer.py`.
- [x] T006 Implement `resolve_claude_compact_limits`, `classify_claude_tool`, `extract_single_step_context_tokens`, `CLAUDE_CODE_AUTO_COMPACT_WINDOW` injection, main-session `CONTEXT_PRESSURE`, `PostCompact` + `compact_boundary` dedup, and `PostToolUse` hook `additionalContext` in `plugins/sofa-harness-claude/src/sofa_harness_claude/sdk_backend.py`.
- [x] T007 Green: run `(cd plugins/sofa-harness-claude && uv run pytest -v)` and ensure all existing and new tests pass.
- [x] T008 Refactor: review new helpers and hook wiring for clarity and isolation without changing behavior; re-run pytest.
- [x] T009 Run `go run ./scripts/check-go-quality.go` and confirm the repo quality gate passes.
- [x] T010 Update all tasks to `[x]` and write a concise factual summary to `/.sofa/artifacts/summary.md`.
- [x] T011 Red: add `test_post_tool_ack_precedes_complete_event_and_preserves_one_time_advisory` and `test_failed_post_tool_ack_precedes_complete_event_and_returns_context` plus the servicer frame-order regression test; confirm failures.
- [x] T012 Green: in `sdk_backend.py`, await the explicit post-tool acknowledgement before emitting `TOOL_EXECUTION_COMPLETE` for both success and failure, and forward scrubbed non-empty failed-tool context through `PostToolUseFailure` (`{}` when empty), preserving stream-only fallback and deduplication.
- [x] T013 Re-run the full Claude pytest suite and `go run ./scripts/check-go-quality.go`; both pass.
- [x] T014 Update `spec.md`, `plan.md`, `summary.md`, and `/.sofa/artifacts/summary.md` with the rework evidence.
