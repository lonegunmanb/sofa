package run

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/mergeapi"
	"github.com/lonegunmanb/sofa/internal/git/substrate"
	"github.com/lonegunmanb/sofa/internal/legacy/node"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/nib/protocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stopProbeMergeController accepts every candidate as already completed so the enqueue fold
// reaches the success path without a merge-state round trip.
type stopProbeMergeController struct {
	calls int
}

func (c *stopProbeMergeController) EnqueueCandidate(context.Context, string, string, *mergeapi.EnqueueCandidateReq) (*mergeapi.EnqueueCandidateResp, error) {
	c.calls++
	return &mergeapi.EnqueueCandidateResp{
		Accepted: true,
		Ticket: mergeapi.CandidateTicket{
			Status:          mergeapi.TicketStatusCompleted,
			LatestTargetSHA: "2222222222222222222222222222222222222222",
		},
	}, nil
}

func (*stopProbeMergeController) CancelByRun(context.Context, string, string, *mergeapi.CancelByRunReq) (*mergeapi.CancelByRunResp, error) {
	return &mergeapi.CancelByRunResp{}, nil
}

func (*stopProbeMergeController) GetMergeState(context.Context, string, string) (*mergeapi.GetMergeStateResp, error) {
	return &mergeapi.GetMergeStateResp{}, nil
}

func (*stopProbeMergeController) Recover(context.Context, string, string, *mergeapi.RecoverReq) (*mergeapi.RecoverResp, error) {
	return &mergeapi.RecoverResp{}, nil
}

func newEnqueueStopProbeRun(t *testing.T, ctrl MergeController) (*RunActor, persistedRunState) {
	t.Helper()
	const runID = "run-enqueue-stop"
	sm := newProbeStateManager()
	st := persistedRunState{
		RunID:  runID,
		Status: RunStatusRunning,
		Nodes: map[string]*nodeStateRecord{
			"merge.top": {
				Address:          "merge.top",
				CanonicalAddress: "merge.top",
				Kind:             "merge",
				Status:           node.StatusRunning,
				CurrentEpoch:     1,
				MergeCandidates:  map[string]MergeCandidateTrack{},
				EnqueuedSources:  map[string]string{},
			},
		},
	}
	sm.seed(t, runStateKey, st)
	a := newProbeRunActor(t, runID, sm, RunOptions{
		Clock:           func() time.Time { return time.Unix(1700000000, 0).UTC() },
		MergeController: ctrl,
	})
	return a, st
}

func enqueueStopProbePlan(sources ...string) *reconcilePlanResult {
	enqueues := make([]enqueueMergeAction, 0, len(sources))
	for _, source := range sources {
		enqueues = append(enqueues, enqueueMergeAction{
			mergeCanonAddr: "merge.top",
			sourceCanon:    source,
			sourceEpoch:    1,
			repoURL:        "https://example.com/repo.git",
			targetBranch:   "main",
			req:            &mergeapi.EnqueueCandidateReq{},
		})
	}
	return &reconcilePlanResult{enqueues: enqueues}
}

// TestRunActor_ApplyReconcileEnqueues_StopAfterFirstKeepsOneRPC pins the base ordering contract:
// after a terminal dispatch failure the reconcile pass still performs exactly one EnqueueCandidate
// RPC and reports its folded enqueue before returning the failure.
func TestRunActor_ApplyReconcileEnqueues_StopAfterFirstKeepsOneRPC(t *testing.T) {
	t.Parallel()
	ctrl := &stopProbeMergeController{}
	a, st := newEnqueueStopProbeRun(t, ctrl)
	plan := enqueueStopProbePlan("worker.w1", "worker.w2")

	cur := st
	enqueued, failed := a.applyReconcileEnqueues(context.Background(), &cur, nil, plan, true)

	require.False(t, failed)
	assert.Equal(t, 1, ctrl.calls, "a failed dispatch must still submit exactly one queued merge candidate")
	assert.Equal(t, 1, enqueued)
	assert.Equal(t, "2222222222222222222222222222222222222222", cur.Nodes["merge.top"].CommitSHA)
}

// TestRunActor_ApplyReconcileEnqueues_HealthyPassDrainsQueue is the control: without a prior
// dispatch failure every queued candidate is submitted and folded.
func TestRunActor_ApplyReconcileEnqueues_HealthyPassDrainsQueue(t *testing.T) {
	t.Parallel()
	ctrl := &stopProbeMergeController{}
	a, st := newEnqueueStopProbeRun(t, ctrl)
	plan := enqueueStopProbePlan("worker.w1", "worker.w2")

	cur := st
	enqueued, failed := a.applyReconcileEnqueues(context.Background(), &cur, nil, plan, false)

	require.False(t, failed)
	assert.Equal(t, 2, ctrl.calls)
	assert.Equal(t, 2, enqueued)
}

// enqueueStopNodeController fails every dispatch so the reconcile pass takes the terminal
// dispatch-failure path while merge candidates are already queued.
type enqueueStopNodeController struct {
	NodeController
	mu     sync.Mutex
	starts []string
}

func (c *enqueueStopNodeController) StartOrResume(_ context.Context, _, canon string, _ *node.StartOrResumeReq) (*node.StartOrResumeResp, error) {
	c.mu.Lock()
	c.starts = append(c.starts, canon)
	c.mu.Unlock()
	return &node.StartOrResumeResp{Status: node.StatusFailed, ErrorMessage: "dispatch exploded"}, nil
}

func (c *enqueueStopNodeController) startCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.starts)
}

// enqueueStopHooks leaves SourcesKnown unset so the merge host streams its dependency-derived
// candidates instead of latching as a zero-candidate pass-through.
type enqueueStopHooks struct{ substrateHooks }

