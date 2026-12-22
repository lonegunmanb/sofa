package run_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeSystemRun struct {
	status       run.RunStatus
	manualPaused bool
	pauseSource  string
	resumeQueued bool
	revision     uint64
}

type fakeSystemRunController struct {
	mu            sync.Mutex
	runs          map[string]*fakeSystemRun
	pauseCalls    []string
	resumeCalls   []string
	pauseGate     <-chan struct{}
	resumeGate    <-chan struct{}
	pauseEntered  chan<- struct{}
	resumeEntered chan<- struct{}
	pauseErr      error
	resumeErr     error
}

func (f *fakeSystemRunController) stateOf(runID string) fakeSystemRun {
	f.mu.Lock()
	defer f.mu.Unlock()
	if item, ok := f.runs[runID]; ok {
		return *item
	}
	return fakeSystemRun{}
}

func (f *fakeSystemRunController) setRun(runID string, item fakeSystemRun) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := item
	f.runs[runID] = &cp
}

func (f *fakeSystemRunController) pauseCallsSnapshot() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.pauseCalls...)
}

func (f *fakeSystemRunController) resumeCallsSnapshot() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.resumeCalls...)
}

func (f *fakeSystemRunController) waitGate(ctx context.Context, gate <-chan struct{}) error {
	if gate == nil {
		return nil
	}
	select {
	case <-gate:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func notifyEntered(ch chan<- struct{}) {
	if ch == nil {
		return
	}
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (f *fakeSystemRunController) PauseRun(ctx context.Context, runID string, req *run.PauseRunReq) (*run.PauseRunResp, error) {
	f.mu.Lock()
	f.pauseCalls = append(f.pauseCalls, runID)
	gate, entered, beforeErr := f.pauseGate, f.pauseEntered, f.pauseErr
	f.mu.Unlock()
	notifyEntered(entered)
	if err := f.waitGate(ctx, gate); err != nil {
		return nil, err
	}
	if beforeErr != nil {
		return nil, beforeErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	item, ok := f.runs[runID]
	if !ok {
		return &run.PauseRunResp{ErrorCode: run.ErrCodeNotFound, ErrorMessage: "run not found"}, nil
	}
	source := req.PauseSource
	if source == "" {
		source = run.PauseSourceManual
	}
	if source == run.PauseSourceGlobal && item.manualPaused && item.pauseSource != run.PauseSourceGlobal {
		return &run.PauseRunResp{
			RunID:       runID,
			Status:      item.status,
			PauseSource: item.pauseSource,
			Skipped:     true,
			Revision:    item.revision,
		}, nil
	}
	if item.status == run.RunStatusFailed || item.status == run.RunStatusSucceeded || item.status == run.RunStatusDeleted {
		return &run.PauseRunResp{RunID: runID, Status: item.status, ErrorCode: run.ErrCodeConflict, ErrorMessage: "terminal", Revision: item.revision}, nil
	}
	item.manualPaused = true
	item.pauseSource = source
	item.resumeQueued = false
	if item.status != run.RunStatusPausing {
		item.status = run.RunStatusPaused
	}
	return &run.PauseRunResp{
		Paused:      true,
		RunID:       runID,
		Status:      item.status,
		PauseSource: item.pauseSource,
		Revision:    item.revision,
	}, nil
}

func (f *fakeSystemRunController) ResumeRun(ctx context.Context, runID string, req *run.ResumeRunReq) (*run.ResumeRunResp, error) {
	f.mu.Lock()
	f.resumeCalls = append(f.resumeCalls, runID)
	gate, entered, beforeErr := f.resumeGate, f.resumeEntered, f.resumeErr
	f.mu.Unlock()
	notifyEntered(entered)
	if err := f.waitGate(ctx, gate); err != nil {
		return nil, err
	}
	if beforeErr != nil {
		return nil, beforeErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	item, ok := f.runs[runID]
	if !ok {
		return &run.ResumeRunResp{ErrorCode: run.ErrCodeNotFound, ErrorMessage: "run not found"}, nil
	}
	source := req.Source
	if source == "" {
		source = run.PauseSourceManual
	}
	if source == run.PauseSourceGlobal {
		if item.status == run.RunStatusFailed || !item.manualPaused || item.pauseSource != run.PauseSourceGlobal {
			return &run.ResumeRunResp{
				RunID:       runID,
				Status:      item.status,
				PauseSource: item.pauseSource,
				Skipped:     true,
				Revision:    item.revision,
			}, nil
		}
	}
	if item.status == run.RunStatusPausing {
		item.resumeQueued = true
		return &run.ResumeRunResp{
			Queued:      true,
			RunID:       runID,
			Status:      item.status,
			PauseSource: item.pauseSource,
			Revision:    item.revision,
		}, nil
	}
	item.manualPaused = false
	item.pauseSource = ""
	item.resumeQueued = false
	item.status = run.RunStatusRunning
	return &run.ResumeRunResp{
		Resumed:  true,
		RunID:    runID,
		Status:   item.status,
		Revision: item.revision,
	}, nil
}

func newSystemPauseOperator(sm *memoryStateManager, ctrl run.SystemRunController, now time.Time) *run.OperatorActor {
	op := run.NewOperatorActor(run.OperatorOptions{
		SystemRunController: ctrl,
		Clock:               func() time.Time { return now },
	})
	op.SetID(run.GlobalOperatorActorID)
	op.SetStateManager(sm)
	return op
}

func upsertSystemSummary(t *testing.T, op *run.OperatorActor, summary run.RunSummary) {
	t.Helper()
	_, err := op.UpsertRun(context.Background(), &run.UpsertRunReq{Summary: summary})
	require.NoError(t, err)
}

func TestRunActor_PauseProvenance_ManualPauseNotTouchedByGlobal(t *testing.T) {
	ctx := context.Background()
	hA := startPauseSingleRun(t, "run-a", pauseSingleWorkerHCL)

	resp, err := hA.runActor.PauseRun(ctx, &run.PauseRunReq{})
	require.NoError(t, err)
	require.True(t, resp.Paused)
	assert.Equal(t, run.PauseSourceManual, resp.PauseSource)

	// A global pause must leave the manually paused run untouched.
	gp, err := hA.runActor.PauseRun(ctx, &run.PauseRunReq{PauseSource: run.PauseSourceGlobal})
	require.NoError(t, err)
	assert.True(t, gp.Skipped)
	assert.Equal(t, run.PauseSourceManual, gp.PauseSource)

	// A global resume must not revive the manually paused run.
	gr, err := hA.runActor.ResumeRun(ctx, &run.ResumeRunReq{Source: run.PauseSourceGlobal})
	require.NoError(t, err)
	assert.True(t, gr.Skipped)
	assert.Contains(t, []run.RunStatus{run.RunStatusPaused, run.RunStatusPausing}, gr.Status)

	state, err := hA.runActor.GetRunState(ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	assert.Contains(t, []run.RunStatus{run.RunStatusPaused, run.RunStatusPausing}, state.Status)
	assert.True(t, state.ManualPaused)
	assert.Equal(t, run.PauseSourceManual, state.PauseSource)
}

func TestRunActor_PauseProvenance_GlobalPauseResumedOnlyByGlobal(t *testing.T) {
	ctx := context.Background()
	hB := startPauseSingleRun(t, "run-b", pauseSingleWorkerHCL)

	resp, err := hB.runActor.PauseRun(ctx, &run.PauseRunReq{PauseSource: run.PauseSourceGlobal})
	require.NoError(t, err)
	require.True(t, resp.Paused)
	assert.Equal(t, run.PauseSourceGlobal, resp.PauseSource)

	state, err := hB.runActor.GetRunState(ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	assert.Equal(t, run.PauseSourceGlobal, state.PauseSource)

	gr, err := hB.runActor.ResumeRun(ctx, &run.ResumeRunReq{Source: run.PauseSourceGlobal})
	require.NoError(t, err)
	assert.True(t, gr.Queued || gr.Resumed)
	if gr.Queued {
		// A queued resume applies when the cooperative hand-in settles through OnNodeEvent.
		sendPausedNodeEvent(t, hB, "worker.w1")
	}
	state, err = hB.runActor.GetRunState(ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	assert.False(t, state.ManualPaused)
	assert.Empty(t, state.PauseSource)
	assert.Equal(t, run.RunStatusRunning, state.Status)
}

func TestRunActor_PauseProvenance_GlobalResumeSkipsFailedRun(t *testing.T) {
	ctx := context.Background()
	hC := startPauseSingleRun(t, "run-c", pauseSingleWorkerHCL)
	patchPauseSingleState(t, hC, func(doc map[string]any) {
		doc["status"] = string(run.RunStatusFailed)
		doc["manual_paused"] = true
		doc["pause_source"] = run.PauseSourceGlobal
	})
	// Reload the mutated persisted state through a cold actor activation.
	hC.rebuildColdRunActor(t)

	gp, err := hC.runActor.PauseRun(ctx, &run.PauseRunReq{PauseSource: run.PauseSourceGlobal})
	require.NoError(t, err)
	assert.NotEmpty(t, gp.ErrorCode, "global pause must refuse a terminal FAILED run")
	assert.Equal(t, run.RunStatusFailed, gp.Status)

	resp, err := hC.runActor.ResumeRun(ctx, &run.ResumeRunReq{Source: run.PauseSourceGlobal})
	require.NoError(t, err)
	assert.True(t, resp.Skipped)
	assert.Equal(t, run.RunStatusFailed, resp.Status)
	state, err := hC.runActor.GetRunState(ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusFailed, state.Status)
	assert.Equal(t, run.PauseSourceGlobal, state.PauseSource)
}

func TestOperatorActor_SystemPauseResume_ManualIsolationAndRestart(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	sm := newMemoryStateManager()
	ctrl := &fakeSystemRunController{runs: map[string]*fakeSystemRun{
		"run-a": {status: run.RunStatusPaused, manualPaused: true, pauseSource: run.PauseSourceManual},
		"run-b": {status: run.RunStatusRunning},
		"run-c": {status: run.RunStatusFailed},
	}}
	op := newSystemPauseOperator(sm, ctrl, now)
	upsertSystemSummary(t, op, run.RunSummary{RunID: "run-a", Status: run.RunStatusPaused, ManualPaused: true, PauseSource: run.PauseSourceManual})
	upsertSystemSummary(t, op, run.RunSummary{RunID: "run-b", Status: run.RunStatusRunning})
	upsertSystemSummary(t, op, run.RunSummary{RunID: "run-c", Status: run.RunStatusFailed})

	pauseResp, err := op.SystemPause(ctx, &run.SystemPauseReq{Reason: "maintenance"})
	require.NoError(t, err)
	require.True(t, pauseResp.Paused)
	assert.Equal(t, 1, pauseResp.GlobalPausedCount)
	assert.Equal(t, 1, pauseResp.ManualPausedCount)
	assert.Equal(t, []string{"run-b"}, pauseResp.AffectedRunIDs)
	assert.Empty(t, pauseResp.FailedRuns)

	require.Eventually(t, func() bool {
		return ctrl.stateOf("run-b").pauseSource == run.PauseSourceGlobal
	}, 2*time.Second, 5*time.Millisecond)
	assert.Equal(t, []string{"run-b"}, ctrl.pauseCallsSnapshot())
	assert.Equal(t, run.PauseSourceManual, ctrl.stateOf("run-a").pauseSource)
	assert.Equal(t, run.RunStatusFailed, ctrl.stateOf("run-c").status)

	require.Eventually(t, func() bool {
		status, err := op.GetSystemPause(ctx, &run.GetSystemPauseReq{})
		return err == nil && len(status.PendingRunIDs) == 0 &&
			status.GlobalPausedCount == 1 && status.ManualPausedCount == 1
	}, 2*time.Second, 5*time.Millisecond)

	// Repeated pause is idempotent and reports the same current summary without extra RPCs.
	repeat, err := op.SystemPause(ctx, &run.SystemPauseReq{Reason: "maintenance"})
	require.NoError(t, err)
	assert.Equal(t, []string{"run-b"}, repeat.AffectedRunIDs)
	assert.Equal(t, []string{"run-b"}, ctrl.pauseCallsSnapshot())

	// New OperatorActor instance over the same durable state simulates a server restart.
	restarted := newSystemPauseOperator(sm, ctrl, now.Add(time.Minute))
	status, err := restarted.GetSystemPause(ctx, &run.GetSystemPauseReq{})
	require.NoError(t, err)
	assert.True(t, status.Paused)
	assert.Equal(t, 1, status.GlobalPausedCount)
	assert.Equal(t, 1, status.ManualPausedCount)

	// Global resume resumes only B; A stays manually paused and C stays FAILED.
	resumeResp, err := restarted.SystemResume(ctx, &run.SystemResumeReq{})
	require.NoError(t, err)
	assert.False(t, resumeResp.Paused)
	assert.Empty(t, resumeResp.ResumedRunIDs, "optimistic resume must not claim a pending target is resumed")
	assert.Equal(t, []string{"run-b"}, resumeResp.PendingRunIDs)
	assert.Equal(t, 0, resumeResp.GlobalPausedCount)
	assert.Equal(t, 1, resumeResp.ManualPausedCount)

	require.Eventually(t, func() bool {
		st := ctrl.stateOf("run-b")
		return st.status == run.RunStatusRunning && st.pauseSource == ""
	}, 2*time.Second, 5*time.Millisecond)
	assert.Equal(t, []string{"run-b"}, ctrl.resumeCallsSnapshot())
	assert.True(t, ctrl.stateOf("run-a").manualPaused)
	assert.Equal(t, run.PauseSourceManual, ctrl.stateOf("run-a").pauseSource)
	assert.Equal(t, run.RunStatusFailed, ctrl.stateOf("run-c").status)

	require.Eventually(t, func() bool {
		s, err := restarted.GetSystemPause(ctx, &run.GetSystemPauseReq{})
		return err == nil && len(s.PendingRunIDs) == 0
	}, 2*time.Second, 5*time.Millisecond)

	// Repeated resume is idempotent and reports the confirmed resumed target from durable state.
	again, err := restarted.SystemResume(ctx, &run.SystemResumeReq{})
	require.NoError(t, err)
	assert.Equal(t, []string{"run-b"}, again.ResumedRunIDs)
	assert.Equal(t, 1, again.ManualPausedCount)
}

func TestOperatorActor_SystemPause_RejectsInvalidGrace(t *testing.T) {
	ctx := context.Background()
	sm := newMemoryStateManager()
	op := newSystemPauseOperator(sm, &fakeSystemRunController{runs: map[string]*fakeSystemRun{}}, time.Now())
	zero := 0
	resp, err := op.SystemPause(ctx, &run.SystemPauseReq{GraceSeconds: &zero})
	require.NoError(t, err)
	assert.Equal(t, run.ErrCodeInvalidInput, resp.ErrorCode)
	status, err := op.GetSystemPause(ctx, &run.GetSystemPauseReq{})
	require.NoError(t, err)
	assert.False(t, status.Paused)
}
