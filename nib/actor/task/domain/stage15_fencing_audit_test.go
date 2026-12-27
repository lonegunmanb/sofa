package domain

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
)

func TestStage15Domain_PauseOverridesWorkerDeadPausingAndReplayConverges(t *testing.T) {
	now := testNow()
	var st State
	req := submitReqs(1)
	verdict, resp := Submit(&st, req, now)
	require.Equal(t, SubmitAccepted, verdict, "%+v", resp)
	bindVerdict, bindResp := BindLease(&st, &tasktypes.BindLeaseReq{
		TaskID: req.Spec.TaskID, Generation: 1, LeaseID: "lease-1", LeaseKey: "key-1", ProcessID: "proc-1",
	}, now)
	require.Equal(t, BindAccepted, bindVerdict, "%+v", bindResp)
	st.Task.AppliedControlVersion = 1

	deadVerdict, deadResp, _ := WorkerDead(&st, &tasktypes.WorkerDeadReq{
		LeaseID: "lease-1", LeaseKey: "key-1", ProcessID: "proc-1",
	}, now)
	require.Equal(t, WorkerDeadRequeued, deadVerdict, "%+v", deadResp)
	require.Equal(t, model.TaskStatusPausing, st.Task.Status)
	require.True(t, st.Task.RequeueAfterRelease)
	require.Len(t, st.PendingReleases, 1)

	pauseVerdict, pauseResp := Pause(&st, &tasktypes.PauseTaskReq{
		TaskID: req.Spec.TaskID, Generation: 1, ControlVersion: 2,
	}, now)
	require.Equal(t, PausePaused, pauseVerdict, "%+v", pauseResp)
	assert.Equal(t, uint64(2), st.Task.AppliedControlVersion)
	assert.False(t, st.Task.RequeueAfterRelease)
	assert.True(t, st.Task.ManualPaused)
	assert.Equal(t, model.TaskStatusPausing, st.Task.Status)

	// Simulate the last PendingRelease having been cleared without a status
	// convergence, then replay the same version: the replay must converge the
	// domain record to PAUSED so TaskCtrl stays in sync with the generated actor.
	st.PendingReleases = nil
	replayVerdict, replayResp := Pause(&st, &tasktypes.PauseTaskReq{
		TaskID: req.Spec.TaskID, Generation: 1, ControlVersion: 2,
	}, now)
	require.Equal(t, PausePaused, replayVerdict, "%+v", replayResp)
	assert.Equal(t, model.TaskStatusPaused, st.Task.Status)
	assert.Equal(t, model.TaskStatusPaused, replayResp.Status)
}

func TestStage15Domain_WorkerDeadMatchesExactProcessIDAndProjectReportsMismatchGen(t *testing.T) {
	now := testNow()
	var st State
	req := submitReqs(1)
	verdict, resp := Submit(&st, req, now)
	require.Equal(t, SubmitAccepted, verdict, "%+v", resp)
	bindVerdict, bindResp := BindLease(&st, &tasktypes.BindLeaseReq{
		TaskID: req.Spec.TaskID, Generation: 1, LeaseID: "lease-1", LeaseKey: "key-1", ProcessID: "proc-1",
	}, now)
	require.Equal(t, BindAccepted, bindVerdict, "%+v", bindResp)

	deadVerdict, deadResp, _ := WorkerDead(&st, &tasktypes.WorkerDeadReq{
		LeaseID: "lease-1", LeaseKey: "key-1", ProcessID: "proc-1",
	}, now)
	require.Equal(t, WorkerDeadRequeued, deadVerdict, "%+v", deadResp)

	var stGen State
	genReq := submitReqs(6)
	genVerdict, genResp := Submit(&stGen, genReq, now)
	require.Equal(t, SubmitAccepted, genVerdict, "%+v", genResp)
	assert.Equal(t, uint64(6), stGen.Task.Generation)

	projected := Project(stGen, tasktypes.GetTaskReq{TaskID: genReq.Spec.TaskID, Generation: 3})
	require.NotNil(t, projected)
	assert.False(t, projected.Found)
	assert.Equal(t, uint64(6), projected.Generation)
	assert.Equal(t, "NOT_FOUND", projected.Reason)
}

