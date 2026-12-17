package run_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	run "github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/legacy/node"
)

type blockingRetryDeleteAdapter struct {
	*fakeGitAdapter
	mu           sync.Mutex
	calls        int
	firstDone    chan struct{}
	retryStarted chan struct{}
	retryGate    chan struct{}
	firstOnce    sync.Once
	retryOnce    sync.Once
}

func newBlockingRetryDeleteAdapter(base *fakeGitAdapter) *blockingRetryDeleteAdapter {
	return &blockingRetryDeleteAdapter{
		fakeGitAdapter: base,
		firstDone:      make(chan struct{}),
		retryStarted:   make(chan struct{}),
		retryGate:      make(chan struct{}),
	}
}

func (a *blockingRetryDeleteAdapter) DeleteRemoteBranches(
	ctx context.Context, _ string, branches []string, _ git.AuthConfig,
) ([]string, error) {
	a.mu.Lock()
	a.calls++
	call := a.calls
	a.mu.Unlock()
	if call == 1 {
		a.firstOnce.Do(func() { close(a.firstDone) })
		return nil, errors.New("first delete attempt failed")
	}
	a.retryOnce.Do(func() { close(a.retryStarted) })
	select {
	case <-a.retryGate:
		return slices.Clone(branches), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// awaitCondition polls cond until it is true or the budget expires. Async deletion runs on a
// detached goroutine, so the only deterministic observation point is an eventual assertion.
func awaitCondition(t *testing.T, budget time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(budget)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// runProjectionStatuses returns the status of every run-level projection event published for the
// harness run. Node events also carry a status, so they are excluded by their `kind` field.
func runProjectionStatuses(h *runHarness) []string {
	out := make([]string, 0, 4)
	for _, raw := range h.events.eventsSnapshot() {
		payload, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if _, isNodeEvent := payload["kind"]; isNodeEvent {
			continue
		}
		if id, _ := payload["run_id"].(string); id != h.runID {
			continue
		}
		// Run-level projections carry the typed RunStatus while node events carry plain strings.
		switch status := payload["status"].(type) {
		case string:
			out = append(out, status)
		case run.RunStatus:
			out = append(out, string(status))
		}
	}
	return out
}

func runStatus(t *testing.T, h *runHarness) run.RunStatus {
	t.Helper()
	st, err := h.runActor.GetRunState(h.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	require.NotNil(t, st)
	return st.Status
}

// registerDeletableBranch gives the fake remote a managed branch so DeleteRun has real cleanup work
// to do and can be held at the branch-deletion boundary.
func registerDeletableBranch(t *testing.T, h *runHarness) string {
	t.Helper()
	branch := git.WorkBranchName(h.runID, "worker.build")
	resp, err := h.runActor.RegisterManagedBranch(h.ctx, &run.RegisterManagedBranchReq{
		RunID:    h.runID,
		NodeAddr: "worker.build",
		Epoch:    1,
		RepoURL:  "https://github.com/example/sofa.git",
		Branch:   branch,
		BaseSHA:  shaBase,
		Kind:     git.KindWorkBranch,
	})
	require.NoError(t, err)
	require.True(t, resp.OK)
	return branch
}

// TestRunActor_DeleteRunNoWaitReturnsDeletingThenCompletes covers the async contract end to end: the
// caller gets DELETING immediately, cleanup is detached from the caller context, and success always
// tears down the delete and reconcile reminders while publishing DELETED.
func TestRunActor_DeleteRunNoWaitReturnsDeletingThenCompletes(t *testing.T) {
	t.Parallel()
	runWithTimeout(t, 30*time.Second, func() {
		h := startSingleWorkerRun(t, "run-async-delete")
		registerDeletableBranch(t, h)
		gate := make(chan struct{})
		h.gitAdapter.setDeleteGate(gate)

		resp, err := h.runActor.DeleteRun(h.ctx, &run.DeleteRunReq{NoWait: true})
		require.NoError(t, err)
		require.NotNil(t, resp)
		assert.False(t, resp.Deleted)
		assert.Equal(t, run.RunStatusDeleting, resp.Status)
		assert.True(t, h.remSched.isRegistered(run.DefaultDeleteReminderName),
			"the async delete must arm the deterministic delete reminder")
		assert.Contains(t, runProjectionStatuses(h), string(run.RunStatusDeleting))

		awaitCondition(t, 10*time.Second, "the detached cleanup to reach the branch deletion", func() bool {
			return h.gitAdapter.deleteAttemptCount() == 1
		})
		assert.Equal(t, run.RunStatusDeleting, runStatus(t, h),
			"the run must stay DELETING while the detached cleanup is in flight")

		close(gate)
		awaitRunStatus(t, h, run.RunStatusDeleted)
		awaitCondition(t, 5*time.Second, "the delete reminder to be unregistered", func() bool {
			return !h.remSched.isRegistered(run.DefaultDeleteReminderName)
		})
		assert.False(t, h.remSched.isRegistered(run.DefaultReconcileReminderName),
			"a successful delete must also drop the reconcile reminder")
		assert.Contains(t, runProjectionStatuses(h), string(run.RunStatusDeleted))
	})
}

// TestRunActor_DeleteRunSyncUnregistersDeleteReminder pins the mandatory cleanup on the synchronous
// path: a delete reminder left over from an earlier async attempt must never survive success, and a
// repeated NoWait delete of an already DELETED run is idempotent.
func TestRunActor_DeleteRunSyncUnregistersDeleteReminder(t *testing.T) {
	t.Parallel()
	runWithTimeout(t, 30*time.Second, func() {
		h := startSingleWorkerRun(t, "run-sync-delete")
		registerDeletableBranch(t, h)
		require.NoError(t, h.remSched.EnsureDeleteReminder(h.ctx, run.RunActorType, h.runID,
			run.DefaultDeleteReminderName, time.Second, time.Second))

		resp, err := h.runActor.DeleteRun(h.ctx, &run.DeleteRunReq{})
		require.NoError(t, err)
		require.NotNil(t, resp)
		assert.True(t, resp.Deleted)
		assert.Equal(t, run.RunStatusDeleted, resp.Status)
		assert.False(t, h.remSched.isRegistered(run.DefaultDeleteReminderName),
			"a synchronous delete must unregister a pre-registered delete reminder")
		assert.False(t, h.remSched.isRegistered(run.DefaultReconcileReminderName))

		again, err := h.runActor.DeleteRun(h.ctx, &run.DeleteRunReq{NoWait: true})
		require.NoError(t, err)
		require.NotNil(t, again)
		assert.True(t, again.Deleted)
		assert.Equal(t, run.RunStatusDeleted, again.Status)
		assert.False(t, h.remSched.isRegistered(run.DefaultDeleteReminderName))
	})
}

// TestRunActor_DeleteReminderRetriesFailedCleanup pins the reminder retry loop: a cleanup that fails
// while DELETING must not strand the run, and the next reminder fire must finish the deletion.
func TestRunActor_DeleteReminderRetriesFailedCleanup(t *testing.T) {
	t.Parallel()
	runWithTimeout(t, 30*time.Second, func() {
		h := startSingleWorkerRun(t, "run-delete-retry")
		registerDeletableBranch(t, h)
		gate := make(chan struct{})
		h.gitAdapter.setDeleteGate(gate)
		h.gitAdapter.setDeleteFailures(1)

		resp, err := h.runActor.DeleteRun(h.ctx, &run.DeleteRunReq{NoWait: true})
		require.NoError(t, err)
		require.NotNil(t, resp)
		assert.Equal(t, run.RunStatusDeleting, resp.Status)
		awaitCondition(t, 10*time.Second, "the first cleanup attempt", func() bool {
			return h.gitAdapter.deleteAttemptCount() == 1
		})

		// A reminder that fires while cleanup is still in flight must be a cheap no-op.
		h.runActor.ReminderCall(run.DefaultDeleteReminderName, nil, "", "")
		close(gate)
		awaitCondition(t, 10*time.Second, "the failed attempt to settle", func() bool {
			return runStatus(t, h) == run.RunStatusDeleting
		})

		for i := 0; i < 200 && runStatus(t, h) != run.RunStatusDeleted; i++ {
			h.runActor.ReminderCall(run.DefaultDeleteReminderName, nil, "", "")
			time.Sleep(5 * time.Millisecond)
		}
		assert.Equal(t, run.RunStatusDeleted, runStatus(t, h),
			"the delete reminder must retry cleanup until the run is DELETED")
		assert.False(t, h.remSched.isRegistered(run.DefaultDeleteReminderName))
	})
}

func TestRunActor_DeleteReminderDoesNotHoldActorTurnDuringRetry(t *testing.T) {
	t.Parallel()
	runWithTimeout(t, 30*time.Second, func() {
		h := startSingleWorkerRun(t, "run-delete-reminder-nonblocking")
		registerDeletableBranch(t, h)
		adapter := newBlockingRetryDeleteAdapter(h.gitAdapter)
		h.rebindGitAdapter(t, adapter)
		gateClosed := false
		closeGate := func() {
			if !gateClosed {
				close(adapter.retryGate)
				gateClosed = true
			}
		}
		defer closeGate()

		resp, err := h.runActor.DeleteRun(h.ctx, &run.DeleteRunReq{NoWait: true})
		require.NoError(t, err)
		require.NotNil(t, resp)
		assert.Equal(t, run.RunStatusDeleting, resp.Status)
		awaitCondition(t, 10*time.Second, "the initial delete attempt to fail", func() bool {
			select {
			case <-adapter.firstDone:
				return true
			default:
				return false
			}
		})

		reminderDone := make(chan struct{})
		go func() {
			for {
				h.runActor.ReminderCall(run.DefaultDeleteReminderName, nil, "", "")
				select {
				case <-adapter.retryStarted:
					close(reminderDone)
					return
				default:
				}
				time.Sleep(5 * time.Millisecond)
			}
		}()
		select {
		case <-adapter.retryStarted:
		case <-time.After(5 * time.Second):
			t.Fatal("the delete reminder never launched a cleanup retry")
		}
		select {
		case <-reminderDone:
		case <-time.After(500 * time.Millisecond):
			t.Fatal("the delete reminder blocked its actor turn while cleanup waited on Git")
		}
		assert.Equal(t, run.RunStatusDeleting, runStatus(t, h))
		start := time.Now()
		h.runActor.ReminderCall(run.DefaultDeleteReminderName, nil, "", "")
		assert.Less(t, time.Since(start), 200*time.Millisecond,
			"a reminder firing while the retry is in flight must return immediately")

		closeGate()
		awaitRunStatus(t, h, run.RunStatusDeleted)
	})
}

// TestRunActor_ReminderSelfUnregistersWhenRunMissing pins the self-cleaning rule: once the persisted
// run state is gone, a fired reminder must unregister itself instead of firing forever.
func TestRunActor_ReminderSelfUnregistersWhenRunMissing(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-reminder-missing")
	require.NoError(t, h.remSched.EnsureReconcileReminder(h.ctx, run.RunActorType, h.runID,
		run.DefaultReconcileReminderName, time.Second, time.Second))
	require.NoError(t, h.remSched.EnsureDeleteReminder(h.ctx, run.RunActorType, h.runID,
		run.DefaultDeleteReminderName, time.Second, time.Second))

	h.runActor.ReminderCall(run.DefaultReconcileReminderName, nil, "", "")
	assert.False(t, h.remSched.isRegistered(run.DefaultReconcileReminderName),
		"a reconcile reminder for a vanished run must unregister itself")

	h.runActor.ReminderCall(run.DefaultDeleteReminderName, nil, "", "")
	assert.False(t, h.remSched.isRegistered(run.DefaultDeleteReminderName),
		"a delete reminder for a vanished run must unregister itself")
}

// TestRunActor_DeletingRunRejectsRestartPaths pins the DELETING fence: no operator or callback path
// may move an asynchronously deleting run back to RUNNING.
func TestRunActor_DeletingRunRejectsRestartPaths(t *testing.T) {
	t.Parallel()
	runWithTimeout(t, 30*time.Second, func() {
		h := startSingleWorkerRun(t, "run-deleting-fence")
		registerDeletableBranch(t, h)
		gate := make(chan struct{})
		h.gitAdapter.setDeleteGate(gate)

		resp, err := h.runActor.DeleteRun(h.ctx, &run.DeleteRunReq{NoWait: true})
		require.NoError(t, err)
		require.NotNil(t, resp)
		require.Equal(t, run.RunStatusDeleting, resp.Status)

		resume, err := h.runActor.ResumeRun(h.ctx, &run.ResumeRunReq{})
		require.NoError(t, err)
		assert.Equal(t, run.ErrCodeConflict, resume.ErrorCode)
		assert.Equal(t, run.RunStatusDeleting, resume.Status)

		pause, err := h.runActor.PauseRun(h.ctx, &run.PauseRunReq{})
		require.NoError(t, err)
		assert.Equal(t, run.ErrCodeConflict, pause.ErrorCode)

		rerun, err := h.runActor.RerunNode(h.ctx, &run.RerunNodeReq{NodeAddr: "worker.build"})
		require.NoError(t, err)
		assert.False(t, rerun.Accepted)
		assert.Equal(t, run.ErrCodeConflict, rerun.ErrorCode)

		wake, err := h.runActor.WakeFailedNode(h.ctx, &run.WakeFailedNodeReq{NodeAddr: "worker.build"})
		require.NoError(t, err)
		assert.False(t, wake.Accepted)
		assert.Equal(t, run.ErrCodeConflict, wake.ErrorCode)

		notice, err := h.runActor.OnNodeEvent(h.ctx, &node.NodeEventNotification{
			RunID: h.runID, NodeAddr: "worker.build", Epoch: 1, Status: node.StatusRunning,
		})
		require.NoError(t, err)
		assert.False(t, notice.Accepted)
		assert.Equal(t, run.ErrCodeConflict, notice.ErrorCode)

		reconcile, err := h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "fence"})
		require.NoError(t, err)
		assert.Equal(t, run.RunStatusDeleting, reconcile.Status)

		start, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{
			RunID: h.runID, PlanBlobKey: "runs/" + h.runID + "/plan/plan.sofaplan",
		})
		require.NoError(t, err)
		assert.False(t, start.Accepted)
		assert.Equal(t, run.ErrCodeConflict, start.ErrorCode)

		assert.Equal(t, run.RunStatusDeleting, runStatus(t, h))

		close(gate)
		awaitRunStatus(t, h, run.RunStatusDeleted)
	})
}

// TestRunActor_DeleteRunNoWaitArmsReminderOnDetachedContext proves the durable retry of an async
// delete is armed on a context the caller cannot cancel: a client disconnect or CLI timeout in the
// middle of the acknowledgement must never leave the run DELETING without a retry reminder.
func TestRunActor_DeleteRunNoWaitArmsReminderOnDetachedContext(t *testing.T) {
	t.Parallel()
	runWithTimeout(t, 30*time.Second, func() {
		h := startSingleWorkerRun(t, "run-async-delete-detached-ctx")
		registerDeletableBranch(t, h)
		// Hold the destructive cleanup so the reminder registration is observable before it runs.
		cleanupGate := make(chan struct{})
		h.gitAdapter.setDeleteGate(cleanupGate)

		armGate := make(chan struct{})
		started := make(chan struct{}, 1)
		h.remSched.setDeleteEnsureGate(armGate, started)

		ctx, cancel := context.WithCancel(h.ctx)
		defer cancel()

		type deleteResult struct {
			resp *run.DeleteRunResp
			err  error
		}
		done := make(chan deleteResult, 1)
		go func() {
			resp, err := h.runActor.DeleteRun(ctx, &run.DeleteRunReq{NoWait: true})
			done <- deleteResult{resp: resp, err: err}
		}()

		select {
		case <-started:
		case <-time.After(10 * time.Second):
			t.Fatal("the async delete never attempted to arm the retry reminder")
		}
		// The caller goes away while the acknowledgement is still being prepared.
		cancel()
		close(armGate)

		res := <-done
		require.NoError(t, res.err)
		require.NotNil(t, res.resp)
		assert.Equal(t, run.RunStatusDeleting, res.resp.Status)
		assert.Empty(t, res.resp.Warning, "a successfully armed reminder needs no warning")
		assert.Equal(t, []error{nil}, h.remSched.deleteReminderCtxErrors(),
			"the delete reminder must be armed on a context the caller cannot cancel")
		assert.True(t, h.remSched.isRegistered(run.DefaultDeleteReminderName))

		close(cleanupGate)
		awaitRunStatus(t, h, run.RunStatusDeleted)
	})
}

// TestRunActor_DeleteRunNoWaitSurfacesReminderArmFailure proves a scheduler outage is surfaced to
// the acknowledging caller instead of being silently swallowed: cleanup still proceeds, but the
// caller must learn that the durable retry could not be armed.
func TestRunActor_DeleteRunNoWaitSurfacesReminderArmFailure(t *testing.T) {
	t.Parallel()
	runWithTimeout(t, 30*time.Second, func() {
		h := startSingleWorkerRun(t, "run-async-delete-arm-failure")
		registerDeletableBranch(t, h)
		h.remSched.setDeleteEnsureFailure(errors.New("dapr scheduler unavailable"))

		resp, err := h.runActor.DeleteRun(h.ctx, &run.DeleteRunReq{NoWait: true})
		require.NoError(t, err)
		require.NotNil(t, resp)
		assert.False(t, resp.Deleted)
		assert.Equal(t, run.RunStatusDeleting, resp.Status)
		assert.Contains(t, resp.Warning, "dapr scheduler unavailable",
			"the caller must learn that the retry reminder could not be armed")
		assert.False(t, h.remSched.isRegistered(run.DefaultDeleteReminderName))

		// The detached cleanup still runs, so the run reaches DELETED without the reminder.
		awaitRunStatus(t, h, run.RunStatusDeleted)
	})
}
