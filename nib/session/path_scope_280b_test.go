package session

import (
	"reflect"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// set280bConfigField keeps the fixtures compiling until the new config fields land.
func set280bConfigField(target any, name string, value any) bool {
	field := reflect.ValueOf(target).Elem().FieldByName(name)
	if !field.IsValid() {
		return false
	}
	field.Set(reflect.ValueOf(value))
	return true
}

func TestPathScope280bNeutralDefaults(t *testing.T) {
	t.Parallel()
	roots := PathScopeRoots{}
	_, hasConfig := reflect.TypeFor[PathScopeRoots]().FieldByName("ArtifactsRoots")
	for _, raw := range []string{"/.nib/artifacts/report.md:12:3", ".nib/artifacts/report.md:12:3"} {
		t.Run(raw, func(t *testing.T) {
			rel, artifact, ok := ResolvePathScope(raw, roots)
			target, targetOK := CanonicalPath(raw, roots)
			if !hasConfig {
				require.False(t, artifact, "pre-slice scope does not recognize the neutral root")
				t.Skip("PENDING_IMPL: nib recognizes and canonicalizes its default artifact roots")
			}
			assert.Empty(t, rel)
			assert.True(t, artifact && ok)
			assert.True(t, targetOK)
			assert.Equal(t, ".nib/artifacts", target)
		})
	}
	t.Run("sofa mounts are not implicit", func(t *testing.T) {
		_, artifact, ok := ResolvePathScope("/.sofa/artifacts/report.md", roots)
		if !hasConfig {
			require.True(t, artifact && ok, "pre-slice scope includes the sofa root")
			t.Skip("PENDING_IMPL: generic scope does not include sofa mounts")
		}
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
	roots := PathScopeRoots{WorkspaceRoot: "/run/work", ArtifactsRoot: "/run/primary"}
	hasRoots := set280bConfigField(&roots, "ArtifactsRoots", []string{"/run/published"})
	hasPrefixes := set280bConfigField(&roots, "RelativeArtifactsPrefixes", []string{".product/reports/"})
	hasTarget := set280bConfigField(&roots, "CanonicalArtifactsTarget", ".product/output")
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
			target, targetOK := CanonicalPath(tc.raw, roots)
			if tc.artifact && (!hasRoots || !hasPrefixes || !hasTarget) {
				if tc.name == "singular root" {
					require.True(t, artifact && ok && targetOK)
					require.Equal(t, ".sofa/artifacts", target)
				} else {
					require.False(t, artifact)
				}
				t.Skip("PENDING_IMPL: optional artifact roots, prefixes, and canonical targets are applied")
			}
			assert.Equal(t, tc.rel, rel)
			assert.Equal(t, tc.artifact, artifact)
			assert.Equal(t, tc.ok, ok)
			assert.Equal(t, tc.target, target)
			assert.Equal(t, tc.ok, targetOK)
		})
	}
}
