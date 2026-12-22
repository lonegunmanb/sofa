package run_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	daprclient "github.com/dapr/go-sdk/client"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/nib/daprhost"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type gatedOperatorAdapter struct {
	inner  run.OperatorIndex
	mu     sync.Mutex
	paused bool
	gen    uint64
	err    error
}

func (g *gatedOperatorAdapter) UpsertRun(ctx context.Context, req *run.UpsertRunReq) (*run.UpsertRunResp, error) {
	return g.inner.UpsertRun(ctx, req)
}

func (g *gatedOperatorAdapter) RemoveRun(ctx context.Context, req *run.RemoveRunReq) (*run.RemoveRunResp, error) {
	return g.inner.RemoveRun(ctx, req)
}

func (g *gatedOperatorAdapter) GetSystemPauseStatus(_ context.Context) (*run.SystemPauseResp, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.err != nil {
		return nil, g.err
	}
	return &run.SystemPauseResp{Paused: g.paused, Generation: g.gen}, nil
}

func (g *gatedOperatorAdapter) setPaused(paused bool, gen uint64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.paused = paused
	g.gen = gen
}

func (g *gatedOperatorAdapter) setErr(err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.err = err
}

func newGatedRunHarness(t *testing.T, runID string, paused bool) (*runHarness, *gatedOperatorAdapter) {
	t.Helper()
	var gate *gatedOperatorAdapter
	h := newRunHarnessTunedWithDeps(t, runID, nil, func(o *run.RunOptions) {
		gate = &gatedOperatorAdapter{inner: o.OperatorIndex, paused: paused}
		o.OperatorIndex = gate
	})
	return h, gate
}

func startGatedRun(t *testing.T, h *runHarness) {
	t.Helper()
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": pauseSingleWorkerHCL,
	})
	resp, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)
	require.True(t, resp.Accepted)
}

type runActorSystemRunController struct {
	mu     sync.Mutex
	actors map[string]*run.RunActor
}

func (c *runActorSystemRunController) actor(runID string) *run.RunActor {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.actors[runID]
}

func (c *runActorSystemRunController) PauseRun(ctx context.Context, runID string, req *run.PauseRunReq) (*run.PauseRunResp, error) {
	actor := c.actor(runID)
	if actor == nil {
		return &run.PauseRunResp{ErrorCode: run.ErrCodeNotFound, ErrorMessage: "run not found"}, nil
	}
	return actor.PauseRun(ctx, req)
}

func (c *runActorSystemRunController) ResumeRun(ctx context.Context, runID string, req *run.ResumeRunReq) (*run.ResumeRunResp, error) {
	actor := c.actor(runID)
	if actor == nil {
		return &run.ResumeRunResp{ErrorCode: run.ErrCodeNotFound, ErrorMessage: "run not found"}, nil
	}
	return actor.ResumeRun(ctx, req)
}

func waitSystemPauseSettled(t *testing.T, op *run.OperatorActor) *run.SystemPauseResp {
	t.Helper()
	var last *run.SystemPauseResp
	require.Eventually(t, func() bool {
		resp, err := op.GetSystemPause(context.Background(), &run.GetSystemPauseReq{})
		if err != nil {
			return false
		}
		last = resp
		return len(resp.PendingRunIDs) == 0
	}, 2*time.Second, 5*time.Millisecond)
	return last
}

func awaitSignal(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "timed out waiting for controller call")
	}
}

func releaseGateOnce(gate chan struct{}) func() {
	var once sync.Once
	release := func() { once.Do(func() { close(gate) }) }
	return release
}

func TestOperatorActor_SystemPause_DoesNotBlockActorTurn(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	gate := make(chan struct{})
	release := releaseGateOnce(gate)
	t.Cleanup(release)
	entered := make(chan struct{}, 1)
	ctrl := &fakeSystemRunController{
		runs:         map[string]*fakeSystemRun{"run-b": {status: run.RunStatusRunning}},
		pauseGate:    gate,
		pauseEntered: entered,
	}
	op := newSystemPauseOperator(newMemoryStateManager(), ctrl, now)
	upsertSystemSummary(t, op, run.RunSummary{RunID: "run-b", Status: run.RunStatusRunning})

	start := time.Now()
	resp, err := op.SystemPause(ctx, &run.SystemPauseReq{Reason: "maintenance"})
	require.NoError(t, err)
	require.True(t, resp.Paused)
	assert.Less(t, time.Since(start), time.Second, "persisting the transition must not wait for RunActor RPCs")
	awaitSignal(t, entered)

	readDone := make(chan *run.SystemPauseResp, 1)
	go func() {
		if status, readErr := op.GetSystemPause(ctx, &run.GetSystemPauseReq{}); readErr == nil {
			readDone <- status
		}
	}()
	select {
	case status := <-readDone:
		require.NotNil(t, status)
		assert.True(t, status.Paused)
		assert.Contains(t, status.PendingRunIDs, "run-b")
	case <-time.After(time.Second):
		require.FailNow(t, "a blocked transition RPC must not block OperatorActor reads")
	}
	release()
	settled := waitSystemPauseSettled(t, op)
	assert.Equal(t, 1, settled.GlobalPausedCount)
}

func TestOperatorActor_SystemPause_RestartRecoversPendingTransition(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	sm := newMemoryStateManager()
	gate := make(chan struct{})
	release := releaseGateOnce(gate)
	t.Cleanup(release)
	entered := make(chan struct{}, 1)
	ctrl1 := &fakeSystemRunController{
		runs:         map[string]*fakeSystemRun{"run-b": {status: run.RunStatusRunning}},
		pauseGate:    gate,
		pauseEntered: entered,
	}
	op1 := newSystemPauseOperator(sm, ctrl1, now)
	upsertSystemSummary(t, op1, run.RunSummary{RunID: "run-b", Status: run.RunStatusRunning})
	_, err := op1.SystemPause(ctx, &run.SystemPauseReq{Reason: "maintenance"})
	require.NoError(t, err)
	awaitSignal(t, entered)

	ctrl2 := &fakeSystemRunController{runs: map[string]*fakeSystemRun{"run-b": {status: run.RunStatusRunning}}}
	op2 := newSystemPauseOperator(sm, ctrl2, now.Add(time.Minute))
	_, err = op2.RecoverActiveRuns(ctx, &run.RecoverActiveRunsReq{Reason: "restart"})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		st := ctrl2.stateOf("run-b")
		return st.manualPaused && st.pauseSource == run.PauseSourceGlobal
	}, 2*time.Second, 5*time.Millisecond)
	settled := waitSystemPauseSettled(t, op2)
	assert.True(t, settled.Paused)
	assert.Equal(t, 1, settled.GlobalPausedCount)
	assert.Equal(t, []string{"run-b"}, ctrl1.pauseCallsSnapshot())
}

