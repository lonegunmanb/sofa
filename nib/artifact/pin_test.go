package artifact_test

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/blob"
)

func TestMemoryPinStoreSharedKeyProtectionAndLifecycle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := artifact.NewMemoryPinStore()
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	require.NoError(t, store.Pin(ctx, artifact.Pin{
		Holder: "sofa.run:run-1", BlobKeys: []string{"runs/r1/a.zip", "runs/r1/shared.zip"}, CreatedAt: now,
	}))
	require.NoError(t, store.Pin(ctx, artifact.Pin{
		Holder: artifact.SystemPinHolder("task-1"), BlobKeys: []string{"runs/r1/shared.zip", "runs/r1/b.zip"},
	}))

	pin, ok, err := store.Get(ctx, artifact.SystemPinHolder("task-1"))
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, artifact.PinScopeSystem, pin.Scope)
	assert.Equal(t, "task-1", pin.TaskID)
	assert.Equal(t, []string{"runs/r1/shared.zip", "runs/r1/b.zip"}, pin.BlobKeys)

	business, ok, err := store.Get(ctx, "sofa.run:run-1")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, artifact.PinScopeBusiness, business.Scope)

	list, err := store.List(ctx)
	require.NoError(t, err)
	require.Len(t, list, 2)
	assert.Equal(t, artifact.SystemPinHolder("task-1"), list[0].Holder, "List is sorted by holder")
	assert.Equal(t, "sofa.run:run-1", list[1].Holder)

	assert.True(t, store.IsProtected("runs/r1/a.zip"))
	assert.True(t, store.IsProtected("runs/r1/shared.zip"))
	assert.False(t, store.IsProtected("runs/r1/unreferenced.zip"))
	assert.Equal(t, map[string]struct{}{
		"runs/r1/a.zip": {}, "runs/r1/shared.zip": {}, "runs/r1/b.zip": {},
	}, store.ProtectedBlobKeys())

	require.NoError(t, store.Unpin(ctx, artifact.SystemPinHolder("task-1")))
	assert.True(t, store.IsProtected("runs/r1/shared.zip"), "a second holder still references the shared key")
	assert.False(t, store.IsProtected("runs/r1/b.zip"))

	require.NoError(t, store.Unpin(ctx, "sofa.run:run-1"))
	assert.False(t, store.IsProtected("runs/r1/shared.zip"))
	assert.Empty(t, store.ProtectedBlobKeys())
	assert.NoError(t, store.Unpin(ctx, "sofa.run:run-1"), "unpin is idempotent")
}

func TestMemoryPinStoreReplaceUpdatesRefcounts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := artifact.NewMemoryPinStore()
	require.NoError(t, store.Pin(ctx, artifact.Pin{Holder: "business", BlobKeys: []string{"a.zip", "b.zip"}}))
	require.NoError(t, store.Pin(ctx, artifact.Pin{Holder: "business", BlobKeys: []string{"b.zip", "b.zip", "c.zip"}}))
	assert.False(t, store.IsProtected("a.zip"))
	assert.True(t, store.IsProtected("b.zip"))
	assert.True(t, store.IsProtected("c.zip"))
}

func TestPinValidationRejectsSpoofedSystemHolders(t *testing.T) {
	t.Parallel()
	invalid := []artifact.Pin{
		{Holder: ""},
		{Holder: artifact.SystemPinHolderPrefix},
		{Holder: artifact.SystemPinHolder("task-1"), TaskID: "task-2"},
		{Holder: artifact.SystemPinHolder("task-1"), Scope: artifact.PinScopeBusiness},
		{Holder: "business", Scope: artifact.PinScopeSystem},
		{Holder: "NIB.TERMINAL:task-1"},
		{Holder: "bad holder"},
		{Holder: "business", BlobKeys: []string{"../escape"}},
		{Holder: "business", BlobKeys: []string{""}},
	}
	for _, pin := range invalid {
		require.Error(t, pin.Validate(), "expected %+v to be rejected", pin)
	}
	assert.NoError(t, artifact.Pin{Holder: "sofa.run:run-1", BlobKeys: []string{"runs/r1/a.zip"}}.Validate())
	assert.NoError(t, artifact.Pin{Holder: artifact.SystemPinHolder("task-1")}.Validate())
}

func TestFilePinStorePersistsAcrossReopen(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state", "pins.json")
	store, err := artifact.NewFilePinStore(path)
	require.NoError(t, err)
	require.NoError(t, store.Pin(ctx, artifact.Pin{
		Holder: "sofa.run:run-1", BlobKeys: []string{"runs/r1/a.zip"}, CreatedAt: time.Unix(100, 0).UTC(),
	}))
	require.NoError(t, store.Pin(ctx, artifact.Pin{
		Holder: artifact.SystemPinHolder("task-1"), BlobKeys: []string{"runs/r1/a.zip", "runs/r1/b.zip"},
	}))

	reopened, err := artifact.NewFilePinStore(path)
	require.NoError(t, err)
	list, err := reopened.List(ctx)
	require.NoError(t, err)
	require.Len(t, list, 2)
	assert.True(t, reopened.IsProtected("runs/r1/a.zip"))
	assert.True(t, reopened.IsProtected("runs/r1/b.zip"))

	require.NoError(t, reopened.Unpin(ctx, "sofa.run:run-1"))
	again, err := artifact.NewFilePinStore(path)
	require.NoError(t, err)
	assert.True(t, again.IsProtected("runs/r1/a.zip"), "shared key survives until all holders unpin")
	require.NoError(t, again.Unpin(ctx, artifact.SystemPinHolder("task-1")))
	final, err := artifact.NewFilePinStore(path)
	require.NoError(t, err)
	assert.False(t, final.IsProtected("runs/r1/a.zip"))
	if runtime.GOOS != "windows" {
		info, statErr := os.Stat(path)
		require.NoError(t, statErr)
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}
}

func TestFilePinStoreRejectsCorruptFiles(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	corrupt := filepath.Join(dir, "corrupt.json")
	require.NoError(t, os.WriteFile(corrupt, []byte("{"), 0o600))
	_, err := artifact.NewFilePinStore(corrupt)
	require.Error(t, err)

	version := filepath.Join(dir, "version.json")
	require.NoError(t, os.WriteFile(version, []byte(`{"version":99,"pins":[]}`), 0o600))
	_, err = artifact.NewFilePinStore(version)
	require.Error(t, err)
}

var _ blob.Protector = (*artifact.MemoryPinStore)(nil)
var _ blob.Protector = (*artifact.FilePinStore)(nil)
