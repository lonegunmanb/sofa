package runner

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func runGitForTest(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v failed: %s", args, string(out))
	return strings.TrimSpace(string(out))
}

func initGitRepoForDiffTest(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	runGitForTest(t, dir, "init")
	runGitForTest(t, dir, "config", "user.email", "test@example.com")
	runGitForTest(t, dir, "config", "user.name", "Test User")
	runGitForTest(t, dir, "config", "commit.gpgsign", "false")
	return dir
}

func TestRunWorkspaceGitDiff_LargeDiffDoesNotDeadlock(t *testing.T) {
	dir := initGitRepoForDiffTest(t)
	filePath := filepath.Join(dir, "payload.txt")

	require.NoError(t, os.WriteFile(filePath, []byte("initial\n"), 0o600))
	runGitForTest(t, dir, "add", "payload.txt")
	runGitForTest(t, dir, "commit", "-m", "base")
	baseSHA := runGitForTest(t, dir, "rev-parse", "HEAD")

	// Write > 300 KiB so git diff output easily exceeds both the limit and OS pipe buffers (64 KiB).
	largeContent := strings.Repeat("0123456789abcdef0123456789abcdef\n", 10000)
	require.NoError(t, os.WriteFile(filePath, []byte(largeContent), 0o600))
	runGitForTest(t, dir, "add", "payload.txt")
	runGitForTest(t, dir, "commit", "-m", "large change")
	headSHA := runGitForTest(t, dir, "rev-parse", "HEAD")

	const limit = 4096
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	diff, truncated, err := runWorkspaceGitDiff(ctx, dir, baseSHA, headSHA, limit)
	require.NoError(t, err)
	assert.True(t, truncated)
	assert.Equal(t, limit+1, len(diff))
}

func TestRunWorkspaceGitDiff_SmallDiffNotTruncated(t *testing.T) {
	dir := initGitRepoForDiffTest(t)
	filePath := filepath.Join(dir, "small.txt")

	require.NoError(t, os.WriteFile(filePath, []byte("hello\n"), 0o600))
	runGitForTest(t, dir, "add", "small.txt")
	runGitForTest(t, dir, "commit", "-m", "base")
	baseSHA := runGitForTest(t, dir, "rev-parse", "HEAD")

	require.NoError(t, os.WriteFile(filePath, []byte("hello\nworld\n"), 0o600))
	runGitForTest(t, dir, "add", "small.txt")
	runGitForTest(t, dir, "commit", "-m", "small change")
	headSHA := runGitForTest(t, dir, "rev-parse", "HEAD")

	const limit = 4096
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	diff, truncated, err := runWorkspaceGitDiff(ctx, dir, baseSHA, headSHA, limit)
	require.NoError(t, err)
	assert.False(t, truncated)
	assert.Contains(t, diff, "+world")
	assert.Less(t, len(diff), limit)
}
