package run_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type issue157Checkpoint struct {
	seq     uint64
	digest  string
	blobKey string
}

// issue157NibClient models nib task state plus the persisted checkpoint of each generation.
type issue157NibClient struct {
	mu          sync.Mutex
	specs       []model.TaskSpec
	statuses    map[string]model.TaskStatus
	generations map[string]uint64
	checkpoints map[string]issue157Checkpoint
	histories   map[string][]task.CheckpointRef
	getTaskErr  error
	// getTaskErrTaskID scopes getTaskErr to a single task so expired-task scenarios do not
	// poison every sibling's GetTask (which would contradict SubmitTask success in this fake).
	getTaskErrTaskID string
}

func newIssue157NibClient() *issue157NibClient {
	return &issue157NibClient{
		statuses:    make(map[string]model.TaskStatus),
		generations: make(map[string]uint64),
		checkpoints: make(map[string]issue157Checkpoint),
		histories:   make(map[string][]task.CheckpointRef),
	}
}

func (c *issue157NibClient) SubmitTask(
	_ context.Context, spec model.TaskSpec, _ nibclient.SubmitTaskOptions,
) (*task.SubmitTaskResp, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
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

func (c *issue157NibClient) GetTask(
	_ context.Context, taskID string, generation uint64,
) (*task.GetTaskResp, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.getTaskErr != nil && (c.getTaskErrTaskID == "" || c.getTaskErrTaskID == taskID) {
		return nil, c.getTaskErr
	}
	status, ok := c.statuses[taskID]
	if !ok {
		return &task.GetTaskResp{Found: false}, nil
	}
	resp := &task.GetTaskResp{Found: true, Generation: generation, Status: status}
	for i := range c.specs {
		if c.specs[i].TaskID == taskID {
			resp.Spec = c.specs[i]
			break
		}
	}
	if cp, has := c.checkpoints[taskID]; has {
		resp.CheckpointSeq = cp.seq
		resp.CheckpointDigest = cp.digest
		resp.CheckpointBlobKey = cp.blobKey
	}
	if history, has := c.histories[taskID]; has {
		resp.CheckpointHistory = append([]task.CheckpointRef(nil), history...)
	}
	if status == model.TaskStatusFailed || status == model.TaskStatusSucceeded {
		resp.Terminal = &task.TerminalReceipt{
			TaskID: taskID, Generation: generation, Status: status,
			OutcomeDigest: "issue157-" + taskID, FinishedAt: time.Now().UTC(),
		}
	}
	return resp, nil
}

func (c *issue157NibClient) PauseTask(context.Context, task.PauseTaskReq) (*task.PauseTaskResp, error) {
	return &task.PauseTaskResp{Accepted: true, Status: model.TaskStatusPaused}, nil
}

func (c *issue157NibClient) ResumeTask(context.Context, task.ResumeTaskReq) (*task.ResumeTaskResp, error) {
	return &task.ResumeTaskResp{Accepted: true, Status: model.TaskStatusQueued}, nil
}

func (c *issue157NibClient) CancelTask(context.Context, task.CancelTaskReq) (*task.CancelTaskResp, error) {
	return &task.CancelTaskResp{Accepted: true, Status: model.TaskStatusCanceled}, nil
}

func (c *issue157NibClient) AckTaskTerminal(
	_ context.Context, _ task.AckTaskTerminalReq,
) (*task.AckTaskTerminalResp, error) {
	return &task.AckTaskTerminalResp{Accepted: true}, nil
}

func (c *issue157NibClient) markTerminal(taskID string, status model.TaskStatus) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.statuses[taskID] = status
}

func (c *issue157NibClient) setCheckpoint(taskID string, cp issue157Checkpoint) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.checkpoints[taskID] = cp
}

func (c *issue157NibClient) setCheckpointHistory(taskID string, refs ...task.CheckpointRef) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.histories[taskID] = append([]task.CheckpointRef(nil), refs...)
}

func (c *issue157NibClient) setGetTaskErr(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.getTaskErr = err
	c.getTaskErrTaskID = ""
}

func (c *issue157NibClient) setGetTaskErrFor(taskID string, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.getTaskErr = err
	c.getTaskErrTaskID = taskID
}

func (c *issue157NibClient) submissions() []model.TaskSpec {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]model.TaskSpec(nil), c.specs...)
}

