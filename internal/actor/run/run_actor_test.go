package run_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/node"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func dynamicInstanceAddr(key string) string {
	return "dynamic_worker.checks[" + key + "]"
}

func startDynamicWorkerRun(t *testing.T, runID, dynConfig, entries string) *runHarness {
	t.Helper()
	return startDynamicWorkerRunWith(t, runID, dynConfig, entries, nil)
}

func startDynamicWorkerRunWith(t *testing.T, runID, dynConfig, entries string, configure func(*runHarness)) *runHarness {
	t.Helper()
	h := newRunHarness(t, runID)
	if configure != nil {
		configure(h)
	}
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

const runActorStateKeyForTest = "run_actor_v1"

func persistedRunStateRaw(t *testing.T, h *runHarness) []byte {
	t.Helper()
	h.runSM.mu.Lock()
	defer h.runSM.mu.Unlock()
	raw, ok := h.runSM.persisted[runActorStateKeyForTest]
	require.True(t, ok, "run_actor_v1 state must be persisted")
	return append([]byte(nil), raw...)
}

func setPersistedRunStateRaw(t *testing.T, h *runHarness, raw []byte) {
	t.Helper()
	h.runSM.mu.Lock()
	defer h.runSM.mu.Unlock()
	h.runSM.persisted[runActorStateKeyForTest] = append([]byte(nil), raw...)
}

type persistedNodeSnapshot struct {
	Kind        string `json:"kind"`
	Parallelism *int   `json:"parallelism"`
}

func persistedNodes(t *testing.T, h *runHarness) map[string]persistedNodeSnapshot {
	t.Helper()
	var state struct {
		Nodes map[string]persistedNodeSnapshot `json:"nodes"`
	}
	require.NoError(t, json.Unmarshal(persistedRunStateRaw(t, h), &state))
	return state.Nodes
}

func startCalls(t *testing.T, h *runHarness, canonAddr string) int {
	t.Helper()
	return h.nodeCtrl.snapshot(h.runID, canonAddr).startCalls
}

func TestRunActor_DynamicWorkerParallelismPersistedAndReacquiredAfterColdActivation(t *testing.T) {
	t.Parallel()
	h := startDynamicWorkerRun(t, "run-dyn-par-persist", "  parallelism = 2", `
    k1 = "1"
    k2 = "2"
    k3 = "3"
  `)
	parent := "dynamic_worker.checks"

	nodes := persistedNodes(t, h)
	require.Contains(t, nodes, parent)
	require.NotNil(t, nodes[parent].Parallelism, "parent dynamic_worker must persist its configured parallelism")
	assert.Equal(t, 2, *nodes[parent].Parallelism)
	for _, k := range []string{"k1", "k2", "k3"} {
		assert.Nil(t, nodes[dynamicInstanceAddr(k)].Parallelism, "instances %s must not persist a parallelism limit", k)
	}

	// Simulate a record persisted before the parallelism field existed.
	var doc map[string]any
	require.NoError(t, json.Unmarshal(persistedRunStateRaw(t, h), &doc))
	nodesDoc, ok := doc["nodes"].(map[string]any)
	require.True(t, ok)
	parentDoc, ok := nodesDoc[parent].(map[string]any)
	require.True(t, ok)
	delete(parentDoc, "parallelism")
	legacyRaw, err := json.Marshal(doc)
	require.NoError(t, err)
	setPersistedRunStateRaw(t, h, legacyRaw)
	assert.Nil(t, persistedNodes(t, h)[parent].Parallelism)

	// Cold activation must re-acquire the planned value and keep enforcing it.
	h.rebuildColdRunActor(t)
	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "cold_activation"})
	require.NoError(t, err)

	nodes = persistedNodes(t, h)
	require.NotNil(t, nodes[parent].Parallelism, "reconciliation must re-acquire the planned parallelism")
	assert.Equal(t, 2, *nodes[parent].Parallelism)
	requireRunNodeStatus(t, h, dynamicInstanceAddr("k1"), node.StatusRunning)
	requireRunNodeStatus(t, h, dynamicInstanceAddr("k2"), node.StatusRunning)
	requireRunNodeStatus(t, h, dynamicInstanceAddr("k3"), node.StatusPending)
	assert.Equal(t, 1, startCalls(t, h, dynamicInstanceAddr("k1")))
	assert.Equal(t, 1, startCalls(t, h, dynamicInstanceAddr("k2")))
	assert.Zero(t, startCalls(t, h, dynamicInstanceAddr("k3")))
}

