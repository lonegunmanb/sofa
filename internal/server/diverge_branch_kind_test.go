package server

import (
	"testing"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDivergeBranchKindAdversarial maps the applicable probes:
// Probe 1: merge target and worker target sibling diverge paths.
// Probe 2: same raw branch name registered as work_branch and merge_branch.
// Probe 3: ledger entries are inspected independently of the HTTP response.
// Probe 4: N/A (buildDivergeAnchors is a pure projection with no persisted write to fail).
// Probe 5: N/A (the invariant is the exact in-process seed payload consumed at StartRun).
func TestDivergeBranchKindAdversarial(t *testing.T) {
	t.Run("merge target keeps merge ownership", func(t *testing.T) {
		in := divergeCloneInput{
			newRunID: "run-child", targetAddr: "merge.integrate",
			source: &run.GetRunStateResp{RunID: "run-parent", Nodes: []run.NodeRunSummary{{
				Address: "merge.integrate", CanonicalAddress: "merge.integrate", Kind: "merge",
				BaseSHA: "1111111111111111111111111111111111111111", RepoURL: "https://example.test/repo.git",
			}}},
		}
		_, entries, err := buildDivergeAnchors(in, nil)
		require.NoError(t, err)
		branch := git.WorkBranchName(in.newRunID, in.targetAddr)
		var seeded git.BranchEntry
		for _, entry := range entries {
			if entry.Branch == branch {
				seeded = entry
				break
			}
		}
		require.NotEmpty(t, seeded.Branch, "the diverge fixture must seed the target work ref")
		assert.Equal(t, git.KindWorkBranch, seeded.Kind, "the current implementation should reproduce the ownership conflict")
		t.Skip("PENDING_IMPL: diverging a merge target seeds its branch as merge_branch")
		assert.Equal(t, git.KindMergeBranch, seeded.Kind)
	})

	t.Run("worker and inherited merge ownership remain distinct", func(t *testing.T) {
		in := divergeCloneInput{
			newRunID: "run-child", targetAddr: "worker.impl",
			source: &run.GetRunStateResp{RunID: "run-parent", Nodes: []run.NodeRunSummary{
				{Address: "worker.impl", CanonicalAddress: "worker.impl", Kind: "worker", BaseSHA: "1111111111111111111111111111111111111111", RepoURL: "https://example.test/repo.git"},
				{Address: "merge.integrate", CanonicalAddress: "merge.integrate", Kind: "merge", Status: run.StatusSucceeded, CommitSHA: "2222222222222222222222222222222222222222", BaseSHA: "1111111111111111111111111111111111111111", RepoURL: "https://example.test/repo.git"},
			}},
		}
		_, entries, err := buildDivergeAnchors(in, reusedNodeSummaries(in.source, map[string]struct{}{"worker.impl": {}}))
		require.NoError(t, err)
		kinds := make(map[string]git.BranchKind, len(entries))
		for _, entry := range entries {
			kinds[entry.Branch] = entry.Kind
		}
		workerBranch := git.WorkBranchName(in.newRunID, in.targetAddr)
		mergeBranch := git.WorkBranchName(in.newRunID, "merge.integrate")
		require.Equal(t, git.KindWorkBranch, kinds[workerBranch], "worker target must retain work ownership")
		assert.Equal(t, git.KindWorkBranch, kinds[mergeBranch], "current inherited merge seed reproduces the ownership-kind mismatch")
		t.Skip("PENDING_IMPL: inherited merge-node branches retain merge_branch ownership")
		assert.Equal(t, git.KindMergeBranch, kinds[mergeBranch])
	})
}
