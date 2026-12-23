package run_test

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	run "github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/actor/run/sofahooks"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type issue168DeleteGateAdapter struct {
	*fakeGitAdapter
	mu               sync.Mutex
	anchorCalls      int
	sweepAfterCancel bool
	backoffStarted   chan struct{}
	backoffCanceled  chan struct{}
	startOnce        sync.Once
	cancelOnce       sync.Once
}

func newIssue168DeleteGateAdapter(base *fakeGitAdapter) *issue168DeleteGateAdapter {
	return &issue168DeleteGateAdapter{
		fakeGitAdapter:  base,
		backoffStarted:  make(chan struct{}),
		backoffCanceled: make(chan struct{}),
	}
}

func (a *issue168DeleteGateAdapter) AnchorBranchAtCommit(ctx context.Context, repoURL, commitSHA, targetBranch, expectedOldSHA string, auth git.AuthConfig) error {
	a.mu.Lock()
	a.anchorCalls++
	call := a.anchorCalls
	a.mu.Unlock()
	if call == 1 {
		return errors.New("error: RPC failed; HTTP 503 Service Unavailable")
	}
	return a.fakeGitAdapter.AnchorBranchAtCommit(ctx, repoURL, commitSHA, targetBranch, expectedOldSHA, auth)
}

func (a *issue168DeleteGateAdapter) DeleteRemoteBranch(ctx context.Context, repoURL, remoteBranch string, auth git.AuthConfig) error {
	a.mu.Lock()
	select {
	case <-a.backoffCanceled:
		a.sweepAfterCancel = true
	default:
	}
	a.mu.Unlock()
	return a.fakeGitAdapter.DeleteRemoteBranch(ctx, repoURL, remoteBranch, auth)
}

func (a *issue168DeleteGateAdapter) state() (anchorCalls int, sweepAfterCancel bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.anchorCalls, a.sweepAfterCancel
}

type issue168DeleteInvoker struct {
	actor     *run.RunActor
	mu        sync.Mutex
	called    bool
	accepted  bool
	entered   chan struct{}
	release   chan struct{}
	enterOnce sync.Once
}

func (i *issue168DeleteInvoker) InvokeOnGitTaskResult(ctx context.Context, _ string, req *run.GitTaskResultReq) (*run.GitTaskResultResp, error) {
	if i.release != nil {
		i.enterOnce.Do(func() {
			if i.entered != nil {
				close(i.entered)
			}
		})
		<-i.release
	}
	resp, err := i.actor.OnGitTaskResult(ctx, req)
	i.mu.Lock()
	i.called = true
	if resp != nil {
		i.accepted = resp.Accepted
	}
	i.mu.Unlock()
	return resp, err
}

func (i *issue168DeleteInvoker) InvokeOnAfterStepResult(context.Context, string, *run.AfterStepResultNotification) (*run.OnAfterStepResultResp, error) {
	return nil, nil
}

func (i *issue168DeleteInvoker) InvokeOnTrapPollResult(context.Context, string, *run.TrapPollResultReq) (*run.TrapPollResultResp, error) {
	return nil, nil
}

func (i *issue168DeleteInvoker) result() (called, accepted bool) {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.called, i.accepted
}

