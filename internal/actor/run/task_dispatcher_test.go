package run

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/dapr/go-sdk/actor"
	actorcfg "github.com/lonegunmanb/sofa/internal/actor/config"
	"github.com/lonegunmanb/sofa/internal/actor/node"
	"github.com/lonegunmanb/sofa/internal/applyeval"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/protocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// probeStateManager is a minimal in-memory actor state store. It is deliberately independent of the
// package-external harness: these tests need the unexported actor lock, not the whole run fixture.
type probeStateManager struct {
	actor.StateManagerContext
	mu        sync.Mutex
	persisted map[string][]byte
	staged    map[string][]byte
}

func newProbeStateManager() *probeStateManager {
	return &probeStateManager{persisted: map[string][]byte{}, staged: map[string][]byte{}}
}

func (m *probeStateManager) Add(_ context.Context, stateName string, value any) error {
	return m.Set(context.Background(), stateName, value)
}

func (m *probeStateManager) Get(_ context.Context, stateName string, reply any) error {
	m.mu.Lock()
	raw, ok := m.persisted[stateName]
	m.mu.Unlock()
	if !ok {
		return fmt.Errorf("state %q not found", stateName)
	}
	return json.Unmarshal(raw, reply)
}

func (m *probeStateManager) Set(_ context.Context, stateName string, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.staged[stateName] = raw
	m.mu.Unlock()
	return nil
}

func (m *probeStateManager) SetWithTTL(ctx context.Context, stateName string, value any, _ time.Duration) error {
	return m.Set(ctx, stateName, value)
}

func (m *probeStateManager) Remove(_ context.Context, stateName string) error {
	m.mu.Lock()
	delete(m.persisted, stateName)
	delete(m.staged, stateName)
	m.mu.Unlock()
	return nil
}

func (m *probeStateManager) Contains(_ context.Context, stateName string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.persisted[stateName]
	return ok, nil
}

func (m *probeStateManager) Save(_ context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, v := range m.staged {
		m.persisted[k] = v
	}
	m.staged = map[string][]byte{}
	return nil
}

func (m *probeStateManager) Flush(_ context.Context) {
	m.mu.Lock()
	m.staged = map[string][]byte{}
	m.mu.Unlock()
}

// rawState exposes the exact persisted bytes so a test can prove no plaintext credential leaked.
func (m *probeStateManager) rawState(stateName string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return string(m.persisted[stateName])
}

// seed persists a state value without going through the actor.
func (m *probeStateManager) seed(t *testing.T, stateName string, value any) {
	t.Helper()
	require.NoError(t, m.Set(context.Background(), stateName, value))
	require.NoError(t, m.Save(context.Background()))
}

// probeGitAdapter satisfies git.Adapter by embedding the interface: these tests only exercise the
// paths the dispatcher actually calls.
type probeGitAdapter struct {
	git.Adapter
	mu         sync.Mutex
	resolved   []string
	anchored   []string
	auths      []git.AuthConfig
	resolveFn  func(repoURL, ref string) (string, error)
	anchorErr  error
	branchTips map[string]string
	anchorGate chan struct{}
	active     int
	maxActive  int
}

func (p *probeGitAdapter) ResolveBranchSHA(_ context.Context, repoURL, ref string, auth git.AuthConfig) (string, error) {
	p.mu.Lock()
	p.resolved = append(p.resolved, repoURL+"@"+ref)
	p.auths = append(p.auths, auth)
	p.mu.Unlock()
	if p.resolveFn != nil {
		return p.resolveFn(repoURL, ref)
	}
	return "a1b2c3d4e5f60718293a4b5c6d7e8f9012345678", nil
}

