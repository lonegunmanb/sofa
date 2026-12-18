package run

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/legacy/node"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type nibPromotionTestClient struct {
	mu      sync.Mutex
	receipt *task.TerminalReceipt
	attempt uint64
	acks    []task.AckTaskTerminalReq
}

func (c *nibPromotionTestClient) SubmitTask(_ context.Context, spec model.TaskSpec, _ nibclient.SubmitTaskOptions) (*task.SubmitTaskResp, error) {
	return &task.SubmitTaskResp{Accepted: true, TaskID: spec.TaskID, Generation: spec.Generation}, nil
}

func (c *nibPromotionTestClient) GetTask(_ context.Context, _ string, generation uint64) (*task.GetTaskResp, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.receipt == nil {
		return &task.GetTaskResp{Found: true, Generation: generation, Status: model.TaskStatusRunning}, nil
	}
	receipt := *c.receipt
	return &task.GetTaskResp{
		Found: true, Generation: generation, Attempt: c.attempt,
		Status: receipt.Status, Terminal: &receipt,
	}, nil
}

func (c *nibPromotionTestClient) PauseTask(context.Context, task.PauseTaskReq) (*task.PauseTaskResp, error) {
	return &task.PauseTaskResp{Accepted: true}, nil
}

func (c *nibPromotionTestClient) ResumeTask(context.Context, task.ResumeTaskReq) (*task.ResumeTaskResp, error) {
	return &task.ResumeTaskResp{Accepted: true}, nil
}

func (c *nibPromotionTestClient) CancelTask(context.Context, task.CancelTaskReq) (*task.CancelTaskResp, error) {
	return &task.CancelTaskResp{Accepted: true}, nil
}

func (c *nibPromotionTestClient) AckTaskTerminal(_ context.Context, req task.AckTaskTerminalReq) (*task.AckTaskTerminalResp, error) {
	c.mu.Lock()
	c.acks = append(c.acks, req)
	c.mu.Unlock()
	return &task.AckTaskTerminalResp{Accepted: true}, nil
}

func (c *nibPromotionTestClient) ackCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.acks)
}

type nibPromotionFixture struct {
	t         *testing.T
	ctx       context.Context
	runID     string
	repoURL   string
	candidate string
	commit    string
	workRef   string
	now       *time.Time
	client    *nibPromotionTestClient
	git       *probeGitAdapter
	actor     *RunActor
	sm        *probeStateManager
	check     nibTerminalCheck
}

func newNibPromotionFixture(t *testing.T, candidateCommit string) *nibPromotionFixture {
	t.Helper()
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	f := &nibPromotionFixture{
		t: t, ctx: context.Background(), runID: "run-106-promotion",
		repoURL: "https://github.com/example/sofa.git", commit: candidateCommit,
		now: &now, client: &nibPromotionTestClient{attempt: 1},
		git: &probeGitAdapter{branchTips: map[string]string{}}, sm: newProbeStateManager(),
	}
	f.candidate = runner.AttemptScopedBranch(git.CandidateBranchName(f.runID, "worker.a", 2), 2, 1)
	f.workRef = git.WorkBranchName(f.runID, "worker.a")
	f.git.resolveFn = func(repoURL, ref string) (string, error) {
		if repoURL != f.repoURL || ref != f.candidate {
			return "", errors.New("unexpected candidate resolve: " + ref)
		}
		return f.commit, nil
	}
	taskID := nibTaskID(f.runID, "worker.a", NibTaskRoleWorker, 2)
	f.check = nibTerminalCheck{canonAddr: "worker.a", taskID: taskID, generation: 2, issuedAt: now.Add(-time.Minute)}
	f.client.receipt = &task.TerminalReceipt{
		TaskID: taskID, Generation: 2, Status: model.TaskStatusSucceeded,
		OutcomeDigest: "digest-106", FinishedAt: now,
	}
	f.sm.seed(t, runStateKey, persistedRunState{
		RunID: f.runID, Status: RunStatusRunning,
		Nodes: map[string]*nodeStateRecord{
			"worker.a": {
				Address: "worker.a", CanonicalAddress: "worker.a", Kind: "worker",
				Status: node.StatusRunning, CurrentEpoch: 2, Generation: 2,
				TaskID: taskID, IssuedAt: now.Add(-time.Minute), RepoURL: f.repoURL,
			},
			"worker.b": {
				Address: "worker.b", CanonicalAddress: "worker.b", Kind: "worker",
				Status: node.StatusPending, CurrentEpoch: 1, RepoURL: f.repoURL,
				BasedSource: f.workRef,
			},
		},
	})
	opts := RunOptions{
		NibBridge:  NewNibTaskBridge(f.client, func() time.Time { return *f.now }),
		GitAdapter: f.git,
		Clock:      func() time.Time { return *f.now },
	}
	f.actor = newProbeRunActor(t, f.runID, f.sm, opts)
	return f
}

