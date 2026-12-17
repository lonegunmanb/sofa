package run_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/merge"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/actor/run/sofahooks"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/legacy/node"
	"github.com/lonegunmanb/sofa/internal/legacy/worker/daemon"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/protocol"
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

// newRunHarnessWithNodeController mirrors newRunHarness but lets a test replace the RunActor's
// NodeController (for example with an adapter over a real NodeActor) while keeping every other
// boundary fake unchanged. It lives here so the shared run_test.go helpers stay untouched.
func newRunHarnessWithNodeController(t *testing.T, runID string, wrap func(*fakeNodeController) run.NodeController) *runHarness {
	t.Helper()
	return newRunHarnessWithNodeControllerTuned(t, runID, wrap, nil)
}

// newRunHarnessWithNodeControllerTuned adds an options hook to
// newRunHarnessWithNodeController so a test can inject an after-slot manager.
func newRunHarnessWithNodeControllerTuned(t *testing.T, runID string, wrap func(*fakeNodeController) run.NodeController, tune func(*run.RunOptions)) *runHarness {
	t.Helper()
	ctx := context.Background()
	bs, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)

	nodeCtrl := newFakeNodeController()
	mergeCtrl := newFakeMergeController()
	gitAdapter := newFakeGitAdapter()
	cfgMgr := newFakeConfigManager()
	remSched := newFakeReminderScheduler()
	events := &fakeEventPublisher{}
	procLister := &fakeProcessLister{processes: []registry.ProcessRecord{
		{ProcessID: "proc-1", AppID: "sofa-worker-1", Status: registry.StatusHealthy},
	}}
	actionDisp := &fakeWorkerActionDispatcher{}
	clock := newTestClock()

	var runActorRef *run.RunActor
	opActor := run.NewOperatorActor(run.OperatorOptions{
		RunReconciler: &funcReconciler{fn: func(ctx context.Context, id string, req *run.ReconcileReq) (*run.ReconcileResp, error) {
			if runActorRef != nil && id == runID {
				return runActorRef.Reconcile(ctx, req)
			}
			return &run.ReconcileResp{RunID: id}, nil
		}},
	})
	opActor.SetID(run.GlobalOperatorActorID)
	opActor.SetStateManager(newMemoryStateManager())

	bundleRoot := filepath.Join(t.TempDir(), "bundles")
	var nodeController run.NodeController = nodeCtrl
	if wrap != nil {
		nodeController = wrap(nodeCtrl)
	}

	runSM := newMemoryStateManager()
	runOpts := run.RunOptions{
		Hooks:             sofahooks.SofaRunHooks{},
		BlobStore:         bs,
		BundleCacheRoot:   bundleRoot,
		NodeController:    nodeController,
		MergeController:   mergeCtrl,
		OperatorIndex:     &operatorAdapter{op: opActor},
		ConfigManager:     cfgMgr,
		EventPublisher:    events,
		ReminderScheduler: remSched,
		GitAdapter:        gitAdapter,
		ProcessLister:     procLister,
		ActionDispatcher:  actionDisp,
		Clock:             clock.Now,
	}
	if tune != nil {
		tune(&runOpts)
	}
	if runOpts.NibClient == nil && runOpts.NibBridge == nil && runOpts.NodeController != nil {
		runOpts.NibClient = newCompatNibClient(runOpts.NodeController)
	}
	runActor := run.NewRunActor(runOpts)
	runActor.SetID(runID)
	runActor.SetStateManager(runSM)
	runActorRef = runActor

	return &runHarness{
		ctx:        ctx,
		runID:      runID,
		blobStore:  bs,
		nodeCtrl:   nodeCtrl,
		mergeCtrl:  mergeCtrl,
		gitAdapter: gitAdapter,
		cfgMgr:     cfgMgr,
		remSched:   remSched,
		events:     events,
		procLister: procLister,
		actionDisp: actionDisp,
		slotMgr:    runOpts.SlotManager,
		clock:      clock,
		opActor:    opActor,
		runActor:   runActor,
		runSM:      runSM,
		runClient:  run.NewDirectRunClient(runActor),
	}
}

// The 060c slice's `NodeController` gained `EnqueueInterjection`, so the shared fake needs the
// method to stay a complete implementation. It is declared here, on an allowlisted file, instead
// of on the fake's home file (run_test.go), which the slice's scope lock does not cover.
//
// Go lets a method on a type declared in one file of a package be defined in another file of the
// same package, so this is a pure re-housing: the recorded calls live in a side table keyed by the
// fake pointer plus the fake's own `runID::addr` key, which reproduces exactly the per-fake,
// per-node isolation a struct field would give.
var fakeEnqueueLog = struct {
	sync.Mutex
	byFake map[*fakeNodeController]map[string][]node.EnqueueInterjectionReq
}{byFake: make(map[*fakeNodeController]map[string][]node.EnqueueInterjectionReq)}

// EnqueueInterjection keeps the fake a complete NodeController: it models the real node's
// behaviour of opening a new epoch and leaving FAILED when the wake is not run-paused.
func (f *fakeNodeController) EnqueueInterjection(_ context.Context, runID, canonicalNodeAddr string, req *node.EnqueueInterjectionReq) (*node.EnqueueInterjectionResp, error) {
	f.mu.Lock()
	rec := f.getOrInit(runID, canonicalNodeAddr)
	if !req.RunPaused && rec.status == node.StatusFailed {
		rec.epoch++
		rec.status = node.StatusQueuedSlot
	}
	epoch := rec.epoch
	f.mu.Unlock()

	fakeEnqueueLog.Lock()
	perNode := fakeEnqueueLog.byFake[f]
	if perNode == nil {
		perNode = make(map[string][]node.EnqueueInterjectionReq)
		fakeEnqueueLog.byFake[f] = perNode
	}
	key := f.key(runID, canonicalNodeAddr)
	perNode[key] = append(perNode[key], *req)
	queued := len(perNode[key])
	fakeEnqueueLog.Unlock()

	return &node.EnqueueInterjectionResp{
		ID:                  "int-" + req.Message,
		WaitForConfirmation: req.WaitForConfirmation,
		Status:              node.InterjectionStatusPending,
		QueuedCount:         queued,
		Epoch:               epoch,
	}, nil
}

// fakeEnqueuedInterjections returns the wake requests the fake recorded for one node.
func fakeEnqueuedInterjections(f *fakeNodeController, runID, addr string) []node.EnqueueInterjectionReq {
	fakeEnqueueLog.Lock()
	defer fakeEnqueueLog.Unlock()
	perNode := fakeEnqueueLog.byFake[f]
	if perNode == nil {
		return nil
	}
	recorded := perNode[f.key(runID, addr)]
	out := make([]node.EnqueueInterjectionReq, len(recorded))
	copy(out, recorded)
	return out
}

func startAfterChainRun(t *testing.T, runID, body string) *runHarness {
	t.Helper()
	return startAfterChainRunWithNodeController(t, runID, body, nil)
}

// startAfterChainRunTuned starts an after-chain fixture with a RunOptions hook.
func startAfterChainRunTuned(t *testing.T, runID, body string, tune func(*run.RunOptions)) *runHarness {
	t.Helper()
	return startAfterChainRunWithNodeControllerTuned(t, runID, body, nil, tune)
}

func startAfterChainRunWithNodeController(t *testing.T, runID, body string, wrap func(*fakeNodeController) run.NodeController) *runHarness {
	t.Helper()
	return startAfterChainRunWithNodeControllerTuned(t, runID, body, wrap, nil)
}

func startAfterChainRunWithNodeControllerTuned(t *testing.T, runID, body string, wrap func(*fakeNodeController) run.NodeController, tune func(*run.RunOptions)) *runHarness {
	t.Helper()
	h := newRunHarnessWithNodeControllerTuned(t, runID, wrap, tune)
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

	pause, err := h.runClient.PauseRun(h.ctx, &run.PauseRunReq{Reason: "test"})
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

	pause, err := h.runClient.PauseRun(h.ctx, &run.PauseRunReq{Immediate: true, Reason: "test"})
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

// pendingTrapCard returns the newest PENDING decision card mirrored on the host NodeActor.
func pendingTrapCard(h *runHarness, hostCanon string) *node.DecisionCard {
	rec := h.nodeCtrl.snapshot(h.runID, hostCanon)
	for i := len(rec.cards) - 1; i >= 0; i-- {
		if rec.cards[i].Status == node.DecisionStatusPending {
			card := rec.cards[i]
			return &card
		}
	}
	return nil
}

// submitTrapAnswer delivers a resolved trap-human answer to the RunActor.
func submitTrapAnswer(
	t *testing.T,
	h *runHarness,
	hostCanon, option, feedback, outcome string,
) error {
	t.Helper()
	card := pendingTrapCard(h, hostCanon)
	require.NotNil(t, card, "no pending trap card on %s", hostCanon)
	rec := h.nodeCtrl.snapshot(h.runID, hostCanon)
	_, err := h.runActor.OnNodeEvent(h.ctx, &node.NodeEventNotification{
		RunID:    h.runID,
		NodeAddr: hostCanon,
		Epoch:    rec.epoch,
		Status:   node.StatusRunning,
		TrapAnswer: &node.TrapAnswer{
			CardID:         card.CardID,
			TrapType:       "human",
			TrapName:       "review",
			SelectedOption: option,
			AnswerText:     feedback,
			Outcome:        outcome,
			Epoch:          card.Epoch,
		},
		OccurredAt: time.Now().UTC(),
	})
	return err
}

// processSlotSum sums the ActiveSlots of every registered worker process.
func processSlotSum(h *runHarness) int {
	h.procLister.mu.Lock()
	defer h.procLister.mu.Unlock()
	total := 0
	for _, p := range h.procLister.processes {
		total += p.ActiveSlots
	}
	return total
}

// awaitAfterStepStatus polls the run state until the host step reaches want.
func awaitAfterStepStatus(t *testing.T, h *runHarness, hostCanon string, index int, want node.NodeStatus) run.NodeRunSummary {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var last run.NodeRunSummary
	for time.Now().Before(deadline) {
		last = afterChainNode(t, h, hostCanon)
		if index < len(last.AfterSteps) && last.AfterSteps[index].Status == want {
			return last
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("after step %d of %s did not reach %s, last state %+v", index, hostCanon, want, last.AfterSteps)
	return last
}

// awaitReminderRegistered waits for the post-persist scheduler side effect of arming a trap: the
// run state can already report the step as parked before the reminder registration lands.
func awaitReminderRegistered(t *testing.T, h *runHarness, reminderName string) {
	t.Helper()
	require.Eventually(t, func() bool {
		return h.remSched.isRegistered(reminderName)
	}, 5*time.Second, 2*time.Millisecond, "reminder %q must be registered", reminderName)
}

func TestRunActor_TrapChainReworkRerunsFullAfterChain(t *testing.T) {
	t.Parallel()
	h := startAfterChainRun(t, "run-trap-rework", `
trap "human" "review" {
  prompt  = "Ship this revision?"
  pass_on = ["approve"]

  option "approve" {
    label = "Approve"
  }

  option "reject" {
    label            = "Reject"
    require_feedback = true
  }

  rework "revise" {
    on          = ["reject"]
    max_reworks = 2
  }
}

action "tool" "publish" {
  tool = go_tool.list.id
}

trap "timer" "bake" {
  duration = "10m"
}

worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
  after         = [trap.human.review, action.tool.publish, trap.timer.bake]
}
`)

	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)

	host := awaitAfterStepStatus(t, h, "worker.w1", 1, node.StatusPending)
	require.Len(t, host.AfterSteps, 3)
	require.Equal(t, node.StatusWaitingHuman, host.AfterSteps[0].Status)
	require.Equal(t, "trap.human.review", host.AfterSteps[0].Address)
	assert.Equal(t, node.StatusRunning, host.Status, "the host stays RUNNING while parked on a trap")
	assert.Equal(t, 1, startCalls(t, h, "worker.w1"))
	assert.Equal(t, 0, h.actionDisp.dispatchCount(), "later steps must not run ahead of the human trap")
	require.NotNil(t, pendingTrapCard(h, "worker.w1"))

	require.NoError(t, submitTrapAnswer(t, h, "worker.w1", "reject", "please split the commit", "revise"))

	rec := h.nodeCtrl.snapshot(h.runID, "worker.w1")
	assert.Len(t, rec.advanceCalls, 1, "a caller rework must advance the host exactly once")
	assert.Equal(t, uint64(2), rec.epoch, "the host epoch must increment exactly once")
	require.Len(t, rec.startEpochs, 2)
	assert.Equal(t, uint64(2), rec.startEpochs[1], "the worker must be re-dispatched on the new epoch")
	require.Contains(t, rec.advanceCalls[0].Reason, "please split the commit",
		"the human feedback must become the rework reason")

	after := afterChainNode(t, h, "worker.w1")
	assert.Empty(t, after.AfterSteps, "a caller rework must clear the resolved chain before re-running")
	assert.Empty(t, h.nodeCtrl.afterStepsMirror(h.runID, "worker.w1"))
	assert.Equal(t, 0, processSlotSum(h), "a parked trap must never occupy a worker slot")

	// Completing the re-run re-resolves and re-executes the FULL chain from step 0.
	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW2, nil)
	host = awaitAfterStepStatus(t, h, "worker.w1", 1, node.StatusPending)
	require.Len(t, host.AfterSteps, 3, "the whole after chain must be re-resolved")
	assert.Equal(t, node.StatusWaitingHuman, host.AfterSteps[0].Status, "the human card must be raised again")
	require.Len(t, h.nodeCtrl.snapshot(h.runID, "worker.w1").cards, 2, "the re-run must raise a fresh card")
	assert.Equal(t, 2, startCalls(t, h, "worker.w1"))
	assert.Equal(t, 0, h.actionDisp.dispatchCount())
}

func TestRunActor_TrapHumanRequireFeedbackRejectsBlank(t *testing.T) {
	t.Parallel()
	h := startAfterChainRun(t, "run-trap-feedback", `
trap "human" "review" {
  prompt  = "Ship this revision?"
  pass_on = ["approve"]

  option "approve" {
    label = "Approve"
  }

  option "reject" {
    label            = "Reject"
    require_feedback = true
  }

  rework "revise" {
    on = ["reject"]
  }
}

worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
  after         = [trap.human.review]
}
`)

	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)
	awaitAfterStepStatus(t, h, "worker.w1", 0, node.StatusWaitingHuman)

	err := submitTrapAnswer(t, h, "worker.w1", "reject", "   ", "revise")
	require.Error(t, err)
	assert.ErrorIs(t, err, node.ErrInvalidInput)
	assert.ErrorIs(t, err, node.ErrInvalidDecision)
	assert.Contains(t, err.Error(), "required")

	card := pendingTrapCard(h, "worker.w1")
	require.NotNil(t, card)
	assert.Equal(t, node.DecisionStatusPending, card.Status, "a rejected answer must leave the card PENDING")

	host := afterChainNode(t, h, "worker.w1")
	require.Len(t, host.AfterSteps, 1)
	assert.Equal(t, node.StatusWaitingHuman, host.AfterSteps[0].Status, "the chain must not advance")
	assert.Equal(t, uint64(1), h.nodeCtrl.snapshot(h.runID, "worker.w1").epoch)
	assert.Equal(t, 1, startCalls(t, h, "worker.w1"))
}

func TestRunActor_TrapHumanMaxReworksExhaustionFailsNode(t *testing.T) {
	t.Parallel()
	h := startAfterChainRun(t, "run-trap-max-reworks", `
trap "human" "review" {
  prompt  = "Ship this revision?"
  pass_on = ["approve"]

  option "approve" {
    label = "Approve"
  }

  option "reject" {
    label            = "Reject"
    require_feedback = true
  }

  rework "revise" {
    on          = ["reject"]
    max_reworks = 1
  }
}

worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
  after         = [trap.human.review]
}
`)

	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)
	awaitAfterStepStatus(t, h, "worker.w1", 0, node.StatusWaitingHuman)

	require.NoError(t, submitTrapAnswer(t, h, "worker.w1", "reject", "first pass", "revise"))
	assert.Equal(t, uint64(2), h.nodeCtrl.snapshot(h.runID, "worker.w1").epoch)

	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW2, nil)
	awaitAfterStepStatus(t, h, "worker.w1", 0, node.StatusWaitingHuman)

	require.NoError(t, submitTrapAnswer(t, h, "worker.w1", "reject", "second pass", "revise"))

	requireRunNodeStatus(t, h, "worker.w1", node.StatusFailed)
	state := afterChainState(t, h)
	assert.Equal(t, run.RunStatusFailed, state.Status)
	assert.Contains(t, state.ErrorMessage, "max_reworks")
	assert.Equal(t, uint64(2), h.nodeCtrl.snapshot(h.runID, "worker.w1").epoch,
		"an exhausted rework budget must not advance the host again")
	assert.Equal(t, 2, startCalls(t, h, "worker.w1"), "no further worker dispatch after exhaustion")
	assert.Equal(t, 0, h.actionDisp.dispatchCount())
}

// A trap rework block that omits `max_reworks` must fall back to the frozen default of 5
// (`trapspec.DefaultMaxReworks`), not degrade into an unbounded budget.
func TestRunActor_TrapHumanDefaultMaxReworksExhaustionFailsNode(t *testing.T) {
	t.Parallel()
	h := startAfterChainRun(t, "run-trap-default-max-reworks", `
trap "human" "review" {
  prompt  = "Ship this revision?"
  pass_on = ["approve"]

  option "approve" {
    label = "Approve"
  }

  option "reject" {
    label            = "Reject"
    require_feedback = true
  }

  rework "revise" {
    on = ["reject"]
  }
}

worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
  after         = [trap.human.review]
}
`)

	branch := git.WorkBranchName(h.runID, "worker.w1")
	h.completeNode(t, "worker.w1", branch, shaW1, nil)
	awaitAfterStepStatus(t, h, "worker.w1", 0, node.StatusWaitingHuman)

	for round := 1; round <= 5; round++ {
		require.NoError(t, submitTrapAnswer(t, h, "worker.w1", "reject",
			fmt.Sprintf("revision %d", round), "revise"))
		assert.Equal(t, uint64(round+1), h.nodeCtrl.snapshot(h.runID, "worker.w1").epoch,
			"rework %d must advance the host exactly once", round)
		h.completeNode(t, "worker.w1", branch, fmt.Sprintf("%040x", 0xa00+round), nil)
		awaitAfterStepStatus(t, h, "worker.w1", 0, node.StatusWaitingHuman)
	}

	// The sixth accepted rework exceeds the omitted `max_reworks` default of 5.
	require.NoError(t, submitTrapAnswer(t, h, "worker.w1", "reject", "revision 6", "revise"))

	requireRunNodeStatus(t, h, "worker.w1", node.StatusFailed)
	state := afterChainState(t, h)
	assert.Equal(t, run.RunStatusFailed, state.Status)
	assert.Contains(t, state.ErrorMessage, "max_reworks")
	assert.Contains(t, state.ErrorMessage, "(5)")
	assert.Equal(t, uint64(6), h.nodeCtrl.snapshot(h.runID, "worker.w1").epoch,
		"an exhausted default budget must not advance the host again")
	assert.Equal(t, 6, startCalls(t, h, "worker.w1"), "no further worker dispatch after exhaustion")
	assert.Equal(t, 0, h.actionDisp.dispatchCount())
}

