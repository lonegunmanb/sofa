// Package registry is the transitional compatibility facade kept for the gradual
// Stage 12 migration to the nib substrate.
//
// Deprecated: every symbol below is a real Go type alias, constant, variable or
// plain function forward to github.com/lonegunmanb/sofa/nib/actor/registry. New
// code must import nib/actor/registry directly; slice 191 deletes this package.
package registry

import (
	daprclient "github.com/dapr/go-sdk/client"

	nibregistry "github.com/lonegunmanb/sofa/nib/actor/registry"
)

const (
	// ActorType mirrors nibregistry.ActorType.
	ActorType = nibregistry.ActorType
	// DeadRecordRetention mirrors nibregistry.DeadRecordRetention.
	DeadRecordRetention = nibregistry.DeadRecordRetention
	// DefaultClaimRetryInterval mirrors nibregistry.DefaultClaimRetryInterval.
	DefaultClaimRetryInterval = nibregistry.DefaultClaimRetryInterval
	// DefaultDeadThreshold mirrors nibregistry.DefaultDeadThreshold.
	DefaultDeadThreshold = nibregistry.DefaultDeadThreshold
	// DefaultDevMaxConcurrency mirrors nibregistry.DefaultDevMaxConcurrency.
	DefaultDevMaxConcurrency = nibregistry.DefaultDevMaxConcurrency
	// DefaultDrainRenewalMargin mirrors nibregistry.DefaultDrainRenewalMargin.
	DefaultDrainRenewalMargin = nibregistry.DefaultDrainRenewalMargin
	// DefaultDrainReservationTTL mirrors nibregistry.DefaultDrainReservationTTL.
	DefaultDrainReservationTTL = nibregistry.DefaultDrainReservationTTL
	// DefaultHeartbeatInterval mirrors nibregistry.DefaultHeartbeatInterval.
	DefaultHeartbeatInterval = nibregistry.DefaultHeartbeatInterval
	// DefaultPendingClaimTTL mirrors nibregistry.DefaultPendingClaimTTL.
	DefaultPendingClaimTTL = nibregistry.DefaultPendingClaimTTL
	// DefaultProbeInterval mirrors nibregistry.DefaultProbeInterval.
	DefaultProbeInterval = nibregistry.DefaultProbeInterval
	// DefaultReminderName mirrors nibregistry.DefaultReminderName.
	DefaultReminderName = nibregistry.DefaultReminderName
	// DefaultSchedulerAlg mirrors nibregistry.DefaultSchedulerAlg.
	DefaultSchedulerAlg = nibregistry.DefaultSchedulerAlg
	// DefaultSuspectTimeout mirrors nibregistry.DefaultSuspectTimeout.
	DefaultSuspectTimeout = nibregistry.DefaultSuspectTimeout
	// DefaultWorkerEventsTopic mirrors nibregistry.DefaultWorkerEventsTopic.
	DefaultWorkerEventsTopic = nibregistry.DefaultWorkerEventsTopic
	// DefaultWorkerMaxConcurrency mirrors nibregistry.DefaultWorkerMaxConcurrency.
	DefaultWorkerMaxConcurrency = nibregistry.DefaultWorkerMaxConcurrency
	// EphemeralSyncOwnerActorType mirrors nibregistry.EphemeralSyncOwnerActorType.
	EphemeralSyncOwnerActorType = nibregistry.EphemeralSyncOwnerActorType
	// GlobalActorID mirrors nibregistry.GlobalActorID.
	GlobalActorID = nibregistry.GlobalActorID
	// MaxDeadRecords mirrors nibregistry.MaxDeadRecords.
	MaxDeadRecords = nibregistry.MaxDeadRecords
	// ScoringBinPack mirrors nibregistry.ScoringBinPack.
	ScoringBinPack = nibregistry.ScoringBinPack
	// ScoringSpread mirrors nibregistry.ScoringSpread.
	ScoringSpread = nibregistry.ScoringSpread
	// StatusDead mirrors nibregistry.StatusDead.
	StatusDead = nibregistry.StatusDead
	// StatusHealthy mirrors nibregistry.StatusHealthy.
	StatusHealthy = nibregistry.StatusHealthy
	// StatusSuspect mirrors nibregistry.StatusSuspect.
	StatusSuspect = nibregistry.StatusSuspect
	// TaintUpdateModeAdd mirrors nibregistry.TaintUpdateModeAdd.
	TaintUpdateModeAdd = nibregistry.TaintUpdateModeAdd
	// TaintUpdateModeRemove mirrors nibregistry.TaintUpdateModeRemove.
	TaintUpdateModeRemove = nibregistry.TaintUpdateModeRemove
	// TaintUpdateModeSet mirrors nibregistry.TaintUpdateModeSet.
	TaintUpdateModeSet = nibregistry.TaintUpdateModeSet
	// TaskKindAction mirrors nibregistry.TaskKindAction.
	TaskKindAction = nibregistry.TaskKindAction
	// TaskKindMerge mirrors nibregistry.TaskKindMerge.
	TaskKindMerge = nibregistry.TaskKindMerge
	// TaskKindTrapPoll mirrors nibregistry.TaskKindTrapPoll.
	TaskKindTrapPoll = nibregistry.TaskKindTrapPoll
	// TaskKindWorker mirrors nibregistry.TaskKindWorker.
	TaskKindWorker = nibregistry.TaskKindWorker
	// WorkerDrainReasonTaintedWhileIdle mirrors nibregistry.WorkerDrainReasonTaintedWhileIdle.
	WorkerDrainReasonTaintedWhileIdle = nibregistry.WorkerDrainReasonTaintedWhileIdle
	// WorkerDrainReasonTasksCompleted mirrors nibregistry.WorkerDrainReasonTasksCompleted.
	WorkerDrainReasonTasksCompleted = nibregistry.WorkerDrainReasonTasksCompleted
	// WorkerEventDrained mirrors nibregistry.WorkerEventDrained.
	WorkerEventDrained = nibregistry.WorkerEventDrained
	// WorkerEventLivenessChanged mirrors nibregistry.WorkerEventLivenessChanged.
	WorkerEventLivenessChanged = nibregistry.WorkerEventLivenessChanged
	// WorkerEventTaintsCleared mirrors nibregistry.WorkerEventTaintsCleared.
	WorkerEventTaintsCleared = nibregistry.WorkerEventTaintsCleared
	// WorkerEventTaskStarted mirrors nibregistry.WorkerEventTaskStarted.
	WorkerEventTaskStarted = nibregistry.WorkerEventTaskStarted
)

