package session_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSofaPathScope280bArtifactParity(t *testing.T) {
	t.Parallel()
	roots := session.PathScopeRoots{WorkspaceRoot: "/round/worktree", ArtifactsRoot: "/round/published"}
	for _, raw := range []string{
		"/.sofa/rw/artifacts/report.md:2:8", "/.sofa/artifacts/report.md",
		".sofa/rw/artifacts/report.md", ".sofa/artifacts/report.md", "/round/published/report.md",
	} {
		t.Run(raw, func(t *testing.T) {
			rel, artifact, ok := session.ResolveQCPathScope(raw, roots)
			assert.Empty(t, rel)
			assert.True(t, ok && artifact)
			target, ok := session.CanonicalQCPath(raw, roots)
			assert.True(t, ok)
			assert.Equal(t, ".sofa/artifacts", target)
		})
	}
	target, ok := session.CanonicalQCPath("/round/worktree/.sofa/rw/artifacts/report.md", roots)
	assert.True(t, ok)
	assert.Equal(t, ".sofa/rw/artifacts/report.md", target)
	_, ok = session.CanonicalQCPath("/.sofa/rw/artifacts-copy/report.md", roots)
	assert.False(t, ok)
}

func TestSofaPathScope280bReservedGrantParity(t *testing.T) {
	t.Parallel()
	for _, path := range []string{".sofa", ".sofa/artifacts/report.md", "docs/.SOFA/state", "docs/.GIT/state"} {
		t.Run(path, func(t *testing.T) {
			got, err := session.ValidateWritablePathGrant([]string{"docs/", path})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "control paths")
			assert.Nil(t, got)
		})
	}
	got, err := session.ValidateWritablePathGrant([]string{"docs/.sofa-notes/"})
	require.NoError(t, err)
	assert.Equal(t, []string{"docs/.sofa-notes/"}, got)
}

func TestSofaPathScope280bWorkDecisionParity(t *testing.T) {
	t.Parallel()
	s := newScriptedSession("reserved-paths", runtime.SessionConfig{}, func(ctx context.Context, s *scriptedSession, _ string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
		for _, tc := range []struct {
			path     string
			accepted bool
		}{
			{"docs/.SOFA/report.md", false}, {"docs/.git/state", false}, {" ./docs//.sofa-notes/ ", true},
		} {
			args := workRunnerControlArgs(session.ToolSofaRequestDecision)
			args["requested_writable_paths"] = []string{tc.path}
			out := workRunnerCall(t, ctx, s, tc.path, session.ToolSofaRequestDecision, args)
			require.Equal(t, runtime.HostToolResultSuccess, out.ResultType)
			var result struct {
				Accepted *bool    `json:"accepted"`
				Issues   []string `json:"issues"`
			}
			require.NoError(t, json.Unmarshal([]byte(out.TextResultForLLM), &result))
			require.NotNil(t, result.Accepted)
			require.Equal(t, tc.accepted, *result.Accepted, tc.path)
			if !tc.accepted {
				require.NotEmpty(t, result.Issues)
				assert.Contains(t, result.Issues[0], "control paths")
			}
		}
		return runtime.TurnSummary{}, nil
	})
	outcome, err := session.RunWorkPhase(t.Context(), session.WorkSessionConfig{Opener: workRunnerOpener(s), SessionRole: "worker", MaxTurns: 1})
	require.NoError(t, err)
	require.Equal(t, session.OutcomeWaitingHuman, outcome.Outcome.Status)
	require.NotNil(t, outcome.Outcome.DecisionRequest)
	assert.Equal(t, []string{"docs/.sofa-notes/"}, outcome.Outcome.DecisionRequest.RequestedWritablePaths)
}