const issue157ThreeWorkerPlan = `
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
  qc {
    max_qc_rounds = 4
    criteria = {
      correctness = "tests pass"
    }
  }
}

worker "w2" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "Do the sibling work"
}

worker "w3" {
  upstream      = worker.w1
  model         = "gpt-5"
  system_prompt = "Do the downstream work"
}
`

func startIssue157Run(t *testing.T, runID string, fake *issue157NibClient) *runHarness {
	t.Helper()
	return startIssue157RunWithPlan(t, runID, fake, issue157ThreeWorkerPlan)
}

func startIssue157RunWithPlan(
	t *testing.T, runID string, fake *issue157NibClient, plan string,
) *runHarness {
	t.Helper()
	h := newRunHarnessTunedWithDeps(t, runID, nil, func(opts *run.RunOptions) {
		opts.NodeController = nil
		opts.NibBridge = run.NewNibTaskBridge(fake, func() time.Time { return time.Now().UTC() })
	})
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, runID, map[string]string{
		"main.sofa.hcl": plan,
	})
	_, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{
		RunID:       runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)
	return h
}

func putIssue157Checkpoint(t *testing.T, h *runHarness, key string, seq uint64) (string, string) {
	t.Helper()
	return putIssue157CheckpointRecord(t, h, key, checkpoint.CheckpointRecord{
		Seq:    seq,
		Status: checkpoint.StatusComplete,
	})
}

func putIssue157CheckpointRecord(
	t *testing.T, h *runHarness, key string, record checkpoint.CheckpointRecord,
) (string, string) {
	t.Helper()
	raw, err := json.Marshal(record)
	require.NoError(t, err)
	return putIssue157RawBlob(t, h, key, raw)
}

func putIssue157RawBlob(t *testing.T, h *runHarness, key string, raw []byte) (string, string) {
	t.Helper()
	sum := sha256.Sum256(raw)
	digest := hex.EncodeToString(sum[:])
	_, err := h.blobStore.Put(h.ctx, key, strings.NewReader(string(raw)), digest)
	require.NoError(t, err)
	return digest, key
}

func failIssue157Node(t *testing.T, h *runHarness, fake *issue157NibClient, addr string, reason string) run.NodeRunSummary {
	t.Helper()
	node := qcNodeSummary(t, h, addr)
	fake.markTerminal(node.TaskID, model.TaskStatusFailed)
	_, err := h.runActor.OnNodeEvent(h.ctx, &run.NodeEventNotification{
		RunID: h.runID, NodeAddr: addr, Epoch: node.CurrentEpoch, Status: run.StatusFailed,
		ErrorMessage: reason,
	})
	require.NoError(t, err)
	require.Equal(t, run.StatusFailed, qcNodeSummary(t, h, addr).Status)
	return node
}

func hasEventSince(events []any, from int, match func(map[string]any) bool) bool {
	for i := from; i < len(events); i++ {
		payload, ok := events[i].(map[string]any)
		if ok && match(payload) {
			return true
		}
	}
	return false
}