func TestRunActor_TrapTimerZeroSlotSuspension(t *testing.T) {
	t.Parallel()
	h := startAfterChainRun(t, "run-trap-timer", `
trap "human" "review" {
  prompt  = "Ship this revision?"
  pass_on = ["approve"]

  option "approve" {
    label = "Approve"
  }

  option "reject" {
    label            = "Reject"
    require_feedback = true
  }

  rework "revise" {
    on = ["reject"]
  }
}

action "tool" "publish" {
  tool = go_tool.list.id
}

trap "timer" "bake" {
  duration = "10m"
}

worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
  after         = [trap.human.review, action.tool.publish, trap.timer.bake]
}
`)

	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)
	awaitAfterStepStatus(t, h, "worker.w1", 0, node.StatusWaitingHuman)
	require.NoError(t, submitTrapAnswer(t, h, "worker.w1", "approve", "", "approve"))

	// The harness dispatcher completes the `action` step inline, so waiting on the armed timer
	// implies both the human trap step and the action step already succeeded.
	host := awaitAfterStepStatus(t, h, "worker.w1", 2, node.StatusArmed)
	require.Len(t, host.AfterSteps, 3)
	assert.Equal(t, node.StatusSucceeded, host.AfterSteps[0].Status)
	assert.Equal(t, node.StatusSucceeded, host.AfterSteps[1].Status)
	timerStep := host.AfterSteps[2]
	assert.Equal(t, "trap.timer.bake", timerStep.Address)
	assert.Equal(t, "timer", timerStep.TrapType)
	require.NotNil(t, timerStep.DeadlineAt, "an armed timer must persist its deadline")
	assert.Equal(t, 10*time.Minute, timerStep.DeadlineAt.Sub(h.clock.Now()))

	assert.Equal(t, 1, h.actionDisp.dispatchCount(), "the timer must never dispatch an action")
	assert.Equal(t, 0, processSlotSum(h), "an armed timer must occupy zero worker slots")
	assert.Equal(t, node.StatusRunning, host.Status)
	assert.Equal(t, run.RunStatusRunning, afterChainState(t, h).Status)

	reminderName := run.TrapTimerReminderName("worker.w1", 2)
	awaitReminderRegistered(t, h, reminderName)

	// A duplicate reconcile while merely armed must not mutate or re-arm anything.
	before := afterChainState(t, h)
	reconcile := h.runActor.Reconcile
	_, err := reconcile(h.ctx, &run.ReconcileReq{Reason: "after_step"})
	require.NoError(t, err)
	after := afterChainState(t, h)
	assert.Equal(t, before.Nodes, after.Nodes, "reconcile must not mutate a merely-armed timer chain")
	host = afterChainNode(t, h, "worker.w1")
	require.Len(t, host.AfterSteps, 3)
	require.NotNil(t, host.AfterSteps[2].DeadlineAt)
	assert.Equal(t, timerStep.DeadlineAt.UTC(), host.AfterSteps[2].DeadlineAt.UTC())

	h.clock.Advance(11 * time.Minute)
	h.runActor.ReminderCall(reminderName, nil, "", "")

	host = awaitAfterNode(t, h, "worker.w1", node.StatusSucceeded)
	require.Len(t, host.AfterSteps, 3)
	assert.Equal(t, node.StatusSucceeded, host.AfterSteps[2].Status)
	require.NotNil(t, host.AfterSteps[2].Output)
	completedType, err := ctyjson.ImpliedType(host.AfterSteps[2].Output.ValueJSON)
	require.NoError(t, err)
	completed, err := ctyjson.Unmarshal(host.AfterSteps[2].Output.ValueJSON, completedType)
	require.NoError(t, err)
	assert.Equal(t, "trap", completed.GetAttr("kind").AsString())
	assert.Equal(t, "timer", completed.GetAttr("type").AsString())
	assert.Equal(t, "bake", completed.GetAttr("name").AsString())
	assert.NotEmpty(t, completed.GetAttr("completed_at").AsString())
	require.Eventually(t, func() bool {
		return !h.remSched.isRegistered(reminderName)
	}, 5*time.Second, 2*time.Millisecond, "a fired timer must unregister its reminder")
	assert.Equal(t, run.RunStatusSucceeded, afterChainState(t, h).Status)
}

func TestRunActor_TrapHumanUpstreamReworkCascades(t *testing.T) {
	t.Parallel()
	h := startAfterChainRun(t, "run-trap-upstream", `
trap "human" "review" {
  prompt  = "Ship this revision?"
  pass_on = ["approve"]

  option "approve" {
    label = "Approve"
  }

  option "reject" {
    label            = "Reject"
    require_feedback = true
  }

  rework "revise" {
    on     = ["reject"]
    target = worker.w0
  }
}

worker "w0" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W0"
}

worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
  depends_on    = [worker.w0]
  after         = [trap.human.review]
}

merge "integrate" {
  upstream = source.project
  sources  = [worker.w0]
}
`)

	h.completeNode(t, "worker.w0", git.WorkBranchName(h.runID, "worker.w0"), shaW1, nil)
	awaitAfterNode(t, h, "worker.w1", node.StatusRunning)
	require.Eventually(t, func() bool { return len(h.mergeCtrl.enqueuedSnapshots()) == 1 }, 5*time.Second, 2*time.Millisecond,
		"the merge must enqueue once its source chain is complete")

	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW2, nil)
	awaitAfterStepStatus(t, h, "worker.w1", 0, node.StatusWaitingHuman)

	require.NoError(t, submitTrapAnswer(t, h, "worker.w1", "reject", "restart upstream", "revise"))

	w0 := h.nodeCtrl.snapshot(h.runID, "worker.w0")
	require.Len(t, w0.advanceCalls, 1, "the upstream target must be advanced for rework")
	assert.Contains(t, w0.advanceCalls[0].Reason, "restart upstream")
	assert.Equal(t, uint64(2), w0.epoch)

	w1 := h.nodeCtrl.snapshot(h.runID, "worker.w1")
	assert.Len(t, w1.resetCalls, 1, "downstream hosts must be reset by the cascade")
	assert.Empty(t, h.nodeCtrl.afterStepsMirror(h.runID, "worker.w1"),
		"the cascade must clear the downstream chain mirror")
	assert.Empty(t, afterChainNode(t, h, "worker.w1").AfterSteps)

	assert.NotEmpty(t, h.mergeCtrl.cancelSnapshots(), "an enqueued merge must be cancelled by the cascade")
	requireRunNodeStatus(t, h, "merge.integrate", node.StatusPending)
	assert.Equal(t, run.RunStatusRunning, afterChainState(t, h).Status)
}

func TestRunActor_TrapStepsAreDeclarative(t *testing.T) {
	t.Parallel()
	h := startAfterChainRun(t, "run-trap-declarative", `
trap "human" "review" {
  prompt  = "Ship this revision?"
  pass_on = ["approve"]

  option "approve" {
    label = "Approve"
  }
}

trap "timer" "bake" {
  duration = "10m"
}

worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
}
`)

	state := afterChainState(t, h)
	for _, n := range state.Nodes {
		assert.NotEqual(t, "trap", n.Kind, "trap blocks must never own a host node record: %s", n.CanonicalAddress)
		assert.NotContains(t, n.CanonicalAddress, "trap.")
	}
	assert.Zero(t, h.nodeCtrl.snapshot(h.runID, "trap.human.review").startCalls,
		"trap blocks must never be dispatched to a NodeActor")
	assert.Zero(t, h.nodeCtrl.snapshot(h.runID, "trap.timer.bake").startCalls)

	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)
	state = afterChainState(t, h)
	assert.Equal(t, run.RunStatusSucceeded, state.Status,
		"declarative trap blocks must never gate run success")
	assert.Equal(t, 0, h.actionDisp.dispatchCount())
}

// ---------------------------------------------------------------------------
// Slice 052c — RunActor-driven `trap "probe"` / `trap "github_pr"` polling.
// ---------------------------------------------------------------------------

// pollWireValue encodes a cty value as the wire shape `PollTrapResponse.Output` carries.
func pollWireValue(t *testing.T, v cty.Value) daemon.ActionWireValue {
	t.Helper()
	typeJSON, err := ctyjson.MarshalType(v.Type())
	require.NoError(t, err)
	valueJSON, err := ctyjson.Marshal(v, v.Type())
	require.NoError(t, err)
	return daemon.ActionWireValue{TypeJSON: typeJSON, ValueJSON: valueJSON}
}

// awaitPolls waits until the fake dispatcher recorded at least want poll attempts.
func awaitPolls(t *testing.T, h *runHarness, want int) []pollTrapCall {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if calls := h.actionDisp.pollCallSnapshot(); len(calls) >= want {
			return calls
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("expected %d trap polls, got %d", want, h.actionDisp.pollCount())
	return nil
}

// awaitNoMorePolls asserts no further poll is dispatched within a short settle window.
func awaitNoMorePolls(t *testing.T, h *runHarness, want int) {
	t.Helper()
	deadline := time.Now().Add(150 * time.Millisecond)
	for time.Now().Before(deadline) {
		if got := h.actionDisp.pollCount(); got != want {
			t.Fatalf("expected exactly %d trap polls, got %d", want, got)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// awaitAdvanceCalls waits until the host NodeActor recorded want rework advances.
func awaitAdvanceCalls(t *testing.T, h *runHarness, canon string, want int) fakeNodeRecord {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		rec := h.nodeCtrl.snapshot(h.runID, canon)
		if len(rec.advanceCalls) >= want {
			return rec
		}
		time.Sleep(2 * time.Millisecond)
	}
	rec := h.nodeCtrl.snapshot(h.runID, canon)
	t.Fatalf("expected %d advance calls on %s, got %d", want, canon, len(rec.advanceCalls))
	return rec
}

const probeTrapRoots = `
trap "probe" "gate" {
  tool      = go_tool.list.id
  sandbox   = sandbox.go_env
  pass_on   = ["ready"]
}
`

const probeTrapWorkerTail = `
action "tool" "publish" {
  tool = go_tool.list.id
}

worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
  after         = %AFTER%
}
`

// startProbeTrapRun starts a run whose `w1` host owns the given trap chain.
func startProbeTrapRun(t *testing.T, runID, trapBody, after string) *runHarness {
	t.Helper()
	body := trapBody
	if body == "" {
		body = probeTrapRoots
	}
	body += strings.ReplaceAll(probeTrapWorkerTail, "%AFTER%", after)
	return startAfterChainRun(t, runID, body)
}

// pendingPRClosedCard returns the pending RunActor-owned `trap_pr_closed` card.
func pendingPRClosedCard(t *testing.T, h *runHarness) *node.DecisionCard {
	t.Helper()
	resp, err := h.runActor.ListDecisions(h.ctx, &run.ListDecisionsReq{})
	require.NoError(t, err)
	for i := range resp.Decisions {
		if resp.Decisions[i].Kind == node.DecisionKindTrapPRClosed &&
			resp.Decisions[i].Status == node.DecisionStatusPending {
			card := resp.Decisions[i]
			return &card
		}
	}
	return nil
}

// awaitAfterStep waits until the after-step at index satisfies ok. Poll replies apply
// asynchronously, so tests must settle on persisted state rather than on dispatch counts alone.
func awaitAfterStep(t *testing.T, h *runHarness, hostCanon string, index int, what string, ok func(run.AfterStepRecord) bool) run.NodeRunSummary {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var last run.NodeRunSummary
	for time.Now().Before(deadline) {
		last = afterChainNode(t, h, hostCanon)
		if index < len(last.AfterSteps) && ok(last.AfterSteps[index]) {
			return last
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("after step %d of %s did not become %s, last step %+v", index, hostCanon, what, last.AfterSteps)
	return last
}

// awaitRunStatus waits until the mirrored run state reaches want.
func awaitRunStatus(t *testing.T, h *runHarness, want run.RunStatus) *run.GetRunStateResp {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var last *run.GetRunStateResp
	for time.Now().Before(deadline) {
		last = afterChainState(t, h)
		if last.Status == want {
			return last
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("run did not reach %s, last status %s (nodes %+v)", want, last.Status, last.Nodes)
	return last
}

// awaitAfterStepSettled waits until no trap poll is in flight for the after step.
func awaitAfterStepSettled(t *testing.T, h *runHarness, hostCanon string, index int) run.NodeRunSummary {
	t.Helper()
	return awaitAfterStep(t, h, hostCanon, index, "settled", func(r run.AfterStepRecord) bool {
		return !r.PollInFlight
	})
}

// awaitAfterStepObserved waits until the after step persisted want as its last observation.
func awaitAfterStepObserved(t *testing.T, h *runHarness, hostCanon string, index int, want string) run.NodeRunSummary {
	t.Helper()
	return awaitAfterStep(t, h, hostCanon, index, "observed "+want, func(r run.AfterStepRecord) bool {
		return r.LastObserved == want
	})
}

// TestRunActorTrapProbeImmediatePollAndDefaultInterval covers the `t=0` poll, the default 1m
// cadence, the periodic reminder and the zero-slot guarantee.
func TestRunActorTrapProbeImmediatePollAndDefaultInterval(t *testing.T) {
	t.Parallel()
	h := startProbeTrapRun(t, "run-trap-poll-immediate", "", "[trap.probe.gate]")

	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)

	calls := awaitPolls(t, h, 1)
	require.Len(t, calls, 1, "arming must publish exactly one immediate poll")
	assert.Equal(t, "sofa-worker-1", calls[0].AppID, "polls must target the healthy worker app")
	assert.Equal(t, "trap.probe.gate", calls[0].Req.Address)
	assert.Equal(t, "probe", calls[0].Req.TrapType)
	require.NotNil(t, calls[0].Req.PollIntervalNanos)
	assert.Equal(t, int64(time.Minute), *calls[0].Req.PollIntervalNanos,
		"an omitted poll_interval must default to runtime.DefaultTrapPollInterval")
	assert.Equal(t, uint64(1), calls[0].Req.Epoch)
	assert.Equal(t, shaW1, calls[0].Req.ExpectedHeadSHA, "polling must be fenced on the caller commit")
	assert.Equal(t, 0, calls[0].Req.StepIndex)
	assert.NotNil(t, calls[0].Req.Caller)

	host := awaitAfterStepObserved(t, h, "worker.w1", 0, "pending")
	assert.Equal(t, node.StatusArmed, host.AfterSteps[0].Status)
	assert.Equal(t, time.Minute, host.AfterSteps[0].PollInterval)
	assert.Equal(t, shaW1, host.AfterSteps[0].ExpectedHeadSHA)
	assert.Equal(t, node.StatusRunning, host.Status)
	assert.Equal(t, run.RunStatusRunning, afterChainState(t, h).Status)
	assert.Equal(t, 0, processSlotSum(h), "a polling trap must never hold a worker slot")
	assert.Equal(t, 0, h.actionDisp.dispatchCount(), "a polling trap must never dispatch an after action")

	reminderName := run.TrapPollReminderName("worker.w1", 0, 1)
	awaitReminderRegistered(t, h, reminderName)
	var found bool
	for _, call := range h.remSched.periodicSnapshot() {
		if call.name == reminderName {
			found = true
			assert.Equal(t, time.Minute, call.period)
			assert.Equal(t, time.Minute, call.due)
		}
	}
	assert.True(t, found, "the poll reminder must be periodic, not one-shot")

	// A second reconcile inside the same interval must not poll again.
	_, err := h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "after_step"})
	require.NoError(t, err)
	awaitNoMorePolls(t, h, 1)
}

// TestRunActorTrapProbePassAdvancesChain covers a PASS poll unblocking the serial chain.
func TestRunActorTrapProbePassAdvancesChain(t *testing.T) {
	t.Parallel()
	h := startProbeTrapRun(t, "run-trap-poll-pass", "", "[trap.probe.gate, action.tool.publish]")

	h.actionDisp.queuePolls(
		daemon.PollTrapResponse{State: "WAITING", Summary: "pending"},
		daemon.PollTrapResponse{
			State:   "PASS",
			Summary: "ready",
			Output: pollWireValue(t, cty.ObjectVal(map[string]cty.Value{
				"outcome": cty.StringVal("ready"),
				"summary": cty.StringVal("all green"),
			})),
		},
	)

	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)
	awaitAfterStepStatus(t, h, "worker.w1", 0, node.StatusArmed)
	awaitPolls(t, h, 1)
	assert.Equal(t, 0, h.actionDisp.dispatchCount(), "the next step must stay parked while polling")
	awaitAfterStepSettled(t, h, "worker.w1", 0)

	h.clock.Advance(time.Minute)
	reminderName := run.TrapPollReminderName("worker.w1", 0, 1)
	h.runActor.ReminderCall(reminderName, nil, "", "")

	host := awaitAfterStepStatus(t, h, "worker.w1", 0, node.StatusSucceeded)
	require.NotNil(t, host.AfterSteps[0].Output)
	passedType, err := ctyjson.ImpliedType(host.AfterSteps[0].Output.ValueJSON)
	require.NoError(t, err)
	passed, err := ctyjson.Unmarshal(host.AfterSteps[0].Output.ValueJSON, passedType)
	require.NoError(t, err)
	assert.Equal(t, "ready", passed.GetAttr("outcome").AsString())

	dispatches := awaitAfterDispatches(t, h, 1)
	assert.Len(t, dispatches, 1, "a PASS must dispatch the next after step exactly once")
	awaitAfterStepStatus(t, h, "worker.w1", 1, node.StatusSucceeded)
	assert.False(t, h.remSched.isRegistered(reminderName), "a PASS must unregister the poll reminder")
	assert.Equal(t, 0, processSlotSum(h))
	awaitRunStatus(t, h, run.RunStatusSucceeded)
}

// TestRunActorTrapProbeTimeoutFailsStepAndRunWithLastObserved covers outer timeout enforcement.
func TestRunActorTrapProbeTimeoutFailsStepAndRunWithLastObserved(t *testing.T) {
	t.Parallel()
	h := startProbeTrapRun(t, "run-trap-poll-timeout", `
trap "probe" "gate" {
  tool      = go_tool.list.id
  sandbox   = sandbox.go_env
  pass_on   = ["ready"]
  timeout   = "5m"
}
`, "[trap.probe.gate]")

	h.actionDisp.queuePolls(daemon.PollTrapResponse{State: "WAITING", Summary: "checks running"})
	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)
	awaitAfterStepStatus(t, h, "worker.w1", 0, node.StatusArmed)
	awaitPolls(t, h, 1)
	awaitAfterStepObserved(t, h, "worker.w1", 0, "checks running")

	h.clock.Advance(6 * time.Minute)
	reminderName := run.TrapPollReminderName("worker.w1", 0, 1)
	h.runActor.ReminderCall(reminderName, nil, "", "")

	host := awaitAfterNode(t, h, "worker.w1", node.StatusFailed)
	require.Len(t, host.AfterSteps, 1)
	assert.Equal(t, node.StatusFailed, host.AfterSteps[0].Status)
	assert.Equal(t, "timeout", host.AfterSteps[0].Outcome)
	assert.Contains(t, host.AfterSteps[0].ErrorMessage, "5m0s")
	assert.Contains(t, host.AfterSteps[0].ErrorMessage, "checks running",
		"the timeout must report the last observed status")
	assert.Equal(t, run.RunStatusFailed, afterChainState(t, h).Status)
	assert.False(t, h.remSched.isRegistered(reminderName), "a timeout must unregister the poll reminder")

	awaitNoMorePolls(t, h, 1)
	h.runActor.ReminderCall(reminderName, nil, "", "")
	awaitNoMorePolls(t, h, 1)
	assert.Equal(t, 0, processSlotSum(h))
}

// TestRunActorTrapProbeReworkRoutesOnceWithStaleSHAGuard covers 051 routing reuse plus the
// stale-head-SHA fence across a re-resolved chain.
func TestRunActorTrapProbeReworkRoutesOnceWithStaleSHAGuard(t *testing.T) {
	t.Parallel()
	h := startProbeTrapRun(t, "run-trap-poll-rework", `
trap "probe" "gate" {
  tool      = go_tool.list.id
  sandbox   = sandbox.go_env
  pass_on   = ["ready"]

  rework "improve" {
    on          = ["needs_work"]
    max_reworks = 3
  }
}
`, "[trap.probe.gate]")

	reworkResp := daemon.PollTrapResponse{
		State: "REWORK", ReworkName: "improve", ReworkOn: "needs_work", Summary: "needs work",
	}
	h.actionDisp.queuePolls(reworkResp)
	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)
	awaitPolls(t, h, 1)

	rec := awaitAdvanceCalls(t, h, "worker.w1", 1)
	assert.Equal(t, uint64(2), rec.advanceCalls[0].ExpectedEpoch,
		"the caller must be advanced on the next epoch")
	assert.False(t, h.remSched.isRegistered(run.TrapPollReminderName("worker.w1", 0, 1)),
		"a successful poll rework must unregister the periodic reminder before the next callback")
	assert.Contains(t, rec.advanceCalls[0].Reason, "needs work")
	assert.Empty(t, h.nodeCtrl.afterStepsMirror(h.runID, "worker.w1"),
		"a poll rework must clear the resolved chain before re-running")

	// The upstream never moved: the re-run re-arms the trap on the SAME head SHA, so the stale
	// guard must suppress a second advance.
	h.actionDisp.queuePolls(reworkResp)
	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)
	awaitPolls(t, h, 2)
	host := awaitAfterStep(t, h, "worker.w1", 0, "stale rework notice", func(r run.AfterStepRecord) bool {
		return r.Status == node.StatusArmed && strings.Contains(r.LastObserved, "rework already requested")
	})

	rec = h.nodeCtrl.snapshot(h.runID, "worker.w1")
	assert.Len(t, rec.advanceCalls, 1, "an unchanged head SHA must never trigger a second rework")
	assert.Equal(t, node.StatusArmed, host.AfterSteps[0].Status, "the trap must keep polling")
	assert.Equal(t, 0, processSlotSum(h))
}

// TestRunActorTrapProbeTransportErrorStaysArmed covers a failed poll RPC.
func TestRunActorTrapProbeTransportErrorStaysArmed(t *testing.T) {
	t.Parallel()
	h := startProbeTrapRun(t, "run-trap-poll-transport", `
trap "probe" "gate" {
  tool      = go_tool.list.id
  sandbox   = sandbox.go_env
  pass_on   = ["ready"]
  timeout   = "5m"
}
`, "[trap.probe.gate]")

	h.actionDisp.mu.Lock()
	h.actionDisp.pollErr = errors.New("worker unreachable")
	h.actionDisp.mu.Unlock()

	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)
	awaitPolls(t, h, 1)

	host := awaitAfterStepSettled(t, h, "worker.w1", 0)
	assert.Equal(t, node.StatusArmed, host.AfterSteps[0].Status)
	assert.Equal(t, node.StatusRunning, host.Status)
	assert.Equal(t, run.RunStatusRunning, afterChainState(t, h).Status)

	// The outer timeout still applies once the transport keeps failing.
	h.clock.Advance(6 * time.Minute)
	h.runActor.ReminderCall(run.TrapPollReminderName("worker.w1", 0, 1), nil, "", "")
	host = awaitAfterNode(t, h, "worker.w1", node.StatusFailed)
	require.Len(t, host.AfterSteps, 1)
	assert.Equal(t, "timeout", host.AfterSteps[0].Outcome)
	assert.Equal(t, 0, processSlotSum(h))
}

