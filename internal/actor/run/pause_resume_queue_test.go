package run_test

import (
	"context"
	"encoding/json"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/legacy/node"
	"github.com/lonegunmanb/sofa/internal/legacy/worker/daemon"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Slice 164: `ResumeRun` on a PAUSING run queues the resume (`ResumeQueued`) instead of half
// resuming, a pure reducer applies it inside a Reconcile turn, and an ARMED polling trap stops
// polling while the run is paused and re-polls immediately on resume. These Tier 1 tests pin the
// blueprint §3.7 contract.

type pauseResumeQueueAfterStep struct {
	Status           node.NodeStatus `json:"status"`
	Kind             string          `json:"kind"`
	TrapType         string          `json:"trap_type"`
	ArmedAt          time.Time       `json:"armed_at"`
	DeadlineAt       *time.Time      `json:"deadline_at"`
	PollLastAt       time.Time       `json:"poll_last_at"`
	PollReminderName string          `json:"poll_reminder_name"`
	DispatchInFlight bool            `json:"dispatch_in_flight"`
}

type pauseResumeQueueState struct {
	Status             run.RunStatus `json:"status"`
	ManualPaused       bool          `json:"manual_paused"`
	ResumeQueued       bool          `json:"resume_queued"`
	PauseGraceDeadline time.Time     `json:"pause_grace_deadline"`
	PausedAt           time.Time     `json:"paused_at"`
	Nodes              map[string]struct {
		Status     node.NodeStatus             `json:"status"`
		AfterSteps []pauseResumeQueueAfterStep `json:"after_steps"`
	} `json:"nodes"`
	TrapPollReminders map[string]time.Time `json:"trap_poll_reminders"`
}

func pauseResumeQueueStateOf(t *testing.T, h *runHarness) pauseResumeQueueState {
	t.Helper()
	var st pauseResumeQueueState
	require.NoError(t, json.Unmarshal(persistedRunStateRaw(t, h), &st))
	return st
}

// statusRecordingOperatorIndex keeps the status history the OperatorActor index received, so a test
// can prove a transitional PAUSED never reaches /api/v1/runs.
type statusRecordingOperatorIndex struct {
	inner    run.OperatorIndex
	mu       sync.Mutex
	statuses []run.RunStatus
}

func (r *statusRecordingOperatorIndex) UpsertRun(ctx context.Context, req *run.UpsertRunReq) (*run.UpsertRunResp, error) {
	r.mu.Lock()
	r.statuses = append(r.statuses, req.Summary.Status)
	r.mu.Unlock()
	return r.inner.UpsertRun(ctx, req)
}

func (r *statusRecordingOperatorIndex) RemoveRun(ctx context.Context, req *run.RemoveRunReq) (*run.RemoveRunResp, error) {
	return r.inner.RemoveRun(ctx, req)
}

func (r *statusRecordingOperatorIndex) statusSnapshot() []run.RunStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.statuses)
}

// startPauseResumeQueueRun starts a run with a RunOptions hook so a test can observe the
// OperatorActor index writes of the pause/resume sequence.
func startPauseResumeQueueRun(t *testing.T, runID, body string, tune func(*run.RunOptions)) *runHarness {
	t.Helper()
	h := newRunHarnessTunedWithDeps(t, runID, nil, tune)
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": body,
	})
	_, err := h.runClient.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)
	return h
}

// withRecordedOperatorStatuses installs a recording OperatorIndex on the harness options.
func withRecordedOperatorStatuses(rec *statusRecordingOperatorIndex) func(*run.RunOptions) {
	return func(o *run.RunOptions) {
		rec.inner = o.OperatorIndex
		o.OperatorIndex = rec
	}
}

