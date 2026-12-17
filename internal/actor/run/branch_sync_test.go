package run_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/actor/run/sofahooks"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/legacy/node"
	"github.com/lonegunmanb/sofa/nib/blob"
)

// branchReportingNodeController is the fakeNodeController of the shared harness plus the branch
// snapshot a real NodeActor now returns on PauseNode / GetNodeState (slice 108b).
type branchReportingNodeController struct {
	*fakeNodeController
	branches map[string][]node.RefEntry
}

func newBranchReportingNodeController(base *fakeNodeController) *branchReportingNodeController {
	return &branchReportingNodeController{fakeNodeController: base, branches: map[string][]node.RefEntry{}}
}

func (c *branchReportingNodeController) report(canonAddr string, entries ...node.RefEntry) {
	c.branches[canonAddr] = entries
}

func (c *branchReportingNodeController) PauseNode(ctx context.Context, runID, canonicalNodeAddr string, req *node.PauseNodeReq) (*node.PauseNodeResp, error) {
	resp, err := c.fakeNodeController.PauseNode(ctx, runID, canonicalNodeAddr, req)
	if err != nil || resp == nil {
		return resp, err
	}
	resp.RegisteredBranches = append([]node.RefEntry(nil), c.branches[canonicalNodeAddr]...)
	return resp, nil
}

func (c *branchReportingNodeController) GetNodeState(ctx context.Context, runID, canonicalNodeAddr string) (*node.GetNodeStateResp, error) {
	resp, err := c.fakeNodeController.GetNodeState(ctx, runID, canonicalNodeAddr)
	if err != nil || resp == nil {
		return resp, err
	}
	resp.RegisteredBranches = append([]node.RefEntry(nil), c.branches[canonicalNodeAddr]...)
	return resp, nil
}

// withNodeController rebuilds the harness' RunActor against the given node controller, keeping the
// persisted state manager so the run survives the swap (the same technique useDaprRelayMode uses).
func (h *runHarness) withNodeController(t *testing.T, ctrl run.NodeController) *run.RunActor {
	t.Helper()
	fresh := run.NewRunActor(withCompatNibClient(run.RunOptions{
		Hooks:             sofahooks.SofaRunHooks{},
		BlobStore:         h.blobStore,
		BundleCacheRoot:   filepath.Join(t.TempDir(), "branches-bundles"),
		NodeController:    ctrl,
		MergeController:   h.mergeCtrl,
		OperatorIndex:     &operatorAdapter{op: h.opActor},
		ConfigManager:     h.cfgMgr,
		EventPublisher:    h.events,
		ReminderScheduler: h.remSched,
		GitAdapter:        h.gitAdapter,
		ProcessLister:     h.procLister,
		ActionDispatcher:  h.actionDisp,
		Clock:             h.clock.Now,
	}))
	fresh.SetID(h.runID)
	fresh.SetStateManager(h.runSM)
	h.runActor = fresh
	h.runClient = run.NewDirectRunClient(fresh)
	return fresh
}

const branchSyncPlan = `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "W1"
}

worker "w2" {
  upstream      = worker.w1
  model         = "gpt-5"
  system_prompt = "W2"
}
`

// TestRunActor_RecoveredEpochCheckpointWithDifferentBaseSHAMergesCleanly proves the ledger merge is
// monotonic across an interrupted epoch: the recovery epoch registers its checkpoint with a base
// commit that differs from the interrupted epoch's base, the node snapshot carries both, and no
// conflict is reported. An epoch that never wrote a checkpoint must never appear.
func TestRunActor_RecoveredEpochCheckpointWithDifferentBaseSHAMergesCleanly(t *testing.T) {
	t.Parallel()

	h := newRunHarness(t, "run-branch-merge-recover")
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{"main.sofa.hcl": branchSyncPlan})
	_, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{RunID: h.runID, PlanBlobKey: meta.Key, PlanSHA256: meta.SHA256})
	require.NoError(t, err)

	const (
		canon   = "worker.w1"
		repoURL = "https://github.com/example/sofa.git"
	)
	shaCkpt1 := shaW1
	ckpt1 := git.CheckpointBranchName(h.runID, canon, 1)
	ckpt2 := git.CheckpointBranchName(h.runID, canon, 2)
	ckpt3 := git.CheckpointBranchName(h.runID, canon, 3)

	// Epoch 1 pushes its checkpoint at the dispatch base commit.
	_, err = h.runActor.OnNodeEvent(h.ctx, &node.NodeEventNotification{
		RunID:    h.runID,
		NodeAddr: canon,
		Epoch:    1,
		Status:   node.StatusRunning,
		RegisteredBranches: []node.RefEntry{{
			RepoURL: repoURL, Branch: ckpt1, BaseSHA: shaBase,
			Kind: node.RefKindCheckpoint, OwnerNode: canon, Epoch: 1, Registered: true,
		}},
	})
	require.NoError(t, err)

	// The epoch is interrupted; recovery advances to epoch 2 and checkpoint.Manager.Recover
	// registers the recovered checkpoint against the recovered commit, not the dispatch base.
	regResp, err := h.runActor.RegisterManagedBranch(h.ctx, &run.RegisterManagedBranchReq{
		RunID: h.runID, NodeAddr: canon, Epoch: 2,
		RepoURL: repoURL, Branch: ckpt2, BaseSHA: shaCkpt1, Kind: git.KindCheckpointBranch,
	})
	require.NoError(t, err)
	require.True(t, regResp.OK, "recovered checkpoint registration must be accepted: %+v", regResp)

	// The very same registration replayed (RelayBus re-delivery) settles idempotently.
	replay, err := h.runActor.RegisterManagedBranch(h.ctx, &run.RegisterManagedBranchReq{
		RunID: h.runID, NodeAddr: canon, Epoch: 2,
		RepoURL: repoURL, Branch: ckpt2, BaseSHA: shaCkpt1, Kind: git.KindCheckpointBranch,
	})
	require.NoError(t, err)
	assert.True(t, replay.OK, "a byte-identical replay must be a no-op success, got %+v", replay)

	// The trailing node snapshot still carries epoch 1 (stale) plus the new epoch 2.
	_, err = h.runActor.OnNodeEvent(h.ctx, &node.NodeEventNotification{
		RunID:    h.runID,
		NodeAddr: canon,
		Epoch:    2,
		Status:   node.StatusRunning,
		RegisteredBranches: []node.RefEntry{
			{RepoURL: repoURL, Branch: ckpt1, BaseSHA: shaBase, Kind: node.RefKindCheckpoint, OwnerNode: canon, Epoch: 1, Registered: true},
			{RepoURL: repoURL, Branch: ckpt2, BaseSHA: shaCkpt1, Kind: node.RefKindCheckpoint, OwnerNode: canon, Epoch: 2, Registered: true},
		},
	})
	require.NoError(t, err)

	st, err := h.runClient.GetRunState(h.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	require.NotEmpty(t, st.Ledger.Entries)

	byBranch := make(map[string]git.BranchEntry, len(st.Ledger.Entries))
	for _, entry := range st.Ledger.Entries {
		byBranch[entry.Branch] = entry
	}
	require.Contains(t, byBranch, ckpt1, "the interrupted epoch checkpoint must stay in the ledger")
	assert.Equal(t, shaBase, byBranch[ckpt1].BaseSHA)
	require.Contains(t, byBranch, ckpt2, "the recovered epoch checkpoint must merge cleanly")
	assert.Equal(t, shaCkpt1, byBranch[ckpt2].BaseSHA)
	assert.NotEqual(t, byBranch[ckpt1].BaseSHA, byBranch[ckpt2].BaseSHA,
		"the recovery base differs from the dispatch base, which is the case that used to conflict")
	assert.NotContains(t, byBranch, ckpt3, "an epoch that never wrote a checkpoint must never appear")
}

