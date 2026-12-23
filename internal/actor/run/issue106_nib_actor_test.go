package run_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/git"
	gitx "github.com/lonegunmanb/sofa/internal/git/substrate"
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
	cancels  []task.CancelTaskReq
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

func (c *issue106NibClient) CancelTask(_ context.Context, req task.CancelTaskReq) (*task.CancelTaskResp, error) {
	c.mu.Lock()
	c.cancels = append(c.cancels, req)
	c.mu.Unlock()
	return &task.CancelTaskResp{Accepted: true, Status: model.TaskStatusCanceled}, nil
}

func (c *issue106NibClient) specSnapshot() []model.TaskSpec {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]model.TaskSpec(nil), c.specs...)
}

func (c *issue106NibClient) cancelSnapshot() []task.CancelTaskReq {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]task.CancelTaskReq(nil), c.cancels...)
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
	assert.NotEqual(t, run.StatusSucceeded, w1.Status)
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
	assert.NotEqual(t, run.StatusSucceeded, qcNodeSummary(t, h, "worker.w1").Status)

	issue106CompletePromotion(t, h, publish, issue106SHAW1)
	require.Eventually(t, func() bool {
		h.pumpAsync(t, "issue106_promotion_confirmed")
		return nibFake.submittedCount() == 2
	}, 10*time.Second, 2*time.Millisecond,
		"worker.w2 must dispatch only after worker.w1's shared work ref is confirmed")
	assert.Equal(t, run.StatusSucceeded, qcNodeSummary(t, h, "worker.w1").Status)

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
		ErrorMessage: "connection reset after remote ref update",
		OccurredAt:   time.Now().UTC(),
	})
	require.NoError(t, err)
	for i := 0; i < 3; i++ {
		h.pumpAsync(t, "issue106_promotion_wait_reconcile")
	}
	assert.Len(t, promotionTasksOfKind(disp.gitTasks(), run.GitOpPublishWorkPromotion), 1,
		"an uncertain failed push must not launch a replacement with the cached lease before reconciliation")
	snapshot := qcNodeSummary(t, h, "worker.w1")
	assert.NotEqual(t, run.StatusSucceeded, snapshot.Status, "a failed promotion must keep the worker non-SUCCEEDED")
	assert.Equal(t, 1, nibFake.submittedCount(), "a failed promotion must not dispatch downstream worker.w2")
	assert.NotEqual(t, run.RunStatusSucceeded, qcRunStatus(t, h))
	promo, ok := issue106ReadPersistedPromotion(t, h, workRef)
	require.True(t, ok)
	assert.Equal(t, issue106SHAW1, promo.InFlightSHA,
		"an uncertain failed push must preserve its durable in-flight marker for reconciliation")
	assert.NotEmpty(t, promo.LastError)

	h.gitAdapter.setBranchSHA(issue106RepoURL, workRef, shaBase)
	h.clock.Advance(run.GitOpInFlightGrace + time.Second)
	require.Eventually(t, func() bool {
		h.pumpAsync(t, "issue106_promotion_reconcile")
		return len(promotionTasksOfKind(disp.gitTasks(), run.GitOpReconcileWorkPromotion)) == 1
	}, 10*time.Second, 2*time.Millisecond,
		"an uncertain failed push must reconcile the remote tip after the grace window")
	reconcile := promotionTasksOfKind(disp.gitTasks(), run.GitOpReconcileWorkPromotion)[0]
	assert.Equal(t, workRef, reconcile.Ref)
	assert.Equal(t, issue106SHAW1, reconcile.BaseSHA, "reconciliation must probe the in-flight commit")
	assert.Len(t, promotionTasksOfKind(disp.gitTasks(), run.GitOpPublishWorkPromotion), 1,
		"reconciliation must finish before a replacement promotion launches")

	_, err = h.runActor.OnGitTaskResult(h.ctx, &run.GitTaskResultReq{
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
		h.pumpAsync(t, "issue106_promotion_retry")
		return len(promotionTasksOfKind(disp.gitTasks(), run.GitOpPublishWorkPromotion)) == 2
	}, 10*time.Second, 2*time.Millisecond, "a reconciled promotion must be retried")

	publishes := promotionTasksOfKind(disp.gitTasks(), run.GitOpPublishWorkPromotion)
	retry := publishes[len(publishes)-1]
	assert.Equal(t, issue106SHAW1, retry.BaseSHA)
	assert.Equal(t, shaBase, retry.ExpectedOldSHA, "the reconciled remote tip must become the retry lease")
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
	h.clock.Advance(run.GitOpInFlightGrace + time.Second)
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

