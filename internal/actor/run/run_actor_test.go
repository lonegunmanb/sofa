package run_test

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/node"
	"github.com/lonegunmanb/sofa/internal/actor/registry"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/worker/daemon"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
	ctyjson "github.com/zclconf/go-cty/cty/json"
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
  workers = [
    for item_key, item_value in tomap({` + entries + `}) : {
      name          = item_key
      upstream      = source.project
      model         = "gpt-5"
      system_prompt = "Check ${item_key}"
      prompt        = "Run ${item_value}"
    }
  ]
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

func TestRunActor_DynamicWorkerParallelismOneRunsOneAtATime(t *testing.T) {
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
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "Discover"
}

dynamic_worker "checks" {
  parallelism = 2

  workers = [
    for item_key, item_value in tomap({ k1 = "1", k2 = "2", k3 = "3" }) : {
      name          = item_key
      upstream      = worker.discover
      model         = "gpt-5"
      system_prompt = "Check ${item_key}"
      fallbacks = [
        {
          name        = "rework"
          on          = ["gatekeeper_exhausted"]
          target      = worker.discover
          max_reworks = 1
        }
      ]
    }
  ]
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

// afterRunRoots holds the orthogonal defaults plus one registered go_tool shared by every
// after-chain fixture. The tool takes no input, so both bare and configured steps plan.
const afterRunRoots = `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

go_tool "list" {
  description = "List files"
  source      = <<-GO
    import "context"

    type Input struct{}

    type Output string

    func Invoke(ctx context.Context, in Input) (ToolResponse[Output], error) {
      out := Output("ok")
      return ToolResponse[Output]{Accepted: true, Output: &out}, nil
    }
  GO
}

go_tool "notify" {
  description = "Notify a path"
  source      = <<-GO
    import "context"

    type Input struct {
      Path string ` + "`json:\"path\"`" + `
    }

    type Output string

    func Invoke(ctx context.Context, in Input) (ToolResponse[Output], error) {
      out := Output(in.Path)
      return ToolResponse[Output]{Accepted: true, Output: &out}, nil
    }
  GO
}
`

func startAfterChainRun(t *testing.T, runID, body string) *runHarness {
	t.Helper()
	h := newRunHarness(t, runID)
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": afterRunRoots + body,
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

func afterChainState(t *testing.T, h *runHarness) *run.GetRunStateResp {
	t.Helper()
	state, err := h.runClient.GetRunState(h.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	return state
}

func afterChainNode(t *testing.T, h *runHarness, canon string) run.NodeRunSummary {
	t.Helper()
	for _, n := range afterChainState(t, h).Nodes {
		if n.CanonicalAddress == canon {
			return n
		}
	}
	t.Fatalf("node %s not found in run state", canon)
	return run.NodeRunSummary{}
}

// awaitAfterNode polls the run state until the node reaches want.
func awaitAfterNode(t *testing.T, h *runHarness, canon string, want node.NodeStatus) run.NodeRunSummary {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var last run.NodeRunSummary
	for time.Now().Before(deadline) {
		last = afterChainNode(t, h, canon)
		if last.Status == want {
			return last
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("node %s did not reach %s, last status %s (after steps %+v)", canon, want, last.Status, last.AfterSteps)
	return last
}

// awaitAfterDispatches waits until the fake dispatcher recorded at least want calls.
func awaitAfterDispatches(t *testing.T, h *runHarness, want int) []actionDispatchCall {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if calls := h.actionDisp.callsSnapshot(); len(calls) >= want {
			return calls
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("expected %d after-step dispatches, got %d", want, h.actionDisp.dispatchCount())
	return nil
}

// blockActionDispatches makes every dispatch wait for the returned release channel so a
// test can observe the RUNNING chain state deterministically.
func blockActionDispatches(h *runHarness) (release chan struct{}, calls chan struct{}) {
	release = make(chan struct{})
	calls = make(chan struct{}, 16)
	h.actionDisp.mu.Lock()
	h.actionDisp.onCall = func(_ string, _ daemon.ExecuteActionRequest) (daemon.ExecuteActionResponse, error) {
		select {
		case calls <- struct{}{}:
		default:
		}
		<-release
		return daemon.ExecuteActionResponse{Accepted: true}, nil
	}
	h.actionDisp.mu.Unlock()
	return release, calls
}

func TestRunActor_ActionBlocksAreDeclarativeAndNeverGateSuccess(t *testing.T) {
	t.Parallel()
	h := startAfterChainRun(t, "run-after-declarative", `
action "tool" "standalone" {
  tool = go_tool.list.id
}

worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
}
`)

	state := afterChainState(t, h)
	for _, n := range state.Nodes {
		assert.NotEqual(t, "action", n.Kind, "action blocks must never own a host node record: %s", n.CanonicalAddress)
		assert.NotContains(t, n.CanonicalAddress, "action.")
	}
	assert.Zero(t, h.nodeCtrl.snapshot(h.runID, "action.tool.standalone").startCalls,
		"action blocks must never be dispatched to a NodeActor")

	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)
	state = afterChainState(t, h)
	assert.Equal(t, run.RunStatusSucceeded, state.Status)
	assert.Len(t, h.actionDisp.callsSnapshot(), 0, "a declarative action block must not be executed")
}

func TestRunActor_WorkerAfterChainKeepsHostRunningUntilChainSucceeds(t *testing.T) {
	t.Parallel()
	h := startAfterChainRun(t, "run-after-worker", `
action "tool" "publish" {
  tool = go_tool.list.id
}

worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
  after         = [action.tool.publish]
}

worker "w2" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W2"
  depends_on    = [worker.w1]
}
`)

	out, err := run.EncodeWireValue(cty.StringVal("published"))
	require.NoError(t, err)
	release, _ := blockActionDispatches(h)
	h.actionDisp.mu.Lock()
	h.actionDisp.onCall = func(_ string, _ daemon.ExecuteActionRequest) (daemon.ExecuteActionResponse, error) {
		<-release
		return daemon.ExecuteActionResponse{
			Accepted:      true,
			Output:        daemon.ActionWireValue{TypeJSON: out.TypeJSON, ValueJSON: out.ValueJSON},
			UpdatedURL:    "https://github.com/example/sofa/pull/7",
			UpdatedBranch: "sofa/after-publish",
			UpdatedSHA:    shaW2,
		}, nil
	}
	h.actionDisp.mu.Unlock()

	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)

	host := afterChainNode(t, h, "worker.w1")
	require.Equal(t, node.StatusRunning, host.Status, "host must stay RUNNING while the chain is incomplete")
	require.Len(t, host.AfterSteps, 1)
	assert.Equal(t, "action.tool.publish", host.AfterSteps[0].Address)
	assert.Equal(t, node.StatusRunning, host.AfterSteps[0].Status)
	assert.Equal(t, node.StatusPending, afterChainNode(t, h, "worker.w2").Status,
		"downstream nodes must stay PENDING while the host chain is incomplete")

	calls := awaitAfterDispatches(t, h, 1)
	assert.Equal(t, "worker.w1", calls[0].Req.HostNodeAddr)
	assert.Equal(t, 0, calls[0].Req.StepIndex)
	assert.Equal(t, "tool", calls[0].Req.Action.Type)
	assert.Equal(t, "publish", calls[0].Req.Action.Name)

	close(release)

	host = awaitAfterNode(t, h, "worker.w1", node.StatusSucceeded)
	assert.Equal(t, "sofa/after-publish", host.WorkBranch, "the chain must adopt the updated branch")
	assert.Equal(t, shaW2, host.CommitSHA, "the chain must adopt the updated SHA")
	require.Len(t, host.AfterSteps, 1)
	assert.Equal(t, node.StatusSucceeded, host.AfterSteps[0].Status)
	awaitAfterNode(t, h, "worker.w2", node.StatusRunning)
}

func TestRunActor_AfterChainFeedsPredecessorOutputsForward(t *testing.T) {
	t.Parallel()
	h := startAfterChainRun(t, "run-after-chain-outputs", `
action "github_pr" "open" {
  config {
    title = "Release"
  }
}

action "tool" "notify" {
  tool = go_tool.notify.id
  config {
    path = action.github_pr.open.pr_url
  }
}

worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
  after         = [action.github_pr.open, action.tool.notify]
}
`)

	prepared, err := run.EncodeWireValue(cty.ObjectVal(map[string]cty.Value{
		"pr_number": cty.NumberIntVal(7),
		"pr_url":    cty.StringVal("https://example.test/pr/7"),
	}))
	require.NoError(t, err)
	h.actionDisp.queue(daemon.ExecuteActionResponse{
		Accepted: true,
		Output:   daemon.ActionWireValue{TypeJSON: prepared.TypeJSON, ValueJSON: prepared.ValueJSON},
	})

	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)

	calls := awaitAfterDispatches(t, h, 2)
	require.Len(t, calls, 2)
	assert.Equal(t, 0, calls[0].Req.StepIndex)
	assert.Equal(t, 1, calls[1].Req.StepIndex)
	assert.Equal(t, "notify", calls[1].Req.Action.Name)

	cfgType, err := ctyjson.ImpliedType(calls[1].Req.Config.ValueJSON)
	require.NoError(t, err)
	cfg, err := ctyjson.Unmarshal(calls[1].Req.Config.ValueJSON, cfgType)
	require.NoError(t, err)
	assert.Equal(t, "https://example.test/pr/7", cfg.GetAttr("path").AsString(),
		"step 2 config must read the published output of step 1")

	host := awaitAfterNode(t, h, "worker.w1", node.StatusSucceeded)
	assert.Len(t, host.AfterSteps, 2)
}

func TestRunActor_AfterChainIsolatesDynamicWorkerInstances(t *testing.T) {
	t.Parallel()
	h := startAfterChainRun(t, "run-after-dynamic", `
action "tool" "publish" {
  tool = go_tool.list.id
}

dynamic_worker "checks" {
  workers = [
    for item_key, item_value in tomap({ k1 = "1", k2 = "2" }) : {
      name          = item_key
      upstream      = source.project
      model         = "gpt-5"
      system_prompt = "Check ${item_key}"
      prompt        = "Run ${item_value}"
      after         = [action.tool.publish]
    }
  ]
}
`)

	release, _ := blockActionDispatches(h)
	defer close(release)

	h.completeNode(t, dynamicInstanceAddr("k1"), git.WorkBranchName(h.runID, dynamicInstanceAddr("k1")), shaW1, nil)
	h.completeNode(t, dynamicInstanceAddr("k2"), git.WorkBranchName(h.runID, dynamicInstanceAddr("k2")), shaW2, nil)

	calls := awaitAfterDispatches(t, h, 2)
	hosts := map[string]bool{}
	names := map[string]bool{}
	for _, call := range calls {
		hosts[call.Req.HostNodeAddr] = true
		callerType, err := ctyjson.ImpliedType(call.Req.Caller.ValueJSON)
		require.NoError(t, err)
		caller, err := ctyjson.Unmarshal(call.Req.Caller.ValueJSON, callerType)
		require.NoError(t, err)
		names[caller.GetAttr("name").AsString()] = true
	}
	assert.Equal(t, map[string]bool{
		dynamicInstanceAddr("k1"): true,
		dynamicInstanceAddr("k2"): true,
	}, hosts, "each instance must dispatch its own chain")
	assert.Equal(t, map[string]bool{"k1": true, "k2": true}, names,
		"each instance must receive its own caller")

	for _, key := range []string{"k1", "k2"} {
		host := afterChainNode(t, h, dynamicInstanceAddr(key))
		require.Len(t, host.AfterSteps, 1)
		assert.Equal(t, node.StatusRunning, host.AfterSteps[0].Status)
	}
}

func TestRunActor_AfterChainGatesDownstreamWorkerAndMerge(t *testing.T) {
	t.Parallel()
	h := startAfterChainRun(t, "run-after-gating", `
action "tool" "publish" {
  tool = go_tool.list.id
}

worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
  after         = [action.tool.publish]
}

worker "w2" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W2"
  depends_on    = [worker.w1]
}

merge "integrate" {
  upstream = source.project
  sources  = [worker.w1]
}
`)

	release, _ := blockActionDispatches(h)
	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)

	assert.Equal(t, node.StatusPending, afterChainNode(t, h, "worker.w2").Status)
	assert.Equal(t, node.StatusPending, afterChainNode(t, h, "merge.integrate").Status)
	h.mergeCtrl.mu.Lock()
	assert.Empty(t, h.mergeCtrl.enqueued, "a merge must not enqueue a source with an incomplete after chain")
	h.mergeCtrl.mu.Unlock()

	close(release)

	awaitAfterNode(t, h, "worker.w1", node.StatusSucceeded)
	awaitAfterNode(t, h, "worker.w2", node.StatusRunning)
}

func TestRunActor_PauseAndResumeResumeAtNextPendingAfterStep(t *testing.T) {
	t.Parallel()
	h := startAfterChainRun(t, "run-after-pause-resume", `
action "tool" "prepare" {
  tool = go_tool.list.id
}

action "tool" "publish" {
  tool = go_tool.list.id
}

worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
  after         = [action.tool.prepare, action.tool.publish]
}
`)

	release := make(chan struct{})
	blocking := make(chan struct{}, 8)
	h.actionDisp.mu.Lock()
	h.actionDisp.onCall = func(_ string, req daemon.ExecuteActionRequest) (daemon.ExecuteActionResponse, error) {
		if req.StepIndex == 0 {
			blocking <- struct{}{}
			<-release
			return daemon.ExecuteActionResponse{Accepted: true}, nil
		}
		panic("step 0 must complete before step 1 is dispatched")
	}
	h.actionDisp.mu.Unlock()

	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)
	<-blocking

	pause, err := h.runClient.PauseRun(h.ctx, &run.PauseRunReq{Mode: "planned", Reason: "test"})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusPausing, pause.Status,
		"a RUNNING after step must keep the run PAUSING")

	// The callback settles the in-flight step; only then may the run reach PAUSED.
	h.actionDisp.mu.Lock()
	h.actionDisp.onCall = func(_ string, _ daemon.ExecuteActionRequest) (daemon.ExecuteActionResponse, error) {
		return daemon.ExecuteActionResponse{Accepted: true}, nil
	}
	h.actionDisp.mu.Unlock()
	close(release)

	deadline := time.Now().Add(5 * time.Second)
	for {
		state := afterChainState(t, h)
		if state.Status == run.RunStatusPaused {
			break
		}
		require.NotEqual(t, run.RunStatusSucceeded, state.Status, "a paused run must not complete")
		require.True(t, time.Now().Before(deadline), "run did not reach PAUSED, last status %s", state.Status)
		time.Sleep(2 * time.Millisecond)
	}
	host := afterChainNode(t, h, "worker.w1")
	require.Len(t, host.AfterSteps, 2)
	require.Equal(t, node.StatusSucceeded, host.AfterSteps[0].Status, "a completed step must survive a pause")
	require.Equal(t, node.StatusPending, host.AfterSteps[1].Status, "the interrupted step must be reset to PENDING")
	assert.Equal(t, 1, h.actionDisp.dispatchCount())

	resume, err := h.runClient.ResumeRun(h.ctx, &run.ResumeRunReq{})
	require.NoError(t, err)
	assert.True(t, resume.Resumed)

	host = awaitAfterNode(t, h, "worker.w1", node.StatusSucceeded)
	require.Len(t, host.AfterSteps, 2)
	assert.Equal(t, node.StatusSucceeded, host.AfterSteps[1].Status)
	calls := h.actionDisp.callsSnapshot()
	assert.Equal(t, 2, len(calls), "resume must dispatch only the pending step")
	assert.Equal(t, 1, calls[1].Req.StepIndex)
}

