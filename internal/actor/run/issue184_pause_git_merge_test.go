package run

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	genmerge "github.com/lonegunmanb/sofa/internal/actor/gen/merge"
	"github.com/lonegunmanb/sofa/internal/actor/mergeapi"
	"github.com/lonegunmanb/sofa/internal/git"
	gitx "github.com/lonegunmanb/sofa/internal/git/substrate"
	"github.com/lonegunmanb/sofa/internal/plan"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/relay"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/protocol"
	"github.com/stretchr/testify/require"
)

const (
	issue184Run    = "run-issue184"
	issue184Live   = "worker.active"
	issue184Git    = "worker.anchor"
	issue184Source = "worker.source"
	issue184Merge  = "merge.publish"
	issue184Target = "release/issue184"

	issue184Module           = "module.sub"
	issue184ModuleSource     = "module.sub.worker.source"
	issue184ModuleMerge      = "module.sub.merge.publish"
	issue184ModuleDownstream = "module.sub.worker.downstream"
)

func TestIssue184PauseGitMergeAdversarial(t *testing.T) {
	// Probe 1: queue resume while Git completion, merge completion and node hand-in contend for the last pause blocker.
	// Probe 2: reuse node addresses and refs across epochs and Git tokens.
	// Probe 3: reload the JSON state across actor replacement and count dispatches and wakes.
	// Probe 4: cancel a merge ticket and replay superseded and duplicate callbacks.
	// Probe 5: use production actor entrypoints and the relay's serialized callback and ack route.
	t.Parallel()
	t.Run("git_only_cooperative", func(t *testing.T) { issue184PauseGitOnly(t, false) })
	t.Run("git_only_immediate", func(t *testing.T) { issue184PauseGitOnly(t, true) })
	t.Run("merge_settles_before_hand_in", func(t *testing.T) { issue184QueuedResume(t, false) })
	t.Run("merge_settles_after_hand_in", func(t *testing.T) { issue184QueuedResume(t, true) })
	t.Run("git_callback_at_resume_commit", issue184GitAtResumeCommit)
	t.Run("stale_git_does_not_consume_fresh_anchor", issue184GitPreservesFreshAnchor)
	t.Run("immediate_cancels_merge_ticket", issue184ImmediateCancelsMerge)
	t.Run("queued_resume_deduplicates_merge_rework", issue184QueuedResumeMergeRework)
	t.Run("orphaned_enqueue_before_delivery", func(t *testing.T) { issue184OrphanEnqueueRecovery(t, false) })
	t.Run("orphaned_enqueue_after_acceptance", func(t *testing.T) { issue184OrphanEnqueueRecovery(t, true) })
	t.Run("module_orphaned_enqueue_before_delivery", func(t *testing.T) { issue184ModuleOrphanEnqueueRecovery(t, false) })
	t.Run("module_orphaned_enqueue_after_acceptance_lost_reply", func(t *testing.T) { issue184ModuleOrphanEnqueueRecovery(t, true) })
	t.Run("forced_pause_keeps_rework_dedup", issue184ForcedPauseReworkReplay)
	t.Run("after_step_revokes_sibling_git_anchor", issue184AfterStepRevokesGitAnchor)
}

type issue184TaskClient struct {
	NibTaskClient
	resumes  int
	onResume func(context.Context)
}

func (*issue184TaskClient) SubmitTask(_ context.Context, spec model.TaskSpec, _ nibclient.SubmitTaskOptions) (*task.SubmitTaskResp, error) {
	return &task.SubmitTaskResp{Accepted: true, TaskID: spec.TaskID, Generation: spec.Generation, Status: model.TaskStatusRunning}, nil
}

func (*issue184TaskClient) PauseTask(context.Context, task.PauseTaskReq) (*task.PauseTaskResp, error) {
	return &task.PauseTaskResp{Accepted: true, Status: model.TaskStatusPausing}, nil
}

func (c *issue184TaskClient) ResumeTask(ctx context.Context, _ task.ResumeTaskReq) (*task.ResumeTaskResp, error) {
	c.resumes++
	if c.onResume != nil {
		c.onResume(ctx)
	}
	return &task.ResumeTaskResp{Accepted: true, Status: model.TaskStatusRunning}, nil
}

func (*issue184TaskClient) GetTask(context.Context, string, uint64) (*task.GetTaskResp, error) {
	return &task.GetTaskResp{Found: true, Status: model.TaskStatusRunning}, nil
}

type issue184Fixture struct {
	store      *probeStateManager
	dispatcher *probeDispatcher
	relay      *issue184Relay
	client     *issue184TaskClient
	archive    *plan.LoadedArchive
	git        GitTaskResultReq
	merge      mergeapi.MergeCandidateNotification
	hooks      RunHooks
}

func newIssue184Fixture(t *testing.T, withLive, withMerge bool) *issue184Fixture {
	t.Helper()
	f := &issue184Fixture{store: newProbeStateManager(), dispatcher: &probeDispatcher{}, relay: &issue184Relay{}, client: &issue184TaskClient{}}
	st := substrateState(issue184Run)
	st.SeedsApplied = true
	anchorRef := gitx.BaseBranchName(runBranchNamespaces, issue184Run, issue184Git)
	st.Nodes[issue184Git] = &nodeStateRecord{Address: issue184Git, CanonicalAddress: issue184Git,
		Kind: "worker", Status: StatusPending, CurrentEpoch: 2, Generation: 2, RepoURL: issue178Repo,
		BaseSHA: substrateTestSHA, BaseAnchorRef: anchorRef, BaseAnchorSHA: substrateTestSHA,
		PendingGitOp: &PendingGitOpRecord{Kind: GitOpPublishAnchor, Token: "issue184-pause-old-anchor", NodeEpoch: 2,
			RepoURL: issue178Repo, Ref: anchorRef, BaseSHA: substrateTestSHA, StartedAt: issue178FixedClock()},
	}
	f.git = GitTaskResultReq{RunID: issue184Run, NodeAddr: issue184Git, Kind: GitOpPublishAnchor,
		Token: st.Nodes[issue184Git].PendingGitOp.Token, Ref: anchorRef, BaseSHA: substrateTestSHA}
	nodes := []plan.NodeSpec{substrateWorkerNode(issue184Git)}
	if withLive {
		st.Nodes[issue184Live] = &nodeStateRecord{Address: issue184Live, CanonicalAddress: issue184Live,
			Kind: "worker", Status: StatusRunning, CurrentEpoch: 1, Generation: 1,
			TaskID: nibTaskID(issue184Run, issue184Live, NibTaskRoleWorker, 1)}
		nodes = append(nodes, substrateWorkerNode(issue184Live))
	}
	if withMerge {
		st.Nodes[issue184Source] = &nodeStateRecord{Address: issue184Source, CanonicalAddress: issue184Source,
			Kind: "worker", Status: StatusSucceeded, CurrentEpoch: 2, Generation: 2, CommitSHA: substrateTestSHA}
		m := &nodeStateRecord{Address: issue184Merge, CanonicalAddress: issue184Merge, Kind: "merge", Status: StatusRunning,
			CurrentEpoch: 2, MergeEpoch: 2, RepoURL: issue178Repo, TargetBranch: issue184Target,
			SourcesKnown: true, ExpectedSources: []string{issue184Source}}
		setMergeCandidateState(m, issue184Source, MergeCandidateTrack{SourceEpoch: 2, RequestID: "issue184-current", State: protocol.MergeTrackEnqueued})
		st.Nodes[issue184Merge] = m
		nodes = append(nodes, substrateWorkerNode(issue184Source), plan.NodeSpec{Address: issue184Merge, Kind: "merge", Dependencies: []string{issue184Source}})
		f.merge = mergeapi.MergeCandidateNotification{RunID: issue184Run, RequestID: "issue184-current",
			MergeNodeAddr: issue184Merge, MergeEpoch: 2, SourceNodeAddr: issue184Source, SourceEpoch: 2,
			Result: runner.MergeCandidateResult{Status: runner.MergeStatusSucceeded, TargetBranch: issue184Target,
				LatestTargetSHA: substrateTestSHA}, OccurredAt: issue178FixedClock()}
	}
	f.store.seed(t, runStateKey, st)
	f.archive = &plan.LoadedArchive{Plan: substratePlan(t, nodes...)}
	return f
}