func TestIssue157ResumeFailedNodeFromCheckpointE2E(t *testing.T) {
	fake := newIssue157NibClient()
	h := startIssue157Run(t, "run-157-e2e", fake)

	w1 := qcNodeSummary(t, h, "worker.w1")
	w2 := qcNodeSummary(t, h, "worker.w2")
	w3 := qcNodeSummary(t, h, "worker.w3")
	require.Equal(t, run.StatusQueuedSlot, w1.Status)
	require.Equal(t, run.StatusQueuedSlot, w2.Status)
	require.Equal(t, run.StatusPending, w3.Status, "downstream node must wait for worker.w1")
	require.Len(t, fake.submissions(), 2)

	_, err := h.runActor.OnNodeEvent(h.ctx, &run.NodeEventNotification{
		RunID: h.runID, NodeAddr: "worker.w2", Epoch: w2.CurrentEpoch, Status: run.StatusSucceeded,
	})
	require.NoError(t, err)
	require.Equal(t, run.StatusSucceeded, qcNodeSummary(t, h, "worker.w2").Status)

	failIssue157Node(t, h, fake, "worker.w1", "qc negotiation exhausted after 4 rounds")
	require.Equal(t, run.RunStatusFailed, qcRunStatus(t, h))

	const checkpointSeq = uint64(6)
	blobKey := "runs/" + h.runID + "/checkpoints/worker.w1/seq-000006.json"
	digest, key := putIssue157Checkpoint(t, h, blobKey, checkpointSeq)
	fake.setCheckpoint(w1.TaskID, issue157Checkpoint{seq: checkpointSeq, digest: digest, blobKey: key})

	eventMark := len(h.events.eventsSnapshot())
	resp, err := h.runActor.ResumeFailedNode(h.ctx, &run.ResumeFailedNodeReq{
		NodeAddr:      "worker.w1",
		ExtraQCRounds: 2,
		Message:       "continue from checkpoint",
	})
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.True(t, resp.Accepted, "resume rejected: %s", resp.ErrorMessage)
	assert.Equal(t, h.runID, resp.RunID)
	assert.Equal(t, "worker.w1", resp.NodeAddr)
	assert.Equal(t, run.StatusQueuedSlot, resp.Status)
	assert.Equal(t, uint64(2), resp.Generation)
	assert.Equal(t, 6, resp.QCRoundBudget, "configured max_qc_rounds 4 + extra 2")
	assert.Equal(t, blobKey, resp.CheckpointRef)
	assert.Equal(t, run.RunStatusRunning, resp.RunStatus)

	assert.Equal(t, run.RunStatusRunning, qcRunStatus(t, h))
	resumed := qcNodeSummary(t, h, "worker.w1")
	assert.Equal(t, run.StatusQueuedSlot, resumed.Status)
	assert.Equal(t, uint64(2), resumed.Generation)
	assert.NotEqual(t, w1.TaskID, resumed.TaskID, "fresh generation must mint a new TaskID")
	assert.Equal(t, uint64(2), resumed.CurrentEpoch)
	assert.Empty(t, resumed.ErrorMessage)
	assert.Equal(t, run.StatusSucceeded, qcNodeSummary(t, h, "worker.w2").Status,
		"SUCCEEDED sibling must remain untouched")
	assert.Equal(t, w2.TaskID, qcNodeSummary(t, h, "worker.w2").TaskID)
	assert.Equal(t, run.StatusPending, qcNodeSummary(t, h, "worker.w3").Status,
		"downstream node must remain pending until worker.w1 succeeds")

	subs := fake.submissions()
	require.Len(t, subs, 3, "only the resumed worker must be re-submitted")
	last := subs[2]
	assert.Equal(t, resumed.TaskID, last.TaskID)
	assert.Equal(t, uint64(2), last.Generation)
	payload, err := runner.DecodeSofaWorkerTaskPayload(last.Payload)
	require.NoError(t, err)
	assert.Equal(t, checkpointSeq, payload.ResumeCheckpointSeq)
	assert.Equal(t, digest, payload.ResumeCheckpointDigest)
	assert.Equal(t, blobKey, payload.ResumeCheckpointBlobKey)
	assert.True(t, payload.ResetQCRounds)
	assert.Equal(t, 6, payload.QCRoundBudget)
	assert.Equal(t, "continue from checkpoint", payload.ResumeGuidance)

	summary, err := h.opActor.GetRunSummary(h.ctx, &run.GetRunSummaryReq{RunID: h.runID})
	require.NoError(t, err)
	require.True(t, summary.Found)
	assert.Equal(t, run.RunStatusRunning, summary.Summary.Status)

	events := h.events.eventsSnapshot()
	assert.True(t, hasEventSince(events, eventMark, func(p map[string]any) bool {
		return p["kind"] == "node_status" && p["node_addr"] == "worker.w1" &&
			p["status"] == string(run.StatusQueuedSlot) && p["epoch"] == 2
	}), "resume must publish a node_status QUEUED_SLOT event for worker.w1")
	assert.True(t, hasEventSince(events, eventMark, func(p map[string]any) bool {
		return p["run_id"] == h.runID && p["status"] == run.RunStatusRunning
	}), "resume must publish a run_status RUNNING event")

	fake.markTerminal(resumed.TaskID, model.TaskStatusSucceeded)
	_, err = h.runActor.OnNodeEvent(h.ctx, &run.NodeEventNotification{
		RunID: h.runID, NodeAddr: "worker.w1", Epoch: resumed.CurrentEpoch, Status: run.StatusSucceeded,
	})
	require.NoError(t, err)
	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "issue157-test"})
	require.NoError(t, err)
	assert.Equal(t, run.StatusSucceeded, qcNodeSummary(t, h, "worker.w1").Status)

	subs = fake.submissions()
	require.Len(t, subs, 4, "downstream node must dispatch once worker.w1 succeeds")
	w3After := qcNodeSummary(t, h, "worker.w3")
	assert.Equal(t, run.StatusQueuedSlot, w3After.Status)
	assert.Equal(t, w3After.TaskID, subs[3].TaskID)

	fake.markTerminal(w3After.TaskID, model.TaskStatusSucceeded)
	_, err = h.runActor.OnNodeEvent(h.ctx, &run.NodeEventNotification{
		RunID: h.runID, NodeAddr: "worker.w3", Epoch: w3After.CurrentEpoch, Status: run.StatusSucceeded,
	})
	require.NoError(t, err)
	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "issue157-test-final"})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusSucceeded, qcRunStatus(t, h))
}