// sendPausedNodeEvent delivers the cooperative hand-in of one worker host.
func sendPausedNodeEvent(t *testing.T, h *runHarness, canonAddr string) {
	t.Helper()
	rec := h.nodeCtrl.snapshot(h.runID, canonAddr)
	h.nodeCtrl.mu.Lock()
	h.nodeCtrl.getOrInit(h.runID, canonAddr).status = node.StatusPaused
	h.nodeCtrl.mu.Unlock()
	_, err := h.runActor.OnNodeEvent(h.ctx, &node.NodeEventNotification{
		RunID:      h.runID,
		NodeAddr:   canonAddr,
		Epoch:      rec.epoch,
		Status:     node.StatusPaused,
		OccurredAt: time.Now().UTC(),
	})
	require.NoError(t, err)
}

func (r *statusRecordingOperatorIndex) has(status run.RunStatus) bool {
	return slices.Contains(r.statusSnapshot(), status)
}

func TestResumeRun_DuringPausingIsQueued(t *testing.T) {
	t.Parallel()
	h := startPauseSingleRun(t, "run-resume-queue-pausing", pauseSingleWorkerHCL)
	require.Equal(t, node.StatusRunning, h.nodeCtrl.snapshot(h.runID, "worker.w1").status)

	pause, err := h.runClient.PauseRun(h.ctx, &run.PauseRunReq{GraceSeconds: intPtr(30)})
	require.NoError(t, err)
	require.Equal(t, run.RunStatusPausing, pause.Status)
	startsBefore := h.nodeCtrl.snapshot(h.runID, "worker.w1").startCalls

	resp, err := h.runClient.ResumeRun(h.ctx, &run.ResumeRunReq{})
	require.NoError(t, err)
	assert.True(t, resp.Queued, "a resume during PAUSING must be queued, not applied")
	assert.False(t, resp.Resumed)
	assert.Equal(t, run.RunStatusPausing, resp.Status)

	st := pauseResumeQueueStateOf(t, h)
	assert.Equal(t, run.RunStatusPausing, st.Status)
	assert.True(t, st.ResumeQueued, "the queued resume must survive the call")
	assert.True(t, st.ManualPaused)
	assert.False(t, st.PauseGraceDeadline.IsZero(),
		"queueing a resume must keep the grace deadline armed so a straggler is still force-terminated")
	assert.Equal(t, startsBefore, h.nodeCtrl.snapshot(h.runID, "worker.w1").startCalls,
		"a queued resume must never dispatch on the calling turn")
}

func TestResumeRun_QueuedResumeAppliesInReconcileAfterNodeHandIn(t *testing.T) {
	t.Parallel()
	rec := &statusRecordingOperatorIndex{}
	h := startPauseResumeQueueRun(t, "run-resume-queue-handin", pauseSingleWorkerHCL, withRecordedOperatorStatuses(rec))
	require.Equal(t, node.StatusRunning, h.nodeCtrl.snapshot(h.runID, "worker.w1").status)

	_, err := h.runClient.PauseRun(h.ctx, &run.PauseRunReq{GraceSeconds: intPtr(30)})
	require.NoError(t, err)
	queued, err := h.runClient.ResumeRun(h.ctx, &run.ResumeRunReq{})
	require.NoError(t, err)
	require.True(t, queued.Queued)
	startsBefore := h.nodeCtrl.snapshot(h.runID, "worker.w1").startCalls
	// Simulate the reminder that the transitional paused window tears down: the resumed run must
	// re-arm it, otherwise a live run would lose its periodic reconcile forever.
	h.remSched.clear()

	sendPausedNodeEvent(t, h, "worker.w1")

	st := pauseResumeQueueStateOf(t, h)
	assert.Equal(t, run.RunStatusRunning, st.Status, "the queued resume must be applied by the reconcile turn")
	assert.False(t, st.ResumeQueued)
	assert.False(t, st.ManualPaused)
	assert.Zero(t, st.PauseGraceDeadline, "a completed resume must clear the grace deadline")
	assert.Zero(t, st.PausedAt)
	rec2 := h.nodeCtrl.snapshot(h.runID, "worker.w1")
	assert.Equal(t, startsBefore+1, rec2.startCalls, "the reset node must be dispatched again")
	assert.Equal(t, node.StatusRunning, st.Nodes["worker.w1"].Status)
	assert.True(t, h.remSched.isRegistered(run.DefaultReconcileReminderName),
		"the applied resume must re-arm the reconcile reminder")

	assert.True(t, rec.has(run.RunStatusRunning))
	assert.False(t, rec.has(run.RunStatusPaused),
		"the transitional PAUSED must never be broadcast when a resume is already queued")
	for _, frame := range runProjectionFrames(h) {
		assert.NotEqual(t, string(run.RunStatusPaused), frame["status"],
			"no run projection frame may announce the transitional PAUSED")
	}
}

