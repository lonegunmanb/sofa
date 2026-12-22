package task_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gentask "github.com/lonegunmanb/sofa/nib/actor/gen/task"
	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/model"
)

// TestTaskActor_GlobalEstopFencesLateCheckpointAndCompletion drives the real
// TaskActor through an E-Stop pause that commits the durable stop generation
// while the active attempt tuple is still live (rejected control version), then
// sends late Checkpoint/CompleteTask writes with that exact tuple. The
// authoritative write boundary must reject both writes and keep the task
// recoverable through Pause/ConfirmRelease/Resume.
func TestTaskActor_GlobalEstopFencesLateCheckpointAndCompletion(t *testing.T) {
	ctx := context.Background()
	sm := actorrt.NewMemStateManager()
	sink := &logSink{}
	releaser := &closedClaimsReleaser{}
	a := newTaskActorWithReleaser(t, sm, recordingScheduler{sink: sink}, releaser)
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

	firstCkpt, err := a.Checkpoint(ctx, &tasktypes.CheckpointReq{
		TaskID: spec.TaskID, Generation: 1, Attempt: 1, LeaseID: "lease-1",
		CheckpointSeq: 1, SavedAt: testNow,
	})
	require.NoError(t, err)
	require.True(t, firstCkpt.Accepted)

	// A rejected stale pause still commits the authoritative E-Stop fence while
	// the original (Generation, Attempt, LeaseID) tuple stays live.
	stalePause, err := a.PauseTask(ctx, &tasktypes.PauseTaskReq{
		TaskID: spec.TaskID, Generation: 1, ControlVersion: 0,
		EstopGeneration: 5, Reason: "operator estop",
	})
	require.NoError(t, err)
	require.False(t, stalePause.Accepted)

	lateCkpt, err := a.Checkpoint(ctx, &tasktypes.CheckpointReq{
		TaskID: spec.TaskID, Generation: 1, Attempt: 1, LeaseID: "lease-1",
		CheckpointSeq: 2, SavedAt: testNow,
	})
	require.NoError(t, err)
	assert.False(t, lateCkpt.Accepted)
	assert.Contains(t, lateCkpt.Reason, "emergency stop")

	lateComplete, err := a.CompleteTask(ctx, &tasktypes.CompleteTaskReq{
		TaskID: spec.TaskID, Generation: 1, Attempt: 1, LeaseID: "lease-1",
		Status: model.TaskStatusSucceeded, OutcomeDigest: "sha-late", FinishedAt: testNow,
	})
	require.NoError(t, err)
	assert.False(t, lateComplete.Accepted)
	assert.False(t, lateComplete.Pinned)
	assert.Contains(t, lateComplete.Reason, "emergency stop")

	env, err := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
	require.NoError(t, err)
	assert.Equal(t, uint64(1), env.Control.CheckpointSeq)
	assert.Nil(t, env.Domain.Terminal)
	assert.Equal(t, model.TaskStatusRunning, env.Domain.Task.Status)
	assert.Equal(t, uint64(5), env.Domain.Task.EstopGeneration)

	// The stop remains recoverable: a fenced Pause retires the lease, then
	// Resume clears the stop generation and requeues the task.
	pauseResp, err := a.PauseTask(ctx, &tasktypes.PauseTaskReq{
		TaskID: spec.TaskID, Generation: 1, ControlVersion: 1,
		EstopGeneration: 5, Reason: "operator estop",
	})
	require.NoError(t, err)
	require.True(t, pauseResp.Accepted)
	assert.Equal(t, model.TaskStatusPausing, pauseResp.Status)

	require.Eventually(t, func() bool {
		env, lErr := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
		return lErr == nil && env.Domain.Task != nil && env.Domain.Task.Status == model.TaskStatusPaused
	}, 2*time.Second, 10*time.Millisecond)
	assert.True(t, releaser.closedKeys()["task|g1|a1|c1"])

	resumeResp, err := a.ResumeTask(ctx, &tasktypes.ResumeTaskReq{
		TaskID: spec.TaskID, Generation: 1, ControlVersion: 2, ResumedAt: testNow,
	})
	require.NoError(t, err)
	require.True(t, resumeResp.Accepted)
	assert.Equal(t, model.TaskStatusQueued, resumeResp.Status)

	env, err = actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
	require.NoError(t, err)
	assert.Equal(t, uint64(0), env.Domain.Task.EstopGeneration)
}
