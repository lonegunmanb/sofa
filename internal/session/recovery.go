package session

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lonegunmanb/sofa/internal/harness/runtime"
)

const (
	maxAutomaticSessionResetsPerEpoch = 2
	sessionRecoveryHandoffNote        = "## Corrupted Session Handoff\n\nThe previous session was closed because its conversation history was rejected as corrupted. workspace edits from prior turns remain on disk. Inspect the current workspace before continuing; the previous conversation history is not available in this fresh session."
)

var corruptedHistorySubstrings = []string{
	"reasoning_text",
	"expected thinking or redacted_thinking",
	"invalid signature in thinking block",
	"unexpected tool_use_id found in tool_result",
	"assistant message with 'tool_calls' must be followed by tool messages",
	"tool_use ids were found without tool_result",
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
	if err.HTTPStatusCode == 400 {
		return true
	}
	if err.HTTPStatusCode != 0 {
		return false
	}
	return err.Category == runtime.ErrorCategoryInternal || err.Category == runtime.ErrorCategoryUnspecified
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
	if completedTurns == 0 && !r.resumed {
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
	notifySessionOpened(ctx, r.opener, r.onSessionOpened, fresh.ID())
	return fresh, true, nil
}

func (r *sessionRecovery) recoveryPrompt() string {
	parts := make([]string, 0, 2)
	if diary := r.latestDiarySummary(); diary != "" {
		parts = append(parts, diary)
	}
	parts = append(parts, sessionRecoveryHandoffNote)
	return strings.Join(parts, "\n\n")
}

func (r *sessionRecovery) latestDiarySummary() string {
	if r.gates != nil {
		diaries := r.gates.Diaries()
		if len(diaries) > 0 {
			return FormatDiarySummary(diaries[len(diaries)-1:])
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
