package run_test

import (
	"context"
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

// issue131NibClient models nib's terminal-task contract: a FAILED task stays FAILED and
// rejects ResumeTask with 409 RESUME_REJECTED("task is not resumable"), while SubmitTask is
// idempotent on (TaskID, Generation) and returns the existing terminal status on duplicate.
type issue131NibClient struct {
	mu          sync.Mutex
	specs       []model.TaskSpec
	statuses    map[string]model.TaskStatus
	generations map[string]uint64
	submitCalls int
	resumeCalls []task.ResumeTaskReq
	resumeFail  int
}

func newIssue131NibClient() *issue131NibClient {
	return &issue131NibClient{
		statuses:    make(map[string]model.TaskStatus),
		generations: make(map[string]uint64),
	}
}

func (c *issue131NibClient) SubmitTask(
	_ context.Context, spec model.TaskSpec, _ nibclient.SubmitTaskOptions,
) (*task.SubmitTaskResp, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.submitCalls++
	if status, ok := c.statuses[spec.TaskID]; ok {
		return &task.SubmitTaskResp{
			Accepted: true, TaskID: spec.TaskID, Generation: spec.Generation, Status: status,
		}, nil
	}
	c.specs = append(c.specs, spec)
	c.statuses[spec.TaskID] = model.TaskStatusQueued
	c.generations[spec.TaskID] = spec.Generation
	return &task.SubmitTaskResp{
		Accepted: true, TaskID: spec.TaskID, Generation: spec.Generation, Status: model.TaskStatusQueued,
	}, nil
}

func (c *issue131NibClient) GetTask(
	_ context.Context, taskID string, generation uint64,
) (*task.GetTaskResp, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	status, ok := c.statuses[taskID]
	if !ok {
		return &task.GetTaskResp{Found: false}, nil
	}
	resp := &task.GetTaskResp{Found: true, Generation: generation, Status: status}
	if status == model.TaskStatusFailed || status == model.TaskStatusSucceeded {
		resp.Terminal = &task.TerminalReceipt{
			TaskID: taskID, Generation: generation, Status: status,
			OutcomeDigest: "issue131-" + taskID, FinishedAt: time.Now().UTC(),
		}
	}
	return resp, nil
}

func (c *issue131NibClient) PauseTask(context.Context, task.PauseTaskReq) (*task.PauseTaskResp, error) {
	return &task.PauseTaskResp{Accepted: true, Status: model.TaskStatusPaused}, nil
}

func (c *issue131NibClient) ResumeTask(
	_ context.Context, req task.ResumeTaskReq,
) (*task.ResumeTaskResp, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.resumeCalls = append(c.resumeCalls, req)
	if c.resumeFail > 0 {
		c.resumeFail--
		return nil, &nibclient.APIError{StatusCode: 500, Message: "transient resume failure"}
	}
	status, ok := c.statuses[req.TaskID]
	if !ok {
		return nil, &nibclient.APIError{StatusCode: 404, Code: "NOT_FOUND", Message: "task not found"}
	}
	if status == model.TaskStatusFailed || status == model.TaskStatusSucceeded || status == model.TaskStatusCanceled {
		return nil, &nibclient.APIError{
			StatusCode: 409, Code: "RESUME_REJECTED", Message: "task is not resumable",
		}
	}
	return &task.ResumeTaskResp{Accepted: true, Status: model.TaskStatusQueued}, nil
}

func (c *issue131NibClient) CancelTask(context.Context, task.CancelTaskReq) (*task.CancelTaskResp, error) {
	return &task.CancelTaskResp{Accepted: true, Status: model.TaskStatusCanceled}, nil
}

func (c *issue131NibClient) AckTaskTerminal(
	_ context.Context, _ task.AckTaskTerminalReq,
) (*task.AckTaskTerminalResp, error) {
	return &task.AckTaskTerminalResp{Accepted: true}, nil
}

func (c *issue131NibClient) markTerminal(taskID string, status model.TaskStatus) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.statuses[taskID] = status
}

func (c *issue131NibClient) submissions() []model.TaskSpec {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]model.TaskSpec(nil), c.specs...)
}

func (c *issue131NibClient) resumes() []task.ResumeTaskReq {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]task.ResumeTaskReq(nil), c.resumeCalls...)
}

