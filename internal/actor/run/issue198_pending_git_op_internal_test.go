package run

import (
	"context"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/mergeapi"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/protocol"
	"github.com/stretchr/testify/require"
)

func TestIssue198_PendingGitOpAdversarial(t *testing.T) {
	// Probe 1: interleave PauseRun and RerunNode between planning and handoff.
	// Probe 2: reuse the same node/ref after rerun with a different token.
	// Probe 3: check persisted JSON and independent Git and worker dispatch spies.
	// Probe 4: replay callbacks for both cleared and replaced tokens.
	// Probe 5: use the real actor constructor and persisted reconcile planner.
	t.Parallel()
	t.Run("pause_then_git_handoff", testIssue198PauseThenGitHandoff)
	t.Run("pause_then_worker_handoff", testIssue198PauseThenWorkerHandoff)
	t.Run("pause_then_merge_handoff", testIssue198PauseThenMergeHandoff)
	t.Run("rerun_then_git_handoff", testIssue198RerunThenGitHandoff)
}

func testIssue198PauseThenGitHandoff(t *testing.T) {
	a, store, disp, queued := issue198PlanAnchor(t, nil)
	pause, err := a.PauseRun(t.Context(), &PauseRunReq{Immediate: true})
	require.NoError(t, err)
	require.Equal(t, RunStatusPaused, pause.Status)
	paused := probeLoadState(t, store)
	require.Nil(t, paused.Nodes[issue178Worker].PendingGitOp)
	a.dispatchGitTasks(t.Context(), queued)
	require.Empty(t, disp.git, "a plan that predates PauseRun must not hand off Git work")
	issue198AssertStaleGit(t, a, store, queued[0])
	require.Equal(t, paused, issue178Reminder(t, a, store))
}

func testIssue198PauseThenWorkerHandoff(t *testing.T) {
	ctrl := &enqueueStopNodeController{}
	a, store, disp, queued := issue198PlanAnchor(t, ctrl)
	a.dispatchGitTasks(t.Context(), queued)
	require.Len(t, disp.git, 1)
	got, err := a.OnGitTaskResult(t.Context(), issue198GitResult(queued[0]))
	require.NoError(t, err)
	require.True(t, got.Accepted)
	st := probeLoadState(t, store)
	require.True(t, st.Nodes[issue178Worker].BaseAnchorPublished)
	plan := issue198PlanPass(t, a, &st)
	require.Len(t, plan.dispatches, 1, "the worker becomes dispatchable after the Git result")

	pause, err := a.PauseRun(t.Context(), &PauseRunReq{Immediate: true})
	require.NoError(t, err)
	require.Equal(t, RunStatusPaused, pause.Status)
	paused := probeLoadState(t, store)
	dispatched, failed, err := a.applyReconcileDispatches(t.Context(), st.RunID, &st, plan)
	require.NoError(t, err)
	require.Zero(t, ctrl.startCount(), "a worker plan must not launch after PauseRun")
	require.Zero(t, dispatched)
	require.False(t, failed)
	require.Equal(t, paused, issue178Reminder(t, a, store))
}

func testIssue198PauseThenMergeHandoff(t *testing.T) {
	ctrl := &stopProbeMergeController{}
	a, st := newEnqueueStopProbeRun(t, ctrl)
	queued := enqueueStopProbePlan("worker.w1")
	pause, err := a.PauseRun(t.Context(), &PauseRunReq{Immediate: true})
	require.NoError(t, err)
	require.Equal(t, RunStatusPaused, pause.Status)

	enqueued, failed, err := a.applyReconcileEnqueues(t.Context(), &st, nil, queued, false)
	require.NoError(t, err)
	require.Zero(t, ctrl.calls, "a merge candidate planned before PauseRun must not enqueue afterward")
	require.Zero(t, enqueued)
	require.False(t, failed)
}

func testIssue198RerunThenGitHandoff(t *testing.T) {
	a, store, disp, queued := issue198PlanAnchor(t, nil)
	rerun, err := a.RerunNode(t.Context(), &RerunNodeReq{NodeAddr: issue178Worker})
	require.NoError(t, err)
	require.True(t, rerun.Accepted, "%+v", rerun)
	issue178Reminder(t, a, store)
	require.Len(t, disp.git, 1, "the rerun must replan the anchor")
	require.NotEqual(t, queued[0].token, disp.git[0].Token)
	require.Equal(t, queued[0].ref, disp.git[0].Ref)
	a.dispatchGitTasks(t.Context(), queued)
	require.Len(t, disp.git, 1, "the invalidated token must not be handed off after rerun")
	issue198AssertStaleGit(t, a, store, queued[0])
}