func TestResumeRun_QueuedResumeNotAppliedInsideNodeEventCallback(t *testing.T) {
	t.Parallel()
	h := startPauseSingleRun(t, "run-resume-queue-async", pauseSingleWorkerHCL)
	require.Equal(t, node.StatusRunning, h.nodeCtrl.snapshot(h.runID, "worker.w1").status)

	pub := &relayAsyncPublisher{}
	h.useRelayAsyncMode(t, pub, nil, nil)

	pause, err := h.runClient.PauseRun(h.ctx, &run.PauseRunReq{GraceSeconds: intPtr(30)})
	require.NoError(t, err)
	require.Equal(t, run.RunStatusPausing, pause.Status)
	queued, err := h.runClient.ResumeRun(h.ctx, &run.ResumeRunReq{})
	require.NoError(t, err)
	require.True(t, queued.Queued)

	startsBefore := h.nodeCtrl.snapshot(h.runID, "worker.w1").startCalls
	pausesBefore := len(pauseSinglePauseCalls(h, "worker.w1"))
	wakesBefore := len(pub.wakeSnapshot())

	sendPausedNodeEvent(t, h, "worker.w1")

	assert.Equal(t, startsBefore, h.nodeCtrl.snapshot(h.runID, "worker.w1").startCalls,
		"an async reducer turn must never dispatch from the node-event callback")
	assert.Equal(t, pausesBefore, len(pauseSinglePauseCalls(h, "worker.w1")),
		"an async reducer turn must never call back into the NodeActor")
	wakes := pub.wakeSnapshot()
	require.Greater(t, len(wakes), wakesBefore, "the reducer must publish exactly one reconcile wake")
	assert.Contains(t, wakes[len(wakes)-1].Reason, "node_event")
	assert.True(t, pauseResumeQueueStateOf(t, h).ResumeQueued,
		"the queued resume must stay pending until the reconcile turn runs")

	h.pumpAsync(t, "node_event:"+string(node.StatusPaused))

	st := pauseResumeQueueStateOf(t, h)
	assert.Equal(t, run.RunStatusRunning, st.Status)
	assert.False(t, st.ResumeQueued)
	assert.Equal(t, startsBefore+1, h.nodeCtrl.snapshot(h.runID, "worker.w1").startCalls,
		"the follow-up reconcile turn owns the resume dispatch")
}

