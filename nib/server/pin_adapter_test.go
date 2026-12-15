package server

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/model"
)

func TestTaskPinAdapterMirrorsSystemPinAndReleases(t *testing.T) {
	store := artifact.NewMemoryPinStore()
	adapter := taskPinAdapter{store: store}
	pinnedAt := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	holder := tasktypes.TerminalPinHolder("task-9")

	err := adapter.PinArtifacts(context.Background(), tasktypes.ArtifactPin{
		Holder:     holder,
		TaskID:     "task-9",
		Generation: 3,
		Refs: []model.ArtifactRef{
			{Name: "out", BlobKey: "artifacts/task-9/out.tar"},
			{Name: "log", BlobKey: "artifacts/task-9/run.log"},
			{Name: "blank", BlobKey: "  "},
		},
		PinnedAt: pinnedAt,
	})
	require.NoError(t, err)

	pin, ok, err := store.Get(context.Background(), holder)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, artifact.PinScopeSystem, pin.Scope)
	assert.Equal(t, "task-9", pin.TaskID)
	assert.Equal(t, uint64(3), pin.Generation)
	assert.Equal(t, []string{"artifacts/task-9/out.tar", "artifacts/task-9/run.log"}, pin.BlobKeys)
	assert.Equal(t, pinnedAt, pin.CreatedAt)
	assert.True(t, store.IsProtected("artifacts/task-9/out.tar"))

	require.NoError(t, adapter.UnpinArtifacts(context.Background(), holder))
	assert.False(t, store.IsProtected("artifacts/task-9/out.tar"))
}

func TestServerNewWiresPinStoreIntoActorHost(t *testing.T) {
	srv, err := New(Config{
		PublicAddr:     "127.0.0.1:0",
		InternalAddr:   "127.0.0.1:0",
		APIToken:       "pin-wiring-token",
		BlobSigningKey: []byte("pin-wiring-signing-key"),
		ActorHost: &ActorHostConfig{
			PinStore: artifact.NewMemoryPinStore(),
		},
	})
	require.NoError(t, err)
	require.NotNil(t, srv.RelayBus())
}
