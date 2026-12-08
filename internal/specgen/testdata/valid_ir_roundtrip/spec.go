// Package validirroundtrip is finding-free and exercises the syntax the IR must
// reconstruct faithfully: an if initializer binding, a variadic call, a
// three-index slice and container primitives nested inside control flow.
package validirroundtrip

import "github.com/lonegunmanb/sofa/internal/actorspec"

//sofa:actor name=RoundActor type=RoundActor package=validirroundtrip domain_type=RoundDomain

// RoundRequest is the inbound command payload.
type RoundRequest struct {
	TicketID string
	Tags     []string
}

// RoundResponse reports the ticket the action acted on.
type RoundResponse struct {
	Ticket string
}

// RoundCtrl is the control-state snapshot.
type RoundCtrl struct {
	Queue []string `tla:"kind=Seq, elem=TicketID" json:"queue,omitempty"`
	Set   []string `tla:"kind=Set, elem=TicketID" json:"set,omitempty"`
}

// RoundDomain is the pure decision core.
type RoundDomain interface {
	actorspec.Domain
	Classify(size int) bool
}

// RoundEffects is the boundary call surface.
type RoundEffects interface {
	actorspec.Effects
	//tla:rpc target=WorkerPool.ClaimSlot
	ClaimSlot(ticketID string) bool
}

//sofa:rpc method=Inspect req=RoundRequest resp=RoundResponse
func OnInspect(s *actorspec.Ctx, ctrl *RoundCtrl, dom RoundDomain, fx RoundEffects, req RoundRequest) RoundResponse {
	s.SingleFlight()
	if claimed := fx.ClaimSlot(req.TicketID); claimed {
		s.Emit("stage", "RoundActor", req.TicketID, "Claimed")
	}
	window := ctrl.Queue[0:1:2]
	combined := append(window, req.Tags...)
	_ = combined
	if actorspec.SetHas(ctrl.Set, req.TicketID) {
		actorspec.SetAdd(&ctrl.Set, req.TicketID)
	}
	ctrl.Queue = actorspec.SeqAppend(ctrl.Queue, req.TicketID)
	return RoundResponse{Ticket: req.TicketID}
}
