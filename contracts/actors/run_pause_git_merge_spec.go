// Package actors holds the model-driven actor specifications consumed by
// `sofa-spec-gen`. RunPauseGitMerge is a TLA-only model for Issue #184: a
// RunActor pause (cooperative, merge-only, immediate, or grace-expired) races
// out-of-turn PendingGitOp completions and MergeActor MergeResult callbacks.
// The model locks five obligations: no stranded PAUSING state, stale
// epoch/generation/source callback fencing, outbox head/ack preservation across
// pause/resume, rework source deduplication across forced pause and replay, and
// convergence for merge-only, immediate, and grace-expiry pause entry paths.
package actors

import (
	"time"

	"github.com/lonegunmanb/sofa/nib/actorspec"
)

//sofa:actor name=RunPauseGitMerge type=RunPauseGitMergeActor package=runpausegitmerge domain_type=RunPauseGitMergeDomain constructor=manual
//tla:bound MaxGitEpoch = 1
//tla:bound MaxGeneration = 1
//tla:bound MaxGitPending = 2
//tla:bound MaxGitDelivery = 2
//tla:bound MaxCapturedGitEpoch = 1
//tla:bound MaxCapturedGitGeneration = 1
//tla:bound MaxGitPublished = 2
//tla:bound MaxMergeEpoch = 1
//tla:bound MaxMergeSourceEpoch = 2
//tla:bound MaxTicketEpoch = 1
//tla:bound MaxTicketSourceEpoch = 1
//tla:bound MaxReworkCount = 2
//tla:bound MaxOutbox = 2
//tla:bound MaxOutboxEpoch = 1
//tla:bound MaxOutboxSourceEpoch = 2
//tla:bound MaxOutboxDeliveries = 2
//tla:bound MaxSenderQueue = 2
//tla:model_set Heads = {A, B}
//tla:model_set Modes = {COOPERATIVE, GRACE, IMMEDIATE}

// RunPauseGitMergeCtrl is the finite control projection of the RunActor pause x
// out-of-turn PendingGitOp x MergeActor MergeResult x rework replay model.
type RunPauseGitMergeCtrl struct {
	RunStatus             string            `tla:"kind=Scalar, values={RUNNING,PAUSING,PAUSED}, desc=Run lifecycle status"`
	Resumed               bool              `tla:"kind=Scalar, desc=Whether a queued resume has committed RUNNING"`
	NodeActive            bool              `tla:"kind=Scalar, desc=Whether a worker node still owns pause hand-in"`
	PauseMode             string            `tla:"kind=Scalar, values={NONE,COOPERATIVE,GRACE,IMMEDIATE}, desc=Active pause entry path"`
	GitEpoch              uint64            `tla:"kind=Scalar, desc=Authoritative node execution epoch"`
	Generation            uint64            `tla:"kind=Scalar, desc=Authoritative same-epoch publication generation"`
	GitPending            uint64            `tla:"kind=Scalar, desc=Pending Git operation token (0 means none)"`
	GitDelivery           uint64            `tla:"kind=Scalar, desc=Out-of-turn Git completion token still owned by a sender"`
	CapturedGitEpoch      uint64            `tla:"kind=Scalar, desc=Execution epoch captured when the Git operation was planned"`
	CapturedGitGeneration uint64            `tla:"kind=Scalar, desc=Generation captured when the Git operation was planned"`
	GitPublished          uint64            `tla:"kind=Scalar, desc=Token published by the latest owned Git completion"`
	GitPublishedStale     bool              `tla:"kind=Scalar, desc=Whether the latest Git publication was stale by epoch/generation/pending/pause"`
	MergeEpoch            uint64            `tla:"kind=Scalar, desc=Authoritative merge host epoch"`
	MergeSourceEpoch      uint64            `tla:"kind=Scalar, desc=Independent merge source epoch advanced by accepted rework"`
	MergeActive           bool              `tla:"kind=Scalar, desc=Whether a merge ticket still owns pause settlement"`
	TicketEpoch           uint64            `tla:"kind=Scalar, desc=Merge host epoch captured by the in-flight merge ticket"`
	TicketSourceEpoch     uint64            `tla:"kind=Scalar, desc=Merge source epoch captured by the in-flight merge ticket"`
	MergeAppliedStale     bool              `tla:"kind=Scalar, desc=Whether a stale MergeResult was admitted"`
	ForcePaused           bool              `tla:"kind=Scalar, desc=Whether a forced pause fenced in-flight merge tickets until a new ticket starts"`
	ReworkState           string            `tla:"kind=Scalar, values={NONE,A_PENDING,A_ADVANCED}, desc=Accepted rework head A lifecycle"`
	ReworkCount           uint64            `tla:"kind=Scalar, desc=Number of rework source charges (budget is one)"`
	ResumeQueued          bool              `tla:"kind=Scalar, desc=Whether a ResumeRun was queued during PAUSING"`
	ResumeWake            bool              `tla:"kind=Scalar, desc=Durable resume wake published by pause settlement"`
	OutboxState           map[string]string `tla:"kind=Map, elem=Heads, values={NONE,PENDING,DELIVERED,ACKED}, desc=Per-head outbox lifecycle"`
	OutboxAccepted        map[string]bool   `tla:"kind=Map, elem=Heads, desc=Whether a head identity was ever accepted into the outbox"`
	OutboxEpoch           map[string]uint64 `tla:"kind=Map, elem=Heads, desc=Immutable merge host epoch stamped on each pending head"`
	OutboxSourceEpoch     map[string]uint64 `tla:"kind=Map, elem=Heads, desc=Immutable merge source epoch stamped on each pending head"`
	OutboxDeliveries      map[string]uint64 `tla:"kind=Map, elem=Heads, desc=Number of deliveries and retries per outbox head"`
	SenderQueue           []string          `tla:"kind=Seq, elem=Heads, desc=Authoritative head-of-line sender outbox queue"`
}

