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
	var (
		gate      <-chan struct{}
		entered   chan<- struct{}
		beforeErr error
	)
	func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.pauseCalls = append(f.pauseCalls, runID)
		gate, entered, beforeErr = f.pauseGate, f.pauseEntered, f.pauseErr
	}()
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
	var (
		gate      <-chan struct{}
		entered   chan<- struct{}
		beforeErr error
	)
	func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.resumeCalls = append(f.resumeCalls, runID)
		gate, entered, beforeErr = f.resumeGate, f.resumeEntered, f.resumeErr
	}()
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
		estopPaused := item.pauseSource == run.PauseSourceEstop
		if item.status == run.RunStatusFailed || !item.manualPaused || (item.pauseSource != run.PauseSourceGlobal && !estopPaused) {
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

func TestOperatorActor_SystemEmergencyStop_NoCooperativePauseAndRestart(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	sm := newMemoryStateManager()
	ctrl := &fakeSystemRunController{runs: map[string]*fakeSystemRun{
		"run-a": {status: run.RunStatusPaused, manualPaused: true, pauseSource: run.PauseSourceManual},
		"run-b": {status: run.RunStatusRunning},
		"run-c": {status: run.RunStatusFailed},
		"run-d": {status: run.RunStatusSucceeded},
	}}
	op := newSystemPauseOperator(sm, ctrl, now)
	upsertSystemSummary(t, op, run.RunSummary{RunID: "run-a", Status: run.RunStatusPaused, ManualPaused: true, PauseSource: run.PauseSourceManual})
	upsertSystemSummary(t, op, run.RunSummary{RunID: "run-b", Status: run.RunStatusRunning})
	upsertSystemSummary(t, op, run.RunSummary{RunID: "run-c", Status: run.RunStatusFailed})
	upsertSystemSummary(t, op, run.RunSummary{RunID: "run-d", Status: run.RunStatusSucceeded})

	resp, err := op.SystemEmergencyStop(ctx, &run.SystemEmergencyStopReq{Reason: "runaway tokens"})
	require.NoError(t, err)
	assert.True(t, resp.EStop)
	assert.Equal(t, run.PauseSourceEstop, resp.PauseSource)
	assert.True(t, resp.Immediate)
	assert.Equal(t, []string{"run-b"}, resp.AffectedRunIDs)
	// E-Stop is noncooperative (no waiting for a graceful hand-in), but it MUST still park the
	// authoritative RunActor through the durable pending transition so worker leases retire and
	// resume can recover from the last checkpoint.
	require.Eventually(t, func() bool {
		calls := ctrl.pauseCallsSnapshot()
		snapshot := ctrl.stateOf("run-b")
		return len(calls) == 1 && calls[0] == "run-b" &&
			snapshot.status == run.RunStatusPaused &&
			snapshot.pauseSource == run.PauseSourceEstop &&
			snapshot.manualPaused
	}, 2*time.Second, 5*time.Millisecond)
	assert.Equal(t, 1, resp.GlobalPausedCount)
	assert.Equal(t, 1, resp.ManualPausedCount)

	restarted := newSystemPauseOperator(sm, ctrl, now.Add(time.Minute))
	status, err := restarted.GetSystemPause(ctx, &run.GetSystemPauseReq{})
	require.NoError(t, err)
	assert.True(t, status.Paused)
	assert.True(t, status.EStop, "E-Stop latch must survive server restart")
	assert.Equal(t, run.PauseSourceEstop, status.PauseSource)
	assert.Equal(t, 1, status.GlobalPausedCount)
	assert.Equal(t, 1, status.ManualPausedCount)

	resumeResp, err := restarted.SystemResume(ctx, &run.SystemResumeReq{})
	require.NoError(t, err)
	assert.False(t, resumeResp.Paused)
	assert.False(t, resumeResp.EStop)
	require.Eventually(t, func() bool {
		return len(ctrl.resumeCallsSnapshot()) > 0
	}, 2*time.Second, 5*time.Millisecond)
	assert.True(t, ctrl.stateOf("run-a").manualPaused, "manual pause must be preserved across E-Stop resume")
	assert.Equal(t, run.PauseSourceManual, ctrl.stateOf("run-a").pauseSource)
	require.Eventually(t, func() bool {
		snapshot := ctrl.stateOf("run-b")
		return snapshot.status == run.RunStatusRunning && snapshot.pauseSource == "" && !snapshot.manualPaused
	}, 2*time.Second, 5*time.Millisecond)
	assert.Equal(t, run.RunStatusFailed, ctrl.stateOf("run-c").status)
	assert.Equal(t, run.RunStatusSucceeded, ctrl.stateOf("run-d").status)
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

func TestOperatorActor_RecordWorkerEstopOutcomes_PersistsAndIgnoresStaleGeneration(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)
	sm := newMemoryStateManager()
	ctrl := &fakeSystemRunController{runs: map[string]*fakeSystemRun{
		"run-a": {status: run.RunStatusRunning},
	}}
	op := newSystemPauseOperator(sm, ctrl, now)
	upsertSystemSummary(t, op, run.RunSummary{RunID: "run-a", Status: run.RunStatusRunning})

	estop, err := op.SystemEmergencyStop(ctx, &run.SystemEmergencyStopReq{Reason: "estop"})
	require.NoError(t, err)
	require.NotZero(t, estop.Generation)
	assert.Equal(t, run.WorkerEstopStatusPending, estop.WorkerEstopStatus)

	stale, err := op.RecordWorkerEstopOutcomes(ctx, &run.RecordWorkerEstopOutcomesReq{
		Generation:         estop.Generation + 10,
		UnreachableWorkers: []string{"stale-worker"},
		KilledLeases:       99,
	})
	require.NoError(t, err)
	assert.Equal(t, run.WorkerEstopStatusPending, stale.Summary.WorkerEstopStatus,
		"outcomes from a different generation must not be applied")

	recorded, err := op.RecordWorkerEstopOutcomes(ctx, &run.RecordWorkerEstopOutcomesReq{
		Generation: estop.Generation,
		WorkerAcks: []run.WorkerEstopAck{
			{WorkerAppID: "worker-b", KilledLeases: 1},
			{WorkerAppID: "worker-a", KilledLeases: 2},
		},
		UnreachableWorkers: []string{"worker-c"},
		KilledLeases:       3,
	})
	require.NoError(t, err)
	assert.Equal(t, run.WorkerEstopStatusUnreachable, recorded.Summary.WorkerEstopStatus)
	assert.Equal(t, 3, recorded.Summary.KilledLeases)
	require.Len(t, recorded.Summary.WorkerAcks, 2)
	assert.Equal(t, "worker-a", recorded.Summary.WorkerAcks[0].WorkerAppID)
	assert.Equal(t, []string{"worker-c"}, recorded.Summary.UnreachableWorkers)

	restarted := newSystemPauseOperator(sm, ctrl, now.Add(time.Minute))
	status, err := restarted.GetSystemPause(ctx, &run.GetSystemPauseReq{})
	require.NoError(t, err)
	assert.Equal(t, estop.Generation, status.Generation)
	assert.Equal(t, run.WorkerEstopStatusUnreachable, status.WorkerEstopStatus,
		"generation-scoped worker outcomes must survive actor restart/reload")
	assert.Equal(t, 3, status.KilledLeases)
	assert.Equal(t, []string{"worker-c"}, status.UnreachableWorkers)

	staleAfter, err := restarted.RecordWorkerEstopOutcomes(ctx, &run.RecordWorkerEstopOutcomesReq{
		Generation:         estop.Generation - 1,
		DiscoveryFailed:    true,
		DiscoveryError:     "stale",
		UnreachableWorkers: []string{"stale-worker"},
	})
	require.NoError(t, err)
	assert.Equal(t, run.WorkerEstopStatusUnreachable, staleAfter.Summary.WorkerEstopStatus)
	assert.Equal(t, 3, staleAfter.Summary.KilledLeases)
}

func TestOperatorActor_RecordWorkerEstopOutcomes_MergesDuplicatesAndPreservesConfirmedKills(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 23, 1, 0, 0, 0, time.UTC)
	sm := newMemoryStateManager()
	op := newSystemPauseOperator(sm, &fakeSystemRunController{runs: map[string]*fakeSystemRun{}}, now)

	estop, err := op.SystemEmergencyStop(ctx, &run.SystemEmergencyStopReq{Reason: "duplicate merge"})
	require.NoError(t, err)
	require.NotZero(t, estop.Generation)

	first, err := op.RecordWorkerEstopOutcomes(ctx, &run.RecordWorkerEstopOutcomesReq{
		Generation: estop.Generation,
		WorkerAcks: []run.WorkerEstopAck{
			{WorkerAppID: "worker-a", ProcessID: "p-a", KilledLeases: 2, KilledTaskIDs: []string{"task-1", "task-2"}},
		},
		UnreachableWorkers: []string{"worker-c"},
		KilledLeases:       2,
	})
	require.NoError(t, err)
	assert.Equal(t, run.WorkerEstopStatusUnreachable, first.Summary.WorkerEstopStatus)
	assert.Equal(t, 2, first.Summary.KilledLeases)
	require.Len(t, first.Summary.WorkerAcks, 1)
	assert.Equal(t, 2, first.Summary.WorkerAcks[0].KilledLeases)

	duplicate, err := op.RecordWorkerEstopOutcomes(ctx, &run.RecordWorkerEstopOutcomesReq{
		Generation: estop.Generation,
		WorkerAcks: []run.WorkerEstopAck{
			{WorkerAppID: "worker-a", ProcessID: "p-a", KilledLeases: 0},
		},
		UnreachableWorkers: []string{},
		KilledLeases:       0,
	})
	require.NoError(t, err)
	assert.Equal(t, 2, duplicate.Summary.KilledLeases, "a duplicate zero-kill acknowledgement must not erase the confirmed kill count")
	require.Len(t, duplicate.Summary.WorkerAcks, 1)
	assert.Equal(t, 2, duplicate.Summary.WorkerAcks[0].KilledLeases)
	assert.Equal(t, []string{"task-1", "task-2"}, duplicate.Summary.WorkerAcks[0].KilledTaskIDs)
	assert.Equal(t, []string{"worker-c"}, duplicate.Summary.UnreachableWorkers)
	assert.Equal(t, run.WorkerEstopStatusUnreachable, duplicate.Summary.WorkerEstopStatus)

	discoveryFailure, err := op.RecordWorkerEstopOutcomes(ctx, &run.RecordWorkerEstopOutcomesReq{
		Generation:      estop.Generation,
		DiscoveryFailed: true,
		DiscoveryError:  "registry unavailable on retry",
	})
	require.NoError(t, err)
	assert.Equal(t, 2, discoveryFailure.Summary.KilledLeases, "a transient discovery failure on retry must preserve confirmed outcomes")
	require.Len(t, discoveryFailure.Summary.WorkerAcks, 1)
	assert.Equal(t, "worker-a", discoveryFailure.Summary.WorkerAcks[0].WorkerAppID)
	assert.Equal(t, 2, discoveryFailure.Summary.WorkerAcks[0].KilledLeases)
	assert.Equal(t, []string{"worker-c"}, discoveryFailure.Summary.UnreachableWorkers)
	assert.Equal(t, run.WorkerEstopStatusUnreachable, discoveryFailure.Summary.WorkerEstopStatus)

	merged, err := op.RecordWorkerEstopOutcomes(ctx, &run.RecordWorkerEstopOutcomesReq{
		Generation: estop.Generation,
		WorkerAcks: []run.WorkerEstopAck{
			{WorkerAppID: "worker-a", KilledLeases: 1, KilledTaskIDs: []string{"task-3"}},
			{WorkerAppID: "worker-b", ProcessID: "p-b", KilledLeases: 4},
		},
		KilledLeases: 5,
	})
	require.NoError(t, err)
	assert.Equal(t, 6, merged.Summary.KilledLeases, "merged acknowledgements must keep the maximum per-worker kills")
	require.Len(t, merged.Summary.WorkerAcks, 2)
	assert.Equal(t, "worker-a", merged.Summary.WorkerAcks[0].WorkerAppID)
	assert.Equal(t, 2, merged.Summary.WorkerAcks[0].KilledLeases)
	assert.Equal(t, []string{"task-1", "task-2", "task-3"}, merged.Summary.WorkerAcks[0].KilledTaskIDs)
	assert.Equal(t, "worker-b", merged.Summary.WorkerAcks[1].WorkerAppID)
	assert.Equal(t, 4, merged.Summary.WorkerAcks[1].KilledLeases)
	assert.Equal(t, []string{"worker-c"}, merged.Summary.UnreachableWorkers)

	restarted := newSystemPauseOperator(sm, &fakeSystemRunController{runs: map[string]*fakeSystemRun{}}, now.Add(time.Minute))
	status, err := restarted.GetSystemPause(ctx, &run.GetSystemPauseReq{})
	require.NoError(t, err)
	assert.Equal(t, 6, status.KilledLeases)
	require.Len(t, status.WorkerAcks, 2)
	assert.Equal(t, []string{"worker-c"}, status.UnreachableWorkers)
}