func TestRunActor_AfterStepResultDropsStaleEpoch(t *testing.T) {
	t.Parallel()
	h := startAfterChainRun(t, "run-after-stale-epoch", `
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

	pause, err := h.runClient.PauseRun(h.ctx, &run.PauseRunReq{Mode: "immediate", Reason: "test"})
	require.NoError(t, err)
	require.Equal(t, run.RunStatusPaused, pause.Status)

	// A rerun advances the host epoch and clears the chain, fencing off the in-flight step.
	rerun, err := h.runClient.RerunNode(h.ctx, &run.RerunNodeReq{NodeAddr: "worker.w1", Reason: "test"})
	require.NoError(t, err)
	require.True(t, rerun.Accepted)
	current := afterChainNode(t, h, "worker.w1")
	require.Greater(t, current.CurrentEpoch, host.CurrentEpoch)

	resp, err := h.runActor.OnAfterStepResult(h.ctx, &run.AfterStepResultNotification{
		RunID:        h.runID,
		HostNodeAddr: "worker.w1",
		Epoch:        host.CurrentEpoch,
		StepIndex:    0,
		Succeeded:    true,
	})
	require.NoError(t, err)
	assert.True(t, resp.IgnoredStale, "an older epoch must be ignored")
	assert.False(t, resp.Accepted)

	host = afterChainNode(t, h, "worker.w1")
	assert.Empty(t, host.AfterSteps, "a stale callback must not resurrect a cleared chain")
	assert.NotEqual(t, node.StatusSucceeded, host.Status)
}

func TestRunActor_AfterStepResultDropsForeignRunID(t *testing.T) {
	t.Parallel()
	h := startAfterChainRun(t, "run-after-foreign-run", `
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

	beforeRun := afterChainState(t, h)
	beforeHost := afterChainNode(t, h, "worker.w1")
	require.Len(t, beforeHost.AfterSteps, 1)
	require.Equal(t, node.StatusRunning, beforeHost.AfterSteps[0].Status)
	require.Equal(t, run.RunStatusRunning, beforeRun.Status)

	// A callback delivered for another run must never cross the run boundary, even when the
	// host address, epoch and step index all match a locally RUNNING step.
	resp, err := h.runActor.OnAfterStepResult(h.ctx, &run.AfterStepResultNotification{
		RunID:        "run-some-other-run",
		HostNodeAddr: "worker.w1",
		Epoch:        beforeHost.CurrentEpoch,
		StepIndex:    0,
		Succeeded:    true,
	})
	require.NoError(t, err)
	assert.True(t, resp.IgnoredStale, "a foreign run id must be dropped as stale")
	assert.False(t, resp.Accepted)

	afterRun := afterChainState(t, h)
	afterHost := afterChainNode(t, h, "worker.w1")
	assert.Equal(t, beforeHost, afterHost, "a foreign run id must not mutate the host record")
	assert.Equal(t, beforeHost.AfterSteps, afterHost.AfterSteps, "the step must stay RUNNING")
	assert.Nil(t, afterHost.AfterSteps[0].Output, "a foreign callback must not install an output")
	assert.Equal(t, beforeRun.Status, afterRun.Status, "the run status must stay untouched")
}

func TestRunActor_RerunNodeClearsAfterChainOnTargetAndDownstream(t *testing.T) {
	t.Parallel()
	h := startAfterChainRun(t, "run-after-rerun", `
action "tool" "publish" {
  tool = go_tool.list.id
}

worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
  after         = [action.tool.publish]
}

worker "w2" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W2"
  depends_on    = [worker.w1]
}
`)

	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)
	awaitAfterNode(t, h, "worker.w1", node.StatusSucceeded)
	require.Len(t, afterChainNode(t, h, "worker.w1").AfterSteps, 1)

	resp, err := h.runClient.RerunNode(h.ctx, &run.RerunNodeReq{NodeAddr: "worker.w1", Reason: "test"})
	require.NoError(t, err)
	assert.True(t, resp.Accepted)

	host := afterChainNode(t, h, "worker.w1")
	assert.Empty(t, host.AfterSteps, "rerun must clear the after chain")
	assert.NotEqual(t, node.StatusSucceeded, host.Status)
	assert.Empty(t, h.nodeCtrl.afterStepsMirror(h.runID, "worker.w1"),
		"the read-model mirror must be cleared as well")
}