func TestResumeRun_QueuedResumeAppliesViaReconcileSettle(t *testing.T) {
	t.Parallel()
	rec := &statusRecordingOperatorIndex{}
	h := startPauseResumeQueueRun(t, "run-resume-queue-settle", pauseSingleTwoWorkerHCL, withRecordedOperatorStatuses(rec))
	require.Equal(t, node.StatusRunning, h.nodeCtrl.snapshot(h.runID, "worker.w1").status)
	require.Equal(t, node.StatusRunning, h.nodeCtrl.snapshot(h.runID, "worker.w2").status)

	// worker.w1 finished its work; worker.w2 handed in, so the reconcile paused branch converges.
	setPauseSingleNodeStatus(t, h, "worker.w1", node.StatusSucceeded)
	setPauseSingleNodeStatus(t, h, "worker.w2", node.StatusPaused)
	setPauseSingleFakeNodeStatus(h, "worker.w1", node.StatusSucceeded)
	setPauseSingleFakeNodeStatus(h, "worker.w2", node.StatusPaused)
	patchPauseSingleState(t, h, func(doc map[string]any) {
		doc["status"] = string(run.RunStatusPausing)
		doc["manual_paused"] = true
		doc["resume_queued"] = true
		doc["paused_at"] = h.clock.Now()
	})
	startedW1 := h.nodeCtrl.snapshot(h.runID, "worker.w1").startCalls
	startedW2 := h.nodeCtrl.snapshot(h.runID, "worker.w2").startCalls

	_, err := h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "reminder"})
	require.NoError(t, err)

	st := pauseResumeQueueStateOf(t, h)
	assert.Equal(t, run.RunStatusRunning, st.Status,
		"the settle observed inside the planner must hand the same pass over to the queued resume")
	assert.False(t, st.ResumeQueued)
	assert.Zero(t, st.PausedAt)
	assert.Equal(t, node.StatusSucceeded, st.Nodes["worker.w1"].Status)
	assert.Equal(t, startedW1, h.nodeCtrl.snapshot(h.runID, "worker.w1").startCalls,
		"a succeeded worker must never be restarted by the resume")
	assert.Equal(t, startedW2+1, h.nodeCtrl.snapshot(h.runID, "worker.w2").startCalls,
		"the handed-in worker must be dispatched again")
	assert.True(t, rec.has(run.RunStatusRunning))
}

func TestResumeRun_QueuedResumeAppliesViaAfterChainSettle(t *testing.T) {
	t.Parallel()
	rec := &statusRecordingOperatorIndex{}
	h := startAfterChainRunTuned(t, "run-resume-queue-after-settle", `
action "tool" "publish" {
  tool = go_tool.list.id
}

trap "probe" "gate" {
  tool      = go_tool.list.id
  sandbox   = sandbox.go_env
  pass_on   = ["ready"]
}

worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
  after         = [action.tool.publish, trap.probe.gate]
}
`, withRecordedOperatorStatuses(rec))

	release, _ := blockActionDispatches(h)
	defer close(release)

	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)
	awaitAfterDispatches(t, h, 1)
	host := afterChainNode(t, h, "worker.w1")
	require.Len(t, host.AfterSteps, 2)
	require.Equal(t, node.StatusRunning, host.AfterSteps[0].Status)

	_, err := h.runClient.PauseRun(h.ctx, &run.PauseRunReq{GraceSeconds: intPtr(30)})
	require.NoError(t, err)
	require.Equal(t, run.RunStatusPausing, pauseSingleState(t, h).Status)
	queued, err := h.runClient.ResumeRun(h.ctx, &run.ResumeRunReq{})
	require.NoError(t, err)
	require.True(t, queued.Queued)

	// The last in-flight chain step settles: the after-chain convergence point parks the run and
	// wakes the reconciler, which applies the queued resume in the following pass.
	_, err = h.runActor.OnAfterStepResult(h.ctx, &run.AfterStepResultNotification{
		RunID:        h.runID,
		HostNodeAddr: "worker.w1",
		Epoch:        host.CurrentEpoch,
		StepIndex:    0,
		Succeeded:    true,
	})
	require.NoError(t, err)

	awaitAfterStepStatus(t, h, "worker.w1", 1, node.StatusArmed)
	st := pauseResumeQueueStateOf(t, h)
	assert.Equal(t, run.RunStatusRunning, st.Status)
	assert.False(t, st.ResumeQueued)
	assert.Zero(t, st.PausedAt)
	awaitPolls(t, h, 1)
	assert.False(t, rec.has(run.RunStatusPaused),
		"the after-chain convergence must not broadcast the transitional PAUSED")
}