// StartWorkRequest starts a worker node and plans its Git operation.
type StartWorkRequest struct{}

// StartWorkResponse is an empty ack.
type StartWorkResponse struct{}

// AdvanceGitEpochRequest advances the node execution epoch while Git work is in flight.
type AdvanceGitEpochRequest struct{}

// AdvanceGitEpochResponse is an empty ack.
type AdvanceGitEpochResponse struct{}

// AdvanceGitGenerationRequest advances the same-epoch publication generation.
type AdvanceGitGenerationRequest struct{}

// AdvanceGitGenerationResponse is an empty ack.
type AdvanceGitGenerationResponse struct{}

// PauseRunRequest enters PAUSING through the requested pause entry path.
type PauseRunRequest struct {
	Mode string
}

// PauseRunResponse is an empty ack.
type PauseRunResponse struct{}

// ExpireGraceRequest expires the finite cooperative pause grace deadline.
type ExpireGraceRequest struct{}

// ExpireGraceResponse is an empty ack.
type ExpireGraceResponse struct{}

// NodeHandInRequest reports that the active node handed in its pause.
type NodeHandInRequest struct{}

// NodeHandInResponse is an empty ack.
type NodeHandInResponse struct{}

// QueueResumeRequest queues a ResumeRun while the run is PAUSING.
type QueueResumeRequest struct{}

// QueueResumeResponse is an empty ack.
type QueueResumeResponse struct{}

// ReconcilePauseRequest settles cooperative PAUSING into PAUSED once no blocker remains.
type ReconcilePauseRequest struct{}

// ReconcilePauseResponse is an empty ack.
type ReconcilePauseResponse struct{}

// ForceSettlePauseRequest settles immediate or grace-expired PAUSING into PAUSED.
type ForceSettlePauseRequest struct{}

// ForceSettlePauseResponse is an empty ack.
type ForceSettlePauseResponse struct{}

// ConsumeResumeWakeRequest commits a queued resume to RUNNING.
type ConsumeResumeWakeRequest struct{}

// ConsumeResumeWakeResponse is an empty ack.
type ConsumeResumeWakeResponse struct{}

// PlanFreshGitRequest plans a fresh Git operation after a resume.
type PlanFreshGitRequest struct{}

// PlanFreshGitResponse is an empty ack.
type PlanFreshGitResponse struct{}

// DeliverFreshGitRequest delivers the fresh Git token 2 completion.
type DeliverFreshGitRequest struct{}

// DeliverFreshGitResponse is an empty ack.
type DeliverFreshGitResponse struct{}

// OnGitTaskResultRequest delivers an out-of-turn Git completion.
type OnGitTaskResultRequest struct{}

// OnGitTaskResultResponse is an empty ack.
type OnGitTaskResultResponse struct{}

// StartMergeRequest starts a merge ticket on the merge host.
type StartMergeRequest struct{}

// StartMergeResponse is an empty ack.
type StartMergeResponse struct{}

