// Package invalideffectsdrivenwrite declares actions whose state work only
// completes after an Effects call returns, so [SPEC004] must still demand
// s.SingleFlight() even though the target selector appears earlier in the file.
package invalideffectsdrivenwrite

import "github.com/lonegunmanb/sofa/internal/actorspec"

//sofa:actor name=CutActor type=CutActor package=invalideffectsdrivenwrite domain_type=CutDomain

// CutRequest is the inbound command payload.
type CutRequest struct {
	TicketID string
}

// CutResponse acknowledges the command.
type CutResponse struct {
	Accepted bool
}

// CutCtrl is the control-state snapshot.
type CutCtrl struct {
	Closed bool     `tla:"kind=Scalar, desc=Closed flag" json:"closed,omitempty"`
	Queue  []string `tla:"kind=Seq, elem=TicketID" json:"queue,omitempty"`
}

// CutDomain is the pure decision core.
type CutDomain interface {
	actorspec.Domain
	Classify(size int) bool
	Accept(claimed bool) bool
}

// CutEffects is the boundary call surface.
type CutEffects interface {
	actorspec.Effects
	//tla:rpc target=WorkerPool.ClaimSlot
	ClaimSlot(ticketID string) bool
}

//sofa:rpc method=Driven req=CutRequest resp=CutResponse
func OnDriven(s *actorspec.Ctx, ctrl *CutCtrl, dom CutDomain, fx CutEffects, req CutRequest) CutResponse {
	// The target selector is written before the call token-wise, but the write
	// itself only happens once ClaimSlot has returned.
	ctrl.Closed = fx.ClaimSlot(req.TicketID)
	return CutResponse{Accepted: true}
}

//sofa:rpc method=Enclosing req=CutRequest resp=CutResponse
func OnEnclosing(s *actorspec.Ctx, ctrl *CutCtrl, dom CutDomain, fx CutEffects, req CutRequest) CutResponse {
	accepted := dom.Accept(fx.ClaimSlot(req.TicketID))
	return CutResponse{Accepted: accepted}
}
