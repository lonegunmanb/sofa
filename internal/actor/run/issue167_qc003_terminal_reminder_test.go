package run

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/model"
)

type qc003TerminalReminderScheduler struct {
	mu         sync.Mutex
	registered map[string]bool
}

func newQC003TerminalReminderScheduler() *qc003TerminalReminderScheduler {
	return &qc003TerminalReminderScheduler{registered: make(map[string]bool)}
}

func qc003ReminderKey(actorType, actorID, reminderName string) string {
	return actorType + "/" + actorID + "/" + reminderName
}

func (r *qc003TerminalReminderScheduler) EnsureReconcileReminder(
	_ context.Context, actorType, actorID, reminderName string, _, _ time.Duration,
) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.registered[qc003ReminderKey(actorType, actorID, reminderName)] = true
	return nil
}

func (r *qc003TerminalReminderScheduler) UnregisterReconcileReminder(
	_ context.Context, actorType, actorID, reminderName string,
) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.registered, qc003ReminderKey(actorType, actorID, reminderName))
	return nil
}

func (r *qc003TerminalReminderScheduler) EnsureStepReminder(
	_ context.Context, actorType, actorID, reminderName string, _ time.Duration,
) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.registered[qc003ReminderKey(actorType, actorID, reminderName)] = true
	return nil
}

func (r *qc003TerminalReminderScheduler) UnregisterStepReminder(
	_ context.Context, actorType, actorID, reminderName string,
) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.registered, qc003ReminderKey(actorType, actorID, reminderName))
	return nil
}

func (r *qc003TerminalReminderScheduler) EnsurePeriodicStepReminder(
	_ context.Context, actorType, actorID, reminderName string, _, _ time.Duration,
) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.registered[qc003ReminderKey(actorType, actorID, reminderName)] = true
	return nil
}

func (r *qc003TerminalReminderScheduler) EnsureDeleteReminder(
	_ context.Context, actorType, actorID, reminderName string, _, _ time.Duration,
) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.registered[qc003ReminderKey(actorType, actorID, reminderName)] = true
	return nil
}

func (r *qc003TerminalReminderScheduler) UnregisterDeleteReminder(
	_ context.Context, actorType, actorID, reminderName string,
) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.registered, qc003ReminderKey(actorType, actorID, reminderName))
	return nil
}

func (r *qc003TerminalReminderScheduler) isRegistered(actorType, actorID, reminderName string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.registered[qc003ReminderKey(actorType, actorID, reminderName)]
}

// TestIssue167QC003_TerminalRunReminderRetiresSupersededPausedTask locks in the terminal half of
// QC-003: ReminderCall must not drop a pending superseded-task retirement just because the run
// reached a terminal status. A transient cancel failure keeps the retry reminder armed, and the
// next reminder-only fire drains the obligation without altering the terminal status.
func TestIssue167QC003_TerminalRunReminderRetiresSupersededPausedTask(t *testing.T) {
	t.Parallel()
	const runID = "run-qc003-terminal-orphan"
	sm := newProbeStateManager()
	sm.seed(t, runStateKey, persistedRunState{
		RunID:  runID,
		Status: RunStatusFailed,
		PendingSupersededNibCancels: []pendingSupersededNibCancel{{
			NodeAddr:          "worker.docs",
			NibTaskID:         "task-old-gen3",
			NibGeneration:     3,
			NibControlVersion: 4,
		}},
	})
	client := &qc003DeleteNibClient{
		failCancelRemaining: 1,
		status:              model.TaskStatusPaused,
		controlVersion:      4,
	}
	rem := newQC003TerminalReminderScheduler()
	actor := newProbeRunActor(t, runID, sm, RunOptions{
		NibBridge:         NewNibTaskBridge(client, nil),
		ReminderScheduler: rem,
	})
	require.NoError(t, rem.EnsureReconcileReminder(
		context.Background(), RunActorType, runID, DefaultReconcileReminderName, time.Second, time.Second,
	))
	require.True(t, rem.isRegistered(RunActorType, runID, DefaultReconcileReminderName))

	actor.ReminderCall(DefaultReconcileReminderName, nil, "", "")
	assert.Equal(t, model.TaskStatusPaused, client.taskStatus(), "first retirement attempt must fail before nib applies cancel")
	require.Len(t, readPendingSupersededCancels(t, sm), 1, "failed retirement must keep the obligation durable")
	assert.True(t, rem.isRegistered(RunActorType, runID, DefaultReconcileReminderName),
		"terminal run must keep its retirement retry wake armed")

	actor.ReminderCall(DefaultReconcileReminderName, nil, "", "")
	assert.Equal(t, model.TaskStatusCanceled, client.taskStatus(), "reminder retry must retire the superseded paused task")
	assert.Empty(t, readPendingSupersededCancels(t, sm), "successful retirement must clear the obligation")
	var st persistedRunState
	require.NoError(t, sm.Get(context.Background(), runStateKey, &st))
	assert.Equal(t, RunStatusFailed, st.Status, "retirement must not alter the terminal run status")
	assert.False(t, rem.isRegistered(RunActorType, runID, DefaultReconcileReminderName),
		"once retired the terminal run must unregister the reminder")
	require.Len(t, client.cancelRequests(), 2, "one failed attempt plus one successful reminder retry")
}
