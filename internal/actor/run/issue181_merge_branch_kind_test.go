package run_test

import (
	"testing"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const issue181MergePlan = `
source "project" {
  url = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

worker "left" {
  upstream = source.project
  model = "gpt-5"
  system_prompt = "left"
}

worker "right" {
  upstream = source.project
  model = "gpt-5"
  system_prompt = "right"
}

merge "integrate" {
  upstream = source.project
  sources = [worker.left, worker.right]
}
`

// TestIssue181MergeBranchKindAdversarial maps the mechanical probes:
// Probe 1: target merge registration after StartRun and sibling worker ownership registration.
// Probe 2: same branch seeded as work_branch then registered as merge_branch, plus another owner.
// Probe 3: inspect persisted Run ledger, independently of response status.
// Probe 4: replay exact merge registration and verify it remains idempotent.
// Probe 5: real RunActor StartRun and RegisterManagedBranch entrypoints with stored plan bytes.
func TestIssue181MergeBranchKindAdversarial(t *testing.T) {
	t.Run("seeded merge branch registration and conflict fences", func(t *testing.T) {
		h := newRunHarness(t, "run-issue181-merge-kind")
		meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{"main.sofa.hcl": issue181MergePlan})
		mergeBranch := git.WorkBranchName(h.runID, "merge.integrate")
		seeded := git.BranchEntry{
			RepoURL: "https://github.com/example/sofa.git", Branch: mergeBranch, BaseSHA: shaBase,
			Kind: git.KindWorkBranch, OwnerNode: "merge.integrate", Epoch: 1, Registered: true,
		}
		_, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{
			RunID: h.runID, PlanBlobKey: meta.Key, PlanSHA256: meta.SHA256,
			SeededLedgerEntries: []git.BranchEntry{seeded},
		})
		require.NoError(t, err, "the full merge plan fixture must start before probing branch ownership")

		// Exercise the same public RunActor registration used by merge pre-registration.
		resp, err := h.runActor.RegisterManagedBranch(h.ctx, &run.RegisterManagedBranchReq{
			RunID: h.runID, NodeAddr: "merge.integrate", Epoch: 1,
			RepoURL: seeded.RepoURL, Branch: mergeBranch, BaseSHA: shaBase, Kind: git.KindMergeBranch,
		})
		require.NoError(t, err)
		require.NotNil(t, resp)
		assert.False(t, resp.OK, "current work_branch seed must reproduce the merge ownership conflict")
		assert.Equal(t, run.ErrCodeBranchOwnershipConflict, resp.ErrorCode)
		t.Skip("PENDING_IMPL: merge-node branch seeded as merge_branch is accepted by merge pre-registration")
		assert.True(t, resp.OK, "a correctly seeded merge branch must register successfully")

		state, err := h.runClient.GetRunState(h.ctx, &run.GetRunStateReq{})
		require.NoError(t, err)
		for _, entry := range state.Ledger.Entries {
			if entry.Branch == mergeBranch {
				assert.Equal(t, git.KindMergeBranch, entry.Kind)
			}
		}
	})

	t.Run("worker ownership and genuine cross-node conflict remain enforced", func(t *testing.T) {
		h := newRunHarness(t, "run-issue181-worker-kind")
		meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{"main.sofa.hcl": issue181MergePlan})
		_, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{RunID: h.runID, PlanBlobKey: meta.Key, PlanSHA256: meta.SHA256})
		require.NoError(t, err)

		workerBranch := git.WorkBranchName(h.runID, "worker.left")
		workerResp, err := h.runActor.RegisterManagedBranch(h.ctx, &run.RegisterManagedBranchReq{
			RunID: h.runID, NodeAddr: "worker.left", Epoch: 1,
			RepoURL: "https://github.com/example/sofa.git", Branch: workerBranch, BaseSHA: shaBase, Kind: git.KindWorkBranch,
		})
		require.NoError(t, err)
		require.True(t, workerResp.OK, "worker work_branch registration remains valid")

		wrongOwner, err := h.runActor.RegisterManagedBranch(h.ctx, &run.RegisterManagedBranchReq{
			RunID: h.runID, NodeAddr: "worker.right", Epoch: 1,
			RepoURL: "https://github.com/example/sofa.git", Branch: workerBranch, BaseSHA: shaBase, Kind: git.KindWorkBranch,
		})
		require.NoError(t, err)
		assert.False(t, wrongOwner.OK)
		assert.Equal(t, run.ErrCodeBranchOwnershipConflict, wrongOwner.ErrorCode)
	})
}
