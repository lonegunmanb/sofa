# Feature Specification: Gate 2 must keep human-escalation tools callable (Issue #39)

**Feature Directory**: `specs/fix-issue39-gate2-human-tools/`

**Issue**: GitHub Issue #39 — `bug(session,gates): allow human-decision/pause/escalate tools when checkpointPending is true`

## Problem

`GateController` Gate 2 (`checkpointPending`) locks every tool except `sofa_checkpoint` until a
periodic checkpoint succeeds. That includes the human-escalation protocol tools. When the checkpoint
itself is stuck on a host-side problem (Git checkpoint/push failure, unreadable artifact directory,
…), the Agent can neither make progress nor ask the human operator for help, so it dead-loops on
`sofa_checkpoint` until the protocol attempts are exhausted.

## Scope

In scope:

- `internal/session/gates.go` — exempt the human-escalation/decision/pause/board-reply tools from
  Gate 2 in both `PreToolUse` (built-in/MCP path) and `WrapHostTool` (host protocol-tool path).
- `internal/session/gates_test.go` — focused unit tests for both paths.
- This spec directory.

Out of scope: every other gate (Gate 1 human pause, Gate 3 round completion, Gate 4 quota), the
checkpoint/push mechanism itself, HCL schema, web UI, and any file outside the list above. `.git/`
and `.sofa/` control files are never touched (the host owns checkpoints).

## Requirements

- **FR-1** While `checkpointPending` is `true`, `sofa_request_decision`, `sofa_pause_for_human`,
  `sofa_escalate`, and `sofa_post_message` MUST NOT be denied by Gate 2.
- **FR-2** While `checkpointPending` is `true`, regular mutating/business host tools, built-in
  shell/edit tools reported through `PreToolUse`, `sofa_complete_work`, and custom terminate tools
  MUST stay blocked by Gate 2 until `sofa_checkpoint` succeeds.
- **FR-3** The exemption must be scoped to Gate 2 only: Gate 1 (`mustPauseForHuman`), Gate 3
  (`roundComplete` / unreplied board messages / concurrent handoff barrier) and Gate 4 (quota)
  semantics are unchanged.
- **FR-4** A successful checkpoint still clears `checkpointPending` and restores every tool exactly
  as before.

## Success Criteria

- New unit tests prove the four escalation tools succeed through `WrapHostTool` while
  `checkpointPending == true`, and that `bash`/`edit` (via `PreToolUse`) and `sofa_complete_work`
  remain denied.
- `go test ./internal/session/... -count=1` and `go run ./scripts/check-go-quality.go` pass.
