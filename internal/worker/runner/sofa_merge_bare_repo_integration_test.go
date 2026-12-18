//go:build integration

package runner_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/model"
	nibworker "github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func i106MergeRunGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v failed: %s", args, string(out))
	return string(out)
}

func i106MergeBareRefExists(t *testing.T, bareDir, ref string) bool {
	t.Helper()
	cmd := exec.Command("git", "-c", "safe.bareRepository=all", "rev-parse", "--verify", ref)
	cmd.Dir = bareDir
	return cmd.Run() == nil
}

func i106MergeInitBareRepo(t *testing.T) (string, string) {
	t.Helper()
	root := t.TempDir()
	bareDir := filepath.Join(root, "remote.git")
	seedDir := filepath.Join(root, "seed")
	i106MergeRunGit(t, root, "init", "--bare", bareDir)
	require.NoError(t, os.MkdirAll(seedDir, 0o755))
	i106MergeRunGit(t, seedDir, "init")
	i106MergeRunGit(t, seedDir, "config", "user.name", "sofa-test")
	i106MergeRunGit(t, seedDir, "config", "user.email", "sofa-test@example.local")
	i106MergeRunGit(t, seedDir, "config", "commit.gpgsign", "false")
	require.NoError(t, os.WriteFile(filepath.Join(seedDir, "base.txt"), []byte("base\n"), 0o644))
	i106MergeRunGit(t, seedDir, "add", "-A")
	i106MergeRunGit(t, seedDir, "commit", "-m", "initial")
	i106MergeRunGit(t, seedDir, "branch", "-M", "main")
	i106MergeRunGit(t, seedDir, "push", bareDir, "HEAD:refs/heads/main")
	return bareDir, strings.TrimSpace(i106MergeRunGit(t, seedDir, "rev-parse", "HEAD"))
}

func i106MergePushCandidate(t *testing.T, bareDir, baseSHA, branch, file, body string) string {
	t.Helper()
	dir := t.TempDir()
	i106MergeRunGit(t, dir, "clone", bareDir, ".")
	i106MergeRunGit(t, dir, "config", "user.name", "sofa-test")
	i106MergeRunGit(t, dir, "config", "user.email", "sofa-test@example.local")
	i106MergeRunGit(t, dir, "config", "commit.gpgsign", "false")
	i106MergeRunGit(t, dir, "checkout", "-B", "candidate", baseSHA)
	require.NoError(t, os.WriteFile(filepath.Join(dir, file), []byte(body), 0o644))
	i106MergeRunGit(t, dir, "add", file)
	i106MergeRunGit(t, dir, "commit", "-m", "candidate "+file)
	i106MergeRunGit(t, dir, "push", bareDir, "HEAD:refs/heads/"+branch)
	return strings.TrimSpace(i106MergeRunGit(t, dir, "rev-parse", "HEAD"))
}

func i106MergeBareCommit(t *testing.T, bareDir, ref string) string {
	t.Helper()
	return strings.TrimSpace(i106MergeRunGit(t, bareDir, "-c", "safe.bareRepository=all", "rev-parse", "--verify", ref))
}

func i106MergeBareFile(t *testing.T, bareDir, ref, file string) string {
	t.Helper()
	return i106MergeRunGit(t, bareDir, "-c", "safe.bareRepository=all", "show", ref+":"+file)
}