func TestOperatorActor_SystemResume_RestartRecoversPendingResume(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	sm := newMemoryStateManager()
	pauseCtrl := &fakeSystemRunController{runs: map[string]*fakeSystemRun{"run-b": {status: run.RunStatusRunning}}}
	op0 := newSystemPauseOperator(sm, pauseCtrl, now)
	upsertSystemSummary(t, op0, run.RunSummary{RunID: "run-b", Status: run.RunStatusRunning})
	_, err := op0.SystemPause(ctx, &run.SystemPauseReq{Immediate: true})
	require.NoError(t, err)
	waitSystemPauseSettled(t, op0)
	require.Eventually(t, func() bool {
		return pauseCtrl.stateOf("run-b").pauseSource == run.PauseSourceGlobal
	}, 2*time.Second, 5*time.Millisecond)

	gate := make(chan struct{})
	release := releaseGateOnce(gate)
	t.Cleanup(release)
	entered := make(chan struct{}, 1)
	resumeCtrl := &fakeSystemRunController{
		runs:          map[string]*fakeSystemRun{"run-b": {status: run.RunStatusPaused, manualPaused: true, pauseSource: run.PauseSourceGlobal}},
		resumeGate:    gate,
		resumeEntered: entered,
	}
	op1 := newSystemPauseOperator(sm, resumeCtrl, now.Add(time.Minute))
	_, err = op1.SystemResume(ctx, &run.SystemResumeReq{})
	require.NoError(t, err)
	awaitSignal(t, entered)

	finalCtrl := &fakeSystemRunController{runs: map[string]*fakeSystemRun{
		"run-b": {status: run.RunStatusPaused, manualPaused: true, pauseSource: run.PauseSourceGlobal},
	}}
	op2 := newSystemPauseOperator(sm, finalCtrl, now.Add(2*time.Minute))
	_, err = op2.RecoverActiveRuns(ctx, &run.RecoverActiveRunsReq{Reason: "restart"})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		st := finalCtrl.stateOf("run-b")
		return st.status == run.RunStatusRunning && st.pauseSource == ""
	}, 2*time.Second, 5*time.Millisecond)
	settled := waitSystemPauseSettled(t, op2)
	assert.False(t, settled.Paused)
	assert.Equal(t, []string{"run-b"}, finalCtrl.resumeCallsSnapshot())
	assert.Equal(t, []string{"run-b"}, resumeCtrl.resumeCallsSnapshot())
}

func TestOperatorActor_SystemPause_NewerPauseSupersedesQueuedResume(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	ctrl := &fakeSystemRunController{runs: map[string]*fakeSystemRun{
		"run-b": {status: run.RunStatusPausing},
	}}
	op := newSystemPauseOperator(newMemoryStateManager(), ctrl, now)
	upsertSystemSummary(t, op, run.RunSummary{RunID: "run-b", Status: run.RunStatusPausing})

	_, err := op.SystemPause(ctx, &run.SystemPauseReq{GraceSeconds: intPtr(30)})
	require.NoError(t, err)
	waitSystemPauseSettled(t, op)
	require.Eventually(t, func() bool { return ctrl.stateOf("run-b").manualPaused }, 2*time.Second, 5*time.Millisecond)

	resumed, err := op.SystemResume(ctx, &run.SystemResumeReq{})
	require.NoError(t, err)
	assert.False(t, resumed.Paused)
	assert.Empty(t, resumed.ResumedRunIDs, "optimistic resume must not claim a pending target is resumed")
	assert.Equal(t, []string{"run-b"}, resumed.PendingRunIDs)
	require.Eventually(t, func() bool { return ctrl.stateOf("run-b").resumeQueued }, 2*time.Second, 5*time.Millisecond)
	waitSystemPauseSettled(t, op)

	_, err = op.SystemPause(ctx, &run.SystemPauseReq{GraceSeconds: intPtr(30)})
	require.NoError(t, err)
	settled := waitSystemPauseSettled(t, op)
	assert.True(t, settled.Paused)
	require.Eventually(t, func() bool { return !ctrl.stateOf("run-b").resumeQueued }, 2*time.Second, 5*time.Millisecond)
	assert.Equal(t, []string{"run-b", "run-b"}, ctrl.pauseCallsSnapshot())
	assert.Equal(t, []string{"run-b"}, ctrl.resumeCallsSnapshot())

	ctrl.setRun("run-b", fakeSystemRun{status: run.RunStatusPaused, manualPaused: true, pauseSource: run.PauseSourceGlobal})
	_, err = op.SystemResume(ctx, &run.SystemResumeReq{})
	require.NoError(t, err)
	waitSystemPauseSettled(t, op)
	require.Eventually(t, func() bool { return ctrl.stateOf("run-b").status == run.RunStatusRunning }, 2*time.Second, 5*time.Millisecond)
}

func TestOperatorActor_SystemResume_SupersedesPendingPause(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	gate := make(chan struct{})
	release := releaseGateOnce(gate)
	t.Cleanup(release)
	entered := make(chan struct{}, 1)
	ctrl := &fakeSystemRunController{
		runs:         map[string]*fakeSystemRun{"run-b": {status: run.RunStatusRunning}},
		pauseGate:    gate,
		pauseEntered: entered,
	}
	op := newSystemPauseOperator(newMemoryStateManager(), ctrl, now)
	upsertSystemSummary(t, op, run.RunSummary{RunID: "run-b", Status: run.RunStatusRunning})

	_, err := op.SystemPause(ctx, &run.SystemPauseReq{Immediate: true})
	require.NoError(t, err)
	awaitSignal(t, entered)

	resumed, err := op.SystemResume(ctx, &run.SystemResumeReq{})
	require.NoError(t, err)
	assert.False(t, resumed.Paused)
	assert.Empty(t, resumed.ResumedRunIDs, "optimistic resume must not claim a pending target is resumed")
	assert.Equal(t, []string{"run-b"}, resumed.PendingRunIDs)
	settled := waitSystemPauseSettled(t, op)
	assert.False(t, settled.Paused)
	assert.Empty(t, settled.ResumedRunIDs, "a superseded pause that never applied is skipped, not resumed")
	assert.Empty(t, settled.FailedRuns)
	require.Eventually(t, func() bool { return len(ctrl.resumeCallsSnapshot()) == 1 }, 2*time.Second, 5*time.Millisecond)
	assert.Equal(t, []string{"run-b"}, ctrl.resumeCallsSnapshot())
}

