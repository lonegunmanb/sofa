package run

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	gitpkg "github.com/lonegunmanb/sofa/internal/git"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	issue168RunID    = "run-e53bc8e3-490f-4f7f-a716-804bb0e22f57"
	issue168NodeAddr = "worker.w1_issue165_tests"
	issue168Ref      = "sofa/base/" + issue168RunID + "/worker_w1_issue165_tests_e1a70824"
	issue168SHA      = "7ba429a7ae33eedf0e106aa4104b21081a2e5138"
	issue168RepoURL  = "https://example.test/repo.git"
)

// issue168AnchorAdapter injects a single operation at the dispatcher-to-Git boundary.
// It deliberately has no retry logic.
type issue168AnchorAdapter struct {
	gitpkg.GitAdapter
	anchor func(context.Context, string, string, string, string, gitpkg.AuthConfig) error
}

func (a issue168AnchorAdapter) AnchorBranchAtCommit(ctx context.Context, repo, sha, ref, old string, auth gitpkg.AuthConfig) error {
	return a.anchor(ctx, repo, sha, ref, old, auth)
}

func TestIssue168DefaultTaskDispatcherPublishAnchorRetriesDeadline(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		parent, cancel := context.WithCancel(t.Context())
		defer cancel()
		var attempts int
		var firstErr error
		var failedAt, retriedAt time.Time
		adapter := issue168AnchorAdapter{anchor: func(ctx context.Context, repo, sha, ref, old string, _ gitpkg.AuthConfig) error {
			assert.Equal(t, issue168RepoURL, repo)
			assert.Equal(t, issue168SHA, sha)
			assert.Equal(t, issue168Ref, ref)
			assert.Empty(t, old, "the original publication is create-only")
			assert.NoError(t, ctx.Err(), "each publication attempt must receive a live context")
			attempts++
			if attempts == 1 {
				if _, ok := ctx.Deadline(); !ok {
					t.Error("the Git publication attempt must have a deadline")
					return context.DeadlineExceeded
				}
				<-ctx.Done()
				firstErr = ctx.Err()
				failedAt = time.Now()
				assert.NoError(t, parent.Err(), "only the publication attempt should time out")
				return firstErr
			}
			retriedAt = time.Now()
			return ctx.Err()
		}}

		result := dispatchIssue168Anchor(t, parent, adapter)
		require.ErrorIs(t, firstErr, context.DeadlineExceeded)
		require.Empty(t, result.ErrorMessage, "transient publish error escaped as the final callback")
		assert.Equal(t, 2, attempts)
		assert.True(t, retriedAt.After(failedAt), "the dispatcher should back off before retrying")
	})
}

func TestIssue168DefaultTaskDispatcherPublishAnchorCLIWire(t *testing.T) {
	t.Parallel()
	helper := issue168GitHelperBinary(t)
	const forbidden = "fatal: unable to access 'https://example.test/repo.git/': The requested URL returned error: 403"
	for _, tc := range []struct {
		name       string
		firstError string
		wantError  string
		wantPushes int
		wantSleeps []time.Duration
	}{
		{name: "transient", firstError: "error: RPC failed; HTTP 503 Service Unavailable", wantPushes: 2, wantSleeps: []time.Duration{750 * time.Millisecond}},
		{name: "permanent", firstError: forbidden, wantError: "git push: exit status 128 (" + forbidden + ")", wantPushes: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			bin, trace := issue168GitFixture(t, helper, tc.firstError, false)
			var sleeps []time.Duration
			adapter := gitpkg.NewCLIAdapter(gitpkg.CLIAdapterOptions{GitBin: bin, RemoteRetry: gitpkg.RemoteRetryOptions{
				InitialBackoff: time.Second,
				Sleep: func(ctx context.Context, delay time.Duration) error {
					sleeps = append(sleeps, delay)
					return ctx.Err()
				},
				Jitter: func(delay time.Duration) time.Duration { return 3 * delay / 4 },
			}})
			result := dispatchIssue168Anchor(t, t.Context(), adapter)
			if tc.wantError != "" {
				assert.Equal(t, "publish "+issue168SHA+" at "+issue168Ref+": "+tc.wantError, result.ErrorMessage)
			} else {
				assert.Empty(t, result.ErrorMessage)
			}
			assert.Equal(t, tc.wantSleeps, sleeps)

			commands, err := os.ReadFile(trace)
			require.NoError(t, err)
			fullRef := "refs/heads/" + issue168Ref
			push := "push --force-with-lease=" + fullRef + ": " + issue168RepoURL + " " + issue168SHA + ":" + fullRef + "\n"
			assert.Equal(t, "ls-remote "+issue168RepoURL+" "+fullRef+"\nfetch --depth=1 "+issue168RepoURL+" "+issue168SHA+"\n"+
				strings.Repeat(push, tc.wantPushes), string(commands))
		})
	}
}

