package run_test

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/legacy/node"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	issue106RepoURL = "https://github.com/example/sofa.git"
	issue106SHAW1   = "3333333333333333333333333333333333333333"
)

type issue106TerminalMark struct {
	generation uint64
	attempt    uint64
}

// issue106NibClient is a minimal NibTaskClient: submissions stay QUEUED until a test marks them
// SUCCEEDED with an explicit attempt, which lets the RunActor observe the real nib adoption path.
type issue106NibClient struct {
	mu       sync.Mutex
	specs    []model.TaskSpec
	terminal map[string]issue106TerminalMark
	acks     []string
	onSubmit func(spec model.TaskSpec, ordinal int)
}

func newIssue106NibClient() *issue106NibClient {
	return &issue106NibClient{terminal: make(map[string]issue106TerminalMark)}
}

func (c *issue106NibClient) SubmitTask(
	_ context.Context, spec model.TaskSpec, _ nibclient.SubmitTaskOptions,
) (*task.SubmitTaskResp, error) {
	c.mu.Lock()
	c.specs = append(c.specs, spec)
	ordinal := len(c.specs) - 1
	observer := c.onSubmit
	c.mu.Unlock()
	if observer != nil {
		observer(spec, ordinal)
	}
	return &task.SubmitTaskResp{
		Accepted: true, TaskID: spec.TaskID, Generation: spec.Generation, Status: model.TaskStatusQueued,
	}, nil
}

func (c *issue106NibClient) GetTask(
	_ context.Context, taskID string, generation uint64,
) (*task.GetTaskResp, error) {
	c.mu.Lock()
	mark, done := c.terminal[taskID]
	c.mu.Unlock()
	if !done || mark.generation != generation {
		return &task.GetTaskResp{Found: true, Generation: generation, Status: model.TaskStatusQueued}, nil
	}
	return &task.GetTaskResp{
		Found:      true,
		Generation: generation,
		Status:     model.TaskStatusSucceeded,
		Attempt:    mark.attempt,
		Terminal: &task.TerminalReceipt{
			TaskID:        taskID,
			Generation:    generation,
			Status:        model.TaskStatusSucceeded,
			OutcomeDigest: "issue106-" + taskID,
			FinishedAt:    time.Now().UTC(),
		},
	}, nil
}

func (c *issue106NibClient) PauseTask(context.Context, task.PauseTaskReq) (*task.PauseTaskResp, error) {
	return &task.PauseTaskResp{Accepted: true, Status: model.TaskStatusPaused}, nil
}

func (c *issue106NibClient) ResumeTask(context.Context, task.ResumeTaskReq) (*task.ResumeTaskResp, error) {
	return &task.ResumeTaskResp{Accepted: true, Status: model.TaskStatusQueued}, nil
}

func (c *issue106NibClient) CancelTask(context.Context, task.CancelTaskReq) (*task.CancelTaskResp, error) {
	return &task.CancelTaskResp{Accepted: true, Status: model.TaskStatusCanceled}, nil
}

func (c *issue106NibClient) AckTaskTerminal(
	_ context.Context, req task.AckTaskTerminalReq,
) (*task.AckTaskTerminalResp, error) {
	c.mu.Lock()
	c.acks = append(c.acks, req.TaskID)
	c.mu.Unlock()
	return &task.AckTaskTerminalResp{Accepted: true}, nil
}

func (c *issue106NibClient) completeSubmitted(attempt uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, spec := range c.specs {
		c.terminal[spec.TaskID] = issue106TerminalMark{generation: spec.Generation, attempt: attempt}
	}
}

func (c *issue106NibClient) submittedCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.specs)
}

func startIssue106NibRun(t *testing.T, runID string) (*runHarness, *issue106NibClient, *captureTaskDispatcher) {
	t.Helper()
	nibFake := newIssue106NibClient()
	pub := &relayAsyncPublisher{}
	disp := &captureTaskDispatcher{autoAnchor: true, holdWorkPromotions: true}
	h := newRunHarnessTunedWithDeps(t, runID, nil, func(opts *run.RunOptions) {
		opts.NodeController = nil
		opts.NibBridge = run.NewNibTaskBridge(nibFake, func() time.Time { return time.Now().UTC() })
		opts.TaskDispatcher = disp
		opts.RelayPublisher = pub
	})
	disp.invoker = &run.LocalRunCallbackInvoker{Actor: h.runActor}

	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, runID, map[string]string{
		"main.sofa.hcl": branchSyncPlan,
	})
	_, err := h.runClient.StartRun(h.ctx, &run.StartRunReq{
		RunID:       runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		h.pumpAsync(t, "issue106_start")
		return nibFake.submittedCount() > 0
	}, 10*time.Second, 2*time.Millisecond, "worker.w1 must be submitted through nib")
	return h, nibFake, disp
}

