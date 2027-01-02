package run_test

import (
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestIssue212FreshActorCannotBypassCommittingDivergeFence pins the saveStateLockedPtr fail-closed
// invariant for a freshly activated RunActor instance. After a Dapr placement re-activation the
// new instance's in-memory fence mirror is empty, while a committing diverge reservation may still
// be durable in the state store. A global pause skips the explicit manual-pause fence check, so the
// final durable save guard must load the reservation and reject the write instead of advancing the
// fenced source.
func TestIssue212FreshActorCannotBypassCommittingDivergeFence(t *testing.T) {
	fake := newIssue157NibClient()
	h := startIssue157Run(t, "run-212-diverge-fresh-actor", fake)
	before, err := h.runActor.GetRunState(h.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	require.NotEmpty(t, before.RunID)

	const childRunID = "run-212-diverge-fresh-actor-child"
	begin, err := h.runActor.BeginDivergeAdmission(h.ctx, &run.DivergeAdmissionReq{
		ChildRunID: childRunID,
	})
	require.NoError(t, err)
	require.True(t, begin.Accepted, begin.ErrorMessage)
	commit, err := h.runActor.CommitDivergeAdmission(h.ctx, &run.DivergeAdmissionReq{
		Token:      begin.Token,
		ChildRunID: childRunID,
	})
	require.NoError(t, err)
	require.True(t, commit.Accepted, commit.ErrorMessage)

	// Simulate a placement re-activation: same durable state store, new RunActor instance whose
	// fence mirror has not been loaded yet.
	fresh := run.NewRunActor(run.RunOptions{Clock: h.clock.Now})
	fresh.SetID(h.runID)
	fresh.SetStateManager(h.runSM)

	_, pauseErr := fresh.PauseRun(h.ctx, &run.PauseRunReq{
		PauseSource: run.PauseSourceGlobal,
		Generation:  1,
	})
	require.Error(t, pauseErr, "a fresh actor instance must fail closed on the durable committing fence")
	assert.ErrorIs(t, pauseErr, run.ErrRunConflict)

	after, err := h.runActor.GetRunState(h.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	assert.Equal(t, before.Revision, after.Revision, "blocked global pause must not advance the fenced source revision")
	assert.Equal(t, before.Status, after.Status, "blocked global pause must not change the fenced source status")

	released, err := h.runActor.ReleaseDivergeAdmission(h.ctx, &run.DivergeAdmissionReq{
		Token:      begin.Token,
		ChildRunID: childRunID,
	})
	require.NoError(t, err)
	require.True(t, released.Accepted)

	// A later activation observes the durable release and can apply the global pause normally.
	afterRelease := run.NewRunActor(run.RunOptions{Clock: h.clock.Now})
	afterRelease.SetID(h.runID)
	afterRelease.SetStateManager(h.runSM)
	paused, err := afterRelease.PauseRun(h.ctx, &run.PauseRunReq{
		PauseSource: run.PauseSourceGlobal,
		Generation:  1,
	})
	require.NoError(t, err)
	require.NotNil(t, paused)
	assert.True(t, paused.Paused || paused.Status == run.RunStatusPausing,
		"global pause must proceed once the committing fence is released")
}

// TestIssue212InFlightReconcileDefersAfterCommittingDivergeFence proves an already-entered
// reconcile pass cannot dispatch the source after a diverge admission commits its fence. The pass
// is parked while loading the plan archive (after enterReconcile), the fence commits, and the pass
// must return a retryable conflict with zero dispatches instead of acting on the stale snapshot.
func TestIssue212InFlightReconcileDefersAfterCommittingDivergeFence(t *testing.T) {
	fake := newIssue157NibClient()
	source := startIssue157Run(t, "run-212-diverge-inflight-reconcile", fake)
	before, err := source.runActor.GetRunState(source.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)

	entered := make(chan struct{})
	release := make(chan struct{})
	blocking := &issue212BlockingBlobStore{
		Store:    source.blobStore,
		blockKey: "runs/" + source.runID + "/plan/plan.sofaplan",
		entered:  entered,
		release:  release,
	}
	// A fresh instance over the same durable state store has no cached archive, so the reconcile
	// pass must load the plan from the shared blob store and can be parked in flight.
	fresh := newRunHarnessTunedWithDeps(t, source.runID, &sharedRunDeps{
		blobStore:  source.blobStore,
		gitAdapter: source.gitAdapter,
	}, func(opts *run.RunOptions) {
		opts.BlobStore = blocking
		opts.Clock = source.clock.Now
	})
	fresh.runActor.SetStateManager(source.runSM)

	done := make(chan *run.ReconcileResp, 1)
	errCh := make(chan error, 1)
	go func() {
		resp, recErr := fresh.runActor.Reconcile(source.ctx, &run.ReconcileReq{Reason: "diverge_fence_window"})
		done <- resp
		errCh <- recErr
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("reconcile pass never reached the plan archive load")
	}

	const childRunID = "run-212-diverge-inflight-reconcile-child"
	begin, err := fresh.runActor.BeginDivergeAdmission(source.ctx, &run.DivergeAdmissionReq{
		ChildRunID: childRunID,
	})
	require.NoError(t, err)
	require.True(t, begin.Accepted, begin.ErrorMessage)
	commit, err := fresh.runActor.CommitDivergeAdmission(source.ctx, &run.DivergeAdmissionReq{
		Token:      begin.Token,
		ChildRunID: childRunID,
	})
	require.NoError(t, err)
	require.True(t, commit.Accepted, commit.ErrorMessage)

	close(release)
	resp := <-done
	require.NoError(t, <-errCh)
	require.NotNil(t, resp)
	assert.Equal(t, run.ErrCodeConflict, resp.ErrorCode,
		"an in-flight reconcile pass must defer after the source fence commits")
	assert.Zero(t, resp.DispatchedNodes, "a fenced reconcile pass must not dispatch any node")

	after, err := source.runActor.GetRunState(source.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	assert.Equal(t, before.Revision, after.Revision, "the fenced in-flight reconcile must not advance the source revision")
	assert.Equal(t, before.Status, after.Status)

	released, err := fresh.runActor.ReleaseDivergeAdmission(source.ctx, &run.DivergeAdmissionReq{
		Token:      begin.Token,
		ChildRunID: childRunID,
	})
	require.NoError(t, err)
	require.True(t, released.Accepted)
}