func (f *issue184Fixture) actor(t *testing.T) *RunActor {
	t.Helper()
	a := newProbeRunActor(t, issue184Run, f.store, RunOptions{Clock: issue178FixedClock, Hooks: f.effectiveHooks(),
		NibClient: f.client, TaskDispatcher: f.dispatcher, RelayPublisher: f.relay})
	a.cachedArchive = f.archive
	return a
}

func issue184PauseGitOnly(t *testing.T, immediate bool) {
	f := newIssue184Fixture(t, false, false)
	a := f.actor(t)
	require.NotNil(t, probeLoadState(t, f.store).Nodes[issue184Git].PendingGitOp)
	paused, err := a.PauseRun(t.Context(), &PauseRunReq{Immediate: immediate})
	require.NoError(t, err)
	require.Equal(t, RunStatusPaused, paused.Status)
	before := probeLoadState(t, f.store)
	require.Nil(t, before.Nodes[issue184Git].PendingGitOp)
	issue184GitStale(t, f.actor(t), f, before)
	require.Empty(t, f.dispatcher.git)
}

func issue184GitStale(t *testing.T, a *RunActor, f *issue184Fixture, before persistedRunState) {
	t.Helper()
	wakes := f.relay.wakeReasons()
	resp, err := a.OnGitTaskResult(t.Context(), &f.git)
	require.NoError(t, err)
	require.True(t, resp.IgnoredStale)
	require.False(t, resp.Accepted)
	require.Equal(t, before, probeLoadState(t, f.store))
	require.Equal(t, wakes, f.relay.wakeReasons())
}

func issue184QueuedResume(t *testing.T, handInFirst bool) {
	f := newIssue184Fixture(t, true, true)
	f.hooks = issue184MergeSourcesHooks{}
	a := f.actor(t)
	grace := 30
	paused, err := a.PauseRun(t.Context(), &PauseRunReq{GraceSeconds: &grace})
	require.NoError(t, err)
	require.Equal(t, RunStatusPausing, paused.Status)
	queued, err := a.ResumeRun(t.Context(), &ResumeRunReq{})
	require.NoError(t, err)
	require.True(t, queued.Queued)
	require.False(t, queued.Resumed)
	require.Zero(t, f.client.resumes)

	old := f.merge
	old.RequestID = "issue184-old"
	old.SourceEpoch--
	old.Result.Status = runner.MergeStatusReworkSource
	before := probeLoadState(t, f.store)
	stale, err := a.OnMergeCandidateResult(t.Context(), &old)
	require.NoError(t, err)
	require.True(t, stale.IgnoredStale)
	require.Equal(t, before, probeLoadState(t, f.store))

	wire := newIssue184Outbox(t, a, f.merge, old, old)
	if handInFirst {
		issue184HandIn(t, a)
		require.Equal(t, RunStatusPausing, probeLoadState(t, f.store).Status, "the merge ticket still owns work")
		gitResult, err := a.OnGitTaskResult(t.Context(), &f.git)
		require.NoError(t, err)
		require.True(t, gitResult.Accepted, "the still-owned Git token may settle during cooperative pause")
		require.Equal(t, RunStatusPausing, gitResult.RunStatus)
		require.Contains(t, f.relay.wakeReasons(), "git_task_done")
		issue184AssertMergeDeliveryBlocksPause(t, f, wire)
	}
	wire.deliverHead(t)
	require.Equal(t, protocol.AckAccepted, wire.acks[0].Verdict)
	if !handInFirst {
		issue184HandIn(t, a)
		parked := probeLoadState(t, f.store)
		require.Equal(t, RunStatusPaused, parked.Status)
		wakes := f.relay.wakeReasons()
		wire.deliverHead(t)
		require.Equal(t, protocol.AckStaleOrDeleted, wire.acks[1].Verdict)
		require.Equal(t, parked, probeLoadState(t, f.store))
		require.Equal(t, wakes, f.relay.wakeReasons(), "stale acknowledgement must preserve the already published wake")
	}
	require.Empty(t, f.dispatcher.git, "no new Git work may dispatch while pausing or paused")
	require.True(t, probeLoadState(t, f.store).ResumeQueued)
	require.Contains(t, f.relay.wakeReasons(), "merge_candidate_result")
	// Simulate eviction after the acknowledgements and deliver the actual wake on
	// the replacement actor, without a manual Reconcile or fallback reminder.
	wire.run = f.actor(t)
	wake := f.relay.envelopes[len(f.relay.envelopes)-1]
	if handInFirst {
		require.Equal(t, "merge_candidate_result", wake.Reason)
	} else {
		require.Equal(t, "node_event:PAUSED", wake.Reason)
	}
	_, err = wire.bus.HandleWake(t.Context(), wake)
	require.NoError(t, err)
	require.NoError(t, wire.reconcileErr)
	require.Equal(t, 1, wire.reconciles)
	resumed := probeLoadState(t, f.store)
	require.Equal(t, RunStatusRunning, resumed.Status)
	require.Equal(t, f.merge.MergeEpoch, resumed.Nodes[issue184Merge].MergeEpoch)
	require.Equal(t, f.merge.SourceEpoch, resumed.Nodes[issue184Source].CurrentEpoch)
	require.False(t, resumed.ResumeQueued)
	require.False(t, resumed.ManualPaused)
	require.Equal(t, 1, f.client.resumes)
	issue184GitStale(t, wire.run, f, resumed)
	oldMergeEpoch := f.merge
	oldMergeEpoch.MergeEpoch-- // Current source epoch, superseded merge host.
	oldMergeEpoch.Result.TargetBranch = "release/superseded"
	staleMerge, err := wire.run.OnMergeCandidateResult(t.Context(), &oldMergeEpoch)
	require.NoError(t, err)
	require.True(t, staleMerge.IgnoredStale)
	require.Equal(t, resumed, probeLoadState(t, f.store), "a stale merge host may not overwrite the current branch")
	for len(wire.load(t).Outbox) != 0 {
		wire.deliverHead(t)
		require.Equal(t, protocol.AckStaleOrDeleted, wire.acks[len(wire.acks)-1].Verdict)
	}
	require.Len(t, wire.acks, 3)
	require.Equal(t, resumed, probeLoadState(t, f.store), "old rework may ack but may not advance the source or rewrite the tip")
	require.Equal(t, 1, f.client.resumes)
}