func (p *probeGitAdapter) AnchorBranchAtCommit(_ context.Context, repoURL, baseSHA, targetBranch, expectedOldSHA string, auth git.AuthConfig) error {
	p.mu.Lock()
	p.anchored = append(p.anchored, baseSHA+"->"+targetBranch)
	p.auths = append(p.auths, auth)
	p.active++
	if p.active > p.maxActive {
		p.maxActive = p.active
	}
	gate := p.anchorGate
	p.mu.Unlock()
	if gate != nil {
		<-gate
	}
	p.mu.Lock()
	p.active--
	p.mu.Unlock()
	return p.anchorErr
}

func (p *probeGitAdapter) BranchContainsSHA(_ context.Context, repoURL, remoteBranch, targetSHA string, _ git.AuthConfig) (string, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	tip := p.branchTips[remoteBranch]
	return tip, tip != "" && tip == targetSHA, nil
}

type probeConfigManager struct {
	ConfigManager
	values map[string]string
}

func (p *probeConfigManager) ResolveForNode(_ context.Context, req *actorcfg.ResolveForNodeReq) (*actorcfg.ResolveForNodeResp, error) {
	resp := &actorcfg.ResolveForNodeResp{Values: map[string]string{}}
	for _, key := range req.Keys {
		if v, ok := p.values[key]; ok {
			resp.Values[key] = v
		}
	}
	return resp, nil
}

type probeNodeController struct {
	NodeController
	recordAfterSteps func(ctx context.Context, runID, canon string, req *node.RecordAfterStepsReq)
}

func (p *probeNodeController) RecordAfterSteps(ctx context.Context, runID, canon string, req *node.RecordAfterStepsReq) (*node.RecordAfterStepsResp, error) {
	if p.recordAfterSteps != nil {
		p.recordAfterSteps(ctx, runID, canon, req)
	}
	return &node.RecordAfterStepsResp{}, nil
}

// probeRelayPublisher flips the actor into async mode without binding a Dapr client.
type probeRelayPublisher struct {
	mu     sync.Mutex
	wakes  []string
	outbox []protocol.OutboxEnvelope
}

func (p *probeRelayPublisher) PublishOutbox(_ context.Context, env protocol.OutboxEnvelope) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.outbox = append(p.outbox, env)
	return nil
}

func (p *probeRelayPublisher) PublishWake(_ context.Context, wake protocol.WakeEnvelope) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.wakes = append(p.wakes, wake.Reason)
	return nil
}

func (p *probeRelayPublisher) wakeReasons() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.wakes...)
}

// probeDispatcher records every dispatch without running it, so a test drives the callback itself.
type probeDispatcher struct {
	mu     sync.Mutex
	git    []GitTaskRequest
	after  []AfterStepTaskRequest
	traps  []TrapPollTaskRequest
	wake   chan struct{}
	wakeCh chan GitTaskRequest
}

func (p *probeDispatcher) DispatchGitOp(_ context.Context, req GitTaskRequest) {
	p.mu.Lock()
	p.git = append(p.git, req)
	p.mu.Unlock()
	if p.wakeCh != nil {
		select {
		case p.wakeCh <- req:
		default:
		}
	}
}

func (p *probeDispatcher) DispatchAfterStep(_ context.Context, req AfterStepTaskRequest) {
	p.mu.Lock()
	p.after = append(p.after, req)
	p.mu.Unlock()
}

func (p *probeDispatcher) DispatchTrapPoll(_ context.Context, req TrapPollTaskRequest) {
	p.mu.Lock()
	p.traps = append(p.traps, req)
	p.mu.Unlock()
}

func (p *probeDispatcher) gitTasks() []GitTaskRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]GitTaskRequest(nil), p.git...)
}

func newProbeRunActor(t *testing.T, runID string, sm actor.StateManagerContext, opts RunOptions) *RunActor {
	t.Helper()
	if opts.Clock == nil {
		opts.Clock = func() time.Time { return time.Now().UTC() }
	}
	a := NewRunActor(opts)
	a.SetID(runID)
	a.SetStateManager(sm)
	return a
}

