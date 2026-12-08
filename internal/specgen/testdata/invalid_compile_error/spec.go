// Package invalidcompile is a spec that does not type-check, so the frontend
// must surface the real Go compilation error instead of a partial IR.
package invalidcompile

import "github.com/lonegunmanb/sofa/internal/actorspec"

//sofa:actor name=BrokenActor type=BrokenActor package=invalidcompile domain_type=BrokenDomain

// BrokenRequest is the inbound command payload.
type BrokenRequest struct {
	TicketID string
}

// BrokenResponse acknowledges the command.
type BrokenResponse struct {
	Accepted bool
}

// BrokenCtrl is the control-state snapshot.
type BrokenCtrl struct {
	Closed bool `tla:"kind=Scalar, desc=Closed flag" json:"closed,omitempty"`
}

// BrokenDomain is the pure decision core.
type BrokenDomain interface {
	actorspec.Domain
	Classify(size int) bool
}

//sofa:rpc method=Enqueue req=BrokenRequest resp=BrokenResponse
func OnEnqueue(s *actorspec.Ctx, ctrl *BrokenCtrl, dom BrokenDomain, req BrokenRequest) BrokenResponse {
	var guard int = "not an int"
	return BrokenResponse{Accepted: guard == 0 && ctrl.Closed}
}