// TestRunActorTrapGitHubPRMergedPublishesMergeSHAUpstream covers adopting the merged PR as the
// new upstream of the host.
func TestRunActorTrapGitHubPRMergedPublishesMergeSHAUpstream(t *testing.T) {
	t.Parallel()
	h := startProbeTrapRun(t, "run-trap-poll-merged", `
trap "github_pr" "ship" {
  source    = source.project
  pr_number = 42
  pass_on   = ["merged"]
}
`, "[trap.github_pr.ship]")

	h.actionDisp.queuePolls(daemon.PollTrapResponse{
		State:         "PASS",
		Summary:       "merged",
		Output:        pollWireValue(t, cty.ObjectVal(map[string]cty.Value{"outcome": cty.StringVal("merged")})),
		UpdatedURL:    "https://github.com/example/sofa",
		UpdatedBranch: "main",
		UpdatedSHA:    "merge123",
	})

	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)

	calls := awaitPolls(t, h, 1)
	assert.Equal(t, "github_pr", calls[0].Req.TrapType)
	assert.Equal(t, []string{"merged"}, calls[0].Req.PassOn)

	awaitRunStatus(t, h, run.RunStatusSucceeded)
	host := awaitAfterNode(t, h, "worker.w1", node.StatusSucceeded)
	require.Len(t, host.AfterSteps, 1)
	assert.Equal(t, node.StatusSucceeded, host.AfterSteps[0].Status)
	assert.Equal(t, "main", host.WorkBranch, "a merged PR must publish its base branch upstream")
	assert.Equal(t, "merge123", host.CommitSHA, "a merged PR must publish its merge commit upstream")
	assert.Equal(t, run.RunStatusSucceeded, afterChainState(t, h).Status)
	assert.Equal(t, 0, processSlotSum(h))
}

const prClosedTrapRoots = `
trap "github_pr" "ship" {
  source    = source.project
  pr_number = 42
  pass_on   = ["merged"]

  rework "improve" {
    on          = ["changes_requested"]
    max_reworks = 1
  }
}
`

// prClosedResponse is the frozen 052b closed-without-merge outcome.
func prClosedResponse() daemon.PollTrapResponse {
	return daemon.PollTrapResponse{
		State:        "PR_CLOSED",
		Summary:      "PR #42 was closed without being merged",
		LastObserved: "closed",
		Details: map[string]string{
			"decision_kind": "trap_pr_closed",
			"pr_number":     "42",
			"url":           "https://github.com/example/sofa/pull/42",
			"reason":        "closed",
			"options":       "continue_rework,abort_run",
		},
	}
}

// parkOnClosedPR drives the trap into PR_CLOSED and returns the parked host.
func parkOnClosedPR(t *testing.T, h *runHarness, sha string) run.NodeRunSummary {
	t.Helper()
	h.actionDisp.queuePolls(prClosedResponse())
	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), sha, nil)
	host := awaitAfterStepStatus(t, h, "worker.w1", 0, node.StatusWaitingHuman)
	awaitRunStatus(t, h, run.RunStatusWaitingHuman)
	return host
}

// TestRunActorTrapPRClosedRaisesRunActorCardAndWaits covers the RunActor-owned card.
func TestRunActorTrapPRClosedRaisesRunActorCardAndWaits(t *testing.T) {
	t.Parallel()
	h := startProbeTrapRun(t, "run-trap-poll-prclosed", prClosedTrapRoots, "[trap.github_pr.ship]")

	host := parkOnClosedPR(t, h, shaW1)
	require.Len(t, host.AfterSteps, 1)
	assert.Equal(t, node.StatusWaitingHuman, host.AfterSteps[0].Status)
	assert.Equal(t, 0, processSlotSum(h), "a closed PR must never hold a worker slot")

	card := pendingPRClosedCard(t, h)
	require.NotNil(t, card, "a closed PR must raise a trap_pr_closed card")
	assert.Equal(t, []string{"continue_rework", "abort_run"}, card.Options)
	assert.Equal(t, "github_pr", card.TrapType)
	assert.Equal(t, "trap.github_pr.ship", card.TrapName)
	assert.Contains(t, card.Question, "#42")
	assert.Contains(t, card.Question, "https://github.com/example/sofa/pull/42")
	assert.Contains(t, card.Question, "closed without being merged")
	assert.Equal(t, "PR #42 was closed without being merged", card.Context)

	reminderName := run.TrapPollReminderName("worker.w1", 0, 1)
	awaitNoMorePolls(t, h, 1)
	assert.False(t, h.remSched.isRegistered(reminderName), "a closed PR must pause the poll reminder")

	h.runActor.ReminderCall(reminderName, nil, "", "")
	awaitNoMorePolls(t, h, 1)
}

// A node-scoped ListDecisions request returns only that host's RunActor-owned trap gate, which is
// what lets the REST node projection and the board-message guard read the real parked card without
// enumerating every node of the run.
func TestRunActorListDecisionsScopesRunOwnedTrapsToHost(t *testing.T) {
	t.Parallel()
	h := startProbeTrapRun(t, "run-trap-scope-decisions", prClosedTrapRoots, "[trap.github_pr.ship]")

	host := parkOnClosedPR(t, h, shaW1)
	card := pendingPRClosedCard(t, h)
	require.NotNil(t, card)
	require.Equal(t, host.CanonicalAddress, card.NodeAddr)

	scoped, err := h.runActor.ListDecisions(h.ctx, &run.ListDecisionsReq{NodeAddr: card.NodeAddr})
	require.NoError(t, err)
	require.Len(t, scoped.Decisions, 1)
	assert.Equal(t, card.CardID, scoped.Decisions[0].CardID)
	assert.Equal(t, node.DecisionKindTrapPRClosed, scoped.Decisions[0].Kind)
	assert.Equal(t, node.DecisionStatusPending, scoped.Decisions[0].Status)

	other, err := h.runActor.ListDecisions(h.ctx, &run.ListDecisionsReq{NodeAddr: "worker.unrelated"})
	require.NoError(t, err)
	assert.Empty(t, other.Decisions, "a node-scoped read must not leak another host's gate")
}

// TestRunActorTrapPRClosedContinueReworkBypassesMaxReworks covers the human override: the
// trap's `max_reworks = 1` budget is already exhausted by a normal rework.
func TestRunActorTrapPRClosedContinueReworkBypassesMaxReworks(t *testing.T) {
	t.Parallel()
	h := startProbeTrapRun(t, "run-trap-poll-continue", prClosedTrapRoots, "[trap.github_pr.ship]")

	// Exhaust the single allowed rework through the ordinary `changes_requested` path.
	h.actionDisp.queuePolls(daemon.PollTrapResponse{
		State: "REWORK", ReworkName: "improve", ReworkOn: "changes_requested", Summary: "please fix",
	})
	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)
	awaitAdvanceCalls(t, h, "worker.w1", 1)

	// The re-run lands on a new head SHA, so the trap re-arms and observes the closed PR.
	host := parkOnClosedPR(t, h, shaW2)
	_ = host
	require.Len(t, h.nodeCtrl.snapshot(h.runID, "worker.w1").advanceCalls, 1,
		"the trap budget must be exhausted before the human override")

	card := pendingPRClosedCard(t, h)
	require.NotNil(t, card)

	answer, err := h.runActor.SubmitTrapDecision(h.ctx, &run.SubmitTrapDecisionReq{
		CardID:         card.CardID,
		SelectedOption: "continue_rework",
	})
	require.NoError(t, err)
	assert.True(t, answer.Accepted)
	assert.Equal(t, node.DecisionStatusAnswered, answer.Card.Status)
	assert.Equal(t, run.RunStatusRunning, answer.RunStatus)

	rec := awaitAdvanceCalls(t, h, "worker.w1", 2)
	assert.Equal(t, uint64(3), rec.advanceCalls[1].ExpectedEpoch)
	assert.Contains(t, rec.advanceCalls[1].Reason, "human requested another rework round")
	assert.Empty(t, h.nodeCtrl.afterStepsMirror(h.runID, "worker.w1"),
		"the chain must be cleared for the re-run")
	assert.Equal(t, 0, processSlotSum(h))
}

// TestRunActorTrapPRClosedAbortFailsRunCleanly covers the abort branch and option validation.
func TestRunActorTrapPRClosedAbortFailsRunCleanly(t *testing.T) {
	t.Parallel()
	h := startProbeTrapRun(t, "run-trap-poll-abort", prClosedTrapRoots, "[trap.github_pr.ship]")
	parkOnClosedPR(t, h, shaW1)

	card := pendingPRClosedCard(t, h)
	require.NotNil(t, card)

	answer, err := h.runActor.SubmitTrapDecision(h.ctx, &run.SubmitTrapDecisionReq{
		CardID:         card.CardID,
		SelectedOption: "abort_run",
	})
	require.NoError(t, err)
	assert.True(t, answer.Accepted)
	assert.Equal(t, run.RunStatusFailed, answer.RunStatus)

	host := awaitAfterNode(t, h, "worker.w1", node.StatusFailed)
	require.Len(t, host.AfterSteps, 1)
	assert.Equal(t, "aborted", host.AfterSteps[0].Outcome)
	assert.Contains(t, host.AfterSteps[0].ErrorMessage, "closed without merge; run aborted by human")
	assert.Equal(t, run.RunStatusFailed, afterChainState(t, h).Status)
	assert.Empty(t, h.nodeCtrl.snapshot(h.runID, "worker.w1").advanceCalls)
	assert.Equal(t, 0, processSlotSum(h))
	assert.False(t, h.remSched.isRegistered(run.TrapPollReminderName("worker.w1", 0, 1)),
		"abort must unregister the poll reminder")
	assert.Greater(t, h.remSched.reconcileUnregisters(), 0,
		"abort must go through the terminal publication path and stop the reconcile reminder")
	opSummary, err := h.opActor.GetRunSummary(h.ctx, &run.GetRunSummaryReq{RunID: h.runID})
	require.NoError(t, err)
	require.True(t, opSummary.Found)
	assert.Equal(t, run.RunStatusFailed, opSummary.Summary.Status, "abort must publish FAILED to the operator index")
}

// TestRunActorTrapPRClosedRejectsUnsupportedOption keeps the card pending on a bad answer.
func TestRunActorTrapPRClosedRejectsUnsupportedOption(t *testing.T) {
	t.Parallel()
	h := startProbeTrapRun(t, "run-trap-poll-badoption", prClosedTrapRoots, "[trap.github_pr.ship]")
	parkOnClosedPR(t, h, shaW1)

	card := pendingPRClosedCard(t, h)
	require.NotNil(t, card)

	bad, err := h.runActor.SubmitTrapDecision(h.ctx, &run.SubmitTrapDecisionReq{
		CardID:         card.CardID,
		SelectedOption: "explode",
	})
	require.NoError(t, err)
	assert.False(t, bad.Accepted)
	assert.Contains(t, bad.ErrorMessage, `unsupported option "explode"`)
	assert.Equal(t, run.RunStatusWaitingHuman, bad.RunStatus, "a rejected answer must leave the run parked")
	require.NotNil(t, pendingPRClosedCard(t, h), "the card must stay pending")
}

// TestRunActorTrapPollColdStartHealsInFlightAndReminder covers crash recovery of a dispatch that
// never replied: a fresh actor over the persisted state must retry it and re-register reminders.
func TestRunActorTrapPollColdStartHealsInFlightAndReminder(t *testing.T) {
	t.Parallel()
	h := startProbeTrapRun(t, "run-trap-poll-coldstart", "", "[trap.probe.gate]")

	release := make(chan struct{})
	var once sync.Once
	h.actionDisp.setPollHook(func(_ string, req daemon.PollTrapRequest) (daemon.PollTrapResponse, error) {
		var first bool
		once.Do(func() { first = true })
		if first {
			<-release
		}
		return stampPollResponse(req, daemon.PollTrapResponse{State: "WAITING", Summary: "pending"}), nil
	})
	defer close(release)

	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)
	awaitPolls(t, h, 1)
	host := awaitAfterStepStatus(t, h, "worker.w1", 0, node.StatusArmed)
	require.True(t, host.AfterSteps[0].PollInFlight, "an outstanding dispatch must stay in flight")

	// Cold activation: a brand new actor over the same persisted state, with the dispatch still
	// hung and the scheduler registration lost.
	h.remSched.clear()
	h.rebuildColdRunActor(t)
	h.clock.Advance(2 * time.Minute)
	_, err := h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "activate"})
	require.NoError(t, err)
	awaitPolls(t, h, 2)
	assert.True(t, h.remSched.isRegistered(run.TrapPollReminderName("worker.w1", 0, 1)),
		"cold start must re-register the periodic poll reminder")

	host = awaitAfterStepSettled(t, h, "worker.w1", 0)
	assert.Equal(t, node.StatusArmed, host.AfterSteps[0].Status)
	assert.Equal(t, 0, processSlotSum(h))
}

// TestRunActorTrapPollColdStartRecoversLostReminder covers a first registration that failed: the
// persisted due marker must never stand in for a real registration, otherwise the next reconcile
// would skip the ensure and the reminder would be lost forever.
func TestRunActorTrapPollColdStartRecoversLostReminder(t *testing.T) {
	t.Parallel()
	h := startProbeTrapRun(t, "run-trap-poll-lost-reminder", "", "[trap.probe.gate]")

	// The scheduler is down for the whole arming phase, so no registration ever happened.
	h.remSched.failEnsures()
	h.actionDisp.queuePolls(daemon.PollTrapResponse{State: "WAITING", Summary: "pending"})
	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)
	awaitPolls(t, h, 1)
	awaitAfterStepObserved(t, h, "worker.w1", 0, "pending")

	reminderName := run.TrapPollReminderName("worker.w1", 0, 1)
	require.False(t, h.remSched.isRegistered(reminderName), "the injected outage must register nothing")

	// A fresh actor recomputes exactly the due time the arm did: with an intent-based marker the
	// ensure would be skipped and the reminder would never fire again.
	h.rebuildColdRunActor(t)
	h.remSched.allowEnsures()
	_, err := h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "activate"})
	require.NoError(t, err)
	assert.True(t, h.remSched.isRegistered(reminderName),
		"a reminder whose first registration failed must be re-registered")

	// The recovered reminder really drives the next poll.
	h.clock.Advance(time.Minute)
	h.runActor.ReminderCall(reminderName, nil, "", "")
	awaitPolls(t, h, 2)
	assert.Equal(t, 0, processSlotSum(h))
}

// TestRunActorTrapPollReminderIgnoredAfterTerminalRun covers the terminal reminder sweep: a poll
// reminder that fires after the run finished must be torn down instead of polling.
func TestRunActorTrapPollReminderIgnoredAfterTerminalRun(t *testing.T) {
	t.Parallel()
	h := startProbeTrapRun(t, "run-trap-poll-terminal", "", "[trap.probe.gate]")

	h.actionDisp.queuePolls(
		daemon.PollTrapResponse{State: "WAITING", Summary: "pending"},
		daemon.PollTrapResponse{
			State:  "PASS",
			Output: pollWireValue(t, cty.ObjectVal(map[string]cty.Value{"outcome": cty.StringVal("ready")})),
		},
	)
	h.clock.Advance(time.Second)
	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)
	awaitPolls(t, h, 1)
	awaitAfterStepSettled(t, h, "worker.w1", 0)

	reminderName := run.TrapPollReminderName("worker.w1", 0, 1)
	h.clock.Advance(time.Minute)
	h.runActor.ReminderCall(reminderName, nil, "", "")
	awaitRunStatus(t, h, run.RunStatusSucceeded)
	awaitPolls(t, h, 2)

	h.runActor.ReminderCall(reminderName, nil, "", "")
	awaitNoMorePolls(t, h, 2)
	assert.False(t, h.remSched.isRegistered(reminderName),
		"a reminder fired after a terminal run must be unregistered")
}

// TestRunActorTrapPollReplyFences rejects every reply that violates one fencing rule. A poll
// result may only mutate state when it comes from the selected worker process and host, echoes
// the current run/epoch/step/SHA, owns the outstanding dispatch and arrives before the deadline.
func TestRunActorTrapPollReplyFences(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		mutate func(req daemon.PollTrapRequest, resp *daemon.PollTrapResponse)
	}{
		{name: "not-accepted", mutate: func(_ daemon.PollTrapRequest, resp *daemon.PollTrapResponse) {
			resp.Accepted = false
		}},
		{name: "empty-process", mutate: func(_ daemon.PollTrapRequest, resp *daemon.PollTrapResponse) {
			resp.ProcessID = ""
		}},
		{name: "wrong-process", mutate: func(_ daemon.PollTrapRequest, resp *daemon.PollTrapResponse) {
			resp.ProcessID = "proc-other"
		}},
		{name: "empty-host", mutate: func(_ daemon.PollTrapRequest, resp *daemon.PollTrapResponse) {
			resp.HostNodeAddr = ""
		}},
		{name: "wrong-host", mutate: func(_ daemon.PollTrapRequest, resp *daemon.PollTrapResponse) {
			resp.HostNodeAddr = "worker.w2"
		}},
		{name: "wrong-run", mutate: func(_ daemon.PollTrapRequest, resp *daemon.PollTrapResponse) {
			resp.RunID = "run-somebody-else"
		}},
		{name: "wrong-epoch", mutate: func(_ daemon.PollTrapRequest, resp *daemon.PollTrapResponse) {
			resp.Epoch = 9
		}},
		{name: "wrong-step", mutate: func(_ daemon.PollTrapRequest, resp *daemon.PollTrapResponse) {
			resp.StepIndex = 3
		}},
		{name: "stale-head-sha", mutate: func(_ daemon.PollTrapRequest, resp *daemon.PollTrapResponse) {
			resp.ExpectedHeadSHA = "0000000000000000000000000000000000000000"
		}},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			runID := fmt.Sprintf("run-trap-poll-fence-%d", i)
			h := startProbeTrapRun(t, runID, "", "[trap.probe.gate]")
			h.actionDisp.setPollMutate(func(req daemon.PollTrapRequest, resp *daemon.PollTrapResponse) {
				resp.State = "PASS"
				resp.Output = pollWireValue(t, cty.ObjectVal(map[string]cty.Value{"outcome": cty.StringVal("ready")}))
				tc.mutate(req, resp)
			})
			h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)
			awaitPolls(t, h, 1)
			awaitNoMorePolls(t, h, 1)

			host := afterChainNode(t, h, "worker.w1")
			require.Len(t, host.AfterSteps, 1)
			assert.Equal(t, node.StatusArmed, host.AfterSteps[0].Status,
				"a fenced reply must never resolve the armed step")
			assert.Empty(t, host.AfterSteps[0].LastObserved, "a fenced reply must not be observed")
			assert.Nil(t, host.AfterSteps[0].Output, "a fenced reply must not publish output")
			assert.Equal(t, run.RunStatusRunning, afterChainState(t, h).Status)
			assert.Empty(t, h.nodeCtrl.snapshot(h.runID, "worker.w1").advanceCalls)
			assert.Equal(t, 0, processSlotSum(h))
		})
	}
}

// TestRunActorTrapPollReplyRejectedAfterRunDeletion drops a reply that was already on the wire
// when the operator deleted the run.
func TestRunActorTrapPollReplyRejectedAfterRunDeletion(t *testing.T) {
	t.Parallel()
	h := startProbeTrapRun(t, "run-trap-poll-fence-deleted", "", "[trap.probe.gate]")
	h.actionDisp.setPollMutate(func(_ daemon.PollTrapRequest, _ *daemon.PollTrapResponse) {
		// The dispatch runs outside the actor lock, so a concurrent operator delete is safe here.
		_, err := h.runActor.DeleteRun(h.ctx, &run.DeleteRunReq{})
		require.NoError(t, err)
	})
	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)
	awaitPolls(t, h, 1)
	awaitNoMorePolls(t, h, 1)

	st := awaitRunStatus(t, h, run.RunStatusDeleted)
	assert.Equal(t, run.RunStatusDeleted, st.Status, "a late reply must not resurrect a deleted run")
	host := afterChainNode(t, h, "worker.w1")
	require.Len(t, host.AfterSteps, 1)
	assert.NotEqual(t, node.StatusSucceeded, host.AfterSteps[0].Status)
	assert.Empty(t, h.nodeCtrl.snapshot(h.runID, "worker.w1").advanceCalls)
}

// TestRunActorTrapPollReplyRejectedAfterDeadline drops a reply that arrives after the outer
// polling timeout elapsed, even when the step is still armed and in flight.
func TestRunActorTrapPollReplyRejectedAfterDeadline(t *testing.T) {
	t.Parallel()
	h := startProbeTrapRun(t, "run-trap-poll-fence-deadline", `
trap "probe" "gate" {
  tool      = go_tool.list.id
  sandbox   = sandbox.go_env
  pass_on   = ["ready"]
  timeout   = "5m"
}
`, "[trap.probe.gate]")
	h.actionDisp.setPollMutate(func(_ daemon.PollTrapRequest, _ *daemon.PollTrapResponse) {
		h.clock.Advance(6 * time.Minute)
	})
	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)
	awaitPolls(t, h, 1)
	awaitNoMorePolls(t, h, 1)

	host := afterChainNode(t, h, "worker.w1")
	require.Len(t, host.AfterSteps, 1)
	assert.NotEqual(t, node.StatusSucceeded, host.AfterSteps[0].Status,
		"a reply past the deadline must not resolve the step")
	assert.Nil(t, host.AfterSteps[0].Output, "a reply past the deadline must not publish output")
	assert.Empty(t, h.nodeCtrl.snapshot(h.runID, "worker.w1").advanceCalls)
}

