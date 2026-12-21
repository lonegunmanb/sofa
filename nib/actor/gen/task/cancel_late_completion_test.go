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

func TestCanceledActiveAttemptLateCompletionDoesNotRewriteTaskControl(t *testing.T) {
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
	startResp, err := a.StartExecution(ctx, &tasktypes.StartExecutionReq{
		TaskID: spec.TaskID, Generation: 1, Attempt: 1, LeaseID: "lease-1",
	})
	require.NoError(t, err)
	require.True(t, startResp.Accepted)

	cancelResp, err := a.CancelTask(ctx, &tasktypes.CancelTaskReq{
		TaskID: spec.TaskID, Generation: 1, ControlVersion: 1,
	})
	require.NoError(t, err)
	require.True(t, cancelResp.Accepted)
	require.Equal(t, model.TaskStatusCanceled, cancelResp.Status)
	afterCancel, err := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
	require.NoError(t, err)
	require.Equal(t, "CANCELED", afterCancel.Control.Status)

	completeResp, err := a.CompleteTask(ctx, &tasktypes.CompleteTaskReq{
		TaskID: spec.TaskID, Generation: 1, Attempt: 1, LeaseID: "lease-1",
		Status: model.TaskStatusCanceled, OutcomeDigest: "", FinishedAt: testNow,
	})
	require.NoError(t, err)
	assert.False(t, completeResp.Accepted)
	assert.False(t, completeResp.Pinned)

	env, err := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
	require.NoError(t, err)
	assert.Equal(t, "CANCELED", env.Control.Status,
		"a late in-flight completion must not rewrite the canceled terminal control state")
	assert.Equal(t, "CANCELED", env.Control.TerminalStatus)
	assert.Equal(t, afterCancel.Control.ArtifactPinned, env.Control.ArtifactPinned)
	assert.Equal(t, afterCancel.Control.LeaseHeld, env.Control.LeaseHeld)
	require.NotNil(t, env.Domain.Task)
	assert.Equal(t, model.TaskStatusCanceled, env.Domain.Task.Status)
	assert.Equal(t, model.TaskStatusCanceled, env.Domain.Task.TerminalStatus)
	assert.True(t, env.Domain.Task.TerminalFromCancel)
	require.NotNil(t, env.Domain.Terminal)
	assert.Equal(t, model.TaskStatusCanceled, env.Domain.Terminal.Status)
}

func TestCompletedTaskDuplicateWorkerCompletionRemainsIdempotent(t *testing.T) {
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
	_, err = a.StartExecution(ctx, &tasktypes.StartExecutionReq{
		TaskID: spec.TaskID, Generation: 1, Attempt: 1, LeaseID: "lease-1",
	})
	require.NoError(t, err)

	req := &tasktypes.CompleteTaskReq{
		TaskID: spec.TaskID, Generation: 1, Attempt: 1, LeaseID: "lease-1",
		Status: model.TaskStatusSucceeded, OutcomeDigest: "digest", FinishedAt: testNow,
	}
	first, err := a.CompleteTask(ctx, req)
	require.NoError(t, err)
	require.True(t, first.Accepted)

	duplicate, err := a.CompleteTask(ctx, req)
	require.NoError(t, err)
	assert.True(t, duplicate.Accepted)
	assert.True(t, duplicate.Terminal)

	env, err := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
	require.NoError(t, err)
	assert.Equal(t, "SUCCEEDED", env.Control.Status)
	assert.Equal(t, "SUCCEEDED", env.Control.TerminalStatus)
	require.NotNil(t, env.Domain.Terminal)
	assert.Equal(t, model.TaskStatusSucceeded, env.Domain.Terminal.Status)
}
