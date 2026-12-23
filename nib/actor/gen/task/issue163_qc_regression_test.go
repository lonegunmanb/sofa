package task_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gentask "github.com/lonegunmanb/sofa/nib/actor/gen/task"
	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/model"
)

func issue163NewActorWithClosedReleaser(t *testing.T) (
	context.Context, *actorrt.MemStateManager, *closedClaimsReleaser, *gentask.TaskActor, string,
) {
	t.Helper()
	ctx := context.Background()
	sm := actorrt.NewMemStateManager()
	rel := &closedClaimsReleaser{}
	a := newTaskActorWithReleaser(t, sm, recordingScheduler{sink: &logSink{}}, rel)
	taskID := submitSpec(1).TaskID
	_, err := a.SubmitTask(ctx, submitReq(1))
	require.NoError(t, err)
	seedActive(t, sm, 1)
	return ctx, sm, rel, a, taskID
}

func TestIssue163_SecondWaitSameGenerationClearsStaleAnswer(t *testing.T) {
	ctx, sm, _, a, taskID := issue163NewActorWithClosedReleaser(t)

	firstWait, err := a.WaitHuman(ctx, &tasktypes.WaitHumanReq{TaskID: taskID, Generation: 1, DecisionID: "first"})
	require.NoError(t, err)
	require.True(t, firstWait.Accepted)
	firstAnswer, err := a.SubmitDecision(ctx, &tasktypes.SubmitDecisionReq{
		TaskID: taskID, Generation: 1, DecisionID: "first",
		Answer: json.RawMessage(`{"approved":true}`), AnsweredAt: testNow,
	})
	require.NoError(t, err)
	require.True(t, firstAnswer.Accepted)
	firstResume, err := a.ResumeTask(ctx, &tasktypes.ResumeTaskReq{
		TaskID: taskID, Generation: 1, ControlVersion: 1, DecisionID: "first", ResumedAt: testNow,
	})
	require.NoError(t, err)
	require.True(t, firstResume.Accepted)

	_, dom := issue163LoadState(t, sm)
	require.JSONEq(t, `{"approved":true}`, string(dom.Task.DecisionAnswer))

	secondWait, err := a.WaitHuman(ctx, &tasktypes.WaitHumanReq{TaskID: taskID, Generation: 1, DecisionID: "second"})
	require.NoError(t, err)
	require.True(t, secondWait.Accepted)
	ctrl, dom := issue163LoadState(t, sm)
	assert.Equal(t, "second", dom.Task.PendingDecisionID)
	assert.Empty(t, dom.Task.DecisionAnswer)
	assert.Equal(t, "second", ctrl.DecisionID)
	assert.True(t, ctrl.DecisionPresent)
	assert.False(t, ctrl.DecisionAnswered)
	issue163AssertParity(t, ctrl, dom)

	paused, err := a.PauseTask(ctx, &tasktypes.PauseTaskReq{
		TaskID: taskID, Generation: 1, ControlVersion: 2, Reason: "pause unanswered second wait",
	})
	require.NoError(t, err)
	require.True(t, paused.Accepted)
	ctrl, dom = issue163LoadState(t, sm)
	assert.Equal(t, "PAUSED", ctrl.Status)
	assert.Equal(t, "none", ctrl.DecisionID)
	assert.False(t, ctrl.DecisionPresent)
	assert.False(t, ctrl.DecisionAnswered)
	assert.Empty(t, dom.Task.PendingDecisionID)
	issue163AssertParity(t, ctrl, dom)

	resumed, err := a.ResumeTask(ctx, &tasktypes.ResumeTaskReq{
		TaskID: taskID, Generation: 1, ControlVersion: 3, ResumedAt: testNow,
	})
	require.NoError(t, err)
	require.True(t, resumed.Accepted)
	ctrl, dom = issue163LoadState(t, sm)
	assert.Equal(t, "QUEUED", ctrl.Status)
	assert.Equal(t, model.TaskStatusQueued, dom.Task.Status)
	issue163AssertParity(t, ctrl, dom)
}

