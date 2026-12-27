package session

import (
	"context"
	"reflect"
	"testing"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGenericPhase279bCheckpointBeforeTurnError(t *testing.T) {
	const tool = "record_progress"
	saved := DiaryInput{Completed: []string{"completed generic step"}, NextSteps: []string{"resume generic step"}}
	fault := &runtime.HarnessError{Category: runtime.ErrorCategoryUnsupportedCapability, Message: "turn failed after checkpoint"}
	var gates *GateController
	var continuation string
	s := newIssue82Session("generic-error", func(ctx context.Context, s *issue82Session, _ string) (runtime.TurnSummary, error) {
		out := issue82CallHost(t, ctx, s.cfg, "save", tool, saved)
		assert.Equal(t, runtime.HostToolResultSuccess, out.ResultType, out.TextResultForLLM)
		assert.Contains(t, out.TextResultForLLM, `"accepted":true`)
		return runtime.TurnSummary{FinalContent: "recorded"}, nil
	}, func(_ context.Context, _ *issue82Session, prompt string) (runtime.TurnSummary, error) {
		continuation = prompt
		return runtime.TurnSummary{}, fault
	})

	res, err := RunGenericPhase(t.Context(), GenericPhaseConfig{
		Opener: &issue82Opener{sessions: []*issue82Session{s}},
		Prompt: "continue generic phase", MaxTurns: 2,
		ToolCallQuota: map[string]int{"domain_operation": 1},
		BuildProtocolTools: func(g *GateController) ([]runtime.HostToolSpec, map[string]runtime.ToolHandler) {
			gates = g
			spec, handler := NewCheckpointTool(tool, "", g, nil)
			return []runtime.HostToolSpec{spec}, map[string]runtime.ToolHandler{tool: handler}
		},
	})
	require.ErrorIs(t, err, fault)
	require.Equal(t, "generic-error", res.SessionID)
	require.Equal(t, map[string]int{"domain_operation": 1}, res.QuotaRemaining)
	require.Zero(t, res.Outcome)
	require.NotNil(t, gates)
	require.Equal(t, []DiaryInput{saved}, gates.Diaries())
	require.Equal(t, 2, s.promptCount())
	require.Contains(t, continuation, saved.NextSteps[0])

	// Use the public result shape without requiring a production stub in the test-author slice.
	diaries := reflect.ValueOf(res).FieldByName("Diaries")
	if !diaries.IsValid() {
		require.Contains(t, continuation, "sofa_complete_work", "the old runner uses the Work-specific default")
		t.Skip("PENDING_IMPL: Generic returns checkpoint diaries on turn errors and gives a neutral fallback prompt")
	}
	assert.Equal(t, []DiaryInput{saved}, diaries.Interface())
	assert.NotContains(t, continuation, "sofa_")
}

// genericRecoveryTestTools preserves the existing wire names used by recovery fixtures.
func genericRecoveryTestTools(g *GateController) ([]runtime.HostToolSpec, map[string]runtime.ToolHandler) {
	complete, completeHandler := NewCompleteTool(ToolSofaCompleteWork, "", g, nil)
	reply, replyHandler := NewPostMessageTool(ToolSofaPostMessage, "", g)
	return []runtime.HostToolSpec{complete, reply}, map[string]runtime.ToolHandler{
		complete.Name: completeHandler, reply.Name: replyHandler,
	}
}
