package run_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	actorcfg "github.com/lonegunmanb/sofa/internal/actor/config"
	"github.com/lonegunmanb/sofa/internal/actor/node"
	"github.com/lonegunmanb/sofa/internal/actor/node/sofahooks"
	"github.com/lonegunmanb/sofa/internal/actor/registry"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/protocol"
	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/internal/worker/daemon"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- QC-004: the failed-node wake must drive the real NodeActor recovery path ------------------

type noopNodeConfigResolver struct{}

func (noopNodeConfigResolver) ResolveForNode(context.Context, *actorcfg.ResolveForNodeReq) (*actorcfg.ResolveForNodeResp, error) {
	return &actorcfg.ResolveForNodeResp{}, nil
}

type noopNodeSlotManager struct{}

func (noopNodeSlotManager) ClaimSlot(context.Context, *registry.ClaimSlotReq) (*registry.ClaimSlotResp, error) {
	return &registry.ClaimSlotResp{Granted: true, LeaseID: "lease-1", LeaseKey: "lease-key-1", ProcessID: "proc-1", AppID: "sofa-worker-1"}, nil
}
func (noopNodeSlotManager) ReleaseSlot(context.Context, *registry.ReleaseSlotReq) (*registry.ReleaseSlotResp, error) {
	return &registry.ReleaseSlotResp{Released: true}, nil
}
func (noopNodeSlotManager) ReportSuspect(context.Context, *registry.ReportSuspectReq) (*registry.ReportSuspectResp, error) {
	return &registry.ReportSuspectResp{}, nil
}

type noopNodeWorkerDispatcher struct{ starts int }

func (d *noopNodeWorkerDispatcher) StartNode(context.Context, string, daemon.StartNodeRequest) (daemon.StartNodeResponse, error) {
	d.starts++
	return daemon.StartNodeResponse{Accepted: true}, nil
}
func (d *noopNodeWorkerDispatcher) AbortNode(context.Context, string, daemon.AbortNodeRequest) (daemon.AbortNodeResponse, error) {
	return daemon.AbortNodeResponse{Aborted: true}, nil
}
func (d *noopNodeWorkerDispatcher) PauseNode(context.Context, string, daemon.PauseNodeRequest) (daemon.PauseNodeResponse, error) {
	return daemon.PauseNodeResponse{Accepted: true}, nil
}

type noopNodeRunNotifier struct{}

func (noopNodeRunNotifier) RegisterManagedBranch(context.Context, node.RegisterManagedBranchReq) error {
	return nil
}
func (noopNodeRunNotifier) NotifyNodeEvent(context.Context, node.NodeEventNotification) protocol.AckVerdict {
	return protocol.AckAccepted
}

type noopNodeReminderScheduler struct{}

func (noopNodeReminderScheduler) RegisterSlotRetryReminder(context.Context, string, string, string, time.Duration, time.Duration) error {
	return nil
}
func (noopNodeReminderScheduler) UnregisterSlotRetryReminder(context.Context, string, string, string) error {
	return nil
}

// realNodeRig is one real NodeActor plus the boundaries the failed-node wake touches.
type realNodeRig struct {
	actor      *node.NodeActor
	workers    *noopNodeWorkerDispatcher
	runID      string
	nodeAddr   string
	epoch      uint64
	checkpoint uint64
}

// newRealNodeRig drives the real NodeActor to a FAILED node holding a QC ledger and one completed
// checkpoint, so a wake can prove it preserves both.
func newRealNodeRig(t *testing.T, runID, nodeAddr string) *realNodeRig {
	t.Helper()
	return newRealNodeRigWithNotifier(t, runID, nodeAddr, noopNodeRunNotifier{})
}

