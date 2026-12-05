//go:build integration

package run_test

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/node"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/artifact"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// initAnchorRepoIT mirrors initBareRepoForRunIT but also returns the seed worktree so a test can
// push a pinned commit plus the child-owned refs a diverged Run starts from.
func initAnchorRepoIT(t *testing.T) (bareDir, seedDir, baseSHA string) {
	t.Helper()
	root := t.TempDir()
	bareDir = filepath.Join(root, "remote.git")
	seedDir = filepath.Join(root, "seed")

	runGitCLI(t, root, "init", "--bare", bareDir)
	require.NoError(t, os.MkdirAll(seedDir, 0o755))
	runGitCLI(t, seedDir, "init")
	runGitCLI(t, seedDir, "config", "user.name", "seed")
	runGitCLI(t, seedDir, "config", "user.email", "seed@sofa.local")
	runGitCLI(t, seedDir, "config", "commit.gpgsign", "false")
	runGitCLI(t, seedDir, "config", "core.autocrlf", "false")

	require.NoError(t, os.WriteFile(filepath.Join(seedDir, "base.txt"), []byte("base\n"), 0o644))
	runGitCLI(t, seedDir, "add", "-A")
	runGitCLI(t, seedDir, "commit", "-m", "initial")
	runGitCLI(t, seedDir, "branch", "-M", "main")
	runGitCLI(t, seedDir, "push", bareDir, "HEAD:refs/heads/main")
	baseSHA = runGitCLI(t, seedDir, "rev-parse", "HEAD")
	return bareDir, seedDir, baseSHA
}

const anchorITPlan = `
source "project" {
  url    = "%s"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

worker "plan" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "Plan"
}

worker "impl" {
  upstream      = worker.plan
  model         = "gpt-5"
  system_prompt = "Implement"
}

merge "integrate" {
  upstream = source.project
  sources  = [worker.impl]
}
`

