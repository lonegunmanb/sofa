// Package invalidrequireordering declares actions whose s.Require runs after a
// state mutation, an index write, an increment or an effectful guard argument.
package invalidrequireordering

import "github.com/lonegunmanb/sofa/internal/actorspec"

//sofa:actor name=OrderActor type=OrderActor package=invalidrequireordering domain_type=OrderDomain

// Lease is one claim held by a worker.
type Lease struct {
	TicketID string
}

// OrderRequest is the inbound command payload.
type OrderRequest struct {
	TicketID string
}

// OrderResponse acknowledges the command.
type OrderResponse struct {
	Accepted bool
}

// OrderCtrl is the control-state snapshot.
type OrderCtrl struct {
	Tickets  map[string]Lease `tla:"kind=Map, elem=Lease" json:"tickets,omitempty"`
	Attempts int              `tla:"kind=Scalar, desc=Attempt counter" json:"attempts,omitempty"`
	Closed   bool             `tla:"kind=Scalar, desc=Closed flag" json:"closed,omitempty"`
}

// OrderDomain is the pure decision core.
type OrderDomain interface {
	actorspec.Domain
	Classify(size int) bool
}

// OrderEffects is the boundary call surface.
type OrderEffects interface {
	actorspec.Effects
	//tla:rpc target=WorkerPool.ClaimSlot
	ClaimSlot(ticketID string) bool
}

//sofa:rpc method=IndexWrite req=OrderRequest resp=OrderResponse
func OnIndexWrite(s *actorspec.Ctx, ctrl *OrderCtrl, dom OrderDomain, fx OrderEffects, req OrderRequest) OrderResponse {
	ctrl.Tickets[req.TicketID] = Lease{TicketID: req.TicketID}
	s.Require(!ctrl.Closed)
	return OrderResponse{Accepted: true}
}

//sofa:rpc method=Increment req=OrderRequest resp=OrderResponse
func OnIncrement(s *actorspec.Ctx, ctrl *OrderCtrl, dom OrderDomain, fx OrderEffects, req OrderRequest) OrderResponse {
	ctrl.Attempts++
	s.Require(ctrl.Attempts < 3)
	return OrderResponse{Accepted: true}
}

//sofa:rpc method=EffectfulGuard req=OrderRequest resp=OrderResponse
func OnEffectfulGuard(s *actorspec.Ctx, ctrl *OrderCtrl, dom OrderDomain, fx OrderEffects, req OrderRequest) OrderResponse {
	s.Require(fx.ClaimSlot(req.TicketID))
	return OrderResponse{Accepted: true}
}