// MergeFinishRequest enqueues one bounded outbox head for the active merge ticket.
type MergeFinishRequest struct {
	Head string
}

// MergeFinishResponse is an empty ack.
type MergeFinishResponse struct{}

// ResetMergeHostRequest advances the merge host epoch, superseding the ticket.
type ResetMergeHostRequest struct{}

// ResetMergeHostResponse is an empty ack.
type ResetMergeHostResponse struct{}

// DeliverRequest delivers one bounded outbox head to RunActor.
type DeliverRequest struct {
	Head string
}

// DeliverResponse is an empty ack.
type DeliverResponse struct{}

// LoseAckRequest drops the acknowledgement for one delivered outbox head.
type LoseAckRequest struct {
	Head string
}

// LoseAckResponse is an empty ack.
type LoseAckResponse struct{}

// AckRequest acknowledges one delivered outbox head.
type AckRequest struct {
	Head string
}

// AckResponse is an empty ack.
type AckResponse struct{}

// DuplicateAckRequest delivers a duplicate ack for one already-acked head.
type DuplicateAckRequest struct {
	Head string
}

// DuplicateAckResponse is an empty ack.
type DuplicateAckResponse struct{}

// AdvanceMergeSourceRequest advances the independent merge source epoch once.
type AdvanceMergeSourceRequest struct{}

// AdvanceMergeSourceResponse is an empty ack.
type AdvanceMergeSourceResponse struct{}

// RunPauseGitMergeDomain is the pure decision interface of this TLA-only
// model; every transition is specified directly in the control projection.
type RunPauseGitMergeDomain interface {
	actorspec.Domain
}

// OnStartWork starts a worker and plans its Git operation, capturing the
// epoch and generation that authorize a later completion.
//
//sofa:rpc method=StartWork req=StartWorkRequest resp=*StartWorkResponse
func OnStartWork(s *actorspec.Ctx, ctrl *RunPauseGitMergeCtrl, dom RunPauseGitMergeDomain, req StartWorkRequest) *StartWorkResponse {
	s.Require(ctrl.RunStatus == "RUNNING")
	s.Require(!ctrl.Resumed)
	s.Require(!ctrl.NodeActive)
	ctrl.NodeActive = true
	ctrl.GitPending = 1
	ctrl.GitDelivery = 1
	ctrl.CapturedGitEpoch = ctrl.GitEpoch
	ctrl.CapturedGitGeneration = ctrl.Generation
	ctrl.GitPublishedStale = false
	return &StartWorkResponse{}
}

// OnAdvanceGitEpoch advances the node execution epoch while a Git operation is
// in flight, superseding the captured epoch of an older completion.
//
//sofa:rpc method=AdvanceGitEpoch req=AdvanceGitEpochRequest resp=*AdvanceGitEpochResponse
func OnAdvanceGitEpoch(s *actorspec.Ctx, ctrl *RunPauseGitMergeCtrl, dom RunPauseGitMergeDomain, req AdvanceGitEpochRequest) *AdvanceGitEpochResponse {
	s.Require(ctrl.GitEpoch < 1)
	s.Require(ctrl.GitPending != 0 || ctrl.GitDelivery != 0)
	ctrl.GitEpoch = ctrl.GitEpoch + 1
	return &AdvanceGitEpochResponse{}
}

// OnAdvanceGitGeneration advances the same-epoch publication generation while a
// Git operation is in flight, superseding the captured generation.
//
//sofa:rpc method=AdvanceGitGeneration req=AdvanceGitGenerationRequest resp=*AdvanceGitGenerationResponse
func OnAdvanceGitGeneration(s *actorspec.Ctx, ctrl *RunPauseGitMergeCtrl, dom RunPauseGitMergeDomain, req AdvanceGitGenerationRequest) *AdvanceGitGenerationResponse {
	s.Require(ctrl.Generation < 1)
	s.Require(ctrl.GitPending != 0 || ctrl.GitDelivery != 0)
	ctrl.Generation = ctrl.Generation + 1
	return &AdvanceGitGenerationResponse{}
}

// OnPauseRun enters PAUSING through the requested entry path. Cooperative and
// grace pauses have no active-worker precondition, so merge-only and idle runs
// may pause; immediate pause may also escalate an active PAUSING run.
//
//sofa:rpc method=PauseRun req=PauseRunRequest resp=*PauseRunResponse
func OnPauseRun(s *actorspec.Ctx, ctrl *RunPauseGitMergeCtrl, dom RunPauseGitMergeDomain, req PauseRunRequest) *PauseRunResponse {
	s.Require(ctrl.RunStatus == "RUNNING" || (ctrl.RunStatus == "PAUSING" && req.Mode == "IMMEDIATE"))
	s.Require(!ctrl.Resumed)
	ctrl.RunStatus = "PAUSING"
	ctrl.PauseMode = req.Mode
	s.ScheduleReminder("run-pause-reconcile", time.Minute, 0)
	return &PauseRunResponse{}
}