func TestIssue106NibWorkerFailedPromotionReconcilePreservesInFlight(t *testing.T) {
	t.Parallel()
	h, nibFake, disp := startIssue106NibRun(t, "run-106-nib-reconcile-failure")

	_, workRef, resolve := issue106AdvanceToResolve(t, h, nibFake, disp)
	issue106ResolveCandidate(t, h, disp, resolve, workRef)
	require.Len(t, promotionTasksOfKind(disp.gitTasks(), run.GitOpPublishWorkPromotion), 1)

	h.gitAdapter.setBranchSHA(issue106RepoURL, workRef, shaBase)
	h.clock.Advance(run.GitOpInFlightGrace + time.Second)
	require.Eventually(t, func() bool {
		h.pumpAsync(t, "issue106_lost_promotion_reconcile")
		return len(promotionTasksOfKind(disp.gitTasks(), run.GitOpReconcileWorkPromotion)) == 1
	}, 10*time.Second, 2*time.Millisecond)
	firstReconcile := promotionTasksOfKind(disp.gitTasks(), run.GitOpReconcileWorkPromotion)[0]

	_, err := h.runActor.OnGitTaskResult(h.ctx, &run.GitTaskResultReq{
		RunID:        h.runID,
		NodeAddr:     firstReconcile.NodeAddr,
		Kind:         firstReconcile.Kind,
		Token:        firstReconcile.Token,
		Ref:          firstReconcile.Ref,
		BaseSHA:      firstReconcile.BaseSHA,
		ErrorMessage: "remote ref lookup timed out",
		OccurredAt:   time.Now().UTC(),
	})
	require.NoError(t, err)
	for i := 0; i < 3; i++ {
		h.pumpAsync(t, "issue106_reconcile_failed_in_flight")
	}
	assert.Len(t, promotionTasksOfKind(disp.gitTasks(), run.GitOpPublishWorkPromotion), 1,
		"a failed remote-tip probe must not launch a replacement with the cached lease")
	assert.Len(t, promotionTasksOfKind(disp.gitTasks(), run.GitOpReconcileWorkPromotion), 1,
		"a failed probe must not relaunch a second probe within the grace window")
	promo, ok := issue106ReadPersistedPromotion(t, h, workRef)
	require.True(t, ok)
	assert.Equal(t, issue106SHAW1, promo.InFlightSHA,
		"a failed remote-tip probe must preserve the matching in-flight marker")
	assert.NotEmpty(t, promo.LastError)
	assert.Equal(t, 1, nibFake.submittedCount())

	h.clock.Advance(run.GitOpInFlightGrace + time.Second)
	require.Eventually(t, func() bool {
		h.pumpAsync(t, "issue106_reconcile_retry")
		return len(promotionTasksOfKind(disp.gitTasks(), run.GitOpReconcileWorkPromotion)) == 2
	}, 10*time.Second, 2*time.Millisecond, "the failed probe must retry after the grace window")
	secondReconcile := promotionTasksOfKind(disp.gitTasks(), run.GitOpReconcileWorkPromotion)[1]
	_, err = h.runActor.OnGitTaskResult(h.ctx, &run.GitTaskResultReq{
		RunID:       h.runID,
		NodeAddr:    secondReconcile.NodeAddr,
		Kind:        secondReconcile.Kind,
		Token:       secondReconcile.Token,
		Ref:         secondReconcile.Ref,
		BaseSHA:     secondReconcile.BaseSHA,
		ResolvedSHA: shaBase,
		OccurredAt:  time.Now().UTC(),
	})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		h.pumpAsync(t, "issue106_reconcile_recovered")
		return len(promotionTasksOfKind(disp.gitTasks(), run.GitOpPublishWorkPromotion)) == 2
	}, 10*time.Second, 2*time.Millisecond)

	publishes := promotionTasksOfKind(disp.gitTasks(), run.GitOpPublishWorkPromotion)
	assert.Equal(t, shaBase, publishes[1].ExpectedOldSHA,
		"the recovered remote tip must become the replacement lease")
	assert.Equal(t, issue106SHAW1, publishes[1].BaseSHA)
}

