// Package invalid_for exercises [SPEC001]: unrestricted statements.
package invalid_for

import "github.com/lonegunmanb/sofa/internal/actorspec"

//sofa:actor name=MergeActor type=MergeActor package=invalid_for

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

//sofa:rpc method=TryDispatch req=DispatchRequest resp=DispatchResponse
func OnTryDispatch(s *actorspec.Ctx, ctrl *MergeCtrl, req DispatchRequest) DispatchResponse {
	defer s.CancelReminder("dispatch")
	for i := 0; i < len(ctrl.Queue); i++ {
		ctrl.Queue = actorspec.SeqRemove(ctrl.Queue, ctrl.Queue[i])
	}
	go s.WakeSelf("TryDispatch", "spurious")
	return DispatchResponse{Dispatched: true}
}
