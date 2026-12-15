package blob_test

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/blob"
)

func putTestBlob(t *testing.T, store blob.Store, key, content string) {
	t.Helper()
	_, err := store.Put(context.Background(), key, bytes.NewReader([]byte(content)), "")
	require.NoError(t, err)
}

type pausedDeleteStore struct {
	blob.Store
	started chan struct{}
	release chan struct{}
}

func (s *pausedDeleteStore) Delete(ctx context.Context, key string) error {
	select {
	case s.started <- struct{}{}:
	default:
	}
	select {
	case <-s.release:
	case <-ctx.Done():
		return ctx.Err()
	}
	return s.Store.Delete(ctx, key)
}

func TestGCProtectsEveryPinnedBlobKey(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	putTestBlob(t, store, "runs/r1/artifacts/pinned.zip", "pinned")
	putTestBlob(t, store, "runs/r1/artifacts/system.zip", "system")
	putTestBlob(t, store, "runs/r1/artifacts/orphan.zip", "orphan")
	putTestBlob(t, store, "runs/r2/artifacts/other.zip", "other")

	pins := artifact.NewMemoryPinStore()
	require.NoError(t, pins.Pin(ctx, artifact.Pin{
		Holder: "sofa.run:run-1", BlobKeys: []string{"runs/r1/artifacts/pinned.zip"},
	}))
	require.NoError(t, pins.Pin(ctx, artifact.Pin{
		Holder: artifact.SystemPinHolder("task-1"), BlobKeys: []string{"runs/r1/artifacts/system.zip"},
	}))
	collector, err := blob.NewGC(store, pins)
	require.NoError(t, err)

	result, err := collector.SweepPrefix(ctx, "runs/r1/")
	require.NoError(t, err)
	assert.Equal(t, blob.GCResult{Scanned: 3, Deleted: 1, Protected: 2}, result)

	_, err = store.Stat(ctx, "runs/r1/artifacts/pinned.zip")
	assert.NoError(t, err)
	_, err = store.Stat(ctx, "runs/r1/artifacts/system.zip")
	assert.NoError(t, err)
	_, err = store.Stat(ctx, "runs/r1/artifacts/orphan.zip")
	assert.True(t, errors.Is(err, blob.ErrNotFound))
	_, err = store.Stat(ctx, "runs/r2/artifacts/other.zip")
	assert.NoError(t, err, "keys outside the prefix are untouched")
}

func TestGCFailsClosedWithoutProtector(t *testing.T) {
	t.Parallel()
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	putTestBlob(t, store, "runs/r1/a.zip", "a")

	_, err = blob.NewGC(store, nil)
	require.Error(t, err)
	_, err = blob.NewGC(nil, artifact.NewMemoryPinStore())
	require.Error(t, err)

	collector := &blob.GC{}
	_, err = collector.Sweep(context.Background(), []string{"runs/r1/a.zip"})
	require.Error(t, err)
	_, statErr := store.Stat(context.Background(), "runs/r1/a.zip")
	assert.NoError(t, statErr, "fail-closed GC must not delete anything")
}

func TestGCSweepSkipsInvalidCandidates(t *testing.T) {
	t.Parallel()
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	collector, err := blob.NewGC(store, artifact.NewMemoryPinStore())
	require.NoError(t, err)

	result, err := collector.Sweep(context.Background(), []string{"../escape", "runs/r1/missing.zip"})
	require.NoError(t, err)
	assert.Equal(t, blob.GCResult{Scanned: 2, Deleted: 1, Skipped: 1}, result, "Delete is idempotent for missing keys")
}

func TestLocalStoreListFiltersAndSorts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	putTestBlob(t, store, "runs/r1/b.zip", "b")
	putTestBlob(t, store, "runs/r1/a.zip", "a")
	putTestBlob(t, store, "runs/r2/c.zip", "c")

	keys, err := store.List(ctx, "runs/r1/")
	require.NoError(t, err)
	assert.Equal(t, []string{"runs/r1/a.zip", "runs/r1/b.zip"}, keys)

	all, err := store.List(ctx, "")
	require.NoError(t, err)
	assert.Equal(t, []string{"runs/r1/a.zip", "runs/r1/b.zip", "runs/r2/c.zip"}, all)
}

func TestGCSweepCoordinatesPinPublicationWithDelete(t *testing.T) {
	ctx := context.Background()
	base, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	const key = "runs/r1/pinned.zip"
	putTestBlob(t, base, key, "pinned")

	wrapped := &pausedDeleteStore{
		Store:   base,
		started: make(chan struct{}, 1),
		release: make(chan struct{}),
	}
	pins := artifact.NewMemoryPinStore()
	collector, err := blob.NewGC(wrapped, pins)
	require.NoError(t, err)

	type sweepResult struct {
		result blob.GCResult
		err    error
	}
	sweepDone := make(chan sweepResult, 1)
	go func() {
		result, sweepErr := collector.Sweep(ctx, []string{key})
		sweepDone <- sweepResult{result: result, err: sweepErr}
	}()
	select {
	case <-wrapped.started:
	case <-time.After(2 * time.Second):
		t.Fatal("GC never reached Delete")
	}

	pinDone := make(chan error, 1)
	go func() {
		pinDone <- pins.Pin(ctx, artifact.Pin{
			Holder: "sofa.run:run-1", BlobKeys: []string{key},
		})
	}()
	select {
	case err := <-pinDone:
		t.Fatalf("Pin completed while GC was inside Delete: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(wrapped.release)

	sweep := <-sweepDone
	require.NoError(t, sweep.err)
	assert.Equal(t, blob.GCResult{Scanned: 1, Deleted: 1}, sweep.result)
	assert.ErrorIs(t, <-pinDone, blob.ErrConcurrentDelete)
	assert.False(t, pins.IsProtected(key), "a pin that lost the delete race must not activate")
	_, statErr := base.Stat(ctx, key)
	assert.True(t, errors.Is(statErr, blob.ErrNotFound))
}
