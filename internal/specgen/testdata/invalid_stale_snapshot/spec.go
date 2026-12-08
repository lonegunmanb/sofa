// Package invalid_stale_snapshot exercises [SPEC005]: a ctrl snapshot read
// before an Effects cut point and used after it.
package invalid_stale_snapshot

import "github.com/lonegunmanb/sofa/internal/actorspec"

//sofa:actor name=MergeActor type=MergeActor package=invalid_stale_snapshot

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
	s.SingleFlight()
	ticketID := actorspec.SeqHead(ctrl.Queue)
	if fx.ClaimSlot(ticketID) {
		s.Emit("dispatch", "MergeActor", ticketID, "Claimed")
	}
	return DispatchResponse{Dispatched: true}
}