func (enqueueStopHooks) EvalMergeBase(_ context.Context, req EvalMergeRequest) (MergePolicy, error) {
	return MergePolicy{
		Name:      req.Node.Address,
		Upstream:  ResolvedUpstream{URL: "https://example.com/repo.git", Ref: "main", CommitSHA: substrateTestSHA},
		SourceURL: "https://example.com/repo.git",
	}, nil
}

func enqueueStopSuccessWorker(runID, address string) *nodeStateRecord {
	return &nodeStateRecord{
		Address:             address,
		CanonicalAddress:    address,
		Kind:                "worker",
		Status:              node.StatusSucceeded,
		CurrentEpoch:        1,
		WorkBranch:          "main",
		CandidateBranch:     "sofa/candidate/" + address,
		CommitSHA:           substrateTestSHA,
		BasedSource:         "main",
		BaseSHA:             substrateTestSHA,
		RepoURL:             "https://example.com/repo.git",
		BaseAnchorRef:       gitx.BaseBranchName(runBranchNamespaces, runID, address),
		BaseAnchorSHA:       substrateTestSHA,
		BaseAnchorPublished: true,
	}
}

// TestRunActorReconcileEnqueuesOneMergeAfterDispatchFailure pins the call-site contract of
// runReconcileIteration: even when a sibling dispatch terminally fails the run, the pass still
// performs exactly one EnqueueCandidate RPC, folds its ticket into the merge host, and reports the
// enqueue on the FAILED response. Skipping the enqueue phase behind `if !failed` breaks this.
func TestRunActorReconcileEnqueuesOneMergeAfterDispatchFailure(t *testing.T) {
	t.Parallel()
	const runID = "run-enqueue-callsite"
	const mergedTip = "2222222222222222222222222222222222222222"

	failing := &nodeStateRecord{
		Address:             "worker.fail",
		CanonicalAddress:    "worker.fail",
		Kind:                "worker",
		Status:              node.StatusPending,
		CurrentEpoch:        1,
		BasedSource:         "main",
		BaseSHA:             substrateTestSHA,
		RepoURL:             "https://example.com/repo.git",
		BaseAnchorRef:       gitx.BaseBranchName(runBranchNamespaces, runID, "worker.fail"),
		BaseAnchorSHA:       substrateTestSHA,
		BaseAnchorPublished: true,
	}
	mergeRec := &nodeStateRecord{
		Address:             "merge.top",
		CanonicalAddress:    "merge.top",
		Kind:                "merge",
		Status:              node.StatusPending,
		CurrentEpoch:        1,
		MergeEpoch:          1,
		BasedSource:         "main",
		BaseSHA:             substrateTestSHA,
		RepoURL:             "https://example.com/repo.git",
		BaseAnchorRef:       gitx.BaseBranchName(runBranchNamespaces, runID, "merge.top"),
		BaseAnchorSHA:       substrateTestSHA,
		BaseAnchorPublished: true,
		MergeCandidates:     map[string]MergeCandidateTrack{},
		EnqueuedSources:     map[string]string{},
	}
	st := persistedRunState{
		RunID:        runID,
		Namespace:    "default",
		Status:       RunStatusRunning,
		SeedsApplied: true,
		Nodes: map[string]*nodeStateRecord{
			"worker.w1":   enqueueStopSuccessWorker(runID, "worker.w1"),
			"worker.w2":   enqueueStopSuccessWorker(runID, "worker.w2"),
			"worker.fail": failing,
			"merge.top":   mergeRec,
		},
	}

	sm := newProbeStateManager()
	sm.seed(t, runStateKey, st)
	ctrl := &stopProbeMergeController{}
	nodeCtl := &enqueueStopNodeController{}
	a := newProbeRunActor(t, runID, sm, RunOptions{
		Clock:           func() time.Time { return time.Unix(1700000000, 0).UTC() },
		Hooks:           enqueueStopHooks{},
		NodeController:  nodeCtl,
		MergeController: ctrl,
	})
	p := substratePlan(t,
		substrateWorkerNode("worker.w1"),
		substrateWorkerNode("worker.w2"),
		substrateWorkerNode("worker.fail"),
		plan.NodeSpec{Address: "merge.top", Kind: "merge", Dependencies: []string{"worker.w1", "worker.w2"}},
	)
	a.cachedArchive = &plan.LoadedArchive{Plan: p}

	resp, err := a.Reconcile(context.Background(), &ReconcileReq{Reason: "test"})
	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, RunStatusFailed, resp.Status)
	assert.Equal(t, 1, resp.EnqueuedMerges, "the failure response must report the one enqueued merge")
	assert.Equal(t, 1, ctrl.calls, "a failed dispatch must still submit exactly one queued merge candidate")
	assert.Equal(t, 1, nodeCtl.startCount(), "only the pending worker is dispatched")

	a.mu.Lock()
	cur, exists, loadErr := a.loadStateLocked(context.Background())
	a.mu.Unlock()
	require.NoError(t, loadErr)
	require.True(t, exists)
	rec := cur.Nodes["merge.top"]
	require.NotNil(t, rec)
	assert.Equal(t, mergedTip, rec.CommitSHA, "the merge host absorbs the one accepted ticket")
	assert.Equal(t, mergedTip, rec.LatestTargetSHA)
	assert.Equal(t, protocol.MergeTrackMerged, lookupMergeTrack(rec, "worker.w1", 1).State)
	assert.Equal(t, protocol.MergeTrackEnqueuing, lookupMergeTrack(rec, "worker.w2", 1).State,
		"planning marks every candidate, but only the first enqueues once a dispatch already failed")
}