// TestRunActor_OnAfterStepResultUnlocksBeforeMirroringToNodeActor pins the deadlock fix: the host
// read-model mirror re-enters the NodeActor (which can call straight back into this RunActor), so it
// must run after a.mu is released. A mirror that runs under the lock makes the probe either fail to
// take the lock or block forever on the re-entrant GetRunState.
func TestRunActor_OnAfterStepResultUnlocksBeforeMirroringToNodeActor(t *testing.T) {
	t.Parallel()
	const runID = "run-mirror-unlock"
	sm := newProbeStateManager()
	sm.seed(t, runStateKey, persistedRunState{
		RunID:  runID,
		Status: RunStatusRunning,
		Nodes: map[string]*nodeStateRecord{
			"worker.w1": {
				Address:          "worker.w1",
				CanonicalAddress: "worker.w1",
				Kind:             "worker",
				Status:           node.StatusRunning,
				CurrentEpoch:     1,
				AfterSteps: []AfterStepRecord{{
					Index:   0,
					Address: "action.tool.publish",
					Kind:    applyeval.AfterKindAction,
					Status:  node.StatusRunning,
				}},
			},
		},
	})

	var actor *RunActor
	var muFree bool
	var mirroredRunID, mirroredCanon string
	var mirroredSteps int
	ctrl := &probeNodeController{recordAfterSteps: func(ctx context.Context, gotRunID, canon string, req *node.RecordAfterStepsReq) {
		mirroredRunID = gotRunID
		mirroredCanon = canon
		mirroredSteps = len(req.AfterSteps)
		// The lock must be free while the mirror RPC is in flight.
		muFree = actor.mu.TryLock()
		if muFree {
			actor.mu.Unlock()
		}
		// And a re-entrant read must not block.
		_, err := actor.GetRunState(ctx, &GetRunStateReq{})
		require.NoError(t, err)
	}}
	pub := &probeRelayPublisher{}
	actor = newProbeRunActor(t, runID, sm, RunOptions{
		NodeController: ctrl,
		RelayPublisher: pub,
		TaskDispatcher: &probeDispatcher{},
	})

	done := make(chan *OnAfterStepResultResp, 1)
	go func() {
		resp, err := actor.OnAfterStepResult(context.Background(), &AfterStepResultNotification{
			RunID:        runID,
			HostNodeAddr: "worker.w1",
			Epoch:        1,
			StepIndex:    0,
			Succeeded:    true,
		})
		require.NoError(t, err)
		done <- resp
	}()

	select {
	case resp := <-done:
		require.NotNil(t, resp)
		require.True(t, resp.Accepted)
	case <-time.After(5 * time.Second):
		t.Fatal("OnAfterStepResult deadlocked: the after-step mirror ran under the actor lock")
	}
	assert.True(t, muFree, "the mirror RPC must run with a.mu released")
	assert.Equal(t, runID, mirroredRunID)
	assert.Equal(t, "worker.w1", mirroredCanon)
	assert.Equal(t, 1, mirroredSteps)
	assert.Contains(t, pub.wakeReasons(), "after_step", "async mode must wake the next turn instead of reconciling inline")
}