// TestIssue168DeleteRunDuringRetryBackoffCannotPublishAnchor pins QC-008: DeleteRun fences new
// Git admission, cancels and drains an in-flight publication waiting in retry backoff, and only
// then sweeps the remote branches. No later retry can recreate the deleted run's anchor, and the
// terminal callback is accepted before deletion completes instead of being discarded as stale.
func TestIssue168DeleteRunDuringRetryBackoffCannotPublishAnchor(t *testing.T) {
	t.Parallel()
	runWithTimeout(t, 30*time.Second, func() {
		const runID = "run-issue168-delete-backoff"
		h := newRunHarness(t, runID)
		adapter := newIssue168DeleteGateAdapter(h.gitAdapter)
		invoker := &issue168DeleteInvoker{}
		disp := run.NewDefaultTaskDispatcher(run.TaskDispatcherOptions{
			GitAdapter:       adapter,
			ConfigManager:    h.cfgMgr,
			ActionDispatcher: h.actionDisp,
			ProcessLister:    h.procLister,
			Callbacks:        invoker,
			Clock:            h.clock.Now,
			GitRetry: git.RemoteRetryOptions{
				InitialBackoff: time.Second,
				Sleep: func(ctx context.Context, _ time.Duration) error {
					adapter.startOnce.Do(func() { close(adapter.backoffStarted) })
					<-ctx.Done()
					adapter.cancelOnce.Do(func() { close(adapter.backoffCanceled) })
					return ctx.Err()
				},
				Jitter: func(delay time.Duration) time.Duration { return 3 * delay / 4 },
			},
		})
		pub := &relayAsyncPublisher{}
		fresh := run.NewRunActor(withCompatNibClient(run.RunOptions{
			Hooks:             sofahooks.SofaRunHooks{},
			RelayPublisher:    pub,
			TaskDispatcher:    disp,
			BlobStore:         h.blobStore,
			BundleCacheRoot:   filepath.Join(t.TempDir(), "issue168-delete-bundles"),
			NodeController:    h.nodeCtrl,
			MergeController:   h.mergeCtrl,
			OperatorIndex:     &operatorAdapter{op: h.opActor},
			ConfigManager:     h.cfgMgr,
			EventPublisher:    h.events,
			ReminderScheduler: h.remSched,
			GitAdapter:        adapter,
			ProcessLister:     h.procLister,
			ActionDispatcher:  h.actionDisp,
			Clock:             h.clock.Now,
		}))
		fresh.SetID(runID)
		fresh.SetStateManager(h.runSM)
		h.runActor = fresh
		h.runClient = run.NewDirectRunClient(fresh)
		invoker.actor = fresh

		meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, runID, map[string]string{
			"main.sofa.hcl": runEventsRoots + `
worker "build" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "Build"
}
`,
		})
		startResp, err := fresh.StartRun(h.ctx, &run.StartRunReq{RunID: runID, PlanBlobKey: meta.Key, PlanSHA256: meta.SHA256})
		require.NoError(t, err)
		require.Equal(t, run.RunStatusRunning, startResp.Status)

		require.Eventually(t, func() bool {
			h.pumpAsync(t, "issue168_delete_backoff")
			select {
			case <-adapter.backoffStarted:
				return true
			default:
				return false
			}
		}, 10*time.Second, 2*time.Millisecond, "the anchor publication must enter retry backoff")

		branch := git.WorkBranchName(runID, "worker.build")
		regResp, err := fresh.RegisterManagedBranch(h.ctx, &run.RegisterManagedBranchReq{
			RunID: runID, NodeAddr: "worker.build", Epoch: 1,
			RepoURL: "https://github.com/example/sofa.git", Branch: branch, BaseSHA: shaBase, Kind: git.KindWorkBranch,
		})
		require.NoError(t, err)
		require.True(t, regResp.OK)

		deleteResp, err := fresh.DeleteRun(h.ctx, &run.DeleteRunReq{})
		require.NoError(t, err)
		require.NotNil(t, deleteResp)
		assert.True(t, deleteResp.Deleted, deleteResp.ErrorMessage)
		assert.Equal(t, run.RunStatusDeleted, deleteResp.Status)

		calls, sweepAfterCancel := adapter.state()
		assert.Equal(t, 1, calls, "deletion during backoff must stop any later anchor retry")
		assert.True(t, sweepAfterCancel, "the remote branch sweep must run only after the in-flight dispatch settled")
		assert.Empty(t, h.gitAdapter.anchored(), "no anchor may be published after deletion")
		called, accepted := invoker.result()
		assert.True(t, called, "the terminal callback must be delivered before deletion completes")
		assert.True(t, accepted, "the terminal callback must be accepted, never discarded as stale")
		select {
		case <-adapter.backoffCanceled:
		default:
			t.Fatal("the in-flight retry backoff must be canceled and drained")
		}
	})
}

