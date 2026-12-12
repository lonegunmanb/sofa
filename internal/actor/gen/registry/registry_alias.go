// Package registry is the transitional compatibility facade kept for the gradual
// Stage 12 migration to the nib substrate.
//
// Deprecated: every symbol below is a real Go type alias, constant, variable or
// plain function forward to
// github.com/lonegunmanb/sofa/nib/actor/registry/gen/registry. New code must
// import that package directly; slice 191 deletes this package.
package registry

import (
	nibgen "github.com/lonegunmanb/sofa/nib/actor/registry/gen/registry"
)

const (
	// ActorType mirrors nibgen.ActorType.
	ActorType = nibgen.ActorType
	// ClaimDrainBlocked mirrors nibgen.ClaimDrainBlocked.
	ClaimDrainBlocked = nibgen.ClaimDrainBlocked
	// ClaimGranted mirrors nibgen.ClaimGranted.
	ClaimGranted = nibgen.ClaimGranted
	// ClaimIdempotent mirrors nibgen.ClaimIdempotent.
	ClaimIdempotent = nibgen.ClaimIdempotent
	// ClaimNoFit mirrors nibgen.ClaimNoFit.
	ClaimNoFit = nibgen.ClaimNoFit
	// ClaimQueued mirrors nibgen.ClaimQueued.
	ClaimQueued = nibgen.ClaimQueued
	// ClaimRejected mirrors nibgen.ClaimRejected.
	ClaimRejected = nibgen.ClaimRejected
	// DefaultSchedulerAlg mirrors nibgen.DefaultSchedulerAlg.
	DefaultSchedulerAlg = nibgen.DefaultSchedulerAlg
	// DefaultWorkerMaxConcurrency mirrors nibgen.DefaultWorkerMaxConcurrency.
	DefaultWorkerMaxConcurrency = nibgen.DefaultWorkerMaxConcurrency
	// GlobalActorID mirrors nibgen.GlobalActorID.
	GlobalActorID = nibgen.GlobalActorID
	// HeartbeatAccepted mirrors nibgen.HeartbeatAccepted.
	HeartbeatAccepted = nibgen.HeartbeatAccepted
	// HeartbeatDead mirrors nibgen.HeartbeatDead.
	HeartbeatDead = nibgen.HeartbeatDead
	// LivenessReminderName mirrors nibgen.LivenessReminderName.
	LivenessReminderName = nibgen.LivenessReminderName
	// ProbeFailed mirrors nibgen.ProbeFailed.
	ProbeFailed = nibgen.ProbeFailed
	// ProbeHealed mirrors nibgen.ProbeHealed.
	ProbeHealed = nibgen.ProbeHealed
	// ProbeStale mirrors nibgen.ProbeStale.
	ProbeStale = nibgen.ProbeStale
	// RegisterAccepted mirrors nibgen.RegisterAccepted.
	RegisterAccepted = nibgen.RegisterAccepted
	// RegisterDeadRejected mirrors nibgen.RegisterDeadRejected.
	RegisterDeadRejected = nibgen.RegisterDeadRejected
	// RegisterRefreshed mirrors nibgen.RegisterRefreshed.
	RegisterRefreshed = nibgen.RegisterRefreshed
	// ReleaseAlreadyEmpty mirrors nibgen.ReleaseAlreadyEmpty.
	ReleaseAlreadyEmpty = nibgen.ReleaseAlreadyEmpty
	// ReleaseFreed mirrors nibgen.ReleaseFreed.
	ReleaseFreed = nibgen.ReleaseFreed
	// ReleaseReservation mirrors nibgen.ReleaseReservation.
	ReleaseReservation = nibgen.ReleaseReservation
	// SuspectIgnored mirrors nibgen.SuspectIgnored.
	SuspectIgnored = nibgen.SuspectIgnored
	// SuspectMarked mirrors nibgen.SuspectMarked.
	SuspectMarked = nibgen.SuspectMarked
	// SweepApplied mirrors nibgen.SweepApplied.
	SweepApplied = nibgen.SweepApplied
	// SweepSkipped mirrors nibgen.SweepSkipped.
	SweepSkipped = nibgen.SweepSkipped
	// TaintsApplied mirrors nibgen.TaintsApplied.
	TaintsApplied = nibgen.TaintsApplied
	// TaintsCleared mirrors nibgen.TaintsCleared.
	TaintsCleared = nibgen.TaintsCleared
	// TaintsUnchanged mirrors nibgen.TaintsUnchanged.
	TaintsUnchanged = nibgen.TaintsUnchanged
)

