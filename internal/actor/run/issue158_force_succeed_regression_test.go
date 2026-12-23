package run_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/git"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIssue158ForceSucceedExpectedCheckpointSHAMismatchConflicts(t *testing.T) {
	fake := newIssue157NibClient()
	h := startIssue157Run(t, "run-158-expected-mismatch", fake)
	w1 := failIssue157Node(t, h, fake, "worker.w1", "failed")
	const seq = uint64(4)
	blobKey := issue158BlobKey(h.runID, "worker.w1", seq)
	issue158PutCheckpoint(t, h, fake, w1.TaskID, blobKey, seq, issue158FinalSHA)
	issue158PutVerifiedMarker(t, h, blobKey, seq, issue158FinalSHA)

	eventMark := len(h.events.eventsSnapshot())
	resp, err := h.runActor.ForceSucceedNode(h.ctx, &run.ForceSucceedNodeReq{
		NodeAddr: "worker.w1", Reason: issue158Reason,
		ExpectedCheckpointSHA: strings.Repeat("9", 40),
	})
	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, run.ErrCodeConflict, resp.ErrorCode)
	assert.False(t, resp.Succeeded, "mismatched checkpoint must not be promoted")
	assert.Equal(t, run.StatusFailed, qcNodeSummary(t, h, "worker.w1").Status)
	assert.Equal(t, issue158FinalSHA, resp.CheckpointSHA)
	assert.Len(t, h.events.eventsSnapshot(), eventMark, "conflict must not emit events")
}

func TestIssue158ForceSucceedSurvivesTaskRetentionExpiry(t *testing.T) {
	fake := newIssue157NibClient()
	h := startIssue157Run(t, "run-158-retention", fake)
	w1 := qcNodeSummary(t, h, "worker.w1")
	const seq = uint64(4)
	blobKey := issue158BlobKey(h.runID, "worker.w1", seq)
	issue158PutCheckpoint(t, h, fake, w1.TaskID, blobKey, seq, issue158FinalSHA)
	issue158PutVerifiedMarker(t, h, blobKey, seq, issue158FinalSHA)
	failIssue157Node(t, h, fake, "worker.w1", "failed after checkpoint")
	require.NoError(t, h.runActor.ReconcileNibTerminalReceipts(h.ctx))

	fake.setGetTaskErrFor(w1.TaskID, &nibclient.APIError{Code: "TASK_NOT_FOUND", Message: "task expired"})
	resp, err := h.runActor.ForceSucceedNode(h.ctx, &run.ForceSucceedNodeReq{
		NodeAddr: "worker.w1", Reason: issue158Reason,
	})
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.True(t, resp.Succeeded, "force-succeed should use persisted lineage when nib task expired: %s", resp.ErrorMessage)
	assert.Equal(t, issue158FinalSHA, resp.CommitSHA)
	assert.Equal(t, seq, resp.CheckpointSeq)
}

