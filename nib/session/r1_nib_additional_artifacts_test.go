package session_test

import (
	"testing"

	"github.com/lonegunmanb/sofa/nib/session"
)

func TestQC280bNibAdditiveArtifactRoot(t *testing.T) {
	roots := session.PathScopeRoots{ArtifactsRoots: []string{"/run/published"}}
	for _, raw := range []string{"/run/published/report.md", "/.nib/artifacts/report.md"} {
		if target, ok := session.CanonicalScopedPath(raw, roots); !ok || target != session.CanonicalArtifactsTarget {
			t.Errorf("canonical(%q)=(%q,%t); want %q", raw, target, ok, session.CanonicalArtifactsTarget)
		}
	}
}
