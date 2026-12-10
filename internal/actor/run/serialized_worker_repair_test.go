package run_test

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/node"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/worker/daemon"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
)

// startSerializedHCLRun starts a run whose whole plan body is supplied by the test.
func startSerializedHCLRun(t *testing.T, runID, hclBody string) *runHarness {
	t.Helper()
	h := newRunHarness(t, runID)
	startSerializedHCLRunOn(t, h, hclBody)
	return h
}

// startSerializedHCLRunOn starts a prepared harness, so callers can seed adapter state first.
func startSerializedHCLRunOn(t *testing.T, h *runHarness, hclBody string) {
	t.Helper()
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": hclBody,
	})
	resp, err := h.runClient.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)
	require.NotNil(t, resp)
}

// countResolvedRefs counts Git branch resolutions whose recorded "repo branch" text contains needle.
func countResolvedRefs(h *runHarness, needle string) int {
	h.gitAdapter.mu.Lock()
	defer h.gitAdapter.mu.Unlock()
	n := 0
	for _, ref := range h.gitAdapter.resolvedRefs {
		if strings.Contains(ref, needle) {
			n++
		}
	}
	return n
}

// setBranchSHA pins the SHA the fake Git adapter resolves for one repo branch.
func setBranchSHA(h *runHarness, repoURL, branch, sha string) {
	h.gitAdapter.mu.Lock()
	defer h.gitAdapter.mu.Unlock()
	h.gitAdapter.branchSHAs[repoURL+"\x00"+branch] = sha
}

const serializedReleaseConst = "8888888888888888888888888888888888888888"
const serializedReleaseMoved = "9999999999999999999999999999999999999999"

// serializedReleaseHCL declares a chain whose upstream is a branch-only (ref without commit_sha)
// upstream reference, which is legal but carries no SHA of its own.
const serializedReleaseHCL = `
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
  upstream = {
    source = source.project
    ref    = "release"
  }
  workers = [%WORKERS%]
}
`

// TestRunActor_SerializedWorkerBranchOnlyUpstreamPinsOnce covers QC-001: a legal branch/tag-only
// upstream is resolved and pinned on first readiness, so a moving ref never re-bases a chain.
func TestRunActor_SerializedWorkerBranchOnlyUpstreamPinsOnce(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-ser-pin")
	setBranchSHA(h, "https://github.com/example/sofa.git", "release", serializedReleaseConst)
	startSerializedHCLRunOn(t, h, strings.ReplaceAll(serializedReleaseHCL, "%WORKERS%", slice1("slice-0")+slice1("slice-1")))

	parent := serializedNode(t, h, serializedParent)
	require.Equal(t, "release", parent.InitialRef, "a ref-only upstream keeps its ref")
	require.Equal(t, serializedReleaseConst, parent.InitialBaseSHA,
		"a ref-only upstream must be resolved to a commit SHA on first readiness")

	first := h.nodeCtrl.snapshot(h.runID, serializedAddr("slice-0"))
	require.NotNil(t, first.lastReq)
	assert.Equal(t, serializedReleaseConst, first.lastReq.BaseSHA, "slice-0 starts from the pinned ref commit")
	assert.Equal(t, "release", first.lastReq.BasedSource)

	// The ref moves underneath the run: the pinned triple must not follow it.
	setBranchSHA(h, "https://github.com/example/sofa.git", "release", serializedReleaseMoved)
	_, err := h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "moving_ref_probe"})
	require.NoError(t, err)

	parent = serializedNode(t, h, serializedParent)
	assert.Equal(t, serializedReleaseConst, parent.InitialBaseSHA, "a rerun must reuse the pinned base SHA")
	assert.Equal(t, 1, countResolvedRefs(h, "release"),
		"the ref must be resolved exactly once, never re-resolved on every reconcile")

	h.completeNode(t, serializedAddr("slice-0"), git.WorkBranchName(h.runID, serializedAddr("slice-0")), shaW1, nil)
	awaitAfterNode(t, h, serializedAddr("slice-1"), node.StatusRunning)
	second := h.nodeCtrl.snapshot(h.runID, serializedAddr("slice-1"))
	assert.Equal(t, shaW1, second.lastReq.BaseSHA,
		"later slices chain from the predecessor, never from the moving upstream ref")

	h.completeNode(t, serializedAddr("slice-1"), git.WorkBranchName(h.runID, serializedAddr("slice-1")), shaW2, nil)
	awaitRunStatus(t, h, run.RunStatusSucceeded)
	parent = serializedNode(t, h, serializedParent)
	assert.Equal(t, shaW2, parent.CommitSHA)
	assert.Equal(t, serializedReleaseConst, parent.InitialBaseSHA, "the pinned base survives the whole chain")
}