// TestIssue168SyncDeleteTransientSweepFailureRecovers pins the QC-008 sync-backoff case: a
// synchronous DeleteRun during anchor retry backoff cancels and drains the write, then a transient
// sweep failure must not let the canceled callback mark the run FAILED or leave the deletion fence
// stuck. The run stays RUNNING with its pending Git op settled, the fence rolls back, and
// reconciliation replans the anchor publication once the remote recovers.
func TestIssue168SyncDeleteTransientSweepFailureRecovers(t *testing.T) {
	t.Parallel()
	runWithTimeout(t, 30*time.Second, func() {
		const runID = "run-issue168-delete-sync-sweep-fail"
		h := newRunHarness(t, runID)
		adapter := newIssue168DeleteGateAdapter(h.gitAdapter)
		invoker := &issue168DeleteInvoker{}
		disp := run.NewDefaultTaskDispatcher(run.TaskDispatcherOptions{
			GitAdapter:       adapter,
			ConfigManager:    h.cfgMgr,
			ActionDispatcher: h.actionDisp,
			ProcessLister:    h.procLister,
			Callbacks:        invoker,
			Clock:            h.clock.Now,
			GitRetry: git.RemoteRetryOptions{
				InitialBackoff: time.Second,
				Sleep: func(ctx context.Context, _ time.Duration) error {
					adapter.startOnce.Do(func() { close(adapter.backoffStarted) })
					<-ctx.Done()
					adapter.cancelOnce.Do(func() { close(adapter.backoffCanceled) })
					return ctx.Err()
				},
				Jitter: func(delay time.Duration) time.Duration { return 3 * delay / 4 },
			},
		})
		fresh := issue168BuildFreshActor(t, h, runID, adapter, disp, invoker)
		issue168StartWorkerRun(t, h, fresh, runID)
		require.Eventually(t, func() bool {
			h.pumpAsync(t, "issue168_delete_sync_sweep_backoff")
			select {
			case <-adapter.backoffStarted:
				return true
			default:
				return false
			}
		}, 10*time.Second, 2*time.Millisecond, "the anchor publication must enter retry backoff")
		issue168RegisterDeleteBranch(t, h.ctx, fresh, runID)
		h.gitAdapter.setDeleteFailures(1)

		deleteResp, err := fresh.DeleteRun(h.ctx, &run.DeleteRunReq{})
		require.NoError(t, err)
		require.NotNil(t, deleteResp)
		assert.False(t, deleteResp.Deleted, "the transient sweep failure must not report deletion success")
		assert.Equal(t, run.RunStatusRunning, deleteResp.Status)
		assert.Equal(t, run.RunStatusRunning, runStatus(t, h),
			"a failed sync delete must preserve the original RUNNING state")
		called, accepted := invoker.result()
		assert.True(t, called, "the canceled anchor callback must settle before deletion finishes")
		assert.True(t, accepted, "the terminal callback must be accepted, never discarded as stale")
		calls, _ := adapter.state()
		assert.Equal(t, 1, calls, "deletion must stop any later anchor retry on the old token")
		assert.Equal(t, 1, h.gitAdapter.deleteAttemptCount(), "the first sweep must have been attempted once")
		assert.Empty(t, h.gitAdapter.anchored(), "no anchor may be published after deletion begins")

		// The failed delete rolls its fence back and wakes reconciliation, which must replan and
		// publish the anchor once the remote is healthy again.
		require.Eventually(t, func() bool {
			h.pumpAsync(t, "issue168_delete_sync_sweep_recover")
			return len(h.gitAdapter.anchored()) > 0
		}, 10*time.Second, 5*time.Millisecond,
			"reconciliation must replan the anchor after the failed delete rolls back its fence")
		anchored := h.gitAdapter.anchored()
		require.NotEmpty(t, anchored)
		assert.True(t, strings.Contains(anchored[0], "sofa/base/"+runID+"/"),
			"the replanned publication must target the run anchor: %v", anchored)
		calls, _ = adapter.state()
		assert.Equal(t, 2, calls, "the replanned publication must be a fresh anchor attempt")
	})
}

type issue168HangingAnchorAdapter struct {
	*fakeGitAdapter
	started            chan struct{}
	release            chan struct{}
	startOnce          sync.Once
	mu                 sync.Mutex
	released           bool
	sweepBeforeRelease bool
	deleteCalls        int
	deletedBranches    []string
}

