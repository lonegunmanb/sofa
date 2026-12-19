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

func TestStartServerBlobGC_SweepsArtifactsAndStopsGracefully(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	putServerGCBlob(t, store, "runs/r1/artifacts/pinned.zip", "pinned")
	putServerGCBlob(t, store, "runs/r1/artifacts/orphan.zip", "orphan")
	putServerGCBlob(t, store, "runs/r1/plan/plan.sofaplan", "plan")

	pins := artifact.NewMemoryPinStore()
	require.NoError(t, pins.Pin(ctx, artifact.Pin{
		Holder: "sofa.run:r1", BlobKeys: []string{"runs/r1/artifacts/pinned.zip"},
	}))

	stop, err := startServerBlobGC(ctx, store, pins, serverConfig{
		blobGCInterval: 5 * time.Millisecond,
		blobGCPrefix:   "runs/",
	}, nil)
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		_, statErr := store.Stat(ctx, "runs/r1/artifacts/orphan.zip")
		return statErr != nil
	}, 2*time.Second, 5*time.Millisecond)
	_, err = store.Stat(ctx, "runs/r1/artifacts/pinned.zip")
	assert.NoError(t, err)
	_, err = store.Stat(ctx, "runs/r1/plan/plan.sofaplan")
	assert.NoError(t, err)

	stop()
	stop()
}

func TestStartServerBlobGC_DisabledAndInvalid(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	putServerGCBlob(t, store, "runs/r1/artifacts/orphan.zip", "orphan")

	stop, err := startServerBlobGC(ctx, store, artifact.NewMemoryPinStore(), serverConfig{blobGCInterval: 0}, nil)
	require.NoError(t, err)
	time.Sleep(20 * time.Millisecond)
	_, statErr := store.Stat(ctx, "runs/r1/artifacts/orphan.zip")
	assert.NoError(t, statErr)
	stop()

	_, err = startServerBlobGC(ctx, nil, artifact.NewMemoryPinStore(), serverConfig{blobGCInterval: time.Second}, nil)
	require.Error(t, err)
}
