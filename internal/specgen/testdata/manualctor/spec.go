// Package manualctor is a finding-free spec that opts out of the generated
// constructor so a production package can keep its own hand-written, option
// based constructor.
package manualctor

import "github.com/lonegunmanb/sofa/internal/actorspec"

//sofa:actor name=ManualActor type=ManualActor package=manualctor domain_type=ManualDomain constructor=manual

// PingRequest is the inbound command payload.
type PingRequest struct {
	ID string
}

// PingResponse is the outbound acknowledgment.
type PingResponse struct {
	Pong bool
}

// ManualCtrl is the control-state snapshot.
type ManualCtrl struct {
	Queue []string `tla:"kind=Seq, elem=ID, desc=queue" json:"queue,omitempty"`
}

// ManualDomain is the pure decision core.
type ManualDomain interface {
	actorspec.Domain
}

//sofa:rpc method=Ping req=*PingRequest resp=*PingResponse
func OnPing(s *actorspec.Ctx, ctrl *ManualCtrl, dom ManualDomain, req *PingRequest) *PingResponse {
	ctrl.Queue = actorspec.SeqAppend(ctrl.Queue, req.ID)
	return &PingResponse{Pong: true}
}
