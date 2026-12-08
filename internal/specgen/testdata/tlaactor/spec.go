// Package tlaactor is the TLA+ backend golden fixture. It exercises every
// construct the TLA+ translator must model: the explicit sf_<act>_wake wake
// bit, head-ordered consuming outbox/network channels, bounded range function
// comprehensions, the probe channel and the zero-ABA generation canonicaliser.
//
// This fixture is only consumed by gen_tla_test.go: it is deliberately too
// large for TLC to exhaust, so the //go:build formal negative controls use the
// minimal testdata/tlamin fixture instead.
package tlaactor

import (
	"time"

	"github.com/lonegunmanb/sofa/internal/actorspec"
)

//sofa:actor name=RegistryActor type=RegistryActor package=tlaactor domain_type=RegistryDomain
//tla:model_set Tickets = {t1, t2}
//tla:model_set Workers = {w1, w2}
//tla:bound MaxQueue = 2
//tla:bound MaxEpoch = 2
//tla:bound MaxSubscribedEpoch = 2
//tla:bound MaxNonce = 3
//tla:bound MaxDrainEpoch = 2
//tla:bound MaxAttempts = 1

// Lease is one claim held by a worker.
type Lease struct {
	TicketID string
	WorkerID string
	Attempts int
}

// EnqueueRequest asks the actor to queue one candidate.
type EnqueueRequest struct {
	TicketID string
}

// EnqueueResponse acknowledges the enqueue.
type EnqueueResponse struct {
	TicketID string
}

// WorkerDeadEvent reports a drained worker.
type WorkerDeadEvent struct {
	WorkerID string
}

// WorkerDeadAck acknowledges the dead-worker sweep.
type WorkerDeadAck struct {
	Requeued bool
}

// DispatchRequest asks the actor to dispatch the queue head.
type DispatchRequest struct {
	Reason string
}

// DispatchResponse reports the dispatch outcome.
type DispatchResponse struct {
	Dispatched bool
}

// HeartbeatRequest reports one worker liveness ping.
type HeartbeatRequest struct {
	WorkerID string
}

// HeartbeatAck acknowledges the heartbeat.
type HeartbeatAck struct {
	Probed bool
}

// ProbeResultRequest reports the outcome of one dispatched probe.
type ProbeResultRequest struct {
	WorkerID string
	Nonce    uint64
}

// ProbeResultAck acknowledges the probe report.
type ProbeResultAck struct {
	Accepted bool
}

// DrainRequest starts or finishes a drain cycle.
type DrainRequest struct {
	DelaySeconds int
}

// DrainAck acknowledges the drain transition.
type DrainAck struct {
	Phase string
}

// RetryReminder is the durable reminder payload delivered back to the actor.
type RetryReminder struct {
	Name  string
	Epoch uint64
}

// ReminderAck acknowledges one reminder delivery.
type ReminderAck struct {
	Accepted bool
}

// DispatchOutcome is the total domain verdict enum.
type DispatchOutcome string

// DispatchOutcome values. Every value must be handled by an actorspec.Eval switch.
const (
	DispatchPending DispatchOutcome = "pending"
	DispatchClaimed DispatchOutcome = "claimed"
	DispatchExpired DispatchOutcome = "expired"
)

// RegistryCtrl is the orthogonal control-state snapshot.
type RegistryCtrl struct {
	Queue           []string          `tla:"kind=Seq, elem=TicketID, desc=FIFO dispatch queue" json:"queue,omitempty"`
	Tickets         map[string]Lease  `tla:"kind=Map, elem=TicketID, desc=Lease map" json:"tickets,omitempty"`
	Closed          bool              `tla:"kind=Scalar, desc=Closed flag" json:"closed,omitempty"`
	Epoch           uint64            `tla:"kind=Scalar, desc=Epoch generation" json:"epoch,omitempty"`
	SubscribedEpoch uint64            `tla:"kind=Scalar, desc=Subscribed generation" json:"subscribed_epoch,omitempty"`
	WorkerStatus    map[string]string `tla:"kind=Map, elem=WorkerID, values={NONE,HEALTHY,DEAD}, desc=Worker health" json:"worker_status,omitempty"`
	Nonce           map[string]uint64 `tla:"kind=Map, elem=WorkerID, desc=Probe nonce" json:"nonce,omitempty"`
	DrainPhase      string            `tla:"kind=Scalar, values={IDLE,DRAINING}, desc=Drain phase" json:"drain_phase,omitempty"`
	DrainEpoch      uint64            `tla:"kind=Scalar, desc=Drain generation" json:"drain_epoch,omitempty"`
}