// TestRunActorRealGitPublishesDurableBaseAnchorOnFirstPin proves the three behaviours blueprint
// 075b §1 requires from the live RunActor: the base anchor is registered and pushed on the first
// pin, dispatch clones from that durable ref instead of the rewritable upstream ref, and a retry
// still works after the upstream branch is force-rewritten.
func TestRunActorRealGitPublishesDurableBaseAnchorOnFirstPin(t *testing.T) {
	bareDir, seedDir, baseSHA := initAnchorRepoIT(t)

	// The pinned base the diverged Run starts from, published on main and anchored under the child
	// Run's own refs (this is what `sofa diverge` records before the child starts).
	require.NoError(t, os.WriteFile(filepath.Join(seedDir, "pinned.txt"), []byte("pinned-bytes\n"), 0o644))
	runGitCLI(t, seedDir, "add", "-A")
	runGitCLI(t, seedDir, "commit", "-m", "pinned base")
	pinnedSHA := runGitCLI(t, seedDir, "rev-parse", "HEAD")
	require.NotEqual(t, baseSHA, pinnedSHA)

	childWorkRef := git.WorkBranchName("run-2", "worker.plan")
	childAnchorRef := git.BaseBranchName("run-2", "worker.plan")
	runGitCLI(t, seedDir, "push", bareDir, "HEAD:refs/heads/"+childWorkRef)
	runGitCLI(t, seedDir, "push", bareDir, "HEAD:refs/heads/"+childAnchorRef)

	h := newRunHarness(t, "run-2")
	adapter := git.NewCLIAdapter(git.CLIAdapterOptions{})
	h.rebindGitAdapter(t, adapter)

	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": strings.Replace(anchorITPlan, "%s", bareDir, 1),
	})
	_, err := h.runClient.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
		Lineage: &run.DivergeLineage{
			ParentRunID:      "run-1",
			DivergedFromNode: "worker.impl",
			BaseMode:         "work_head",
		},
		SeededNodes: map[string]run.SeededNodeSpec{
			"worker.plan": {
				Status:      node.StatusSucceeded,
				BasedSource: "main",
				BaseSHA:     baseSHA,
				RepoURL:     bareDir,
				WorkBranch:  childWorkRef,
				CommitSHA:   pinnedSHA,
				ReusedFrom:  &node.ReusedNodeOrigin{SourceRunID: "run-1", SourceEpoch: 1},
			},
		},
		SeededLedgerEntries: []git.BranchEntry{
			{RepoURL: bareDir, Branch: childWorkRef, BaseSHA: baseSHA, Kind: git.KindWorkBranch, OwnerNode: "worker.plan", Epoch: 1, Registered: true},
			{RepoURL: bareDir, Branch: childAnchorRef, BaseSHA: pinnedSHA, Kind: git.KindBaseBranch, OwnerNode: "worker.plan", Epoch: 1, Registered: true},
		},
		PinnedNodeBases: map[string]run.PinnedBaseSpec{
			"worker.impl": {RepoURL: bareDir, BasedSource: childAnchorRef, BaseSHA: pinnedSHA},
		},
	})
	require.NoError(t, err)

	implRec := h.nodeCtrl.snapshot(h.runID, "worker.impl")
	require.Equal(t, 1, implRec.startCalls, "the diverged node must dispatch on the first Reconcile")
	require.NotNil(t, implRec.lastReq)
	require.Equal(t, pinnedSHA, implRec.lastReq.BaseSHA)
	require.NotEqual(t, "main", implRec.lastReq.BasedSource,
		"dispatch must never clone from the rewritable upstream ref")

	// First pin: the RunActor registered the anchor in its own ledger and pushed it.
	implAnchorRef := git.BaseBranchName("run-2", "worker.impl")
	assert.Equal(t, implAnchorRef, implRec.lastReq.BaseAnchorRef,
		"the dispatch must carry the durable anchor ref")
	assert.Equal(t, pinnedSHA, itBareRevParse(t, bareDir, "refs/heads/"+implAnchorRef),
		"the RunActor must publish the base anchor when it first pins the baseline")

	wsDir := filepath.Join(t.TempDir(), "impl-ws")
	require.NoError(t, adapter.PrepareWorkspace(h.ctx, bareDir, implAnchorRef, pinnedSHA, wsDir, git.AuthConfig{}))
	body, err := os.ReadFile(filepath.Join(wsDir, "pinned.txt"))
	require.NoError(t, err)
	require.Equal(t, "pinned-bytes\n", string(body))

	// Rewrite the source: main and the child's work branch no longer serve the pinned commit.
	runGitCLI(t, seedDir, "checkout", "--orphan", "rewritten")
	require.NoError(t, os.WriteFile(filepath.Join(seedDir, "base.txt"), []byte("rewritten\n"), 0o644))
	runGitCLI(t, seedDir, "add", "-A")
	runGitCLI(t, seedDir, "commit", "-m", "rewritten")
	runGitCLI(t, seedDir, "push", "--force", bareDir, "HEAD:refs/heads/main")
	runGitCLI(t, seedDir, "push", bareDir, ":refs/heads/"+childWorkRef)
	runGitCLI(t, seedDir, "push", bareDir, ":refs/heads/"+childAnchorRef)

	_, contains, err := adapter.BranchContainsSHA(h.ctx, bareDir, "main", pinnedSHA, git.AuthConfig{})
	require.NoError(t, err)
	assert.False(t, contains, "the rewritten source must no longer serve the pinned commit")

	// Retry: the run reconciles again and a retry clone of the pinned baseline still works.
	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "retry_after_rewrite"})
	require.NoError(t, err, "a source rewrite must not break the Run's retry path")

	retryWS := filepath.Join(t.TempDir(), "impl-retry-ws")
	require.NoError(t, adapter.PrepareWorkspace(h.ctx, bareDir, implAnchorRef, pinnedSHA, retryWS, git.AuthConfig{}))
	body, err = os.ReadFile(filepath.Join(retryWS, "pinned.txt"))
	require.NoError(t, err)
	assert.Equal(t, "pinned-bytes\n", string(body),
		"the durable anchor must still serve the pinned commit after the rewrite")
}