const issue131TwoWorkerPlan = `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "Do the work"
}

worker "w2" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "Do the sibling work"
}
`

func startIssue131Run(t *testing.T, runID string, fake *issue131NibClient) *runHarness {
	t.Helper()
	h := newRunHarnessTunedWithDeps(t, runID, nil, func(opts *run.RunOptions) {
		opts.NodeController = nil
		opts.NibBridge = run.NewNibTaskBridge(fake, func() time.Time { return time.Now().UTC() })
	})
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, runID, map[string]string{
		"main.sofa.hcl": issue131TwoWorkerPlan,
	})
	_, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{
		RunID:       runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)
	return h
}

func TestIssue131ResumeFailedWorkerWithTerminalNibTask(t *testing.T) {
	cases := []struct {
		name   string
		runID  string
		reason string
	}{
		{name: "qc negotiation exhausted", runID: "run-131-qc-exhausted", reason: "qc negotiation exhausted after 8 rounds"},
		{name: "transient harness 502", runID: "run-131-harness-502", reason: "harness error: 502 Bad Gateway"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := newIssue131NibClient()
			h := startIssue131Run(t, tc.runID, fake)
			w1 := qcNodeSummary(t, h, "worker.w1")
			w2 := qcNodeSummary(t, h, "worker.w2")
			require.Equal(t, run.StatusQueuedSlot, w1.Status)
			require.Equal(t, run.StatusQueuedSlot, w2.Status)
			require.Len(t, fake.submissions(), 2)

			// The sibling succeeds and must stay SUCCEEDED across the resume.
			_, err := h.runActor.OnNodeEvent(h.ctx, &run.NodeEventNotification{
				RunID: h.runID, NodeAddr: "worker.w2", Epoch: 1, Status: run.StatusSucceeded,
			})
			require.NoError(t, err)
			require.Equal(t, run.StatusSucceeded, qcNodeSummary(t, h, "worker.w2").Status)

			// w1's nib task becomes terminal FAILED for the exact production failure shapes.
			fake.markTerminal(w1.TaskID, model.TaskStatusFailed)
			_, err = h.runActor.OnNodeEvent(h.ctx, &run.NodeEventNotification{
				RunID: h.runID, NodeAddr: "worker.w1", Epoch: 1, Status: run.StatusFailed,
				ErrorMessage: tc.reason,
			})
			require.NoError(t, err)
			require.Equal(t, run.RunStatusFailed, qcRunStatus(t, h))
			failed := qcNodeSummary(t, h, "worker.w1")
			require.Equal(t, run.StatusFailed, failed.Status)
			require.Equal(t, w1.TaskID, failed.TaskID)

			resp, err := h.runActor.ResumeRun(h.ctx, &run.ResumeRunReq{})
			require.NoError(t, err, "resuming a FAILED run with a terminal FAILED nib task must not fail")
			require.NotNil(t, resp)
			assert.True(t, resp.Resumed)
			assert.Equal(t, run.RunStatusRunning, qcRunStatus(t, h))

			resumed := qcNodeSummary(t, h, "worker.w1")
			assert.Equal(t, run.StatusQueuedSlot, resumed.Status, "failed worker must re-dispatch cleanly")
			assert.Equal(t, uint64(2), resumed.Generation, "failed worker must advance to a fresh generation")
			assert.NotEqual(t, w1.TaskID, resumed.TaskID, "fresh generation must use a new deterministic TaskID")
			assert.Empty(t, resumed.ErrorMessage)

			assert.Equal(t, run.StatusSucceeded, qcNodeSummary(t, h, "worker.w2").Status,
				"SUCCEEDED sibling must remain untouched")
			assert.Equal(t, w2.TaskID, qcNodeSummary(t, h, "worker.w2").TaskID)

			subs := fake.submissions()
			require.Len(t, subs, 3, "only the failed worker must be re-submitted")
			assert.Equal(t, resumed.TaskID, subs[2].TaskID)
			assert.Equal(t, uint64(2), subs[2].Generation)
			assert.Empty(t, fake.resumes(), "a fresh generation must not resume the terminal nib task")

			// Idempotent second resume must not submit yet another generation.
			_, err = h.runActor.ResumeRun(h.ctx, &run.ResumeRunReq{})
			require.NoError(t, err)
			assert.Len(t, fake.submissions(), 3)
			assert.Equal(t, uint64(2), qcNodeSummary(t, h, "worker.w1").Generation)

			// A successful retry lets the run complete.
			_, err = h.runActor.OnNodeEvent(h.ctx, &run.NodeEventNotification{
				RunID: h.runID, NodeAddr: "worker.w1", Epoch: resumed.CurrentEpoch, Status: run.StatusSucceeded,
			})
			require.NoError(t, err)
			assert.Equal(t, run.StatusSucceeded, qcNodeSummary(t, h, "worker.w1").Status)
			assert.Equal(t, run.RunStatusSucceeded, qcRunStatus(t, h))
		})
	}
}

