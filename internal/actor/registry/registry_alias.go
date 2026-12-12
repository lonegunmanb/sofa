// Package registry is the transitional compatibility facade kept for the gradual
// Stage 12 migration to the nib substrate.
//
// Deprecated: every symbol below is a real Go type alias, constant re-export or
// a plain function forward to the nib package. New code must import
// github.com/lonegunmanb/sofa/nib/actor/registry directly; slice 191 deletes this package.
package registry

import (
	"github.com/dapr/go-sdk/client"
	nib "github.com/lonegunmanb/sofa/nib/actor/registry"
)

const (
	ActorType                         = nib.ActorType
	DeadRecordRetention               = nib.DeadRecordRetention
	DefaultClaimRetryInterval         = nib.DefaultClaimRetryInterval
	DefaultDeadThreshold              = nib.DefaultDeadThreshold
	DefaultDevMaxConcurrency          = nib.DefaultDevMaxConcurrency
	DefaultDrainRenewalMargin         = nib.DefaultDrainRenewalMargin
	DefaultDrainReservationTTL        = nib.DefaultDrainReservationTTL
	DefaultHeartbeatInterval          = nib.DefaultHeartbeatInterval
	DefaultPendingClaimTTL            = nib.DefaultPendingClaimTTL
	DefaultProbeInterval              = nib.DefaultProbeInterval
	DefaultReminderName               = nib.DefaultReminderName
	DefaultSchedulerAlg               = nib.DefaultSchedulerAlg
	DefaultSuspectTimeout             = nib.DefaultSuspectTimeout
	DefaultWorkerEventsTopic          = nib.DefaultWorkerEventsTopic
	DefaultWorkerMaxConcurrency       = nib.DefaultWorkerMaxConcurrency
	EphemeralSyncOwnerActorType       = nib.EphemeralSyncOwnerActorType
	GlobalActorID                     = nib.GlobalActorID
	MaxDeadRecords                    = nib.MaxDeadRecords
	ScoringBinPack                    = nib.ScoringBinPack
	ScoringSpread                     = nib.ScoringSpread
	StatusDead                        = nib.StatusDead
	StatusHealthy                     = nib.StatusHealthy
	StatusSuspect                     = nib.StatusSuspect
	TaintUpdateModeAdd                = nib.TaintUpdateModeAdd
	TaintUpdateModeRemove             = nib.TaintUpdateModeRemove
	TaintUpdateModeSet                = nib.TaintUpdateModeSet
	TaskKindAction                    = nib.TaskKindAction
	TaskKindMerge                     = nib.TaskKindMerge
	TaskKindTrapPoll                  = nib.TaskKindTrapPoll
	TaskKindWorker                    = nib.TaskKindWorker
	WorkerDrainReasonTaintedWhileIdle = nib.WorkerDrainReasonTaintedWhileIdle
	WorkerDrainReasonTasksCompleted   = nib.WorkerDrainReasonTasksCompleted
	WorkerEventDrained                = nib.WorkerEventDrained
	WorkerEventLivenessChanged        = nib.WorkerEventLivenessChanged
	WorkerEventTaintsCleared          = nib.WorkerEventTaintsCleared
	WorkerEventTaskStarted            = nib.WorkerEventTaskStarted
)

var (
	ErrWorkerDead     = nib.ErrWorkerDead
	ErrWorkerNotFound = nib.ErrWorkerNotFound
)

// ClaimSlotReq mirrors its nib counterpart.
type ClaimSlotReq = nib.ClaimSlotReq

// ClaimSlotResp mirrors its nib counterpart.
type ClaimSlotResp = nib.ClaimSlotResp

// ClientStub mirrors its nib counterpart.
type ClientStub = nib.ClientStub

// DeadNotifier mirrors its nib counterpart.
type DeadNotifier = nib.DeadNotifier

// DrainReservation mirrors its nib counterpart.
type DrainReservation = nib.DrainReservation

// HeartbeatReq mirrors its nib counterpart.
type HeartbeatReq = nib.HeartbeatReq

