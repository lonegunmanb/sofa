package node_test

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/node"
	"github.com/lonegunmanb/sofa/internal/actor/node/sofahooks"
	"github.com/lonegunmanb/sofa/internal/actor/relay"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/protocol"
)

// bombRunNotifier fails the test if the NodeActor ever calls the RunActor synchronously for a branch
// registration. In async mode the whole point is that the node never needs an upward RPC.
type bombRunNotifier struct {
	*fakeRunNotifier
	t *testing.T
}

func (b *bombRunNotifier) RegisterManagedBranch(ctx context.Context, req node.RegisterManagedBranchReq) error {
	b.t.Errorf("async branch registration must never call RunNotifier.RegisterManagedBranch inline: %+v", req)
	return b.fakeRunNotifier.RegisterManagedBranch(ctx, req)
}

// branchLedgerRunStub is the RunActor half of the boundary: it owns the authoritative `git.Ledger`.
type branchLedgerRunStub struct {
	mu     sync.Mutex
	runID  string
	ledger *git.Ledger
	regs   []node.RegisterManagedBranchReq
	errs   []string
}

func (s *branchLedgerRunStub) register(req node.RegisterManagedBranchReq) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.regs = append(s.regs, req)
	if err := s.ledger.Register(req.RepoURL, req.Branch, req.BaseSHA, git.BranchKind(req.Kind), req.NodeAddr, req.Epoch); err != nil {
		s.errs = append(s.errs, err.Error())
		return err
	}
	return nil
}

func (s *branchLedgerRunStub) registrations() []node.RegisterManagedBranchReq {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]node.RegisterManagedBranchReq, len(s.regs))
	copy(out, s.regs)
	return out
}

func (s *branchLedgerRunStub) ledgerErrors() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, len(s.errs))
	copy(out, s.errs)
	return out
}

func (s *branchLedgerRunStub) lookup(repoURL, branch string) (git.BranchEntry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ledger.Lookup(repoURL, branch)
}

// branchFenceInvoker routes the in-memory relay to the two actors under test exactly like the Dapr
// invocation table: RunActor.RegisterManagedBranch / OnNodeEvent and NodeActor.AckOutbox /
// TryDispatch.
type branchFenceInvoker struct {
	mu      sync.Mutex
	actor   *node.NodeActor
	actorID string
	runID   string
	run     *branchLedgerRunStub
	events  []node.NodeEventNotification
	methods []string
	// branchGate holds every RunActor.RegisterManagedBranch delivery until the test closes it, so
	// the durable outbox can be observed while the first row is still unacknowledged.
	branchGate chan struct{}
}

func (i *branchFenceInvoker) setActor(a *node.NodeActor) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.actor = a
}

func (i *branchFenceInvoker) nodeActor() *node.NodeActor {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.actor
}

func (i *branchFenceInvoker) recordedMethods() []string {
	i.mu.Lock()
	defer i.mu.Unlock()
	out := make([]string, len(i.methods))
	copy(out, i.methods)
	return out
}

func (i *branchFenceInvoker) recordedEvents() []node.NodeEventNotification {
	i.mu.Lock()
	defer i.mu.Unlock()
	out := make([]node.NodeEventNotification, len(i.events))
	copy(out, i.events)
	return out
}