// OnExpireGrace expires the finite cooperative pause grace deadline, escalating
// the pause to forced settlement.
//
//sofa:rpc method=ExpireGrace req=ExpireGraceRequest resp=*ExpireGraceResponse
func OnExpireGrace(s *actorspec.Ctx, ctrl *RunPauseGitMergeCtrl, dom RunPauseGitMergeDomain, req ExpireGraceRequest) *ExpireGraceResponse {
	s.Require(ctrl.RunStatus == "PAUSING")
	s.Require(ctrl.PauseMode == "GRACE")
	ctrl.PauseMode = "IMMEDIATE"
	return &ExpireGraceResponse{}
}

// OnNodeHandIn reports that the active node handed in its pause.
//
//sofa:rpc method=NodeHandIn req=NodeHandInRequest resp=*NodeHandInResponse
func OnNodeHandIn(s *actorspec.Ctx, ctrl *RunPauseGitMergeCtrl, dom RunPauseGitMergeDomain, req NodeHandInRequest) *NodeHandInResponse {
	s.Require(ctrl.RunStatus == "PAUSING")
	s.Require(ctrl.NodeActive)
	ctrl.NodeActive = false
	return &NodeHandInResponse{}
}

// OnQueueResume queues a ResumeRun while the run is PAUSING.
//
//sofa:rpc method=QueueResume req=QueueResumeRequest resp=*QueueResumeResponse
func OnQueueResume(s *actorspec.Ctx, ctrl *RunPauseGitMergeCtrl, dom RunPauseGitMergeDomain, req QueueResumeRequest) *QueueResumeResponse {
	s.Require(ctrl.RunStatus == "PAUSING")
	s.Require(!ctrl.ResumeQueued)
	ctrl.ResumeQueued = true
	return &QueueResumeResponse{}
}

// OnReconcilePause settles cooperative PAUSING into PAUSED once no node or
// merge ticket owns work. Settlement revokes the pending Git token so a queued
// resume cannot let an old token publish into the resumed node, publishes the
// durable resume wake, and preserves every accepted outbox head and rework
// deduplication witness.
//
//sofa:rpc method=ReconcilePause req=ReconcilePauseRequest resp=*ReconcilePauseResponse reminder=run-pause-reconcile
func OnReconcilePause(s *actorspec.Ctx, ctrl *RunPauseGitMergeCtrl, dom RunPauseGitMergeDomain, req ReconcilePauseRequest) *ReconcilePauseResponse {
	s.Require(ctrl.RunStatus == "PAUSING")
	s.Require(ctrl.PauseMode == "COOPERATIVE" || ctrl.PauseMode == "GRACE")
	s.Require(!ctrl.NodeActive && !ctrl.MergeActive)
	ctrl.RunStatus = "PAUSED"
	ctrl.ResumeWake = ctrl.ResumeQueued
	ctrl.GitPending = 0
	ctrl.PauseMode = "NONE"
	s.ScheduleReminder("run-resume-wake", time.Minute, 0)
	return &ReconcilePauseResponse{}
}

// OnForceSettlePause settles immediate or grace-expired PAUSING into PAUSED even
// while node or merge deliveries are outstanding. It revokes the pending Git
// token, fences in-flight merge tickets, and preserves the outbox heads and
// accepted rework identity for idempotent replay and acknowledgement.
//
//sofa:rpc method=ForceSettlePause req=ForceSettlePauseRequest resp=*ForceSettlePauseResponse reminder=run-pause-reconcile
func OnForceSettlePause(s *actorspec.Ctx, ctrl *RunPauseGitMergeCtrl, dom RunPauseGitMergeDomain, req ForceSettlePauseRequest) *ForceSettlePauseResponse {
	s.Require(ctrl.RunStatus == "PAUSING")
	s.Require(ctrl.PauseMode == "IMMEDIATE")
	ctrl.RunStatus = "PAUSED"
	ctrl.ResumeWake = ctrl.ResumeQueued
	ctrl.GitPending = 0
	ctrl.NodeActive = false
	ctrl.MergeActive = false
	ctrl.ForcePaused = true
	ctrl.MergeAppliedStale = false
	ctrl.PauseMode = "NONE"
	s.ScheduleReminder("run-resume-wake", time.Minute, 0)
	return &ForceSettlePauseResponse{}
}

