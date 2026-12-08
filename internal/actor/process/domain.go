package process

import (
	"github.com/lonegunmanb/sofa/internal/actor/process/domain"
	"github.com/lonegunmanb/sofa/internal/actorrt"
)

// RegistryDomain is the rich, persisted registry state: process records, slot
// leases, drain reservations and the pending dead-owner notices. It is the same
// value the pure internal/actor/process/domain package reasons about, so the
// generated actor never has to know about leases or the scheduler.
type RegistryDomain = domain.State

// ActorType is the Dapr actor type registered for the generated actor. It must
// match the //sofa:actor directive in contracts/actors/registry_spec.go.
const ActorType = "ProcessRegistryActor"

// GlobalActorID is the single registry instance every worker registers with.
const GlobalActorID = "global"

// LivenessReminderName is the durable reminder that closes drain reservations
// whose holder never released them. It must match the reminder= clause on
// OnLivenessSweep.
const LivenessReminderName = "process-liveness-probe"

// LivenessPeriodNanos is the reminder period armed on every drain reservation.
const LivenessPeriodNanos int64 = 60 * 1_000_000_000

// NewRegistryDomain returns an empty registry domain.
func NewRegistryDomain() RegistryDomain {
	return domain.NewState()
}

// Config is the runtime configuration specialised to this actor's states.
type Config = actorrt.Config[RegistryCtrl, RegistryDomain]