func TestIssue157ResumeFailedNodeResetQCRoundsDisabled(t *testing.T) {
	fake := newIssue157NibClient()
	h := startIssue157Run(t, "run-157-no-reset", fake)
	failed := failIssue157Node(t, h, fake, "worker.w1", "failed")
	blobKey := "runs/" + h.runID + "/checkpoints/worker.w1/seq-000002.json"
	digest, key := putIssue157Checkpoint(t, h, blobKey, 2)
	fake.setCheckpoint(failed.TaskID, issue157Checkpoint{seq: 2, digest: digest, blobKey: key})

	resetFalse := false
	resp, err := h.runActor.ResumeFailedNode(h.ctx, &run.ResumeFailedNodeReq{
		NodeAddr:      "worker.w1",
		ResetQCRounds: &resetFalse,
	})
	require.NoError(t, err)
	require.True(t, resp.Accepted, resp.ErrorMessage)
	assert.Equal(t, 0, resp.QCRoundBudget)

	payload, err := runner.DecodeSofaWorkerTaskPayload(fake.submissions()[len(fake.submissions())-1].Payload)
	require.NoError(t, err)
	assert.False(t, payload.ResetQCRounds)
	assert.Equal(t, 0, payload.QCRoundBudget)
	assert.Equal(t, uint64(2), payload.ResumeCheckpointSeq)
}