// TestIssue168DefaultTaskDispatcherPublishAnchorCLIWireExhaustsOneRetryBudget pins QC-002: a
// logical outbound Git command through the production dispatcher obeys one configured retry
// budget and one backoff sequence. The CLI adapter already owns ordinary transient retries, so
// the dispatcher must not restart an exhausted burst.
func TestIssue168DefaultTaskDispatcherPublishAnchorCLIWireExhaustsOneRetryBudget(t *testing.T) {
	t.Parallel()
	const firstError = "error: RPC failed; HTTP 503 Service Unavailable"
	helper := issue168GitHelperBinary(t)
	bin, trace := issue168GitFixture(t, helper, firstError, true)
	var adapterSleeps, dispatcherSleeps []time.Duration
	adapter := gitpkg.NewCLIAdapter(gitpkg.CLIAdapterOptions{GitBin: bin, RemoteRetry: gitpkg.RemoteRetryOptions{
		InitialBackoff: time.Second,
		Sleep: func(ctx context.Context, delay time.Duration) error {
			adapterSleeps = append(adapterSleeps, delay)
			return ctx.Err()
		},
		Jitter: func(delay time.Duration) time.Duration { return 3 * delay / 4 },
	}})
	dispatcherRetry := gitpkg.RemoteRetryOptions{
		Sleep: func(ctx context.Context, delay time.Duration) error {
			dispatcherSleeps = append(dispatcherSleeps, delay)
			return ctx.Err()
		},
		Jitter: func(delay time.Duration) time.Duration { return delay },
	}
	result := dispatchIssue168Anchor(t, t.Context(), adapter, dispatcherRetry)
	assert.Equal(t, "publish "+issue168SHA+" at "+issue168Ref+": git push: exit status 128 ("+firstError+")", result.ErrorMessage)
	assert.Equal(t, []time.Duration{750 * time.Millisecond, 1500 * time.Millisecond, 3000 * time.Millisecond}, adapterSleeps,
		"the adapter owns the single transient backoff sequence")
	assert.Empty(t, dispatcherSleeps, "the dispatcher must not restart an exhausted adapter retry burst")

	commands, err := os.ReadFile(trace)
	require.NoError(t, err)
	fullRef := "refs/heads/" + issue168Ref
	push := "push --force-with-lease=" + fullRef + ": " + issue168RepoURL + " " + issue168SHA + ":" + fullRef + "\n"
	assert.Equal(t, "ls-remote "+issue168RepoURL+" "+fullRef+"\nfetch --depth=1 "+issue168RepoURL+" "+issue168SHA+"\n"+
		strings.Repeat(push, 4), string(commands))
}

// TestIssue168DefaultTaskDispatcherPublishAnchorCLIMixedTimeoutBackoff pins the QC-002 mixed
// sequence: an HTTP 503, a per-attempt timeout, another 503, then success. The CLI adapter is the
// single retry owner, so one exponential progression (1s, 2s, 4s jittered to 3/4) applies and the
// dispatcher never restarts the burst or adds its own sleeps.
func TestIssue168DefaultTaskDispatcherPublishAnchorCLIMixedTimeoutBackoff(t *testing.T) {
	t.Parallel()
	helper := issue168GitHelperBinary(t)
	bin, trace := issue168ScriptedGitFixture(t, helper, "push=503,hang,503,ok")
	var adapterSleeps, dispatcherSleeps []time.Duration
	adapter := gitpkg.NewCLIAdapter(gitpkg.CLIAdapterOptions{GitBin: bin, RemoteRetry: gitpkg.RemoteRetryOptions{
		InitialBackoff: time.Second,
		AttemptTimeout: 500 * time.Millisecond,
		Sleep: func(ctx context.Context, delay time.Duration) error {
			adapterSleeps = append(adapterSleeps, delay)
			return ctx.Err()
		},
		Jitter: func(delay time.Duration) time.Duration { return 3 * delay / 4 },
	}})
	dispatcherRetry := gitpkg.RemoteRetryOptions{
		Sleep: func(ctx context.Context, delay time.Duration) error {
			dispatcherSleeps = append(dispatcherSleeps, delay)
			return ctx.Err()
		},
		Jitter: func(delay time.Duration) time.Duration { return delay },
	}
	result := dispatchIssue168Anchor(t, t.Context(), adapter, dispatcherRetry)
	assert.Empty(t, result.ErrorMessage)
	assert.Equal(t, []time.Duration{750 * time.Millisecond, 1500 * time.Millisecond, 3000 * time.Millisecond}, adapterSleeps,
		"one exponential progression must span 503, timeout, and 503")
	assert.Empty(t, dispatcherSleeps, "the dispatcher must not add a second backoff sequence")

	commands, err := os.ReadFile(trace)
	require.NoError(t, err)
	fullRef := "refs/heads/" + issue168Ref
	push := "push --force-with-lease=" + fullRef + ": " + issue168RepoURL + " " + issue168SHA + ":" + fullRef + "\n"
	assert.Equal(t, "ls-remote "+issue168RepoURL+" "+fullRef+"\nfetch --depth=1 "+issue168RepoURL+" "+issue168SHA+"\n"+
		strings.Repeat(push, 4), string(commands))
}

