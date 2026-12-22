package run_test

import (
	"testing"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestIssue154_NibPauseSettleSyncsRunListAndPublishesPaused reproduces the cooperative pause flow
// through the real nib task bridge: RUNNING -> PAUSING on PauseRun, then the resend reconcile tick
// observes nib's PAUSED confirmation and must update OperatorActor's list index and publish the
// PAUSED run projection (the frame that invalidates caches and fans out over WebSocket).
func TestIssue154_NibPauseSettleSyncsRunListAndPublishesPaused(t *testing.T) {
	srv := newRealNibTestServer(t)
	h := newRealNibRunHarness(t, "run-issue154-pause", srv)
	startRealNibPlan(t, h, realNibSimplePlan)

	nodeState := qcNodeSummary(t, h, "worker.w1")
	require.NotEmpty(t, nodeState.TaskID)
	bindResp, err := srv.store.BindLease(h.ctx, &task.BindLeaseReq{
		TaskID:     nodeState.TaskID,
		Generation: nodeState.Generation,
		LeaseID:    "lease-issue154",
		LeaseKey:   "lease-key-issue154",
	})
	require.NoError(t, err)
	require.True(t, bindResp.Accepted, bindResp.Reason)

	_, err = h.runActor.PauseRun(h.ctx, &run.PauseRunReq{Reason: "operator"})
	require.NoError(t, err)
	require.Equal(t, run.RunStatusPausing, qcRunStatus(t, h))
	require.Equal(t, run.RunStatusPausing, issue154ListedStatus(t, h))

	srv.store.confirmAllReleases(nodeState.TaskID)
	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "confirm_release"})
	require.NoError(t, err)

	require.Equal(t, run.RunStatusPaused, qcRunStatus(t, h))
	assert.Equal(t, model.TaskStatusPaused, srv.store.snapshot(nodeState.TaskID).Status)
	assert.Equal(t, run.RunStatusPaused, issue154ListedStatus(t, h),
		"GET /api/v1/runs reads OperatorActor's index and must match GET /api/v1/runs/{id}")

	summary, err := h.opActor.GetRunSummary(h.ctx, &run.GetRunSummaryReq{RunID: h.runID})
	require.NoError(t, err)
	require.True(t, summary.Found)
	assert.Equal(t, run.RunStatusPaused, summary.Summary.Status)

	assert.True(t, issue154PublishedStatus(h.events, h.runID, run.RunStatusPaused),
		"settling to PAUSED must publish a run projection event so the server broadcasts it over WS")
}

func issue154ListedStatus(t *testing.T, h *runHarness) run.RunStatus {
	t.Helper()
	listed, err := h.opActor.ListRuns(h.ctx, &run.ListRunsReq{})
	require.NoError(t, err)
	require.Len(t, listed.Runs, 1)
	require.Equal(t, h.runID, listed.Runs[0].RunID)
	return listed.Runs[0].Status
}

func issue154PublishedStatus(p *fakeEventPublisher, runID string, want run.RunStatus) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, raw := range p.events {
		ev, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if ev["run_id"] == runID && ev["status"] == want {
			return true
		}
	}
	return false
}