func (i *branchFenceInvoker) InvokeActor(ctx context.Context, actorType, actorID, method string, payload []byte) ([]byte, error) {
	i.mu.Lock()
	i.methods = append(i.methods, actorType+"/"+method)
	i.mu.Unlock()

	switch {
	case actorType == "RunActor" && actorID == i.runID && method == "RegisterManagedBranch":
		var req node.RegisterManagedBranchReq
		if err := json.Unmarshal(payload, &req); err != nil {
			return nil, err
		}
		if gate := i.branchGate; gate != nil {
			select {
			case <-gate:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		if err := i.run.register(req); err != nil {
			return json.Marshal(map[string]any{"ok": false, "error_code": "CONFLICT", "error_message": err.Error()})
		}
		return json.Marshal(map[string]any{"ok": true})
	case actorType == "RunActor" && actorID == i.runID && method == "OnNodeEvent":
		var ev node.NodeEventNotification
		if err := json.Unmarshal(payload, &ev); err != nil {
			return nil, err
		}
		i.mu.Lock()
		i.events = append(i.events, ev)
		i.mu.Unlock()
		return json.Marshal(map[string]any{"accepted": true})
	case actorType == node.ActorType && actorID == i.actorID && method == "AckOutbox":
		var req protocol.AckOutboxReq
		if err := json.Unmarshal(payload, &req); err != nil {
			return nil, err
		}
		resp, err := i.nodeActor().AckOutbox(ctx, &req)
		if err != nil {
			return nil, err
		}
		return json.Marshal(resp)
	case actorType == node.ActorType && actorID == i.actorID && method == "TryDispatch":
		return json.Marshal(map[string]any{"dispatched": false})
	default:
		return nil, fmt.Errorf("unexpected actor invocation %s/%s/%s", actorType, actorID, method)
	}
}

// branchOutboxRow is the persisted shape of one durable branch-registration row.
type branchOutboxRow struct {
	PendingBranchRegs []node.RegisterManagedBranchReq `json:"pending_branch_regs,omitempty"`
	PendingEventAcks  []node.NodeEventNotification    `json:"pending_event_acks,omitempty"`
}

func readBranchOutbox(t *testing.T, rig *testRig) branchOutboxRow {
	t.Helper()
	rig.sm.mu.Lock()
	raw := append([]byte(nil), rig.sm.persisted["node_actor_v1"]...)
	rig.sm.mu.Unlock()
	require.NotEmpty(t, raw, "node state must be committed")

	var row branchOutboxRow
	require.NoError(t, json.Unmarshal(raw, &row))
	return row
}

// TestNodeActor_AsyncRegisterBranchEnforcesProtectedSourcesAndPrefixWithoutUpwardRPC proves the
// P0-1 fix: a branch registration is validated locally (epoch, protected source, exact ownership,
// base SHA) and delivered through the slice-108 outbox, so the NodeActor turn never performs an
// upward synchronous RunActor RPC.
func TestNodeActor_AsyncRegisterBranchEnforcesProtectedSourcesAndPrefixWithoutUpwardRPC(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	const (
		runID    = "run-108b-local-fence"
		nodeAddr = "worker.fence.local"
		repo     = "https://example.com/fenced.git"
	)
	const registerBudget = 5 * time.Millisecond

	rig := newTestRig(t, runID, nodeAddr)
	bomb := &bombRunNotifier{fakeRunNotifier: rig.runNotify, t: t}
	runStub := &branchLedgerRunStub{runID: runID, ledger: git.NewLedger(git.SourceRef{URL: repo, Branch: "main"})}
	invoker := &branchFenceInvoker{
		actorID:    rig.actorID,
		runID:      runID,
		run:        runStub,
		branchGate: make(chan struct{}),
	}

	bus, err := relay.NewInMemoryBus(relay.NewTurnLockedInvoker(invoker))
	require.NoError(t, err)
	defer bus.Close()

	actor := node.NewNodeActor(node.Options{
		ConfigResolver:    rig.cfg,
		SlotManager:       rig.slots,
		WorkerDispatcher:  rig.workers,
		RunNotifier:       bomb,
		ReminderScheduler: rig.reminders,
		SlotRetryInterval: 50 * time.Millisecond,
		RelayPublisher:    bus,
		Hooks:             sofahooks.New(),
		Domain:            sofahooks.New(),
	})
	actor.SetID(rig.actorID)
	actor.SetStateManager(rig.sm)
	invoker.setActor(actor)

	startReq := baseStartReq(runID, nodeAddr)
	startReq.RepoURL = repo
	startReq.ProtectedSources = []node.SourceRef{{URL: repo, Branch: "main"}}
	startResp, err := actor.StartOrResume(ctx, startReq)
	require.NoError(t, err)
	require.True(t, startResp.Accepted)
	waitBusIdle(t, bus)

	live := readLiveNodeState(t, actor)
	require.Equal(t, uint64(1), live.CurrentEpoch)
	require.Equal(t, []node.SourceRef{{URL: repo, Branch: "main"}}, readCommittedDispatch(t, rig).ProtectedSources,
		"the protected sources must be persisted into the dispatch spec")

	// (1) A protected source branch is rejected locally, before any ownership classification.
	protResp, err := actor.RegisterCheckpointBranch(ctx, &node.RegisterCheckpointBranchReq{
		Epoch: live.CurrentEpoch, RepoURL: repo, Branch: "main", BaseSHA: sha1,
	})
	require.NoError(t, err)
	assert.False(t, protResp.OK)
	assert.Equal(t, "PROTECTED_SOURCE_BRANCH", protResp.ErrorCode)

	// (2) Another node's work_branch is rejected: ownership is compared to the exact
	// git.WorkBranchName output, never to a hand-built prefix.
	foreignBranch := git.WorkBranchName(runID, "worker.someone.else")
	foreignResp, err := actor.RegisterWorkBranch(ctx, &node.RegisterWorkBranchReq{
		Epoch: live.CurrentEpoch, RepoURL: repo, Branch: foreignBranch, BaseSHA: sha1,
	})
	require.NoError(t, err)
	assert.False(t, foreignResp.OK)
	assert.Equal(t, "BRANCH_OWNERSHIP_CONFLICT", foreignResp.ErrorCode)

	// (3) The node's own checkpoint and work branches are accepted in-turn, under the async budget.
	ckptBranch := git.CheckpointBranchName(runID, nodeAddr, live.CurrentEpoch)
	start := time.Now()
	ckptResp, err := actor.RegisterCheckpointBranch(ctx, &node.RegisterCheckpointBranchReq{
		Epoch: live.CurrentEpoch, RepoURL: repo, Branch: ckptBranch, BaseSHA: sha1,
	})
	ckptElapsed := time.Since(start)
	require.NoError(t, err)
	require.True(t, ckptResp.OK, "own checkpoint branch must register locally: %+v", ckptResp)
	assert.Less(t, ckptElapsed, registerBudget, "checkpoint registration must not block on a RunActor turn")

	workBranch := git.WorkBranchName(runID, nodeAddr)
	start = time.Now()
	workResp, err := actor.RegisterWorkBranch(ctx, &node.RegisterWorkBranchReq{
		Epoch: live.CurrentEpoch, RepoURL: repo, Branch: workBranch, BaseSHA: sha1,
	})
	workElapsed := time.Since(start)
	require.NoError(t, err)
	require.True(t, workResp.OK, "own work branch must register locally: %+v", workResp)
	assert.Less(t, workElapsed, registerBudget, "work-branch registration must not block on a RunActor turn")

	// Both rows are durable before the first delivery is acknowledged, so a crash cannot lose them.
	queued := readBranchOutbox(t, rig)
	require.Len(t, queued.PendingBranchRegs, 2, "every accepted registration must be queued durably")

	// Release the delivery gate: the relay delivers both rows to the RunActor and the ack path
	// drains the queue.
	close(invoker.branchGate)
	waitBusIdle(t, bus)

	bomb.mu.Lock()
	inlineBranches := len(bomb.fakeRunNotifier.branches)
	bomb.mu.Unlock()
	assert.Zero(t, inlineBranches, "async mode must never register a branch through RunNotifier")

	drained := readBranchOutbox(t, rig)
	assert.Empty(t, drained.PendingBranchRegs, "the ack path must drain every delivered registration")

	regs := runStub.registrations()
	require.Len(t, regs, 2, "both registrations must reach the RunActor exactly once")
	assert.Equal(t, []string{ckptBranch, workBranch}, []string{regs[0].Branch, regs[1].Branch},
		"branch registrations are FIFO and reach the RunActor before the node event")
	assert.Equal(t, "BRANCH|"+runID+"|"+nodeAddr+"|1|checkpoint_branch|"+ckptBranch, node.BranchOutboxMessageID(regs[0]))

	assert.Empty(t, runStub.ledgerErrors(), "no entry may conflict in the authoritative Run ledger")
	ckptEntry, ok := runStub.lookup(repo, ckptBranch)
	require.True(t, ok, "the checkpoint branch must be registered in the Run ledger")
	assert.Equal(t, git.KindCheckpointBranch, ckptEntry.Kind)
	assert.Equal(t, nodeAddr, ckptEntry.OwnerNode)
	workEntry, ok := runStub.lookup(repo, workBranch)
	require.True(t, ok, "the work branch must be registered in the Run ledger")
	assert.Equal(t, git.KindWorkBranch, workEntry.Kind)
	assert.Equal(t, sha1, workEntry.BaseSHA)

	// Any node event emitted after the registrations carries the branch snapshot, which is how the
	// RunActor converges without one RPC per registration.
	wantSnapshot := []git.BranchEntry{
		{RepoURL: repo, Branch: ckptBranch, BaseSHA: sha1, Kind: git.KindCheckpointBranch, OwnerNode: nodeAddr, Epoch: 1, Registered: true},
		{RepoURL: repo, Branch: workBranch, BaseSHA: sha1, Kind: git.KindWorkBranch, OwnerNode: nodeAddr, Epoch: 1, Registered: true},
	}
	pauseResp, err := actor.PauseNode(ctx, &node.PauseNodeReq{Force: true, Reason: "fence check"})
	require.NoError(t, err)
	assert.Equal(t, wantSnapshot, pauseResp.RegisteredBranches,
		"the pause response must expose the branches the node registered locally")
	waitBusIdle(t, bus)

	events := invoker.recordedEvents()
	require.NotEmpty(t, events, "the node event must still reach the RunActor")
	last := events[len(events)-1]
	assert.Equal(t, wantSnapshot, last.RegisteredBranches)

	// Head-of-line: the branch rows were published before the state event.
	methods := invoker.recordedMethods()
	firstEvent := indexOfString(methods, "RunActor/OnNodeEvent")
	firstBranch := indexOfString(methods, "RunActor/RegisterManagedBranch")
	require.NotEqual(t, -1, firstBranch)
	require.NotEqual(t, -1, firstEvent)
	assert.Less(t, firstBranch, firstEvent, "branch registration must reach the RunActor before the node event")
}

// TestNodeActor_AsyncCandidateBindingRegistersExactCandidateKind covers the slice-108b local fence:
// an async node registers its own candidate ref without an upward RPC, stamps the candidate kind on
// the snapshot, rejects a foreign candidate leaf/epoch locally, and converges the Run ledger kind.
func TestNodeActor_AsyncCandidateBindingRegistersExactCandidateKind(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const (
		runID    = "run-108b-candidate"
		nodeAddr = "worker.fence.candidate"
		repo     = "https://example.com/fenced-candidate.git"
	)
	rig := newTestRig(t, runID, nodeAddr)
	runStub := &branchLedgerRunStub{runID: runID, ledger: git.NewLedger(git.SourceRef{URL: repo, Branch: "main"})}
	invoker := &branchFenceInvoker{
		actorID:    rig.actorID,
		runID:      runID,
		run:        runStub,
		branchGate: make(chan struct{}),
	}
	bus, err := relay.NewInMemoryBus(relay.NewTurnLockedInvoker(invoker))
	require.NoError(t, err)
	defer bus.Close()
	actor := node.NewNodeActor(node.Options{
		Hooks:             sofahooks.New(),
		Domain:            sofahooks.New(),
		ConfigResolver:    rig.cfg,
		SlotManager:       rig.slots,
		WorkerDispatcher:  rig.workers,
		RunNotifier:       rig.runNotify,
		ReminderScheduler: rig.reminders,
		RelayPublisher:    bus,
	})
	actor.SetID(rig.actorID)
	actor.SetStateManager(rig.sm)
	invoker.setActor(actor)

	startReq := baseStartReq(runID, nodeAddr)
	startReq.RepoURL = repo
	startReq.ProtectedSources = []node.SourceRef{{URL: repo, Branch: "main"}}
	startResp, err := actor.StartOrResume(ctx, startReq)
	require.NoError(t, err)
	require.True(t, startResp.Accepted)
	waitBusIdle(t, bus)

	live := readLiveNodeState(t, actor)
	candidate := git.CandidateBranchName(runID, nodeAddr, live.CurrentEpoch)
	resp, err := actor.RegisterWorkBranch(ctx, &node.RegisterWorkBranchReq{
		Epoch: live.CurrentEpoch, RepoURL: repo, Branch: candidate, BaseSHA: sha1,
	})
	require.NoError(t, err)
	require.True(t, resp.OK, "own candidate branch must register locally: %+v", resp)

	mismatched, err := actor.RegisterWorkBranch(ctx, &node.RegisterWorkBranchReq{
		Epoch: live.CurrentEpoch, RepoURL: repo, Branch: git.CandidateBranchName(runID, "worker.someone.else", live.CurrentEpoch), BaseSHA: sha1,
	})
	require.NoError(t, err)
	assert.False(t, mismatched.OK)
	assert.Equal(t, "BRANCH_OWNERSHIP_CONFLICT", mismatched.ErrorCode)

	stale, err := actor.RegisterWorkBranch(ctx, &node.RegisterWorkBranchReq{
		Epoch: live.CurrentEpoch + 1, RepoURL: repo, Branch: git.CandidateBranchName(runID, nodeAddr, live.CurrentEpoch+1), BaseSHA: sha1,
	})
	require.NoError(t, err)
	assert.False(t, stale.OK)
	assert.Equal(t, "STALE_EPOCH", stale.ErrorCode)

	close(invoker.branchGate)
	waitBusIdle(t, bus)
	entry, ok := runStub.lookup(repo, candidate)
	require.True(t, ok)
	assert.Equal(t, git.KindCandidateBranch, entry.Kind)
	assert.Equal(t, nodeAddr, entry.OwnerNode)

	pauseResp, err := actor.PauseNode(ctx, &node.PauseNodeReq{Force: true, Reason: "candidate snapshot"})
	require.NoError(t, err)
	require.Len(t, pauseResp.RegisteredBranches, 1)
	assert.Equal(t, candidate, pauseResp.RegisteredBranches[0].Branch)
	assert.Equal(t, git.KindCandidateBranch, pauseResp.RegisteredBranches[0].Kind)
}