func TestRunActor_DynamicWorkerSerialPrecedesLargerParallelism(t *testing.T) {
	t.Parallel()
	h := startDynamicWorkerRun(t, "run-dyn-serial", "  serial = true\n  parallelism = 3", `
    k1 = "1"
    k2 = "2"
    k3 = "3"
  `)

	requireRunNodeStatus(t, h, dynamicInstanceAddr("k1"), node.StatusRunning)
	requireRunNodeStatus(t, h, dynamicInstanceAddr("k2"), node.StatusPending)
	requireRunNodeStatus(t, h, dynamicInstanceAddr("k3"), node.StatusPending)
	assert.Equal(t, 1, startCalls(t, h, dynamicInstanceAddr("k1")))
	assert.Zero(t, startCalls(t, h, dynamicInstanceAddr("k2")))

	h.completeNode(t, dynamicInstanceAddr("k1"), git.WorkBranchName(h.runID, dynamicInstanceAddr("k1")), shaW1, nil)
	requireRunNodeStatus(t, h, dynamicInstanceAddr("k2"), node.StatusRunning)
	requireRunNodeStatus(t, h, dynamicInstanceAddr("k3"), node.StatusPending)
	assert.Equal(t, 1, startCalls(t, h, dynamicInstanceAddr("k2")))
	assert.Zero(t, startCalls(t, h, dynamicInstanceAddr("k3")))
}

func TestRunActor_DynamicWorkerQueuedSlotSiblingsHoldSlotsAcrossReconciles(t *testing.T) {
	t.Parallel()
	h := startDynamicWorkerRunWith(t, "run-dyn-par-queued", "  parallelism = 2", `
    k1 = "1"
    k2 = "2"
    k3 = "3"
  `, func(h *runHarness) {
		h.nodeCtrl.mu.Lock()
		h.nodeCtrl.startStatus = node.StatusQueuedSlot
		h.nodeCtrl.mu.Unlock()
	})

	requireRunNodeStatus(t, h, dynamicInstanceAddr("k1"), node.StatusQueuedSlot)
	requireRunNodeStatus(t, h, dynamicInstanceAddr("k2"), node.StatusQueuedSlot)
	requireRunNodeStatus(t, h, dynamicInstanceAddr("k3"), node.StatusPending)
	assert.Equal(t, 1, startCalls(t, h, dynamicInstanceAddr("k1")))
	assert.Equal(t, 1, startCalls(t, h, dynamicInstanceAddr("k2")))
	assert.Zero(t, startCalls(t, h, dynamicInstanceAddr("k3")))

	// QUEUED_SLOT siblings keep occupying both slots across repeated reconciles.
	for i := 0; i < 2; i++ {
		_, err := h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "queued_slot_probe"})
		require.NoError(t, err)
	}
	requireRunNodeStatus(t, h, dynamicInstanceAddr("k3"), node.StatusPending)
	assert.Zero(t, startCalls(t, h, dynamicInstanceAddr("k3")), "queued slot siblings must not be oversubscribed")

	// Promoting a sibling to RUNNING does not free a slot.
	sendNodeStatusEvent(t, h, dynamicInstanceAddr("k1"), node.StatusRunning)
	_, err := h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "running_probe"})
	require.NoError(t, err)
	requireRunNodeStatus(t, h, dynamicInstanceAddr("k3"), node.StatusPending)
	assert.Zero(t, startCalls(t, h, dynamicInstanceAddr("k3")))

	// Completing k2 frees one slot and dispatches k3 exactly once.
	h.completeNode(t, dynamicInstanceAddr("k2"), git.WorkBranchName(h.runID, dynamicInstanceAddr("k2")), shaW2, nil)
	requireRunNodeStatus(t, h, dynamicInstanceAddr("k1"), node.StatusRunning)
	requireRunNodeStatus(t, h, dynamicInstanceAddr("k3"), node.StatusQueuedSlot)
	assert.Equal(t, 1, startCalls(t, h, dynamicInstanceAddr("k3")))
}

