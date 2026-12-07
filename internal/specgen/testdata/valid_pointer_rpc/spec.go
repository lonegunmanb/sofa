// Package validpointerrpc is a finding-free spec that carries pointer RPC
// req/resp bindings plus the coalesced_resp and retry_reminder directives.
package validpointerrpc

import "github.com/lonegunmanb/sofa/internal/actorspec"

//sofa:actor name=DispatchActor type=DispatchActor package=validpointerrpc domain_type=DispatchDomain
//tla:bound MaxQueue = 4

// DispatchRequest is the pointer inbound command payload.
type DispatchRequest struct {
	TicketID string
}

// DispatchResponse is the pointer outbound acknowledgment.
type DispatchResponse struct {
	Dispatched bool
}

// CoalescedAck is the re-entrant SingleFlight response helper result.
type CoalescedAck struct {
	Coalesced bool
}

// DispatchOutcome is the finite domain verdict enum.
type DispatchOutcome string

// DispatchOutcome values.
const (
	DispatchPending DispatchOutcome = "pending"
	DispatchClaimed DispatchOutcome = "claimed"
)

// DispatchCtrl is the control-state snapshot.
type DispatchCtrl struct {
	Queue []string `tla:"kind=Seq, elem=TicketID, desc=FIFO queue" json:"queue,omitempty"`
}

// DispatchDomain is the pure decision core.
type DispatchDomain interface {
	actorspec.Domain
	Classify(size int) DispatchOutcome
}

// DispatchEffects is the boundary call surface.
type DispatchEffects interface {
	actorspec.Effects
	//tla:rpc target=WorkerPool.ClaimSlot
	ClaimSlot(ticketID string) bool
}

//sofa:rpc method=Enqueue req=*DispatchRequest resp=*DispatchResponse coalesced_resp=coalescedEnqueueResp retry_reminder=retry-enqueue
func OnEnqueue(s *actorspec.Ctx, ctrl *DispatchCtrl, dom DispatchDomain, fx DispatchEffects, req *DispatchRequest) *DispatchResponse {
	s.Require(req != nil)
	ctrl.Queue = actorspec.SeqAppend(ctrl.Queue, req.TicketID)
	return &DispatchResponse{Dispatched: true}
}

//sofa:rpc method=Dispatch req=*DispatchRequest resp=*DispatchResponse coalesced_resp=coalescedDispatchResp
func OnDispatch(s *actorspec.Ctx, ctrl *DispatchCtrl, dom DispatchDomain, fx DispatchEffects, req *DispatchRequest) *DispatchResponse {
	s.SingleFlight()
	outcome := actorspec.Eval[DispatchOutcome](dom.Classify(len(ctrl.Queue)))
	switch outcome {
	case DispatchPending:
		s.BranchRequire(len(ctrl.Queue) == 0)
		return &DispatchResponse{Dispatched: false}
	case DispatchClaimed:
		head := actorspec.PinID(actorspec.SeqHead(ctrl.Queue))
		if fx.ClaimSlot(head) {
			ctrl.Queue = actorspec.SeqRemove(ctrl.Queue, head)
		}
		return &DispatchResponse{Dispatched: true}
	}
	return &DispatchResponse{Dispatched: false}
}
