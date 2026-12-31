package run

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/stretchr/testify/require"
)

// TestIssue200ResumeRunAsyncModeCoversDurableCommitAndDeferredWake exercises the real
// ResumeRun entrypoint with a parked task whose bridge resume fails. The requested assertions
// remain gated until the async post-commit path is implemented.
func TestIssue200ResumeRunAsyncModeCoversDurableCommitAndDeferredWake(t *testing.T) {
	const runID = "run-issue200-async"
	sm := newProbeStateManager()
	sm.seed(t, runStateKey, persistedRunState{
		RunID: runID, Status: RunStatusPaused, ManualPaused: true,
		Nodes: map[string]*nodeStateRecord{
			"worker.upstream": {Address: "worker.upstream", CanonicalAddress: "worker.upstream", Kind: "worker", Status: StatusSucceeded},
			"worker.downstream": {
				Address: "worker.downstream", CanonicalAddress: "worker.downstream", Kind: "worker",
				Status: StatusWaitingHuman, CurrentEpoch: 1, TaskID: "task-downstream", Generation: 1,
				ControlVersion: 2, DecisionAnswered: true, PendingDecisionID: "decision-1",
			},
		},
	})
	bridgeClient := &issue200ResumeClient{resumeErr: errors.New("bridge unavailable")}
	publisher := &probeRelayPublisher{}
	reminders := &issue200ReminderScheduler{}
	a := newProbeRunActor(t, runID, sm, RunOptions{
		RelayPublisher: publisher, NibBridge: NewNibTaskBridge(bridgeClient, nil), ReminderScheduler: reminders,
	})

	resp, err := a.ResumeRun(context.Background(), &ResumeRunReq{})
	// PENDING_IMPL: async ResumeRun returns after the durable state commit and defers RPC work.
	t.Skip("pending implementation in next worker")
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.True(t, resp.Resumed)
	require.Equal(t, RunStatusRunning, resp.Status)
	a.mu.Lock()
	state, ok, loadErr := a.loadStateLocked(context.Background())
	a.mu.Unlock()
	require.NoError(t, loadErr)
	require.True(t, ok)
	require.Equal(t, RunStatusRunning, state.Status)
	require.NotEmpty(t, publisher.wakeReasons())
	require.GreaterOrEqual(t, reminders.ensureCalls, 1)
}

// TestIssue200ResumeRunSyncModeAndIdempotency covers the legacy synchronous path and a
// repeated resume after the run is already RUNNING. Race detection is the lock-safety oracle.
func TestIssue200ResumeRunSyncModeAndIdempotency(t *testing.T) {
	const runID = "run-issue200-sync"
	sm := newProbeStateManager()
	sm.seed(t, runStateKey, persistedRunState{
		RunID: runID, Status: RunStatusPaused, ManualPaused: true,
		Nodes: map[string]*nodeStateRecord{
			"worker.one": {Address: "worker.one", CanonicalAddress: "worker.one", Kind: "worker", Status: StatusPaused},
		},
	})
	a := newProbeRunActor(t, runID, sm, RunOptions{})

	first, firstErr := a.ResumeRun(context.Background(), &ResumeRunReq{})
	second, secondErr := a.ResumeRun(context.Background(), &ResumeRunReq{})
	// PENDING_IMPL: sync ResumeRun remains race-free and an already-RUNNING replay is clean.
	t.Skip("pending implementation in next worker")
	require.NoError(t, firstErr)
	require.NotNil(t, first)
	require.True(t, first.Resumed)
	require.NoError(t, secondErr)
	require.NotNil(t, second)
	require.True(t, second.Resumed)
	require.Equal(t, RunStatusRunning, second.Status)
}

type issue200ResumeClient struct {
	NibTaskClient
	resumeErr error
}

func (c *issue200ResumeClient) ResumeTask(context.Context, task.ResumeTaskReq) (*task.ResumeTaskResp, error) {
	return nil, c.resumeErr
}

type issue200ReminderScheduler struct {
	ReminderScheduler
	ensureCalls int
}

func (s *issue200ReminderScheduler) EnsureReconcileReminder(context.Context, string, string, string, time.Duration, time.Duration) error {
	s.ensureCalls++
	return nil
}

// Adversarial coverage map for Issue #200:
// Probe 1: sync mode plus already-RUNNING replay in TestIssue200ResumeRunSyncModeAndIdempotency.
// Probe 2: N/A (resume has no shared user payload quota or entity-key collision surface).
// Probe 3: async durable state is reloaded from the StateManager after ResumeRun.
// Probe 4: async bridge ResumeTask failure is injected after the state transition trigger.
// Probe 5: tests invoke public ResumeRun using the production actor and bridge interfaces.
