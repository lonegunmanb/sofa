// Package dispatchactor is the slice 129b golden code-generation fixture. It
// exercises the compiler capabilities added on top of the slice 125 backend:
// the rich actorspec.DomainResp response threading, the nil-pointer request
// guard, actorspec.Eval[TOut] over an Effects call, a five-argument s.Emit with
// a correlation id and a cross-method s.WakeSelf loopback inside one spec.
package dispatchactor

import (
	"time"

	"github.com/lonegunmanb/sofa/internal/actorspec"
)

//sofa:actor name=DispatchActor type=DispatchActor package=dispatchactor domain_type=DispatchDomain

// ClaimRequest asks the decision core to claim one ticket.
type ClaimRequest struct {
	TicketID string
}

// ClaimResponse reports the rich claim verdict the domain produced.
type ClaimResponse struct {
	Claimed  bool
	TicketID string
	Reason   string
}

// EnqueueRequest asks the actor to queue one candidate.
type EnqueueRequest struct {
	TicketID string
}

// EnqueueResponse acknowledges the enqueue.
type EnqueueResponse struct {
	Queued bool
}

// NotifyRequest drives an action that dereferences its request without a guard.
type NotifyRequest struct {
	Reason string
}

// NotifyResponse acknowledges the notification.
type NotifyResponse struct {
	Accepted bool
}

// DrainRequest asks for one sweep of the pending release set.
type DrainRequest struct {
	Reason string
}

// DrainResponse reports the drained release.
type DrainResponse struct {
	Released bool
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

// ClaimOutcome is the total claim verdict enum of both the Domain and the
// Effects boundary.
type ClaimOutcome string

// ClaimOutcome values. Every value must be handled by an actorspec.Eval switch.
const (
	ClaimPending  ClaimOutcome = "pending"
	ClaimGranted  ClaimOutcome = "granted"
	ClaimDeferred ClaimOutcome = "deferred"
)

// DispatchCtrl is the orthogonal control-state snapshot.
type DispatchCtrl struct {
	Queue    []string          `tla:"kind=Seq, elem=TicketID" json:"queue,omitempty"`
	Claims   map[string]string `tla:"kind=Map, elem={t1,t2}, values={granted,deferred}" json:"claims,omitempty"`
	Pending  []string          `tla:"kind=Set, elem=TicketID" json:"pending,omitempty"`
	InFlight string            `tla:"kind=Scalar" json:"inflight,omitempty"`
	Epoch    uint64            `tla:"kind=Scalar" json:"epoch,omitempty"`
}

// DispatchLogic is the pure decision core. The Go backend synthesizes the
// production boundary from the call sites, so the mutation receives (ctrl,
// deep-copied dom, req) and returns (nextDom, outcome, response, error).
type DispatchLogic interface {
	actorspec.Domain
	Assign(ticketID string) ClaimOutcome
}

// DispatchEffects is the boundary call surface.
type DispatchEffects interface {
	actorspec.Effects
	Attempt(ticketID string) (ClaimOutcome, error)
}

//sofa:rpc method=Claim req=*ClaimRequest resp=*ClaimResponse
func OnClaim(s *actorspec.Ctx, ctrl *DispatchCtrl, dom DispatchLogic, fx DispatchEffects, req *ClaimRequest) *ClaimResponse {
	s.Require(req != nil)
	outcome := actorspec.Eval[ClaimOutcome](dom.Assign(req.TicketID))
	switch outcome {
	case ClaimPending:
		return &ClaimResponse{Claimed: false, TicketID: req.TicketID}
	case ClaimGranted:
		actorspec.MapSet(&ctrl.Claims, req.TicketID, "granted")
		ctrl.InFlight = req.TicketID
	case ClaimDeferred:
		actorspec.MapSet(&ctrl.Claims, req.TicketID, "deferred")
	}
	return actorspec.DomainResp[*ClaimResponse]()
}

//sofa:rpc method=Enqueue req=*EnqueueRequest resp=*EnqueueResponse
func OnEnqueue(s *actorspec.Ctx, ctrl *DispatchCtrl, dom DispatchLogic, fx DispatchEffects, req *EnqueueRequest) *EnqueueResponse {
	s.Require(req != nil)
	ctrl.Queue = actorspec.SeqAppend(ctrl.Queue, req.TicketID)
	actorspec.SetAdd(&ctrl.Pending, req.TicketID)
	s.Emit("intake", "DispatchActor", req.TicketID, "TicketQueued", req.TicketID)
	s.WakeSelf("Drain", "ticket_enqueued")
	return &EnqueueResponse{Queued: true}
}

//sofa:rpc method=Notify req=*NotifyRequest resp=*NotifyResponse
func OnNotify(s *actorspec.Ctx, ctrl *DispatchCtrl, dom DispatchLogic, fx DispatchEffects, req *NotifyRequest) *NotifyResponse {
	ctrl.Epoch = ctrl.Epoch + 1
	s.Emit("notify", "DispatchActor", req.Reason, "Notified")
	return &NotifyResponse{Accepted: true}
}

//sofa:rpc method=Drain req=*DrainRequest resp=*DrainResponse retry_reminder=drain-retry
func OnDrain(s *actorspec.Ctx, ctrl *DispatchCtrl, dom DispatchLogic, fx DispatchEffects, req *DrainRequest) *DrainResponse {
	s.SingleFlight()
	s.Require(len(ctrl.Pending) > 0)
	ticketID := actorspec.PinID(actorspec.SetPeek(ctrl.Pending))
	outcome := actorspec.Eval[ClaimOutcome](fx.Attempt(ticketID))
	switch outcome {
	case ClaimPending:
		s.BranchRequire(len(ctrl.Pending) > 0)
		return &DrainResponse{Released: false}
	case ClaimGranted:
		actorspec.SetDel(&ctrl.Pending, ticketID)
		ctrl.InFlight = ticketID
		if len(ctrl.Pending) > 0 {
			s.WakeSelf("Drain", "slot_released")
		}
		return &DrainResponse{Released: true}
	case ClaimDeferred:
		s.ScheduleReminder("drain-retry", time.Minute)
		return &DrainResponse{Released: false}
	}
	return &DrainResponse{Released: false}
}

//sofa:rpc method=OnRetryReminder req=RetryReminder resp=ReminderAck reminder=drain-retry
func OnRetryReminder(s *actorspec.Ctx, ctrl *DispatchCtrl, dom DispatchLogic, fx DispatchEffects, rem RetryReminder) ReminderAck {
	s.Require(rem.Epoch == ctrl.Epoch)
	ctrl.Epoch = rem.Epoch
	return ReminderAck{Accepted: true}
}
