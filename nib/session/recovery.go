package session

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
)

const (
	maxAutomaticSessionResetsPerEpoch = 2
	sessionRecoveryHandoffNote        = "## Corrupted Session Handoff\n\nThe previous session was closed because its conversation history was rejected as corrupted. workspace edits from prior turns remain on disk. Inspect the current workspace before continuing; the previous conversation history is not available in this fresh session."
	orphanedToolCallPattern           = "no tool output found for tool call"
	orphanedFunctionCallPattern       = "no tool output found for function call"
)

var corruptedHistorySubstrings = []string{
	"reasoning_text",
	"expected thinking or redacted_thinking",
	"invalid signature in thinking block",
	"unexpected tool_use_id found in tool_result",
	"assistant message with 'tool_calls' must be followed by tool messages",
	"tool_use ids were found without tool_result",
	orphanedToolCallPattern,
	orphanedFunctionCallPattern,
}

var outputTruncationExclusions = []string{
	"unsupported",
	"invalid value",
	"must be",
	"unknown parameter",
	"unrecognized",
}

var outputTruncationContexts = []string{
	"incomplete",
	"reason",
	"truncated",
	"exceeded",
	"reached",
	"hit",
	"limit",
	"stopped",
}

var (
	outputTruncationReasonMaxTokensRE = regexp.MustCompile(`(?i)(?:^|[^a-z0-9_])(?:stop_reason|finish_reason|reason)["']?\s*:\s*["']?max_tokens["']?(?:$|[^a-z0-9_])`)
	outputTruncationFinishLengthRE    = regexp.MustCompile(`(?i)(?:^|[^a-z0-9_])finish_reason["']?\s*:\s*["']?length["']?(?:$|[^a-z0-9_])`)
)

// isOutputTruncatedMessage recognizes provider messages that mean a single turn hit the model's
// output-token cap. Parameter/config validation errors are excluded first so HTTP 400 requests that
// merely mention max_output_tokens are never mistaken for truncation.
func isOutputTruncatedMessage(message string) bool {
	lower := strings.ToLower(strings.TrimSpace(message))
	if lower == "" {
		return false
	}
	for _, excluded := range outputTruncationExclusions {
		if strings.Contains(lower, excluded) {
			return false
		}
	}
	if strings.Contains(lower, "output token limit") || strings.Contains(lower, "output tokens limit") {
		return true
	}
	if strings.Contains(lower, "finish_reason_max_tokens") || strings.Contains(lower, "stop_reason_max_tokens") {
		return true
	}
	if outputTruncationReasonMaxTokensRE.MatchString(lower) || outputTruncationFinishLengthRE.MatchString(lower) {
		return true
	}
	if strings.Contains(lower, "incomplete response returned") &&
		(strings.Contains(lower, "max_tokens") || strings.Contains(lower, "length")) {
		return true
	}
	if !strings.Contains(lower, "max_output_tokens") {
		return false
	}
	for _, context := range outputTruncationContexts {
		if strings.Contains(lower, context) {
			return true
		}
	}
	return false
}

// isOutputTruncatedError matches only structured internal/unspecified harness errors whose message
// reports output-token truncation. Permanent categories, including ContextLimit, are excluded.
func isOutputTruncatedError(err error) bool {
	var harnessErr *runtime.HarnessError
	if !errors.As(err, &harnessErr) || harnessErr == nil {
		return false
	}
	if harnessErr.Category != runtime.ErrorCategoryInternal && harnessErr.Category != runtime.ErrorCategoryUnspecified {
		return false
	}
	return isOutputTruncatedMessage(harnessErr.Message)
}

// isCorruptedSessionHistoryError recognizes only the provider-history corruption messages that a
// fresh session can repair. A generic HTTP 400 is never recoverable by this policy.
func isCorruptedSessionHistoryError(err error) bool {
	var harnessErr *runtime.HarnessError
	if !errors.As(err, &harnessErr) || harnessErr == nil {
		return false
	}
	if !isCorruptedHistoryStatus(harnessErr) {
		return false
	}
	return isCorruptedHistoryMessage(harnessErr.Message)
}

func isCorruptedHistoryStatus(err *runtime.HarnessError) bool {
	if isPermanentRecoveryCategory(err.Category) {
		return false
	}
	if err.HTTPStatusCode == 400 {
		return true
	}
	if err.HTTPStatusCode != 0 {
		return false
	}
	return err.Category == runtime.ErrorCategoryInternal || err.Category == runtime.ErrorCategoryUnspecified
}

func isPermanentRecoveryCategory(category runtime.ErrorCategory) bool {
	switch category {
	case runtime.ErrorCategoryAuthentication,
		runtime.ErrorCategoryAuthorization,
		runtime.ErrorCategoryQuota,
		runtime.ErrorCategoryContextLimit,
		runtime.ErrorCategoryUnsupportedCapability:
		return true
	default:
		return false
	}
}

