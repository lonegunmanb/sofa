// Package invalidmissingrpc declares an On* action without its //sofa:rpc
// method binding directive.
package invalidmissingrpc

import "github.com/lonegunmanb/sofa/internal/actorspec"

//sofa:actor name=MissingActor type=MissingActor package=invalidmissingrpc domain_type=MissingDomain

// MissingRequest is the inbound command payload.
type MissingRequest struct {
	TicketID string
}

// MissingResponse acknowledges the command.
type MissingResponse struct {
	Accepted bool
}

// MissingCtrl is the control-state snapshot.
type MissingCtrl struct {
	Queue []string `tla:"kind=Seq, elem=TicketID" json:"queue,omitempty"`
}

// MissingDomain is the pure decision core.
type MissingDomain interface {
	actorspec.Domain
	Classify(size int) bool
}

//sofa:rpc method=Enqueue req=MissingRequest resp=MissingResponse
func OnEnqueue(s *actorspec.Ctx, ctrl *MissingCtrl, dom MissingDomain, req MissingRequest) MissingResponse {
	return MissingResponse{Accepted: len(ctrl.Queue) == 0}
}

// OnMissing is action-shaped but carries no binding directive.
func OnMissing(s *actorspec.Ctx, ctrl *MissingCtrl, dom MissingDomain, req MissingRequest) MissingResponse {
	return MissingResponse{Accepted: req.TicketID != ""}
}
