package session

import (
	"encoding/json"
	"testing"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPathScope280bSofaRelativeAliasNormalization(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{".sofa/rw/artifacts/report.md:8", ".sofa//rw/artifacts/report.md:8"} {
		rel, artifact, ok := ResolveQCPathScope(raw, PathScopeRoots{})
		require.True(t, ok, raw)
		assert.True(t, artifact, raw)
		assert.Empty(t, rel, raw)
		target, targetOK := CanonicalQCPath(raw, PathScopeRoots{})
		require.True(t, targetOK, raw)
		assert.Equal(t, QCCanonicalArtifactsTarget, target, raw)
	}

	ledger := &issue161TestLedger{}
	handlers := issue161QCTools(t, []string{"src/**"}, ledger)
	args, err := json.Marshal(map[string]any{
		"issues": []QCIssueInput{issue161BlockerInput(".sofa//rw/artifacts/report.md:8", QCSeverityBlocker)},
	})
	require.NoError(t, err)
	out := invokeIssue161Tool(t, handlers[ToolSofaQCOpenIssues], ToolSofaQCOpenIssues, string(args))
	require.Equal(t, runtime.HostToolResultSuccess, out.ResultType)
	assert.Contains(t, out.TextResultForLLM, `"accepted":true`)
	require.Len(t, ledger.opened, 1)
	require.Len(t, ledger.opened[0], 1)
	assert.Equal(t, QCCanonicalArtifactsTarget, ledger.opened[0][0].CanonicalPath)

	rel, artifact, ok := ResolveQCPathScope("/workspace/.sofa/rw/artifacts/report.md", PathScopeRoots{})
	require.True(t, ok)
	assert.False(t, artifact)
	assert.Equal(t, ".sofa/rw/artifacts/report.md", rel)
}

func TestPathScope280bCanonicalWorkspaceTargetRetained(t *testing.T) {
	t.Parallel()
	raw := "/workspace/docs/report:2026:8:2"
	const want = "docs/report:2026"
	roots := PathScopeRoots{}

	rel, artifact, ok := ResolveQCPathScope(raw, roots)
	require.True(t, ok)
	assert.False(t, artifact)
	assert.Equal(t, want, rel)

	canonical, ok := CanonicalQCPath(raw, roots)
	require.True(t, ok)
	assert.Equal(t, want, canonical)

	ledger := &issue161TestLedger{}
	handlers := issue161QCTools(t, []string{"docs/**"}, ledger)
	args, err := json.Marshal(map[string]any{
		"issues": []QCIssueInput{issue161BlockerInput(raw, QCSeverityBlocker)},
	})
	require.NoError(t, err)
	out := invokeIssue161Tool(t, handlers[ToolSofaQCOpenIssues], ToolSofaQCOpenIssues, string(args))
	require.Equal(t, runtime.HostToolResultSuccess, out.ResultType)
	assert.Contains(t, out.TextResultForLLM, `"accepted":true`)
	require.Len(t, ledger.opened, 1)
	require.Len(t, ledger.opened[0], 1)
	assert.Equal(t, want, ledger.opened[0][0].CanonicalPath)
}
