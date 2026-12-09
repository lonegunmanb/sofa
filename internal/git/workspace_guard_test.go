package git

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// statusHook answers only the porcelain status call so guard tests never spawn a real git binary.
func statusHook(t *testing.T, stdout string, calls *[][]string) func(context.Context, string, []string, []string, ...string) (string, string, int, error) {
	t.Helper()
	return func(_ context.Context, _ string, _, _ []string, args ...string) (string, string, int, error) {
		if calls != nil {
			*calls = append(*calls, args)
		}
		for _, arg := range args {
			if arg == "status" {
				return stdout, "", 0, nil
			}
		}
		return "", "", 0, nil
	}
}

func porcelainZ(entries ...string) string {
	return strings.Join(entries, "\x00")
}

func TestValidateWorkspaceLimitsRejectsOversizedFileNamingPathAndSize(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	big := filepath.Join(dir, "build", "artifact.bin")
	require.NoError(t, os.MkdirAll(filepath.Dir(big), 0o755))
	require.NoError(t, os.WriteFile(big, nil, 0o644))
	require.NoError(t, os.Truncate(big, MaxStagedFileBytes+1))

	adapter := NewCLIAdapter(CLIAdapterOptions{})
	adapter.runGitHook = statusHook(t, porcelainZ("?? build/artifact.bin"), nil)

	err := adapter.ValidateWorkspaceLimits(context.Background(), dir)
	require.Error(t, err)

	var limitErr *WorkspaceLimitError
	require.True(t, errors.As(err, &limitErr), "expected a typed WorkspaceLimitError, got %T", err)
	require.Equal(t, 1, limitErr.OversizedCount)
	require.Equal(t, "build/artifact.bin", limitErr.OversizedFiles[0].Path)
	require.Equal(t, MaxStagedFileBytes+1, limitErr.OversizedFiles[0].Size)

	require.Contains(t, err.Error(), "build/artifact.bin")
	require.Contains(t, err.Error(), FormatBytes(MaxStagedFileBytes+1))
	require.Contains(t, err.Error(), "sofa_gitignore")
	require.True(t, IsRemediableWorkspaceFailure(err))
}

func TestValidateWorkspaceLimitsRejectsExcessiveFileCount(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	entries := make([]string, 0, MaxStagedFiles+1)
	for i := 0; i < MaxStagedFiles+1; i++ {
		// Two top-level directories so the summary can rank them.
		bucket := "gen"
		if i%3 == 0 {
			bucket = "dist"
		}
		entries = append(entries, "?? "+bucket+"/f"+strings.Repeat("0", 4)+itoa(i))
	}
	adapter := NewCLIAdapter(CLIAdapterOptions{})
	adapter.runGitHook = statusHook(t, porcelainZ(entries...), nil)

	err := adapter.ValidateWorkspaceLimits(context.Background(), dir)
	require.Error(t, err)

	var limitErr *WorkspaceLimitError
	require.True(t, errors.As(err, &limitErr))
	require.Equal(t, MaxStagedFiles+1, limitErr.ChangedFiles)
	require.Equal(t, MaxStagedFiles, limitErr.FileLimit)
	require.NotEmpty(t, limitErr.TopDirectories, "excessive-count rejections must summarize top directories")
	require.NotEmpty(t, limitErr.SamplePaths)
	require.Contains(t, err.Error(), "exceed the 5000 file limit")
	require.Contains(t, err.Error(), "top directories:")
	require.True(t, IsRemediableWorkspaceFailure(err))
}

func TestValidateWorkspaceLimitsIgnoresSymlinksDeletionsAndBookkeeping(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// A symlink to a huge target must not be followed: lstat reports the link size, not the target.
	hugeTarget := filepath.Join(t.TempDir(), "huge.bin")
	require.NoError(t, os.WriteFile(hugeTarget, nil, 0o644))
	require.NoError(t, os.Truncate(hugeTarget, MaxStagedFileBytes*4))
	require.NoError(t, os.Symlink(hugeTarget, filepath.Join(dir, "link.bin")))

	// A deleted tracked file appears in status but has no worktree file to stage.
	adapter := NewCLIAdapter(CLIAdapterOptions{})
	adapter.runGitHook = statusHook(t, porcelainZ(
		"?? link.bin",
		" D gone.txt",
		"?? .sofa/state.json",
		"?? .git/config",
		" M internal/keep.go",
	), nil)

	require.NoError(t, adapter.ValidateWorkspaceLimits(context.Background(), dir))
}

