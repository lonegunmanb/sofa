package run_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/merge"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/actor/run/sofahooks"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
)

const issue169AbsentSHA = "4444444444444444444444444444444444444444"

// awaitMergeEnqueues polls the fake merge controller until at least want candidates were enqueued.
// The after-chain host state is persisted before Reconcile enqueues the merge, so a state poll can
// observe Succeeded slightly before the enqueue lands.
func awaitMergeEnqueues(t *testing.T, h *runHarness, want int) []merge.EnqueueCandidateReq {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var enqueued []merge.EnqueueCandidateReq
	for time.Now().Before(deadline) {
		enqueued = h.mergeCtrl.enqueuedSnapshots()
		if len(enqueued) >= want {
			return enqueued
		}
		time.Sleep(2 * time.Millisecond)
	}
	return enqueued
}

// TestIssue169SerializedAfterChainToolOutputDoesNotDispatchUnverifiedPair covers QC-005:
// with publication enabled, a two-slice serialized_worker whose first slice's after tool merely
// echoes an absent remote ref/SHA must never dispatch the successor with that unverified pair.
// The last confirmed checkpoint pair stays authoritative and the successor receives it.
func TestIssue169SerializedAfterChainToolOutputDoesNotDispatchUnverifiedPair(t *testing.T) {
	t.Parallel()
	h := startAfterChainRunTuned(t, "run-issue169-ser-tool", `
action "tool" "report" {
  tool = go_tool.list.id
}

serialized_worker "impl" {
  upstream = source.project
  workers = [
    {
      name          = "slice-0"
      model         = "gpt-5"
      system_prompt = "Slice 0"
      prompt        = "Run 0"
      after         = [action.tool.report]
    },
    {
      name          = "slice-1"
      model         = "gpt-5"
      system_prompt = "Slice 1"
      prompt        = "Run 1"
    },
  ]
}
`, func(opts *run.RunOptions) {
		opts.PublicationFactory = sofahooks.NewPublicationControllerFactory(opts.GitAdapter)
	})

	slice0 := serializedAddr("slice-0")
	slice1 := serializedAddr("slice-1")
	workBranch := git.WorkBranchName(h.runID, slice0)

	h.actionDisp.queue(runner.ExecuteActionResponse{
		Accepted:      true,
		UpdatedBranch: "feature/local-absent",
		UpdatedSHA:    issue169AbsentSHA,
	})
	h.completeNode(t, slice0, workBranch, shaW1, nil)

	host := awaitAfterNode(t, h, slice0, run.StatusSucceeded)
	assert.Equal(t, workBranch, host.WorkBranch,
		"an unverified tool echo must not replace the confirmed checkpoint work branch")
	assert.Equal(t, shaW1, host.CommitSHA,
		"an unverified tool echo must not replace the confirmed checkpoint commit")
	require.Len(t, host.AfterSteps, 1)
	assert.Equal(t, "feature/local-absent", host.AfterSteps[0].UpdatedBranch,
		"the unverified tool output must still be recorded on its step")
	assert.Equal(t, issue169AbsentSHA, host.AfterSteps[0].UpdatedSHA)

	var successorReq *run.StartOrResumeReq
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		snap := h.nodeCtrl.snapshot(h.runID, slice1)
		if snap.lastReq != nil {
			successorReq = snap.lastReq
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	require.NotNil(t, successorReq, "slice-1 must be dispatched on the verified checkpoint baseline")
	assert.Equal(t, workBranch, successorReq.BasedSource,
		"the successor must start from the confirmed work branch, never the absent tool ref")
	assert.Equal(t, shaW1, successorReq.BaseSHA,
		"the successor must start from the confirmed checkpoint commit, never the absent tool SHA")
	assert.NotEqual(t, "feature/local-absent", successorReq.BasedSource)
	assert.NotEqual(t, issue169AbsentSHA, successorReq.BaseSHA)

	repoURL := "https://github.com/example/sofa.git"
	_, contains, err := h.gitAdapter.BranchContainsSHA(h.ctx, repoURL, workBranch, shaW1, git.AuthConfig{})
	require.NoError(t, err)
	assert.True(t, contains, "slice 0's verified checkpoint pair must exist on the remote before slice 1 dispatches")
	_, absentContains, err := h.gitAdapter.BranchContainsSHA(h.ctx, repoURL, "feature/local-absent", issue169AbsentSHA, git.AuthConfig{})
	require.NoError(t, err)
	assert.False(t, absentContains, "the tool-echoed ref must not exist on the remote")
}

// TestIssue169AfterChainPublicationStateClearedOnRerun covers QC-006: a rerun must not inherit
// the previous epoch's after-chain publication/pin state. Epoch 1's after tool reports a local-only
// branch/SHA; after rerun, epoch 2's after chain returns no Git pair and its own verified result
// must publish and merge.
func TestIssue169AfterChainPublicationStateClearedOnRerun(t *testing.T) {
	t.Parallel()
	h := startAfterChainRunTuned(t, "run-issue169-rerun-tool", `
action "tool" "report" {
  tool = go_tool.list.id
}

worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
  after         = [action.tool.report]
}

merge "integrate" {
  upstream = source.project
  sources  = [worker.w1]
}
`, func(opts *run.RunOptions) {
		opts.PublicationFactory = sofahooks.NewPublicationControllerFactory(opts.GitAdapter)
	})

	workBranch := git.WorkBranchName(h.runID, "worker.w1")
	h.actionDisp.queue(runner.ExecuteActionResponse{
		Accepted:      true,
		UpdatedBranch: "feature/local-absent",
		UpdatedSHA:    issue169AbsentSHA,
	})
	h.completeNode(t, "worker.w1", workBranch, shaW1, nil)

	host := awaitAfterNode(t, h, "worker.w1", run.StatusSucceeded)
	assert.Equal(t, workBranch, host.WorkBranch,
		"epoch 1 must keep the confirmed checkpoint pair authoritative")
	assert.Equal(t, shaW1, host.CommitSHA)
	enqueued := awaitMergeEnqueues(t, h, 1)
	require.Len(t, enqueued, 1)
	assert.Equal(t, shaW1, enqueued[0].CandidateCommitSHA,
		"epoch 1 must merge only the verified checkpoint pair")

	resp, err := h.runActor.RerunNode(h.ctx, &run.RerunNodeReq{NodeAddr: "worker.w1", Reason: "rework"})
	require.NoError(t, err)
	require.True(t, resp.Accepted, resp.ErrorMessage)

	var second run.NodeRunSummary
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		second = afterChainNode(t, h, "worker.w1")
		if second.CurrentEpoch == 2 && second.Status == run.StatusRunning {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	require.Equal(t, uint64(2), second.CurrentEpoch, "rerun must dispatch epoch 2")
	require.Equal(t, run.StatusRunning, second.Status)

	// Epoch 2's after chain returns no Git pair at all.
	h.actionDisp.queue(runner.ExecuteActionResponse{Accepted: true})
	h.completeNode(t, "worker.w1", workBranch, shaW2, nil)

	host2 := awaitAfterNode(t, h, "worker.w1", run.StatusSucceeded)
	assert.Equal(t, workBranch, host2.WorkBranch)
	assert.Equal(t, shaW2, host2.CommitSHA,
		"epoch 2 must publish its own verified result, not inherit epoch 1 state")
	require.Len(t, host2.AfterSteps, 1)
	assert.Empty(t, host2.AfterSteps[0].UpdatedBranch)
	assert.Empty(t, host2.AfterSteps[0].UpdatedSHA)

	enqueued = awaitMergeEnqueues(t, h, 2)
	require.Len(t, enqueued, 2,
		"epoch 2 must enqueue its own merge candidate after a clean rerun")
	assert.Equal(t, shaW2, enqueued[1].CandidateCommitSHA)
	assert.Equal(t, uint64(2), enqueued[1].SourceEpoch)
}
