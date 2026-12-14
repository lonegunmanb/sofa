package run_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/legacy/node"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Slice 165: while a Run is PAUSING the reconcile reminder is the only clock (design D9). Each tick
// re-sends the cooperative pause to every genuinely in-flight worker, and an expired
// PauseGraceDeadline force-terminates the stragglers. These Tier 1 tests pin the blueprint §3.6
// contract.

type pauseGraceNodeState struct {
	Status          node.NodeStatus   `json:"status"`
	CurrentEpoch    uint64            `json:"current_epoch"`
	EnqueuedSources map[string]string `json:"enqueued_sources"`
	MergeCandidates map[string]any    `json:"merge_candidates"`
}

type pauseGraceRunState struct {
	Status             run.RunStatus                  `json:"status"`
	ManualPaused       bool                           `json:"manual_paused"`
	ResumeQueued       bool                           `json:"resume_queued"`
	PauseGraceDeadline time.Time                      `json:"pause_grace_deadline"`
	Nodes              map[string]pauseGraceNodeState `json:"nodes"`
}

// pauseGraceStateOf reads the persisted RunActor document, which is the authoritative state after
// every reconcile save.
func pauseGraceStateOf(t *testing.T, h *runHarness) pauseGraceRunState {
	t.Helper()
	var st pauseGraceRunState
	require.NoError(t, json.Unmarshal(persistedRunStateRaw(t, h), &st))
	return st
}

// pauseGraceProbe reads the persisted state without a *testing.T so it can run inside an
// OperatorIndex callback.
func pauseGraceProbe(h *runHarness) pauseGraceRunState {
	h.runSM.mu.Lock()
	raw := append([]byte(nil), h.runSM.persisted[runActorStateKeyForTest]...)
	h.runSM.mu.Unlock()
	var st pauseGraceRunState
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &st)
	}
	return st
}

// startPauseGraceRun starts a run with a RunOptions hook, so a test can inject a wrapper
// NodeController or an observing OperatorIndex before the actor is built.
func startPauseGraceRun(t *testing.T, runID, body string, tune func(*run.RunOptions)) *runHarness {
	t.Helper()
	h := newRunHarnessTunedWithDeps(t, runID, nil, tune)
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": body,
	})
	_, err := h.runClient.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)
	return h
}

// markPauseGracePausing parks the run in PAUSING exactly as a cooperative PauseRun would, without
// emitting any Node RPC. A zero deadline means "no grace".
func markPauseGracePausing(t *testing.T, h *runHarness, deadline time.Time) {
	t.Helper()
	patchPauseSingleState(t, h, func(doc map[string]any) {
		doc["status"] = string(run.RunStatusPausing)
		doc["manual_paused"] = true
		doc["paused_at"] = h.clock.Now().Format(time.RFC3339Nano)
		if deadline.IsZero() {
			delete(doc, "pause_grace_deadline")
		} else {
			doc["pause_grace_deadline"] = deadline.Format(time.RFC3339Nano)
		}
	})
}

// pauseGraceFailingNodeController fails the first N PauseNode RPCs of one address.
type pauseGraceFailingNodeController struct {
	run.NodeController
	failAddr  string
	mu        sync.Mutex
	remaining int
}

func (f *pauseGraceFailingNodeController) PauseNode(ctx context.Context, runID, addr string, req *node.PauseNodeReq) (*node.PauseNodeResp, error) {
	f.mu.Lock()
	if addr == f.failAddr && f.remaining > 0 {
		f.remaining--
		f.mu.Unlock()
		return nil, errors.New("injected pause rpc failure")
	}
	f.mu.Unlock()
	return f.NodeController.PauseNode(ctx, runID, addr, req)
}

// pauseGraceReentrantNodeController re-enters the RunActor while the pause RPC is in flight, which
// would deadlock if the caller held a.mu.
type pauseGraceReentrantNodeController struct {
	run.NodeController
	actor    func() *run.RunActor
	timedOut atomic.Bool
}

func (f *pauseGraceReentrantNodeController) PauseNode(ctx context.Context, runID, addr string, req *node.PauseNodeReq) (*node.PauseNodeResp, error) {
	done := make(chan struct{}, 1)
	go func() {
		_, _ = f.actor().GetRunState(ctx, &run.GetRunStateReq{})
		done <- struct{}{}
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		f.timedOut.Store(true)
	}
	return f.NodeController.PauseNode(ctx, runID, addr, req)
}