func TestIssue163_LegacyAnsweredEnvelopeNormalizesOnLoad(t *testing.T) {
	ctx, sm, _, a, taskID := issue163NewActorWithClosedReleaser(t)

	_, err := a.WaitHuman(ctx, &tasktypes.WaitHumanReq{TaskID: taskID, Generation: 1, DecisionID: "dec-legacy"})
	require.NoError(t, err)
	answered, err := a.SubmitDecision(ctx, &tasktypes.SubmitDecisionReq{
		TaskID: taskID, Generation: 1, DecisionID: "dec-legacy",
		Answer: json.RawMessage(`{"approved":true}`), AnsweredAt: testNow,
	})
	require.NoError(t, err)
	require.True(t, answered.Accepted)
	ctrl, _ := issue163LoadState(t, sm)
	require.Equal(t, "DECISION_ANSWERED", ctrl.Status)

	var raw map[string]any
	require.NoError(t, sm.Get(ctx, actorrt.KeyActorEnvelope, &raw))
	control, ok := raw["control"].(map[string]any)
	require.True(t, ok)
	control["status"] = "DECISION_ANSWERED"
	control["decision_id"] = "d1"
	delete(control, "decision_present")
	delete(control, "decision_answered")
	require.NoError(t, sm.Set(ctx, actorrt.KeyActorEnvelope, raw))
	require.NoError(t, sm.Save(ctx))

	fresh := newTaskActorWithReleaser(t, sm, recordingScheduler{sink: &logSink{}}, &closedClaimsReleaser{})
	wrong, err := fresh.ResumeTask(ctx, &tasktypes.ResumeTaskReq{
		TaskID: taskID, Generation: 1, ControlVersion: 1, DecisionID: "d1", ResumedAt: testNow,
	})
	require.NoError(t, err)
	assert.False(t, wrong.Accepted)
	missing, err := fresh.ResumeTask(ctx, &tasktypes.ResumeTaskReq{
		TaskID: taskID, Generation: 1, ControlVersion: 1, ResumedAt: testNow,
	})
	require.NoError(t, err)
	assert.False(t, missing.Accepted)
	resumed, err := fresh.ResumeTask(ctx, &tasktypes.ResumeTaskReq{
		TaskID: taskID, Generation: 1, ControlVersion: 1, DecisionID: "dec-legacy", ResumedAt: testNow,
	})
	require.NoError(t, err)
	require.True(t, resumed.Accepted)
	ctrl, dom := issue163LoadState(t, sm)
	assert.Equal(t, "QUEUED", ctrl.Status)
	assert.Equal(t, "none", ctrl.DecisionID)
	assert.False(t, ctrl.DecisionPresent)
	assert.False(t, ctrl.DecisionAnswered)
	issue163AssertParity(t, ctrl, dom)
}

func TestIssue163_ResumeDuringPendingReleaseIsAcceptedAndConverges(t *testing.T) {
	ctx := context.Background()
	sm := actorrt.NewMemStateManager()
	rel := &closedClaimsReleaser{unavailable: 10}
	a := newTaskActorWithReleaser(t, sm, recordingScheduler{sink: &logSink{}}, rel)
	taskID := submitSpec(1).TaskID
	_, err := a.SubmitTask(ctx, submitReq(1))
	require.NoError(t, err)
	seedActive(t, sm, 1)

	wait, err := a.WaitHuman(ctx, &tasktypes.WaitHumanReq{TaskID: taskID, Generation: 1, DecisionID: "dec-rel"})
	require.NoError(t, err)
	require.True(t, wait.Accepted)
	ctrl, dom := issue163LoadState(t, sm)
	require.Equal(t, "PAUSING", ctrl.Status)
	require.True(t, ctrl.WaitForHumanAfterRelease)
	require.NotEmpty(t, dom.PendingReleases)
	issue163AssertParity(t, ctrl, dom)

	answer, err := a.SubmitDecision(ctx, &tasktypes.SubmitDecisionReq{
		TaskID: taskID, Generation: 1, DecisionID: "dec-rel",
		Answer: json.RawMessage(`{"approved":true}`), AnsweredAt: testNow,
	})
	require.NoError(t, err)
	require.True(t, answer.Accepted)
	ctrl, dom = issue163LoadState(t, sm)
	assert.Equal(t, "PAUSING", ctrl.Status)
	assert.Equal(t, "dec-rel", ctrl.DecisionID)
	assert.True(t, ctrl.DecisionPresent)
	assert.True(t, ctrl.DecisionAnswered)
	assert.Equal(t, model.TaskStatusDecisionAnswered, dom.Task.Status)
	issue163AssertParity(t, ctrl, dom)

	wrong, err := a.ResumeTask(ctx, &tasktypes.ResumeTaskReq{
		TaskID: taskID, Generation: 1, ControlVersion: 1, DecisionID: "dec-other", ResumedAt: testNow,
	})
	require.NoError(t, err)
	assert.False(t, wrong.Accepted)
	resumed, err := a.ResumeTask(ctx, &tasktypes.ResumeTaskReq{
		TaskID: taskID, Generation: 1, ControlVersion: 1, DecisionID: "dec-rel", ResumedAt: testNow,
	})
	require.NoError(t, err)
	require.True(t, resumed.Accepted)
	ctrl, dom = issue163LoadState(t, sm)
	assert.Equal(t, "PAUSING", ctrl.Status)
	assert.True(t, ctrl.RequeueAfterRelease)
	assert.Equal(t, "none", ctrl.DecisionID)
	assert.False(t, ctrl.DecisionPresent)
	assert.False(t, ctrl.DecisionAnswered)
	assert.Equal(t, model.TaskStatusQueued, dom.Task.Status)
	assert.NotEmpty(t, dom.PendingReleases)
	issue163AssertParity(t, ctrl, dom)

	rel.unavailable = 0
	_, err = a.RetryQueues(ctx, &tasktypes.RetryQueuesReq{})
	require.NoError(t, err)
	ctrl, dom = issue163LoadState(t, sm)
	assert.Equal(t, "QUEUED", ctrl.Status)
	assert.False(t, ctrl.RequeueAfterRelease)
	assert.Empty(t, ctrl.PendingReleases)
	assert.Empty(t, dom.PendingReleases)
	assert.Equal(t, model.TaskStatusQueued, dom.Task.Status)
	issue163AssertParity(t, ctrl, dom)
}