// OnConsumeResumeWake commits a queued resume to RUNNING.
//
//sofa:rpc method=ConsumeResumeWake req=ConsumeResumeWakeRequest resp=*ConsumeResumeWakeResponse reminder=run-resume-wake
func OnConsumeResumeWake(s *actorspec.Ctx, ctrl *RunPauseGitMergeCtrl, dom RunPauseGitMergeDomain, req ConsumeResumeWakeRequest) *ConsumeResumeWakeResponse {
	s.Require(ctrl.RunStatus == "PAUSED")
	s.Require(ctrl.ResumeQueued)
	s.Require(ctrl.ResumeWake)
	ctrl.RunStatus = "RUNNING"
	ctrl.Resumed = true
	ctrl.ResumeQueued = false
	ctrl.ResumeWake = false
	return &ConsumeResumeWakeResponse{}
}

// OnPlanFreshGit plans a fresh Git operation after a resume, capturing the
// current epoch/generation for fresh token 2.
//
//sofa:rpc method=PlanFreshGit req=PlanFreshGitRequest resp=*PlanFreshGitResponse
func OnPlanFreshGit(s *actorspec.Ctx, ctrl *RunPauseGitMergeCtrl, dom RunPauseGitMergeDomain, req PlanFreshGitRequest) *PlanFreshGitResponse {
	s.Require(ctrl.Resumed)
	s.Require(ctrl.GitPending == 0)
	s.Require(ctrl.GitPublished != 2)
	ctrl.GitPending = 2
	ctrl.CapturedGitEpoch = ctrl.GitEpoch
	ctrl.CapturedGitGeneration = ctrl.Generation
	return &PlanFreshGitResponse{}
}

// OnDeliverFreshGit delivers the fresh Git token 2 completion into the
// out-of-turn result path.
//
//sofa:rpc method=DeliverFreshGit req=DeliverFreshGitRequest resp=*DeliverFreshGitResponse
func OnDeliverFreshGit(s *actorspec.Ctx, ctrl *RunPauseGitMergeCtrl, dom RunPauseGitMergeDomain, req DeliverFreshGitRequest) *DeliverFreshGitResponse {
	s.Require(ctrl.GitPending == 2)
	s.Require(ctrl.GitDelivery == 0)
	ctrl.GitDelivery = 2
	return &DeliverFreshGitResponse{}
}

// OnGitTaskResult handles an out-of-turn Git completion. It publishes only
// when the run is not PAUSED, the pending token still matches the delivery,
// and the captured epoch/generation still match the authoritative node. A
// stale publication is recorded independently so removing any guard violates
// the stale-callback invariant.
//
//sofa:rpc method=OnGitTaskResult req=OnGitTaskResultRequest resp=*OnGitTaskResultResponse
func OnGitTaskResult(s *actorspec.Ctx, ctrl *RunPauseGitMergeCtrl, dom RunPauseGitMergeDomain, req OnGitTaskResultRequest) *OnGitTaskResultResponse {
	s.Require(ctrl.GitDelivery != 0)
	if ctrl.RunStatus != "PAUSED" && ctrl.GitPending == ctrl.GitDelivery &&
		ctrl.CapturedGitEpoch == ctrl.GitEpoch && ctrl.CapturedGitGeneration == ctrl.Generation {
		ctrl.GitPublished = ctrl.GitDelivery
		ctrl.GitPublishedStale = ctrl.RunStatus == "PAUSED" || ctrl.GitPending != ctrl.GitDelivery ||
			ctrl.CapturedGitEpoch != ctrl.GitEpoch || ctrl.CapturedGitGeneration != ctrl.Generation ||
			(ctrl.Resumed && ctrl.GitDelivery == 1)
		ctrl.GitDelivery = 0
		ctrl.GitPending = 0
	} else {
		ctrl.GitPublishedStale = false
		if ctrl.GitPending == ctrl.GitDelivery {
			ctrl.GitPending = 0
		}
		ctrl.GitDelivery = 0
	}
	return &OnGitTaskResultResponse{}
}