// newRealNodeRigWithNotifier is newRealNodeRig with an explicit Run-notification boundary, so a test
// can route the node's lifecycle events into the real RunActor.
func newRealNodeRigWithNotifier(t *testing.T, runID, nodeAddr string, notifier node.RunNotifier) *realNodeRig {
	t.Helper()
	ctx := context.Background()
	actorID, err := node.EncodeNodeActorID(runID, nodeAddr)
	require.NoError(t, err)
	workers := &noopNodeWorkerDispatcher{}
	a := node.NewNodeActor(node.Options{
		ConfigResolver:    noopNodeConfigResolver{},
		SlotManager:       noopNodeSlotManager{},
		WorkerDispatcher:  workers,
		RunNotifier:       notifier,
		ReminderScheduler: noopNodeReminderScheduler{},
		Hooks:             sofahooks.New(),
		Domain:            sofahooks.New(),
	})
	a.SetID(actorID)
	a.SetStateManager(newMemoryStateManager())

	start, err := a.StartOrResume(ctx, &node.StartOrResumeReq{
		RunID:       runID,
		NodeAddr:    nodeAddr,
		Namespace:   "default",
		RepoURL:     "https://example.com/repo.git",
		BasedSource: "main",
		BaseSHA:     shaBase,
	})
	require.NoError(t, err)
	require.True(t, start.Accepted)
	epoch := start.Epoch

	_, err = a.SaveQCLedgerSnapshot(ctx, &node.SaveQCLedgerSnapshotReq{Epoch: epoch, Snapshot: []byte(`{"ledger":"keep-me"}`)})
	require.NoError(t, err)

	branch := "sofa/ckpt/" + runID + "/" + nodeAddr + "/e1/0001"
	seq, err := a.BeginCheckpoint(ctx, &node.BeginCheckpointReq{
		Epoch: epoch, Branch: branch, InitialSHA: shaBase,
		Diary: session.DiaryInput{Completed: []string{"wake work"}},
	})
	require.NoError(t, err)
	_, err = a.CompleteCheckpoint(ctx, &node.CompleteCheckpointReq{Epoch: epoch, Seq: seq.Seq, FinalSHA: shaW1})
	require.NoError(t, err)

	outcome, err := a.ReportNodeOutcome(ctx, &daemon.NodeOutcomeReport{
		RunID: runID, NodeAddr: nodeAddr, Epoch: epoch,
		Outcome: runner.NodeOutcome{Status: runner.StatusFailed, FailureReason: "boom"},
	})
	require.NoError(t, err)
	require.Equal(t, node.StatusFailed, outcome.Status)
	return &realNodeRig{actor: a, workers: workers, runID: runID, nodeAddr: nodeAddr, epoch: epoch, checkpoint: seq.Seq}
}

// realEnqueueNodeController routes the wake RPC into a real NodeActor while the rest of the
// RunActor's node surface stays on the shared fake, so the assertions cover the production
// NodeActor recovery path rather than a hand-written stub.
type realEnqueueNodeController struct {
	*fakeNodeController
	rig   *realNodeRig
	fail  error
	calls int
}

func (c *realEnqueueNodeController) EnqueueInterjection(ctx context.Context, _, _ string, req *node.EnqueueInterjectionReq) (*node.EnqueueInterjectionResp, error) {
	c.calls++
	if c.fail != nil {
		return nil, c.fail
	}
	return c.rig.actor.EnqueueInterjection(ctx, req)
}

const realWakeHCL = `
worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
}

worker "w2" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W2"
}
`

// failRunNode drives the Run's mirrored view of a node to FAILED through the production event path.
func failRunNode(t *testing.T, h *runHarness, addr string, epoch uint64) {
	t.Helper()
	h.nodeCtrl.mu.Lock()
	rec := h.nodeCtrl.getOrInit(h.runID, addr)
	rec.status = node.StatusFailed
	h.nodeCtrl.mu.Unlock()
	_, err := h.runActor.OnNodeEvent(h.ctx, &node.NodeEventNotification{
		RunID:        h.runID,
		NodeAddr:     addr,
		Epoch:        epoch,
		Status:       node.StatusFailed,
		ErrorMessage: "worker crashed",
		OccurredAt:   time.Now().UTC(),
	})
	require.NoError(t, err)
}

