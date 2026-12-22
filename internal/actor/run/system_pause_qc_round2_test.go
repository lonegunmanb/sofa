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

// qcOperatorSnapshot mirrors the persisted OperatorActor state needed by the QC-002/003/004
// regressions so tests can observe durable outcomes without waking the transition through
// GetSystemPause.
type qcOperatorSnapshot struct {
	Runs             map[string]run.RunSummary  `json:"runs"`
	SystemGeneration uint64                     `json:"system_generation,omitempty"`
	SystemTransition *run.SystemPauseTransition `json:"system_transition,omitempty"`
}

func qcLoadOperatorSnapshot(sm *memoryStateManager) (qcOperatorSnapshot, error) {
	var snap qcOperatorSnapshot
	err := sm.Get(context.Background(), "operator_actor_v1", &snap)
	return snap, err
}

func qcTransitionTarget(snap qcOperatorSnapshot, runID string) run.SystemPauseTarget {
	if snap.SystemTransition == nil {
		return run.SystemPauseTarget{}
	}
	for _, target := range snap.SystemTransition.Targets {
		if target.RunID == runID {
			return target
		}
	}
	return run.SystemPauseTarget{}
}

// QC-002: a per-run transport failure persisted as SystemTargetFailed must arm a generation-fenced
// durable retry even when no status read or repeated public mutation wakes the transition.
func TestOperatorActor_SystemResume_FailedTargetConvergesViaRetryReminderWithoutStatusRead(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	retryGate := make(chan struct{})
	var releaseOnce sync.Once
	releaseRetry := func() { releaseOnce.Do(func() { close(retryGate) }) }
	t.Cleanup(releaseRetry)

	reminders := newFakeReminderScheduler()
	sm := newMemoryStateManager()
	ctrl := &transientResumeFailureController{
		fakeSystemRunController: &fakeSystemRunController{runs: map[string]*fakeSystemRun{
			"run-retry": {status: run.RunStatusRunning},
		}},
		failRunID: "run-retry",
		retryGate: retryGate,
	}
	op := run.NewOperatorActor(run.OperatorOptions{
		SystemRunController: ctrl,
		ReminderScheduler:   reminders,
		Clock:               func() time.Time { return now },
	})
	op.SetID(run.GlobalOperatorActorID)
	op.SetStateManager(sm)
	upsertSystemSummary(t, op, run.RunSummary{RunID: "run-retry", Status: run.RunStatusRunning})

	_, err := op.SystemPause(ctx, &run.SystemPauseReq{Immediate: true})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		return ctrl.stateOf("run-retry").pauseSource == run.PauseSourceGlobal
	}, 2*time.Second, 5*time.Millisecond)

	resumed, err := op.SystemResume(ctx, &run.SystemResumeReq{})
	require.NoError(t, err)
	assert.Empty(t, resumed.ResumedRunIDs)
	assert.Equal(t, []string{"run-retry"}, resumed.PendingRunIDs)

	// Observe the persisted failed target without calling GetSystemPause or repeating SystemResume.
	require.Eventually(t, func() bool {
		snap, loadErr := qcLoadOperatorSnapshot(sm)
		if loadErr != nil || snap.SystemTransition == nil {
			return false
		}
		target := qcTransitionTarget(snap, "run-retry")
		return target.State == run.SystemTargetFailed &&
			snap.SystemTransition.RetryAttempt > 0 &&
			!snap.SystemTransition.RetryDueAt.IsZero() &&
			reminders.isRegistered(run.SystemTransitionRetryReminderName)
	}, 2*time.Second, 5*time.Millisecond, "a persisted failed target must arm the durable retry reminder")
	snap, err := qcLoadOperatorSnapshot(sm)
	require.NoError(t, err)
	assert.Equal(t, 1, snap.SystemTransition.RetryAttempt)
	assert.True(t, snap.Runs["run-retry"].ManualPaused)
	assert.Equal(t, run.PauseSourceGlobal, snap.Runs["run-retry"].PauseSource)
	assert.True(t, ctrl.failed, "the first transient ResumeRun failure must be observed")
	assert.Empty(t, ctrl.resumeCallsSnapshot(), "the failed ResumeRun RPC never reached the run controller")

	releaseRetry()
	require.Eventually(t, func() bool {
		// Drive the durable reminder until the in-flight flag from the failed pass clears.
		op.ReminderCall(run.SystemTransitionRetryReminderName, nil, "", "")
		snap, loadErr := qcLoadOperatorSnapshot(sm)
		if loadErr != nil || snap.SystemTransition == nil {
			return false
		}
		target := qcTransitionTarget(snap, "run-retry")
		return target.State == run.SystemTargetApplied && target.Resumed &&
			snap.SystemTransition.RetryAttempt == 0
	}, 2*time.Second, 10*time.Millisecond, "the durable retry reminder must converge the failed target")

	finalSnap, err := qcLoadOperatorSnapshot(sm)
	require.NoError(t, err)
	summary := finalSnap.Runs["run-retry"]
	assert.Equal(t, run.RunStatusRunning, summary.Status)
	assert.False(t, summary.ManualPaused)
	assert.Empty(t, summary.PauseSource)
	assert.False(t, summary.ResumeQueued)
	require.Eventually(t, func() bool {
		return !reminders.isRegistered(run.SystemTransitionRetryReminderName)
	}, 2*time.Second, 5*time.Millisecond, "completed transition must unregister the retry reminder")
}

