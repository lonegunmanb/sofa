package artifact

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/blob"
)

func TestFilePinStoreUnpinPersistenceFailureKeepsProtection(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	path := filepath.Join(root, "pins.json")
	store, err := NewFilePinStore(path)
	require.NoError(t, err)
	const key = "runs/r1/a.zip"
	require.NoError(t, store.Pin(ctx, Pin{
		Holder: "sofa.run:run-1", BlobKeys: []string{key},
	}))

	blockedTarget := filepath.Join(root, "blocked-target")
	require.NoError(t, os.Mkdir(blockedTarget, 0o700))
	store.path = blockedTarget

	err = store.Unpin(ctx, "sofa.run:run-1")
	require.Error(t, err)

	pin, ok, getErr := store.Get(ctx, "sofa.run:run-1")
	require.NoError(t, getErr)
	require.True(t, ok)
	assert.Equal(t, []string{key}, pin.BlobKeys)
	assert.True(t, store.IsProtected(key))

	blobStore, err := blob.NewLocalStore(filepath.Join(root, "blobs"))
	require.NoError(t, err)
	_, err = blobStore.Put(ctx, key, bytes.NewReader([]byte("pinned")), "")
	require.NoError(t, err)
	collector, err := blob.NewGC(blobStore, store)
	require.NoError(t, err)
	result, err := collector.Sweep(ctx, []string{key})
	require.NoError(t, err)
	assert.Equal(t, blob.GCResult{Scanned: 1, Protected: 1}, result)
	_, err = blobStore.Stat(ctx, key)
	require.NoError(t, err)

	reopened, err := NewFilePinStore(path)
	require.NoError(t, err)
	assert.True(t, reopened.IsProtected(key))
}

func TestFilePinStorePinReplacementPersistenceFailureKeepsProtection(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()
	path := filepath.Join(root, "pins.json")
	store, err := NewFilePinStore(path)
	require.NoError(t, err)
	const (
		holder = "nib.terminal:task-1"
		oldKey = "runs/r1/old.zip"
		newKey = "runs/r1/new.zip"
	)
	created := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	require.NoError(t, store.Pin(ctx, Pin{
		Holder: holder, Scope: PinScopeSystem, BlobKeys: []string{oldKey}, CreatedAt: created,
	}))

	blobStore, err := blob.NewLocalStore(filepath.Join(root, "blobs"))
	require.NoError(t, err)
	_, err = blobStore.Put(ctx, oldKey, bytes.NewReader([]byte("old")), "")
	require.NoError(t, err)
	_, err = blobStore.Put(ctx, newKey, bytes.NewReader([]byte("new")), "")
	require.NoError(t, err)
	collector, err := blob.NewGC(blobStore, store)
	require.NoError(t, err)

	blockedTarget := filepath.Join(root, "blocked-target")
	require.NoError(t, os.Mkdir(blockedTarget, 0o700))
	store.path = blockedTarget

	err = store.Pin(ctx, Pin{
		Holder: holder, Scope: PinScopeSystem, BlobKeys: []string{newKey},
	})
	require.Error(t, err)

	pin, ok, getErr := store.Get(ctx, holder)
	require.NoError(t, getErr)
	require.True(t, ok)
	assert.Equal(t, []string{oldKey}, pin.BlobKeys, "failed replacement must keep the original holder contents")
	assert.Equal(t, created, pin.CreatedAt)
	assert.True(t, store.IsProtected(oldKey))
	assert.False(t, store.IsProtected(newKey))

	result, sweepErr := collector.Sweep(ctx, []string{oldKey, newKey})
	require.NoError(t, sweepErr)
	assert.Equal(t, blob.GCResult{Scanned: 2, Protected: 1, Deleted: 1}, result)
	_, statErr := blobStore.Stat(ctx, oldKey)
	require.NoError(t, statErr)
	_, statErr = blobStore.Stat(ctx, newKey)
	assert.True(t, errors.Is(statErr, blob.ErrNotFound))

	reopened, err := NewFilePinStore(path)
	require.NoError(t, err)
	pin, ok, err = reopened.Get(ctx, holder)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, []string{oldKey}, pin.BlobKeys, "reopened store must still contain the original pin")
	assert.True(t, reopened.IsProtected(oldKey))
	assert.False(t, reopened.IsProtected(newKey))
}
