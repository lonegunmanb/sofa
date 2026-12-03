package run_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"

	"github.com/lonegunmanb/sofa/internal/actor/node"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/worker/daemon"
)

// serializedRoots declares the shared fixture of a serialized_worker run.
const serializedRoots = `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

serialized_worker "impl" {
  upstream = source.project
  workers  = [%WORKERS%]
}
`

// slice1 is the declarative form of one serialized_worker slice.
func slice1(name string) string {
	return `
    {
      name          = "` + name + `"
      model         = "gpt-5"
      system_prompt = "Slice ` + name + `"
      prompt        = "Run ` + name + `"
    },`
}

// startSerializedWorkerRun starts a run whose `impl` chain is built from names.
func startSerializedWorkerRun(t *testing.T, runID string, names ...string) *runHarness {
	t.Helper()
	return startSerializedWorkerRunBody(t, runID, func() string {
		var b strings.Builder
		for _, name := range names {
			b.WriteString(slice1(name))
		}
		return b.String()
	}())
}

// startSerializedWorkerRunBody starts a run with a raw workers list body.
func startSerializedWorkerRunBody(t *testing.T, runID, workersBody string) *runHarness {
	t.Helper()
	h := newRunHarness(t, runID)
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": strings.ReplaceAll(serializedRoots, "%WORKERS%", workersBody),
	})
	resp, err := h.runClient.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)
	require.NotNil(t, resp)
	return h
}

// serializedAddr is the canonical address of one serialized_worker slice.
func serializedAddr(slice string) string {
	return "serialized_worker.impl[" + slice + "]"
}

// serializedParent is the canonical address of the coordinator.
const serializedParent = "serialized_worker.impl"

// requireSerializedNodeStatus asserts the NodeController-visible status of one node.
func requireSerializedNodeStatus(t *testing.T, h *runHarness, canon string, want node.NodeStatus) {
	t.Helper()
	assert.Equal(t, want, h.nodeCtrl.snapshot(h.runID, canon).status, "unexpected status for %s", canon)
}

func serializedNode(t *testing.T, h *runHarness, canon string) run.NodeRunSummary {
	t.Helper()
	return afterChainNode(t, h, canon)
}

// TestRunActor_SerializedWorkerSequentialChain covers US1: three slices run strictly one after
// another, each starting from the preceding slice's published commit.
func TestRunActor_SerializedWorkerSequentialChain(t *testing.T) {
	t.Parallel()
	h := startSerializedWorkerRun(t, "run-ser-chain", "slice-0", "slice-1", "slice-2")

	// Only slice-0 may be dispatched; the coordinator itself is never dispatched.
	requireSerializedNodeStatus(t, h, serializedAddr("slice-0"), node.StatusRunning)
	requireSerializedNodeStatus(t, h, serializedAddr("slice-1"), node.StatusPending)
	requireSerializedNodeStatus(t, h, serializedAddr("slice-2"), node.StatusPending)
	assert.Equal(t, 0, h.nodeCtrl.snapshot(h.runID, serializedParent).startCalls,
		"a serialized_worker coordinator must never be dispatched to a NodeActor")

	first := h.nodeCtrl.snapshot(h.runID, serializedAddr("slice-0"))
	assert.Equal(t, "main", first.lastReq.BasedSource)
	assert.Equal(t, shaBase, first.lastReq.BaseSHA, "slice-0 starts from the pinned upstream SHA")

	parent := serializedNode(t, h, serializedParent)
	require.Len(t, parent.DynamicKeys, 3)
	assert.Equal(t, []string{"slice-0", "slice-1", "slice-2"}, parent.DynamicKeys)
	assert.Equal(t, shaBase, parent.InitialBaseSHA)
	assert.Equal(t, "main", parent.InitialRef)
	assert.Equal(t, "https://github.com/example/sofa.git", parent.InitialRepoURL)
	require.Len(t, parent.Slices, 3)
	assert.Equal(t, node.StatusPending, parent.Slices[1].Status)

	h.completeNode(t, serializedAddr("slice-0"), git.WorkBranchName(h.runID, serializedAddr("slice-0")), shaW1, nil)

	// Strict ordering: slice-1 starts, slice-2 must still be waiting.
	requireSerializedNodeStatus(t, h, serializedAddr("slice-1"), node.StatusRunning)
	requireSerializedNodeStatus(t, h, serializedAddr("slice-2"), node.StatusPending)
	second := h.nodeCtrl.snapshot(h.runID, serializedAddr("slice-1"))
	assert.Equal(t, shaW1, second.lastReq.BaseSHA, "slice-1 must start from slice-0's published commit")
	assert.Equal(t, git.WorkBranchName(h.runID, serializedAddr("slice-0")), second.lastReq.BasedSource,
		"slice-1 starts from slice-0's work branch, not from its own")

	h.completeNode(t, serializedAddr("slice-1"), git.WorkBranchName(h.runID, serializedAddr("slice-1")), shaW2, nil)

	requireSerializedNodeStatus(t, h, serializedAddr("slice-2"), node.StatusRunning)
	third := h.nodeCtrl.snapshot(h.runID, serializedAddr("slice-2"))
	assert.Equal(t, shaW2, third.lastReq.BaseSHA, "slice-2 must start from slice-1's published commit")

	h.completeNode(t, serializedAddr("slice-2"), git.WorkBranchName(h.runID, serializedAddr("slice-2")), shaW3, nil)

	awaitRunStatus(t, h, run.RunStatusSucceeded)
	parent = serializedNode(t, h, serializedParent)
	assert.Equal(t, node.StatusSucceeded, parent.Status)
	assert.Equal(t, git.WorkBranchName(h.runID, serializedAddr("slice-2")), parent.WorkBranch,
		"the coordinator publishes the last slice's work branch")
	assert.Equal(t, shaW3, parent.CommitSHA, "the coordinator publishes the last slice's commit")
	require.Len(t, parent.Slices, 3)
	assert.Equal(t, []string{
		git.WorkBranchName(h.runID, serializedAddr("slice-0")),
		git.WorkBranchName(h.runID, serializedAddr("slice-1")),
		git.WorkBranchName(h.runID, serializedAddr("slice-2")),
	}, parent.WorkBranches)
	for _, summary := range parent.Slices {
		assert.Equal(t, node.StatusSucceeded, summary.Status)
	}
}

