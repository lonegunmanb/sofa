//go:build integration

package git

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func initExecModeRepo(t *testing.T) (dir, bareDir string) {
	t.Helper()
	root := t.TempDir()
	dir = filepath.Join(root, "work")
	bareDir = filepath.Join(root, "remote.git")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	runTestGit(t, root, "init", "--bare", bareDir)
	runTestGit(t, dir, "init")
	runTestGit(t, dir, "config", "user.name", "sofa-test")
	runTestGit(t, dir, "config", "user.email", "sofa-test@sofa.local")
	runTestGit(t, dir, "config", "commit.gpgsign", "false")
	runTestGit(t, dir, "config", "core.autocrlf", "false")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("base\n"), 0o644))
	runTestGit(t, dir, "add", "-A")
	runTestGit(t, dir, "commit", "-m", "base")
	runTestGit(t, dir, "branch", "-M", "main")
	runTestGit(t, dir, "push", bareDir, "HEAD:refs/heads/main")
	return dir, bareDir
}

func writeScript(t *testing.T, dir, rel, content string) {
	t.Helper()
	full := filepath.Join(dir, filepath.FromSlash(rel))
	require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
	require.NoError(t, os.WriteFile(full, []byte(content), 0o644))
}

func TestCLIAdapterSetExecutableModeIntegration(t *testing.T) {
	ctx := context.Background()
	dir, _ := initExecModeRepo(t)
	writeScript(t, dir, "scripts/run.sh", "#!/bin/sh\necho hi\n")

	adapter := NewCLIAdapter(CLIAdapterOptions{})
	require.NoError(t, adapter.SetExecutableMode(ctx, dir, []string{"scripts/run.sh"}, true))
	assert.Contains(t, runTestGit(t, dir, "ls-files", "--stage", "--", "scripts/run.sh"), "100755")

	require.NoError(t, adapter.SetExecutableMode(ctx, dir, []string{"scripts/run.sh"}, false))
	entry := runTestGit(t, dir, "ls-files", "--stage", "--", "scripts/run.sh")
	require.NotEmpty(t, entry)
	assert.NotContains(t, entry, "100755")
	assert.Contains(t, entry, "100644")
}

func TestCLIAdapterCommitsPreserveExecutableModeIntegration(t *testing.T) {
	ctx := context.Background()
	dir, bareDir := initExecModeRepo(t)
	writeScript(t, dir, "scripts/run.sh", "#!/bin/sh\necho hi\n")

	adapter := NewCLIAdapter(CLIAdapterOptions{})
	require.NoError(t, adapter.SetExecutableMode(ctx, dir, []string{"scripts/run.sh"}, true))

	// CommitQCBoundary commits the staged worktree; the index-recorded 100755 must survive `add -A`.
	boundary, err := adapter.CommitQCBoundary(ctx, dir, 1)
	require.NoError(t, err)
	require.True(t, boundary.Synthetic)
	assert.Contains(t, runTestGit(t, dir, "ls-tree", "HEAD", "--", "scripts/run.sh"), "100755")

	// Rewriting the file gives the worktree a plain 0644 mode; the next full stage must still keep it
	// executable in the commit.
	writeScript(t, dir, "scripts/run.sh", "#!/bin/sh\necho changed\n")
	sha, committed, err := adapter.CommitAllAndPush(ctx, dir, bareDir, "main", "preserve mode", AuthConfig{})
	require.NoError(t, err)
	require.True(t, committed)
	assert.Contains(t, runTestGit(t, dir, "ls-tree", sha, "--", "scripts/run.sh"), "100755")

	pushed := runTestGit(t, dir, "ls-tree", "main", "--", "scripts/run.sh")
	assert.Contains(t, pushed, "100755")
}
