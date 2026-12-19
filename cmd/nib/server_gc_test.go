package main

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/blob"
)

func putServerGCBlob(t *testing.T, store blob.Store, key, content string) {
	t.Helper()
	_, err := store.Put(context.Background(), key, bytes.NewReader([]byte(content)), "")
	require.NoError(t, err)
}

type nonListingServerBlobStore struct {
	blob.Store
}

func TestStartServerBlobGC_RejectsUnsupportedPeriodicReclamationWithoutSweeping(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	raw, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	store := &recordingServerGCStore{Store: raw}
	putServerGCBlob(t, store, "g2-a1/runs/r1/artifacts/pinned.zip", "pinned")
	putServerGCBlob(t, store, "g2-a1/runs/r1/artifacts/orphan.zip", "orphan")
	putServerGCBlob(t, store, "g2-a1/runs/r1/checkpoints/live.zip", "checkpoint")
	putServerGCBlob(t, store, "runs/r1/artifacts/legacy-live.zip", "legacy")

	pins := artifact.NewMemoryPinStore()
	require.NoError(t, pins.Pin(ctx, artifact.Pin{
		Holder:   "nib.terminal:task-1",
		BlobKeys: []string{"g2-a1/runs/r1/artifacts/pinned.zip"},
	}))

	stop, err := startServerBlobGC(ctx, store, pins, serverConfig{
		blobGCInterval: 10 * time.Millisecond,
		blobGCPrefix:   "runs/",
	}, nil)
	require.ErrorContains(t, err, "unsupported")
	require.ErrorContains(t, err, "authoritative cross-process artifact retirement")
	assert.Nil(t, stop)
	assert.Empty(t, store.listedPrefixes())
	for _, key := range []string{
		"g2-a1/runs/r1/artifacts/pinned.zip",
		"g2-a1/runs/r1/artifacts/orphan.zip",
		"g2-a1/runs/r1/checkpoints/live.zip",
		"runs/r1/artifacts/legacy-live.zip",
	} {
		_, statErr := raw.Stat(ctx, key)
		assert.NoError(t, statErr, key)
	}
}

func TestStartServerBlobGC_DisabledAndStartupRejections(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	putServerGCBlob(t, store, "g2-a1/runs/r1/artifacts/orphan.zip", "orphan")

	stop, err := startServerBlobGC(ctx, store, artifact.NewMemoryPinStore(), serverConfig{
		blobGCInterval: 0,
		blobGCPrefix:   "runs/../",
	}, nil)
	require.NoError(t, err)
	_, statErr := store.Stat(ctx, "g2-a1/runs/r1/artifacts/orphan.zip")
	assert.NoError(t, statErr)
	stop()

	_, err = startServerBlobGC(ctx, nil, artifact.NewMemoryPinStore(), serverConfig{blobGCInterval: time.Second, blobGCPrefix: "runs/"}, nil)
	require.Error(t, err)

	_, err = startServerBlobGC(ctx, store, artifact.NewMemoryPinStore(), serverConfig{
		blobGCInterval: time.Second,
		blobGCPrefix:   "runs/../",
	}, nil)
	require.Error(t, err)

	_, err = startServerBlobGC(ctx, nonListingServerBlobStore{Store: store}, artifact.NewMemoryPinStore(), serverConfig{
		blobGCInterval: time.Second,
		blobGCPrefix:   "runs/",
	}, nil)
	require.ErrorContains(t, err, "does not support key listing")

	_, err = startServerBlobGC(ctx, store, artifact.NewMemoryPinStore(), serverConfig{
		blobGCInterval: time.Second,
		blobGCPrefix:   "runs/",
	}, nil)
	require.ErrorContains(t, err, "unsupported")
}

func TestServerBlobGCClassifier_HandlesAttemptAndBaseArtifacts(t *testing.T) {
	t.Parallel()
	pins := artifact.NewMemoryPinStore()
	protector := artifactBlobGCProtector(pins)
	require.NotNil(t, protector)
	assert.True(t, protector.IsProtected("g2-a1/runs/r1/artifacts/orphan.zip"))
	assert.True(t, protector.IsProtected("runs/r1/artifacts/base.zip"))
	assert.True(t, protector.IsProtected("g2-a1/runs/r1/checkpoints/live.zip"))
	assert.True(t, protector.IsProtected("runs/r1/plan/plan.sofaplan"))
	assert.True(t, isArtifactBlobKey("g2-a1/runs/r1/artifacts/attempt.zip"))
	assert.True(t, isArtifactBlobKey("runs/r1/artifacts/base.zip"))
}