func TestOperatorActor_SystemPause_SupersedesPendingResume(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	gate := make(chan struct{})
	release := releaseGateOnce(gate)
	t.Cleanup(release)
	entered := make(chan struct{}, 1)
	ctrl := &fakeSystemRunController{
		runs: map[string]*fakeSystemRun{
			"run-b": {status: run.RunStatusPaused, manualPaused: true, pauseSource: run.PauseSourceGlobal},
		},
		resumeGate:    gate,
		resumeEntered: entered,
	}
	op := newSystemPauseOperator(newMemoryStateManager(), ctrl, now)
	upsertSystemSummary(t, op, run.RunSummary{
		RunID: "run-b", Status: run.RunStatusPaused, ManualPaused: true, PauseSource: run.PauseSourceGlobal,
	})

	paused, err := op.SystemPause(ctx, &run.SystemPauseReq{Immediate: true})
	require.NoError(t, err)
	require.True(t, paused.Paused)
	waitSystemPauseSettled(t, op)
	assert.Empty(t, ctrl.pauseCallsSnapshot(), "a settled globally paused run needs no RPC on enable")

	resumed, err := op.SystemResume(ctx, &run.SystemResumeReq{})
	require.NoError(t, err)
	assert.Empty(t, resumed.ResumedRunIDs, "optimistic resume must not claim a pending target is resumed")
	assert.Equal(t, []string{"run-b"}, resumed.PendingRunIDs)
	awaitSignal(t, entered)

	_, err = op.SystemPause(ctx, &run.SystemPauseReq{Immediate: true})
	require.NoError(t, err)
	settled := waitSystemPauseSettled(t, op)
	assert.True(t, settled.Paused)
	require.Eventually(t, func() bool { return len(ctrl.pauseCallsSnapshot()) == 1 }, 2*time.Second, 5*time.Millisecond)
	assert.Equal(t, []string{"run-b"}, ctrl.pauseCallsSnapshot())
}

func TestSystemPause_RunActorPauseResumePause_SettlesPaused(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	h := startPauseSingleRun(t, "run-pause-resume-pause", pauseSingleWorkerHCL)
	require.Equal(t, run.StatusRunning, h.nodeCtrl.snapshot(h.runID, "worker.w1").status)
	ctrl := &runActorSystemRunController{actors: map[string]*run.RunActor{h.runID: h.runActor}}
	op := newSystemPauseOperator(newMemoryStateManager(), ctrl, now)
	upsertSystemSummary(t, op, run.RunSummary{RunID: h.runID, Status: run.RunStatusRunning})

	_, err := op.SystemPause(ctx, &run.SystemPauseReq{GraceSeconds: intPtr(30)})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		st := pauseResumeQueueStateOf(t, h)
		return st.Status == run.RunStatusPausing && st.ManualPaused
	}, 2*time.Second, 5*time.Millisecond)
	waitSystemPauseSettled(t, op)

	_, err = op.SystemResume(ctx, &run.SystemResumeReq{})
	require.NoError(t, err)
	require.Eventually(t, func() bool { return pauseResumeQueueStateOf(t, h).ResumeQueued }, 2*time.Second, 5*time.Millisecond)
	waitSystemPauseSettled(t, op)

	_, err = op.SystemPause(ctx, &run.SystemPauseReq{GraceSeconds: intPtr(30)})
	require.NoError(t, err)
	require.Eventually(t, func() bool { return !pauseResumeQueueStateOf(t, h).ResumeQueued }, 2*time.Second, 5*time.Millisecond)
	waitSystemPauseSettled(t, op)

	startsBefore := h.nodeCtrl.snapshot(h.runID, "worker.w1").startCalls
	sendPausedNodeEvent(t, h, "worker.w1")
	st := pauseResumeQueueStateOf(t, h)
	assert.Equal(t, run.RunStatusPaused, st.Status, "the queued resume must be superseded by the newer pause")
	assert.False(t, st.ResumeQueued)
	assert.True(t, st.ManualPaused)
	assert.Equal(t, startsBefore, h.nodeCtrl.snapshot(h.runID, "worker.w1").startCalls)

	_, err = op.SystemResume(ctx, &run.SystemResumeReq{})
	require.NoError(t, err)
	require.Eventually(t, func() bool { return pauseResumeQueueStateOf(t, h).Status == run.RunStatusRunning }, 2*time.Second, 5*time.Millisecond)
	waitSystemPauseSettled(t, op)
	assert.Equal(t, startsBefore+1, h.nodeCtrl.snapshot(h.runID, "worker.w1").startCalls)
}

