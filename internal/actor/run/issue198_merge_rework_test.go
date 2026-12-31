package run_test

import (
	"fmt"
	"testing"

	"github.com/lonegunmanb/sofa/internal/actor/merge"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/stretchr/testify/require"
)

func TestIssue198_BaseSHALineagePreservedAcrossMergeRework(t *testing.T) {
	t.Parallel()
	f := newIssue194Fixture(t, true)
	f.complete(t, issue194A, shaW1)
	first := f.payload(t, issue194B, 1)
	require.Equal(t, shaW1, first.BaseSHA)
	require.Equal(t, git.WorkBranchName(f.h.runID, issue194A), first.BasedSource)
	f.complete(t, issue194B, shaW2)

	// The first rework reports the old root tip; the next reports a different tip.
	// Neither can replace B's declared base, the published output of A.
	second := f.rework(t, shaBase, false)
	require.Equal(t, first.BaseSHA, second.BaseSHA)
	require.Equal(t, first.BasedSource, second.BasedSource)
	reply, err := f.h.runActor.OnNodeEvent(f.h.ctx, &run.NodeEventNotification{
		RunID: f.h.runID, NodeAddr: issue194B, Epoch: second.Epoch, Status: run.StatusSucceeded, OccurredAt: f.h.clock.Now(),
		Outcome: &runner.NodeOutcome{Status: runner.StatusSucceeded, WorkBranch: git.WorkBranchName(f.h.runID, issue194B), CommitSHA: shaW3},
	})
	require.NoError(t, err)
	require.True(t, reply.Accepted, "%+v", reply)
	f.reconcile(t)

	notice := issue198SecondRework(t, f, second.Epoch)
	result, err := f.h.runActor.OnMergeCandidateResult(f.h.ctx, &notice)
	require.NoError(t, err)
	require.True(t, result.Accepted, "%+v", result)
	require.False(t, result.IgnoredStale)
	f.reconcile(t)
	third := f.payload(t, issue194B, 3)
	require.Equal(t, first.BaseSHA, third.BaseSHA)
	require.Equal(t, first.BasedSource, third.BasedSource)
	require.Equal(t, third.BaseSHA, f.node(t, issue194B)["base_sha"])
	require.Equal(t, third.BasedSource, f.node(t, issue194B)["based_source"])

	before := f.node(t, issue194B)
	submits := issue198SourceSubmitCount(t, f)
	replay, err := f.h.runActor.OnMergeCandidateResult(f.h.ctx, &notice)
	require.NoError(t, err)
	require.True(t, replay.IgnoredStale)
	f.reconcile(t)
	require.Equal(t, submits, issue198SourceSubmitCount(t, f))
	after := f.node(t, issue194B)
	for _, key := range []string{"current_epoch", "base_sha", "based_source"} {
		require.Contains(t, before, key)
		require.Equal(t, before[key], after[key], key)
	}
}

func issue198SourceSubmitCount(t *testing.T, f issue194Fixture) int {
	t.Helper()
	count := 0
	for _, spec := range f.tasks.snapshot() {
		payload, err := runner.DecodeSofaWorkerTaskPayload(spec.Payload)
		require.NoError(t, err)
		if payload.NodeAddr == issue194B {
			count++
		}
	}
	return count
}

func issue198SecondRework(t *testing.T, f issue194Fixture, epoch uint64) merge.MergeCandidateNotification {
	t.Helper()
	for _, req := range f.h.mergeCtrl.enqueuedSnapshots() {
		if req.MergeNodeAddr != issue194Merge || req.SourceNodeAddr != issue194B || req.SourceEpoch != epoch {
			continue
		}
		target, ok := f.node(t, issue194Merge)["target_branch"].(string)
		require.True(t, ok)
		require.Equal(t, shaW3, req.CandidateCommitSHA)
		return merge.MergeCandidateNotification{
			RunID: req.RunID, MergeNodeAddr: req.MergeNodeAddr, MergeEpoch: req.MergeEpoch,
			SourceNodeAddr: req.SourceNodeAddr, SourceEpoch: epoch, TargetBranch: target,
			RequestID: fmt.Sprintf("req-%s-e%d", req.SourceNodeAddr, epoch), OccurredAt: f.h.clock.Now(),
			Result: runner.MergeCandidateResult{
				Status: runner.MergeStatusReworkSource, TargetBranch: target, LatestTargetSHA: shaMerge,
				FailureReport: "candidate still needs rework",
			},
		}
	}
	t.Fatalf("merge did not enqueue %s at epoch %d", issue194B, epoch)
	return merge.MergeCandidateNotification{}
}