func newIssue168HangingAnchorAdapter(base *fakeGitAdapter) *issue168HangingAnchorAdapter {
	return &issue168HangingAnchorAdapter{
		fakeGitAdapter: base,
		started:        make(chan struct{}),
		release:        make(chan struct{}),
	}
}

func (a *issue168HangingAnchorAdapter) AnchorBranchAtCommit(
	_ context.Context, _, _, _, _ string, _ git.AuthConfig,
) error {
	a.startOnce.Do(func() { close(a.started) })
	<-a.release
	a.mu.Lock()
	a.released = true
	a.mu.Unlock()
	return nil
}

func (a *issue168HangingAnchorAdapter) DeleteRemoteBranch(
	ctx context.Context, repoURL, remoteBranch string, auth git.AuthConfig,
) error {
	a.mu.Lock()
	if !a.released {
		a.sweepBeforeRelease = true
	}
	a.deleteCalls++
	a.deletedBranches = append(a.deletedBranches, remoteBranch)
	a.mu.Unlock()
	return a.fakeGitAdapter.DeleteRemoteBranch(ctx, repoURL, remoteBranch, auth)
}

func (a *issue168HangingAnchorAdapter) state() (deleteCalls int, sweepBeforeRelease bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.deleteCalls, a.sweepBeforeRelease
}

func (a *issue168HangingAnchorAdapter) deletedNames() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.deletedBranches...)
}

func issue168BuildFreshActor(
	t *testing.T, h *runHarness, runID string, adapter git.GitAdapter, disp *run.DefaultTaskDispatcher, invoker *issue168DeleteInvoker,
) *run.RunActor {
	t.Helper()
	pub := &relayAsyncPublisher{}
	fresh := run.NewRunActor(withCompatNibClient(run.RunOptions{
		Hooks:             sofahooks.SofaRunHooks{},
		RelayPublisher:    pub,
		TaskDispatcher:    disp,
		BlobStore:         h.blobStore,
		BundleCacheRoot:   filepath.Join(t.TempDir(), "issue168-delete-bundles"),
		NodeController:    h.nodeCtrl,
		MergeController:   h.mergeCtrl,
		OperatorIndex:     &operatorAdapter{op: h.opActor},
		ConfigManager:     h.cfgMgr,
		EventPublisher:    h.events,
		ReminderScheduler: h.remSched,
		GitAdapter:        adapter,
		ProcessLister:     h.procLister,
		ActionDispatcher:  h.actionDisp,
		Clock:             h.clock.Now,
	}))
	fresh.SetID(runID)
	fresh.SetStateManager(h.runSM)
	h.runActor = fresh
	h.runClient = run.NewDirectRunClient(fresh)
	invoker.actor = fresh
	return fresh
}

func issue168StartWorkerRun(t *testing.T, h *runHarness, fresh *run.RunActor, runID string) {
	t.Helper()
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, runID, map[string]string{
		"main.sofa.hcl": runEventsRoots + `
worker "build" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "Build"
}
`,
	})
	startResp, err := fresh.StartRun(h.ctx, &run.StartRunReq{RunID: runID, PlanBlobKey: meta.Key, PlanSHA256: meta.SHA256})
	require.NoError(t, err)
	require.Equal(t, run.RunStatusRunning, startResp.Status)
}

func issue168RegisterDeleteBranch(t *testing.T, ctx context.Context, fresh *run.RunActor, runID string) {
	t.Helper()
	branch := git.WorkBranchName(runID, "worker.build")
	regResp, err := fresh.RegisterManagedBranch(ctx, &run.RegisterManagedBranchReq{
		RunID: runID, NodeAddr: "worker.build", Epoch: 1,
		RepoURL: "https://github.com/example/sofa.git", Branch: branch, BaseSHA: shaBase, Kind: git.KindWorkBranch,
	})
	require.NoError(t, err)
	require.True(t, regResp.OK)
}