func TestIssue163_CallerDecisionIDNoneCompletesLifecycle(t *testing.T) {
	ctx, sm, _, a, taskID := issue163NewActorWithClosedReleaser(t)

	wait, err := a.WaitHuman(ctx, &tasktypes.WaitHumanReq{TaskID: taskID, Generation: 1, DecisionID: "none"})
	require.NoError(t, err)
	require.True(t, wait.Accepted)
	ctrl, dom := issue163LoadState(t, sm)
	assert.Equal(t, "WAITING_HUMAN", ctrl.Status)
	assert.Equal(t, "none", ctrl.DecisionID)
	assert.True(t, ctrl.DecisionPresent)
	assert.False(t, ctrl.DecisionAnswered)
	assert.Equal(t, "none", dom.Task.PendingDecisionID)
	issue163AssertParity(t, ctrl, dom)

	answer, err := a.SubmitDecision(ctx, &tasktypes.SubmitDecisionReq{
		TaskID: taskID, Generation: 1, DecisionID: "none",
		Answer: json.RawMessage(`{"approved":true}`), AnsweredAt: testNow,
	})
	require.NoError(t, err)
	require.True(t, answer.Accepted)
	ctrl, dom = issue163LoadState(t, sm)
	assert.Equal(t, "DECISION_ANSWERED", ctrl.Status)
	assert.Equal(t, "none", ctrl.DecisionID)
	assert.True(t, ctrl.DecisionPresent)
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
		TaskID: taskID, Generation: 1, ControlVersion: 1, DecisionID: "none", ResumedAt: testNow,
	})
	require.NoError(t, err)
	require.True(t, resumed.Accepted)
	ctrl, dom = issue163LoadState(t, sm)
	assert.Equal(t, "QUEUED", ctrl.Status)
	assert.Equal(t, "none", ctrl.DecisionID)
	assert.False(t, ctrl.DecisionPresent)
	assert.False(t, ctrl.DecisionAnswered)
	issue163AssertParity(t, ctrl, dom)
}

func TestIssue163_OmittedAnswerPayloadCommitsAndFencesResume(t *testing.T) {
	ctx, sm, _, a, taskID := issue163NewActorWithClosedReleaser(t)

	wait, err := a.WaitHuman(ctx, &tasktypes.WaitHumanReq{TaskID: taskID, Generation: 1, DecisionID: "dec-omitted"})
	require.NoError(t, err)
	require.True(t, wait.Accepted)

	req := &tasktypes.SubmitDecisionReq{TaskID: taskID, Generation: 1, DecisionID: "dec-omitted", AnsweredAt: testNow}
	wire, err := json.Marshal(req)
	require.NoError(t, err)
	assert.NotContains(t, string(wire), `"answer"`)
	var roundTrip tasktypes.SubmitDecisionReq
	require.NoError(t, json.Unmarshal(wire, &roundTrip))
	answer, err := a.SubmitDecision(ctx, &roundTrip)
	require.NoError(t, err)
	require.True(t, answer.Accepted)
	ctrl, dom := issue163LoadState(t, sm)
	assert.Equal(t, "DECISION_ANSWERED", ctrl.Status)
	assert.Equal(t, "dec-omitted", ctrl.DecisionID)
	assert.True(t, ctrl.DecisionPresent)
	assert.True(t, ctrl.DecisionAnswered)
	assert.Empty(t, dom.Task.DecisionAnswer)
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
		TaskID: taskID, Generation: 1, ControlVersion: 1, DecisionID: "dec-omitted", ResumedAt: testNow,
	})
	require.NoError(t, err)
	require.True(t, resumed.Accepted)
	ctrl, dom = issue163LoadState(t, sm)
	assert.Equal(t, "QUEUED", ctrl.Status)
	issue163AssertParity(t, ctrl, dom)
}

