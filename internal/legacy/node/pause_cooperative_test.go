package node_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/legacy/node"
	"github.com/lonegunmanb/sofa/internal/legacy/worker/daemon"
	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var sessionDecisionRequest = session.DecisionRequest{Question: "continue?", Options: []string{"continue"}}

// committedPauseState decodes the fields slice 162 adds to the persisted NodeActor document.
// PausePending is deliberately absent from GetNodeStateResp (blueprint §3.5), so the committed
// JSON is the only observation point available from package node_test.
type committedPauseState struct {
	CurrentEpoch                uint64                             `json:"current_epoch"`
	Status                      node.NodeStatus                    `json:"status"`
	ManualPaused                bool                               `json:"manual_paused"`
	PausePending                bool                               `json:"pause_pending"`
	PendingArbitrationDirective *runner.ArbitrationResumeDirective `json:"pending_arbitration_directive,omitempty"`
	ArbitrationCompleted        bool                               `json:"arbitration_completed"`
}

func readCommittedPauseState(t *testing.T, rig *testRig) committedPauseState {
	t.Helper()
	rig.sm.mu.Lock()
	raw := append([]byte(nil), rig.sm.persisted["node_actor_v1"]...)
	rig.sm.mu.Unlock()
	require.NotEmpty(t, raw, "node state must be committed")
	var doc committedPauseState
	require.NoError(t, json.Unmarshal(raw, &doc))
	return doc
}

// patchCommittedPauseState rewrites one committed field so a test can place the node in a state
// the public RPC surface alone cannot reach (the persisted document is the actor boundary).
func patchCommittedPauseState(t *testing.T, rig *testRig, key string, value any) {
	t.Helper()
	rig.sm.mu.Lock()
	defer rig.sm.mu.Unlock()
	raw := rig.sm.persisted["node_actor_v1"]
	require.NotEmpty(t, raw)
	var doc map[string]any
	require.NoError(t, json.Unmarshal(raw, &doc))
	doc[key] = value
	updated, err := json.Marshal(doc)
	require.NoError(t, err)
	rig.sm.persisted["node_actor_v1"] = updated
}

func lastNodeEvent(t *testing.T, rig *testRig) node.NodeEventNotification {
	t.Helper()
	rig.runNotify.mu.Lock()
	defer rig.runNotify.mu.Unlock()
	require.NotEmpty(t, rig.runNotify.events, "expected at least one delivered node event")
	return rig.runNotify.events[len(rig.runNotify.events)-1]
}

func nodeEventCount(rig *testRig) int {
	rig.runNotify.mu.Lock()
	defer rig.runNotify.mu.Unlock()
	return len(rig.runNotify.events)
}

func snapshotWorkerCalls(rig *testRig) (starts []startNodeCall, aborts []abortNodeCall, pauses []pauseNodeCall) {
	rig.workers.mu.Lock()
	defer rig.workers.mu.Unlock()
	return append([]startNodeCall(nil), rig.workers.startCalls...),
		append([]abortNodeCall(nil), rig.workers.abortCalls...),
		append([]pauseNodeCall(nil), rig.workers.pauseCalls...)
}

func snapshotReleaseCalls(rig *testRig) []registry.ReleaseSlotReq {
	rig.slots.mu.Lock()
	defer rig.slots.mu.Unlock()
	return append([]registry.ReleaseSlotReq(nil), rig.slots.releaseCalls...)
}

func releasedLeaseIDs(calls []registry.ReleaseSlotReq) []string {
	out := make([]string, 0, len(calls))
	for _, c := range calls {
		out = append(out, c.LeaseID)
	}
	return out
}

func releasedLeaseKeys(calls []registry.ReleaseSlotReq) []string {
	out := make([]string, 0, len(calls))
	for _, c := range calls {
		out = append(out, c.LeaseID+"|"+c.LeaseKey)
	}
	return out
}

func dispatchRunningNode(t *testing.T, rig *testRig, runID, nodeAddr string) *node.StartOrResumeResp {
	t.Helper()
	start, err := rig.actor.StartOrResume(context.Background(), baseStartReq(runID, nodeAddr))
	require.NoError(t, err)
	require.Equal(t, node.StatusRunning, start.Status)
	return start
}