func issue198PlanAnchor(t *testing.T, ctrl NodeController) (*RunActor, *probeStateManager, *probeDispatcher, []gitTaskAction) {
	t.Helper()
	st := substrateState(issue178Run)
	st.SeedsApplied = true
	disp, store := &probeDispatcher{}, newProbeStateManager()
	store.seed(t, runStateKey, st)
	a := newProbeRunActor(t, st.RunID, store, RunOptions{
		Clock: issue178FixedClock, Hooks: substrateHooks{}, NodeController: ctrl,
		TaskDispatcher: disp, RelayPublisher: &probeRelayPublisher{},
	})
	a.cachedArchive = &plan.LoadedArchive{Plan: substratePlan(t, substrateWorkerNode(issue178Worker))}
	planned := issue198PlanPass(t, a, st)
	require.Empty(t, planned.dispatches)
	require.Len(t, planned.gitTasks, 1)
	require.Equal(t, GitOpPublishAnchor, planned.gitTasks[0].kind)
	return a, store, disp, planned.gitTasks
}

func issue198PlanPass(t *testing.T, a *RunActor, st *persistedRunState) reconcilePlanResult {
	t.Helper()
	a.mu.Lock()
	planned, failure, err := a.planReconcilePassLocked(t.Context(), st, a.cachedArchive, reconcileTotals{})
	require.NoError(t, err)
	require.Nil(t, failure)
	return planned
}

func issue198GitResult(task gitTaskAction) *GitTaskResultReq {
	return &GitTaskResultReq{
		RunID: task.runID, NodeAddr: task.nodeAddr, Kind: task.kind, Token: task.token,
		Ref: task.ref, BaseSHA: task.baseSHA, ResolvedSHA: task.baseSHA, OccurredAt: issue178FixedClock(),
	}
}

func issue198AssertStaleGit(t *testing.T, a *RunActor, store *probeStateManager, task gitTaskAction) {
	t.Helper()
	before := probeLoadState(t, store)
	late, err := a.OnGitTaskResult(t.Context(), issue198GitResult(task))
	require.NoError(t, err)
	require.True(t, late.IgnoredStale)
	require.Equal(t, before, probeLoadState(t, store))
}

func TestIssue198_GraceEscalationFencesSentAnchor(t *testing.T) {
	t.Parallel()
	t.Run("cooperative accepts matching reply", func(t *testing.T) {
		a, store, _, result, _ := issue198AnchorDuringCooperativePause(t)
		applied, err := a.OnGitTaskResult(t.Context(), result)
		require.NoError(t, err)
		require.True(t, applied.Accepted)
		st := probeLoadState(t, store)
		require.Equal(t, RunStatusPausing, st.Status)
		require.True(t, st.Nodes[issue178Worker].BaseAnchorPublished)
	})
	t.Run("grace expiry rejects matching failed reply despite cancel error", func(t *testing.T) {
		a, store, client, result, now := issue198AnchorDuringCooperativePause(t)
		*now = probeLoadState(t, store).PauseGraceDeadline
		_, err := a.Reconcile(t.Context(), &ReconcileReq{Reason: "reminder"})
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, 1, client.cancelCalls)
		before := probeLoadState(t, store)
		require.Equal(t, RunStatusPausing, before.Status)
		require.True(t, before.ForcePause)
		pub := a.opts.EventPublisher.(*issue198ProjectionRecorder)
		projected := pub.calls
		result.ErrorMessage = "late anchor push failed"
		result.ResolvedSHA = ""
		result.OccurredAt = *now
		reply, err := a.OnGitTaskResult(t.Context(), result)
		require.NoError(t, err)
		require.True(t, reply.IgnoredStale)
		require.False(t, reply.Accepted)
		require.Equal(t, before, probeLoadState(t, store))
		require.Equal(t, projected, pub.calls, "the late failure must not publish a projection")
		require.Nil(t, before.Nodes[issue178Worker].PendingGitOp)
	})
}

type issue198ProjectionRecorder struct{ calls int }

func (p *issue198ProjectionRecorder) PublishEvent(context.Context, string, string, any) error {
	p.calls++
	return nil
}

func issue198AnchorDuringCooperativePause(t *testing.T) (*RunActor, *probeStateManager, *issue178QC001WorkerClient, *GitTaskResultReq, *time.Time) {
	t.Helper()
	const live = "worker.other"
	st := substrateState(issue178Run)
	st.SeedsApplied = true
	st.Nodes[live] = &nodeStateRecord{
		Address: live, CanonicalAddress: live, Kind: "worker", Status: StatusRunning, CurrentEpoch: 1,
		Generation: 1, TaskID: nibTaskID(st.RunID, live, NibTaskRoleWorker, 1),
	}
	store := newProbeStateManager()
	store.seed(t, runStateKey, st)
	now := issue178FixedClock()
	disp, client := &probeDispatcher{}, &issue178QC001WorkerClient{}
	a := newProbeRunActor(t, st.RunID, store, RunOptions{
		Clock: func() time.Time { return now }, Hooks: substrateHooks{}, NibClient: client,
		TaskDispatcher: disp, RelayPublisher: &probeRelayPublisher{}, EventPublisher: &issue198ProjectionRecorder{},
	})
	a.cachedArchive = &plan.LoadedArchive{Plan: substratePlan(t, substrateWorkerNode(issue178Worker), substrateWorkerNode(live))}
	planned := issue198PlanPass(t, a, st)
	a.dispatchGitTasks(t.Context(), planned.gitTasks)
	require.Len(t, disp.git, 1)
	require.Equal(t, GitOpPublishAnchor, disp.git[0].Kind)
	grace := 5
	pause, err := a.PauseRun(t.Context(), &PauseRunReq{GraceSeconds: &grace})
	require.NoError(t, err)
	require.Equal(t, RunStatusPausing, pause.Status)
	paused := probeLoadState(t, store)
	require.NotZero(t, paused.PauseGraceDeadline)
	require.Equal(t, StatusRunning, paused.Nodes[live].Status)
	result := issue198GitResult(planned.gitTasks[0])
	require.Equal(t, result.Token, paused.Nodes[issue178Worker].PendingGitOp.Token)
	return a, store, client, result, &now
}

