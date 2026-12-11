package checkpoint_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/lonegunmanb/sofa/internal/blob"
	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func seedBranchRecord(t *testing.T, store *checkpoint.LocalNodeStateStore, epoch uint64, branch, baseSHA, initialSHA, finalSHA string) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, store.RegisterCheckpointBranch(ctx, epoch, "https://example.com/repo.git", branch, baseSHA))
	seq, err := store.BeginCheckpoint(ctx, epoch, branch, initialSHA, sampleDiary("fence"))
	require.NoError(t, err)
	require.NoError(t, store.AppendFinalSHA(ctx, epoch, seq, finalSHA))
	require.NoError(t, store.CompleteCheckpoint(ctx, epoch, seq, finalSHA, nil))
}

func newRecoveryFenceManager(t *testing.T, epoch uint64, store checkpoint.NodeStateStore, fakeGit *fakeGitAdapter) *checkpoint.Manager {
	t.Helper()
	blobStore, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	mgr, err := checkpoint.NewManager(checkpoint.ManagerConfig{
		RunID:      "run-fence",
		NodeAddr:   "worker.impl",
		RepoURL:    "https://example.com/repo.git",
		StateStore: store,
		GitAdapter: fakeGit,
		BlobStore:  blobStore,
	})
	require.NoError(t, err)
	return mgr
}

func TestRecoverLatestAlignedSameEpochSkipsRegistrationAndFailsOnUnrecordedP2(t *testing.T) {
	ctx := context.Background()
	store, err := checkpoint.NewLocalNodeStateStore(checkpoint.LocalNodeStateStoreOptions{InitialEpoch: 1})
	require.NoError(t, err)
	spy := &spyStateStore{inner: store}
	branch := git.CheckpointBranchName("run-fence", "worker.impl", 1)
	const r1 = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const c1 = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	const p2 = "cccccccccccccccccccccccccccccccccccccccc"
	seedBranchRecord(t, store, 1, branch, r1, r1, c1)

	fakeGit := newFakeGitAdapter(c1)
	fakeGit.branchContains[branch] = map[string]bool{c1: true}
	fakeGit.branchTips[branch] = c1
	spy.mu.Lock()
	spy.registerCalls = 0
	spy.mu.Unlock()
	mgr := newRecoveryFenceManager(t, 1, spy, fakeGit)

	_, err = mgr.RecoverLatestAligned(ctx, 1, filepath.Join(t.TempDir(), "ws"), filepath.Join(t.TempDir(), "art"))
	require.NoError(t, err)
	spy.mu.Lock()
	assert.Equal(t, 0, spy.registerCalls, "same-epoch recovery must not re-register the checkpoint branch at C1")
	spy.mu.Unlock()
	require.Len(t, fakeGit.prepareCalls, 1)
	assert.Equal(t, branch, fakeGit.prepareCalls[0].fetchBranch)
	assert.Equal(t, c1, fakeGit.prepareCalls[0].pinSHA)

	// A crashed process that pushed an unrecorded P2 after C1 must fail before the workspace is prepared.
	fakeGit.branchTips[branch] = p2
	fakeGit.prepareCalls = nil
	_, err = mgr.RecoverLatestAligned(ctx, 1, filepath.Join(t.TempDir(), "ws2"), filepath.Join(t.TempDir(), "art2"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "tip")
	assert.Empty(t, fakeGit.prepareCalls, "a P2 tip must fail before launching/preparing the agent workspace")
}

func TestRecoverLatestAlignedCrossEpochProbesNewBranch(t *testing.T) {
	const c1 = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	const foreign = "dddddddddddddddddddddddddddddddddddddddd"
	newEpoch := uint64(2)
	oldBranch := git.CheckpointBranchName("run-fence", "worker.impl", 1)
	newBranch := git.CheckpointBranchName("run-fence", "worker.impl", newEpoch)

	t.Run("absent new branch is registered and initialized", func(t *testing.T) {
		ctx := context.Background()
		store, err := checkpoint.NewLocalNodeStateStore(checkpoint.LocalNodeStateStoreOptions{InitialEpoch: 1})
		require.NoError(t, err)
		seedBranchRecord(t, store, 1, oldBranch, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", c1)
		require.NoError(t, store.AdvanceEpoch(newEpoch))
		spy := &spyStateStore{inner: store}
		fakeGit := newFakeGitAdapter(c1)
		fakeGit.branchContains[oldBranch] = map[string]bool{c1: true}
		fakeGit.branchTips[oldBranch] = c1
		mgr := newRecoveryFenceManager(t, newEpoch, spy, fakeGit)
		_, err = mgr.RecoverLatestAligned(ctx, newEpoch, filepath.Join(t.TempDir(), "ws"), filepath.Join(t.TempDir(), "art"))
		require.NoError(t, err)
		spy.mu.Lock()
		assert.Equal(t, 1, spy.registerCalls)
		spy.mu.Unlock()
		require.Len(t, fakeGit.prepareCalls, 1)
		assert.Equal(t, oldBranch, fakeGit.prepareCalls[0].fetchBranch)
	})

	t.Run("idempotent new branch at C1 is accepted", func(t *testing.T) {
		ctx := context.Background()
		store, err := checkpoint.NewLocalNodeStateStore(checkpoint.LocalNodeStateStoreOptions{InitialEpoch: 1})
		require.NoError(t, err)
		seedBranchRecord(t, store, 1, oldBranch, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", c1)
		require.NoError(t, store.AdvanceEpoch(newEpoch))
		fakeGit := newFakeGitAdapter(c1)
		fakeGit.branchContains[oldBranch] = map[string]bool{c1: true}
		fakeGit.branchTips[oldBranch] = c1
		fakeGit.branchContains[newBranch] = map[string]bool{c1: true}
		fakeGit.branchTips[newBranch] = c1
		mgr := newRecoveryFenceManager(t, newEpoch, store, fakeGit)
		_, err = mgr.RecoverLatestAligned(ctx, newEpoch, filepath.Join(t.TempDir(), "ws"), filepath.Join(t.TempDir(), "art"))
		require.NoError(t, err)
	})

	t.Run("foreign new branch tip fails fast", func(t *testing.T) {
		ctx := context.Background()
		store, err := checkpoint.NewLocalNodeStateStore(checkpoint.LocalNodeStateStoreOptions{InitialEpoch: 1})
		require.NoError(t, err)
		seedBranchRecord(t, store, 1, oldBranch, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", c1)
		require.NoError(t, store.AdvanceEpoch(newEpoch))
		fakeGit := newFakeGitAdapter(c1)
		fakeGit.branchContains[oldBranch] = map[string]bool{c1: true}
		fakeGit.branchTips[oldBranch] = c1
		fakeGit.branchTips[newBranch] = foreign
		mgr := newRecoveryFenceManager(t, newEpoch, store, fakeGit)
		_, err = mgr.RecoverLatestAligned(ctx, newEpoch, filepath.Join(t.TempDir(), "ws"), filepath.Join(t.TempDir(), "art"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), newBranch)
		assert.Empty(t, fakeGit.prepareCalls)
	})
}