func TestPauseNode_RunningSetsPausePendingAndSendsRequest(t *testing.T) {
	ctx := context.Background()
	const runID, nodeAddr = "run-coop-running", "worker.coop"
	rig := newTestRig(t, runID, nodeAddr)
	start := dispatchRunningNode(t, rig, runID, nodeAddr)

	resp, err := rig.actor.PauseNode(ctx, &node.PauseNodeReq{Reason: "hand in"})
	require.NoError(t, err)
	assert.False(t, resp.Paused)
	assert.True(t, resp.PausePending)
	assert.Equal(t, node.StatusRunning, resp.Status)
	assert.Equal(t, start.Epoch, resp.Epoch)

	_, aborts, pauses := snapshotWorkerCalls(rig)
	require.Len(t, pauses, 1)
	assert.Equal(t, start.WorkerAppID, pauses[0].AppID)
	assert.Equal(t, runID, pauses[0].Req.RunID)
	assert.Equal(t, nodeAddr, pauses[0].Req.NodeAddr)
	assert.Equal(t, start.Epoch, pauses[0].Req.Epoch)
	assert.Empty(t, aborts, "a cooperative pause must never abort the worker")

	st, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	assert.Equal(t, node.StatusRunning, st.Status)
	assert.False(t, st.ManualPaused, "PausePending must not set ManualPaused (D7)")

	committed := readCommittedPauseState(t, rig)
	assert.True(t, committed.PausePending)
	assert.Equal(t, node.StatusRunning, committed.Status)
}

func TestPauseNode_RunningIsIdempotentAndResends(t *testing.T) {
	ctx := context.Background()
	const runID, nodeAddr = "run-coop-idem", "worker.coop"
	rig := newTestRig(t, runID, nodeAddr)
	dispatchRunningNode(t, rig, runID, nodeAddr)

	for i := 0; i < 2; i++ {
		resp, err := rig.actor.PauseNode(ctx, &node.PauseNodeReq{Reason: "again"})
		require.NoError(t, err)
		assert.True(t, resp.PausePending)
		assert.Equal(t, node.StatusRunning, resp.Status)
	}

	_, _, pauses := snapshotWorkerCalls(rig)
	assert.Len(t, pauses, 2, "every pause request must resend the epoch-fenced pause_node RPC")
}

func TestPauseNode_RunningStillAllowsCheckpointAndBlobURL(t *testing.T) {
	ctx := context.Background()
	const runID, nodeAddr = "run-coop-blob", "worker.coop"
	store := &fakePresigner{}
	rig := newTestRigWithStore(t, runID, nodeAddr, store)
	start := dispatchRunningNode(t, rig, runID, nodeAddr)

	_, err := rig.actor.PauseNode(ctx, &node.PauseNodeReq{Reason: "hand in"})
	require.NoError(t, err)

	store.reset()
	got, err := rig.actor.MintScopedBlobURL(ctx, &node.MintScopedBlobURLReq{
		Epoch:     start.Epoch,
		Method:    "PUT",
		Key:       daemon.NodeLogBlobKey(runID, nodeAddr, start.Epoch),
		SHA256:    strings.Repeat("a", 64),
		SizeBytes: 1,
	})
	require.NoError(t, err)
	assert.True(t, got.OK, "a pausing session must still be able to upload its logs")
	assert.False(t, got.StaleEpoch)
	assert.Equal(t, 1, store.callCount())
}

func TestPauseNode_ForceKeepsImmediateBehavior(t *testing.T) {
	ctx := context.Background()
	const runID, nodeAddr = "run-coop-force", "worker.coop"
	rig := newTestRig(t, runID, nodeAddr)
	start := dispatchRunningNode(t, rig, runID, nodeAddr)

	resp, err := rig.actor.PauseNode(ctx, &node.PauseNodeReq{Force: true, Reason: "stop now"})
	require.NoError(t, err)
	assert.True(t, resp.Paused)
	assert.False(t, resp.PausePending)
	assert.True(t, resp.AbortedWorker)
	assert.Equal(t, node.StatusPaused, resp.Status)
	assert.Equal(t, start.Epoch+1, resp.Epoch)

	_, aborts, pauses := snapshotWorkerCalls(rig)
	require.Len(t, aborts, 1, "the forced path keeps the old immediate abort")
	assert.Equal(t, start.WorkerAppID, aborts[0].AppID)
	assert.Empty(t, pauses, "the forced path never sends pause_node")
	assert.Contains(t, releasedLeaseIDs(snapshotReleaseCalls(rig)), start.LeaseID,
		"the lease must be released")

	last := lastNodeEvent(t, rig)
	assert.Equal(t, node.StatusPaused, last.Status)
	assert.Equal(t, start.Epoch+1, last.Epoch)
	committed := readCommittedPauseState(t, rig)
	assert.False(t, committed.PausePending)
	assert.True(t, committed.ManualPaused)
}