// TestRunActorRealGitRejectsUnregisteredAnchorTarget proves the RunActor never asks the anchor
// boundary to publish a ref it has not registered, and that the boundary refuses a
// protected-but-managed-looking target.
func TestRunActorRealGitRejectsUnregisteredAnchorTarget(t *testing.T) {
	bareDir, seedDir, baseSHA := initAnchorRepoIT(t)

	// A source branch literally named with a managed prefix is still a protected source.
	protectedBranch := "sofa/work/run-1/example"
	require.NoError(t, os.WriteFile(filepath.Join(seedDir, "protected.txt"), []byte("protected\n"), 0o644))
	runGitCLI(t, seedDir, "add", "-A")
	runGitCLI(t, seedDir, "commit", "-m", "protected source")
	protectedSHA := runGitCLI(t, seedDir, "rev-parse", "HEAD")
	runGitCLI(t, seedDir, "push", bareDir, "HEAD:refs/heads/"+protectedBranch)

	ledger := git.NewLedger(git.SourceRef{URL: bareDir, Branch: protectedBranch})
	adapter := git.NewCLIAdapter(git.CLIAdapterOptions{Ledger: ledger})
	err := adapter.AnchorBranchAtCommit(context.Background(), bareDir, baseSHA, git.BaseBranchName("run-9", "worker.a"), "", git.AuthConfig{})
	require.Error(t, err, "an unregistered anchor target must be refused")
	require.ErrorIs(t, err, git.ErrUnregisteredBranch)

	// The ledger refuses to authorise the protected source ref at all, and the anchor boundary
	// keeps refusing it because the entry can never be registered.
	regErr := ledger.Register(bareDir, protectedBranch, protectedSHA, git.KindWorkBranch, "worker.b", 1)
	require.ErrorIs(t, regErr, git.ErrProtectedSourceBranch,
		"the ledger must refuse to authorise a protected source ref")
	err = adapter.AnchorBranchAtCommit(context.Background(), bareDir, protectedSHA, protectedBranch, "", git.AuthConfig{})
	require.Error(t, err, "writing the protected source branch must be refused")
	require.ErrorIs(t, err, git.ErrUnregisteredBranch)
	assert.Equal(t, protectedSHA, itBareRevParse(t, bareDir, "refs/heads/"+protectedBranch),
		"the protected source ref must be untouched")
}

