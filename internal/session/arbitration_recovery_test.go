package session_test

import (
	"context"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func arbitrationRecoveryHarnessError(status int32, message string) *runtime.HarnessError {
	return &runtime.HarnessError{
		Category:       runtime.ErrorCategoryInternal,
		HTTPStatusCode: status,
		Message:        message,
	}
}

func arbitrationRecoveryTruncationError() *runtime.HarnessError {
	return arbitrationRecoveryHarnessError(500, "Incomplete response returned, reason: max_output_tokens")
}

func arbitrationRecoveryOrphanError() *runtime.HarnessError {
	return arbitrationRecoveryHarnessError(400, "No tool output found for tool call call_issue100")
}

func TestRunArbitratorPhaseRecoveryAfterOutputTruncation(t *testing.T) {
	ctx := context.Background()
	poisoned := newScriptedSession("issue100-arb-poisoned", runtime.SessionConfig{})
	poisoned.turns = []scriptedTurnAction{
		func(context.Context, *scriptedSession, string, func(runtime.Event)) (runtime.TurnSummary, error) {
			return runtime.TurnSummary{}, arbitrationRecoveryTruncationError()
		},
		func(_ context.Context, _ *scriptedSession, prompt string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
			assert.Contains(t, prompt, session.ArbitratorOpinionToolName)
			lower := strings.ToLower(prompt)
			assert.NotContains(t, lower, "workspace")
			assert.NotContains(t, lower, "patch")
			return runtime.TurnSummary{}, arbitrationRecoveryOrphanError()
		},
	}

	fresh := newScriptedSession("issue100-arb-fresh", runtime.SessionConfig{})
	fresh.turns = []scriptedTurnAction{
		func(tctx context.Context, s *scriptedSession, prompt string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
			assert.Empty(t, s.cfg.SessionID)
			assert.Empty(t, s.cfg.ResumeSessionID)
			assert.Contains(t, prompt, "arbitrate issue 100")
			assert.Contains(t, prompt, session.ArbitratorOpinionToolName)
			out, err := callHostTool(tctx, s.cfg, "tc-arb-opinion", session.ArbitratorOpinionToolName, map[string]any{
				"verdict": session.ArbitratorVerdictOverruleQC,
				"summary": "QC neglected the passing integration test",
				"evidence": []map[string]any{
					{"file": "nib/session/runner.go", "line": 1, "quote": "verified"},
				},
			})
			require.NoError(t, err)
			require.Equal(t, runtime.HostToolResultSuccess, out.ResultType, out.TextResultForLLM)
			return runtime.TurnSummary{TurnID: "arb-turn-1", FinalContent: "opinion submitted"}, nil
		},
	}

	opener := &scriptedOpener{openFn: func(_ context.Context, cfg runtime.SessionConfig, attempt int) (runtime.Session, error) {
		if attempt == 0 {
			poisoned.cfg = cfg
			return poisoned, nil
		}
		fresh.cfg = cfg
		return fresh, nil
	}}
	var events []runtime.Event

	res, err := session.RunArbitratorPhase(ctx, session.ArbitratorSessionConfig{
		Opener:     opener,
		Prompt:     "arbitrate issue 100",
		Criteria:   map[string]string{"tests": "must pass"},
		ExpertRole: "expert1",
		OnEvent:    func(ev runtime.Event) { events = append(events, ev) },
	})
	require.NoError(t, err)
	assert.Equal(t, session.OutcomeSucceeded, res.Outcome.Status)
	assert.Equal(t, session.ArbitratorVerdictOverruleQC, res.Opinion.Verdict)
	assert.Equal(t, "expert1", res.Opinion.ExpertRole)
	assert.Equal(t, "issue100-arb-fresh", res.SessionID)
	require.Len(t, opener.opened, 2, "arbitrator must use fresh-session recovery parity")
	assert.Empty(t, opener.opened[1].SessionID)
	assert.Empty(t, opener.opened[1].ResumeSessionID)
	assert.Contains(t, opener.opened[1].SystemPrompt, "workspace edits from prior turns remain on disk")
	assert.Equal(t, int32(1), poisoned.closeCount.Load())
	assert.Equal(t, int32(1), fresh.closeCount.Load())

	var sawTruncation, sawRecovery bool
	for _, ev := range events {
		if ev.Kind != runtime.EventSessionWarning {
			continue
		}
		sawTruncation = sawTruncation || strings.Contains(ev.Text, "1/3")
		sawRecovery = sawRecovery || strings.Contains(ev.Text, "1/2")
	}
	assert.True(t, sawTruncation, "expected output-truncation warning (1/3)")
	assert.True(t, sawRecovery, "expected fresh-session recovery warning (1/2)")
}