// TestRunActorTrapPollDropsSupersededReply drops a reply whose dispatch was already superseded by
// a newer poll of the same step (the token fence, not just the identity echo).
func TestRunActorTrapPollDropsSupersededReply(t *testing.T) {
	t.Parallel()
	h := startProbeTrapRun(t, "run-trap-poll-fence-superseded", "", "[trap.probe.gate]")

	blockFirst := make(chan struct{})
	firstPassed := make(chan struct{})
	var once sync.Once
	h.actionDisp.setPollHook(func(_ string, req daemon.PollTrapRequest) (daemon.PollTrapResponse, error) {
		var first bool
		once.Do(func() { first = true })
		if !first {
			return stampPollResponse(req, daemon.PollTrapResponse{State: "WAITING", Summary: "fresh"}), nil
		}
		<-blockFirst
		resp := stampPollResponse(req, daemon.PollTrapResponse{State: "PASS"})
		resp.Output = pollWireValue(t, cty.ObjectVal(map[string]cty.Value{"outcome": cty.StringVal("stale")}))
		close(firstPassed)
		return resp, nil
	})

	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)
	awaitPolls(t, h, 1)
	awaitAfterStepStatus(t, h, "worker.w1", 0, node.StatusArmed)

	// The first dispatch hangs, the grace window elapses and a second poll supersedes it.
	h.clock.Advance(2 * time.Minute)
	_, err := h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "reminder"})
	require.NoError(t, err)
	awaitPolls(t, h, 2)
	awaitAfterStepObserved(t, h, "worker.w1", 0, "fresh")

	// Only now does the superseded PASS arrive: its token no longer owns the step.
	close(blockFirst)
	<-firstPassed
	awaitNoMorePolls(t, h, 2)
	host := awaitAfterStepSettled(t, h, "worker.w1", 0)
	assert.Equal(t, node.StatusArmed, host.AfterSteps[0].Status,
		"a superseded dispatch must never resolve the step")
	assert.Equal(t, "fresh", host.AfterSteps[0].LastObserved)
	assert.Empty(t, h.nodeCtrl.snapshot(h.runID, "worker.w1").advanceCalls)
}

// TestRunActorTrapPRClosedCardSurvivesReconcile keeps an unanswered closed-PR card parked: an
// ordinary reconcile must not reset the run to RUNNING while the human answer is outstanding.
func TestRunActorTrapPRClosedCardSurvivesReconcile(t *testing.T) {
	t.Parallel()
	h := startProbeTrapRun(t, "run-trap-poll-prclosed-reconcile", prClosedTrapRoots, "[trap.github_pr.ship]")
	parkOnClosedPR(t, h, shaW1)

	for i := 0; i < 2; i++ {
		_, err := h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "activate"})
		require.NoError(t, err)
		st := afterChainState(t, h)
		assert.Equal(t, run.RunStatusWaitingHuman, st.Status,
			"a pending closed-PR card must keep the run in WAITING_HUMAN across reconciles: %s", st.ErrorMessage)
		require.NotNil(t, pendingPRClosedCard(t, h), "the card must stay pending")
	}
	host := afterChainNode(t, h, "worker.w1")
	require.Len(t, host.AfterSteps, 1)
	assert.Equal(t, node.StatusWaitingHuman, host.AfterSteps[0].Status)
}

// TestRunActorTrapPollRemindersSweptOnRunDeletion unregisters every armed poll reminder when the
// operator deletes the run.
func TestRunActorTrapPollRemindersSweptOnRunDeletion(t *testing.T) {
	t.Parallel()
	h := startProbeTrapRun(t, "run-trap-poll-sweep-delete", "", "[trap.probe.gate]")
	h.actionDisp.queuePolls(daemon.PollTrapResponse{State: "WAITING", Summary: "pending"})
	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)
	awaitPolls(t, h, 1)
	awaitAfterStepObserved(t, h, "worker.w1", 0, "pending")

	reminderName := run.TrapPollReminderName("worker.w1", 0, 1)
	awaitReminderRegistered(t, h, reminderName)

	_, err := h.runActor.DeleteRun(h.ctx, &run.DeleteRunReq{})
	require.NoError(t, err)
	assert.False(t, h.remSched.isRegistered(reminderName),
		"deleting a run must unregister its armed poll reminders")

	h.runActor.ReminderCall(reminderName, nil, "", "")
	awaitNoMorePolls(t, h, 1)
}

// TestRunActorTrapPollRemindersSweptOnTerminalFailure unregisters the poll reminders of every
// armed host once the run terminates, including hosts that were still polling in parallel.
func TestRunActorTrapPollRemindersSweptOnTerminalFailure(t *testing.T) {
	t.Parallel()
	body := `
trap "probe" "gate1" {
  tool      = go_tool.list.id
  sandbox   = sandbox.go_env
  pass_on   = ["ready"]
  timeout   = "5m"
}

trap "probe" "gate2" {
  tool      = go_tool.list.id
  sandbox   = sandbox.go_env
  pass_on   = ["ready"]
}

action "tool" "publish" {
  tool = go_tool.list.id
}

worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
  after         = [trap.probe.gate1]
}

worker "w2" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W2"
  after         = [trap.probe.gate2]
}
`
	h := startAfterChainRun(t, "run-trap-poll-sweep-terminal", body)
	h.actionDisp.setPollHook(func(_ string, req daemon.PollTrapRequest) (daemon.PollTrapResponse, error) {
		return stampPollResponse(req, daemon.PollTrapResponse{State: "WAITING", Summary: "pending"}), nil
	})
	for _, canon := range []string{"worker.w1", "worker.w2"} {
		h.completeNode(t, canon, git.WorkBranchName(h.runID, canon), shaW1, nil)
	}
	awaitPolls(t, h, 2)
	awaitAfterStepObserved(t, h, "worker.w1", 0, "pending")
	awaitAfterStepObserved(t, h, "worker.w2", 0, "pending")

	w1Reminder := run.TrapPollReminderName("worker.w1", 0, 1)
	w2Reminder := run.TrapPollReminderName("worker.w2", 0, 1)
	awaitReminderRegistered(t, h, w1Reminder)
	awaitReminderRegistered(t, h, w2Reminder)

	// Only the first host has a timeout: its expiry terminates the run while w2 is still armed.
	h.clock.Advance(6 * time.Minute)
	h.runActor.ReminderCall(w1Reminder, nil, "", "")
	awaitRunStatus(t, h, run.RunStatusFailed)

	assert.False(t, h.remSched.isRegistered(w1Reminder), "the expired host reminder must be gone")
	assert.False(t, h.remSched.isRegistered(w2Reminder),
		"terminating the run must sweep the poll reminder of every other armed host")
}

// TestRunActor_AfterStepDispatchesSecretKeys proves the after-step payload tells the worker which
// env refs and source credentials it must scrub from action logs and errors.
func TestRunActor_AfterStepDispatchesSecretKeys(t *testing.T) {
	t.Parallel()

	runID := "run-after-secret-keys"
	h := newRunHarness(t, runID)
	h.cfgMgr.values["PROJECT_TOKEN"] = "ghp-project-token-value"

	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": afterRunRoots + `
source "private" {
  url       = "https://github.com/example/private.git"
  branch    = "main"
  token_ref = "PROJECT_TOKEN"
}

action "github_pr" "open" {
  env_refs = { GITHUB_TOKEN = "PROJECT_TOKEN" }
  config {
    title = "Release"
  }
}

worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
  after         = [action.github_pr.open]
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

	release, _ := blockActionDispatches(h)
	defer close(release)

	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)

	calls := awaitAfterDispatches(t, h, 1)
	require.Len(t, calls, 1)
	assert.Equal(t, map[string]string{"GITHUB_TOKEN": "PROJECT_TOKEN"}, calls[0].Req.EnvRefs)
	assert.Equal(t, []string{"GITHUB_TOKEN", "PROJECT_TOKEN"}, calls[0].Req.SecretKeys,
		"env refs names/values and source credential refs must all be declared secret")
}

// --- Slice 060c: targeted rerun reason, failed-node wake and event forwarding ---------------

func TestRunActor_RerunNodeTargetsReasonAtTargetOnly(t *testing.T) {
	t.Parallel()
	h := startAfterChainRun(t, "run-rerun-target-reason", `
worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
}

worker "w2" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W2"
  depends_on    = [worker.w1]
}
`)

	resp, err := h.runActor.RerunNode(h.ctx, &run.RerunNodeReq{
		NodeAddr:          "worker.w1",
		Reason:            "operator restart of w1 only",
		ClearConversation: true,
	})
	require.NoError(t, err)
	require.True(t, resp.Accepted)

	target := h.nodeCtrl.snapshot(h.runID, "worker.w1")
	require.Len(t, target.resetCalls, 1)
	assert.Equal(t, "operator restart of w1 only", target.resetCalls[0].Reason)
	assert.True(t, target.resetCalls[0].ClearConversation)

	sibling := h.nodeCtrl.snapshot(h.runID, "worker.w2")
	require.Len(t, sibling.resetCalls, 1, "the downstream cascade must still reset the sibling")
	assert.Empty(t, sibling.resetCalls[0].Reason, "a cascaded sibling must never inherit the target reason")
	assert.False(t, sibling.resetCalls[0].ClearConversation)
}

func TestRunActor_WakeFailedNodeRevivesOnlyTargetedNode(t *testing.T) {
	t.Parallel()
	h := startAfterChainRun(t, "run-wake-failed-node", `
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
`)

	for _, addr := range []string{"worker.w1", "worker.w2"} {
		rec := h.nodeCtrl.snapshot(h.runID, addr)
		h.nodeCtrl.mu.Lock()
		h.nodeCtrl.getOrInit(h.runID, addr).status = node.StatusFailed
		h.nodeCtrl.mu.Unlock()
		_, err := h.runActor.OnNodeEvent(h.ctx, &node.NodeEventNotification{
			RunID:        h.runID,
			NodeAddr:     addr,
			Epoch:        rec.epoch,
			Status:       node.StatusFailed,
			ErrorMessage: "worker crashed",
			OccurredAt:   time.Now().UTC(),
		})
		require.NoError(t, err)
	}
	awaitRunStatus(t, h, run.RunStatusFailed)
	require.Equal(t, node.StatusFailed, h.nodeCtrl.snapshot(h.runID, "worker.w2").status)

	w1 := h.nodeCtrl.snapshot(h.runID, "worker.w1")
	wake, err := h.runActor.WakeFailedNode(h.ctx, &run.WakeFailedNodeReq{
		NodeAddr: "worker.w1",
		Reason:   "retry w1 only",
		Epoch:    w1.epoch,
	})
	require.NoError(t, err)
	require.True(t, wake.Accepted, "wake response: %+v", wake)
	assert.False(t, wake.StaleEpoch)

	state := afterChainState(t, h)
	assert.Equal(t, run.RunStatusRunning, state.Status, "a targeted wake re-opens the run")
	assert.Empty(t, state.ErrorMessage)
	for _, n := range state.Nodes {
		if n.Address == "worker.w2" {
			assert.Equal(t, node.StatusFailed, n.Status, "a failed sibling must never be resurrected")
		}
	}
	assert.Equal(t, node.StatusFailed, h.nodeCtrl.snapshot(h.runID, "worker.w2").status)

	woken := h.nodeCtrl.snapshot(h.runID, "worker.w1")
	assert.Greater(t, woken.epoch, w1.epoch, "the woken node must move onto a fresh epoch")
	enqueued := fakeEnqueuedInterjections(h.nodeCtrl, h.runID, "worker.w1")
	require.Len(t, enqueued, 1)
	assert.Equal(t, "retry w1 only", enqueued[0].Message)
	assert.False(t, enqueued[0].RunPaused)
	assert.Empty(t, woken.resetCalls, "a failed-node wake is non-destructive, never a rerun reset")

	// A stale epoch is idempotent: it changes nothing and reports the fence.
	stale, err := h.runActor.WakeFailedNode(h.ctx, &run.WakeFailedNodeReq{
		NodeAddr: "worker.w1",
		Reason:   "retry w1 only",
		Epoch:    w1.epoch,
	})
	require.NoError(t, err)
	assert.False(t, stale.Accepted)
	assert.True(t, stale.StaleEpoch)
	assert.Equal(t, run.ErrCodeStaleEpoch, stale.ErrorCode)
	assert.Equal(t, node.StatusFailed, h.nodeCtrl.snapshot(h.runID, "worker.w2").status)
}

func TestRunActor_WakeFailedNodeRejectsNonFailedNode(t *testing.T) {
	t.Parallel()
	h := startAfterChainRun(t, "run-wake-not-failed", `
worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
}
`)

	wake, err := h.runActor.WakeFailedNode(h.ctx, &run.WakeFailedNodeReq{NodeAddr: "worker.w1", Reason: "not failed"})
	require.NoError(t, err)
	assert.False(t, wake.Accepted)
	assert.Equal(t, run.ErrCodeInvalidState, wake.ErrorCode)
	assert.Empty(t, h.nodeCtrl.snapshot(h.runID, "worker.w1").resetCalls)
}

func TestRunActor_NotifyNodeEventForwardsSingleNotificationIdempotently(t *testing.T) {
	t.Parallel()
	h := startAfterChainRun(t, "run-notify-event", `
worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
}
`)

	notice := &node.NodeEventNotification{
		RunID:      h.runID,
		NodeAddr:   "worker.w1",
		Epoch:      1,
		Status:     node.StatusQueuedSlot,
		OccurredAt: time.Now().UTC(),
	}
	for i := 0; i < 2; i++ {
		resp, err := h.runActor.NotifyNodeEvent(h.ctx, &run.NotifyNodeEventReq{Notification: notice})
		require.NoError(t, err)
		require.NotNil(t, resp)
		assert.True(t, resp.Accepted)
	}
	assert.Contains(t, []node.NodeStatus{node.StatusQueuedSlot, node.StatusRunning},
		h.nodeCtrl.snapshot(h.runID, "worker.w1").status)
	assert.Len(t, h.nodeCtrl.snapshot(h.runID, "worker.w1").resetCalls, 0,
		"a queue notification must never reset the node")
}

// ---------------------------------------------------------------------------
// Slice 110 — RunActor pure reducers, self-rework guard fix, GetMergeState removal.
// ---------------------------------------------------------------------------

// relayAsyncPublisher records the wake envelopes an async RunActor publishes to the relay bus.
type relayAsyncPublisher struct {
	mu    sync.Mutex
	wakes []protocol.WakeEnvelope
}

func (p *relayAsyncPublisher) PublishOutbox(context.Context, protocol.OutboxEnvelope) error {
	return nil
}

func (p *relayAsyncPublisher) PublishWake(_ context.Context, wake protocol.WakeEnvelope) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.wakes = append(p.wakes, wake)
	return nil
}

func (p *relayAsyncPublisher) wakeSnapshot() []protocol.WakeEnvelope {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.wakes)
}

type blockingResetNodeController struct {
	run.NodeController
	started chan struct{}
	release <-chan struct{}
}

func (c *blockingResetNodeController) ResetForRerun(
	ctx context.Context,
	runID, canonicalNodeAddr string,
	req *node.ResetForRerunReq,
) (*node.ResetForRerunResp, error) {
	select {
	case c.started <- struct{}{}:
	default:
	}
	<-c.release
	return c.NodeController.ResetForRerun(ctx, runID, canonicalNodeAddr, req)
}

type failingResetNodeController struct {
	run.NodeController
	err error
}

func (c *failingResetNodeController) ResetForRerun(
	context.Context,
	string,
	string,
	*node.ResetForRerunReq,
) (*node.ResetForRerunResp, error) {
	return nil, c.err
}

type blockingFirstGetStore struct {
	blob.Store
	mu      sync.Mutex
	blocked bool
	started chan struct{}
	release <-chan struct{}
}

func (s *blockingFirstGetStore) Get(ctx context.Context, key, expectedSHA256 string) (io.ReadCloser, blob.ObjectMeta, error) {
	s.mu.Lock()
	block := !s.blocked
	if block {
		s.blocked = true
	}
	s.mu.Unlock()
	if block {
		close(s.started)
		<-s.release
	}
	return s.Store.Get(ctx, key, expectedSHA256)
}

func TestRunActor_RerunNodeAsyncReturnsBeforeResetRPC(t *testing.T) {
	t.Parallel()
	pub := &relayAsyncPublisher{}
	release := make(chan struct{})
	resetStarted := make(chan struct{}, 1)
	h := startAfterChainRunWithNodeControllerTuned(t, "run-rerun-async-intake", `
worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
}
`, func(inner *fakeNodeController) run.NodeController {
		return &blockingResetNodeController{
			NodeController: inner,
			started:        resetStarted,
			release:        release,
		}
	}, func(opts *run.RunOptions) {
		opts.RelayPublisher = pub
	})

	type result struct {
		resp *run.RerunNodeResp
		err  error
	}
	done := make(chan result, 1)
	go func() {
		resp, err := h.runActor.RerunNode(h.ctx, &run.RerunNodeReq{
			NodeAddr: "worker.w1",
			Reason:   "operator retry",
		})
		done <- result{resp: resp, err: err}
	}()

	select {
	case got := <-done:
		require.NoError(t, got.err)
		require.NotNil(t, got.resp)
		assert.True(t, got.resp.Accepted)
		assert.Equal(t, run.RunStatusRunning, got.resp.RunStatus)
	case <-time.After(250 * time.Millisecond):
		close(release)
		t.Fatal("RerunNode waited for the NodeActor reset RPC on the accepting turn")
	}
	close(release)

	select {
	case <-resetStarted:
		t.Fatal("RerunNode invoked ResetForRerun before returning")
	default:
	}
	stale, err := h.runActor.OnNodeEvent(h.ctx, &node.NodeEventNotification{
		RunID:    h.runID,
		NodeAddr: "worker.w1",
		Epoch:    1,
		Status:   node.StatusFailed,
		Outcome: &runner.NodeOutcome{
			FailureReason: "late failure from the pre-rerun epoch",
		},
	})
	require.NoError(t, err)
	assert.True(t, stale.StaleEpoch, "pending recovery fences events from the pre-reset epoch")
	assert.Equal(t, run.RunStatusRunning, afterChainState(t, h).Status)
	conflicting, err := h.runActor.OnNodeEvent(h.ctx, &node.NodeEventNotification{
		RunID:    h.runID,
		NodeAddr: "worker.w1",
		Epoch:    2,
		Status:   node.StatusFailed,
	})
	require.NoError(t, err)
	assert.True(t, conflicting.StaleEpoch,
		"the optimistic epoch remains fenced while its reset is still pending")
	ahead, err := h.runActor.OnNodeEvent(h.ctx, &node.NodeEventNotification{
		RunID:    h.runID,
		NodeAddr: "worker.w1",
		Epoch:    3,
		Status:   node.StatusFailed,
	})
	require.NoError(t, err)
	assert.True(t, ahead.StaleEpoch,
		"all independent advances remain fenced until the pending reset is checkpointed")
	staleBranch := git.WorkBranchName(h.runID, "worker.w1")
	registered, err := h.runActor.RegisterManagedBranch(h.ctx, &run.RegisterManagedBranchReq{
		RunID:    h.runID,
		NodeAddr: "worker.w1",
		Epoch:    2,
		RepoURL:  "https://github.com/example/sofa.git",
		Branch:   staleBranch,
		BaseSHA:  shaW1,
		Kind:     git.KindWorkBranch,
	})
	require.NoError(t, err)
	require.True(t, registered.OK, "stale branch outbox delivery must be acknowledged")
	state, err := h.runClient.GetRunState(h.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	assert.NotContains(t, loMapKeysByBranch(state.Ledger.Entries), staleBranch,
		"the optimistic epoch must not contribute a branch before ResetForRerun")
	wakes := pub.wakeSnapshot()
	require.NotEmpty(t, wakes, "the durable cascade must be handed to a follow-up Reconcile turn")
	assert.Equal(t, "Reconcile", wakes[len(wakes)-1].TargetMethod)
}

func loMapKeysByBranch(entries []git.BranchEntry) []string {
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		out = append(out, entry.Branch)
	}
	return out
}

