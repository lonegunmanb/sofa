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

type nonListingBlobStore struct {
	blob.Store
}

func TestStartPeriodicBlobGC_DisabledIntervalDoesNotSweep(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	putBlobGCTest(t, store, "g2-a1/runs/r1/artifacts/orphan.zip", "orphan")

	stop, err := startPeriodicBlobGC(ctx, store, artifact.NewMemoryPinStore(), blobGCOptions{
		Interval: 0,
		Prefix:   "runs/",
	})
	require.NoError(t, err)
	stop()

	_, err = store.Stat(ctx, "g2-a1/runs/r1/artifacts/orphan.zip")
	assert.NoError(t, err)

	stop, err = startPeriodicBlobGC(ctx, nil, nil, blobGCOptions{
		Interval: -time.Second,
		Prefix:   "runs/../",
	})
	require.NoError(t, err)
	stop()
}

func TestStartPeriodicBlobGC_RequiresStoreProtectorValidPrefixAndListing(t *testing.T) {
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

	_, err = startPeriodicBlobGC(ctx, store, artifact.NewMemoryPinStore(), blobGCOptions{
		Interval: time.Second,
		Prefix:   "runs/../",
	})
	require.Error(t, err)

	_, err = startPeriodicBlobGC(ctx, nonListingBlobStore{Store: store}, artifact.NewMemoryPinStore(), blobGCOptions{
		Interval: time.Second,
		Prefix:   "runs/",
	})
	require.ErrorContains(t, err, "does not support key listing")

	_, err = startPeriodicBlobGC(ctx, store, artifact.NewMemoryPinStore(), blobGCOptions{
		Interval: time.Second,
		Prefix:   "runs/",
	})
	require.ErrorContains(t, err, "unsupported")
	require.ErrorContains(t, err, "authoritative cross-process artifact retirement")
}

func TestArtifactBlobGCProtector_ProtectsSharedBaseAndNonArtifactKeys(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pins := artifact.NewMemoryPinStore()
	require.NoError(t, pins.Pin(ctx, artifact.Pin{
		Holder:   "sofa.run:r1",
		BlobKeys: []string{"g2-a1/runs/r1/artifacts/pinned.zip"},
	}))

	protector := artifactBlobGCProtector(pins)
	require.NotNil(t, protector)
	assert.True(t, protector.IsProtected("g2-a1/runs/r1/artifacts/orphan.zip"))
	assert.True(t, protector.IsProtected("g2-a1/runs/r1/artifacts/pinned.zip"))
	assert.True(t, protector.IsProtected("runs/r1/artifacts/unpinned-legacy.zip"))
	assert.True(t, protector.IsProtected("runs/r1/plan/plan.sofaplan"))
	assert.True(t, protector.IsProtected("runs/r1/checkpoints/0001.json"))
	assert.True(t, protector.IsProtected("g2-a1/runs/r1/checkpoints/live.zip"))
	assert.True(t, protector.IsProtected("g2-a1/runs/r1/plan/plan.sofaplan"))
	assert.True(t, protector.IsProtected("runs/r1/foo/artifacts/nested.zip"))
	assert.True(t, protector.IsProtected("runs/artifacts/orphan.zip"))
	assert.True(t, protector.IsProtected("g2-a1/runs/r1/artifacts"))
	assert.True(t, protector.IsProtected("checkpoints/run-1/0001.json"))
	assert.True(t, protector.IsProtected("g2-x/runs/r1/artifacts/unowned.zip"))

	assert.True(t, isArtifactBlobKey("runs/r1/artifacts/base.zip"))
	assert.True(t, isArtifactBlobKey("g2-a1/runs/r1/artifacts/attempt.zip"))
	assert.False(t, isArtifactBlobKey("g2-a1/runs/r1/checkpoints/attempt.zip"))
	assert.Nil(t, artifactBlobGCProtector(nil))
}