type issue106PersistedNode struct {
	Status               run.NodeStatus `json:"status"`
	WorkPromotionPending bool           `json:"work_promotion_pending"`
	CommitSHA            string         `json:"commit_sha"`
	CandidateBranch      string         `json:"candidate_branch"`
}

type issue106PersistedPromotion struct {
	RepoURL       string    `json:"repo_url"`
	TargetRef     string    `json:"target_ref"`
	DesiredSHA    string    `json:"desired_sha,omitempty"`
	InFlightSHA   string    `json:"in_flight_sha,omitempty"`
	PromotedSHA   string    `json:"promoted_sha,omitempty"`
	InFlightEpoch uint64    `json:"in_flight_epoch,omitempty"`
	StartedAt     time.Time `json:"started_at,omitempty"`
	LastError     string    `json:"last_error,omitempty"`
}

func startIssue106SyncNibRun(t *testing.T, runID string) (*runHarness, *issue106NibClient) {
	t.Helper()
	h, nibFake := startIssue106SyncNibRunWithAdapter(t, runID, newIssue106RecordingGitAdapter())
	return h, nibFake
}

func startIssue106SyncNibRunWithAdapter(
	t *testing.T, runID string, adapter *issue106RecordingGitAdapter,
) (*runHarness, *issue106NibClient) {
	t.Helper()
	return startIssue106SyncNibRunWithPlan(t, runID, branchSyncPlan, adapter, nil)
}

func startIssue106SyncNibRunWithPlan(
	t *testing.T, runID, hclBody string, adapter *issue106RecordingGitAdapter, cfgValues map[string]string,
) (*runHarness, *issue106NibClient) {
	t.Helper()
	nibFake := newIssue106NibClient()
	h := newRunHarnessTunedWithDeps(t, runID, nil, func(opts *run.RunOptions) {
		opts.NodeController = nil
		opts.NibBridge = run.NewNibTaskBridge(nibFake, func() time.Time { return time.Now().UTC() })
		opts.TaskDispatcher = nil
		opts.RelayPublisher = nil
		opts.GitAdapter = adapter
	})
	for key, value := range cfgValues {
		h.cfgMgr.values[key] = value
	}
	h.gitAdapter = adapter.fakeGitAdapter
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, runID, map[string]string{
		"main.sofa.hcl": hclBody,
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

type issue106GitCall struct {
	op     string
	repo   string
	ref    string
	detail string
	token  string
}

// issue106RecordingGitAdapter wraps the standard fake with target-scoped call recording and the
// two failure modes a real remote exhibits: a push that lands before its response is lost, and a
// transient remote-tip read timeout.
type issue106RecordingGitAdapter struct {
	*fakeGitAdapter
	mu             sync.Mutex
	calls          []issue106GitCall
	probeFailures  map[string]int
	loseAnchorOnce map[string]bool
	requiredTokens map[string]string
}

func newIssue106RecordingGitAdapter() *issue106RecordingGitAdapter {
	return &issue106RecordingGitAdapter{fakeGitAdapter: newFakeGitAdapter()}
}

func (a *issue106RecordingGitAdapter) record(call issue106GitCall) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls = append(a.calls, call)
}

func (a *issue106RecordingGitAdapter) failNextProbe(repoURL, targetRef string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.probeFailures == nil {
		a.probeFailures = make(map[string]int)
	}
	a.probeFailures[repoURL+"\x00"+targetRef] = 1
}

func (a *issue106RecordingGitAdapter) loseNextAnchorResponse(repoURL, targetRef string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.loseAnchorOnce == nil {
		a.loseAnchorOnce = make(map[string]bool)
	}
	a.loseAnchorOnce[repoURL+"\x00"+targetRef] = true
}

func (a *issue106RecordingGitAdapter) requireToken(repoURL, targetRef, token string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.requiredTokens == nil {
		a.requiredTokens = make(map[string]string)
	}
	a.requiredTokens[repoURL+"\x00"+targetRef] = token
}

func (a *issue106RecordingGitAdapter) checkRequiredToken(
	repoURL, targetRef string, auth git.AuthConfig,
) error {
	a.mu.Lock()
	want := a.requiredTokens[repoURL+"\x00"+targetRef]
	a.mu.Unlock()
	if want == "" {
		return nil
	}
	if auth.TokenRef == nil || *auth.TokenRef != want {
		return errors.New("private repo requires authentication")
	}
	return nil
}

func issue106AuthToken(auth git.AuthConfig) string {
	if auth.TokenRef == nil {
		return ""
	}
	return *auth.TokenRef
}

func (a *issue106RecordingGitAdapter) authTokensFor(repoURL, targetRef string) []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]string, 0, len(a.calls))
	for _, call := range a.calls {
		if call.repo != repoURL || call.ref != targetRef {
			continue
		}
		if call.op == "anchor" || call.op == "probe" {
			out = append(out, call.token)
		}
	}
	return out
}

