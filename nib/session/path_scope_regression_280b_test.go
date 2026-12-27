package session

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPathScope280bAdditiveArtifactRootKeepsDefault(t *testing.T) {
	t.Parallel()
	roots := PathScopeRoots{ArtifactsRoots: []string{"/run/published"}}
	for _, raw := range []string{"/.nib/artifacts/report.md", "/run/published/report.md"} {
		rel, artifact, ok := ResolvePathScope(raw, roots)
		require.True(t, ok, raw)
		assert.True(t, artifact, raw)
		assert.Empty(t, rel, raw)
		target, targetOK := CanonicalScopedPath(raw, roots)
		require.True(t, targetOK, raw)
		assert.Equal(t, CanonicalArtifactsTarget, target, raw)
	}
	_, ok := CanonicalScopedPath("/run/published-copy/report.md", roots)
	assert.False(t, ok)
}