func TestPauseRun_ClearsQueuedResume(t *testing.T) {
	t.Parallel()
	h := startPauseSingleRun(t, "run-resume-queue-cancel", pauseSingleWorkerHCL)
	require.Equal(t, node.StatusRunning, h.nodeCtrl.snapshot(h.runID, "worker.w1").status)

	_, err := h.runClient.PauseRun(h.ctx, &run.PauseRunReq{GraceSeconds: intPtr(30)})
	require.NoError(t, err)
	queued, err := h.runClient.ResumeRun(h.ctx, &run.ResumeRunReq{})
	require.NoError(t, err)
	require.True(t, queued.Queued)

	again, err := h.runClient.PauseRun(h.ctx, &run.PauseRunReq{})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusPausing, again.Status)
	assert.False(t, pauseResumeQueueStateOf(t, h).ResumeQueued,
		"an operator pause must cancel the queued resume")

	sendPausedNodeEvent(t, h, "worker.w1")

	st := pauseResumeQueueStateOf(t, h)
	assert.Equal(t, run.RunStatusPaused, st.Status, "a cancelled queued resume must never resurrect the run")
	assert.False(t, st.ResumeQueued)
	assert.True(t, st.ManualPaused, "the pause intent stays authoritative once the resume was cancelled")
	assert.Equal(t, node.StatusPaused, st.Nodes["worker.w1"].Status)
}

func TestResumeRun_WhenPausedStillResumesImmediately(t *testing.T) {
	t.Parallel()
	h := startPauseSingleRun(t, "run-resume-queue-paused", pauseSingleWorkerHCL)
	require.Equal(t, node.StatusRunning, h.nodeCtrl.snapshot(h.runID, "worker.w1").status)

	_, err := h.runClient.PauseRun(h.ctx, &run.PauseRunReq{})
	require.NoError(t, err)
	sendPausedNodeEvent(t, h, "worker.w1")
	require.Equal(t, run.RunStatusPaused, pauseSingleState(t, h).Status)
	startsBefore := h.nodeCtrl.snapshot(h.runID, "worker.w1").startCalls

	resp, err := h.runClient.ResumeRun(h.ctx, &run.ResumeRunReq{})
	require.NoError(t, err)
	assert.False(t, resp.Queued, "a PAUSED run resumes immediately")
	assert.True(t, resp.Resumed)
	assert.Equal(t, run.RunStatusRunning, resp.Status)
	assert.Equal(t, run.RunStatusRunning, pauseResumeQueueStateOf(t, h).Status)
	assert.Equal(t, startsBefore+1, h.nodeCtrl.snapshot(h.runID, "worker.w1").startCalls)
}

func TestResumeRun_ClearsDeadlineAndPausedAt(t *testing.T) {
	t.Parallel()
	h := startPauseSingleRun(t, "run-resume-queue-deadline", pauseSingleWorkerHCL)
	require.Equal(t, node.StatusRunning, h.nodeCtrl.snapshot(h.runID, "worker.w1").status)

	_, err := h.runClient.PauseRun(h.ctx, &run.PauseRunReq{GraceSeconds: intPtr(30)})
	require.NoError(t, err)
	sendPausedNodeEvent(t, h, "worker.w1")
	paused := pauseResumeQueueStateOf(t, h)
	require.Equal(t, run.RunStatusPaused, paused.Status)
	require.False(t, paused.PauseGraceDeadline.IsZero())
	require.False(t, paused.PausedAt.IsZero())

	_, err = h.runClient.ResumeRun(h.ctx, &run.ResumeRunReq{})
	require.NoError(t, err)
	resumed := pauseResumeQueueStateOf(t, h)
	assert.Equal(t, run.RunStatusRunning, resumed.Status)
	assert.Zero(t, resumed.PauseGraceDeadline)
	assert.Zero(t, resumed.PausedAt)

	// A fresh pause with no grace must never inherit the expired deadline of the previous session.
	_, err = h.runClient.PauseRun(h.ctx, &run.PauseRunReq{})
	require.NoError(t, err)
	h.clock.Advance(time.Hour)
	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "reminder"})
	require.NoError(t, err)
	for _, call := range pauseSinglePauseCalls(h, "worker.w1") {
		assert.False(t, call.Force, "an expired deadline must never force-terminate the next pause session")
	}
}

