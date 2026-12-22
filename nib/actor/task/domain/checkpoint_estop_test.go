package domain

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
)

// TestGlobalEstopFencesLateCheckpointAndCompletionWithLiveAttemptTuple proves
// the authoritative TaskActor domain records a durable E-Stop generation fence
// even when the cooperative pause transition does not converge immediately. A
// checkpoint or completion that still names the live (Generation, Attempt,
// LeaseID) tuple must be rejected once the stop generation is recorded, and a
// later resume must clear the fence.
func TestGlobalEstopFencesLateCheckpointAndCompletionWithLiveAttemptTuple(t *testing.T) {
	st := NewState()
	rec := seedActiveTask(t, &st, 1)

	before, resp := Checkpoint(&st, &tasktypes.CheckpointReq{
		TaskID: rec.TaskID, Generation: 1, Attempt: 2, LeaseID: "lease-1", CheckpointSeq: 1,
	}, testNow())
	require.Equal(t, CheckpointAccepted, before, "%+v", resp)
	require.Equal(t, uint64(1), rec.CheckpointSeq)

	// A stop transition that fails to advance the cooperative pause control
	// version still commits the durable E-Stop fence before validating pause.
	pauseVerdict, pauseResp := Pause(&st, &tasktypes.PauseTaskReq{
		TaskID: rec.TaskID, Generation: 1, ControlVersion: 0,
		EstopGeneration: 5, Reason: "operator estop",
	}, testNow())
	assert.Equal(t, PauseRejected, pauseVerdict, "%+v", pauseResp)
	require.Equal(t, uint64(5), rec.EstopGeneration)
	require.Equal(t, model.TaskStatusRunning, rec.Status)
	require.Equal(t, "lease-1", rec.LeaseID)

	ckptVerdict, ckptResp := Checkpoint(&st, &tasktypes.CheckpointReq{
		TaskID: rec.TaskID, Generation: 1, Attempt: 2, LeaseID: "lease-1", CheckpointSeq: 2,
	}, testNow())
	assert.Equal(t, CheckpointStale, ckptVerdict)
	assert.Contains(t, ckptResp.Reason, "emergency stop")
	assert.Equal(t, uint64(1), rec.CheckpointSeq)

	completeVerdict, completeResp, err := Complete(&st, &tasktypes.CompleteTaskReq{
		TaskID: rec.TaskID, Generation: 1, Attempt: 2, LeaseID: "lease-1",
		Status: model.TaskStatusSucceeded, OutcomeDigest: "sha-late", FinishedAt: testNow(),
	}, testNow())
	require.NoError(t, err)
	assert.Equal(t, CompleteStale, completeVerdict, "%+v", completeResp)
	assert.Contains(t, completeResp.Reason, "emergency stop")
	assert.Nil(t, st.Terminal)
	assert.Equal(t, model.TaskStatusRunning, rec.Status)

	// Converge the cooperative pause: release the lease obligation, then resume
	// to clear the E-Stop fence and re-queue the task.
	pauseVerdict, pauseResp = Pause(&st, &tasktypes.PauseTaskReq{
		TaskID: rec.TaskID, Generation: 1, ControlVersion: 1,
		EstopGeneration: 5, Reason: "operator estop",
	}, testNow())
	require.Equal(t, PauseAccepted, pauseVerdict, "%+v", pauseResp)
	require.Equal(t, model.TaskStatusPausing, rec.Status)
	require.Len(t, st.PendingReleases, 1)

	releaseVerdict, releaseResp := ConfirmRelease(&st, &tasktypes.ConfirmReleaseReq{
		TaskID: rec.TaskID, Generation: 1, LeaseID: "lease-1", LeaseKey: "run-1/node.a/g1/a2",
		Closed: true, ConfirmedAt: testNow(),
	}, testNow())
	require.Equal(t, ReleasePaused, releaseVerdict, "%+v", releaseResp)
	require.Equal(t, model.TaskStatusPaused, rec.Status)

	resumeVerdict, resumeResp := Resume(&st, &tasktypes.ResumeTaskReq{
		TaskID: rec.TaskID, Generation: 1, ControlVersion: 2, ResumedAt: testNow(),
	}, testNow())
	require.Equal(t, ResumeAccepted, resumeVerdict, "%+v", resumeResp)
	assert.Equal(t, uint64(0), rec.EstopGeneration)
	assert.Equal(t, model.TaskStatusQueued, rec.Status)
}
