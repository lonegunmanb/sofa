# Tasks: Claude Harness 2.1.x Tool Safety, Context Discovery, and Sub-Agent Isolation

**Input**: Design documents from `specs/fix-issue92-claude-plugin/`

## Phase 1: Specification

- [x] T001 Author `spec.md`, `plan.md`, and `tasks.md` for Issue #92 Parts A & C under `specs/fix-issue92-claude-plugin/`.

## Phase 2: Red Tests

- [x] T002 Add failing tests for Claude Code 2.1.x tool inventory, `PowerShell` EXEC classification, static read-tool additions, and QC read-only denials.
- [x] T003 Add failing tests for first-turn `get_context_usage()` discovery, timeout/exception fallback, caching, and `min(configured, autoCompactThreshold)`.
- [x] T004 Add failing tests for `agent_id` sub-agent read isolation in pre/post/failure hooks and `parent_tool_use_id` completion-event suppression.

## Phase 3: Green Implementation

- [x] T005 Expand `BUILTIN_TOOL_NAMES`, `READ_ONLY_DENIED_TOOLS`, `READ_TOOL_NAMES`, and classify `PowerShell` as EXEC.
- [x] T006 Implement cached `get_context_usage()` probing and conservative compact-limit reconciliation without changing `resolve_claude_compact_limits()`.
- [x] T007 Implement sub-agent read bypass in hooks and incomplete-event suppression in the event consumer while preserving read-only and non-read host gates.

## Phase 4: Verification & Closure

- [x] T008 Run `UV_PROJECT_ENVIRONMENT=/tmp/uv-venv uv run pytest -q` from `plugins/sofa-harness-claude` and verify 100% pass.
- [x] T009 Write concise summaries to `specs/fix-issue92-claude-plugin/summary.md` and `/.sofa/artifacts/summary.md`, and review the final diff.
