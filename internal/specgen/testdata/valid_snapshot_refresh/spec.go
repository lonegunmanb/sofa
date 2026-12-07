// Package validsnapshotrefresh is finding-free: a snapshot either gets pinned
// through the real actorspec.PinID or is refreshed from a clean value before it
// is used past the Effects cut point.
package validsnapshotrefresh

import "github.com/lonegunmanb/sofa/internal/actorspec"

//sofa:actor name=RefreshActor type=RefreshActor package=validsnapshotrefresh domain_type=RefreshDomain

// RefreshRequest is the inbound command payload.
type RefreshRequest struct {
	TicketID string
}

// RefreshResponse reports the ticket the action acted on.
type RefreshResponse struct {
	Ticket string
}

// RefreshCtrl is the control-state snapshot.
type RefreshCtrl struct {
	Queue []string `tla:"kind=Seq, elem=TicketID" json:"queue,omitempty"`
}

// RefreshDomain is the pure decision core.
type RefreshDomain interface {
	actorspec.Domain
	Classify(size int) bool
}

// RefreshEffects is the boundary call surface.
type RefreshEffects interface {
	actorspec.Effects
	//tla:rpc target=WorkerPool.ClaimSlot
	Claim(ticketID string) bool
}

//sofa:rpc method=Pinned req=RefreshRequest resp=RefreshResponse
func OnPinned(s *actorspec.Ctx, ctrl *RefreshCtrl, dom RefreshDomain, fx RefreshEffects, req RefreshRequest) RefreshResponse {
	s.SingleFlight()
	ticketID := actorspec.PinID(actorspec.SeqHead(ctrl.Queue))
	_ = fx.Claim(ticketID)
	return RefreshResponse{Ticket: ticketID}
}

//sofa:rpc method=Refreshed req=RefreshRequest resp=RefreshResponse
func OnRefreshed(s *actorspec.Ctx, ctrl *RefreshCtrl, dom RefreshDomain, fx RefreshEffects, req RefreshRequest) RefreshResponse {
	s.SingleFlight()
	ticketID := actorspec.SeqHead(ctrl.Queue)
	_ = fx.Claim(req.TicketID)
	ticketID = req.TicketID
	return RefreshResponse{Ticket: ticketID}
}
