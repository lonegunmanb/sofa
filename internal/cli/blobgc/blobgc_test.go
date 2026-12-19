package blobgc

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

func putBlob(t *testing.T, store blob.Store, key, content string) {
	t.Helper()
	_, err := store.Put(context.Background(), key, bytes.NewReader([]byte(content)), "")
	require.NoError(t, err)
}

func TestStart_SweepsArtifactsAndStopsGracefully(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	putBlob(t, store, "runs/r1/artifacts/pinned.zip", "pinned")
	putBlob(t, store, "runs/r1/artifacts/orphan.zip", "orphan")
	putBlob(t, store, "runs/r1/plan/plan.sofaplan", "plan")

	pins := artifact.NewMemoryPinStore()
	require.NoError(t, pins.Pin(ctx, artifact.Pin{
		Holder: "sofa.run:r1", BlobKeys: []string{"runs/r1/artifacts/pinned.zip"},
	}))

	stop, err := Start(ctx, store, pins, Options{Interval: 5 * time.Millisecond, Prefix: "runs/"})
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

func TestStart_DisabledIntervalDoesNotSweep(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	putBlob(t, store, "runs/r1/artifacts/orphan.zip", "orphan")

	stop, err := Start(ctx, store, artifact.NewMemoryPinStore(), Options{Interval: 0, Prefix: "runs/"})
	require.NoError(t, err)
	stop()

	_, err = store.Stat(ctx, "runs/r1/artifacts/orphan.zip")
	assert.NoError(t, err)
}

func TestStart_RequiresStoreAndProtector(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)

	_, err = Start(ctx, nil, artifact.NewMemoryPinStore(), Options{Interval: time.Second, Prefix: "runs/"})
	require.Error(t, err)

	_, err = Start(ctx, store, nil, Options{Interval: time.Second, Prefix: "runs/"})
	require.Error(t, err)
}

func TestArtifactProtector_ProtectsNonArtifactKeys(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pins := artifact.NewMemoryPinStore()
	require.NoError(t, pins.Pin(ctx, artifact.Pin{
		Holder: "sofa.run:r1", BlobKeys: []string{"runs/r1/artifacts/pinned.zip"},
	}))

	protector := ArtifactProtector(pins)
	require.NotNil(t, protector)
	assert.False(t, protector.IsProtected("runs/r1/artifacts/orphan.zip"))
	assert.True(t, protector.IsProtected("runs/r1/artifacts/pinned.zip"))
	assert.True(t, protector.IsProtected("runs/r1/plan/plan.sofaplan"))
	assert.True(t, protector.IsProtected("runs/r1/checkpoints/0001.json"))
	assert.True(t, protector.IsProtected("runs/r1/foo/artifacts/nested.zip"))
	assert.True(t, protector.IsProtected("runs/artifacts/orphan.zip"))
	assert.True(t, protector.IsProtected("checkpoints/run-1/0001.json"))
	assert.Nil(t, ArtifactProtector(nil))
}