func TestRunActor_WakeFailedNodeUsesRealNodeRecoveryPath(t *testing.T) {
	const (
		runID    = "run-wake-real-node"
		nodeAddr = "worker.w1"
	)
	rig := newRealNodeRig(t, runID, nodeAddr)
	var ctrl *realEnqueueNodeController
	h := startAfterChainRunWithNodeController(t, runID, realWakeHCL, func(f *fakeNodeController) run.NodeController {
		ctrl = &realEnqueueNodeController{fakeNodeController: f, rig: rig}
		return ctrl
	})

	failRunNode(t, h, nodeAddr, rig.epoch)
	failRunNode(t, h, "worker.w2", rig.epoch)
	awaitRunStatus(t, h, run.RunStatusFailed)

	wake, err := h.runActor.WakeFailedNode(h.ctx, &run.WakeFailedNodeReq{NodeAddr: nodeAddr, Reason: "retry w1 only", Epoch: rig.epoch})
	require.NoError(t, err)
	require.True(t, wake.Accepted, "wake response: %+v", wake)
	require.Equal(t, 1, ctrl.calls)
	assert.Empty(t, h.nodeCtrl.snapshot(runID, nodeAddr).resetCalls,
		"a failed-node wake must never take the destructive reset path")

	// The real NodeActor opened a fresh epoch without clearing the recovery state.
	nodeState, err := rig.actor.GetState(h.ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	assert.Greater(t, nodeState.CurrentEpoch, rig.epoch, "the wake must open a fresh epoch")
	ledger, err := rig.actor.LoadQCLedgerSnapshot(h.ctx, &node.LoadQCLedgerSnapshotReq{})
	require.NoError(t, err)
	assert.Equal(t, []byte(`{"ledger":"keep-me"}`), ledger.Snapshot, "the QC ledger must survive the wake")
	require.Len(t, nodeState.Checkpoints, 1, "checkpoint history must survive the wake")
	assert.Equal(t, rig.checkpoint, nodeState.Checkpoints[0].Seq)

	board, err := rig.actor.ListConversation(h.ctx, &node.ListConversationReq{})
	require.NoError(t, err)
	require.NotEmpty(t, board.Entries)
	last := board.Entries[len(board.Entries)-1]
	assert.Equal(t, session.ConversationKindHumanMessage, last.Kind,
		"the operator reason must land on the board as a human message")
	assert.Equal(t, "retry w1 only", last.Text)

	state := afterChainState(t, h)
	assert.Equal(t, run.RunStatusRunning, state.Status, "an accepted wake re-opens the run")
	assert.Empty(t, state.ErrorMessage)
	for _, n := range state.Nodes {
		if n.Address == "worker.w2" {
			assert.Equal(t, node.StatusFailed, n.Status, "a failed sibling must never be resurrected")
		}
	}
	assert.Empty(t, fakeEnqueuedInterjections(h.nodeCtrl, runID, "worker.w2"))
}

func TestRunActor_WakeFailedNodeRejectedByNodeLeavesRunUntouched(t *testing.T) {
	const (
		runID    = "run-wake-node-reject"
		nodeAddr = "worker.w1"
	)
	rig := newRealNodeRig(t, runID, nodeAddr)
	var ctrl *realEnqueueNodeController
	h := startAfterChainRunWithNodeController(t, runID, realWakeHCL, func(f *fakeNodeController) run.NodeController {
		ctrl = &realEnqueueNodeController{fakeNodeController: f, rig: rig}
		return ctrl
	})

	failRunNode(t, h, nodeAddr, rig.epoch)
	awaitRunStatus(t, h, run.RunStatusFailed)
	before := afterChainState(t, h)

	ctrl.fail = errors.New("node actor unavailable")
	wake, err := h.runActor.WakeFailedNode(h.ctx, &run.WakeFailedNodeReq{NodeAddr: nodeAddr, Reason: "retry w1", Epoch: rig.epoch})
	require.NoError(t, err)
	assert.False(t, wake.Accepted)
	require.Equal(t, 1, ctrl.calls, "the wake must be attempted before any run transition")

	after := afterChainState(t, h)
	assert.Equal(t, before.Status, after.Status, "a rejected node wake must not publish a run transition")
	assert.Equal(t, before.ErrorMessage, after.ErrorMessage)
	assert.Equal(t, rig.epoch, mustNodeEpoch(t, rig.actor))
}

func TestRunActor_WakeFailedNodeHonoursManualPause(t *testing.T) {
	const (
		runID    = "run-wake-manual-pause"
		nodeAddr = "worker.w1"
	)
	rig := newRealNodeRig(t, runID, nodeAddr)
	var ctrl *realEnqueueNodeController
	h := startAfterChainRunWithNodeController(t, runID, realWakeHCL, func(f *fakeNodeController) run.NodeController {
		ctrl = &realEnqueueNodeController{fakeNodeController: f, rig: rig}
		return ctrl
	})

	_, err := h.runClient.PauseRun(h.ctx, &run.PauseRunReq{Reason: "operator hold"})
	require.NoError(t, err)
	failRunNode(t, h, nodeAddr, rig.epoch)
	require.True(t, afterChainState(t, h).ManualPaused)

	wake, err := h.runActor.WakeFailedNode(h.ctx, &run.WakeFailedNodeReq{NodeAddr: nodeAddr, Reason: "retry w1", Epoch: rig.epoch})
	require.NoError(t, err)
	assert.False(t, wake.Accepted, "a manually paused run must never be woken by a node event")
	assert.Equal(t, run.ErrCodeInvalidState, wake.ErrorCode)
	assert.Equal(t, 0, ctrl.calls, "a refused wake must never reach the node")
	assert.True(t, afterChainState(t, h).ManualPaused, "manual pause stays authoritative")
	assert.Equal(t, rig.epoch, mustNodeEpoch(t, rig.actor))
}

// nodeRunSummary returns the Run's published record for one node.
func nodeRunSummary(t *testing.T, h *runHarness, addr string) run.NodeRunSummary {
	t.Helper()
	for _, n := range afterChainState(t, h).Nodes {
		if n.Address == addr {
			return n
		}
	}
	t.Fatalf("node %q missing from the run state", addr)
	return run.NodeRunSummary{}
}

// TestRunActor_WakeFailedNodeHonoursNodeLevelPause pins the second half of the pause contract: an
// operator pause placed on the node itself (the Run is not paused) must not be released by a wake,
// and the Run must not be flipped to RUNNING while the target node stays FAILED and unqueued.
func TestRunActor_WakeFailedNodeHonoursNodeLevelPause(t *testing.T) {
	const (
		runID    = "run-wake-node-level-pause"
		nodeAddr = "worker.w1"
	)
	rig := newRealNodeRig(t, runID, nodeAddr)
	var ctrl *realEnqueueNodeController
	h := startAfterChainRunWithNodeController(t, runID, realWakeHCL, func(f *fakeNodeController) run.NodeController {
		ctrl = &realEnqueueNodeController{fakeNodeController: f, rig: rig}
		return ctrl
	})

	failRunNode(t, h, nodeAddr, rig.epoch)
	awaitRunStatus(t, h, run.RunStatusFailed)

	paused, err := rig.actor.PauseNode(h.ctx, &node.PauseNodeReq{Reason: "operator inspecting the node"})
	require.NoError(t, err)
	require.True(t, paused.Paused)
	require.False(t, afterChainState(t, h).ManualPaused, "the Run itself stays unpaused")

	wake, err := h.runActor.WakeFailedNode(h.ctx, &run.WakeFailedNodeReq{NodeAddr: nodeAddr, Reason: "retry w1", Epoch: rig.epoch})
	require.NoError(t, err)
	assert.False(t, wake.Accepted, "a node-level pause must never be released by a wake")
	assert.Equal(t, run.ErrCodeInvalidState, wake.ErrorCode)
	assert.Equal(t, rig.epoch, mustNodeEpoch(t, rig.actor), "a paused node must not open a new epoch")
	assert.Equal(t, run.RunStatusFailed, afterChainState(t, h).Status,
		"the Run must not be re-opened while the target node stayed parked")
}

// TestRunActor_WakeFailedNodeUsesTheSharedNodeEventTransition proves the accepted wake publishes the
// Run/node transition through the same implementation as a worker-driven node event: the retried
// node's stale failure text is cleared, which only the shared transition does.
func TestRunActor_WakeFailedNodeUsesTheSharedNodeEventTransition(t *testing.T) {
	const (
		runID    = "run-wake-shared-transition"
		nodeAddr = "worker.w1"
	)
	rig := newRealNodeRig(t, runID, nodeAddr)
	h := startAfterChainRunWithNodeController(t, runID, realWakeHCL, func(f *fakeNodeController) run.NodeController {
		return &realEnqueueNodeController{fakeNodeController: f, rig: rig}
	})

	failRunNode(t, h, nodeAddr, rig.epoch)
	awaitRunStatus(t, h, run.RunStatusFailed)
	require.Contains(t, nodeRunSummary(t, h, nodeAddr).ErrorMessage, "worker crashed")

	wake, err := h.runActor.WakeFailedNode(h.ctx, &run.WakeFailedNodeReq{NodeAddr: nodeAddr, Reason: "retry w1", Epoch: rig.epoch})
	require.NoError(t, err)
	require.True(t, wake.Accepted, "wake response: %+v", wake)
	assert.Equal(t, run.RunStatusRunning, wake.RunStatus)

	state := afterChainState(t, h)
	assert.Equal(t, run.RunStatusRunning, state.Status)
	assert.Empty(t, state.ErrorMessage)
	retried := nodeRunSummary(t, h, nodeAddr)
	assert.Equal(t, node.StatusQueuedSlot, retried.Status)
	assert.Empty(t, retried.ErrorMessage,
		"the shared node-event transition clears the stale failure text on the retried node")
}

func TestRunActor_WakeFailedNodeRejectsDestructiveConversationClear(t *testing.T) {
	const (
		runID    = "run-wake-clear-conv"
		nodeAddr = "worker.w1"
	)
	rig := newRealNodeRig(t, runID, nodeAddr)
	var ctrl *realEnqueueNodeController
	h := startAfterChainRunWithNodeController(t, runID, realWakeHCL, func(f *fakeNodeController) run.NodeController {
		ctrl = &realEnqueueNodeController{fakeNodeController: f, rig: rig}
		return ctrl
	})
	failRunNode(t, h, nodeAddr, rig.epoch)
	awaitRunStatus(t, h, run.RunStatusFailed)

	wake, err := h.runActor.WakeFailedNode(h.ctx, &run.WakeFailedNodeReq{
		NodeAddr: nodeAddr, Reason: "wipe it", Epoch: rig.epoch, ClearConversation: true,
	})
	require.NoError(t, err)
	assert.False(t, wake.Accepted)
	assert.Equal(t, run.ErrCodeInvalidInput, wake.ErrorCode)
	assert.Equal(t, 0, ctrl.calls, "a destructive clear must be refused before it reaches the node")
	assert.Equal(t, rig.epoch, mustNodeEpoch(t, rig.actor))
	assert.Empty(t, h.nodeCtrl.snapshot(runID, nodeAddr).resetCalls)
}

func mustNodeEpoch(t *testing.T, a *node.NodeActor) uint64 {
	t.Helper()
	state, err := a.GetState(context.Background(), &node.GetNodeStateReq{})
	require.NoError(t, err)
	return state.CurrentEpoch
}

// boardWakeRunNotifier pushes the NodeActor's queued node events into the real RunActor, which is
// exactly the production board-message -> node event notification -> Run wake path.
type boardWakeRunNotifier struct{ h *runHarness }

func (boardWakeRunNotifier) RegisterManagedBranch(context.Context, node.RegisterManagedBranchReq) error {
	return nil
}

func (n boardWakeRunNotifier) NotifyNodeEvent(ctx context.Context, event node.NodeEventNotification) protocol.AckVerdict {
	notice := event
	resp, err := n.h.runActor.OnNodeEvent(ctx, &notice)
	if err != nil || resp == nil || !resp.Accepted || resp.StaleEpoch {
		return protocol.AckStaleOrDeleted
	}
	return protocol.AckAccepted
}

// mustRunDocument serialises the authoritative Run state so an invariance assertion can compare the
// whole document instead of a hand-picked subset of fields.
func mustRunDocument(t *testing.T, h *runHarness) string {
	t.Helper()
	state, err := h.runClient.GetRunState(h.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	data, err := json.Marshal(state)
	require.NoError(t, err)
	return string(data)
}

// TestRunActor_BoardMessageLeavesTheRunUntouchedWhenTheNodeRefusesTheWake is the negative half of the
// board-message path: when the target node stays parked, the Run document must not change at all.
func TestRunActor_BoardMessageLeavesTheRunUntouchedWhenTheNodeRefusesTheWake(t *testing.T) {
	t.Parallel()
	runID := "run-board-notify-refused"
	nodeAddr := "worker.w1"
	h := startAfterChainRunWithNodeController(t, runID, realWakeHCL, func(fc *fakeNodeController) run.NodeController {
		return fc
	})

	for _, addr := range []string{"worker.w1", "worker.w2"} {
		rec := h.nodeCtrl.snapshot(runID, addr)
		h.nodeCtrl.mu.Lock()
		h.nodeCtrl.getOrInit(runID, addr).status = node.StatusFailed
		h.nodeCtrl.mu.Unlock()
		_, err := h.runActor.OnNodeEvent(h.ctx, &node.NodeEventNotification{
			RunID:        runID,
			NodeAddr:     addr,
			Epoch:        rec.epoch,
			Status:       node.StatusFailed,
			ErrorMessage: "worker crashed",
			OccurredAt:   time.Now().UTC(),
		})
		require.NoError(t, err)
	}
	awaitRunStatus(t, h, run.RunStatusFailed)

	actorID, err := node.EncodeNodeActorID(runID, nodeAddr)
	require.NoError(t, err)
	realNode := node.NewNodeActor(node.Options{
		ConfigResolver:    noopNodeConfigResolver{},
		SlotManager:       noopNodeSlotManager{},
		WorkerDispatcher:  &noopNodeWorkerDispatcher{},
		RunNotifier:       boardWakeRunNotifier{h: h},
		ReminderScheduler: noopNodeReminderScheduler{},
		Hooks:             sofahooks.New(),
		Domain:            sofahooks.New(),
	})
	realNode.SetID(actorID)
	realNode.SetStateManager(newMemoryStateManager())
	start, err := realNode.StartOrResume(h.ctx, &node.StartOrResumeReq{
		RunID:       runID,
		NodeAddr:    nodeAddr,
		Namespace:   "default",
		RepoURL:     "https://example.com/repo.git",
		BasedSource: "main",
		BaseSHA:     shaBase,
	})
	require.NoError(t, err)
	require.True(t, start.Accepted)
	outcome, err := realNode.ReportNodeOutcome(h.ctx, &daemon.NodeOutcomeReport{
		RunID: runID, NodeAddr: nodeAddr, Epoch: start.Epoch,
		Outcome: runner.NodeOutcome{Status: runner.StatusFailed, FailureReason: "boom"},
	})
	require.NoError(t, err)
	require.Equal(t, node.StatusFailed, outcome.Status)

	// The operator paused the node itself, so the message is recorded without a wake.
	_, err = realNode.PauseNode(h.ctx, &node.PauseNodeReq{Reason: "operator hold"})
	require.NoError(t, err)
	before := mustRunDocument(t, h)

	_, err = realNode.EnqueueInterjection(h.ctx, &node.EnqueueInterjectionReq{Message: "retry w1"})
	require.NoError(t, err)

	assert.Equal(t, before, mustRunDocument(t, h), "a refused wake must leave the run document byte-identical")
	assert.Equal(t, run.RunStatusFailed, afterChainState(t, h).Status)
	assert.Equal(t, start.Epoch, mustNodeEpoch(t, realNode), "a paused node must not open a new epoch")
}

// TestRunActor_BoardMessageNotificationWakesOnlyTargetFailedNode proves the FAILED-run wake happens
// through the production notification path: a human board message lands on the real NodeActor only,
// the node emits its queued event, and the RunActor revives the targeted node alone.
func TestRunActor_BoardMessageNotificationWakesOnlyTargetFailedNode(t *testing.T) {
	t.Parallel()
	runID := "run-board-notify-wake"
	nodeAddr := "worker.w1"
	h := startAfterChainRunWithNodeController(t, runID, realWakeHCL, func(fc *fakeNodeController) run.NodeController {
		return fc
	})

	failNodeRecord := func(addr string) {
		rec := h.nodeCtrl.snapshot(runID, addr)
		h.nodeCtrl.mu.Lock()
		h.nodeCtrl.getOrInit(runID, addr).status = node.StatusFailed
		h.nodeCtrl.mu.Unlock()
		_, err := h.runActor.OnNodeEvent(h.ctx, &node.NodeEventNotification{
			RunID:        runID,
			NodeAddr:     addr,
			Epoch:        rec.epoch,
			Status:       node.StatusFailed,
			ErrorMessage: "worker crashed",
			OccurredAt:   time.Now().UTC(),
		})
		require.NoError(t, err)
	}
	failNodeRecord("worker.w1")
	failNodeRecord("worker.w2")
	awaitRunStatus(t, h, run.RunStatusFailed)
	w1Failed := h.nodeCtrl.snapshot(runID, "worker.w1")

	// A real NodeActor owns w1 and reports its events straight into the RunActor.
	actorID, err := node.EncodeNodeActorID(runID, nodeAddr)
	require.NoError(t, err)
	workers := &noopNodeWorkerDispatcher{}
	realNode := node.NewNodeActor(node.Options{
		ConfigResolver:    noopNodeConfigResolver{},
		SlotManager:       noopNodeSlotManager{},
		WorkerDispatcher:  workers,
		RunNotifier:       boardWakeRunNotifier{h: h},
		ReminderScheduler: noopNodeReminderScheduler{},
		Hooks:             sofahooks.New(),
		Domain:            sofahooks.New(),
	})
	realNode.SetID(actorID)
	realNode.SetStateManager(newMemoryStateManager())

	start, err := realNode.StartOrResume(h.ctx, &node.StartOrResumeReq{
		RunID:       runID,
		NodeAddr:    nodeAddr,
		Namespace:   "default",
		RepoURL:     "https://example.com/repo.git",
		BasedSource: "main",
		BaseSHA:     shaBase,
	})
	require.NoError(t, err)
	require.True(t, start.Accepted)
	_, err = realNode.SaveQCLedgerSnapshot(h.ctx, &node.SaveQCLedgerSnapshotReq{
		Epoch: start.Epoch, Snapshot: []byte(`{"ledger":"keep-me"}`),
	})
	require.NoError(t, err)
	outcome, err := realNode.ReportNodeOutcome(h.ctx, &daemon.NodeOutcomeReport{
		RunID: runID, NodeAddr: nodeAddr, Epoch: start.Epoch,
		Outcome: runner.NodeOutcome{Status: runner.StatusFailed, FailureReason: "boom"},
	})
	require.NoError(t, err)
	require.Equal(t, node.StatusFailed, outcome.Status)

	// The human posts a single board message; nothing else calls into the RunActor.
	_, err = realNode.EnqueueInterjection(h.ctx, &node.EnqueueInterjectionReq{
		Message: "the flaky test is fixed upstream, retry w1",
	})
	require.NoError(t, err)

	state := afterChainState(t, h)
	assert.Equal(t, run.RunStatusRunning, state.Status, "a board message on a failed node must re-open the run")
	assert.Empty(t, state.ErrorMessage)
	for _, n := range state.Nodes {
		if n.Address == "worker.w2" {
			assert.Equal(t, node.StatusFailed, n.Status, "a failed sibling must never be resurrected by another node's message")
		}
	}
	assert.Equal(t, node.StatusFailed, h.nodeCtrl.snapshot(runID, "worker.w2").status)
	assert.Greater(t, mustNodeEpoch(t, realNode), start.Epoch, "the notified node must advance to a fresh epoch")
	assert.Equal(t, w1Failed.epoch, h.nodeCtrl.snapshot(runID, "worker.w1").epoch,
		"the wake originates on the node, not through a Run-side epoch bump")
	assert.Empty(t, fakeEnqueuedInterjections(h.nodeCtrl, runID, "worker.w1"))
	assert.Empty(t, h.nodeCtrl.snapshot(runID, "worker.w1").resetCalls, "a board-message wake is never a destructive rerun reset")

	ledger, err := realNode.LoadQCLedgerSnapshot(h.ctx, &node.LoadQCLedgerSnapshotReq{})
	require.NoError(t, err)
	assert.Equal(t, []byte(`{"ledger":"keep-me"}`), ledger.Snapshot, "the wake must keep the QC ledger")
}

// deferredRunNotifier forwards node lifecycle events into the real RunActor once the harness exists,
// and records them so a test can prove the authoritative notification was really delivered.
type deferredRunNotifier struct {
	mu     sync.Mutex
	target *runHarness
	events []node.NodeEventNotification
}

func (n *deferredRunNotifier) setTarget(h *runHarness) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.target = h
}

func (n *deferredRunNotifier) deliveredEvents() []node.NodeEventNotification {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]node.NodeEventNotification(nil), n.events...)
}