func (a *issue106RecordingGitAdapter) callsFor(repoURL, targetRef string) []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]string, 0, len(a.calls))
	for _, call := range a.calls {
		if call.repo != repoURL || call.ref != targetRef {
			continue
		}
		switch call.op {
		case "anchor":
			out = append(out, "anchor("+call.detail+")")
		case "probe":
			out = append(out, "probe")
		}
	}
	return out
}

func (a *issue106RecordingGitAdapter) AnchorBranchAtCommit(
	ctx context.Context, repoURL, commitSHA, targetBranch, expectedOldSHA string, auth git.AuthConfig,
) error {
	a.record(issue106GitCall{
		op: "anchor", repo: repoURL, ref: targetBranch, detail: expectedOldSHA,
		token: issue106AuthToken(auth),
	})
	if err := a.checkRequiredToken(repoURL, targetBranch, auth); err != nil {
		return err
	}
	key := repoURL + "\x00" + targetBranch
	a.mu.Lock()
	loseResponse := a.loseAnchorOnce[key]
	delete(a.loseAnchorOnce, key)
	a.mu.Unlock()
	if loseResponse {
		if err := a.fakeGitAdapter.AnchorBranchAtCommit(ctx, repoURL, commitSHA, targetBranch, expectedOldSHA, auth); err != nil {
			return err
		}
		return errors.New("connection reset after remote ref update")
	}
	return a.fakeGitAdapter.AnchorBranchAtCommit(ctx, repoURL, commitSHA, targetBranch, expectedOldSHA, auth)
}

func (a *issue106RecordingGitAdapter) BranchContainsSHA(
	ctx context.Context, repoURL, remoteBranch, targetSHA string, auth git.AuthConfig,
) (string, bool, error) {
	a.record(issue106GitCall{
		op: "probe", repo: repoURL, ref: remoteBranch, detail: targetSHA,
		token: issue106AuthToken(auth),
	})
	if err := a.checkRequiredToken(repoURL, remoteBranch, auth); err != nil {
		return "", false, err
	}
	key := repoURL + "\x00" + remoteBranch
	a.mu.Lock()
	remaining := a.probeFailures[key]
	if remaining > 0 {
		a.probeFailures[key] = remaining - 1
	}
	a.mu.Unlock()
	if remaining > 0 {
		return "", false, errors.New("remote ref lookup timed out")
	}
	return a.fakeGitAdapter.BranchContainsSHA(ctx, repoURL, remoteBranch, targetSHA, auth)
}

func issue106MutatePersistedRunState(t *testing.T, h *runHarness, mutate func(root map[string]json.RawMessage)) {
	t.Helper()
	h.runSM.mu.Lock()
	defer h.runSM.mu.Unlock()
	for key, raw := range h.runSM.persisted {
		var root map[string]json.RawMessage
		if err := json.Unmarshal(raw, &root); err != nil {
			continue
		}
		rawNodes, ok := root["nodes"]
		if !ok {
			continue
		}
		var nodes map[string]json.RawMessage
		if err := json.Unmarshal(rawNodes, &nodes); err != nil {
			continue
		}
		if _, ok := nodes["worker.w1"]; !ok {
			continue
		}
		mutate(root)
		updated, err := json.Marshal(root)
		require.NoError(t, err)
		h.runSM.persisted[key] = updated
		return
	}
	t.Fatalf("persisted run state for worker.w1 not found")
}

