// Package nibvalid is the nib-local marker-path fixture for the extracted compiler. It
// exercises every supported DSL construct and must produce zero findings.
package nibvalid

import "github.com/lonegunmanb/sofa/nib/actorspec"

//sofa:actor name=MergeActor type=MergeActor package=valid domain_type=MergeDomain
//tla:model_set Tickets = {t1, t2}
//tla:bound MaxEpoch = 2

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

// StateQuery asks for a read-only snapshot.
type StateQuery struct {
	Deep bool
}

// StateSnapshot is the projection returned to operators.
type StateSnapshot struct {
	QueueDepth int
	Closed     bool
}

// MergeOutcome is the total domain verdict enum.
type MergeOutcome string

// MergeOutcome values. Every value must be handled by an actorspec.Eval switch.
const (
	MergePending MergeOutcome = "pending"
	MergeClaimed MergeOutcome = "claimed"
	MergeExpired MergeOutcome = "expired"
)

// MergeCtrl is the orthogonal control-state snapshot.
type MergeCtrl struct {
	Tickets map[string]Lease `tla:"kind=Map, elem={active,expired}, desc=Lease map" json:"tickets,omitempty"`
	Queue   []string         `tla:"kind=Seq, elem=TicketID, desc=FIFO queue" json:"queue,omitempty"`
	Closed  bool             `tla:"kind=Scalar, desc=Closed flag" json:"closed,omitempty"`
}

// MergeDomain is the pure decision core.
type MergeDomain interface {
	actorspec.Domain
	Classify(queueDepth int) MergeOutcome
}

// MergeEffects is the boundary call surface.
type MergeEffects interface {
	actorspec.Effects
	//tla:rpc target=WorkerPool.ClaimSlot
	ClaimSlot(workerID string) bool
}

//sofa:rpc method=EnqueueCandidate req=EnqueueRequest resp=EnqueueResponse
func OnEnqueueCandidate(s *actorspec.Ctx, ctrl *MergeCtrl, dom MergeDomain, fx MergeEffects, req EnqueueRequest) EnqueueResponse {
	s.Require(!ctrl.Closed)
	ctrl.Queue = actorspec.SeqAppend(ctrl.Queue, req.TicketID)
	s.Emit("intake", "MergeActor", req.TicketID, "CandidateEnqueued")
	return EnqueueResponse{TicketID: req.TicketID}
}

//sofa:rpc method=OnWorkerDead req=WorkerDeadEvent resp=WorkerDeadAck
func OnWorkerDead(s *actorspec.Ctx, ctrl *MergeCtrl, dom MergeDomain, fx MergeEffects, req WorkerDeadEvent) WorkerDeadAck {
	for ticketID, lease := range ctrl.Tickets {
		if lease.WorkerID == req.WorkerID {
			actorspec.MapSet(&ctrl.Tickets, ticketID, Lease{TicketID: ticketID, Attempts: lease.Attempts + 1})
		}
	}
	return WorkerDeadAck{Requeued: true}
}

//sofa:rpc method=TryDispatch req=DispatchRequest resp=DispatchResponse
func OnTryDispatch(s *actorspec.Ctx, ctrl *MergeCtrl, dom MergeDomain, fx MergeEffects, req DispatchRequest) DispatchResponse {
	s.SingleFlight()
	s.Require(len(ctrl.Queue) > 0)
	ticketID := actorspec.PinID(ctrl.Queue[0])
	outcome := actorspec.Eval[MergeOutcome](dom.Classify(len(ctrl.Queue)))
	switch outcome {
	case MergePending:
		s.BranchRequire(len(ctrl.Queue) == 0)
		return DispatchResponse{Dispatched: false}
	case MergeClaimed:
		if fx.ClaimSlot(ticketID) {
			ctrl.Queue = actorspec.SeqRemove(ctrl.Queue, ticketID)
		}
		s.WakeSelf("TryDispatch", "slot_claimed")
		return DispatchResponse{Dispatched: true}
	case MergeExpired:
		ctrl.Queue = actorspec.SeqRemove(ctrl.Queue, ticketID)
		return DispatchResponse{Dispatched: false}
	}
	return DispatchResponse{Dispatched: false}
}

//sofa:rpc method=GetState req=StateQuery resp=StateSnapshot
func Query_GetState(s *actorspec.Ctx, ctrl *MergeCtrl, req StateQuery) StateSnapshot {
	return StateSnapshot{QueueDepth: len(ctrl.Queue), Closed: ctrl.Closed}
}

// Inv_QueueBounded asserts the queue never exceeds the model bound.
func Inv_QueueBounded(ctrl *MergeCtrl) bool {
	return len(ctrl.Queue) <= 2
}