// OnStartMerge starts a merge ticket on the merge host at the current host and
// independent source epochs.
//
//sofa:rpc method=StartMerge req=StartMergeRequest resp=*StartMergeResponse
func OnStartMerge(s *actorspec.Ctx, ctrl *RunPauseGitMergeCtrl, dom RunPauseGitMergeDomain, req StartMergeRequest) *StartMergeResponse {
	s.Require(ctrl.RunStatus == "RUNNING")
	s.Require(!ctrl.Resumed)
	s.Require(!ctrl.MergeActive)
	ctrl.MergeActive = true
	ctrl.TicketEpoch = ctrl.MergeEpoch
	ctrl.TicketSourceEpoch = ctrl.MergeSourceEpoch
	ctrl.MergeAppliedStale = false
	ctrl.ForcePaused = false
	return &StartMergeResponse{}
}

// OnMergeFinish records that the active merge ticket finished and enqueued one
// bounded outbox head. Head A carries the rework source result. The head is
// stamped with the ticket's immutable host/source epochs and appended to the
// single authoritative head-of-line sender queue. The generic generated
// outbox/network channel is intentionally unused: it dequeues on delivery
// rather than on a matching durable acknowledgement, so the control projection
// carries the only sender queue and retires a head only in OnAck.
//
//sofa:rpc method=MergeFinish req=MergeFinishRequest resp=*MergeFinishResponse
func OnMergeFinish(s *actorspec.Ctx, ctrl *RunPauseGitMergeCtrl, dom RunPauseGitMergeDomain, req MergeFinishRequest) *MergeFinishResponse {
	s.Require(ctrl.MergeActive)
	s.Require(actorspec.MapGet(ctrl.OutboxState, req.Head) == "NONE" || actorspec.MapGet(ctrl.OutboxState, req.Head) == "ACKED")
	ctrl.SenderQueue = actorspec.SeqAppend(ctrl.SenderQueue, req.Head)
	actorspec.MapSet(&ctrl.OutboxState, req.Head, "PENDING")
	actorspec.MapSet(&ctrl.OutboxAccepted, req.Head, true)
	actorspec.MapSet(&ctrl.OutboxEpoch, req.Head, ctrl.TicketEpoch)
	actorspec.MapSet(&ctrl.OutboxSourceEpoch, req.Head, ctrl.TicketSourceEpoch)
	actorspec.MapSet(&ctrl.OutboxDeliveries, req.Head, 0)
	return &MergeFinishResponse{}
}

// OnResetMergeHost advances the merge host epoch, superseding the ticket while
// an outbox head is still pending.
//
//sofa:rpc method=ResetMergeHost req=ResetMergeHostRequest resp=*ResetMergeHostResponse
func OnResetMergeHost(s *actorspec.Ctx, ctrl *RunPauseGitMergeCtrl, dom RunPauseGitMergeDomain, req ResetMergeHostRequest) *ResetMergeHostResponse {
	s.Require(ctrl.RunStatus == "RUNNING")
	s.Require(ctrl.MergeActive)
	s.Require(!ctrl.ForcePaused)
	s.Require(ctrl.MergeEpoch < 1)
	s.Require(actorspec.MapGet(ctrl.OutboxState, "A") == "PENDING" || actorspec.MapGet(ctrl.OutboxState, "B") == "PENDING")
	ctrl.MergeActive = false
	ctrl.MergeEpoch = ctrl.MergeEpoch + 1
	ctrl.MergeAppliedStale = false
	return &ResetMergeHostResponse{}
}