func TestRunActor_RerunNodeColdActivationRecoversDurableReset(t *testing.T) {
	t.Parallel()
	h := startAfterChainRun(t, "run-rerun-cold", `
worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
}
`)
	pub := &relayAsyncPublisher{}
	fresh := run.NewRunActor(withCompatNibClient(run.RunOptions{
		Hooks:             sofahooks.SofaRunHooks{},
		BlobStore:         h.blobStore,
		BundleCacheRoot:   t.TempDir(),
		NodeController:    h.nodeCtrl,
		MergeController:   h.mergeCtrl,
		OperatorIndex:     &operatorAdapter{op: h.opActor},
		ConfigManager:     h.cfgMgr,
		EventPublisher:    h.events,
		ReminderScheduler: h.remSched,
		GitAdapter:        h.gitAdapter,
		ProcessLister:     h.procLister,
		ActionDispatcher:  h.actionDisp,
		Clock:             h.clock.Now,
		RelayPublisher:    pub,
	}))
	fresh.SetID(h.runID)
	fresh.SetStateManager(h.runSM)

	type result struct {
		resp *run.RerunNodeResp
		err  error
	}
	done := make(chan result, 1)
	go func() {
		resp, err := fresh.RerunNode(h.ctx, &run.RerunNodeReq{
			NodeAddr: "worker.w1",
			Reason:   "cold retry",
		})
		done <- result{resp: resp, err: err}
	}()

	select {
	case got := <-done:
		require.NoError(t, got.err)
		require.True(t, got.resp.Accepted)
	case <-time.After(time.Second):
		t.Fatal("cold-activated RerunNode double-locked while loading the plan archive")
	}
	assert.Empty(t, h.nodeCtrl.snapshot(h.runID, "worker.w1").resetCalls,
		"acceptance persists the reset but must not execute it on the cold turn")

	_, err := fresh.Reconcile(h.ctx, &run.ReconcileReq{Reason: "rerun_recovery"})
	require.NoError(t, err)
	resetCalls := h.nodeCtrl.snapshot(h.runID, "worker.w1").resetCalls
	require.Len(t, resetCalls, 1)
	assert.NotZero(t, resetCalls[0].RerunSequence)

	_, err = fresh.Reconcile(h.ctx, &run.ReconcileReq{Reason: "redelivery"})
	require.NoError(t, err)
	assert.Len(t, h.nodeCtrl.snapshot(h.runID, "worker.w1").resetCalls, 1,
		"the completed reset is checkpointed and not repeated")
	late, err := fresh.OnNodeEvent(h.ctx, &node.NodeEventNotification{
		RunID:    h.runID,
		NodeAddr: "worker.w1",
		Epoch:    1,
		Status:   node.StatusFailed,
	})
	require.NoError(t, err)
	assert.True(t, late.StaleEpoch, "the rerun fence remains active after recovery is checkpointed")
}

func TestRunActor_RerunNodeRetryUsesReminderWithoutImmediateWake(t *testing.T) {
	t.Parallel()
	pub := &relayAsyncPublisher{}
	h := startAfterChainRunWithNodeControllerTuned(t, "run-rerun-retry-reminder", `
worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
}
`, func(inner *fakeNodeController) run.NodeController {
		return &failingResetNodeController{
			NodeController: inner,
			err:            errors.New("node actor temporarily unavailable"),
		}
	}, func(opts *run.RunOptions) {
		opts.RelayPublisher = pub
	})

	accepted, err := h.runClient.RerunNode(h.ctx, &run.RerunNodeReq{NodeAddr: "worker.w1"})
	require.NoError(t, err)
	require.True(t, accepted.Accepted)
	wakesBefore := len(pub.wakeSnapshot())
	h.remSched.mu.Lock()
	remindersBefore := len(h.remSched.dueTimes)
	h.remSched.mu.Unlock()

	retry, err := h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "rerun_retry_test"})
	require.NoError(t, err)
	require.NotNil(t, retry)
	assert.Contains(t, retry.ErrorMessage, "temporarily unavailable")
	assert.Len(t, pub.wakeSnapshot(), wakesBefore,
		"a failed recovery action must not immediately republish its own wake")
	h.remSched.mu.Lock()
	assert.Greater(t, len(h.remSched.dueTimes), remindersBefore,
		"the periodic reminder remains the retry source")
	h.remSched.mu.Unlock()
}

func TestRunActor_DeleteRunCancelsPendingRerunRecovery(t *testing.T) {
	t.Parallel()
	pub := &relayAsyncPublisher{}
	h := startAfterChainRunTuned(t, "run-rerun-delete", `
worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
}
`, func(opts *run.RunOptions) {
		opts.RelayPublisher = pub
	})

	accepted, err := h.runClient.RerunNode(h.ctx, &run.RerunNodeReq{NodeAddr: "worker.w1"})
	require.NoError(t, err)
	require.True(t, accepted.Accepted)
	require.Empty(t, h.nodeCtrl.snapshot(h.runID, "worker.w1").resetCalls)

	_, err = h.runActor.DeleteRun(h.ctx, &run.DeleteRunReq{NoWait: true})
	require.NoError(t, err)
	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "delete pending rerun"})
	require.NoError(t, err)
	assert.Empty(t, h.nodeCtrl.snapshot(h.runID, "worker.w1").resetCalls,
		"a deleting run must not execute its superseded rerun reset")
}

func TestRunActor_RerunNodeRejectsDuplicatePendingRecoveryBeforeWork(t *testing.T) {
	t.Parallel()
	h := startAfterChainRunTuned(t, "run-rerun-duplicate", `
worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
}
`, func(opts *run.RunOptions) {
		opts.RelayPublisher = &relayAsyncPublisher{}
	})

	first, err := h.runClient.RerunNode(h.ctx, &run.RerunNodeReq{NodeAddr: "worker.w1"})
	require.NoError(t, err)
	require.True(t, first.Accepted)
	second, err := h.runActor.RerunNode(h.ctx, &run.RerunNodeReq{NodeAddr: "worker.w1"})
	require.NoError(t, err)
	require.NotNil(t, second)
	assert.False(t, second.Accepted)
	assert.Equal(t, run.ErrCodeConflict, second.ErrorCode)
	assert.Contains(t, second.ErrorMessage, "previous node rerun")
	assert.Empty(t, h.nodeCtrl.snapshot(h.runID, "worker.w1").resetCalls)
}

func TestRunActor_NodeEventReloadRechecksPendingRerunFence(t *testing.T) {
	t.Parallel()
	h := startAfterChainRun(t, "run-rerun-event-reload", `
worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
}
`)
	release := make(chan struct{})
	blockingStore := &blockingFirstGetStore{
		Store:   h.blobStore,
		started: make(chan struct{}),
		release: release,
	}
	fresh := run.NewRunActor(withCompatNibClient(run.RunOptions{
		Hooks:             sofahooks.SofaRunHooks{},
		BlobStore:         blockingStore,
		BundleCacheRoot:   t.TempDir(),
		NodeController:    h.nodeCtrl,
		MergeController:   h.mergeCtrl,
		OperatorIndex:     &operatorAdapter{op: h.opActor},
		ConfigManager:     h.cfgMgr,
		EventPublisher:    h.events,
		ReminderScheduler: h.remSched,
		GitAdapter:        h.gitAdapter,
		ProcessLister:     h.procLister,
		ActionDispatcher:  h.actionDisp,
		Clock:             h.clock.Now,
		RelayPublisher:    &relayAsyncPublisher{},
	}))
	fresh.SetID(h.runID)
	fresh.SetStateManager(h.runSM)

	eventDone := make(chan *run.OnNodeEventResp, 1)
	go func() {
		resp, _ := fresh.OnNodeEvent(h.ctx, &node.NodeEventNotification{
			RunID:    h.runID,
			NodeAddr: "worker.w1",
			Epoch:    1,
			Status:   node.StatusFailed,
		})
		eventDone <- resp
	}()
	<-blockingStore.started

	accepted, err := fresh.RerunNode(h.ctx, &run.RerunNodeReq{NodeAddr: "worker.w1"})
	require.NoError(t, err)
	require.True(t, accepted.Accepted)
	close(release)

	select {
	case resp := <-eventDone:
		require.NotNil(t, resp)
		assert.True(t, resp.StaleEpoch,
			"the post-archive-load state must reapply the rerun fence installed while the lock was released")
	case <-time.After(time.Second):
		t.Fatal("OnNodeEvent did not resume after archive load was released")
	}
}

// countingOperatorIndex records how often the global OperatorActor index is written.
type countingOperatorIndex struct {
	inner   run.OperatorIndex
	mu      sync.Mutex
	upserts int
}

func (c *countingOperatorIndex) UpsertRun(ctx context.Context, req *run.UpsertRunReq) (*run.UpsertRunResp, error) {
	c.mu.Lock()
	c.upserts++
	c.mu.Unlock()
	return c.inner.UpsertRun(ctx, req)
}

func (c *countingOperatorIndex) RemoveRun(ctx context.Context, req *run.RemoveRunReq) (*run.RemoveRunResp, error) {
	return c.inner.RemoveRun(ctx, req)
}

func (c *countingOperatorIndex) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.upserts
}

// runProjectionFrames returns the run-level `sofa.run.events` frames. Node and topology frames
// carry a `kind`, the run projection never does.
func runProjectionFrames(h *runHarness) []map[string]any {
	h.events.mu.Lock()
	defer h.events.mu.Unlock()
	out := make([]map[string]any, 0, len(h.events.events))
	for _, raw := range h.events.events {
		frame, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if _, hasKind := frame["kind"]; hasKind {
			continue
		}
		if _, hasRunID := frame["run_id"]; !hasRunID {
			continue
		}
		out = append(out, frame)
	}
	return out
}

// useRelayAsyncMode swaps the harness RunActor for one in async mode: a RelayPublisher is injected,
// so the inbound callbacks only reduce state and wake Reconcile instead of invoking the Node/Merge
// controllers on the actor turn.
func (h *runHarness) useRelayAsyncMode(t *testing.T, pub *relayAsyncPublisher, nodeCtrl run.NodeController, index run.OperatorIndex) {
	t.Helper()
	if nodeCtrl == nil {
		nodeCtrl = h.nodeCtrl
	}
	if index == nil {
		index = &operatorAdapter{op: h.opActor}
	}
	fresh := run.NewRunActor(withCompatNibClient(run.RunOptions{
		Hooks:             sofahooks.SofaRunHooks{},
		RelayPublisher:    pub,
		BlobStore:         h.blobStore,
		BundleCacheRoot:   filepath.Join(t.TempDir(), "async-bundles"),
		NodeController:    nodeCtrl,
		MergeController:   h.mergeCtrl,
		OperatorIndex:     index,
		ConfigManager:     h.cfgMgr,
		EventPublisher:    h.events,
		ReminderScheduler: h.remSched,
		GitAdapter:        h.gitAdapter,
		ProcessLister:     h.procLister,
		ActionDispatcher:  h.actionDisp,
		Clock:             h.clock.Now,
	}))
	fresh.SetID(h.runID)
	fresh.SetStateManager(h.runSM)
	h.runActor = fresh
	h.runClient = run.NewDirectRunClient(fresh)
}

// pumpAsync plays the wake the async actor published: the reducer never reconciles inline.
func (h *runHarness) pumpAsync(t *testing.T, reason string) *run.ReconcileResp {
	t.Helper()
	resp, err := h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: reason})
	require.NoError(t, err)
	return resp
}

// guardedNodeController fails the test when the RunActor invokes a rework RPC while an async
// callback is running instead of persisting the guard and waking Reconcile.
type guardedNodeController struct {
	*fakeNodeController
	t     *testing.T
	mu    sync.Mutex
	armed bool
}

func (g *guardedNodeController) arm(armed bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.armed = armed
}

func (g *guardedNodeController) check(name string) {
	g.mu.Lock()
	armed := g.armed
	g.mu.Unlock()
	if armed {
		g.t.Fatalf("%s must not run inside an async reducer callback", name)
	}
}

func (g *guardedNodeController) AdvanceForRework(ctx context.Context, runID, addr string, req *node.AdvanceForReworkReq) (*node.AdvanceForReworkResp, error) {
	g.check("AdvanceForRework")
	return g.fakeNodeController.AdvanceForRework(ctx, runID, addr, req)
}

func (g *guardedNodeController) ResetForRerun(ctx context.Context, runID, addr string, req *node.ResetForRerunReq) (*node.ResetForRerunResp, error) {
	g.check("ResetForRerun")
	return g.fakeNodeController.ResetForRerun(ctx, runID, addr, req)
}

// answerTrap delivers one trap answer through the NodeActor answer path and returns the response.
func answerTrap(t *testing.T, h *runHarness, hostCanon, trapName, option, feedback, outcome string) (*run.OnNodeEventResp, error) {
	t.Helper()
	card := pendingTrapCard(h, hostCanon)
	require.NotNil(t, card, "no pending trap card on %s", hostCanon)
	rec := h.nodeCtrl.snapshot(h.runID, hostCanon)
	return h.runActor.OnNodeEvent(h.ctx, &node.NodeEventNotification{
		RunID:    h.runID,
		NodeAddr: hostCanon,
		Epoch:    rec.epoch,
		Status:   node.StatusRunning,
		TrapAnswer: &node.TrapAnswer{
			CardID:         card.CardID,
			TrapType:       "human",
			TrapName:       trapName,
			SelectedOption: option,
			AnswerText:     feedback,
			Outcome:        outcome,
			Epoch:          card.Epoch,
		},
		OccurredAt: time.Now().UTC(),
	})
}

// TestRunActor_OnMergeCandidateResultNeverCallsGetMergeState pins H2/issue #16: neither the merge
// notification nor Reconcile's completed-ticket enqueue branch may round-trip to MergeActor, so a
// completed ticket whose LatestTargetSHA is blank must still settle from MergedCommitSHA.
func TestRunActor_OnMergeCandidateResultNeverCallsGetMergeState(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-110-no-merge-state")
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

worker "a" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "A"
}

merge "integrate" {
  upstream = source.project
  sources  = [worker.a]
}
`,
	})
	_, err := h.runClient.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)

	// Bomb: any GetMergeState round trip to MergeActor fails the test instead of deadlocking it.
	h.mergeCtrl.setGetStateHook(func() { t.Fatal("GetMergeState must not be called") })

	mergeBranch := git.WorkBranchName(h.runID, "merge.integrate")
	h.mergeCtrl.mu.Lock()
	h.mergeCtrl.enqueueHook = func(req merge.EnqueueCandidateReq) (*merge.EnqueueCandidateResp, error, bool) {
		return &merge.EnqueueCandidateResp{
			Accepted:     true,
			Deduplicated: true,
			Ticket: merge.CandidateTicket{
				RequestID:       "req-110-completed",
				RunID:           req.RunID,
				MergeNodeAddr:   req.MergeNodeAddr,
				MergeEpoch:      req.MergeEpoch,
				SourceNodeAddr:  req.SourceNodeAddr,
				SourceEpoch:     req.SourceEpoch,
				TargetBranch:    mergeBranch,
				CandidateBranch: req.CandidateBranch,
				Status:          merge.TicketStatusCompleted,
				MergedCommitSHA: shaMerge,
			},
		}, nil, true
	}
	h.mergeCtrl.mu.Unlock()

	aBranch := git.WorkBranchName(h.runID, "worker.a")
	h.completeNode(t, "worker.a", aBranch, shaW1, nil)
	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "110 completed enqueue"})
	require.NoError(t, err)

	// A duplicate successful notification must not read merge state either.
	_, err = h.runActor.OnMergeCandidateResult(h.ctx, &merge.MergeCandidateNotification{
		RequestID:       "req-110-completed",
		RunID:           h.runID,
		MergeNodeAddr:   "merge.integrate",
		MergeEpoch:      1,
		SourceNodeAddr:  "worker.a",
		SourceEpoch:     1,
		CandidateBranch: aBranch,
		TargetBranch:    mergeBranch,
		Result: runner.MergeCandidateResult{
			Status:          runner.MergeStatusSucceeded,
			TargetBranch:    mergeBranch,
			MergedCommitSHA: shaMerge,
		},
		OccurredAt: time.Now().UTC(),
	})
	require.NoError(t, err)

	assert.Zero(t, h.mergeCtrl.getStateCallCount(),
		"no production GetMergeState call site may remain in internal/actor/run")
	state, err := h.runClient.GetRunState(h.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	mergeRec := findRunNodeSummary(t, state, "merge.integrate")
	assert.Equal(t, shaMerge, mergeRec.CommitSHA,
		"a completed ticket must supply the tip from MergedCommitSHA without a GetMergeState round trip")
}

// selfReworkRoots is a rolling chain whose first slice parks on one trap: a caller rework must reset
// every later slice so the chain re-serializes from the new commit.
func selfReworkRoots(trapBody string) string {
	return `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}
` + trapBody + `
serialized_worker "impl" {
  upstream = source.project
  workers = [
    {
      name          = "one"
      model         = "gpt-5"
      system_prompt = "One"
      prompt        = "Run one"
      after         = [trap.%TRAP%.%NAME%]
    },
    {
      name          = "two"
      model         = "gpt-5"
      system_prompt = "Two"
      prompt        = "Run two"
    },
    {
      name          = "three"
      model         = "gpt-5"
      system_prompt = "Three"
      prompt        = "Run three"
    },
  ]
}
`
}

// TestRunActor_AsyncSelfReworkInBothHumanTrapAndPRClosedPersistsGuard covers both self-rework bugs
// in async mode: the callback must persist FallbackAdvancing (and reset the rolling suffix) without
// invoking a single Node RPC, and the following Reconcile must apply exactly one reset per suffix
// slice plus exactly one AdvanceForRework. Both `target == "caller"` and the defensive
// `target == ""` arm share this one code block (the planner always emits "caller"), so the human
// trap case exercises the whole branch.
func TestRunActor_AsyncSelfReworkInBothHumanTrapAndPRClosedPersistsGuard(t *testing.T) {
	t.Parallel()
	// The planner always emits `target = "caller"`, but a hand-written plan may omit it (or spell
	// the defensive `""` arm), so both spellings must reach the same persisted guard and the same
	// reset behaviour. Blueprint section 4 requires the explicit form to be exercised.
	humanTrap := func(targetAttr string) string {
		return `
trap "human" "review" {
  prompt  = "Ship this revision?"
  pass_on = ["approve"]

  option "approve" {
    label = "Approve"
  }

  option "reject" {
    label = "Reject"
  }

  rework "revise" {
    on          = ["reject"]
    max_reworks = 2` + targetAttr + `
  }
}
`
	}
	for _, arm := range []struct {
		name       string
		targetAttr string
	}{
		{name: "human_rework_caller_omitted"},
		{name: "human_rework_caller_explicit", targetAttr: "\n    target      = \"caller\""},
	} {
		arm := arm
		t.Run(arm.name, func(t *testing.T) {
			t.Parallel()
			pub := &relayAsyncPublisher{}
			var guard *guardedNodeController
			h := newRunHarnessWithNodeController(t, "run-110-async-"+arm.name, func(f *fakeNodeController) run.NodeController {
				guard = &guardedNodeController{fakeNodeController: f, t: t}
				return guard
			})
			meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
				"main.sofa.hcl": strings.NewReplacer("%TRAP%", "human", "%NAME%", "review").
					Replace(selfReworkRoots(humanTrap(arm.targetAttr))),
			})
			_, err := h.runClient.StartRun(h.ctx, &run.StartRunReq{
				RunID:       h.runID,
				PlanBlobKey: meta.Key,
				PlanSHA256:  meta.SHA256,
			})
			require.NoError(t, err)
			h.useRelayAsyncMode(t, pub, guard, nil)

			sliceOne := serializedAddr("one")
			h.completeNode(t, sliceOne, git.WorkBranchName(h.runID, sliceOne), shaW1, nil)
			h.pumpAsync(t, "node_event")
			awaitAfterStepStatus(t, h, sliceOne, 0, node.StatusWaitingHuman)
			require.NotNil(t, pendingTrapCard(h, sliceOne))

			advanceBefore := len(h.nodeCtrl.snapshot(h.runID, sliceOne).advanceCalls)
			guard.arm(true)
			resp, err := answerTrap(t, h, sliceOne, "review", "reject", "please split the commit", "revise")
			guard.arm(false)
			require.NoError(t, err)
			assert.True(t, resp.Accepted)
			assert.Len(t, h.nodeCtrl.snapshot(h.runID, sliceOne).advanceCalls, advanceBefore,
				"an async callback must not advance the node inline")
			assert.Empty(t, h.nodeCtrl.snapshot(h.runID, serializedAddr("two")).resetCalls,
				"an async callback must not reset the rolling suffix inline")

			// The persisted guard drives exactly one reset per later slice and one advance.
			h.pumpAsync(t, "trap_answer")
			sliceTwo := h.nodeCtrl.snapshot(h.runID, serializedAddr("two"))
			sliceThree := h.nodeCtrl.snapshot(h.runID, serializedAddr("three"))
			host := h.nodeCtrl.snapshot(h.runID, sliceOne)
			assert.Len(t, sliceTwo.resetCalls, 1, "a caller rework must reset the next slice exactly once")
			assert.Len(t, sliceThree.resetCalls, 1, "a caller rework must reset the last slice exactly once")
			assert.Len(t, host.advanceCalls, advanceBefore+1, "a caller rework must advance the host exactly once")
			assert.Contains(t, host.advanceCalls[len(host.advanceCalls)-1].Reason, "please split the commit")

			// Re-delivering the same card must not double count the rework budget or reset twice.
			resp, err = answerTrap(t, h, sliceOne, "review", "reject", "please split the commit", "revise")
			require.NoError(t, err)
			assert.True(t, resp.Duplicate, "a replayed card must be acknowledged as a duplicate")
			h.pumpAsync(t, "trap_answer")
			assert.Len(t, h.nodeCtrl.snapshot(h.runID, sliceOne).advanceCalls, advanceBefore+1,
				"a replayed card must not advance the host twice")
			assert.Len(t, h.nodeCtrl.snapshot(h.runID, serializedAddr("two")).resetCalls, 1,
				"a replayed card must not reset the suffix twice")
		})
	}

	t.Run("pr_closed_continue_rework_resets_suffix", func(t *testing.T) {
		t.Parallel()
		prTrap := `
