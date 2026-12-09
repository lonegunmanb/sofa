package runner

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHostQCWorkspaceDirNameRoleScoped(t *testing.T) {
	assert.Equal(t, "qc-workspace-r3", hostQCWorkspaceDirName("qc", 3))
	assert.Equal(t, "qc-workspace-r3", hostQCWorkspaceDirName("", 3))
	assert.Equal(t, "expert1-workspace-r3", hostQCWorkspaceDirName("expert1", 3))
	assert.Equal(t, "expert2-workspace-r3", hostQCWorkspaceDirName("expert2", 3))
}

// TestContainerQCWorkspaceVerifyStrictRejectsWorkspaceWrites proves the expert-only guard turns a
// workspace write into a fatal error instead of the ordinary QC warn-and-restore behavior.
func TestContainerQCWorkspaceVerifyStrictRejectsWorkspaceWrites(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n"), 0o644))
	guard := &containerQCWorkspace{WorkspaceDir: dir, Round: 2}
	require.NoError(t, guard.captureStrictWorkspace())
	require.NoError(t, guard.verifyStrict())

	require.NoError(t, os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main // tampered\n"), 0o644))
	err := guard.verifyStrict()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "tampered")
	assert.Contains(t, err.Error(), "main.go")

	// A clean guard copy proves the ordinary verify() never reports workspace writes.
	clean := &containerQCWorkspace{WorkspaceDir: dir, Round: 2}
	require.NoError(t, clean.verify())
}

// TestRunWorkspaceGitDiffTruncatesAtCap proves the 64 KiB hard cap and the +1 marker byte used by
// the fresh-QC prompt formatter.
func TestRunWorkspaceGitDiffTruncatesAtCap(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is required")
	}
	dir := t.TempDir()
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=sofa", "GIT_AUTHOR_EMAIL=sofa@example.invalid", "GIT_COMMITTER_NAME=sofa", "GIT_COMMITTER_EMAIL=sofa@example.invalid")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %s: %s", strings.Join(args, " "), out)
		return strings.TrimSpace(string(out))
	}
	runGit("init", "--quiet")
	runGit("config", "user.email", "sofa@example.invalid")
	runGit("config", "user.name", "sofa")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "big.txt"), []byte("base\n"), 0o644))
	runGit("add", ".")
	runGit("commit", "--quiet", "-m", "base")
	base := runGit("rev-parse", "HEAD")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "big.txt"), []byte(strings.Repeat("x", 70*1024)+"\n"), 0o644))
	runGit("add", ".")
	runGit("commit", "--quiet", "-m", "big")
	head := runGit("rev-parse", "HEAD")

	const limit = 64 * 1024
	diff, truncated, err := runWorkspaceGitDiff(context.Background(), dir, base, head, limit)
	require.NoError(t, err)
	assert.True(t, truncated)
	assert.Len(t, diff, limit+1, "the helper returns one marker byte so truncation is exact")
	assert.Contains(t, diff, "big.txt")

	small, truncatedSmall, err := runWorkspaceGitDiff(context.Background(), dir, base, head, 1<<20)
	require.NoError(t, err)
	assert.False(t, truncatedSmall)
	assert.LessOrEqual(t, len(small), 1<<20)
}

func TestUnionFailedCriteriaStableAndDeduplicated(t *testing.T) {
	got := unionFailedCriteria(
		session.ArbitratorOpinion{FailedCriteria: []string{"quality", " polish ", "quality"}},
		session.ArbitratorOpinion{FailedCriteria: []string{"polish", "security"}},
	)
	assert.Equal(t, []string{"polish", "quality", "security"}, got)
}
