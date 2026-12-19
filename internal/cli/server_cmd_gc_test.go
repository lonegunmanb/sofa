package cli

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

func putControlPlaneGCBlob(t *testing.T, store blob.Store, key, content string) {
	t.Helper()
	_, err := store.Put(context.Background(), key, bytes.NewReader([]byte(content)), "")
	require.NoError(t, err)
}

func TestStartControlPlaneBlobGC_RejectsUnsupportedPeriodicReclamationWithoutSweeping(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	raw, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	store := &recordingBlobGCStore{Store: raw}
	putControlPlaneGCBlob(t, store, "g2-a1/runs/r1/artifacts/pinned.zip", "pinned")
	putControlPlaneGCBlob(t, store, "g2-a1/runs/r1/artifacts/orphan.zip", "orphan")
	putControlPlaneGCBlob(t, store, "g2-a1/runs/r1/checkpoints/live.zip", "checkpoint")
	putControlPlaneGCBlob(t, store, "runs/r1/artifacts/legacy-live.zip", "legacy")

	pins := artifact.NewMemoryPinStore()
	require.NoError(t, pins.Pin(ctx, artifact.Pin{
		Holder:   "sofa.run:r1",
		BlobKeys: []string{"g2-a1/runs/r1/artifacts/pinned.zip"},
	}))

	stop, err := startControlPlaneBlobGC(ctx, store, pins, 10*time.Millisecond, "runs/", nil)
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

func TestStartControlPlaneBlobGC_DisabledAndStartupRejections(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	putControlPlaneGCBlob(t, store, "g2-a1/runs/r1/artifacts/orphan.zip", "orphan")

	stop, err := startControlPlaneBlobGC(ctx, store, artifact.NewMemoryPinStore(), 0, "runs/../", nil)
	require.NoError(t, err)
	_, statErr := store.Stat(ctx, "g2-a1/runs/r1/artifacts/orphan.zip")
	assert.NoError(t, statErr)
	stop()

	_, err = startControlPlaneBlobGC(ctx, nil, artifact.NewMemoryPinStore(), time.Second, "runs/", nil)
	require.Error(t, err)

	_, err = startControlPlaneBlobGC(ctx, store, artifact.NewMemoryPinStore(), time.Second, "runs/../", nil)
	require.Error(t, err)

	_, err = startControlPlaneBlobGC(ctx, nonListingBlobStore{Store: store}, artifact.NewMemoryPinStore(), time.Second, "runs/", nil)
	require.ErrorContains(t, err, "does not support key listing")

	_, err = startControlPlaneBlobGC(ctx, store, artifact.NewMemoryPinStore(), time.Second, "runs/", nil)
	require.ErrorContains(t, err, "unsupported")
}
