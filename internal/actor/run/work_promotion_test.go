package run_test

import (
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// promotionTasksOfKind returns the dispatched Git operations of one kind.
func promotionTasksOfKind(tasks []run.GitTaskRequest, kind run.GitOpKind) []run.GitTaskRequest {
	out := make([]run.GitTaskRequest, 0, len(tasks))
	for _, task := range tasks {
		if task.Kind == kind {
			out = append(out, task)
		}
	}
	return out
}

// TestRunActor_WorkPromotionSerializesAndReconcilesLostCallback proves the ref-scoped promotion
// barrier: a fixed shared `sofa/work/<run>/<node>` ref is never published twice while one push is
// in flight, a lost callback is reconciled through `ls-remote` before the next publish, the
// reconciled remote tip becomes the exact lease of that publish, and a downstream node only starts
// once the authoritative epoch's commit is confirmed on the shared ref.
func TestRunActor_WorkPromotionSerializesAndReconcilesLostCallback(t *testing.T) {
	t.Parallel()
	const (
		w1   = "worker.w1"
		w2   = "worker.w2"
		repo = "https://github.com/example/sofa.git"
	)

	h := newRunHarness(t, "run-work-promotion")
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": branchSyncPlan,
	})
	pub := &relayAsyncPublisher{}
	disp := &captureTaskDispatcher{autoAnchor: true, holdWorkPromotions: true}
	h.useAsyncTaskDispatcher(t, pub, nil, disp)
	disp.invoker = &run.LocalRunCallbackInvoker{Actor: h.runActor}

	_, err := h.runClient.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		h.pumpAsync(t, "worker_start")
		return h.nodeCtrl.snapshot(h.runID, w1).startCalls > 0
	}, 10*time.Second, 2*time.Millisecond, "the first worker must be dispatched")

	candidate := git.CandidateBranchName(h.runID, w1, 1)
	workRef := git.WorkBranchName(h.runID, w1)
	h.completeNode(t, w1, candidate, shaW1, nil)
	h.pumpAsync(t, "node_event")

	publishes := promotionTasksOfKind(disp.gitTasks(), run.GitOpPublishWorkPromotion)
	require.Len(t, publishes, 1, "the node success must schedule exactly one shared-ref promotion")
	assert.Equal(t, w1, publishes[0].NodeAddr)
	assert.Equal(t, workRef, publishes[0].Ref, "promotion targets the shared work ref")
	assert.Equal(t, shaW1, publishes[0].BaseSHA)
	assert.Empty(t, publishes[0].ExpectedOldSHA, "the first promotion of a fresh ref has no lease")

	for i := 0; i < 3; i++ {
		h.pumpAsync(t, "promotion_still_in_flight")
	}
	assert.Zero(t, h.nodeCtrl.snapshot(h.runID, w2).startCalls,
		"the dependent node must not start before the promotion is confirmed")
	assert.Len(t, promotionTasksOfKind(disp.gitTasks(), run.GitOpPublishWorkPromotion), 1,
		"a ref with an in-flight promotion must never launch a second publish")

	// A lost callback: the push landed on the remote but its result never reached the actor.
	h.gitAdapter.setBranchSHA(repo, workRef, shaBase)
	h.clock.Advance(run.GitOpInFlightGrace + time.Second)
	h.pumpAsync(t, "work_promotion_retry")

	reconciles := promotionTasksOfKind(disp.gitTasks(), run.GitOpReconcileWorkPromotion)
	require.Len(t, reconciles, 1, "an abandoned in-flight promotion must reconcile via ls-remote")
	assert.Equal(t, workRef, reconciles[0].Ref)
	assert.Equal(t, shaW1, reconciles[0].BaseSHA, "ls-remote targets the in-flight SHA")
	assert.Len(t, promotionTasksOfKind(disp.gitTasks(), run.GitOpPublishWorkPromotion), 1,
		"reconciliation must finish before a replacement promotion launches")

	// The remote tip is an older commit, so the next promotion must lease exactly that tip.
	_, err = h.runActor.OnGitTaskResult(h.ctx, &run.GitTaskResultReq{
		RunID:       h.runID,
		NodeAddr:    w1,
		Kind:        reconciles[0].Kind,
		Token:       reconciles[0].Token,
		Ref:         reconciles[0].Ref,
		BaseSHA:     reconciles[0].BaseSHA,
		ResolvedSHA: shaBase,
		OccurredAt:  time.Now().UTC(),
	})
	require.NoError(t, err)
	h.pumpAsync(t, "promotion_reconciled")

	publishes = promotionTasksOfKind(disp.gitTasks(), run.GitOpPublishWorkPromotion)
	require.Len(t, publishes, 2)
	assert.Equal(t, shaBase, publishes[1].ExpectedOldSHA,
		"the reconciled remote tip must become the next promotion's lease")
	assert.Equal(t, shaW1, publishes[1].BaseSHA)
	assert.Zero(t, h.nodeCtrl.snapshot(h.runID, w2).startCalls,
		"a queued replacement promotion still gates downstream dispatch")

	// Confirm the replacement promotion; only now may the dependent node start.
	_, err = h.runActor.OnGitTaskResult(h.ctx, &run.GitTaskResultReq{
		RunID:       h.runID,
		NodeAddr:    w1,
		Kind:        publishes[1].Kind,
		Token:       publishes[1].Token,
		Ref:         publishes[1].Ref,
		BaseSHA:     publishes[1].BaseSHA,
		ResolvedSHA: shaW1,
		OccurredAt:  time.Now().UTC(),
	})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		h.pumpAsync(t, "promotion_confirmed")
		return h.nodeCtrl.snapshot(h.runID, w2).startCalls > 0
	}, 10*time.Second, 2*time.Millisecond,
		"the dependent node must start once the shared ref is confirmed")
}
