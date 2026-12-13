package merge_test

import (
	"context"
	"testing"

	"github.com/lonegunmanb/sofa/internal/actor/merge"
	"github.com/lonegunmanb/sofa/internal/git"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMergeActor_PropagatesCandidateCommitSHA proves the control-plane-approved commit travels from
// EnqueueCandidate onto the persisted ticket and into the dispatched RunMergeCandidateRequest, so
// the worker-side integration can verify the fetched ref against it.
func TestMergeActor_PropagatesCandidateCommitSHA(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const (
		runID      = "run-candidate-sha"
		mergeAddr  = "merge.int"
		repoURL    = "https://example.com/org/repo.git"
		sourceAddr = "worker.a"
	)
	actorID, err := merge.MergeActorID(repoURL, git.WorkBranchName(runID, mergeAddr))
	require.NoError(t, err)

	slots := newFakeSlotManager(2)
	disp := &fakeMergeWorkerDispatcher{}
	a, _ := newTestMergeActor(t, actorID, slots, disp, &fakeConfigResolver{}, &fakeRunMergeNotifier{}, &fakeReminderScheduler{})

	candidate := git.CandidateBranchName(runID, sourceAddr, 1)
	req := &merge.EnqueueCandidateReq{
		RunID:              runID,
		MergeNodeAddr:      mergeAddr,
		MergeEpoch:         1,
		SourceNodeAddr:     sourceAddr,
		SourceEpoch:        1,
		RepoURL:            repoURL,
		BasedSource:        "main",
		BaseSHA:            sha1,
		CandidateBranch:    candidate,
		CandidateCommitSHA: sha2,
		Sandbox:            sandboxspec.SandboxConfig{Runtime: "podman", Image: "alpine:latest", Network: "none"},
	}
	resp, err := a.EnqueueCandidate(ctx, req)
	require.NoError(t, err)
	require.True(t, resp.Accepted)
	assert.Equal(t, sha2, resp.Ticket.CandidateCommitSHA, "the approved SHA must be persisted on the ticket")

	started := disp.Started()
	require.Len(t, started, 1)
	assert.Equal(t, candidate, started[0].Req.CandidateBranch)
	assert.Equal(t, sha2, started[0].Req.CandidateCommitSHA,
		"the dispatched merge request must carry the approved SHA")

	// A malformed approved SHA must be rejected before any ticket is created or dispatched.
	bad := *req
	bad.SourceEpoch = 2
	bad.CandidateCommitSHA = "not-a-commit-sha"
	_, err = a.EnqueueCandidate(ctx, &bad)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid candidate_commit_sha")
	assert.Len(t, disp.Started(), 1, "a rejected request must never dispatch")
}