trap "github_pr" "ship" {
  source    = source.project
  pr_number = 42
  pass_on   = ["merged"]

  rework "improve" {
    on          = ["changes_requested"]
    max_reworks = 1
  }
}
`
		pub := &relayAsyncPublisher{}
		h := newRunHarness(t, "run-110-async-pr-closed-rework")
		meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
			"main.sofa.hcl": strings.NewReplacer("%TRAP%", "github_pr", "%NAME%", "ship").
				Replace(selfReworkRoots(prTrap)),
		})
		_, err := h.runClient.StartRun(h.ctx, &run.StartRunReq{
			RunID:       h.runID,
			PlanBlobKey: meta.Key,
			PlanSHA256:  meta.SHA256,
		})
		require.NoError(t, err)
		h.useRelayAsyncMode(t, pub, nil, nil)

		sliceOne := serializedAddr("one")
		h.actionDisp.queuePolls(prClosedResponse())
		h.completeNode(t, sliceOne, git.WorkBranchName(h.runID, sliceOne), shaW1, nil)
		h.pumpAsync(t, "node_event")
		awaitAfterStepStatus(t, h, sliceOne, 0, node.StatusWaitingHuman)
		card := pendingPRClosedCard(t, h)
		require.NotNil(t, card)

		advanceBefore := len(h.nodeCtrl.snapshot(h.runID, sliceOne).advanceCalls)
		answer, err := h.runActor.SubmitTrapDecision(h.ctx, &run.SubmitTrapDecisionReq{
			CardID:         card.CardID,
			SelectedOption: "continue_rework",
		})
		require.NoError(t, err)
		assert.True(t, answer.Accepted)
		assert.Empty(t, h.nodeCtrl.snapshot(h.runID, serializedAddr("two")).resetCalls,
			"an async trap decision must not reset the rolling suffix inline")

		h.pumpAsync(t, "trap_decision")
		assert.Len(t, h.nodeCtrl.snapshot(h.runID, serializedAddr("two")).resetCalls, 1,
			"continue_rework must persist the guard and reset the next slice exactly once")
		assert.Len(t, h.nodeCtrl.snapshot(h.runID, serializedAddr("three")).resetCalls, 1,
			"continue_rework must reset the last slice exactly once")
		host := h.nodeCtrl.snapshot(h.runID, sliceOne)
		assert.Len(t, host.advanceCalls, advanceBefore+1, "continue_rework must advance the host exactly once")
		assert.Contains(t, host.advanceCalls[len(host.advanceCalls)-1].Reason, "human requested another rework round")
	})
}

// persistedNodeEpoch reads the run-side record epoch, which is the fence a redelivered node event
// must be compared against in the same-epoch monotonicity rule.
func persistedNodeEpoch(t *testing.T, h *runHarness, addr string) uint64 {
	t.Helper()
	var state struct {
		Nodes map[string]struct {
			CurrentEpoch uint64 `json:"current_epoch"`
		} `json:"nodes"`
	}
	require.NoError(t, json.Unmarshal(persistedRunStateRaw(t, h), &state))
	rec, ok := state.Nodes[addr]
	require.True(t, ok, "node %s must be persisted", addr)
	return rec.CurrentEpoch
}

// TestRunActor_OnNodeEventProtectsWaitingHumanAndPausedFromLateRunningWhileAllowingTrapPass pins the
// same-epoch monotonicity rule: a late plain progress event must never regress a parked node, while
// PAUSED and an explicit trap pass still apply. Each arm gets its own run so one arm's run-level
// side effect can never mask the next arm's reduction.
func TestRunActor_OnNodeEventProtectsWaitingHumanAndPausedFromLateRunningWhileAllowingTrapPass(t *testing.T) {
	t.Parallel()
	trapRoots := `
trap "human" "review" {
  prompt  = "Ship this revision?"
  pass_on = ["approve"]

  option "approve" {
    label = "Approve"
  }

  option "reject" {
    label = "Reject"
  }

  rework "revise" {
    on = ["reject"]
  }
}

worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
  after         = [trap.human.review]
}
`
	park := func(t *testing.T, runID string) (*runHarness, uint64) {
		t.Helper()
		h := startAfterChainRun(t, runID, trapRoots)
		h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)
		awaitAfterStepStatus(t, h, "worker.w1", 0, node.StatusWaitingHuman)
		require.NotNil(t, pendingTrapCard(h, "worker.w1"), "the parked card must exist")
		epoch := persistedNodeEpoch(t, h, "worker.w1")
		// The host reports the park itself: only then is the node record WAITING_HUMAN, which is the
		// status the monotonicity rule must protect.
		resp, err := h.runActor.OnNodeEvent(h.ctx, &node.NodeEventNotification{
			RunID: h.runID, NodeAddr: "worker.w1", Epoch: epoch,
			Status: node.StatusWaitingHuman, OccurredAt: time.Now().UTC(),
		})
		require.NoError(t, err)
		require.True(t, resp.Accepted)
		require.Equal(t, node.StatusWaitingHuman, afterChainNode(t, h, "worker.w1").Status)
		return h, persistedNodeEpoch(t, h, "worker.w1")
	}

	t.Run("late_running_is_duplicate", func(t *testing.T) {
		t.Parallel()
		h, epoch := park(t, "run-110-monotonic-dup")
		before := afterChainNode(t, h, "worker.w1").Status

		resp, err := h.runActor.OnNodeEvent(h.ctx, &node.NodeEventNotification{
			RunID: h.runID, NodeAddr: "worker.w1", Epoch: epoch,
			Status: node.StatusRunning, OccurredAt: time.Now().UTC(),
		})
		require.NoError(t, err)
		assert.True(t, resp.Duplicate, "a same-epoch late RUNNING after WAITING_HUMAN must be a duplicate")
		assert.True(t, resp.Accepted)
		assert.Equal(t, before, afterChainNode(t, h, "worker.w1").Status,
			"a duplicate progress event must never regress the parked node")
		assert.NotNil(t, pendingTrapCard(h, "worker.w1"),
			"a duplicate progress event must never hide the pending decision card")
		pending, err := h.runActor.ListDecisions(h.ctx, &run.ListDecisionsReq{Status: node.DecisionStatusPending})
		require.NoError(t, err)
		assert.NotEmpty(t, pending.Decisions, "the parked decision must stay discoverable through ListDecisions")
	})

	t.Run("paused_applies", func(t *testing.T) {
		t.Parallel()
		h, epoch := park(t, "run-110-monotonic-paused")

		resp, err := h.runActor.OnNodeEvent(h.ctx, &node.NodeEventNotification{
			RunID: h.runID, NodeAddr: "worker.w1", Epoch: epoch,
			Status: node.StatusPaused, OccurredAt: time.Now().UTC(),
		})
		require.NoError(t, err)
		assert.False(t, resp.Duplicate, "PAUSED is never superseded by the guarded status set")
		assert.Equal(t, node.StatusPaused, afterChainNode(t, h, "worker.w1").Status)
	})

	t.Run("trap_pass_applies", func(t *testing.T) {
		t.Parallel()
		h, _ := park(t, "run-110-monotonic-pass")

		// The pass arrives as a RUNNING notification carrying the answer: the superseded guard must
		// never suppress an explicit human decision.
		require.NotNil(t, pendingTrapCard(h, "worker.w1"))
		resp, err := answerTrap(t, h, "worker.w1", "review", "approve", "", "pass")
		require.NoError(t, err)
		require.True(t, resp.Accepted)
		assert.False(t, resp.Duplicate, "a trap pass is never superseded by monotonicity")
		// Async mode persists the reduction and defers the Node RPC to Reconcile, so the run state -
		// not the node-side card snapshot - is the observable contract here.
		step := afterChainNode(t, h, "worker.w1").AfterSteps[0]
		assert.Equal(t, node.StatusSucceeded, step.Status, "an explicit trap pass must settle the parked step")
	})
}

// TestRunActor_NodeProgressPublishesRunEventOutsideLockWithoutCallingOperatorUpsert pins P2-4: child
// progress must reach the dashboard through `sofa.run.events` without touching the global
// OperatorActor index, and Reconcile must publish after its own mutation.
func TestRunActor_NodeProgressPublishesRunEventOutsideLockWithoutCallingOperatorUpsert(t *testing.T) {
	t.Parallel()
	pub := &relayAsyncPublisher{}
	idx := &countingOperatorIndex{}
	h := newRunHarness(t, "run-110-projection")
	idx.inner = &operatorAdapter{op: h.opActor}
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

worker "a" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "A"
}

merge "integrate" {
  upstream = source.project
  sources  = [worker.a]
}
`,
	})
	h.useRelayAsyncMode(t, pub, nil, idx)
	_, err := h.runClient.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)

	upsertsBefore := idx.count()
	framesBefore := len(runProjectionFrames(h))
	epoch := h.nodeCtrl.snapshot(h.runID, "worker.a").epoch
	resp, err := h.runActor.OnNodeEvent(h.ctx, &node.NodeEventNotification{
		RunID: h.runID, NodeAddr: "worker.a", Epoch: epoch,
		Status: node.StatusPaused, OccurredAt: time.Now().UTC(),
	})
	require.NoError(t, err)
	assert.True(t, resp.Accepted)
	assert.Equal(t, run.RunStatusRunning, resp.RunStatus, "a single node pause must not pause the run")

	assert.Equal(t, upsertsBefore, idx.count(),
		"child progress must never write the global OperatorActor index")
	frames := runProjectionFrames(h)
	require.Greater(t, len(frames), framesBefore,
		"child progress must publish a sofa.run.events projection frame")
	last := frames[len(frames)-1]
	assert.Equal(t, h.runID, last["run_id"])
	assert.Equal(t, run.RunStatusRunning, last["status"])

	wakes := pub.wakeSnapshot()
	require.NotEmpty(t, wakes, "an async reducer must wake Reconcile for outstanding work")
	assert.Equal(t, "Reconcile", wakes[len(wakes)-1].TargetMethod)
	assert.Equal(t, run.RunActorType, wakes[len(wakes)-1].TargetActorType)

	// Reconcile must publish its own mutation to the same topic.
	h.mergeCtrl.mu.Lock()
	h.mergeCtrl.enqueueHook = func(req merge.EnqueueCandidateReq) (*merge.EnqueueCandidateResp, error, bool) {
		return &merge.EnqueueCandidateResp{
			Accepted: true,
			Ticket: merge.CandidateTicket{
				RequestID:       "req-110-projection",
				RunID:           req.RunID,
				MergeNodeAddr:   req.MergeNodeAddr,
				MergeEpoch:      req.MergeEpoch,
				SourceNodeAddr:  req.SourceNodeAddr,
				SourceEpoch:     req.SourceEpoch,
				TargetBranch:    git.WorkBranchName(h.runID, "merge.integrate"),
				CandidateBranch: req.CandidateBranch,
				Status:          merge.TicketStatusPending,
			},
		}, nil, true
	}
	h.mergeCtrl.mu.Unlock()

	h.mergeCtrl.mu.Lock()
	h.mergeCtrl.targetStates[git.NormalizeRepoURL("https://github.com/example/sofa.git")+"\x00"+
		git.WorkBranchName(h.runID, "merge.integrate")] = &merge.GetMergeStateResp{
		LatestTargetSHA: shaMerge,
	}
	h.mergeCtrl.mu.Unlock()

	h.completeNode(t, "worker.a", git.WorkBranchName(h.runID, "worker.a"), shaW1, nil)
	framesBefore = len(runProjectionFrames(h))
	h.pumpAsync(t, "merge_candidate")
	assert.Greater(t, len(runProjectionFrames(h)), framesBefore,
		"Reconcile must publish a projection frame after it mutates the run")
}

// TestOperatorActor_RecoverActiveRunsDualWakesAsyncRuns pins the dual wake: relay publisher plus
// reminder fallback per recovered run, with the legacy reconciler path preserved when no publisher
// exists.
func TestOperatorActor_RecoverActiveRunsDualWakesAsyncRuns(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Now().UTC()

	newOperator := func(opts run.OperatorOptions) *run.OperatorActor {
		op := run.NewOperatorActor(opts)
		op.SetID(run.GlobalOperatorActorID)
		op.SetStateManager(newMemoryStateManager())
		for _, item := range []run.RunSummary{
			{RunID: "run-110-a", Namespace: "prod", Status: run.RunStatusRunning, CreatedAt: now.Add(-3 * time.Minute)},
			{RunID: "run-110-b", Namespace: "prod", Status: run.RunStatusPausing, CreatedAt: now.Add(-2 * time.Minute)},
			{RunID: "run-110-c", Namespace: "prod", Status: run.RunStatusPaused, CreatedAt: now.Add(-time.Minute)},
			{RunID: "run-110-d", Namespace: "dev", Status: run.RunStatusSucceeded, CreatedAt: now},
		} {
			_, err := op.UpsertRun(ctx, &run.UpsertRunReq{Summary: item})
			require.NoError(t, err)
		}
		return op
	}

	pub := &relayAsyncPublisher{}
	rem := newFakeReminderScheduler()
	asyncOp := newOperator(run.OperatorOptions{
		RelayPublisher:    pub,
		ReminderScheduler: rem,
		RunReconciler: &funcReconciler{fn: func(context.Context, string, *run.ReconcileReq) (*run.ReconcileResp, error) {
			return nil, errors.New("the legacy reconciler must not run when a relay publisher is configured")
		}},
	})
	recResp, err := asyncOp.RecoverActiveRuns(ctx, &run.RecoverActiveRunsReq{Reason: "restart"})
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"run-110-a", "run-110-b"}, recResp.RecoveredRunIDs)
	assert.Empty(t, recResp.FailedRuns)

	wakes := pub.wakeSnapshot()
	require.Len(t, wakes, 2, "every recovered run must be woken exactly once")
	wokenIDs := make([]string, 0, len(wakes))
	for _, wake := range wakes {
		assert.Equal(t, run.RunActorType, wake.TargetActorType)
		assert.Equal(t, "Reconcile", wake.TargetMethod)
		assert.Equal(t, "restart", wake.Reason)
		wokenIDs = append(wokenIDs, wake.TargetActorID)
	}
	assert.ElementsMatch(t, []string{"run-110-a", "run-110-b"}, wokenIDs)

	rem.mu.Lock()
	registered := len(rem.registered)
	dueTimes := slices.Clone(rem.dueTimes)
	rem.mu.Unlock()
	assert.Equal(t, 2, registered, "every recovered run must keep a reconcile reminder fallback")
	for range wokenIDs {
		assert.True(t, rem.isRegistered(run.DefaultReconcileReminderName))
	}
	for _, due := range dueTimes {
		assert.Equal(t, protocol.DefaultRelayWakeDelay, due)
	}

	// Legacy path: no relay publisher, so the reconciler still drives every recovered run.
	woken := make([]string, 0, 2)
	legacyOp := newOperator(run.OperatorOptions{
		RunReconciler: &funcReconciler{fn: func(_ context.Context, runID string, _ *run.ReconcileReq) (*run.ReconcileResp, error) {
			woken = append(woken, runID)
			return &run.ReconcileResp{RunID: runID}, nil
		}},
	})
	legacyResp, err := legacyOp.RecoverActiveRuns(ctx, &run.RecoverActiveRunsReq{})
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"run-110-a", "run-110-b"}, legacyResp.RecoveredRunIDs)
	assert.ElementsMatch(t, []string{"run-110-a", "run-110-b"}, woken)
}

// ---------------------------------------------------------------------------
// Slice 110 QC round-1 repairs.
// ---------------------------------------------------------------------------

// useRelayAsyncModeWithEvents mirrors useRelayAsyncMode but lets a test inject its own
// EventPublisher, which is how the lock-freedom of the projection publish is proven.
func (h *runHarness) useRelayAsyncModeWithEvents(t *testing.T, pub *relayAsyncPublisher, nodeCtrl run.NodeController, index run.OperatorIndex, events run.EventPublisher) {
	t.Helper()
	if nodeCtrl == nil {
		nodeCtrl = h.nodeCtrl
	}
	if index == nil {
		index = &operatorAdapter{op: h.opActor}
	}
	if events == nil {
		events = h.events
	}
	fresh := run.NewRunActor(withCompatNibClient(run.RunOptions{
		Hooks:             sofahooks.SofaRunHooks{},
		RelayPublisher:    pub,
		BlobStore:         h.blobStore,
		BundleCacheRoot:   filepath.Join(t.TempDir(), "async-bundles"),
		NodeController:    nodeCtrl,
		MergeController:   h.mergeCtrl,
		OperatorIndex:     index,
		ConfigManager:     h.cfgMgr,
		EventPublisher:    events,
		ReminderScheduler: h.remSched,
		GitAdapter:        h.gitAdapter,
		ProcessLister:     h.procLister,
		ActionDispatcher:  h.actionDisp,
		Clock:             h.clock.Now,
	}))
	fresh.SetID(h.runID)
	fresh.SetStateManager(h.runSM)
	h.runActor = fresh
	h.runClient = run.NewDirectRunClient(fresh)
}

// parkHumanTrapOnRollingChain completes slice "one" of a rolling chain whose first slice parks on a
// human trap, so the host keeps the slot (RUNNING) while the after chain waits for the operator.
func parkHumanTrapOnRollingChain(t *testing.T, runID string) *runHarness {
	t.Helper()
	trap := `
trap "human" "review" {
  prompt  = "Ship this revision?"
  pass_on = ["approve"]

  option "approve" {
    label = "Approve"
  }

  option "reject" {
    label = "Reject"
  }

  rework "revise" {
    on          = ["reject"]
    max_reworks = 2
  }
}
`
	h := newRunHarness(t, runID)
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": strings.NewReplacer("%TRAP%", "human", "%NAME%", "review").Replace(selfReworkRoots(trap)),
	})
	_, err := h.runClient.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)
	return h
}

// persistedFallbackResetAddrs returns the suffix addresses still recorded in the persisted
// FallbackAdvancing guard of the given trigger node.
func persistedFallbackResetAddrs(t *testing.T, h *runHarness, addr string) []string {
	t.Helper()
	var state struct {
		Nodes map[string]struct {
			FallbackAdvancing *struct {
				ResetNodeAddrs []string `json:"reset_node_addrs"`
			} `json:"fallback_advancing"`
		} `json:"nodes"`
	}
	require.NoError(t, json.Unmarshal(persistedRunStateRaw(t, h), &state))
	rec, ok := state.Nodes[addr]
	require.True(t, ok, "node %s must be persisted", addr)
	if rec.FallbackAdvancing == nil {
		return nil
	}
	return rec.FallbackAdvancing.ResetNodeAddrs
}

// persistedTrapReworkCounts returns the persisted per-host trap rework budget counters.
func persistedTrapReworkCounts(t *testing.T, h *runHarness, addr string) map[string]int {
	t.Helper()
	var state struct {
		Nodes map[string]struct {
			TrapReworkCounts map[string]int `json:"trap_rework_counts"`
		} `json:"nodes"`
	}
	require.NoError(t, json.Unmarshal(persistedRunStateRaw(t, h), &state))
	rec, ok := state.Nodes[addr]
	require.True(t, ok, "node %s must be persisted", addr)
	return rec.TrapReworkCounts
}

// TestRunActor_AsyncTerminalNodeDeliveryDefersReminderTeardown pins the async reducer tail for a
// terminal delivery: the RunActor must persist the failure and return, and the woken Reconcile turn
// owns the reconcile-reminder teardown. Unregistering on the intake turn would let a slow reminder
// service stall the callback even when a relay publisher is configured.
func TestRunActor_AsyncTerminalNodeDeliveryDefersReminderTeardown(t *testing.T) {
	t.Parallel()
	h := startAfterChainRun(t, "run-110-qc1-terminal", `
worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
}
`)
	h.useRelayAsyncMode(t, &relayAsyncPublisher{}, nil, nil)
	unregistersBefore := h.remSched.reconcileUnregisters()

	rec := h.nodeCtrl.snapshot(h.runID, "worker.w1")
	_, err := h.runActor.OnNodeEvent(h.ctx, &node.NodeEventNotification{
		RunID:        h.runID,
		NodeAddr:     "worker.w1",
		Epoch:        rec.epoch,
		Status:       node.StatusFailed,
		ErrorMessage: "unit tests failed",
		OccurredAt:   time.Now().UTC(),
	})
	require.NoError(t, err)
	require.Equal(t, run.RunStatusFailed, afterChainState(t, h).Status,
		"the delivery itself must make the run terminal, otherwise this assertion would be vacuous")
	assert.Equal(t, unregistersBefore, h.remSched.reconcileUnregisters(),
		"an async terminal delivery must not unregister the reconcile reminder on the intake turn")

	h.pumpAsync(t, "node_event")
	assert.Greater(t, h.remSched.reconcileUnregisters(), unregistersBefore,
		"the woken Reconcile turn must perform the terminal reminder teardown")
}