func TestPauseNode_QueuedSlotGoesPausedAndCancelsClaim(t *testing.T) {
	ctx := context.Background()
	const runID, nodeAddr = "run-coop-queued", "worker.coop"
	rig := newTestRig(t, runID, nodeAddr)
	rig.slots.claimResponses = []registry.ClaimSlotResp{{Granted: false, Reason: "all workers full"}}

	start, err := rig.actor.StartOrResume(ctx, baseStartReq(runID, nodeAddr))
	require.NoError(t, err)
	require.Equal(t, node.StatusQueuedSlot, start.Status)

	st, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	require.NotEmpty(t, st.LeaseKey, "a queued node must hold a pending claim key")

	resp, err := rig.actor.PauseNode(ctx, &node.PauseNodeReq{Reason: "queue pause"})
	require.NoError(t, err)
	assert.True(t, resp.Paused)
	assert.False(t, resp.PausePending)
	assert.Equal(t, node.StatusPaused, resp.Status)

	_, _, pauses := snapshotWorkerCalls(rig)
	assert.Empty(t, pauses, "a queued node has no live worker to pause")

	assert.Contains(t, releasedLeaseKeys(snapshotReleaseCalls(rig)), "|"+st.LeaseKey,
		"the pending claim must be cancelled")
	assert.Contains(t, rig.reminders.unregisteredNames(), node.DefaultSlotRetryReminderName)

	committed := readCommittedPauseState(t, rig)
	assert.Equal(t, node.StatusPaused, committed.Status)
	assert.True(t, committed.ManualPaused)
	assert.False(t, committed.PausePending)
}

func TestPauseNode_WaitingHumanOnlySetsManualPaused(t *testing.T) {
	ctx := context.Background()
	const runID, nodeAddr = "run-coop-human", "worker.coop"
	rig := newTestRig(t, runID, nodeAddr)
	start := dispatchRunningNode(t, rig, runID, nodeAddr)

	st, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	_, err = rig.actor.ReportNodeOutcome(ctx, &daemon.NodeOutcomeReport{
		RunID:     runID,
		NodeAddr:  nodeAddr,
		Epoch:     start.Epoch,
		LeaseID:   st.LeaseID,
		ProcessID: start.WorkerProcessID,
		Outcome:   runner.NodeOutcome{Status: runner.StatusWaitingHuman, PauseReason: "question"},
	})
	require.NoError(t, err)

	resp, err := rig.actor.PauseNode(ctx, &node.PauseNodeReq{Reason: "park it"})
	require.NoError(t, err)
	assert.True(t, resp.Paused)
	assert.False(t, resp.PausePending)
	assert.Equal(t, node.StatusWaitingHuman, resp.Status)

	committed := readCommittedPauseState(t, rig)
	assert.Equal(t, node.StatusWaitingHuman, committed.Status)
	assert.True(t, committed.ManualPaused)
	assert.False(t, committed.PausePending)
}

func TestReportNodeOutcome_PausedHandsInAndReleasesLease(t *testing.T) {
	ctx := context.Background()
	const runID, nodeAddr = "run-coop-handin", "worker.coop"
	rig := newTestRig(t, runID, nodeAddr)
	start := dispatchRunningNode(t, rig, runID, nodeAddr)
	st, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)

	_, err = rig.actor.PauseNode(ctx, &node.PauseNodeReq{Reason: "hand in"})
	require.NoError(t, err)
	eventsBefore := nodeEventCount(rig)

	resp, err := rig.actor.ReportNodeOutcome(ctx, &daemon.NodeOutcomeReport{
		RunID:     runID,
		NodeAddr:  nodeAddr,
		Epoch:     start.Epoch,
		LeaseID:   st.LeaseID,
		ProcessID: start.WorkerProcessID,
		Outcome:   runner.NodeOutcome{Status: runner.StatusPaused},
	})
	require.NoError(t, err)
	assert.True(t, resp.Accepted)
	assert.Equal(t, node.StatusPaused, resp.Status)

	committed := readCommittedPauseState(t, rig)
	assert.Equal(t, node.StatusPaused, committed.Status)
	assert.True(t, committed.ManualPaused)
	assert.False(t, committed.PausePending)
	assert.Equal(t, start.Epoch, committed.CurrentEpoch, "a hand-in must not bump the epoch")

	assert.Contains(t, releasedLeaseIDs(snapshotReleaseCalls(rig)), st.LeaseID)

	assert.Greater(t, nodeEventCount(rig), eventsBefore)
	last := lastNodeEvent(t, rig)
	assert.Equal(t, node.StatusPaused, last.Status)
	assert.Equal(t, start.Epoch, last.Epoch)
}