var (
	// ErrWorkerDead mirrors nibregistry.ErrWorkerDead.
	ErrWorkerDead = nibregistry.ErrWorkerDead
	// ErrWorkerNotFound mirrors nibregistry.ErrWorkerNotFound.
	ErrWorkerNotFound = nibregistry.ErrWorkerNotFound
)

// ClaimSlotReq is a real Go type alias for nibregistry.ClaimSlotReq.
type ClaimSlotReq = nibregistry.ClaimSlotReq

// ClaimSlotResp is a real Go type alias for nibregistry.ClaimSlotResp.
type ClaimSlotResp = nibregistry.ClaimSlotResp

// ClientStub is a real Go type alias for nibregistry.ClientStub.
type ClientStub = nibregistry.ClientStub

// DeadNotifier is a real Go type alias for nibregistry.DeadNotifier.
type DeadNotifier = nibregistry.DeadNotifier

// DrainReservation is a real Go type alias for nibregistry.DrainReservation.
type DrainReservation = nibregistry.DrainReservation

// HeartbeatReq is a real Go type alias for nibregistry.HeartbeatReq.
type HeartbeatReq = nibregistry.HeartbeatReq

// HeartbeatResp is a real Go type alias for nibregistry.HeartbeatResp.
type HeartbeatResp = nibregistry.HeartbeatResp

// ListProcessesReq is a real Go type alias for nibregistry.ListProcessesReq.
type ListProcessesReq = nibregistry.ListProcessesReq

// ListProcessesResp is a real Go type alias for nibregistry.ListProcessesResp.
type ListProcessesResp = nibregistry.ListProcessesResp

// Options is a real Go type alias for nibregistry.Options.
type Options = nibregistry.Options

// PendingClaim is a real Go type alias for nibregistry.PendingClaim.
type PendingClaim = nibregistry.PendingClaim

// PendingDeadNotice is a real Go type alias for nibregistry.PendingDeadNotice.
type PendingDeadNotice = nibregistry.PendingDeadNotice

// PingRequest is a real Go type alias for nibregistry.PingRequest.
type PingRequest = nibregistry.PingRequest

