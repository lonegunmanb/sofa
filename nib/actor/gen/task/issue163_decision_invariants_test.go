package task_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gentask "github.com/lonegunmanb/sofa/nib/actor/gen/task"
	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/actor/task/domain"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/model"
)

func TestIssue163_CheckInvariantsNegativeControls(t *testing.T) {
	t.Parallel()
	require.NoError(t, gentask.CheckInvariants(gentask.TaskCtrl{
		Status: "PAUSED", DecisionID: "none", TerminalStatus: "none",
	}))
	require.NoError(t, gentask.CheckInvariants(gentask.TaskCtrl{
		Status: "WAITING_HUMAN", DecisionID: "d1", TerminalStatus: "none",
	}))
	require.NoError(t, gentask.CheckInvariants(gentask.TaskCtrl{
		Status: "DECISION_ANSWERED", DecisionID: "d1", DecisionPresent: true, DecisionAnswered: true, TerminalStatus: "none",
	}))
	require.NoError(t, gentask.CheckInvariants(gentask.TaskCtrl{
		Status: "DECISION_ANSWERED", DecisionID: "none", DecisionPresent: true, DecisionAnswered: true, TerminalStatus: "none",
	}))
	cases := []struct {
		name string
		ctrl gentask.TaskCtrl
		want string
	}{
		{
			name: "paused_with_unanswered_decision_id",
			ctrl: gentask.TaskCtrl{Status: "PAUSED", DecisionID: "d1", DecisionAnswered: false, TerminalStatus: "none"},
			want: "Inv_PausedNoUnansweredDecision",
		},
		{
			name: "decision_answered_without_id",
			ctrl: gentask.TaskCtrl{Status: "DECISION_ANSWERED", DecisionID: "none", TerminalStatus: "none"},
			want: "Inv_DecisionAnsweredRequiresID",
		},
		{
			name: "decision_answered_without_flag",
			ctrl: gentask.TaskCtrl{Status: "DECISION_ANSWERED", DecisionID: "d1", DecisionAnswered: false, TerminalStatus: "none"},
			want: "Inv_DecisionAnsweredRequiresID",
		},
		{
			name: "decision_answered_without_presence",
			ctrl: gentask.TaskCtrl{Status: "DECISION_ANSWERED", DecisionID: "d1", DecisionAnswered: true, TerminalStatus: "none"},
			want: "Inv_DecisionAnsweredRequiresID",
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := gentask.CheckInvariants(tc.ctrl)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

func issue163Domain(status model.TaskStatus, pending, answer string) gentask.TaskDomain {
	dom := gentask.NewTaskDomain()
	rec := &domain.TaskRecord{Status: status, PendingDecisionID: pending}
	if answer != "" {
		rec.DecisionAnswer = json.RawMessage(answer)
	}
	dom.Task = rec
	return dom
}

func TestIssue163_VerifyDomainParityNegativeControls(t *testing.T) {
	t.Parallel()
	logic := gentask.NewTaskLogic()
	domWait := issue163Domain(model.TaskStatusWaitingHuman, "", "")
	domAnswered := issue163Domain(model.TaskStatusDecisionAnswered, "dec-1", `{"approved":true}`)
	domPaused := issue163Domain(model.TaskStatusPaused, "", "")
	require.NoError(t, logic.VerifyDomainParity(gentask.TaskCtrl{
		Status: "WAITING_HUMAN", DecisionID: "d1", TerminalStatus: "none", RequeueOnWorkerLoss: true,
	}, domWait))
	require.NoError(t, logic.VerifyDomainParity(gentask.TaskCtrl{
		Status: "DECISION_ANSWERED", DecisionID: "dec-1", DecisionPresent: true, DecisionAnswered: true, TerminalStatus: "none", RequeueOnWorkerLoss: true,
	}, domAnswered))
	require.NoError(t, logic.VerifyDomainParity(gentask.TaskCtrl{
		Status: "DECISION_ANSWERED", DecisionID: "none", DecisionPresent: true, DecisionAnswered: true, TerminalStatus: "none", RequeueOnWorkerLoss: true,
	}, issue163Domain(model.TaskStatusDecisionAnswered, "none", `{"approved":true}`)))
	require.NoError(t, logic.VerifyDomainParity(gentask.TaskCtrl{
		Status: "PAUSED", DecisionID: "none", TerminalStatus: "none", RequeueOnWorkerLoss: true,
	}, domPaused))
	require.NoError(t, logic.VerifyDomainParity(gentask.TaskCtrl{
		Status: "PAUSING", DecisionID: "d1", PendingReleases: []string{"l1"}, TerminalStatus: "none", RequeueOnWorkerLoss: true,
	}, issue163Domain(model.TaskStatusDecisionAnswered, "dec-1", `{"approved":true}`)))
	pausingWait := issue163Domain(model.TaskStatusPausing, "", "")
	pausingWait.Task.WaitForHumanAfterRelease = true
	require.NoError(t, logic.VerifyDomainParity(gentask.TaskCtrl{
		Status: "PAUSING", DecisionID: "d1", PendingReleases: []string{"l1"}, TerminalStatus: "none", RequeueOnWorkerLoss: true,
	}, pausingWait))
	require.NoError(t, logic.VerifyDomainParity(gentask.TaskCtrl{
		Status: "PAUSING", DecisionID: "none", PendingReleases: []string{"l1"}, TerminalStatus: "none", RequeueOnWorkerLoss: true,
	}, domPaused))

	cases := []struct {
		name string
		ctrl gentask.TaskCtrl
		dom  gentask.TaskDomain
	}{
		{
			name: "answered_flag_on_waiting_domain",
			ctrl: gentask.TaskCtrl{Status: "WAITING_HUMAN", DecisionID: "d1", DecisionAnswered: true, TerminalStatus: "none", RequeueOnWorkerLoss: true},
			dom:  domWait,
		},
		{
			name: "mismatched_answered_decision_id",
			ctrl: gentask.TaskCtrl{Status: "DECISION_ANSWERED", DecisionID: "dec-other", DecisionPresent: true, DecisionAnswered: true, TerminalStatus: "none", RequeueOnWorkerLoss: true},
			dom:  domAnswered,
		},
		{
			name: "answered_without_presence",
			ctrl: gentask.TaskCtrl{Status: "DECISION_ANSWERED", DecisionID: "dec-1", DecisionAnswered: true, TerminalStatus: "none", RequeueOnWorkerLoss: true},
			dom:  domAnswered,
		},
		{
			name: "paused_domain_with_bound_decision_overlay",
			ctrl: gentask.TaskCtrl{Status: "PAUSING", DecisionID: "dec-1", DecisionPresent: true, PendingReleases: []string{"l1"}, TerminalStatus: "none", RequeueOnWorkerLoss: true},
			dom:  domPaused,
		},
		{
			name: "paused_control_with_decision_id",
			ctrl: gentask.TaskCtrl{Status: "PAUSED", DecisionID: "d1", TerminalStatus: "none", RequeueOnWorkerLoss: true},
			dom:  domPaused,
		},
		{
			name: "paused_domain_retains_unanswered_pending_id",
			ctrl: gentask.TaskCtrl{Status: "PAUSED", DecisionID: "none", TerminalStatus: "none", RequeueOnWorkerLoss: true},
			dom:  issue163Domain(model.TaskStatusPaused, "dec-1", ""),
		},
		{
			name: "empty_domain_with_decision_id",
			ctrl: gentask.TaskCtrl{Status: "QUEUED", DecisionID: "d1", TerminalStatus: "none", RequeueOnWorkerLoss: true},
			dom:  gentask.NewTaskDomain(),
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.ErrorContains(t, logic.VerifyDomainParity(tc.ctrl, tc.dom), "control decision")
		})
	}
}

func TestIssue163_VerifyDomainParityDecisionControlRequiresMatchingPolicyAndID(t *testing.T) {
	t.Parallel()
	logic := gentask.NewTaskLogic()
	dom := issue163Domain(model.TaskStatusDecisionAnswered, "dec-1", `{"approved":true}`)
	ctrl := gentask.TaskCtrl{
		Status: "DECISION_ANSWERED", DecisionID: "dec-other", DecisionPresent: true,
		DecisionAnswered: true, TerminalStatus: "none", RequeueOnWorkerLoss: true,
	}
	require.ErrorContains(t, logic.VerifyDomainParity(ctrl, dom), "control decision")
	ctrl.DecisionID = "dec-1"
	require.NoError(t, logic.VerifyDomainParity(ctrl, dom))
}

func issue163LoadState(t *testing.T, sm *actorrt.MemStateManager) (gentask.TaskCtrl, gentask.TaskDomain) {
	t.Helper()
	env, err := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](context.Background(), sm)
	require.NoError(t, err)
	return env.Control, env.Domain
}

func issue163AssertParity(t *testing.T, ctrl gentask.TaskCtrl, dom gentask.TaskDomain) {
	t.Helper()
	require.NoError(t, gentask.CheckInvariants(ctrl))
	require.NoError(t, gentask.NewTaskLogic().VerifyDomainParity(ctrl, dom))
}

func TestIssue163_WaitHumanDecisionLifecycle(t *testing.T) {
	ctx := context.Background()
	sm := actorrt.NewMemStateManager()
	a := newTaskActorWithReleaser(t, sm, recordingScheduler{sink: &logSink{}}, &closedClaimsReleaser{})
	taskID := submitSpec(1).TaskID
	_, err := a.SubmitTask(ctx, submitReq(1))
	require.NoError(t, err)
	seedActive(t, sm, 1)

	resp, err := a.WaitHuman(ctx, &tasktypes.WaitHumanReq{TaskID: taskID, Generation: 1, DecisionID: "dec-163"})
	require.NoError(t, err)
	require.True(t, resp.Accepted)
	ctrl, dom := issue163LoadState(t, sm)
	assert.Equal(t, "WAITING_HUMAN", ctrl.Status)
	assert.Equal(t, "dec-163", ctrl.DecisionID)
	assert.False(t, ctrl.DecisionAnswered)
	issue163AssertParity(t, ctrl, dom)

	rejected, err := a.SubmitDecision(ctx, &tasktypes.SubmitDecisionReq{
		TaskID: taskID, Generation: 1, DecisionID: "dec-other", Answer: json.RawMessage(`{"approved":false}`), AnsweredAt: testNow,
	})
	require.NoError(t, err)
	assert.False(t, rejected.Accepted)
	accepted, err := a.SubmitDecision(ctx, &tasktypes.SubmitDecisionReq{
		TaskID: taskID, Generation: 1, DecisionID: "dec-163", Answer: json.RawMessage(`{"approved":true}`), AnsweredAt: testNow,
	})
	require.NoError(t, err)
	assert.True(t, accepted.Accepted)
	ctrl, dom = issue163LoadState(t, sm)
	assert.Equal(t, "DECISION_ANSWERED", ctrl.Status)
	assert.Equal(t, "dec-163", ctrl.DecisionID)
	assert.True(t, ctrl.DecisionAnswered)
	issue163AssertParity(t, ctrl, dom)

	wrong, err := a.ResumeTask(ctx, &tasktypes.ResumeTaskReq{
		TaskID: taskID, Generation: 1, ControlVersion: 1, DecisionID: "dec-other", ResumedAt: testNow,
	})
	require.NoError(t, err)
	assert.False(t, wrong.Accepted)
	missing, err := a.ResumeTask(ctx, &tasktypes.ResumeTaskReq{
		TaskID: taskID, Generation: 1, ControlVersion: 1, ResumedAt: testNow,
	})
	require.NoError(t, err)
	assert.False(t, missing.Accepted)
	resumed, err := a.ResumeTask(ctx, &tasktypes.ResumeTaskReq{
		TaskID: taskID, Generation: 1, ControlVersion: 1, DecisionID: "dec-163", ResumedAt: testNow,
	})
	require.NoError(t, err)
	assert.True(t, resumed.Accepted)
	assert.Equal(t, model.TaskStatusQueued, resumed.Status)
	ctrl, dom = issue163LoadState(t, sm)
	assert.Equal(t, "QUEUED", ctrl.Status)
	assert.Equal(t, "none", ctrl.DecisionID)
	assert.False(t, ctrl.DecisionAnswered)
	issue163AssertParity(t, ctrl, dom)
}

func TestIssue163_PauseClearsUnansweredWaitDecision(t *testing.T) {
	ctx := context.Background()
	sm := actorrt.NewMemStateManager()
	a := newTaskActorWithReleaser(t, sm, recordingScheduler{sink: &logSink{}}, &closedClaimsReleaser{})
	taskID := submitSpec(1).TaskID
	_, err := a.SubmitTask(ctx, submitReq(1))
	require.NoError(t, err)
	seedActive(t, sm, 1)
	_, err = a.WaitHuman(ctx, &tasktypes.WaitHumanReq{TaskID: taskID, Generation: 1, DecisionID: "dec-pause"})
	require.NoError(t, err)

	paused, err := a.PauseTask(ctx, &tasktypes.PauseTaskReq{
		TaskID: taskID, Generation: 1, ControlVersion: 1, Reason: "human pause",
	})
	require.NoError(t, err)
	require.True(t, paused.Accepted)
	assert.Equal(t, model.TaskStatusPaused, paused.Status)
	ctrl, dom := issue163LoadState(t, sm)
	assert.Equal(t, "PAUSED", ctrl.Status)
	assert.Equal(t, "none", ctrl.DecisionID)
	assert.False(t, ctrl.DecisionAnswered)
	assert.Empty(t, dom.Task.PendingDecisionID)
	issue163AssertParity(t, ctrl, dom)

	resumed, err := a.ResumeTask(ctx, &tasktypes.ResumeTaskReq{
		TaskID: taskID, Generation: 1, ControlVersion: 2, ResumedAt: testNow,
	})
	require.NoError(t, err)
	require.True(t, resumed.Accepted)
	assert.Equal(t, model.TaskStatusQueued, resumed.Status)
	ctrl, dom = issue163LoadState(t, sm)
	issue163AssertParity(t, ctrl, dom)
}

func TestIssue163_PauseWhileWaitReleasePendingClearsDecision(t *testing.T) {
	ctx := context.Background()
	sm := actorrt.NewMemStateManager()
	a := newTaskActor(t, sm, recordingScheduler{sink: &logSink{}})
	taskID := submitSpec(1).TaskID
	_, err := a.SubmitTask(ctx, submitReq(1))
	require.NoError(t, err)
	seedActive(t, sm, 1)
	_, err = a.WaitHuman(ctx, &tasktypes.WaitHumanReq{TaskID: taskID, Generation: 1, DecisionID: "dec-pending"})
	require.NoError(t, err)
	ctrl, dom := issue163LoadState(t, sm)
	require.Equal(t, "PAUSING", ctrl.Status)
	require.Equal(t, "dec-pending", ctrl.DecisionID)
	require.True(t, ctrl.DecisionPresent)
	require.False(t, ctrl.DecisionAnswered)
	issue163AssertParity(t, ctrl, dom)

	paused, err := a.PauseTask(ctx, &tasktypes.PauseTaskReq{
		TaskID: taskID, Generation: 1, ControlVersion: 1, Reason: "pause pending wait",
	})
	require.NoError(t, err)
	require.True(t, paused.Accepted)
	ctrl, dom = issue163LoadState(t, sm)
	assert.Equal(t, "PAUSING", ctrl.Status)
	assert.Equal(t, "none", ctrl.DecisionID)
	assert.False(t, ctrl.DecisionAnswered)
	assert.Equal(t, model.TaskStatusPausing, paused.Status)
	assert.Equal(t, model.TaskStatusPausing, dom.Task.Status)
	assert.Empty(t, dom.Task.PendingDecisionID)
	issue163AssertParity(t, ctrl, dom)
}
