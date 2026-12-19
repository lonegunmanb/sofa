package git

import (
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/git/substrate"
	corespec "github.com/lonegunmanb/sofa/internal/spec"
	"github.com/stretchr/testify/require"
)

func TestCandidateBranchNameNamespacedAndDeterministic(t *testing.T) {
	runID := "run.1/prod"
	node := `worker.impl["alpha"]`

	got := CandidateBranchName(runID, node, 3)
	require.Equal(t, CandidateBranchName(runID, node, 3), got, "must be deterministic")
	require.True(t, strings.HasPrefix(got, "sofa/candidate/"), got)
	require.True(t, strings.HasSuffix(got, "/e3"), got)
	require.NoError(t, corespec.ValidateBranchName(got))

	work := WorkBranchName(runID, node)
	require.False(t, strings.HasPrefix(got, work+"/"),
		"candidate refs must never be children of the shared work ref (Git D/F lock)")
	require.NotEqual(t, work, got)

	// Epoch changes the leaf, not the node segment.
	other := CandidateBranchName(runID, node, 4)
	require.NotEqual(t, got, other)
	require.Equal(t, strings.TrimSuffix(got, "/e3"), strings.TrimSuffix(other, "/e4"))
}

func TestCandidateBranchIsManagedAndValidKind(t *testing.T) {
	require.Equal(t, BranchKind("candidate_branch"), KindCandidateBranch)
	require.True(t, gitx.IsValidBranchKind(KindCandidateBranch))

	ref := CandidateBranchName("run-1", "worker.a", 2)
	require.True(t, isManagedAnchorBranch(ref), "candidate refs must be within the anchor-managed namespace")
	require.True(t, IsCandidateBranch(ref))
	require.False(t, IsCandidateBranch(WorkBranchName("run-1", "worker.a")))
	require.False(t, IsCandidateBranch(CheckpointBranchName("run-1", "worker.a", 2)))
}

func TestVerifyCandidateSHARejectsMismatch(t *testing.T) {
	fetched := strings.Repeat("a", 40)
	require.NoError(t, verifyCandidateSHA(fetched, ""), "no approved SHA means unverified legacy integration")
	require.NoError(t, verifyCandidateSHA(fetched, fetched))
	require.Error(t, verifyCandidateSHA(fetched, strings.Repeat("b", 40)))
	require.Error(t, verifyCandidateSHA("", fetched))
	require.Error(t, verifyCandidateSHA(fetched, "not-a-sha"))
}
