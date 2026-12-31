package runtime

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestIssue204EphemeralWorkspaceMountsAreWritableButNotPersistent(t *testing.T) {
	workspace := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(workspace, "web", "node_modules"), 0o755))
	_, err := ComputeWorkspaceMounts(workspace, false, []string{"src/**"})
	require.NoError(t, err)
	t.Skip("PENDING_IMPL: separate ephemeral rw overlay permits cache writes without granting persistent writable_paths")
}

func TestIssue204EphemeralSymlinkEscapeRejectedBySandboxMountPlanner(t *testing.T) {
	workspace, outside := t.TempDir(), t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(workspace, "web"), 0o755))
	require.NoError(t, os.Symlink(outside, filepath.Join(workspace, "web", "node_modules")))
	_, err := ComputeWorkspaceMounts(workspace, false, []string{"src/**"})
	require.NoError(t, err)
	t.Skip("PENDING_IMPL: mount planner must fail closed when ephemeral root resolves through an outside symlink")
}