// TestRunActor_GitTaskResultStaleTokenIsIgnored pins the at-least-once fence: a duplicated or late
// reply whose token no longer owns the node's pending record must be acked as stale and mutate
// nothing.
func TestRunActor_GitTaskResultStaleTokenIsIgnored(t *testing.T) {
	t.Parallel()
	const runID = "run-git-stale"
	tokenRef := "GH_PAT"
	sm := newProbeStateManager()
	sm.seed(t, runStateKey, persistedRunState{
		RunID:  runID,
		Status: RunStatusRunning,
		Nodes: map[string]*nodeStateRecord{
			"worker.w1": {
				CanonicalAddress: "worker.w1",
				Kind:             "worker",
				Status:           node.StatusPending,
				CurrentEpoch:     4,
				BaseSHA:          "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				BaseAnchorRef:    "sofa/base/run-git-stale/worker.w1",
				BaseAnchorSHA:    "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				PendingGitOp: &PendingGitOpRecord{
					Kind:      GitOpPublishAnchor,
					Token:     "tok-current",
					NodeEpoch: 4,
					Ref:       "sofa/base/run-git-stale/worker.w1",
					BaseSHA:   "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
					TokenRef:  &tokenRef,
					StartedAt: time.Now().UTC(),
				},
			},
		},
	})
	pub := &probeRelayPublisher{}
	disp := &probeDispatcher{}
	actor := newProbeRunActor(t, runID, sm, RunOptions{RelayPublisher: pub, TaskDispatcher: disp})

	for _, tc := range []struct {
		name string
		req  *GitTaskResultReq
	}{
		{name: "late token", req: &GitTaskResultReq{RunID: runID, NodeAddr: "worker.w1", Kind: GitOpPublishAnchor, Token: "tok-superseded"}},
		{name: "wrong kind", req: &GitTaskResultReq{RunID: runID, NodeAddr: "worker.w1", Kind: GitOpResolveRef, Token: "tok-current"}},
		{name: "unknown node", req: &GitTaskResultReq{RunID: runID, NodeAddr: "worker.unknown", Kind: GitOpPublishAnchor, Token: "tok-current"}},
	} {
		resp, err := actor.OnGitTaskResult(context.Background(), tc.req)
		require.NoError(t, err, tc.name)
		require.NotNil(t, resp, tc.name)
		assert.True(t, resp.IgnoredStale, "%s: a reply that no longer owns the pending record must be stale", tc.name)
		assert.False(t, resp.Accepted, tc.name)
	}
	assert.Empty(t, pub.wakeReasons(), "a stale reply must not wake a turn")

	st := probeLoadState(t, sm)
	rec := st.Nodes["worker.w1"]
	require.NotNil(t, rec)
	assert.False(t, rec.BaseAnchorPublished, "a stale reply must never latch the anchor as published")
	require.NotNil(t, rec.PendingGitOp, "a stale reply must never clear the live pending record")
	assert.Equal(t, "tok-current", rec.PendingGitOp.Token)

	// The owning reply still lands.
	resp, err := actor.OnGitTaskResult(context.Background(), &GitTaskResultReq{
		RunID: runID, NodeAddr: "worker.w1", Kind: GitOpPublishAnchor, Token: "tok-current",
	})
	require.NoError(t, err)
	require.True(t, resp.Accepted)
	require.False(t, resp.IgnoredStale)
	st = probeLoadState(t, sm)
	assert.True(t, st.Nodes["worker.w1"].BaseAnchorPublished)
	assert.Nil(t, st.Nodes["worker.w1"].PendingGitOp)
	assert.Contains(t, pub.wakeReasons(), "git_task_done")
}

// probeLoadState decodes the persisted run state straight out of the probe store.
func probeLoadState(t *testing.T, sm *probeStateManager) persistedRunState {
	t.Helper()
	var st persistedRunState
	require.NoError(t, sm.Get(context.Background(), runStateKey, &st))
	return st
}

// TestRunActor_GitTaskResultFailureFailsRun pins the failure arm: a dispatched Git operation that
// cannot complete fails the node and the run instead of leaving it suspended forever.
func TestRunActor_GitTaskResultFailureFailsRun(t *testing.T) {
	t.Parallel()
	const runID = "run-git-fail"
	sm := newProbeStateManager()
	sm.seed(t, runStateKey, persistedRunState{
		RunID:  runID,
		Status: RunStatusRunning,
		Nodes: map[string]*nodeStateRecord{
			"worker.w1": {
				CanonicalAddress: "worker.w1",
				Kind:             "worker",
				Status:           node.StatusPending,
				CurrentEpoch:     2,
				PendingGitOp: &PendingGitOpRecord{
					Kind: GitOpResolveRef, Token: "tok-1", NodeEpoch: 2,
					RepoURL: "https://example.test/repo.git", Ref: "refs/heads/main",
				},
			},
		},
	})
	actor := newProbeRunActor(t, runID, sm, RunOptions{RelayPublisher: &probeRelayPublisher{}, TaskDispatcher: &probeDispatcher{}})

	resp, err := actor.OnGitTaskResult(context.Background(), &GitTaskResultReq{
		RunID: runID, NodeAddr: "worker.w1", Kind: GitOpResolveRef, Token: "tok-1",
		ErrorMessage: "remote unreachable",
	})
	require.NoError(t, err)
	require.True(t, resp.Accepted)
	assert.Equal(t, RunStatusFailed, resp.RunStatus)
	assert.Equal(t, node.StatusFailed, resp.NodeStatus)

	st := probeLoadState(t, sm)
	assert.Equal(t, RunStatusFailed, st.Status)
	assert.Equal(t, node.StatusFailed, st.Nodes["worker.w1"].Status)
	assert.Contains(t, st.ErrorMessage, "remote unreachable")
	assert.Nil(t, st.Nodes["worker.w1"].PendingGitOp)
}

