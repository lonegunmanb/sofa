package session

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestDualRootResolvePathScope(t *testing.T) {
	t.Parallel()

	hostRoots := PathScopeRoots{WorkspaceRoot: "/host/ws", ArtifactsRoot: "/host/ws/.nib/artifacts"}
	cases := []struct {
		name         string
		path         string
		roots        PathScopeRoots
		wantRel      string
		wantArtifact bool
		wantOK       bool
	}{
		{name: "default absolute artifact", path: "/.nib/artifacts/summary.md", wantArtifact: true, wantOK: true},
		{name: "default absolute artifact with line", path: "/.nib/artifacts/summary.md:12", wantArtifact: true, wantOK: true},
		{name: "default absolute artifact root", path: "/.nib/artifacts", wantArtifact: true, wantOK: true},
		{name: "default relative artifact", path: ".nib/artifacts/summary.md", wantArtifact: true, wantOK: true},
		{name: "default relative artifact root", path: ".nib/artifacts", wantArtifact: true, wantOK: true},
		{name: "default artifact traversal normalizes", path: ".nib/artifacts/../artifacts/summary.md", wantArtifact: true, wantOK: true},
		{name: "sofa absolute mount is out of scope", path: "/.sofa/artifacts/summary.md", wantOK: false},
		{name: "sofa relative mount is workspace", path: ".sofa/artifacts/summary.md", wantRel: ".sofa/artifacts/summary.md", wantOK: true},
		{name: "workspace nested artifact", path: "/workspace/.nib/artifacts/summary.md", wantArtifact: true, wantOK: true},
		{name: "configured host artifact", path: "/host/ws/.nib/artifacts/summary.md", roots: hostRoots, wantArtifact: true, wantOK: true},
		{name: "configured host workspace", path: "/host/ws/docs/report.md", roots: hostRoots, wantRel: "docs/report.md", wantOK: true},
		{name: "boundary evil absolute", path: "/.nib/artifacts-evil/x.md", wantOK: false},
		{name: "boundary evil relative is workspace", path: ".nib/artifacts-evil/x.md", wantRel: ".nib/artifacts-evil/x.md", wantOK: true},
		{name: "traversal escape absolute", path: "/.nib/artifacts/../../etc/passwd", wantOK: false},
		{name: "traversal escape relative", path: "../.nib/artifacts/x.md", wantOK: false},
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
		ArtifactsRoot: "/srv/worker/checkout/.nib/artifacts",
	}
	const rel = "docs/config.md"
	for _, raw := range []string{rel, roots.WorkspaceRoot + "/" + rel, "/workspace/" + rel} {
		got, artifact, ok := ResolvePathScope(raw, roots)
		assert.True(t, ok, raw)
		assert.False(t, artifact, raw)
		assert.Equal(t, rel, got, raw)
		canonical, ok := CanonicalScopedPath(raw, roots)
		assert.True(t, ok, raw)
		assert.Equal(t, rel, canonical, raw)
	}
	for _, raw := range []string{
		".nib/artifacts/config.md",
		roots.ArtifactsRoot + "/config.md",
		"/workspace/.nib/artifacts/config.md",
		roots.WorkspaceRoot + "/.nib/artifacts/config.md",
	} {
		_, artifact, ok := ResolvePathScope(raw, roots)
		assert.True(t, ok, raw)
		assert.True(t, artifact, raw)
		canonical, ok := CanonicalScopedPath(raw, roots)
		assert.True(t, ok, raw)
		assert.Equal(t, CanonicalArtifactsTarget, canonical, raw)
	}
	got, ok := CanonicalScopedPath("/.nib/artifacts/config.md", PathScopeRoots{})
	assert.True(t, ok)
	assert.Equal(t, CanonicalArtifactsTarget, got)

	configured := PathScopeRoots{
		WorkspaceRoot:             "/run/work",
		ArtifactsRoot:             "/run/primary",
		ArtifactsRoots:            []string{"/run/published"},
		RelativeArtifactsPrefixes: []string{".product/reports/"},
		CanonicalArtifactsTarget:  ".product/output",
	}
	for _, raw := range []string{"/run/primary/config.md", "/run/published/config.md", ".product/reports/config.md"} {
		_, artifact, ok := ResolvePathScope(raw, configured)
		assert.True(t, ok, raw)
		assert.True(t, artifact, raw)
		canonical, ok := CanonicalScopedPath(raw, configured)
		assert.True(t, ok, raw)
		assert.Equal(t, ".product/output", canonical, raw)
	}
}

func TestDualRootCanonicalPath(t *testing.T) {
	t.Parallel()

	assert.Equal(t, ".nib/artifacts", CanonicalArtifactsTarget)
	for _, raw := range []string{
		"/.nib/artifacts/summary.md",
		".nib/artifacts/summary.md",
	} {
		got, ok := CanonicalScopedPath(raw, PathScopeRoots{})
		assert.True(t, ok, raw)
		assert.Equal(t, CanonicalArtifactsTarget, got, raw)
	}

	got, ok := CanonicalScopedPath("/.sofa/artifacts/summary.md", PathScopeRoots{})
	assert.False(t, ok)
	assert.Empty(t, got)

	got, ok = CanonicalScopedPath("/.nib/artifacts-evil/x.md", PathScopeRoots{})
	assert.False(t, ok)
	assert.Empty(t, got)

	got, ok = CanonicalScopedPath("internal/session/x.go:42", PathScopeRoots{})
	assert.True(t, ok)
	assert.Equal(t, "internal/session/x.go", got)
}
