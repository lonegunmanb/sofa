// Package registry is the transitional compatibility facade kept for the gradual
// Stage 12 migration to the nib substrate.
//
// Deprecated: every symbol below is a real Go type alias, constant re-export or
// a plain function forward to the nib package. New code must import
// github.com/lonegunmanb/sofa/nib/actor/gen/registry directly; slice 191 deletes this package.
package registry

import (
	nib "github.com/lonegunmanb/sofa/nib/actor/gen/registry"
)

const (
	ActorType                   = nib.ActorType
	ClaimDrainBlocked           = nib.ClaimDrainBlocked
	ClaimGranted                = nib.ClaimGranted
	ClaimIdempotent             = nib.ClaimIdempotent
	ClaimNoFit                  = nib.ClaimNoFit
	ClaimQueued                 = nib.ClaimQueued
	ClaimRejected               = nib.ClaimRejected
	DefaultSchedulerAlg         = nib.DefaultSchedulerAlg
	DefaultWorkerMaxConcurrency = nib.DefaultWorkerMaxConcurrency
	GlobalActorID               = nib.GlobalActorID
	HeartbeatAccepted           = nib.HeartbeatAccepted
	HeartbeatDead               = nib.HeartbeatDead
	LivenessReminderName        = nib.LivenessReminderName
	ProbeFailed                 = nib.ProbeFailed
	ProbeHealed                 = nib.ProbeHealed
	ProbeStale                  = nib.ProbeStale
	RegisterAccepted            = nib.RegisterAccepted
	RegisterDeadRejected        = nib.RegisterDeadRejected
	RegisterRefreshed           = nib.RegisterRefreshed
	ReleaseAlreadyEmpty         = nib.ReleaseAlreadyEmpty
	ReleaseFreed                = nib.ReleaseFreed
	ReleaseReservation          = nib.ReleaseReservation
	SuspectIgnored              = nib.SuspectIgnored
	SuspectMarked               = nib.SuspectMarked
	SweepApplied                = nib.SweepApplied
	SweepSkipped                = nib.SweepSkipped
	TaintsApplied               = nib.TaintsApplied
	TaintsCleared               = nib.TaintsCleared
	TaintsUnchanged             = nib.TaintsUnchanged
)

var (
	ErrActorNotInitialised = nib.ErrActorNotInitialised
	ErrNilRequest          = nib.ErrNilRequest
	ErrNoStateManager      = nib.ErrNoStateManager
)

// ClaimOutcome mirrors its nib counterpart.
type ClaimOutcome = nib.ClaimOutcome

// Config mirrors its nib counterpart.
type Config = nib.Config

// HeartbeatOutcome mirrors its nib counterpart.
type HeartbeatOutcome = nib.HeartbeatOutcome

// LivenessSweepAck mirrors its nib counterpart.
type LivenessSweepAck = nib.LivenessSweepAck

// LivenessSweepRequest mirrors its nib counterpart.
type LivenessSweepRequest = nib.LivenessSweepRequest

// Options mirrors its nib counterpart.
type Options = nib.Options

// ProbeOutcome mirrors its nib counterpart.
type ProbeOutcome = nib.ProbeOutcome

// ProcessRegistryActor mirrors its nib counterpart.
type ProcessRegistryActor = nib.ProcessRegistryActor

// RegisterOutcome mirrors its nib counterpart.
type RegisterOutcome = nib.RegisterOutcome

// RegistryCtrl mirrors its nib counterpart.
type RegistryCtrl = nib.RegistryCtrl

// RegistryDomain mirrors its nib counterpart.
type RegistryDomain = nib.RegistryDomain

// RegistryDomainLogic mirrors its nib counterpart.
type RegistryDomainLogic = nib.RegistryDomainLogic

// RegistryLogic mirrors its nib counterpart.
type RegistryLogic = nib.RegistryLogic

// RegistryPolicy mirrors its nib counterpart.
type RegistryPolicy = nib.RegistryPolicy

// ReleaseOutcome mirrors its nib counterpart.
type ReleaseOutcome = nib.ReleaseOutcome

// SuspectOutcome mirrors its nib counterpart.
type SuspectOutcome = nib.SuspectOutcome

// SweepOutcome mirrors its nib counterpart.
type SweepOutcome = nib.SweepOutcome

// UpdateTaintsOutcome mirrors its nib counterpart.
type UpdateTaintsOutcome = nib.UpdateTaintsOutcome

func NewProcessRegistryActor(opts nib.Options) *nib.ProcessRegistryActor {
	return nib.NewProcessRegistryActor(opts)
}

func NewRegistryDomain() nib.RegistryDomain {
	return nib.NewRegistryDomain()
}

func NewRegistryLogic() *nib.RegistryLogic {
	return nib.NewRegistryLogic()
}

func NewRegistryLogicWithOptions(pol nib.RegistryPolicy, now func() int64) *nib.RegistryLogic {
	return nib.NewRegistryLogicWithOptions(pol, now)
}