func TestRunActor_AfterChainFailureFailsHostAndRun(t *testing.T) {
	t.Parallel()
	h := startAfterChainRun(t, "run-after-failure", `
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

	h.actionDisp.mu.Lock()
	h.actionDisp.onCall = func(_ string, _ daemon.ExecuteActionRequest) (daemon.ExecuteActionResponse, error) {
		return daemon.ExecuteActionResponse{}, errors.New("worker exploded")
	}
	h.actionDisp.mu.Unlock()

	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)

	host := awaitAfterNode(t, h, "worker.w1", node.StatusFailed)
	require.Len(t, host.AfterSteps, 1)
	assert.Equal(t, node.StatusFailed, host.AfterSteps[0].Status)
	assert.Contains(t, host.AfterSteps[0].ErrorMessage, "worker exploded")
	assert.Equal(t, run.RunStatusFailed, afterChainState(t, h).Status)
}

func TestRunActor_AfterStepDispatchesToLeastLoadedHealthyWorker(t *testing.T) {
	t.Parallel()
	h := startAfterChainRun(t, "run-after-worker-select", `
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

	h.procLister.mu.Lock()
	h.procLister.processes = []registry.ProcessRecord{
		{ProcessID: "proc-dead", AppID: "sofa-worker-dead", Status: registry.StatusDead},
		{ProcessID: "proc-suspect", AppID: "sofa-worker-suspect", Status: registry.StatusSuspect},
		{ProcessID: "proc-crowded", AppID: "sofa-worker-crowded", Status: registry.StatusHealthy, ActiveSlots: 4},
		{ProcessID: "proc-idle", AppID: "sofa-worker-idle", Status: registry.StatusHealthy, ActiveSlots: 1},
		{ProcessID: "proc-idle-dup", AppID: "sofa-worker-idle-dup", Status: registry.StatusHealthy, ActiveSlots: 1},
		{ProcessID: "proc-no-app", AppID: "", Status: registry.StatusHealthy},
	}
	h.procLister.mu.Unlock()

	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)
	awaitAfterNode(t, h, "worker.w1", node.StatusSucceeded)

	calls := h.actionDisp.callsSnapshot()
	require.Len(t, calls, 1)
	assert.Equal(t, "sofa-worker-idle", calls[0].AppID,
		"the least loaded healthy worker with an AppID must run the step")
}

func TestRunActor_AfterStepWithoutHealthyWorkerFailsTheStep(t *testing.T) {
	t.Parallel()
	h := startAfterChainRun(t, "run-after-no-worker", `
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

	h.procLister.mu.Lock()
	h.procLister.processes = []registry.ProcessRecord{
		{ProcessID: "proc-dead", AppID: "sofa-worker-dead", Status: registry.StatusDead},
	}
	h.procLister.mu.Unlock()

	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)

	host := awaitAfterNode(t, h, "worker.w1", node.StatusFailed)
	require.Len(t, host.AfterSteps, 1)
	assert.Equal(t, node.StatusFailed, host.AfterSteps[0].Status)
	assert.Contains(t, host.AfterSteps[0].ErrorMessage, "no healthy worker available")
	assert.Empty(t, h.actionDisp.callsSnapshot())
	assert.Equal(t, run.RunStatusFailed, afterChainState(t, h).Status)
}