func (f *nibPromotionFixture) load() persistedRunState {
	f.t.Helper()
	st, ok, err := f.actor.loadStateLocked(f.ctx)
	require.NoError(f.t, err)
	require.True(f.t, ok)
	return st
}

func (f *nibPromotionFixture) save(st persistedRunState) {
	f.t.Helper()
	require.NoError(f.t, f.actor.saveStateLocked(f.ctx, st))
}

func TestNibWorkerTerminalAdoptionWaitsForSharedWorkPromotion(t *testing.T) {
	f := newNibPromotionFixture(t, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	changed, err := f.actor.reconcileNibTerminalCheck(f.ctx, f.actor.nibBridge(), f.check)
	require.NoError(t, err)
	assert.True(t, changed)
	assert.Equal(t, 1, f.client.ackCount())

	st := f.load()
	rec := st.Nodes["worker.a"]
	assert.Equal(t, node.StatusRunning, rec.Status, "terminal adoption must not mark the worker SUCCEEDED before promotion")
	assert.True(t, rec.WorkPromotionPending)
	assert.Equal(t, f.candidate, rec.CandidateBranch)
	assert.Equal(t, f.commit, rec.CommitSHA)
	assert.Equal(t, f.workRef, rec.WorkBranch)
	assert.False(t, workPromotionPublished(&st, rec))
	assert.False(t, isLocalDepSucceeded(&st, plan.NodeSpec{Address: "worker.a", Kind: "worker"}, ""),
		"worker.b must remain blocked while the shared work ref is unpublished")
	assert.Contains(t, f.git.resolved, f.repoURL+"@"+f.candidate)
	assert.Contains(t, f.candidate, "/g2-a1/e2", "generation 2 attempt 1 epoch 2 must resolve the attempt-scoped ref")
}

func TestNibWorkerPromotionFailureBlocksAndRetriesIdempotently(t *testing.T) {
	f := newNibPromotionFixture(t, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	_, err := f.actor.reconcileNibTerminalCheck(f.ctx, f.actor.nibBridge(), f.check)
	require.NoError(t, err)

	st := f.load()
	res := reconcilePlanResult{}
	require.NoError(t, f.actor.planWorkPromotionsLocked(&st, &res))
	require.Len(t, res.promotions, 1)
	f.save(st)

	f.git.anchorErr = errors.New("injected promotion push failure")
	require.NoError(t, f.actor.publishWorkPromotions(f.ctx, res.promotions, res.promotionReconciles))
	st = f.load()
	assert.True(t, st.Nodes["worker.a"].WorkPromotionPending, "node must stay promotion-pending after a failed push")
	assert.False(t, isLocalDepSucceeded(&st, plan.NodeSpec{Address: "worker.a", Kind: "worker"}, ""))
	promo := st.WorkPromotions[workPromotionKey(f.repoURL, f.workRef)]
	assert.Contains(t, promo.LastError, "injected promotion push failure")
	assert.Empty(t, promo.InFlightSHA)
	assert.Empty(t, f.git.branchTips[f.workRef])

	backoff := reconcilePlanResult{}
	require.NoError(t, f.actor.planWorkPromotionsLocked(&st, &backoff))
	assert.Empty(t, backoff.promotions, "failed promotion must back off before retrying")
	assert.Len(t, f.git.anchored, 1)

	*f.now = f.now.Add(gitOpInFlightGrace + time.Second)
	f.git.anchorErr = nil
	retry := reconcilePlanResult{}
	require.NoError(t, f.actor.planWorkPromotionsLocked(&st, &retry))
	require.Len(t, retry.promotions, 1)
	f.save(st)
	require.NoError(t, f.actor.publishWorkPromotions(f.ctx, retry.promotions, retry.promotionReconciles))

	st = f.load()
	published := reconcilePlanResult{}
	require.NoError(t, f.actor.planWorkPromotionsLocked(&st, &published))
	assert.Equal(t, node.StatusSucceeded, st.Nodes["worker.a"].Status)
	assert.False(t, st.Nodes["worker.a"].WorkPromotionPending)
	assert.True(t, workPromotionPublished(&st, st.Nodes["worker.a"]))
	assert.True(t, isLocalDepSucceeded(&st, plan.NodeSpec{Address: "worker.a", Kind: "worker"}, ""))
	assert.Contains(t, f.git.anchored[1], f.commit+"->"+f.workRef)
	assert.Len(t, f.git.anchored, 2)

	f.save(st)
	again := reconcilePlanResult{}
	require.NoError(t, f.actor.planWorkPromotionsLocked(&st, &again))
	assert.Empty(t, again.promotions)
	changed, err := f.actor.reconcileNibTerminalCheck(f.ctx, f.actor.nibBridge(), f.check)
	require.NoError(t, err)
	assert.False(t, changed)
	assert.Equal(t, 1, f.client.ackCount(), "terminal receipt must be adopted and acknowledged only once")
	assert.Len(t, f.git.anchored, 2, "repeated reconcile must not republish the work ref")
}

func TestNibWorkerLegacyRecordWithoutRepoSkipsPromotion(t *testing.T) {
	const runID = "run-106-legacy"
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	taskID := nibTaskID(runID, "worker.a", NibTaskRoleWorker, 1)
	sm := newProbeStateManager()
	sm.seed(t, runStateKey, persistedRunState{
		RunID: runID, Status: RunStatusRunning,
		Nodes: map[string]*nodeStateRecord{
			"worker.a": {
				Address: "worker.a", CanonicalAddress: "worker.a", Kind: "worker",
				Status: node.StatusRunning, CurrentEpoch: 1, Generation: 1,
				TaskID: taskID, IssuedAt: now.Add(-time.Minute),
			},
		},
	})
	client := &nibPromotionTestClient{receipt: &task.TerminalReceipt{
		TaskID: taskID, Generation: 1, Status: model.TaskStatusSucceeded, FinishedAt: now,
	}}
	a := newProbeRunActor(t, runID, sm, RunOptions{
		NibBridge: NewNibTaskBridge(client, func() time.Time { return now }),
		Clock:     func() time.Time { return now },
	})
	check := nibTerminalCheck{canonAddr: "worker.a", taskID: taskID, generation: 1, issuedAt: now.Add(-time.Minute)}
	changed, err := a.reconcileNibTerminalCheck(context.Background(), a.nibBridge(), check)
	require.NoError(t, err)
	assert.True(t, changed)
	st, ok, err := a.loadStateLocked(context.Background())
	require.NoError(t, err)
	require.True(t, ok)
	rec := st.Nodes["worker.a"]
	assert.Equal(t, node.StatusSucceeded, rec.Status)
	assert.False(t, rec.WorkPromotionPending)
	assert.Empty(t, st.WorkPromotions)
	assert.Empty(t, rec.ErrorMessage)
}

func TestMergeDispatchUsesExactSharedBaseAndWorkRefs(t *testing.T) {
	const (
		runID     = "run-106-merge-dispatch"
		mergeAddr = "merge.m1"
		workerSHA = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	)
	baseRef := git.BaseBranchName(runID, mergeAddr)
	workRef := git.WorkBranchName(runID, mergeAddr)
	rec := &nodeStateRecord{
		Address: mergeAddr, CanonicalAddress: mergeAddr, Kind: "merge",
		Status: node.StatusPending, MergeEpoch: 1, BaseSHA: workerSHA,
		BaseAnchorRef: baseRef, BaseAnchorSHA: workerSHA,
	}
	st := persistedRunState{RunID: runID, Status: RunStatusRunning, Nodes: map[string]*nodeStateRecord{mergeAddr: rec}}
	res := reconcilePlanResult{}
	dispatchPlan := mergeDispatchPlan{
		st: &st, rec: rec, currentPlan: &plan.Plan{}, repoURL: "https://github.com/example/sofa.git",
		target: workRef, mergeBase: resolveMergeBaseSource(rec, "main"), res: &res,
		mat: MergePolicy{Strategy: "rebase"},
	}
	enqueueMergeCandidatesLocked(dispatchPlan, []mergeCandidateSource{{
		canonAddr: "worker.a", epoch: 1,
		workBranch:      git.WorkBranchName(runID, "worker.a"),
		candidateBranch: git.CandidateBranchName(runID, "worker.a", 1),
		commitSHA:       "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	}})

	require.Len(t, res.enqueues, 1)
	enq := res.enqueues[0]
	assert.Equal(t, baseRef, dispatchPlan.mergeBase, "RunActor merge dispatch must use the unscoped base anchor ref")
	assert.Equal(t, baseRef, enq.req.BasedSource)
	assert.Equal(t, workRef, enq.targetBranch)
}
