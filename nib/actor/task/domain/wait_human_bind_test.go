package domain

import (
	"testing"

	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/stretchr/testify/require"
)

func TestWaitHumanBindsDecisionIDAfterWaitForHuman(t *testing.T) {
	t.Parallel()

	t.Run("binds while pausing with WaitForHumanAfterRelease", func(t *testing.T) {
		t.Parallel()
		st := State{
			Task: &TaskRecord{
				TaskID:                   "task-1",
				Generation:               1,
				Attempt:                  1,
				Status:                   model.TaskStatusPausing,
				WaitForHumanAfterRelease: true,
			},
		}
		verdict, resp := WaitHuman(&st, &tasktypes.WaitHumanReq{
			TaskID:     "task-1",
			Generation: 1,
			DecisionID: "dec-w-1",
		}, testNow())
		require.Equal(t, WaitHumanAccepted, verdict)
		require.True(t, resp.Accepted)
		require.Equal(t, "dec-w-1", st.Task.PendingDecisionID)
		require.Equal(t, model.TaskStatusPausing, st.Task.Status)

		// Duplicate same decision is accepted as duplicate.
		dupVerdict, dupResp := WaitHuman(&st, &tasktypes.WaitHumanReq{
			TaskID:     "task-1",
			Generation: 1,
			DecisionID: "dec-w-1",
		}, testNow())
		require.Equal(t, WaitHumanDuplicate, dupVerdict)
		require.True(t, dupResp.Accepted)
		require.True(t, dupResp.Duplicate)

		// Different decision while bound is rejected.
		rejVerdict, _ := WaitHuman(&st, &tasktypes.WaitHumanReq{
			TaskID:     "task-1",
			Generation: 1,
			DecisionID: "dec-w-2",
		}, testNow())
		require.Equal(t, WaitHumanRejected, rejVerdict)
	})

	t.Run("binds after converging to WAITING_HUMAN with empty PendingDecisionID", func(t *testing.T) {
		t.Parallel()
		st := State{
			Task: &TaskRecord{
				TaskID:     "task-2",
				Generation: 1,
				Attempt:    1,
				Status:     model.TaskStatusWaitingHuman,
			},
		}
		verdict, resp := WaitHuman(&st, &tasktypes.WaitHumanReq{
			TaskID:     "task-2",
			Generation: 1,
			DecisionID: "dec-w-2",
		}, testNow())
		require.Equal(t, WaitHumanAccepted, verdict)
		require.True(t, resp.Accepted)
		require.Equal(t, "dec-w-2", st.Task.PendingDecisionID)
		require.Equal(t, model.TaskStatusWaitingHuman, st.Task.Status)
	})
}
