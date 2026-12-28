package run_test

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/testutil"
	"github.com/stretchr/testify/require"
)

const issue191BlockedWorker = `
worker "blocked" {
  upstream      = worker.impl
  sandbox       = sandbox.go_env
  harness       = harness.copilot
  model         = "gpt-5"
  system_prompt = "Wait for implementation"
}
`

var errIssue191DroppedSubmit = errors.New("issue 191: initial submit dropped before admission")

type issue191DispatchClient struct {
	*issue157NibClient
	attempts testutil.CallSpy[model.TaskSpec]
	dropped  atomic.Bool
}

func (c *issue191DispatchClient) SubmitTask(ctx context.Context, spec model.TaskSpec, opts nibclient.SubmitTaskOptions) (*task.SubmitTaskResp, error) {
	// Count calls before the fake can deduplicate them.
	c.attempts.Record(spec)
	if !c.dropped.Swap(true) {
		return nil, errIssue191DroppedSubmit
	}
	return c.issue157NibClient.SubmitTask(ctx, spec, opts)
}

// Probe 1: StartRun dispatch and reminder dispatch share durable Run state.
// Probe 2: N/A (no key or quota changes); a blocked sibling must stay pending.
// Probe 3: cold actor reload plus an independent count of every SubmitTask call.
// Probe 4: drop the first submit before admission, then replay the recovery reminder.
// Probe 5: real plan archive, persisted actor state, and decoded task payload.
func TestIssue191_AdversarialReadyNodeDispatchLiveness(t *testing.T) {
	t.Parallel()
	t.Run("running_recovers_and_repeated_ticks_do_not_resubmit", func(t *testing.T) {
		h, client, reload := issue191StrandedRun(t)
		reload()
		require.Equal(t, run.RunStatusRunning, qcRunStatus(t, h))
		require.Equal(t, run.StatusPending, qcNodeSummary(t, h, "worker.impl").Status)
		require.True(t, h.remSched.isRegistered(run.DefaultReconcileReminderName))
		h.runActor.ReminderCall(run.DefaultReconcileReminderName, nil, "", "")

		// A reminder must admit the ready node without an operator wake.
		submissions := client.submissions()
		require.Len(t, submissions, 1, "one admission must follow the dropped submit")
		attempts := client.attempts.Calls()
		require.Len(t, attempts, 2, "one dropped attempt plus one recovery attempt")
		issue191RequireReadyTask(t, h, attempts[1])
		admitted := qcNodeSummary(t, h, "worker.impl")
		require.Contains(t, []run.NodeStatus{run.StatusQueuedSlot, run.StatusRunning}, admitted.Status)
		require.NotEmpty(t, admitted.TaskID)
		require.Equal(t, submissions[0].TaskID, admitted.TaskID)
		require.Equal(t, submissions[0].Generation, admitted.Generation)
		require.Equal(t, run.StatusPending, qcNodeSummary(t, h, "worker.blocked").Status)
		require.Equal(t, run.StatusSucceeded, qcNodeSummary(t, h, "worker.plan").Status)

		reload()
		for range 2 {
			h.runActor.ReminderCall(run.DefaultReconcileReminderName, nil, "", "")
		}
		require.Equal(t, 2, client.attempts.Count(), "replayed reminders must not resubmit an admitted node")
		afterReplay := qcNodeSummary(t, h, "worker.impl")
		require.Equal(t, admitted.Status, afterReplay.Status)
		require.Equal(t, admitted.TaskID, afterReplay.TaskID)
		require.Equal(t, admitted.Generation, afterReplay.Generation)
	})

	for _, status := range []run.RunStatus{run.RunStatusPausing, run.RunStatusPaused, run.RunStatusSucceeded, run.RunStatusFailed, run.RunStatusDeleted} {
		t.Run(string(status)+"_does_not_dispatch", func(t *testing.T) {
			h, client, reload := issue191StrandedRun(t)
			// Deliver a late tick after the lifecycle transition without changing DAG readiness.
			patchPersistedRunState(t, h.runSM, func(state map[string]any) {
				state["status"] = status
				state["manual_paused"] = status == run.RunStatusPausing || status == run.RunStatusPaused
			})
			reload()
			require.Equal(t, status, qcRunStatus(t, h))
			require.Equal(t, run.StatusPending, qcNodeSummary(t, h, "worker.impl").Status)
			h.runActor.ReminderCall(run.DefaultReconcileReminderName, nil, "", "")
			require.Equal(t, 1, client.attempts.Count(), "only the original dropped submit is allowed")
			require.Empty(t, client.submissions())
			postStatus := qcNodeSummary(t, h, "worker.impl").Status
			if status == run.RunStatusPausing {
				// A reminder can settle the pause without dispatching work.
				require.Contains(t, []run.NodeStatus{run.StatusPending, run.StatusPaused}, postStatus)
			} else {
				require.Equal(t, run.StatusPending, postStatus)
			}
		})
	}
}