// pauseGraceSyncRecorder snapshots the persisted state every time the RunActor syncs the operator
// index, so a test can prove the LAST broadcast saw the post-kill records.
type pauseGraceSyncRecorder struct {
	inner run.OperatorIndex
	probe func() pauseGraceRunState
	mu    sync.Mutex
	syncs []pauseGraceRunState
}

func (r *pauseGraceSyncRecorder) UpsertRun(ctx context.Context, req *run.UpsertRunReq) (*run.UpsertRunResp, error) {
	r.mu.Lock()
	if r.probe != nil {
		r.syncs = append(r.syncs, r.probe())
	}
	r.mu.Unlock()
	return r.inner.UpsertRun(ctx, req)
}

func (r *pauseGraceSyncRecorder) RemoveRun(ctx context.Context, req *run.RemoveRunReq) (*run.RemoveRunResp, error) {
	return r.inner.RemoveRun(ctx, req)
}

func (r *pauseGraceSyncRecorder) last() (pauseGraceRunState, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.syncs) == 0 {
		return pauseGraceRunState{}, false
	}
	return r.syncs[len(r.syncs)-1], true
}

func TestPausingTick_ResendsToRunningWorkersEveryReconcile(t *testing.T) {
	t.Parallel()
	h := startPauseSingleRun(t, "run-pause-grace-resend", pauseSingleWorkerHCL)
	require.Equal(t, node.StatusRunning, h.nodeCtrl.snapshot(h.runID, "worker.w1").status)

	pause, err := h.runClient.PauseRun(h.ctx, &run.PauseRunReq{})
	require.NoError(t, err)
	require.Equal(t, run.RunStatusPausing, pause.Status)

	for i := 0; i < 3; i++ {
		_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "reminder"})
		require.NoError(t, err)
	}

	calls := pauseSinglePauseCalls(h, "worker.w1")
	require.Len(t, calls, 4, "one initial pause plus one resend per reconcile tick")
	for i, call := range calls {
		assert.False(t, call.Force, "a resend must stay cooperative")
		if i > 0 {
			assert.Equal(t, "pause_resend", call.Reason)
		}
	}
	assert.Equal(t, run.RunStatusPausing, pauseGraceStateOf(t, h).Status,
		"a still-running worker keeps the run PAUSING")
}

func TestPausingTick_DoesNotResendToSettledNodes(t *testing.T) {
	t.Parallel()

	t.Run("settled nodes are skipped", func(t *testing.T) {
		h := startPauseSingleRun(t, "run-pause-grace-settled", pauseSingleTwoWorkerHCL)
		markPauseGracePausing(t, h, time.Time{})
		setPauseSingleNodeStatus(t, h, "worker.w1", node.StatusPaused)
		setPauseSingleNodeStatus(t, h, "worker.w2", node.StatusWaitingHuman)

		_, err := h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "reminder"})
		require.NoError(t, err)

		assert.Empty(t, pauseSinglePauseCalls(h, "worker.w1"))
		assert.Empty(t, pauseSinglePauseCalls(h, "worker.w2"))
	})

	t.Run("queued and running nodes are resent", func(t *testing.T) {
		h := startPauseSingleRun(t, "run-pause-grace-active", pauseSingleTwoWorkerHCL)
		markPauseGracePausing(t, h, time.Time{})
		setPauseSingleNodeStatus(t, h, "worker.w1", node.StatusQueuedSlot)
		setPauseSingleNodeStatus(t, h, "worker.w2", node.StatusRunning)
		setPauseSingleFakeNodeStatus(h, "worker.w1", node.StatusQueuedSlot)
		setPauseSingleFakeNodeStatus(h, "worker.w2", node.StatusRunning)

		_, err := h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "reminder"})
		require.NoError(t, err)

		queuedCalls := pauseSinglePauseCalls(h, "worker.w1")
		require.Len(t, queuedCalls, 1)
		assert.Equal(t, "pause_resend", queuedCalls[0].Reason)
		assert.False(t, queuedCalls[0].Force)
		runningCalls := pauseSinglePauseCalls(h, "worker.w2")
		require.Len(t, runningCalls, 1)
		assert.Equal(t, "pause_resend", runningCalls[0].Reason)
		assert.False(t, runningCalls[0].Force)
	})
}

