package run_test

import (
	"testing"
	"time"

	daprclient "github.com/dapr/go-sdk/client"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestIssue166NibWorkerRerunReconcileWithoutNodeController covers QC-007: production nib wiring
// leaves NodeController nil while ClientProvider enables async mode. An accepted worker rerun must
// not queue a legacy NodeActor reset that panics during Reconcile; it must durably cancel the
// superseded nib task, consume the pending reset, and dispatch the new generation.
func TestIssue166NibWorkerRerunReconcileWithoutNodeController(t *testing.T) {
	t.Parallel()
	runID := "run-166-nib-rerun-nil-controller"
	nibFake := newIssue106NibClient()
	pub := &relayAsyncPublisher{}
	disp := &captureTaskDispatcher{autoAnchor: true, holdWorkPromotions: true}
	h := newRunHarnessTunedWithDeps(t, runID, nil, func(opts *run.RunOptions) {
		opts.NodeController = nil
		opts.ClientProvider = func() daprclient.Client { return nil }
		opts.NibClient = nibFake
		opts.RelayPublisher = pub
		opts.TaskDispatcher = disp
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
		h.pumpAsync(t, "qc007_start")
		return nibFake.submittedCount() > 0
	}, 10*time.Second, 2*time.Millisecond, "worker.w1 must be submitted through nib")
	first := nibFake.specSnapshot()[0]
	require.NotEmpty(t, first.TaskID)

	resp, err := h.runActor.RerunNode(h.ctx, &run.RerunNodeReq{
		NodeAddr: "worker.w1",
		Reason:   "qc007 operator rerun",
	})
	require.NoError(t, err)
	require.True(t, resp.Accepted, resp.ErrorMessage)

	require.Eventually(t, func() bool {
		h.pumpAsync(t, "qc007_rerun_recovery")
		return len(nibFake.cancelSnapshot()) > 0 && nibFake.submittedCount() >= 2
	}, 10*time.Second, 2*time.Millisecond, "reconcile must consume the pending reset and redispatch")

	cancels := nibFake.cancelSnapshot()
	require.Len(t, cancels, 1, "the superseded nib task must be cancelled exactly once")
	assert.Equal(t, first.TaskID, cancels[0].TaskID)
	assert.Equal(t, first.Generation, cancels[0].Generation)
	assert.Greater(t, cancels[0].ControlVersion, uint64(0))
	assert.Equal(t, "rerun:worker.w1", cancels[0].Reason)

	submitted := nibFake.specSnapshot()
	require.GreaterOrEqual(t, len(submitted), 2)
	second := submitted[len(submitted)-1]
	assert.NotEqual(t, first.TaskID, second.TaskID, "rerun must issue a new deterministic task identity")
	assert.Greater(t, second.Generation, first.Generation, "rerun must dispatch the next generation")

	h.pumpAsync(t, "qc007_redelivery")
	assert.Len(t, nibFake.cancelSnapshot(), 1, "the consumed reset must not be replayed")
}
