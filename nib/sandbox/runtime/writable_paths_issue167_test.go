package runtime_test

import (
	"os"
	"path/filepath"
	"testing"

	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	"github.com/lonegunmanb/sofa/nib/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIssue167_WorkspaceRemountPreservesFilesAndMountModes(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	files := map[string]string{
		"src/draft.txt": "unfinished edits", "docs/guide.md": "prior documentation",
		".git/HEAD": "prior git metadata", "outside.txt": "read-only content",
	}
	for rel, content := range files {
		file := filepath.Join(workspace, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o700))
		require.NoError(t, os.WriteFile(file, []byte(content), 0o600))
	}
	initial := []string{"src/**"}
	before, err := sandboxruntime.ComputeWorkspaceMounts(workspace, false, initial)
	require.NoError(t, err)
	require.ElementsMatch(t, []sandboxruntime.BindMount{
		{Source: workspace, Target: "/workspace", ReadOnly: true},
		{Source: filepath.Join(workspace, "src"), Target: "/workspace/src"},
		{Source: filepath.Join(workspace, ".git"), Target: "/workspace/.git", ReadOnly: true},
	}, before)

	granted, err := session.ValidateWritablePathGrant([]string{"./docs/", "docs/guide.md", "generated/new.txt"})
	require.NoError(t, err)
	effective := session.ComputeEffectiveWritablePaths(initial, granted)
	after, err := sandboxruntime.ComputeWorkspaceMounts(workspace, false, effective)
	require.NoError(t, err)
	require.ElementsMatch(t, append(before,
		sandboxruntime.BindMount{Source: filepath.Join(workspace, "docs"), Target: "/workspace/docs"},
		sandboxruntime.BindMount{Source: filepath.Join(workspace, "generated"), Target: "/workspace/generated"},
	), after)
	for rel, content := range files {
		body, err := os.ReadFile(filepath.Join(workspace, filepath.FromSlash(rel)))
		require.NoError(t, err)
		assert.Equal(t, content, string(body), "remount modified %s", rel)
	}

	audit, err := sandboxruntime.ComputeWorkspaceMounts(workspace, true, effective)
	require.NoError(t, err)
	assert.Equal(t, []sandboxruntime.BindMount{{Source: workspace, Target: "/workspace", ReadOnly: true}}, audit)
}

func TestIssue167_WorkspaceRemountRejectsSymlinkGrant(t *testing.T) {
	t.Parallel()
	workspace, other := t.TempDir(), t.TempDir()
	link := filepath.Join(workspace, "docs")
	if err := os.Symlink(other, link); err != nil {
		t.Skipf("symlink creation unavailable: %v", err)
	}
	granted, err := session.ValidateWritablePathGrant([]string{"docs/changelog.md"})
	require.NoError(t, err)
	mounts, err := sandboxruntime.ComputeWorkspaceMounts(workspace, false, session.ComputeEffectiveWritablePaths([]string{}, granted))
	require.ErrorContains(t, err, "symlink")
	assert.Empty(t, mounts, "do not fall back to a writable root on a symlink error")
	entries, err := os.ReadDir(other)
	require.NoError(t, err)
	assert.Empty(t, entries)
}
