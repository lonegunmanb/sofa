package run_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/legacy/node"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Slice 163: `RunActor.PauseRun` collapsed the `planned` / `immediate` pair into ONE cooperative
// semantics plus an explicit `Immediate` force path. These Tier 1 tests pin the blueprint §3.8
// contract: grace bookkeeping, force propagation, merge-ticket preservation and the optimistic
// `PAUSING` → `PAUSED` settle that no longer waits for a reconcile tick.

func intPtr(v int) *int { return &v }

const pauseSingleWorkerHCL = `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
}
`

const pauseSingleTwoWorkerHCL = `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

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

const pauseSingleWorkerAndMergeHCL = `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
}

merge "local_int" {
  upstream = source.project
  sources  = [worker.w1]
}
`

func startPauseSingleRun(t *testing.T, runID, hcl string) *runHarness {
	t.Helper()
	h := newRunHarness(t, runID)
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": hcl,
	})
	_, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)
	return h
}

// pauseSingleStateDoc reads the persisted RunActor document so a test can assert the pause session
// bookkeeping and mutate records no HCL plan can produce directly.
func pauseSingleStateDoc(t *testing.T, h *runHarness) map[string]any {
	t.Helper()
	var doc map[string]any
	require.NoError(t, json.Unmarshal(persistedRunStateRaw(t, h), &doc))
	return doc
}

func patchPauseSingleState(t *testing.T, h *runHarness, mutate func(doc map[string]any)) {
	t.Helper()
	doc := pauseSingleStateDoc(t, h)
	mutate(doc)
	raw, err := json.Marshal(doc)
	require.NoError(t, err)
	setPersistedRunStateRaw(t, h, raw)
}

type pauseSingleRunState struct {
	Status             run.RunStatus `json:"status"`
	ManualPaused       bool          `json:"manual_paused"`
	PauseGraceDeadline time.Time     `json:"pause_grace_deadline"`
	PausedAt           time.Time     `json:"paused_at"`
	Nodes              map[string]struct {
		Status          node.NodeStatus   `json:"status"`
		EnqueuedSources map[string]string `json:"enqueued_sources"`
		MergeCandidates map[string]any    `json:"merge_candidates"`
	} `json:"nodes"`
}

func pauseSingleState(t *testing.T, h *runHarness) pauseSingleRunState {
	t.Helper()
	var st pauseSingleRunState
	require.NoError(t, json.Unmarshal(persistedRunStateRaw(t, h), &st))
	return st
}

func pauseSingleNodeDoc(t *testing.T, doc map[string]any, canon string) map[string]any {
	t.Helper()
	nodes, ok := doc["nodes"].(map[string]any)
	require.True(t, ok, "run state must carry a nodes map")
	rec, ok := nodes[canon].(map[string]any)
	require.True(t, ok, "node %s must be persisted", canon)
	return rec
}

func setPauseSingleNodeStatus(t *testing.T, h *runHarness, canon string, status node.NodeStatus) {
	t.Helper()
	patchPauseSingleState(t, h, func(doc map[string]any) {
		pauseSingleNodeDoc(t, doc, canon)["status"] = string(status)
	})
}

func setPauseSingleFakeNodeStatus(h *runHarness, canon string, status node.NodeStatus) {
	h.nodeCtrl.mu.Lock()
	h.nodeCtrl.getOrInit(h.runID, canon).status = status
	h.nodeCtrl.mu.Unlock()
}

func pauseSinglePauseCalls(h *runHarness, canon string) []node.PauseNodeReq {
	return h.nodeCtrl.snapshot(h.runID, canon).pauseCalls
}

func TestPauseRun_NoInFlightGoesStraightToPaused(t *testing.T) {
	t.Parallel()
	h := startPauseSingleRun(t, "run-pause-single-pending", pauseSingleWorkerHCL)
	setPauseSingleNodeStatus(t, h, "worker.w1", node.StatusPending)

	resp, err := h.runClient.PauseRun(h.ctx, &run.PauseRunReq{})
	require.NoError(t, err)
	require.Empty(t, resp.ErrorCode)
	assert.Equal(t, run.RunStatusPaused, resp.Status)
	assert.True(t, resp.Paused)

	st := pauseSingleState(t, h)
	assert.Equal(t, run.RunStatusPaused, st.Status)
	assert.True(t, st.ManualPaused)
	assert.Zero(t, st.PauseGraceDeadline, "a pause without grace must never leave a deadline behind")
	assert.Empty(t, pauseSinglePauseCalls(h, "worker.w1"),
		"a PENDING node holds no slot, so it must not be asked to hand in work")
}

func TestPauseRun_RunningWorkerGetsCooperativeRequestAndRunGoesPausing(t *testing.T) {
	t.Parallel()
	h := startPauseSingleRun(t, "run-pause-single-running", pauseSingleWorkerHCL)
	require.Equal(t, node.StatusRunning, h.nodeCtrl.snapshot(h.runID, "worker.w1").status)

	resp, err := h.runClient.PauseRun(h.ctx, &run.PauseRunReq{Reason: "operator"})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusPausing, resp.Status)
	assert.True(t, resp.Paused)

	calls := pauseSinglePauseCalls(h, "worker.w1")
	require.Len(t, calls, 1)
	assert.False(t, calls[0].Force, "a plain Pause must ask in cooperatively, never force")
	assert.Equal(t, "operator", calls[0].Reason)
	assert.Equal(t, run.RunStatusPausing, pauseSingleState(t, h).Status)
}

func TestPauseRun_QueuedSlotWorkerPausedImmediately(t *testing.T) {
	t.Parallel()
	h := startPauseSingleRun(t, "run-pause-single-queued", pauseSingleWorkerHCL)
	setPauseSingleNodeStatus(t, h, "worker.w1", node.StatusQueuedSlot)
	setPauseSingleFakeNodeStatus(h, "worker.w1", node.StatusQueuedSlot)

	resp, err := h.runClient.PauseRun(h.ctx, &run.PauseRunReq{})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusPaused, resp.Status,
		"a queued (not yet started) worker is paused synchronously")
	assert.Equal(t, node.StatusPaused, pauseSingleState(t, h).Nodes["worker.w1"].Status)
}

func TestPauseRun_ImmediateForcesEverything(t *testing.T) {
	t.Parallel()
	h := startPauseSingleRun(t, "run-pause-single-force", pauseSingleWorkerAndMergeHCL)
	setPauseSingleNodeStatus(t, h, "merge.local_int", node.StatusRunning)
	patchPauseSingleState(t, h, func(doc map[string]any) {
		rec := pauseSingleNodeDoc(t, doc, "merge.local_int")
		rec["repo_url"] = "https://github.com/example/sofa.git"
		rec["target_branch"] = "sofa/run-pause-single-force/merge.local_int"
		rec["enqueued_sources"] = map[string]any{"worker.w1": "ENQUEUED"}
	})

	resp, err := h.runClient.PauseRun(h.ctx, &run.PauseRunReq{Immediate: true, Reason: "stop now"})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusPaused, resp.Status)

	calls := pauseSinglePauseCalls(h, "worker.w1")
	require.Len(t, calls, 1)
	assert.True(t, calls[0].Force, "Pause Immediate must force-terminate the running worker")

	cancels := h.mergeCtrl.cancelSnapshots()
	require.Len(t, cancels, 1)
	assert.Equal(t, "pause:force", cancels[0].Reason)
	assert.Equal(t, "merge.local_int", cancels[0].MergeNodeAddr)

	st := pauseSingleState(t, h)
	assert.Equal(t, run.RunStatusPaused, st.Status)
	assert.Empty(t, st.Nodes["merge.local_int"].EnqueuedSources,
		"the forced path drops the cancelled non-MERGED candidate")
}

func TestPauseRun_ImmediateUpgradesPausing(t *testing.T) {
	t.Parallel()
	h := startPauseSingleRun(t, "run-pause-single-upgrade", pauseSingleWorkerHCL)

	first, err := h.runClient.PauseRun(h.ctx, &run.PauseRunReq{})
	require.NoError(t, err)
	require.Equal(t, run.RunStatusPausing, first.Status)

	second, err := h.runClient.PauseRun(h.ctx, &run.PauseRunReq{Immediate: true})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusPaused, second.Status)

	calls := pauseSinglePauseCalls(h, "worker.w1")
	require.Len(t, calls, 2)
	assert.False(t, calls[0].Force)
	assert.True(t, calls[1].Force, "a re-entrant Pause Immediate must escalate the cooperative pause")
}

func TestPauseRun_NonForceDoesNotCancelMergeTickets(t *testing.T) {
	t.Parallel()
	h := startPauseSingleRun(t, "run-pause-single-merge-keep", pauseSingleWorkerAndMergeHCL)
	patchPauseSingleState(t, h, func(doc map[string]any) {
		rec := pauseSingleNodeDoc(t, doc, "merge.local_int")
		rec["status"] = string(node.StatusRunning)
		rec["repo_url"] = "https://github.com/example/sofa.git"
		rec["target_branch"] = "sofa/run-pause-single-merge-keep/merge.local_int"
		rec["enqueued_sources"] = map[string]any{"worker.w1": "ENQUEUED"}
		rec["merge_candidates"] = map[string]any{
			"worker.w1": map[string]any{"source_epoch": 1, "state": "ENQUEUED"},
		}
	})

	resp, err := h.runClient.PauseRun(h.ctx, &run.PauseRunReq{})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusPausing, resp.Status,
		"an enqueued merge ticket still counts as in-flight work (design D10)")
	assert.Empty(t, h.mergeCtrl.cancelSnapshots(),
		"a cooperative pause must never cancel a queued merge ticket")
	assert.NotEmpty(t, pauseSingleState(t, h).Nodes["merge.local_int"].EnqueuedSources)
}

func TestPauseRun_PositiveGraceStoresDeadline(t *testing.T) {
	t.Parallel()
	h := startPauseSingleRun(t, "run-pause-single-grace", pauseSingleWorkerHCL)
	start := h.clock.Now()

	resp, err := h.runClient.PauseRun(h.ctx, &run.PauseRunReq{GraceSeconds: intPtr(30)})
	require.NoError(t, err)
	require.Equal(t, run.RunStatusPausing, resp.Status)
	assert.True(t, pauseSingleState(t, h).PauseGraceDeadline.Equal(start.Add(30*time.Second)))

	// A re-entrant pause without arguments keeps the deadline of the current pause session.
	_, err = h.runClient.PauseRun(h.ctx, &run.PauseRunReq{})
	require.NoError(t, err)
	assert.True(t, pauseSingleState(t, h).PauseGraceDeadline.Equal(start.Add(30*time.Second)),
		"re-entering PAUSING without grace must keep the running deadline")

	// A newer grace value wins.
	h.clock.Advance(5 * time.Second)
	_, err = h.runClient.PauseRun(h.ctx, &run.PauseRunReq{GraceSeconds: intPtr(60)})
	require.NoError(t, err)
	assert.True(t, pauseSingleState(t, h).PauseGraceDeadline.Equal(h.clock.Now().Add(60*time.Second)),
		"the newest grace_seconds must replace the previous deadline")
}

func TestPauseRun_InvalidGraceAndImmediateRejected(t *testing.T) {
	t.Parallel()
	h := startPauseSingleRun(t, "run-pause-single-invalid", pauseSingleWorkerHCL)

	for _, tc := range []struct {
		name    string
		req     *run.PauseRunReq
		message string
	}{
		{
			name:    "negative grace",
			req:     &run.PauseRunReq{GraceSeconds: intPtr(-1)},
			message: "invalid grace_seconds -1 (must be > 0)",
		},
		{
			name:    "zero grace",
			req:     &run.PauseRunReq{GraceSeconds: intPtr(0)},
			message: "invalid grace_seconds 0 (must be > 0)",
		},
		{
			name:    "immediate and grace",
			req:     &run.PauseRunReq{Immediate: true, GraceSeconds: intPtr(30)},
			message: "immediate and grace_seconds are mutually exclusive",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := h.runClient.PauseRun(h.ctx, tc.req)
			require.EqualError(t, err, tc.message)

			st := pauseSingleState(t, h)
			assert.Equal(t, run.RunStatusRunning, st.Status, "a rejected pause must not touch the run")
			assert.False(t, st.ManualPaused)
			assert.Empty(t, pauseSinglePauseCalls(h, "worker.w1"))
		})
	}
}

func TestPauseRun_FreshPauseClearsStaleDeadline(t *testing.T) {
	t.Parallel()
	h := startPauseSingleRun(t, "run-pause-single-stale", pauseSingleWorkerHCL)
	// A stale deadline from a previous pause session must never leak into the next one (D14).
	patchPauseSingleState(t, h, func(doc map[string]any) {
		doc["pause_grace_deadline"] = h.clock.Now().Add(-time.Minute).Format(time.RFC3339Nano)
	})

	_, err := h.runClient.PauseRun(h.ctx, &run.PauseRunReq{})
	require.NoError(t, err)
	assert.Zero(t, pauseSingleState(t, h).PauseGraceDeadline,
		"a fresh pause without grace must clear any stale deadline")
}

func TestPauseRun_ReenteringPausingKeepsDeadline(t *testing.T) {
	t.Parallel()
	h := startPauseSingleRun(t, "run-pause-single-keep-deadline", pauseSingleWorkerHCL)

	_, err := h.runClient.PauseRun(h.ctx, &run.PauseRunReq{GraceSeconds: intPtr(30)})
	require.NoError(t, err)
	first := pauseSingleState(t, h)
	require.Equal(t, run.RunStatusPausing, first.Status)
	require.False(t, first.PauseGraceDeadline.IsZero())

	_, err = h.runClient.PauseRun(h.ctx, &run.PauseRunReq{})
	require.NoError(t, err)
	assert.True(t, pauseSingleState(t, h).PauseGraceDeadline.Equal(first.PauseGraceDeadline))
}

func TestPauseRun_SkipsHostsWithIncompleteAfterChain(t *testing.T) {
	t.Parallel()
	h := startPauseSingleRun(t, "run-pause-single-after-host", pauseSingleWorkerHCL)
	// A host whose own work finished and is only projected as RUNNING because its `after` chain is
	// still outstanding must never receive a pause request.
	patchPauseSingleState(t, h, func(doc map[string]any) {
		rec := pauseSingleNodeDoc(t, doc, "worker.w1")
		rec["status"] = string(node.StatusRunning)
		rec["after_steps"] = []any{
			map[string]any{"index": 0, "address": "action.tool.publish", "kind": "action", "status": string(node.StatusPending)},
		}
	})

	_, err := h.runClient.PauseRun(h.ctx, &run.PauseRunReq{})
	require.NoError(t, err)
	assert.Empty(t, pauseSinglePauseCalls(h, "worker.w1"),
		"a finished host that only waits on its after chain holds no worker execution to pause")
}

func TestPauseRun_NonForceSettlesWhenOnlyQueuedNodesRemain(t *testing.T) {
	t.Parallel()
	h := startPauseSingleRun(t, "run-pause-single-settle", pauseSingleWorkerHCL)
	setPauseSingleNodeStatus(t, h, "worker.w1", node.StatusQueuedSlot)
	setPauseSingleFakeNodeStatus(h, "worker.w1", node.StatusQueuedSlot)

	resp, err := h.runClient.PauseRun(h.ctx, &run.PauseRunReq{})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusPaused, resp.Status,
		"the pause must settle in the same call instead of waiting for a reconcile tick")
	assert.Equal(t, run.RunStatusPaused, pauseSingleState(t, h).Status)
}

func TestPauseRun_IsIdempotent(t *testing.T) {
	t.Parallel()
	h := startPauseSingleRun(t, "run-pause-single-idempotent", pauseSingleWorkerHCL)

	first, err := h.runClient.PauseRun(h.ctx, &run.PauseRunReq{})
	require.NoError(t, err)
	second, err := h.runClient.PauseRun(h.ctx, &run.PauseRunReq{})
	require.NoError(t, err)

	assert.Equal(t, first.Status, second.Status)
	assert.Empty(t, second.ErrorCode)
	assert.Equal(t, run.RunStatusPausing, second.Status)
}

func TestPauseRun_NodeHandInSettlesRunPaused(t *testing.T) {
	t.Parallel()
	h := startPauseSingleRun(t, "run-pause-single-handin", pauseSingleWorkerHCL)

	_, err := h.runClient.PauseRun(h.ctx, &run.PauseRunReq{})
	require.NoError(t, err)
	rec := h.nodeCtrl.snapshot(h.runID, "worker.w1")

	_, err = h.runActor.OnNodeEvent(h.ctx, &node.NodeEventNotification{
		RunID:      h.runID,
		NodeAddr:   "worker.w1",
		Epoch:      rec.epoch,
		Status:     node.StatusPaused,
		OccurredAt: time.Now().UTC(),
	})
	require.NoError(t, err)

	resp, err := h.runClient.GetRunState(h.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusPaused, resp.Status,
		"a node handing in its work must settle the run without a reconcile")
}

// TestPauseRun_WaitsForEveryInFlightWorkerToHandIn pins the D8 rule: a cooperative pause settles
// only once EVERY in-flight worker has handed its work in, no matter how the hand-ins interleave.
func TestPauseRun_WaitsForEveryInFlightWorkerToHandIn(t *testing.T) {
	t.Parallel()
	h := startPauseSingleRun(t, "run-pause-single-two-workers", pauseSingleTwoWorkerHCL)
	require.Equal(t, node.StatusRunning, h.nodeCtrl.snapshot(h.runID, "worker.w1").status)
	require.Equal(t, node.StatusRunning, h.nodeCtrl.snapshot(h.runID, "worker.w2").status)

	_, err := h.runClient.PauseRun(h.ctx, &run.PauseRunReq{})
	require.NoError(t, err)
	require.Equal(t, run.RunStatusPausing, pauseSingleState(t, h).Status)

	w1 := h.nodeCtrl.snapshot(h.runID, "worker.w1")
	_, err = h.runActor.OnNodeEvent(h.ctx, &node.NodeEventNotification{
		RunID: h.runID, NodeAddr: "worker.w1", Epoch: w1.epoch,
		Status: node.StatusPaused, OccurredAt: time.Now().UTC(),
	})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusPausing, pauseSingleState(t, h).Status,
		"worker.w2 is still in flight, so the Run must stay PAUSING")

	w2 := h.nodeCtrl.snapshot(h.runID, "worker.w2")
	_, err = h.runActor.OnNodeEvent(h.ctx, &node.NodeEventNotification{
		RunID: h.runID, NodeAddr: "worker.w2", Epoch: w2.epoch,
		Status: node.StatusPaused, OccurredAt: time.Now().UTC(),
	})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusPaused, pauseSingleState(t, h).Status,
		"the last hand-in settles the Run")
}

func TestPauseRun_RejectsDeletingAndTerminal(t *testing.T) {
	t.Parallel()
	h := startPauseSingleRun(t, "run-pause-single-reject", pauseSingleWorkerHCL)

	patchPauseSingleState(t, h, func(doc map[string]any) {
		doc["status"] = string(run.RunStatusDeleting)
	})
	_, err := h.runClient.PauseRun(h.ctx, &run.PauseRunReq{})
	require.ErrorIs(t, err, run.ErrRunConflict)
	assert.EqualError(t, err, run.ErrRunConflict.Error()+": cannot pause a run that is being deleted")

	patchPauseSingleState(t, h, func(doc map[string]any) {
		doc["status"] = string(run.RunStatusSucceeded)
	})
	_, err = h.runClient.PauseRun(h.ctx, &run.PauseRunReq{})
	require.ErrorIs(t, err, run.ErrRunConflict)
	assert.EqualError(t, err, run.ErrRunConflict.Error()+": cannot pause run in terminal state SUCCEEDED")
	assert.Empty(t, pauseSinglePauseCalls(h, "worker.w1"))
}