// HeartbeatResp mirrors its nib counterpart.
type HeartbeatResp = nib.HeartbeatResp

// ListProcessesReq mirrors its nib counterpart.
type ListProcessesReq = nib.ListProcessesReq

// ListProcessesResp mirrors its nib counterpart.
type ListProcessesResp = nib.ListProcessesResp

// Options mirrors its nib counterpart.
type Options = nib.Options

// PendingClaim mirrors its nib counterpart.
type PendingClaim = nib.PendingClaim

// PendingDeadNotice mirrors its nib counterpart.
type PendingDeadNotice = nib.PendingDeadNotice

// PingRequest mirrors its nib counterpart.
type PingRequest = nib.PingRequest

// PingResponse mirrors its nib counterpart.
type PingResponse = nib.PingResponse

// PlacementRejections mirrors its nib counterpart.
type PlacementRejections = nib.PlacementRejections

// ProbeResultItem mirrors its nib counterpart.
type ProbeResultItem = nib.ProbeResultItem

// ProbeTargetSnapshot mirrors its nib counterpart.
type ProbeTargetSnapshot = nib.ProbeTargetSnapshot

// Prober mirrors its nib counterpart.
type Prober = nib.Prober

// ProcessRecord mirrors its nib counterpart.
type ProcessRecord = nib.ProcessRecord

// ProcessRegistryActor mirrors its nib counterpart.
type ProcessRegistryActor = nib.ProcessRegistryActor

// ProcessStatus mirrors its nib counterpart.
type ProcessStatus = nib.ProcessStatus

// RegisterProcessReq mirrors its nib counterpart.
type RegisterProcessReq = nib.RegisterProcessReq

// RegisterProcessResp mirrors its nib counterpart.
type RegisterProcessResp = nib.RegisterProcessResp

// ReleaseSlotReq mirrors its nib counterpart.
type ReleaseSlotReq = nib.ReleaseSlotReq

// ReleaseSlotResp mirrors its nib counterpart.
type ReleaseSlotResp = nib.ReleaseSlotResp

// ReminderScheduler mirrors its nib counterpart.
type ReminderScheduler = nib.ReminderScheduler

// ReportProbeResultsReq mirrors its nib counterpart.
type ReportProbeResultsReq = nib.ReportProbeResultsReq

// ReportProbeResultsResp mirrors its nib counterpart.
type ReportProbeResultsResp = nib.ReportProbeResultsResp

// ReportSuspectReq mirrors its nib counterpart.
type ReportSuspectReq = nib.ReportSuspectReq

// ReportSuspectResp mirrors its nib counterpart.
type ReportSuspectResp = nib.ReportSuspectResp

// SlotLease mirrors its nib counterpart.
type SlotLease = nib.SlotLease

// TaintUpdateMode mirrors its nib counterpart.
type TaintUpdateMode = nib.TaintUpdateMode

// UpdateTaintsReq mirrors its nib counterpart.
type UpdateTaintsReq = nib.UpdateTaintsReq

// UpdateTaintsResp mirrors its nib counterpart.
type UpdateTaintsResp = nib.UpdateTaintsResp

// WorkerDeadNotification mirrors its nib counterpart.
type WorkerDeadNotification = nib.WorkerDeadNotification

// WorkerEventPublisher mirrors its nib counterpart.
type WorkerEventPublisher = nib.WorkerEventPublisher

// WorkerLifecycleEvent mirrors its nib counterpart.
type WorkerLifecycleEvent = nib.WorkerLifecycleEvent

func NewClientStub(client client.Client) *nib.ClientStub {
	return nib.NewClientStub(client)
}

func NewProcessRegistryActor(opts nib.Options) *nib.ProcessRegistryActor {
	return nib.NewProcessRegistryActor(opts)
}

func PendingDeadMessageID(ownerType string, ownerID string, notice nib.WorkerDeadNotification) string {
	return nib.PendingDeadMessageID(ownerType, ownerID, notice)
}