func issue106SetPersistedNodeCommitSHA(t *testing.T, h *runHarness, canon, sha string) {
	t.Helper()
	issue106MutatePersistedRunState(t, h, func(root map[string]json.RawMessage) {
		var nodes map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(root["nodes"], &nodes))
		var rec map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(nodes[canon], &rec))
		rawSHA, err := json.Marshal(sha)
		require.NoError(t, err)
		rec["commit_sha"] = rawSHA
		nodes[canon], err = json.Marshal(rec)
		require.NoError(t, err)
		root["nodes"], err = json.Marshal(nodes)
		require.NoError(t, err)
	})
}

func issue106SeedPersistedPromotions(t *testing.T, h *runHarness, seeds map[string]issue106PersistedPromotion) {
	t.Helper()
	issue106MutatePersistedRunState(t, h, func(root map[string]json.RawMessage) {
		promotions := make(map[string]issue106PersistedPromotion)
		if raw, ok := root["work_promotions"]; ok && len(raw) > 0 && string(raw) != "null" {
			require.NoError(t, json.Unmarshal(raw, &promotions))
		}
		for key, seed := range seeds {
			promotions[key] = seed
		}
		raw, err := json.Marshal(promotions)
		require.NoError(t, err)
		root["work_promotions"] = raw
	})
}

func issue106ReadPersistedPromotionByKey(t *testing.T, h *runHarness, key string) (issue106PersistedPromotion, bool) {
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
		if promo, ok := st.WorkPromotions[key]; ok {
			return promo, true
		}
	}
	return issue106PersistedPromotion{}, false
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
	assert.Equal(t, run.StatusRunning, rec.Status)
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
	assert.Equal(t, run.StatusSucceeded, rec.Status)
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
	assert.Equal(t, run.StatusRunning, rec.Status)
	assert.True(t, rec.WorkPromotionPending, "a failed promotion must keep the node promotion-pending")
	assert.Equal(t, issue106SHAW1, rec.CommitSHA)
	promo, ok := issue106ReadPersistedPromotion(t, h, workRef)
	require.True(t, ok, "the failed promotion must remain in the durable ledger")
	assert.Equal(t, issue106SHAW1, promo.InFlightSHA,
		"an uncertain push failure must keep the in-flight marker until the remote tip is probed")
	assert.NotEmpty(t, promo.LastError)
	_, anchored := h.gitAdapter.knownBranch(issue106RepoURL, workRef)
	assert.False(t, anchored, "the failed push must not confirm the shared work ref")
	assert.Equal(t, 1, nibFake.submittedCount(), "a failed promotion must not dispatch downstream worker.w2")

	h.clock.Advance(run.GitOpInFlightGrace + time.Second)
	resp, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "issue106_sync_promotion_retry"})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusRunning, resp.Status)
	sharedSHA, ok := h.gitAdapter.knownBranch(issue106RepoURL, workRef)
	require.True(t, ok, "the retried promotion must confirm the shared work ref")
	assert.Equal(t, issue106SHAW1, sharedSHA)
	rec = issue106ReadPersistedNode(t, h, "worker.w1")
	assert.Equal(t, run.StatusSucceeded, rec.Status)
	assert.False(t, rec.WorkPromotionPending)
	assert.Equal(t, 2, nibFake.submittedCount(), "downstream worker.w2 must dispatch only after the retry confirms")
}

