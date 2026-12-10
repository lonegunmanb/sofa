package session_test

import (
	"context"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/harness/runtime"
	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func runPseudoToolNudgeWorkPhase(t *testing.T, turns ...scriptedTurnAction) (*scriptedSession, error) {
	t.Helper()
	ctx := context.Background()
	sess := newScriptedSession("s-pseudo", runtime.SessionConfig{}, turns...)
	opener := &scriptedOpener{openFn: func(_ context.Context, cfg runtime.SessionConfig, _ int) (runtime.Session, error) {
		sess.cfg = cfg
		return sess, nil
	}}
	_, err := session.RunWorkPhase(ctx, session.WorkSessionConfig{
		Opener:                opener,
		Prompt:                "work",
		Hooks:                 &mockHooks{},
		MaxProtocolAttempts:   1,
		CheckpointEveryRounds: 5,
	})
	return sess, err
}

func TestWorkPhaseSendsTargetedNudgeForPseudoToolXML(t *testing.T) {
	sess, err := runPseudoToolNudgeWorkPhase(t,
		func(context.Context, *scriptedSession, string, func(runtime.Event)) (runtime.TurnSummary, error) {
			return runtime.TurnSummary{FinalContent: `<tool_use>{"name":"sofa_complete_work"}</tool_use>`}, nil
		},
		func(context.Context, *scriptedSession, string, func(runtime.Event)) (runtime.TurnSummary, error) {
			return runtime.TurnSummary{FinalContent: "still describing the call"}, nil
		},
	)

	require.ErrorIs(t, err, session.ErrProtocolAttemptsExhausted)
	require.Len(t, sess.prompts, 2)
	assert.Contains(t, sess.prompts[1], "instead of invoking a tool")
	assert.Contains(t, sess.prompts[1], "`<tool_use>`")
	assert.Contains(t, sess.prompts[1], "ToolSearch")
	assert.Contains(t, sess.prompts[1], session.ToolSofaCompleteWork)
	assert.NotContains(t, sess.prompts[1], "Continue working on the task")
}

func TestWorkPhaseSendsTargetedNudgeForStreamedToolSearchMention(t *testing.T) {
	sess, err := runPseudoToolNudgeWorkPhase(t,
		func(_ context.Context, _ *scriptedSession, _ string, onEvent func(runtime.Event)) (runtime.TurnSummary, error) {
			onEvent(runtime.Event{
				Kind: runtime.EventAssistantMessageDelta,
				Text: "I will use ToolSearch to load sofa_complete_work.",
			})
			return runtime.TurnSummary{}, nil
		},
		func(context.Context, *scriptedSession, string, func(runtime.Event)) (runtime.TurnSummary, error) {
			return runtime.TurnSummary{FinalContent: "no native call"}, nil
		},
	)

	require.ErrorIs(t, err, session.ErrProtocolAttemptsExhausted)
	require.Len(t, sess.prompts, 2)
	assert.Contains(t, sess.prompts[1], "`ToolSearch` mention")
	assert.Contains(t, sess.prompts[1], "native tool-calling API")
}

func TestWorkPhaseSkipsPseudoToolNudgeAfterStructuredCall(t *testing.T) {
	sess, err := runPseudoToolNudgeWorkPhase(t,
		func(ctx context.Context, s *scriptedSession, _ string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
			_, callErr := callHostTool(ctx, s.cfg, "tc-ckpt", session.ToolSofaCheckpoint, map[string]any{
				"completed": []string{"read the code"}, "next_steps": []string{"finish"},
			})
			require.NoError(t, callErr)
			return runtime.TurnSummary{FinalContent: `<tool_use>{"name":"sofa_complete_work"}</tool_use>`}, nil
		},
		func(ctx context.Context, s *scriptedSession, _ string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
			_, callErr := callHostTool(ctx, s.cfg, "tc-done", session.ToolSofaCompleteWork, map[string]any{
				"summary": "done",
			})
			require.NoError(t, callErr)
			return runtime.TurnSummary{FinalContent: "done"}, nil
		},
	)

	require.NoError(t, err)
	require.Len(t, sess.prompts, 2)
	assert.NotContains(t, sess.prompts[1], "instead of invoking a tool")
	assert.True(t, strings.Contains(sess.prompts[1], "Continue working on the task"),
		"expected the generic continuation prompt, got %q", sess.prompts[1])
}
