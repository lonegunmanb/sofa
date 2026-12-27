package session

import (
	"context"
	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestQC279bDiaryReadOnly(t *testing.T) {
	const marker = "fixture diary entry"
	for _, tc := range []struct {
		name    string
		policy  SessionPolicy
		builder func(*GateController, string, string) string
	}{
		{name: "read_only_flag"},
		{name: "policy_with_builder", policy: SessionPolicy{ReadOnlyRoles: []string{"qc"}, SuppressDiarySummary: true}, builder: func(_ *GateController, _, fallback string) string { return fallback }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var turnPrompt string
			s := newIssue82Session("review", func(ctx context.Context, s *issue82Session, prompt string) (runtime.TurnSummary, error) {
				turnPrompt = prompt
				return issue82CompleteWork(t, ctx, s)
			})
			opener := &recentDiaryFallbackOpener{sessions: []*issue82Session{s}}
			result, err := RunGenericPhase(t.Context(), GenericPhaseConfig{
				Opener: opener, ReadOnly: true, SessionRole: "qc", Policy: tc.policy,
				BaseSession:  runtime.SessionConfig{ResumeSessionID: "expired"},
				DiarySummary: marker, BuildDiarySummary: tc.builder,
				InitialRecentDiaries: []TimelineCheckpoint{{
					Seq:   1,
					Diary: DiaryInput{Completed: []string{marker}, NextSteps: []string{"continue"}},
				}},
				BuildProtocolTools: genericRecoveryTestTools,
			})
			require.NoError(t, err)
			require.Equal(t, "review", result.SessionID)
			require.Len(t, opener.configs, 2)
			require.NotContains(t, opener.configs[1].SystemPrompt, marker)
			require.NotContains(t, turnPrompt, marker)
		})
	}
}
