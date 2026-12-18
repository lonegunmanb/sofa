package session

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
)

var (
	outputTruncationValidationSubstrings = []string{
		"unsupported",
		"invalid value",
		"must be",
		"unknown parameter",
		"unrecognized",
	}
	outputTruncationContextSubstrings = []string{
		"incomplete",
		"reason",
		"truncated",
		"exceeded",
		"reached",
		"hit",
		"limit",
		"stopped",
	}
	outputTruncationLimitSubstrings = []string{
		"output token limit",
		"output tokens limit",
	}
	outputTruncationReasonPatterns = []*regexp.Regexp{
		regexp.MustCompile(`(?i)(?:(?:stop_|finish_)?reason["']?\s*:\s*["']?max_tokens\b|finish_reason["']?\s*:\s*["']?length\b)`),
		regexp.MustCompile(`(?i)(?:finish_reason_max_tokens|stop_reason_max_tokens)`),
	}
)

// isOutputTruncatedMessage recognizes provider messages that mean the model stopped because its
// per-turn output-token budget was exhausted. Parameter/configuration validation errors are
// rejected first so HTTP 400 errors mentioning max_output_tokens are never mistaken for truncation.
func isOutputTruncatedMessage(message string) bool {
	lower := strings.ToLower(strings.TrimSpace(message))
	if lower == "" || containsAnySubstring(lower, outputTruncationValidationSubstrings) {
		return false
	}
	if strings.Contains(lower, "max_output_tokens") &&
		containsAnySubstring(lower, outputTruncationContextSubstrings) {
		return true
	}
	if containsAnySubstring(lower, outputTruncationLimitSubstrings) {
		return true
	}
	for _, pattern := range outputTruncationReasonPatterns {
		if pattern.MatchString(lower) {
			return true
		}
	}
	return false
}

// isOutputTruncatedError accepts only internal/unspecified harness errors whose message matches the
// output-truncation matcher.
func isOutputTruncatedError(err error) bool {
	if err == nil {
		return false
	}
	var harnessErr *runtime.HarnessError
	if !errors.As(err, &harnessErr) || harnessErr == nil {
		return false
	}
	if harnessErr.Category != runtime.ErrorCategoryInternal && harnessErr.Category != runtime.ErrorCategoryUnspecified {
		return false
	}
	return isOutputTruncatedMessage(harnessErr.Message)
}

func containsAnySubstring(text string, needles []string) bool {
	for _, needle := range needles {
		if strings.Contains(text, needle) {
			return true
		}
	}
	return false
}

func emitOutputTruncationWarning(onEvent func(runtime.Event), consecutive, maxAttempts int, err error) {
	if onEvent == nil || err == nil {
		return
	}
	onEvent(runtime.Event{
		Kind:         runtime.EventSessionWarning,
		Text:         fmt.Sprintf("model output truncated; continuing in-session (%d/%d): %v", consecutive, maxAttempts, err),
		ErrorMessage: err.Error(),
	})
}

func outputTruncationContinuationPrompt(p turnLoopParams) string {
	terminalTool := strings.TrimSpace(p.NativeTerminalTool)
	prompt := outputTruncationBasePrompt(p, terminalTool)
	if p.Gates == nil {
		return prompt
	}
	if p.Gates.PauseRequested() {
		prompt = appendPromptSection(prompt, pauseReminderPrompt)
	}
	if p.Gates.CheckpointPending() {
		prompt = appendPromptSection(prompt, checkpointReminderPrompt())
	}
	if p.Gates.MustPauseForHuman() {
		prompt = appendPromptSection(prompt, humanPauseReminderPrompt())
	}
	if deferred := p.Gates.DrainDeferredInterjections(); len(deferred) > 0 {
		prompt = mergePreTurnInterjections(prompt, deferred, p.Gates.MustPauseForHuman(), p.IsQC)
	}
	return prompt
}

func outputTruncationBasePrompt(p turnLoopParams, terminalTool string) string {
	if isNegotiationTruncationPhase(p) {
		if terminalTool == "" {
			terminalTool = "the required terminal protocol tool"
		}
		return "Your previous response was truncated by the model output token limit (max_output_tokens). " +
			"Keep your output and tool arguments concise, then call " + terminalTool +
			" once with the complete decision and rationale."
	}
	if p.IsQC {
		if terminalTool == "" {
			terminalTool = ToolSofaQCSubmitVerdict
		}
		return "Your previous response was truncated by the model output token limit (max_output_tokens). " +
			"Continue from a read-only audit perspective. Split the remaining inspection into smaller steps, " +
			"keep each response concise, and finish by calling " + terminalTool + "."
	}
	return "Your previous response was truncated by the model output token limit (max_output_tokens). " +
		"Avoid oversized patches or full-file rewrites in one turn. Break the remaining edits into " +
		"smaller incremental steps, and check the current workspace state before continuing."
}

func isNegotiationTruncationPhase(p turnLoopParams) bool {
	if strings.TrimSpace(p.ProtocolReminder) != "" {
		return true
	}
	return p.Gates != nil && p.Gates.NegotiationOnly()
}

func buildTurnZeroRecoveryPrompt(initialTaskPrompt string, p turnLoopParams) string {
	prompt := appendPromptSection(initialTaskPrompt,
		"The previous attempt hit the model output token limit (max_output_tokens). Continue the original task from a fresh session. Break the remaining work into smaller incremental steps and keep each response concise.")
	if p.Gates == nil {
		return prompt
	}
	if p.Gates.PauseRequested() {
		prompt = appendPromptSection(prompt, pauseReminderPrompt)
	}
	if p.Gates.MustPauseForHuman() {
		prompt = appendPromptSection(prompt, humanPauseReminderPrompt())
	}
	return prompt
}
