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

func putBlobGCTest(t *testing.T, store blob.Store, key, content string) {
	t.Helper()
	_, err := store.Put(context.Background(), key, bytes.NewReader([]byte(content)), "")
	require.NoError(t, err)
}

func TestStartPeriodicBlobGC_SweepsArtifactsAndStopsGracefully(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	putBlobGCTest(t, store, "runs/r1/artifacts/pinned.zip", "pinned")
	putBlobGCTest(t, store, "runs/r1/artifacts/orphan.zip", "orphan")
	putBlobGCTest(t, store, "runs/r1/plan/plan.sofaplan", "plan")

	pins := artifact.NewMemoryPinStore()
	require.NoError(t, pins.Pin(ctx, artifact.Pin{
		Holder: "sofa.run:r1", BlobKeys: []string{"runs/r1/artifacts/pinned.zip"},
	}))

	stop, err := startPeriodicBlobGC(ctx, store, pins, blobGCOptions{
		Interval: 5 * time.Millisecond,
		Prefix:   "runs/",
	})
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

func TestStartPeriodicBlobGC_DisabledIntervalDoesNotSweep(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	putBlobGCTest(t, store, "runs/r1/artifacts/orphan.zip", "orphan")

	stop, err := startPeriodicBlobGC(ctx, store, artifact.NewMemoryPinStore(), blobGCOptions{
		Interval: 0,
		Prefix:   "runs/",
	})
	require.NoError(t, err)
	stop()

	_, err = store.Stat(ctx, "runs/r1/artifacts/orphan.zip")
	assert.NoError(t, err)
}

func TestStartPeriodicBlobGC_RequiresStoreAndProtector(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)

	_, err = startPeriodicBlobGC(ctx, nil, artifact.NewMemoryPinStore(), blobGCOptions{
		Interval: time.Second,
		Prefix:   "runs/",
	})
	require.Error(t, err)

	_, err = startPeriodicBlobGC(ctx, store, nil, blobGCOptions{
		Interval: time.Second,
		Prefix:   "runs/",
	})
	require.Error(t, err)
}

func TestArtifactBlobGCProtector_ProtectsNonArtifactKeys(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pins := artifact.NewMemoryPinStore()
	require.NoError(t, pins.Pin(ctx, artifact.Pin{
		Holder: "sofa.run:r1", BlobKeys: []string{"runs/r1/artifacts/pinned.zip"},
	}))

	protector := artifactBlobGCProtector(pins)
	require.NotNil(t, protector)
	assert.False(t, protector.IsProtected("runs/r1/artifacts/orphan.zip"))
	assert.True(t, protector.IsProtected("runs/r1/artifacts/pinned.zip"))
	assert.True(t, protector.IsProtected("runs/r1/plan/plan.sofaplan"))
	assert.True(t, protector.IsProtected("runs/r1/checkpoints/0001.json"))
	assert.True(t, protector.IsProtected("runs/r1/foo/artifacts/nested.zip"))
	assert.True(t, protector.IsProtected("runs/artifacts/orphan.zip"))
	assert.True(t, protector.IsProtected("checkpoints/run-1/0001.json"))
	assert.Nil(t, artifactBlobGCProtector(nil))
}