// TestIssue106SyncPrivatePromotionRecoversWithResolvedCredentials proves the synchronous remote-tip
// reconciliation after an uncertain push uses the target repository's resolved credentials and
// never persists or logs the plaintext value.
func TestIssue106SyncPrivatePromotionRecoversWithResolvedCredentials(t *testing.T) {
	const (
		runID         = "qc106-batch-private_sync_promotion_recovers_with_resolved_credentials"
		tokenKey      = "QC106_PAT"
		resolvedToken = "synthetic-qc106-token-78804"
	)
	var logBuf bytes.Buffer
	previousLogs := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previousLogs) })

	adapter := newIssue106RecordingGitAdapter()
	plan := strings.Replace(branchSyncPlan,
		"  branch = \"main\"\n}",
		"  branch    = \"main\"\n  token_ref = \"QC106_PAT\"\n}", 1)
	require.Contains(t, plan, `token_ref = "QC106_PAT"`)
	h, nibFake := startIssue106SyncNibRunWithPlan(
		t, runID, plan, adapter, map[string]string{tokenKey: resolvedToken})

	candidate := runner.AttemptScopedBranch(git.CandidateBranchName(runID, "worker.w1", 1), 1, 1)
	workRef := git.WorkBranchName(runID, "worker.w1")
	h.gitAdapter.setBranchSHA(issue106RepoURL, candidate, issue106SHAW1)
	h.gitAdapter.failAnchorOnce(issue106RepoURL, workRef)
	adapter.requireToken(issue106RepoURL, workRef, resolvedToken)
	nibFake.completeSubmitted(1)

	resp, err := h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "issue106_private_promotion_failure"})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusRunning, resp.Status)
	assert.Equal(t, run.RunStatusRunning, qcRunStatus(t, h))
	rec := issue106ReadPersistedNode(t, h, "worker.w1")
	assert.Equal(t, run.StatusRunning, rec.Status)
	assert.True(t, rec.WorkPromotionPending)
	assert.Equal(t, issue106SHAW1, rec.CommitSHA)
	promo, ok := issue106ReadPersistedPromotion(t, h, workRef)
	require.True(t, ok)
	assert.Equal(t, issue106SHAW1, promo.InFlightSHA,
		"an authenticated failed push must preserve the in-flight marker until the remote tip is probed")
	assert.NotEmpty(t, promo.LastError)
	_, anchored := h.gitAdapter.knownBranch(issue106RepoURL, workRef)
	assert.False(t, anchored, "the failed authenticated push must not confirm the shared work ref")
	assert.Equal(t, []string{"anchor()"}, adapter.callsFor(issue106RepoURL, workRef))
	assert.Equal(t, []string{resolvedToken}, adapter.authTokensFor(issue106RepoURL, workRef))
	assert.Equal(t, 1, nibFake.submittedCount(),
		"a failed private promotion must not dispatch downstream worker.w2")

	h.clock.Advance(run.GitOpInFlightGrace + time.Second)
	resp, err = h.runActor.Reconcile(
		h.ctx, &run.ReconcileReq{Reason: "issue106_private_promotion_retry"})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusRunning, resp.Status)

	rec = issue106ReadPersistedNode(t, h, "worker.w1")
	assert.Equal(t, run.StatusSucceeded, rec.Status)
	assert.False(t, rec.WorkPromotionPending)
	assert.Equal(t, issue106SHAW1, rec.CommitSHA)
	tip, ok := h.gitAdapter.knownBranch(issue106RepoURL, workRef)
	require.True(t, ok)
	assert.Equal(t, issue106SHAW1, tip)
	assert.Equal(t, 2, nibFake.submittedCount())
	assert.Equal(t, []string{"anchor()", "probe", "anchor()"}, adapter.callsFor(issue106RepoURL, workRef),
		"recovery must probe the remote tip with credentials before re-pushing")
	assert.Equal(t, []string{resolvedToken, resolvedToken, resolvedToken},
		adapter.authTokensFor(issue106RepoURL, workRef),
		"every target operation must receive the resolved credential")
	promo, ok = issue106ReadPersistedPromotion(t, h, workRef)
	require.True(t, ok)
	assert.Equal(t, issue106SHAW1, promo.PromotedSHA)
	assert.Empty(t, promo.InFlightSHA)

	h.runSM.mu.Lock()
	persisted := make([][]byte, 0, len(h.runSM.persisted))
	for _, raw := range h.runSM.persisted {
		persisted = append(persisted, append([]byte(nil), raw...))
	}
	h.runSM.mu.Unlock()
	for _, raw := range persisted {
		assert.NotContains(t, string(raw), resolvedToken,
			"resolved credentials must never be persisted in actor state")
	}
	assert.NotContains(t, logBuf.String(), resolvedToken,
		"resolved credentials must never be logged")
}

