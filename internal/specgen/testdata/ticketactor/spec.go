// Package ticketactor is the golden code-generation fixture of the specgen Go
// backend (slice 125). It exercises chained container writes inside a bounded
// map range, deterministic SortedKeys iteration, a BranchRequire firewall and a
// single stack-frame SingleFlight cut point that releases a cancelled head and
// then hands the next head over inside the same stack frame.
package ticketactor

import (
	"time"

	"github.com/lonegunmanb/sofa/internal/actorspec"
)

//sofa:actor name=TicketActor type=TicketActor package=ticketactor domain_type=TicketDomain
//tla:model_set Workers = {w1, w2}
//tla:bound MaxAttempts = 3

// Ticket is one claimable unit held by a worker.
type Ticket struct {
	ID       string
	Worker   string
	Attempts int
}

// EnqueueRequest asks the actor to queue one candidate.
type EnqueueRequest struct {
	TicketID string
	WorkerID string
}

// EnqueueResponse acknowledges the enqueue.
type EnqueueResponse struct {
	Queued bool
}

// DispatchRequest asks the actor to dispatch the queue head.
type DispatchRequest struct {
	Reason string
}

// DispatchResponse reports the dispatch outcome.
type DispatchResponse struct {
	Dispatched bool
	TicketID   string
}

// CancelRequest asks the actor to cancel a queued candidate.
type CancelRequest struct {
	TicketID string
}

// CancelResponse acknowledges the cancellation.
type CancelResponse struct {
	Cancelled bool
}

// WorkerDeadEvent reports a drained worker.
type WorkerDeadEvent struct {
	WorkerID string
}

// WorkerDeadAck acknowledges the dead-worker sweep.
type WorkerDeadAck struct {
	Requeued bool
}

// SweepRequest drives the bounded multi-binding sweep action.
type SweepRequest struct {
	Reason string
}

// SweepResponse reports the sweep result.
type SweepResponse struct {
	Swept int
}

// GateRequest drives the Effects lowering action.
type GateRequest struct {
	TicketID string
	// BlockPing makes the left operand of the `&&` condition false, so the spec
	// short-circuits before the Effects call on the right operand.
	BlockPing bool
}

// GateResponse reports the gate outcome.
type GateResponse struct {
	Claimed bool
}

// PeekQuery asks the read-only domain query.
type PeekQuery struct {
	Index int
}

// PeekSnapshot is the projection the domain query returns.
type PeekSnapshot struct {
	Top   string
	Depth int
}

// TickRequest drives the counter-update action.
type TickRequest struct {
	Skip bool
}

// TickResponse reports the monotonic counter.
type TickResponse struct {
	Epoch uint64
}

// StateQuery asks for a read-only snapshot.
type StateQuery struct {
	Deep bool
}

// StateSnapshot is the projection returned to operators.
type StateSnapshot struct {
	QueueDepth int
	InFlight   string
	Epoch      uint64
}

// TicketOutcome is the total dispatch verdict enum.
type TicketOutcome string

// TicketOutcome values. Every value must be handled by an actorspec.Eval switch.
const (
	TicketPending TicketOutcome = "pending"
	TicketClaimed TicketOutcome = "claimed"
	TicketExpired TicketOutcome = "expired"
)

// TicketCtrl is the orthogonal control-state snapshot.
type TicketCtrl struct {
	Queue    []string          `tla:"kind=Seq, elem=TicketID, desc=FIFO queue" json:"queue,omitempty"`
	Tickets  map[string]Ticket `tla:"kind=Map, elem={t1,t2}, desc=Live tickets" json:"tickets,omitempty"`
	Leases   map[string]string `tla:"kind=Map, elem={w1,w2}, desc=Ticket claims" json:"leases,omitempty"`
	InFlight string            `tla:"kind=Scalar, desc=Dispatched ticket" json:"inflight,omitempty"`
	Epoch    uint64            `tla:"kind=Scalar, desc=Monotonic epoch" json:"epoch,omitempty"`
}

// TicketLogic is the pure decision core. It mirrors the generated
// TicketDomainLogic interface; TicketDomain itself is the hand-written persisted
// domain state declared next to the generated files (slice 127).
// The declared signatures below are the DSL view of the decision core. The Go
// backend synthesizes the production boundary from the call sites, so a mutation
// receives (ctrl, deep-copied dom, req) and returns (nextDom, [outcome], *resp,
// error), while a query action delegates to Query<Name>(ctrl, dom, req).
type TicketLogic interface {
	actorspec.Domain
	Classify(queueDepth int) TicketOutcome
	Peek(req *PeekQuery) *PeekSnapshot
}