func TestRunActor_StartRun_RejectedByDurableGlobalPauseGate(t *testing.T) {
	ctx := context.Background()
	h, gate := newGatedRunHarness(t, "run-start-gated", true)
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": pauseSingleWorkerHCL,
	})

	resp, err := h.runActor.StartRun(ctx, &run.StartRunReq{
		RunID: h.runID, PlanBlobKey: meta.Key, PlanSHA256: meta.SHA256,
	})
	require.NoError(t, err)
	assert.False(t, resp.Accepted)
	assert.Equal(t, run.ErrCodeSystemPaused, resp.ErrorCode)
	assert.NotEmpty(t, resp.ErrorMessage)
	state, err := h.runActor.GetRunState(ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	assert.Equal(t, run.ErrCodeNotFound, state.ErrorCode, "a rejected admission must not persist a Run")

	gate.setErr(errors.New("operator state unavailable"))
	_, err = h.runActor.StartRun(ctx, &run.StartRunReq{
		RunID: h.runID, PlanBlobKey: meta.Key, PlanSHA256: meta.SHA256,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "operator state unavailable")

	gate.setErr(nil)
	gate.setPaused(false, 0)
	resp, err = h.runActor.StartRun(ctx, &run.StartRunReq{
		RunID: h.runID, PlanBlobKey: meta.Key, PlanSHA256: meta.SHA256,
	})
	require.NoError(t, err)
	assert.True(t, resp.Accepted)
	assert.Equal(t, run.RunStatusRunning, resp.Status)
}

func TestRunActor_ManualResumeRejectedByDurableGlobalPauseGate(t *testing.T) {
	ctx := context.Background()
	h, gate := newGatedRunHarness(t, "run-manual-gated", false)
	startGatedRun(t, h)
	_, err := h.runActor.PauseRun(ctx, &run.PauseRunReq{})
	require.NoError(t, err)
	sendPausedNodeEvent(t, h, "worker.w1")
	require.Equal(t, run.RunStatusPaused, pauseSingleState(t, h).Status)
	gate.setPaused(true, 1)

	resp, err := h.runActor.ResumeRun(ctx, &run.ResumeRunReq{})
	require.NoError(t, err)
	assert.Equal(t, run.ErrCodeSystemPaused, resp.ErrorCode)
	assert.False(t, resp.Resumed)
	resp, err = h.runActor.ResumeRun(ctx, &run.ResumeRunReq{Source: run.PauseSourceManual, Generation: 9})
	require.NoError(t, err)
	assert.Equal(t, run.ErrCodeSystemPaused, resp.ErrorCode)
	assert.False(t, resp.Resumed)

	gate.setErr(errors.New("operator state unavailable"))
	_, err = h.runActor.ResumeRun(ctx, &run.ResumeRunReq{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "operator state unavailable")

	gate.setErr(nil)
	gate.setPaused(false, 0)
	resumed, err := h.runActor.ResumeRun(ctx, &run.ResumeRunReq{})
	require.NoError(t, err)
	assert.True(t, resumed.Resumed)

	h2, gate2 := newGatedRunHarness(t, "run-global-gated", false)
	startGatedRun(t, h2)
	_, err = h2.runActor.PauseRun(ctx, &run.PauseRunReq{PauseSource: run.PauseSourceGlobal, Generation: 1})
	require.NoError(t, err)
	gate2.setPaused(true, 2)
	blocked, err := h2.runActor.ResumeRun(ctx, &run.ResumeRunReq{})
	require.NoError(t, err)
	assert.Equal(t, run.ErrCodeSystemPaused, blocked.ErrorCode)
	bypass, err := h2.runActor.ResumeRun(ctx, &run.ResumeRunReq{Source: run.PauseSourceGlobal, Generation: 2})
	require.NoError(t, err)
	assert.True(t, bypass.Queued || bypass.Resumed)
	sendPausedNodeEvent(t, h2, "worker.w1")
	assert.Equal(t, run.RunStatusRunning, pauseResumeQueueStateOf(t, h2).Status)
}

func TestRunActor_GlobalGenerationFencing_StaleIntentsIgnored(t *testing.T) {
	ctx := context.Background()
	h := startPauseSingleRun(t, "run-gen-fencing", pauseSingleWorkerHCL)
	require.Equal(t, run.StatusRunning, h.nodeCtrl.snapshot(h.runID, "worker.w1").status)

	pause, err := h.runActor.PauseRun(ctx, &run.PauseRunReq{PauseSource: run.PauseSourceGlobal, Generation: 1})
	require.NoError(t, err)
	require.Equal(t, run.RunStatusPausing, pause.Status)

	resume, err := h.runActor.ResumeRun(ctx, &run.ResumeRunReq{Source: run.PauseSourceGlobal, Generation: 2})
	require.NoError(t, err)
	assert.True(t, resume.Queued)
	assert.True(t, pauseResumeQueueStateOf(t, h).ResumeQueued)

	stalePause, err := h.runActor.PauseRun(ctx, &run.PauseRunReq{PauseSource: run.PauseSourceGlobal, Generation: 1})
	require.NoError(t, err)
	assert.True(t, stalePause.Skipped)
	staleResume, err := h.runActor.ResumeRun(ctx, &run.ResumeRunReq{Source: run.PauseSourceGlobal, Generation: 1})
	require.NoError(t, err)
	assert.True(t, staleResume.Skipped)
	assert.True(t, pauseResumeQueueStateOf(t, h).ResumeQueued)

	sendPausedNodeEvent(t, h, "worker.w1")
	st := pauseResumeQueueStateOf(t, h)
	assert.Equal(t, run.RunStatusRunning, st.Status)
	assert.False(t, st.ResumeQueued)
	assert.False(t, st.ManualPaused)
}

func TestRunActor_QueuedResumeFencedByNewerPauseGeneration(t *testing.T) {
	ctx := context.Background()
	h := startPauseSingleRun(t, "run-gen-supersede", pauseSingleWorkerHCL)
	pause1, err := h.runActor.PauseRun(ctx, &run.PauseRunReq{PauseSource: run.PauseSourceGlobal, Generation: 1})
	require.NoError(t, err)
	require.Equal(t, run.RunStatusPausing, pause1.Status)
	_, err = h.runActor.ResumeRun(ctx, &run.ResumeRunReq{Source: run.PauseSourceGlobal, Generation: 2})
	require.NoError(t, err)
	require.True(t, pauseResumeQueueStateOf(t, h).ResumeQueued)

	pause3, err := h.runActor.PauseRun(ctx, &run.PauseRunReq{PauseSource: run.PauseSourceGlobal, Generation: 3})
	require.NoError(t, err)
	require.True(t, pause3.Paused)
	assert.False(t, pauseResumeQueueStateOf(t, h).ResumeQueued)

	patchPauseSingleState(t, h, func(doc map[string]any) {
		doc["resume_queued"] = true
		doc["resume_queued_source"] = run.PauseSourceGlobal
		doc["resume_queued_generation"] = 2
	})
	startsBefore := h.nodeCtrl.snapshot(h.runID, "worker.w1").startCalls
	sendPausedNodeEvent(t, h, "worker.w1")
	st := pauseResumeQueueStateOf(t, h)
	assert.Equal(t, run.RunStatusPaused, st.Status)
	assert.False(t, st.ResumeQueued)
	assert.True(t, st.ManualPaused)
	assert.Equal(t, startsBefore, h.nodeCtrl.snapshot(h.runID, "worker.w1").startCalls)

	resumed, err := h.runActor.ResumeRun(ctx, &run.ResumeRunReq{Source: run.PauseSourceGlobal, Generation: 4})
	require.NoError(t, err)
	assert.True(t, resumed.Resumed)
	assert.Equal(t, run.RunStatusRunning, pauseResumeQueueStateOf(t, h).Status)
}

type transientSaveFailStateManager struct {
	*memoryStateManager
	mu         sync.Mutex
	saveCalls  int
	failAtCall int
}

func (m *transientSaveFailStateManager) Save(ctx context.Context) error {
	m.mu.Lock()
	m.saveCalls++
	fail := m.failAtCall > 0 && m.saveCalls == m.failAtCall
	if fail {
		m.failAtCall = 0
	}
	m.mu.Unlock()
	if fail {
		m.Flush(ctx)
		return errors.New("transient operator state store outage")
	}
	return m.memoryStateManager.Save(ctx)
}

func (m *transientSaveFailStateManager) failAfterNextSaves(n int) {
	m.mu.Lock()
	m.failAtCall = m.saveCalls + n
	m.mu.Unlock()
}

func TestOperatorActor_SystemResume_TransientRecordErrorConvergesViaReminder(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	sm := &transientSaveFailStateManager{memoryStateManager: newMemoryStateManager()}
	reminders := newFakeReminderScheduler()
	ctrl := &fakeSystemRunController{runs: map[string]*fakeSystemRun{
		"run-b": {status: run.RunStatusRunning},
	}}
	op := run.NewOperatorActor(run.OperatorOptions{
		SystemRunController: ctrl,
		ReminderScheduler:   reminders,
		Clock:               func() time.Time { return now },
	})
	op.SetID(run.GlobalOperatorActorID)
	op.SetStateManager(sm)
	upsertSystemSummary(t, op, run.RunSummary{RunID: "run-b", Status: run.RunStatusRunning})
	_, err := op.SystemPause(ctx, &run.SystemPauseReq{Immediate: true})
	require.NoError(t, err)
	waitSystemPauseSettled(t, op)
	require.Eventually(t, func() bool { return ctrl.stateOf("run-b").manualPaused }, 2*time.Second, 5*time.Millisecond)

	sm.failAfterNextSaves(2)
	resumed, err := op.SystemResume(ctx, &run.SystemResumeReq{})
	require.NoError(t, err)
	assert.Empty(t, resumed.ResumedRunIDs, "optimistic resume must not claim confirmed resumed IDs")
	assert.Equal(t, []string{"run-b"}, resumed.PendingRunIDs)

	require.Eventually(t, func() bool {
		return reminders.isRegistered(run.SystemTransitionRetryReminderName)
	}, 2*time.Second, 5*time.Millisecond, "a failed progress write must arm the durable retry wake")
	pending, err := op.GetSystemPause(ctx, &run.GetSystemPauseReq{})
	require.NoError(t, err)
	assert.Equal(t, []string{"run-b"}, pending.PendingRunIDs)
	assert.Empty(t, pending.ResumedRunIDs)

	op.ReminderCall(run.SystemTransitionRetryReminderName, nil, "", "")
	settled := waitSystemPauseSettled(t, op)
	assert.False(t, settled.Paused)
	assert.Equal(t, []string{"run-b"}, settled.ResumedRunIDs)
	assert.Empty(t, settled.FailedRuns)
	require.Eventually(t, func() bool {
		return !reminders.isRegistered(run.SystemTransitionRetryReminderName)
	}, 2*time.Second, 5*time.Millisecond, "completed transition must unregister the retry wake")
	assert.Equal(t, run.RunStatusRunning, ctrl.stateOf("run-b").status)
}

func TestRunActor_StartRun_RecoveredPartialUploadFencedByAtomicPause(t *testing.T) {
	ctx := context.Background()
	h := startPauseSingleRun(t, "run-recovered-admission", pauseSingleWorkerHCL)
	dispatchedBefore := h.nodeCtrl.snapshot(h.runID, "worker.w1").startCalls

	// Simulate a process that persisted its RUNNING state for an upload ticket but died before
	// its first OperatorActor index registration and before its NodeActor seeding phase.
	patchPauseSingleState(t, h, func(doc map[string]any) {
		doc["seeds_applied"] = false
	})
	_, err := h.opActor.RemoveRun(ctx, &run.RemoveRunReq{RunID: h.runID})
	require.NoError(t, err)

	_, err = h.opActor.SystemPause(ctx, &run.SystemPauseReq{Immediate: true})
	require.NoError(t, err)
	locked, err := h.opActor.GetSystemPause(ctx, &run.GetSystemPauseReq{})
	require.NoError(t, err)
	require.True(t, locked.Paused)

	retried, err := h.runActor.StartRun(ctx, &run.StartRunReq{RunID: h.runID})
	require.NoError(t, err)
	assert.False(t, retried.Accepted, "a recovered never-admitted upload must not report HTTP 201 under the global lock")
	assert.Equal(t, run.ErrCodeSystemPaused, retried.ErrorCode)
	assert.NotEmpty(t, retried.ErrorMessage)
	state, err := h.runActor.GetRunState(ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	assert.Equal(t, run.ErrCodeNotFound, state.ErrorCode, "a refused recovered upload must release its partial state")
	assert.Equal(t, dispatchedBefore, h.nodeCtrl.snapshot(h.runID, "worker.w1").startCalls,
		"no worker task may be admitted while globally paused")

	_, err = h.opActor.SystemResume(ctx, &run.SystemResumeReq{})
	require.NoError(t, err)
	accepted, err := h.runActor.StartRun(ctx, &run.StartRunReq{RunID: h.runID})
	require.NoError(t, err)
	require.True(t, accepted.Accepted, "the upload must be retryable once the system resumes")
}

func TestRunActor_Reconcile_RemoteAnchorOverlapFencedByGlobalPause(t *testing.T) {
	const runID = "run-qc007-anchor-overlap"
	ctx := context.Background()
	hold := make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(hold) })
	entered := make(chan struct{}, 1)

	var pauseOp *run.OperatorActor
	h := newRunHarnessTunedWithDeps(t, runID, nil, func(o *run.RunOptions) {
		pauseOp = run.NewOperatorActor(run.OperatorOptions{
			SystemRunController: &fakeSystemRunController{runs: map[string]*fakeSystemRun{
				runID: {status: run.RunStatusRunning},
			}},
		})
		pauseOp.SetID(run.GlobalOperatorActorID)
		pauseOp.SetStateManager(newMemoryStateManager())
		o.OperatorIndex = &realGateOperatorAdapter{inner: &operatorAdapter{op: pauseOp}}
	})
	h.opActor = pauseOp
	h.gitAdapter.anchorHold = func(_, _ string) (chan struct{}, bool) {
		select {
		case entered <- struct{}{}:
		default:
		}
		return hold, true
	}
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": pauseSingleWorkerHCL,
	})

	type startResult struct {
		resp *run.StartRunResp
		err  error
	}
	done := make(chan startResult, 1)
	go func() {
		resp, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{
			RunID:       h.runID,
			PlanBlobKey: meta.Key,
			PlanSHA256:  meta.SHA256,
		})
		done <- startResult{resp: resp, err: err}
	}()

	awaitSignal(t, entered)
	pauseResp, err := pauseOp.SystemPause(ctx, &run.SystemPauseReq{
		Reason:    "maintenance during remote anchor push",
		Immediate: true,
	})
	require.NoError(t, err)
	require.True(t, pauseResp.Paused, "the durable global lock must commit while reconcile waits on the remote anchor push")
	releaseOnce.Do(func() { close(hold) })

	result := <-done
	require.NoError(t, result.err)
	require.NotNil(t, result.resp)
	assert.True(t, result.resp.Accepted, "the upload already won atomic OperatorActor admission before its first reconcile")
	assert.True(t, result.resp.Parked, "a later Pause All must report the admitted run as parked instead of rejecting and deleting its plan")
	assert.Empty(t, result.resp.ErrorCode)
	assert.Zero(t, h.nodeCtrl.snapshot(h.runID, "worker.w1").startCalls,
		"a fresh task must not be admitted after the durable pause commits during the anchor push")

	_, statErr := h.blobStore.Stat(ctx, meta.Key)
	require.NoError(t, statErr, "an admitted run's plan archive must survive a later global pause fence")

	// A cold RunActor must reload the parked run from the preserved archive after maintenance
	// resumes, then dispatch normally.
	h.rebuildColdRunActor(t)
	_, resumeErr := pauseOp.SystemResume(ctx, &run.SystemResumeReq{})
	require.NoError(t, resumeErr)
	recResp, recErr := h.runActor.Reconcile(ctx, &run.ReconcileReq{Reason: "cold_reload_after_resume"})
	require.NoError(t, recErr)
	require.NotNil(t, recResp)
	require.NotEqual(t, run.ErrCodeSystemPaused, recResp.ErrorCode)
	require.Eventually(t, func() bool {
		return h.nodeCtrl.snapshot(h.runID, "worker.w1").startCalls == 1
	}, 2*time.Second, 5*time.Millisecond, "the cold-reloaded admitted run must dispatch once the system resumes")
}