func issue191StrandedRun(t *testing.T) (*runHarness, *issue191DispatchClient, func()) {
	t.Helper()
	client := &issue191DispatchClient{issue157NibClient: newIssue157NibClient()}
	var actorOpts run.RunOptions
	h := newRunHarnessTunedWithDeps(t, "run-issue191", nil, func(opts *run.RunOptions) {
		opts.NibBridge = run.NewNibTaskBridge(client, opts.Clock)
		actorOpts = *opts
	})
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": divergePipelinePlan() + issue191BlockedWorker,
	})
	resp, err := h.runActor.StartRun(h.ctx, startRunSeedReq(t, h, meta))
	require.NoError(t, err)
	require.True(t, resp.Accepted, resp.ErrorMessage)
	require.Equal(t, run.RunStatusRunning, qcRunStatus(t, h))
	require.Equal(t, run.StatusSucceeded, qcNodeSummary(t, h, "worker.plan").Status)
	require.Equal(t, run.StatusPending, qcNodeSummary(t, h, "worker.impl").Status)
	require.Equal(t, run.StatusPending, qcNodeSummary(t, h, "worker.blocked").Status)
	require.Empty(t, client.submissions(), "initial submit must not reach task admission")
	attempts := client.attempts.Calls()
	require.Len(t, attempts, 1, "initial dispatch must actually have been attempted")
	issue191RequireReadyTask(t, h, attempts[0])

	return h, client, func() {
		actorOpts.BundleCacheRoot = filepath.Join(t.TempDir(), "cold-bundles")
		h.runActor = run.NewRunActor(actorOpts)
		h.runActor.SetID(h.runID)
		h.runActor.SetStateManager(h.runSM)
		h.runClient = run.NewDirectRunClient(h.runActor)
	}
}

func issue191RequireReadyTask(t *testing.T, h *runHarness, spec model.TaskSpec) {
	t.Helper()
	payload, err := runner.DecodeSofaWorkerTaskPayload(spec.Payload)
	require.NoError(t, err)
	require.Equal(t, h.runID, payload.RunID)
	require.Equal(t, "worker.impl", payload.NodeAddr)
}

const issue191RegistrationTimeout = 500 * time.Millisecond

type issue191ReminderCall struct {
	ctx         context.Context
	hasDeadline bool
}

type issue191RegistrationProbe struct {
	*fakeReminderScheduler
	mu          sync.Mutex
	gateAttempt int
	attempts    int
	entered     chan issue191ReminderCall
	completed   chan error
}

func newIssue191RegistrationProbe() *issue191RegistrationProbe {
	return &issue191RegistrationProbe{
		fakeReminderScheduler: newFakeReminderScheduler(),
		entered:               make(chan issue191ReminderCall, 1),
		completed:             make(chan error, 1),
	}
}

func (p *issue191RegistrationProbe) resetGate(attempt int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.gateAttempt = attempt
	p.attempts = 0
}

func (p *issue191RegistrationProbe) EnsureReconcileReminder(
	ctx context.Context, actorType, actorID, reminderName string, dueTime, period time.Duration,
) error {
	p.mu.Lock()
	p.attempts++
	gate := p.attempts == p.gateAttempt
	p.mu.Unlock()
	if !gate {
		return p.fakeReminderScheduler.EnsureReconcileReminder(ctx, actorType, actorID, reminderName, dueTime, period)
	}
	_, hasDeadline := ctx.Deadline()
	p.entered <- issue191ReminderCall{ctx: ctx, hasDeadline: hasDeadline}
	select {
	case <-ctx.Done():
		err := ctx.Err()
		p.completed <- err
		return err
	case <-time.After(issue191RegistrationTimeout + 2*time.Second):
		err := errors.New("registration context never expired")
		p.completed <- err
		return err
	}
}

func issue191RunRegistrationDeadlineCase(t *testing.T, resumed bool) {
	t.Helper()
	probe := newIssue191RegistrationProbe()
	h := newRunHarnessTunedWithDeps(t, "run-qc002", nil, func(opts *run.RunOptions) {
		opts.ReminderScheduler = probe
		opts.ReminderArmTimeout = issue191RegistrationTimeout
	})
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": divergePipelinePlan() + issue191BlockedWorker,
	})
	req := startRunSeedReq(t, h, meta)
	if resumed {
		firstResp, err := h.runActor.StartRun(h.ctx, req)
		require.NoError(t, err)
		require.True(t, firstResp.Accepted, firstResp.ErrorMessage)
	}
	probe.resetGate(1)

	callerCtx, cancelCaller := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelCaller()
	done := make(chan struct{}, 1)
	go func() {
		_, _ = h.runActor.StartRun(callerCtx, req)
		done <- struct{}{}
	}()

	var call issue191ReminderCall
	select {
	case call = <-probe.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("synchronous reminder registration did not start")
	}
	require.True(t, call.hasDeadline, "registration context must have a finite deadline")
	deadline, _ := call.ctx.Deadline()
	remaining := time.Until(deadline)
	require.Greater(t, remaining, time.Duration(0))
	require.LessOrEqual(t, remaining, issue191RegistrationTimeout)

	cancelCaller()
	require.NoError(t, call.ctx.Err(), "canceling the caller must not cancel the detached registration context")

	select {
	case err := <-probe.completed:
		require.ErrorIs(t, err, context.DeadlineExceeded)
	case <-time.After(5 * time.Second):
		t.Fatal("registration did not unblock with DeadlineExceeded")
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("StartRun did not unblock after the registration deadline")
	}
}

// TestIssue191QC002_ReminderRegistrationHasBoundedDetachedDeadline locks in QC-002: synchronous
// reconcile-reminder registration must run on a detached context with its own finite deadline.
func TestIssue191QC002_ReminderRegistrationHasBoundedDetachedDeadline(t *testing.T) {
	t.Parallel()
	t.Run("fresh_start_run", func(t *testing.T) {
		t.Parallel()
		issue191RunRegistrationDeadlineCase(t, false)
	})
	t.Run("resumed_initialization", func(t *testing.T) {
		t.Parallel()
		issue191RunRegistrationDeadlineCase(t, true)
	})
}