func TestReportNodeOutcome_PausedWhenNotRunningIsIgnored(t *testing.T) {
	ctx := context.Background()

	// A forced pause bumps the epoch, so a late hand-in still carrying the old epoch is fenced.
	const forceRun, forceNode = "run-coop-ignore-force", "worker.coop"
	forceRig := newTestRig(t, forceRun, forceNode)
	forceStart := dispatchRunningNode(t, forceRig, forceRun, forceNode)
	forced, err := forceRig.actor.PauseNode(ctx, &node.PauseNodeReq{Force: true, Reason: "force"})
	require.NoError(t, err)
	stale, err := forceRig.actor.ReportNodeOutcome(ctx, &daemon.NodeOutcomeReport{
		RunID:    forceRun,
		NodeAddr: forceNode,
		Epoch:    forceStart.Epoch,
		Outcome:  runner.NodeOutcome{Status: runner.StatusPaused},
	})
	require.NoError(t, err)
	assert.True(t, stale.StaleEpoch)
	assert.Equal(t, forced.Epoch, stale.CurrentEpoch)

	// A same-epoch hand-in arriving on a WAITING_HUMAN node must change nothing and emit nothing,
	// instead of falling through to the default FAILED branch.
	const humanRun, humanNode = "run-coop-ignore-human", "worker.coop"
	humanRig := newTestRig(t, humanRun, humanNode)
	humanStart := dispatchRunningNode(t, humanRig, humanRun, humanNode)
	humanState, err := humanRig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	_, err = humanRig.actor.ReportNodeOutcome(ctx, &daemon.NodeOutcomeReport{
		RunID:     humanRun,
		NodeAddr:  humanNode,
		Epoch:     humanStart.Epoch,
		LeaseID:   humanState.LeaseID,
		ProcessID: humanStart.WorkerProcessID,
		Outcome:   runner.NodeOutcome{Status: runner.StatusWaitingHuman, PauseReason: "question"},
	})
	require.NoError(t, err)
	eventsBefore := nodeEventCount(humanRig)

	ignored, err := humanRig.actor.ReportNodeOutcome(ctx, &daemon.NodeOutcomeReport{
		RunID:    humanRun,
		NodeAddr: humanNode,
		Epoch:    humanStart.Epoch,
		Outcome:  runner.NodeOutcome{Status: runner.StatusPaused},
	})
	require.NoError(t, err)
	assert.False(t, ignored.Accepted)
	assert.False(t, ignored.StaleEpoch)
	assert.Equal(t, node.StatusWaitingHuman, ignored.Status)
	assert.Equal(t, eventsBefore, nodeEventCount(humanRig), "an ignored hand-in must emit no event")

	committed := readCommittedPauseState(t, humanRig)
	assert.Equal(t, node.StatusWaitingHuman, committed.Status)
	assert.False(t, committed.ManualPaused)
}

func TestReportNodeOutcome_SucceededClearsPausePending(t *testing.T) {
	ctx := context.Background()
	const runID, nodeAddr = "run-coop-succeeded", "worker.coop"
	rig := newTestRig(t, runID, nodeAddr)
	start := dispatchRunningNode(t, rig, runID, nodeAddr)
	st, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)

	_, err = rig.actor.PauseNode(ctx, &node.PauseNodeReq{Reason: "race"})
	require.NoError(t, err)

	resp, err := rig.actor.ReportNodeOutcome(ctx, &daemon.NodeOutcomeReport{
		RunID:     runID,
		NodeAddr:  nodeAddr,
		Epoch:     start.Epoch,
		LeaseID:   st.LeaseID,
		ProcessID: start.WorkerProcessID,
		Outcome:   runner.NodeOutcome{Status: runner.StatusSucceeded},
	})
	require.NoError(t, err)
	assert.Equal(t, node.StatusSucceeded, resp.Status)
	committed := readCommittedPauseState(t, rig)
	assert.Equal(t, node.StatusSucceeded, committed.Status)
	assert.False(t, committed.PausePending)
}

