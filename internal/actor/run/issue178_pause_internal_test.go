package run

import (
	"context"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/mergeapi"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/protocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	issue178Run     = "run-issue178"
	issue178Worker  = "worker.build"
	issue178Merge   = "merge.publish"
	issue178Repo    = "https://example.com/issue178.git"
	issue178Target  = "release/issue178"
	issue178Timeout = "remote candidate read timed out"
)

func TestIssue178PauseAdversarial(t *testing.T) {
	// Probe 1: observe the initial commit during merge cancellation; interleave reminders with Git callbacks.
	// Probe 2: N/A (these pause paths add no shared key space or quota; each fixture owns one run).
	// Probe 3: decode persisted state, restart the actor, and count Git dispatches and wakes.
	// Probe 4: a failed remote read triggers retry; late success and failure must leave state intact.
	// Probe 5: drive production actor methods across the JSON actor state boundary.
	t.Parallel()
	for _, state := range []protocol.MergeTrackState{protocol.MergeTrackEnqueuing, protocol.MergeTrackEnqueued} {
		t.Run("immediate_merge/"+string(state), func(t *testing.T) {
			t.Parallel()
			issue178PauseMerge(t, state)
		})
	}
	for _, mode := range []struct {
		name      string
		immediate bool
	}{{"immediate", true}, {"cooperative", false}} {
		t.Run(mode.name+"_git_in_flight", func(t *testing.T) {
			t.Parallel()
			issue178PauseGit(t, mode.immediate, false)
		})
		t.Run(mode.name+"_git_retry", func(t *testing.T) {
			t.Parallel()
			issue178PauseGit(t, mode.immediate, true)
		})
	}
	t.Run("immediate_git_retry_at_return", issue178PauseGitAtReturn)
	t.Run("immediate_git_retry_error", issue178PauseGitRetryError)
}

type issue178MergeCancelCall struct {
	repo, target string
	request      mergeapi.CancelByRunReq
}

type issue178MergeController struct {
	stopProbeMergeController
	store  *probeStateManager
	atCall persistedRunState
	calls  []issue178MergeCancelCall
}

func (c *issue178MergeController) CancelByRun(ctx context.Context, repo, target string, req *mergeapi.CancelByRunReq) (*mergeapi.CancelByRunResp, error) {
	c.calls = append(c.calls, issue178MergeCancelCall{repo: repo, target: target, request: *req})
	return &mergeapi.CancelByRunResp{}, c.store.Get(ctx, runStateKey, &c.atCall)
}

func issue178PauseMerge(t *testing.T, state protocol.MergeTrackState) {
	t.Helper()
	st := substrateState(issue178Run)
	st.Nodes[issue178Worker] = &nodeStateRecord{CanonicalAddress: issue178Worker, Kind: "worker", Status: StatusSucceeded, CurrentEpoch: 1}
	merge := &nodeStateRecord{
		CanonicalAddress: issue178Merge, Kind: "merge", Status: StatusRunning,
		CurrentEpoch: 1, MergeEpoch: 1, RepoURL: issue178Repo, TargetBranch: issue178Target,
	}
	setMergeCandidateState(merge, issue178Worker, MergeCandidateTrack{SourceEpoch: 1, RequestID: "candidate-1", State: state})
	st.Nodes[issue178Merge] = merge
	store := newProbeStateManager()
	store.seed(t, runStateKey, st)
	ctrl := &issue178MergeController{store: store}
	a := newProbeRunActor(t, issue178Run, store, RunOptions{MergeController: ctrl})

	resp, err := a.PauseRun(t.Context(), &PauseRunReq{Immediate: true})
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.Len(t, ctrl.calls, 1)
	call := ctrl.calls[0]
	require.Equal(t, issue178Repo, call.repo)
	require.Equal(t, issue178Target, call.target)
	require.Equal(t, issue178Run, call.request.RunID)
	require.Equal(t, issue178Merge, call.request.MergeNodeAddr)
	if ctrl.atCall.Status == RunStatusPausing {
		// The tail of PauseRun can repair the response after cancellation, masking this commit.
		require.True(t, ctrl.atCall.ForcePause)
		require.Equal(t, StatusSucceeded, ctrl.atCall.Nodes[issue178Worker].Status)
		require.Equal(t, state, ctrl.atCall.Nodes[issue178Merge].MergeCandidates[issue178Worker].State)
		t.Skip("PENDING_IMPL: immediate pause with only merge candidates commits PAUSED before cancellation")
	}
	assert.Equal(t, RunStatusPaused, ctrl.atCall.Status)
	assert.Equal(t, RunStatusPaused, resp.Status)
	assert.Equal(t, RunStatusPaused, probeLoadState(t, store).Status)
}

