package server

import (
	"context"
	"strings"

	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/artifact"
)

// taskPinAdapter maps the TaskActor terminal pin hook onto the shared
// ArtifactPin registry using the reserved nib.terminal:<TaskID> holder.
type taskPinAdapter struct {
	store artifact.PinStore
}

func (a taskPinAdapter) PinArtifacts(ctx context.Context, pin tasktypes.ArtifactPin) error {
	keys := make([]string, 0, len(pin.Refs))
	for _, ref := range pin.Refs {
		if key := strings.TrimSpace(ref.BlobKey); key != "" {
			keys = append(keys, key)
		}
	}
	return a.store.Pin(ctx, artifact.Pin{
		Holder:     pin.Holder,
		Scope:      artifact.PinScopeSystem,
		TaskID:     pin.TaskID,
		Generation: pin.Generation,
		BlobKeys:   keys,
		CreatedAt:  pin.PinnedAt,
	})
}

func (a taskPinAdapter) UnpinArtifacts(ctx context.Context, holder string) error {
	return a.store.Unpin(ctx, holder)
}

var _ tasktypes.ArtifactPinner = taskPinAdapter{}
