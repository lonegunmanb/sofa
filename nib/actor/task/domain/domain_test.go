package domain

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
)

func testNow() time.Time { return time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC) }

func testSpec(generation uint64) model.TaskSpec {
	owner := model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-1", SubID: "node.a"}
	return model.TaskSpec{
		TaskID:     model.TaskID(owner, generation),
		Owner:      owner,
		Executor:   "sofa.worker.v1",
		Generation: generation,
		Payload:    []byte(`{"step":"one"}`),
	}
}

func submitReqs(generation uint64) *tasktypes.SubmitTaskReq {
	return &tasktypes.SubmitTaskReq{
		Spec: testSpec(generation), IssuedAt: testNow().Add(-time.Minute),
		SubmitDeadline: testNow().Add(10 * time.Minute),
	}
}

func seedActiveTask(t *testing.T, st *State, generation uint64) *TaskRecord {
	t.Helper()
	verdict, resp := Submit(st, submitReqs(generation), testNow())
	require.Equal(t, SubmitAccepted, verdict, "%+v", resp)
	st.Task.Attempt = 2
	st.Task.LeaseID = "lease-1"
	st.Task.LeaseKey = "run-1/node.a/g1/a2"
	st.Task.Status = model.TaskStatusRunning
	return st.Task
}

func TestSubmitWindowIsFixedAndPreCancelIntercepts(t *testing.T) {
	st := NewState()
	req := submitReqs(1)
	verdict, resp := Submit(&st, req, testNow())
	require.Equal(t, SubmitAccepted, verdict, "%+v", resp)

	duplicate, resp := Submit(&st, req, testNow())
	assert.Equal(t, SubmitDuplicate, duplicate)
	assert.True(t, resp.Accepted)

	cancelled := NewState()
	cv, cresp, err := Cancel(&cancelled, &tasktypes.CancelTaskReq{TaskID: req.Spec.TaskID, Generation: 1}, testNow())
	require.NoError(t, err)
	require.Equal(t, CancelAccepted, cv)
	require.Empty(t, cresp.Reason)
	blocked, blockedResp := Submit(&cancelled, req, testNow().Add(5*time.Minute))
	assert.Equal(t, SubmitRejected, blocked)
	assert.Contains(t, blockedResp.Reason, "intercepted")

	retry := submitReqs(1)
	retry.IssuedAt = testNow().Add(tasktypes.TombstoneTTL - time.Minute)
	retry.SubmitDeadline = retry.IssuedAt.Add(10 * time.Minute)
	afterTTL, afterResp := Submit(&cancelled, retry, testNow().Add(tasktypes.TombstoneTTL+time.Minute))
	assert.Equal(t, SubmitAccepted, afterTTL, "%+v", afterResp)

	late := submitReqs(2)
	late.IssuedAt = testNow().Add(-10 * time.Minute)
	late.SubmitDeadline = testNow().Add(-5 * time.Minute)
	lateVerdict, lateResp := Submit(&cancelled, late, testNow())
	assert.Equal(t, SubmitRejected, lateVerdict)
	assert.Contains(t, lateResp.Reason, "expired")
}

func TestCheckpointRequiresActiveQuadrupleAndMonotonicSeq(t *testing.T) {
	st := NewState()
	seedActiveTask(t, &st, 1)

	ok, resp := Checkpoint(&st, &tasktypes.CheckpointReq{
		TaskID: st.Task.TaskID, Generation: 1, Attempt: 2, LeaseID: "lease-1", CheckpointSeq: 1,
	}, testNow())
	require.Equal(t, CheckpointAccepted, ok, "%+v", resp)
	assert.Equal(t, uint64(1), st.Task.CheckpointSeq)

	staleAttempt, _ := Checkpoint(&st, &tasktypes.CheckpointReq{
		TaskID: st.Task.TaskID, Generation: 1, Attempt: 1, LeaseID: "lease-1", CheckpointSeq: 2,
	}, testNow())
	assert.Equal(t, CheckpointStale, staleAttempt)

	staleLease, _ := Checkpoint(&st, &tasktypes.CheckpointReq{
		TaskID: st.Task.TaskID, Generation: 1, Attempt: 2, LeaseID: "lease-old", CheckpointSeq: 2,
	}, testNow())
	assert.Equal(t, CheckpointStale, staleLease)

	staleSeq, _ := Checkpoint(&st, &tasktypes.CheckpointReq{
		TaskID: st.Task.TaskID, Generation: 1, Attempt: 2, LeaseID: "lease-1", CheckpointSeq: 1,
	}, testNow())
	assert.Equal(t, CheckpointStale, staleSeq)
}

