# Feature Specification: Targeted corrective nudge for pseudo-XML tool calls and eager Claude host tools (Issue #46)

**Feature Directory**: `specs/fix-issue46-pseudo-xml-tool-nudge/`

**Created**: 2026-12-10

**Status**: Implemented by this slice

**Issue**: GitHub Issue #46 — "bug(session,harness-claude): QC model emits raw `<tool_use>` XML /
ToolSearch text and exhausts max_protocol_attempts"

## Problem

Two independent defects make a QC (or any) turn fail with
`ErrProtocolAttemptsExhausted` even though the model produced a plausible answer:

1. **Session turn loop is syntax-blind.** `driveTurnLoop` only checks whether host tools ran during
   the turn (`TurnAccounting.BusinessToolCalls` / `CheckpointCalls`). When the model prints
   `<tool_use>{"name":"sofa_qc_submit_verdict", ...}</tool_use>`, `<tool_call>`, `<function=...>`
   or narrates "I will call `ToolSearch`" as **plain text**, zero tools run, and the loop simply
   re-sends the generic continuation prompt until `max_protocol_attempts` is spent. The model is
   never told what it did wrong.
2. **Claude harness exposes deferred tool discovery.** `claude-agent-sdk` / Claude Code CLI can
   defer MCP tool schemas behind a synthetic `ToolSearch` helper (`ENABLE_TOOL_SEARCH`). sofa
   already exposes every `mcp__sofa__*` host tool eagerly, so the helper adds nothing but invites
   exactly the hallucination above.

## Scope

In scope:

- `internal/session/pseudo_tool.go` (new detection + nudge helpers)
- `internal/session/runner.go` (turn-loop wiring, all five phase call sites)
- `internal/session/pseudo_tool_test.go`, `internal/session/pseudo_tool_nudge_test.go` (new)
- `plugins/sofa-harness-claude/src/sofa_harness_claude/auth.py`
- `plugins/sofa-harness-claude/src/sofa_harness_claude/sdk_backend.py`
- `plugins/sofa-harness-claude/tests/test_auth_and_proxy.py`
- `plugins/sofa-harness-claude/tests/test_sdk_backend.py`
- `specs/fix-issue46-pseudo-xml-tool-nudge/` (this directory)

Out of scope (owned by parallel workers #45/#47, never touched): `internal/sandbox/**`,
`internal/harness/runtime/**`, `internal/worker/runner/**`, `internal/planner/**`,
`internal/applyeval/**`, `internal/diverge/**`. Also out of scope: suspended Stage 7 Track A
(`082`–`093`) IM types, every other Go package and Vue component, `.git/` and `.sofa/` control
files.

## User Scenarios & Testing

### User Story 1 — the model is corrected, not silently retried (Priority: P0)

As an operator whose QC turn printed pseudo-XML, I want the very next prompt to explain that XML
tool tags and `ToolSearch` are invalid and to name the real terminal tool, so the turn recovers
instead of burning every protocol attempt on the same mistake.

**Acceptance**

1. A turn whose assistant text (final content or streamed deltas) contains `<tool_use>`,
   `<tool_call>`, `<function=` or `ToolSearch` and that ran no business/checkpoint tool produces a
   corrective `nextPrompt` instead of the generic continuation prompt.
2. The corrective prompt forbids `<tool_use>`, `<tool_call>`, `<function=...>` and `ToolSearch`,
   and names `sofa_checkpoint`, `sofa_pause_for_human`, `sofa_request_decision` plus the phase's
   native terminal tool (work: `sofa_complete_work` or the configured custom terminate tool; QC:
   `sofa_qc_submit_verdict`; arbitration: `sofa_arbitrator_submit_opinion`; work negotiation:
   `sofa_qc_respond_review`; QC negotiation: `sofa_qc_resolve_disputes`).
3. A turn that **did** make a structured tool call is never nudged, even if its prose also
   contains the XML markers (e.g. quoting a log line).
4. The nudge consumes one protocol attempt like any other non-productive turn, so the existing
   `max_protocol_attempts` bound still terminates runaway loops.

### User Story 2 — Claude host tools are always eagerly visible (Priority: P1)

As an operator running the `sofa-harness-claude` plugin, I want `mcp__sofa__*` host tools offered
directly, so the model has no reason to reach for `ToolSearch`.

**Acceptance**

1. The SDK child environment pins `ENABLE_TOOL_SEARCH=false`, disabling deferred tool discovery.
2. `ToolSearch` is denied in every permission mode, which removes it from the model's context
   (defence in depth if the CLI ignores the env var).
3. An explicit `harness_env` value for `ENABLE_TOOL_SEARCH` still wins, so operators can opt back
   into tool search without a code change.

## Functional Requirements

- **FR-1** `detectPseudoToolCall(text)` is case-insensitive and returns the first matching marker
  in the order `<tool_use>`, `<tool_call>`, `<function=`, `toolsearch`; returns "none" otherwise.
- **FR-2** Detection input is the concatenation of `runtime.TurnSummary.FinalContent` and every
  `EventAssistantMessage` / `EventAssistantMessageDelta` text captured for that turn.
- **FR-3** The nudge is applied **after** the protocol switch so it overrides generic reminders,
  and only when `BusinessToolCalls == 0 && CheckpointCalls == 0`.
- **FR-4** `NativeTerminalTool` is carried on `turnLoopParams` and set by all five phase drivers.
- **FR-5** `customTerminateToolName` resolves a `terminate` tool binding for work phases that bind
  a custom completion tool, falling back to `ToolSofaCompleteWork`.
- **FR-6** Claude child env sets `ENABLE_TOOL_SEARCH=false` before `harness_env` overrides are
  applied.
- **FR-7** `ALWAYS_DENIED_TOOLS = ("ToolSearch",)` is merged into `select_disallowed_tools` for
  every mode, including read-only.

## Edge Cases

- Empty assistant text → no trigger, generic prompt unchanged.
- Marker present only in a tool *result* / error string that is not assistant text → no trigger.
- Stream-only harness (deltas, empty `FinalContent`) → still detected.
- Custom terminate tool binding → nudge names the binding's effective name, not
  `sofa_complete_work`.
- Model prints pseudo-XML **and** runs a real tool in the same turn → no nudge (the real call
  counts as progress).

## Success Criteria

1. `go test ./internal/session/ -count=1` passes, including the new detection, prompt-content and
   end-to-end nudge assertions.
2. `plugins/sofa-harness-claude` Python suite passes with the new defaults (`ENABLE_TOOL_SEARCH`
   pinned, `ToolSearch` denied).
3. `go run ./scripts/check-go-quality.go` passes.