func TestOperatorActor_SchedulingAdmissionLeaseSerializesPauseFinalization(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	ctrl := &fakeSystemRunController{runs: map[string]*fakeSystemRun{
		"run-lease": {status: run.RunStatusRunning},
	}}
	reminders := newFakeReminderScheduler()
	op := run.NewOperatorActor(run.OperatorOptions{
		SystemRunController: ctrl,
		ReminderScheduler:   reminders,
		Clock:               func() time.Time { return now },
	})
	op.SetID(run.GlobalOperatorActorID)
	op.SetStateManager(newMemoryStateManager())
	upsertSystemSummary(t, op, run.RunSummary{RunID: "run-lease", Status: run.RunStatusRunning})

	lease, err := op.BeginSchedulingAdmission(ctx, &run.BeginSchedulingAdmissionReq{RunID: "run-lease"})
	require.NoError(t, err)
	require.True(t, lease.Granted)
	require.NotEmpty(t, lease.LeaseID)

	paused, err := op.SystemPause(ctx, &run.SystemPauseReq{Reason: "wait for in-flight admission", Immediate: true})
	require.NoError(t, err)
	assert.True(t, paused.Paused)
	assert.Zero(t, len(ctrl.pauseCallsSnapshot()), "Pause All must defer its durable transition while an admission lease is active")

	denied, err := op.BeginSchedulingAdmission(ctx, &run.BeginSchedulingAdmissionReq{RunID: "run-lease"})
	require.NoError(t, err)
	assert.False(t, denied.Granted, "fresh admission must be refused as soon as a pending Pause All is requested")
	assert.Equal(t, run.ErrCodeSystemPaused, denied.ErrorCode)

	released, err := op.EndSchedulingAdmission(ctx, &run.EndSchedulingAdmissionReq{LeaseID: lease.LeaseID})
	require.NoError(t, err)
	assert.True(t, released.Finalized)

	require.Eventually(t, func() bool {
		return len(ctrl.pauseCallsSnapshot()) == 1 && ctrl.stateOf("run-lease").pauseSource == run.PauseSourceGlobal
	}, 2*time.Second, 5*time.Millisecond, "releasing the last admission lease must finalize the deferred global pause")
	settled, err := op.GetSystemPause(ctx, &run.GetSystemPauseReq{})
	require.NoError(t, err)
	assert.True(t, settled.Paused)
	assert.Empty(t, settled.PendingRunIDs)
	assert.Empty(t, settled.FailedRuns)
}

