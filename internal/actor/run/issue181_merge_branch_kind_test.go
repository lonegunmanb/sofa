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

const issue181InheritedMergePlan = `
source "project" {
  url = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

worker "one" {
  upstream = source.project
  model = "gpt-5"
  system_prompt = "one"
}

merge "sub" {
  upstream = source.project
  sources = [worker.one]
}

merge "top" {
  upstream = source.project
  sources = [merge.sub]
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
		startResp, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{
			RunID: h.runID, PlanBlobKey: meta.Key, PlanSHA256: meta.SHA256,
			SeededLedgerEntries: []git.BranchEntry{seeded},
		})
		require.NoError(t, err, "the full merge plan fixture must start before probing branch ownership")
		require.NotNil(t, startResp)
		require.True(t, startResp.Accepted, startResp.ErrorMessage)

		stateBefore, err := h.runClient.GetRunState(h.ctx, &run.GetRunStateReq{})
		require.NoError(t, err)
		var seededEntry *git.BranchEntry
		for i := range stateBefore.Ledger.Entries {
			if stateBefore.Ledger.Entries[i].Branch == mergeBranch {
				seededEntry = &stateBefore.Ledger.Entries[i]
				break
			}
		}
		require.NotNil(t, seededEntry, "the seeded merge branch must exist in the ledger before registration")
		assert.Equal(t, git.KindMergeBranch, seededEntry.Kind)
		assert.Equal(t, "merge.integrate", seededEntry.OwnerNode)
		assert.Equal(t, shaBase, seededEntry.BaseSHA)
		assert.Equal(t, uint64(1), seededEntry.Epoch)
		assert.True(t, seededEntry.Registered)

		// Exercise the same public RunActor registration used by merge pre-registration.
		for attempt := 0; attempt < 2; attempt++ {
			resp, err := h.runActor.RegisterManagedBranch(h.ctx, &run.RegisterManagedBranchReq{
				RunID: h.runID, NodeAddr: "merge.integrate", Epoch: 1,
				RepoURL: seeded.RepoURL, Branch: mergeBranch, BaseSHA: shaBase, Kind: git.KindMergeBranch,
			})
			require.NoError(t, err)
			require.NotNil(t, resp)
			assert.True(t, resp.OK, "a correctly seeded merge branch must register successfully")
		}

		stateAfter, err := h.runClient.GetRunState(h.ctx, &run.GetRunStateReq{})
		require.NoError(t, err)
		assert.Equal(t, stateBefore.Ledger.Entries, stateAfter.Ledger.Entries,
			"replaying the exact merge registration must leave the ledger unchanged")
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

// TestIssue181InheritedMergeSeedDrivesDownstreamEnqueue verifies that a seeded inherited merge
// publishes its child-owned work ref and pinned commit into the downstream merge enqueue even
// after the parent's ref has already been deleted.
func TestIssue181InheritedMergeSeedDrivesDownstreamEnqueue(t *testing.T) {
	t.Parallel()
	h := newRunHarness(t, "run-issue181-inherited-merge")
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{"main.sofa.hcl": issue181InheritedMergePlan})

	parentMergeBranch := git.WorkBranchName("run-parent", "merge.sub")
	childMergeBranch := git.WorkBranchName(h.runID, "merge.sub")
	childWorkerBranch := git.WorkBranchName(h.runID, "worker.one")
	h.gitAdapter.setBranchSHA(divergeRepoURL, parentMergeBranch, shaW1)
	h.gitAdapter.setBranchSHA(divergeRepoURL, childMergeBranch, shaW1)
	h.gitAdapter.setBranchSHA(divergeRepoURL, childWorkerBranch, shaBase)
	require.NoError(t, h.gitAdapter.DeleteRemoteBranch(h.ctx, divergeRepoURL, parentMergeBranch, git.AuthConfig{}))
	_, parentStillPresent := h.gitAdapter.knownBranch(divergeRepoURL, parentMergeBranch)
	require.False(t, parentStillPresent, "fixture must remove the parent ref before the child reconciles")

	startResp, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{
		RunID: h.runID, PlanBlobKey: meta.Key, PlanSHA256: meta.SHA256,
		SeededNodes: map[string]run.SeededNodeSpec{
			"worker.one": {
				Status: run.StatusSucceeded, Kind: "worker", RepoURL: divergeRepoURL,
				BaseSHA: shaBase, WorkBranch: childWorkerBranch, CommitSHA: shaBase,
				ReusedFrom: &run.ReusedNodeOrigin{SourceRunID: "run-parent", SourceEpoch: 1},
			},
			"merge.sub": {
				Status: run.StatusSucceeded, Kind: "merge", RepoURL: divergeRepoURL,
				BaseSHA: shaBase, WorkBranch: childMergeBranch, CommitSHA: shaW1,
				ReusedFrom: &run.ReusedNodeOrigin{SourceRunID: "run-parent", SourceEpoch: 1},
			},
		},
		SeededLedgerEntries: []git.BranchEntry{
			{
				RepoURL: divergeRepoURL, Branch: childWorkerBranch, BaseSHA: shaBase,
				Kind: git.KindWorkBranch, OwnerNode: "worker.one", Epoch: 1, Registered: true,
			},
			{
				RepoURL: divergeRepoURL, Branch: childMergeBranch, BaseSHA: shaW1,
				Kind: git.KindMergeBranch, OwnerNode: "merge.sub", Epoch: 1, Registered: true,
			},
		},
		PinnedNodeBases: map[string]run.PinnedBaseSpec{
			"merge.top": {RepoURL: divergeRepoURL, BaseSHA: shaBase},
		},
	})
	require.NoError(t, err)
	require.NotNil(t, startResp)
	require.True(t, startResp.Accepted, startResp.ErrorMessage)

	enqueued := h.mergeCtrl.enqueuedSnapshots()
	require.Len(t, enqueued, 1, "merge.top must enqueue the inherited merge.sub candidate")
	req := enqueued[0]
	assert.Equal(t, "merge.top", req.MergeNodeAddr)
	assert.Equal(t, "merge.sub", req.SourceNodeAddr)
	assert.Equal(t, childMergeBranch, req.CandidateBranch,
		"merge.top must fetch the child-owned ref, not the deleted parent ref")
	assert.Equal(t, shaW1, req.CandidateCommitSHA, "the enqueue must pin the inherited commit SHA")
	assert.Equal(t, shaBase, req.BaseSHA, "the enqueue must keep merge.top's pinned base SHA")
	assert.NotEqual(t, parentMergeBranch, req.CandidateBranch)
}