// TestRunActorRealGitSeededDivergedRunSurvivesParentDeletion is the real-Git form of the
// self-containment proof. The fake-adapter variant can only show what the RunActor *told* the Git
// layer; this one proves it against a real bare remote and a real blob store: the child's refs are
// its own, the parent's completion really removes both its refs and its artifact objects, and the
// child still opens its pinned workspace and consumes its copied artifact afterwards.
func TestRunActorRealGitSeededDivergedRunSurvivesParentDeletion(t *testing.T) {
	bareDir, seedDir, baseSHA := initAnchorRepoIT(t)

	// C1 is the parent's pinned product: a non-root commit whose ancestry only the remote holds.
	require.NoError(t, os.WriteFile(filepath.Join(seedDir, "plan.txt"), []byte("pinned-plan\n"), 0o644))
	runGitCLI(t, seedDir, "add", "-A")
	runGitCLI(t, seedDir, "commit", "-m", "pinned plan")
	pinnedSHA := runGitCLI(t, seedDir, "rev-parse", "HEAD")
	require.NotEqual(t, baseSHA, pinnedSHA)

	parentWorkRef := git.WorkBranchName("run-1", "worker.plan")
	parentCkptRef := git.CheckpointBranchName("run-1", "worker.plan", 1)
	parentAnchorRef := git.BaseBranchName("run-1", "worker.plan")
	childWorkRef := git.WorkBranchName("run-2", "worker.plan")
	childAnchorRef := git.BaseBranchName("run-2", "worker.plan")
	// The parent's work/checkpoint refs and the child's pre-anchored refs: the parent's own base
	// anchor is deliberately left to the RunActor, which must publish it when it first pins.
	for _, ref := range []string{parentWorkRef, parentCkptRef, childWorkRef, childAnchorRef} {
		runGitCLI(t, seedDir, "push", bareDir, "HEAD:refs/heads/"+ref)
	}

	adapter := git.NewCLIAdapter(git.CLIAdapterOptions{})
	hParent := newRunHarness(t, "run-1")
	hParent.rebindGitAdapter(t, adapter)
	// One remote, one blob store: deleting the parent must really remove the objects the child
	// would otherwise be borrowing.
	hChild := newRunHarnessWithDeps(t, "run-2", &sharedRunDeps{
		blobStore:  hParent.blobStore,
		gitAdapter: hParent.gitAdapter,
	})
	hChild.rebindGitAdapter(t, adapter)
	require.Same(t, hParent.blobStore, hChild.blobStore, "both Runs must read the same blob store")

	const artifactBody = "parent-plan-bytes"
	parentArtifactKey := "runs/run-1/artifacts/art-plan-1"
	childArtifactKey := "runs/run-2/artifacts/art-plan-1"
	_, err := hParent.blobStore.Put(hParent.ctx, parentArtifactKey, strings.NewReader(artifactBody), "")
	require.NoError(t, err)
	_, err = hParent.blobStore.Put(hParent.ctx, childArtifactKey, strings.NewReader(artifactBody), "")
	require.NoError(t, err)

	// The parent Run pins its baseline and publishes its own base anchor.
	metaParent, _ := buildAndStoreSofaPlan(t, hParent.ctx, hParent.blobStore, hParent.runID, map[string]string{
		"main.sofa.hcl": strings.Replace(anchorITPlan, "%s", bareDir, 1),
	})
	_, err = hParent.runClient.StartRun(hParent.ctx, &run.StartRunReq{
		RunID:       hParent.runID,
		PlanBlobKey: metaParent.Key,
		PlanSHA256:  metaParent.SHA256,
	})
	require.NoError(t, err)
	for _, entry := range []git.BranchEntry{
		{RepoURL: bareDir, Branch: parentWorkRef, BaseSHA: baseSHA, Kind: git.KindWorkBranch, OwnerNode: "worker.plan", Epoch: 1, Registered: true},
		{RepoURL: bareDir, Branch: parentCkptRef, BaseSHA: baseSHA, Kind: git.KindCheckpointBranch, OwnerNode: "worker.plan", Epoch: 1, Registered: true},
	} {
		_, regErr := hParent.runActor.RegisterManagedBranch(hParent.ctx, &run.RegisterManagedBranchReq{
			RunID:    hParent.runID,
			NodeAddr: entry.OwnerNode,
			Epoch:    entry.Epoch,
			RepoURL:  entry.RepoURL,
			Branch:   entry.Branch,
			BaseSHA:  entry.BaseSHA,
			Kind:     entry.Kind,
		})
		require.NoError(t, regErr)
	}
	require.Equal(t, baseSHA, itBareRevParse(t, bareDir, "refs/heads/"+parentAnchorRef),
		"the parent Run must publish its own base anchor on the first pin")
	hParent.completeNode(t, "worker.plan", parentWorkRef, pinnedSHA, nil)

	// The child is seeded with the parent's outcome and pins its start node to the parent's commit.
	metaChild, _ := buildAndStoreSofaPlan(t, hChild.ctx, hChild.blobStore, hChild.runID, map[string]string{
		"main.sofa.hcl": strings.Replace(anchorITPlan, "%s", bareDir, 1),
	})
	_, err = hChild.runClient.StartRun(hChild.ctx, &run.StartRunReq{
		RunID:       hChild.runID,
		PlanBlobKey: metaChild.Key,
		PlanSHA256:  metaChild.SHA256,
		Lineage: &run.DivergeLineage{
			ParentRunID:      "run-1",
			DivergedFromNode: "worker.impl",
			BaseMode:         "work_head",
		},
		SeededNodes: map[string]run.SeededNodeSpec{
			"worker.plan": {
				Status:      node.StatusSucceeded,
				BasedSource: "main",
				BaseSHA:     baseSHA,
				RepoURL:     bareDir,
				WorkBranch:  childWorkRef,
				CommitSHA:   pinnedSHA,
				Artifacts: []artifact.PublishedArtifact{{
					ID:      "art-plan-1",
					Name:    "plan",
					Type:    "file",
					RelPath: "plan.json",
					BlobKey: childArtifactKey,
				}},
				ReusedFrom: &node.ReusedNodeOrigin{SourceRunID: "run-1", SourceEpoch: 1},
			},
		},
		SeededArtifacts: map[string]artifact.PublishedArtifact{
			"art-plan-1": {ID: "art-plan-1", Name: "plan", Type: "file", RelPath: "plan.json", BlobKey: childArtifactKey},
		},
		SeededLedgerEntries: []git.BranchEntry{
			{RepoURL: bareDir, Branch: childWorkRef, BaseSHA: baseSHA, Kind: git.KindWorkBranch, OwnerNode: "worker.plan", Epoch: 1, Registered: true},
			{RepoURL: bareDir, Branch: childAnchorRef, BaseSHA: pinnedSHA, Kind: git.KindBaseBranch, OwnerNode: "worker.plan", Epoch: 1, Registered: true},
		},
		PinnedNodeBases: map[string]run.PinnedBaseSpec{
			"worker.impl": {RepoURL: bareDir, BasedSource: childWorkRef, BaseSHA: pinnedSHA},
		},
	})
	require.NoError(t, err)

	implRec := hChild.nodeCtrl.snapshot(hChild.runID, "worker.impl")
	require.Equal(t, 1, implRec.startCalls, "the diverged start node must dispatch from its pinned base")
	require.NotNil(t, implRec.lastReq)
	require.Equal(t, pinnedSHA, implRec.lastReq.BaseSHA)
	implAnchorRef := git.BaseBranchName(hChild.runID, "worker.impl")
	assert.Equal(t, implAnchorRef, implRec.lastReq.BaseAnchorRef)
	assert.Equal(t, pinnedSHA, itBareRevParse(t, bareDir, "refs/heads/"+implAnchorRef),
		"the child must publish its own base anchor for the pinned baseline")

	// Delete the parent Run: its refs and its `runs/run-1/` objects must really go away.
	deleteResp, err := hParent.runActor.DeleteRun(hParent.ctx, &run.DeleteRunReq{})
	require.NoError(t, err)
	require.True(t, deleteResp.Deleted, deleteResp.ErrorMessage)

	for _, ref := range []string{parentWorkRef, parentAnchorRef, parentCkptRef} {
		head, _, berr := adapter.BranchContainsSHA(hChild.ctx, bareDir, ref, pinnedSHA, git.AuthConfig{})
		require.NoError(t, berr)
		assert.Empty(t, head, "the parent's ref %s must be gone from the shared remote", ref)
	}
	_, _, getErr := hChild.blobStore.Get(hChild.ctx, parentArtifactKey, "")
	require.Error(t, getErr, "DeleteRun must wipe the parent's artifact objects")

	// The child still opens its pinned workspace from its own anchor and consumes its own copy.
	implWS := filepath.Join(t.TempDir(), "impl-pinned-ws")
	require.NoError(t, adapter.PrepareWorkspace(hChild.ctx, bareDir, implAnchorRef, pinnedSHA, implWS, git.AuthConfig{}))
	planBody, err := os.ReadFile(filepath.Join(implWS, "plan.txt"))
	require.NoError(t, err)
	require.Equal(t, "pinned-plan\n", string(planBody),
		"the child's own anchor must still serve the parent's pinned commit after deletion")

	rc, _, err := hChild.blobStore.Get(hChild.ctx, childArtifactKey, "")
	require.NoError(t, err, "the child's own artifact copy must survive the parent deletion")
	artBody, err := io.ReadAll(rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())
	assert.Equal(t, artifactBody, string(artBody))

	// Only now does the child produce its own commit and finish on its own objects.
	implBranch := git.WorkBranchName("run-2", "worker.impl")
	require.NoError(t, os.WriteFile(filepath.Join(seedDir, "impl.txt"), []byte("impl\n"), 0o644))
	runGitCLI(t, seedDir, "add", "-A")
	runGitCLI(t, seedDir, "commit", "-m", "child impl")
	implSHA := runGitCLI(t, seedDir, "rev-parse", "HEAD")
	runGitCLI(t, seedDir, "push", bareDir, "HEAD:refs/heads/"+implBranch)

	hChild.completeNode(t, "worker.impl", implBranch, implSHA, nil)
	deliverMergeSuccess(t, hChild, "worker.impl", 1, implBranch, implSHA)
	st, err := hChild.runClient.GetRunState(hChild.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusSucceeded, st.Status,
		"the diverged run must finish on its own objects after the parent Run is deleted")
}