// OnDeliver delivers the head of the authoritative sender queue to RunActor.
// The rework source result (head A) is applied only when the head's immutable
// host epoch, independent source epoch, forced-pause fence, and pause state all
// allow it. A replay of the already-accepted rework head A must not charge the
// rework budget or advance the source again. Delivering a stale head from a
// superseded ticket never clears the active ownership of a newer ticket.
//
//sofa:rpc method=Deliver req=DeliverRequest resp=*DeliverResponse
func OnDeliver(s *actorspec.Ctx, ctrl *RunPauseGitMergeCtrl, dom RunPauseGitMergeDomain, req DeliverRequest) *DeliverResponse {
	s.Require(actorspec.MapGet(ctrl.OutboxState, req.Head) == "PENDING")
	s.Require(actorspec.SeqLen(ctrl.SenderQueue) > 0 && actorspec.SeqHead(ctrl.SenderQueue) == req.Head)
	if actorspec.MapGet(ctrl.OutboxEpoch, req.Head) == ctrl.MergeEpoch &&
		actorspec.MapGet(ctrl.OutboxSourceEpoch, req.Head) == ctrl.MergeSourceEpoch &&
		!ctrl.ForcePaused && ctrl.RunStatus != "PAUSED" {
		if req.Head == "A" && ctrl.ReworkState == "NONE" {
			ctrl.ReworkState = "A_PENDING"
			ctrl.ReworkCount = ctrl.ReworkCount + 1
		}
		ctrl.MergeAppliedStale = actorspec.MapGet(ctrl.OutboxEpoch, req.Head) != ctrl.MergeEpoch ||
			actorspec.MapGet(ctrl.OutboxSourceEpoch, req.Head) != ctrl.MergeSourceEpoch ||
			ctrl.ForcePaused || ctrl.RunStatus == "PAUSED"
		if ctrl.MergeActive && actorspec.MapGet(ctrl.OutboxEpoch, req.Head) == ctrl.TicketEpoch &&
			actorspec.MapGet(ctrl.OutboxSourceEpoch, req.Head) == ctrl.TicketSourceEpoch {
			ctrl.MergeActive = false
		}
		actorspec.MapSet(&ctrl.OutboxDeliveries, req.Head, actorspec.MapGet(ctrl.OutboxDeliveries, req.Head)+1)
		actorspec.MapSet(&ctrl.OutboxState, req.Head, "DELIVERED")
	} else {
		ctrl.MergeAppliedStale = false
		actorspec.MapSet(&ctrl.OutboxDeliveries, req.Head, actorspec.MapGet(ctrl.OutboxDeliveries, req.Head)+1)
		actorspec.MapSet(&ctrl.OutboxState, req.Head, "DELIVERED")
	}
	return &DeliverResponse{}
}

// OnLoseAck drops the acknowledgement for one delivered outbox head, leaving
// the accepted head pending and retryable.
//
//sofa:rpc method=LoseAck req=LoseAckRequest resp=*LoseAckResponse
func OnLoseAck(s *actorspec.Ctx, ctrl *RunPauseGitMergeCtrl, dom RunPauseGitMergeDomain, req LoseAckRequest) *LoseAckResponse {
	s.Require(actorspec.MapGet(ctrl.OutboxState, req.Head) == "DELIVERED")
	actorspec.MapSet(&ctrl.OutboxState, req.Head, "PENDING")
	return &LoseAckResponse{}
}

// OnAck retires the head of the authoritative sender queue only with its
// matching durable acknowledgement. A duplicate ack for an already-retired head
// is handled by OnDuplicateAck and cannot remove any later head.
//
//sofa:rpc method=Ack req=AckRequest resp=*AckResponse
func OnAck(s *actorspec.Ctx, ctrl *RunPauseGitMergeCtrl, dom RunPauseGitMergeDomain, req AckRequest) *AckResponse {
	s.Require(actorspec.MapGet(ctrl.OutboxState, req.Head) == "DELIVERED")
	s.Require(actorspec.SeqLen(ctrl.SenderQueue) > 0 && actorspec.SeqHead(ctrl.SenderQueue) == req.Head)
	actorspec.MapSet(&ctrl.OutboxState, req.Head, "ACKED")
	ctrl.SenderQueue = actorspec.SeqTail(ctrl.SenderQueue)
	return &AckResponse{}
}

// OnDuplicateAck observes a duplicate ack for one already-acked head. It must
// leave every other pending head untouched.
//
//sofa:rpc method=DuplicateAck req=DuplicateAckRequest resp=*DuplicateAckResponse
func OnDuplicateAck(s *actorspec.Ctx, ctrl *RunPauseGitMergeCtrl, dom RunPauseGitMergeDomain, req DuplicateAckRequest) *DuplicateAckResponse {
	s.Require(actorspec.MapGet(ctrl.OutboxState, req.Head) == "ACKED")
	return &DuplicateAckResponse{}
}

// OnAdvanceMergeSource advances the independent merge source epoch once for the
// accepted rework source. Replaying the same rework head must not advance it a
// second time.
//
//sofa:rpc method=AdvanceMergeSource req=AdvanceMergeSourceRequest resp=*AdvanceMergeSourceResponse
func OnAdvanceMergeSource(s *actorspec.Ctx, ctrl *RunPauseGitMergeCtrl, dom RunPauseGitMergeDomain, req AdvanceMergeSourceRequest) *AdvanceMergeSourceResponse {
	s.Require(ctrl.ReworkState == "A_PENDING")
	s.Require(ctrl.MergeSourceEpoch < 2)
	ctrl.MergeSourceEpoch = ctrl.MergeSourceEpoch + 1
	ctrl.ReworkState = "A_ADVANCED"
	ctrl.MergeAppliedStale = false
	return &AdvanceMergeSourceResponse{}
}