// The task is terminal, but the DAG projects its node as RUNNING until Git promotion.
type issue178CompletedTaskClient struct{ NibTaskClient }

func (issue178CompletedTaskClient) GetTask(context.Context, string, uint64) (*task.GetTaskResp, error) {
	return &task.GetTaskResp{Found: true, Status: model.TaskStatusSucceeded}, nil
}

func (issue178CompletedTaskClient) PauseTask(context.Context, task.PauseTaskReq) (*task.PauseTaskResp, error) {
	return &task.PauseTaskResp{Status: model.TaskStatusSucceeded}, nil
}

func (issue178CompletedTaskClient) CancelTask(context.Context, task.CancelTaskReq) (*task.CancelTaskResp, error) {
	return &task.CancelTaskResp{Accepted: true, Status: model.TaskStatusSucceeded}, nil
}

func issue178PauseGit(t *testing.T, immediate, retry bool) {
	t.Helper()
	now := time.Unix(1700000000, 0).UTC()
	clock := func() time.Time { return now }
	a, store, dispatcher, relay, result := issue178SetupGit(t, retry, clock)
	before := probeLoadState(t, store)
	require.Equal(t, RunStatusRunning, before.Status)
	require.Equal(t, result.Token, before.Nodes[issue178Worker].PendingGitOp.Token)
	dispatches := len(dispatcher.git)

	resp, err := a.PauseRun(t.Context(), &PauseRunReq{Immediate: immediate})
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.Empty(t, resp.ErrorCode, resp.ErrorMessage)
	require.True(t, resp.Paused)

	// Restart against the same JSON state so the fence cannot rely on an in-memory pause flag.
	restarted := newProbeRunActor(t, issue178Run, store, RunOptions{
		Clock: clock, Hooks: substrateHooks{}, NibClient: issue178CompletedTaskClient{}, TaskDispatcher: dispatcher, RelayPublisher: relay,
	})
	restarted.cachedArchive = a.cachedArchive
	first := issue178Reminder(t, restarted, store)
	last := first
	for range 5 {
		last = issue178Reminder(t, restarted, store)
	}
	wakes := relay.wakeReasons()

	late, err := restarted.OnGitTaskResult(t.Context(), &result)
	require.NoError(t, err)
	require.NotNil(t, late)
	after := probeLoadState(t, store)
	if last.Status == RunStatusPausing || late.Accepted {
		if last.Status == RunStatusPausing {
			require.True(t, retry, "the completed worker's Git promotion is the only blocker")
			require.GreaterOrEqual(t, last.Revision, first.Revision+5, "PAUSING reminders keep rewriting the run")
		}
		if late.Accepted {
			require.False(t, late.IgnoredStale)
			require.Greater(t, after.Revision, last.Revision)
			if retry {
				require.Equal(t, result.ResolvedSHA, after.Nodes[issue178Worker].CommitSHA)
			} else {
				require.Equal(t, RunStatusPaused, last.Status)
				require.Equal(t, RunStatusFailed, after.Status, "late Git error overwrote PAUSED")
			}
		}
		t.Skip("PENDING_IMPL: pause settles with bounded revision and fences the outstanding Git result across restart")
	}
	require.Equal(t, RunStatusPaused, last.Status)
	assert.Equal(t, RunStatusPaused, first.Status, "pause must settle by the first reminder")
	assert.Equal(t, first.Revision, last.Revision, "settled reminders must not rewrite the run")
	assert.False(t, late.Accepted)
	assert.True(t, late.IgnoredStale)
	assert.Equal(t, RunStatusPaused, late.RunStatus)
	assert.Equal(t, last, after, "a stale callback must not mutate persisted state")
	assert.Equal(t, wakes, relay.wakeReasons(), "a stale callback must not wake reconciliation")

	now = now.Add(GitOpInFlightGrace + time.Second)
	assert.Equal(t, after, issue178Reminder(t, restarted, store), "lease expiry must not rearm Git on a paused run")
	replay, err := restarted.OnGitTaskResult(t.Context(), &result)
	require.NoError(t, err)
	require.NotNil(t, replay)
	assert.False(t, replay.Accepted)
	assert.True(t, replay.IgnoredStale)
	assert.Equal(t, after, probeLoadState(t, store), "a repeated callback must also be inert")
	assert.Equal(t, wakes, relay.wakeReasons())
	assert.Len(t, dispatcher.git, dispatches, "a paused run must not redispatch Git work")
}