// Sender state has a durable head but RunActor still owns the ticket. Even a
// reconcile on a replacement actor cannot settle pause before the relay intake.
func issue184AssertMergeDeliveryBlocksPause(t *testing.T, f *issue184Fixture, wire *issue184Outbox) {
	t.Helper()
	delivery := wire.load(t).Outbox
	require.NotEmpty(t, delivery)
	require.Equal(t, f.merge.RequestID, delivery[0].CorrelationID)
	wire.run = f.actor(t)
	blocked := issue178Reminder(t, wire.run, f.store)
	require.Equal(t, StatusPaused, blocked.Nodes[issue184Live].Status)
	require.Equal(t, RunStatusPausing, blocked.Status)
	require.True(t, blocked.ResumeQueued)
	track := blocked.Nodes[issue184Merge].MergeCandidates[issue184Source]
	require.Equal(t, protocol.MergeTrackEnqueued, track.State)
	require.Equal(t, f.merge.RequestID, track.RequestID)
	require.Zero(t, f.client.resumes)
	require.Equal(t, delivery, wire.load(t).Outbox)
	require.Empty(t, wire.acks)
}

func issue184GitPreservesFreshAnchor(t *testing.T) {
	f := newIssue184Fixture(t, false, false)
	a := f.actor(t)
	original := probeLoadState(t, f.store).Nodes[issue184Git]
	paused, err := a.PauseRun(t.Context(), &PauseRunReq{})
	require.NoError(t, err)
	require.Equal(t, RunStatusPaused, paused.Status)
	a = f.actor(t)
	resp, err := a.ResumeRun(t.Context(), &ResumeRunReq{})
	require.NoError(t, err)
	require.True(t, resp.Resumed)
	resumed := issue178Reminder(t, a, f.store)
	node := resumed.Nodes[issue184Git]
	require.Equal(t, original.CurrentEpoch, node.CurrentEpoch)
	require.Equal(t, original.Generation, node.Generation)
	op := node.PendingGitOp
	require.NotNil(t, op)
	require.NotEmpty(t, op.Token)
	require.NotEqual(t, f.git.Token, op.Token)
	require.Equal(t, f.git.Kind, op.Kind)
	require.Equal(t, f.git.Ref, op.Ref)
	require.False(t, node.BaseAnchorPublished)
	issue184GitStale(t, f.actor(t), f, resumed)
	fresh := f.git
	fresh.Token = op.Token
	result, err := f.actor(t).OnGitTaskResult(t.Context(), &fresh)
	require.NoError(t, err)
	require.True(t, result.Accepted)
	require.False(t, result.IgnoredStale)
	settled := probeLoadState(t, f.store).Nodes[issue184Git]
	require.Nil(t, settled.PendingGitOp)
	require.True(t, settled.BaseAnchorPublished)
}

type issue184Relay struct {
	probeRelayPublisher
	envelopes []protocol.WakeEnvelope
}

func (p *issue184Relay) PublishWake(ctx context.Context, env protocol.WakeEnvelope) error {
	p.envelopes = append(p.envelopes, env)
	return p.probeRelayPublisher.PublishWake(ctx, env)
}

type issue184Outbox struct {
	run          *RunActor
	merge        *genmerge.MergeActor
	store        *probeStateManager
	bus          *relay.RelayBus
	acks         []protocol.AckOutboxReq
	reconciles   int
	reconcileErr error
}

func newIssue184Outbox(t *testing.T, a *RunActor, notices ...mergeapi.MergeCandidateNotification) *issue184Outbox {
	t.Helper()
	w := &issue184Outbox{run: a, store: newProbeStateManager(), merge: genmerge.NewMergeActor(genmerge.Options{
		Clock: issue178FixedClock, RelayPublisher: &probeRelayPublisher{},
	})}
	w.merge.SetID("issue184-sender")
	w.merge.SetStateManager(w.store)
	outbox := make([]protocol.OutboxEnvelope, 0, len(notices))
	for i, notice := range notices {
		payload, err := json.Marshal(notice)
		require.NoError(t, err)
		outbox = append(outbox, protocol.OutboxEnvelope{
			MessageID: fmt.Sprintf("MergeActor|issue184-sender|%d", i+1), CreatedAt: issue178FixedClock(),
			Boundary: protocol.BoundaryMergeToRun, SenderActorType: genmerge.ActorType, SenderActorID: w.merge.ID(),
			TargetActorType: RunActorType, TargetActorID: a.ID(), TargetMethod: "OnMergeCandidateResult",
			CorrelationID: notice.RequestID, Payload: payload,
		})
	}
	require.NoError(t, actorrt.SaveAtomic(t.Context(), w.store, genmerge.ActorType, w.merge.ID(), actorrt.PersistedEnvelope[genmerge.MergeCtrl, genmerge.MergeDomain]{
		Control: genmerge.MergeCtrl{DispatchPhase: "IDLE", InFlight: "none"}, Outbox: outbox, NextOutboxSeq: uint64(len(outbox)),
	}))
	var err error
	w.bus, err = relay.NewRelayBus(w)
	require.NoError(t, err)
	t.Cleanup(w.bus.Shutdown)
	return w
}

func (w *issue184Outbox) load(t *testing.T) actorrt.PersistedEnvelope[genmerge.MergeCtrl, genmerge.MergeDomain] {
	t.Helper()
	env, err := actorrt.LoadEnvelope[genmerge.MergeCtrl, genmerge.MergeDomain](t.Context(), w.store)
	require.NoError(t, err)
	return env
}

func (w *issue184Outbox) deliverHead(t *testing.T) {
	t.Helper()
	before := w.load(t).Outbox
	require.NotEmpty(t, before)
	ackCount := len(w.acks)
	retry, err := w.bus.DispatchOutbox(t.Context(), before[0])
	require.NoError(t, err)
	require.False(t, retry)
	require.Len(t, w.acks, ackCount+1)
	require.Equal(t, before[0].MessageID, w.acks[ackCount].MessageID)
	if len(before) == 1 {
		require.Empty(t, w.load(t).Outbox)
	} else {
		require.Equal(t, before[1:], w.load(t).Outbox, "ack must remove only the delivered head")
	}
}

