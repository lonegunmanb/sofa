package git

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSyncWorktreeFilesMirrorsDeletionsAndRejectsEscapingSymlink(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	src := filepath.Join(root, "src")
	dst := filepath.Join(root, "dst")

	writeFile := func(dir, rel, body string, mode os.FileMode) {
		p := filepath.Join(dir, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte(body), mode))
	}

	// Source worktree: a retained file, a modified file, a brand new file, an executable file and
	// bookkeeping directories that must never be mirrored.
	writeFile(src, "keep.txt", "keep\n", 0o644)
	writeFile(src, "changed.txt", "new-body\n", 0o644)
	writeFile(src, "nested/added.txt", "added\n", 0o644)
	writeFile(src, "bin/tool.sh", "#!/bin/sh\necho hi\n", 0o755)
	writeFile(src, ".git/HEAD", "ref: refs/heads/main\n", 0o644)
	writeFile(src, ".sofa/state.json", "{}\n", 0o644)

	// Destination already mirrors an older state: stale file, stale directory, and the two files
	// that must be overwritten.
	writeFile(dst, "keep.txt", "keep\n", 0o644)
	writeFile(dst, "changed.txt", "old-body\n", 0o644)
	writeFile(dst, "stale.txt", "stale\n", 0o644)
	writeFile(dst, "stale-dir/deep/file.txt", "gone\n", 0o644)
	writeFile(dst, ".git/HEAD", "ref: refs/heads/other\n", 0o644)
	writeFile(dst, ".sofa/state.json", "{\"sandbox\":true}\n", 0o644)

	adapter := NewCLIAdapter(CLIAdapterOptions{})
	adapter.runGitHook = func(context.Context, string, []string, []string, ...string) (string, string, int, error) {
		return "", "", 0, nil
	}
	require.NoError(t, adapter.SyncWorktreeFiles(ctx, src, dst))

	keepBody, err := os.ReadFile(filepath.Join(dst, "keep.txt"))
	require.NoError(t, err)
	require.Equal(t, "keep\n", string(keepBody))

	changedBody, err := os.ReadFile(filepath.Join(dst, "changed.txt"))
	require.NoError(t, err)
	require.Equal(t, "new-body\n", string(changedBody))

	addedBody, err := os.ReadFile(filepath.Join(dst, "nested", "added.txt"))
	require.NoError(t, err)
	require.Equal(t, "added\n", string(addedBody))

	require.NoFileExists(t, filepath.Join(dst, "stale.txt"), "files absent from the source must be deleted")
	require.NoDirExists(t, filepath.Join(dst, "stale-dir"), "directories absent from the source must be deleted")

	if runtime.GOOS != "windows" {
		info, statErr := os.Stat(filepath.Join(dst, "bin", "tool.sh"))
		require.NoError(t, statErr)
		require.NotZero(t, info.Mode().Perm()&0o111, "the executable bit must be preserved")
	}

	gitHead, err := os.ReadFile(filepath.Join(dst, ".git", "HEAD"))
	require.NoError(t, err)
	require.Equal(t, "ref: refs/heads/other\n", string(gitHead), "top-level .git must never be mirrored")

	sofaState, err := os.ReadFile(filepath.Join(dst, ".sofa", "state.json"))
	require.NoError(t, err)
	require.Equal(t, "{\"sandbox\":true}\n", string(sofaState), "top-level .sofa must never be mirrored")

	// An escaping symlink must be rejected before the destination is polluted.
	outside := filepath.Join(root, "outside.txt")
	require.NoError(t, os.WriteFile(outside, []byte("secret\n"), 0o644))
	escapeDir := filepath.Join(root, "escape-src")
	require.NoError(t, os.MkdirAll(escapeDir, 0o755))
	if err := os.Symlink(outside, filepath.Join(escapeDir, "leak.txt")); err != nil {
		t.Skipf("cannot create symlinks in this environment: %v", err)
	}
	escapeDst := filepath.Join(root, "escape-dst")
	require.NoError(t, os.MkdirAll(escapeDst, 0o755))

	syncErr := adapter.SyncWorktreeFiles(ctx, escapeDir, escapeDst)
	require.Error(t, syncErr)
	require.Contains(t, syncErr.Error(), "leak.txt", "the error must name the offending symlink")
	require.NoFileExists(t, filepath.Join(escapeDst, "leak.txt"), "an escaping symlink must never be materialized")
}