// TicketEffects is the boundary call surface.
type TicketEffects interface {
	actorspec.Effects
	ClaimSlot(ticketID string) bool
	ReleaseSlot(ticketID string) error
	Ping() bool
	TryClaim(ticketID string) (bool, error)
	Touch()
}

//sofa:rpc method=OnEnqueue req=*EnqueueRequest resp=*EnqueueResponse
func OnEnqueue(s *actorspec.Ctx, ctrl *TicketCtrl, dom TicketLogic, fx TicketEffects, req *EnqueueRequest) *EnqueueResponse {
	s.Require(req != nil)
	ctrl.Queue = actorspec.SeqAppend(ctrl.Queue, req.TicketID)
	actorspec.MapSet(&ctrl.Tickets, req.TicketID, Ticket{ID: req.TicketID, Worker: req.WorkerID})
	s.Emit("intake", "TicketActor", req.TicketID, "TicketEnqueued")
	return &EnqueueResponse{Queued: true}
}

//sofa:rpc method=OnWorkerDead req=*WorkerDeadEvent resp=*WorkerDeadAck
func OnWorkerDead(s *actorspec.Ctx, ctrl *TicketCtrl, dom TicketLogic, fx TicketEffects, req *WorkerDeadEvent) *WorkerDeadAck {
	ctrl.Epoch++
	for ticketID, ticket := range ctrl.Tickets {
		if ticket.Worker == req.WorkerID {
			actorspec.MapSet(&ctrl.Tickets, ticketID, Ticket{ID: ticketID, Worker: "none", Attempts: ticket.Attempts + 1})
			actorspec.MapSet(&ctrl.Tickets, ticketID+"-audit", Ticket{ID: ticketID + "-audit", Worker: req.WorkerID, Attempts: 1})
			actorspec.MapSet(&ctrl.Leases, ticketID, "none")
			s.Emit("intake", "TicketActor", ticketID, "TicketRequeued")
		}
	}
	s.ScheduleReminder("reap", time.Minute)
	return &WorkerDeadAck{Requeued: true}
}

//sofa:rpc method=TryDispatch req=*DispatchRequest resp=*DispatchResponse coalesced_resp=coalescedTryDispatchResp
func OnTryDispatch(s *actorspec.Ctx, ctrl *TicketCtrl, dom TicketLogic, fx TicketEffects, req *DispatchRequest) *DispatchResponse {
	s.SingleFlight()
	s.Require(len(ctrl.Queue) > 0)
	ticketID := actorspec.PinID(ctrl.Queue[0])
	outcome := actorspec.Eval[TicketOutcome](dom.Classify(len(ctrl.Queue)))
	switch outcome {
	case TicketPending:
		s.BranchRequire(len(ctrl.Queue) == 0)
		return &DispatchResponse{Dispatched: false}
	case TicketClaimed:
		claimed := fx.ClaimSlot(ticketID)
		if claimed {
			if actorspec.SeqHas(ctrl.Queue, ticketID) {
				ctrl.InFlight = ticketID
				ctrl.Queue = actorspec.SeqRemove(ctrl.Queue, ticketID)
				actorspec.MapSet(&ctrl.Leases, ticketID, "claimed")
				if len(ctrl.Queue) > 0 {
					s.WakeSelf("TryDispatch", "slot_claimed")
				}
			} else {
				fx.ReleaseSlot(ticketID)
				s.WakeSelf("TryDispatch", "head_released")
			}
		}
		return &DispatchResponse{Dispatched: true, TicketID: ticketID}
	case TicketExpired:
		ctrl.Queue = actorspec.SeqRemove(ctrl.Queue, ticketID)
		return &DispatchResponse{Dispatched: false}
	}
	return &DispatchResponse{Dispatched: false}
}