// fakeCachedActorStateManager mirrors nib/daprhost cachedStateManager semantics:
// - Set stages a value; Get returns the staged value until Flush;
// - Save failure can retain staged state (or commit it ambiguously) like a timed-out transaction.
type fakeCachedActorStateManager struct {
	mu                  sync.Mutex
	persisted           map[string][]byte
	staged              map[string][]byte
	failNextSave        bool
	ifNextSaveAmbiguous bool
}

func newFakeCachedActorStateManager() *fakeCachedActorStateManager {
	return &fakeCachedActorStateManager{
		persisted: make(map[string][]byte),
		staged:    make(map[string][]byte),
	}
}

func (m *fakeCachedActorStateManager) Add(_ context.Context, stateName string, value any) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.persisted[stateName]; ok {
		return errors.New("duplicate persisted state")
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	m.staged[stateName] = raw
	return nil
}

func (m *fakeCachedActorStateManager) Get(_ context.Context, stateName string, reply any) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	raw, ok := m.staged[stateName]
	if !ok {
		var found bool
		raw, found = m.persisted[stateName]
		if !found {
			return errors.New("state not found")
		}
	}
	return json.Unmarshal(raw, reply)
}

func (m *fakeCachedActorStateManager) Set(_ context.Context, stateName string, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.staged[stateName] = raw
	return nil
}

func (m *fakeCachedActorStateManager) SetWithTTL(ctx context.Context, stateName string, value any, _ time.Duration) error {
	return m.Set(ctx, stateName, value)
}

func (m *fakeCachedActorStateManager) Remove(_ context.Context, stateName string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.staged, stateName)
	delete(m.persisted, stateName)
	return nil
}

func (m *fakeCachedActorStateManager) Contains(_ context.Context, stateName string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.staged[stateName]; ok {
		return true, nil
	}
	_, ok := m.persisted[stateName]
	return ok, nil
}

func (m *fakeCachedActorStateManager) Save(_ context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	ambiguous := m.failNextSave && m.ifNextSaveAmbiguous
	fail := m.failNextSave
	m.failNextSave = false
	m.ifNextSaveAmbiguous = false
	if fail && !ambiguous {
		// Production cachedStateManager returns before clearing staged entries, so the failed
		// transaction stays staged and a later SDK save hook could commit it.
		return errors.New("injected state store failure (staged retained)")
	}
	for k, raw := range m.staged {
		m.persisted[k] = append([]byte(nil), raw...)
	}
	m.staged = make(map[string][]byte)
	if ambiguous {
		return errors.New("injected ambiguous transaction outcome after commit")
	}
	return nil
}

func (m *fakeCachedActorStateManager) Flush(_ context.Context) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.staged = make(map[string][]byte)
}

func (m *fakeCachedActorStateManager) stageStatus() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.staged)
}

func (m *fakeCachedActorStateManager) failSave(retainStaged, commitBeforeError bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.failNextSave = retainStaged
	m.ifNextSaveAmbiguous = commitBeforeError
}

func TestOperatorActor_FailedSystemLockWriteIsDiscardedNotCommittedByLaterRead(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	sm := newFakeCachedActorStateManager()
	ctrl := &fakeSystemRunController{runs: map[string]*fakeSystemRun{
		"run-lock": {status: run.RunStatusRunning},
	}}
	op := run.NewOperatorActor(run.OperatorOptions{
		SystemRunController: ctrl,
		Clock:               func() time.Time { return now },
	})
	op.SetID(run.GlobalOperatorActorID)
	op.SetStateManager(sm)
	upsertSystemSummary(t, op, run.RunSummary{RunID: "run-lock", Status: run.RunStatusRunning})

	sm.failSave(true, false)
	_, err := op.SystemPause(ctx, &run.SystemPauseReq{Reason: "must not stage", Immediate: true})
	require.Error(t, err)
	assert.Equal(t, 0, sm.stageStatus(), "a failed durable lock write must discard staged state so a later read cannot commit it")

	// Simulate the Dapr SDK actor save hook (which calls Save after every successful method)
	// on a later status read. The discarded lock must never become durable or paused.
	status, getErr := op.GetSystemPause(ctx, &run.GetSystemPauseReq{})
	require.NoError(t, getErr)
	require.NoError(t, sm.Save(ctx))
	assert.False(t, status.Paused, "a failed lock write must not be resurrected by a later read")
	time.Sleep(50 * time.Millisecond)
	assert.Empty(t, ctrl.pauseCallsSnapshot())
}

