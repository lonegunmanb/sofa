package ctyvalidator

import (
	"testing"

	toolruntime "github.com/lonegunmanb/sofa/nib/tool/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func dualRootQuoteContext() toolruntime.QuoteContext {
	return toolruntime.QuoteContext{
		WorkspaceDir: "/host/ws",
		ImportsDir:   "/host/imports",
		BundleDir:    "/host/bundle",
		SkillDirs:    []string{"/host/skills"},
	}
}

func TestResolveQuoteRootAndRelAcceptsDualRootImportAndBundlePrefixes(t *testing.T) {
	t.Parallel()

	qc := dualRootQuoteContext()
	cases := []struct {
		name     string
		raw      string
		wantRoot string
		wantRel  string
	}{
		{name: "canonical imports", raw: "/.sofa/ro/imports/pkg/a.go", wantRoot: "/host/imports", wantRel: "pkg/a.go"},
		{name: "canonical bundle", raw: "/.sofa/ro/bundle/skills/x.md", wantRoot: "/host/bundle", wantRel: "skills/x.md"},
		{name: "legacy imports", raw: "/.sofa/imports/pkg/a.go", wantRoot: "/host/imports", wantRel: "pkg/a.go"},
		{name: "legacy bundle", raw: "/.sofa/bundle/skills/x.md", wantRoot: "/host/bundle", wantRel: "skills/x.md"},
		{name: "workspace", raw: "/workspace/internal/a.go", wantRoot: "/host/ws", wantRel: "internal/a.go"},
		{name: "relative workspace", raw: "relative/a.go", wantRoot: "/host/ws", wantRel: "relative/a.go"},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			root, rel, err := resolveQuoteRootAndRel(qc, tc.raw)
			require.NoError(t, err)
			assert.Equal(t, tc.wantRoot, root)
			assert.Equal(t, tc.wantRel, rel)
		})
	}
}

func TestResolveQuoteRootAndRelRejectsDualRootBoundaryAndTraversal(t *testing.T) {
	t.Parallel()

	qc := dualRootQuoteContext()
	cases := []struct {
		name    string
		raw     string
		wantErr string
	}{
		{
			name:    "imports prefix boundary",
			raw:     "/.sofa/ro/imports-evil/x.go",
			wantErr: "is outside /workspace, /.sofa/imports, and /.sofa/bundle",
		},
		{
			name:    "bundle prefix boundary",
			raw:     "/.sofa/ro/bundle-evil/x.md",
			wantErr: "is outside /workspace, /.sofa/imports, and /.sofa/bundle",
		},
		{
			name:    "canonical imports root without trailing slash",
			raw:     "/.sofa/ro/imports",
			wantErr: "is outside /workspace, /.sofa/imports, and /.sofa/bundle",
		},
		{
			name:    "canonical bundle root without trailing slash",
			raw:     "/.sofa/ro/bundle",
			wantErr: "is outside /workspace, /.sofa/imports, and /.sofa/bundle",
		},
		{name: "imports dotdot traversal", raw: "/.sofa/ro/imports/../secret.go", wantErr: "invalid quote relative path"},
		{name: "bundle dotdot traversal", raw: "/.sofa/ro/bundle/../secret.md", wantErr: "invalid quote relative path"},
		{name: "nested dotdot traversal", raw: "/.sofa/ro/bundle/sub/../../secret.md", wantErr: "invalid quote relative path"},
		{name: "imports absolute residue", raw: "/.sofa/ro/imports//pkg/a.go", wantErr: "invalid quote relative path"},
		{name: "imports git segment", raw: "/.sofa/ro/imports/.git/config", wantErr: "forbidden segment"},
		{name: "bundle nested git segment", raw: "/.sofa/ro/bundle/sub/.git/config", wantErr: "forbidden segment"},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, _, err := resolveQuoteRootAndRel(qc, tc.raw)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

func TestResolveQuoteRootAndRelHostModeRejectsDualRootContainerPrefixes(t *testing.T) {
	t.Parallel()

	hostQC := dualRootQuoteContext()
	hostQC.HostMode = true
	for _, raw := range []string{
		"/.sofa/ro/imports/pkg/a.go",
		"/.sofa/ro/bundle/skills/x.md",
		"/.sofa/imports/pkg/a.go",
		"/.sofa/bundle/skills/x.md",
	} {
		_, _, err := resolveQuoteRootAndRel(hostQC, raw)
		require.Error(t, err, raw)
		assert.Contains(t, err.Error(), "uses a container path, which is invalid in host mode", raw)
	}

	hostBundleQC := toolruntime.QuoteContext{
		WorkspaceDir: "/workspace",
		BundleDir:    "/bundle",
		HostMode:     true,
	}
	root, rel, err := resolveQuoteRootAndRel(hostBundleQC, "/bundle/skills/x.md")
	require.NoError(t, err)
	assert.Equal(t, "/bundle", root)
	assert.Equal(t, "skills/x.md", rel)
}

func TestResolveQuoteRootAndRelHostModeRejectsCanonicalPrefixesBeforeHostContainment(t *testing.T) {
	t.Parallel()

	hostQC := toolruntime.QuoteContext{
		HostMode:     true,
		WorkspaceDir: "/host/workspace",
		BundleDir:    "/.sofa/ro/bundle",
		SkillDirs:    []string{"/.sofa/ro/imports/skills"},
	}
	for _, raw := range []string{
		"/.sofa/ro/bundle/config/policy.md",
		"/.sofa/ro/imports/skills/example/SKILL.md",
	} {
		_, _, err := resolveQuoteRootAndRel(hostQC, raw)
		require.Error(t, err, raw)
		assert.Contains(t, err.Error(), "invalid in host mode", raw)
	}

	containerQC := toolruntime.QuoteContext{
		ImportsDir: "/host/imports",
		BundleDir:  "/host/bundle",
	}
	root, rel, err := resolveQuoteRootAndRel(containerQC, "/.sofa/ro/bundle/config/policy.md")
	require.NoError(t, err)
	assert.Equal(t, "/host/bundle", root)
	assert.Equal(t, "config/policy.md", rel)
	root, rel, err = resolveQuoteRootAndRel(containerQC, "/.sofa/ro/imports/skills/example/SKILL.md")
	require.NoError(t, err)
	assert.Equal(t, "/host/imports", root)
	assert.Equal(t, "skills/example/SKILL.md", rel)

	legacyHostQC := toolruntime.QuoteContext{
		HostMode:     true,
		WorkspaceDir: "/workspace",
		BundleDir:    "/.sofa/bundle",
	}
	root, rel, err = resolveQuoteRootAndRel(legacyHostQC, "/.sofa/bundle/skills/x.md")
	require.NoError(t, err)
	assert.Equal(t, "/.sofa/bundle", root)
	assert.Equal(t, "skills/x.md", rel)
}

func TestHasContainerQuotePrefixIncludesDualRootPrefixes(t *testing.T) {
	t.Parallel()

	for _, raw := range []string{
		"/workspace/x.go",
		"/.sofa/imports/x.go",
		"/.sofa/bundle/x.md",
		"/.sofa/ro/imports/x.go",
		"/.sofa/ro/bundle/x.md",
	} {
		assert.True(t, hasContainerQuotePrefix(raw), raw)
	}
	for _, raw := range []string{
		"/.sofa/ro/imports-evil/x.go",
		"/.sofa/ro/bundle-evil/x.md",
		"/workspacefile/x.go",
		"/.sofa/rw/artifacts/x.md",
		"relative/x.go",
	} {
		assert.False(t, hasContainerQuotePrefix(raw), raw)
	}
}