// TestIssue168DefaultTaskDispatcherCLIAppliesAttemptTimeoutOptIn pins QC-010: the dispatcher opts
// its CLI adapter into a per-command attempt timeout through the operation context while keeping
// one exponential retry budget owned by the CLI adapter. The adapter has no explicit
// AttemptTimeout; only the dispatcher's GitRetry.AttemptTimeout opt-in bounds the stalled attempt.
func TestIssue168DefaultTaskDispatcherCLIAppliesAttemptTimeoutOptIn(t *testing.T) {
	t.Parallel()
	helper := issue168GitHelperBinary(t)
	bin, trace := issue168ScriptedGitFixture(t, helper, "push=503,hang,503,ok")
	var adapterSleeps, dispatcherSleeps []time.Duration
	adapter := gitpkg.NewCLIAdapter(gitpkg.CLIAdapterOptions{GitBin: bin, RemoteRetry: gitpkg.RemoteRetryOptions{
		InitialBackoff: time.Second,
		Sleep: func(ctx context.Context, delay time.Duration) error {
			adapterSleeps = append(adapterSleeps, delay)
			return ctx.Err()
		},
		Jitter: func(delay time.Duration) time.Duration { return 3 * delay / 4 },
	}})
	dispatcherRetry := gitpkg.RemoteRetryOptions{
		AttemptTimeout: 500 * time.Millisecond,
		Sleep: func(ctx context.Context, delay time.Duration) error {
			dispatcherSleeps = append(dispatcherSleeps, delay)
			return ctx.Err()
		},
		Jitter: func(delay time.Duration) time.Duration { return delay },
	}
	result := dispatchIssue168Anchor(t, t.Context(), adapter, dispatcherRetry)
	assert.Empty(t, result.ErrorMessage)
	assert.Equal(t, []time.Duration{750 * time.Millisecond, 1500 * time.Millisecond, 3000 * time.Millisecond}, adapterSleeps,
		"the dispatcher opt-in must let the CLI adapter own the single exponential progression")
	assert.Empty(t, dispatcherSleeps, "the dispatcher must not add a second backoff sequence")

	commands, err := os.ReadFile(trace)
	require.NoError(t, err)
	fullRef := "refs/heads/" + issue168Ref
	push := "push --force-with-lease=" + fullRef + ": " + issue168RepoURL + " " + issue168SHA + ":" + fullRef + "\n"
	assert.Equal(t, "ls-remote "+issue168RepoURL+" "+fullRef+"\nfetch --depth=1 "+issue168RepoURL+" "+issue168SHA+"\n"+
		strings.Repeat(push, 4), string(commands))
}

// TestIssue168DefaultTaskDispatcherCLIFetchAndPushHaveIndependentBudgets pins the second QC-002
// sequence: a fetch that succeeds on its fourth try must not exhaust the later push's budget.
// Each remote command owns its own attempt/backoff progression, and the dispatcher adds none.
func TestIssue168DefaultTaskDispatcherCLIFetchAndPushHaveIndependentBudgets(t *testing.T) {
	t.Parallel()
	helper := issue168GitHelperBinary(t)
	bin, trace := issue168ScriptedGitFixture(t, helper, "fetch=503,503,503,ok", "push=hang,ok")
	var adapterSleeps, dispatcherSleeps []time.Duration
	adapter := gitpkg.NewCLIAdapter(gitpkg.CLIAdapterOptions{GitBin: bin, RemoteRetry: gitpkg.RemoteRetryOptions{
		InitialBackoff: time.Second,
		AttemptTimeout: 500 * time.Millisecond,
		Sleep: func(ctx context.Context, delay time.Duration) error {
			adapterSleeps = append(adapterSleeps, delay)
			return ctx.Err()
		},
		Jitter: func(delay time.Duration) time.Duration { return 3 * delay / 4 },
	}})
	dispatcherRetry := gitpkg.RemoteRetryOptions{
		Sleep: func(ctx context.Context, delay time.Duration) error {
			dispatcherSleeps = append(dispatcherSleeps, delay)
			return ctx.Err()
		},
		Jitter: func(delay time.Duration) time.Duration { return delay },
	}
	result := dispatchIssue168Anchor(t, t.Context(), adapter, dispatcherRetry)
	assert.Empty(t, result.ErrorMessage)
	assert.Equal(t, []time.Duration{
		750 * time.Millisecond, 1500 * time.Millisecond, 3000 * time.Millisecond, 750 * time.Millisecond,
	}, adapterSleeps, "fetch and push must each start their own backoff progression")
	assert.Empty(t, dispatcherSleeps, "the dispatcher must not add a second backoff sequence")

	commands, err := os.ReadFile(trace)
	require.NoError(t, err)
	fullRef := "refs/heads/" + issue168Ref
	fetch := "fetch --depth=1 " + issue168RepoURL + " " + issue168SHA + "\n"
	push := "push --force-with-lease=" + fullRef + ": " + issue168RepoURL + " " + issue168SHA + ":" + fullRef + "\n"
	assert.Equal(t, "ls-remote "+issue168RepoURL+" "+fullRef+"\n"+strings.Repeat(fetch, 4)+strings.Repeat(push, 2),
		string(commands))
}

