package session

import (
	"fmt"
	"strings"
)

// pseudoToolCallTrigger identifies the pseudo tool-call syntax an assistant
// printed as plain text instead of invoking a native tool.
type pseudoToolCallTrigger string

const (
	pseudoToolCallNone       pseudoToolCallTrigger = ""
	pseudoToolCallUse        pseudoToolCallTrigger = "<tool_use>"
	pseudoToolCallCall       pseudoToolCallTrigger = "<tool_call>"
	pseudoToolCallFunction   pseudoToolCallTrigger = "<function="
	pseudoToolCallToolSearch pseudoToolCallTrigger = "toolsearch"
)

// detectPseudoToolCall returns the first pseudo tool-call marker found in text.
// Some models print these literals (or mention the Claude Code `ToolSearch`
// helper) instead of emitting a real tool call, which silently exhausts
// max_protocol_attempts because no host tool ever runs.
func detectPseudoToolCall(text string) pseudoToolCallTrigger {
	lower := strings.ToLower(text)
	switch {
	case strings.Contains(lower, string(pseudoToolCallUse)):
		return pseudoToolCallUse
	case strings.Contains(lower, string(pseudoToolCallCall)):
		return pseudoToolCallCall
	case strings.Contains(lower, string(pseudoToolCallFunction)):
		return pseudoToolCallFunction
	case strings.Contains(lower, string(pseudoToolCallToolSearch)):
		return pseudoToolCallToolSearch
	}
	return pseudoToolCallNone
}

func (t pseudoToolCallTrigger) describe() string {
	switch t {
	case pseudoToolCallUse:
		return "the literal `<tool_use>` XML tag"
	case pseudoToolCallCall:
		return "the literal `<tool_call>` XML tag"
	case pseudoToolCallFunction:
		return "literal `<function=...>` XML"
	case pseudoToolCallToolSearch:
		return "a `ToolSearch` mention"
	}
	return "pseudo tool-call markup"
}

// pseudoToolCallNudgePrompt builds the targeted corrective prompt sent after a
// turn that printed pseudo tool-call syntax without making any structured call.
// terminalTool names the phase's native terminal tool so the model knows which
// real call ends the phase.
func pseudoToolCallNudgePrompt(trigger pseudoToolCallTrigger, terminalTool string, names ProtocolToolNames) string {
	names = names.WithDefaults()
	terminalTool = strings.TrimSpace(terminalTool)
	if terminalTool == "" {
		terminalTool = names.Complete
	}
	return fmt.Sprintf(
		"Your previous message printed %s as plain text instead of invoking a tool. Do NOT print `<tool_use>`, `<tool_call>`, or `<function=...>` XML, and do NOT call `ToolSearch`: this harness already exposes every tool natively. Invoke the tool directly through the native tool-calling API with structured JSON arguments. Use `%s` for periodic checkpoints, `%s` / `%s` when human input is required, and `%s` to finish this phase.",
		trigger.describe(),
		names.Checkpoint,
		names.PauseForHuman,
		names.RequestDecision,
		terminalTool,
	)
}

// turnAssistantText combines the final turn summary with any streamed assistant
// text so detection works for harnesses that only emit message deltas.
func turnAssistantText(summary string, streamed string) string {
	summary = strings.TrimSpace(summary)
	streamed = strings.TrimSpace(streamed)
	switch {
	case summary == "":
		return streamed
	case streamed == "":
		return summary
	default:
		return summary + "\n" + streamed
	}
}