func TestStage15Domain_StalePauseRejectedDuringWorkerDeadAndWaitForHumanPausing(t *testing.T) {
	now := testNow()
	tests := []struct {
		name  string
		enter func(t *testing.T, st *State, taskID string)
	}{
		{
			name: "worker_dead_pausing",
			enter: func(t *testing.T, st *State, taskID string) {
				t.Helper()
				verdict, resp, _ := WorkerDead(st, &tasktypes.WorkerDeadReq{
					LeaseID: st.Task.LeaseID, LeaseKey: st.Task.LeaseKey, ProcessID: st.Task.ProcessID,
				}, now)
				require.Equal(t, WorkerDeadRequeued, verdict, "%+v", resp)
				assert.True(t, st.Task.RequeueAfterRelease)
			},
		},
		{
			name: "wait_for_human_pausing",
			enter: func(t *testing.T, st *State, taskID string) {
				t.Helper()
				verdict, resp := WaitForHuman(st, &tasktypes.WaitForHumanReq{
					TaskID: taskID, Generation: 1, Attempt: st.Task.Attempt,
					LeaseID: st.Task.LeaseID, Reason: "human", ParkedAt: now,
				}, now)
				require.Equal(t, WaitHumanAccepted, verdict, "%+v", resp)
				assert.True(t, st.Task.WaitForHumanAfterRelease)
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			st := NewState()
			rec := seedActiveTask(t, &st, 1)
			rec.ProcessID = "proc-1"
			rec.AppliedControlVersion = 3
			tc.enter(t, &st, rec.TaskID)
			require.Equal(t, model.TaskStatusPausing, rec.Status)
			require.False(t, rec.ManualPaused)

			for _, version := range []uint64{2, 3} {
				verdict, resp := Pause(&st, &tasktypes.PauseTaskReq{
					TaskID: rec.TaskID, Generation: 1, ControlVersion: version,
				}, now)
				assert.Equal(t, PauseRejected, verdict, "version=%d resp=%+v", version, resp)
				assert.False(t, resp.Accepted)
				assert.Equal(t, uint64(3), rec.AppliedControlVersion)
				assert.False(t, rec.ManualPaused)
				if tc.name == "worker_dead_pausing" {
					assert.True(t, rec.RequeueAfterRelease)
					assert.False(t, rec.WaitForHumanAfterRelease)
				} else {
					assert.False(t, rec.RequeueAfterRelease)
					assert.True(t, rec.WaitForHumanAfterRelease)
				}
			}
		})
	}
}

func TestStage15Domain_StalePauseRejectedWhileAlreadyPaused(t *testing.T) {
	now := testNow()
	var st State
	req := submitReqs(1)
	verdict, resp := Submit(&st, req, now)
	require.Equal(t, SubmitAccepted, verdict, "%+v", resp)

	pauseVerdict, pauseResp := Pause(&st, &tasktypes.PauseTaskReq{
		TaskID: req.Spec.TaskID, Generation: 1, ControlVersion: 4,
	}, now)
	require.Equal(t, PauseAccepted, pauseVerdict, "%+v", pauseResp)
	require.Equal(t, model.TaskStatusPaused, st.Task.Status)
	require.Equal(t, uint64(4), st.Task.AppliedControlVersion)

	staleVerdict, staleResp := Pause(&st, &tasktypes.PauseTaskReq{
		TaskID: req.Spec.TaskID, Generation: 1, ControlVersion: 3,
	}, now)
	assert.Equal(t, PauseRejected, staleVerdict, "%+v", staleResp)
	assert.Equal(t, uint64(4), st.Task.AppliedControlVersion)

	replayVerdict, replayResp := Pause(&st, &tasktypes.PauseTaskReq{
		TaskID: req.Spec.TaskID, Generation: 1, ControlVersion: 4,
	}, now)
	assert.Equal(t, PausePaused, replayVerdict, "%+v", replayResp)
	assert.Equal(t, uint64(4), st.Task.AppliedControlVersion)

	advanceVerdict, advanceResp := Pause(&st, &tasktypes.PauseTaskReq{
		TaskID: req.Spec.TaskID, Generation: 1, ControlVersion: 5,
	}, now)
	assert.Equal(t, PausePaused, advanceVerdict, "%+v", advanceResp)
	assert.Equal(t, uint64(5), st.Task.AppliedControlVersion)
}

func TestStage15Domain_CompleteRejectedFromWaitingOrQueuedStates(t *testing.T) {
	now := testNow()
	statuses := []model.TaskStatus{
		model.TaskStatusWaitingHuman,
		model.TaskStatusDecisionAnswered,
		model.TaskStatusQueued,
		model.TaskStatusClaiming,
	}
	for _, status := range statuses {
		t.Run(string(status), func(t *testing.T) {
			st := NewState()
			req := submitReqs(1)
			verdict, resp := Submit(&st, req, now)
			require.Equal(t, SubmitAccepted, verdict, "%+v", resp)
			st.Task.Status = status
			st.Task.Attempt = 1
			st.Task.LeaseID = "lease-1"
			st.Task.LeaseKey = "key-1"

			completeVerdict, completeResp, err := Complete(&st, &tasktypes.CompleteTaskReq{
				TaskID: req.Spec.TaskID, Generation: 1, Attempt: 1, LeaseID: "lease-1",
				Status: model.TaskStatusSucceeded, OutcomeDigest: "digest", FinishedAt: now,
			}, now)
			require.NoError(t, err)
			assert.Equal(t, CompleteRejected, completeVerdict, "%+v", completeResp)
			assert.False(t, completeResp.Accepted)
			assert.Nil(t, st.Terminal, "a rejected completion must not write a terminal receipt")
			assert.Empty(t, st.PendingReleases, "a rejected completion must not enqueue a release")
		})
	}
}

