// Package invalid_require_position exercises [SPEC002]: s.Require after a
// state mutation and s.BranchRequire outside a switch case head.
package invalid_require_position

import "github.com/lonegunmanb/sofa/internal/actorspec"

//sofa:actor name=MergeActor type=MergeActor package=invalid_require_position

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
	ctrl.Queue = actorspec.SeqAppend(ctrl.Queue, req.TicketID)
	s.Require(len(ctrl.Queue) > 0)
	if len(ctrl.Queue) > 0 {
		s.BranchRequire(true)
		s.Emit("dispatch", "MergeActor", req.TicketID, "Dispatched")
	}
	return DispatchResponse{Dispatched: true}
}
