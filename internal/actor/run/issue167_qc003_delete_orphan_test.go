package run

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
)

type qc003DeleteNibClient struct {
	NibTaskClient
	mu                  sync.Mutex
	cancelReqs          []task.CancelTaskReq
	failCancelRemaining int
	status              model.TaskStatus
	controlVersion      uint64
}

func (c *qc003DeleteNibClient) GetTask(context.Context, string, uint64) (*task.GetTaskResp, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return &task.GetTaskResp{
		Found:          true,
		Status:         c.status,
		ControlVersion: c.controlVersion,
	}, nil
}

func (c *qc003DeleteNibClient) CancelTask(_ context.Context, req task.CancelTaskReq) (*task.CancelTaskResp, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cancelReqs = append(c.cancelReqs, req)
	if c.failCancelRemaining > 0 {
		c.failCancelRemaining--
		return nil, errors.New("nib transport unavailable")
	}
	c.controlVersion = req.ControlVersion
	c.status = model.TaskStatusCanceled
	return &task.CancelTaskResp{Accepted: true, Status: model.TaskStatusCanceled}, nil
}

func (c *qc003DeleteNibClient) cancelRequests() []task.CancelTaskReq {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]task.CancelTaskReq(nil), c.cancelReqs...)
}

func (c *qc003DeleteNibClient) taskStatus() model.TaskStatus {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.status
}

func readPendingSupersededCancels(t *testing.T, sm *probeStateManager) []pendingSupersededNibCancel {
	t.Helper()
	var st persistedRunState
	require.NoError(t, sm.Get(context.Background(), runStateKey, &st))
	return append([]pendingSupersededNibCancel(nil), st.PendingSupersededNibCancels...)
}

// TestIssue167QC003_DeleteRetiresSupersededPausedTask locks in the delete half of QC-003: a run
// deleted before Reconcile drains a refresh obligation must still retire the superseded PAUSED
// nib identity, and a failed retirement must keep the obligation for the delete retry.
func TestIssue167QC003_DeleteRetiresSupersededPausedTask(t *testing.T) {
	t.Parallel()
	const runID = "run-qc003-delete-orphan"
	sm := newProbeStateManager()
	obligation := pendingSupersededNibCancel{
		NodeAddr:          "worker.docs",
		NibTaskID:         "task-old-gen3",
		NibGeneration:     3,
		NibControlVersion: 4,
	}
	sm.seed(t, runStateKey, persistedRunState{
		RunID:                       runID,
		Status:                      RunStatusPaused,
		PendingSupersededNibCancels: []pendingSupersededNibCancel{obligation},
	})
	client := &qc003DeleteNibClient{
		failCancelRemaining: 1,
		status:              model.TaskStatusPaused,
		controlVersion:      4,
	}
	actor := newProbeRunActor(t, runID, sm, RunOptions{NibBridge: NewNibTaskBridge(client, nil)})

	_, err := actor.DeleteRun(context.Background(), &DeleteRunReq{})
	require.Error(t, err, "first delete must fail while the superseded task retirement fails")
	assert.Equal(t, model.TaskStatusPaused, client.taskStatus())
	require.Len(t, readPendingSupersededCancels(t, sm), 1, "failed retirement must keep the durable obligation")
	var st persistedRunState
	require.NoError(t, sm.Get(context.Background(), runStateKey, &st))
	assert.NotEqual(t, RunStatusDeleted, st.Status, "run must not be marked deleted while a paused task is orphaned")

	resp, err := actor.DeleteRun(context.Background(), &DeleteRunReq{})
	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.True(t, resp.Deleted)
	assert.Equal(t, RunStatusDeleted, resp.Status)
	assert.Equal(t, model.TaskStatusCanceled, client.taskStatus(), "delete retry must retire the superseded paused task")
	assert.Empty(t, readPendingSupersededCancels(t, sm), "successful retirement must consume the obligation")

	cancelReqs := client.cancelRequests()
	require.Len(t, cancelReqs, 2, "one failed attempt plus one successful delete retry")
	for _, req := range cancelReqs {
		assert.Equal(t, obligation.NibTaskID, req.TaskID)
		assert.Equal(t, obligation.NibGeneration, req.Generation)
		assert.Equal(t, "delete_run", req.Reason)
	}
	assert.Equal(t, uint64(5), cancelReqs[0].ControlVersion, "cancel must fence on the current control version")
	assert.Equal(t, uint64(5), cancelReqs[1].ControlVersion)
}

// TestIssue167QC003_DeletingStatusKeepsObligationForDeleteCleanup ensures a reconcile pass that
// observes the intermediate DELETING state neither consumes nor drops the pending obligation.
func TestIssue167QC003_DeletingStatusKeepsObligationForDeleteCleanup(t *testing.T) {
	t.Parallel()
	const runID = "run-qc003-deleting-obligation"
	sm := newProbeStateManager()
	sm.seed(t, runStateKey, persistedRunState{
		RunID:  runID,
		Status: RunStatusDeleting,
		PendingSupersededNibCancels: []pendingSupersededNibCancel{{
			NodeAddr:          "worker.docs",
			NibTaskID:         "task-old-gen3",
			NibGeneration:     3,
			NibControlVersion: 4,
		}},
	})
	client := &qc003DeleteNibClient{status: model.TaskStatusPaused, controlVersion: 4}
	actor := newProbeRunActor(t, runID, sm, RunOptions{NibBridge: NewNibTaskBridge(client, nil)})

	action, gotRunID, status, has, err := actor.loadPendingSupersededNibCancel(context.Background())
	require.NoError(t, err)
	assert.False(t, has, "reconcile must not claim a delete-owned obligation")
	assert.Equal(t, RunStatusDeleting, status)
	assert.Equal(t, runID, gotRunID)
	assert.Zero(t, action)
	assert.Len(t, readPendingSupersededCancels(t, sm), 1, "DELETING must not drop the obligation")
	assert.Empty(t, client.cancelRequests(), "reconcile must leave cancellation to delete cleanup")
}
