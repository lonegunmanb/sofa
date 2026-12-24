package run_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestIssue167QC005_NewerManualPauseDuringResumeLookupStaysParked locks in the owned-intent fence
// for direct grant-triggered refreshes: ResumeRun persists its resume intent before the fallible
// checkpoint lookup, and a newer manual PauseRun committed while that lookup is in flight must
// invalidate the intent so the stale lookup result never resurrects the parked run.
func TestIssue167QC005_NewerManualPauseDuringResumeLookupStaysParked(t *testing.T) {
	ctx := context.Background()
	nib := &qc002BlockingNibClient{}
	h := newRunHarnessTunedWithDeps(t, "run-qc005-resume-fence", nil, func(o *run.RunOptions) {
		o.NibClient = nib
		o.NibBridge = run.NewNibTaskBridge(nib, func() time.Time { return time.Now().UTC() })
	})
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": pauseSingleWorkerHCL,
	})
	_, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)

	_, err = h.runActor.PauseRun(ctx, &run.PauseRunReq{})
	require.NoError(t, err)
	sendPausedNodeEvent(t, h, "worker.w1")
	require.Eventually(t, func() bool {
		return pauseResumeQueueStateOf(t, h).Status == run.RunStatusPaused
	}, 2*time.Second, 5*time.Millisecond)

	patchPauseSingleState(t, h, func(doc map[string]any) {
		rec := pauseSingleNodeDoc(t, doc, "worker.w1")
		rec["status"] = string(run.StatusPaused)
		rec["writable_paths_refresh_needed"] = true
		rec["task_id"] = "task-qc005-old"
		rec["generation"] = 2
		rec["nib_paused"] = true
	})
	setPauseSingleFakeNodeStatus(h, "worker.w1", run.StatusPaused)

	nib.mu.Lock()
	nib.blockGetTask = true
	nib.entered = make(chan struct{})
	nib.release = make(chan struct{})
	entered, release := nib.entered, nib.release
	nib.mu.Unlock()

	subsBefore := nib.submissionCount()
	type resumeOutcome struct {
		resp *run.ResumeRunResp
		err  error
	}
	resumeDone := make(chan resumeOutcome, 1)
	go func() {
		resp, rErr := h.runActor.ResumeRun(ctx, &run.ResumeRunReq{})
		resumeDone <- resumeOutcome{resp: resp, err: rErr}
	}()

	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("direct refresh resume never reached the checkpoint lookup")
	}

	var during struct {
		Status                            run.RunStatus `json:"status"`
		ResumeQueued                      bool          `json:"resume_queued"`
		PendingWritablePathsRefreshResume bool          `json:"pending_writable_paths_refresh_resume"`
	}
	require.NoError(t, json.Unmarshal(persistedRunStateRaw(t, h), &during))
	require.Equal(t, run.RunStatusPaused, during.Status)
	require.True(t, during.ResumeQueued, "the owned resume intent must be durable before the lookup")
	require.True(t, during.PendingWritablePathsRefreshResume)

	pauseResp, err := h.runActor.PauseRun(ctx, &run.PauseRunReq{Reason: "newer operator pause"})
	require.NoError(t, err)
	require.NotNil(t, pauseResp)
	require.Equal(t, run.RunStatusPaused, pauseResp.Status)

	close(release)
	select {
	case out := <-resumeDone:
		require.NoError(t, out.err)
		require.NotNil(t, out.resp)
		assert.True(t, out.resp.Skipped, "the superseded grant-owned resume must be skipped")
		assert.Equal(t, run.RunStatusPaused, out.resp.Status)
	case <-time.After(2 * time.Second):
		t.Fatal("resume did not finish after releasing the checkpoint lookup")
	}

	var raw struct {
		Status                            run.RunStatus `json:"status"`
		ResumeQueued                      bool          `json:"resume_queued"`
		ResumeQueuedSource                string        `json:"resume_queued_source"`
		PendingWritablePathsRefreshResume bool          `json:"pending_writable_paths_refresh_resume"`
		PendingSupersededNibCancels       []struct {
			NodeAddr  string `json:"node_addr"`
			NibTaskID string `json:"nib_task_id"`
		} `json:"pending_superseded_nib_cancels"`
		Nodes map[string]struct {
			Status                     run.NodeStatus `json:"status"`
			WritablePathsRefreshNeeded bool           `json:"writable_paths_refresh_needed"`
			TaskID                     string         `json:"task_id"`
			Generation                 uint64         `json:"generation"`
		} `json:"nodes"`
	}
	require.NoError(t, json.Unmarshal(persistedRunStateRaw(t, h), &raw))
	assert.Equal(t, run.RunStatusPaused, raw.Status, "the newer operator pause must keep the run parked")
	assert.False(t, raw.ResumeQueued, "the superseded grant-owned resume must stay cleared")
	assert.Empty(t, raw.ResumeQueuedSource)
	assert.False(t, raw.PendingWritablePathsRefreshResume)
	assert.Empty(t, raw.PendingSupersededNibCancels, "no superseded-task obligation may be recorded")
	rec := raw.Nodes["worker.w1"]
	assert.Equal(t, run.StatusPaused, rec.Status)
	assert.True(t, rec.WritablePathsRefreshNeeded)
	assert.Equal(t, "task-qc005-old", rec.TaskID)
	assert.Equal(t, uint64(2), rec.Generation)
	assert.Equal(t, subsBefore, nib.submissionCount(), "the stale lookup must not dispatch a replacement")
	assert.Zero(t, nib.cancelCount(), "the stale lookup must not retire the paused task")

	_, err = h.runActor.Reconcile(ctx, &run.ReconcileReq{Reason: "parked after newer pause"})
	require.NoError(t, err)
	assert.Equal(t, subsBefore, nib.submissionCount(), "reconcile must not resurrect the superseded refresh")
	assert.Zero(t, nib.cancelCount())
	state := pauseResumeQueueStateOf(t, h)
	assert.Equal(t, run.RunStatusPaused, state.Status)
	assert.False(t, state.ResumeQueued)
}