func TestResumeRun_DoesNotRestartInFlightAfterAction(t *testing.T) {
	t.Parallel()
	h := startAfterChainRun(t, "run-resume-queue-inflight-action", `
action "tool" "publish" {
  tool = go_tool.list.id
}

worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
  after         = [action.tool.publish]
}
`)

	release, _ := blockActionDispatches(h)
	defer close(release)

	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)
	awaitAfterDispatches(t, h, 1)
	host := afterChainNode(t, h, "worker.w1")
	require.Len(t, host.AfterSteps, 1)
	require.Equal(t, node.StatusRunning, host.AfterSteps[0].Status)
	require.True(t, host.AfterSteps[0].DispatchInFlight)

	_, err := h.runClient.PauseRun(h.ctx, &run.PauseRunReq{Immediate: true})
	require.NoError(t, err)
	_, err = h.runClient.ResumeRun(h.ctx, &run.ResumeRunReq{})
	require.NoError(t, err)

	resumed := afterChainNode(t, h, "worker.w1")
	require.Len(t, resumed.AfterSteps, 1)
	assert.Equal(t, node.StatusRunning, resumed.AfterSteps[0].Status,
		"an in-flight after action must keep its single attempt across pause/resume")
	assert.Equal(t, 1, h.actionDisp.dispatchCount(),
		"the resume must never start a second instance of the same action")

	_, err = h.runActor.OnAfterStepResult(h.ctx, &run.AfterStepResultNotification{
		RunID:        h.runID,
		HostNodeAddr: "worker.w1",
		Epoch:        resumed.CurrentEpoch,
		StepIndex:    0,
		Succeeded:    true,
	})
	require.NoError(t, err)
	settled := afterChainNode(t, h, "worker.w1")
	assert.Equal(t, node.StatusSucceeded, settled.AfterSteps[0].Status,
		"the late callback of the original attempt must settle the step")
}

func TestResumeRun_QueuedSlotAfterStepIsResetToPending(t *testing.T) {
	t.Parallel()
	h := startAfterChainRun(t, "run-resume-queue-queued-slot", `
action "tool" "publish" {
  tool = go_tool.list.id
}

worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
  after         = [action.tool.publish]
}
`)

	release, _ := blockActionDispatches(h)
	defer close(release)

	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)
	awaitAfterDispatches(t, h, 1)
	host := afterChainNode(t, h, "worker.w1")
	require.Len(t, host.AfterSteps, 1)
	require.Equal(t, node.StatusRunning, host.AfterSteps[0].Status)

	// Freeze the step in QUEUED_SLOT with a far-future retry: only a PENDING reset can dispatch it.
	patchPauseSingleState(t, h, func(doc map[string]any) {
		doc["status"] = string(run.RunStatusPaused)
		doc["manual_paused"] = true
		doc["paused_at"] = h.clock.Now()
		step := pauseResumeQueueAfterStepDoc(t, doc, "worker.w1", 0)
		step["status"] = string(node.StatusQueuedSlot)
		step["next_slot_retry_at"] = h.clock.Now().Add(time.Hour)
	})

	_, err := h.runClient.ResumeRun(h.ctx, &run.ResumeRunReq{})
	require.NoError(t, err)

	awaitAfterDispatches(t, h, 2)
	resumed := afterChainNode(t, h, "worker.w1")
	require.Len(t, resumed.AfterSteps, 1)
	assert.Equal(t, node.StatusRunning, resumed.AfterSteps[0].Status,
		"the QUEUED_SLOT lease is released by the pause, so the resume must start a fresh attempt")
	assert.Equal(t, 2, h.actionDisp.dispatchCount(), "the reset step must be dispatched exactly once more")
}