// holdAnchorAdapter freezes the publication of one anchor ref while delegating everything else to a
// real CLI adapter, so a test can stop the RunActor in the exact window between persisting a pending
// re-pin and pushing it. Only a leased publication (a re-pin) is held: the create-only first pin
// must reach the remote so the divergent move has a real prior tip to replace.
type holdAnchorAdapter struct {
	*git.CLIAdapter
	ref  string
	hold chan struct{}
}

func (h *holdAnchorAdapter) AnchorBranchAtCommit(ctx context.Context, repoURL, commitSHA, targetBranch, expectedOldSHA string, auth git.AuthConfig) error {
	if targetBranch == h.ref && expectedOldSHA != "" {
		<-h.hold
	}
	return h.CLIAdapter.AnchorBranchAtCommit(ctx, repoURL, commitSHA, targetBranch, expectedOldSHA, auth)
}

// anchorRepinITPlan chains a merge onto a worker's published output, so a rerun of the worker
// re-baselines the merge onto whatever commit that work branch now serves.
const anchorRepinITPlan = `
source "project" {
  url    = "%s"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

worker "plan" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "Plan"
}

worker "impl" {
  upstream      = worker.plan
  model         = "gpt-5"
  system_prompt = "Implement"
}

merge "integrate" {
  upstream = worker.plan
  sources  = [worker.impl]
}
`