func (w *issue184Outbox) InvokeActor(ctx context.Context, actorType, actorID, method string, payload []byte) ([]byte, error) {
	switch {
	case actorType == RunActorType && actorID == w.run.ID() && method == "OnMergeCandidateResult":
		var notice mergeapi.MergeCandidateNotification
		if err := json.Unmarshal(payload, &notice); err != nil {
			return nil, err
		}
		resp, err := w.run.OnMergeCandidateResult(ctx, &notice)
		if err != nil {
			return nil, err
		}
		return json.Marshal(resp)
	case actorType == genmerge.ActorType && actorID == w.merge.ID() && method == "AckOutbox":
		var req protocol.AckOutboxReq
		if err := json.Unmarshal(payload, &req); err != nil {
			return nil, err
		}
		w.acks = append(w.acks, req)
		resp, err := w.merge.AckOutbox(ctx, &req)
		if err != nil {
			return nil, err
		}
		return json.Marshal(resp)
	case actorType == RunActorType && actorID == w.run.ID() && method == "Reconcile":
		var req ReconcileReq
		if err := json.Unmarshal(payload, &req); err != nil {
			return nil, err
		}
		w.reconciles++
		resp, err := w.run.Reconcile(ctx, &req)
		w.reconcileErr = err // RelayBus does not propagate wake target errors.
		if err != nil {
			return nil, err
		}
		if resp.ErrorCode != "" {
			w.reconcileErr = fmt.Errorf("reconcile: %s: %s", resp.ErrorCode, resp.ErrorMessage)
		}
		return json.Marshal(resp)
	default:
		return nil, fmt.Errorf("unexpected actor call %s/%s/%s", actorType, actorID, method)
	}
}

func issue184HandIn(t *testing.T, a *RunActor) {
	t.Helper()
	resp, err := a.OnNodeEvent(t.Context(), &NodeEventNotification{RunID: issue184Run, NodeAddr: issue184Live,
		Epoch: 1, Status: StatusPaused, OccurredAt: issue178FixedClock()})
	require.NoError(t, err)
	require.True(t, resp.Accepted)
}

type issue184GitBarrier struct {
	git.GitAdapter
	entered chan struct{}
	release chan struct{}
}