func TestTerminalReceiptPinAndAckLifecycle(t *testing.T) {
	st := NewState()
	seedActiveTask(t, &st, 1)

	verdict, resp, err := Complete(&st, &tasktypes.CompleteTaskReq{
		TaskID: st.Task.TaskID, Generation: 1, Attempt: 2, LeaseID: "lease-1",
		Status: model.TaskStatusSucceeded, OutcomeDigest: "sha-1", FinishedAt: testNow(),
	}, testNow())
	require.NoError(t, err)
	require.Equal(t, CompleteAccepted, verdict, "%+v", resp)
	require.NotNil(t, st.Terminal)
	assert.Equal(t, tasktypes.TerminalPinHolder(st.Task.TaskID), st.Task.ArtifactPin.Holder)
	require.Len(t, st.PendingReleases, 1)
	assert.Equal(t, "lease-1", st.PendingReleases[0].LeaseID)
	assert.Empty(t, st.Task.LeaseID)

	Sweep(&st, testNow().Add(30*time.Minute))
	require.NotNil(t, st.Terminal, "SubmitDeadline expiry must never delete an unacked TerminalReceipt")

	ack, ackResp := AckTerminal(&st, &tasktypes.AckTaskTerminalReq{TaskID: st.Task.TaskID, Generation: 1}, testNow().Add(time.Hour))
	require.Equal(t, AckAccepted, ack, "%+v", ackResp)
	assert.Empty(t, st.Task.ArtifactPin.Holder)
	dup, _ := AckTerminal(&st, &tasktypes.AckTaskTerminalReq{TaskID: st.Task.TaskID, Generation: 1}, testNow().Add(time.Hour))
	assert.Equal(t, AckDeduped, dup)
	bad, _ := AckTerminal(&st, &tasktypes.AckTaskTerminalReq{TaskID: st.Task.TaskID, Generation: 2}, testNow())
	assert.Equal(t, AckRejected, bad)

	Sweep(&st, testNow().Add(3*time.Hour))
	assert.Nil(t, st.Terminal, "an acknowledged receipt is reclaimed after the short tail")
	assert.False(t, Project(st, tasktypes.GetTaskReq{TaskID: testSpec(1).TaskID}).Found)
}

func TestDecisionAnsweredRequiresTwoKeyResume(t *testing.T) {
	st := NewState()
	seedActiveTask(t, &st, 1)
	st.Task.Status = model.TaskStatusWaitingHuman
	st.Task.LeaseID, st.Task.LeaseKey = "", ""

	dv, dresp := SubmitDecision(&st, &tasktypes.SubmitDecisionReq{
		TaskID: st.Task.TaskID, Generation: 1, DecisionID: "decision-7", Answer: []byte(`"approve"`),
	}, testNow())
	require.Equal(t, DecisionAccepted, dv, "%+v", dresp)
	assert.Equal(t, model.TaskStatusDecisionAnswered, st.Task.Status)
	assert.Equal(t, uint64(2), st.Task.Attempt, "answering must never auto-queue or bump the attempt")

	rv, _ := Resume(&st, &tasktypes.ResumeTaskReq{
		TaskID: st.Task.TaskID, Generation: 1, ControlVersion: 0, DecisionID: "decision-7",
	}, testNow())
	assert.Equal(t, ResumeStale, rv, "ControlVersion must strictly increase")

	rv, _ = Resume(&st, &tasktypes.ResumeTaskReq{
		TaskID: st.Task.TaskID, Generation: 1, ControlVersion: 1, DecisionID: "wrong",
	}, testNow())
	assert.Equal(t, ResumeRejected, rv)

	rv, resp := Resume(&st, &tasktypes.ResumeTaskReq{
		TaskID: st.Task.TaskID, Generation: 1, ControlVersion: 1, DecisionID: "decision-7",
	}, testNow())
	require.Equal(t, ResumeAccepted, rv, "%+v", resp)
	assert.Equal(t, model.TaskStatusQueued, st.Task.Status)
	assert.Equal(t, uint64(3), st.Task.Attempt)
	assert.Equal(t, uint64(1), st.Task.AppliedControlVersion)
}

