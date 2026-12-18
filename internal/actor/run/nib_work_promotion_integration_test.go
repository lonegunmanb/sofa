//go:build integration

package run

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/legacy/node"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type nibPromotionRecordingGit struct {
	git.Adapter
	real       *git.CLIAdapter
	mu         sync.Mutex
	anchored   []string
	anchorErr  error
	anchorNext int
}

func (g *nibPromotionRecordingGit) AnchorBranchAtCommit(ctx context.Context, repoURL, commitSHA, targetBranch, expectedOldSHA string, auth git.AuthConfig) error {
	g.mu.Lock()
	g.anchored = append(g.anchored, commitSHA+"->"+targetBranch)
	fail := g.anchorNext > 0
	if fail {
		g.anchorNext--
	}
	injected := g.anchorErr
	g.mu.Unlock()
	if fail && injected != nil {
		return injected
	}
	return g.real.AnchorBranchAtCommit(ctx, repoURL, commitSHA, targetBranch, expectedOldSHA, auth)
}

func (g *nibPromotionRecordingGit) anchorSnapshot() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.anchored...)
}

func i106RunGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v failed: %s", args, string(out))
	return string(out)
}

func i106BareRevParse(t *testing.T, bareDir, ref string) string {
	t.Helper()
	out := i106RunGit(t, bareDir, "-c", "safe.bareRepository=all", "rev-parse", "--verify", ref)
	return strings.TrimSpace(out)
}

func i106InitBareRepo(t *testing.T) (string, string) {
	t.Helper()
	root := t.TempDir()
	bareDir := filepath.Join(root, "remote.git")
	seedDir := filepath.Join(root, "seed")
	i106RunGit(t, root, "init", "--bare", bareDir)
	require.NoError(t, os.MkdirAll(seedDir, 0o755))
	i106RunGit(t, seedDir, "init")
	i106RunGit(t, seedDir, "config", "user.name", "sofa-test")
	i106RunGit(t, seedDir, "config", "user.email", "sofa-test@example.local")
	i106RunGit(t, seedDir, "config", "commit.gpgsign", "false")
	require.NoError(t, os.WriteFile(filepath.Join(seedDir, "base.txt"), []byte("base\n"), 0o644))
	i106RunGit(t, seedDir, "add", "-A")
	i106RunGit(t, seedDir, "commit", "-m", "initial")
	i106RunGit(t, seedDir, "branch", "-M", "main")
	i106RunGit(t, seedDir, "push", bareDir, "HEAD:refs/heads/main")
	return bareDir, strings.TrimSpace(i106RunGit(t, seedDir, "rev-parse", "HEAD"))
}

func pushCandidateCommitIT(t *testing.T, bareDir, baseSHA, branch, file, body string) string {
	t.Helper()
	dir := t.TempDir()
	i106RunGit(t, dir, "clone", bareDir, ".")
	i106RunGit(t, dir, "config", "user.name", "sofa-test")
	i106RunGit(t, dir, "config", "user.email", "sofa-test@example.local")
	i106RunGit(t, dir, "config", "commit.gpgsign", "false")
	i106RunGit(t, dir, "checkout", "-B", "candidate", baseSHA)
	require.NoError(t, os.WriteFile(filepath.Join(dir, file), []byte(body), 0o644))
	i106RunGit(t, dir, "add", file)
	i106RunGit(t, dir, "commit", "-m", "candidate "+file)
	i106RunGit(t, dir, "push", bareDir, "HEAD:refs/heads/"+branch)
	return strings.TrimSpace(i106RunGit(t, dir, "rev-parse", "HEAD"))
}

func itBareRefExists(t *testing.T, bareDir, ref string) bool {
	t.Helper()
	cmd := exec.Command("git", "-c", "safe.bareRepository=all", "rev-parse", "--verify", ref)
	cmd.Dir = bareDir
	return cmd.Run() == nil
}

func newBareNibPromotionChain(t *testing.T, runID string) (*nibPromotionFixture, *nibPromotionRecordingGit, string) {
	t.Helper()
	bareDir, baseSHA := i106InitBareRepo(t)
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	candidate := runner.AttemptScopedBranch(git.CandidateBranchName(runID, "worker.a", 2), 2, 1)
	workRef := git.WorkBranchName(runID, "worker.a")
	candidateSHA := pushCandidateCommitIT(t, bareDir, baseSHA, candidate, "worker-a.txt", "worker a\n")
	taskID := nibTaskID(runID, "worker.a", NibTaskRoleWorker, 2)
	client := &nibPromotionTestClient{
		attempt: 1,
		receipt: &task.TerminalReceipt{
			TaskID: taskID, Generation: 2, Status: model.TaskStatusSucceeded,
			OutcomeDigest: "it-digest", FinishedAt: now,
		},
	}
	real := git.NewCLIAdapter(git.CLIAdapterOptions{})
	adapter := &nibPromotionRecordingGit{Adapter: real, real: real}
	sm := newProbeStateManager()
	sm.seed(t, runStateKey, persistedRunState{
		RunID: runID, Status: RunStatusRunning,
		Nodes: map[string]*nodeStateRecord{
			"worker.a": {
				Address: "worker.a", CanonicalAddress: "worker.a", Kind: "worker",
				Status: node.StatusRunning, CurrentEpoch: 2, Generation: 2,
				TaskID: taskID, IssuedAt: now.Add(-time.Minute), RepoURL: bareDir,
			},
			"worker.b": {
				Address: "worker.b", CanonicalAddress: "worker.b", Kind: "worker",
				Status: node.StatusPending, CurrentEpoch: 1, RepoURL: bareDir,
				BasedSource: workRef,
			},
		},
	})
	opts := RunOptions{
		NibBridge:  NewNibTaskBridge(client, func() time.Time { return now }),
		GitAdapter: adapter,
		Clock:      func() time.Time { return now },
	}
	f := &nibPromotionFixture{runID: runID, ctx: context.Background(), now: &now, client: client, sm: sm}
	f.actor = newProbeRunActor(t, runID, sm, opts)
	f.check = nibTerminalCheck{canonAddr: "worker.a", taskID: taskID, generation: 2, issuedAt: now.Add(-time.Minute)}
	f.t = t
	f.repoURL = bareDir
	f.candidate = candidate
	f.commit = candidateSHA
	f.workRef = workRef
	return f, adapter, baseSHA
}