// TestRunActor_PayloadOnlyAfterStepProgressPublishesRunProjection pins the publication contract for
// the node tail: a trap step that settles while its host stays RUNNING changes the exposed
// projection even though the node status and error text are identical, so the lock-free run frame
// must still be published - and the global OperatorActor index must not be written.
func TestRunActor_PayloadOnlyAfterStepProgressPublishesRunProjection(t *testing.T) {
	t.Parallel()
	// A two-step chain keeps the host RUNNING after the trap settles, so the only observable change
	// of the pass is the settled after step itself.
	h := startAfterChainRun(t, "run-110-qc2-payload", `
trap "human" "review" {
  prompt  = "Ship this revision?"
  pass_on = ["approve"]

  option "approve" {
    label = "Approve"
  }
}

action "tool" "notify" {
  tool = go_tool.notify.id
  config {
    path = "report.md"
  }
}

worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
  after         = [trap.human.review, action.tool.notify]
}
`)
	index := &countingOperatorIndex{inner: &operatorAdapter{op: h.opActor}}
	h.useRelayAsyncMode(t, &relayAsyncPublisher{}, nil, index)

	sliceOne := "worker.w1"
	h.completeNode(t, sliceOne, git.WorkBranchName(h.runID, sliceOne), shaW1, nil)
	h.pumpAsync(t, "node_event")
	awaitAfterStepStatus(t, h, sliceOne, 0, node.StatusWaitingHuman)
	require.NotNil(t, pendingTrapCard(h, sliceOne))

	// The host keeps the slot while its after chain runs, so the pass below cannot change the node
	// status: only the after-step payload moves.
	statusBefore := afterChainNode(t, h, sliceOne).Status
	require.Equal(t, node.StatusRunning, statusBefore)
	framesBefore := len(runProjectionFrames(h))
	upsertsBefore := index.count()

	resp, err := answerTrap(t, h, sliceOne, "review", "approve", "", "pass")
	require.NoError(t, err)
	require.True(t, resp.Accepted)
	assert.Equal(t, statusBefore, afterChainNode(t, h, sliceOne).Status,
		"the trap pass must not change the host status, otherwise the status gate would be enough")
	assert.Equal(t, framesBefore+1, len(runProjectionFrames(h)),
		"a payload-only after-step change must publish exactly one run projection frame")
	assert.Equal(t, upsertsBefore, index.count(),
		"a payload-only projection change must never upsert the global operator index")
}

// TestRunActor_ArmedAfterChainHostRejectsLateSameEpochProgress pins the monotonicity rule for a host
// whose own work finished: AfterChainArmed marks that the host is draining its after chain, so a
// delayed same-epoch QUEUED_SLOT or RUNNING can never regress it. A host that has not finished its
// own work must still accept its first RUNNING.
func TestRunActor_ArmedAfterChainHostRejectsLateSameEpochProgress(t *testing.T) {
	t.Parallel()
	park := func(t *testing.T, runID string) *runHarness {
		t.Helper()
		h := parkHumanTrapOnRollingChain(t, runID)
		h.useRelayAsyncMode(t, &relayAsyncPublisher{}, nil, nil)
		sliceOne := serializedAddr("one")
		h.completeNode(t, sliceOne, git.WorkBranchName(h.runID, sliceOne), shaW1, nil)
		h.pumpAsync(t, "node_event")
		awaitAfterStepStatus(t, h, sliceOne, 0, node.StatusWaitingHuman)
		require.Equal(t, node.StatusRunning, afterChainNode(t, h, sliceOne).Status,
			"the armed host must keep the slot while the chain drains")
		return h
	}

	t.Run("late_queued_slot_is_duplicate", func(t *testing.T) {
		t.Parallel()
		h := park(t, "run-110-qc3-queued")
		sliceOne := serializedAddr("one")
		epoch := persistedNodeEpoch(t, h, sliceOne)

		resp, err := h.runActor.OnNodeEvent(h.ctx, &node.NodeEventNotification{
			RunID: h.runID, NodeAddr: sliceOne, Epoch: epoch,
			Status: node.StatusQueuedSlot, OccurredAt: time.Now().UTC(),
		})
		require.NoError(t, err)
		assert.True(t, resp.Duplicate, "a late same-epoch QUEUED_SLOT must not regress an armed host")
		assert.Equal(t, node.StatusRunning, afterChainNode(t, h, sliceOne).Status)
	})

	t.Run("late_running_is_duplicate", func(t *testing.T) {
		t.Parallel()
		h := park(t, "run-110-qc3-running")
		sliceOne := serializedAddr("one")
		epoch := persistedNodeEpoch(t, h, sliceOne)

		resp, err := h.runActor.OnNodeEvent(h.ctx, &node.NodeEventNotification{
			RunID: h.runID, NodeAddr: sliceOne, Epoch: epoch,
			Status: node.StatusRunning, OccurredAt: time.Now().UTC(),
		})
		require.NoError(t, err)
		assert.True(t, resp.Duplicate, "a late same-epoch RUNNING must not be treated as fresh progress")
		assert.Equal(t, node.StatusRunning, afterChainNode(t, h, sliceOne).Status)
	})

	t.Run("first_dispatch_still_applies", func(t *testing.T) {
		t.Parallel()
		h := startAfterChainRun(t, "run-110-qc3-first-dispatch", `
worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
  depends_on    = [source.project]
}

worker "w2" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W2"
  depends_on    = [worker.w1]
}
`)
		h.useRelayAsyncMode(t, &relayAsyncPublisher{}, nil, nil)
		h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)
		h.pumpAsync(t, "node_event")

		epoch := persistedNodeEpoch(t, h, "worker.w2")
		resp, err := h.runActor.OnNodeEvent(h.ctx, &node.NodeEventNotification{
			RunID: h.runID, NodeAddr: "worker.w2", Epoch: epoch,
			Status: node.StatusQueuedSlot, OccurredAt: time.Now().UTC(),
		})
		require.NoError(t, err)
		assert.False(t, resp.Duplicate, "a first QUEUED_SLOT is real progress")
		assert.Equal(t, node.StatusQueuedSlot, afterChainNode(t, h, "worker.w2").Status)

		resp, err = h.runActor.OnNodeEvent(h.ctx, &node.NodeEventNotification{
			RunID: h.runID, NodeAddr: "worker.w2", Epoch: epoch,
			Status: node.StatusRunning, OccurredAt: time.Now().UTC(),
		})
		require.NoError(t, err)
		assert.False(t, resp.Duplicate,
			"a host that has not finished its own work must still accept its first RUNNING")
		assert.Equal(t, node.StatusRunning, afterChainNode(t, h, "worker.w2").Status)
	})
}

// flakyResetController fails ResetForRerun for one address until the test allows it again, and counts
// attempts versus confirmed resets per address.
type flakyResetController struct {
	*fakeNodeController
	mu       sync.Mutex
	failAddr string
	failing  bool
	attempts map[string]int
	oks      map[string]int
}

func newFlakyResetController(inner *fakeNodeController, failAddr string) *flakyResetController {
	return &flakyResetController{
		fakeNodeController: inner,
		failAddr:           failAddr,
		failing:            true,
		attempts:           make(map[string]int),
		oks:                make(map[string]int),
	}
}

func (f *flakyResetController) ResetForRerun(ctx context.Context, runID, addr string, req *node.ResetForRerunReq) (*node.ResetForRerunResp, error) {
	f.mu.Lock()
	f.attempts[addr]++
	if f.failing && addr == f.failAddr {
		f.mu.Unlock()
		return nil, errors.New("node actor unavailable")
	}
	f.oks[addr]++
	f.mu.Unlock()
	return f.fakeNodeController.ResetForRerun(ctx, runID, addr, req)
}

func (f *flakyResetController) setFailing(failing bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failing = failing
}

func (f *flakyResetController) counters(addr string) (attempts, oks int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.attempts[addr], f.oks[addr]
}

// TestRunActor_SelfReworkSuffixResetFailureKeepsGuardPending pins the fencing of the persisted
// self-rework guard: a confirmed suffix reset is pruned immediately, a failed one stays pending, the
// caller is NOT advanced on a partial cascade, and the retry resets each address exactly once.
func TestRunActor_SelfReworkSuffixResetFailureKeepsGuardPending(t *testing.T) {
	t.Parallel()
	trap := `
trap "human" "review" {
  prompt  = "Ship this revision?"
  pass_on = ["approve"]

  option "approve" {
    label = "Approve"
  }

  option "reject" {
    label = "Reject"
  }

  rework "revise" {
    on          = ["reject"]
    max_reworks = 2
  }
}
`
	sliceOne := serializedAddr("one")
	sliceTwo := serializedAddr("two")
	sliceThree := serializedAddr("three")

	var flaky *flakyResetController
	h := newRunHarnessWithNodeController(t, "run-110-qc4-partial-reset", func(f *fakeNodeController) run.NodeController {
		flaky = newFlakyResetController(f, sliceThree)
		return flaky
	})
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": strings.NewReplacer("%TRAP%", "human", "%NAME%", "review").Replace(selfReworkRoots(trap)),
	})
	_, err := h.runClient.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)
	pub := &relayAsyncPublisher{}
	h.useRelayAsyncMode(t, pub, flaky, nil)

	h.completeNode(t, sliceOne, git.WorkBranchName(h.runID, sliceOne), shaW1, nil)
	h.pumpAsync(t, "node_event")
	awaitAfterStepStatus(t, h, sliceOne, 0, node.StatusWaitingHuman)
	require.NotNil(t, pendingTrapCard(h, sliceOne))

	advanceBefore := len(h.nodeCtrl.snapshot(h.runID, sliceOne).advanceCalls)
	resp, err := answerTrap(t, h, sliceOne, "review", "reject", "please split the commit", "revise")
	require.NoError(t, err)
	require.True(t, resp.Accepted)
	require.ElementsMatch(t, []string{sliceTwo, sliceThree}, persistedFallbackResetAddrs(t, h, sliceOne),
		"the caller rework must persist the whole serialized suffix as the reset list")

	// First replay: the last slice fails, so the caller must stay unadvanced and that address must
	// stay pending while the confirmed one is already pruned.
	h.pumpAsync(t, "trap_answer")
	assert.Len(t, h.nodeCtrl.snapshot(h.runID, sliceOne).advanceCalls, advanceBefore,
		"a partial reset cascade must never advance the caller")
	assert.Contains(t, wakeReasons(pub), "fallback_reset_retry",
		"a partial reset cascade must publish the retry wake, otherwise the guard strands forever")
	assert.Equal(t, []string{sliceThree}, persistedFallbackResetAddrs(t, h, sliceOne),
		"a confirmed reset must be pruned and the failed one kept pending")
	_, twoOK := flaky.counters(sliceTwo)
	threeAttempts, threeOK := flaky.counters(sliceThree)
	assert.Equal(t, 1, twoOK, "the confirmed slice must be reset exactly once")
	assert.Equal(t, 1, threeAttempts)
	assert.Zero(t, threeOK, "the failing slice must not be confirmed")

	// Retry: only the pending address is reset, then the caller advances exactly once.
	flaky.setFailing(false)
	h.pumpAsync(t, "fallback_reset_retry")
	twoAttemptsAfter, twoOKAfter := flaky.counters(sliceTwo)
	threeAttemptsAfter, threeOKAfter := flaky.counters(sliceThree)
	assert.Equal(t, 1, twoOKAfter, "a confirmed reset must never be repeated (ResetForRerun bumps the epoch)")
	assert.Equal(t, 1, twoAttemptsAfter)
	assert.Equal(t, 2, threeAttemptsAfter)
	assert.Equal(t, 1, threeOKAfter)
	assert.Empty(t, persistedFallbackResetAddrs(t, h, sliceOne), "the guard must be cleared once every reset is confirmed")
	assert.Len(t, h.nodeCtrl.snapshot(h.runID, sliceOne).advanceCalls, advanceBefore+1,
		"the caller must advance exactly once, after the whole suffix is confirmed")
}

// TestRunActor_AsyncInvalidTrapAnswerIsAbsorbedAsPoisonPill pins the poison-pill contract: an invalid
// trap answer is a semantic rejection (nil Go error, structured ErrorCode) that leaves the card
// PENDING and the chain parked, and a redelivery of the same poison envelope is rejected the same way
// instead of faulting the actor.
func TestRunActor_AsyncInvalidTrapAnswerIsAbsorbedAsPoisonPill(t *testing.T) {
	t.Parallel()
	h := startAfterChainRun(t, "run-110-qc6-poison", `
trap "human" "review" {
  prompt  = "Ship this revision?"
  pass_on = ["approve"]

  option "approve" {
    label = "Approve"
  }

  option "reject" {
    label            = "Reject"
    require_feedback = true
  }

  rework "revise" {
    on = ["reject"]
  }
}

worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
  after         = [trap.human.review]
}
`)
	h.useRelayAsyncMode(t, &relayAsyncPublisher{}, nil, nil)
	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)
	h.pumpAsync(t, "node_event")
	awaitAfterStepStatus(t, h, "worker.w1", 0, node.StatusWaitingHuman)
	require.NotNil(t, pendingTrapCard(h, "worker.w1"))

	// The host reports the park itself, which is what makes the card discoverable through a
	// PENDING listing (only WAITING_HUMAN/PAUSED hosts are fanned out).
	parked, err := h.runActor.OnNodeEvent(h.ctx, &node.NodeEventNotification{
		RunID: h.runID, NodeAddr: "worker.w1", Epoch: persistedNodeEpoch(t, h, "worker.w1"),
		Status: node.StatusWaitingHuman, OccurredAt: time.Now().UTC(),
	})
	require.NoError(t, err)
	require.True(t, parked.Accepted)

	for attempt := 1; attempt <= 2; attempt++ {
		resp, err := answerTrap(t, h, "worker.w1", "review", "reject", "   ", "revise")
		require.NoError(t, err, "attempt %d: an invalid answer must never surface as a Go error in async mode", attempt)
		require.NotNil(t, resp)
		assert.False(t, resp.Accepted, "attempt %d", attempt)
		assert.Equal(t, run.ErrCodeInvalidInput, resp.ErrorCode, "attempt %d", attempt)
		assert.Contains(t, resp.ErrorMessage, "required", "attempt %d", attempt)

		card := pendingTrapCard(h, "worker.w1")
		require.NotNil(t, card, "attempt %d: the rejected card must stay PENDING", attempt)
		assert.Equal(t, node.DecisionStatusPending, card.Status, "attempt %d", attempt)
		pending, err := h.runActor.ListDecisions(h.ctx, &run.ListDecisionsReq{Status: node.DecisionStatusPending})
		require.NoError(t, err)
		assert.NotEmpty(t, pending.Decisions, "attempt %d: the card must stay discoverable", attempt)
	}
	assert.Equal(t, node.StatusWaitingHuman, afterChainNode(t, h, "worker.w1").AfterSteps[0].Status,
		"an invalid answer must never advance the chain")
}

// TestRunActor_DuplicateTrapCardReplayPreservesReworkBudget pins trap idempotency on the exact
// redelivered envelope: replaying the original node event (same epoch, same card id) must not consume
// a second rework-budget round and must not reset the serialized suffix again.
func TestRunActor_DuplicateTrapCardReplayPreservesReworkBudget(t *testing.T) {
	t.Parallel()
	h := parkHumanTrapOnRollingChain(t, "run-110-qc6-duplicate-budget")
	h.useRelayAsyncMode(t, &relayAsyncPublisher{}, nil, nil)
	sliceOne := serializedAddr("one")
	sliceTwo := serializedAddr("two")
	sliceThree := serializedAddr("three")

	h.completeNode(t, sliceOne, git.WorkBranchName(h.runID, sliceOne), shaW1, nil)
	h.pumpAsync(t, "node_event")
	awaitAfterStepStatus(t, h, sliceOne, 0, node.StatusWaitingHuman)
	card := pendingTrapCard(h, sliceOne)
	require.NotNil(t, card)

	// The envelope is captured once: a replay must be the ORIGINAL event, not a re-read of the
	// node-side epoch (which moves when ResetForRerun bumps it).
	notice := &node.NodeEventNotification{
		RunID:    h.runID,
		NodeAddr: sliceOne,
		Epoch:    h.nodeCtrl.snapshot(h.runID, sliceOne).epoch,
		Status:   node.StatusRunning,
		TrapAnswer: &node.TrapAnswer{
			CardID:         card.CardID,
			TrapType:       "human",
			TrapName:       "review",
			SelectedOption: "reject",
			AnswerText:     "please split the commit",
			Outcome:        "revise",
			Epoch:          card.Epoch,
		},
		OccurredAt: time.Now().UTC(),
	}

	first, err := h.runActor.OnNodeEvent(h.ctx, notice)
	require.NoError(t, err)
	require.True(t, first.Accepted)
	assert.False(t, first.Duplicate)

	// A redelivery arriving before the follow-up turn still sees the same epoch, so the per-card
	// latch (not the epoch fence) has to answer it.
	immediate, err := h.runActor.OnNodeEvent(h.ctx, notice)
	require.NoError(t, err)
	assert.True(t, immediate.Duplicate, "a replayed card must be acknowledged as a duplicate")

	h.pumpAsync(t, "trap_answer")

	budgetAfterFirst := persistedTrapReworkCounts(t, h, sliceOne)
	require.Len(t, budgetAfterFirst, 1, "the rework must consume exactly one budget counter")
	for _, used := range budgetAfterFirst {
		require.Equal(t, 1, used, "a replayed card must not consume a second rework budget round")
	}
	twoResetsAfterFirst := len(h.nodeCtrl.snapshot(h.runID, sliceTwo).resetCalls)
	threeResetsAfterFirst := len(h.nodeCtrl.snapshot(h.runID, sliceThree).resetCalls)
	require.Equal(t, 1, twoResetsAfterFirst)
	require.Equal(t, 1, threeResetsAfterFirst)

	// A replay that lands after the rework advanced the run-side epoch is fenced as stale instead;
	// either way the persisted budget and the serialized suffix must not move again.
	late, err := h.runActor.OnNodeEvent(h.ctx, notice)
	require.NoError(t, err)
	assert.True(t, late.Duplicate || late.StaleEpoch,
		"a replay after the rework must be rejected as a duplicate or as a stale epoch")
	h.pumpAsync(t, "trap_answer")

	assert.Equal(t, budgetAfterFirst, persistedTrapReworkCounts(t, h, sliceOne),
		"a replayed card must not consume a second rework budget round")
	assert.Len(t, h.nodeCtrl.snapshot(h.runID, sliceTwo).resetCalls, twoResetsAfterFirst,
		"a replayed card must not reset the suffix again")
	assert.Len(t, h.nodeCtrl.snapshot(h.runID, sliceThree).resetCalls, threeResetsAfterFirst,
		"a replayed card must not reset the suffix again")
}

// TestRunActor_ProjectionPublishHoldsNoActorLock pins the publication contract deterministically: the
// delivery turn performs no cross-actor Node RPC (the guarded controller fails the test if it does)
// and the projection publish runs outside a.mu, proven by a publisher that re-enters the actor. A
// timing-based latency assertion would violate the slice's no-wall-clock rule, so the budget is
// asserted as "zero Node/Merge RPC and zero lock acquisition" instead.
func TestRunActor_ProjectionPublishHoldsNoActorLock(t *testing.T) {
	t.Parallel()
	var guard *guardedNodeController
	h := newRunHarnessWithNodeController(t, "run-110-qc6-lockfree", func(f *fakeNodeController) run.NodeController {
		guard = &guardedNodeController{fakeNodeController: f, t: t}
		return guard
	})
	events := &reentrantEventPublisher{}
	index := &countingOperatorIndex{inner: &operatorAdapter{op: h.opActor}}
	h.useRelayAsyncModeWithEvents(t, &relayAsyncPublisher{}, guard, index, events)
	events.actor = h.runActor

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

worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
}