func TestReportNodeOutcome_WaitingHumanClearsPausePending(t *testing.T) {
	ctx := context.Background()
	const runID, nodeAddr = "run-coop-waiting", "worker.coop"
	rig := newTestRig(t, runID, nodeAddr)
	start := dispatchRunningNode(t, rig, runID, nodeAddr)
	st, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)

	_, err = rig.actor.PauseNode(ctx, &node.PauseNodeReq{Reason: "race"})
	require.NoError(t, err)

	resp, err := rig.actor.ReportNodeOutcome(ctx, &daemon.NodeOutcomeReport{
		RunID:     runID,
		NodeAddr:  nodeAddr,
		Epoch:     start.Epoch,
		LeaseID:   st.LeaseID,
		ProcessID: start.WorkerProcessID,
		Outcome:   runner.NodeOutcome{Status: runner.StatusWaitingHuman, PauseReason: "question"},
	})
	require.NoError(t, err)
	assert.Equal(t, node.StatusWaitingHuman, resp.Status)
	committed := readCommittedPauseState(t, rig)
	assert.Equal(t, node.StatusWaitingHuman, committed.Status)
	assert.False(t, committed.PausePending)
	assert.False(t, committed.ManualPaused, "the RunActor owns the pause flag after a human park")
}

func TestOnWorkerDead_PausePendingBecomesPausedNotRequeued(t *testing.T) {
	ctx := context.Background()
	const runID, nodeAddr = "run-coop-dead", "worker.coop"
	rig := newTestRig(t, runID, nodeAddr)
	start := dispatchRunningNode(t, rig, runID, nodeAddr)
	st, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)

	_, err = rig.actor.PauseNode(ctx, &node.PauseNodeReq{Reason: "hand in"})
	require.NoError(t, err)

	dead, err := rig.actor.OnWorkerDead(ctx, &registry.WorkerDeadNotification{
		LeaseID: st.LeaseID,
		Reason:  "worker crashed",
	})
	require.NoError(t, err)
	assert.True(t, dead.Handled)
	assert.Equal(t, node.StatusPaused, dead.Status)
	assert.Equal(t, start.Epoch+1, dead.Epoch)

	committed := readCommittedPauseState(t, rig)
	assert.Equal(t, node.StatusPaused, committed.Status)
	assert.True(t, committed.ManualPaused)
	assert.False(t, committed.PausePending)

	last := lastNodeEvent(t, rig)
	assert.Equal(t, node.StatusPaused, last.Status)
	assert.Equal(t, start.Epoch+1, last.Epoch)
}

func TestStartOrResume_ClearsPausePending(t *testing.T) {
	ctx := context.Background()
	const runID, nodeAddr = "run-coop-resume", "worker.coop"
	rig := newTestRig(t, runID, nodeAddr)
	dispatchRunningNode(t, rig, runID, nodeAddr)

	_, err := rig.actor.PauseNode(ctx, &node.PauseNodeReq{Reason: "hand in"})
	require.NoError(t, err)
	require.True(t, readCommittedPauseState(t, rig).PausePending)

	req := baseStartReq(runID, nodeAddr)
	req.ForceResume = true
	resumed, err := rig.actor.StartOrResume(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, node.StatusRunning, resumed.Status)
	assert.False(t, readCommittedPauseState(t, rig).PausePending,
		"an explicit resume must drop the pending pause intent")
}