// TestRunActor_ResetHelpersClearPendingGitOp pins that a cascade reset invalidates the outstanding
// Git operation: the node is re-planned from scratch, so the reply that answered for the old epoch
// must not be able to mutate the new one.
func TestRunActor_ResetHelpersClearPendingGitOp(t *testing.T) {
	t.Parallel()
	op := func() *PendingGitOpRecord {
		return &PendingGitOpRecord{Kind: GitOpPublishAnchor, Token: "tok", NodeEpoch: 3, StartedAt: time.Now().UTC()}
	}
	worker := &nodeStateRecord{CanonicalAddress: "worker.w1", Kind: "worker", PendingGitOp: op()}
	resetWorkerRecordForCascade(worker, true)
	assert.Nil(t, worker.PendingGitOp, "a worker cascade reset must drop the pending Git op")

	mergeRec := &nodeStateRecord{CanonicalAddress: "merge.m1", Kind: "merge", PendingGitOp: op()}
	resetMergeRecordForCascade(mergeRec)
	assert.Nil(t, mergeRec.PendingGitOp, "a merge cascade reset must drop the pending Git op")

	serRec := &nodeStateRecord{CanonicalAddress: "serialized_worker.s1", Kind: "serialized_worker", PendingGitOp: op()}
	var resetAddrs []string
	resetSerializedParentForCascade(&persistedRunState{}, serRec, &resetAddrs)
	assert.Nil(t, serRec.PendingGitOp, "a serialized cascade reset must drop the pending Git op")
}

// TestRunActor_PendingGitOpLeaseIsReusedWithinGrace pins that a second pass inside the lease neither
// mints a new token nor re-dispatches: a duplicate publication would race the first push.
func TestRunActor_PendingGitOpLeaseIsReusedWithinGrace(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	actor := &RunActor{opts: RunOptions{Clock: func() time.Time { return now }}}
	st := &persistedRunState{RunID: "run-lease"}
	rec := &nodeStateRecord{CanonicalAddress: "worker.w1", CurrentEpoch: 1}
	res := &reconcilePlanResult{}

	require.True(t, actor.queueGitTaskLocked(st, rec, GitOpPublishAnchor, "https://example.test/repo.git",
		"sofa/base/run-lease/worker.w1", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "", nil, nil, res))
	require.Len(t, res.gitTasks, 1)
	firstToken := rec.PendingGitOp.Token
	require.NotEmpty(t, firstToken)
	assert.True(t, res.mutated)

	// A second pass inside the lease: no new task, the same token still owns the answer.
	require.True(t, actor.queueGitTaskLocked(st, rec, GitOpPublishAnchor, "https://example.test/repo.git",
		"sofa/base/run-lease/worker.w1", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "", nil, nil, res))
	assert.Len(t, res.gitTasks, 1, "a live lease must never re-dispatch")
	assert.Equal(t, firstToken, rec.PendingGitOp.Token)

	// Past the grace window the lease is abandoned and a fresh token invalidates the late reply.
	now = now.Add(gitOpInFlightGrace + time.Second)
	require.True(t, actor.queueGitTaskLocked(st, rec, GitOpPublishAnchor, "https://example.test/repo.git",
		"sofa/base/run-lease/worker.w1", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "", nil, nil, res))
	require.Len(t, res.gitTasks, 2)
	assert.NotEqual(t, firstToken, rec.PendingGitOp.Token, "an expired lease must be replaced by a fresh token")
}