// TestIssue168DeleteRunNoWaitTransientSweepFailureKeepsDeletingRecoverable pins the QC-008 NoWait
// case: deleting during retry backoff cancels the anchor, whose stale callback must not change
// DELETING to FAILED; a transient first branch sweep leaves the run recoverable in DELETING with
// its reminder armed, and the reminder retry finishes the deletion without any anchor surviving.
func TestIssue168DeleteRunNoWaitTransientSweepFailureKeepsDeletingRecoverable(t *testing.T) {
	t.Parallel()
	runWithTimeout(t, 30*time.Second, func() {
		const runID = "run-issue168-delete-nowait-sweep"
		h := newRunHarness(t, runID)
		adapter := newIssue168DeleteGateAdapter(h.gitAdapter)
		invoker := &issue168DeleteInvoker{}
		disp := run.NewDefaultTaskDispatcher(run.TaskDispatcherOptions{
			GitAdapter:       adapter,
			ConfigManager:    h.cfgMgr,
			ActionDispatcher: h.actionDisp,
			ProcessLister:    h.procLister,
			Callbacks:        invoker,
			Clock:            h.clock.Now,
			GitRetry: git.RemoteRetryOptions{
				InitialBackoff: time.Second,
				Sleep: func(ctx context.Context, _ time.Duration) error {
					adapter.startOnce.Do(func() { close(adapter.backoffStarted) })
					<-ctx.Done()
					adapter.cancelOnce.Do(func() { close(adapter.backoffCanceled) })
					return ctx.Err()
				},
				Jitter: func(delay time.Duration) time.Duration { return 3 * delay / 4 },
			},
		})
		fresh := issue168BuildFreshActor(t, h, runID, adapter, disp, invoker)
		issue168StartWorkerRun(t, h, fresh, runID)
		require.Eventually(t, func() bool {
			h.pumpAsync(t, "issue168_delete_nowait_backoff")
			select {
			case <-adapter.backoffStarted:
				return true
			default:
				return false
			}
		}, 10*time.Second, 2*time.Millisecond, "the anchor publication must enter retry backoff")
		issue168RegisterDeleteBranch(t, h.ctx, fresh, runID)
		h.gitAdapter.setDeleteFailures(1)

		deleteResp, err := fresh.DeleteRun(h.ctx, &run.DeleteRunReq{NoWait: true})
		require.NoError(t, err)
		require.NotNil(t, deleteResp)
		assert.False(t, deleteResp.Deleted)
		assert.Equal(t, run.RunStatusDeleting, deleteResp.Status)
		assert.True(t, h.remSched.isRegistered(run.DefaultDeleteReminderName),
			"the async delete must arm the deterministic delete reminder")

		awaitCondition(t, 10*time.Second, "the canceled anchor callback and failed sweep to settle", func() bool {
			called, _ := invoker.result()
			return called && h.gitAdapter.deleteAttemptCount() == 1 && runStatus(t, h) == run.RunStatusDeleting
		})
		called, accepted := invoker.result()
		assert.True(t, called)
		assert.False(t, accepted, "a canceled anchor callback must be fenced while DELETING")
		assert.Equal(t, run.RunStatusDeleting, runStatus(t, h),
			"a failed sweep must keep the run DELETING, not transition it to FAILED")
		assert.True(t, h.remSched.isRegistered(run.DefaultDeleteReminderName),
			"a failed sweep must keep the delete reminder armed")
		anchorCalls, _ := adapter.state()
		assert.Equal(t, 1, anchorCalls, "deletion must stop later anchor retries")
		assert.Empty(t, h.gitAdapter.anchored(), "no anchor may be published after deletion begins")

		for i := 0; i < 200 && runStatus(t, h) != run.RunStatusDeleted; i++ {
			fresh.ReminderCall(run.DefaultDeleteReminderName, nil, "", "")
			time.Sleep(5 * time.Millisecond)
		}
		assert.Equal(t, run.RunStatusDeleted, runStatus(t, h),
			"the delete reminder must retry the transient sweep failure until the run is DELETED")
		assert.False(t, h.remSched.isRegistered(run.DefaultDeleteReminderName))
		anchorCalls, _ = adapter.state()
		assert.Equal(t, 1, anchorCalls)
		assert.Empty(t, h.gitAdapter.anchored())
	})
}