// TestRunActor_SerializedWorkerEmptyListPassThrough covers US3: `workers = []` publishes the
// pinned upstream triple unchanged.
func TestRunActor_SerializedWorkerEmptyListPassThrough(t *testing.T) {
	t.Parallel()
	h := startSerializedWorkerRunBody(t, "run-ser-empty", "")

	awaitRunStatus(t, h, run.RunStatusSucceeded)
	parent := serializedNode(t, h, serializedParent)
	assert.Equal(t, node.StatusSucceeded, parent.Status)
	assert.Equal(t, "https://github.com/example/sofa.git", parent.InitialRepoURL)
	assert.Equal(t, "main", parent.WorkBranch, "an empty chain publishes the initial ref")
	assert.Equal(t, shaBase, parent.CommitSHA, "an empty chain publishes the initial SHA")
	assert.Empty(t, parent.DynamicKeys)
	assert.Empty(t, parent.Slices)

	state := afterChainState(t, h)
	for _, n := range state.Nodes {
		assert.False(t, strings.Contains(n.CanonicalAddress, "["), "an empty chain must not expand any instance record")
	}
}

// TestRunActor_SerializedWorkerWaitingHumanPropagates asserts a parked slice holds the whole
// chain and the run.
func TestRunActor_SerializedWorkerWaitingHumanPropagates(t *testing.T) {
	t.Parallel()
	h := startSerializedWorkerRun(t, "run-ser-waiting", "slice-0", "slice-1")

	sendNodeStatusEvent(t, h, serializedAddr("slice-0"), node.StatusWaitingHuman)

	requireRunNodeStatus(t, h, serializedParent, node.StatusWaitingHuman)
	requireRunNodeStatus(t, h, serializedAddr("slice-1"), node.StatusPending)
	assert.Equal(t, node.StatusPending, h.nodeCtrl.snapshot(h.runID, serializedAddr("slice-1")).status,
		"a later slice must never be dispatched while an earlier slice waits for a human")
	awaitRunStatus(t, h, run.RunStatusWaitingHuman)
}

