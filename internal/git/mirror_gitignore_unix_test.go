//go:build !windows

package git

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSyncWorktreeFilesSkipsIgnoredDirectoryWithIrregularEntry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	src := filepath.Join(root, "src")
	dst := filepath.Join(root, "dst")
	require.NoError(t, os.MkdirAll(filepath.Join(dst, ".git"), 0o755))

	writeMirrorTestFile(t, src, ".gitignore", "build-output/\n")
	pipeDir := filepath.Join(src, "build-output")
	require.NoError(t, os.MkdirAll(pipeDir, 0o755))
	if err := syscall.Mkfifo(filepath.Join(pipeDir, "pipe"), 0o600); err != nil {
		t.Skipf("cannot create FIFO in this environment: %v", err)
	}

	adapter := NewCLIAdapter(CLIAdapterOptions{})
	adapter.runGitHook = mirrorGitHook(nil, nil)
	require.NoError(t, adapter.SyncWorktreeFiles(ctx, src, dst))
	require.NoDirExists(t, filepath.Join(dst, "build-output"))
}