func adoptAndPlanNibPromotionIT(t *testing.T, f *nibPromotionFixture) reconcilePlanResult {
	t.Helper()
	changed, err := f.actor.reconcileNibTerminalCheck(f.ctx, f.actor.nibBridge(), f.check)
	require.NoError(t, err)
	require.True(t, changed)
	st := f.load()
	rec := st.Nodes["worker.a"]
	assert.NotEqual(t, node.StatusSucceeded, rec.Status)
	assert.True(t, rec.WorkPromotionPending)
	assert.False(t, isLocalDepSucceeded(&st, plan.NodeSpec{Address: "worker.a", Kind: "worker"}, ""))
	res := reconcilePlanResult{}
	require.NoError(t, f.actor.planWorkPromotionsLocked(&st, &res))
	require.Len(t, res.promotions, 1)
	f.save(st)
	return res
}

func TestNibWorkPromotionChainIntegrationPromotesBeforeDownstreamResolve(t *testing.T) {
	runID := "run-106-chain-positive"
	f, adapter, _ := newBareNibPromotionChain(t, runID)
	res := adoptAndPlanNibPromotionIT(t, f)
	assert.False(t, itBareRefExists(t, f.repoURL, "refs/heads/"+f.workRef))
	_, resolveErr := adapter.ResolveBranchSHA(f.ctx, f.repoURL, f.workRef, git.AuthConfig{})
	require.Error(t, resolveErr, "worker.b cannot resolve the shared work ref before promotion")

	require.NoError(t, f.actor.publishWorkPromotions(f.ctx, res.promotions, res.promotionReconciles))
	st := f.load()
	require.NoError(t, f.actor.planWorkPromotionsLocked(&st, &reconcilePlanResult{}))
	assert.Equal(t, node.StatusSucceeded, st.Nodes["worker.a"].Status)
	assert.True(t, isLocalDepSucceeded(&st, plan.NodeSpec{Address: "worker.a", Kind: "worker"}, ""))
	assert.Equal(t, f.commit, i106BareRevParse(t, f.repoURL, "refs/heads/"+f.workRef))
	resolved, err := adapter.ResolveBranchSHA(f.ctx, f.repoURL, f.workRef, git.AuthConfig{})
	require.NoError(t, err)
	assert.Equal(t, f.commit, resolved, "worker.b resolves the exact promoted commit")
	assert.Equal(t, []string{f.commit + "->" + f.workRef}, adapter.anchorSnapshot())
}

func TestNibWorkPromotionChainIntegrationFailureBlocksThenRetries(t *testing.T) {
	runID := "run-106-chain-failure"
	f, adapter, _ := newBareNibPromotionChain(t, runID)
	res := adoptAndPlanNibPromotionIT(t, f)
	adapter.mu.Lock()
	adapter.anchorErr = errors.New("injected push failure")
	adapter.anchorNext = 1
	adapter.mu.Unlock()

	require.NoError(t, f.actor.publishWorkPromotions(f.ctx, res.promotions, res.promotionReconciles))
	st := f.load()
	assert.False(t, isLocalDepSucceeded(&st, plan.NodeSpec{Address: "worker.a", Kind: "worker"}, ""))
	assert.False(t, itBareRefExists(t, f.repoURL, "refs/heads/"+f.workRef))
	assert.Contains(t, st.WorkPromotions[workPromotionKey(f.repoURL, f.workRef)].LastError, "injected push failure")

	*f.now = f.now.Add(gitOpInFlightGrace + time.Second)
	retry := reconcilePlanResult{}
	require.NoError(t, f.actor.planWorkPromotionsLocked(&st, &retry))
	require.Len(t, retry.promotions, 1)
	f.save(st)
	require.NoError(t, f.actor.publishWorkPromotions(f.ctx, retry.promotions, retry.promotionReconciles))

	st = f.load()
	require.NoError(t, f.actor.planWorkPromotionsLocked(&st, &reconcilePlanResult{}))
	assert.Equal(t, node.StatusSucceeded, st.Nodes["worker.a"].Status)
	assert.True(t, isLocalDepSucceeded(&st, plan.NodeSpec{Address: "worker.a", Kind: "worker"}, ""))
	assert.Equal(t, f.commit, i106BareRevParse(t, f.repoURL, "refs/heads/"+f.workRef))
}