func issue106AdvanceToResolve(
	t *testing.T, h *runHarness, nibFake *issue106NibClient, disp *captureTaskDispatcher,
) (string, string, run.GitTaskRequest) {
	t.Helper()
	runID := h.runID
	candidate := runner.AttemptScopedBranch(git.CandidateBranchName(runID, "worker.w1", 1), 1, 1)
	workRef := git.WorkBranchName(runID, "worker.w1")
	h.gitAdapter.setBranchSHA(issue106RepoURL, candidate, issue106SHAW1)

	nibFake.completeSubmitted(1)
	require.Eventually(t, func() bool {
		h.pumpAsync(t, "issue106_nib_adoption")
		return len(promotionTasksOfKind(disp.gitTasks(), run.GitOpResolveWorkCandidate)) == 1
	}, 10*time.Second, 2*time.Millisecond, "nib terminal adoption must schedule candidate resolution")

	resolves := promotionTasksOfKind(disp.gitTasks(), run.GitOpResolveWorkCandidate)
	require.Len(t, resolves, 1)
	assert.Equal(t, candidate, resolves[0].Ref)
	assert.Equal(t, 1, nibFake.submittedCount(), "worker.w2 must stay blocked while worker.w1 is unpromoted")
	w1 := qcNodeSummary(t, h, "worker.w1")
	assert.NotEqual(t, node.StatusSucceeded, w1.Status)
	assert.Equal(t, workRef, w1.WorkBranch)
	assert.Empty(t, w1.CommitSHA, "the candidate commit is not known until the resolve callback")
	return candidate, workRef, resolves[0]
}

func issue106ResolveCandidate(
	t *testing.T, h *runHarness, disp *captureTaskDispatcher, resolve run.GitTaskRequest,
	workRef string,
) run.GitTaskRequest {
	t.Helper()
	_, err := h.runActor.OnGitTaskResult(h.ctx, &run.GitTaskResultReq{
		RunID:       h.runID,
		NodeAddr:    resolve.NodeAddr,
		Kind:        resolve.Kind,
		Token:       resolve.Token,
		Ref:         resolve.Ref,
		ResolvedSHA: issue106SHAW1,
		OccurredAt:  time.Now().UTC(),
	})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		h.pumpAsync(t, "issue106_promote")
		return len(promotionTasksOfKind(disp.gitTasks(), run.GitOpPublishWorkPromotion)) >= 1
	}, 10*time.Second, 2*time.Millisecond, "the resolved candidate must schedule shared promotion")
	publishes := promotionTasksOfKind(disp.gitTasks(), run.GitOpPublishWorkPromotion)
	publish := publishes[len(publishes)-1]
	assert.Equal(t, workRef, publish.Ref)
	assert.Equal(t, issue106SHAW1, publish.BaseSHA)
	return publish
}

func issue106CompletePromotion(
	t *testing.T, h *runHarness, publish run.GitTaskRequest, resolvedSHA string,
) {
	t.Helper()
	_, err := h.runActor.OnGitTaskResult(h.ctx, &run.GitTaskResultReq{
		RunID:       h.runID,
		NodeAddr:    publish.NodeAddr,
		Kind:        publish.Kind,
		Token:       publish.Token,
		Ref:         publish.Ref,
		BaseSHA:     publish.BaseSHA,
		ResolvedSHA: resolvedSHA,
		OccurredAt:  time.Now().UTC(),
	})
	require.NoError(t, err)
}