// TestRunActor_SerializedWorkerEmptyChainPinsBase covers QC-001/US3: an empty chain passes the
// pinned triple through, so it never succeeds without a commit.
func TestRunActor_SerializedWorkerEmptyChainPinsBase(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-ser-pin-empty")
	setBranchSHA(h, "https://github.com/example/sofa.git", "release", serializedReleaseConst)
	startSerializedHCLRunOn(t, h, strings.ReplaceAll(serializedReleaseHCL, "%WORKERS%", ""))

	awaitRunStatus(t, h, run.RunStatusSucceeded)
	parent := serializedNode(t, h, serializedParent)
	assert.Equal(t, serializedReleaseConst, parent.InitialBaseSHA)
	assert.Equal(t, "release", parent.WorkBranch)
	assert.Equal(t, serializedReleaseConst, parent.CommitSHA,
		"an empty chain must publish a real commit, never an empty SHA")
}

// TestRunActor_SerializedWorkerPredecessorWithoutPairRefused covers QC-001: a predecessor that
// reports success without publishing a complete (work_branch, commit_sha) pair refuses dispatch
// instead of silently falling back to the original upstream.
func TestRunActor_SerializedWorkerPredecessorWithoutPairRefused(t *testing.T) {
	t.Parallel()
	h := startSerializedWorkerRun(t, "run-ser-nopair", "slice-0", "slice-1")

	h.completeNode(t, serializedAddr("slice-0"), git.WorkBranchName(h.runID, serializedAddr("slice-0")), "", nil)

	successor := h.nodeCtrl.snapshot(h.runID, serializedAddr("slice-1"))
	assert.Equal(t, 0, successor.startCalls, "an incomplete predecessor pair must refuse dispatch")
	if successor.lastReq != nil {
		assert.NotEqual(t, shaBase, successor.lastReq.BaseSHA,
			"the successor must never fall back to the original upstream commit")
	}

	state := afterChainState(t, h)
	assert.Equal(t, run.RunStatusFailed, state.Status)
	assert.Contains(t, state.ErrorMessage, "pair", "the refusal must name the missing predecessor pair")
}

// TestRunActor_SerializedWorkerUnknownWorkersListStaysPending covers QC-002: an unknown workers
// list is not a known-empty chain, so it must stay PENDING with no instances and no pass-through,
// then expand once the list becomes known.
func TestRunActor_SerializedWorkerUnknownWorkersListStaysPending(t *testing.T) {
	t.Parallel()
	h := startAfterChainRun(t, "run-ser-unknown", `
serialized_worker "pre" {
  upstream = source.project
  workers = [
    {
      name          = "slice-a"
      model         = "gpt-5"
      system_prompt = "A"
      prompt        = "Run A"
    },
  ]
}

serialized_worker "impl" {
  upstream = serialized_worker.pre
  workers = [
    for idx, branch in serialized_worker.pre.work_branches : {
      name          = "slice-${idx}"
      model         = "gpt-5"
      system_prompt = "Slice ${idx}"
      prompt        = "Run ${idx}"
    }
  ]
}
`)

	impl := "serialized_worker.impl"
	parent := awaitAfterNode(t, h, impl, node.StatusPending)
	assert.Equal(t, node.StatusPending, parent.Status)
	assert.Empty(t, parent.DynamicKeys, "an unknown workers list must not expand any instance")
	assert.Empty(t, parent.Slices)
	assert.Empty(t, parent.CommitSHA, "an unknown list must never publish a commit")
	assert.Empty(t, parent.WorkBranch, "an unknown list must never publish a branch")
	for _, n := range afterChainState(t, h).Nodes {
		assert.False(t, strings.HasPrefix(n.CanonicalAddress, impl+"["),
			"an unknown workers list must not expand any instance")
	}
	assert.Equal(t, 0, h.nodeCtrl.snapshot(h.runID, impl).startCalls)

	// Once the upstream chain publishes, the deferred list becomes known and expands.
	h.completeNode(t, "serialized_worker.pre[slice-a]", git.WorkBranchName(h.runID, "serialized_worker.pre[slice-a]"), shaW1, nil)
	awaitAfterNode(t, h, impl+"[slice-0]", node.StatusRunning)
	parent = serializedNode(t, h, impl)
	assert.Equal(t, []string{"slice-0"}, parent.DynamicKeys)
	assert.Equal(t, shaW1, h.nodeCtrl.snapshot(h.runID, impl+"[slice-0]").lastReq.BaseSHA,
		"the first deferred slice starts from the upstream chain's published commit")
}