// TestRunActorRealGitReplayedBaseAnchorRepinKeepsItsLease covers QC-015 against a real remote. The
// RunActor saves a divergent re-pin (the new SHA plus the authorised prior tip) before it calls Git,
// so an actor that stops in that window must replay the publication after a state reload. A replay
// that dropped the prior tip would issue a create-only push against an existing ref: real Git
// rejects it and the Run is marked FAILED instead of moving the anchor.
func TestRunActorRealGitReplayedBaseAnchorRepinKeepsItsLease(t *testing.T) {
	bareDir, seedDir, _ := initAnchorRepoIT(t)

	require.NoError(t, os.WriteFile(filepath.Join(seedDir, "pinned.txt"), []byte("pinned-bytes\n"), 0o644))
	runGitCLI(t, seedDir, "add", "-A")
	runGitCLI(t, seedDir, "commit", "-m", "pinned base")
	pinnedSHA := runGitCLI(t, seedDir, "rev-parse", "HEAD")

	childWorkRef := git.WorkBranchName("run-2", "worker.plan")
	mergeAnchorRef := git.BaseBranchName("run-2", "merge.integrate")
	runGitCLI(t, seedDir, "push", bareDir, "HEAD:refs/heads/"+childWorkRef)

	h := newRunHarness(t, "run-2")
	hold := make(chan struct{})
	released := false
	release := func() {
		if !released {
			released = true
			close(hold)
		}
	}
	h.rebindGitAdapter(t, &holdAnchorAdapter{
		CLIAdapter: git.NewCLIAdapter(git.CLIAdapterOptions{}),
		ref:        mergeAnchorRef,
		hold:       hold,
	})

	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": strings.Replace(anchorRepinITPlan, "%s", bareDir, 1),
	})
	_, err := h.runClient.StartRun(h.ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
		Lineage: &run.DivergeLineage{
			ParentRunID:      "run-1",
			DivergedFromNode: "merge.integrate",
			BaseMode:         "work_head",
		},
		SeededNodes: map[string]run.SeededNodeSpec{
			"worker.plan": {
				Status:      node.StatusSucceeded,
				BasedSource: "main",
				BaseSHA:     pinnedSHA,
				RepoURL:     bareDir,
				WorkBranch:  childWorkRef,
				CommitSHA:   pinnedSHA,
				ReusedFrom:  &node.ReusedNodeOrigin{SourceRunID: "run-1", SourceEpoch: 1},
			},
		},
		SeededLedgerEntries: []git.BranchEntry{
			{RepoURL: bareDir, Branch: childWorkRef, BaseSHA: pinnedSHA, Kind: git.KindWorkBranch, OwnerNode: "worker.plan", Epoch: 1, Registered: true},
		},
		PinnedNodeBases: map[string]run.PinnedBaseSpec{
			"merge.integrate": {RepoURL: bareDir, BasedSource: childWorkRef, BaseSHA: pinnedSHA},
		},
	})
	require.NoError(t, err)

	require.Equal(t, pinnedSHA, itBareRevParse(t, bareDir, "refs/heads/"+mergeAnchorRef),
		"the first pin must publish the pinned merge anchor")

	// The upstream work branch is force-rewritten to an unrelated history, so the merge's next
	// re-baseline is a non-fast-forward move of its anchor.
	runGitCLI(t, seedDir, "checkout", "--orphan", "divergent")
	require.NoError(t, os.WriteFile(filepath.Join(seedDir, "divergent.txt"), []byte("divergent-bytes\n"), 0o644))
	runGitCLI(t, seedDir, "add", "-A")
	runGitCLI(t, seedDir, "commit", "-m", "divergent output")
	divergentSHA := runGitCLI(t, seedDir, "rev-parse", "HEAD")
	require.NotEqual(t, pinnedSHA, divergentSHA)
	runGitCLI(t, seedDir, "push", "--force", bareDir, "HEAD:refs/heads/"+childWorkRef)

	// Rerunning the upstream worker cascades a re-baseline into the pinned merge once that worker
	// publishes its new commit, so the merge's base becomes a divergent commit and its anchor has to
	// move. The re-pin publication is held, which leaves the persisted state exactly in the
	// post-crash window: the new SHA plus the lease, with the remote still on the old tip.
	actor := h.runActor
	rerunDone := make(chan struct{})
	go func() {
		defer close(rerunDone)
		if _, rerr := actor.RerunNode(h.ctx, &run.RerunNodeReq{
			NodeAddr: "worker.plan",
			Reason:   "test re-pin crash window",
		}); rerr != nil {
			return
		}
		epoch := h.nodeCtrl.snapshot(h.runID, "worker.plan").epoch
		h.nodeCtrl.mu.Lock()
		h.nodeCtrl.getOrInit(h.runID, "worker.plan").status = node.StatusSucceeded
		h.nodeCtrl.mu.Unlock()
		_, _ = actor.OnNodeEvent(h.ctx, &node.NodeEventNotification{
			RunID:    h.runID,
			NodeAddr: "worker.plan",
			Epoch:    epoch,
			Status:   node.StatusSucceeded,
			Outcome: &runner.NodeOutcome{
				Status:     runner.StatusSucceeded,
				WorkBranch: childWorkRef,
				CommitSHA:  divergentSHA,
				ResultJSON: []byte(`{"plan":"divergent"}`),
			},
			OccurredAt: time.Now().UTC(),
		})
	}()
	t.Cleanup(func() {
		release()
		<-rerunDone
	})

	require.Eventually(t, func() bool {
		rec := persistedNodeRecord(t, loadPersistedRunStateMap(t, h.runSM), "merge.integrate")
		return rec["base_anchor_sha"] == divergentSHA && rec["base_anchor_expected_old_sha"] == pinnedSHA
	}, 20*time.Second, 10*time.Millisecond,
		"the pending divergent re-pin must be persisted with the authorised prior tip")
	require.Equal(t, pinnedSHA, itBareRevParse(t, bareDir, "refs/heads/"+mergeAnchorRef),
		"the remote must still carry the old tip while the publication is pending")

	// Restart: a fresh adapter over the same remote and the same state store replays the push.
	h.rebindGitAdapter(t, git.NewCLIAdapter(git.CLIAdapterOptions{}))
	replayResp, err := h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "restart-replay"})
	require.NoError(t, err)
	require.Empty(t, replayResp.ErrorMessage, "the replay must reuse the persisted lease")

	require.Equal(t, divergentSHA, itBareRevParse(t, bareDir, "refs/heads/"+mergeAnchorRef),
		"the replayed publication must move the anchor to the new base")

	rec := persistedNodeRecord(t, loadPersistedRunStateMap(t, h.runSM), "merge.integrate")
	assert.NotContains(t, rec, "base_anchor_expected_old_sha",
		"the lease must be consumed once the replayed push is confirmed")

	wsDir := filepath.Join(t.TempDir(), "repin-ws")
	require.NoError(t, git.NewCLIAdapter(git.CLIAdapterOptions{}).PrepareWorkspace(
		h.ctx, bareDir, mergeAnchorRef, divergentSHA, wsDir, git.AuthConfig{}))
	body, readErr := os.ReadFile(filepath.Join(wsDir, "divergent.txt"))
	require.NoError(t, readErr)
	require.Equal(t, "divergent-bytes\n", string(body),
		"the next workspace must open at the replayed anchor tip")
}