func TestSofaMergeBareRepoFetchesSharedBaseAndPublishesSharedWork(t *testing.T) {
	ctx := context.Background()
	const (
		runID     = "run-106-merge-bare"
		mergeAddr = "merge.integration"
	)
	bareDir, baseSHA := i106MergeInitBareRepo(t)
	baseRef := git.BaseBranchName(runID, mergeAddr)
	workRef := git.WorkBranchName(runID, mergeAddr)

	// RunActor publishes the exact shared sofa/base/<run>/<merge-node> anchor ref.
	i106MergeRunGit(t, bareDir, "-c", "safe.bareRepository=all", "update-ref", "refs/heads/"+baseRef, baseSHA)
	require.True(t, i106MergeBareRefExists(t, bareDir, "refs/heads/"+baseRef))

	candidate1 := sofaExecScopedBranch(git.CandidateBranchName(runID, "worker.a", 1), "g1-a1")
	candidate2 := sofaExecScopedBranch(git.CandidateBranchName(runID, "worker.b", 1), "g2-a1")
	candidate1SHA := i106MergePushCandidate(t, bareDir, baseSHA, candidate1, "worker-a.txt", "worker a\n")
	candidate2SHA := i106MergePushCandidate(t, bareDir, baseSHA, candidate2, "worker-b.txt", "worker b\n")

	ledger := git.NewLedger()
	require.NoError(t, ledger.Register(bareDir, baseRef, baseSHA, git.KindBaseBranch, mergeAddr, 1))
	gitAdapter := git.NewCLIAdapter(git.CLIAdapterOptions{Ledger: ledger})
	executor := &runner.SofaMergeTaskExecutor{
		GitAdapter:    gitAdapter,
		SandboxEngine: &mockSandboxEngine{},
		Ledger:        ledger,
	}
	rt := &sofaExecRuntime{checkpoints: &sofaExecCheckpointStore{}, events: &sofaExecEventSink{}}

	req1 := runner.MergeCandidateRequest{
		RunID:              runID,
		MergeNodeAddr:      mergeAddr,
		Epoch:              1,
		RepoURL:            bareDir,
		BasedSource:        baseRef,
		BaseSHA:            baseSHA,
		CandidateBranch:    candidate1,
		CandidateCommitSHA: candidate1SHA,
		Strategy:           "rebase",
		TempRoot:           t.TempDir(),
	}
	task1 := newSofaExecMergeTask(t, req1, "task-merge-bare-1", 2, 1, "lease-merge-bare-1")
	out1, err := executor.Execute(ctx, task1, rt)
	require.NoError(t, err)
	require.Equal(t, model.TaskStatusSucceeded, out1.Status)
	require.NoError(t, nibworker.ValidateOutcome(out1))

	targetTip1 := i106MergeBareCommit(t, bareDir, "refs/heads/"+workRef)
	assert.NotEqual(t, baseSHA, targetTip1)
	assert.Equal(t, "worker a\n", i106MergeBareFile(t, bareDir, "refs/heads/"+workRef, "worker-a.txt"))
	assert.False(t, i106MergeBareRefExists(t, bareDir, "refs/heads/"+baseRef+"/g2-a1"),
		"the shared base anchor must never be rewritten with an attempt suffix")
	assert.False(t, i106MergeBareRefExists(t, bareDir, "refs/heads/"+workRef+"/g2-a1"),
		"the shared work branch must never be rewritten with an attempt suffix")

	req2 := req1
	req2.CandidateBranch = candidate2
	req2.CandidateCommitSHA = candidate2SHA
	req2.TempRoot = t.TempDir()
	task2 := newSofaExecMergeTask(t, req2, "task-merge-bare-2", 2, 2, "lease-merge-bare-2")
	out2, err := executor.Execute(ctx, task2, rt)
	require.NoError(t, err)
	require.Equal(t, model.TaskStatusSucceeded, out2.Status)

	targetTip2 := i106MergeBareCommit(t, bareDir, "refs/heads/"+workRef)
	assert.NotEqual(t, targetTip1, targetTip2, "second candidate must advance the shared work branch")
	assert.Equal(t, "worker a\n", i106MergeBareFile(t, bareDir, "refs/heads/"+workRef, "worker-a.txt"))
	assert.Equal(t, "worker b\n", i106MergeBareFile(t, bareDir, "refs/heads/"+workRef, "worker-b.txt"))
	assert.Equal(t, baseSHA, i106MergeBareCommit(t, bareDir, "refs/heads/"+baseRef))
	assert.False(t, i106MergeBareRefExists(t, bareDir, "refs/heads/"+baseRef+"/g2-a2"))
	assert.False(t, i106MergeBareRefExists(t, bareDir, "refs/heads/"+workRef+"/g2-a2"))
}