type issue168RecordingInvoker struct {
	actor    *RunActor
	onInvoke func()
	mu       sync.Mutex
	resp     *GitTaskResultResp
	err      error
}

func (i *issue168RecordingInvoker) InvokeOnGitTaskResult(ctx context.Context, _ string, req *GitTaskResultReq) (*GitTaskResultResp, error) {
	i.mu.Lock()
	hook := i.onInvoke
	i.mu.Unlock()
	if hook != nil {
		hook()
	}
	resp, err := i.actor.OnGitTaskResult(ctx, req)
	i.mu.Lock()
	i.resp, i.err = resp, err
	i.mu.Unlock()
	return resp, err
}

func (i *issue168RecordingInvoker) InvokeOnAfterStepResult(context.Context, string, *AfterStepResultNotification) (*OnAfterStepResultResp, error) {
	return nil, nil
}

func (i *issue168RecordingInvoker) InvokeOnTrapPollResult(context.Context, string, *TrapPollResultReq) (*TrapPollResultResp, error) {
	return nil, nil
}

func issue168SeedLeaseState(t *testing.T, sm *probeStateManager, token string, startedAt time.Time) {
	t.Helper()
	sm.seed(t, runStateKey, persistedRunState{
		RunID:  issue168RunID,
		Status: RunStatusRunning,
		Nodes: map[string]*nodeStateRecord{
			"worker.w1": {
				CanonicalAddress: "worker.w1",
				Kind:             "worker",
				Status:           StatusPending,
				CurrentEpoch:     1,
				BaseSHA:          issue168SHA,
				BaseAnchorRef:    issue168Ref,
				BaseAnchorSHA:    issue168SHA,
				PendingGitOp: &PendingGitOpRecord{
					Kind: GitOpPublishAnchor, Token: token, NodeEpoch: 1,
					RepoURL: issue168RepoURL, Ref: issue168Ref, BaseSHA: issue168SHA,
					StartedAt: startedAt,
				},
			},
		},
	})
}

