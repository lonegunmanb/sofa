// Package tlamin is the minimal TLA+ fixture the //go:build formal tests run
// through the real containerised TLC model checker. Its state space is
// deliberately tiny (two tickets, two queue slots, one epoch rotation) so
// safety and liveness checking finishes in seconds, while still containing
// the two lines the negative controls delete:
//
//	func OnRetryReminder(...) { s.Require(rem.Epoch == ctrl.Epoch) ... }
//	func OnTryDispatch(...)   { ... s.WakeSelf("TryDispatch", "slot_expired") }
package tlamin

import "github.com/lonegunmanb/sofa/internal/actorspec"

//sofa:actor name=SlotActor type=SlotActor package=tlamin domain_type=SlotDomain
//tla:model_set Tickets = {t1, t2}
//tla:model_set Workers = {w1}
//tla:bound MaxQueue = 2
//tla:bound MaxEpoch = 1
//tla:bound MaxSubscribedEpoch = 1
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

// DispatchRequest asks the actor to dispatch the queue head.
type DispatchRequest struct {
	Reason string
}

// DispatchResponse reports the dispatch outcome.
type DispatchResponse struct {
	Dispatched bool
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

// DispatchOutcome values.
const (
	DispatchPending DispatchOutcome = "pending"
	DispatchClaimed DispatchOutcome = "claimed"
	DispatchExpired DispatchOutcome = "expired"
)

// SlotCtrl is the orthogonal control-state snapshot.
type SlotCtrl struct {
	Queue           []string         `tla:"kind=Seq, elem=TicketID, desc=FIFO dispatch queue" json:"queue,omitempty"`
	Tickets         map[string]Lease `tla:"kind=Map, elem=TicketID, desc=Lease map" json:"tickets,omitempty"`
	Closed          bool             `tla:"kind=Scalar, desc=Closed flag" json:"closed,omitempty"`
	Epoch           uint64           `tla:"kind=Scalar, desc=Epoch generation" json:"epoch,omitempty"`
	SubscribedEpoch uint64           `tla:"kind=Scalar, desc=Subscribed generation" json:"subscribed_epoch,omitempty"`
}

// SlotDomain is the pure decision core.
type SlotDomain interface {
	actorspec.Domain
	Classify(queueDepth int) DispatchOutcome
}

// SlotEffects is the boundary call surface.
type SlotEffects interface {
	actorspec.Effects
	//tla:rpc target=WorkerPool.ClaimSlot
	ClaimSlot(ticketID string) bool
}

//sofa:rpc method=EnqueueCandidate req=EnqueueRequest resp=EnqueueResponse
func OnEnqueueCandidate(s *actorspec.Ctx, ctrl *SlotCtrl, dom SlotDomain, fx SlotEffects, req EnqueueRequest) EnqueueResponse {
	s.Require(!ctrl.Closed)
	ctrl.Queue = actorspec.SeqAppend(ctrl.Queue, req.TicketID)
	s.WakeSelf("TryDispatch", "candidate_enqueued")
	return EnqueueResponse{TicketID: req.TicketID}
}

//sofa:rpc method=TryDispatch req=DispatchRequest resp=DispatchResponse
func OnTryDispatch(s *actorspec.Ctx, ctrl *SlotCtrl, dom SlotDomain, fx SlotEffects, req DispatchRequest) DispatchResponse {
	s.SingleFlight()
	s.Require(len(ctrl.Queue) > 0)
	ticketID := actorspec.PinID(ctrl.Queue[0])
	outcome := actorspec.Eval[DispatchOutcome](dom.Classify(len(ctrl.Queue)))
	switch outcome {
	case DispatchPending:
		// The queue is not ready yet; re-arm the retry so the turn is never
		// left parked with work outstanding.
		s.WakeSelf("TryDispatch", "slot_pending")
		return DispatchResponse{Dispatched: false}
	case DispatchClaimed:
		if fx.ClaimSlot(ticketID) {
			ctrl.Queue = actorspec.SeqRemove(ctrl.Queue, ticketID)
		}
		s.Emit("slot", "SlotActor", ticketID, "DispatchClaimed")
		s.WakeSelf("TryDispatch", "slot_claimed")
		return DispatchResponse{Dispatched: true}
	case DispatchExpired:
		ctrl.Queue = actorspec.SeqRemove(ctrl.Queue, ticketID)
		s.WakeSelf("TryDispatch", "slot_expired")
		return DispatchResponse{Dispatched: false}
	}
	return DispatchResponse{Dispatched: false}
}

//sofa:rpc method=OnRetryReminder req=RetryReminder resp=ReminderAck reminder=slot-retry
func OnRetryReminder(s *actorspec.Ctx, ctrl *SlotCtrl, dom SlotDomain, fx SlotEffects, rem RetryReminder) ReminderAck {
	s.Require(rem.Epoch == ctrl.Epoch)
	ctrl.SubscribedEpoch = rem.Epoch
	return ReminderAck{Accepted: true}
}

//sofa:rpc method=RotateEpoch req=DispatchRequest resp=DispatchResponse
func RotateEpoch(s *actorspec.Ctx, ctrl *SlotCtrl, dom SlotDomain, fx SlotEffects, req DispatchRequest) DispatchResponse {
	s.Require(!ctrl.Closed)
	next := ctrl.Epoch + 1
	s.ScheduleReminder("slot-retry", 30, ctrl.Epoch)
	ctrl.Epoch = next
	ctrl.SubscribedEpoch = next
	return DispatchResponse{Dispatched: true}
}

// Inv_SubscriptionCurrent asserts the actor never subscribes to a stale epoch.
func Inv_SubscriptionCurrent(ctrl *SlotCtrl) bool {
	return ctrl.SubscribedEpoch == ctrl.Epoch
}

// Inv_QueueBounded asserts the dispatch queue never exceeds the model bound.
func Inv_QueueBounded(ctrl *SlotCtrl) bool {
	return len(ctrl.Queue) <= 2
}
