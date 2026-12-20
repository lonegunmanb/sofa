package domain

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
)

func queuedPendingClaimTask(t *testing.T, st *State, key string, now time.Time) *TaskRecord {
	t.Helper()
	verdict, resp := Submit(st, submitReqs(1), now)
	require.Equal(t, SubmitAccepted, verdict, "%+v", resp)
	rec := st.Task
	verdictPending, pendingResp := RecordPendingClaim(st, &tasktypes.RecordPendingClaimReq{
		TaskID: rec.TaskID, Generation: 1, LeaseKey: key,
	}, now)
	require.Equal(t, RecordPendingClaimAccepted, verdictPending, "%+v", pendingResp)
	require.Equal(t, key, rec.PendingClaimKey)
	return rec
}

func TestRecordPendingClaimValidatesAndStoresKey(t *testing.T) {
	t.Parallel()
	now := testNow()
	st := NewState()
	verdict, resp := Submit(&st, submitReqs(1), now)
	require.Equal(t, SubmitAccepted, verdict, "%+v", resp)
	rec := st.Task
	const key = "run-1|g1|a0|c1"

	rejected := []*tasktypes.RecordPendingClaimReq{
		nil,
		{TaskID: "other", Generation: 1, LeaseKey: key},
		{TaskID: rec.TaskID, Generation: 2, LeaseKey: key},
		{TaskID: rec.TaskID, Generation: 1, LeaseKey: "  "},
	}
	for _, req := range rejected {
		v, r := RecordPendingClaim(&st, req, now)
		assert.Equal(t, RecordPendingClaimRejected, v)
		assert.False(t, r.Accepted)
	}

	pendingVerdict, pendingResp := RecordPendingClaim(&st, &tasktypes.RecordPendingClaimReq{
		TaskID: rec.TaskID, Generation: 1, LeaseKey: " " + key + " ",
	}, now)
	require.Equal(t, RecordPendingClaimAccepted, pendingVerdict, "%+v", pendingResp)
	require.True(t, pendingResp.Accepted)
	assert.Equal(t, key, st.Task.PendingClaimKey)

	st.Task.LeaseID, st.Task.LeaseKey = "lease-1", key
	pendingVerdict, pendingResp = RecordPendingClaim(&st, &tasktypes.RecordPendingClaimReq{
		TaskID: rec.TaskID, Generation: 1, LeaseKey: "run-1|g1|a0|c2",
	}, now)
	assert.Equal(t, RecordPendingClaimRejected, pendingVerdict, "%+v", pendingResp)
	assert.Equal(t, key, st.Task.PendingClaimKey, "an active lease must not be overwritten by a pending claim")

	st.Task.LeaseID, st.Task.LeaseKey = "", ""
	st.Task.Status = model.TaskStatusPaused
	pendingVerdict, _ = RecordPendingClaim(&st, &tasktypes.RecordPendingClaimReq{
		TaskID: rec.TaskID, Generation: 1, LeaseKey: "run-1|g1|a0|c2",
	}, now)
	assert.Equal(t, RecordPendingClaimRejected, pendingVerdict)
}

func TestPauseQueuedPendingClaimReleasesAndConvergesThroughPausing(t *testing.T) {
	t.Parallel()
	now := testNow()
	st := NewState()
	const key = "run-1|g1|a0|c1"
	rec := queuedPendingClaimTask(t, &st, key, now)
	rec.Status = model.TaskStatusClaiming

	verdict, resp := Pause(&st, &tasktypes.PauseTaskReq{
		TaskID: rec.TaskID, Generation: 1, ControlVersion: 1,
	}, now)
	require.Equal(t, PauseAccepted, verdict, "%+v", resp)
	assert.Equal(t, model.TaskStatusPausing, st.Task.Status)
	assert.Empty(t, st.Task.PendingClaimKey)
	require.Len(t, st.PendingReleases, 1)
	assert.Equal(t, key, st.PendingReleases[0].LeaseKey)
	assert.Empty(t, st.PendingReleases[0].LeaseID)

	confirm, _ := ConfirmRelease(&st, &tasktypes.ConfirmReleaseReq{
		TaskID: rec.TaskID, Generation: 1, LeaseKey: key, Closed: false,
	}, now)
	assert.Equal(t, ReleaseRejected, confirm)
	require.Len(t, st.PendingReleases, 1)

	confirm, confirmResp := ConfirmRelease(&st, &tasktypes.ConfirmReleaseReq{
		TaskID: rec.TaskID, Generation: 1, LeaseKey: key, Closed: true,
	}, now)
	require.Equal(t, ReleasePaused, confirm, "%+v", confirmResp)
	assert.Equal(t, model.TaskStatusPaused, st.Task.Status)
	assert.Empty(t, st.PendingReleases)
}