// TestIssue168SyncDeleteExpiredDrainLateCallbackStaysRunnable pins the QC-008 residual race: a
// synchronous DeleteRun deadline expires during the drain, rolls its run-level fence back, and
// the canceled anchor callback arrives later before the Git lease expires. The exact token marker
// must settle that callback as a delete cancellation, keep the run RUNNING with reconciliation
// registered, preserve repeated-delete waiting, and let reconciliation replan a fresh anchor.
func TestIssue168SyncDeleteExpiredDrainLateCallbackStaysRunnable(t *testing.T) {
	t.Parallel()
	runWithTimeout(t, 30*time.Second, func() {
		const runID = "run-issue168-delete-expired-drain"
		h := newRunHarness(t, runID)
		adapter := newIssue168DeleteGateAdapter(h.gitAdapter)
		invoker := &issue168DeleteInvoker{entered: make(chan struct{}), release: make(chan struct{})}
		defer func() {
			select {
			case <-invoker.release:
			default:
				close(invoker.release)
			}
		}()
		disp := run.NewDefaultTaskDispatcher(run.TaskDispatcherOptions{
			GitAdapter:       adapter,
			ConfigManager:    h.cfgMgr,
			ActionDispatcher: h.actionDisp,
			ProcessLister:    h.procLister,
			Callbacks:        invoker,
			Clock:            h.clock.Now,
			GitRetry: git.RemoteRetryOptions{
				InitialBackoff: time.Second,
				Sleep: func(ctx context.Context, _ time.Duration) error {
					adapter.startOnce.Do(func() { close(adapter.backoffStarted) })
					<-ctx.Done()
					adapter.cancelOnce.Do(func() { close(adapter.backoffCanceled) })
					return ctx.Err()
				},
				Jitter: func(delay time.Duration) time.Duration { return 3 * delay / 4 },
			},
		})
		fresh := issue168BuildFreshActor(t, h, runID, adapter, disp, invoker)
		issue168StartWorkerRun(t, h, fresh, runID)
		require.Eventually(t, func() bool {
			h.pumpAsync(t, "issue168_delete_late_callback_backoff")
			select {
			case <-adapter.backoffStarted:
				return true
			default:
				return false
			}
		}, 10*time.Second, 2*time.Millisecond, "the anchor publication must enter retry backoff")
		issue168RegisterDeleteBranch(t, h.ctx, fresh, runID)

		deleteCtx, cancelDelete := context.WithTimeout(h.ctx, 100*time.Millisecond)
		resp, err := fresh.DeleteRun(deleteCtx, &run.DeleteRunReq{})
		cancelDelete()
		require.Error(t, err, "the expired drain must not report deletion success")
		assert.Nil(t, resp)
		select {
		case <-invoker.entered:
		case <-time.After(5 * time.Second):
			t.Fatal("the canceled anchor callback never reached the delayed callback")
		}
		assert.Equal(t, run.RunStatusRunning, runStatus(t, h))
		assert.Zero(t, h.gitAdapter.deleteAttemptCount(), "no sweep may run after a timed-out drain")
		assert.True(t, h.remSched.isRegistered(run.DefaultReconcileReminderName),
			"the rolled-back RUNNING run must keep reconciliation registered")

		retryCtx, cancelRetry := context.WithTimeout(h.ctx, 50*time.Millisecond)
		retryResp, retryErr := fresh.DeleteRun(retryCtx, &run.DeleteRunReq{})
		cancelRetry()
		require.Error(t, retryErr, "a repeated delete must still wait for the outstanding write")
		assert.Nil(t, retryResp)
		assert.Zero(t, h.gitAdapter.deleteAttemptCount(),
			"a repeated delete must not sweep ahead of the still-blocked callback")

		close(invoker.release)
		awaitCondition(t, 5*time.Second, "the late delete-canceled callback to settle", func() bool {
			called, accepted := invoker.result()
			return called && accepted
		})
		assert.Equal(t, run.RunStatusRunning, runStatus(t, h),
			"the late canceled callback must never transition the run to FAILED")
		assert.NotContains(t, runProjectionStatuses(h), string(run.RunStatusFailed))
		assert.True(t, h.remSched.isRegistered(run.DefaultReconcileReminderName),
			"the late canceled callback must not unregister reconciliation")
		assert.Empty(t, h.gitAdapter.anchored(), "the canceled token must not publish an anchor")

		require.Eventually(t, func() bool {
			h.pumpAsync(t, "issue168_delete_late_callback_resume")
			return len(h.gitAdapter.anchored()) > 0
		}, 10*time.Second, 5*time.Millisecond,
			"the runnable run must replan and publish a fresh anchor")
		calls, _ := adapter.state()
		assert.Equal(t, 2, calls, "the replanned publication must be a fresh anchor attempt")
	})
}