func TestWaitForHumanParksUntilReleaseThenAcceptsDecisionResume(t *testing.T) {
	st := NewState()
	seedActiveTask(t, &st, 1)

	for _, req := range []*tasktypes.WaitForHumanReq{
		{TaskID: st.Task.TaskID, Generation: 1, Attempt: 1, LeaseID: "lease-1"},
		{TaskID: st.Task.TaskID, Generation: 1, Attempt: 2, LeaseID: "lease-old"},
		{TaskID: st.Task.TaskID, Generation: 2, Attempt: 2, LeaseID: "lease-1"},
	} {
		verdict, resp := WaitForHuman(&st, req, testNow())
		assert.Equal(t, WaitHumanRejected, verdict, "%+v", resp)
		assert.Equal(t, model.TaskStatusRunning, st.Task.Status)
		assert.Equal(t, "lease-1", st.Task.LeaseID)
		assert.Empty(t, st.PendingReleases)
	}

	verdict, resp := WaitForHuman(&st, &tasktypes.WaitForHumanReq{
		TaskID: st.Task.TaskID, Generation: 1, Attempt: 2, LeaseID: "lease-1",
		Reason: "which database?", ParkedAt: testNow(),
	}, testNow())
	require.Equal(t, WaitHumanAccepted, verdict, "%+v", resp)
	assert.Equal(t, model.TaskStatusPausing, st.Task.Status)
	assert.True(t, st.Task.WaitForHumanAfterRelease)
	assert.Empty(t, st.Task.LeaseID)
	require.Len(t, st.PendingReleases, 1)

	dup, dupResp := WaitForHuman(&st, &tasktypes.WaitForHumanReq{
		TaskID: st.Task.TaskID, Generation: 1, Attempt: 2, LeaseID: "lease-1",
	}, testNow())
	assert.Equal(t, WaitHumanDuplicate, dup, "%+v", dupResp)
	assert.Len(t, st.PendingReleases, 1)

	rv, _ := ConfirmRelease(&st, &tasktypes.ConfirmReleaseReq{
		TaskID: st.Task.TaskID, Generation: 1, LeaseID: "lease-1", Closed: false,
	}, testNow())
	assert.Equal(t, ReleaseRejected, rv)
	assert.Equal(t, model.TaskStatusPausing, st.Task.Status)

	rv, releaseResp := ConfirmRelease(&st, &tasktypes.ConfirmReleaseReq{
		TaskID: st.Task.TaskID, Generation: 1, LeaseID: "lease-1", Closed: true,
	}, testNow())
	require.Equal(t, ReleaseWaitingHuman, rv, "%+v", releaseResp)
	assert.Equal(t, model.TaskStatusWaitingHuman, st.Task.Status)
	assert.Empty(t, st.PendingReleases)

	bad, badResp := SubmitDecision(&st, &tasktypes.SubmitDecisionReq{
		TaskID: st.Task.TaskID, Generation: 2, DecisionID: "d1",
	}, testNow())
	assert.Equal(t, DecisionRejected, bad, "%+v", badResp)
	accepted, accResp := SubmitDecision(&st, &tasktypes.SubmitDecisionReq{
		TaskID: st.Task.TaskID, Generation: 1, DecisionID: "d1", Answer: []byte(`"postgres"`),
	}, testNow())
	require.Equal(t, DecisionAccepted, accepted, "%+v", accResp)
	assert.Equal(t, model.TaskStatusDecisionAnswered, st.Task.Status)

	resumeVerdict, _ := Resume(&st, &tasktypes.ResumeTaskReq{TaskID: st.Task.TaskID, Generation: 1, ControlVersion: 1}, testNow())
	assert.Equal(t, ResumeRejected, resumeVerdict)
	resumeVerdict, resumeResp := Resume(&st, &tasktypes.ResumeTaskReq{
		TaskID: st.Task.TaskID, Generation: 1, ControlVersion: 1, DecisionID: "d1",
	}, testNow())
	require.Equal(t, ResumeAccepted, resumeVerdict, "%+v", resumeResp)
	assert.Equal(t, model.TaskStatusQueued, st.Task.Status)
	assert.Equal(t, uint64(3), st.Task.Attempt)
}