func TestIssue106NibWorkerPromotionBarrierOrdersSuccessAndDownstream(t *testing.T) {
	t.Parallel()
	h, nibFake, disp := startIssue106NibRun(t, "run-106-nib-barrier")

	_, workRef, resolve := issue106AdvanceToResolve(t, h, nibFake, disp)
	publish := issue106ResolveCandidate(t, h, disp, resolve, workRef)
	assert.Empty(t, publish.ExpectedOldSHA)
	assert.Equal(t, 1, nibFake.submittedCount(), "worker.w2 must not dispatch while the promotion is in flight")
	assert.NotEqual(t, node.StatusSucceeded, qcNodeSummary(t, h, "worker.w1").Status)

	issue106CompletePromotion(t, h, publish, issue106SHAW1)
	require.Eventually(t, func() bool {
		h.pumpAsync(t, "issue106_promotion_confirmed")
		return nibFake.submittedCount() == 2
	}, 10*time.Second, 2*time.Millisecond,
		"worker.w2 must dispatch only after worker.w1's shared work ref is confirmed")
	assert.Equal(t, node.StatusSucceeded, qcNodeSummary(t, h, "worker.w1").Status)

	publishCount := len(promotionTasksOfKind(disp.gitTasks(), run.GitOpPublishWorkPromotion))
	require.Equal(t, 1, publishCount)
	for i := 0; i < 2; i++ {
		h.pumpAsync(t, "issue106_idempotent_rerun")
	}
	assert.Len(t, promotionTasksOfKind(disp.gitTasks(), run.GitOpPublishWorkPromotion), publishCount,
		"a confirmed promotion must never be pushed twice")

	issue106CompletePromotion(t, h, publish, issue106SHAW1)
	h.pumpAsync(t, "issue106_stale_replay")
	assert.Len(t, promotionTasksOfKind(disp.gitTasks(), run.GitOpPublishWorkPromotion), publishCount,
		"replaying a completed promotion callback must not enqueue another push")
}

func TestIssue106NibWorkerPromotionFailureBlocksSuccessAndDownstream(t *testing.T) {
	t.Parallel()
	h, nibFake, disp := startIssue106NibRun(t, "run-106-nib-failure")

	_, workRef, resolve := issue106AdvanceToResolve(t, h, nibFake, disp)
	publish := issue106ResolveCandidate(t, h, disp, resolve, workRef)

	_, err := h.runActor.OnGitTaskResult(h.ctx, &run.GitTaskResultReq{
		RunID:        h.runID,
		NodeAddr:     publish.NodeAddr,
		Kind:         publish.Kind,
		Token:        publish.Token,
		Ref:          publish.Ref,
		BaseSHA:      publish.BaseSHA,
		ErrorMessage: "remote rejected promotion",
		OccurredAt:   time.Now().UTC(),
	})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		h.pumpAsync(t, "issue106_promotion_retry")
		return len(promotionTasksOfKind(disp.gitTasks(), run.GitOpPublishWorkPromotion)) == 2
	}, 10*time.Second, 2*time.Millisecond, "a failed promotion must be retried")

	snapshot := qcNodeSummary(t, h, "worker.w1")
	assert.NotEqual(t, node.StatusSucceeded, snapshot.Status, "a failed promotion must keep the worker non-SUCCEEDED")
	assert.Equal(t, 1, nibFake.submittedCount(), "a failed promotion must not dispatch downstream worker.w2")
	assert.NotEqual(t, run.RunStatusSucceeded, qcRunStatus(t, h))

	publishes := promotionTasksOfKind(disp.gitTasks(), run.GitOpPublishWorkPromotion)
	retry := publishes[len(publishes)-1]
	assert.Equal(t, issue106SHAW1, retry.BaseSHA)
	issue106CompletePromotion(t, h, retry, issue106SHAW1)
	require.Eventually(t, func() bool {
		h.pumpAsync(t, "issue106_retry_confirmed")
		return nibFake.submittedCount() == 2
	}, 10*time.Second, 2*time.Millisecond, "the retried promotion must still unblock worker.w2 once confirmed")
}