func (g *issue184GitBarrier) AnchorBranchAtCommit(ctx context.Context, _, _, _, _ string, _ git.AuthConfig) error {
	close(g.entered)
	select {
	case <-g.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type issue184GitCallback struct {
	RunCallbackInvoker
	actor *RunActor
	done  chan issue184GitOutcome
}

type issue184GitOutcome struct {
	req  GitTaskResultReq
	resp *GitTaskResultResp
	err  error
}

func (c *issue184GitCallback) InvokeOnGitTaskResult(ctx context.Context, _ string, req *GitTaskResultReq) (*GitTaskResultResp, error) {
	resp, err := c.actor.OnGitTaskResult(ctx, req)
	c.done <- issue184GitOutcome{req: *req, resp: resp, err: err}
	return resp, err
}

func issue184GitAtResumeCommit(t *testing.T) {
	f := newIssue184Fixture(t, true, false)
	a := f.actor(t)
	captured := probeLoadState(t, f.store).Nodes[issue184Git]
	barrier := &issue184GitBarrier{entered: make(chan struct{}), release: make(chan struct{})}
	callback := &issue184GitCallback{actor: a, done: make(chan issue184GitOutcome, 1)}
	dispatcher := NewDefaultTaskDispatcher(TaskDispatcherOptions{GitAdapter: barrier, Callbacks: callback, Clock: issue178FixedClock})
	var once sync.Once
	release := func() { once.Do(func() { close(barrier.release) }) }
	t.Cleanup(func() {
		release()
		dispatcher.wg.Wait()
	})
	dispatcher.DispatchGitOp(t.Context(), GitTaskRequest{RunID: issue184Run, NodeAddr: issue184Git,
		Kind: f.git.Kind, Token: f.git.Token, Ref: f.git.Ref, BaseSHA: f.git.BaseSHA, RepoURL: issue178Repo})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	select {
	case <-barrier.entered:
	case <-ctx.Done():
		t.Fatal("dispatcher did not enter the Git adapter")
	}
	paused, err := a.PauseRun(t.Context(), &PauseRunReq{})
	require.NoError(t, err)
	require.Equal(t, RunStatusPausing, paused.Status)
	queued, err := a.ResumeRun(t.Context(), &ResumeRunReq{})
	require.NoError(t, err)
	require.True(t, queued.Queued)
	issue184HandIn(t, a)
	require.Equal(t, RunStatusPaused, probeLoadState(t, f.store).Status)
	handedIn := probeLoadState(t, f.store).Nodes[issue184Git]
	require.Equal(t, captured.CurrentEpoch, handedIn.CurrentEpoch)
	require.Equal(t, captured.Generation, handedIn.Generation)
	issue184GitAcrossResume(t, f, handedIn, callback, release)
}

func issue184GitAcrossResume(t *testing.T, f *issue184Fixture, handedIn *nodeStateRecord, callback *issue184GitCallback, release func()) {
	t.Helper()
	var before, after persistedRunState
	var outcome issue184GitOutcome
	f.client.onResume = func(ctx context.Context) {
		before = probeLoadState(t, f.store)
		release()
		select {
		case outcome = <-callback.done:
		case <-ctx.Done():
			t.Fatal("out-of-turn Git completion did not reach RunActor")
		}
		after = probeLoadState(t, f.store)
	}
	resumed := issue178Reminder(t, f.actor(t), f.store)
	require.Equal(t, RunStatusRunning, resumed.Status)
	require.Equal(t, 1, f.client.resumes)
	require.Equal(t, RunStatusRunning, before.Status, "the callback must enter after the resume commit and before re-planning Git")
	require.Equal(t, handedIn.CurrentEpoch, before.Nodes[issue184Git].CurrentEpoch)
	require.Equal(t, handedIn.Generation, before.Nodes[issue184Git].Generation)
	require.NoError(t, outcome.err)
	require.Empty(t, outcome.req.ErrorMessage)
	require.Equal(t, f.git.Token, outcome.req.Token)
	require.NotNil(t, outcome.resp)
	if outcome.resp.Accepted {
		require.NotNil(t, before.Nodes[issue184Git].PendingGitOp)
		require.Equal(t, f.git.Token, before.Nodes[issue184Git].PendingGitOp.Token)
		require.False(t, before.Nodes[issue184Git].BaseAnchorPublished)
		require.True(t, after.Nodes[issue184Git].BaseAnchorPublished, "reproduce the old token publishing into the resumed node")
	}
	require.True(t, outcome.resp.IgnoredStale)
	require.False(t, outcome.resp.Accepted)
	require.Equal(t, before, after)
}

func issue184ImmediateCancelsMerge(t *testing.T) {
	f := newIssue184Fixture(t, false, true)
	a := f.actor(t)
	ctrl := &issue178MergeController{store: f.store}
	a.opts.MergeController = ctrl
	paused, err := a.PauseRun(t.Context(), &PauseRunReq{Immediate: true})
	require.NoError(t, err)
	require.Equal(t, RunStatusPaused, paused.Status)
	require.Len(t, ctrl.calls, 1)
	require.Equal(t, issue184Target, ctrl.calls[0].target)
	require.Equal(t, issue184Merge, ctrl.calls[0].request.MergeNodeAddr)
	require.Equal(t, issue184Run, ctrl.calls[0].request.RunID)
	before := probeLoadState(t, f.store)
	require.Equal(t, RunStatusPaused, ctrl.atCall.Status)
	require.Empty(t, before.Nodes[issue184Merge].MergeCandidates)
	issue184GitStale(t, a, f, before)
	// The sender may still own a delivery for an older merge epoch or source
	// epoch. Test both separately to ensure either fence can reject a callback.
	for _, stale := range []mergeapi.MergeCandidateNotification{
		withIssue184MergeEpoch(f.merge, 1, 2), withIssue184MergeEpoch(f.merge, 2, 1),
	} {
		resp, err := a.OnMergeCandidateResult(t.Context(), &stale)
		require.NoError(t, err)
		require.True(t, resp.IgnoredStale)
		require.Equal(t, before, probeLoadState(t, f.store))
	}
}

func withIssue184MergeEpoch(notice mergeapi.MergeCandidateNotification, mergeEpoch, sourceEpoch uint64) mergeapi.MergeCandidateNotification {
	notice.MergeEpoch, notice.SourceEpoch = mergeEpoch, sourceEpoch
	return notice
}

func issue184QueuedResumeMergeRework(t *testing.T) {
	f := newIssue184Fixture(t, true, true)
	f.hooks = issue184MergeSourcesHooks{}
	a := f.actor(t)
	paused, err := a.PauseRun(t.Context(), &PauseRunReq{})
	require.NoError(t, err)
	require.Equal(t, RunStatusPausing, paused.Status)
	queued, err := a.ResumeRun(t.Context(), &ResumeRunReq{})
	require.NoError(t, err)
	require.True(t, queued.Queued)

	rework := f.merge
	rework.Result.Status = runner.MergeStatusReworkSource
	first, err := a.OnMergeCandidateResult(t.Context(), &rework)
	require.NoError(t, err)
	require.True(t, first.Accepted)
	require.False(t, first.Duplicate)
	dupe, err := a.OnMergeCandidateResult(t.Context(), &rework)
	require.NoError(t, err)
	require.True(t, dupe.Accepted)
	require.True(t, dupe.Duplicate)
	issue184HandIn(t, a)
	pausing := probeLoadState(t, f.store)
	require.Equal(t, RunStatusPausing, pausing.Status, "the rework advance still owns an obligation")
	require.True(t, pausing.ResumeQueued)
	require.Equal(t, uint64(2), pausing.Nodes[issue184Source].CurrentEpoch)
	track := pausing.Nodes[issue184Merge].MergeCandidates[issue184Source]
	require.Equal(t, protocol.MergeTrackReworkAdvancing, track.State)
	require.Equal(t, uint64(3), track.TargetSourceEpoch)
	require.Equal(t, 1, pausing.Nodes[issue184Merge].ReworkCounts[issue184Source])

	wire := newIssue184Outbox(t, a, rework)
	reopened := f.actor(t)
	resumed := issue178Reminder(t, reopened, f.store)
	require.Equal(t, RunStatusRunning, resumed.Status)
	require.False(t, resumed.ResumeQueued)
	require.Equal(t, uint64(3), resumed.Nodes[issue184Source].CurrentEpoch)
	require.Equal(t, uint64(3), resumed.Nodes[issue184Source].Generation)
	require.Equal(t, 1, resumed.Nodes[issue184Merge].ReworkCounts[issue184Source])
	require.Equal(t, 1, f.client.resumes)
	wire.run = reopened
	wire.deliverHead(t)
	require.Equal(t, protocol.AckStaleOrDeleted, wire.acks[0].Verdict)
	require.Equal(t, resumed, probeLoadState(t, f.store), "replaying the rework must not advance the resumed source again")
	issue184GitStale(t, reopened, f, resumed)
}

const issue184Downstream = "worker.downstream"

// newIssue184EnqueueFixture seeds a run whose merge candidate was persisted as ENQUEUING
// before the enqueue reply could be folded, plus a downstream node so a completed merge
// settles through PAUSED and consumes the queued resume instead of finishing the run.
func newIssue184EnqueueFixture(t *testing.T) *issue184Fixture {
	t.Helper()
	f := &issue184Fixture{store: newProbeStateManager(), dispatcher: &probeDispatcher{}, relay: &issue184Relay{}, client: &issue184TaskClient{}}
	st := substrateState(issue184Run)
	st.SeedsApplied = true
	sourceBranch := "sofa/work/" + issue184Run + "/" + issue184Source
	st.Nodes[issue184Source] = &nodeStateRecord{Address: issue184Source, CanonicalAddress: issue184Source,
		Kind: "worker", Status: StatusSucceeded, CurrentEpoch: 2, Generation: 2,
		WorkBranch: sourceBranch, CandidateBranch: sourceBranch, CommitSHA: substrateTestSHA}
	m := &nodeStateRecord{Address: issue184Merge, CanonicalAddress: issue184Merge, Kind: "merge", Status: StatusRunning,
		CurrentEpoch: 2, MergeEpoch: 2, RepoURL: issue178Repo, TargetBranch: issue184Target,
		BaseSHA: substrateTestSHA, SourcesKnown: true, ExpectedSources: []string{issue184Source}}
	setMergeCandidateState(m, issue184Source, MergeCandidateTrack{SourceEpoch: 2, State: protocol.MergeTrackEnqueuing})
	st.Nodes[issue184Merge] = m
	st.Nodes[issue184Downstream] = &nodeStateRecord{Address: issue184Downstream, CanonicalAddress: issue184Downstream,
		Kind: "worker", Status: StatusPending}
	nodes := []plan.NodeSpec{
		substrateWorkerNode(issue184Source),
		{Address: issue184Merge, Kind: "merge", Dependencies: []string{issue184Source}},
		substrateWorkerNode(issue184Downstream, issue184Merge),
	}
	f.store.seed(t, runStateKey, st)
	f.archive = &plan.LoadedArchive{Plan: substratePlan(t, nodes...)}
	return f
}

// issue184MergeHost adapts a real generated MergeActor to the RunActor MergeController
// surface so idempotent admission and ticket identity are exercised end to end.
type issue184MergeHost struct {
	actor       *genmerge.MergeActor
	store       *probeStateManager
	calls       int
	admitted    int
	lostReplies int
}

func newIssue184MergeHost(t *testing.T) *issue184MergeHost {
	t.Helper()
	h := &issue184MergeHost{store: newProbeStateManager()}
	h.actor = genmerge.NewMergeActor(genmerge.Options{Clock: issue178FixedClock, RelayPublisher: &probeRelayPublisher{}})
	h.actor.SetID("issue184-merge-host")
	h.actor.SetStateManager(h.store)
	require.NoError(t, actorrt.SaveAtomic(t.Context(), h.store, genmerge.ActorType, h.actor.ID(),
		actorrt.PersistedEnvelope[genmerge.MergeCtrl, genmerge.MergeDomain]{
			Control: genmerge.MergeCtrl{DispatchPhase: "IDLE", InFlight: "none"},
		}))
	return h
}

func (h *issue184MergeHost) EnqueueCandidate(ctx context.Context, _, _ string, req *mergeapi.EnqueueCandidateReq) (*mergeapi.EnqueueCandidateResp, error) {
	h.calls++
	resp, err := h.actor.EnqueueCandidate(ctx, req)
	if err == nil && resp != nil && resp.Accepted && !resp.Deduplicated {
		h.admitted++
	}
	if err == nil && h.lostReplies > 0 {
		h.lostReplies--
		return nil, errors.New("issue184: lost recovery reply")
	}
	return resp, err
}

func (*issue184MergeHost) CancelByRun(context.Context, string, string, *mergeapi.CancelByRunReq) (*mergeapi.CancelByRunResp, error) {
	return &mergeapi.CancelByRunResp{}, nil
}

func (*issue184MergeHost) GetMergeState(context.Context, string, string) (*mergeapi.GetMergeStateResp, error) {
	return &mergeapi.GetMergeStateResp{}, nil
}

func (*issue184MergeHost) Recover(context.Context, string, string, *mergeapi.RecoverReq) (*mergeapi.RecoverResp, error) {
	return &mergeapi.RecoverResp{}, nil
}

func issue184OrphanEnqueueRecovery(t *testing.T, preAdmitted bool) {
	f := newIssue184EnqueueFixture(t)
	host := newIssue184MergeHost(t)
	var preTicket mergeapi.CandidateTicket
	if preAdmitted {
		// MergeActor accepted the enqueue before RunActor persisted or folded the reply.
		resp, err := host.actor.EnqueueCandidate(t.Context(), &mergeapi.EnqueueCandidateReq{
			RunID: issue184Run, MergeNodeAddr: issue184Merge, MergeEpoch: 2,
			SourceNodeAddr: issue184Source, SourceEpoch: 2, RepoURL: issue178Repo,
			BaseSHA: substrateTestSHA, BranchPreRegistered: true,
			CandidateBranch:    "sofa/work/" + issue184Run + "/" + issue184Source,
			CandidateCommitSHA: substrateTestSHA,
		})
		require.NoError(t, err)
		require.True(t, resp.Accepted)
		require.False(t, resp.Deduplicated)
		preTicket = resp.Ticket
	}

	a := f.actor(t)
	a.opts.MergeController = host
	paused, err := a.PauseRun(t.Context(), &PauseRunReq{})
	require.NoError(t, err)
	require.Equal(t, RunStatusPausing, paused.Status, "ENQUEUING counts as an in-flight merge obligation")
	queued, err := a.ResumeRun(t.Context(), &ResumeRunReq{})
	require.NoError(t, err)
	require.True(t, queued.Queued)

	// Restart before any sender reply is folded; recovery must re-issue the persisted identity.
	reopened := f.actor(t)
	reopened.opts.MergeController = host
	blocked := issue178Reminder(t, reopened, f.store)
	require.Equal(t, RunStatusPausing, blocked.Status, "the admitted merge ticket still owns pause settlement")
	track := blocked.Nodes[issue184Merge].MergeCandidates[issue184Source]
	require.Equal(t, protocol.MergeTrackEnqueued, track.State)
	require.NotEmpty(t, track.RequestID)
	if preAdmitted {
		require.Equal(t, preTicket.RequestID, track.RequestID, "recovery must resume the accepted ticket idempotently")
		require.Equal(t, 0, host.admitted, "recovery must not admit a duplicate ticket")
	} else {
		require.Equal(t, 1, host.admitted)
	}
	require.Equal(t, 1, host.calls)

	// Deliver the admitted ticket's real result; the run must settle PAUSED and consume the queued resume.
	notice := mergeapi.MergeCandidateNotification{
		RunID: issue184Run, RequestID: track.RequestID, MergeNodeAddr: issue184Merge, MergeEpoch: 2,
		SourceNodeAddr: issue184Source, SourceEpoch: 2,
		Result: runner.MergeCandidateResult{Status: runner.MergeStatusSucceeded, TargetBranch: issue184Target,
			LatestTargetSHA: substrateTestSHA},
		OccurredAt: issue178FixedClock(),
	}
	res, err := reopened.OnMergeCandidateResult(t.Context(), &notice)
	require.NoError(t, err)
	require.True(t, res.Accepted)
	require.False(t, res.Duplicate)
	resumed := issue178Reminder(t, reopened, f.store)
	require.Equal(t, RunStatusRunning, resumed.Status)
	require.False(t, resumed.ResumeQueued)
	require.False(t, resumed.ManualPaused)
	require.Equal(t, protocol.MergeTrackMerged, resumed.Nodes[issue184Merge].MergeCandidates[issue184Source].State)
	require.Equal(t, substrateTestSHA, resumed.Nodes[issue184Merge].LatestTargetSHA, "the admitted ticket's real result is consumed")
	require.Equal(t, 1, host.calls, "no duplicate admission RPC after the result")
}

// newIssue184ModuleEnqueueFixture places source, merge, and downstream inside a child module so
// cooperative-pause recovery must descend through module scopes rather than only rootPlan.Nodes().
func newIssue184ModuleEnqueueFixture(t *testing.T) *issue184Fixture {
	t.Helper()
	f := &issue184Fixture{store: newProbeStateManager(), dispatcher: &probeDispatcher{}, relay: &issue184Relay{}, client: &issue184TaskClient{}}
	f.hooks = issue184ModuleHooks{}
	st := substrateState(issue184Run)
	st.SeedsApplied = true
	sourceBranch := "sofa/work/" + issue184Run + "/" + issue184ModuleSource
	st.Nodes[issue184Module] = &nodeStateRecord{Address: issue184Module, CanonicalAddress: issue184Module,
		Kind: "module", Status: StatusRunning}
	st.Nodes[issue184ModuleSource] = &nodeStateRecord{Address: issue184ModuleSource, CanonicalAddress: issue184ModuleSource,
		Kind: "worker", Status: StatusSucceeded, CurrentEpoch: 2, Generation: 2,
		WorkBranch: sourceBranch, CandidateBranch: sourceBranch, CommitSHA: substrateTestSHA}
	mergeRec := &nodeStateRecord{Address: issue184ModuleMerge, CanonicalAddress: issue184ModuleMerge,
		Kind: "merge", Status: StatusRunning, CurrentEpoch: 2, MergeEpoch: 2,
		RepoURL: issue178Repo, TargetBranch: issue184Target, BaseSHA: substrateTestSHA,
		SourcesKnown: true, ExpectedSources: []string{issue184ModuleSource}}
	setMergeCandidateState(mergeRec, issue184ModuleSource, MergeCandidateTrack{SourceEpoch: 2, State: protocol.MergeTrackEnqueuing})
	st.Nodes[issue184ModuleMerge] = mergeRec
	st.Nodes[issue184ModuleDownstream] = &nodeStateRecord{Address: issue184ModuleDownstream, CanonicalAddress: issue184ModuleDownstream,
		Kind: "worker", Status: StatusPending}
	childPlan := substratePlan(t,
		substrateWorkerNode("worker.source"),
		plan.NodeSpec{Address: "merge.publish", Kind: "merge", Dependencies: []string{"worker.source"}},
		substrateWorkerNode("worker.downstream", "merge.publish"),
	)
	rootPlan := substratePlan(t, plan.NodeSpec{
		Address: issue184Module,
		Kind:    "module",
		Module:  &plan.ModuleSpec{Plan: childPlan, CanonicalAddress: issue184Module},
	})
	f.store.seed(t, runStateKey, st)
	f.archive = &plan.LoadedArchive{Plan: rootPlan}
	return f
}

type issue184ModuleHooks struct{ substrateHooks }

func (issue184ModuleHooks) EvalModuleInputs(_ context.Context, req EvalModuleRequest) (BoundModule, error) {
	return BoundModule{Plan: req.Node.Module.Plan}, nil
}

func issue184ModuleOrphanEnqueueRecovery(t *testing.T, preAdmitted bool) {
	f := newIssue184ModuleEnqueueFixture(t)
	host := newIssue184MergeHost(t)
	var preTicket mergeapi.CandidateTicket
	if preAdmitted {
		resp, err := host.actor.EnqueueCandidate(t.Context(), &mergeapi.EnqueueCandidateReq{
			RunID: issue184Run, MergeNodeAddr: issue184ModuleMerge, MergeEpoch: 2,
			SourceNodeAddr: issue184ModuleSource, SourceEpoch: 2, RepoURL: issue178Repo,
			BaseSHA: substrateTestSHA, BranchPreRegistered: true,
			CandidateBranch:    "sofa/work/" + issue184Run + "/" + issue184ModuleSource,
			CandidateCommitSHA: substrateTestSHA,
		})
		require.NoError(t, err)
		require.True(t, resp.Accepted)
		require.False(t, resp.Deduplicated)
		preTicket = resp.Ticket
		host.lostReplies = 1
	}

	a := f.actor(t)
	a.opts.MergeController = host
	paused, err := a.PauseRun(t.Context(), &PauseRunReq{})
	require.NoError(t, err)
	require.Equal(t, RunStatusPausing, paused.Status, "a nested ENQUEUING merge counts as a pause blocker")
	queued, err := a.ResumeRun(t.Context(), &ResumeRunReq{})
	require.NoError(t, err)
	require.True(t, queued.Queued)

	// Restart before any sender reply is folded. Recovery must walk the child module scope.
	reopened := f.actor(t)
	reopened.opts.MergeController = host
	blocked := issue178Reminder(t, reopened, f.store)
	require.Equal(t, RunStatusPausing, blocked.Status, "recovery must not settle the paused run prematurely")
	if preAdmitted {
		track := blocked.Nodes[issue184ModuleMerge].MergeCandidates[issue184ModuleSource]
		require.Equal(t, protocol.MergeTrackEnqueuing, track.State,
			"an ambiguous recovery reply must retain the durable ENQUEUING blocker")
		require.Equal(t, 1, host.calls)
		require.Equal(t, 0, host.admitted, "a lost reply must not cause duplicate admission")

		blocked = issue178Reminder(t, reopened, f.store)
		require.Equal(t, RunStatusPausing, blocked.Status, "the accepted nested ticket still owns pause settlement")
		track = blocked.Nodes[issue184ModuleMerge].MergeCandidates[issue184ModuleSource]
		require.Equal(t, protocol.MergeTrackEnqueued, track.State)
		require.Equal(t, preTicket.RequestID, track.RequestID, "recovery must reuse the accepted ticket id")
		require.Equal(t, 2, host.calls)
		require.Equal(t, 0, host.admitted, "idempotent recovery must not admit a duplicate ticket")
	} else {
		track := blocked.Nodes[issue184ModuleMerge].MergeCandidates[issue184ModuleSource]
		require.Equal(t, protocol.MergeTrackEnqueued, track.State)
		require.NotEmpty(t, track.RequestID)
		require.Equal(t, 1, host.calls)
		require.Equal(t, 1, host.admitted)
	}

	track := blocked.Nodes[issue184ModuleMerge].MergeCandidates[issue184ModuleSource]
	notice := mergeapi.MergeCandidateNotification{
		RunID: issue184Run, RequestID: track.RequestID, MergeNodeAddr: issue184ModuleMerge, MergeEpoch: 2,
		SourceNodeAddr: issue184ModuleSource, SourceEpoch: 2,
		Result: runner.MergeCandidateResult{Status: runner.MergeStatusSucceeded, TargetBranch: issue184Target,
			LatestTargetSHA: substrateTestSHA},
		OccurredAt: issue178FixedClock(),
	}
	res, err := reopened.OnMergeCandidateResult(t.Context(), &notice)
	require.NoError(t, err)
	require.True(t, res.Accepted)
	require.False(t, res.Duplicate)
	resumed := issue178Reminder(t, reopened, f.store)
	require.Equal(t, RunStatusRunning, resumed.Status)
	require.False(t, resumed.ResumeQueued)
	require.False(t, resumed.ManualPaused)
	require.Equal(t, protocol.MergeTrackMerged, resumed.Nodes[issue184ModuleMerge].MergeCandidates[issue184ModuleSource].State)
	require.Equal(t, substrateTestSHA, resumed.Nodes[issue184ModuleMerge].LatestTargetSHA,
		"the nested admitted ticket's real result is consumed")
	require.Equal(t, uint64(2), resumed.Nodes[issue184ModuleMerge].MergeCandidates[issue184ModuleSource].SourceEpoch)
}

func issue184ForcedPauseReworkReplay(t *testing.T) {
	f := newIssue184Fixture(t, true, true)
	f.hooks = issue184MergeSourcesHooks{}
	st := probeLoadState(t, f.store)
	st.Nodes[issue184Merge].MergeMaxReworks = 1
	st.Nodes[issue184Merge].MergeMaxReworksSet = true
	st.Nodes[issue184Merge].MergeMaxReworksExplicit = true
	st.Nodes[issue184Merge].BaseSHA = substrateTestSHA
	st.Nodes[issue184Merge].BaseAnchorPublished = true
	st.Nodes[issue184Merge].BaseAnchorRef = gitx.BaseBranchName(runBranchNamespaces, issue184Run, issue184Merge)
	st.Nodes[issue184Merge].BaseAnchorSHA = substrateTestSHA
	f.store.seed(t, runStateKey, st)

	a := f.actor(t)
	ctrl := &issue178MergeController{store: f.store}
	a.opts.MergeController = ctrl
	paused, err := a.PauseRun(t.Context(), &PauseRunReq{})
	require.NoError(t, err)
	require.Equal(t, RunStatusPausing, paused.Status)
	queued, err := a.ResumeRun(t.Context(), &ResumeRunReq{})
	require.NoError(t, err)
	require.True(t, queued.Queued)

	rework := f.merge
	rework.Result.Status = runner.MergeStatusReworkSource
	wire := newIssue184Outbox(t, a, rework)
	accepted, err := a.OnMergeCandidateResult(t.Context(), &rework)
	require.NoError(t, err)
	require.True(t, accepted.Accepted)
	require.False(t, accepted.Duplicate)
	issue184HandIn(t, a)
	pausing := probeLoadState(t, f.store)
	require.Equal(t, RunStatusPausing, pausing.Status)
	require.Equal(t, 1, pausing.Nodes[issue184Merge].ReworkCounts[issue184Source])
	require.Equal(t, protocol.MergeTrackReworkAdvancing, pausing.Nodes[issue184Merge].MergeCandidates[issue184Source].State)

	// Escalate to an immediate pause before the source epoch advances. The accepted rework
	// identity must survive the forced cancellation so replay cannot charge the budget twice.
	forced, err := a.PauseRun(t.Context(), &PauseRunReq{Immediate: true})
	require.NoError(t, err)
	require.Equal(t, RunStatusPaused, forced.Status)
	require.Len(t, ctrl.calls, 1)
	afterForce := probeLoadState(t, f.store)
	require.Equal(t, RunStatusPaused, afterForce.Status)
	require.Equal(t, uint64(2), afterForce.Nodes[issue184Source].CurrentEpoch, "forced pause must not advance the source")
	require.Equal(t, 1, afterForce.Nodes[issue184Merge].ReworkCounts[issue184Source])
	require.Equal(t, protocol.MergeTrackReworkAdvancing, afterForce.Nodes[issue184Merge].MergeCandidates[issue184Source].State,
		"forced pause must retain the accepted rework dedup identity")

	// Reload and replay the same durable outbox head before the source increments.
	reopened := f.actor(t)
	reopened.opts.MergeController = ctrl
	beforeAdvance, err := reopened.OnMergeCandidateResult(t.Context(), &rework)
	require.NoError(t, err)
	require.True(t, beforeAdvance.Accepted)
	require.True(t, beforeAdvance.Duplicate)
	beforeState := probeLoadState(t, f.store)
	require.Equal(t, RunStatusPaused, beforeState.Status, "replay must not exhaust max_reworks")
	require.Equal(t, 1, beforeState.Nodes[issue184Merge].ReworkCounts[issue184Source])
	require.Equal(t, protocol.MergeTrackReworkAdvancing, beforeState.Nodes[issue184Merge].MergeCandidates[issue184Source].State)

	// Resume advances the source exactly once and retires the rework track.
	resumedResp, err := reopened.ResumeRun(t.Context(), &ResumeRunReq{})
	require.NoError(t, err)
	require.True(t, resumedResp.Resumed)
	resumed := probeLoadState(t, f.store)
	require.Equal(t, RunStatusRunning, resumed.Status)
	require.Equal(t, uint64(3), resumed.Nodes[issue184Source].CurrentEpoch)
	require.Equal(t, 1, resumed.Nodes[issue184Merge].ReworkCounts[issue184Source])

	// Replaying the same head after the source advanced must ack successfully without advancing again.
	afterAdvance, err := reopened.OnMergeCandidateResult(t.Context(), &rework)
	require.NoError(t, err)
	require.True(t, afterAdvance.Accepted)
	require.True(t, afterAdvance.IgnoredStale)
	require.Equal(t, resumed, probeLoadState(t, f.store))

	wire.run = reopened
	wire.deliverHead(t)
	require.True(t, wire.acks[0].Verdict == protocol.AckAccepted || wire.acks[0].Verdict == protocol.AckStaleOrDeleted)
	require.Empty(t, wire.load(t).Outbox, "the replayed head must be acknowledged and retired")
	require.Equal(t, resumed, probeLoadState(t, f.store), "replay must not advance the source again or fail the budget")

	again := issue178Reminder(t, reopened, f.store)
	require.Equal(t, RunStatusRunning, again.Status)
	require.Equal(t, uint64(3), again.Nodes[issue184Source].CurrentEpoch, "source advances at most once")
	require.Equal(t, 1, again.Nodes[issue184Merge].ReworkCounts[issue184Source])
}

func issue184AfterStepRevokesGitAnchor(t *testing.T) {
	f := &issue184Fixture{store: newProbeStateManager(), dispatcher: &probeDispatcher{}, relay: &issue184Relay{}, client: &issue184TaskClient{}}
	st := substrateState(issue184Run)
	st.SeedsApplied = true
	st.Status = RunStatusPausing
	st.ManualPaused = true
	st.ResumeQueued = true
	st.PauseSource = PauseSourceManual
	anchorRef := gitx.BaseBranchName(runBranchNamespaces, issue184Run, issue184Git)
	st.Nodes[issue184Git] = &nodeStateRecord{Address: issue184Git, CanonicalAddress: issue184Git,
		Kind: "worker", Status: StatusPending, CurrentEpoch: 2, Generation: 2, RepoURL: issue178Repo,
		BaseSHA: substrateTestSHA, BaseAnchorRef: anchorRef, BaseAnchorSHA: substrateTestSHA,
		PendingGitOp: &PendingGitOpRecord{Kind: GitOpPublishAnchor, Token: "issue184-after-step-old-anchor", NodeEpoch: 2,
			RepoURL: issue178Repo, Ref: anchorRef, BaseSHA: substrateTestSHA, StartedAt: issue178FixedClock()},
	}
	st.Nodes[issue184Live] = &nodeStateRecord{Address: issue184Live, CanonicalAddress: issue184Live,
		Kind: "worker", Status: StatusRunning, CurrentEpoch: 1, Generation: 1,
		AfterSteps: []AfterStepRecord{{Address: "after.publish", Status: StatusRunning, DispatchInFlight: true}}}
	nodes := []plan.NodeSpec{substrateWorkerNode(issue184Git), substrateWorkerNode(issue184Live)}
	f.store.seed(t, runStateKey, st)
	f.archive = &plan.LoadedArchive{Plan: substratePlan(t, nodes...)}
	f.git = GitTaskResultReq{RunID: issue184Run, NodeAddr: issue184Git, Kind: GitOpPublishAnchor,
		Token: "issue184-after-step-old-anchor", Ref: anchorRef, BaseSHA: substrateTestSHA}

	a := f.actor(t)
	resp, err := a.OnAfterStepResult(t.Context(), &AfterStepResultNotification{
		RunID: issue184Run, HostNodeAddr: issue184Live, Epoch: 1, StepIndex: 0, Succeeded: true,
	})
	require.NoError(t, err)
	require.True(t, resp.Accepted)
	require.Equal(t, RunStatusPaused, resp.RunStatus)

	// Reload: the revocation must be durable, not an in-memory pause flag.
	reloaded := probeLoadState(t, f.store)
	require.Equal(t, RunStatusPaused, reloaded.Status)
	require.True(t, reloaded.ResumeQueued)
	require.Nil(t, reloaded.Nodes[issue184Git].PendingGitOp, "after-step pause settlement must revoke the sibling Git anchor")

	// The queued resume completes on the replacement actor.
	resumed := issue178Reminder(t, f.actor(t), f.store)
	require.Equal(t, RunStatusRunning, resumed.Status)
	require.False(t, resumed.ResumeQueued)

	// Delivering the old token after resume must be stale with no state write or extra wake.
	wakes := f.relay.wakeReasons()
	before := probeLoadState(t, f.store)
	stale, err := f.actor(t).OnGitTaskResult(t.Context(), &f.git)
	require.NoError(t, err)
	require.True(t, stale.IgnoredStale)
	require.False(t, stale.Accepted)
	require.Equal(t, before, probeLoadState(t, f.store))
	require.Equal(t, wakes, f.relay.wakeReasons())
}

func (f *issue184Fixture) effectiveHooks() RunHooks {
	if f.hooks != nil {
		return f.hooks
	}
	return substrateHooks{}
}

// issue184MergeSourcesHooks reports the seeded merge source and a bounded max_reworks
// so the normal RUNNING reconcile path plans the source rework advance.
type issue184MergeSourcesHooks struct{ substrateHooks }

func (issue184MergeSourcesHooks) EvalMergeBase(_ context.Context, req EvalMergeRequest) (MergePolicy, error) {
	return MergePolicy{
		Name: req.Node.Address, SourceURL: issue178Repo, SourcesKnown: true,
		Sources: []string{issue184Source}, MaxReworks: 1, MaxReworksSet: true,
	}, nil
}
