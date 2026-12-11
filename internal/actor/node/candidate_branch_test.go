package node_test

import (
	"context"
	"testing"

	"github.com/lonegunmanb/sofa/internal/actor/node"
	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestNodeActor_CandidateBranchExactOwnershipAndEpochFence proves the inline registration path
// accepts only this node's exact `sofa/candidate/<run>/<node>/e<epoch>` ref, registers it under the
// candidate kind, rejects another leaf/node, and still fences a stale epoch first.
func TestNodeActor_CandidateBranchExactOwnershipAndEpochFence(t *testing.T) {
	t.Parallel()
	const (
		runID    = "run-candidate-node"
		nodeAddr = "worker.candidate"
		repo     = "https://example.com/candidate.git"
	)
	rig := newTestRig(t, runID, nodeAddr)
	_, err := rig.actor.StartOrResume(context.Background(), baseStartReq(runID, nodeAddr))
	require.NoError(t, err)

	cp, err := node.NewRemoteNodeControlPlane(rig.stub, 1)
	require.NoError(t, err)

	candidate := git.CandidateBranchName(runID, nodeAddr, 1)
	require.NoError(t, cp.RegisterWorkBranch(context.Background(), 1, repo, candidate, sha1))
	require.Len(t, rig.runNotify.branches, 1)
	assert.Equal(t, candidate, rig.runNotify.branches[0].Branch)
	assert.Equal(t, git.KindCandidateBranch, rig.runNotify.branches[0].Kind,
		"a candidate ref must be registered under the candidate kind, not the shared work kind")

	// Another epoch's leaf can never be registered at the current epoch.
	err = cp.RegisterWorkBranch(context.Background(), 1, repo, git.CandidateBranchName(runID, nodeAddr, 2), sha1)
	require.ErrorIs(t, err, git.ErrBranchOwnershipConflict)

	// Another node's candidate ref is never owned by this node.
	err = cp.RegisterWorkBranch(context.Background(), 1, repo, git.CandidateBranchName(runID, "worker.other", 1), sha1)
	require.ErrorIs(t, err, git.ErrBranchOwnershipConflict)

	// A stale epoch is fenced before ownership is even compared.
	err = cp.RegisterWorkBranch(context.Background(), 2, repo, git.CandidateBranchName(runID, nodeAddr, 2), sha1)
	require.ErrorIs(t, err, checkpoint.ErrStaleEpoch)

	assert.Len(t, rig.runNotify.branches, 1, "only the exact owned registration may reach the Run notifier")
}