// Inv_PauseGitMergeRejectsStaleCallbacks asserts that no stale Git publication
// or stale merge result is ever admitted.
//
//sofa:invariant
func Inv_PauseGitMergeRejectsStaleCallbacks(ctrl *RunPauseGitMergeCtrl) bool {
	return !ctrl.GitPublishedStale && !ctrl.MergeAppliedStale
}

// Inv_PauseGitMergePreservesResumeWake asserts that a paused run with a queued
// resume always retains its durable resume wake until it is consumed.
//
//sofa:invariant
func Inv_PauseGitMergePreservesResumeWake(ctrl *RunPauseGitMergeCtrl) bool {
	return actorspec.Implies(
		ctrl.RunStatus == "PAUSED" && ctrl.ResumeQueued,
		ctrl.ResumeWake,
	)
}

// Inv_PauseGitMergePreservesOutbox asserts that an accepted outbox head is
// never dropped back to NONE without retirement, and that every accepted head
// which has not been retired by its matching acknowledgement remains in the
// single authoritative head-of-line sender queue. Pause settlement, delivery,
// and duplicate acknowledgements therefore cannot discard an unacknowledged
// head or reorder another pending head ahead of it.
//
//sofa:invariant
func Inv_PauseGitMergePreservesOutbox(ctrl *RunPauseGitMergeCtrl) bool {
	return actorspec.Implies(
		actorspec.MapGet(ctrl.OutboxAccepted, "A"),
		actorspec.MapGet(ctrl.OutboxState, "A") != "NONE",
	) && actorspec.Implies(
		actorspec.MapGet(ctrl.OutboxAccepted, "B"),
		actorspec.MapGet(ctrl.OutboxState, "B") != "NONE",
	) && actorspec.Implies(
		actorspec.MapGet(ctrl.OutboxAccepted, "A") && actorspec.MapGet(ctrl.OutboxState, "A") != "ACKED",
		actorspec.SeqHas(ctrl.SenderQueue, "A"),
	) && actorspec.Implies(
		actorspec.MapGet(ctrl.OutboxAccepted, "B") && actorspec.MapGet(ctrl.OutboxState, "B") != "ACKED",
		actorspec.SeqHas(ctrl.SenderQueue, "B"),
	) && actorspec.SeqForAll(ctrl.SenderQueue, func(head string) bool {
		return actorspec.MapGet(ctrl.OutboxState, head) != "ACKED"
	})
}

// Inv_PauseGitMergeReworkDedup asserts that the rework budget is charged at
// most once and the accepted source advancement runs at most once.
//
//sofa:invariant
func Inv_PauseGitMergeReworkDedup(ctrl *RunPauseGitMergeCtrl) bool {
	return ctrl.ReworkCount <= 1 &&
		actorspec.Implies(ctrl.ReworkState == "NONE", ctrl.ReworkCount == 0) &&
		actorspec.Implies(ctrl.ReworkState != "NONE", ctrl.ReworkCount >= 1) &&
		actorspec.Implies(ctrl.ReworkState == "A_PENDING", ctrl.MergeSourceEpoch == 0) &&
		actorspec.Implies(ctrl.ReworkState == "A_ADVANCED", ctrl.MergeSourceEpoch == 1)
}

// Live_PauseGitMergeNoStrandedPausing asserts that a PAUSING run with no active
// node or merge ticket is never stranded.
//
//sofa:liveness
func Live_PauseGitMergeNoStrandedPausing(ctrl *RunPauseGitMergeCtrl) bool {
	return actorspec.Always(actorspec.Implies(
		actorspec.Always(ctrl.RunStatus == "PAUSING" && !ctrl.NodeActive && !ctrl.MergeActive),
		actorspec.Eventually(ctrl.RunStatus != "PAUSING"),
	))
}

// Live_PauseGitMergeConsumesResumeWake asserts that a paused run with a queued
// resume eventually consumes its durable resume wake.
//
//sofa:liveness
func Live_PauseGitMergeConsumesResumeWake(ctrl *RunPauseGitMergeCtrl) bool {
	return actorspec.LeadsTo(
		ctrl.RunStatus == "PAUSED" && ctrl.ResumeQueued,
		ctrl.Resumed,
	)
}
