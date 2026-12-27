package session_test

import (
	"testing"

	"github.com/lonegunmanb/sofa/internal/session"
)

func TestQC280bSofaCanonicalWorkspaceTarget(t *testing.T) {
	roots := session.PathScopeRoots{}
	raw := "/workspace/docs/report:2026:8:2"
	want := "docs/report:2026"
	rel, artifact, ok := session.ResolveQCPathScope(raw, roots)
	if !ok || artifact || rel != want {
		t.Fatalf("resolve=(%q,%t,%t); want workspace target %q", rel, artifact, ok, want)
	}
	if target, ok := session.CanonicalQCPath(raw, roots); !ok || target != want {
		t.Fatalf("canonical=(%q,%t); want %q", target, ok, want)
	}
}