// RegistryDomain is the pure decision core.
type RegistryDomain interface {
	actorspec.Domain
	Classify(queueDepth int) DispatchOutcome
}

// RegistryEffects is the boundary call surface.
type RegistryEffects interface {
	actorspec.Effects
	//tla:rpc target=WorkerPool.ClaimSlot
	ClaimSlot(ticketID string) bool
}

//sofa:rpc method=EnqueueCandidate req=EnqueueRequest resp=EnqueueResponse
func OnEnqueueCandidate(s *actorspec.Ctx, ctrl *RegistryCtrl, dom RegistryDomain, fx RegistryEffects, req EnqueueRequest) EnqueueResponse {
	s.Require(!ctrl.Closed)
	ctrl.Queue = actorspec.SeqAppend(ctrl.Queue, req.TicketID)
	s.Emit("intake", "RegistryActor", req.TicketID, "CandidateEnqueued")
	s.WakeSelf("TryDispatch", "candidate_enqueued")
	return EnqueueResponse{TicketID: req.TicketID}
}

//sofa:rpc method=OnWorkerDead req=WorkerDeadEvent resp=WorkerDeadAck
func OnWorkerDead(s *actorspec.Ctx, ctrl *RegistryCtrl, dom RegistryDomain, fx RegistryEffects, req WorkerDeadEvent) WorkerDeadAck {
	for ticketID, lease := range ctrl.Tickets {
		if lease.WorkerID == req.WorkerID {
			actorspec.MapSet(&ctrl.Tickets, ticketID, Lease{TicketID: ticketID, WorkerID: "none", Attempts: lease.Attempts + 1})
		}
	}
	for _, ticketID := range ctrl.Queue {
		s.Emit("sweep", "RegistryActor", ticketID, "TicketRequeued")
	}
	return WorkerDeadAck{Requeued: true}
}

//sofa:rpc method=TryDispatch req=DispatchRequest resp=DispatchResponse retry_reminder=dispatch-retry
func OnTryDispatch(s *actorspec.Ctx, ctrl *RegistryCtrl, dom RegistryDomain, fx RegistryEffects, req DispatchRequest) DispatchResponse {
	s.SingleFlight()
	s.Require(len(ctrl.Queue) > 0)
	ticketID := actorspec.PinID(ctrl.Queue[0])
	outcome := actorspec.Eval[DispatchOutcome](dom.Classify(len(ctrl.Queue)))
	switch outcome {
	case DispatchPending:
		s.BranchRequire(len(ctrl.Queue) == 0)
		return DispatchResponse{Dispatched: false}
	case DispatchClaimed:
		if fx.ClaimSlot(ticketID) {
			ctrl.Queue = actorspec.SeqRemove(ctrl.Queue, ticketID)
		}
		s.WakeSelf("TryDispatch", "slot_claimed")
		return DispatchResponse{Dispatched: true}
	case DispatchExpired:
		ctrl.Queue = actorspec.SeqRemove(ctrl.Queue, ticketID)
		s.WakeSelf("TryDispatch", "slot_expired")
		return DispatchResponse{Dispatched: false}
	}
	return DispatchResponse{Dispatched: false}
}