var (
	// ErrActorNotInitialised mirrors nibgen.ErrActorNotInitialised.
	ErrActorNotInitialised = nibgen.ErrActorNotInitialised
	// ErrNilRequest mirrors nibgen.ErrNilRequest.
	ErrNilRequest = nibgen.ErrNilRequest
	// ErrNoStateManager mirrors nibgen.ErrNoStateManager.
	ErrNoStateManager = nibgen.ErrNoStateManager
)

// ClaimOutcome is a real Go type alias for nibgen.ClaimOutcome.
type ClaimOutcome = nibgen.ClaimOutcome

// Config is a real Go type alias for nibgen.Config.
type Config = nibgen.Config

// HeartbeatOutcome is a real Go type alias for nibgen.HeartbeatOutcome.
type HeartbeatOutcome = nibgen.HeartbeatOutcome

// LivenessSweepAck is a real Go type alias for nibgen.LivenessSweepAck.
type LivenessSweepAck = nibgen.LivenessSweepAck

// LivenessSweepRequest is a real Go type alias for nibgen.LivenessSweepRequest.
type LivenessSweepRequest = nibgen.LivenessSweepRequest

// Options is a real Go type alias for nibgen.Options.
type Options = nibgen.Options

// ProbeOutcome is a real Go type alias for nibgen.ProbeOutcome.
type ProbeOutcome = nibgen.ProbeOutcome

// ProcessRegistryActor is a real Go type alias for nibgen.ProcessRegistryActor.
type ProcessRegistryActor = nibgen.ProcessRegistryActor

// RegisterOutcome is a real Go type alias for nibgen.RegisterOutcome.
type RegisterOutcome = nibgen.RegisterOutcome

// RegistryCtrl is a real Go type alias for nibgen.RegistryCtrl.
type RegistryCtrl = nibgen.RegistryCtrl

// RegistryDomain is a real Go type alias for nibgen.RegistryDomain.
type RegistryDomain = nibgen.RegistryDomain

// RegistryDomainLogic is a real Go type alias for nibgen.RegistryDomainLogic.
type RegistryDomainLogic = nibgen.RegistryDomainLogic

// RegistryLogic is a real Go type alias for nibgen.RegistryLogic.
type RegistryLogic = nibgen.RegistryLogic

// RegistryPolicy is a real Go type alias for nibgen.RegistryPolicy.
type RegistryPolicy = nibgen.RegistryPolicy

// ReleaseOutcome is a real Go type alias for nibgen.ReleaseOutcome.
type ReleaseOutcome = nibgen.ReleaseOutcome

// SuspectOutcome is a real Go type alias for nibgen.SuspectOutcome.
type SuspectOutcome = nibgen.SuspectOutcome

// SweepOutcome is a real Go type alias for nibgen.SweepOutcome.
type SweepOutcome = nibgen.SweepOutcome

// UpdateTaintsOutcome is a real Go type alias for nibgen.UpdateTaintsOutcome.
type UpdateTaintsOutcome = nibgen.UpdateTaintsOutcome

// NewProcessRegistryActor forwards to nibgen.NewProcessRegistryActor.
func NewProcessRegistryActor(opts Options) *ProcessRegistryActor {
	return nibgen.NewProcessRegistryActor(opts)
}

// NewRegistryDomain forwards to nibgen.NewRegistryDomain.
func NewRegistryDomain() RegistryDomain { return nibgen.NewRegistryDomain() }

// NewRegistryLogic forwards to nibgen.NewRegistryLogic.
func NewRegistryLogic() *RegistryLogic { return nibgen.NewRegistryLogic() }

// NewRegistryLogicWithOptions forwards to nibgen.NewRegistryLogicWithOptions.
func NewRegistryLogicWithOptions(pol RegistryPolicy, now func() int64) *RegistryLogic {
	return nibgen.NewRegistryLogicWithOptions(pol, now)
}
