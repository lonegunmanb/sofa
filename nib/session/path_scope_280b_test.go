package session

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestPathScope280bNeutralDefaults(t *testing.T) {
	t.Parallel()
	roots := PathScopeRoots{}
	for _, raw := range []string{"/.nib/artifacts/report.md:12:3", ".nib/artifacts/report.md:12:3"} {
		t.Run(raw, func(t *testing.T) {
			rel, artifact, ok := ResolvePathScope(raw, roots)
			target, targetOK := CanonicalScopedPath(raw, roots)
			assert.Empty(t, rel)
			assert.True(t, artifact && ok)
			assert.True(t, targetOK)
			assert.Equal(t, ".nib/artifacts", target)
		})
	}
	t.Run("sofa mounts are not implicit", func(t *testing.T) {
		_, artifact, ok := ResolvePathScope("/.sofa/artifacts/report.md", roots)
		assert.False(t, artifact)
		assert.False(t, ok)
	})
}

func TestPathScope280bConfiguredRootsAdversarial(t *testing.T) {
	// Probe 1: N/A (stateless resolver).
	// Probe 2: similarly named artifact roots and workspace directories stay separate.
	// Probe 3: expected classifications and targets are fixed independently of the resolver.
	// Probe 4: N/A (no writes or asynchronous state).
	// Probe 5: the production resolver and canonicalizer consume the actual reported paths.
	t.Parallel()
	roots := PathScopeRoots{
		WorkspaceRoot:             "/run/work",
		ArtifactsRoot:             "/run/primary",
		ArtifactsRoots:            []string{"/run/published"},
		RelativeArtifactsPrefixes: []string{".product/reports/"},
		CanonicalArtifactsTarget:  ".product/output",
	}
	for _, tc := range []struct {
		name, raw, rel, target string
		artifact, ok           bool
	}{
		{"singular root", "/run/primary/report.md:8-9", "", ".product/output", true, true},
		{"additional root", "/run/published/report.md:8", "", ".product/output", true, true},
		{"relative prefix", ".product/reports/résumé.md", "", ".product/output", true, true},
		{"absolute sibling", "/run/published-copy/report.md", "", "", false, false},
		{"relative sibling", ".product/reports-copy/report.md", ".product/reports-copy/report.md", ".product/reports-copy/report.md", false, true},
		{"workspace", "/run/work/docs/report.md:8", "docs/report.md", "docs/report.md", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rel, artifact, ok := ResolvePathScope(tc.raw, roots)
			target, targetOK := CanonicalScopedPath(tc.raw, roots)
			assert.Equal(t, tc.rel, rel)
			assert.Equal(t, tc.artifact, artifact)
			assert.Equal(t, tc.ok, ok)
			assert.Equal(t, tc.target, target)
			assert.Equal(t, tc.ok, targetOK)
		})
	}
}
