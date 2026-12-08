package process

import (
	"context"

	"github.com/lonegunmanb/sofa/internal/actor/process/domain"
)

// PendingDeadNotices returns the dead-owner wake-ups the domain still owes. They
// live in the domain instead of the generated outbox because the frozen
// generator cannot attach a payload to an emitted envelope; the boundary drain
// reads them here and forwards them through the relay bus.
func (a *ProcessRegistryActor) PendingDeadNotices(ctx context.Context) ([]domain.DeadNotice, error) {
	a.turnMu.Lock()
	defer a.turnMu.Unlock()
	env, err := a.loadEnvelope(ctx)
	if err != nil {
		return nil, err
	}
	return env.Domain.PendingNotices(), nil
}

// NewRegistryActor builds the generated ProcessRegistryActor with the
// production logic, so callers never have to name the logic themselves.
func NewRegistryActor(actorID string, cfg Config) *ProcessRegistryActor {
	return NewProcessRegistryActor(actorID, cfg, NewRegistryLogic())
}