func TestValidateWorkspaceLimitsIgnoresGitignoredFiles(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ignored := filepath.Join(dir, "node_modules", "pkg", "payload.bin")
	require.NoError(t, os.MkdirAll(filepath.Dir(ignored), 0o755))
	require.NoError(t, os.WriteFile(ignored, nil, 0o644))
	require.NoError(t, os.Truncate(ignored, MaxStagedFileBytes*2))

	// `git status` without --ignored never reports ignored paths, so an empty status means pass.
	adapter := NewCLIAdapter(CLIAdapterOptions{})
	adapter.runGitHook = statusHook(t, "", nil)

	require.NoError(t, adapter.ValidateWorkspaceLimits(context.Background(), dir))
}

func TestValidateWorkspaceLimitsAcceptsNormalWorkspace(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "internal"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "internal", "a.go"), []byte("package internal\n"), 0o644))

	adapter := NewCLIAdapter(CLIAdapterOptions{})
	adapter.runGitHook = statusHook(t, porcelainZ(" M internal/a.go", "?? internal/b.go"), nil)

	require.NoError(t, adapter.ValidateWorkspaceLimits(context.Background(), dir))
}

func TestValidateWorkspaceLimitsRequiresWorkspaceDir(t *testing.T) {
	t.Parallel()
	adapter := NewCLIAdapter(CLIAdapterOptions{})
	require.Error(t, adapter.ValidateWorkspaceLimits(context.Background(), "   "))
}

func TestValidateWorkspaceLimitsToleratesNonGitWorkspace(t *testing.T) {
	t.Parallel()
	adapter := NewCLIAdapter(CLIAdapterOptions{})
	adapter.runGitHook = func(context.Context, string, []string, []string, ...string) (string, string, int, error) {
		return "", "fatal: not a git repository", 128, errors.New("exit status 128")
	}
	// The guard has nothing to enumerate; the caller's own git call reports the real failure.
	require.NoError(t, adapter.ValidateWorkspaceLimits(context.Background(), t.TempDir()))
}

func TestStageAllPreservingExecutableModesRejectsOversizedFileBeforeAdd(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	big := filepath.Join(dir, "dump.bin")
	require.NoError(t, os.WriteFile(big, nil, 0o644))
	require.NoError(t, os.Truncate(big, MaxStagedFileBytes+1))

	var calls [][]string
	adapter := NewCLIAdapter(CLIAdapterOptions{})
	adapter.runGitHook = statusHook(t, porcelainZ("?? dump.bin"), &calls)

	err := adapter.stageAllPreservingExecutableModes(context.Background(), dir, nil, nil)
	require.Error(t, err)
	require.True(t, IsRemediableWorkspaceFailure(err))
	for _, args := range calls {
		require.NotContains(t, args, "add", "the guard must reject the workspace before `git add -A` runs: %v", args)
	}
}

func TestSyncWorktreeFilesRejectsOversizedSourceBeforeMirroring(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	src := filepath.Join(root, "src")
	dst := filepath.Join(root, "dst")
	require.NoError(t, os.MkdirAll(src, 0o755))
	require.NoError(t, os.MkdirAll(dst, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dst, "existing.txt"), []byte("keep\n"), 0o644))

	big := filepath.Join(src, "payload.bin")
	require.NoError(t, os.WriteFile(big, nil, 0o644))
	require.NoError(t, os.Truncate(big, MaxStagedFileBytes+1))

	adapter := NewCLIAdapter(CLIAdapterOptions{})
	adapter.runGitHook = statusHook(t, porcelainZ("?? payload.bin"), nil)

	err := adapter.SyncWorktreeFiles(context.Background(), src, dst)
	require.Error(t, err)
	require.Contains(t, err.Error(), "payload.bin")
	require.True(t, IsRemediableWorkspaceFailure(err))

	// Nothing was mirrored: the destination still holds only its original file.
	entries, readErr := os.ReadDir(dst)
	require.NoError(t, readErr)
	require.Len(t, entries, 1)
	require.Equal(t, "existing.txt", entries[0].Name())
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var digits []byte
	for n > 0 {
		digits = append([]byte{byte('0' + n%10)}, digits...)
		n /= 10
	}
	return string(digits)
}