//sofa:rpc method=OnHeartbeat req=HeartbeatRequest resp=HeartbeatAck
func OnHeartbeat(s *actorspec.Ctx, ctrl *RegistryCtrl, dom RegistryDomain, fx RegistryEffects, req HeartbeatRequest) HeartbeatAck {
	s.Require(!ctrl.Closed)
	if ctrl.WorkerStatus[req.WorkerID] != "HEALTHY" {
		actorspec.MapSet(&ctrl.Nonce, req.WorkerID, ctrl.Nonce[req.WorkerID]+1)
		s.Emit("probe", "RegistryActor", req.WorkerID, "ProbeDispatched")
	}
	actorspec.MapSet(&ctrl.WorkerStatus, req.WorkerID, "HEALTHY")
	return HeartbeatAck{Probed: true}
}

//sofa:rpc method=OnReportProbeResults req=ProbeResultRequest resp=ProbeResultAck
func OnReportProbeResults(s *actorspec.Ctx, ctrl *RegistryCtrl, dom RegistryDomain, fx RegistryEffects, req ProbeResultRequest) ProbeResultAck {
	s.Require(req.Nonce == ctrl.Nonce[req.WorkerID])
	actorspec.MapSet(&ctrl.WorkerStatus, req.WorkerID, "DEAD")
	s.Emit("probe_result", "RegistryActor", req.WorkerID, "ProbeReported")
	return ProbeResultAck{Accepted: true}
}

//sofa:rpc method=OnDrainStart req=DrainRequest resp=DrainAck
func OnDrainStart(s *actorspec.Ctx, ctrl *RegistryCtrl, dom RegistryDomain, fx RegistryEffects, req DrainRequest) DrainAck {
	s.Require(!ctrl.Closed)
	ctrl.DrainPhase = "DRAINING"
	ctrl.DrainEpoch = ctrl.DrainEpoch + 1
	s.ScheduleReminder("drain-ttl", time.Minute, ctrl.DrainEpoch)
	return DrainAck{Phase: ctrl.DrainPhase}
}

//sofa:rpc method=OnDrainFinish req=DrainRequest resp=DrainAck
func OnDrainFinish(s *actorspec.Ctx, ctrl *RegistryCtrl, dom RegistryDomain, fx RegistryEffects, req DrainRequest) DrainAck {
	s.Require(!ctrl.Closed)
	ctrl.DrainPhase = "IDLE"
	s.CancelReminder("drain-ttl")
	return DrainAck{Phase: ctrl.DrainPhase}
}

//sofa:rpc method=OnRetryReminder req=RetryReminder resp=ReminderAck reminder=dispatch-retry
func OnRetryReminder(s *actorspec.Ctx, ctrl *RegistryCtrl, dom RegistryDomain, fx RegistryEffects, rem RetryReminder) ReminderAck {
	s.Require(rem.Epoch == ctrl.Epoch)
	ctrl.SubscribedEpoch = rem.Epoch
	return ReminderAck{Accepted: true}
}

//sofa:rpc method=RotateEpoch req=DispatchRequest resp=DispatchResponse
func RotateEpoch(s *actorspec.Ctx, ctrl *RegistryCtrl, dom RegistryDomain, fx RegistryEffects, req DispatchRequest) DispatchResponse {
	s.Require(!ctrl.Closed)
	next := ctrl.Epoch + 1
	s.ScheduleReminder("dispatch-retry", time.Minute, ctrl.Epoch)
	ctrl.Epoch = next
	ctrl.SubscribedEpoch = next
	return DispatchResponse{Dispatched: true}
}

// Inv_SubscriptionCurrent asserts the actor never subscribes to a stale epoch.
func Inv_SubscriptionCurrent(ctrl *RegistryCtrl) bool {
	return ctrl.SubscribedEpoch == ctrl.Epoch
}

// Inv_QueueBounded asserts the dispatch queue never exceeds the model bound.
func Inv_QueueBounded(ctrl *RegistryCtrl) bool {
	return len(ctrl.Queue) <= 2
}