// TestDefaultTaskDispatcher_ResolvesCredentialsOutsideActorState pins the zero-plaintext boundary:
// the dispatcher decrypts the configured keys itself and only the resolved value reaches the Git
// adapter, never the persisted run state.
func TestDefaultTaskDispatcher_ResolvesCredentialsOutsideActorState(t *testing.T) {
	t.Parallel()
	tokenRef := "GH_PAT"
	const plaintext = "ghp_super_secret_123"
	adapter := &probeGitAdapter{}
	cfg := &probeConfigManager{values: map[string]string{tokenRef: plaintext}}
	results := make(chan *GitTaskResultReq, 1)
	dispatcher := NewDefaultTaskDispatcher(TaskDispatcherOptions{
		GitAdapter:    adapter,
		ConfigManager: cfg,
		Callbacks: callbackFunc(func(_ context.Context, _ string, req *GitTaskResultReq) (*GitTaskResultResp, error) {
			results <- req
			return &GitTaskResultResp{Accepted: true}, nil
		}),
	})

	dispatcher.DispatchGitOp(context.Background(), GitTaskRequest{
		RunID:     "run-creds",
		Namespace: "dev",
		NodeAddr:  "worker.w1",
		Kind:      GitOpResolveRef,
		Token:     "tok-1",
		RepoURL:   "https://example.test/repo.git",
		Ref:       "refs/heads/main",
		TokenRef:  &tokenRef,
	})
	dispatcher.Wait()

	select {
	case got := <-results:
		require.NotEmpty(t, got.ResolvedSHA)
		assert.Empty(t, got.ErrorMessage)
	case <-time.After(5 * time.Second):
		t.Fatal("the dispatcher never reported the Git outcome")
	}
	require.Len(t, adapter.auths, 1)
	require.NotNil(t, adapter.auths[0].TokenRef)
	assert.Equal(t, plaintext, *adapter.auths[0].TokenRef,
		"the dispatcher must hand the resolved credential to the Git adapter")
	assert.Equal(t, []string{"https://example.test/repo.git@refs/heads/main"}, adapter.resolved)
}

// TestDefaultTaskDispatcher_PublishesAnchorWithExpectedOldSHA pins the compare-and-swap lease: the
// dispatched publication is authorised to replace exactly the tip the record recorded.
func TestDefaultTaskDispatcher_PublishesAnchorWithExpectedOldSHA(t *testing.T) {
	t.Parallel()
	adapter := &probeGitAdapter{}
	done := make(chan *GitTaskResultReq, 1)
	dispatcher := NewDefaultTaskDispatcher(TaskDispatcherOptions{
		GitAdapter: adapter,
		Callbacks: callbackFunc(func(_ context.Context, _ string, req *GitTaskResultReq) (*GitTaskResultResp, error) {
			done <- req
			return &GitTaskResultResp{Accepted: true}, nil
		}),
	})
	const baseSHA = "cccccccccccccccccccccccccccccccccccccccc"
	const expectedOld = "dddddddddddddddddddddddddddddddddddddddd"
	dispatcher.DispatchGitOp(context.Background(), GitTaskRequest{
		RunID: "run-anchor", NodeAddr: "worker.w1", Kind: GitOpPublishAnchor, Token: "tok-a",
		RepoURL: "https://example.test/repo.git", Ref: "sofa/base/run-anchor/worker.w1",
		BaseSHA: baseSHA, ExpectedOldSHA: expectedOld,
	})
	dispatcher.Wait()

	select {
	case got := <-done:
		assert.Empty(t, got.ErrorMessage)
		assert.Equal(t, GitOpPublishAnchor, got.Kind)
		assert.Equal(t, "tok-a", got.Token)
	case <-time.After(5 * time.Second):
		t.Fatal("the dispatcher never reported the anchor outcome")
	}
	assert.Equal(t, []string{baseSHA + "->sofa/base/run-anchor/worker.w1"}, adapter.anchored)
}