func TestPausingTick_ResendsToQueuedSlotNodeAfterFailedFirstRpc(t *testing.T) {
	t.Parallel()
	failing := &pauseGraceFailingNodeController{failAddr: "worker.w1", remaining: 1}
	h := startPauseGraceRun(t, "run-pause-grace-retry", pauseSingleWorkerHCL, func(o *run.RunOptions) {
		failing.NodeController = o.NodeController
		o.NodeController = failing
	})
	setPauseSingleNodeStatus(t, h, "worker.w1", node.StatusQueuedSlot)
	setPauseSingleFakeNodeStatus(h, "worker.w1", node.StatusQueuedSlot)

	pause, err := h.runClient.PauseRun(h.ctx, &run.PauseRunReq{})
	require.NoError(t, err)
	require.Equal(t, run.RunStatusPausing, pause.Status,
		"a failed first PauseNode RPC is ignored; the run carries the pause intent")

	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "reminder"})
	require.NoError(t, err)
	calls := pauseSinglePauseCalls(h, "worker.w1")
	require.Len(t, calls, 1, "the retry must reach the fake the second time")
	assert.Equal(t, "pause_resend", calls[0].Reason)

	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "reminder"})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusPaused, pauseGraceStateOf(t, h).Status,
		"a successful retry must let the next tick settle the run instead of wedging in PAUSING")
}

func TestPausingTick_SkipsHostsWithIncompleteAfterChain(t *testing.T) {
	t.Parallel()
	h := startPauseSingleRun(t, "run-pause-grace-after-host", pauseSingleWorkerHCL)
	patchPauseSingleState(t, h, func(doc map[string]any) {
		rec := pauseSingleNodeDoc(t, doc, "worker.w1")
		rec["status"] = string(node.StatusRunning)
		rec["after_steps"] = []any{
			map[string]any{
				"index": 0, "address": "action.tool.publish", "kind": "action",
				"status": string(node.StatusRunning),
			},
		}
	})
	markPauseGracePausing(t, h, h.clock.Now().Add(-time.Second))

	_, err := h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "reminder"})
	require.NoError(t, err)

	assert.Empty(t, pauseSinglePauseCalls(h, "worker.w1"),
		"a finished host waiting on its after chain must be neither re-asked nor force-killed")
	st := pauseGraceStateOf(t, h)
	assert.Equal(t, run.RunStatusPaused, st.Status)
	assert.Zero(t, st.PauseGraceDeadline)
}

func TestPausingTick_ForcePublishesReloadedState(t *testing.T) {
	t.Parallel()
	recorder := &pauseGraceSyncRecorder{}
	h := startPauseGraceRun(t, "run-pause-grace-reload", pauseSingleWorkerHCL, func(o *run.RunOptions) {
		recorder.inner = o.OperatorIndex
		o.OperatorIndex = recorder
	})
	recorder.probe = func() pauseGraceRunState { return pauseGraceProbe(h) }

	_, err := h.runClient.PauseRun(h.ctx, &run.PauseRunReq{GraceSeconds: intPtr(30)})
	require.NoError(t, err)
	h.clock.Advance(30 * time.Second)

	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "reminder"})
	require.NoError(t, err)

	last, ok := recorder.last()
	require.True(t, ok, "reconcile must sync the operator index")
	assert.Equal(t, run.RunStatusPaused, last.Status)
	nodeRec, exists := last.Nodes["worker.w1"]
	require.True(t, exists)
	assert.Equal(t, node.StatusPaused, nodeRec.Status,
		"the published state must be the reloaded post-kill snapshot, not the planner snapshot")
	assert.EqualValues(t, 2, nodeRec.CurrentEpoch, "the forced epoch bump must reach the broadcast")
}

func TestPausingTick_StaleDeadlineDoesNotForceNextPause(t *testing.T) {
	t.Parallel()
	h := startPauseSingleRun(t, "run-pause-grace-stale", pauseSingleWorkerHCL)
	patchPauseSingleState(t, h, func(doc map[string]any) {
		doc["pause_grace_deadline"] = h.clock.Now().Add(-time.Minute).Format(time.RFC3339Nano)
	})

	_, err := h.runClient.PauseRun(h.ctx, &run.PauseRunReq{})
	require.NoError(t, err)
	require.Equal(t, run.RunStatusPausing, pauseGraceStateOf(t, h).Status)

	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "reminder"})
	require.NoError(t, err)

	for _, call := range pauseSinglePauseCalls(h, "worker.w1") {
		assert.False(t, call.Force, "a stale deadline from a previous pause session must never force")
	}
	assert.Equal(t, run.RunStatusPausing, pauseGraceStateOf(t, h).Status)
}

