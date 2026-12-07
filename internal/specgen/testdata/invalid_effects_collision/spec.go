// Package invalideffectscollision declares a Domain method and an Effects
// method with the same name; the Effects target annotation lives on an embedded
// interface and must survive collection so [SPEC006] can reject the
// synchronous self-callback.
package invalideffectscollision

import "github.com/lonegunmanb/sofa/internal/actorspec"

//sofa:actor name=CollideActor type=CollideActor package=invalideffectscollision domain_type=CollideDomain

// CollideRequest is the inbound command payload.
type CollideRequest struct {
	TicketID string
}

// CollideResponse acknowledges the command.
type CollideResponse struct {
	Accepted bool
}

// CollideCtrl is the control-state snapshot.
type CollideCtrl struct {
	Queue []string `tla:"kind=Seq, elem=TicketID" json:"queue,omitempty"`
}

// CollideDomain is the pure decision core. ClaimSlot shares its spelling with
// the Effects method but is a different object.
type CollideDomain interface {
	actorspec.Domain
	Classify(size int) bool
	ClaimSlot(ticketID string) int
}

// ClaimSurface carries the annotated boundary call.
type ClaimSurface interface {
	//tla:rpc target=CollideActor.ClaimSlot
	ClaimSlot(ticketID string) bool
}

// CollideEffects embeds the annotated surface.
type CollideEffects interface {
	actorspec.Effects
	ClaimSurface
}

//sofa:rpc method=Dispatch req=CollideRequest resp=CollideResponse
func OnDispatch(s *actorspec.Ctx, ctrl *CollideCtrl, dom CollideDomain, fx CollideEffects, req CollideRequest) CollideResponse {
	s.SingleFlight()
	if fx.ClaimSlot(req.TicketID) {
		ctrl.Queue = actorspec.SeqRemove(ctrl.Queue, req.TicketID)
	}
	return CollideResponse{Accepted: true}
}