// TestRunActor_OnTrapPollResultTransportFailureClearsInFlight pins the transport arm: a poll whose
// outcome never arrived must clear the in-flight marker so the periodic reminder retries, and it
// must never wake a plan pass for a reply that carries no state.
func TestRunActor_OnTrapPollResultTransportFailureClearsInFlight(t *testing.T) {
	t.Parallel()
	const runID = "run-trap-poll-fail"
	started := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	sm := newProbeStateManager()
	sm.seed(t, runStateKey, persistedRunState{
		RunID:  runID,
		Status: RunStatusRunning,
		Nodes: map[string]*nodeStateRecord{
			"worker.w1": {
				CanonicalAddress: "worker.w1",
				Kind:             "worker",
				Status:           node.StatusRunning,
				CurrentEpoch:     1,
				AfterSteps: []AfterStepRecord{{
					Index:           0,
					Address:         "trap.probe.gate",
					Kind:            applyeval.AfterKindTrap,
					Status:          node.StatusArmed,
					PollInFlight:    true,
					PollStartedAt:   started,
					TrapType:        "probe",
					PollInterval:    time.Minute,
					ExpectedHeadSHA: "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee",
				}},
			},
		},
	})
	pub := &probeRelayPublisher{}
	actor := newProbeRunActor(t, runID, sm, RunOptions{RelayPublisher: pub, TaskDispatcher: &probeDispatcher{}})

	resp, err := actor.OnTrapPollResult(context.Background(), &TrapPollResultReq{
		RunID:        runID,
		HostNodeAddr: "worker.w1",
		Epoch:        1,
		StepIndex:    0,
		Token:        started,
		ErrorMessage: "worker is gone",
	})
	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.False(t, resp.Accepted)
	assert.True(t, resp.IgnoredStale)

	st := probeLoadState(t, sm)
	assert.False(t, st.Nodes["worker.w1"].AfterSteps[0].PollInFlight,
		"a lost poll must clear the in-flight marker so the reminder retries")
	assert.Equal(t, node.StatusArmed, st.Nodes["worker.w1"].AfterSteps[0].Status,
		"the step itself must stay ARMED")
	assert.Empty(t, pub.wakeReasons(), "a reply with no state must not wake a turn")
}

// callbackFunc adapts three function literals to RunCallbackInvoker.
type callbackFunc func(context.Context, string, *GitTaskResultReq) (*GitTaskResultResp, error)

func (f callbackFunc) InvokeOnGitTaskResult(ctx context.Context, runID string, req *GitTaskResultReq) (*GitTaskResultResp, error) {
	return f(ctx, runID, req)
}

func (f callbackFunc) InvokeOnAfterStepResult(_ context.Context, _ string, _ *AfterStepResultNotification) (*OnAfterStepResultResp, error) {
	return &OnAfterStepResultResp{Accepted: true}, nil
}

func (f callbackFunc) InvokeOnTrapPollResult(_ context.Context, _ string, _ *TrapPollResultReq) (*TrapPollResultResp, error) {
	return &TrapPollResultResp{Accepted: true}, nil
}