func TestIssue163_SecondWaitAfterResumeDuringPendingReleaseCommitsAndConverges(t *testing.T) {
	ctx := context.Background()
	sm := actorrt.NewMemStateManager()
	rel := &closedClaimsReleaser{unavailable: 10}
	a := newTaskActorWithReleaser(t, sm, recordingScheduler{sink: &logSink{}}, rel)
	taskID := submitSpec(1).TaskID
	_, err := a.SubmitTask(ctx, submitReq(1))
	require.NoError(t, err)
	seedActive(t, sm, 1)

	firstWait, err := a.WaitHuman(ctx, &tasktypes.WaitHumanReq{TaskID: taskID, Generation: 1, DecisionID: "first"})
	require.NoError(t, err)
	require.True(t, firstWait.Accepted)
	answer, err := a.SubmitDecision(ctx, &tasktypes.SubmitDecisionReq{
		TaskID: taskID, Generation: 1, DecisionID: "first",
		Answer: json.RawMessage(`{"approved":true}`), AnsweredAt: testNow,
	})
	require.NoError(t, err)
	require.True(t, answer.Accepted)
	firstResume, err := a.ResumeTask(ctx, &tasktypes.ResumeTaskReq{
		TaskID: taskID, Generation: 1, ControlVersion: 1, DecisionID: "first", ResumedAt: testNow,
	})
	require.NoError(t, err)
	require.True(t, firstResume.Accepted)
	ctrl, dom := issue163LoadState(t, sm)
	require.Equal(t, "PAUSING", ctrl.Status)
	require.True(t, ctrl.RequeueAfterRelease)
	require.Equal(t, model.TaskStatusQueued, dom.Task.Status)
	require.NotEmpty(t, dom.PendingReleases)
	issue163AssertParity(t, ctrl, dom)

	secondWait, err := a.WaitHuman(ctx, &tasktypes.WaitHumanReq{TaskID: taskID, Generation: 1, DecisionID: "second"})
	require.NoError(t, err)
	require.True(t, secondWait.Accepted)
	ctrl, dom = issue163LoadState(t, sm)
	assert.Equal(t, "PAUSING", ctrl.Status)
	assert.True(t, ctrl.WaitForHumanAfterRelease)
	assert.False(t, ctrl.RequeueAfterRelease)
	assert.Equal(t, "second", ctrl.DecisionID)
	assert.True(t, ctrl.DecisionPresent)
	assert.False(t, ctrl.DecisionAnswered)
	assert.NotEmpty(t, ctrl.PendingReleases)
	assert.Equal(t, model.TaskStatusWaitingHuman, dom.Task.Status)
	assert.Equal(t, "second", dom.Task.PendingDecisionID)
	assert.NotEmpty(t, dom.PendingReleases)
	issue163AssertParity(t, ctrl, dom)

	rel.unavailable = 0
	_, err = a.RetryQueues(ctx, &tasktypes.RetryQueuesReq{})
	require.NoError(t, err)
	ctrl, dom = issue163LoadState(t, sm)
	assert.Equal(t, "WAITING_HUMAN", ctrl.Status)
	assert.False(t, ctrl.WaitForHumanAfterRelease)
	assert.False(t, ctrl.RequeueAfterRelease)
	assert.Equal(t, "second", ctrl.DecisionID)
	assert.True(t, ctrl.DecisionPresent)
	assert.False(t, ctrl.DecisionAnswered)
	assert.Empty(t, ctrl.PendingReleases)
	assert.Equal(t, model.TaskStatusWaitingHuman, dom.Task.Status)
	assert.Equal(t, "second", dom.Task.PendingDecisionID)
	assert.Empty(t, dom.PendingReleases)
	issue163AssertParity(t, ctrl, dom)

	secondAnswer, err := a.SubmitDecision(ctx, &tasktypes.SubmitDecisionReq{
		TaskID: taskID, Generation: 1, DecisionID: "second",
		Answer: json.RawMessage(`{"approved":false}`), AnsweredAt: testNow,
	})
	require.NoError(t, err)
	require.True(t, secondAnswer.Accepted)
	secondResume, err := a.ResumeTask(ctx, &tasktypes.ResumeTaskReq{
		TaskID: taskID, Generation: 1, ControlVersion: 2, DecisionID: "second", ResumedAt: testNow,
	})
	require.NoError(t, err)
	require.True(t, secondResume.Accepted)
	ctrl, dom = issue163LoadState(t, sm)
	assert.Equal(t, "QUEUED", ctrl.Status)
	assert.Equal(t, model.TaskStatusQueued, dom.Task.Status)
	issue163AssertParity(t, ctrl, dom)
}