func TestCancellationDuringWaitForHumanStaysTerminal(t *testing.T) {
	st := NewState()
	seedActiveTask(t, &st, 1)
	verdict, resp := WaitForHuman(&st, &tasktypes.WaitForHumanReq{
		TaskID: st.Task.TaskID, Generation: 1, Attempt: 2, LeaseID: "lease-1",
	}, testNow())
	require.Equal(t, WaitHumanAccepted, verdict, "%+v", resp)

	cv, cresp, err := Cancel(&st, &tasktypes.CancelTaskReq{
		TaskID: st.Task.TaskID, Generation: 1, ControlVersion: 1, Reason: "operator canceled",
	}, testNow())
	require.NoError(t, err)
	require.Equal(t, CancelAccepted, cv, "%+v", cresp)
	assert.Equal(t, model.TaskStatusCanceled, st.Task.Status)
	assert.False(t, st.Task.WaitForHumanAfterRelease)

	rv, _ := ConfirmRelease(&st, &tasktypes.ConfirmReleaseReq{
		TaskID: st.Task.TaskID, Generation: 1, LeaseID: "lease-1", Closed: true,
	}, testNow())
	assert.Equal(t, ReleaseCleared, rv)
	assert.Equal(t, model.TaskStatusCanceled, st.Task.Status, "cancellation must never converge to WAITING_HUMAN")
}

func TestDecisionAnsweredPauseCannotBypassResumeFence(t *testing.T) {
	st := NewState()
	seedActiveTask(t, &st, 1)
	st.Task.Status = model.TaskStatusWaitingHuman
	st.Task.LeaseID, st.Task.LeaseKey = "", ""
	st.Task.PendingDecisionID = "decision-a"

	_, accepted := SubmitDecision(&st, &tasktypes.SubmitDecisionReq{
		TaskID: st.Task.TaskID, Generation: 1, DecisionID: "decision-a", Answer: []byte(`"approve"`),
	}, testNow())
	require.True(t, accepted.Accepted)
	require.Equal(t, model.TaskStatusDecisionAnswered, st.Task.Status)

	pv, presp := Pause(&st, &tasktypes.PauseTaskReq{
		TaskID: st.Task.TaskID, Generation: 1, ControlVersion: 1,
	}, testNow())
	assert.Equal(t, PauseRejected, pv)
	assert.False(t, presp.Accepted)
	assert.Equal(t, model.TaskStatusDecisionAnswered, st.Task.Status, "rejected pause must not change status")
	assert.Equal(t, "decision-a", st.Task.PendingDecisionID)
	assert.Equal(t, uint64(0), st.Task.AppliedControlVersion, "rejected pause must not consume a control version")

	legacy := st.Clone()
	legacy.Task.Status = model.TaskStatusPaused
	for _, decisionID := range []string{"", "wrong"} {
		rv, resp := Resume(&legacy, &tasktypes.ResumeTaskReq{
			TaskID: legacy.Task.TaskID, Generation: 1, ControlVersion: 1, DecisionID: decisionID,
		}, testNow())
		assert.Equal(t, ResumeRejected, rv, "decision_id %q must not resume a pending answer", decisionID)
		assert.False(t, resp.Accepted)
		assert.Equal(t, model.TaskStatusPaused, legacy.Task.Status)
	}
	rv, resp := Resume(&legacy, &tasktypes.ResumeTaskReq{
		TaskID: legacy.Task.TaskID, Generation: 1, ControlVersion: 1, DecisionID: "decision-a",
	}, testNow())
	require.Equal(t, ResumeAccepted, rv, "%+v", resp)
	assert.Equal(t, model.TaskStatusQueued, legacy.Task.Status)

	rv, _ = Resume(&st, &tasktypes.ResumeTaskReq{
		TaskID: st.Task.TaskID, Generation: 1, ControlVersion: 0, DecisionID: "decision-a",
	}, testNow())
	assert.Equal(t, ResumeStale, rv)
	rv, resp = Resume(&st, &tasktypes.ResumeTaskReq{
		TaskID: st.Task.TaskID, Generation: 1, ControlVersion: 2, DecisionID: "decision-a",
	}, testNow())
	require.Equal(t, ResumeAccepted, rv, "%+v", resp)
	assert.Equal(t, model.TaskStatusQueued, st.Task.Status)
}

