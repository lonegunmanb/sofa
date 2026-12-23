package domain

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
)

func TestIssue163NewHumanWaitClearsStaleDecisionAnswer(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		run  func(t *testing.T, st *State)
	}{
		{
			name: "wait_human",
			run: func(t *testing.T, st *State) {
				verdict, resp := WaitHuman(st, &tasktypes.WaitHumanReq{
					TaskID: "task-1", Generation: 1, DecisionID: "second",
				}, now)
				require.Equal(t, WaitHumanAccepted, verdict)
				require.True(t, resp.Accepted)
				assert.Equal(t, "second", st.Task.PendingDecisionID)
			},
		},
		{
			name: "wait_for_human",
			run: func(t *testing.T, st *State) {
				verdict, resp := WaitForHuman(st, &tasktypes.WaitForHumanReq{
					TaskID: "task-1", Generation: 1, Attempt: 2, LeaseID: "lease-1", ParkedAt: now,
				}, now)
				require.Equal(t, WaitHumanAccepted, verdict)
				require.True(t, resp.Accepted)
				assert.Empty(t, st.Task.PendingDecisionID)
			},
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			st := &State{Task: &TaskRecord{
				TaskID: "task-1", Generation: 1, Attempt: 2,
				Status: model.TaskStatusRunning, LeaseID: "lease-1",
				LeaseKey: "run-1/node.a/g1/a2", PendingDecisionID: "first",
				DecisionAnswer: json.RawMessage(`{"approved":true}`),
			}}
			tc.run(t, st)
			assert.Empty(t, st.Task.DecisionAnswer)
		})
	}
}

func TestIssue163RequiresDecisionIDForResume(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		status    model.TaskStatus
		pending   string
		answer    string
		wantGuard bool
	}{
		{name: "decision_answered_requires_id", status: model.TaskStatusDecisionAnswered, pending: "dec-1", wantGuard: true},
		{name: "decision_answered_without_pending_still_guards", status: model.TaskStatusDecisionAnswered, wantGuard: true},
		{name: "paused_unanswered_does_not_require_id", status: model.TaskStatusPaused, pending: "dec-1", wantGuard: false},
		{name: "waiting_human_unanswered_does_not_require_id", status: model.TaskStatusWaitingHuman, pending: "dec-1", wantGuard: false},
		{name: "pending_with_answer_requires_id", status: model.TaskStatusPaused, pending: "dec-1", answer: `{"approved":true}`, wantGuard: true},
		{name: "answer_without_pending_does_not_require_id", status: model.TaskStatusPaused, answer: `{"approved":true}`, wantGuard: false},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.wantGuard, RequiresDecisionIDForResume(tc.status, tc.pending, []byte(tc.answer)))
		})
	}
}