func TestIssue157ResumeFailedNodeGuards(t *testing.T) {
	t.Run("FAILED node without checkpoint returns NO_CHECKPOINT", func(t *testing.T) {
		fake := newIssue157NibClient()
		h := startIssue157Run(t, "run-157-no-checkpoint", fake)
		failIssue157Node(t, h, fake, "worker.w1", "failed without checkpoint")

		resp, err := h.runActor.ResumeFailedNode(h.ctx, &run.ResumeFailedNodeReq{NodeAddr: "worker.w1"})
		require.NoError(t, err)
		require.False(t, resp.Accepted)
		assert.Equal(t, run.ErrCodeNoCheckpoint, resp.ErrorCode)
		assert.Contains(t, resp.ErrorMessage, "rerun")

		_, clientErr := h.runClient.ResumeFailedNode(h.ctx, &run.ResumeFailedNodeReq{NodeAddr: "worker.w1"})
		require.Error(t, clientErr)
		assert.True(t, errors.Is(clientErr, run.ErrNoCheckpoint), "want ErrNoCheckpoint, got %v", clientErr)
	})

	t.Run("FAILED node with missing checkpoint blob returns NO_CHECKPOINT", func(t *testing.T) {
		fake := newIssue157NibClient()
		h := startIssue157Run(t, "run-157-missing-blob", fake)
		failed := failIssue157Node(t, h, fake, "worker.w1", "failed")
		fake.setCheckpoint(failed.TaskID, issue157Checkpoint{
			seq: 3, digest: "deadbeef", blobKey: "runs/missing/checkpoints/worker.w1/seq-000003.json",
		})

		resp, err := h.runActor.ResumeFailedNode(h.ctx, &run.ResumeFailedNodeReq{NodeAddr: "worker.w1"})
		require.NoError(t, err)
		require.False(t, resp.Accepted)
		assert.Equal(t, run.ErrCodeNoCheckpoint, resp.ErrorCode)
	})

	t.Run("non-FAILED node returns conflict", func(t *testing.T) {
		fake := newIssue157NibClient()
		h := startIssue157Run(t, "run-157-not-failed", fake)

		resp, err := h.runActor.ResumeFailedNode(h.ctx, &run.ResumeFailedNodeReq{NodeAddr: "worker.w1"})
		require.NoError(t, err)
		require.False(t, resp.Accepted)
		assert.Equal(t, run.ErrCodeConflict, resp.ErrorCode)

		_, clientErr := h.runClient.ResumeFailedNode(h.ctx, &run.ResumeFailedNodeReq{NodeAddr: "worker.w1"})
		require.Error(t, clientErr)
		assert.True(t, errors.Is(clientErr, run.ErrRunConflict), "want ErrRunConflict, got %v", clientErr)
	})

	t.Run("negative extra_qc_rounds returns invalid input", func(t *testing.T) {
		fake := newIssue157NibClient()
		h := startIssue157Run(t, "run-157-negative", fake)

		resp, err := h.runActor.ResumeFailedNode(h.ctx, &run.ResumeFailedNodeReq{
			NodeAddr: "worker.w1", ExtraQCRounds: -1,
		})
		require.NoError(t, err)
		require.False(t, resp.Accepted)
		assert.Equal(t, run.ErrCodeInvalidInput, resp.ErrorCode)

		empty, err := h.runActor.ResumeFailedNode(h.ctx, &run.ResumeFailedNodeReq{})
		require.NoError(t, err)
		require.False(t, empty.Accepted)
		assert.Equal(t, run.ErrCodeInvalidInput, empty.ErrorCode)
	})

	t.Run("unknown node returns not found", func(t *testing.T) {
		fake := newIssue157NibClient()
		h := startIssue157Run(t, "run-157-unknown", fake)

		resp, err := h.runActor.ResumeFailedNode(h.ctx, &run.ResumeFailedNodeReq{NodeAddr: "worker.nope"})
		require.NoError(t, err)
		require.False(t, resp.Accepted)
		assert.Equal(t, run.ErrCodeNotFound, resp.ErrorCode)
	})

	t.Run("manual paused run returns conflict", func(t *testing.T) {
		fake := newIssue157NibClient()
		h := startIssue157Run(t, "run-157-paused", fake)
		_, err := h.runActor.PauseRun(h.ctx, &run.PauseRunReq{Reason: "operator"})
		require.NoError(t, err)
		node := qcNodeSummary(t, h, "worker.w1")
		fake.markTerminal(node.TaskID, model.TaskStatusFailed)
		_, _ = h.runActor.OnNodeEvent(h.ctx, &run.NodeEventNotification{
			RunID: h.runID, NodeAddr: "worker.w1", Epoch: node.CurrentEpoch, Status: run.StatusFailed,
			ErrorMessage: "failed while paused",
		})

		resp, resumeErr := h.runActor.ResumeFailedNode(h.ctx, &run.ResumeFailedNodeReq{NodeAddr: "worker.w1"})
		require.NoError(t, resumeErr)
		if resp.Accepted {
			t.Fatalf("manual paused run must reject resume: %+v", resp)
		}
		assert.Equal(t, run.ErrCodeConflict, resp.ErrorCode)
	})
}

func TestIssue157ResumeFailedNodeLifecycleMarkerAndHistoryFallback(t *testing.T) {
	t.Run("lifecycle marker only returns NO_CHECKPOINT", func(t *testing.T) {
		fake := newIssue157NibClient()
		h := startIssue157Run(t, "run-157-marker-only", fake)
		failed := failIssue157Node(t, h, fake, "worker.w1", "failed after pause marker")
		markerKey := "runs/" + h.runID + "/checkpoints/worker.w1/seq-000007-marker.json"
		markerDigest, markerKey := putIssue157RawBlob(t, h, markerKey,
			[]byte(`{"kind":"sofa.worker.pause","status":"complete"}`))
		fake.setCheckpoint(failed.TaskID, issue157Checkpoint{
			seq: 7, digest: markerDigest, blobKey: markerKey,
		})

		resp, err := h.runActor.ResumeFailedNode(h.ctx, &run.ResumeFailedNodeReq{NodeAddr: "worker.w1"})
		require.NoError(t, err)
		require.False(t, resp.Accepted)
		assert.Equal(t, run.ErrCodeNoCheckpoint, resp.ErrorCode)
		assert.Contains(t, resp.ErrorMessage, "lifecycle marker")
	})

	t.Run("history falls back to latest completed checkpoint", func(t *testing.T) {
		fake := newIssue157NibClient()
		h := startIssue157Run(t, "run-157-marker-history", fake)
		failed := failIssue157Node(t, h, fake, "worker.w1", "failed after pause marker")
		markerKey := "runs/" + h.runID + "/checkpoints/worker.w1/seq-000007-marker.json"
		markerDigest, markerKey := putIssue157RawBlob(t, h, markerKey,
			[]byte(`{"kind":"sofa.worker.pause","status":"complete"}`))
		completedKey := "runs/" + h.runID + "/checkpoints/worker.w1/seq-000006.json"
		completedDigest, completedKey := putIssue157Checkpoint(t, h, completedKey, 6)
		fake.setCheckpoint(failed.TaskID, issue157Checkpoint{
			seq: 7, digest: markerDigest, blobKey: markerKey,
		})
		fake.setCheckpointHistory(failed.TaskID,
			task.CheckpointRef{Seq: 7, BlobKey: markerKey, OutcomeDigest: markerDigest},
			task.CheckpointRef{Seq: 6, BlobKey: completedKey, OutcomeDigest: completedDigest},
		)

		resp, err := h.runActor.ResumeFailedNode(h.ctx, &run.ResumeFailedNodeReq{NodeAddr: "worker.w1"})
		require.NoError(t, err)
		require.True(t, resp.Accepted, "resume rejected: %s", resp.ErrorMessage)
		assert.Equal(t, completedKey, resp.CheckpointRef)
		payload, err := runner.DecodeSofaWorkerTaskPayload(fake.submissions()[len(fake.submissions())-1].Payload)
		require.NoError(t, err)
		assert.Equal(t, uint64(6), payload.ResumeCheckpointSeq)
		assert.Equal(t, completedDigest, payload.ResumeCheckpointDigest)
		assert.Equal(t, completedKey, payload.ResumeCheckpointBlobKey)
	})
}