func TestWaitHumanParksActiveTaskAndEnforcesDecisionFence(t *testing.T) {
	st := NewState()
	rec := seedActiveTask(t, &st, 1)

	verdict, resp := WaitHuman(&st, &tasktypes.WaitHumanReq{
		TaskID: rec.TaskID, Generation: 1, DecisionID: "dec-1",
	}, testNow())
	require.Equal(t, WaitHumanAccepted, verdict, "%+v", resp)
	assert.Equal(t, model.TaskStatusWaitingHuman, rec.Status)
	assert.Equal(t, "dec-1", rec.PendingDecisionID)
	assert.Empty(t, rec.LeaseID)
	assert.Empty(t, rec.LeaseKey)
	require.Len(t, st.PendingReleases, 1, "a held lease must become a durable PendingRelease")

	dup, dupResp := WaitHuman(&st, &tasktypes.WaitHumanReq{
		TaskID: rec.TaskID, Generation: 1, DecisionID: "dec-1",
	}, testNow())
	assert.Equal(t, WaitHumanDuplicate, dup)
	assert.True(t, dupResp.Accepted && dupResp.Duplicate)

	other, _ := WaitHuman(&st, &tasktypes.WaitHumanReq{
		TaskID: rec.TaskID, Generation: 1, DecisionID: "dec-other",
	}, testNow())
	assert.Equal(t, WaitHumanRejected, other)

	_, wrong := SubmitDecision(&st, &tasktypes.SubmitDecisionReq{
		TaskID: rec.TaskID, Generation: 1, DecisionID: "dec-other", Answer: []byte(`true`),
	}, testNow())
	assert.False(t, wrong.Accepted, "SubmitDecision must match the pending decision id")

	accepted, acceptedResp := SubmitDecision(&st, &tasktypes.SubmitDecisionReq{
		TaskID: rec.TaskID, Generation: 1, DecisionID: "dec-1", Answer: []byte(`true`),
	}, testNow())
	require.Equal(t, DecisionAccepted, accepted, "%+v", acceptedResp)
	assert.Equal(t, model.TaskStatusDecisionAnswered, rec.Status)
	assert.Equal(t, uint64(2), rec.Attempt, "answering must never auto-queue")

	again, _ := WaitHuman(&st, &tasktypes.WaitHumanReq{
		TaskID: rec.TaskID, Generation: 1, DecisionID: "dec-2",
	}, testNow())
	assert.Equal(t, WaitHumanRejected, again)
}

