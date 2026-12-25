package checkpoint_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCheckpointQCReprosSnapshotAndRestore(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	store, err := checkpoint.NewLocalNodeStateStore(checkpoint.LocalNodeStateStoreOptions{
		StatePath:    filepath.Join(tmp, "state.json"),
		InitialEpoch: 1,
	})
	require.NoError(t, err)
	fakeGit := newFakeGitAdapter(testSHA1)
	blobStore, err := blob.NewLocalStore(filepath.Join(tmp, "blobs"))
	require.NoError(t, err)

	workDir := filepath.Join(tmp, "ws-e1")
	artDir := filepath.Join(tmp, "art-e1")
	reproDir := filepath.Join(tmp, "qc-repros-e1")
	require.NoError(t, os.MkdirAll(workDir, 0o755))
	require.NoError(t, os.MkdirAll(artDir, 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(reproDir, "nested"), 0o755))

	require.NoError(t, os.WriteFile(filepath.Join(artDir, "summary.md"), []byte("work artifact"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(reproDir, "r1_bug_test.go"), []byte("package bug\nfunc TestBug() {}\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(reproDir, "nested", "helper.txt"), []byte("fixture"), 0o644))

	mgr1, err := checkpoint.NewManager(checkpoint.ManagerConfig{
		RunID:       "run-176",
		NodeAddr:    "worker.impl",
		RepoURL:     "file:///repo.git",
		StateStore:  store,
		GitAdapter:  fakeGit,
		BlobStore:   blobStore,
		QCReprosDir: reproDir,
	})
	require.NoError(t, err)

	fakeGit.commitSHA = testSHA2
	fakeGit.commitCommitted = true
	rec, err := mgr1.SaveCheckpoint(ctx, 1, workDir, artDir, nil, session.DiaryInput{
		Completed: []string{"round 1 work"},
		NextSteps: []string{"fix QC-001"},
	})
	require.NoError(t, err)
	require.NotNil(t, rec.ArtifactsSnapshot)
	require.NotNil(t, rec.QCReprosSnapshot)
	assert.NotEqual(t, rec.ArtifactsSnapshot.Key, rec.QCReprosSnapshot.Key)
	assert.Contains(t, rec.QCReprosSnapshot.Key, "qc-repros.zip")

	// Recover into a completely fresh epoch/workdir.
	require.NoError(t, store.AdvanceEpoch(2))
	freshWork := filepath.Join(tmp, "ws-e2")
	freshArt := filepath.Join(tmp, "art-e2")
	freshRepro := filepath.Join(tmp, "qc-repros-e2")
	require.NoError(t, os.MkdirAll(freshWork, 0o755))
	require.NoError(t, os.MkdirAll(freshArt, 0o755))
	require.NoError(t, os.MkdirAll(freshRepro, 0o755))

	mgr2, err := checkpoint.NewManager(checkpoint.ManagerConfig{
		RunID:       "run-176",
		NodeAddr:    "worker.impl",
		RepoURL:     "file:///repo.git",
		StateStore:  store,
		GitAdapter:  fakeGit,
		BlobStore:   blobStore,
		QCReprosDir: freshRepro,
	})
	require.NoError(t, err)

	res, err := mgr2.RecoverLatestAligned(ctx, 2, freshWork, freshArt)
	require.NoError(t, err)
	require.NotNil(t, res.Record.QCReprosSnapshot)

	gotRepro, err := os.ReadFile(filepath.Join(freshRepro, "r1_bug_test.go"))
	require.NoError(t, err)
	assert.Equal(t, "package bug\nfunc TestBug() {}\n", string(gotRepro))

	gotNested, err := os.ReadFile(filepath.Join(freshRepro, "nested", "helper.txt"))
	require.NoError(t, err)
	assert.Equal(t, "fixture", string(gotNested))

	gotArt, err := os.ReadFile(filepath.Join(freshArt, "summary.md"))
	require.NoError(t, err)
	assert.Equal(t, "work artifact", string(gotArt))
}

func TestCheckpointLegacyWithoutQCReprosLoadsCleanly(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	store, err := checkpoint.NewLocalNodeStateStore(checkpoint.LocalNodeStateStoreOptions{
		StatePath:    filepath.Join(tmp, "legacy_state.json"),
		InitialEpoch: 1,
	})
	require.NoError(t, err)
	fakeGit := newFakeGitAdapter(testSHA1)
	blobStore, err := blob.NewLocalStore(filepath.Join(tmp, "blobs-legacy"))
	require.NoError(t, err)

	// Save a legacy checkpoint with no QCReprosDir configured (QCReprosSnapshot == nil).
	workDir := filepath.Join(tmp, "ws-e1")
	artDir := filepath.Join(tmp, "art-e1")
	require.NoError(t, os.MkdirAll(workDir, 0o755))
	require.NoError(t, os.MkdirAll(artDir, 0o755))

	legacyMgr, err := checkpoint.NewManager(checkpoint.ManagerConfig{
		RunID:      "run-legacy",
		NodeAddr:   "worker.impl",
		RepoURL:    "file:///repo.git",
		StateStore: store,
		GitAdapter: fakeGit,
		BlobStore:  blobStore,
	})
	require.NoError(t, err)
	rec, err := legacyMgr.SaveCheckpoint(ctx, 1, workDir, artDir, nil, session.DiaryInput{
		Completed: []string{"legacy work"},
		NextSteps: []string{"resume"},
	})
	require.NoError(t, err)
	assert.Nil(t, rec.QCReprosSnapshot)

	// Recover with new Manager that HAS QCReprosDir configured -> must succeed cleanly.
	require.NoError(t, store.AdvanceEpoch(2))
	freshRepro := filepath.Join(tmp, "qc-repros-e2")
	require.NoError(t, os.MkdirAll(freshRepro, 0o755))
	newMgr, err := checkpoint.NewManager(checkpoint.ManagerConfig{
		RunID:       "run-legacy",
		NodeAddr:    "worker.impl",
		RepoURL:     "file:///repo.git",
		StateStore:  store,
		GitAdapter:  fakeGit,
		BlobStore:   blobStore,
		QCReprosDir: freshRepro,
	})
	require.NoError(t, err)

	res, err := newMgr.RecoverLatestAligned(ctx, 2, filepath.Join(tmp, "ws-e2"), filepath.Join(tmp, "art-e2"))
	require.NoError(t, err)
	assert.Equal(t, uint64(1), res.Record.Seq)
	assert.Nil(t, res.Record.QCReprosSnapshot)
}

func TestCheckpointQCReprosCorruptedBlobFallsBackToOlderCheckpoint(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	store, err := checkpoint.NewLocalNodeStateStore(checkpoint.LocalNodeStateStoreOptions{
		StatePath:    filepath.Join(tmp, "fallback_state.json"),
		InitialEpoch: 1,
	})
	require.NoError(t, err)
	fakeGit := newFakeGitAdapter(testSHA1)
	blobStore, err := blob.NewLocalStore(filepath.Join(tmp, "blobs-fb"))
	require.NoError(t, err)

	workDir := filepath.Join(tmp, "ws")
	artDir := filepath.Join(tmp, "art")
	reproDir := filepath.Join(tmp, "repros")
	require.NoError(t, os.MkdirAll(workDir, 0o755))
	require.NoError(t, os.MkdirAll(artDir, 0o755))
	require.NoError(t, os.MkdirAll(reproDir, 0o755))

	mgr, err := checkpoint.NewManager(checkpoint.ManagerConfig{
		RunID:       "run-fb",
		NodeAddr:    "worker.impl",
		RepoURL:     "file:///repo.git",
		StateStore:  store,
		GitAdapter:  fakeGit,
		BlobStore:   blobStore,
		QCReprosDir: reproDir,
	})
	require.NoError(t, err)

	// Seq 1: valid repro v1.
	require.NoError(t, os.WriteFile(filepath.Join(reproDir, "repro_test.go"), []byte("v1"), 0o644))
	rec1, err := mgr.SaveCheckpoint(ctx, 1, workDir, artDir, nil, session.DiaryInput{
		Completed: []string{"seq1"},
		NextSteps: []string{"seq2"},
	})
	require.NoError(t, err)
	require.NotNil(t, rec1.QCReprosSnapshot)

	// Seq 2: valid repro v2, then delete Seq 2's qc-repros blob to simulate unaligned blob.
	require.NoError(t, os.WriteFile(filepath.Join(reproDir, "repro_test.go"), []byte("v2"), 0o644))
	fakeGit.commitSHA = testSHA2
	fakeGit.commitCommitted = true
	rec2, err := mgr.SaveCheckpoint(ctx, 1, workDir, artDir, nil, session.DiaryInput{
		Completed: []string{"seq2"},
		NextSteps: []string{"done"},
	})
	require.NoError(t, err)
	require.NotNil(t, rec2.QCReprosSnapshot)
	require.NoError(t, blobStore.Delete(ctx, rec2.QCReprosSnapshot.Key))

	// Recovery must fall back to Seq 1 and restore v1 cleanly.
	require.NoError(t, store.AdvanceEpoch(2))
	freshRepro := filepath.Join(tmp, "repros-e2")
	require.NoError(t, os.MkdirAll(freshRepro, 0o755))
	mgr2, err := checkpoint.NewManager(checkpoint.ManagerConfig{
		RunID:       "run-fb",
		NodeAddr:    "worker.impl",
		RepoURL:     "file:///repo.git",
		StateStore:  store,
		GitAdapter:  fakeGit,
		BlobStore:   blobStore,
		QCReprosDir: freshRepro,
	})
	require.NoError(t, err)

	res, err := mgr2.RecoverLatestAligned(ctx, 2, filepath.Join(tmp, "ws-e2"), filepath.Join(tmp, "art-e2"))
	require.NoError(t, err)
	assert.Equal(t, uint64(1), res.Record.Seq)
	got, err := os.ReadFile(filepath.Join(freshRepro, "repro_test.go"))
	require.NoError(t, err)
	assert.Equal(t, "v1", string(got))

	// Ensure blob.ErrNotFound / ErrDigestMismatch sentinel is still used for non-fallback sanity.
	_ = blob.ErrNotFound
}