func pauseResumeQueueAfterStepDoc(t *testing.T, doc map[string]any, canon string, index int) map[string]any {
	t.Helper()
	rec := pauseSingleNodeDoc(t, doc, canon)
	steps, ok := rec["after_steps"].([]any)
	require.True(t, ok, "node %s must carry persisted after steps", canon)
	require.Greater(t, len(steps), index)
	step, ok := steps[index].(map[string]any)
	require.True(t, ok, "after step %d of %s must be a JSON object", index, canon)
	return step
}

// armedProbeTrapPauses arms one polling `trap "probe"` step with the given timeout ("" keeps the
// default) and returns the harness plus the registered poll reminder name.
func armedProbeTrapPauses(t *testing.T, runID, timeout string) (*runHarness, string) {
	t.Helper()
	body := `
trap "probe" "gate" {
  tool      = go_tool.list.id
  sandbox   = sandbox.go_env
  pass_on   = ["ready"]
`
	if timeout != "" {
		body += "  timeout = \"" + timeout + "\"\n"
	}
	body += "}\n"
	h := startProbeTrapRun(t, runID, body, "[trap.probe.gate]")
	h.actionDisp.queuePolls(daemon.PollTrapResponse{State: "WAITING", Summary: "checks running"})
	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)
	awaitAfterStepStatus(t, h, "worker.w1", 0, node.StatusArmed)
	awaitPolls(t, h, 1)
	awaitAfterStepSettled(t, h, "worker.w1", 0)
	name := run.TrapPollReminderName("worker.w1", 0, 1)
	awaitReminderRegistered(t, h, name)
	return h, name
}

func TestTrapPoll_ReminderSkippedWhilePausedAndNotUnregistered(t *testing.T) {
	t.Parallel()
	h, name := armedProbeTrapPauses(t, "run-trap-poll-suspend", "")

	cases := []struct {
		name         string
		status       run.RunStatus
		manualPaused bool
	}{
		{name: "pausing", status: run.RunStatusPausing, manualPaused: true},
		{name: "paused", status: run.RunStatusPaused, manualPaused: true},
		{name: "manual_paused_while_running", status: run.RunStatusRunning, manualPaused: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			patchPauseSingleState(t, h, func(doc map[string]any) {
				doc["status"] = string(tc.status)
				doc["manual_paused"] = tc.manualPaused
			})
			pollsBefore := h.actionDisp.pollCount()
			unregistersBefore := len(h.remSched.stepUnregisterSnapshot())

			h.runActor.ReminderCall(name, nil, "", "")

			awaitNoMorePolls(t, h, pollsBefore)
			assert.Equal(t, unregistersBefore, len(h.remSched.stepUnregisterSnapshot()),
				"a suspended poll reminder must stay registered so the resume can re-poll")
			assert.True(t, h.remSched.isRegistered(name))
		})
	}
}

func TestTrapPoll_ReminderUnregisteredWhenRunTerminalOrDeleting(t *testing.T) {
	t.Parallel()
	for _, status := range []run.RunStatus{
		run.RunStatusSucceeded,
		run.RunStatusFailed,
		run.RunStatusDeleting,
	} {
		t.Run(string(status), func(t *testing.T) {
			h, name := armedProbeTrapPauses(t, "run-trap-poll-teardown-"+string(status), "")
			patchPauseSingleState(t, h, func(doc map[string]any) {
				doc["status"] = string(status)
				doc["manual_paused"] = true
			})

			h.runActor.ReminderCall(name, nil, "", "")

			assert.False(t, h.remSched.isRegistered(name),
				"a terminal or deleting run must tear its poll reminders down even while ManualPaused")
			assert.Contains(t, h.remSched.stepUnregisterSnapshot(), name)
		})
	}
}

