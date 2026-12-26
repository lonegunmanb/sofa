package run_test

import (
	"testing"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIssue178CooperativePauseWaitsForRunningWorker(t *testing.T) {
	t.Parallel()
	const worker = "worker.w1"
	h := startPauseSingleRun(t, "run-issue178-worker", pauseSingleWorkerHCL)
	require.Equal(t, run.StatusRunning, h.nodeCtrl.snapshot(h.runID, worker).status)

	resp, err := h.runClient.PauseRun(h.ctx, &run.PauseRunReq{Immediate: false})
	require.NoError(t, err)
	require.Equal(t, run.RunStatusPausing, resp.Status)
	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "reminder"})
	require.NoError(t, err)
	require.Equal(t, run.RunStatusPausing, pauseGraceStateOf(t, h).Status)
	calls := pauseSinglePauseCalls(h, worker)
	require.Len(t, calls, 2, "initial cooperative pause and reminder resend")
	for _, call := range calls {
		assert.False(t, call.Force)
	}

	sendPausedNodeEvent(t, h, worker)
	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "reminder"})
	require.NoError(t, err)
	settled := pauseGraceStateOf(t, h)
	assert.Equal(t, run.RunStatusPaused, settled.Status)
	assert.Equal(t, run.StatusPaused, settled.Nodes[worker].Status)
	assert.Len(t, pauseSinglePauseCalls(h, worker), 2, "settled workers need no more pause requests")
}