func TestOperatorActor_AmbiguousLockCommitIsRecoveredAndWakeStartedByRead(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	sm := newFakeCachedActorStateManager()
	ctrl := &fakeSystemRunController{runs: map[string]*fakeSystemRun{
		"run-lock": {status: run.RunStatusRunning},
	}}
	op := run.NewOperatorActor(run.OperatorOptions{
		SystemRunController: ctrl,
		Clock:               func() time.Time { return now },
	})
	op.SetID(run.GlobalOperatorActorID)
	op.SetStateManager(sm)
	upsertSystemSummary(t, op, run.RunSummary{RunID: "run-lock", Status: run.RunStatusRunning})

	sm.failSave(true, true)
	_, err := op.SystemPause(ctx, &run.SystemPauseReq{Reason: "ambiguous", Immediate: true})
	require.Error(t, err, "the ambiguous write surfaced an error to the caller")

	status, getErr := op.GetSystemPause(ctx, &run.GetSystemPauseReq{})
	require.NoError(t, getErr)
	assert.True(t, status.Paused, "the re-read observes the durably committed lock")
	require.Eventually(t, func() bool {
		return ctrl.stateOf("run-lock").pauseSource == run.PauseSourceGlobal
	}, 2*time.Second, 5*time.Millisecond, "a later status read must wake the incomplete committed transition")
}

// transientResumeFailureController fails the first resume RPC for one Run and then delegates, so a
// retry of an incomplete transition can converge.
type transientResumeFailureController struct {
	*fakeSystemRunController
	failRunID string
	retryGate chan struct{}
	mu        sync.Mutex
	failed    bool
}

func (c *transientResumeFailureController) ResumeRun(
	ctx context.Context,
	runID string,
	req *run.ResumeRunReq,
) (*run.ResumeRunResp, error) {
	c.mu.Lock()
	shouldFail := c.failRunID == runID && !c.failed
	if shouldFail {
		c.failed = true
	}
	c.mu.Unlock()
	if shouldFail {
		return nil, errors.New("transient resume target failure")
	}
	if c.failRunID == runID && c.retryGate != nil {
		select {
		case <-c.retryGate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return c.fakeSystemRunController.ResumeRun(ctx, runID, req)
}

func TestOperatorActor_SystemResume_FailedTargetStaysConfirmedSeparatelyAndRetries(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	retryGate := make(chan struct{})
	var releaseOnce sync.Once
	releaseRetry := func() { releaseOnce.Do(func() { close(retryGate) }) }
	t.Cleanup(releaseRetry)
	ctrl := &transientResumeFailureController{
		fakeSystemRunController: &fakeSystemRunController{runs: map[string]*fakeSystemRun{
			"run-confirm": {status: run.RunStatusRunning},
			"run-retry":   {status: run.RunStatusRunning},
		}},
		failRunID: "run-retry",
		retryGate: retryGate,
	}
	op := newSystemPauseOperator(newMemoryStateManager(), ctrl, now)
	upsertSystemSummary(t, op, run.RunSummary{RunID: "run-confirm", Status: run.RunStatusRunning})
	upsertSystemSummary(t, op, run.RunSummary{RunID: "run-retry", Status: run.RunStatusRunning})

	_, err := op.SystemPause(ctx, &run.SystemPauseReq{Immediate: true})
	require.NoError(t, err)
	waitSystemPauseSettled(t, op)

	resumed, err := op.SystemResume(ctx, &run.SystemResumeReq{})
	require.NoError(t, err)
	assert.Empty(t, resumed.ResumedRunIDs, "optimistic resume must not claim pending targets are resumed")
	assert.ElementsMatch(t, []string{"run-confirm", "run-retry"}, resumed.PendingRunIDs)

	require.Eventually(t, func() bool {
		status, getErr := op.GetSystemPause(ctx, &run.GetSystemPauseReq{})
		return getErr == nil && len(status.PendingRunIDs) == 0 && len(status.FailedRuns) == 1 &&
			len(status.ResumedRunIDs) == 1
	}, 2*time.Second, 5*time.Millisecond)
	settled, err := op.GetSystemPause(ctx, &run.GetSystemPauseReq{})
	require.NoError(t, err)
	assert.Equal(t, []string{"run-confirm"}, settled.ResumedRunIDs,
		"authoritative status must list only confirmed resumed IDs")
	assert.Contains(t, settled.FailedRuns, "run-retry")
	assert.Empty(t, settled.QueuedRunIDs)

	_, retryErr := op.SystemResume(ctx, &run.SystemResumeReq{})
	require.NoError(t, retryErr)
	releaseRetry()
	require.Eventually(t, func() bool {
		status, getErr := op.GetSystemPause(ctx, &run.GetSystemPauseReq{})
		return getErr == nil && len(status.FailedRuns) == 0 &&
			len(status.PendingRunIDs) == 0 && len(status.ResumedRunIDs) == 2
	}, 2*time.Second, 10*time.Millisecond, "retrying an incomplete resume must converge and report both confirmed IDs")
	final, err := op.GetSystemPause(ctx, &run.GetSystemPauseReq{})
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"run-confirm", "run-retry"}, final.ResumedRunIDs)
}

