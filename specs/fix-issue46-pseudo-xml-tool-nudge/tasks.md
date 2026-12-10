# Tasks: Targeted pseudo-XML nudge and eager Claude host tools (Issue #46)

**Feature Directory**: `specs/fix-issue46-pseudo-xml-tool-nudge/`

**Scope**: `internal/session` turn loop, `plugins/sofa-harness-claude` tool exposure.

## Phase 1 — Investigate (no code)

- [x] T001 Read `internal/session/runner.go`, `gates.go`, `watchdog.go`, `protocol_tools.go`, `arbitration.go` and map how a no-tool turn increments `protocolAttempts`.
- [x] T002 Inspect `claude-agent-sdk` v0.2.190 and the bundled Claude Code CLI strings; confirm `ToolSearch` / `ENABLE_TOOL_SEARCH` / deferred MCP discovery are the source of the hallucinated helper.
- [x] T003 Read `plugins/sofa-harness-claude` `auth.py`, `sdk_backend.py` and the SDK options (`allowed_tools`, `disallowed_tools`, `strict_mcp_config`) to find the minimal exposure fix.

## Phase 2 — Red: failing tests

- [x] T004 Add `TestDetectPseudoToolCall` (all four markers, mixed case, `ToolSearch`, plain prose, empty, precedence).
- [x] T005 Add `TestPseudoToolCallNudgePrompt` and `...DefaultsTerminalTool` asserting the forbidden syntax, the named human tools and the phase terminal tool.
- [x] T006 Add `TestWorkPhaseSendsTargetedNudgeForPseudoToolXML`, `...ForStreamedToolSearchMention` and `...SkipsPseudoToolNudgeAfterStructuredCall` end-to-end through `RunWorkPhase`.
- [x] T007 Update `test_sdk_backend.py` expectations (`select_disallowed_tools(default) == ["ToolSearch"]`) and add `test_tool_search_is_denied_in_every_mode`.
- [x] T008 Add `test_child_env_pins_eager_tool_loading` (default `false`, `harness_env` override wins).
- [x] T009 Run the new tests and record the red evidence (missing helpers / `ToolSearch` not denied / env key absent).

## Phase 3 — Green: minimal implementation

- [x] T010 Create `internal/session/pseudo_tool.go` with `pseudoToolCallTrigger`, `detectPseudoToolCall`, `describe`, `pseudoToolCallNudgePrompt`, `turnAssistantText`.
- [x] T011 Add `NativeTerminalTool` to `turnLoopParams`.
- [x] T012 Capture assistant text per turn in `driveTurnLoop` via an `OnEvent` wrapper over `EventAssistantMessage` / `EventAssistantMessageDelta`, resetting the builder each turn.
- [x] T013 Change `runOneTurn` to return `runtime.TurnSummary` and compute `pseudoTrigger` from `FinalContent` + streamed text.
- [x] T014 Override `nextPrompt` with the targeted nudge after the protocol switch, gated on `BusinessToolCalls == 0 && CheckpointCalls == 0`, without changing the attempts bound.
- [x] T015 Wire `NativeTerminalTool` at all five phase drivers (Work, QC, Arbitrator, work negotiation, QC negotiation).
- [x] T016 Add `customTerminateToolName` so work phases with a custom terminate binding name the real completion tool.
- [x] T017 Set `ENABLE_TOOL_SEARCH=false` in `resolve_auth`'s `child_env` before `harness_env` overrides.
- [x] T018 Add `ALWAYS_DENIED_TOOLS = ("ToolSearch",)` and merge it into `select_disallowed_tools` for every mode.

## Phase 4 — Verify & document

- [x] T019 `gofmt -l internal/session` is empty; `go vet ./internal/session/` and `go test ./internal/session/ -count=1` pass.
- [x] T020 `plugins/sofa-harness-claude` Python suite passes (82 tests) with the harness site-packages on the interpreter path.
- [x] T021 Confirm no out-of-scope package was modified (`internal/sandbox/**`, `internal/harness/runtime/**`, `internal/worker/runner/**`, `internal/planner/**`, `internal/applyeval/**`, `internal/diverge/**`).
- [x] T022 Run `go run ./scripts/check-go-quality.go` and record the result.
- [x] T023 Write this slice's summary to `/.sofa/artifacts/summary.md`.