func TestRunActor_DynamicWorkerFallbackTriggeredReappliesLimitAndRefills(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-dyn-par-fallback")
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

worker "discover" {
  based_source  = source.project.branch
  model         = "gpt-5"
  system_prompt = "Discover"
}

dynamic_worker "checks" {
  parallelism = 2

  dynamic "worker" {
    for_each = tomap({ k1 = "1", k2 = "2", k3 = "3" })
    iterator = item
    content {
      based_source  = worker.discover.work_branch
      model         = "gpt-5"
      system_prompt = "Check ${item.key}"

      fallback "rework" {
        on          = ["gatekeeper_exhausted"]
        target      = worker.discover
        max_reworks = 1
      }
    }
  }
}
`,
	})
	_, err := h.runClient.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)

	discoverBranch := git.WorkBranchName(h.runID, "worker.discover")
	h.completeNode(t, "worker.discover", discoverBranch, shaW1, nil)
	requireRunNodeStatus(t, h, dynamicInstanceAddr("k1"), node.StatusRunning)
	requireRunNodeStatus(t, h, dynamicInstanceAddr("k2"), node.StatusRunning)
	requireRunNodeStatus(t, h, dynamicInstanceAddr("k3"), node.StatusPending)

	// A sibling fallback must cascade to the ancestor and re-apply the configured limit.
	_, err = h.runActor.OnNodeEvent(h.ctx, &node.NodeEventNotification{
		RunID:    h.runID,
		NodeAddr: dynamicInstanceAddr("k1"),
		Epoch:    1,
		Status:   node.StatusFallbackTriggered,
		Outcome: &runner.NodeOutcome{
			Status:         runner.StatusFallbackTriggered,
			FallbackName:   "rework",
			FallbackTarget: "worker.discover",
			FallbackReason: "gatekeeper_exhausted",
		},
		OccurredAt: time.Now().UTC(),
	})
	require.NoError(t, err)

	discoverRec := h.nodeCtrl.snapshot(h.runID, "worker.discover")
	assert.Equal(t, uint64(2), discoverRec.epoch)
	assert.Equal(t, node.StatusRunning, discoverRec.status)
	require.Len(t, discoverRec.advanceCalls, 1)
	requireRunNodeStatus(t, h, "dynamic_worker.checks", node.StatusPending)

	// Re-expansion after the cascade re-dispatches the same instances, so compare deltas.
	before := map[string]int{
		"k1": startCalls(t, h, dynamicInstanceAddr("k1")),
		"k2": startCalls(t, h, dynamicInstanceAddr("k2")),
		"k3": startCalls(t, h, dynamicInstanceAddr("k3")),
	}
	h.completeNode(t, "worker.discover", discoverBranch, shaW2, nil)
	requireRunNodeStatus(t, h, dynamicInstanceAddr("k1"), node.StatusRunning)
	requireRunNodeStatus(t, h, dynamicInstanceAddr("k2"), node.StatusRunning)
	requireRunNodeStatus(t, h, dynamicInstanceAddr("k3"), node.StatusPending)
	assert.Equal(t, before["k1"]+1, startCalls(t, h, dynamicInstanceAddr("k1")))
	assert.Equal(t, before["k2"]+1, startCalls(t, h, dynamicInstanceAddr("k2")))
	assert.Equal(t, before["k3"], startCalls(t, h, dynamicInstanceAddr("k3")))

	h.completeNode(t, dynamicInstanceAddr("k2"), git.WorkBranchName(h.runID, dynamicInstanceAddr("k2")), shaW3, nil)
	requireRunNodeStatus(t, h, dynamicInstanceAddr("k1"), node.StatusRunning)
	requireRunNodeStatus(t, h, dynamicInstanceAddr("k3"), node.StatusRunning)
	assert.Equal(t, 1, startCalls(t, h, dynamicInstanceAddr("k3")))
}
