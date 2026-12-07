// Package invalidsnapshotcuts declares stale ctrl snapshots escaping later
// Effects cut points, a `var` declaration snapshot, a shadowing block and a
// same-named local PinID helper that must not earn the exemption.
package invalidsnapshotcuts

import "github.com/lonegunmanb/sofa/internal/actorspec"

//sofa:actor name=SnapActor type=SnapActor package=invalidsnapshotcuts domain_type=SnapDomain

// SnapRequest is the inbound command payload.
type SnapRequest struct {
	TicketID string
}

// SnapResponse reports the ticket the action acted on.
type SnapResponse struct {
	Ticket string
}

// SnapCtrl is the control-state snapshot.
type SnapCtrl struct {
	Queue []string `tla:"kind=Seq, elem=TicketID" json:"queue,omitempty"`
}

// SnapDomain is the pure decision core.
type SnapDomain interface {
	actorspec.Domain
	Classify(size int) bool
}

// SnapEffects is the boundary call surface.
type SnapEffects interface {
	actorspec.Effects
	//tla:rpc target=WorkerPool.ClaimSlot
	Claim(ticketID string) bool
	//tla:rpc target=WorkerPool.Release
	Release(ticketID string) bool
}

// PinID is a local helper that shares the primitive's name but is not
// actorspec.PinID, so it must never exempt a snapshot.
func PinID(value string) string {
	return value
}

//sofa:rpc method=LateCut req=SnapRequest resp=SnapResponse
func OnLateCut(s *actorspec.Ctx, ctrl *SnapCtrl, dom SnapDomain, fx SnapEffects, req SnapRequest) SnapResponse {
	s.SingleFlight()
	first := actorspec.SeqHead(ctrl.Queue)
	_ = fx.Claim(first)
	ticketID := actorspec.SeqHead(ctrl.Queue)
	_ = fx.Release(ticketID)
	return SnapResponse{Ticket: ticketID}
}

//sofa:rpc method=VarDecl req=SnapRequest resp=SnapResponse
func OnVarDecl(s *actorspec.Ctx, ctrl *SnapCtrl, dom SnapDomain, fx SnapEffects, req SnapRequest) SnapResponse {
	s.SingleFlight()
	var ticketID = ctrl.Queue[0]
	_ = fx.Claim(ticketID)
	return SnapResponse{Ticket: ticketID}
}

//sofa:rpc method=Shadowed req=SnapRequest resp=SnapResponse
func OnShadowed(s *actorspec.Ctx, ctrl *SnapCtrl, dom SnapDomain, fx SnapEffects, req SnapRequest) SnapResponse {
	s.SingleFlight()
	ticketID := actorspec.SeqHead(ctrl.Queue)
	{
		ticketID := req.TicketID
		_ = ticketID
	}
	_ = fx.Claim(req.TicketID)
	return SnapResponse{Ticket: ticketID}
}

//sofa:rpc method=FakePin req=SnapRequest resp=SnapResponse
func OnFakePin(s *actorspec.Ctx, ctrl *SnapCtrl, dom SnapDomain, fx SnapEffects, req SnapRequest) SnapResponse {
	s.SingleFlight()
	ticketID := PinID(ctrl.Queue[0])
	_ = fx.Claim(req.TicketID)
	return SnapResponse{Ticket: ticketID}
}
