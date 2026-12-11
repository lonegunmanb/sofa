package runner_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/gen/publication"
	"github.com/lonegunmanb/sofa/internal/actorrt"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
)

func runBareRepoGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=sofa-test",
		"GIT_AUTHOR_EMAIL=sofa-test@example.invalid",
		"GIT_COMMITTER_NAME=sofa-test",
		"GIT_COMMITTER_EMAIL=sofa-test@example.invalid",
		"GIT_TERMINAL_PROMPT=0",
	)
	out, err := cmd.CombinedOutput()
	require.NoErrorf(t, err, "git %s: %s", strings.Join(args, " "), string(out))
	return strings.TrimSpace(string(out))
}

func commitFile(t *testing.T, workDir, name, contents string) string {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(workDir, name), []byte(contents), 0o644))
	runBareRepoGit(t, workDir, "add", name)
	runBareRepoGit(t, workDir, "commit", "-q", "-m", "commit "+name)
	return runBareRepoGit(t, workDir, "rev-parse", "HEAD")
}

func TestPublicationBareRepoE2E_ConfirmedV2IsPublishedAndMerged(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not available")
	}
	ctx := context.Background()
	root := t.TempDir()
	bare := filepath.Join(root, "remote.git")
	work := filepath.Join(root, "work")
	runBareRepoGit(t, "", "init", "--bare", "--initial-branch=main", bare)
	runBareRepoGit(t, "", "init", "--initial-branch=main", work)
	runBareRepoGit(t, work, "config", "user.name", "sofa-test")
	runBareRepoGit(t, work, "config", "user.email", "sofa-test@example.invalid")
	baseSHA := commitFile(t, work, "base.txt", "base\n")
	runBareRepoGit(t, work, "remote", "add", "origin", bare)
	runBareRepoGit(t, work, "push", "-q", "origin", "main")

	workBranch := git.WorkBranchName("run-1", "worker.w1")
	runBareRepoGit(t, work, "checkout", "-q", "-b", workBranch)
	v1SHA := commitFile(t, work, "v1.txt", "v1\n")
	runBareRepoGit(t, work, "push", "-q", "origin", workBranch)

	adapter := git.NewCLIAdapter(git.CLIAdapterOptions{})
	sm := actorrt.NewMemStateManager()
	ctrl, err := publication.NewController(publication.ControllerOptions{
		Git:          adapter,
		StateManager: publication.ScopedStateManager(sm, "publication:worker.w1"),
		ActorID:      "n1",
	})
	require.NoError(t, err)
	v1, err := ctrl.Ensure(ctx, publication.Candidate{
		RunID: "run-1", Node: "worker.w1", RepoURL: bare, WorkBranch: workBranch,
		CandidateSHA: v1SHA, BaseSHA: baseSHA, Epoch: 1,
	})
	require.NoError(t, err)
	require.True(t, v1.Confirmed)

	v2SHA := commitFile(t, work, "v2.txt", "v2\n")
	runBareRepoGit(t, work, "push", "-q", "origin", workBranch)
	v2, err := ctrl.Ensure(ctx, publication.Candidate{
		RunID: "run-1", Node: "worker.w1", RepoURL: bare, WorkBranch: workBranch,
		CandidateSHA: v2SHA, BaseSHA: baseSHA, Epoch: 2,
	})
	require.NoError(t, err)
	require.True(t, v2.Confirmed)
	assert.Equal(t, v2SHA, v2.ConfirmedSHA)

	sharedTip, err := adapter.ResolveBranchSHA(ctx, bare, workBranch, git.AuthConfig{})
	require.NoError(t, err)
	assert.Equal(t, v2SHA, sharedTip, "the shared work_branch tip must be the confirmed v2")

	merged, err := runner.ExecuteMergeCandidate(ctx, runner.MergeCandidateRequest{
		RunID:              "run-1",
		MergeNodeAddr:      "merge.integrate",
		Epoch:              1,
		RepoURL:            bare,
		BasedSource:        workBranch,
		BaseSHA:            v1SHA,
		CandidateBranch:    workBranch,
		CandidateCommitSHA: v2SHA,
		Strategy:           "rebase",
		GitAdapter:         adapter,
		TempRoot:           root,
	})
	require.NoError(t, err)
	assert.Equal(t, v2SHA, merged.MergedCommitSHA, "Merge must integrate the exact confirmed v2 commit")
	mergeTip, err := adapter.ResolveBranchSHA(ctx, bare, merged.TargetBranch, git.AuthConfig{})
	require.NoError(t, err)
	assert.Equal(t, v2SHA, mergeTip)

	// Scenario C with real Git objects: a branch that still points at v1 must be
	// rejected when the confirmed version is v2.
	staleBranch := "sofa/work/stale"
	runBareRepoGit(t, work, "checkout", "-q", "-B", staleBranch, v1SHA)
	runBareRepoGit(t, work, "push", "-q", "origin", staleBranch)
	_, err = runner.ExecuteMergeCandidate(ctx, runner.MergeCandidateRequest{
		RunID:              "run-1",
		MergeNodeAddr:      "merge.mismatch",
		Epoch:              1,
		RepoURL:            bare,
		BasedSource:        workBranch,
		BaseSHA:            v1SHA,
		CandidateBranch:    staleBranch,
		CandidateCommitSHA: v2SHA,
		Strategy:           "rebase",
		GitAdapter:         adapter,
		TempRoot:           root,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), v2SHA)
	assert.Contains(t, err.Error(), v1SHA)
	assert.Contains(t, err.Error(), "expected")
	assert.Contains(t, err.Error(), "actual")
}
