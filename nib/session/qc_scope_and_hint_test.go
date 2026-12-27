package session

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestDualRootResolvePathScope(t *testing.T) {
	t.Parallel()

	hostRoots := PathScopeRoots{WorkspaceRoot: "/host/ws", ArtifactsRoot: "/host/ws/.sofa/artifacts"}
	cases := []struct {
		name         string
		path         string
		roots        PathScopeRoots
		wantRel      string
		wantArtifact bool
		wantOK       bool
	}{
		{name: "canonical absolute artifact", path: "/.sofa/rw/artifacts/summary.md", wantArtifact: true, wantOK: true},
		{name: "canonical absolute artifact with line", path: "/.sofa/rw/artifacts/summary.md:12", wantArtifact: true, wantOK: true},
		{name: "canonical absolute artifact root", path: "/.sofa/rw/artifacts", wantArtifact: true, wantOK: true},
		{name: "canonical relative artifact", path: ".sofa/rw/artifacts/summary.md", wantArtifact: true, wantOK: true},
		{name: "canonical relative artifact root", path: ".sofa/rw/artifacts", wantArtifact: true, wantOK: true},
		{name: "canonical artifact traversal normalizes", path: ".sofa/rw/artifacts/../artifacts/summary.md", wantArtifact: true, wantOK: true},
		{name: "legacy absolute artifact", path: "/.sofa/artifacts/summary.md", wantArtifact: true, wantOK: true},
		{name: "legacy relative artifact", path: ".sofa/artifacts/summary.md", wantArtifact: true, wantOK: true},
		{name: "canonical workspace nested path stays workspace", path: "/workspace/.sofa/rw/artifacts/summary.md", wantRel: ".sofa/rw/artifacts/summary.md", wantOK: true},
		{name: "configured host canonical path stays workspace", path: "/host/ws/.sofa/rw/artifacts/summary.md", roots: hostRoots, wantRel: ".sofa/rw/artifacts/summary.md", wantOK: true},
		{name: "canonical boundary evil absolute", path: "/.sofa/rw/artifacts-evil/x.md", wantOK: false},
		{name: "canonical boundary evil relative is workspace", path: ".sofa/rw/artifacts-evil/x.md", wantRel: ".sofa/rw/artifacts-evil/x.md", wantOK: true},
		{name: "canonical traversal escape absolute", path: "/.sofa/rw/artifacts/../../etc/passwd", wantOK: false},
		{name: "canonical traversal escape relative", path: "../.sofa/rw/artifacts/x.md", wantOK: false},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			rel, artifact, ok := ResolvePathScope(tc.path, tc.roots)
			assert.Equal(t, tc.wantOK, ok)
			assert.Equal(t, tc.wantArtifact, artifact)
			assert.Equal(t, tc.wantRel, rel)
		})
	}
}

func TestDualRootWorkspaceArtifactAliasCompatibility(t *testing.T) {
	t.Parallel()

	roots := PathScopeRoots{
		WorkspaceRoot: "/srv/worker/checkout",
		ArtifactsRoot: "/srv/worker/checkout/.sofa/artifacts",
	}
	const rel = ".sofa/rw/artifacts/config.md"
	for _, raw := range []string{roots.WorkspaceRoot + "/" + rel, "/workspace/" + rel} {
		got, artifact, ok := ResolvePathScope(raw, roots)
		assert.True(t, ok, raw)
		assert.False(t, artifact, raw)
		assert.Equal(t, rel, got, raw)
		canonical, ok := CanonicalPath(raw, roots)
		assert.True(t, ok, raw)
		assert.Equal(t, rel, canonical, raw)
	}
	for _, raw := range []string{
		rel,
		"/.sofa/rw/artifacts/config.md",
		roots.ArtifactsRoot + "/config.md",
		"/workspace/.sofa/artifacts/config.md",
		roots.WorkspaceRoot + "/.sofa/artifacts/config.md",
	} {
		_, artifact, ok := ResolvePathScope(raw, roots)
		assert.True(t, ok, raw)
		assert.True(t, artifact, raw)
		canonical, ok := CanonicalPath(raw, roots)
		assert.True(t, ok, raw)
		assert.Equal(t, CanonicalArtifactsTarget, canonical, raw)
	}
}

func TestDualRootCanonicalPath(t *testing.T) {
	t.Parallel()

	assert.Equal(t, ".sofa/artifacts", CanonicalArtifactsTarget)
	for _, raw := range []string{
		"/.sofa/rw/artifacts/summary.md",
		".sofa/rw/artifacts/summary.md",
		"/.sofa/artifacts/summary.md",
		".sofa/artifacts/summary.md",
	} {
		got, ok := CanonicalPath(raw, PathScopeRoots{})
		assert.True(t, ok, raw)
		assert.Equal(t, CanonicalArtifactsTarget, got, raw)
	}

	got, ok := CanonicalPath("/.sofa/rw/artifacts-evil/x.md", PathScopeRoots{})
	assert.False(t, ok)
	assert.Empty(t, got)

	got, ok = CanonicalPath("internal/session/x.go:42", PathScopeRoots{})
	assert.True(t, ok)
	assert.Equal(t, "internal/session/x.go", got)
}
