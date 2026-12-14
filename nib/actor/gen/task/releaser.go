package task

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/lonegunmanb/sofa/nib/actor/relay"
	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
)

const (
	// registryActorType and registryActorID address the frozen singleton
	// ProcessRegistryActor contract from the Stage 13 design.
	registryActorType = "ProcessRegistryActor"
	registryActorID   = "global"
	// registryReleaseMethod is the idempotent ReleaseSlot RPC. Every successful
	// turn writes the ClosedClaims tombstone for a named claim key.
	registryReleaseMethod = "ReleaseSlot"
)

// ErrNoReleaseInvoker refuses a release when no actor invoker was injected.
var ErrNoReleaseInvoker = errors.New("task: release invoker is nil")

// InvokerClaimReleaser adapts relay.ActorInvoker to ProcessRegistryActor's
// ReleaseSlot RPC. The freed, queued-cancellation, early-close and
// already-empty verdicts all commit ClosedClaims; only a transport or domain
// error is ambiguous, so a nil error is the confirmation TaskActor needs to
// clear its durable obligation.
type InvokerClaimReleaser struct {
	Invoker relay.ActorInvoker
}

// ReleaseClaim delivers one PendingRelease to the registry singleton.
func (r InvokerClaimReleaser) ReleaseClaim(ctx context.Context, req tasktypes.ReleaseClaimReq) (tasktypes.ReleaseClaimResp, error) {
	if r.Invoker == nil {
		return tasktypes.ReleaseClaimResp{}, ErrNoReleaseInvoker
	}
	body, err := json.Marshal(req)
	if err != nil {
		return tasktypes.ReleaseClaimResp{}, err
	}
	if _, err := r.Invoker.InvokeActor(ctx, registryActorType, registryActorID, registryReleaseMethod, body); err != nil {
		return tasktypes.ReleaseClaimResp{}, err
	}
	return tasktypes.ReleaseClaimResp{Closed: true}, nil
}