func TestOperatorActor_SystemResume_QueuedTargetIsNotReportedAsResumed(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	ctrl := &fakeSystemRunController{runs: map[string]*fakeSystemRun{
		"run-confirm": {status: run.RunStatusRunning},
		"run-queue": {
			status:       run.RunStatusPausing,
			manualPaused: true,
			pauseSource:  run.PauseSourceGlobal,
		},
	}}
	op := newSystemPauseOperator(newMemoryStateManager(), ctrl, now)
	upsertSystemSummary(t, op, run.RunSummary{RunID: "run-confirm", Status: run.RunStatusRunning})
	upsertSystemSummary(t, op, run.RunSummary{
		RunID:        "run-queue",
		Status:       run.RunStatusPausing,
		ManualPaused: true,
		PauseSource:  run.PauseSourceGlobal,
	})

	_, err := op.SystemPause(ctx, &run.SystemPauseReq{Immediate: true})
	require.NoError(t, err)
	waitSystemPauseSettled(t, op)

	resumed, err := op.SystemResume(ctx, &run.SystemResumeReq{})
	require.NoError(t, err)
	assert.Empty(t, resumed.ResumedRunIDs)
	assert.Empty(t, resumed.QueuedRunIDs)
	assert.ElementsMatch(t, []string{"run-confirm", "run-queue"}, resumed.PendingRunIDs)

	require.Eventually(t, func() bool {
		status, getErr := op.GetSystemPause(ctx, &run.GetSystemPauseReq{})
		return getErr == nil && len(status.PendingRunIDs) == 0 &&
			len(status.ResumedRunIDs) == 1 && len(status.QueuedRunIDs) == 1
	}, 2*time.Second, 5*time.Millisecond)
	settled, err := op.GetSystemPause(ctx, &run.GetSystemPauseReq{})
	require.NoError(t, err)
	assert.False(t, settled.Paused)
	assert.Equal(t, []string{"run-confirm"}, settled.ResumedRunIDs)
	assert.Equal(t, []string{"run-queue"}, settled.QueuedRunIDs)
	assert.Equal(t, 1, settled.QueuedCount)
	assert.Empty(t, settled.FailedRuns)
}

// productionActorStateClientStub backs nib/daprhost's real cached state manager so the QC-017
// regressions exercise production Save/Flush/cache behavior instead of a test double.
type productionActorStateClientStub struct {
	daprclient.Client

	mu           sync.Mutex
	data         map[string][]byte
	failNextSave bool
	commitOnFail bool
	saveCalls    int
	getCalls     int
}

func newProductionActorStateClientStub() *productionActorStateClientStub {
	return &productionActorStateClientStub{data: make(map[string][]byte)}
}

func (c *productionActorStateClientStub) GetActorState(_ context.Context, req *daprclient.GetActorStateRequest) (*daprclient.GetActorStateResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.getCalls++
	raw, ok := c.data[req.KeyName]
	if !ok {
		return &daprclient.GetActorStateResponse{}, nil
	}
	return &daprclient.GetActorStateResponse{Data: append([]byte(nil), raw...)}, nil
}

func (c *productionActorStateClientStub) SaveStateTransactionally(
	_ context.Context,
	_, _ string,
	operations []*daprclient.ActorStateOperation,
) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.saveCalls++
	if c.failNextSave {
		ambiguous := c.commitOnFail
		c.failNextSave = false
		c.commitOnFail = false
		if !ambiguous {
			return errors.New("simulated state store write outage")
		}
		c.applyOperationsLocked(operations)
		return errors.New("simulated ambiguous transaction failure after commit")
	}
	c.applyOperationsLocked(operations)
	return nil
}

func (c *productionActorStateClientStub) applyOperationsLocked(operations []*daprclient.ActorStateOperation) {
	for _, op := range operations {
		if op.OperationType == "delete" {
			delete(c.data, op.Key)
			continue
		}
		c.data[op.Key] = append([]byte(nil), op.Value...)
	}
}

func (c *productionActorStateClientStub) failNext(commit bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.failNextSave = true
	c.commitOnFail = commit
}

func (c *productionActorStateClientStub) counts() (gets, saves int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.getCalls, c.saveCalls
}

func TestOperatorActor_ProductionCachedManagerFailedLockWriteIsNotCommittedByStatusRead(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	stub := newProductionActorStateClientStub()
	sm := daprhost.NewActorStateManager(run.OperatorActorType, run.GlobalOperatorActorID, stub)
	require.NotNil(t, sm)
	ctrl := &fakeSystemRunController{runs: map[string]*fakeSystemRun{
		"run-lock": {status: run.RunStatusRunning},
	}}
	op := run.NewOperatorActor(run.OperatorOptions{
		SystemRunController: ctrl,
		Clock:               func() time.Time { return now },
	})
	op.SetID(run.GlobalOperatorActorID)
	op.SetStateManager(sm)
	upsertSystemSummary(t, op, run.RunSummary{RunID: "run-lock", Status: run.RunStatusRunning})

	stub.failNext(false)
	_, err := op.SystemPause(ctx, &run.SystemPauseReq{Reason: "must not commit", Immediate: true})
	require.Error(t, err)

	getsBefore, savesBefore := stub.counts()
	status, err := op.GetSystemPause(ctx, &run.GetSystemPauseReq{})
	require.NoError(t, err)
	assert.False(t, status.Paused, "a failed lock write must not be resurrected by a later read")
	// Simulate the Dapr SDK save hook after the successful status method.
	require.NoError(t, sm.Save(ctx))
	getsAfter, savesAfter := stub.counts()
	assert.Greater(t, getsAfter, getsBefore, "the production cached manager must re-read remote state after Flush")
	assert.Equal(t, savesBefore, savesAfter,
		"the status read and SDK save hook must commit nothing after a failed lock write")
	time.Sleep(50 * time.Millisecond)
	assert.Empty(t, ctrl.pauseCallsSnapshot())
}

func TestOperatorActor_ProductionCachedManagerAmbiguousLockCommitIsRecoveredByStatusRead(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	stub := newProductionActorStateClientStub()
	sm := daprhost.NewActorStateManager(run.OperatorActorType, run.GlobalOperatorActorID, stub)
	require.NotNil(t, sm)
	ctrl := &fakeSystemRunController{runs: map[string]*fakeSystemRun{
		"run-lock": {status: run.RunStatusRunning},
	}}
	op := run.NewOperatorActor(run.OperatorOptions{
		SystemRunController: ctrl,
		Clock:               func() time.Time { return now },
	})
	op.SetID(run.GlobalOperatorActorID)
	op.SetStateManager(sm)
	upsertSystemSummary(t, op, run.RunSummary{RunID: "run-lock", Status: run.RunStatusRunning})

	stub.failNext(true)
	_, err := op.SystemPause(ctx, &run.SystemPauseReq{Reason: "ambiguous", Immediate: true})
	require.Error(t, err, "the ambiguous write surfaced an error to the caller")

	getsBefore, _ := stub.counts()
	status, err := op.GetSystemPause(ctx, &run.GetSystemPauseReq{})
	require.NoError(t, err)
	assert.True(t, status.Paused, "the re-read must observe the committed lock despite stale cache")
	getsAfter, _ := stub.counts()
	assert.Greater(t, getsAfter, getsBefore, "the production cached manager must discard cache and refetch")
	require.Eventually(t, func() bool {
		return ctrl.stateOf("run-lock").pauseSource == run.PauseSourceGlobal
	}, 2*time.Second, 5*time.Millisecond, "the status read must wake the incomplete committed transition")

	require.NoError(t, sm.Save(ctx))
	assert.Equal(t, run.PauseSourceGlobal, ctrl.stateOf("run-lock").pauseSource)
}