func TestPausingTick_NoDeadlineNeverForces(t *testing.T) {
	t.Parallel()
	h := startPauseSingleRun(t, "run-pause-grace-none", pauseSingleWorkerHCL)
	_, err := h.runClient.PauseRun(h.ctx, &run.PauseRunReq{})
	require.NoError(t, err)
	h.clock.Advance(24 * time.Hour)

	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "reminder"})
	require.NoError(t, err)

	for _, call := range pauseSinglePauseCalls(h, "worker.w1") {
		assert.False(t, call.Force, "without grace_seconds a pause must never force-terminate")
	}
	assert.Equal(t, run.RunStatusPausing, pauseGraceStateOf(t, h).Status)
}

func TestPausingTick_GraceNotExpiredDoesNotForce(t *testing.T) {
	t.Parallel()
	h := startPauseSingleRun(t, "run-pause-grace-open", pauseSingleWorkerHCL)
	_, err := h.runClient.PauseRun(h.ctx, &run.PauseRunReq{GraceSeconds: intPtr(30)})
	require.NoError(t, err)
	h.clock.Advance(29 * time.Second)

	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "reminder"})
	require.NoError(t, err)

	calls := pauseSinglePauseCalls(h, "worker.w1")
	require.Len(t, calls, 2, "one initial pause plus one resend")
	for _, call := range calls {
		assert.False(t, call.Force, "an unexpired grace window must keep the pause cooperative")
	}
	assert.Equal(t, run.RunStatusPausing, pauseGraceStateOf(t, h).Status)
}

func TestPausingTick_GraceExpiredForcesWorkersAndCancelsMerges(t *testing.T) {
	t.Parallel()
	h := startPauseSingleRun(t, "run-pause-grace-force", pauseSingleWorkerAndMergeHCL)
	patchPauseSingleState(t, h, func(doc map[string]any) {
		rec := pauseSingleNodeDoc(t, doc, "merge.local_int")
		rec["status"] = string(node.StatusRunning)
		rec["repo_url"] = "https://github.com/example/sofa.git"
		rec["target_branch"] = "sofa/run-pause-grace-force/merge.local_int"
		rec["enqueued_sources"] = map[string]any{"worker.w1": "ENQUEUED"}
		rec["merge_candidates"] = map[string]any{
			"worker.w1": map[string]any{"source_epoch": 1, "state": "ENQUEUED"},
		}
	})

	_, err := h.runClient.PauseRun(h.ctx, &run.PauseRunReq{GraceSeconds: intPtr(30)})
	require.NoError(t, err)
	h.clock.Advance(30 * time.Second)

	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "reminder"})
	require.NoError(t, err)

	calls := pauseSinglePauseCalls(h, "worker.w1")
	require.Len(t, calls, 2)
	assert.False(t, calls[0].Force)
	assert.True(t, calls[1].Force, "the expired grace window must force-terminate the straggler")
	assert.Equal(t, "pause_grace_expired", calls[1].Reason)

	cancels := h.mergeCtrl.cancelSnapshots()
	require.Len(t, cancels, 1)
	assert.Equal(t, "pause:grace_expired", cancels[0].Reason)
	assert.Equal(t, "merge.local_int", cancels[0].MergeNodeAddr)

	st := pauseGraceStateOf(t, h)
	assert.Equal(t, run.RunStatusPaused, st.Status)
	assert.Zero(t, st.PauseGraceDeadline, "the deadline is single-shot")
	assert.Empty(t, st.Nodes["merge.local_int"].EnqueuedSources,
		"a non-MERGED cancelled candidate is dropped")
	assert.Empty(t, st.Nodes["merge.local_int"].MergeCandidates)
}

func TestPausingTick_GraceExpiryOnlyForcesOnce(t *testing.T) {
	t.Parallel()
	h := startPauseSingleRun(t, "run-pause-grace-once", pauseSingleWorkerHCL)
	_, err := h.runClient.PauseRun(h.ctx, &run.PauseRunReq{GraceSeconds: intPtr(30)})
	require.NoError(t, err)
	h.clock.Advance(31 * time.Second)

	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "reminder"})
	require.NoError(t, err)
	forced := len(pauseSinglePauseCalls(h, "worker.w1"))

	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "reminder"})
	require.NoError(t, err)
	assert.Equal(t, forced, len(pauseSinglePauseCalls(h, "worker.w1")),
		"a PAUSED run never re-enters the pausing tick")
}

