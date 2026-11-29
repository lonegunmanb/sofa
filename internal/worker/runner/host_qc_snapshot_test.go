package runner

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// hostSnapshotFixture builds a small worktree that mimics a QC clone: a root .git metadata
// directory, tracked files, a nested .git directory inside .sofa/artifacts, and directories.
func hostSnapshotFixture(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	write := func(rel, body string) {
		full := filepath.Join(root, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
		require.NoError(t, os.WriteFile(full, []byte(body), 0o644))
	}
	write(".git/config", "[core]\n\trepositoryformatversion = 0\n")
	write(".git/shallow", "0000\n")
	write("allowed/feature.txt", "feature-v1\n")
	write(".sofa/artifacts/report.json", `{"status":"ok"}`+"\n")
	// A nested .git directory is ordinary worktree content, not the repository metadata root.
	write(".sofa/artifacts/vendored/.git/keep.txt", "keep\n")
	require.NoError(t, os.MkdirAll(filepath.Join(root, "emptydir"), 0o755))
	return root
}

func requireTamperError(t *testing.T, err error, round int, wantPath string) {
	t.Helper()
	require.Error(t, err)
	require.Equal(t, "worker runner: qc workspace tampered during read-only QC round 1: "+wantPath, err.Error())
}

// TestSnapshotHostWorkspaceRecordsDirectories covers QC-004: empty-directory creation/removal and
// directory permission changes must be observable in the snapshot.
func TestSnapshotHostWorkspaceRecordsDirectories(t *testing.T) {
	root := hostSnapshotFixture(t)
	before, err := snapshotHostWorkspace(root)
	require.NoError(t, err)

	t.Run("directory removal", func(t *testing.T) {
		require.NoError(t, os.Remove(filepath.Join(root, "emptydir")))
		requireTamperError(t, verifyHostWorkspaceUnchanged(before, root, 1), 1, "emptydir")
		require.NoError(t, os.MkdirAll(filepath.Join(root, "emptydir"), 0o755))
		require.NoError(t, verifyHostWorkspaceUnchanged(before, root, 1), "restoring the directory must restore the snapshot")
	})

	t.Run("directory creation", func(t *testing.T) {
		created := filepath.Join(root, "allowed", "newdir")
		require.NoError(t, os.MkdirAll(created, 0o755))
		requireTamperError(t, verifyHostWorkspaceUnchanged(before, root, 1), 1, "allowed/newdir")
		require.NoError(t, os.Remove(created))
	})

	t.Run("directory mode change", func(t *testing.T) {
		if os.PathSeparator == '\\' {
			t.Skip("directory permission bits are not meaningful on Windows")
		}
		dir := filepath.Join(root, "allowed")
		require.NoError(t, os.Chmod(dir, 0o700))
		t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
		requireTamperError(t, verifyHostWorkspaceUnchanged(before, root, 1), 1, "allowed")
	})
}

// TestSnapshotHostWorkspaceCoversNestedGitDirectories covers QC-004: only the root .git metadata
// directory may be excluded; a nested .git inside artifacts is auditable content.
func TestSnapshotHostWorkspaceCoversNestedGitDirectories(t *testing.T) {
	root := hostSnapshotFixture(t)
	before, err := snapshotHostWorkspace(root)
	require.NoError(t, err)

	// The root .git metadata is not part of the snapshot.
	require.NoError(t, os.WriteFile(filepath.Join(root, ".git", "config"), []byte("changed\n"), 0o644))
	require.NoError(t, verifyHostWorkspaceUnchanged(before, root, 1))

	// A nested .git artifact directory is.
	require.NoError(t, os.WriteFile(filepath.Join(root, ".sofa", "artifacts", "vendored", ".git", "keep.txt"), []byte("mutated\n"), 0o644))
	requireTamperError(t, verifyHostWorkspaceUnchanged(before, root, 1), 1, ".sofa/artifacts/vendored/.git/keep.txt")
}

// TestSnapshotHostWorkspaceHandlesSymlinks covers QC-005: an unchanged tracked symlink is accepted,
// while link additions, removals and retargeting are reported through the frozen tamper error.
func TestSnapshotHostWorkspaceHandlesSymlinks(t *testing.T) {
	if os.PathSeparator == '\\' {
		t.Skip("symlink creation requires privileges on Windows")
	}
	root := hostSnapshotFixture(t)
	linkPath := filepath.Join(root, "allowed", "current")
	require.NoError(t, os.Symlink("feature.txt", linkPath))

	before, err := snapshotHostWorkspace(root)
	require.NoError(t, err)
	require.NoError(t, verifyHostWorkspaceUnchanged(before, root, 1), "an unchanged tracked symlink must not fail QC")

	t.Run("retarget", func(t *testing.T) {
		require.NoError(t, os.Remove(linkPath))
		require.NoError(t, os.Symlink("other.txt", linkPath))
		requireTamperError(t, verifyHostWorkspaceUnchanged(before, root, 1), 1, "allowed/current")
		require.NoError(t, os.Remove(linkPath))
		require.NoError(t, os.Symlink("feature.txt", linkPath))
	})

	t.Run("added", func(t *testing.T) {
		added := filepath.Join(root, "allowed", "extra")
		require.NoError(t, os.Symlink("feature.txt", added))
		requireTamperError(t, verifyHostWorkspaceUnchanged(before, root, 1), 1, "allowed/extra")
		require.NoError(t, os.Remove(added))
	})

	t.Run("removed", func(t *testing.T) {
		require.NoError(t, os.Remove(linkPath))
		requireTamperError(t, verifyHostWorkspaceUnchanged(before, root, 1), 1, "allowed/current")
		require.NoError(t, os.Symlink("feature.txt", linkPath))
	})
}