//sofa:rpc method=Cancel req=*CancelRequest resp=*CancelResponse
func OnCancel(s *actorspec.Ctx, ctrl *TicketCtrl, dom TicketLogic, fx TicketEffects, req *CancelRequest) *CancelResponse {
	s.Require(req != nil)
	ctrl.Queue = actorspec.SeqRemove(ctrl.Queue, req.TicketID)
	actorspec.MapSet(&ctrl.Leases, req.TicketID, "cancelled")
	return &CancelResponse{Cancelled: true}
}

//sofa:rpc method=Probe req=*DispatchRequest resp=*DispatchResponse
func OnProbe(s *actorspec.Ctx, ctrl *TicketCtrl, dom TicketLogic, fx TicketEffects, req *DispatchRequest) *DispatchResponse {
	outcome := actorspec.Eval[TicketOutcome](dom.Classify(len(ctrl.Queue)))
	switch outcome {
	case TicketPending:
		s.BranchRequire(len(ctrl.Queue) == 0)
		return &DispatchResponse{Dispatched: false}
	case TicketClaimed:
		return &DispatchResponse{Dispatched: true}
	case TicketExpired:
		return &DispatchResponse{Dispatched: false}
	}
	return &DispatchResponse{Dispatched: false}
}

//sofa:rpc method=Sweep req=*SweepRequest resp=*SweepResponse
func OnSweep(s *actorspec.Ctx, ctrl *TicketCtrl, dom TicketLogic, fx TicketEffects, req *SweepRequest) *SweepResponse {
	s.Require(req != nil)
	total := 0
	for idx, ticketID := range ctrl.Queue {
		total = total + idx
		actorspec.MapSet(&ctrl.Leases, ticketID, "swept")
	}
	for _, ticketID := range ctrl.Queue {
		actorspec.MapSet(&ctrl.Tickets, ticketID+"-sweep", Ticket{ID: ticketID, Worker: "sweep"})
	}
	for ticketID, _ := range ctrl.Tickets {
		ctrl.InFlight = ticketID
	}
	ctrl.Epoch = uint64(total)
	return &SweepResponse{Swept: total}
}

//sofa:rpc method=Guard req=*GateRequest resp=*GateResponse
func OnGuard(s *actorspec.Ctx, ctrl *TicketCtrl, dom TicketLogic, fx TicketEffects, req *GateRequest) *GateResponse {
	actorspec.MapSet(&ctrl.Leases, req.TicketID, "guard")
	switch req.TicketID {
	case "reject":
		s.BranchRequire(len(ctrl.Queue) == 0)
		return &GateResponse{Claimed: false}
	}
	return &GateResponse{Claimed: true}
}

//sofa:rpc method=Gate req=*GateRequest resp=*GateResponse
func OnGate(s *actorspec.Ctx, ctrl *TicketCtrl, dom TicketLogic, fx TicketEffects, req *GateRequest) *GateResponse {
	s.SingleFlight()
	claimed, claimErr := fx.TryClaim(req.TicketID)
	if claimErr != nil {
		return &GateResponse{Claimed: false}
	}
	actorspec.MapSet(&ctrl.Leases, req.TicketID, "gate")
	if !req.BlockPing && fx.Ping() {
		fx.Touch()
		ctrl.Epoch = ctrl.Epoch + 1
	}
	return &GateResponse{Claimed: claimed}
}

//sofa:rpc method=Tick req=*TickRequest resp=*TickResponse
func OnTick(s *actorspec.Ctx, ctrl *TicketCtrl, dom TicketLogic, fx TicketEffects, req *TickRequest) *TickResponse {
	s.Require(req != nil)
	ctrl.Epoch++
	return &TickResponse{Epoch: ctrl.Epoch}
}

//sofa:rpc method=Peek req=*PeekQuery resp=*PeekSnapshot
func Query_Peek(s *actorspec.Ctx, ctrl *TicketCtrl, dom TicketLogic, req *PeekQuery) *PeekSnapshot {
	return dom.Peek(req)
}

//sofa:rpc method=GetState req=*StateQuery resp=*StateSnapshot
func Query_GetState(s *actorspec.Ctx, ctrl *TicketCtrl, req *StateQuery) *StateSnapshot {
	return &StateSnapshot{QueueDepth: len(ctrl.Queue), InFlight: ctrl.InFlight, Epoch: ctrl.Epoch}
}

// Inv_QueueBounded asserts the queue never exceeds the model bound.
func Inv_QueueBounded(ctrl *TicketCtrl) bool {
	return len(ctrl.Queue) <= 2
}