func (n *deferredRunNotifier) RegisterManagedBranch(context.Context, node.RegisterManagedBranchReq) error {
	return nil
}

func (n *deferredRunNotifier) NotifyNodeEvent(ctx context.Context, event node.NodeEventNotification) protocol.AckVerdict {
	n.mu.Lock()
	n.events = append(n.events, event)
	target := n.target
	n.mu.Unlock()
	if target == nil {
		return protocol.AckAccepted
	}
	notice := event
	resp, err := target.runActor.OnNodeEvent(ctx, &notice)
	if err != nil || resp == nil || !resp.Accepted || resp.StaleEpoch {
		return protocol.AckStaleOrDeleted
	}
	return protocol.AckAccepted
}

// QC-018: the wake's synthetic QUEUED_SLOT publication is only a fallback. The real NodeActor
// dispatches synchronously and notifies the Run with an authoritative RUNNING for the new epoch
// before EnqueueInterjection returns, so publishing QUEUED_SLOT afterwards would regress the Run's
// read model and contradict what the node itself reported.
func TestRunActor_WakeFailedNodeKeepsTheDispatchedNodeStatus(t *testing.T) {
	const (
		runID    = "run-wake-dispatched-status"
		nodeAddr = "worker.w1"
	)
	notifier := &deferredRunNotifier{}
	rig := newRealNodeRigWithNotifier(t, runID, nodeAddr, notifier)
	var ctrl *realEnqueueNodeController
	h := startAfterChainRunWithNodeController(t, runID, realWakeHCL, func(f *fakeNodeController) run.NodeController {
		ctrl = &realEnqueueNodeController{fakeNodeController: f, rig: rig}
		return ctrl
	})
	notifier.setTarget(h)

	failRunNode(t, h, nodeAddr, rig.epoch)
	failRunNode(t, h, "worker.w2", rig.epoch)
	awaitRunStatus(t, h, run.RunStatusFailed)

	wake, err := h.runActor.WakeFailedNode(h.ctx, &run.WakeFailedNodeReq{
		NodeAddr: nodeAddr,
		Reason:   "retry w1 only",
		Epoch:    rig.epoch,
	})
	require.NoError(t, err)
	require.True(t, wake.Accepted, "wake response: %+v", wake)
	require.Equal(t, 1, ctrl.calls)

	var sawRunning bool
	for _, event := range notifier.deliveredEvents() {
		if event.NodeAddr == nodeAddr && event.Status == node.StatusRunning && event.Epoch > rig.epoch {
			sawRunning = true
		}
	}
	require.True(t, sawRunning,
		"premise: the wake must have delivered an authoritative RUNNING notification for the new epoch")

	state := afterChainState(t, h)
	for _, n := range state.Nodes {
		switch n.Address {
		case nodeAddr:
			assert.Equal(t, node.StatusRunning, n.Status,
				"the wake must never regress a dispatched node back to QUEUED_SLOT")
		case "worker.w2":
			assert.Equal(t, node.StatusFailed, n.Status, "a failed sibling must stay failed")
		}
	}
	assert.Equal(t, node.StatusRunning, wake.NodeStatus,
		"the wake response must report the status the node itself published")
	assert.Equal(t, run.RunStatusRunning, wake.RunStatus)
}