// TestRunActor_SerializedWorkerPlannedPauseSettlesBetweenSlices covers QC-003: a planned pause
// lands while a slice is still active, then quiesces at the slice boundary.
func TestRunActor_SerializedWorkerPlannedPauseSettlesBetweenSlices(t *testing.T) {
	t.Parallel()
	h := startSerializedWorkerRun(t, "run-ser-pause", "slice-0", "slice-1")

	pause, err := h.runClient.PauseRun(h.ctx, &run.PauseRunReq{Mode: "planned", Reason: "test"})
	require.NoError(t, err)
	require.Equal(t, run.RunStatusPausing, pause.Status, "an active slice keeps the run PAUSING")

	// Slice 0 finishing drains the chain: the run must settle instead of hanging in PAUSING.
	h.completeNode(t, serializedAddr("slice-0"), git.WorkBranchName(h.runID, serializedAddr("slice-0")), shaW1, nil)

	awaitRunStatus(t, h, run.RunStatusPaused)
	assert.Equal(t, 0, h.nodeCtrl.snapshot(h.runID, serializedAddr("slice-1")).startCalls,
		"a paused chain must never start the next slice")
	parent := serializedNode(t, h, serializedParent)
	assert.NotEqual(t, node.StatusRunning, parent.Status,
		"a paused chain with no active slice must not look RUNNING")

	_, err = h.runClient.ResumeRun(h.ctx, &run.ResumeRunReq{})
	require.NoError(t, err)
	awaitAfterNode(t, h, serializedAddr("slice-1"), node.StatusRunning)
	assert.Equal(t, shaW1, h.nodeCtrl.snapshot(h.runID, serializedAddr("slice-1")).lastReq.BaseSHA,
		"a resumed chain continues from its predecessor, never ahead of it")

	h.completeNode(t, serializedAddr("slice-1"), git.WorkBranchName(h.runID, serializedAddr("slice-1")), shaW2, nil)
	awaitRunStatus(t, h, run.RunStatusSucceeded)
}

// TestRunActor_SerializedWorkerRerunClearsSuccessorState covers QC-004/QC-008: rerunning a middle
// slice clears every required successor field, preserves the predecessor byte for byte, and never
// re-resolves Git for a valid locked predecessor pair.
func TestRunActor_SerializedWorkerRerunClearsSuccessorState(t *testing.T) {
	t.Parallel()
	h := startSerializedWorkerRun(t, "run-ser-rerun-fields", "slice-0", "slice-1", "slice-2")

	h.completeNode(t, serializedAddr("slice-0"), git.WorkBranchName(h.runID, serializedAddr("slice-0")), shaW1, nil)
	h.completeNode(t, serializedAddr("slice-1"), git.WorkBranchName(h.runID, serializedAddr("slice-1")), shaW2, nil)
	h.completeNode(t, serializedAddr("slice-2"), git.WorkBranchName(h.runID, serializedAddr("slice-2")), shaW3, nil)
	awaitRunStatus(t, h, run.RunStatusSucceeded)

	predBefore := serializedNode(t, h, serializedAddr("slice-0"))
	ctrlBefore := h.nodeCtrl.snapshot(h.runID, serializedAddr("slice-0"))
	slice2StartsBefore := h.nodeCtrl.snapshot(h.runID, serializedAddr("slice-2")).startCalls
	refsBefore := countResolvedRefs(h, "https://github.com/example/sofa.git")

	resp, err := h.runClient.RerunNode(h.ctx, &run.RerunNodeReq{NodeAddr: serializedAddr("slice-1"), Reason: "test"})
	require.NoError(t, err)
	require.True(t, resp.Accepted, resp.ErrorMessage)

	assert.Equal(t, predBefore, serializedNode(t, h, serializedAddr("slice-0")),
		"an earlier slice must be preserved byte for byte")
	ctrlAfter := h.nodeCtrl.snapshot(h.runID, serializedAddr("slice-0"))
	assert.Equal(t, ctrlBefore.startCalls, ctrlAfter.startCalls, "an earlier slice must never be re-dispatched")
	assert.Empty(t, ctrlAfter.resetCalls, "an earlier slice must never be reset")
	assert.Equal(t, ctrlBefore.epoch, ctrlAfter.epoch, "an earlier slice must keep its epoch")

	tail := serializedNode(t, h, serializedAddr("slice-2"))
	assert.Equal(t, node.StatusPending, tail.Status)
	assert.Empty(t, tail.CommitSHA, "a later slice must forget its published commit")
	assert.Empty(t, tail.WorkBranch, "a later slice must forget its published branch")
	assert.Empty(t, tail.AfterSteps)
	tailSlice := serializedNode(t, h, serializedParent).Slices[2]
	assert.Empty(t, tailSlice.BaseSHA, "a later slice must forget its stale base commit")
	assert.Empty(t, tailSlice.BasedSource, "a later slice must forget its stale base branch")

	requireSerializedNodeStatus(t, h, serializedAddr("slice-1"), node.StatusRunning)
	assert.Equal(t, shaW1, h.nodeCtrl.snapshot(h.runID, serializedAddr("slice-1")).lastReq.BaseSHA,
		"a reran slice re-derives its baseline from its predecessor")
	assert.Equal(t, slice2StartsBefore, h.nodeCtrl.snapshot(h.runID, serializedAddr("slice-2")).startCalls,
		"the tail must wait for the reran slice")
	assert.Equal(t, refsBefore, countResolvedRefs(h, "https://github.com/example/sofa.git"),
		"a valid locked predecessor pair must never consult Git again")

	h.completeNode(t, serializedAddr("slice-1"), git.WorkBranchName(h.runID, serializedAddr("slice-1")), shaRew, nil)
	awaitAfterNode(t, h, serializedAddr("slice-2"), node.StatusRunning)
	assert.Equal(t, shaRew, h.nodeCtrl.snapshot(h.runID, serializedAddr("slice-2")).lastReq.BaseSHA)
}