// PingResponse is a real Go type alias for nibregistry.PingResponse.
type PingResponse = nibregistry.PingResponse

// PlacementRejections is a real Go type alias for nibregistry.PlacementRejections.
type PlacementRejections = nibregistry.PlacementRejections

// ProbeResultItem is a real Go type alias for nibregistry.ProbeResultItem.
type ProbeResultItem = nibregistry.ProbeResultItem

// ProbeTargetSnapshot is a real Go type alias for nibregistry.ProbeTargetSnapshot.
type ProbeTargetSnapshot = nibregistry.ProbeTargetSnapshot

// Prober is a real Go type alias for nibregistry.Prober.
type Prober = nibregistry.Prober

// ProcessRecord is a real Go type alias for nibregistry.ProcessRecord.
type ProcessRecord = nibregistry.ProcessRecord

// ProcessRegistryActor is a real Go type alias for nibregistry.ProcessRegistryActor.
type ProcessRegistryActor = nibregistry.ProcessRegistryActor

// ProcessStatus is a real Go type alias for nibregistry.ProcessStatus.
type ProcessStatus = nibregistry.ProcessStatus

// RegisterProcessReq is a real Go type alias for nibregistry.RegisterProcessReq.
type RegisterProcessReq = nibregistry.RegisterProcessReq

// RegisterProcessResp is a real Go type alias for nibregistry.RegisterProcessResp.
type RegisterProcessResp = nibregistry.RegisterProcessResp

// ReleaseSlotReq is a real Go type alias for nibregistry.ReleaseSlotReq.
type ReleaseSlotReq = nibregistry.ReleaseSlotReq

// ReleaseSlotResp is a real Go type alias for nibregistry.ReleaseSlotResp.
type ReleaseSlotResp = nibregistry.ReleaseSlotResp

// ReminderScheduler is a real Go type alias for nibregistry.ReminderScheduler.
type ReminderScheduler = nibregistry.ReminderScheduler

// ReportProbeResultsReq is a real Go type alias for nibregistry.ReportProbeResultsReq.
type ReportProbeResultsReq = nibregistry.ReportProbeResultsReq

// ReportProbeResultsResp is a real Go type alias for nibregistry.ReportProbeResultsResp.
type ReportProbeResultsResp = nibregistry.ReportProbeResultsResp

// ReportSuspectReq is a real Go type alias for nibregistry.ReportSuspectReq.
type ReportSuspectReq = nibregistry.ReportSuspectReq

// ReportSuspectResp is a real Go type alias for nibregistry.ReportSuspectResp.
type ReportSuspectResp = nibregistry.ReportSuspectResp

// SlotLease is a real Go type alias for nibregistry.SlotLease.
type SlotLease = nibregistry.SlotLease

// TaintUpdateMode is a real Go type alias for nibregistry.TaintUpdateMode.
type TaintUpdateMode = nibregistry.TaintUpdateMode

// UpdateTaintsReq is a real Go type alias for nibregistry.UpdateTaintsReq.
type UpdateTaintsReq = nibregistry.UpdateTaintsReq

// UpdateTaintsResp is a real Go type alias for nibregistry.UpdateTaintsResp.
type UpdateTaintsResp = nibregistry.UpdateTaintsResp

// WorkerDeadNotification is a real Go type alias for nibregistry.WorkerDeadNotification.
type WorkerDeadNotification = nibregistry.WorkerDeadNotification

// WorkerEventPublisher is a real Go type alias for nibregistry.WorkerEventPublisher.
type WorkerEventPublisher = nibregistry.WorkerEventPublisher

// WorkerLifecycleEvent is a real Go type alias for nibregistry.WorkerLifecycleEvent.
type WorkerLifecycleEvent = nibregistry.WorkerLifecycleEvent

// NewProcessRegistryActor forwards to nibregistry.NewProcessRegistryActor.
func NewProcessRegistryActor(opts Options) *ProcessRegistryActor {
	return nibregistry.NewProcessRegistryActor(opts)
}

// NewClientStub forwards to nibregistry.NewClientStub.
func NewClientStub(client daprclient.Client) *ClientStub { return nibregistry.NewClientStub(client) }

// PendingDeadMessageID forwards to nibregistry.PendingDeadMessageID.
func PendingDeadMessageID(ownerType string, ownerID string, notice WorkerDeadNotification) string {
	return nibregistry.PendingDeadMessageID(ownerType, ownerID, notice)
}
