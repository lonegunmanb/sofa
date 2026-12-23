package run

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/model"
)

func TestIssue162FoldNibPauseOutcomeClearsUnansweredDecisionOnly(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const runID = "run-issue162-fold"
	const unansweredCanon = "worker.unanswered"
	const answeredCanon = "worker.answered"

	sm := newProbeStateManager()
	sm.seed(t, runStateKey, persistedRunState{
		RunID:        runID,
		Status:       RunStatusPausing,
		ManualPaused: true,
		Nodes: map[string]*nodeStateRecord{
			unansweredCanon: {
				Address:           unansweredCanon,
				CanonicalAddress:  unansweredCanon,
				Kind:              "worker",
				Status:            StatusWaitingHuman,
				TaskID:            "task-unanswered",
				Generation:        1,
				ControlVersion:    1,
				PendingDecisionID: "card-unanswered",
				DecisionAnswered:  false,
			},
			answeredCanon: {
				Address:           answeredCanon,
				CanonicalAddress:  answeredCanon,
				Kind:              "worker",
				Status:            StatusWaitingHuman,
				TaskID:            "task-answered",
				Generation:        1,
				ControlVersion:    1,
				PendingDecisionID: "card-answered",
				DecisionAnswered:  true,
			},
		},
	})
	a := newProbeRunActor(t, runID, sm, RunOptions{})

	require.NoError(t, a.foldNibPauseOutcome(ctx, nibControlTarget{
		canon: unansweredCanon, taskID: "task-unanswered", generation: 1, controlVersion: 2,
	}, model.TaskStatusPaused, false))
	require.NoError(t, a.foldNibPauseOutcome(ctx, nibControlTarget{
		canon: answeredCanon, taskID: "task-answered", generation: 1, controlVersion: 2,
	}, model.TaskStatusPaused, false))

	cur, ok, err := a.loadStateLocked(ctx)
	require.NoError(t, err)
	require.True(t, ok)

	assert.Equal(t, StatusPaused, cur.Nodes[unansweredCanon].Status)
	assert.Empty(t, cur.Nodes[unansweredCanon].PendingDecisionID, "folding PAUSED must clear unanswered PendingDecisionID")

	assert.Equal(t, StatusPaused, cur.Nodes[answeredCanon].Status)
	assert.Equal(t, "card-answered", cur.Nodes[answeredCanon].PendingDecisionID, "folding PAUSED must preserve answered PendingDecisionID")
	assert.True(t, cur.Nodes[answeredCanon].DecisionAnswered)
}

func TestIssue162PausedUnansweredDecisionResumesCleanly(t *testing.T) {
	t.Parallel()

	t.Run("resumeNodeRecordWithMode clears stale unanswered PendingDecisionID on PAUSED", func(t *testing.T) {
		st := &persistedRunState{RunID: "run-issue162-rewind"}
		unanswered := &nodeStateRecord{
			Kind: "worker", Status: StatusPaused, TaskID: "task-1", Generation: 1,
			ControlVersion: 3, NibPaused: true,
			PendingDecisionID: "card-stale", DecisionAnswered: false,
		}
		resumeNodeRecordWithMode(st, "worker.w1", unanswered, false)
		assert.Equal(t, StatusPending, unanswered.Status)
		assert.Empty(t, unanswered.PendingDecisionID)

		answered := &nodeStateRecord{
			Kind: "worker", Status: StatusPaused, TaskID: "task-2", Generation: 1,
			ControlVersion: 3, NibPaused: true,
			PendingDecisionID: "card-answered", DecisionAnswered: true,
		}
		resumeNodeRecordWithMode(st, "worker.w2", answered, false)
		assert.Equal(t, StatusPending, answered.Status)
		assert.Equal(t, "card-answered", answered.PendingDecisionID)
		assert.True(t, answered.DecisionAnswered)
	})

	t.Run("nibResumeRequestForNode and reply check handle persisted stale PendingDecisionID on PENDING", func(t *testing.T) {
		stalePending := &nodeStateRecord{
			Kind: "worker", Status: StatusPending, TaskID: "task-stale", Generation: 1,
			ControlVersion: 3, NibPaused: true,
			PendingDecisionID: "card-stale", DecisionAnswered: false,
		}
		req, eligible := nibResumeRequestForNode(stalePending)
		require.True(t, eligible, "stale unanswered PendingDecisionID on PENDING must not deadlock resume")
		assert.False(t, req.RequireDecision)
		assert.Empty(t, req.DecisionID)
		assert.Equal(t, uint64(4), req.ControlVersion)

		stalePending.ControlVersion = req.ControlVersion
		stalePending.ResumeInFlight = true
		assert.True(t, nibResumeReplyStillApplies(stalePending, req))

		answeredPending := &nodeStateRecord{
			Kind: "worker", Status: StatusPending, TaskID: "task-ans", Generation: 1,
			ControlVersion: 3, NibPaused: true,
			PendingDecisionID: "card-ans", DecisionAnswered: true,
		}
		ansReq, ansEligible := nibResumeRequestForNode(answeredPending)
		require.True(t, ansEligible)
		assert.True(t, ansReq.RequireDecision)
		assert.Equal(t, "card-ans", ansReq.DecisionID)

		waitingUnanswered := &nodeStateRecord{
			Kind: "worker", Status: StatusWaitingHuman, TaskID: "task-wait", Generation: 1,
			ControlVersion:    3,
			PendingDecisionID: "card-wait", DecisionAnswered: false,
		}
		_, waitEligible := nibResumeRequestForNode(waitingUnanswered)
		assert.False(t, waitEligible, "WAITING_HUMAN without answer must still refuse resume")
	})
}