// TestRunActor_SerializedWorkerAfterTrapMergeChaining covers US2: a per-slice trap that merges a
// PR chains the merge commit into the next slice.
func TestRunActor_SerializedWorkerAfterTrapMergeChaining(t *testing.T) {
	t.Parallel()
	h := startAfterChainRun(t, "run-ser-trap", `
trap "github_pr" "ship" {
  source    = source.project
  pr_number = 42
  pass_on   = ["merged"]
}

serialized_worker "impl" {
  upstream = source.project
  workers = [
    {
      name          = "slice-0"
      model         = "gpt-5"
      system_prompt = "Slice 0"
      prompt        = "Run 0"
      after         = [trap.github_pr.ship]
    },
    {
      name          = "slice-1"
      model         = "gpt-5"
      system_prompt = "Slice 1"
      prompt        = "Run 1"
    },
  ]
}
`)

	h.actionDisp.queuePolls(daemon.PollTrapResponse{
		State:         "PASS",
		Summary:       "merged",
		Output:        pollWireValue(t, cty.ObjectVal(map[string]cty.Value{"outcome": cty.StringVal("merged")})),
		UpdatedURL:    "https://github.com/example/sofa",
		UpdatedBranch: "main",
		UpdatedSHA:    "sha-pr1-merged",
	})

	h.completeNode(t, serializedAddr("slice-0"), git.WorkBranchName(h.runID, serializedAddr("slice-0")), shaW1, nil)

	awaitPolls(t, h, 1)
	awaitAfterNode(t, h, serializedAddr("slice-0"), node.StatusSucceeded)
	slice0 := serializedNode(t, h, serializedAddr("slice-0"))
	require.Len(t, slice0.AfterSteps, 1)
	assert.Equal(t, node.StatusSucceeded, slice0.AfterSteps[0].Status)
	assert.Equal(t, "main", slice0.WorkBranch)
	assert.Equal(t, "sha-pr1-merged", slice0.CommitSHA)

	awaitAfterNode(t, h, serializedAddr("slice-1"), node.StatusRunning)
	next := h.nodeCtrl.snapshot(h.runID, serializedAddr("slice-1"))
	assert.Equal(t, "sha-pr1-merged", next.lastReq.BaseSHA,
		"the next slice must start from the merge commit published by the trap")
	assert.Equal(t, "main", next.lastReq.BasedSource)

	h.completeNode(t, serializedAddr("slice-1"), git.WorkBranchName(h.runID, serializedAddr("slice-1")), shaW2, nil)

	awaitRunStatus(t, h, run.RunStatusSucceeded)
	parent := serializedNode(t, h, serializedParent)
	assert.Equal(t, node.StatusSucceeded, parent.Status)
	assert.Equal(t, shaW2, parent.CommitSHA, "the coordinator publishes the last slice's commit, not the merge SHA")
	assert.Equal(t, git.WorkBranchName(h.runID, serializedAddr("slice-1")), parent.WorkBranch)
}

// TestRunActor_SerializedWorkerRerunCascadeReset covers US4: rerunning a middle slice keeps every
// earlier slice untouched and re-serializes the later ones.
func TestRunActor_SerializedWorkerRerunCascadeReset(t *testing.T) {
	t.Parallel()
	h := startSerializedWorkerRun(t, "run-ser-rerun", "slice-0", "slice-1", "slice-2")

	h.completeNode(t, serializedAddr("slice-0"), git.WorkBranchName(h.runID, serializedAddr("slice-0")), shaW1, nil)
	h.completeNode(t, serializedAddr("slice-1"), git.WorkBranchName(h.runID, serializedAddr("slice-1")), shaW2, nil)
	h.completeNode(t, serializedAddr("slice-2"), git.WorkBranchName(h.runID, serializedAddr("slice-2")), shaW3, nil)
	awaitRunStatus(t, h, run.RunStatusSucceeded)

	slice0Before := h.nodeCtrl.snapshot(h.runID, serializedAddr("slice-0"))

	resp, err := h.runClient.RerunNode(h.ctx, &run.RerunNodeReq{NodeAddr: serializedAddr("slice-1"), Reason: "test"})
	require.NoError(t, err)
	require.True(t, resp.Accepted, resp.ErrorMessage)

	// Slice 0 is preserved exactly: no reset RPC, no re-dispatch, published pair intact.
	slice0After := h.nodeCtrl.snapshot(h.runID, serializedAddr("slice-0"))
	assert.Empty(t, slice0After.resetCalls, "an earlier slice must never be reset by a later slice's rerun")
	assert.Equal(t, slice0Before.startCalls, slice0After.startCalls, "an earlier slice must never be re-dispatched")
	slice0 := serializedNode(t, h, serializedAddr("slice-0"))
	assert.Equal(t, node.StatusSucceeded, slice0.Status)
	assert.Equal(t, shaW1, slice0.CommitSHA)

	// Slice 1 re-derives its baseline from slice-0's published commit.
	requireSerializedNodeStatus(t, h, serializedAddr("slice-1"), node.StatusRunning)
	assert.Equal(t, shaW1, h.nodeCtrl.snapshot(h.runID, serializedAddr("slice-1")).lastReq.BaseSHA)
	// Slice 2 waits, and its published pair was dropped.
	requireSerializedNodeStatus(t, h, serializedAddr("slice-2"), node.StatusPending)
	slice2 := serializedNode(t, h, serializedAddr("slice-2"))
	assert.Empty(t, slice2.CommitSHA, "a later slice must forget its published commit")
	assert.Empty(t, slice2.AfterSteps)

	h.completeNode(t, serializedAddr("slice-1"), git.WorkBranchName(h.runID, serializedAddr("slice-1")), shaRew, nil)
	requireSerializedNodeStatus(t, h, serializedAddr("slice-2"), node.StatusRunning)
	assert.Equal(t, shaRew, h.nodeCtrl.snapshot(h.runID, serializedAddr("slice-2")).lastReq.BaseSHA,
		"the tail must be re-serialized from the reran slice's NEW commit")

	h.completeNode(t, serializedAddr("slice-2"), git.WorkBranchName(h.runID, serializedAddr("slice-2")), shaMerge, nil)
	awaitRunStatus(t, h, run.RunStatusSucceeded)
	parent := serializedNode(t, h, serializedParent)
	assert.Equal(t, node.StatusSucceeded, parent.Status)
	assert.Equal(t, shaMerge, parent.CommitSHA)
}