func TestAdversarialQueuedPendingClaimReleasePaths(t *testing.T) {
	t.Parallel()
	now := testNow()
	const key = "run-1|g1|a0|c1"

	t.Run("cancel enqueues pending claim release and stays terminal", func(t *testing.T) {
		t.Parallel()
		st := NewState()
		rec := queuedPendingClaimTask(t, &st, key, now)
		verdict, resp, err := Cancel(&st, &tasktypes.CancelTaskReq{
			TaskID: rec.TaskID, Generation: 1, ControlVersion: 1,
		}, now)
		require.NoError(t, err)
		require.Equal(t, CancelAccepted, verdict, "%+v", resp)
		assert.Equal(t, model.TaskStatusCanceled, st.Task.Status)
		assert.Empty(t, st.Task.PendingClaimKey)
		require.Len(t, st.PendingReleases, 1)
		assert.Equal(t, key, st.PendingReleases[0].LeaseKey)

		confirm, _ := ConfirmRelease(&st, &tasktypes.ConfirmReleaseReq{
			TaskID: rec.TaskID, Generation: 1, LeaseKey: key, Closed: true,
		}, now)
		assert.Equal(t, ReleaseCleared, confirm)
		assert.Equal(t, model.TaskStatusCanceled, st.Task.Status)
		assert.Empty(t, st.PendingReleases)
	})

	t.Run("wait-human enqueues pending claim release and clears the key", func(t *testing.T) {
		t.Parallel()
		st := NewState()
		rec := queuedPendingClaimTask(t, &st, key, now)
		verdict, resp := WaitHuman(&st, &tasktypes.WaitHumanReq{
			TaskID: rec.TaskID, Generation: 1, DecisionID: "dec-1",
		}, now)
		require.Equal(t, WaitHumanAccepted, verdict, "%+v", resp)
		assert.Equal(t, model.TaskStatusWaitingHuman, st.Task.Status)
		assert.Empty(t, st.Task.PendingClaimKey)
		require.Len(t, st.PendingReleases, 1)
		assert.Equal(t, key, st.PendingReleases[0].LeaseKey)
	})

	t.Run("duplicate pending claim key releases converge without duplicates", func(t *testing.T) {
		t.Parallel()
		st := NewState()
		rec := queuedPendingClaimTask(t, &st, key, now)
		verdict, resp := RecordPendingClaim(&st, &tasktypes.RecordPendingClaimReq{
			TaskID: rec.TaskID, Generation: 1, LeaseKey: key,
		}, now)
		require.Equal(t, RecordPendingClaimAccepted, verdict, "%+v", resp)

		pauseVerdict, pauseResp := Pause(&st, &tasktypes.PauseTaskReq{
			TaskID: rec.TaskID, Generation: 1, ControlVersion: 1,
		}, now)
		require.Equal(t, PauseAccepted, pauseVerdict, "%+v", pauseResp)
		require.Len(t, st.PendingReleases, 1)
		assert.Equal(t, key, st.PendingReleases[0].LeaseKey)

		// A repeat pause while PAUSING must not duplicate the obligation or flip
		// the task to PAUSED before ClosedClaims confirms the release.
		repeatVerdict, _ := Pause(&st, &tasktypes.PauseTaskReq{
			TaskID: rec.TaskID, Generation: 1, ControlVersion: 2,
		}, now.Add(time.Second))
		assert.Equal(t, PausePaused, repeatVerdict)
		assert.Equal(t, model.TaskStatusPausing, st.Task.Status)
		require.Len(t, st.PendingReleases, 1)
	})

	t.Run("record pending claim rejected after pause does not recreate obligation", func(t *testing.T) {
		t.Parallel()
		st := NewState()
		rec := queuedPendingClaimTask(t, &st, key, now)
		verdict, _ := Pause(&st, &tasktypes.PauseTaskReq{
			TaskID: rec.TaskID, Generation: 1, ControlVersion: 1,
		}, now)
		require.Equal(t, PauseAccepted, verdict)
		confirm, _ := ConfirmRelease(&st, &tasktypes.ConfirmReleaseReq{
			TaskID: rec.TaskID, Generation: 1, LeaseKey: key, Closed: true,
		}, now)
		require.Equal(t, ReleasePaused, confirm)

		lateVerdict, lateResp := RecordPendingClaim(&st, &tasktypes.RecordPendingClaimReq{
			TaskID: rec.TaskID, Generation: 1, LeaseKey: "run-1|g1|a0|c2",
		}, now.Add(time.Second))
		assert.Equal(t, RecordPendingClaimRejected, lateVerdict, "%+v", lateResp)
		assert.Empty(t, st.Task.PendingClaimKey)
		assert.Empty(t, st.PendingReleases)
	})

	t.Run("pause with both active lease and pending claim releases both keys", func(t *testing.T) {
		t.Parallel()
		st := NewState()
		seedActiveTask(t, &st, 1)
		const pendingKey = "run-1|g1|a0|c9"
		st.Task.PendingClaimKey = pendingKey
		verdict, resp := Pause(&st, &tasktypes.PauseTaskReq{
			TaskID: st.Task.TaskID, Generation: 1, ControlVersion: 1,
		}, now)
		require.Equal(t, PauseAccepted, verdict, "%+v", resp)
		require.Len(t, st.PendingReleases, 2)
		assert.Equal(t, "lease-1", st.PendingReleases[0].LeaseID)
		assert.Equal(t, pendingKey, st.PendingReleases[1].LeaseKey)
	})
}