func isOrphanedToolOutputMessage(message string) bool {
	lower := strings.ToLower(message)
	return strings.Contains(lower, orphanedToolCallPattern) ||
		strings.Contains(lower, orphanedFunctionCallPattern)
}

func isOrphanedToolOutputError(err error) bool {
	var harnessErr *runtime.HarnessError
	if !errors.As(err, &harnessErr) || harnessErr == nil {
		return false
	}
	return isOrphanedToolOutputMessage(harnessErr.Message)
}

func isCorruptedHistoryMessage(message string) bool {
	lower := strings.ToLower(message)
	for _, pattern := range corruptedHistorySubstrings {
		if strings.Contains(lower, pattern) {
			return true
		}
	}
	if strings.Contains(lower, "thinking block") &&
		(strings.Contains(lower, "must be passed back") || strings.Contains(lower, "must start with")) {
		return true
	}
	return false
}

type sessionRecovery struct {
	opener          runtime.Opener
	cleanConfig     runtime.SessionConfig
	diarySummary    string
	sessionRole     string
	retryExec       *RetryExecutor
	gates           *GateController
	resumed         bool
	onEvent         func(runtime.Event)
	onSessionOpened func(sessionID string, caps runtime.Capabilities)
	resets          int
}

func newSessionRecovery(
	opener runtime.Opener,
	cleanConfig runtime.SessionConfig,
	diarySummary string,
	retryExec *RetryExecutor,
	gates *GateController,
	resumed bool,
	onEvent func(runtime.Event),
	onSessionOpened func(string, runtime.Capabilities),
) *sessionRecovery {
	return &sessionRecovery{
		opener:          opener,
		cleanConfig:     cleanConfig,
		diarySummary:    diarySummary,
		retryExec:       retryExec,
		gates:           gates,
		resumed:         resumed,
		onEvent:         onEvent,
		onSessionOpened: onSessionOpened,
	}
}

func (r *sessionRecovery) recover(
	ctx context.Context,
	current runtime.Session,
	cause error,
	completedTurns int,
	closeTimeout func(runtime.Session),
) (runtime.Session, bool, error) {
	if !isCorruptedSessionHistoryError(cause) {
		return nil, false, nil
	}
	if completedTurns == 0 && !r.resumed && !isOrphanedToolOutputError(cause) {
		return nil, false, nil
	}
	if r.resets >= maxAutomaticSessionResetsPerEpoch {
		return nil, false, nil
	}

	closeTimeout(current)
	r.resets++
	if r.onEvent != nil {
		r.onEvent(runtime.Event{
			Kind:         runtime.EventSessionWarning,
			Text:         fmt.Sprintf("session history corrupted; opening a fresh session (%d/%d): %s", r.resets, maxAutomaticSessionResetsPerEpoch, cause.Error()),
			ErrorMessage: cause.Error(),
		})
	}

	freshConfig := r.cleanConfig
	freshConfig.SessionID = ""
	freshConfig.ResumeSessionID = ""
	freshConfig.SystemPrompt = appendContext(freshConfig.SystemPrompt, r.recoveryPrompt())
	fresh, _, err := r.retryExec.OpenWithRetry(ctx, r.opener, freshConfig, "")
	if err != nil {
		return nil, true, fmt.Errorf("open fresh session after corrupted history: %w", err)
	}
	if r.gates != nil {
		r.gates.MarkRecoveryInterjectionsDelivered()
	}
	notifySessionOpened(ctx, r.opener, r.onSessionOpened, fresh.ID())
	return fresh, true, nil
}

func (r *sessionRecovery) recoveryPrompt() string {
	parts := make([]string, 0, 3)
	if diary := r.latestDiarySummary(); diary != "" {
		parts = append(parts, diary)
	}
	parts = append(parts, sessionRecoveryHandoffNote)
	if r.gates != nil {
		if pending := r.gates.PendingTurnInterjections(); len(pending) > 0 {
			parts = append(parts, "## Pending Interjections From Interrupted Turn\n\n"+formatInterjectionsContext(pending))
		}
	}
	return strings.Join(parts, "\n\n")
}

func (r *sessionRecovery) latestDiarySummary() string {
	if r.gates != nil && r.gates.policy.SuppressDiarySummary {
		return ""
	}
	if (r.gates != nil && r.gates.policy.IsReadOnlyRole(r.sessionRole)) || r.gates.isReadOnlyRole() {
		return ""
	}
	if r.gates != nil {
		if summary := r.gates.RecentDiarySummary(); summary != "" {
			return summary
		}
	}
	return strings.TrimSpace(r.diarySummary)
}

func notifySessionOpened(ctx context.Context, opener runtime.Opener, callback func(string, runtime.Capabilities), sessionID string) {
	if callback == nil {
		return
	}
	var caps runtime.Capabilities
	if opener != nil {
		if openedCaps, err := opener.Capabilities(ctx); err == nil {
			caps = openedCaps
		}
	}
	callback(sessionID, caps)
}
