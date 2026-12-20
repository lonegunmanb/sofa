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

func queuedTaskWithPendingClaim(t *testing.T, sm *actorrt.MemStateManager, releaser tasktypes.ClaimReleaser, key string) *gentask.TaskActor {
	t.Helper()
	ctx := context.Background()
	sink := &logSink{}
	a := newTaskActorWithReleaser(t, sm, recordingScheduler{sink: sink}, releaser)
	_, err := a.SubmitTask(ctx, submitReq(1))
	require.NoError(t, err)
	spec := submitSpec(1)
	resp, err := a.RecordPendingClaim(ctx, &tasktypes.RecordPendingClaimReq{
		TaskID: spec.TaskID, Generation: 1, LeaseKey: key,
	})
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.True(t, resp.Accepted)
	return a
}

func TestIssue137PauseQueuedPendingClaimReleasesExactKeyAndConverges(t *testing.T) {
	ctx := context.Background()
	sm := actorrt.NewMemStateManager()
	const key = "t1|g1|a0|c1"
	releaser := &closedClaimsReleaser{unconfirmed: 1}
	a := queuedTaskWithPendingClaim(t, sm, releaser, key)
	spec := submitSpec(1)

	env, err := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
	require.NoError(t, err)
	require.Equal(t, key, env.Domain.Task.PendingClaimKey)
	require.True(t, env.Control.ClaimPending)

	pauseResp, err := a.PauseTask(ctx, &tasktypes.PauseTaskReq{
		TaskID: spec.TaskID, Generation: 1, ControlVersion: 1,
	})
	require.NoError(t, err)
	require.NotNil(t, pauseResp)
	assert.True(t, pauseResp.Accepted)

	assert.Equal(t, []tasktypes.ReleaseClaimReq{{LeaseKey: key}}, releaser.snapshot(),
		"pausing a queued task must release the pending claim key without a lease id")
	env, err = actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatusPausing, env.Domain.Task.Status,
		"an unconfirmed release keeps the task in PAUSING")
	require.Len(t, env.Domain.PendingReleases, 1)
	assert.Equal(t, key, env.Domain.PendingReleases[0].LeaseKey)
	assert.Empty(t, env.Domain.Task.PendingClaimKey)
	assert.False(t, env.Control.ClaimPending)

	handled, err := a.DispatchReminder(ctx, tasktypes.RetryReminderName, []byte("{}"))
	require.NoError(t, err)
	require.True(t, handled)
	require.Len(t, releaser.snapshot(), 2)
	assert.True(t, releaser.closedKeys()[key])

	env, err = actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatusPaused, env.Domain.Task.Status)
	assert.Empty(t, env.Domain.PendingReleases)
	assert.False(t, env.Control.ClaimPending)
	assert.Empty(t, env.Control.PendingReleases)

	// Resuming after the confirmed release starts a fresh queued attempt; the
	// old pending claim key must never be requeued or released again.
	resumeResp, err := a.ResumeTask(ctx, &tasktypes.ResumeTaskReq{
		TaskID: spec.TaskID, Generation: 1, ControlVersion: 2, ResumedAt: testNow,
	})
	require.NoError(t, err)
	require.NotNil(t, resumeResp)
	require.True(t, resumeResp.Accepted)
	env, err = actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatusQueued, env.Domain.Task.Status)
	assert.Empty(t, env.Domain.Task.PendingClaimKey)
	assert.Empty(t, env.Domain.PendingReleases)
}

func TestIssue137CancelAndWaitHumanQueuedPendingClaimRelease(t *testing.T) {
	const key = "t1|g1|a0|c1"
	spec := submitSpec(1)

	t.Run("cancel releases pending claim and stays terminal", func(t *testing.T) {
		ctx := context.Background()
		sm := actorrt.NewMemStateManager()
		releaser := &closedClaimsReleaser{}
		a := queuedTaskWithPendingClaim(t, sm, releaser, key)

		resp, err := a.CancelTask(ctx, &tasktypes.CancelTaskReq{
			TaskID: spec.TaskID, Generation: 1, ControlVersion: 1,
		})
		require.NoError(t, err)
		require.True(t, resp.Accepted)
		assert.Equal(t, []tasktypes.ReleaseClaimReq{{LeaseKey: key}}, releaser.snapshot())
		assert.True(t, releaser.closedKeys()[key])

		env, err := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
		require.NoError(t, err)
		assert.Equal(t, model.TaskStatusCanceled, env.Domain.Task.Status)
		assert.Empty(t, env.Domain.Task.PendingClaimKey)
		assert.Empty(t, env.Domain.PendingReleases)
	})

	t.Run("wait-human releases pending claim", func(t *testing.T) {
		ctx := context.Background()
		sm := actorrt.NewMemStateManager()
		releaser := &closedClaimsReleaser{}
		a := queuedTaskWithPendingClaim(t, sm, releaser, key)

		resp, err := a.WaitHuman(ctx, &tasktypes.WaitHumanReq{
			TaskID: spec.TaskID, Generation: 1, DecisionID: "dec-1",
		})
		require.NoError(t, err)
		require.True(t, resp.Accepted)
		assert.Equal(t, []tasktypes.ReleaseClaimReq{{LeaseKey: key}}, releaser.snapshot())
		assert.True(t, releaser.closedKeys()[key])

		env, err := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
		require.NoError(t, err)
		assert.Equal(t, model.TaskStatusWaitingHuman, env.Domain.Task.Status)
		assert.Empty(t, env.Domain.Task.PendingClaimKey)
		assert.Empty(t, env.Domain.PendingReleases)
		assert.False(t, env.Control.ClaimPending)
	})

	t.Run("unconfirmed release keeps PAUSING obligation durable", func(t *testing.T) {
		ctx := context.Background()
		sm := actorrt.NewMemStateManager()
		releaser := &closedClaimsReleaser{unavailable: 1}
		a := queuedTaskWithPendingClaim(t, sm, releaser, key)

		resp, err := a.PauseTask(ctx, &tasktypes.PauseTaskReq{
			TaskID: spec.TaskID, Generation: 1, ControlVersion: 1,
		})
		require.NoError(t, err)
		require.True(t, resp.Accepted)
		require.Len(t, releaser.snapshot(), 1)

		env, err := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
		require.NoError(t, err)
		assert.Equal(t, model.TaskStatusPausing, env.Domain.Task.Status)
		require.Len(t, env.Domain.PendingReleases, 1)

		// A RecordPendingClaim racing after the pause must be rejected and must
		// not create a second release obligation for the newer key. Its
		// post-commit pass re-drives and confirms the original obligation.
		late, err := a.RecordPendingClaim(ctx, &tasktypes.RecordPendingClaimReq{
			TaskID: spec.TaskID, Generation: 1, LeaseKey: "t1|g1|a0|c2",
		})
		require.NoError(t, err)
		assert.False(t, late.Accepted)
		env, err = actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
		require.NoError(t, err)
		assert.Empty(t, env.Domain.PendingReleases)
		assert.Equal(t, model.TaskStatusPaused, env.Domain.Task.Status)
		attempts := releaser.snapshot()
		require.Len(t, attempts, 2)
		for _, attempt := range attempts {
			assert.Equal(t, key, attempt.LeaseKey, "only the original paused key may be released")
			assert.Empty(t, attempt.LeaseID)
		}
		assert.True(t, releaser.closedKeys()[key])
		assert.False(t, releaser.closedKeys()["t1|g1|a0|c2"])
	})
}