// TestIssue168ActorLeaseCoversDispatcherRetryWindow pins QC-001: one dispatch owns its token
// through the whole bounded retry window (including a per-attempt timeout and backoff), so a
// reconcile tick at the old 35s boundary cannot replace the token and fence the real answer.
func TestIssue168ActorLeaseCoversDispatcherRetryWindow(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		sm := newProbeStateManager()
		issue168SeedLeaseState(t, sm, "tok-lease", time.Now().UTC())
		invoker := &issue168RecordingInvoker{}
		actor := newProbeRunActor(t, issue168RunID, sm, RunOptions{
			RelayPublisher: &probeRelayPublisher{},
			TaskDispatcher: &probeDispatcher{},
		})
		invoker.actor = actor

		var attempts int
		adapter := issue168AnchorAdapter{anchor: func(ctx context.Context, _, _, _, _ string, _ gitpkg.AuthConfig) error {
			attempts++
			if attempts == 1 {
				<-ctx.Done()
				return ctx.Err()
			}
			select {
			case <-time.After(8 * time.Second):
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}}
		dispatcher := NewDefaultTaskDispatcher(TaskDispatcherOptions{
			GitAdapter: adapter,
			Clock:      func() time.Time { return time.Now().UTC() },
			Callbacks:  invoker,
			GitRetry: gitpkg.RemoteRetryOptions{
				Sleep: func(ctx context.Context, delay time.Duration) error {
					timer := time.NewTimer(delay)
					defer timer.Stop()
					select {
					case <-timer.C:
						return nil
					case <-ctx.Done():
						return ctx.Err()
					}
				},
				Jitter: func(delay time.Duration) time.Duration { return 3 * delay / 4 },
			},
		})

		type leaseResult struct {
			reused bool
			tasks  int
			err    error
		}
		leaseCh := make(chan leaseResult, 1)
		go func() {
			time.Sleep(35 * time.Second) //nolint:tmgocheck // advances synthetic testing/synctest bubble clock instantaneously
			actor.mu.Lock()
			st, exists, err := actor.loadStateLocked(ctx)
			if err != nil || !exists {
				actor.mu.Unlock()
				leaseCh <- leaseResult{err: fmt.Errorf("load state: exists=%v err=%w", exists, err)}
				return
			}
			rec := st.Nodes["worker.w1"]
			res := &reconcilePlanResult{}
			reused := actor.queueGitTaskLocked(&st, rec, GitOpPublishAnchor, issue168RepoURL, issue168Ref, issue168SHA, "", nil, nil, res)
			tasks := len(res.gitTasks)
			actor.mu.Unlock()
			leaseCh <- leaseResult{reused: reused, tasks: tasks}
		}()

		dispatcher.DispatchGitOp(ctx, GitTaskRequest{
			RunID: issue168RunID, NodeAddr: "worker.w1", Token: "tok-lease", Kind: GitOpPublishAnchor,
			RepoURL: issue168RepoURL, Ref: issue168Ref, BaseSHA: issue168SHA,
		})
		dispatcher.Wait()
		lease := <-leaseCh
		require.NoError(t, lease.err)
		assert.True(t, lease.reused)
		assert.Zero(t, lease.tasks, "a live dispatch lease must not queue a duplicate operation at 35s")
		assert.Equal(t, 2, attempts)

		invoker.mu.Lock()
		resp, cbErr := invoker.resp, invoker.err
		invoker.mu.Unlock()
		require.NoError(t, cbErr)
		require.NotNil(t, resp)
		assert.True(t, resp.Accepted)
		assert.False(t, resp.IgnoredStale)
		st := probeLoadState(t, sm)
		require.NotNil(t, st.Nodes["worker.w1"])
		assert.True(t, st.Nodes["worker.w1"].BaseAnchorPublished)
		assert.Nil(t, st.Nodes["worker.w1"].PendingGitOp)

		staleSt := persistedRunState{RunID: issue168RunID, Status: RunStatusRunning, Nodes: map[string]*nodeStateRecord{
			"worker.w1": {
				CanonicalAddress: "worker.w1", Kind: "worker", Status: StatusPending, CurrentEpoch: 1,
				BaseSHA: issue168SHA, BaseAnchorRef: issue168Ref, BaseAnchorSHA: issue168SHA,
				PendingGitOp: &PendingGitOpRecord{
					Kind: GitOpPublishAnchor, Token: "tok-lease", NodeEpoch: 1,
					RepoURL: issue168RepoURL, Ref: issue168Ref, BaseSHA: issue168SHA,
					StartedAt: time.Now().UTC().Add(-(gitOpInFlightGrace + time.Second)),
				},
			},
		}}
		staleRec := staleSt.Nodes["worker.w1"]
		staleRes := &reconcilePlanResult{}
		actor.mu.Lock()
		staleReused := actor.queueGitTaskLocked(&staleSt, staleRec, GitOpPublishAnchor, issue168RepoURL, issue168Ref, issue168SHA, "", nil, nil, staleRes)
		actor.mu.Unlock()
		assert.True(t, staleReused)
		require.Len(t, staleRes.gitTasks, 1, "an abandoned dispatch beyond the grace must be replaced")
		assert.NotEqual(t, "tok-lease", staleRec.PendingGitOp.Token)
	})
}

