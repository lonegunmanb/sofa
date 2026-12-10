package session_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/harness/runtime"
	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func corruptedHistoryError(status int32, category runtime.ErrorCategory, message string) *runtime.HarnessError {
	return &runtime.HarnessError{
		Category:       category,
		HTTPStatusCode: status,
		Message:        message,
	}
}

func completeWorkTurn(t *testing.T) scriptedTurnAction {
	t.Helper()
	return func(ctx context.Context, s *scriptedSession, _ string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
		out, err := callHostTool(ctx, s.cfg, "tc-complete", session.ToolSofaCompleteWork, map[string]any{"summary": "recovered and completed"})
		require.NoError(t, err)
		require.Equal(t, runtime.HostToolResultSuccess, out.ResultType)
		require.Contains(t, out.TextResultForLLM, `"accepted":true`)
		return runtime.TurnSummary{TurnID: "recovered-turn", FinalContent: "completed after reset"}, nil
	}
}

func TestCorruptedHistoryRecovery_AllowlistPatternsReset(t *testing.T) {
	patterns := []string{
		"Messages contain reasoning_text without an accompanying signature",
		"Expected thinking or redacted_thinking block before the assistant message",
		"invalid signature in thinking block",
		"thinking block must be passed back unchanged",
		"thinking block must start with a signature",
		"unexpected tool_use_id found in tool_result",
		"assistant message with 'tool_calls' must be followed by tool messages",
		"tool_use ids were found without tool_result blocks",
	}

	for _, message := range patterns {
		t.Run(message, func(t *testing.T) {
			poisoned := newScriptedSession("poisoned", runtime.SessionConfig{},
				func(context.Context, *scriptedSession, string, func(runtime.Event)) (runtime.TurnSummary, error) {
					return runtime.TurnSummary{}, corruptedHistoryError(400, runtime.ErrorCategoryInternal, message)
				},
			)
			replacement := newScriptedSession("replacement", runtime.SessionConfig{}, completeWorkTurn(t))
			sessions := []*scriptedSession{poisoned, replacement}
			opener := &scriptedOpener{openFn: func(_ context.Context, cfg runtime.SessionConfig, attempt int) (runtime.Session, error) {
				sess := sessions[attempt]
				sess.cfg = cfg
				return sess, nil
			}}

			var warnings []runtime.Event
			res, err := session.RunWorkPhase(context.Background(), session.WorkSessionConfig{
				Opener:       opener,
				BaseSession:  runtime.SessionConfig{ResumeSessionID: "resumed-history"},
				Prompt:       "continue the epoch",
				DiarySummary: "FALLBACK_ONLY_DIARY",
				OnEvent: func(ev runtime.Event) {
					if ev.Kind == runtime.EventSessionWarning {
						warnings = append(warnings, ev)
					}
				},
			})

			require.NoError(t, err)
			assert.Equal(t, session.OutcomeSucceeded, res.Outcome.Status)
			assert.Equal(t, "replacement", res.SessionID)
			require.Len(t, opener.opened, 2)
			assert.Contains(t, opener.opened[1].SystemPrompt, "FALLBACK_ONLY_DIARY")
			assert.Contains(t, opener.opened[1].SystemPrompt, "workspace edits from prior turns remain on disk")
			require.Len(t, warnings, 1)
			assert.Equal(t, runtime.EventSessionWarning, warnings[0].Kind)
			assert.Contains(t, strings.ToLower(warnings[0].Text), "corrupted")
			assert.Equal(t, int32(1), poisoned.closeCount.Load())
			assert.Equal(t, int32(1), replacement.closeCount.Load())
		})
	}
}