func issue178PauseGitAtReturn(t *testing.T) {
	t.Parallel()
	a, store, _, relay, result := issue178SetupGit(t, true, issue178FixedClock)
	resp, paused := issue178PauseBeforeReminder(t, a, store, result)
	wakes := relay.wakeReasons()

	// The dispatched result can arrive immediately after the pause RPC returns.
	late, err := a.OnGitTaskResult(t.Context(), &result)
	require.NoError(t, err)
	require.NotNil(t, late)
	after := probeLoadState(t, store)
	if resp.Status == RunStatusPausing || late.Accepted {
		if late.Accepted {
			require.False(t, late.IgnoredStale)
			require.Greater(t, after.Revision, paused.Revision)
			require.Equal(t, result.ResolvedSHA, after.Nodes[issue178Worker].CommitSHA)
			require.Equal(t, append(wakes, "git_task_done"), relay.wakeReasons())
		}
		t.Skip("PENDING_IMPL: immediate pause parks the run and fences the replacement result before any reminder")
	}
	assert.Equal(t, RunStatusPaused, resp.Status)
	issue178AssertFencedGit(t, late, paused, after, wakes, relay)
}

func issue178PauseGitRetryError(t *testing.T) {
	t.Parallel()
	a, store, dispatcher, relay, result := issue178SetupGit(t, true, issue178FixedClock)
	result.ResolvedSHA = ""
	result.ErrorMessage = issue178Timeout
	resp, paused := issue178PauseBeforeReminder(t, a, store, result)
	wakes := relay.wakeReasons()
	require.Len(t, dispatcher.git, 1, "only the replacement read has been dispatched")

	late, err := a.OnGitTaskResult(t.Context(), &result)
	require.NoError(t, err)
	require.NotNil(t, late)
	after := probeLoadState(t, store)
	if late.Accepted {
		require.False(t, late.IgnoredStale)
		require.Equal(t, paused.Status, late.RunStatus)
		require.Greater(t, after.Revision, paused.Revision)
		require.Nil(t, after.Nodes[issue178Worker].PendingGitOp)
		require.True(t, after.Nodes[issue178Worker].WorkPromotionPending)
		require.Equal(t, append(wakes, "work_promotion_retry"), relay.wakeReasons())
		t.Skip("PENDING_IMPL: a replacement read timing out after pause must not queue another retry")
	}
	assert.Equal(t, RunStatusPaused, resp.Status)
	issue178AssertFencedGit(t, late, paused, after, wakes, relay)
	assert.Equal(t, RunStatusPaused, issue178Reminder(t, a, store).Status)
	assert.Len(t, dispatcher.git, 1, "the reminder must not dispatch another candidate read")
}

func issue178FixedClock() time.Time { return time.Unix(1700000000, 0).UTC() }

func issue178PauseBeforeReminder(t *testing.T, a *RunActor, store *probeStateManager, result GitTaskResultReq) (*PauseRunResp, persistedRunState) {
	t.Helper()
	before := probeLoadState(t, store)
	require.Equal(t, RunStatusRunning, before.Status)
	pending := before.Nodes[issue178Worker].PendingGitOp
	require.NotNil(t, pending)
	require.Equal(t, GitOpResolveWorkCandidate, pending.Kind)
	require.Equal(t, pending.Kind, result.Kind)
	require.Equal(t, pending.Ref, result.Ref)
	require.Equal(t, pending.Token, result.Token)

	resp, err := a.PauseRun(t.Context(), &PauseRunReq{Immediate: true})
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.Empty(t, resp.ErrorCode, resp.ErrorMessage)
	require.True(t, resp.Paused)
	paused := probeLoadState(t, store)
	require.Equal(t, paused.Status, resp.Status)
	require.Equal(t, paused.Revision, resp.Revision)
	return resp, paused
}

func issue178AssertFencedGit(t *testing.T, late *GitTaskResultResp, paused, after persistedRunState, wakes []string, relay *probeRelayPublisher) {
	t.Helper()
	assert.Equal(t, RunStatusPaused, paused.Status)
	assert.False(t, late.Accepted)
	assert.True(t, late.IgnoredStale)
	assert.Equal(t, RunStatusPaused, late.RunStatus)
	assert.Equal(t, paused.Revision, after.Revision)
	assert.Equal(t, paused, after, "a stale callback must not mutate persisted state")
	assert.Equal(t, wakes, relay.wakeReasons(), "a stale callback must not wake reconciliation")
}

