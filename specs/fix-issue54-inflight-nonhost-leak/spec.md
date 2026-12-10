# Feature Specification: Anonymous non-host reservation leak (Issue #54)

**Feature Directory**: `specs/fix-issue54-inflight-nonhost-leak/`

**Issue**: GitHub Issue #54 — `fix(session,claude): prevent leaked inFlightNonHost count from blocking handoff tools`

## Problem

Claude Code can report non-host tool calls without a stable `tool_call_id`. The session gate
currently falls back to the per-RPC `hook_call_id`, but the harness generates different IDs for
`PreToolUse` (`hk-pre-*`) and `PostToolUse` (`hk-post-*`). A `PreToolUse` reservation is therefore
never released, `inFlightNonHost` grows for the rest of the turn, and the concurrency barrier rejects
every later `sofa_complete_work` / `sofa_qc_submit_verdict` as "other tool calls are still in
flight". A nil quota tracker also panics on the anonymous `PostToolUse` release path.

## Scope

In scope:

- `internal/session/gates.go`: anonymous reservations use only `ToolCallID`; empty IDs fall back to
  `anonByTool`, and `PostToolUse` guards `g.quota != nil`.
- `plugins/sofa-harness-claude/src/sofa_harness_claude/sdk_backend.py`: read-only denials happen
  before the host pre-tool callback, and a denied `can_use_tool` releases an already registered host
  reservation.
- Tier 1 Go tests in `internal/session/` and Python tests in `plugins/sofa-harness-claude/tests/`.

Out of scope:

- HCL schema, Actor topology, web UI, and all suspended Stage 7 Track A IM types (`082`–`093`).

## Requirements

- **FR-1** When `ToolCallID` is empty, `PreToolUse` and `PostToolUse` MUST NOT correlate through
  per-RPC `HookCallID`; both MUST use `anonByTool[ToolName]`.
- **FR-2** `PostToolUse` MUST NOT call `Remaining` when the quota tracker is nil.
- **FR-3** A Claude read-only session MUST deny blocked write/sub-agent tools in `_on_pre_tool_use`
  before invoking `callbacks.pre_tool_use`.
- **FR-4** If `_allow_after_pre_hook` denies a call that `PreToolUse` already registered with the
  host, the plugin MUST report `post_tool_use(..., succeeded=False, error_message=...)` for that
  reservation so `inFlightNonHost` returns to zero.

## Success Criteria

- A Go unit test with empty `ToolCallID` and mismatched `hk-pre-1` / `hk-post-2` hook IDs observes
  `ActiveToolCalls() == 0` and then successfully executes `sofa_complete_work` and
  `sofa_qc_submit_verdict`.
- A Go unit test covering `PostToolUse` with empty `ToolCallID` and a nil quota tracker does not
  panic.
- Python unit tests prove read-only pre-hook denial never reaches `callbacks.pre_tool_use` and that a
  later `can_use_tool` denial releases a registered call.
- `go run ./scripts/check-go-quality.go` passes.