func TestCorruptedHistoryRecovery_ResumedFirstTurnCarriesLatestCheckpointDiary(t *testing.T) {
	poisoned := newScriptedSession("poisoned", runtime.SessionConfig{},
		func(ctx context.Context, s *scriptedSession, _ string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
			out, err := callHostTool(ctx, s.cfg, "tc-ckpt", session.ToolSofaCheckpoint, map[string]any{
				"completed":  []string{"CHECKPOINT_FROM_POISONED_SESSION"},
				"next_steps": []string{"CONTINUE_WITH_FRESH_SESSION"},
			})
			require.NoError(t, err)
			require.Equal(t, runtime.HostToolResultSuccess, out.ResultType)
			return runtime.TurnSummary{}, corruptedHistoryError(400, runtime.ErrorCategoryInternal,
				"Expected thinking or redacted_thinking block")
		},
	)
	replacement := newScriptedSession("fresh-session", runtime.SessionConfig{}, completeWorkTurn(t))
	sessions := []*scriptedSession{poisoned, replacement}
	opener := &scriptedOpener{openFn: func(_ context.Context, cfg runtime.SessionConfig, attempt int) (runtime.Session, error) {
		sess := sessions[attempt]
		sess.cfg = cfg
		return sess, nil
	}}

	var (
		warnings []runtime.Event
		opened   []string
	)
	res, err := session.RunWorkPhase(context.Background(), session.WorkSessionConfig{
		Opener:       opener,
		BaseSession:  runtime.SessionConfig{SessionID: "stale-session-id", ResumeSessionID: "resumed-history", SystemPrompt: "BASE_SYSTEM_PROMPT"},
		Prompt:       "finish the task",
		DiarySummary: "STALE_HISTORICAL_DIARY",
		OnEvent: func(ev runtime.Event) {
			if ev.Kind == runtime.EventSessionWarning {
				warnings = append(warnings, ev)
			}
		},
		OnSessionOpened: func(sessionID string, _ runtime.Capabilities) {
			opened = append(opened, sessionID)
		},
	})

	require.NoError(t, err)
	assert.Equal(t, session.OutcomeSucceeded, res.Outcome.Status)
	assert.Equal(t, "fresh-session", res.SessionID)
	require.Len(t, opener.opened, 2)
	freshCfg := opener.opened[1]
	assert.Empty(t, freshCfg.SessionID, "a reset must not reuse the poisoned session id")
	assert.Empty(t, freshCfg.ResumeSessionID, "a reset must open a brand-new session")
	assert.Contains(t, freshCfg.SystemPrompt, "BASE_SYSTEM_PROMPT")
	assert.Contains(t, freshCfg.SystemPrompt, "CHECKPOINT_FROM_POISONED_SESSION")
	assert.Contains(t, freshCfg.SystemPrompt, "CONTINUE_WITH_FRESH_SESSION")
	assert.NotContains(t, freshCfg.SystemPrompt, "STALE_HISTORICAL_DIARY", "the latest committed checkpoint diary wins")
	assert.Contains(t, freshCfg.SystemPrompt, "workspace edits from prior turns remain on disk")
	require.Len(t, warnings, 1)
	assert.Equal(t, runtime.EventSessionWarning, warnings[0].Kind)
	assert.Contains(t, warnings[0].Text, "1/2")
	assert.Equal(t, []string{"poisoned", "fresh-session"}, opened)
	assert.Equal(t, int32(1), poisoned.closeCount.Load())
	assert.Equal(t, int32(1), replacement.closeCount.Load())
}

func TestCorruptedHistoryRecovery_LaterTurnOfFreshSessionResets(t *testing.T) {
	poisoned := newScriptedSession("fresh-epoch", runtime.SessionConfig{},
		func(ctx context.Context, s *scriptedSession, _ string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
			out, err := callBuiltInTool(ctx, s.cfg, "tc-1", "bash", map[string]any{"command": "echo first-turn"}, true)
			require.NoError(t, err)
			require.True(t, out.Allow)
			return runtime.TurnSummary{FinalContent: "first turn done"}, nil
		},
		func(context.Context, *scriptedSession, string, func(runtime.Event)) (runtime.TurnSummary, error) {
			return runtime.TurnSummary{}, corruptedHistoryError(400, runtime.ErrorCategoryInternal,
				"unexpected tool_use_id found in tool_result")
		},
	)
	replacement := newScriptedSession("replacement-after-later-turn", runtime.SessionConfig{}, completeWorkTurn(t))
	sessions := []*scriptedSession{poisoned, replacement}
	opener := &scriptedOpener{openFn: func(_ context.Context, cfg runtime.SessionConfig, attempt int) (runtime.Session, error) {
		sess := sessions[attempt]
		sess.cfg = cfg
		return sess, nil
	}}

	res, err := session.RunWorkPhase(context.Background(), session.WorkSessionConfig{
		Opener:              opener,
		Prompt:              "work through two turns",
		MaxProtocolAttempts: 3,
	})

	require.NoError(t, err)
	assert.Equal(t, session.OutcomeSucceeded, res.Outcome.Status)
	assert.Equal(t, "replacement-after-later-turn", res.SessionID)
	assert.Len(t, opener.opened, 2, "a later-turn corruption is recoverable even without an initial resume id")
}

