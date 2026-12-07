// Package invalid_effects_no_singleflight exercises [SPEC004]: an Effects cut
// point followed by more state work without s.SingleFlight().
package invalid_effects_no_singleflight

import "github.com/lonegunmanb/sofa/internal/actorspec"

//sofa:actor name=MergeActor type=MergeActor package=invalid_effects_no_singleflight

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

// MergeEffects is the boundary call surface.
type MergeEffects interface {
	actorspec.Effects
	//tla:rpc target=WorkerPool.ClaimSlot
	ClaimSlot(workerID string) bool
}

//sofa:rpc method=TryDispatch req=DispatchRequest resp=DispatchResponse
func OnTryDispatch(s *actorspec.Ctx, ctrl *MergeCtrl, fx MergeEffects, req DispatchRequest) DispatchResponse {
	ticketID := actorspec.PinID(actorspec.SeqHead(ctrl.Queue))
	fx.ClaimSlot(ticketID)
	ctrl.Queue = actorspec.SeqRemove(ctrl.Queue, ticketID)
	return DispatchResponse{Dispatched: true}
}