// TestDefaultTaskDispatcherSerializesGitOpsPerRef proves the dispatcher refuses to run two
// publications of the same (repoURL, targetRef) concurrently while unrelated refs may proceed in
// parallel. The per-ref lock is what turns a slow/duplicate promotion into an ordered state machine.
func TestDefaultTaskDispatcherSerializesGitOpsPerRef(t *testing.T) {
	t.Parallel()
	const (
		repo = "https://example.com/serial.git"
		ref  = "sofa/work/run-serial/worker_a"
		shaA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		shaB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	)

	t.Run("same ref is serialized", func(t *testing.T) {
		gate := make(chan struct{})
		adapter := &probeGitAdapter{anchorGate: gate}
		d := NewDefaultTaskDispatcher(TaskDispatcherOptions{GitAdapter: adapter})
		req := GitTaskRequest{RunID: "run-serial", NodeAddr: "worker.a", Kind: GitOpPublishWorkPromotion, RepoURL: repo, Ref: ref, BaseSHA: shaA}
		d.DispatchGitOp(context.Background(), req)
		require.Eventually(t, func() bool {
			adapter.mu.Lock()
			defer adapter.mu.Unlock()
			return adapter.active == 1
		}, time.Second, time.Millisecond)
		d.DispatchGitOp(context.Background(), req)
		time.Sleep(20 * time.Millisecond)
		adapter.mu.Lock()
		assert.Equal(t, 1, adapter.maxActive, "a second publication of the same ref must wait")
		adapter.mu.Unlock()
		close(gate)
		d.Wait()
		adapter.mu.Lock()
		assert.Equal(t, 1, adapter.maxActive)
		assert.Len(t, adapter.anchored, 2)
		adapter.mu.Unlock()
	})

	t.Run("different refs run in parallel", func(t *testing.T) {
		gate := make(chan struct{})
		adapter := &probeGitAdapter{anchorGate: gate}
		d := NewDefaultTaskDispatcher(TaskDispatcherOptions{GitAdapter: adapter})
		reqA := GitTaskRequest{RunID: "run-serial", NodeAddr: "worker.a", Kind: GitOpPublishWorkPromotion, RepoURL: repo, Ref: ref, BaseSHA: shaA}
		reqB := GitTaskRequest{RunID: "run-serial", NodeAddr: "worker.b", Kind: GitOpPublishWorkPromotion, RepoURL: repo, Ref: ref + "_b", BaseSHA: shaB}
		d.DispatchGitOp(context.Background(), reqA)
		d.DispatchGitOp(context.Background(), reqB)
		require.Eventually(t, func() bool {
			adapter.mu.Lock()
			defer adapter.mu.Unlock()
			return adapter.active == 2
		}, time.Second, time.Millisecond, "independent refs must not share a lock")
		close(gate)
		d.Wait()
	})
}

// TestDefaultTaskDispatcherReconcileWorkPromotionUsesLSRemote proves GitOpReconcileWorkPromotion
// resolves the remote tip through the Git adapter and reports it as ResolvedSHA, which is the fact
// the RunActor folds back into PromotedSHA before the next publication.
func TestDefaultTaskDispatcherReconcileWorkPromotionUsesLSRemote(t *testing.T) {
	t.Parallel()
	const (
		repo = "https://example.com/reconcile.git"
		ref  = "sofa/work/run-reconcile/worker_a"
		shaA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		tip  = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	)
	adapter := &probeGitAdapter{branchTips: map[string]string{ref: tip}}
	var got *GitTaskResultReq
	d := NewDefaultTaskDispatcher(TaskDispatcherOptions{
		GitAdapter: adapter,
		Callbacks: callbackFunc(func(_ context.Context, _ string, req *GitTaskResultReq) (*GitTaskResultResp, error) {
			got = req
			return &GitTaskResultResp{Accepted: true}, nil
		}),
	})
	d.runGitOp(context.Background(), GitTaskRequest{
		RunID: "run-reconcile", NodeAddr: "worker.a", Kind: GitOpReconcileWorkPromotion,
		RepoURL: repo, Ref: ref, BaseSHA: shaA,
	})
	require.NotNil(t, got)
	assert.Empty(t, got.ErrorMessage)
	assert.Equal(t, tip, got.ResolvedSHA, "reconciliation must report the remote tip")
	assert.Equal(t, GitOpReconcileWorkPromotion, got.Kind)
}