// QC-003: a late global transition receipt must not overwrite a newer manual pause projection in
// the durable Operator index.
func TestOperatorActor_StaleGlobalResultPreservesNewerManualPauseProjection(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	sm := newMemoryStateManager()
	ctrl := &fakeSystemRunController{runs: map[string]*fakeSystemRun{
		"run-manual": {status: run.RunStatusRunning, revision: 1},
	}}
	op := newSystemPauseOperator(sm, ctrl, now)
	upsertSystemSummary(t, op, run.RunSummary{RunID: "run-manual", Status: run.RunStatusRunning})

	_, err := op.SystemPause(ctx, &run.SystemPauseReq{Immediate: true})
	require.NoError(t, err)
	var gen uint64
	require.Eventually(t, func() bool {
		snap, loadErr := qcLoadOperatorSnapshot(sm)
		if loadErr != nil || snap.SystemTransition == nil {
			return false
		}
		target := qcTransitionTarget(snap, "run-manual")
		if target.State != run.SystemTargetApplied {
			return false
		}
		gen = snap.SystemTransition.Generation
		return true
	}, 2*time.Second, 5*time.Millisecond)

	// The global PauseRun RPC reply carried RunRevision=1. An individual pause then completes and
	// projects manual provenance with Revision=2 before the late global receipt is recorded.
	upsertSystemSummary(t, op, run.RunSummary{
		RunID: "run-manual", Status: run.RunStatusPaused, ManualPaused: true,
		PauseSource: run.PauseSourceManual, Revision: 2, SystemGeneration: gen,
	})
	_, err = op.RecordSystemTransitionResult(ctx, &run.RecordSystemTransitionResultReq{
		Generation:  gen,
		RunID:       "run-manual",
		Paused:      true,
		PauseSource: run.PauseSourceGlobal,
		Status:      run.RunStatusPaused,
		RunRevision: 1,
	})
	require.NoError(t, err)

	status, err := op.GetSystemPause(ctx, &run.GetSystemPauseReq{})
	require.NoError(t, err)
	assert.Equal(t, 1, status.ManualPausedCount)
	assert.Equal(t, 0, status.GlobalPausedCount)
	assert.Empty(t, status.AffectedRunIDs)

	snap, err := qcLoadOperatorSnapshot(sm)
	require.NoError(t, err)
	summary := snap.Runs["run-manual"]
	assert.True(t, summary.ManualPaused, "late global receipt must not clear manual provenance")
	assert.Equal(t, run.PauseSourceManual, summary.PauseSource)
	assert.Equal(t, run.RunStatusPaused, summary.Status)
	assert.Equal(t, uint64(2), summary.Revision)
}

// QC-004: a queued global resume must move from QueuedRunIDs to ResumedRunIDs once the
// authoritative RunActor projection reports the Run resumed, fenced by generation.
func TestOperatorActor_QueuedResumeTargetMovesToResumedAfterAuthoritativeProjection(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	sm := newMemoryStateManager()
	ctrl := &fakeSystemRunController{runs: map[string]*fakeSystemRun{
		"run-confirm": {status: run.RunStatusRunning},
		"run-queue": {
			status:       run.RunStatusPausing,
			manualPaused: true,
			pauseSource:  run.PauseSourceGlobal,
		},
	}}
	op := newSystemPauseOperator(sm, ctrl, now)
	upsertSystemSummary(t, op, run.RunSummary{RunID: "run-confirm", Status: run.RunStatusRunning})
	upsertSystemSummary(t, op, run.RunSummary{
		RunID: "run-queue", Status: run.RunStatusPausing,
		ManualPaused: true, PauseSource: run.PauseSourceGlobal,
	})

	_, err := op.SystemPause(ctx, &run.SystemPauseReq{Immediate: true})
	require.NoError(t, err)
	waitSystemPauseSettled(t, op)

	_, err = op.SystemResume(ctx, &run.SystemResumeReq{})
	require.NoError(t, err)
	var settled *run.SystemPauseResp
	require.Eventually(t, func() bool {
		status, getErr := op.GetSystemPause(ctx, &run.GetSystemPauseReq{})
		if getErr != nil || len(status.PendingRunIDs) != 0 || len(status.QueuedRunIDs) != 1 {
			return false
		}
		settled = status
		return true
	}, 2*time.Second, 5*time.Millisecond)
	require.NotNil(t, settled)
	assert.Equal(t, []string{"run-queue"}, settled.QueuedRunIDs)

	// A projection from an older generation must not advance the queued target.
	upsertSystemSummary(t, op, run.RunSummary{
		RunID: "run-queue", Status: run.RunStatusRunning,
		SystemGeneration: settled.Generation - 1,
	})
	status, err := op.GetSystemPause(ctx, &run.GetSystemPauseReq{})
	require.NoError(t, err)
	assert.Equal(t, []string{"run-queue"}, status.QueuedRunIDs)
	assert.NotContains(t, status.ResumedRunIDs, "run-queue")

	// The authoritative resumed projection confirms completion at the transition generation.
	upsertSystemSummary(t, op, run.RunSummary{
		RunID: "run-queue", Status: run.RunStatusRunning,
		ManualPaused: false, PauseSource: "", ResumeQueued: false,
		SystemGeneration: settled.Generation,
	})
	status, err = op.GetSystemPause(ctx, &run.GetSystemPauseReq{})
	require.NoError(t, err)
	assert.Empty(t, status.QueuedRunIDs)
	assert.Equal(t, 0, status.QueuedCount)
	assert.ElementsMatch(t, []string{"run-confirm", "run-queue"}, status.ResumedRunIDs)

	snap, err := qcLoadOperatorSnapshot(sm)
	require.NoError(t, err)
	target := qcTransitionTarget(snap, "run-queue")
	assert.Equal(t, run.SystemTargetApplied, target.State)
	assert.False(t, target.Queued)
	assert.True(t, target.Resumed)
}
