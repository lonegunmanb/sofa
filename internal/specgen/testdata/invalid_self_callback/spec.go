// Package invalid_self_callback exercises [SPEC006]: a SingleFlight action
// whose Effects surface calls the owning actor synchronously.
package invalid_self_callback

import "github.com/lonegunmanb/sofa/internal/actorspec"

//sofa:actor name=MergeActor type=MergeActor package=invalid_self_callback

// MergeCtrl is the control-state snapshot.
type MergeCtrl struct {
	Queue []string `tla:"kind=Seq, elem=TicketID"`
}

// DispatchRequest asks the actor to dispatch the queue head.
type DispatchRequest struct {
	TicketID string
}

// DispatchResponse reports the dispatch outcome.
type DispatchResponse struct {
	Dispatched bool
}

// MergeEffects is the boundary call surface. ClaimSlot is annotated with the
// owning actor, which makes it a forbidden re-entrant callback.
type MergeEffects interface {
	actorspec.Effects
	//tla:rpc target=MergeActor.OnWorkerDead
	ClaimSlot(ticketID string) bool
}

//sofa:rpc method=TryDispatch req=DispatchRequest resp=DispatchResponse
func OnTryDispatch(s *actorspec.Ctx, ctrl *MergeCtrl, fx MergeEffects, req DispatchRequest) DispatchResponse {
	s.SingleFlight()
	ticketID := actorspec.PinID(actorspec.SeqHead(ctrl.Queue))
	fx.ClaimSlot(ticketID)
	return DispatchResponse{Dispatched: true}
}
