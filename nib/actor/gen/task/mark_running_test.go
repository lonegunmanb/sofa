package task_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gentask "github.com/lonegunmanb/sofa/nib/actor/gen/task"
	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/model"
)

func TestGeneratedActorMarkRunningTransitionsImmediatelyAndIdempotently(t *testing.T) {
	ctx := context.Background()
	sm := actorrt.NewMemStateManager()
	a := newTaskActor(t, sm, nil)
	_, err := a.SubmitTask(ctx, submitReq(1))
	require.NoError(t, err)
	bindResp, err := a.BindLease(ctx, &tasktypes.BindLeaseReq{
		TaskID: submitSpec(1).TaskID, Generation: 1, Attempt: 1,
		LeaseID: "lease-1", LeaseKey: "claim-1",
	})
	require.NoError(t, err)
	require.True(t, bindResp.Accepted)

	req := &tasktypes.MarkRunningReq{
		TaskID: submitSpec(1).TaskID, Generation: 1, Attempt: 1, LeaseID: "lease-1",
	}
	resp, err := a.MarkRunning(ctx, req)
	require.NoError(t, err)
	require.True(t, resp.Accepted)
	assert.False(t, resp.Duplicate)
	assert.Equal(t, model.TaskStatusRunning, resp.Status)

	env, err := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
	require.NoError(t, err)
	assert.Equal(t, "RUNNING", env.Control.Status)
	assert.True(t, env.Control.LeaseHeld)
	assert.Equal(t, model.TaskStatusRunning, env.Domain.Task.Status)

	resp, err = a.MarkRunning(ctx, req)
	require.NoError(t, err)
	require.True(t, resp.Accepted)
	assert.True(t, resp.Duplicate)

	stale := *req
	stale.LeaseID = "stale-lease"
	resp, err = a.MarkRunning(ctx, &stale)
	require.NoError(t, err)
	assert.False(t, resp.Accepted)
	got, err := a.GetTask(ctx, &tasktypes.GetTaskReq{TaskID: req.TaskID, Generation: 1})
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatusRunning, got.Status, "stale execution-start must not overwrite RUNNING")
}
