package git

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func runSHA256Git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %s failed: %s", strings.Join(args, " "), string(out))
	return strings.TrimSpace(string(out))
}

func TestIsValidCommitSHA_SHA1AndSHA256(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		sha   string
		valid bool
	}{
		{name: "sha1_valid", sha: strings.Repeat("a", 40), valid: true},
		{name: "sha256_valid", sha: "23173d3c7714f4b1bd89288390228e0d0d7c04ead03efd1bd98e927435f0b14b", valid: true},
		{name: "too_short_39", sha: strings.Repeat("a", 39), valid: false},
		{name: "between_41", sha: strings.Repeat("a", 41), valid: false},
		{name: "too_short_63", sha: strings.Repeat("a", 63), valid: false},
		{name: "too_long_65", sha: strings.Repeat("a", 65), valid: false},
		{name: "uppercase_sha256", sha: strings.Repeat("A", 64), valid: false},
		{name: "non_hex_sha256", sha: strings.Repeat("g", 64), valid: false},
		{name: "empty", sha: "", valid: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.valid, IsValidCommitSHA(tc.sha))
		})
	}
}

func TestCLIAdapter_SHA256RepositoryEndToEnd(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	bareDir := filepath.Join(root, "remote-sha256.git")
	seedDir := filepath.Join(root, "seed")
	require.NoError(t, os.MkdirAll(seedDir, 0o755))

	runSHA256Git(t, root, "init", "--bare", "--object-format=sha256", bareDir)
	runSHA256Git(t, seedDir, "init", "--object-format=sha256")
	runSHA256Git(t, seedDir, "config", "user.name", "Test")
	runSHA256Git(t, seedDir, "config", "user.email", "test@example.com")
	runSHA256Git(t, seedDir, "config", "commit.gpgsign", "false")
	require.NoError(t, os.WriteFile(filepath.Join(seedDir, "README.md"), []byte("hello sha256\n"), 0o644))
	runSHA256Git(t, seedDir, "add", "README.md")
	runSHA256Git(t, seedDir, "commit", "-m", "initial sha256 commit")
	runSHA256Git(t, seedDir, "branch", "-M", "main")
	runSHA256Git(t, seedDir, "remote", "add", "origin", bareDir)
	runSHA256Git(t, seedDir, "push", "-u", "origin", "main")

	adapter := NewCLIAdapter(CLIAdapterOptions{})

	// 1. ResolveBranchSHA returns a valid 64-char SHA-256 commit hash.
	baseSHA, err := adapter.ResolveBranchSHA(ctx, bareDir, "main", AuthConfig{})
	require.NoError(t, err)
	require.Len(t, baseSHA, 64)
	require.True(t, IsValidCommitSHA(baseSHA))

	// 2. PrepareWorkspace initializes with --object-format=sha256 and checks out baseSHA.
	wsDir := filepath.Join(root, "workspace")
	require.NoError(t, adapter.PrepareWorkspace(ctx, bareDir, "main", baseSHA, wsDir, AuthConfig{}))
	headSHA, err := adapter.HeadSHA(ctx, wsDir)
	require.NoError(t, err)
	require.Equal(t, baseSHA, headSHA)

	// 3. CloneLocalIsolated preserves SHA-256 object format without sharing objects.
	cloneDir := filepath.Join(root, "isolated-clone")
	require.NoError(t, adapter.CloneLocalIsolated(ctx, wsDir, cloneDir))
	cloneHead, err := adapter.HeadSHA(ctx, cloneDir)
	require.NoError(t, err)
	require.Equal(t, baseSHA, cloneHead)

	// 4. Commit a candidate change, push it, check BranchContainsCommit, and anchor it.
	require.NoError(t, os.WriteFile(filepath.Join(wsDir, "feature.txt"), []byte("feature\n"), 0o644))
	runSHA256Git(t, wsDir, "add", "feature.txt")
	runSHA256Git(t, wsDir, "commit", "-m", "add feature")
	candSHA, err := adapter.HeadSHA(ctx, wsDir)
	require.NoError(t, err)
	require.Len(t, candSHA, 64)
	require.NotEqual(t, baseSHA, candSHA)

	candBranch := "sofa/candidate/run-1/worker-a/e1"
	require.NoError(t, adapter.PushCommit(ctx, wsDir, bareDir, candBranch, candSHA, "", AuthConfig{}))

	remoteHead, contains, err := adapter.BranchContainsSHA(ctx, bareDir, candBranch, baseSHA, AuthConfig{})
	require.NoError(t, err)
	require.Equal(t, candSHA, remoteHead)
	require.True(t, contains)

	anchorBranch := "sofa/base/run-1/worker-a"
	require.NoError(t, adapter.AnchorBranchesAtCommits(ctx, bareDir, []BranchAnchorSpec{
		{CommitSHA: baseSHA, TargetBranch: anchorBranch},
	}, AuthConfig{}))
	anchorHead, err := adapter.ResolveBranchSHA(ctx, bareDir, anchorBranch, AuthConfig{})
	require.NoError(t, err)
	require.Equal(t, baseSHA, anchorHead)

	// 5. IntegrateCandidate succeeds both with and without candidateCommitSHA.
	mergeDir1 := filepath.Join(root, "merge-with-sha")
	out1, err := adapter.IntegrateCandidate(ctx, bareDir, "main", candBranch, candSHA, StrategyRebase, mergeDir1, AuthConfig{})
	require.NoError(t, err)
	require.False(t, out1.Conflicted)
	require.Len(t, out1.RebasedSHA, 64)

	mergeDir2 := filepath.Join(root, "merge-probe-sha")
	out2, err := adapter.IntegrateCandidate(ctx, bareDir, "main", candBranch, "", StrategyRebase, mergeDir2, AuthConfig{})
	require.NoError(t, err)
	require.False(t, out2.Conflicted)
	require.Len(t, out2.RebasedSHA, 64)

	// 6. DeleteRemoteBranches succeeds on a SHA-256 remote regardless of process CWD
	// (both from a SHA-1 repository CWD and from a non-Git directory CWD — issue #124).
	sha1CWD := filepath.Join(root, "sha1-cwd")
	runSHA256Git(t, root, "init", sha1CWD)
	nonGitCWD := filepath.Join(root, "non-git-cwd")
	require.NoError(t, os.MkdirAll(nonGitCWD, 0o755))

	t.Chdir(sha1CWD)
	deleted1, err := adapter.DeleteRemoteBranches(ctx, bareDir, []string{candBranch}, AuthConfig{})
	require.NoError(t, err)
	require.Equal(t, []string{candBranch}, deleted1)

	t.Chdir(nonGitCWD)
	deleted2, err := adapter.DeleteRemoteBranches(ctx, bareDir, []string{anchorBranch}, AuthConfig{})
	require.NoError(t, err)
	require.Equal(t, []string{anchorBranch}, deleted2)

	// Confirm both deleted branches are actually gone on the SHA-256 remote while main remains.
	_, err = adapter.ResolveBranchSHA(ctx, bareDir, candBranch, AuthConfig{})
	require.Error(t, err)
	_, err = adapter.ResolveBranchSHA(ctx, bareDir, anchorBranch, AuthConfig{})
	require.Error(t, err)
	mainAfter, err := adapter.ResolveBranchSHA(ctx, bareDir, "main", AuthConfig{})
	require.NoError(t, err)
	require.Equal(t, baseSHA, mainAfter)
}