func TestWaitHumanRejectsTerminalAndPausedTasks(t *testing.T) {
	st := NewState()
	rec := seedActiveTask(t, &st, 1)
	rec.Status = model.TaskStatusPaused
	rec.LeaseID, rec.LeaseKey = "", ""
	verdict, _ := WaitHuman(&st, &tasktypes.WaitHumanReq{TaskID: rec.TaskID, Generation: 1, DecisionID: "d"}, testNow())
	assert.Equal(t, WaitHumanRejected, verdict)

	rec.Status = model.TaskStatusSucceeded
	verdict, _ = WaitHuman(&st, &tasktypes.WaitHumanReq{TaskID: rec.TaskID, Generation: 1, DecisionID: "d"}, testNow())
	assert.Equal(t, WaitHumanRejected, verdict)

	verdict, _ = WaitHuman(&st, &tasktypes.WaitHumanReq{TaskID: rec.TaskID, Generation: 1}, testNow())
	assert.Equal(t, WaitHumanRejected, verdict)
}

func TestPauseConvergesToZeroLeaseOnlyAfterClosedClaims(t *testing.T) {
	st := NewState()
	seedActiveTask(t, &st, 1)

	pv, presp := Pause(&st, &tasktypes.PauseTaskReq{TaskID: st.Task.TaskID, Generation: 1, ControlVersion: 1}, testNow())
	require.Equal(t, PauseAccepted, pv, "%+v", presp)
	assert.Equal(t, model.TaskStatusPausing, st.Task.Status)
	assert.Empty(t, st.Task.LeaseID)
	require.Len(t, st.PendingReleases, 1)

	rv, _ := ConfirmRelease(&st, &tasktypes.ConfirmReleaseReq{
		TaskID: st.Task.TaskID, Generation: 1, LeaseID: "lease-1", Closed: false,
	}, testNow())
	assert.Equal(t, ReleaseRejected, rv)
	assert.Len(t, st.PendingReleases, 1, "an unconfirmed release must stay durable")

	rv, resp := ConfirmRelease(&st, &tasktypes.ConfirmReleaseReq{
		TaskID: st.Task.TaskID, Generation: 1, LeaseID: "lease-1", Closed: true,
	}, testNow())
	require.Equal(t, ReleasePaused, rv, "%+v", resp)
	assert.Equal(t, model.TaskStatusPaused, st.Task.Status)
	assert.Empty(t, st.PendingReleases)
}

func TestWaitingPauseIsImmediatelyPausedAndZeroLease(t *testing.T) {
	st := NewState()
	seedActiveTask(t, &st, 1)
	st.Task.Status = model.TaskStatusWaitingHuman
	st.Task.LeaseID, st.Task.LeaseKey = "", ""

	pv, resp := Pause(&st, &tasktypes.PauseTaskReq{TaskID: st.Task.TaskID, Generation: 1, ControlVersion: 1}, testNow())
	require.Equal(t, PauseAccepted, pv, "%+v", resp)
	assert.Equal(t, model.TaskStatusPaused, st.Task.Status)
	assert.Empty(t, st.Task.LeaseID)
	assert.Empty(t, st.PendingReleases)
}

func TestCancelTerminalizesAndRetainsReleaseObligation(t *testing.T) {
	st := NewState()
	seedActiveTask(t, &st, 1)

	cv, resp, err := Cancel(&st, &tasktypes.CancelTaskReq{TaskID: st.Task.TaskID, Generation: 1, ControlVersion: 1}, testNow())
	require.NoError(t, err)
	require.Equal(t, CancelAccepted, cv, "%+v", resp)
	assert.Equal(t, model.TaskStatusCanceled, st.Task.Status)
	require.NotNil(t, st.Terminal)
	assert.Equal(t, model.TaskStatusCanceled, st.Terminal.Status)
	assert.NotEmpty(t, st.Task.ArtifactPin.Holder)
	require.Len(t, st.PendingReleases, 1)
}

func TestPendingOutboxBackpressure(t *testing.T) {
	st := NewState()
	for i := 0; i < tasktypes.MaxPendingOutboxEvents; i++ {
		require.NoError(t, AppendEvent(&st, tasktypes.PendingEvent{EventID: "e"}, 0))
	}
	err := AppendEvent(&st, tasktypes.PendingEvent{EventID: "overflow"}, 0)
	assert.True(t, errors.Is(err, tasktypes.ErrOutboxBackpressure))
}
