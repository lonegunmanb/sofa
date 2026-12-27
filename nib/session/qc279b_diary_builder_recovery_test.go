package session

import (
	"context"
	"fmt"
	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestQC279bDiaryBuilderRecovery(t *testing.T) {
	const detail = "raw checkpoint detail"
	const summary = "custom checkpoint summary"
	initial := newIssue82Session("initial", func(ctx context.Context, s *issue82Session, _ string) (runtime.TurnSummary, error) {
		out := issue82CallHost(t, ctx, s.cfg, "save", DefaultProtocolToolNames().Checkpoint, map[string]any{"completed": []string{detail}, "next_steps": []string{"continue"}})
		if out.ResultType != runtime.HostToolResultSuccess {
			return runtime.TurnSummary{}, fmt.Errorf("checkpoint failed: %s", out.TextResultForLLM)
		}
		return runtime.TurnSummary{}, issue82OrphanError(400, runtime.ErrorCategoryInternal)
	})
	fresh := newIssue82Session("fresh", func(ctx context.Context, s *issue82Session, _ string) (runtime.TurnSummary, error) {
		return issue82CompleteWork(t, ctx, s)
	})
	opener := &issue82Opener{sessions: []*issue82Session{initial, fresh}}
	result, err := RunGenericPhase(t.Context(), GenericPhaseConfig{
		Opener: opener, EnableRecovery: true, Prompt: "finish task",
		Hooks: &issue82Hooks{}, BuildProtocolTools: func(g *GateController) ([]runtime.HostToolSpec, map[string]runtime.ToolHandler) {
			return genericWorkProtocolTools(g, "", nil, false)
		},
		BuildDiarySummary: func(gates *GateController, _, fallback string) string {
			if gates.RecentDiarySummary() != "" {
				return summary
			}
			return fallback
		},
	})
	require.NoError(t, err)
	require.Equal(t, "fresh", result.SessionID)
	require.Len(t, opener.opened, 2)
	require.Contains(t, opener.opened[1].SystemPrompt, summary)
	require.NotContains(t, opener.opened[1].SystemPrompt, detail)
}