func TestCorruptedHistoryRecovery_NonAllowlisted400FailsImmediately(t *testing.T) {
	for _, message := range []string{"invalid model: gpt-unknown", "unknown parameter: temperature_2"} {
		t.Run(message, func(t *testing.T) {
			poisoned := newScriptedSession("poisoned", runtime.SessionConfig{},
				func(context.Context, *scriptedSession, string, func(runtime.Event)) (runtime.TurnSummary, error) {
					return runtime.TurnSummary{}, corruptedHistoryError(400, runtime.ErrorCategoryInternal, message)
				},
			)
			opener := &scriptedOpener{openFn: func(_ context.Context, cfg runtime.SessionConfig, _ int) (runtime.Session, error) {
				poisoned.cfg = cfg
				return poisoned, nil
			}}

			var warnings []runtime.Event
			res, err := session.RunWorkPhase(context.Background(), session.WorkSessionConfig{
				Opener:      opener,
				BaseSession: runtime.SessionConfig{ResumeSessionID: "resumed-history"},
				Prompt:      "continue",
				OnEvent: func(ev runtime.Event) {
					if ev.Kind == runtime.EventSessionWarning {
						warnings = append(warnings, ev)
					}
				},
			})

			require.Error(t, err)
			assert.Contains(t, err.Error(), message)
			assert.Equal(t, "poisoned", res.SessionID)
			assert.Len(t, opener.opened, 1, "non-allowlisted 400s must never open a replacement session")
			assert.Empty(t, warnings)
			assert.Equal(t, int32(1), poisoned.closeCount.Load())
		})
	}
}

func TestCorruptedHistoryRecovery_TurnZeroOfBrandNewSessionFailsWithoutReset(t *testing.T) {
	poisoned := newScriptedSession("brand-new", runtime.SessionConfig{},
		func(context.Context, *scriptedSession, string, func(runtime.Event)) (runtime.TurnSummary, error) {
			return runtime.TurnSummary{}, corruptedHistoryError(400, runtime.ErrorCategoryInternal,
				"reasoning_text is required for resumed history")
		},
	)
	opener := &scriptedOpener{openFn: func(_ context.Context, cfg runtime.SessionConfig, _ int) (runtime.Session, error) {
		poisoned.cfg = cfg
		return poisoned, nil
	}}

	var warnings []runtime.Event
	res, err := session.RunWorkPhase(context.Background(), session.WorkSessionConfig{
		Opener: opener,
		Prompt: "first ever turn",
		OnEvent: func(ev runtime.Event) {
			if ev.Kind == runtime.EventSessionWarning {
				warnings = append(warnings, ev)
			}
		},
	})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "reasoning_text")
	assert.Equal(t, "brand-new", res.SessionID)
	assert.Len(t, opener.opened, 1, "the first turn of a fresh session must never reset")
	assert.Empty(t, warnings)
	assert.Equal(t, int32(1), poisoned.closeCount.Load())
}

