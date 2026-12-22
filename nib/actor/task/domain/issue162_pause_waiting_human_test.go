package domain

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
)

func TestIssue162PauseWaitingHumanClearsUnansweredDecisionAndResumes(t *testing.T) {
	t.Run("WAITING_HUMAN paused then resumed without decision_id", func(t *testing.T) {
		st := NewState()
		seedActiveTask(t, &st, 1)
		st.Task.Status = model.TaskStatusWaitingHuman
		st.Task.LeaseID, st.Task.LeaseKey = "", ""
		st.Task.PendingDecisionID = "dec-unanswered"

		pv, presp := Pause(&st, &tasktypes.PauseTaskReq{
			TaskID: st.Task.TaskID, Generation: 1, ControlVersion: 1, Reason: "manual_pause",
		}, testNow())
		require.Equal(t, PauseAccepted, pv)
		require.True(t, presp.Accepted)
		assert.Equal(t, model.TaskStatusPaused, st.Task.Status)
		assert.Empty(t, st.Task.PendingDecisionID, "pause superseding unanswered wait must clear PendingDecisionID")
		assert.Empty(t, st.Task.DecisionAnswer)

		rv, rresp := Resume(&st, &tasktypes.ResumeTaskReq{
			TaskID: st.Task.TaskID, Generation: 1, ControlVersion: 2, DecisionID: "",
		}, testNow())
		require.Equal(t, ResumeAccepted, rv, "%+v", rresp)
		require.True(t, rresp.Accepted)
		assert.Equal(t, model.TaskStatusQueued, st.Task.Status)
		assert.Empty(t, st.Task.PendingDecisionID)
	})

	t.Run("PAUSING with WaitForHumanAfterRelease paused clears PendingDecisionID", func(t *testing.T) {
		st := NewState()
		seedActiveTask(t, &st, 1)
		wv, wresp := WaitForHuman(&st, &tasktypes.WaitForHumanReq{
			TaskID: st.Task.TaskID, Generation: st.Task.Generation, Attempt: st.Task.Attempt, LeaseID: st.Task.LeaseID,
		}, testNow())
		require.Equal(t, WaitHumanAccepted, wv, "%+v", wresp)
		whv, whresp := WaitHuman(&st, &tasktypes.WaitHumanReq{
			TaskID: st.Task.TaskID, Generation: 1, DecisionID: "dec-pausing",
		}, testNow())
		require.Equal(t, WaitHumanAccepted, whv, "%+v", whresp)
		require.Equal(t, "dec-pausing", st.Task.PendingDecisionID)

		pv, presp := Pause(&st, &tasktypes.PauseTaskReq{
			TaskID: st.Task.TaskID, Generation: 1, ControlVersion: 1, Reason: "manual_pause",
		}, testNow())
		require.Equal(t, PausePaused, pv)
		require.True(t, presp.Accepted)
		assert.Empty(t, st.Task.PendingDecisionID)
		assert.Empty(t, st.Task.DecisionAnswer)
	})

	t.Run("already-persisted PAUSED with unanswered PendingDecisionID recovers on resume", func(t *testing.T) {
		st := NewState()
		seedActiveTask(t, &st, 1)
		st.Task.Status = model.TaskStatusPaused
		st.Task.LeaseID, st.Task.LeaseKey = "", ""
		st.Task.ManualPaused = true
		st.Task.AppliedControlVersion = 3
		st.Task.PendingDecisionID = "dec-legacy-stuck"
		st.Task.DecisionAnswer = nil

		rv, rresp := Resume(&st, &tasktypes.ResumeTaskReq{
			TaskID: st.Task.TaskID, Generation: 1, ControlVersion: 4, DecisionID: "",
		}, testNow())
		require.Equal(t, ResumeAccepted, rv, "%+v", rresp)
		require.True(t, rresp.Accepted)
		assert.Equal(t, model.TaskStatusQueued, st.Task.Status)
		assert.Empty(t, st.Task.PendingDecisionID)
	})

	t.Run("PAUSED with answered PendingDecisionID still enforces decision_id fence", func(t *testing.T) {
		st := NewState()
		seedActiveTask(t, &st, 1)
		st.Task.Status = model.TaskStatusPaused
		st.Task.LeaseID, st.Task.LeaseKey = "", ""
		st.Task.AppliedControlVersion = 3
		st.Task.PendingDecisionID = "dec-answered"
		st.Task.DecisionAnswer = []byte(`"approve"`)

		for _, badID := range []string{"", "wrong"} {
			rv, rresp := Resume(&st, &tasktypes.ResumeTaskReq{
				TaskID: st.Task.TaskID, Generation: 1, ControlVersion: 4, DecisionID: badID,
			}, testNow())
			assert.Equal(t, ResumeRejected, rv, "decision_id %q must be rejected", badID)
			assert.False(t, rresp.Accepted)
			assert.Equal(t, model.TaskStatusPaused, st.Task.Status)
		}

		rv, rresp := Resume(&st, &tasktypes.ResumeTaskReq{
			TaskID: st.Task.TaskID, Generation: 1, ControlVersion: 4, DecisionID: "dec-answered",
		}, testNow())
		require.Equal(t, ResumeAccepted, rv, "%+v", rresp)
		require.True(t, rresp.Accepted)
		assert.Equal(t, model.TaskStatusQueued, st.Task.Status)
		assert.Equal(t, `"approve"`, string(st.Task.DecisionAnswer), "resume must retain DecisionAnswer for dispatcher handoff")
	})
}