// TestRunActor_SerializedWorkerRerunRefusesExternalMerge covers QC-004: a confirmed external PR
// merge is irreversible, so a rerun covering that slice is refused.
func TestRunActor_SerializedWorkerRerunRefusesExternalMerge(t *testing.T) {
	t.Parallel()
	h := startAfterChainRun(t, "run-ser-rerun-merged", `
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

	h.actionDisp.queuePolls(passMergedPoll(t))
	h.completeNode(t, serializedAddr("slice-0"), git.WorkBranchName(h.runID, serializedAddr("slice-0")), shaW1, nil)
	awaitPolls(t, h, 1)
	merged := awaitAfterNode(t, h, serializedAddr("slice-0"), node.StatusSucceeded)
	require.Equal(t, shaPR, merged.CommitSHA)

	resp, err := h.runActor.RerunNode(h.ctx, &run.RerunNodeReq{NodeAddr: serializedAddr("slice-0"), Reason: "test"})
	require.NoError(t, err, "actor method returns lossless error metadata on RerunNodeResp")
	assert.False(t, resp.Accepted, "a rerun covering an externally merged slice must be refused")
	assert.Equal(t, run.ErrCodeConflict, resp.ErrorCode,
		"the refusal uses the generic CONFLICT code, not a dedicated shared-branch code")
	require.ErrorIs(t, run.DecodeRerunNodeError(resp, err), run.ErrRunConflict)
	assert.Contains(t, resp.ErrorMessage, "merged externally")
	assert.Equal(t, shaPR, serializedNode(t, h, serializedAddr("slice-0")).CommitSHA,
		"a refused rerun must not mutate the merged slice")
}

// TestRunActor_SerializedWorkerRerunAllowsExclusiveMerge is the companion to
// TestRunActor_SerializedWorkerRerunRefusesExternalMerge: a merge into the Run-exclusive managed
// branch is NOT irreversible, so the same rerun must be accepted and cascade normally.
func TestRunActor_SerializedWorkerRerunAllowsExclusiveMerge(t *testing.T) {
	t.Parallel()
	h := startAfterChainRun(t, "run-ser-rerun-excl", `
serialized_worker "impl" {
  upstream = source.project
  workers = [
    {
      name          = "slice-0"
      model         = "gpt-5"
      system_prompt = "Slice 0"
      prompt        = "Run 0"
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

	h.completeNode(t, serializedAddr("slice-0"), git.WorkBranchName(h.runID, serializedAddr("slice-0")), shaW1, nil)

	resp, err := h.runActor.RerunNode(h.ctx, &run.RerunNodeReq{NodeAddr: serializedAddr("slice-0"), Reason: "test"})
	require.NoError(t, err)
	assert.True(t, resp.Accepted,
		"a rerun covering only Run-exclusive managed merges must never be refused")
	assert.Empty(t, resp.ErrorCode)
}

// TestRunActor_SerializedWorkerTrapParksSuccessor covers QC-008: the merge trap must hold the
// successor across reconciles, so no later slice starts while the trap is armed or parked.
func TestRunActor_SerializedWorkerTrapParksSuccessor(t *testing.T) {
	t.Parallel()
	h := startAfterChainRun(t, "run-ser-trap-park", `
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

	// An explicit WAITING answer keeps the trap parked without ever passing it.
	h.actionDisp.queuePolls(daemon.PollTrapResponse{State: "WAITING", Summary: "checks running"})
	h.completeNode(t, serializedAddr("slice-0"), git.WorkBranchName(h.runID, serializedAddr("slice-0")), shaW1, nil)
	awaitPolls(t, h, 1)
	awaitAfterStepStatus(t, h, serializedAddr("slice-0"), 0, node.StatusArmed)

	require.Never(t, func() bool {
		return h.nodeCtrl.snapshot(h.runID, serializedAddr("slice-1")).startCalls > 0
	}, 300*time.Millisecond, 5*time.Millisecond, "an armed trap must never let the successor start")
	requireSerializedNodeStatus(t, h, serializedAddr("slice-1"), node.StatusPending)
	assert.Equal(t, run.RunStatusRunning, afterChainState(t, h).Status,
		"a parked trap keeps the run running instead of settling the chain")
	slice0 := serializedNode(t, h, serializedAddr("slice-0"))
	require.Len(t, slice0.AfterSteps, 1)
	assert.Equal(t, node.StatusArmed, slice0.AfterSteps[0].Status)

	// The re-poll fires from the trap reminder and finally passes the guarded chain.
	h.actionDisp.queuePolls(passMergedPoll(t))
	h.clock.Advance(time.Minute)
	h.runActor.ReminderCall(run.TrapPollReminderName(serializedAddr("slice-0"), 0, 1), nil, "", "")
	awaitPolls(t, h, 2)
	merged := awaitAfterNode(t, h, serializedAddr("slice-0"), node.StatusSucceeded)
	assert.Equal(t, shaPR, merged.CommitSHA)

	awaitAfterNode(t, h, serializedAddr("slice-1"), node.StatusRunning)
	assert.Equal(t, shaPR, h.nodeCtrl.snapshot(h.runID, serializedAddr("slice-1")).lastReq.BaseSHA,
		"the successor chains onto the merge commit published by the trap")
}

// TestRunActor_SerializedWorkerMergeSourcePair covers QC-006: the merge consumes exactly the
// completed chain's final published branch, an incomplete pair is never admitted, and a merge
// rework is applied locally without touching the pure coordinator.
func TestRunActor_SerializedWorkerMergeSourcePair(t *testing.T) {
	t.Parallel()
	h := startAfterChainRun(t, "run-ser-merge-source", `
merge "integrate" {
  upstream = source.project
  sources  = [serialized_worker.impl]
}

serialized_worker "impl" {
  upstream = source.project
  workers = [
    {
      name          = "slice-0"
      model         = "gpt-5"
      system_prompt = "Slice 0"
      prompt        = "Run 0"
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

	h.completeNode(t, serializedAddr("slice-0"), git.WorkBranchName(h.runID, serializedAddr("slice-0")), shaW1, nil)
	awaitAfterNode(t, h, serializedAddr("slice-1"), node.StatusRunning)
	assert.Empty(t, h.mergeCtrl.enqueuedSnapshots(), "an unfinished chain must never feed a merge")

	h.completeNode(t, serializedAddr("slice-1"), git.WorkBranchName(h.runID, serializedAddr("slice-1")), shaW2, nil)
	require.Eventually(t, func() bool { return len(h.mergeCtrl.enqueuedSnapshots()) == 1 },
		5*time.Second, 2*time.Millisecond, "the completed chain must enqueue exactly one merge candidate")
	snap := h.mergeCtrl.enqueuedSnapshots()[0]
	assert.Equal(t, serializedParent, snap.SourceNodeAddr, "the chain feeds the merge as one source")
	assert.Equal(t, git.WorkBranchName(h.runID, serializedAddr("slice-1")), snap.CandidateBranch,
		"the merge consumes the LAST slice's published branch")

	// A merge rework has no NodeActor to talk to: the coordinator stays untouched and only the
	// publishing slice is reset locally.
	lastStartsBefore := h.nodeCtrl.snapshot(h.runID, serializedAddr("slice-1")).startCalls
	assert.GreaterOrEqual(t, snap.SourceEpoch, uint64(1),
		"serialized_worker merge source must enqueue with positive SourceEpoch")
	deliverMergeOutcomeNotice(t, h, serializedParent, snap.SourceEpoch, runner.MergeStatusReworkSource,
		"refs/heads/rework-result", "refs/heads/rework-notice", shaMerge, "", "conflict")
	assert.Empty(t, h.nodeCtrl.snapshot(h.runID, serializedParent).advanceCalls,
		"a serialized merge source must never receive a NodeActor rework RPC")
	require.Eventually(t, func() bool {
		return h.nodeCtrl.snapshot(h.runID, serializedAddr("slice-1")).startCalls > lastStartsBefore
	}, 5*time.Second, 2*time.Millisecond, "the merge rework restarts the publishing slice locally")
	awaitAfterNode(t, h, serializedAddr("slice-1"), node.StatusRunning)
	assert.Equal(t, shaW1, h.nodeCtrl.snapshot(h.runID, serializedAddr("slice-1")).lastReq.BaseSHA,
		"a reworked last slice re-derives its baseline from its predecessor")
	assert.Equal(t, run.RunStatusRunning, afterChainState(t, h).Status)
}

// passMergedPoll builds a PASS/merged GitHub PR poll answer.
func passMergedPoll(t *testing.T) daemon.PollTrapResponse {
	t.Helper()
	return daemon.PollTrapResponse{
		State:         "PASS",
		Summary:       "merged",
		UpdatedURL:    "https://github.com/example/sofa",
		UpdatedBranch: "main",
		UpdatedSHA:    shaPR,
	}
}

// TestRunActor_SerializedWorkerCallerReworkResetsSuffix covers QC-004: a trap rework that targets
// its own caller resets exactly the ordered suffix, leaving earlier slices untouched.
func TestRunActor_SerializedWorkerCallerReworkResetsSuffix(t *testing.T) {
	t.Parallel()
	h := startAfterChainRun(t, "run-ser-caller-rework", `
trap "human" "gate" {
  prompt  = "Ship this slice?"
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

serialized_worker "impl" {
  upstream = source.project
  workers = [
    {
      name          = "slice-0"
      model         = "gpt-5"
      system_prompt = "Slice 0"
      prompt        = "Run 0"
    },
    {
      name          = "slice-1"
      model         = "gpt-5"
      system_prompt = "Slice 1"
      prompt        = "Run 1"
      after         = [trap.human.gate]
    },
    {
      name          = "slice-2"
      model         = "gpt-5"
      system_prompt = "Slice 2"
      prompt        = "Run 2"
    },
  ]
}
`)

	h.completeNode(t, serializedAddr("slice-0"), git.WorkBranchName(h.runID, serializedAddr("slice-0")), shaW1, nil)
	h.completeNode(t, serializedAddr("slice-1"), git.WorkBranchName(h.runID, serializedAddr("slice-1")), shaW2, nil)
	awaitAfterStepStatus(t, h, serializedAddr("slice-1"), 0, node.StatusWaitingHuman)

	slice0Before := serializedNode(t, h, serializedAddr("slice-0"))
	ctrlBefore := h.nodeCtrl.snapshot(h.runID, serializedAddr("slice-0"))
	tailStartsBefore := h.nodeCtrl.snapshot(h.runID, serializedAddr("slice-2")).startCalls

	require.NoError(t, submitTrapAnswer(t, h, serializedAddr("slice-1"), "reject", "needs work", "revise"))

	// The caller rework restarts slice-1 and resets slice-2 only.
	assert.Equal(t, slice0Before, serializedNode(t, h, serializedAddr("slice-0")),
		"a caller rework must never touch earlier slices")
	ctrlAfter := h.nodeCtrl.snapshot(h.runID, serializedAddr("slice-0"))
	assert.Equal(t, ctrlBefore.startCalls, ctrlAfter.startCalls)
	assert.Empty(t, ctrlAfter.resetCalls)

	assert.Equal(t, node.StatusRunning, serializedNode(t, h, serializedAddr("slice-1")).Status)
	tail := serializedNode(t, h, serializedAddr("slice-2"))
	assert.Equal(t, node.StatusPending, tail.Status)
	assert.Empty(t, tail.CommitSHA, "a caller rework must drop the successor's published commit")
	assert.Empty(t, tail.WorkBranch, "a caller rework must drop the successor's published branch")
	assert.Equal(t, tailStartsBefore, h.nodeCtrl.snapshot(h.runID, serializedAddr("slice-2")).startCalls,
		"a successor must never start before the reworked slice finishes")
}

// TestRunActor_SerializedWorkerSliceFallbackRewinds covers QC-005: a slice-level fallback reaches
// its target instead of failing the run with an unknown plan node.
func TestRunActor_SerializedWorkerSliceFallbackRewinds(t *testing.T) {
	t.Parallel()
	h := startAfterChainRun(t, "run-ser-slice-fallback", `
worker "seed" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "seed"
}

serialized_worker "impl" {
  upstream = worker.seed
  workers = [
    {
      name          = "slice-0"
      model         = "gpt-5"
      system_prompt = "Slice 0"
      prompt        = "Run 0"
    },
    {
      name          = "slice-1"
      model         = "gpt-5"
      system_prompt = "Slice 1"
      prompt        = "Run 1"
      fallbacks = [{
        name   = "rework"
        on     = ["gatekeeper_exhausted"]
        target = worker.seed
      }]
    },
    {
      name          = "slice-2"
      model         = "gpt-5"
      system_prompt = "Slice 2"
      prompt        = "Run 2"
    },
  ]
}
`)

	h.completeNode(t, "worker.seed", git.WorkBranchName(h.runID, "worker.seed"), shaBase, nil)
	awaitAfterNode(t, h, serializedAddr("slice-0"), node.StatusRunning)
	seedStarts := h.nodeCtrl.snapshot(h.runID, "worker.seed").startCalls
	h.completeNode(t, serializedAddr("slice-0"), git.WorkBranchName(h.runID, serializedAddr("slice-0")), shaW1, nil)
	awaitAfterNode(t, h, serializedAddr("slice-1"), node.StatusRunning)

	epoch := h.nodeCtrl.snapshot(h.runID, serializedAddr("slice-1")).epoch
	_, err := h.runActor.OnNodeEvent(h.ctx, &node.NodeEventNotification{
		RunID:    h.runID,
		NodeAddr: serializedAddr("slice-1"),
		Epoch:    epoch,
		Status:   node.StatusFallbackTriggered,
		Outcome: &runner.NodeOutcome{
			Status:         runner.StatusFallbackTriggered,
			FallbackName:   "rework",
			FallbackTarget: "worker.seed",
			FallbackReason: "gatekeeper_exhausted",
		},
		OccurredAt: time.Now().UTC(),
	})
	require.NoError(t, err, "a valid slice fallback must never fail the run as an unknown plan node")

	state := afterChainState(t, h)
	assert.Equal(t, run.RunStatusRunning, state.Status)
	assert.NotContains(t, state.ErrorMessage, "not found in plan")
	require.Eventually(t, func() bool {
		return h.nodeCtrl.snapshot(h.runID, "worker.seed").startCalls > seedStarts
	}, 5*time.Second, 2*time.Millisecond, "the fallback target must be re-dispatched")

	// The rewind target is a positive ancestor of the whole chain, so the coordinator restarts
	// from its pinned initial triple: every slice instance is dropped and re-expanded once the
	// target publishes again.
	require.Eventually(t, func() bool {
		for _, n := range afterChainState(t, h).Nodes {
			if n.CanonicalAddress == serializedAddr("slice-2") {
				return false
			}
		}
		parent := serializedNode(t, h, serializedParent)
		return parent.Status == node.StatusPending && len(parent.Slices) == 0
	}, 5*time.Second, 2*time.Millisecond, "a slice fallback must restart the whole rolling chain")
}

// mergeReworkChainHCL is the two-slice serialized chain consumed by a merge host, used by the
// merge-rework epoch slice.
const mergeReworkChainHCL = `
merge "integrate" {
  upstream = source.project
  sources  = [serialized_worker.impl]
}

serialized_worker "impl" {
  upstream = source.project
  workers = [
    {
      name          = "slice-0"
      model         = "gpt-5"
      system_prompt = "Slice 0"
      prompt        = "Run 0"
    },
    {
      name          = "slice-1"
      model         = "gpt-5"
      system_prompt = "Slice 1"
      prompt        = "Run 1"
    },
  ]
}
`

const (
	mergeReworkCkptSHA1 = "aaaa111111111111111111111111111111111111"
	mergeReworkCkptSHA2 = "bbbb222222222222222222222222222222222222"
	mergeReworkRepoURL  = "https://github.com/example/sofa.git"
)

// startMergeReworkChain drives a two-slice serialized chain into one enqueued merge candidate and
// returns that candidate's SourceEpoch.
func startMergeReworkChain(t *testing.T, h *runHarness) uint64 {
	t.Helper()
	h.completeNode(t, serializedAddr("slice-0"), git.WorkBranchName(h.runID, serializedAddr("slice-0")), shaW1, nil)
	awaitAfterNode(t, h, serializedAddr("slice-1"), node.StatusRunning)
	h.completeNode(t, serializedAddr("slice-1"), git.WorkBranchName(h.runID, serializedAddr("slice-1")), shaW2, nil)
	require.Eventually(t, func() bool { return len(h.mergeCtrl.enqueuedSnapshots()) == 1 },
		5*time.Second, 2*time.Millisecond, "the completed chain must enqueue exactly one merge candidate")
	return h.mergeCtrl.enqueuedSnapshots()[0].SourceEpoch
}

// registerCheckpoint registers a checkpoint branch through the RunActor ledger, exactly like a
// NodeActor does in production.
func registerCheckpoint(t *testing.T, h *runHarness, nodeAddr string, epoch uint64, baseSHA string) *run.RegisterManagedBranchResp {
	t.Helper()
	resp, err := h.runActor.RegisterManagedBranch(h.ctx, &run.RegisterManagedBranchReq{
		RunID:    h.runID,
		NodeAddr: nodeAddr,
		Epoch:    epoch,
		RepoURL:  mergeReworkRepoURL,
		Branch:   git.CheckpointBranchName(h.runID, nodeAddr, epoch),
		BaseSHA:  baseSHA,
		Kind:     git.KindCheckpointBranch,
	})
	require.NoError(t, err)
	require.NotNil(t, resp)
	return resp
}

// TestRunActor_SerializedWorkerMergeReworkAdvancesPublishingSliceEpoch covers issue #50: a merge
// rework targeting a serialized_worker must advance the publishing slice (and its NodeActor) to the
// next epoch instead of resetting it back to epoch 1, where its checkpoint branch would collide
// with the already-registered sofa/ckpt/.../e1 ledger entry.
func TestRunActor_SerializedWorkerMergeReworkAdvancesPublishingSliceEpoch(t *testing.T) {
	t.Parallel()
	h := startAfterChainRun(t, "run-ser-merge-rework-epoch", mergeReworkChainHCL)
	sliceAddr := serializedAddr("slice-1")

	srcEpoch := startMergeReworkChain(t, h)
	require.Equal(t, uint64(1), srcEpoch, "the first chain completion enqueues at epoch 1")

	// The first attempt published its checkpoint branch at epoch 1.
	require.True(t, registerCheckpoint(t, h, sliceAddr, 1, mergeReworkCkptSHA1).OK,
		"the first attempt's checkpoint must register at epoch 1")

	deliverMergeOutcomeNotice(t, h, serializedParent, srcEpoch, runner.MergeStatusReworkSource,
		"refs/heads/rework-result", "refs/heads/rework-notice", shaMerge, "", "conflict")

	// The publishing slice advances to epoch 2, and its NodeActor is advanced in lockstep.
	require.Eventually(t, func() bool {
		return afterChainNode(t, h, sliceAddr).CurrentEpoch == 2
	}, 5*time.Second, 2*time.Millisecond, "the publishing slice must advance to epoch 2")
	advances := h.nodeCtrl.snapshot(h.runID, sliceAddr).advanceCalls
	require.Len(t, advances, 1, "the publishing slice must be advanced exactly once")
	assert.Equal(t, uint64(2), advances[0].ExpectedEpoch)
	assert.True(t, advances[0].ClearCheckpoints, "checkpoints are rebuilt by the new attempt")
	assert.Empty(t, h.nodeCtrl.snapshot(h.runID, serializedParent).advanceCalls,
		"the pure serialized coordinator has no NodeActor to advance")

	// The reworked attempt publishes e2 instead of replaying e1.
	require.True(t, registerCheckpoint(t, h, sliceAddr, 2, mergeReworkCkptSHA2).OK,
		"the reworked attempt must register sofa/ckpt/.../e2 without a ledger conflict")
	stale := registerCheckpoint(t, h, sliceAddr, 1, mergeReworkCkptSHA2)
	require.False(t, stale.OK, "re-registering e1 from a reworked attempt is exactly the issue #50 collision")
	assert.Contains(t, stale.ErrorMessage, "already registered at epoch 1",
		"an epoch-1 rework would collide with the already-registered e1 ledger entry")

	ckpt1 := git.CheckpointBranchName(h.runID, sliceAddr, 1)
	ckpt2 := git.CheckpointBranchName(h.runID, sliceAddr, 2)
	entries := afterChainState(t, h).Ledger.Entries
	var e1, e2 *git.BranchEntry
	for i := range entries {
		switch entries[i].Branch {
		case ckpt1:
			e1 = &entries[i]
		case ckpt2:
			e2 = &entries[i]
		}
	}
	require.NotNil(t, e1, "the epoch 1 checkpoint stays in the ledger for cleanup")
	require.NotNil(t, e2, "the reworked epoch 2 checkpoint is registered")
	assert.Equal(t, uint64(1), e1.Epoch)
	assert.Equal(t, uint64(2), e2.Epoch)
	assert.Equal(t, mergeReworkCkptSHA2, e2.BaseSHA)
}

// TestRunActor_SerializedWorkerMergeReworkReenqueuesWithAdvancedEpoch proves the re-published chain
// is admitted into MergeActor under the advanced SourceEpoch, so the merge retries the new attempt
// instead of deduplicating against the epoch 1 ticket.
func TestRunActor_SerializedWorkerMergeReworkReenqueuesWithAdvancedEpoch(t *testing.T) {
	t.Parallel()
	h := startAfterChainRun(t, "run-ser-merge-rework-reenqueue", mergeReworkChainHCL)
	sliceAddr := serializedAddr("slice-1")

	srcEpoch := startMergeReworkChain(t, h)
	deliverMergeOutcomeNotice(t, h, serializedParent, srcEpoch, runner.MergeStatusReworkSource,
		"refs/heads/rework-result", "refs/heads/rework-notice", shaMerge, "", "conflict")
	awaitAfterNode(t, h, sliceAddr, node.StatusRunning)
	require.Equal(t, uint64(2), afterChainNode(t, h, sliceAddr).CurrentEpoch)

	h.completeNode(t, sliceAddr, git.WorkBranchName(h.runID, sliceAddr), shaW2, nil)
	require.Eventually(t, func() bool { return len(h.mergeCtrl.enqueuedSnapshots()) == 2 },
		5*time.Second, 2*time.Millisecond, "the reworked chain must re-enqueue into MergeActor")
	reworked := h.mergeCtrl.enqueuedSnapshots()[1]
	assert.Equal(t, uint64(2), reworked.SourceEpoch,
		"the re-published chain must be enqueued under the advanced SourceEpoch")
	assert.Equal(t, serializedParent, reworked.SourceNodeAddr)
	assert.Equal(t, git.WorkBranchName(h.runID, sliceAddr), reworked.CandidateBranch)
}