func TestTrapPoll_ReconcileReminderStillUnregisteredWhenPaused(t *testing.T) {
	t.Parallel()
	h, _ := armedProbeTrapPauses(t, "run-trap-poll-reconcile-unregister", "")
	require.NoError(t, h.remSched.EnsureReconcileReminder(h.ctx, run.RunActorType, h.runID,
		run.DefaultReconcileReminderName, time.Minute, time.Minute))
	patchPauseSingleState(t, h, func(doc map[string]any) {
		doc["status"] = string(run.RunStatusPaused)
		doc["manual_paused"] = true
	})
	before := h.remSched.reconcileUnregisters()

	h.runActor.ReminderCall(run.DefaultReconcileReminderName, nil, "", "")

	assert.Greater(t, h.remSched.reconcileUnregisters(), before,
		"the paused-run teardown of the reconcile reminder is unchanged")
	assert.False(t, h.remSched.isRegistered(run.DefaultReconcileReminderName))
}

func TestTrapPoll_ResumePollsImmediately(t *testing.T) {
	t.Parallel()
	h, name := armedProbeTrapPauses(t, "run-trap-poll-resume", "")

	armed := afterChainNode(t, h, "worker.w1")
	require.Len(t, armed.AfterSteps, 1)
	require.NotZero(t, pauseResumeQueueStateOf(t, h).TrapPollReminders["worker.w1"],
		"the armed step must have registered its poll reminder before the pause")

	_, err := h.runClient.PauseRun(h.ctx, &run.PauseRunReq{})
	require.NoError(t, err)
	require.Equal(t, run.RunStatusPaused, pauseSingleState(t, h).Status)
	pollsBefore := h.actionDisp.pollCount()

	registrationsBefore := len(h.remSched.periodicSnapshot())
	_, err = h.runClient.ResumeRun(h.ctx, &run.ResumeRunReq{})
	require.NoError(t, err)

	registrations := h.remSched.periodicSnapshot()
	require.Greater(t, len(registrations), registrationsBefore,
		"the resume must re-register the poll reminder")
	var immediate bool
	for _, call := range registrations[registrationsBefore:] {
		if call.name == name && call.due == 0 {
			immediate = true
		}
	}
	assert.True(t, immediate,
		"a resumed poll must be due immediately (due=0), not one cadence later")
	awaitPolls(t, h, pollsBefore+1)
	assert.NotZero(t, pauseResumeQueueStateOf(t, h).TrapPollReminders["worker.w1"],
		"the due marker must be rewritten by the re-registration")
}

func TestTrapPoll_PausedDurationNotCountedTowardsTimeout(t *testing.T) {
	t.Parallel()
	h, _ := armedProbeTrapPauses(t, "run-trap-poll-pause-timeout", "10m")

	armed := afterChainNode(t, h, "worker.w1")
	require.Len(t, armed.AfterSteps, 1)
	t0 := armed.AfterSteps[0].ArmedAt
	require.NotZero(t, t0)
	require.NotNil(t, armed.AfterSteps[0].DeadlineAt)
	require.Equal(t, t0.Add(10*time.Minute), *armed.AfterSteps[0].DeadlineAt)

	h.clock.Advance(5 * time.Minute)
	_, err := h.runClient.PauseRun(h.ctx, &run.PauseRunReq{})
	require.NoError(t, err)
	require.Equal(t, run.RunStatusPaused, pauseSingleState(t, h).Status)

	h.clock.Advance(25 * time.Minute)
	_, err = h.runClient.ResumeRun(h.ctx, &run.ResumeRunReq{})
	require.NoError(t, err)

	resumed := afterChainNode(t, h, "worker.w1")
	require.Len(t, resumed.AfterSteps, 1)
	assert.Equal(t, node.StatusArmed, resumed.AfterSteps[0].Status,
		"the paused window must not consume the trap timeout")
	require.NotNil(t, resumed.AfterSteps[0].DeadlineAt)
	assert.Equal(t, t0.Add(25*time.Minute), resumed.AfterSteps[0].ArmedAt)
	assert.Equal(t, t0.Add(35*time.Minute), *resumed.AfterSteps[0].DeadlineAt)
	st := pauseResumeQueueStateOf(t, h)
	assert.Equal(t, run.RunStatusRunning, st.Status)
	assert.False(t, st.ResumeQueued)
}