func TestIssue157ResumeFailedNodeQCBudgetAfterUpgrade(t *testing.T) {
	fake := newIssue157NibClient()
	plan := strings.Replace(issue157ThreeWorkerPlan, "max_qc_rounds = 4", "max_qc_rounds = 8", 1)
	h := startIssue157RunWithPlan(t, "run-157-upgrade-budget", fake, plan)
	failed := failIssue157Node(t, h, fake, "worker.w1", "failed before upgrade")
	// Simulate a pre-upgrade persisted node state that lacks the WorkerMaxQCRounds cache.
	patchPersistedRunState(t, h.runSM, func(state map[string]any) {
		rec := persistedNodeRecord(t, state, "worker.w1")
		delete(rec, "worker_max_qc_rounds")
	})
	blobKey := "runs/" + h.runID + "/checkpoints/worker.w1/seq-000006.json"
	digest, key := putIssue157Checkpoint(t, h, blobKey, 6)
	fake.setCheckpoint(failed.TaskID, issue157Checkpoint{seq: 6, digest: digest, blobKey: key})

	resp, err := h.runActor.ResumeFailedNode(h.ctx, &run.ResumeFailedNodeReq{NodeAddr: "worker.w1"})
	require.NoError(t, err)
	require.True(t, resp.Accepted, "resume rejected: %s", resp.ErrorMessage)
	assert.Equal(t, 8, resp.QCRoundBudget,
		"pre-upgrade cached round budget absent must resolve configured max_qc_rounds from task spec")
	payload, err := runner.DecodeSofaWorkerTaskPayload(fake.submissions()[len(fake.submissions())-1].Payload)
	require.NoError(t, err)
	assert.Equal(t, 8, payload.QCRoundBudget)
}

func TestIssue157ResumeFailedNodeTransientLookupError(t *testing.T) {
	fake := newIssue157NibClient()
	h := startIssue157Run(t, "run-157-transient", fake)
	failIssue157Node(t, h, fake, "worker.w1", "failed")
	fake.setGetTaskErr(errors.New("work plane timeout"))

	resp, err := h.runActor.ResumeFailedNode(h.ctx, &run.ResumeFailedNodeReq{NodeAddr: "worker.w1"})
	require.Error(t, err)
	assert.ErrorIs(t, err, run.ErrResumeLookupTransient)
	assert.Nil(t, resp)
	assert.Equal(t, run.StatusFailed, qcNodeSummary(t, h, "worker.w1").Status,
		"transient lookup failure must not mutate node state")

	_, clientErr := h.runClient.ResumeFailedNode(h.ctx, &run.ResumeFailedNodeReq{NodeAddr: "worker.w1"})
	require.Error(t, clientErr)
	assert.ErrorIs(t, clientErr, run.ErrResumeLookupTransient)
}