// TestIssue168ActorLeaseUsesPersistedDeadlineAcrossAdmissionDelay pins the QC-001 round-2 case:
// the actor stamps one absolute operation deadline when planning, and the dispatcher derives its
// context from that persisted deadline instead of starting a fresh timer at admission. Pre-admission
// work (merge recovery, lock wait) consumes the same budget, so a live token still owns the answer
// near expiry while an abandoned lease is still replaced.
func TestIssue168ActorLeaseUsesPersistedDeadlineAcrossAdmissionDelay(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		sm := newProbeStateManager()
		t0 := time.Now().UTC()
		sm.seed(t, runStateKey, persistedRunState{
			RunID:  issue168RunID,
			Status: RunStatusRunning,
			Nodes: map[string]*nodeStateRecord{
				"worker.w1": {
					CanonicalAddress: "worker.w1",
					Kind:             "worker",
					Status:           StatusPending,
					CurrentEpoch:     1,
					BaseSHA:          issue168SHA,
					BaseAnchorRef:    issue168Ref,
					BaseAnchorSHA:    issue168SHA,
				},
			},
		})
		invoker := &issue168RecordingInvoker{}
		callbackEntered := make(chan struct{})
		releaseCallback := make(chan struct{})
		invoker.onInvoke = func() {
			close(callbackEntered)
			<-releaseCallback
		}
		actor := newProbeRunActor(t, issue168RunID, sm, RunOptions{
			RelayPublisher: &probeRelayPublisher{},
			TaskDispatcher: &probeDispatcher{},
			Clock:          func() time.Time { return time.Now().UTC() },
		})
		invoker.actor = actor

		var anchorRemaining time.Duration
		var anchorSawDeadline bool
		adapter := issue168AnchorAdapter{anchor: func(ctx context.Context, _, _, _, _ string, _ gitpkg.AuthConfig) error {
			if deadline, ok := ctx.Deadline(); ok {
				anchorRemaining = time.Until(deadline)
				anchorSawDeadline = true
			}
			return nil
		}}
		dispatcher := NewDefaultTaskDispatcher(TaskDispatcherOptions{
			GitAdapter: adapter,
			Clock:      func() time.Time { return time.Now().UTC() },
			Callbacks:  invoker,
			GitRetry: gitpkg.RemoteRetryOptions{
				Sleep: func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
			},
		})
		actor.opts.TaskDispatcher = dispatcher

		actor.mu.Lock()
		st, exists, err := actor.loadStateLocked(ctx)
		require.NoError(t, err)
		require.True(t, exists)
		rec := st.Nodes["worker.w1"]
		require.NotNil(t, rec)
		res := &reconcilePlanResult{}
		require.True(t, actor.queueGitTaskLocked(&st, rec, GitOpPublishAnchor, issue168RepoURL, issue168Ref, issue168SHA, "", nil, nil, res))
		require.Len(t, res.gitTasks, 1)
		task := res.gitTasks[0]
		require.Equal(t, t0, task.startedAt)
		require.NoError(t, actor.saveStateLocked(ctx, st))
		actor.mu.Unlock()

		// Pre-admission work consumes 140s of the 142s operation budget, leaving only 2s for the
		// Git attempt and less than the 5s callback margin before the persisted operation deadline.
		time.Sleep(140 * time.Second) //nolint:tmgocheck // advances synthetic testing/synctest bubble clock instantaneously
		actor.dispatchGitTasks(ctx, []gitTaskAction{task})
		<-callbackEntered

		require.True(t, anchorSawDeadline)
		assert.InDelta(t, float64(2*time.Second), float64(anchorRemaining), float64(100*time.Millisecond),
			"the dispatcher must honor the persisted absolute deadline, including pre-admission delay")

		// Reconcile near the lease expiry (t0+144s of the 147s lease) while the callback is still
		// being delivered: the live token must be preserved, not replaced by a duplicate task.
		time.Sleep(4 * time.Second) //nolint:tmgocheck // advances synthetic testing/synctest bubble clock instantaneously
		actor.mu.Lock()
		liveSt, liveExists, loadErr := actor.loadStateLocked(ctx)
		require.NoError(t, loadErr)
		require.True(t, liveExists)
		liveRec := liveSt.Nodes["worker.w1"]
		require.NotNil(t, liveRec)
		require.NotNil(t, liveRec.PendingGitOp)
		assert.Equal(t, task.token, liveRec.PendingGitOp.Token)
		liveRes := &reconcilePlanResult{}
		liveReused := actor.queueGitTaskLocked(&liveSt, liveRec, GitOpPublishAnchor, issue168RepoURL, issue168Ref, issue168SHA, "", nil, nil, liveRes)
		actor.mu.Unlock()
		assert.True(t, liveReused)
		assert.Empty(t, liveRes.gitTasks, "a live persisted lease must still own the token near expiry")

		close(releaseCallback)
		dispatcher.Wait()

		invoker.mu.Lock()
		resp, cbErr := invoker.resp, invoker.err
		invoker.mu.Unlock()
		require.NoError(t, cbErr)
		require.NotNil(t, resp)
		assert.True(t, resp.Accepted)
		assert.False(t, resp.IgnoredStale)
		finalSt := probeLoadState(t, sm)
		require.NotNil(t, finalSt.Nodes["worker.w1"])
		assert.True(t, finalSt.Nodes["worker.w1"].BaseAnchorPublished)
		assert.Nil(t, finalSt.Nodes["worker.w1"].PendingGitOp)

		staleSt := persistedRunState{RunID: issue168RunID, Status: RunStatusRunning, Nodes: map[string]*nodeStateRecord{
			"worker.w1": {
				CanonicalAddress: "worker.w1", Kind: "worker", Status: StatusPending, CurrentEpoch: 1,
				BaseSHA: issue168SHA, BaseAnchorRef: issue168Ref, BaseAnchorSHA: issue168SHA,
				PendingGitOp: &PendingGitOpRecord{
					Kind: GitOpPublishAnchor, Token: task.token, NodeEpoch: 1,
					RepoURL: issue168RepoURL, Ref: issue168Ref, BaseSHA: issue168SHA,
					StartedAt: time.Now().UTC().Add(-(gitOpInFlightGrace + time.Second)),
				},
			},
		}}
		staleRec := staleSt.Nodes["worker.w1"]
		staleRes := &reconcilePlanResult{}
		actor.mu.Lock()
		staleReused := actor.queueGitTaskLocked(&staleSt, staleRec, GitOpPublishAnchor, issue168RepoURL, issue168Ref, issue168SHA, "", nil, nil, staleRes)
		actor.mu.Unlock()
		assert.True(t, staleReused)
		require.Len(t, staleRes.gitTasks, 1, "an abandoned dispatch beyond the lease must be replaced")
		assert.NotEqual(t, task.token, staleRec.PendingGitOp.Token)
	})
}