func issue178SetupGit(t *testing.T, retry bool, clock func() time.Time) (*RunActor, *probeStateManager, *probeDispatcher, *probeRelayPublisher, GitTaskResultReq) {
	t.Helper()
	st := substrateState(issue178Run)
	st.SeedsApplied = true
	worker := &nodeStateRecord{
		Address: issue178Worker, CanonicalAddress: issue178Worker, Kind: "worker",
		Status: StatusPending, CurrentEpoch: 1, RepoURL: issue178Repo,
	}
	st.Nodes[issue178Worker] = worker
	store := newProbeStateManager()
	dispatcher, relay := &probeDispatcher{}, &probeRelayPublisher{}
	a := newProbeRunActor(t, issue178Run, store, RunOptions{
		Clock: clock, Hooks: substrateHooks{}, NibClient: issue178CompletedTaskClient{}, TaskDispatcher: dispatcher, RelayPublisher: relay,
	})
	a.cachedArchive = &plan.LoadedArchive{Plan: substratePlan(t, substrateWorkerNode(issue178Worker))}
	if retry {
		worker.Status = StatusRunning
		worker.WorkPromotionPending = true
		worker.CandidateBranch = "sofa/candidate/issue178/g1-a1"
		worker.TaskID = nibTaskID(issue178Run, issue178Worker, NibTaskRoleWorker, 1)
		worker.Generation, worker.TerminalAdoptedGen = 1, 1
		worker.PendingGitOp = &PendingGitOpRecord{
			Kind: GitOpResolveWorkCandidate, Token: "candidate-first-attempt", NodeEpoch: 1,
			RepoURL: issue178Repo, Ref: worker.CandidateBranch, StartedAt: clock(),
		}
		store.seed(t, runStateKey, st)
		return a, store, dispatcher, relay, issue178RetryGit(t, a, store, dispatcher, relay)
	}

	worker.BaseSHA = substrateTestSHA
	worker.BaseAnchorRef = "sofa/base/issue178"
	worker.BaseAnchorSHA = substrateTestSHA
	worker.PendingGitOp = &PendingGitOpRecord{
		Kind: GitOpPublishAnchor, Token: "anchor-in-flight", NodeEpoch: 1, RepoURL: issue178Repo,
		Ref: worker.BaseAnchorRef, BaseSHA: worker.BaseAnchorSHA, StartedAt: clock(),
	}
	store.seed(t, runStateKey, st)
	return a, store, dispatcher, relay, GitTaskResultReq{
		RunID: issue178Run, NodeAddr: issue178Worker, Kind: GitOpPublishAnchor, Token: worker.PendingGitOp.Token,
		Ref: worker.BaseAnchorRef, BaseSHA: worker.BaseAnchorSHA, ErrorMessage: "remote unavailable",
	}
}

func issue178RetryGit(t *testing.T, a *RunActor, store *probeStateManager, dispatcher *probeDispatcher, relay *probeRelayPublisher) GitTaskResultReq {
	t.Helper()
	initial := probeLoadState(t, store).Nodes[issue178Worker].PendingGitOp
	require.NotNil(t, initial)
	req := GitTaskResultReq{
		RunID: issue178Run, NodeAddr: issue178Worker, Kind: initial.Kind, Token: initial.Token,
		Ref: initial.Ref, ErrorMessage: issue178Timeout,
	}
	failed, err := a.OnGitTaskResult(t.Context(), &req)
	require.NoError(t, err)
	require.True(t, failed.Accepted)
	require.Equal(t, RunStatusRunning, failed.RunStatus)
	require.Equal(t, []string{"work_promotion_retry"}, relay.wakeReasons())
	st := probeLoadState(t, store)
	require.Nil(t, st.Nodes[issue178Worker].PendingGitOp)
	require.True(t, st.Nodes[issue178Worker].WorkPromotionPending)

	// Issue the retry in a single planner pass to avoid unrelated active DAG convergence during
	// setup. All turns after PauseRun use the public reminder path.
	a.mu.Lock()
	planned, failure, err := a.planReconcilePassLocked(t.Context(), &st, a.cachedArchive, reconcileTotals{})
	require.NoError(t, err)
	require.Nil(t, failure)
	a.dispatchGitTasks(t.Context(), planned.gitTasks)
	require.Len(t, dispatcher.git, 1, "a failed candidate read must dispatch a replacement")
	replacement := dispatcher.git[0]
	require.Equal(t, initial.Kind, replacement.Kind)
	require.Equal(t, initial.Ref, replacement.Ref)
	require.NotEqual(t, initial.Token, replacement.Token)
	return GitTaskResultReq{
		RunID: replacement.RunID, NodeAddr: replacement.NodeAddr, Kind: replacement.Kind,
		Token: replacement.Token, Ref: replacement.Ref, ResolvedSHA: substrateTestSHA,
	}
}

func issue178Reminder(t *testing.T, a *RunActor, store *probeStateManager) persistedRunState {
	t.Helper()
	resp, err := a.Reconcile(t.Context(), &ReconcileReq{Reason: "reminder"})
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.Empty(t, resp.ErrorCode, resp.ErrorMessage)
	return probeLoadState(t, store)
}
