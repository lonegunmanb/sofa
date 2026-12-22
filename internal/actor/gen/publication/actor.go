package publication

import (
	"context"

	"github.com/dapr/go-sdk/actor"

	"github.com/lonegunmanb/sofa/nib/actor/relay"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/protocol"
)

// ActorType is the Dapr actor type served by the generated state machine. It has
// to match the //sofa:actor directive in contracts/actors/publication_spec.go.
const ActorType = "PublicationActor"

const boundaryPublicationToMerge = protocol.BoundaryPublicationToMerge

// Default effects reminder names used by the durable release/ack watchdogs. They
// have to match the reminder clauses of the specification.
const (
	DefaultAckRetryReminderName = "publication-ack-retry"
)

// Options carries the injected boundaries of the generated PublicationActor.
type Options struct {
	// Effects is the Git push boundary. A nil boundary keeps the actor inert for
	// query-only tests.
	Effects PublicationEffects
	// RelayPublisher delivers WakeSelf/outbox envelopes when a host runs the
	// asynchronous relay.
	RelayPublisher relay.Publisher
	// ReminderScheduler arms durable publication watchdogs.
	ReminderScheduler actorrt.ReminderScheduler
	// Fallback is the in-process outbox loopback used by standalone tests.
	Fallback actorrt.FallbackHandler
	// BaseContext supplies the context the effects boundary runs under.
	BaseContext func() context.Context
}

// NewPublicationActor constructs the generated PublicationActor state machine
// with an explicit effects boundary and runtime adapters.
func NewPublicationActor(opts Options) *PublicationActor {
	a := &PublicationActor{}
	effects := opts.Effects
	if effects == nil {
		effects = inertEffects{}
	}
	a.logic = NewPublicationLogic()
	a.fx = effects

	cfg := actorrt.Config[PublicationCtrl, PublicationDomain]{
		ActorType:         ActorType,
		Boundary:          boundaryPublicationToMerge,
		AckReminderName:   DefaultAckRetryReminderName,
		AckRetryPeriod:    protocol.DefaultOutboxRetryPeriod,
		ActorIDFunc:       a.ID,
		RelayPublisher:    opts.RelayPublisher,
		ReminderScheduler: opts.ReminderScheduler,
		Fallback:          opts.Fallback,
		InvariantHook: func(ctrl PublicationCtrl, _ PublicationDomain) error {
			return CheckInvariants(ctrl)
		},
	}
	a.rt = actorrt.NewRuntime[PublicationCtrl, PublicationDomain]("", cfg)
	return a
}

// SetStateManager binds state persistence to daprhost when a Dapr client is
// available while keeping direct StateManagerContext injection in unit tests.
func (a *PublicationActor) SetStateManager(sm actor.StateManagerContext) {
	a.ServerImplBaseCtx.SetStateManager(sm)
}

// inertEffects is the nil-safe Git boundary used by query-only construction.
type inertEffects struct{}

// IsActorEffects marks the type as generated-actor effects.
func (inertEffects) IsActorEffects() {}

// IssuePush refuses to write when no host wired a real Git adapter.
func (inertEffects) IssuePush(string, uint64, string, string, uint64, string) (PushOutcome, error) {
	return PushRejected, nil
}

var (
	_ PublicationEffects     = inertEffects{}
	_ PublicationDomainLogic = (*PublicationLogic)(nil)
	_ actor.ServerContext    = (*PublicationActor)(nil)
)