func TestIssue106NibWorkerLostPromotionCallbackReconcilesRemoteTip(t *testing.T) {
	t.Parallel()
	h, nibFake, disp := startIssue106NibRun(t, "run-106-nib-lost-callback")

	_, workRef, resolve := issue106AdvanceToResolve(t, h, nibFake, disp)
	publish := issue106ResolveCandidate(t, h, disp, resolve, workRef)
	require.Len(t, promotionTasksOfKind(disp.gitTasks(), run.GitOpPublishWorkPromotion), 1)

	h.gitAdapter.setBranchSHA(issue106RepoURL, workRef, shaBase)
	h.clock.Advance(36 * time.Second)
	require.Eventually(t, func() bool {
		h.pumpAsync(t, "issue106_lost_promotion_reconcile")
		return len(promotionTasksOfKind(disp.gitTasks(), run.GitOpReconcileWorkPromotion)) == 1
	}, 10*time.Second, 2*time.Millisecond, "an abandoned promotion must reconcile via ls-remote")
	assert.Len(t, promotionTasksOfKind(disp.gitTasks(), run.GitOpPublishWorkPromotion), 1,
		"reconciliation must finish before a replacement promotion launches")

	reconcile := promotionTasksOfKind(disp.gitTasks(), run.GitOpReconcileWorkPromotion)[0]
	_, err := h.runActor.OnGitTaskResult(h.ctx, &run.GitTaskResultReq{
		RunID:       h.runID,
		NodeAddr:    reconcile.NodeAddr,
		Kind:        reconcile.Kind,
		Token:       reconcile.Token,
		Ref:         reconcile.Ref,
		BaseSHA:     reconcile.BaseSHA,
		ResolvedSHA: shaBase,
		OccurredAt:  time.Now().UTC(),
	})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		h.pumpAsync(t, "issue106_replacement_promotion")
		return len(promotionTasksOfKind(disp.gitTasks(), run.GitOpPublishWorkPromotion)) == 2
	}, 10*time.Second, 2*time.Millisecond)

	publishes := promotionTasksOfKind(disp.gitTasks(), run.GitOpPublishWorkPromotion)
	replacement := publishes[len(publishes)-1]
	assert.Equal(t, shaBase, replacement.ExpectedOldSHA, "the reconciled remote tip must become the next lease")
	assert.Equal(t, issue106SHAW1, replacement.BaseSHA)
	assert.Equal(t, 1, nibFake.submittedCount())

	issue106CompletePromotion(t, h, replacement, issue106SHAW1)
	require.Eventually(t, func() bool {
		h.pumpAsync(t, "issue106_reconciled_confirmed")
		return nibFake.submittedCount() == 2
	}, 10*time.Second, 2*time.Millisecond, "worker.w2 must dispatch after the reconciled promotion confirms")
	assert.Equal(t, publish.Ref, replacement.Ref)
}

type issue106PersistedNode struct {
	Status               node.NodeStatus `json:"status"`
	WorkPromotionPending bool            `json:"work_promotion_pending"`
	CommitSHA            string          `json:"commit_sha"`
	CandidateBranch      string          `json:"candidate_branch"`
}

type issue106PersistedPromotion struct {
	InFlightSHA string `json:"in_flight_sha"`
	PromotedSHA string `json:"promoted_sha"`
	LastError   string `json:"last_error"`
}

func startIssue106SyncNibRun(t *testing.T, runID string) (*runHarness, *issue106NibClient) {
	t.Helper()
	nibFake := newIssue106NibClient()
	h := newRunHarnessTunedWithDeps(t, runID, nil, func(opts *run.RunOptions) {
		opts.NodeController = nil
		opts.NibBridge = run.NewNibTaskBridge(nibFake, func() time.Time { return time.Now().UTC() })
		opts.TaskDispatcher = nil
		opts.RelayPublisher = nil
	})
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, runID, map[string]string{
		"main.sofa.hcl": branchSyncPlan,
	})
	_, err := h.runClient.StartRun(h.ctx, &run.StartRunReq{
		RunID:       runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)
	require.Equal(t, 1, nibFake.submittedCount(), "start must submit worker.w1 through nib")
	return h, nibFake
}

func issue106ReadPersistedNode(t *testing.T, h *runHarness, canon string) issue106PersistedNode {
	t.Helper()
	h.runSM.mu.Lock()
	raw := make([][]byte, 0, len(h.runSM.persisted))
	for _, data := range h.runSM.persisted {
		raw = append(raw, append([]byte(nil), data...))
	}
	h.runSM.mu.Unlock()
	for _, data := range raw {
		var st struct {
			Nodes map[string]issue106PersistedNode `json:"nodes"`
		}
		if err := json.Unmarshal(data, &st); err != nil || len(st.Nodes) == 0 {
			continue
		}
		if rec, ok := st.Nodes[canon]; ok {
			return rec
		}
	}
	t.Fatalf("node %s not found in persisted run state", canon)
	return issue106PersistedNode{}
}

func issue106ReadPersistedPromotion(t *testing.T, h *runHarness, targetRef string) (issue106PersistedPromotion, bool) {
	t.Helper()
	h.runSM.mu.Lock()
	raw := make([][]byte, 0, len(h.runSM.persisted))
	for _, data := range h.runSM.persisted {
		raw = append(raw, append([]byte(nil), data...))
	}
	h.runSM.mu.Unlock()
	for _, data := range raw {
		var st struct {
			WorkPromotions map[string]issue106PersistedPromotion `json:"work_promotions"`
		}
		if err := json.Unmarshal(data, &st); err != nil {
			continue
		}
		for key, promo := range st.WorkPromotions {
			if len(key) >= len(targetRef) && key[len(key)-len(targetRef):] == targetRef {
				return promo, true
			}
		}
	}
	return issue106PersistedPromotion{}, false
}