func TestPausePending_StartNodeFailureDoesNotFallBackToQueuedSlot(t *testing.T) {
	ctx := context.Background()
	const runID, nodeAddr = "run-coop-startfail", "worker.coop"
	rig := newTestRig(t, runID, nodeAddr)

	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	rig.workers.startEntered = entered
	rig.workers.startRelease = release
	rig.workers.startErrs = []error{errors.New("worker lost the task")}

	type startResult struct {
		resp *node.StartOrResumeResp
		err  error
	}
	done := make(chan startResult, 1)
	go func() {
		resp, err := rig.actor.StartOrResume(ctx, baseStartReq(runID, nodeAddr))
		done <- startResult{resp: resp, err: err}
	}()

	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("StartNode was never invoked")
	}
	_, err := rig.actor.PauseNode(ctx, &node.PauseNodeReq{Reason: "hand in"})
	require.NoError(t, err)
	close(release)

	select {
	case res := <-done:
		require.NoError(t, res.err)
	case <-time.After(10 * time.Second):
		t.Fatal("dispatch did not finish")
	}

	committed := readCommittedPauseState(t, rig)
	assert.Equal(t, node.StatusPaused, committed.Status,
		"a paused node must not fall back to QUEUED_SLOT when StartNode fails")
	assert.True(t, committed.ManualPaused)
	assert.False(t, committed.PausePending)

	assert.NotContains(t, rig.reminders.registeredNames, node.DefaultSlotRetryReminderName,
		"a paused node must not register a slot retry reminder")
	assert.NotEmpty(t, snapshotReleaseCalls(rig), "the granted claim must be released")
	assert.Equal(t, node.StatusPaused, lastNodeEvent(t, rig).Status)
}

func TestPausePending_DispatchRelockGuardPausesNode(t *testing.T) {
	ctx := context.Background()
	const runID, nodeAddr = "run-coop-relock", "worker.coop"
	rig := newTestRig(t, runID, nodeAddr)

	// The re-lock guard is defensive: it only fires when a pause lands while a dispatch holds a
	// granted claim but the committed status is still RUNNING. Reproduce exactly that window.
	rig.slots.claimHook = func() {
		patchCommittedPauseState(t, rig, "status", string(node.StatusRunning))
		_, pauseErr := rig.actor.PauseNode(ctx, &node.PauseNodeReq{Reason: "relock"})
		require.NoError(t, pauseErr)
	}

	resp, err := rig.actor.StartOrResume(ctx, baseStartReq(runID, nodeAddr))
	require.NoError(t, err)
	assert.Equal(t, node.StatusPaused, resp.Status)

	starts, _, _ := snapshotWorkerCalls(rig)
	assert.Empty(t, starts, "the re-lock guard must pause the node before StartNode")
	assert.NotEmpty(t, snapshotReleaseCalls(rig), "the granted claim must be released")

	committed := readCommittedPauseState(t, rig)
	assert.Equal(t, node.StatusPaused, committed.Status)
	assert.True(t, committed.ManualPaused)
	assert.False(t, committed.PausePending)
	assert.Equal(t, node.StatusPaused, lastNodeEvent(t, rig).Status)
}

func TestReportNodeOutcome_PausedClearsArbitrationDirective(t *testing.T) {
	ctx := context.Background()
	const runID, nodeAddr = "run-coop-arb-pause", "worker.coop"
	rig := newTestRig(t, runID, nodeAddr)

	card, _ := pauseForArbitration(t, rig, runID, nodeAddr, false)
	sub, err := rig.actor.SubmitDecision(ctx, &node.SubmitDecisionReq{
		CardID:         card.CardID,
		SelectedOption: "adopt_expert1",
	})
	require.NoError(t, err)
	require.True(t, sub.Accepted)
	require.NotNil(t, readCommittedPauseState(t, rig).PendingArbitrationDirective)

	resumed, err := rig.actor.StartOrResume(ctx, baseStartReq(runID, nodeAddr))
	require.NoError(t, err)
	require.Equal(t, node.StatusRunning, resumed.Status)
	st, err := rig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)

	_, err = rig.actor.PauseNode(ctx, &node.PauseNodeReq{Reason: "hand in"})
	require.NoError(t, err)
	_, err = rig.actor.ReportNodeOutcome(ctx, &daemon.NodeOutcomeReport{
		RunID:     runID,
		NodeAddr:  nodeAddr,
		Epoch:     resumed.Epoch,
		LeaseID:   st.LeaseID,
		ProcessID: resumed.WorkerProcessID,
		Outcome:   runner.NodeOutcome{Status: runner.StatusPaused},
	})
	require.NoError(t, err)

	committed := readCommittedPauseState(t, rig)
	assert.Equal(t, node.StatusPaused, committed.Status)
	assert.Nil(t, committed.PendingArbitrationDirective,
		"a paused hand-in must consume the arbitration directive like WAITING_HUMAN")
	assert.True(t, committed.ArbitrationCompleted)
}

