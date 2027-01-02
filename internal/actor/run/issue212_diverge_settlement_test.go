package run_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type issue212DivergeReservationJSON struct {
	Token       string `json:"token"`
	TargetRunID string `json:"target_run_id"`
	ChildRunID  string `json:"child_run_id"`
	Phase       string `json:"phase"`
}

type issue212DivergeAdmissionsJSON struct {
	Reservations map[string]issue212DivergeReservationJSON `json:"reservations"`
}

type issue212DivergeAbandonedJSON struct {
	Tokens map[string]time.Time `json:"tokens"`
}

func issue212ReadReservations(t *testing.T, sm *memoryStateManager) map[string]issue212DivergeReservationJSON {
	t.Helper()
	ok, err := sm.Contains(context.Background(), "diverge_admissions_v1")
	require.NoError(t, err)
	if !ok {
		return map[string]issue212DivergeReservationJSON{}
	}
	var out issue212DivergeAdmissionsJSON
	require.NoError(t, sm.Get(context.Background(), "diverge_admissions_v1", &out))
	if out.Reservations == nil {
		return map[string]issue212DivergeReservationJSON{}
	}
	return out.Reservations
}

func issue212ReadAbandoned(t *testing.T, sm *memoryStateManager) map[string]time.Time {
	t.Helper()
	ok, err := sm.Contains(context.Background(), "diverge_abandoned_v1")
	require.NoError(t, err)
	if !ok {
		return map[string]time.Time{}
	}
	var out issue212DivergeAbandonedJSON
	raw, getErr := func() ([]byte, error) {
		sm.mu.Lock()
		defer sm.mu.Unlock()
		data, found := sm.persisted["diverge_abandoned_v1"]
		if !found {
			return nil, errors.New("tombstone state missing")
		}
		return append([]byte(nil), data...), nil
	}()
	require.NoError(t, getErr)
	require.NoError(t, json.Unmarshal(raw, &out))
	if out.Tokens == nil {
		return map[string]time.Time{}
	}
	return out.Tokens
}

func issue212FailedNodeHarnessWithTune(
	t *testing.T,
	runID string,
	fake *issue157NibClient,
	tune func(*run.RunOptions),
) *runHarness {
	t.Helper()
	h := newRunHarnessTunedWithDeps(t, runID, nil, func(opts *run.RunOptions) {
		opts.NodeController = nil
		opts.NibBridge = run.NewNibTaskBridge(fake, func() time.Time { return time.Now().UTC() })
		if tune != nil {
			tune(opts)
		}
	})
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, runID, map[string]string{
		"main.sofa.hcl": issue157ThreeWorkerPlan,
	})
	_, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{
		RunID:       runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)
	failed := failIssue157Node(t, h, fake, "worker.w1", "first failure")
	blobKey := "runs/" + h.runID + "/checkpoints/worker.w1/seq-000006.json"
	digest, key := putIssue157Checkpoint(t, h, blobKey, 6)
	fake.setCheckpoint(failed.TaskID, issue157Checkpoint{seq: 6, digest: digest, blobKey: key})
	return h
}