func TestIssue158ForceSucceedAsyncStaysPendingUntilWorkRefConfirmed(t *testing.T) {
	fake := newIssue157NibClient()
	h := startIssue157Run(t, "run-158-async-pending", fake)
	failIssue157Node(t, h, fake, "worker.w1", "qc exhausted")
	const seq = uint64(4)
	blobKey := issue158BlobKey(h.runID, "worker.w1", seq)
	issue158PutCheckpoint(t, h, fake, qcNodeSummary(t, h, "worker.w1").TaskID, blobKey, seq, issue158FinalSHA)
	issue158PutVerifiedMarker(t, h, blobKey, seq, issue158FinalSHA)
	require.NoError(t, h.runActor.ReconcileNibTerminalReceipts(h.ctx))

	pub := &relayAsyncPublisher{}
	disp := &captureTaskDispatcher{autoAnchor: true, holdWorkPromotions: true}
	h.useAsyncTaskDispatcher(t, pub, nil, disp)
	disp.invoker = &run.LocalRunCallbackInvoker{Actor: h.runActor}

	eventMark := len(h.events.eventsSnapshot())
	resp, err := h.runActor.ForceSucceedNode(h.ctx, &run.ForceSucceedNodeReq{
		NodeAddr: "worker.w1", Reason: issue158Reason,
	})
	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.True(t, resp.Pending, "async force-succeed must report pending until promotion confirms")
	assert.False(t, resp.Succeeded)
	assert.NotEqual(t, run.StatusSucceeded, qcNodeSummary(t, h, "worker.w1").Status)
	assert.False(t, hasEventSince(h.events.eventsSnapshot(), eventMark, func(p map[string]any) bool {
		return p["kind"] == "node_force_accepted"
	}), "audit event must not publish before promotion confirmation")

	h.pumpAsync(t, "force_succeed_pending")
	publishes := promotionTasksOfKind(disp.gitTasks(), run.GitOpPublishWorkPromotion)
	require.Len(t, publishes, 1)
	assert.Equal(t, issue158FinalSHA, publishes[0].BaseSHA)

	again, err := h.runActor.ForceSucceedNode(h.ctx, &run.ForceSucceedNodeReq{
		NodeAddr: "worker.w1", Reason: issue158Reason,
	})
	require.NoError(t, err)
	require.NotNil(t, again)
	assert.True(t, again.Pending, "retry while promotion is pending must not report already_succeeded")
	assert.False(t, again.AlreadySucceeded)
	assert.False(t, again.Succeeded)

	// Failed push keeps the operation pending and retryable.
	_, err = h.runActor.OnGitTaskResult(h.ctx, &run.GitTaskResultReq{
		RunID:        h.runID,
		NodeAddr:     "worker.w1",
		Kind:         publishes[0].Kind,
		Token:        publishes[0].Token,
		Ref:          publishes[0].Ref,
		BaseSHA:      publishes[0].BaseSHA,
		ResolvedSHA:  "",
		ErrorMessage: "remote rejected push",
		OccurredAt:   time.Now().UTC(),
	})
	require.NoError(t, err)
	h.pumpAsync(t, "force_succeed_failed_push")
	assert.NotEqual(t, run.StatusSucceeded, qcNodeSummary(t, h, "worker.w1").Status,
		"failed promotion must not mark the node succeeded")
	assert.False(t, hasEventSince(h.events.eventsSnapshot(), eventMark, func(p map[string]any) bool {
		return p["kind"] == "node_force_accepted"
	}), "failed promotion must not publish force-accepted audit")

	// The retry reconciles the abandoned in-flight lease; confirming the remote does not
	// hold the checkpoint SHA schedules a fresh publish that can then succeed.
	h.clock.Advance(run.GitOpInFlightGrace + time.Second)
	h.pumpAsync(t, "force_succeed_retry")
	reconciles := promotionTasksOfKind(disp.gitTasks(), run.GitOpReconcileWorkPromotion)
	require.Len(t, reconciles, 1)
	_, err = h.runActor.OnGitTaskResult(h.ctx, &run.GitTaskResultReq{
		RunID:       h.runID,
		NodeAddr:    "worker.w1",
		Kind:        reconciles[0].Kind,
		Token:       reconciles[0].Token,
		Ref:         reconciles[0].Ref,
		BaseSHA:     reconciles[0].BaseSHA,
		ResolvedSHA: "",
		OccurredAt:  time.Now().UTC(),
	})
	require.NoError(t, err)
	h.pumpAsync(t, "force_succeed_reconciled")
	publishes = promotionTasksOfKind(disp.gitTasks(), run.GitOpPublishWorkPromotion)
	require.Len(t, publishes, 2)
	pubReq := publishes[1]
	repo := "https://github.com/example/sofa.git"
	h.gitAdapter.setBranchSHA(repo, pubReq.Ref, issue158FinalSHA)
	_, err = h.runActor.OnGitTaskResult(h.ctx, &run.GitTaskResultReq{
		RunID:       h.runID,
		NodeAddr:    "worker.w1",
		Kind:        pubReq.Kind,
		Token:       pubReq.Token,
		Ref:         pubReq.Ref,
		BaseSHA:     pubReq.BaseSHA,
		ResolvedSHA: issue158FinalSHA,
		OccurredAt:  time.Now().UTC(),
	})
	require.NoError(t, err)
	h.pumpAsync(t, "force_succeed_confirmed")

	assert.Equal(t, run.StatusSucceeded, qcNodeSummary(t, h, "worker.w1").Status)
	events := h.events.eventsSnapshot()
	assert.True(t, hasEventSince(events, eventMark, func(p map[string]any) bool {
		return p["kind"] == "node_force_accepted" && p["node_addr"] == "worker.w1"
	}), "audit event must publish after promotion confirms")

	confirmed, err := h.runActor.ForceSucceedNode(h.ctx, &run.ForceSucceedNodeReq{
		NodeAddr: "worker.w1", Reason: issue158Reason,
	})
	require.NoError(t, err)
	require.NotNil(t, confirmed)
	assert.True(t, confirmed.Succeeded)
	assert.True(t, confirmed.AlreadySucceeded)
	assert.Equal(t, issue158FinalSHA, confirmed.CommitSHA)
}