// TestRunActor_DeleteRunCollectsUnsyncedBranchesFromRunningAndFailedNodes proves DeleteRun has no
// dead zone: registrations that never reached the Run ledger are collected from a RUNNING node via
// PauseNode and from a finished-but-unsynced node via GetNodeState before cleanup is planned.
func TestRunActor_DeleteRunCollectsUnsyncedBranchesFromRunningAndFailedNodes(t *testing.T) {
	t.Parallel()

	h := newRunHarness(t, "run-branch-delete-unsynced")
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{"main.sofa.hcl": branchSyncPlan})
	_, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{RunID: h.runID, PlanBlobKey: meta.Key, PlanSHA256: meta.SHA256})
	require.NoError(t, err)

	const repoURL = "https://github.com/example/sofa.git"
	ctrl := newBranchReportingNodeController(h.nodeCtrl)
	h.withNodeController(t, ctrl)

	// w1 is RUNNING at epoch 1; w2 already reported FAILED at epoch 1. Both registered their
	// checkpoint branch locally in the NodeActor, but the registration never reached this ledger.
	for _, ev := range []struct {
		addr   string
		status node.NodeStatus
	}{
		{"worker.w1", node.StatusRunning},
		{"worker.w2", node.StatusFailed},
	} {
		_, err := h.runActor.OnNodeEvent(h.ctx, &node.NodeEventNotification{
			RunID: h.runID, NodeAddr: ev.addr, Epoch: 1, Status: ev.status,
		})
		require.NoError(t, err)
	}

	ckpt1 := git.CheckpointBranchName(h.runID, "worker.w1", 1)
	ckpt2 := git.CheckpointBranchName(h.runID, "worker.w2", 1)
	ctrl.report("worker.w1", node.RefEntry{
		RepoURL: repoURL, Branch: ckpt1, BaseSHA: shaBase,
		Kind: node.RefKindCheckpoint, OwnerNode: "worker.w1", Epoch: 1, Registered: true,
	})
	ctrl.report("worker.w2", node.RefEntry{
		RepoURL: repoURL, Branch: ckpt2, BaseSHA: shaBase,
		Kind: node.RefKindCheckpoint, OwnerNode: "worker.w2", Epoch: 1, Registered: true,
	})

	// Neither branch is in the ledger yet, so a pre-pause PlanCleanup could not have seen them.
	before, err := h.runClient.GetRunState(h.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	for _, entry := range before.Ledger.Entries {
		assert.NotEqual(t, ckpt1, entry.Branch)
		assert.NotEqual(t, ckpt2, entry.Branch)
	}

	delResp, err := h.runClient.DeleteRun(h.ctx, &run.DeleteRunReq{})
	require.NoError(t, err)
	require.True(t, delResp.Deleted, "delete must succeed: %+v", delResp)

	deleted := make([]string, 0, len(h.gitAdapter.deleted()))
	for _, target := range h.gitAdapter.deleted() {
		deleted = append(deleted, target.Branch)
	}
	assert.Contains(t, deleted, ckpt1, "the RUNNING node's unsynced checkpoint must be collected through PauseNode")
	assert.Contains(t, deleted, ckpt2, "the FAILED node's unsynced checkpoint must be collected through GetNodeState")
	assert.NotContains(t, deleted, "main", "the protected source branch must never be deleted")

	_, statErr := h.blobStore.Stat(h.ctx, meta.Key)
	assert.ErrorIs(t, statErr, blob.ErrNotFound, "run blobs must be deleted")
}