func TestIssue163_PauseResponseSnapshotAndResumeEligibilityAgree(t *testing.T) {
	ctx := context.Background()
	sm := actorrt.NewMemStateManager()
	rel := &closedClaimsReleaser{unavailable: 10}
	a := newTaskActorWithReleaser(t, sm, recordingScheduler{sink: &logSink{}}, rel)
	taskID := submitSpec(1).TaskID
	_, err := a.SubmitTask(ctx, submitReq(1))
	require.NoError(t, err)
	seedActive(t, sm, 1)

	wait, err := a.WaitHuman(ctx, &tasktypes.WaitHumanReq{TaskID: taskID, Generation: 1, DecisionID: "first"})
	require.NoError(t, err)
	require.True(t, wait.Accepted)

	paused, err := a.PauseTask(ctx, &tasktypes.PauseTaskReq{
		TaskID: taskID, Generation: 1, ControlVersion: 1, Reason: "pause unanswered wait",
	})
	require.NoError(t, err)
	require.True(t, paused.Accepted)
	require.Equal(t, model.TaskStatusPausing, paused.Status)

	snapshot, err := a.GetTask(ctx, &tasktypes.GetTaskReq{TaskID: taskID})
	require.NoError(t, err)
	require.True(t, snapshot.Found)
	assert.Equal(t, paused.Status, snapshot.Status)
	assert.Empty(t, snapshot.PendingDecisionID)
	assert.Empty(t, snapshot.DecisionAnswer)
	ctrl, dom := issue163LoadState(t, sm)
	assert.Equal(t, "PAUSING", ctrl.Status)
	assert.Equal(t, "none", ctrl.DecisionID)
	assert.False(t, ctrl.DecisionPresent)
	assert.False(t, ctrl.DecisionAnswered)
	assert.NotEmpty(t, ctrl.PendingReleases)
	assert.Equal(t, model.TaskStatusPausing, dom.Task.Status)
	assert.Empty(t, dom.Task.PendingDecisionID)
	assert.NotEmpty(t, dom.PendingReleases)
	issue163AssertParity(t, ctrl, dom)

	blocked, err := a.ResumeTask(ctx, &tasktypes.ResumeTaskReq{
		TaskID: taskID, Generation: 1, ControlVersion: 2, ResumedAt: testNow,
	})
	require.NoError(t, err)
	assert.False(t, blocked.Accepted)
	assert.Equal(t, paused.Status, blocked.Status)

	rel.unavailable = 0
	_, err = a.RetryQueues(ctx, &tasktypes.RetryQueuesReq{})
	require.NoError(t, err)
	converged, err := a.GetTask(ctx, &tasktypes.GetTaskReq{TaskID: taskID})
	require.NoError(t, err)
	require.True(t, converged.Found)
	assert.Equal(t, model.TaskStatusPaused, converged.Status)
	ctrl, dom = issue163LoadState(t, sm)
	assert.Equal(t, "PAUSED", ctrl.Status)
	assert.Equal(t, model.TaskStatusPaused, dom.Task.Status)
	assert.Empty(t, ctrl.PendingReleases)
	assert.Empty(t, dom.PendingReleases)
	assert.False(t, ctrl.DecisionPresent)
	assert.False(t, ctrl.DecisionAnswered)
	issue163AssertParity(t, ctrl, dom)

	resumed, err := a.ResumeTask(ctx, &tasktypes.ResumeTaskReq{
		TaskID: taskID, Generation: 1, ControlVersion: 3, ResumedAt: testNow,
	})
	require.NoError(t, err)
	require.True(t, resumed.Accepted)
	ctrl, dom = issue163LoadState(t, sm)
	assert.Equal(t, "QUEUED", ctrl.Status)
	assert.Equal(t, model.TaskStatusQueued, dom.Task.Status)
	issue163AssertParity(t, ctrl, dom)
}