func TestIssue212ExpiredCommittingFenceIsNotPrunedByFreshActivationOrBegin(t *testing.T) {
	fake := newIssue157NibClient()
	source := issue212FailedNodeHarnessWithTune(t, "run-212-expired-commit-prune", fake, nil)
	before, err := source.runActor.GetRunState(source.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)

	const childRunID = "run-212-expired-commit-prune-child"
	begin, err := source.runActor.BeginDivergeAdmission(source.ctx, &run.DivergeAdmissionReq{
		NodeAddr:           "worker.w1",
		ChildRunID:         childRunID,
		ExpectedStatus:     string(run.StatusFailed),
		ExpectedGeneration: 1,
		ExpectedRevision:   before.Revision,
	})
	require.NoError(t, err)
	require.True(t, begin.Accepted, begin.ErrorMessage)
	commit, err := source.runActor.CommitDivergeAdmission(source.ctx, &run.DivergeAdmissionReq{
		Token:      begin.Token,
		ChildRunID: childRunID,
	})
	require.NoError(t, err)
	require.True(t, commit.Accepted, commit.ErrorMessage)

	source.clock.Advance(11 * time.Minute)
	fresh := run.NewRunActor(run.RunOptions{Clock: source.clock.Now})
	fresh.SetID(source.runID)
	fresh.SetStateManager(source.runSM)
	woken, wakeErr := fresh.WakeFailedNode(source.ctx, &run.WakeFailedNodeReq{
		NodeAddr: "worker.w1",
		Reason:   "fresh activation must not bypass the expired committing fence",
	})
	require.NoError(t, wakeErr)
	require.NotNil(t, woken)
	assert.False(t, woken.Accepted, "fresh activation without child settlement must fail closed")
	assert.Equal(t, run.ErrCodeConflict, woken.ErrorCode)
	assert.Equal(t, run.ErrCodeInvalidState, woken.StableCode)
	require.NotNil(t, woken.ErrorMeta)
	require.NotNil(t, woken.ErrorMeta.Retryable)
	assert.True(t, *woken.ErrorMeta.Retryable)
	afterWake := issue212ReadReservations(t, source.runSM)
	require.Contains(t, afterWake, begin.Token)
	assert.Equal(t, "committing", afterWake[begin.Token].Phase)
	assert.Equal(t, childRunID, afterWake[begin.Token].TargetRunID)
	unchanged, err := source.runActor.GetRunState(source.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	assert.Equal(t, before.Revision, unchanged.Revision, "blocked resume must not advance the fenced source")

	again, err := fresh.BeginDivergeAdmission(source.ctx, &run.DivergeAdmissionReq{
		NodeAddr:           "worker.w1",
		ChildRunID:         childRunID,
		ExpectedStatus:     string(run.StatusFailed),
		ExpectedGeneration: 1,
		ExpectedRevision:   before.Revision,
	})
	require.NoError(t, err)
	require.NotNil(t, again)
	assert.False(t, again.Accepted, "later Begin without authoritative settlement must not prune the fence")
	assert.Equal(t, run.ErrCodeConflict, again.ErrorCode)
	require.NotNil(t, again.ErrorMeta)
	require.NotNil(t, again.ErrorMeta.Retryable)
	assert.True(t, *again.ErrorMeta.Retryable)
	afterBegin := issue212ReadReservations(t, source.runSM)
	require.Contains(t, afterBegin, begin.Token)
	assert.Equal(t, "committing", afterBegin[begin.Token].Phase)
	assert.Len(t, afterBegin, 1)
}

func TestIssue212ExpiredCommittingFenceSettlementAbandonsDelayedChild(t *testing.T) {
	const sourceRunID = "run-212-settle-abandon-source"
	const childRunID = "run-212-settle-abandon-child"
	var childActor *run.RunActor
	fake := newIssue157NibClient()
	source := issue212FailedNodeHarnessWithTune(t, sourceRunID, fake, func(opts *run.RunOptions) {
		opts.DivergeAdmissionSettler = func(ctx context.Context, targetRunID, token string) (*run.DivergeAdmissionSettleResp, error) {
			if childActor == nil {
				return nil, errors.New("child actor not ready")
			}
			assert.Equal(t, childRunID, targetRunID)
			return childActor.SettleDivergeAdmission(ctx, &run.DivergeAdmissionSettleReq{
				Token:       token,
				SourceRunID: sourceRunID,
			})
		}
	})
	state, err := source.runActor.GetRunState(source.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	commitCommitted := make(chan struct{})
	releaseCommit := make(chan struct{})
	child, meta := issue212DivergeChildHarness(t, source, childRunID, func(opts *run.RunOptions) {
		opts.DivergeAdmissionCommitter = func(ctx context.Context, commit *run.DivergeAdmissionCommit) (*run.DivergeAdmissionResp, error) {
			resp, commitErr := source.runActor.CommitDivergeAdmission(ctx, &run.DivergeAdmissionReq{
				Token:      commit.Token,
				ChildRunID: commit.ChildRunID,
			})
			if commitErr == nil && resp != nil && resp.Accepted {
				close(commitCommitted)
				<-releaseCommit
			}
			return resp, commitErr
		}
	})
	childActor = child.runActor

	begin, err := source.runActor.BeginDivergeAdmission(source.ctx, &run.DivergeAdmissionReq{
		NodeAddr:           "worker.w1",
		ChildRunID:         childRunID,
		ExpectedStatus:     string(run.StatusFailed),
		ExpectedGeneration: 1,
		ExpectedRevision:   state.Revision,
	})
	require.NoError(t, err)
	require.True(t, begin.Accepted, begin.ErrorMessage)
	startResp, startErr := issue212StartChildDiverge(t, child, meta, source, begin, childRunID)
	select {
	case <-commitCommitted:
	case <-time.After(5 * time.Second):
		t.Fatal("child never committed the source diverge fence")
	}

	beforeInstall, err := child.runActor.GetRunState(child.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	assert.Equal(t, run.ErrCodeNotFound, beforeInstall.ErrorCode)

	source.clock.Advance(11 * time.Minute)
	resumed, err := source.runActor.ResumeFailedNode(source.ctx, &run.ResumeFailedNodeReq{
		NodeAddr:           "worker.w1",
		Message:            "resume after expired diverge settlement",
		GuidanceID:         "guidance-after-abandon",
		ExpectedStatus:     string(run.StatusFailed),
		ExpectedGeneration: 1,
	})
	require.NoError(t, err)
	require.True(t, resumed.Accepted, resumed.ErrorMessage)
	assert.Empty(t, issue212ReadReservations(t, source.runSM), "source must unfreeze after authoritative abandonment")
	abandoned := issue212ReadAbandoned(t, child.runSM)
	assert.Contains(t, abandoned, begin.Token, "child must durably record the abandoned tombstone")

	close(releaseCommit)
	resp := <-startResp
	require.NoError(t, <-startErr)
	require.NotNil(t, resp)
	assert.False(t, resp.Accepted, "delayed child must refuse to admit after authoritative settlement")
	assert.Equal(t, run.ErrCodeConflict, resp.ErrorCode)
	assert.Equal(t, run.ErrCodeInvalidState, resp.StableCode)
	require.NotNil(t, resp.ErrorMeta)
	require.NotNil(t, resp.ErrorMeta.Retryable)
	assert.False(t, *resp.ErrorMeta.Retryable)

	hasChildState, err := child.runSM.Contains(child.ctx, "run_actor_v1")
	require.NoError(t, err)
	assert.False(t, hasChildState, "abandoned child must persist zero stale run state")
	childState, err := child.runActor.GetRunState(child.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	assert.Equal(t, run.ErrCodeNotFound, childState.ErrorCode)
}

func TestIssue212ExpiredCommittingFenceSettlementHonorsAdmittedChild(t *testing.T) {
	const sourceRunID = "run-212-settle-admitted-source"
	const childRunID = "run-212-settle-admitted-child"
	var childActor *run.RunActor
	fake := newIssue157NibClient()
	source := issue212FailedNodeHarnessWithTune(t, sourceRunID, fake, func(opts *run.RunOptions) {
		opts.DivergeAdmissionSettler = func(ctx context.Context, targetRunID, token string) (*run.DivergeAdmissionSettleResp, error) {
			if childActor == nil {
				return nil, errors.New("child actor not ready")
			}
			assert.Equal(t, childRunID, targetRunID)
			return childActor.SettleDivergeAdmission(ctx, &run.DivergeAdmissionSettleReq{
				Token:       token,
				SourceRunID: sourceRunID,
			})
		}
	})
	state, err := source.runActor.GetRunState(source.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	child, meta := issue212DivergeChildHarness(t, source, childRunID, func(opts *run.RunOptions) {
		opts.DivergeAdmissionReleaser = func(context.Context, *run.DivergeAdmissionCommit) (*run.DivergeAdmissionResp, error) {
			return &run.DivergeAdmissionResp{Accepted: true}, nil
		}
	})
	childActor = child.runActor

	begin, err := source.runActor.BeginDivergeAdmission(source.ctx, &run.DivergeAdmissionReq{
		NodeAddr:           "worker.w1",
		ChildRunID:         childRunID,
		ExpectedStatus:     string(run.StatusFailed),
		ExpectedGeneration: 1,
		ExpectedRevision:   state.Revision,
	})
	require.NoError(t, err)
	require.True(t, begin.Accepted, begin.ErrorMessage)
	startResp, startErr := issue212StartChildDiverge(t, child, meta, source, begin, childRunID)
	require.True(t, (<-startResp).Accepted)
	require.NoError(t, <-startErr)

	reservations := issue212ReadReservations(t, source.runSM)
	require.Contains(t, reservations, begin.Token, "lost ReleaseDivergeAdmission must leave the committing fence")
	assert.Equal(t, "committing", reservations[begin.Token].Phase)
	admitted, err := child.runActor.GetRunState(child.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	assert.NotEqual(t, run.ErrCodeNotFound, admitted.ErrorCode)

	source.clock.Advance(11 * time.Minute)
	resumed, err := source.runActor.ResumeFailedNode(source.ctx, &run.ResumeFailedNodeReq{
		NodeAddr:           "worker.w1",
		ExpectedStatus:     string(run.StatusFailed),
		ExpectedGeneration: 1,
	})
	require.NoError(t, err)
	require.True(t, resumed.Accepted, resumed.ErrorMessage)
	assert.Empty(t, issue212ReadReservations(t, source.runSM), "admitted child settlement must unfreeze the source")
	stillAdmitted, err := child.runActor.GetRunState(child.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	assert.NotEqual(t, run.ErrCodeNotFound, stillAdmitted.ErrorCode, "admitted child must remain intact")
}

func TestIssue212ExpiredCommittingFenceSettlementFailsClosed(t *testing.T) {
	t.Run("unreachable child", func(t *testing.T) {
		fake := newIssue157NibClient()
		settleCalls := 0
		source := issue212FailedNodeHarnessWithTune(t, "run-212-settle-unreachable", fake, func(opts *run.RunOptions) {
			opts.DivergeAdmissionSettler = func(context.Context, string, string) (*run.DivergeAdmissionSettleResp, error) {
				settleCalls++
				return nil, errors.New("child actor unreachable")
			}
		})
		state, err := source.runActor.GetRunState(source.ctx, &run.GetRunStateReq{})
		require.NoError(t, err)
		const childRunID = "run-212-settle-unreachable-child"
		begin, err := source.runActor.BeginDivergeAdmission(source.ctx, &run.DivergeAdmissionReq{
			NodeAddr:           "worker.w1",
			ChildRunID:         childRunID,
			ExpectedStatus:     string(run.StatusFailed),
			ExpectedGeneration: 1,
			ExpectedRevision:   state.Revision,
		})
		require.NoError(t, err)
		require.True(t, begin.Accepted, begin.ErrorMessage)
		commit, err := source.runActor.CommitDivergeAdmission(source.ctx, &run.DivergeAdmissionReq{
			Token:      begin.Token,
			ChildRunID: childRunID,
		})
		require.NoError(t, err)
		require.True(t, commit.Accepted, commit.ErrorMessage)
		source.clock.Advance(11 * time.Minute)

		blocked, err := source.runActor.ResumeFailedNode(source.ctx, &run.ResumeFailedNodeReq{
			NodeAddr:           "worker.w1",
			ExpectedStatus:     string(run.StatusFailed),
			ExpectedGeneration: 1,
		})
		require.NoError(t, err)
		require.NotNil(t, blocked)
		assert.False(t, blocked.Accepted)
		assert.Equal(t, run.ErrCodeConflict, blocked.ErrorCode)
		assert.Equal(t, run.ErrCodeInvalidState, blocked.StableCode)
		require.NotNil(t, blocked.ErrorMeta)
		require.NotNil(t, blocked.ErrorMeta.Retryable)
		assert.True(t, *blocked.ErrorMeta.Retryable)
		assert.Equal(t, 1, settleCalls, "source must attempt authoritative child settlement")
		reservations := issue212ReadReservations(t, source.runSM)
		require.Contains(t, reservations, begin.Token)
		assert.Equal(t, "committing", reservations[begin.Token].Phase)
		assert.Equal(t, run.StatusFailed, qcNodeSummary(t, source, "worker.w1").Status)
	})

	t.Run("nil client", func(t *testing.T) {
		fake := newIssue157NibClient()
		source := issue212FailedNodeHarnessWithTune(t, "run-212-settle-nil-client", fake, nil)
		state, err := source.runActor.GetRunState(source.ctx, &run.GetRunStateReq{})
		require.NoError(t, err)
		const childRunID = "run-212-settle-nil-client-child"
		begin, err := source.runActor.BeginDivergeAdmission(source.ctx, &run.DivergeAdmissionReq{
			NodeAddr:           "worker.w1",
			ChildRunID:         childRunID,
			ExpectedStatus:     string(run.StatusFailed),
			ExpectedGeneration: 1,
			ExpectedRevision:   state.Revision,
		})
		require.NoError(t, err)
		require.True(t, begin.Accepted, begin.ErrorMessage)
		commit, err := source.runActor.CommitDivergeAdmission(source.ctx, &run.DivergeAdmissionReq{
			Token:      begin.Token,
			ChildRunID: childRunID,
		})
		require.NoError(t, err)
		require.True(t, commit.Accepted, commit.ErrorMessage)
		source.clock.Advance(11 * time.Minute)

		fresh := run.NewRunActor(run.RunOptions{Clock: source.clock.Now})
		fresh.SetID(source.runID)
		fresh.SetStateManager(source.runSM)
		reconciled, err := fresh.Reconcile(source.ctx, &run.ReconcileReq{Reason: "expired_fence_nil_client"})
		require.NoError(t, err)
		require.NotNil(t, reconciled)
		assert.Equal(t, run.ErrCodeConflict, reconciled.ErrorCode)
		reservations := issue212ReadReservations(t, source.runSM)
		require.Contains(t, reservations, begin.Token)
		assert.Equal(t, "committing", reservations[begin.Token].Phase)
		after, err := fresh.GetRunState(source.ctx, &run.GetRunStateReq{})
		require.NoError(t, err)
		assert.Equal(t, state.Revision, after.Revision, "failed settlement must not advance the frozen source")
	})
}