func TestIssue157ResumeFailedNodeInheritedCheckpointAndFullRerun(t *testing.T) {
	fake := newIssue157NibClient()
	h := startIssue157Run(t, "run-157-inherited", fake)
	failed := failIssue157Node(t, h, fake, "worker.w1", "first failure")
	blobKey := "runs/" + h.runID + "/checkpoints/worker.w1/seq-000006.json"
	digest, key := putIssue157Checkpoint(t, h, blobKey, 6)
	fake.setCheckpoint(failed.TaskID, issue157Checkpoint{seq: 6, digest: digest, blobKey: key})

	first, err := h.runActor.ResumeFailedNode(h.ctx, &run.ResumeFailedNodeReq{NodeAddr: "worker.w1"})
	require.NoError(t, err)
	require.True(t, first.Accepted, first.ErrorMessage)

	// Generation 2 fails before publishing any new checkpoint; the inherited checkpoint must remain usable.
	failIssue157Node(t, h, fake, "worker.w1", "second failure before checkpoint")
	second, err := h.runActor.ResumeFailedNode(h.ctx, &run.ResumeFailedNodeReq{NodeAddr: "worker.w1"})
	require.NoError(t, err)
	require.True(t, second.Accepted, "second resume rejected: %s", second.ErrorMessage)
	assert.Equal(t, key, second.CheckpointRef)
	assert.Equal(t, uint64(3), second.Generation)

	// A deliberate full rerun clears the inherited checkpoint lineage.
	failIssue157Node(t, h, fake, "worker.w1", "third failure before checkpoint")
	_, err = h.runActor.RerunNode(h.ctx, &run.RerunNodeReq{
		NodeAddr: "worker.w1", Reason: "discard saved work",
	})
	require.NoError(t, err)
	failIssue157Node(t, h, fake, "worker.w1", "post-rerun failure")
	third, err := h.runActor.ResumeFailedNode(h.ctx, &run.ResumeFailedNodeReq{NodeAddr: "worker.w1"})
	require.NoError(t, err)
	require.False(t, third.Accepted)
	assert.Equal(t, run.ErrCodeNoCheckpoint, third.ErrorCode,
		"full rerun must clear inherited checkpoint lineage")
}

func TestIssue157ResumeFailedNodeUndispatchedOverridesClearedByFullRerun(t *testing.T) {
	fake := newIssue157NibClient()
	h := startIssue157Run(t, "run-157-undispatched-rerun", fake)
	failIssue157Node(t, h, fake, "worker.w1", "failed")
	blobKey := "runs/" + h.runID + "/checkpoints/worker.w1/seq-000006.json"
	digest, key := putIssue157Checkpoint(t, h, blobKey, 6)
	fake.setCheckpoint(qcNodeSummary(t, h, "worker.w1").TaskID,
		issue157Checkpoint{seq: 6, digest: digest, blobKey: key})

	// Simulate an accepted resume whose dispatch is still queued behind module capacity.
	patchPersistedRunState(t, h.runSM, func(state map[string]any) {
		rec := persistedNodeRecord(t, state, "worker.w1")
		rec["status"] = string(run.StatusPending)
		rec["resume_generation"] = float64(2)
		rec["resume_checkpoint_seq"] = float64(6)
		rec["resume_checkpoint_digest"] = digest
		rec["resume_checkpoint_blob_key"] = key
		rec["resume_reset_qc_rounds"] = true
		rec["resume_qc_round_budget"] = float64(9)
		rec["resume_guidance"] = "stale guidance"
		rec["resume_guidance_id"] = "stale-guidance-id"
		rec["inherited_checkpoint_seq"] = float64(6)
		rec["inherited_checkpoint_digest"] = digest
		rec["inherited_checkpoint_blob_key"] = key
		rec["last_resume_generation"] = float64(2)
		rec["last_resume_guidance_id"] = "stale-guidance-id"
		rec["last_resume_guidance_message"] = "stale guidance"
	})
	before := len(fake.submissions())
	_, err := h.runActor.RerunNode(h.ctx, &run.RerunNodeReq{
		NodeAddr: "worker.w1", Reason: "full rerun instead of resume",
	})
	require.NoError(t, err)
	subs := fake.submissions()
	require.Greater(t, len(subs), before, "full rerun must dispatch a fresh generation")
	payload, err := runner.DecodeSofaWorkerTaskPayload(subs[len(subs)-1].Payload)
	require.NoError(t, err)
	assert.Zero(t, payload.ResumeCheckpointSeq)
	assert.Empty(t, payload.ResumeCheckpointDigest)
	assert.Empty(t, payload.ResumeGuidance)
	assert.Zero(t, payload.QCRoundBudget)
	assert.False(t, payload.ResetQCRounds)

	rec := persistedNodeRecord(t, loadPersistedRunStateMap(t, h.runSM), "worker.w1")
	assert.NotContains(t, rec, "resume_checkpoint_seq")
	assert.NotContains(t, rec, "resume_guidance")
	assert.NotContains(t, rec, "inherited_checkpoint_seq")
}