func TestStage15Domain_StaleAttemptZeroAttemptAndWrongTaskIDCompleteNotDuplicate(t *testing.T) {
	now := testNow()

	t.Run("stale_attempt_not_duplicate", func(t *testing.T) {
		st := NewState()
		rec := seedActiveTask(t, &st, 1)
		verdict, resp, err := Complete(&st, &tasktypes.CompleteTaskReq{
			TaskID: rec.TaskID, Generation: 1, Attempt: 2, LeaseID: "lease-1",
			Status: model.TaskStatusSucceeded, OutcomeDigest: "digest", FinishedAt: now,
		}, now)
		require.NoError(t, err)
		require.Equal(t, CompleteAccepted, verdict, "%+v", resp)

		staleVerdict, staleResp, err := Complete(&st, &tasktypes.CompleteTaskReq{
			TaskID: rec.TaskID, Generation: 1, Attempt: 1, LeaseID: "lease-1",
			Status: model.TaskStatusSucceeded, OutcomeDigest: "digest", FinishedAt: now,
		}, now)
		require.NoError(t, err)
		assert.Equal(t, CompleteStale, staleVerdict, "%+v", staleResp)
		assert.False(t, staleResp.Accepted)
	})

	t.Run("cancelled_queued_attempt_zero_not_duplicate", func(t *testing.T) {
		st := NewState()
		req := submitReqs(1)
		verdict, resp := Submit(&st, req, now)
		require.Equal(t, SubmitAccepted, verdict, "%+v", resp)
		cancelVerdict, cancelResp, err := Cancel(&st, &tasktypes.CancelTaskReq{
			TaskID: req.Spec.TaskID, Generation: 1, ControlVersion: 1,
		}, now)
		require.NoError(t, err)
		require.Equal(t, CancelAccepted, cancelVerdict, "%+v", cancelResp)
		require.Equal(t, uint64(0), st.Task.Attempt)
		require.Equal(t, model.TaskStatusCanceled, st.Task.Status)

		completeVerdict, completeResp, err := Complete(&st, &tasktypes.CompleteTaskReq{
			TaskID: req.Spec.TaskID, Generation: 1, Attempt: 0, LeaseID: "",
			Status: model.TaskStatusCanceled, OutcomeDigest: "", FinishedAt: now,
		}, now)
		require.NoError(t, err)
		assert.Equal(t, CompleteStale, completeVerdict, "%+v", completeResp)
		assert.False(t, completeResp.Accepted)
		assert.Equal(t, model.TaskStatusCanceled, st.Task.TerminalStatus)
		assert.Equal(t, model.TaskStatusCanceled, st.Terminal.Status)
	})

	t.Run("canceled_active_attempt_late_completion_not_duplicate", func(t *testing.T) {
		st := NewState()
		rec := seedActiveTask(t, &st, 1)
		require.Equal(t, uint64(2), st.Task.Attempt)
		cancelVerdict, cancelResp, err := Cancel(&st, &tasktypes.CancelTaskReq{
			TaskID: rec.TaskID, Generation: 1, ControlVersion: 1,
		}, now)
		require.NoError(t, err)
		require.Equal(t, CancelAccepted, cancelVerdict, "%+v", cancelResp)
		require.Equal(t, uint64(2), st.Task.Attempt, "cancellation keeps the active attempt number")
		require.True(t, st.Task.TerminalFromCancel)

		completeVerdict, completeResp, err := Complete(&st, &tasktypes.CompleteTaskReq{
			TaskID: rec.TaskID, Generation: 1, Attempt: 2, LeaseID: "lease-1",
			Status: model.TaskStatusCanceled, OutcomeDigest: "", FinishedAt: now,
		}, now)
		require.NoError(t, err)
		assert.Equal(t, CompleteStale, completeVerdict, "%+v", completeResp)
		assert.False(t, completeResp.Accepted)
		assert.False(t, completeResp.Pinned)
		assert.Equal(t, model.TaskStatusCanceled, st.Task.Status)
		assert.Equal(t, model.TaskStatusCanceled, st.Task.TerminalStatus)
		require.NotNil(t, st.Terminal)
		assert.Equal(t, model.TaskStatusCanceled, st.Terminal.Status)
	})

	t.Run("wrong_task_id_not_duplicate", func(t *testing.T) {
		st := NewState()
		rec := seedActiveTask(t, &st, 1)
		verdict, resp, err := Complete(&st, &tasktypes.CompleteTaskReq{
			TaskID: rec.TaskID, Generation: 1, Attempt: 2, LeaseID: "lease-1",
			Status: model.TaskStatusSucceeded, OutcomeDigest: "digest", FinishedAt: now,
		}, now)
		require.NoError(t, err)
		require.Equal(t, CompleteAccepted, verdict, "%+v", resp)

		wrongVerdict, wrongResp, err := Complete(&st, &tasktypes.CompleteTaskReq{
			TaskID: "other-task", Generation: 1, Attempt: 2, LeaseID: "lease-1",
			Status: model.TaskStatusSucceeded, OutcomeDigest: "digest", FinishedAt: now,
		}, now)
		require.NoError(t, err)
		assert.Equal(t, CompleteStale, wrongVerdict, "%+v", wrongResp)
		assert.False(t, wrongResp.Accepted)
	})
}