func TestCorruptedHistoryRecovery_ResetBudgetStopsAtTwo(t *testing.T) {
	corruption := corruptedHistoryError(400, runtime.ErrorCategoryInternal,
		"tool_use ids were found without tool_result blocks")
	sessions := []*scriptedSession{
		newScriptedSession("poisoned-1", runtime.SessionConfig{}, func(context.Context, *scriptedSession, string, func(runtime.Event)) (runtime.TurnSummary, error) {
			return runtime.TurnSummary{}, corruption
		}),
		newScriptedSession("poisoned-2", runtime.SessionConfig{}, func(context.Context, *scriptedSession, string, func(runtime.Event)) (runtime.TurnSummary, error) {
			return runtime.TurnSummary{}, corruption
		}),
		newScriptedSession("poisoned-3", runtime.SessionConfig{}, func(context.Context, *scriptedSession, string, func(runtime.Event)) (runtime.TurnSummary, error) {
			return runtime.TurnSummary{}, corruption
		}),
	}
	opener := &scriptedOpener{openFn: func(_ context.Context, cfg runtime.SessionConfig, attempt int) (runtime.Session, error) {
		sess := sessions[attempt]
		sess.cfg = cfg
		return sess, nil
	}}

	var warnings []runtime.Event
	res, err := session.RunWorkPhase(context.Background(), session.WorkSessionConfig{
		Opener:      opener,
		BaseSession: runtime.SessionConfig{ResumeSessionID: "resumed-history"},
		Prompt:      "keep trying",
		OnEvent: func(ev runtime.Event) {
			if ev.Kind == runtime.EventSessionWarning {
				warnings = append(warnings, ev)
			}
		},
	})

	require.Error(t, err)
	var harnessErr *runtime.HarnessError
	require.True(t, errors.As(err, &harnessErr), "the third corruption must surface the original harness error")
	assert.Contains(t, err.Error(), "tool_use ids were found without tool_result")
	assert.Equal(t, "poisoned-3", res.SessionID)
	assert.Len(t, opener.opened, 3, "two resets allow exactly three session opens")
	require.Len(t, warnings, 2)
	assert.Contains(t, warnings[0].Text, "1/2")
	assert.Contains(t, warnings[1].Text, "2/2")
	for _, sess := range sessions {
		assert.Equal(t, int32(1), sess.closeCount.Load(), "every session closes exactly once")
	}
}

func TestCorruptedHistoryRecovery_UncategorizedInternalErrorUsesSameAllowlist(t *testing.T) {
	poisoned := newScriptedSession("poisoned", runtime.SessionConfig{},
		func(context.Context, *scriptedSession, string, func(runtime.Event)) (runtime.TurnSummary, error) {
			return runtime.TurnSummary{}, corruptedHistoryError(0, runtime.ErrorCategoryInternal,
				"invalid signature in thinking block")
		},
	)
	replacement := newScriptedSession("replacement", runtime.SessionConfig{}, completeWorkTurn(t))
	sessions := []*scriptedSession{poisoned, replacement}
	opener := &scriptedOpener{openFn: func(_ context.Context, cfg runtime.SessionConfig, attempt int) (runtime.Session, error) {
		sess := sessions[attempt]
		sess.cfg = cfg
		return sess, nil
	}}

	res, err := session.RunWorkPhase(context.Background(), session.WorkSessionConfig{
		Opener:      opener,
		BaseSession: runtime.SessionConfig{ResumeSessionID: "resumed-history"},
		Prompt:      "continue",
	})
	require.NoError(t, err)
	assert.Equal(t, session.OutcomeSucceeded, res.Outcome.Status)
	assert.Equal(t, "replacement", res.SessionID)
	assert.Len(t, opener.opened, 2)
}

func TestCorruptedHistoryRecovery_AllowlistedMessageWithNon400StatusDoesNotReset(t *testing.T) {
	poisoned := newScriptedSession("poisoned", runtime.SessionConfig{},
		func(context.Context, *scriptedSession, string, func(runtime.Event)) (runtime.TurnSummary, error) {
			return runtime.TurnSummary{}, corruptedHistoryError(401, runtime.ErrorCategoryAuthentication,
				"reasoning_text is rejected but this is an auth failure")
		},
	)
	opener := &scriptedOpener{openFn: func(_ context.Context, cfg runtime.SessionConfig, _ int) (runtime.Session, error) {
		poisoned.cfg = cfg
		return poisoned, nil
	}}

	_, err := session.RunWorkPhase(context.Background(), session.WorkSessionConfig{
		Opener:      opener,
		BaseSession: runtime.SessionConfig{ResumeSessionID: "resumed-history"},
		Prompt:      "continue",
	})
	require.Error(t, err)
	assert.Len(t, opener.opened, 1)
}