func TestIssue157ResumeFailedNodeDurableGuidanceIdentityAndBoardContext(t *testing.T) {
	fake := newIssue157NibClient()
	h := startIssue157Run(t, "run-157-guidance-context", fake)
	failed := failIssue157Node(t, h, fake, "worker.w1", "failed")
	blobKey := "runs/" + h.runID + "/checkpoints/worker.w1/seq-000006.json"
	digest, key := putIssue157Checkpoint(t, h, blobKey, 6)
	fake.setCheckpoint(failed.TaskID, issue157Checkpoint{seq: 6, digest: digest, blobKey: key})

	conversation := []session.ConversationEntry{{
		ID: "prior-entry-1", Kind: session.ConversationKindHumanMessage,
		Text: "keep the API stable", TimelineSeq: 4,
	}}
	req := &run.ResumeFailedNodeReq{
		NodeAddr:             "worker.w1",
		Message:              "continue with guidance",
		GuidanceID:           "guidance-stable-1",
		Source:               session.CallerSource{Kind: session.CallerKindMCP, ClientName: "client-a"},
		BoardConversation:    conversation,
		BoardNextTimelineSeq: 5,
	}
	resp, err := h.runActor.ResumeFailedNode(h.ctx, req)
	require.NoError(t, err)
	require.True(t, resp.Accepted, resp.ErrorMessage)
	assert.Equal(t, "guidance-stable-1", resp.GuidanceID)

	beforeRetry := len(fake.submissions())
	retry, err := h.runActor.ResumeFailedNode(h.ctx, req)
	require.NoError(t, err)
	require.True(t, retry.Accepted, retry.ErrorMessage)
	assert.Equal(t, "guidance-stable-1", retry.GuidanceID)
	assert.Equal(t, resp.Generation, retry.Generation)
	assert.Equal(t, beforeRetry, len(fake.submissions()),
		"idempotent retry must not dispatch a second generation")

	payload, err := runner.DecodeSofaWorkerTaskPayload(fake.submissions()[len(fake.submissions())-1].Payload)
	require.NoError(t, err)
	assert.Equal(t, "guidance-stable-1", payload.ResumeGuidanceID)
	assert.Equal(t, session.CallerKindMCP, payload.ResumeGuidanceSource.EffectiveKind())
	assert.Equal(t, "client-a", payload.ResumeGuidanceSource.ClientName)
	assert.Equal(t, conversation, payload.ResumeConversation)
	assert.Equal(t, uint64(5), payload.ResumeNextTimelineSeq)
}

func TestIssue157ResumeUsesDecodedRecordOrdinalOverNibWatermark(t *testing.T) {
	fake := newIssue157NibClient()
	h := startIssue157Run(t, "run-157-record-ordinal", fake)
	w1 := qcNodeSummary(t, h, "worker.w1")
	w2 := qcNodeSummary(t, h, "worker.w2")
	_, err := h.runActor.OnNodeEvent(h.ctx, &run.NodeEventNotification{
		RunID: h.runID, NodeAddr: "worker.w2", Epoch: w2.CurrentEpoch, Status: run.StatusSucceeded,
	})
	require.NoError(t, err)
	failIssue157Node(t, h, fake, "worker.w1", "failed after resumed checkpoint")
	const blobKey = "runs/run-157-record-ordinal/checkpoints/worker.w1/seq-000002.json"
	digest, key := putIssue157Checkpoint(t, h, blobKey, 2)
	fake.setCheckpoint(w1.TaskID, issue157Checkpoint{seq: 1, digest: digest, blobKey: key})
	resp, err := h.runActor.ResumeFailedNode(h.ctx, &run.ResumeFailedNodeReq{
		NodeAddr: "worker.w1", Message: "continue",
	})
	require.NoError(t, err)
	require.True(t, resp.Accepted, resp.ErrorMessage)
	subs := fake.submissions()
	require.NotEmpty(t, subs)
	payload, err := runner.DecodeSofaWorkerTaskPayload(subs[len(subs)-1].Payload)
	require.NoError(t, err)
	assert.Equal(t, uint64(2), payload.ResumeCheckpointSeq,
		"resume must use the decoded record ordinal, not the per-generation nib watermark")
}
