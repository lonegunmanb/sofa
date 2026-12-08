// Package invalid_domainresp exercises [SPEC008]: actorspec.DomainResp forwards
// the rich response of the last Domain mutation, so an action that never called
// one — and every read-only Query_ action — has nothing to forward.
package invaliddomainresp

import "github.com/lonegunmanb/sofa/internal/actorspec"

//sofa:actor name=ClaimActor type=ClaimActor package=invalid_domainresp domain_type=ClaimDomain

// ClaimCtrl is the control-state snapshot.
type ClaimCtrl struct {
	Epoch uint64 `tla:"kind=Scalar, desc=Epoch generation"`
}

// ClaimRequest asks the actor to claim a slot.
type ClaimRequest struct {
	TicketID string
}

// ClaimResponse carries the rich claim response.
type ClaimResponse struct {
	Claimed bool
}

// ClaimDomain is the pure decision core.
type ClaimDomain interface {
	actorspec.Domain
	Pending() int
}

//sofa:rpc method=Claim req=ClaimRequest resp=*ClaimResponse
func OnClaim(s *actorspec.Ctx, ctrl *ClaimCtrl, dom ClaimDomain, req ClaimRequest) *ClaimResponse {
	// Forwards nothing: no Domain mutation ever bound a response.
	return actorspec.DomainResp[*ClaimResponse]()
}

//sofa:rpc method=Peek req=ClaimRequest resp=*ClaimResponse
func Query_Peek(s *actorspec.Ctx, ctrl *ClaimCtrl, dom ClaimDomain, req ClaimRequest) *ClaimResponse {
	// A Query_ action is read-only by contract, so even a Domain call cannot make
	// it a mutation that produces a rich response.
	if dom.Pending() > 0 {
		ctrl.Epoch = ctrl.Epoch + 1
	}
	return actorspec.DomainResp[*ClaimResponse]()
}