func TestPausingTick_SecondPauseImmediateForces(t *testing.T) {
	t.Parallel()
	h := startPauseSingleRun(t, "run-pause-grace-upgrade", pauseSingleWorkerHCL)
	first, err := h.runClient.PauseRun(h.ctx, &run.PauseRunReq{})
	require.NoError(t, err)
	require.Equal(t, run.RunStatusPausing, first.Status)

	second, err := h.runClient.PauseRun(h.ctx, &run.PauseRunReq{Immediate: true})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusPaused, second.Status,
		"Pause Immediate must escalate an in-progress cooperative pause")

	calls := pauseSinglePauseCalls(h, "worker.w1")
	require.Len(t, calls, 2)
	assert.True(t, calls[1].Force)
	assert.Equal(t, run.RunStatusPaused, pauseGraceStateOf(t, h).Status)
}

func TestPausingTick_ForcePathLeavesRunningActionUntouched(t *testing.T) {
	t.Parallel()
	h := startPauseSingleRun(t, "run-pause-grace-action", pauseSingleWorkerHCL)
	patchPauseSingleState(t, h, func(doc map[string]any) {
		rec := pauseSingleNodeDoc(t, doc, "worker.w1")
		rec["status"] = string(node.StatusRunning)
		rec["after_steps"] = []any{
			map[string]any{
				"index": 0, "address": "action.tool.publish", "kind": "action",
				"status": string(node.StatusRunning), "dispatch_in_flight": true,
			},
		}
	})
	markPauseGracePausing(t, h, h.clock.Now().Add(-time.Second))

	_, err := h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "reminder"})
	require.NoError(t, err)

	assert.Empty(t, pauseSinglePauseCalls(h, "worker.w1"),
		"a running action is not pausable and must never receive a termination call")
	before := pauseGraceStateOf(t, h)
	require.Equal(t, run.RunStatusPaused, before.Status)

	_, err = h.runActor.OnAfterStepResult(h.ctx, &run.AfterStepResultNotification{
		RunID:        h.runID,
		HostNodeAddr: "worker.w1",
		Epoch:        before.Nodes["worker.w1"].CurrentEpoch,
		StepIndex:    0,
		Succeeded:    true,
	})
	require.NoError(t, err)
	host := afterChainNode(t, h, "worker.w1")
	require.Len(t, host.AfterSteps, 1)
	assert.Equal(t, node.StatusSucceeded, host.AfterSteps[0].Status,
		"the late action result must settle through the existing path")
}

func TestPausingTick_ForcedPauseAppliesQueuedResume(t *testing.T) {
	t.Parallel()
	h := startPauseSingleRun(t, "run-pause-grace-resume", pauseSingleWorkerHCL)
	_, err := h.runClient.PauseRun(h.ctx, &run.PauseRunReq{GraceSeconds: intPtr(30)})
	require.NoError(t, err)
	queued, err := h.runClient.ResumeRun(h.ctx, &run.ResumeRunReq{})
	require.NoError(t, err)
	require.True(t, queued.Queued)
	startsBefore := h.nodeCtrl.snapshot(h.runID, "worker.w1").startCalls
	h.clock.Advance(30 * time.Second)

	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "reminder"})
	require.NoError(t, err)

	st := pauseGraceStateOf(t, h)
	assert.Equal(t, run.RunStatusRunning, st.Status,
		"the forced settle must hand the pass over to the queued resume")
	assert.False(t, st.ResumeQueued)
	assert.False(t, st.ManualPaused)
	assert.Zero(t, st.PauseGraceDeadline)
	assert.Equal(t, startsBefore+1, h.nodeCtrl.snapshot(h.runID, "worker.w1").startCalls,
		"the resumed worker must be dispatched again")
}

func TestPausingTick_NodeRPCRunsOutsideActorLock(t *testing.T) {
	t.Parallel()
	reentrant := &pauseGraceReentrantNodeController{}
	h := startPauseGraceRun(t, "run-pause-grace-lock", pauseSingleWorkerHCL, func(o *run.RunOptions) {
		reentrant.NodeController = o.NodeController
		o.NodeController = reentrant
	})
	reentrant.actor = func() *run.RunActor { return h.runActor }

	_, err := h.runClient.PauseRun(h.ctx, &run.PauseRunReq{})
	require.NoError(t, err)
	assert.False(t, reentrant.timedOut.Load(),
		"the pause RPC must run outside a.mu, so re-entering the actor can never deadlock")

	h.clock.Advance(time.Second)
	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "reminder"})
	require.NoError(t, err)
	assert.False(t, reentrant.timedOut.Load(),
		"the resend RPC must also run outside a.mu")
}
