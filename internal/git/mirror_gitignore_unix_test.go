//go:build !windows

package git

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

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

func TestSyncWorktreeFilesDoesNotBlockOnFIFOGitignore(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	src := filepath.Join(root, "src")
	dst := filepath.Join(root, "dst")
	require.NoError(t, os.MkdirAll(src, 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dst, ".git"), 0o755))
	if err := syscall.Mkfifo(filepath.Join(src, ".gitignore"), 0o600); err != nil {
		t.Skipf("cannot create FIFO in this environment: %v", err)
	}
	writeMirrorTestFile(t, src, "keep.txt", "keep\n")

	adapter := NewCLIAdapter(CLIAdapterOptions{})
	adapter.runGitHook = mirrorGitHook(nil, nil)
	done := make(chan error, 1)
	go func() {
		done <- adapter.SyncWorktreeFiles(ctx, src, dst)
	}()
	select {
	case err := <-done:
		require.Error(t, err, "a FIFO .gitignore is mirrored as an unsupported entry, not loaded as rules")
		require.Contains(t, err.Error(), "unsupported file type")
	case <-time.After(2 * time.Second):
		t.Fatal("mirror blocked while reading a FIFO .gitignore")
	}
}