// TestRunActor_SerializedWorkerParentRerunRestartsChain asserts a coordinator rerun keeps the
// pinned initial upstream triple and restarts from slice 0.
func TestRunActor_SerializedWorkerParentRerunRestartsChain(t *testing.T) {
	t.Parallel()
	h := startSerializedWorkerRun(t, "run-ser-parent-rerun", "slice-0", "slice-1")

	h.completeNode(t, serializedAddr("slice-0"), git.WorkBranchName(h.runID, serializedAddr("slice-0")), shaW1, nil)
	h.completeNode(t, serializedAddr("slice-1"), git.WorkBranchName(h.runID, serializedAddr("slice-1")), shaW2, nil)
	awaitRunStatus(t, h, run.RunStatusSucceeded)

	resp, err := h.runClient.RerunNode(h.ctx, &run.RerunNodeReq{NodeAddr: serializedParent, Reason: "test"})
	require.NoError(t, err)
	require.True(t, resp.Accepted, resp.ErrorMessage)

	requireSerializedNodeStatus(t, h, serializedAddr("slice-0"), node.StatusRunning)
	requireSerializedNodeStatus(t, h, serializedAddr("slice-1"), node.StatusPending)
	first := h.nodeCtrl.snapshot(h.runID, serializedAddr("slice-0"))
	assert.Equal(t, shaBase, first.lastReq.BaseSHA, "a chain rerun must keep the initial upstream SHA")
	assert.Equal(t, "main", first.lastReq.BasedSource)

	parent := serializedNode(t, h, serializedParent)
	assert.Equal(t, shaBase, parent.InitialBaseSHA)
	assert.Equal(t, node.StatusRunning, parent.Status)

	h.completeNode(t, serializedAddr("slice-0"), git.WorkBranchName(h.runID, serializedAddr("slice-0")), shaRew, nil)
	h.completeNode(t, serializedAddr("slice-1"), git.WorkBranchName(h.runID, serializedAddr("slice-1")), shaMerge2, nil)
	awaitRunStatus(t, h, run.RunStatusSucceeded)
	parent = serializedNode(t, h, serializedParent)
	assert.Equal(t, shaMerge2, parent.CommitSHA)
}

// TestRunActor_SerializedWorkerSliceElementAttributesDecode pins the declarative shape the
// Tier-2 real-git test uses: slice elements accept the ordinary worker attributes
// (`writable_paths` included) and the coordinator is seeded without any epoch.
func TestRunActor_SerializedWorkerSliceElementAttributesDecode(t *testing.T) {
	h := newRunHarness(t, "run-ser-element-attrs")
	meta, planned := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "local_env" {
  runtime = "podman"
  image   = "alpine:latest"
  network = "bridge"
}

harness "copilot" {}

serialized_worker "impl" {
  upstream = source.project

  workers = [
    {
      name           = "slice-0"
      model          = "fake-model"
      system_prompt  = "Create pkg/foo/foo.go"
      writable_paths = ["pkg/**"]
    },
    {
      name           = "slice-1"
      model          = "fake-model"
      system_prompt  = "Read pkg/foo/foo.go, then create pkg/foo/bar.go"
      writable_paths = ["pkg/**"]
    },
  ]
}

output "final_commit" {
  value = serialized_worker.impl.commit_sha
}
`,
	})
	resp, err := h.runClient.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.True(t, resp.Accepted)

	found := false
	for _, n := range planned.Nodes() {
		if n.Address == serializedParent {
			found = true
			assert.Equal(t, "serialized_worker", n.Kind)
		}
	}
	require.True(t, found, "the coordinator must appear in the exported plan")

	parent := serializedNode(t, h, serializedParent)
	assert.Equal(t, "serialized_worker", parent.Kind, "the coordinator is a plain record, never an epoch owner")
	assert.Equal(t, node.StatusRunning, parent.Status,
		"the coordinator tracks the rolling chain: RUNNING while a slice is still outstanding")
	assert.Empty(t, parent.WorkBranch, "the coordinator never owns a work branch")
	require.Len(t, parent.Slices, 2)
	assert.Equal(t, []string{"slice-0", "slice-1"}, []string{parent.Slices[0].Key, parent.Slices[1].Key})

	snapshot := h.nodeCtrl.snapshot(h.runID, serializedParent)
	assert.Equal(t, 0, snapshot.startCalls, "the coordinator must never be dispatched to a NodeActor")
}
