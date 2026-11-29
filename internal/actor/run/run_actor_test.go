package run_test

import (
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/node"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func dynamicInstanceAddr(key string) string {
	return "dynamic_worker.checks[" + key + "]"
}

func startDynamicWorkerRun(t *testing.T, runID, dynConfig, entries string) *runHarness {
	t.Helper()
	h := newRunHarness(t, runID)
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

dynamic_worker "checks" {
` + dynConfig + `
  dynamic "worker" {
    for_each = tomap({` + entries + `})
    iterator = item
    content {
      based_source  = source.project.branch
      model         = "gpt-5"
      system_prompt = "Check ${item.key}"
      prompt        = "Run ${item.value}"
    }
  }
}
`,
	})
	resp, err := h.runClient.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)
	require.Equal(t, run.RunStatusRunning, resp.Status)
	return h
}

func sendNodeStatusEvent(t *testing.T, h *runHarness, canonAddr string, status node.NodeStatus) {
	t.Helper()
	rec := h.nodeCtrl.snapshot(h.runID, canonAddr)
	h.nodeCtrl.mu.Lock()
	h.nodeCtrl.getOrInit(h.runID, canonAddr).status = status
	h.nodeCtrl.mu.Unlock()
	_, err := h.runActor.OnNodeEvent(h.ctx, &node.NodeEventNotification{
		RunID:      h.runID,
		NodeAddr:   canonAddr,
		Epoch:      rec.epoch,
		Status:     status,
		OccurredAt: time.Now().UTC(),
	})
	require.NoError(t, err)
}

func requireNodeStatus(t *testing.T, h *runHarness, key string, want node.NodeStatus) {
	t.Helper()
	assert.Equal(t, want, h.nodeCtrl.snapshot(h.runID, dynamicInstanceAddr(key)).status, "unexpected status for %s", key)
}

func requireRunNodeStatus(t *testing.T, h *runHarness, canonAddr string, want node.NodeStatus) {
	t.Helper()
	state, err := h.runClient.GetRunState(h.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	for _, n := range state.Nodes {
		if n.CanonicalAddress == canonAddr {
			assert.Equal(t, want, n.Status, "unexpected persisted status for %s", canonAddr)
			return
		}
	}
	t.Fatalf("node %s not found in run state", canonAddr)
}

func TestRunActor_DynamicWorkerParallelismDispatchesSortedBatchesAndRefills(t *testing.T) {
	t.Parallel()
	h := startDynamicWorkerRun(t, "run-dyn-par-2", "  parallelism = 2", `
    k3 = "3"
    k1 = "1"
    k5 = "5"
    k2 = "2"
    k4 = "4"
  `)

	// Expansion keys are sorted, so exactly the first two instances are in flight.
	requireNodeStatus(t, h, "k1", node.StatusRunning)
	requireNodeStatus(t, h, "k2", node.StatusRunning)
	for _, k := range []string{"k3", "k4", "k5"} {
		requireNodeStatus(t, h, k, node.StatusPending)
	}

	// A PAUSED sibling leaves the active set and must immediately free a slot for k3.
	sendNodeStatusEvent(t, h, dynamicInstanceAddr("k1"), node.StatusPaused)
	requireNodeStatus(t, h, "k1", node.StatusPaused)
	requireNodeStatus(t, h, "k2", node.StatusRunning)
	requireNodeStatus(t, h, "k3", node.StatusRunning)
	requireNodeStatus(t, h, "k4", node.StatusPending)
	requireNodeStatus(t, h, "k5", node.StatusPending)

	// SUCCEEDED also frees a slot: k4 replaces k2.
	h.completeNode(t, dynamicInstanceAddr("k2"), git.WorkBranchName(h.runID, dynamicInstanceAddr("k2")), shaW2, nil)
	requireNodeStatus(t, h, "k3", node.StatusRunning)
	requireNodeStatus(t, h, "k4", node.StatusRunning)
	requireNodeStatus(t, h, "k5", node.StatusPending)

	// Resuming re-queues the paused instance in sorted order once a slot is free.
	resume, err := h.runClient.ResumeRun(h.ctx, &run.ResumeRunReq{})
	require.NoError(t, err)
	require.True(t, resume.Resumed)
	requireRunNodeStatus(t, h, dynamicInstanceAddr("k1"), node.StatusPending)
	assert.NotEqual(t, node.StatusRunning, h.nodeCtrl.snapshot(h.runID, dynamicInstanceAddr("k1")).status,
		"k1 must stay parked while k3/k4 occupy both parallelism slots")

	h.completeNode(t, dynamicInstanceAddr("k3"), git.WorkBranchName(h.runID, dynamicInstanceAddr("k3")), shaW3, nil)
	requireNodeStatus(t, h, "k1", node.StatusRunning)
	requireNodeStatus(t, h, "k4", node.StatusRunning)
	requireNodeStatus(t, h, "k5", node.StatusPending)

	h.completeNode(t, dynamicInstanceAddr("k4"), git.WorkBranchName(h.runID, dynamicInstanceAddr("k4")), shaW1, nil)
	requireNodeStatus(t, h, "k1", node.StatusRunning)
	requireNodeStatus(t, h, "k5", node.StatusRunning)

	h.completeNode(t, dynamicInstanceAddr("k1"), git.WorkBranchName(h.runID, dynamicInstanceAddr("k1")), shaW1, nil)
	h.completeNode(t, dynamicInstanceAddr("k5"), git.WorkBranchName(h.runID, dynamicInstanceAddr("k5")), shaW2, nil)

	state, err := h.runClient.GetRunState(h.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusSucceeded, state.Status)
}

func TestRunActor_DynamicWorkerParallelismOneExecutesSerially(t *testing.T) {
	t.Parallel()
	h := startDynamicWorkerRun(t, "run-dyn-par-1", "  parallelism = 1", `
    k1 = "1"
    k2 = "2"
    k3 = "3"
  `)

	requireNodeStatus(t, h, "k1", node.StatusRunning)
	requireNodeStatus(t, h, "k2", node.StatusPending)
	requireNodeStatus(t, h, "k3", node.StatusPending)

	h.completeNode(t, dynamicInstanceAddr("k1"), git.WorkBranchName(h.runID, dynamicInstanceAddr("k1")), shaW1, nil)
	requireNodeStatus(t, h, "k2", node.StatusRunning)
	requireNodeStatus(t, h, "k3", node.StatusPending)

	h.completeNode(t, dynamicInstanceAddr("k2"), git.WorkBranchName(h.runID, dynamicInstanceAddr("k2")), shaW2, nil)
	requireNodeStatus(t, h, "k3", node.StatusRunning)

	h.completeNode(t, dynamicInstanceAddr("k3"), git.WorkBranchName(h.runID, dynamicInstanceAddr("k3")), shaW3, nil)

	state, err := h.runClient.GetRunState(h.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusSucceeded, state.Status)
}

func TestRunActor_DynamicWorkerParallelismCountsWaitingHumanAsActive(t *testing.T) {
	t.Parallel()
	h := startDynamicWorkerRun(t, "run-dyn-par-wait", "  parallelism = 2", `
    k1 = "1"
    k2 = "2"
    k3 = "3"
    k4 = "4"
  `)

	requireNodeStatus(t, h, "k1", node.StatusRunning)
	requireNodeStatus(t, h, "k2", node.StatusRunning)
	requireNodeStatus(t, h, "k3", node.StatusPending)
	requireNodeStatus(t, h, "k4", node.StatusPending)

	// WAITING_HUMAN holds a concurrency slot even though the container is idle.
	sendNodeStatusEvent(t, h, dynamicInstanceAddr("k1"), node.StatusWaitingHuman)
	_, err := h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "waiting_human_probe"})
	require.NoError(t, err)
	requireNodeStatus(t, h, "k1", node.StatusWaitingHuman)
	requireNodeStatus(t, h, "k2", node.StatusRunning)
	requireNodeStatus(t, h, "k3", node.StatusPending)
	requireNodeStatus(t, h, "k4", node.StatusPending)

	// Completing the waiting sibling releases the slot for the next sorted instance.
	h.completeNode(t, dynamicInstanceAddr("k1"), git.WorkBranchName(h.runID, dynamicInstanceAddr("k1")), shaW1, nil)
	requireNodeStatus(t, h, "k2", node.StatusRunning)
	requireNodeStatus(t, h, "k3", node.StatusRunning)
	requireNodeStatus(t, h, "k4", node.StatusPending)
}

func TestRunActor_DynamicWorkerWithoutParallelismKeepsUnboundedFanOut(t *testing.T) {
	t.Parallel()
	h := startDynamicWorkerRun(t, "run-dyn-par-unbounded", "", `
    k1 = "1"
    k2 = "2"
    k3 = "3"
    k4 = "4"
    k5 = "5"
  `)

	for _, k := range []string{"k1", "k2", "k3", "k4", "k5"} {
		requireNodeStatus(t, h, k, node.StatusRunning)
	}
}
