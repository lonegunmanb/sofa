package task_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/model"
)

func TestBindLeaseAndWorkerDeadRequeueThroughGeneratedActor(t *testing.T) {
	ctx := context.Background()
	sm := actorrt.NewMemStateManager()
	releaser := &closedClaimsReleaser{}
	sink := &logSink{}
	a := newTaskActorWithReleaser(t, sm, recordingScheduler{sink: sink}, releaser)

	_, err := a.SubmitTask(ctx, submitReq(1))
	require.NoError(t, err)
	// CompleteTask requires a reminder, but BindLease/OnWorkerDead do not.
	bindResp, err := a.BindLease(ctx, &tasktypes.BindLeaseReq{
		TaskID: submitSpec(1).TaskID, Generation: 1, Attempt: 1,
		LeaseID: "lease-1", LeaseKey: "task|g1|a1|c1", ProcessID: "w1", AppID: "worker",
	})
	require.NoError(t, err)
	require.True(t, bindResp.Accepted)
	assert.Equal(t, uint64(1), bindResp.Attempt)

	got, err := a.GetTask(ctx, &tasktypes.GetTaskReq{TaskID: submitSpec(1).TaskID, Generation: 1})
	require.NoError(t, err)
	require.True(t, got.Found)
	assert.Equal(t, model.TaskStatusLaunching, got.Status)
	assert.Equal(t, "sofa.worker.v1", got.Spec.Executor)
	assert.Equal(t, "lease-1", got.LeaseID)

	deadResp, err := a.OnWorkerDead(ctx, &tasktypes.WorkerDeadReq{
		LeaseID: "lease-1", LeaseKey: "task|g1|a1|c1", ProcessID: "w1", Reason: "killed",
	})
	require.NoError(t, err)
	require.True(t, deadResp.Accepted)
	assert.True(t, deadResp.Requeued)

	// afterCommit delivered the release to the fake registry and converged the
	// task back to QUEUED with Attempt=2 and no active lease.
	got, err = a.GetTask(ctx, &tasktypes.GetTaskReq{TaskID: submitSpec(1).TaskID, Generation: 1})
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatusQueued, got.Status)
	assert.Equal(t, uint64(2), got.Attempt)
	assert.Empty(t, got.LeaseID)
	assert.True(t, releaser.closedKeys()["task|g1|a1|c1"])
}