func TestIssue198_MergeRecoveryAdmissionAtGraceDeadline(t *testing.T) {
	t.Parallel()
	t.Run("matching recovery before deadline can enqueue", func(t *testing.T) {
		a, store, host, client := issue198MergeRecoveryPause(t, false)
		issue178Reminder(t, a, store)
		require.Equal(t, 1, host.calls)
		require.Equal(t, 1, host.admitted)
		require.Zero(t, client.cancels)
		require.Equal(t, protocol.MergeTrackEnqueued, probeLoadState(t, store).Nodes[issue184Merge].MergeCandidates[issue184Source].State)
	})
	t.Run("recovery planned before grace cannot enqueue after cancellation", func(t *testing.T) {
		a, store, host, client := issue198MergeRecoveryPause(t, true)
		st := issue178Reminder(t, a, store)
		require.Equal(t, 1, client.cancels, "nib accepted the cancel with a successful terminal receipt")
		require.Equal(t, 1, host.cancels)
		require.Equal(t, RunStatusPausing, st.Status, "the sibling receipt has not yet been adopted")
		require.True(t, st.ForcePause)
		require.Zero(t, host.calls, "the plan must not create a new ticket after CancelByRun")
		require.NotContains(t, st.Nodes[issue184Merge].MergeCandidates, issue184Source)
	})
}

type issue198MergeDeadlineHooks struct {
	substrateHooks
	crossDeadline func()
}

func (h issue198MergeDeadlineHooks) EvalMergeBase(ctx context.Context, req EvalMergeRequest) (MergePolicy, error) {
	// The planner already admitted cooperative recovery. Advance the clock before
	// the force tick reads it, while still letting the planner finish the action.
	if h.crossDeadline != nil {
		h.crossDeadline()
	}
	return h.substrateHooks.EvalMergeBase(ctx, req)
}

type issue198MergeCancelClient struct {
	issue184TaskClient
	cancels int
}

func (c *issue198MergeCancelClient) CancelTask(context.Context, task.CancelTaskReq) (*task.CancelTaskResp, error) {
	c.cancels++
	return &task.CancelTaskResp{Accepted: true, Status: model.TaskStatusSucceeded}, nil
}

type issue198MergeCancelHost struct {
	*issue184MergeHost
	cancels int
}

func (h *issue198MergeCancelHost) CancelByRun(ctx context.Context, _, _ string, req *mergeapi.CancelByRunReq) (*mergeapi.CancelByRunResp, error) {
	h.cancels++
	return h.actor.CancelByRun(ctx, req)
}

func issue198MergeRecoveryPause(t *testing.T, expire bool) (*RunActor, *probeStateManager, *issue198MergeCancelHost, *issue198MergeCancelClient) {
	t.Helper()
	f := newIssue184EnqueueFixture(t)
	st := probeLoadState(t, f.store)
	st.Nodes[issue184Live] = &nodeStateRecord{
		Address: issue184Live, CanonicalAddress: issue184Live, Kind: "worker", Status: StatusRunning, CurrentEpoch: 1,
		Generation: 1, TaskID: nibTaskID(st.RunID, issue184Live, NibTaskRoleWorker, 1),
	}
	f.store.seed(t, runStateKey, st)
	now := issue178FixedClock()
	grace := 5
	deadline := now.Add(time.Duration(grace) * time.Second)
	hooks := issue198MergeDeadlineHooks{}
	if expire {
		hooks.crossDeadline = func() { now = deadline }
	}
	host, client := &issue198MergeCancelHost{issue184MergeHost: newIssue184MergeHost(t)}, &issue198MergeCancelClient{}
	a := newProbeRunActor(t, st.RunID, f.store, RunOptions{
		Clock: func() time.Time { return now }, Hooks: hooks, NibClient: client, MergeController: host,
		TaskDispatcher: f.dispatcher, RelayPublisher: &probeRelayPublisher{},
	})
	a.cachedArchive = &plan.LoadedArchive{Plan: substratePlan(t, append(f.archive.Plan.Nodes(), substrateWorkerNode(issue184Live))...)}
	pause, err := a.PauseRun(t.Context(), &PauseRunReq{GraceSeconds: &grace})
	require.NoError(t, err)
	require.Equal(t, RunStatusPausing, pause.Status)
	require.Equal(t, deadline, probeLoadState(t, f.store).PauseGraceDeadline)
	return a, f.store, host, client
}