func TestIssue131ResumeRejectedTerminalTaskSelfHealsWithFreshGeneration(t *testing.T) {
	fake := newIssue131NibClient()
	h := newRunHarnessTunedWithDeps(t, "run-131-resume-rejected", nil, func(opts *run.RunOptions) {
		opts.NodeController = nil
		opts.NibBridge = run.NewNibTaskBridge(fake, func() time.Time { return time.Now().UTC() })
	})
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": issue131TwoWorkerPlan,
	})
	_, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{
		RunID: h.runID, PlanBlobKey: meta.Key, PlanSHA256: meta.SHA256,
	})
	require.NoError(t, err)
	w1 := qcNodeSummary(t, h, "worker.w1")

	// Pause parks the nib task; it later turns terminal FAILED before the operator resumes.
	_, err = h.runActor.PauseRun(h.ctx, &run.PauseRunReq{Reason: "operator"})
	require.NoError(t, err)
	require.Equal(t, run.StatusPaused, qcNodeSummary(t, h, "worker.w1").Status)
	fake.markTerminal(w1.TaskID, model.TaskStatusFailed)

	_, err = h.runActor.ResumeRun(h.ctx, &run.ResumeRunReq{})
	require.NoError(t, err, "a RESUME_REJECTED terminal task must invalidate and re-dispatch, not 500")
	resumed := qcNodeSummary(t, h, "worker.w1")
	assert.Equal(t, uint64(2), resumed.Generation)
	assert.NotEqual(t, w1.TaskID, resumed.TaskID)
	assert.Equal(t, run.StatusQueuedSlot, resumed.Status)
	assert.NotEmpty(t, fake.resumes(), "the parked identity was attempted before invalidation")
	assert.Len(t, fake.submissions(), 3)
}

func TestIssue131ResumeConvergesWhenWakeErrorIsTransient(t *testing.T) {
	fake := newIssue131NibClient()
	fake.resumeFail = 1
	h := newRunHarnessTunedWithDeps(t, "run-131-transient-wake", nil, func(opts *run.RunOptions) {
		opts.NodeController = nil
		opts.NibBridge = run.NewNibTaskBridge(fake, func() time.Time { return time.Now().UTC() })
	})
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": issue131TwoWorkerPlan,
	})
	_, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{
		RunID: h.runID, PlanBlobKey: meta.Key, PlanSHA256: meta.SHA256,
	})
	require.NoError(t, err)

	_, err = h.runActor.PauseRun(h.ctx, &run.PauseRunReq{Reason: "operator"})
	require.NoError(t, err)
	_, err = h.runActor.ResumeRun(h.ctx, &run.ResumeRunReq{})
	require.Error(t, err, "the transient wake RPC failure is surfaced for the lost-reply contract")
	assert.Equal(t, run.StatusQueuedSlot, qcNodeSummary(t, h, "worker.w1").Status,
		"Reconcile must still converge the workers before the error is returned")
	assert.Equal(t, run.StatusQueuedSlot, qcNodeSummary(t, h, "worker.w2").Status)
	_, err = h.runActor.ResumeRun(h.ctx, &run.ResumeRunReq{})
	require.NoError(t, err, "retrying resume after the transient failure must be idempotent")
	assert.Equal(t, run.StatusQueuedSlot, qcNodeSummary(t, h, "worker.w1").Status)
	assert.Equal(t, run.StatusQueuedSlot, qcNodeSummary(t, h, "worker.w2").Status)
	assert.NotEmpty(t, fake.resumes())
}
