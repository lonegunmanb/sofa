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

func TestStartExecutionTransitionsGeneratedActorToRunningIdempotently(t *testing.T) {
	ctx := context.Background()
	sm := actorrt.NewMemStateManager()
	sink := &logSink{}
	a := newTaskActorWithReleaser(t, sm, recordingScheduler{sink: sink}, &closedClaimsReleaser{})
	spec := submitSpec(1)
	_, err := a.SubmitTask(ctx, submitReq(1))
	require.NoError(t, err)
	bindResp, err := a.BindLease(ctx, &tasktypes.BindLeaseReq{
		TaskID: spec.TaskID, Generation: 1, Attempt: 1,
		LeaseID: "lease-1", LeaseKey: "task|g1|a1|c1", ProcessID: "w1", AppID: "worker",
	})
	require.NoError(t, err)
	require.True(t, bindResp.Accepted)

	req := &tasktypes.StartExecutionReq{TaskID: spec.TaskID, Generation: 1, Attempt: 1, LeaseID: "lease-1"}
	first, err := a.StartExecution(ctx, req)
	require.NoError(t, err)
	require.True(t, first.Accepted)
	assert.Equal(t, model.TaskStatusRunning, first.Status)

	got, err := a.GetTask(ctx, &tasktypes.GetTaskReq{TaskID: spec.TaskID, Generation: 1})
	require.NoError(t, err)
	require.True(t, got.Found)
	assert.Equal(t, model.TaskStatusRunning, got.Status)

	duplicate, err := a.StartExecution(ctx, req)
	require.NoError(t, err)
	require.True(t, duplicate.Accepted)
	assert.Equal(t, model.TaskStatusRunning, duplicate.Status)

	got, err = a.GetTask(ctx, &tasktypes.GetTaskReq{TaskID: spec.TaskID, Generation: 1})
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatusRunning, got.Status)
}

func TestStartExecutionGeneratedActorRejectsStaleLeaseWithoutRegression(t *testing.T) {
	ctx := context.Background()
	sm := actorrt.NewMemStateManager()
	sink := &logSink{}
	a := newTaskActorWithReleaser(t, sm, recordingScheduler{sink: sink}, &closedClaimsReleaser{})
	spec := submitSpec(1)
	_, err := a.SubmitTask(ctx, submitReq(1))
	require.NoError(t, err)
	_, err = a.BindLease(ctx, &tasktypes.BindLeaseReq{
		TaskID: spec.TaskID, Generation: 1, Attempt: 1,
		LeaseID: "lease-1", LeaseKey: "task|g1|a1|c1", ProcessID: "w1", AppID: "worker",
	})
	require.NoError(t, err)

	stale, err := a.StartExecution(ctx, &tasktypes.StartExecutionReq{
		TaskID: spec.TaskID, Generation: 99, Attempt: 1, LeaseID: "lease-1",
	})
	require.NoError(t, err)
	require.False(t, stale.Accepted)

	got, err := a.GetTask(ctx, &tasktypes.GetTaskReq{TaskID: spec.TaskID, Generation: 1})
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatusLaunching, got.Status)
}