func dispatchIssue168Anchor(t *testing.T, ctx context.Context, adapter gitpkg.GitAdapter, retry ...gitpkg.RemoteRetryOptions) GitTaskResultReq {
	t.Helper()
	now := time.Date(2026, time.December, 23, 0, 0, 0, 0, time.UTC)
	var results []GitTaskResultReq
	var gitRetry gitpkg.RemoteRetryOptions
	if len(retry) > 0 {
		gitRetry = retry[0]
	}
	dispatcher := NewDefaultTaskDispatcher(TaskDispatcherOptions{
		GitAdapter: adapter,
		Clock:      func() time.Time { return now },
		GitRetry:   gitRetry,
		Callbacks: callbackFunc(func(_ context.Context, runID string, req *GitTaskResultReq) (*GitTaskResultResp, error) {
			assert.Equal(t, issue168RunID, runID)
			results = append(results, *req)
			return &GitTaskResultResp{Accepted: true}, nil
		}),
	})
	dispatcher.DispatchGitOp(ctx, GitTaskRequest{
		RunID: issue168RunID, NodeAddr: issue168NodeAddr, Token: "anchor-token", Kind: GitOpPublishAnchor,
		RepoURL: issue168RepoURL, Ref: issue168Ref, BaseSHA: issue168SHA,
	})
	dispatcher.Wait()

	require.Len(t, results, 1, "only the final outcome should cross the callback boundary")
	payload, err := json.Marshal(results[0])
	require.NoError(t, err)
	want := map[string]string{
		"run_id": issue168RunID, "node_addr": issue168NodeAddr, "token": "anchor-token",
		"kind": "PUBLISH_ANCHOR", "ref": issue168Ref, "base_sha": issue168SHA, "occurred_at": now.Format(time.RFC3339),
	}
	if results[0].ErrorMessage != "" {
		want["error_message"] = results[0].ErrorMessage
	}
	wantPayload, err := json.Marshal(want)
	require.NoError(t, err)
	assert.JSONEq(t, string(wantPayload), string(payload))
	return results[0]
}

var (
	issue168HelperOnce sync.Once
	issue168HelperBin  string
	issue168HelperDir  string
	issue168HelperErr  error
)

// TestMain cleans the shared fixture build directory after the package's tests finish.
func TestMain(m *testing.M) {
	code := m.Run()
	if issue168HelperDir != "" {
		_ = os.RemoveAll(issue168HelperDir)
	}
	os.Exit(code)
}

const issue168GitHelperSource = `package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func main() {
	dir := filepath.Dir(os.Args[0])
	args := os.Args[1:]
	cmd := ""
	if len(args) > 0 {
		cmd = args[0]
	}
	switch cmd {
	case "init", "config":
		return
	case "ls-remote", "fetch", "push":
		f, err := os.OpenFile(filepath.Join(dir, "trace"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(127)
		}
		if _, err := fmt.Fprintln(f, strings.Join(args, " ")); err != nil {
			_ = f.Close()
			fmt.Fprintln(os.Stderr, err)
			os.Exit(127)
		}
		if err := f.Close(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(127)
		}
	default:
		fmt.Fprintf(os.Stderr, "unexpected Git command: %s\n", strings.Join(args, " "))
		os.Exit(127)
	}
	cfg, err := os.ReadFile(filepath.Join(dir, "config"))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(127)
	}
	lines := strings.Split(strings.TrimRight(string(cfg), "\r\n"), "\n")
	firstError := ""
	if len(lines) > 0 {
		firstError = strings.TrimRight(lines[0], "\r")
	}
	mode := ""
	if len(lines) > 1 {
		mode = strings.TrimSpace(lines[1])
	}
	if mode == "script" {
		runScripted(dir, cmd, lines[2:])
		return
	}
	alwaysFail := mode == "always-fail"
	if cmd != "push" {
		return
	}
	seen := filepath.Join(dir, "push-seen")
	_, statErr := os.Stat(seen)
	if !alwaysFail && statErr == nil {
		return
	}
	if !alwaysFail {
		if err := os.WriteFile(seen, nil, 0o600); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(127)
		}
	}
	fmt.Fprintln(os.Stderr, firstError)
	os.Exit(128)
}

func runScripted(dir, cmd string, script []string) {
	var actions []string
	for _, line := range script {
		line = strings.TrimRight(line, "\r")
		key, value, ok := strings.Cut(line, "=")
		if ok && strings.TrimSpace(key) == cmd {
			actions = strings.Split(value, ",")
			break
		}
	}
	if len(actions) == 0 {
		return
	}
	data, err := os.ReadFile(filepath.Join(dir, "trace"))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(127)
	}
	prefix := cmd + " "
	count := 0
	for _, line := range strings.Split(strings.TrimRight(string(data), "\n"), "\n") {
		if strings.HasPrefix(line, prefix) {
			count++
		}
	}
	idx := count - 1
	if idx < 0 || idx >= len(actions) {
		return
	}
	switch strings.TrimSpace(actions[idx]) {
	case "ok", "":
		return
	case "503":
		fmt.Fprintln(os.Stderr, "error: RPC failed; HTTP 503 Service Unavailable")
		os.Exit(128)
	case "403":
		fmt.Fprintln(os.Stderr, "fatal: unable to access 'https://example.test/repo.git/': The requested URL returned error: 403")
		os.Exit(128)
	case "hang":
		time.Sleep(2 * time.Second)
		os.Exit(128)
	default:
		fmt.Fprintln(os.Stderr, "unknown scripted action: "+actions[idx])
		os.Exit(127)
	}
}
`