func TestIssue106SyncCandidateResolutionFailureRemainsRetryable(t *testing.T) {
	t.Parallel()
	runID := "run-106-sync-resolve-retry"
	h, nibFake := startIssue106SyncNibRun(t, runID)

	candidate := runner.AttemptScopedBranch(git.CandidateBranchName(runID, "worker.w1", 1), 1, 1)
	workRef := git.WorkBranchName(runID, "worker.w1")
	h.gitAdapter.setBranchSHA(issue106RepoURL, candidate, issue106SHAW1)
	h.gitAdapter.failResolveOnce(issue106RepoURL, candidate)
	nibFake.completeSubmitted(1)

	resp, err := h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "issue106_sync_resolve_failure"})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusRunning, resp.Status)
	assert.Equal(t, run.RunStatusRunning, qcRunStatus(t, h))
	rec := issue106ReadPersistedNode(t, h, "worker.w1")
	assert.Equal(t, node.StatusRunning, rec.Status)
	assert.True(t, rec.WorkPromotionPending, "a failed candidate resolution must preserve the promotion intent")
	assert.Equal(t, candidate, rec.CandidateBranch)
	assert.Empty(t, rec.CommitSHA, "the unresolved candidate must not acquire a synthetic commit")
	assert.Equal(t, 1, nibFake.submittedCount(), "a failed resolution must not dispatch downstream worker.w2")
	_, anchored := h.gitAdapter.knownBranch(issue106RepoURL, workRef)
	assert.False(t, anchored, "no shared work ref may be published on a failed resolution")

	resp, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "issue106_sync_resolve_retry"})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusRunning, resp.Status)
	sharedSHA, ok := h.gitAdapter.knownBranch(issue106RepoURL, workRef)
	require.True(t, ok, "the retried resolution must promote the shared work ref")
	assert.Equal(t, issue106SHAW1, sharedSHA)
	rec = issue106ReadPersistedNode(t, h, "worker.w1")
	assert.Equal(t, node.StatusSucceeded, rec.Status)
	assert.False(t, rec.WorkPromotionPending)
	assert.Equal(t, issue106SHAW1, rec.CommitSHA)
	assert.Equal(t, 2, nibFake.submittedCount(), "downstream worker.w2 must dispatch after promotion confirms")
}

func TestIssue106SyncPromotionFailureRemainsRetryable(t *testing.T) {
	t.Parallel()
	runID := "run-106-sync-promote-retry"
	h, nibFake := startIssue106SyncNibRun(t, runID)

	candidate := runner.AttemptScopedBranch(git.CandidateBranchName(runID, "worker.w1", 1), 1, 1)
	workRef := git.WorkBranchName(runID, "worker.w1")
	h.gitAdapter.setBranchSHA(issue106RepoURL, candidate, issue106SHAW1)
	h.gitAdapter.failAnchorOnce(issue106RepoURL, workRef)
	nibFake.completeSubmitted(1)

	resp, err := h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "issue106_sync_promotion_failure"})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusRunning, resp.Status)
	assert.Equal(t, run.RunStatusRunning, qcRunStatus(t, h))
	rec := issue106ReadPersistedNode(t, h, "worker.w1")
	assert.Equal(t, node.StatusRunning, rec.Status)
	assert.True(t, rec.WorkPromotionPending, "a failed promotion must keep the node promotion-pending")
	assert.Equal(t, issue106SHAW1, rec.CommitSHA)
	promo, ok := issue106ReadPersistedPromotion(t, h, workRef)
	require.True(t, ok, "the failed promotion must remain in the durable ledger")
	assert.Empty(t, promo.InFlightSHA, "a failed promotion must drop the in-flight marker so it retries immediately")
	assert.NotEmpty(t, promo.LastError)
	_, anchored := h.gitAdapter.knownBranch(issue106RepoURL, workRef)
	assert.False(t, anchored, "the failed push must not confirm the shared work ref")
	assert.Equal(t, 1, nibFake.submittedCount(), "a failed promotion must not dispatch downstream worker.w2")

	resp, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "issue106_sync_promotion_retry"})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusRunning, resp.Status)
	sharedSHA, ok := h.gitAdapter.knownBranch(issue106RepoURL, workRef)
	require.True(t, ok, "the retried promotion must confirm the shared work ref")
	assert.Equal(t, issue106SHAW1, sharedSHA)
	rec = issue106ReadPersistedNode(t, h, "worker.w1")
	assert.Equal(t, node.StatusSucceeded, rec.Status)
	assert.False(t, rec.WorkPromotionPending)
	assert.Equal(t, 2, nibFake.submittedCount(), "downstream worker.w2 must dispatch only after the retry confirms")
}
