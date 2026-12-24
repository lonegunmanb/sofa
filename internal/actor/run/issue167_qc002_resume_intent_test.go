package run_test

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// qc002BlockingNibClient blocks GetTask on a barrier so a test can interleave a newer operator
// pause intent while a queued mount refresh is reading its checkpoint.
type qc002BlockingNibClient struct {
	mu           sync.Mutex
	submissions  int
	cancels      int
	blockGetTask bool
	entered      chan struct{}
	release      chan struct{}
	enteredOnce  sync.Once
}

func (c *qc002BlockingNibClient) SubmitTask(
	context.Context, model.TaskSpec, nibclient.SubmitTaskOptions,
) (*task.SubmitTaskResp, error) {
	c.mu.Lock()
	c.submissions++
	c.mu.Unlock()
	return &task.SubmitTaskResp{Accepted: true, Status: model.TaskStatusQueued}, nil
}

func (c *qc002BlockingNibClient) GetTask(
	ctx context.Context, _ string, _ uint64,
) (*task.GetTaskResp, error) {
	c.mu.Lock()
	block := c.blockGetTask
	entered, release := c.entered, c.release
	c.mu.Unlock()
	if block {
		c.enteredOnce.Do(func() {
			if entered != nil {
				close(entered)
			}
		})
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return &task.GetTaskResp{Found: false}, nil
}

func (c *qc002BlockingNibClient) PauseTask(
	context.Context, task.PauseTaskReq,
) (*task.PauseTaskResp, error) {
	return &task.PauseTaskResp{Accepted: true, Status: model.TaskStatusPaused}, nil
}

func (c *qc002BlockingNibClient) ResumeTask(
	context.Context, task.ResumeTaskReq,
) (*task.ResumeTaskResp, error) {
	return &task.ResumeTaskResp{Accepted: true, Status: model.TaskStatusQueued}, nil
}

func (c *qc002BlockingNibClient) CancelTask(
	context.Context, task.CancelTaskReq,
) (*task.CancelTaskResp, error) {
	c.mu.Lock()
	c.cancels++
	c.mu.Unlock()
	return &task.CancelTaskResp{Accepted: true, Status: model.TaskStatusCanceled}, nil
}

func (c *qc002BlockingNibClient) submissionCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.submissions
}

func (c *qc002BlockingNibClient) cancelCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cancels
}

// TestIssue167QC002_DirectGlobalResumePersistsPreparedGeneration locks in QC-002 (1): a direct
// global resume over a flagged paused node must persist the prepared system generation on the
// state reloaded after the fallible checkpoint lookup, so a replayed older pause is skipped.
func TestIssue167QC002_DirectGlobalResumePersistsPreparedGeneration(t *testing.T) {
	ctx := context.Background()
	h, _ := newGatedRunHarness(t, "run-qc002-direct-global", false)
	startGatedRun(t, h)

	pause, err := h.runActor.PauseRun(ctx, &run.PauseRunReq{
		PauseSource: run.PauseSourceGlobal,
		Generation:  10,
	})
	require.NoError(t, err)
	require.False(t, pause.Skipped)
	sendPausedNodeEvent(t, h, "worker.w1")
	require.Eventually(t, func() bool {
		return pauseResumeQueueStateOf(t, h).Status == run.RunStatusPaused
	}, 2*time.Second, 5*time.Millisecond)

	patchPauseSingleState(t, h, func(doc map[string]any) {
		rec := pauseSingleNodeDoc(t, doc, "worker.w1")
		rec["writable_paths_refresh_needed"] = true
		rec["task_id"] = "task-qc002-old"
		rec["generation"] = 2
		rec["nib_paused"] = true
	})

	resume, err := h.runActor.ResumeRun(ctx, &run.ResumeRunReq{
		Source:     run.PauseSourceGlobal,
		Generation: 11,
	})
	require.NoError(t, err)
	require.True(t, resume.Resumed, "resume=%+v", resume)

	var st struct {
		AppliedSystemGeneration uint64 `json:"applied_system_generation"`
	}
	require.NoError(t, json.Unmarshal(persistedRunStateRaw(t, h), &st))
	assert.Equal(t, uint64(11), st.AppliedSystemGeneration,
		"the prepared system generation must be durable after the checkpoint lookup reload")

	replayed, err := h.runActor.PauseRun(ctx, &run.PauseRunReq{
		PauseSource: run.PauseSourceGlobal,
		Generation:  10,
	})
	require.NoError(t, err)
	assert.True(t, replayed.Skipped,
		"a replayed global pause at generation 10 must be skipped after applying generation 11")
}

