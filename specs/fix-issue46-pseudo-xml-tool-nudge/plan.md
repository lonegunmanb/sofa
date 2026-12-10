# Implementation Plan: Targeted pseudo-XML nudge and eager Claude host tools (Issue #46)

## Constitution Check

| Principle | Verification |
| --- | --- |
| I. Spec-First | `spec.md` → `plan.md` → `tasks.md` written under `specs/fix-issue46-pseudo-xml-tool-nudge/` before the code change. |
| II. Strict TDD | `pseudo_tool_test.go` / `pseudo_tool_nudge_test.go` and the Python assertions were added first and observed red for the expected reasons. |
| III. Pure Core & Boundaries | Detection and prompt building are pure functions in `internal/session`; no `os/exec`, container CLI or Dapr coupling added. |
| IV. Runtime Enforcement | The fix only improves prompt hygiene; no gate, epoch, branch-ownership or QC pass/fail rule is weakened, and the `max_protocol_attempts` bound is preserved. |
| V. Parity/Traceability | The five phase drivers all pass their real terminal tool, so work/QC/arbitration/negotiation stay aligned with the contract docs. |
| VI. Research & Sizing | `claude-agent-sdk` v0.2.190, the bundled Claude Code CLI strings (`ToolSearch`, `ENABLE_TOOL_SEARCH`) and the existing `RetryExecutor`/`GateController` flow were inspected before editing; no `golden` capability is re-implemented. |

## Architecture

### `internal/session/pseudo_tool.go` (new)

```
pseudoToolCallTrigger  ("" | "<tool_use>" | "<tool_call>" | "<function=" | "toolsearch")
detectPseudoToolCall(text)          case-insensitive, first match wins
(t).describe()                      human-readable marker for the prompt
pseudoToolCallNudgePrompt(t, tool)  forbids XML/ToolSearch, names checkpoint/human/terminal tools
turnAssistantText(final, streamed)  joins trimmed halves, tolerates either being empty
```

### `internal/session/runner.go`

```
turnLoopParams
  + NativeTerminalTool string

driveTurnLoop
  turnText strings.Builder                 accumulate assistant text per turn
  p.OnEvent wrapper                        append EventAssistantMessage / ...Delta, then forward
  turnText.Reset()                         before each runOneTurn
  summary, err := runOneTurn(...)          now returns runtime.TurnSummary (was discarded)
  pseudoTrigger := detectPseudoToolCall(turnAssistantText(summary.FinalContent, turnText.String()))
  after the protocol switch:
    if pseudoTrigger != none && BusinessToolCalls == 0 && CheckpointCalls == 0
      nextPrompt = pseudoToolCallNudgePrompt(pseudoTrigger, p.NativeTerminalTool)
  protocolAttempts bound unchanged

runOneTurn                               returns p.RetryExec.RunTurnWithRetryAndWatchdog(...) directly
customTerminateToolName(bindings)        first Terminate binding's EffectiveName(), else sofa_complete_work
```

Call sites:

| Phase | `NativeTerminalTool` |
| --- | --- |
| Work | `customTerminateToolName(cfg.ToolBindings)` when `hasTerminate`, else `ToolSofaCompleteWork` |
| QC | `ToolSofaQCSubmitVerdict` |
| Arbitration | `ArbitratorOpinionToolName` (`sofa_arbitrator_submit_opinion`) |
| Work negotiation | `ToolSofaQCRespondReview` |
| QC negotiation | `ToolSofaQCResolveDisputes` |

Ordering note: the override is placed **after** the `switch` and **before** the
`protocolAttempts > MaxProtocolAttempts` check, so the targeted nudge beats the generic
continuation/checkpoint reminders while still counting the turn against the bound.

### `plugins/sofa-harness-claude/src/sofa_harness_claude/auth.py`

`resolve_auth` now sets `child_env["ENABLE_TOOL_SEARCH"] = "false"` next to
`ENABLE_CLAUDEAI_MCP_SERVERS`. The existing `harness_env` copy loop runs afterwards and skips only
proxy/`CLAUDE_CONFIG_DIR` keys, so an explicit `ENABLE_TOOL_SEARCH` override still wins.

### `plugins/sofa-harness-claude/src/sofa_harness_claude/sdk_backend.py`

```
ALWAYS_DENIED_TOOLS = ("ToolSearch",)
select_disallowed_tools = sorted(excluded ∪ ALWAYS_DENIED_TOOLS ∪ (read-only denials))
```

## Testing Strategy (Tier 1)

- `TestDetectPseudoToolCall` — table-driven over all four markers, mixed case, `ToolSearch`
  casing, plain prose, empty string, precedence order.
- `TestPseudoToolCallNudgePrompt` / `...DefaultsTerminalTool` — prompt forbids XML/ToolSearch,
  names checkpoint/human tools and the given (or default) terminal tool, and does not contain the
  generic continuation text.
- `TestWorkPhaseSendsTargetedNudgeForPseudoToolXML` — end-to-end through `RunWorkPhase` with a
  scripted session: pseudo-XML final content pins the nudge into `prompts[1]` and the loop still
  terminates with `ErrProtocolAttemptsExhausted` at the configured bound.
- `TestWorkPhaseSendsTargetedNudgeForStreamedToolSearchMention` — stream-only delta text is
  detected.
- `TestWorkPhaseSkipsPseudoToolNudgeAfterStructuredCall` — a real `sofa_checkpoint` call in the
  same turn suppresses the nudge and keeps the generic continuation prompt.
- Python: `test_tool_search_is_denied_in_every_mode`, updated default-mode expectation, and
  `test_child_env_pins_eager_tool_loading` (default `false`, `harness_env` override wins).

## Files

| File | Change |
| --- | --- |
| `internal/session/pseudo_tool.go` | new detection + nudge helpers |
| `internal/session/pseudo_tool_test.go` | new Tier 1 unit tests |
| `internal/session/pseudo_tool_nudge_test.go` | new end-to-end turn-loop tests |
| `internal/session/runner.go` | text capture, nudge override, terminal-tool wiring |
| `plugins/sofa-harness-claude/src/sofa_harness_claude/auth.py` | pin `ENABLE_TOOL_SEARCH=false` |
| `plugins/sofa-harness-claude/src/sofa_harness_claude/sdk_backend.py` | always deny `ToolSearch` |
| `plugins/sofa-harness-claude/tests/test_sdk_backend.py` | denial assertions |
| `plugins/sofa-harness-claude/tests/test_auth_and_proxy.py` | env pin + override assertions |

## Verification

1. `gofmt -l internal/session` → empty.
2. `go vet ./internal/session/` → clean.
3. `go test ./internal/session/ -count=1` → ok.
4. `python -m pytest` in `plugins/sofa-harness-claude` → all green.
5. `go run ./scripts/check-go-quality.go` → exit 0.