worker "w2" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W2"
  depends_on    = [worker.w1]
}
`,
	})
	_, err := h.runClient.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)

	upsertsBefore := index.count()
	startsBefore := h.nodeCtrl.snapshot(h.runID, "worker.w2").startCalls
	rec := h.nodeCtrl.snapshot(h.runID, "worker.w1")
	notice := &node.NodeEventNotification{
		RunID:    h.runID,
		NodeAddr: "worker.w1",
		Epoch:    rec.epoch,
		Status:   node.StatusSucceeded,
		Outcome: &runner.NodeOutcome{
			Status:     runner.StatusSucceeded,
			WorkBranch: git.WorkBranchName(h.runID, "worker.w1"),
			CommitSHA:  shaW1,
		},
		OccurredAt: time.Now().UTC(),
	}

	// Arm the guard: any Node/Merge RPC on the delivery turn fails the run.
	guard.arm(true)
	var callErr error
	runWithTimeout(t, 30*time.Second, func() {
		_, callErr = h.runActor.OnNodeEvent(context.Background(), notice)
	})
	guard.arm(false)
	require.NoError(t, callErr)

	events.mu.Lock()
	published := len(events.events)
	events.mu.Unlock()
	assert.Greater(t, published, 0, "the delivery must publish the run projection")
	assert.Equal(t, upsertsBefore, index.count(),
		"the reducer budget forbids a cross-actor OperatorIndex write on the delivery turn")
	assert.Equal(t, startsBefore, h.nodeCtrl.snapshot(h.runID, "worker.w2").startCalls,
		"the reducer budget forbids dispatching the next node on the delivery turn")
}

// wakeCallContext samples a wake context at the moment it is handed to the stub, together with the
// error it had at that instant. Liveness has to be sampled in flight: every step context is released
// by its own deferred cancel as soon as the call returns.
type wakeCallContext struct {
	ctx context.Context
	err error
}

// recordingWakePublisher captures the exact context handed to every relay wake.
type recordingWakePublisher struct {
	mu   sync.Mutex
	ctxs []wakeCallContext
}

func (p *recordingWakePublisher) PublishOutbox(context.Context, protocol.OutboxEnvelope) error {
	return nil
}

func (p *recordingWakePublisher) PublishWake(ctx context.Context, _ protocol.WakeEnvelope) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.ctxs = append(p.ctxs, wakeCallContext{ctx: ctx, err: ctx.Err()})
	return nil
}

func (p *recordingWakePublisher) snapshot() []wakeCallContext {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.ctxs)
}

// recordingReminderScheduler captures the exact context handed to every reconcile-reminder
// registration.
type recordingReminderScheduler struct {
	*fakeReminderScheduler
	mu   sync.Mutex
	ctxs []wakeCallContext
}

func (r *recordingReminderScheduler) EnsureReconcileReminder(ctx context.Context, actorType, actorID, reminderName string, dueTime, period time.Duration) error {
	r.mu.Lock()
	r.ctxs = append(r.ctxs, wakeCallContext{ctx: ctx, err: ctx.Err()})
	r.mu.Unlock()
	return r.fakeReminderScheduler.EnsureReconcileReminder(ctx, actorType, actorID, reminderName, dueTime, period)
}

func (r *recordingReminderScheduler) snapshot() []wakeCallContext {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.ctxs)
}

// TestOperatorActor_RecoverActiveRunsKeepsIndependentWakeContexts pins the recovery dual wake: the
// relay publish and the reminder fallback must own INDEPENDENT deadlines, so a publish that burns its
// whole budget can never hand the fallback an expired context, and every recovered run gets exactly
// one wake plus one reminder. The contexts are compared by identity, which is what actually
// discriminates the shared-context regression without waiting out a real five-second expiry.
func TestOperatorActor_RecoverActiveRunsKeepsIndependentWakeContexts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Now().UTC()

	pub := &recordingWakePublisher{}
	rem := &recordingReminderScheduler{fakeReminderScheduler: newFakeReminderScheduler()}
	op := run.NewOperatorActor(run.OperatorOptions{
		RelayPublisher:    pub,
		ReminderScheduler: rem,
		RunReconciler: &funcReconciler{fn: func(context.Context, string, *run.ReconcileReq) (*run.ReconcileResp, error) {
			return nil, errors.New("the legacy reconciler must not run when a relay publisher is configured")
		}},
	})
	op.SetID(run.GlobalOperatorActorID)
	op.SetStateManager(newMemoryStateManager())
	for _, item := range []run.RunSummary{
		{RunID: "run-110-w1", Namespace: "prod", Status: run.RunStatusRunning, CreatedAt: now},
		{RunID: "run-110-w2", Namespace: "prod", Status: run.RunStatusRunning, CreatedAt: now},
		{RunID: "run-110-w3", Namespace: "prod", Status: run.RunStatusPaused, CreatedAt: now},
	} {
		_, err := op.UpsertRun(ctx, &run.UpsertRunReq{Summary: item})
		require.NoError(t, err)
	}

	resp, err := op.RecoverActiveRuns(ctx, &run.RecoverActiveRunsReq{Reason: "restart"})
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"run-110-w1", "run-110-w2"}, resp.RecoveredRunIDs)

	pubCtxs := pub.snapshot()
	remCtxs := rem.snapshot()
	require.Len(t, pubCtxs, 2, "every recovered run must get exactly one relay wake")
	require.Len(t, remCtxs, 2, "every recovered run must keep exactly one reminder fallback")
	for i := range pubCtxs {
		assert.False(t, pubCtxs[i].ctx == remCtxs[i].ctx,
			"the reminder fallback must not reuse the publish context: an exhausted publish would leave it expired")
		assert.NoError(t, pubCtxs[i].err, "the publish context must be live when it is used")
		assert.NoError(t, remCtxs[i].err, "the reminder context must be live when it is used")
		_, hasDeadline := remCtxs[i].ctx.Deadline()
		assert.True(t, hasDeadline, "the fallback must be bounded by its own deadline")
	}
}

// TestRunActor_MultiSourceMergeCompletionPublishesProjectionWithinBudget covers the merge half of the
// publication contract: when one source of a multi-source merge completes, the exposed merge
// projection changes (the candidate track advances to merged and the authoritative tip moves) while
// the merge node itself stays RUNNING. The cache must still be invalidated, and the delivery turn must
// stay inside the reducer budget: no MergeActor round trip and no OperatorActor index write.
func TestRunActor_MultiSourceMergeCompletionPublishesProjectionWithinBudget(t *testing.T) {
	t.Parallel()
	idx := &countingOperatorIndex{}
	h := newRunHarness(t, "run-110-qc2-merge")
	idx.inner = &operatorAdapter{op: h.opActor}
	h.useRelayAsyncMode(t, &relayAsyncPublisher{}, nil, idx)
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

worker "a" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "A"
}

worker "b" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "B"
}

merge "integrate" {
  upstream = source.project
  sources  = [worker.a, worker.b]
}
`,
	})
	_, err := h.runClient.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)

	aBranch := git.WorkBranchName(h.runID, "worker.a")
	bBranch := git.WorkBranchName(h.runID, "worker.b")
	h.completeNode(t, "worker.a", aBranch, shaW1, nil)
	h.pumpAsync(t, "node_event")
	h.completeNode(t, "worker.b", bBranch, shaW2, nil)
	h.pumpAsync(t, "node_event")

	mergeState, err := h.runClient.GetRunState(h.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	mergeSummary := findRunNodeSummary(t, mergeState, "merge.integrate")
	require.Equal(t, node.StatusRunning, mergeSummary.Status,
		"a merge with two pending sources must stay RUNNING after one source completes")

	framesBefore := len(runProjectionFrames(h))
	upsertsBefore := idx.count()
	enqueuesBefore := h.mergeCtrl.enqueueCallCount()
	statesBefore := h.mergeCtrl.getStateCallCount()

	resp, err := h.runActor.OnMergeCandidateResult(h.ctx, &merge.MergeCandidateNotification{
		RequestID:       "req-qc2-a",
		RunID:           h.runID,
		MergeNodeAddr:   "merge.integrate",
		MergeEpoch:      mergeSummary.CurrentEpoch,
		SourceNodeAddr:  "worker.a",
		SourceEpoch:     1,
		CandidateBranch: aBranch,
		TargetBranch:    mergeSummary.WorkBranch,
		Result: runner.MergeCandidateResult{
			Status:          runner.MergeStatusSucceeded,
			TargetBranch:    mergeSummary.WorkBranch,
			MergedCommitSHA: shaMerge,
			LatestTargetSHA: shaMerge,
		},
		OccurredAt: time.Now().UTC(),
	})
	require.NoError(t, err)
	require.True(t, resp.Accepted)

	assert.Greater(t, len(runProjectionFrames(h)), framesBefore,
		"a same-status merge progress mutation must still invalidate the run projection cache")
	assert.Equal(t, upsertsBefore, idx.count(),
		"a payload-only merge progress turn must not upsert the operator index")
	assert.Equal(t, enqueuesBefore, h.mergeCtrl.enqueueCallCount(),
		"the reducer budget forbids enqueueing candidates on the delivery turn")
	assert.Equal(t, statesBefore, h.mergeCtrl.getStateCallCount(),
		"the reducer budget forbids a MergeActor state read on the delivery turn")
}

// ---------------------------------------------------------------------------
// Slice 110 QC round-2 repairs.
// ---------------------------------------------------------------------------

// stepUnregisterSnapshot reports the step reminders torn down so far. The slice-110 QC-007 test
// needs it to prove the async abort turn performs no reminder RPC at all.
func (r *fakeReminderScheduler) stepUnregisterSnapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.stepUnregisters)
}

// failNextAdvance makes the next AdvanceForRework fail, which reproduces the legacy action loop's
// "every suffix reset confirmed, caller advance failed" window.
func (f *fakeNodeController) failNextAdvance() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.advanceFailures++
}

// wakeReasons lists the published wake reasons in publication order.
func wakeReasons(pub *relayAsyncPublisher) []string {
	wakes := pub.wakeSnapshot()
	out := make([]string, 0, len(wakes))
	for _, wake := range wakes {
		out = append(out, wake.Reason)
	}
	return out
}

// blockingWakePublisher burns its whole wake budget before returning, which is exactly the failure
// mode a shared recovery deadline creates: the fallback reminder would inherit an expired context.
type blockingWakePublisher struct {
	mu    sync.Mutex
	calls int
}

func (p *blockingWakePublisher) PublishOutbox(context.Context, protocol.OutboxEnvelope) error {
	return nil
}

func (p *blockingWakePublisher) PublishWake(ctx context.Context, _ protocol.WakeEnvelope) error {
	p.mu.Lock()
	p.calls++
	p.mu.Unlock()
	<-ctx.Done()
	return ctx.Err()
}

func (p *blockingWakePublisher) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

// TestOperatorActor_RecoverActiveRunsArmsReminderAfterBlockedPublish pins the recovery fallback under
// its real failure mode instead of only proving structural independence: a relay publish that
// consumes its entire own deadline must still leave the reminder fallback with a live context, and
// the run must still be reported recovered.
func TestOperatorActor_RecoverActiveRunsArmsReminderAfterBlockedPublish(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Now().UTC()

	pub := &blockingWakePublisher{}
	rem := &recordingReminderScheduler{fakeReminderScheduler: newFakeReminderScheduler()}
	op := run.NewOperatorActor(run.OperatorOptions{
		RelayPublisher:    pub,
		ReminderScheduler: rem,
		RunReconciler: &funcReconciler{fn: func(context.Context, string, *run.ReconcileReq) (*run.ReconcileResp, error) {
			return nil, errors.New("the legacy reconciler must not run when a relay publisher is configured")
		}},
	})
	op.SetID(run.GlobalOperatorActorID)
	op.SetStateManager(newMemoryStateManager())
	_, err := op.UpsertRun(ctx, &run.UpsertRunReq{Summary: run.RunSummary{
		RunID: "run-110-blocked", Namespace: "prod", Status: run.RunStatusRunning, CreatedAt: now,
	}})
	require.NoError(t, err)

	resp, err := op.RecoverActiveRuns(ctx, &run.RecoverActiveRunsReq{Reason: "restart"})
	require.NoError(t, err)
	assert.Equal(t, 1, pub.count(), "the publish must actually have been attempted and blocked")
	assert.Equal(t, []string{"run-110-blocked"}, resp.RecoveredRunIDs,
		"a blocked publish must not lose the recovered run")

	remCtxs := rem.snapshot()
	require.Len(t, remCtxs, 1, "the fallback reminder must still be armed after the blocked publish")
	assert.NoError(t, remCtxs[0].err,
		"an exhausted publish budget must never hand the reminder fallback an expired context")
	_, hasDeadline := remCtxs[0].ctx.Deadline()
	assert.True(t, hasDeadline, "the fallback must be bounded by its own deadline")
}

// TestRunActor_AsyncTrapAbortDefersReminderTeardown pins C1 for the third intake path: a relay-mode
// PR-closed abort must persist and publish the terminal state without a single reminder RPC, and the
// woken Reconcile turn must own the teardown.
func TestRunActor_AsyncTrapAbortDefersReminderTeardown(t *testing.T) {
	t.Parallel()
	pub := &relayAsyncPublisher{}
	h := startProbeTrapRun(t, "run-110-qc7-async-abort", prClosedTrapRoots, "[trap.github_pr.ship]")
	h.useRelayAsyncMode(t, pub, nil, nil)

	h.actionDisp.queuePolls(prClosedResponse())
	h.completeNode(t, "worker.w1", git.WorkBranchName(h.runID, "worker.w1"), shaW1, nil)
	h.pumpAsync(t, "node_event")
	awaitAfterStepStatus(t, h, "worker.w1", 0, node.StatusWaitingHuman)
	awaitRunStatus(t, h, run.RunStatusWaitingHuman)
	card := pendingPRClosedCard(t, h)
	require.NotNil(t, card)

	unregsBefore := h.remSched.reconcileUnregisters()
	stepUnregsBefore := len(h.remSched.stepUnregisterSnapshot())

	answer, err := h.runActor.SubmitTrapDecision(h.ctx, &run.SubmitTrapDecisionReq{
		CardID:         card.CardID,
		SelectedOption: "abort_run",
	})
	require.NoError(t, err)
	require.True(t, answer.Accepted)
	require.Equal(t, run.RunStatusFailed, answer.RunStatus,
		"the reducer itself must persist the abort, otherwise this assertion would be vacuous")

	assert.Equal(t, unregsBefore, h.remSched.reconcileUnregisters(),
		"an async abort must not unregister the reconcile reminder on the delivery turn")
	assert.Equal(t, stepUnregsBefore, len(h.remSched.stepUnregisterSnapshot()),
		"an async abort must not unregister the poll reminder on the delivery turn")
	assert.Contains(t, wakeReasons(pub), "trap_decision",
		"a terminal reduction must still wake the follow-up turn that owns the teardown")

	// The terminal projection still publishes on the reducer turn: the delivery path never needs the
	// follow-up turn for operator visibility.
	summary, err := h.opActor.GetRunSummary(h.ctx, &run.GetRunSummaryReq{RunID: h.runID})
	require.NoError(t, err)
	require.True(t, summary.Found)
	assert.Equal(t, run.RunStatusFailed, summary.Summary.Status,
		"an async abort must still publish FAILED to the operator index")

	h.pumpAsync(t, "trap_decision")
	assert.Greater(t, h.remSched.reconcileUnregisters(), unregsBefore,
		"the woken Reconcile turn must perform the terminal reminder teardown")
	assert.False(t, h.remSched.isRegistered(run.TrapPollReminderName("worker.w1", 0, 1)),
		"the follow-up turn must sweep the poll reminder")
}

// TestRunActor_CommitTipOnlyProgressPublishesRunProjection covers the last publication gap: an events
// or products update that only advances the exposed commit tip leaves the node status and the error
// text untouched, so the run frame must still be emitted and the operator index must stay unwritten.
func TestRunActor_CommitTipOnlyProgressPublishesRunProjection(t *testing.T) {
	t.Parallel()
	// A two-step chain keeps the host RUNNING, so re-reporting SUCCEEDED with a new tip cannot move
	// the status: only CommitSHA/WorkBranch change.
	h := startAfterChainRun(t, "run-110-qc2-tip", `
trap "human" "review" {
  prompt  = "Ship this revision?"
  pass_on = ["approve"]

  option "approve" {
    label = "Approve"
  }
}

action "tool" "notify" {
  tool = go_tool.notify.id
  config {
    path = "report.md"
  }
}

worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
  after         = [trap.human.review, action.tool.notify]
}
`)
	index := &countingOperatorIndex{inner: &operatorAdapter{op: h.opActor}}
	h.useRelayAsyncMode(t, &relayAsyncPublisher{}, nil, index)

	rec := h.nodeCtrl.snapshot(h.runID, "worker.w1")
	host := "worker.w1"
	branch := git.WorkBranchName(h.runID, host)
	_, err := h.runActor.OnNodeEvent(h.ctx, &node.NodeEventNotification{
		RunID:      h.runID,
		NodeAddr:   host,
		Epoch:      rec.epoch,
		Status:     node.StatusSucceeded,
		OccurredAt: time.Now().UTC(),
		Outcome:    &runner.NodeOutcome{WorkBranch: branch, CommitSHA: shaW1},
	})
	require.NoError(t, err)
	statusBefore := afterChainNode(t, h, host).Status
	require.Equal(t, node.StatusRunning, statusBefore,
		"the first completion must arm the chain and keep the host RUNNING")
	framesBefore := len(runProjectionFrames(h))
	upsertsBefore := index.count()

	// Re-reporting the completion at a NEW epoch with a new tip cannot move the status (the chain is
	// already materialized and armed), so the only observable change is the published commit.
	_, err = h.runActor.OnNodeEvent(h.ctx, &node.NodeEventNotification{
		RunID:      h.runID,
		NodeAddr:   host,
		Epoch:      rec.epoch + 1,
		Status:     node.StatusSucceeded,
		OccurredAt: time.Now().UTC(),
		Outcome:    &runner.NodeOutcome{WorkBranch: branch, CommitSHA: shaW2},
	})
	require.NoError(t, err)

	after := afterChainNode(t, h, host)
	assert.Equal(t, statusBefore, after.Status,
		"the host must stay RUNNING while its chain drains, so the status gate cannot fire")
	assert.Equal(t, shaW2, after.CommitSHA, "the commit tip must actually have advanced")
	assert.Equal(t, framesBefore+1, len(runProjectionFrames(h)),
		"a commit-tip-only change must publish exactly one run projection frame")
	assert.Equal(t, upsertsBefore, index.count(),
		"a payload-only projection change must never upsert the global operator index")
}

// useLegacyMode swaps the harness onto a RunActor with neither RelayPublisher nor ClientProvider
// so `isAsyncMode` is false and the inline `applyTrapAnswerActions` loop is the one under test.
func (h *runHarness) useLegacyMode(t *testing.T) {
	t.Helper()
	fresh := run.NewRunActor(withCompatNibClient(run.RunOptions{
		Hooks:             sofahooks.SofaRunHooks{},
		BlobStore:         h.blobStore,
		BundleCacheRoot:   filepath.Join(t.TempDir(), "legacy-bundles"),
		NodeController:    h.nodeCtrl,
		MergeController:   h.mergeCtrl,
		OperatorIndex:     &operatorAdapter{op: h.opActor},
		ConfigManager:     h.cfgMgr,
		EventPublisher:    h.events,
		ReminderScheduler: h.remSched,
		GitAdapter:        h.gitAdapter,
		ProcessLister:     h.procLister,
		ActionDispatcher:  h.actionDisp,
		Clock:             h.clock.Now,
	}))
	fresh.SetID(h.runID)
	fresh.SetStateManager(h.runSM)
	h.runActor = fresh
	h.runClient = run.NewDirectRunClient(fresh)
}

// TestRunActor_LegacyAdvanceFailureDoesNotRepeatSuffixResets covers the second half of the suffix
// reset contract: in legacy mode `applyTrapAnswerActions` must checkpoint each confirmed reset BEFORE
// the caller advance, because a failed advance re-runs the guard on the following Reconcile and
// ResetForRerun bumps the NodeActor epoch, so a repeated reset is not harmless.
//
// The fixture is a PR-closed card on the first slice of a rolling chain: `SubmitTrapDecision` only
// resolves Run-owned cards (merge hosts and PR-closed gates), and a PR-closed gate is the one of
// those that can carry a non-empty serialized suffix, so it is the legacy route that actually runs
// the suffix reset loop.
func TestRunActor_LegacyAdvanceFailureDoesNotRepeatSuffixResets(t *testing.T) {
	t.Parallel()
	sliceOne := serializedAddr("one")
	sliceTwo := serializedAddr("two")
	sliceThree := serializedAddr("three")

	h := newRunHarness(t, "run-110-qc4-legacy-advance")
	h.useLegacyMode(t)
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": strings.NewReplacer("%TRAP%", "github_pr", "%NAME%", "ship").
			Replace(selfReworkRoots(prClosedTrapRoots)),
	})
	_, err := h.runClient.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)

	h.actionDisp.queuePolls(prClosedResponse())
	h.completeNode(t, sliceOne, git.WorkBranchName(h.runID, sliceOne), shaW1, nil)
	awaitAfterStepStatus(t, h, sliceOne, 0, node.StatusWaitingHuman)
	awaitRunStatus(t, h, run.RunStatusWaitingHuman)
	card := pendingPRClosedCard(t, h)
	require.NotNil(t, card)

	// The legacy action loop runs inline: every suffix reset succeeds, then the caller advance fails.
	h.nodeCtrl.failNextAdvance()
	answer, err := h.runActor.SubmitTrapDecision(h.ctx, &run.SubmitTrapDecisionReq{
		CardID:         card.CardID,
		SelectedOption: "continue_rework",
	})
	require.NoError(t, err)
	require.True(t, answer.Accepted, "code=%s msg=%s", answer.ErrorCode, answer.ErrorMessage)

	// The legacy action loop ends with its own follow-up Reconcile, so the injected advance failure is
	// retried inside the same SubmitTrapDecision turn. That retry must replay ONLY the advance: the
	// suffix resets were already checkpointed into the guard before the first attempt.
	assert.Len(t, h.nodeCtrl.snapshot(h.runID, sliceTwo).resetCalls, 1,
		"a confirmed suffix reset must never be repeated (ResetForRerun bumps the epoch)")
	assert.Len(t, h.nodeCtrl.snapshot(h.runID, sliceThree).resetCalls, 1,
		"a confirmed suffix reset must never be repeated (ResetForRerun bumps the epoch)")
	assert.Len(t, h.nodeCtrl.snapshot(h.runID, sliceOne).advanceCalls, 2,
		"the failed advance must be retried exactly once by the follow-up Reconcile")
	assert.Empty(t, persistedFallbackResetAddrs(t, h, sliceOne),
		"the guard must be cleared once the advance is confirmed")

	// A later reminder-driven Reconcile must be a no-op for both the resets and the advance.
	h.pumpAsync(t, "trap_answer")
	assert.Len(t, h.nodeCtrl.snapshot(h.runID, sliceTwo).resetCalls, 1)
	assert.Len(t, h.nodeCtrl.snapshot(h.runID, sliceThree).resetCalls, 1)
	assert.Len(t, h.nodeCtrl.snapshot(h.runID, sliceOne).advanceCalls, 2)
}
