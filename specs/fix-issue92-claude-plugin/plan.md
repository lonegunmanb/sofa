# Implementation Plan: Claude Harness 2.1.x Tool Safety, Context Discovery, and Sub-Agent Isolation

**Feature Directory**: `specs/fix-issue92-claude-plugin/`

## Approach

1. Extend the static tool tables in `plugins/sofa-harness-claude/src/sofa_harness_claude/sdk_backend.py` for Claude Code 2.1.x inventory, read-only denials, and static read-tool classification; share the `Bash`/`PowerShell` command-preview extraction.
2. Add a session-scoped, once-per-session `get_context_usage()` probe invoked immediately after `_ensure_client()` on the first `run_turn`. Use `asyncio.wait_for(..., timeout=5.0)`, ignore exceptions and non-positive values, and cache the result. Reconcile discovered values against resolved HCL limits without changing `resolve_claude_compact_limits()`.
3. Add sub-agent read isolation in the PreToolUse/PostToolUse/PostToolUseFailure hooks using `input_data.get("agent_id")`, and track skipped sub-agent read tool-use IDs in the event consumer so `TOOL_EXECUTION_COMPLETE` is suppressed while parent reads and sub-agent mutating/exec/unspecified calls remain unchanged.
4. Add deterministic offline unit tests in `plugins/sofa-harness-claude/tests/test_sdk_backend.py` covering every acceptance scenario, following Red-Green-Refactor.
5. Run `UV_PROJECT_ENVIRONMENT=/tmp/uv-venv uv run pytest -q` from `plugins/sofa-harness-claude` and record evidence in `summary.md` and `/.sofa/artifacts/summary.md`.

## Constitution Check

- **I. Spec-First Delivery**: `spec.md`, `plan.md`, and `tasks.md` are authored before production edits. PASS.
- **II. Strict TDD**: failing tests are added before implementation and then made green. PASS.
- **III. Pure Core & Real-Dependency Boundaries**: changes stay in the plugin's pure tool-classification/session boundary and are covered by fast offline unit tests. PASS.
- **IV. Runtime Enforcement Over Prompt Trust**: read-only denials and sub-agent isolation are enforced in plugin hooks and event emission, not prompts. PASS.
- **V. Parity & Traceability**: all behavior is deterministic and mapped to acceptance scenarios and tests. PASS.
- **VI. Research-First & Surgical Sizing**: inspected the installed `claude-agent-sdk` `ContextUsageResponse` shape and existing plugin tests; no shared runtime or other plugin is touched. PASS.

## Complexity Tracking

No constitutional exception is required.
