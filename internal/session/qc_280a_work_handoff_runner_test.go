package session_test

import (
	"context"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	nibsession "github.com/lonegunmanb/sofa/nib/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func workRunnerPressureEvent82000() runtime.Event {
	return runtime.Event{
		Kind: runtime.EventContextPressure,
		ContextPressure: &runtime.ContextPressure{
			Known: true, CurrentContextTokens: 82000, EffectiveAutoCompactLimit: 100000, FillRatio: .82,
		},
	}
}

func workRunnerReadPreTool(ctx context.Context, s *scriptedSession) (runtime.PreToolUseOutput, error) {
	pre, err := s.cfg.PreToolUseHook(ctx, runtime.PreToolUseInput{
		HookCallID:    "hook-pre-policy-read",
		ToolCallID:    "policy-read",
		ToolName:      "read_file",
		ArgumentsJSON: []byte(`{"path":"main.go"}`),
		Category:      runtime.ToolCategoryRead,
	})
	if err != nil || !pre.Allow || s.cfg.PostToolUseHook == nil {
		return pre, err
	}
	err = s.cfg.PostToolUseHook(ctx, runtime.PostToolUseInput{
		HookCallID: "hook-post-policy-read",
		ToolCallID: "policy-read",
		ToolName:   "read_file",
		Succeeded:  true,
	})
	return pre, err
}

func workRunnerAwaitHandoffAbort(ctx context.Context, s *scriptedSession) (runtime.TurnSummary, error) {
	select {
	case <-s.abortedCh:
		return runtime.TurnSummary{}, &runtime.HarnessError{
			Category: runtime.ErrorCategoryTransient, HTTPStatusCode: 499, Message: "controlled abort",
		}
	case <-ctx.Done():
		return runtime.TurnSummary{}, ctx.Err()
	}
}

func testWorkRunnerDefaultHandoffPolicyParity(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	first := newScriptedSession("policy-old", runtime.SessionConfig{}, func(ctx context.Context, s *scriptedSession, _ string, emit func(runtime.Event)) (runtime.TurnSummary, error) {
		emit(workRunnerPressureEvent82000())
		advisory := workRunnerCall(t, ctx, s, "policy-advisory", session.ToolSofaPostMessage, map[string]any{"message": "status"})
		assert.Contains(t, advisory.TextResultForLLM, session.ToolSofaCheckpoint)
		assert.Contains(t, advisory.TextResultForLLM, "Within 5 tool calls")
		readDenied, err := workRunnerReadPreTool(ctx, s)
		require.NoError(t, err)
		assert.False(t, readDenied.Allow)
		assert.Contains(t, readDenied.DenyReason, session.ToolSofaCheckpoint)
		for i := range nibsession.DefaultHandoffGraceToolCalls {
			pre, err := callBuiltInTool(ctx, s.cfg, "policy-grace-"+string(rune('a'+i)), "bash", map[string]any{"command": "echo grace"}, true)
			require.NoError(t, err)
			require.True(t, pre.Allow, "grace call %d denied: %s", i, pre.DenyReason)
		}
		graceDenied, err := callBuiltInTool(ctx, s.cfg, "policy-grace-exhausted", "bash", map[string]any{"command": "echo denied"}, true)
		require.NoError(t, err)
		assert.False(t, graceDenied.Allow)
		assert.Contains(t, graceDenied.DenyReason, session.ToolSofaCheckpoint)
		out := workRunnerCall(t, ctx, s, "policy-checkpoint", session.ToolSofaCheckpoint, map[string]any{
			"completed": []string{"policy checkpoint"}, "next_steps": []string{"continue"},
		})
		require.Contains(t, out.TextResultForLLM, `"accepted":true`)
		return workRunnerAwaitHandoffAbort(ctx, s)
	})
	second := newScriptedSession("policy-new", runtime.SessionConfig{}, workRunnerComplete(t))
	res, err := session.RunWorkPhase(ctx, session.WorkSessionConfig{
		Opener: workRunnerOpener(first, second), Prompt: "Original work", Hooks: &mockHooks{},
		SessionRole: "worker", MaxTurns: 3,
	})
	require.NoError(t, err)
	assert.Equal(t, session.OutcomeSucceeded, res.Outcome.Status)
	assert.Equal(t, second.ID(), res.SessionID)
}

func testWorkRunnerCallerHandoffRotationCap(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	first := newScriptedSession("cap-old", runtime.SessionConfig{}, func(ctx context.Context, s *scriptedSession, _ string, emit func(runtime.Event)) (runtime.TurnSummary, error) {
		emit(workRunnerPressureEvent82000())
		out := workRunnerCall(t, ctx, s, "cap-checkpoint", session.ToolSofaCheckpoint, map[string]any{
			"completed": []string{"one handoff"}, "next_steps": []string{"continue"},
		})
		require.Contains(t, out.TextResultForLLM, `"accepted":true`)
		return workRunnerAwaitHandoffAbort(ctx, s)
	})
	second := newScriptedSession("cap-new", runtime.SessionConfig{}, func(ctx context.Context, s *scriptedSession, prompt string, emit func(runtime.Event)) (runtime.TurnSummary, error) {
		emit(workRunnerPressureEvent82000())
		advisory := workRunnerCall(t, ctx, s, "cap-advisory", session.ToolSofaPostMessage, map[string]any{"message": "fresh session"})
		assert.NotContains(t, advisory.TextResultForLLM, session.ToolSofaCheckpoint)
		readAllowed, err := workRunnerReadPreTool(ctx, s)
		require.NoError(t, err)
		assert.True(t, readAllowed.Allow, "fresh session at 82%% must remain writable: %s", readAllowed.DenyReason)
		return workRunnerComplete(t)(ctx, s, prompt, emit)
	})
	res, err := session.RunWorkPhase(ctx, session.WorkSessionConfig{
		Opener: workRunnerOpener(first, second), Prompt: "Original work", Hooks: &mockHooks{},
		SessionRole: "worker", MaxTurns: 3,
		Policy: nibsession.SessionPolicy{Handoff: &nibsession.HandoffPolicy{MaxRotations: 1}},
	})
	require.NoError(t, err)
	assert.Equal(t, session.OutcomeSucceeded, res.Outcome.Status)
	assert.Equal(t, second.ID(), res.SessionID)
}

func TestWorkRunnerHandoffPolicyParity(t *testing.T) {
	t.Run("default sofa policy delivers checkpoint guidance and denials", testWorkRunnerDefaultHandoffPolicyParity)
	t.Run("caller max rotations honored across fresh session", testWorkRunnerCallerHandoffRotationCap)
}