func TestStage15Domain_StaleStartExecutionCheckpointWaitForHumanZeroSideEffects(t *testing.T) {
	now := testNow()
	st := NewState()
	rec := seedActiveTask(t, &st, 1)
	rec.ProcessID = "proc-1"

	startVerdict, startResp := StartExecution(&st, &tasktypes.StartExecutionReq{
		TaskID: rec.TaskID, Generation: 1, Attempt: 1, LeaseID: "lease-1",
	}, now)
	assert.Equal(t, StartExecutionStale, startVerdict, "%+v", startResp)

	ckptVerdict, ckptResp := Checkpoint(&st, &tasktypes.CheckpointReq{
		TaskID: rec.TaskID, Generation: 1, Attempt: 1, LeaseID: "lease-1",
		CheckpointSeq: 1, OutcomeDigest: "digest", BlobKey: "k", SavedAt: now,
	}, now)
	assert.Equal(t, CheckpointStale, ckptVerdict, "%+v", ckptResp)

	waitVerdict, waitResp := WaitForHuman(&st, &tasktypes.WaitForHumanReq{
		TaskID: rec.TaskID, Generation: 1, Attempt: 1, LeaseID: "lease-1",
		Reason: "human", ParkedAt: now,
	}, now)
	assert.Equal(t, WaitHumanRejected, waitVerdict, "%+v", waitResp)

	completeVerdict, completeResp, err := Complete(&st, &tasktypes.CompleteTaskReq{
		TaskID: rec.TaskID, Generation: 1, Attempt: 1, LeaseID: "lease-1",
		Status: model.TaskStatusSucceeded, OutcomeDigest: "digest", FinishedAt: now,
	}, now)
	require.NoError(t, err)
	assert.Equal(t, CompleteStale, completeVerdict, "%+v", completeResp)

	assert.Equal(t, model.TaskStatusRunning, rec.Status)
	assert.Equal(t, uint64(2), rec.Attempt)
	assert.Equal(t, uint64(0), rec.CheckpointSeq)
	assert.Empty(t, rec.CheckpointHistory)
	assert.Empty(t, st.PendingReleases)
	assert.Nil(t, st.Terminal)
	assert.False(t, rec.ManualPaused)
	assert.False(t, rec.WaitForHumanAfterRelease)
	assert.Equal(t, uint64(0), rec.AppliedControlVersion)
	assert.Equal(t, "lease-1", rec.LeaseID)
}

func TestStage15Domain_ForgedProcessIDWorkerDeadIgnored(t *testing.T) {
	now := testNow()
	var st State
	req := submitReqs(1)
	verdict, resp := Submit(&st, req, now)
	require.Equal(t, SubmitAccepted, verdict, "%+v", resp)
	bindVerdict, bindResp := BindLease(&st, &tasktypes.BindLeaseReq{
		TaskID: req.Spec.TaskID, Generation: 1, LeaseID: "lease-1", LeaseKey: "key-1", ProcessID: "proc-real",
	}, now)
	require.Equal(t, BindAccepted, bindVerdict, "%+v", bindResp)
	require.Equal(t, model.TaskStatusLaunching, st.Task.Status)

	deadVerdict, deadResp, _ := WorkerDead(&st, &tasktypes.WorkerDeadReq{
		LeaseID: "lease-1", LeaseKey: "key-1", ProcessID: "proc-forged",
	}, now)
	assert.Equal(t, WorkerDeadIgnored, deadVerdict, "%+v", deadResp)
	assert.Equal(t, model.TaskStatusLaunching, st.Task.Status)
	assert.Empty(t, st.PendingReleases)
	assert.Equal(t, model.TaskStatusLaunching, st.Task.Status)
	assert.Equal(t, uint64(1), st.Task.Attempt)
}