// TestIssue167QC002_QueuedManualRefreshRechecksGateAfterLookup locks in QC-002 (2): a queued
// manual mount refresh that is reading its checkpoint must recheck the durable pause gate after
// the lookup and stay parked with its queue/provenance intact when an operator pause commits.
func TestIssue167QC002_QueuedManualRefreshRechecksGateAfterLookup(t *testing.T) {
	ctx := context.Background()
	nib := &qc002BlockingNibClient{}
	var gate *gatedOperatorAdapter
	h := newRunHarnessTunedWithDeps(t, "run-qc002-queued-gate", nil, func(o *run.RunOptions) {
		gate = &gatedOperatorAdapter{inner: o.OperatorIndex}
		o.OperatorIndex = gate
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
		doc["resume_queued"] = true
		doc["resume_queued_source"] = run.PauseSourceManual
		doc["resume_queued_generation"] = uint64(0)
		doc["pending_writable_paths_refresh_resume"] = true
		rec := pauseSingleNodeDoc(t, doc, "worker.w1")
		rec["status"] = string(run.StatusPaused)
		rec["writable_paths_refresh_needed"] = true
		rec["task_id"] = "task-qc002-queued"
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
	reconcileDone := make(chan error, 1)
	go func() {
		_, rErr := h.runActor.Reconcile(ctx, &run.ReconcileReq{Reason: "queued_resume"})
		reconcileDone <- rErr
	}()

	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("queued resume never reached the checkpoint lookup")
	}
	gate.setPaused(true, 5)
	close(release)

	select {
	case rErr := <-reconcileDone:
		require.NoError(t, rErr)
	case <-time.After(2 * time.Second):
		t.Fatal("reconcile did not finish after releasing the checkpoint lookup")
	}

	var raw struct {
		Status                            run.RunStatus `json:"status"`
		ResumeQueued                      bool          `json:"resume_queued"`
		ResumeQueuedSource                string        `json:"resume_queued_source"`
		PendingWritablePathsRefreshResume bool          `json:"pending_writable_paths_refresh_resume"`
		Nodes                             map[string]struct {
			WritablePathsRefreshNeeded bool   `json:"writable_paths_refresh_needed"`
			TaskID                     string `json:"task_id"`
			Generation                 uint64 `json:"generation"`
		} `json:"nodes"`
	}
	require.NoError(t, json.Unmarshal(persistedRunStateRaw(t, h), &raw))
	assert.Equal(t, run.RunStatusPaused, raw.Status, "a newer operator pause must keep the run parked")
	assert.True(t, raw.ResumeQueued, "the queued manual resume must stay queued for a later resume")
	assert.Equal(t, run.PauseSourceManual, raw.ResumeQueuedSource, "manual provenance must be retained")
	assert.True(t, raw.PendingWritablePathsRefreshResume)
	assert.Equal(t, subsBefore, nib.submissionCount(), "no replacement worker may be submitted after the gate closes")
	rec := raw.Nodes["worker.w1"]
	assert.True(t, rec.WritablePathsRefreshNeeded)
	assert.Equal(t, "task-qc002-queued", rec.TaskID)
	assert.Equal(t, uint64(2), rec.Generation)
}