// TestIssue168RepeatedDeleteCannotSweepAheadOfOutstandingWrite pins the QC-008 repeated-delete
// case: an outstanding Git write that ignores cancellation keeps its tracker entry, so a repeated
// DeleteRun whose drain times out neither sweeps the branches nor reports success ahead of it,
// and the fence is rolled back while the run is still RUNNING.
func TestIssue168RepeatedDeleteCannotSweepAheadOfOutstandingWrite(t *testing.T) {
	t.Parallel()
	runWithTimeout(t, 30*time.Second, func() {
		const runID = "run-issue168-delete-drain-timeout"
		h := newRunHarness(t, runID)
		adapter := newIssue168HangingAnchorAdapter(h.gitAdapter)
		invoker := &issue168DeleteInvoker{}
		disp := run.NewDefaultTaskDispatcher(run.TaskDispatcherOptions{
			GitAdapter:       adapter,
			ConfigManager:    h.cfgMgr,
			ActionDispatcher: h.actionDisp,
			ProcessLister:    h.procLister,
			Callbacks:        invoker,
			Clock:            h.clock.Now,
		})
		fresh := issue168BuildFreshActor(t, h, runID, adapter, disp, invoker)
		defer func() {
			select {
			case <-adapter.release:
			default:
				close(adapter.release)
			}
		}()
		issue168StartWorkerRun(t, h, fresh, runID)
		require.Eventually(t, func() bool {
			h.pumpAsync(t, "issue168_delete_hang")
			select {
			case <-adapter.started:
				return true
			default:
				return false
			}
		}, 10*time.Second, 2*time.Millisecond, "the anchor publication must be in flight")
		issue168RegisterDeleteBranch(t, h.ctx, fresh, runID)

		for attempt := 0; attempt < 2; attempt++ {
			deleteCtx, cancel := context.WithTimeout(h.ctx, 100*time.Millisecond)
			resp, err := fresh.DeleteRun(deleteCtx, &run.DeleteRunReq{})
			cancel()
			require.Error(t, err, "a timed-out drain must not report deletion success")
			assert.Nil(t, resp)
			deleteCalls, _ := adapter.state()
			assert.Zero(t, deleteCalls, "no sweep may run while the write is still outstanding")
			assert.Zero(t, h.gitAdapter.deleteAttemptCount())
			assert.Equal(t, run.RunStatusRunning, runStatus(t, h),
				"a failed sync delete must leave the run RUNNING and roll the fence back")
		}

		close(adapter.release)
		finalCtx, cancelFinal := context.WithTimeout(h.ctx, 10*time.Second)
		defer cancelFinal()
		finalResp, err := fresh.DeleteRun(finalCtx, &run.DeleteRunReq{})
		require.NoError(t, err)
		require.NotNil(t, finalResp)
		assert.True(t, finalResp.Deleted, finalResp.ErrorMessage)
		assert.Equal(t, run.RunStatusDeleted, finalResp.Status)
		_, sweepBeforeRelease := adapter.state()
		deletedNames := adapter.deletedNames()
		assert.Len(t, deletedNames, 2, "each managed branch must be swept exactly once after the write settles")
		assert.Contains(t, deletedNames, git.WorkBranchName(runID, "worker.build"))
		var sweptAnchor bool
		for _, name := range deletedNames {
			if strings.HasPrefix(name, "sofa/base/"+runID+"/") {
				sweptAnchor = true
			}
		}
		assert.True(t, sweptAnchor, "the run's base anchor must be swept after the write settles: %v", deletedNames)
		assert.False(t, sweepBeforeRelease, "the sweep must never run before the outstanding write settles")
		assert.Equal(t, run.RunStatusDeleted, runStatus(t, h))
	})
}
