package run_test

import (
	"context"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type holdNodeAnchorDispatcher struct {
	*captureTaskDispatcher
	holdAddr string
}

func (d *holdNodeAnchorDispatcher) DispatchGitOp(ctx context.Context, req run.GitTaskRequest) {
	if req.Kind == run.GitOpPublishAnchor && req.NodeAddr == d.holdAddr {
		d.mu.Lock()
		d.git = append(d.git, req)
		d.mu.Unlock()
		return
	}
	d.captureTaskDispatcher.DispatchGitOp(ctx, req)
}

func TestIssue158ForceSucceedPendingRejectsUnrelatedTerminalCallbacks(t *testing.T) {
	fake := newIssue157NibClient()
	pub := &relayAsyncPublisher{}
	base := &captureTaskDispatcher{autoAnchor: true, holdWorkPromotions: true}
	disp := &holdNodeAnchorDispatcher{captureTaskDispatcher: base, holdAddr: "worker.w2"}
	h := newRunHarnessTunedWithDeps(t, "run-158-terminal-isolation", nil, func(opts *run.RunOptions) {
		opts.NodeController = nil
		opts.NibBridge = run.NewNibTaskBridge(fake, func() time.Time { return time.Now().UTC() })
		opts.TaskDispatcher = disp
		opts.RelayPublisher = pub
	})
	disp.invoker = &run.LocalRunCallbackInvoker{Actor: h.runActor}
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": issue157ThreeWorkerPlan,
	})
	_, err := h.runClient.StartRun(h.ctx, &run.StartRunReq{
		RunID: h.runID, PlanBlobKey: meta.Key, PlanSHA256: meta.SHA256,
	})
	require.NoError(t, err)

	var w2Anchor run.GitTaskRequest
	require.Eventually(t, func() bool {
		h.pumpAsync(t, "isolate_start")
		if len(fake.submissions()) == 0 {
			return false
		}
		for _, task := range base.gitTasks() {
			if task.Kind == run.GitOpPublishAnchor && task.NodeAddr == "worker.w2" {
				w2Anchor = task
				return true
			}
		}
		return false
	}, 10*time.Second, 2*time.Millisecond, "worker.w1 must start while worker.w2 anchor stays pending")

	w1 := qcNodeSummary(t, h, "worker.w1")
	require.NotEmpty(t, w1.TaskID)
	const seq = uint64(4)
	blobKey := issue158BlobKey(h.runID, "worker.w1", seq)
	issue158PutCheckpoint(t, h, fake, w1.TaskID, blobKey, seq, issue158FinalSHA)
	issue158PutVerifiedMarker(t, h, blobKey, seq, issue158FinalSHA)
	failIssue157Node(t, h, fake, "worker.w1", "qc exhausted")
	require.Equal(t, run.RunStatusFailed, qcRunStatus(t, h))

	resp, err := h.runActor.ForceSucceedNode(h.ctx, &run.ForceSucceedNodeReq{
		NodeAddr: "worker.w1", Reason: issue158Reason,
	})
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.True(t, resp.Pending, "async force-succeed must wait for promotion confirmation")
	h.pumpAsync(t, "isolate_force_pending")
	require.Eventually(t, func() bool {
		h.pumpAsync(t, "isolate_promotion_dispatch")
		return len(promotionTasksOfKind(base.gitTasks(), run.GitOpPublishWorkPromotion)) == 1
	}, 10*time.Second, 2*time.Millisecond)
	publishes := promotionTasksOfKind(base.gitTasks(), run.GitOpPublishWorkPromotion)
	require.Len(t, publishes, 1)
	assert.Equal(t, "worker.w1", publishes[0].NodeAddr)
	assert.Equal(t, run.RunStatusFailed, qcRunStatus(t, h),
		"run must remain FAILED until the force-accepted work ref is confirmed")

	w2StartsBefore := h.nodeCtrl.snapshot(h.runID, "worker.w2").startCalls
	submissionsBefore := len(fake.submissions())
	staleResp, err := h.runActor.OnGitTaskResult(h.ctx, &run.GitTaskResultReq{
		RunID:       h.runID,
		NodeAddr:    w2Anchor.NodeAddr,
		Kind:        w2Anchor.Kind,
		Token:       w2Anchor.Token,
		Ref:         w2Anchor.Ref,
		BaseSHA:     w2Anchor.BaseSHA,
		ResolvedSHA: w2Anchor.BaseSHA,
		OccurredAt:  time.Now().UTC(),
	})
	require.NoError(t, err)
	require.NotNil(t, staleResp)
	assert.True(t, staleResp.IgnoredStale,
		"unrelated sibling callback must be rejected while terminal run awaiting force-accept confirmation")
	h.pumpAsync(t, "isolate_after_stale_sibling")
	assert.Equal(t, w2StartsBefore, h.nodeCtrl.snapshot(h.runID, "worker.w2").startCalls,
		"stale sibling callback must not start worker.w2 while run is FAILED")
	assert.Equal(t, submissionsBefore, len(fake.submissions()),
		"stale sibling callback must not submit worker.w2 while run is FAILED")

	fireW1 := h.pumpAsync(t, "isolate_pending_promotion_reconcile")
	require.NotNil(t, fireW1)
	publishesAfterReconcile := promotionTasksOfKind(base.gitTasks(), run.GitOpPublishWorkPromotion)
	assert.Len(t, publishesAfterReconcile, 1, "pending terminal run must not schedule duplicate promotions")
	w2TasksAfterReconcile := 0
	for _, task := range base.gitTasks() {
		if task.NodeAddr == "worker.w2" {
			w2TasksAfterReconcile++
		}
	}
	assert.Equal(t, 1, w2TasksAfterReconcile, "pending terminal reconcile must not dispatch new sibling work")

	repo := "https://github.com/example/sofa.git"
	h.gitAdapter.setBranchSHA(repo, publishes[0].Ref, issue158FinalSHA)
	_, err = h.runActor.OnGitTaskResult(h.ctx, &run.GitTaskResultReq{
		RunID:       h.runID,
		NodeAddr:    publishes[0].NodeAddr,
		Kind:        publishes[0].Kind,
		Token:       publishes[0].Token,
		Ref:         publishes[0].Ref,
		BaseSHA:     publishes[0].BaseSHA,
		ResolvedSHA: issue158FinalSHA,
		OccurredAt:  time.Now().UTC(),
	})
	require.NoError(t, err)
	h.pumpAsync(t, "isolate_force_confirmed")
	assert.Equal(t, run.StatusSucceeded, qcNodeSummary(t, h, "worker.w1").Status)
	assert.NotEqual(t, run.RunStatusFailed, qcRunStatus(t, h),
		"confirmed force-accept must transition the run out of FAILED so normal planning resumes")

	resumedResp, err := h.runActor.OnGitTaskResult(h.ctx, &run.GitTaskResultReq{
		RunID:       h.runID,
		NodeAddr:    w2Anchor.NodeAddr,
		Kind:        w2Anchor.Kind,
		Token:       w2Anchor.Token,
		Ref:         w2Anchor.Ref,
		BaseSHA:     w2Anchor.BaseSHA,
		ResolvedSHA: w2Anchor.BaseSHA,
		OccurredAt:  time.Now().UTC(),
	})
	require.NoError(t, err)
	require.NotNil(t, resumedResp)
	assert.False(t, resumedResp.IgnoredStale,
		"sibling callback should be accepted once force-accept confirmation rescinded the terminal halt")
	require.Eventually(t, func() bool {
		h.pumpAsync(t, "isolate_sibling_resumed")
		return len(fake.submissions()) > submissionsBefore
	}, 10*time.Second, 2*time.Millisecond,
		"normal DAG planning must resume worker.w2 after confirmation")
}