func TestIssue158ForceSucceedSyncFailureRemainsPendingRetryable(t *testing.T) {
	fake := newIssue157NibClient()
	h := startIssue157Run(t, "run-158-sync-pending", fake)
	failIssue157Node(t, h, fake, "worker.w1", "qc exhausted")
	const seq = uint64(4)
	blobKey := issue158BlobKey(h.runID, "worker.w1", seq)
	issue158PutCheckpoint(t, h, fake, qcNodeSummary(t, h, "worker.w1").TaskID, blobKey, seq, issue158FinalSHA)
	issue158PutVerifiedMarker(t, h, blobKey, seq, issue158FinalSHA)
	h.gitAdapter.anchorErr = errors.New("push rejected by remote")

	eventMark := len(h.events.eventsSnapshot())
	resp, err := h.runActor.ForceSucceedNode(h.ctx, &run.ForceSucceedNodeReq{
		NodeAddr: "worker.w1", Reason: issue158Reason,
	})
	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.True(t, resp.Pending, "unconfirmed sync promotion must return pending")
	assert.False(t, resp.Succeeded)
	assert.NotEqual(t, run.StatusSucceeded, qcNodeSummary(t, h, "worker.w1").Status)
	assert.False(t, hasEventSince(h.events.eventsSnapshot(), eventMark, func(p map[string]any) bool {
		return p["kind"] == "node_force_accepted"
	}))
}

func TestIssue158ForceSucceedOverrideClearedOnRerun(t *testing.T) {
	fake := newIssue157NibClient()
	h := startIssue157Run(t, "run-158-rerun", fake)
	failIssue157Node(t, h, fake, "worker.w1", "qc exhausted")
	const seq = uint64(4)
	blobKey := issue158BlobKey(h.runID, "worker.w1", seq)
	issue158PutCheckpoint(t, h, fake, qcNodeSummary(t, h, "worker.w1").TaskID, blobKey, seq, issue158FinalSHA)
	issue158PutVerifiedMarker(t, h, blobKey, seq, issue158FinalSHA)
	resp, err := h.runActor.ForceSucceedNode(h.ctx, &run.ForceSucceedNodeReq{
		NodeAddr: "worker.w1", Reason: issue158Reason,
	})
	require.NoError(t, err)
	require.True(t, resp.Succeeded, resp.ErrorMessage)
	require.True(t, qcNodeSummary(t, h, "worker.w1").ForceAccepted)

	_, err = h.runActor.RerunNode(h.ctx, &run.RerunNodeReq{
		NodeAddr: "worker.w1", Reason: "fresh generation",
	})
	require.NoError(t, err)
	after := qcNodeSummary(t, h, "worker.w1")
	assert.False(t, after.ForceAccepted, "rerun must clear the current-execution override")
	assert.Empty(t, after.ForceAcceptCheckpointSHA)
	assert.Empty(t, after.ForceAcceptReason)

	fresh := qcNodeSummary(t, h, "worker.w1")
	_, err = h.runActor.OnNodeEvent(h.ctx, &run.NodeEventNotification{
		RunID: h.runID, NodeAddr: "worker.w1", Epoch: fresh.CurrentEpoch, Status: run.StatusSucceeded,
	})
	require.NoError(t, err)
	final := qcNodeSummary(t, h, "worker.w1")
	assert.Equal(t, run.StatusSucceeded, final.Status)
	assert.False(t, final.ForceAccepted, "fresh ordinary success must not be reported force-accepted")
	idem, err := h.runActor.ForceSucceedNode(h.ctx, &run.ForceSucceedNodeReq{
		NodeAddr: "worker.w1", Reason: issue158Reason,
	})
	require.NoError(t, err)
	require.NotNil(t, idem)
	assert.True(t, idem.AlreadySucceeded)
	assert.False(t, idem.ForceAccepted)
	assert.Empty(t, idem.CheckpointSHA)
}

var _ = model.TaskStatusFailed
var _ = git.WorkBranchName
