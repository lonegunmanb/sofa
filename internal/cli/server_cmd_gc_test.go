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

func TestStartControlPlaneBlobGC_SweepsArtifactsAndStopsGracefully(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	putControlPlaneGCBlob(t, store, "runs/r1/artifacts/pinned.zip", "pinned")
	putControlPlaneGCBlob(t, store, "runs/r1/artifacts/orphan.zip", "orphan")
	putControlPlaneGCBlob(t, store, "runs/r1/plan/plan.sofaplan", "plan")

	pins := artifact.NewMemoryPinStore()
	require.NoError(t, pins.Pin(ctx, artifact.Pin{
		Holder: "sofa.run:r1", BlobKeys: []string{"runs/r1/artifacts/pinned.zip"},
	}))

	stop, err := startControlPlaneBlobGC(ctx, store, pins, 5*time.Millisecond, "runs/", nil)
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

func TestStartControlPlaneBlobGC_DisabledAndInvalid(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	putControlPlaneGCBlob(t, store, "runs/r1/artifacts/orphan.zip", "orphan")

	stop, err := startControlPlaneBlobGC(ctx, store, artifact.NewMemoryPinStore(), 0, "runs/", nil)
	require.NoError(t, err)
	time.Sleep(20 * time.Millisecond)
	_, statErr := store.Stat(ctx, "runs/r1/artifacts/orphan.zip")
	assert.NoError(t, statErr)
	stop()

	_, err = startControlPlaneBlobGC(ctx, nil, artifact.NewMemoryPinStore(), time.Second, "runs/", nil)
	require.Error(t, err)
}