// TestIssue106SyncLostPromotionReconcilesRemoteTipBeforeRetry locks in Issue #106 R1's lost-push
// convergence rule for the synchronous path: an uncertain push error and a failed remote-tip read
// both retain the durable in-flight marker, so the next reconcile probes the remote tip before any
// replacement push and leases the observed tip when it differs.
func TestIssue106SyncLostPromotionReconcilesRemoteTipBeforeRetry(t *testing.T) {
	t.Parallel()
	const (
		otherRepo = "https://github.com/example/other.git"
		desired   = "1111111111111111111111111111111111111111"
		oldTip    = "2222222222222222222222222222222222222222"
		remoteTip = "4444444444444444444444444444444444444444"
	)
	type testCase struct {
		name             string
		firstCalls       []string
		allCalls         []string
		firstTip         string
		firstPromotedSHA string
		setup            func(
			t *testing.T, h *runHarness, nibFake *issue106NibClient,
			adapter *issue106RecordingGitAdapter, workRef string,
		) (mainKey, siblingKey string, sibling issue106PersistedPromotion)
	}
	cases := []testCase{
		{
			name:       "push_succeeds_but_response_is_lost",
			firstCalls: []string{"anchor()"},
			allCalls:   []string{"anchor()", "probe"},
			firstTip:   desired,
			setup: func(
				_ *testing.T, _ *runHarness, _ *issue106NibClient,
				adapter *issue106RecordingGitAdapter, workRef string,
			) (string, string, issue106PersistedPromotion) {
				adapter.loseNextAnchorResponse(issue106RepoURL, workRef)
				return "", "", issue106PersistedPromotion{}
			},
		},
		{
			name:             "in_flight_probe_fails_then_observes_different_remote_tip",
			firstCalls:       []string{"probe"},
			allCalls:         []string{"probe", "probe", "anchor(" + remoteTip + ")"},
			firstTip:         remoteTip,
			firstPromotedSHA: oldTip,
			setup: func(
				t *testing.T, h *runHarness, nibFake *issue106NibClient,
				adapter *issue106RecordingGitAdapter, workRef string,
			) (string, string, issue106PersistedPromotion) {
				candidate := runner.AttemptScopedBranch(
					git.CandidateBranchName(h.runID, "worker.w1", 1), 1, 1)
				h.gitAdapter.failResolveOnce(issue106RepoURL, candidate)
				resp, err := h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "issue106_adoption_gate"})
				require.NoError(t, err)
				assert.Equal(t, run.RunStatusRunning, resp.Status)
				rec := issue106ReadPersistedNode(t, h, "worker.w1")
				assert.True(t, rec.WorkPromotionPending, "the failed candidate resolution must persist the adoption gate")
				assert.Empty(t, rec.CommitSHA)
				assert.Equal(t, 1, nibFake.submittedCount())

				mainKey := gitx.NormalizeRepoURL(issue106RepoURL) + "\x00" + workRef
				siblingKey := gitx.NormalizeRepoURL(otherRepo) + "\x00" + workRef
				startedAt := h.clock.Now().Add(-(run.GitOpInFlightGrace + time.Second))
				sibling := issue106PersistedPromotion{
					RepoURL:       otherRepo,
					TargetRef:     workRef,
					DesiredSHA:    desired,
					InFlightSHA:   desired,
					PromotedSHA:   oldTip,
					InFlightEpoch: 1,
					StartedAt:     startedAt,
				}
				issue106SetPersistedNodeCommitSHA(t, h, "worker.w1", desired)
				issue106SeedPersistedPromotions(t, h, map[string]issue106PersistedPromotion{
					mainKey: {
						RepoURL:       issue106RepoURL,
						TargetRef:     workRef,
						DesiredSHA:    desired,
						InFlightSHA:   desired,
						PromotedSHA:   oldTip,
						InFlightEpoch: 1,
						StartedAt:     startedAt,
					},
					siblingKey: sibling,
				})
				h.gitAdapter.setBranchSHA(issue106RepoURL, workRef, remoteTip)
				adapter.failNextProbe(issue106RepoURL, workRef)
				return mainKey, siblingKey, sibling
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runID := "qc106-r2-" + tc.name
			adapter := newIssue106RecordingGitAdapter()
			h, nibFake := startIssue106SyncNibRunWithAdapter(t, runID, adapter)
			candidate := runner.AttemptScopedBranch(
				git.CandidateBranchName(runID, "worker.w1", 1), 1, 1)
			workRef := git.WorkBranchName(runID, "worker.w1")
			h.gitAdapter.setBranchSHA(issue106RepoURL, candidate, desired)
			nibFake.completeSubmitted(1)

			mainKey, siblingKey, sibling := tc.setup(t, h, nibFake, adapter, workRef)
			if mainKey == "" {
				mainKey = gitx.NormalizeRepoURL(issue106RepoURL) + "\x00" + workRef
			}

			resp, err := h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "issue106_lost_promotion_first"})
			require.NoError(t, err)
			assert.Equal(t, run.RunStatusRunning, resp.Status)
			assert.Equal(t, run.RunStatusRunning, qcRunStatus(t, h))
			rec := issue106ReadPersistedNode(t, h, "worker.w1")
			assert.Equal(t, run.StatusRunning, rec.Status)
			assert.True(t, rec.WorkPromotionPending)
			assert.Equal(t, desired, rec.CommitSHA)
			assert.Equal(t, 1, nibFake.submittedCount(),
				"downstream worker.w2 must stay blocked while the promotion outcome is uncertain")
			promo, ok := issue106ReadPersistedPromotionByKey(t, h, mainKey)
			require.True(t, ok, "the promotion ledger must remain durable after a failed step")
			assert.Equal(t, desired, promo.DesiredSHA)
			assert.Equal(t, desired, promo.InFlightSHA,
				"an uncertain push or probe failure must preserve the matching in-flight marker")
			assert.Equal(t, uint64(1), promo.InFlightEpoch)
			assert.Equal(t, tc.firstPromotedSHA, promo.PromotedSHA,
				"a failed probe must not overwrite the last confirmed lease")
			assert.NotEmpty(t, promo.LastError)
			assert.Equal(t, tc.firstCalls, adapter.callsFor(issue106RepoURL, workRef))
			tip, ok := h.gitAdapter.knownBranch(issue106RepoURL, workRef)
			require.True(t, ok)
			assert.Equal(t, tc.firstTip, tip)
			require.True(t, h.remSched.isRegistered(run.DefaultReconcileReminderName),
				"a retryable promotion failure must leave the reconcile reminder armed")
			if siblingKey != "" {
				gotSibling, found := issue106ReadPersistedPromotionByKey(t, h, siblingKey)
				require.True(t, found)
				assert.Equal(t, sibling, gotSibling,
					"a sibling repo with the same target ref must remain unchanged")
			}

			h.clock.Advance(run.GitOpInFlightGrace + time.Second)
			h.pumpReconcile(t)

			rec = issue106ReadPersistedNode(t, h, "worker.w1")
			assert.Equal(t, run.StatusSucceeded, rec.Status)
			assert.False(t, rec.WorkPromotionPending)
			assert.Equal(t, desired, rec.CommitSHA)
			tip, ok = h.gitAdapter.knownBranch(issue106RepoURL, workRef)
			require.True(t, ok)
			assert.Equal(t, desired, tip)
			assert.Equal(t, 2, nibFake.submittedCount(),
				"downstream worker.w2 must dispatch once the exact promotion confirms")
			assert.Equal(t, tc.allCalls, adapter.callsFor(issue106RepoURL, workRef))
			if siblingKey != "" {
				gotSibling, found := issue106ReadPersistedPromotionByKey(t, h, siblingKey)
				require.True(t, found)
				assert.Equal(t, sibling, gotSibling,
					"reconciling one repo must never mutate a sibling repo record")
				assert.Empty(t, adapter.callsFor(otherRepo, workRef),
					"reconciliation must never touch a sibling repo")
			}
		})
	}
}
