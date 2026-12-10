package checkpoint_test

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/lonegunmanb/sofa/internal/artifact"
	"github.com/lonegunmanb/sofa/internal/blob"
	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/stretchr/testify/require"
)

// noHeadStore models a zero-credential presigned store seeded only with GET URLs: every HEAD/Stat
// fails closed, while Get works (and performs digest verification in the real store).
type noHeadStore struct {
	blob.Store
	getErrFor map[string]error
}

func (s *noHeadStore) Stat(context.Context, string) (blob.ObjectMeta, error) {
	return blob.ObjectMeta{}, blob.ErrPresignerUnavailable
}

func (s *noHeadStore) Get(ctx context.Context, key, expectedSHA256 string) (io.ReadCloser, blob.ObjectMeta, error) {
	if err := s.getErrFor[key]; err != nil {
		return nil, blob.ObjectMeta{}, err
	}
	return s.Store.Get(ctx, key, expectedSHA256)
}

func TestRecoverLatestAlignedUsesGetWhenNoHeadMinterExists(t *testing.T) {
	ctx := context.Background()
	repoURL := "https://github.com/acme/repo.git"
	const runID, nodeAddr = "run-no-head", "worker.impl"

	actual, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	store := &noHeadStore{Store: actual, getErrFor: map[string]error{}}
	artSvc := artifact.NewService(store, artifact.ServiceOptions{})
	ledger := git.NewLedger(git.SourceRef{URL: repoURL, Branch: "main"})
	stateStore, err := checkpoint.NewLocalNodeStateStore(checkpoint.LocalNodeStateStoreOptions{
		InitialEpoch: 1,
		Ledger:       ledger,
		OwnerNode:    nodeAddr,
	})
	require.NoError(t, err)
	fakeGit := newFakeGitAdapter(testSHA0)
	fakeGit.commitCommitted = true
	fakeGit.commitSHA = testSHA1
	mgr, err := checkpoint.NewManager(checkpoint.ManagerConfig{
		RunID:       runID,
		NodeAddr:    nodeAddr,
		RepoURL:     repoURL,
		StateStore:  stateStore,
		GitAdapter:  fakeGit,
		BlobStore:   store,
		ArtifactSvc: artSvc,
	})
	require.NoError(t, err)

	ws := filepath.Join(t.TempDir(), "ws")
	art := filepath.Join(t.TempDir(), "art")
	require.NoError(t, os.MkdirAll(ws, 0o755))
	require.NoError(t, os.MkdirAll(art, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(art, "spec.md"), []byte("previous artifact\n"), 0o644))

	rec, err := mgr.SaveCheckpoint(ctx, 1, ws, art, nil, sampleDiary("seq1"))
	require.NoError(t, err, "saving must not require a HEAD capability")
	require.NotNil(t, rec.ArtifactsSnapshot)

	require.NoError(t, stateStore.AdvanceEpoch(2))
	res, err := mgr.RecoverLatestAligned(ctx, 2, filepath.Join(t.TempDir(), "restore-ws"), filepath.Join(t.TempDir(), "restore-art"))
	require.NoError(t, err, "recovery must use a digest-verified GET stream when HEAD is unavailable")
	require.Equal(t, uint64(1), res.Record.Seq)

	// Missing remote object is still a fallback signal, not a hard failure.
	require.NoError(t, actual.Delete(ctx, rec.ArtifactsSnapshot.Key))
	require.NoError(t, stateStore.AdvanceEpoch(3))
	_, err = mgr.RecoverLatestAligned(ctx, 3, filepath.Join(t.TempDir(), "restore-ws2"), filepath.Join(t.TempDir(), "restore-art2"))
	require.ErrorIs(t, err, checkpoint.ErrNoAlignedCheckpoint)
}

func TestRecoverLatestAlignedTreatsUnauthorizedArtifactKeyAsHardError(t *testing.T) {
	ctx := context.Background()
	repoURL := "https://github.com/acme/repo.git"
	const runID, nodeAddr = "run-unauthorized", "worker.impl"

	actual, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	store := &noHeadStore{Store: actual, getErrFor: map[string]error{}}
	artSvc := artifact.NewService(store, artifact.ServiceOptions{})
	ledger := git.NewLedger(git.SourceRef{URL: repoURL, Branch: "main"})
	stateStore, err := checkpoint.NewLocalNodeStateStore(checkpoint.LocalNodeStateStoreOptions{
		InitialEpoch: 1,
		Ledger:       ledger,
		OwnerNode:    nodeAddr,
	})
	require.NoError(t, err)
	fakeGit := newFakeGitAdapter(testSHA0)
	fakeGit.commitCommitted = true
	fakeGit.commitSHA = testSHA1
	mgr, err := checkpoint.NewManager(checkpoint.ManagerConfig{
		RunID:       runID,
		NodeAddr:    nodeAddr,
		RepoURL:     repoURL,
		StateStore:  stateStore,
		GitAdapter:  fakeGit,
		BlobStore:   store,
		ArtifactSvc: artSvc,
	})
	require.NoError(t, err)

	ws := filepath.Join(t.TempDir(), "ws")
	art := filepath.Join(t.TempDir(), "art")
	require.NoError(t, os.MkdirAll(ws, 0o755))
	require.NoError(t, os.MkdirAll(art, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(art, "spec.md"), []byte("artifact\n"), 0o644))
	rec, err := mgr.SaveCheckpoint(ctx, 1, ws, art, nil, sampleDiary("seq1"))
	require.NoError(t, err)

	store.getErrFor[rec.ArtifactsSnapshot.Key] = blob.ErrPresignerUnavailable
	require.NoError(t, stateStore.AdvanceEpoch(2))
	_, err = mgr.RecoverLatestAligned(ctx, 2, filepath.Join(t.TempDir(), "restore-ws"), filepath.Join(t.TempDir(), "restore-art"))
	require.Error(t, err)
	require.ErrorIs(t, err, blob.ErrPresignerUnavailable,
		"an unauthorized artifact key is a capability bug, not a missing remote object")
}