func TestPauseNode_ForceKeepsArbitrationDirective(t *testing.T) {
	ctx := context.Background()
	const runID, nodeAddr = "run-coop-arb-force", "worker.coop"
	rig := newTestRig(t, runID, nodeAddr)

	card, _ := pauseForArbitration(t, rig, runID, nodeAddr, false)
	sub, err := rig.actor.SubmitDecision(ctx, &node.SubmitDecisionReq{
		CardID:         card.CardID,
		SelectedOption: "adopt_expert2",
	})
	require.NoError(t, err)
	require.True(t, sub.Accepted)

	resumed, err := rig.actor.StartOrResume(ctx, baseStartReq(runID, nodeAddr))
	require.NoError(t, err)
	require.Equal(t, node.StatusRunning, resumed.Status)

	_, err = rig.actor.PauseNode(ctx, &node.PauseNodeReq{Force: true, Reason: "hard stop"})
	require.NoError(t, err)

	assert.NotNil(t, readCommittedPauseState(t, rig).PendingArbitrationDirective,
		"the forced path must keep the directive exactly like OnWorkerDead")
}

func TestSubmitDecisionAndHumanWakeClearPausePending(t *testing.T) {
	ctx := context.Background()

	// Path 1: SubmitDecision auto-resume.
	const decisionRun, decisionNode = "run-coop-submit", "worker.coop"
	submitRig := newTestRig(t, decisionRun, decisionNode)
	submitStart := dispatchRunningNode(t, submitRig, decisionRun, decisionNode)
	submitState, err := submitRig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	parked, err := submitRig.actor.ReportNodeOutcome(ctx, &daemon.NodeOutcomeReport{
		RunID:     decisionRun,
		NodeAddr:  decisionNode,
		Epoch:     submitStart.Epoch,
		LeaseID:   submitState.LeaseID,
		ProcessID: submitStart.WorkerProcessID,
		Outcome: runner.NodeOutcome{
			Status:          runner.StatusWaitingHuman,
			DecisionRequest: &sessionDecisionRequest,
		},
	})
	require.NoError(t, err)
	require.NotNil(t, parked.DecisionCard)
	patchCommittedPauseState(t, submitRig, "pause_pending", true)

	answered, err := submitRig.actor.SubmitDecision(ctx, &node.SubmitDecisionReq{
		CardID:     parked.DecisionCard.CardID,
		AnswerText: "continue",
	})
	require.NoError(t, err)
	assert.True(t, answered.Accepted)
	assert.False(t, readCommittedPauseState(t, submitRig).PausePending,
		"the SubmitDecision auto-resume path must drop the pending pause")

	// Path 2: prepareHumanWakeLocked via a worker-targeted board message on a parked node.
	const wakeRun, wakeNode = "run-coop-humanwake", "worker.coop"
	wakeRig := newTestRig(t, wakeRun, wakeNode)
	wakeStart := dispatchRunningNode(t, wakeRig, wakeRun, wakeNode)
	wakeState, err := wakeRig.actor.GetState(ctx, &node.GetNodeStateReq{})
	require.NoError(t, err)
	_, err = wakeRig.actor.ReportNodeOutcome(ctx, &daemon.NodeOutcomeReport{
		RunID:     wakeRun,
		NodeAddr:  wakeNode,
		Epoch:     wakeStart.Epoch,
		LeaseID:   wakeState.LeaseID,
		ProcessID: wakeStart.WorkerProcessID,
		Outcome: runner.NodeOutcome{
			Status:          runner.StatusWaitingHuman,
			DecisionRequest: &sessionDecisionRequest,
		},
	})
	require.NoError(t, err)
	patchCommittedPauseState(t, wakeRig, "pause_pending", true)

	woken, err := wakeRig.actor.EnqueueInterjection(ctx, &node.EnqueueInterjectionReq{Message: "please continue"})
	require.NoError(t, err)
	assert.True(t, woken.AutoResumed)
	assert.False(t, readCommittedPauseState(t, wakeRig).PausePending,
		"prepareHumanWakeLocked must drop the pending pause")
}