// issue168GitHelperBinary builds one tiny portable Git fixture binary for the whole test run.
// It exercises the real adapter's subprocess, stderr and exit status handling without a shell
// script, so the wire regression runs identically on Windows and POSIX.
func issue168GitHelperBinary(t *testing.T) string {
	t.Helper()
	issue168HelperOnce.Do(func() {
		dir, err := os.MkdirTemp("", "sofa-issue168-git-helper-")
		if err != nil {
			issue168HelperErr = err
			return
		}
		issue168HelperDir = dir
		srcDir := filepath.Join(dir, "src")
		if err := os.MkdirAll(srcDir, 0o755); err != nil {
			issue168HelperErr = err
			return
		}
		if err := os.WriteFile(filepath.Join(srcDir, "go.mod"), []byte("module issue168gitfixture\n\ngo 1.27.3\n"), 0o600); err != nil {
			issue168HelperErr = err
			return
		}
		if err := os.WriteFile(filepath.Join(srcDir, "main.go"), []byte(issue168GitHelperSource), 0o600); err != nil {
			issue168HelperErr = err
			return
		}
		bin := filepath.Join(dir, "issue168-git-fixture")
		if runtime.GOOS == "windows" {
			bin += ".exe"
		}
		goBin := "go"
		if _, err := exec.LookPath(goBin); err != nil {
			goBin = filepath.Join(runtime.GOROOT(), "bin", "go")
			if runtime.GOOS == "windows" {
				goBin += ".exe"
			}
		}
		cmd := exec.Command(goBin, "build", "-o", bin, ".")
		cmd.Dir = srcDir
		cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=", "GOPROXY=off", "GO111MODULE=on")
		out, err := cmd.CombinedOutput()
		if err != nil {
			issue168HelperErr = fmt.Errorf("build git fixture: %w: %s", err, out)
			return
		}
		issue168HelperBin = bin
	})
	require.NoError(t, issue168HelperErr)
	require.NotEmpty(t, issue168HelperBin)
	return issue168HelperBin
}

func issue168GitFixture(t *testing.T, helperBinary, firstError string, alwaysFail bool) (bin, trace string) {
	t.Helper()
	root := t.TempDir()
	name := "issue168-git-fixture"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	bin = filepath.Join(root, name)
	trace = filepath.Join(root, "trace")
	if err := os.Link(helperBinary, bin); err != nil {
		issue168CopyFile(t, helperBinary, bin)
	}
	mode := "once"
	if alwaysFail {
		mode = "always-fail"
	}
	require.NoError(t, os.WriteFile(filepath.Join(root, "config"), []byte(firstError+"\n"+mode+"\n"), 0o600))
	return bin, trace
}

func issue168ScriptedGitFixture(t *testing.T, helperBinary string, scriptLines ...string) (bin, trace string) {
	t.Helper()
	root := t.TempDir()
	name := "issue168-git-fixture"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	bin = filepath.Join(root, name)
	trace = filepath.Join(root, "trace")
	if err := os.Link(helperBinary, bin); err != nil {
		issue168CopyFile(t, helperBinary, bin)
	}
	config := "\nscript\n" + strings.Join(scriptLines, "\n") + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(root, "config"), []byte(config), 0o600))
	return bin, trace
}

func issue168CopyFile(t *testing.T, src, dst string) {
	t.Helper()
	in, err := os.Open(src)
	require.NoError(t, err)
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o700)
	require.NoError(t, err)
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	require.NoError(t, copyErr)
	require.NoError(t, closeErr)
}
