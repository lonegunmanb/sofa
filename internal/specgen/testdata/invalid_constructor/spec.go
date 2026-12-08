// Package invalidconstructor declares an unsupported constructor= mode: the
// directive must fail closed instead of silently generating a default factory.
package invalidconstructor

import "github.com/lonegunmanb/sofa/internal/actorspec"

//sofa:actor name=BadActor type=BadActor package=invalidconstructor domain_type=BadDomain constructor=automatic

// PingRequest is the inbound command payload.
type PingRequest struct{ ID string }

// PingResponse is the outbound acknowledgment.
type PingResponse struct{ Pong bool }

// BadCtrl is the control-state snapshot.
type BadCtrl struct {
	Queue []string `tla:"kind=Seq, elem=ID, desc=queue" json:"queue,omitempty"`
}

// BadDomain is the pure decision core.
type BadDomain interface {
	actorspec.Domain
}

//sofa:rpc method=Ping req=*PingRequest resp=*PingResponse
func OnPing(s *actorspec.Ctx, ctrl *BadCtrl, dom BadDomain, req *PingRequest) *PingResponse {
	ctrl.Queue = actorspec.SeqAppend(ctrl.Queue, req.ID)
	return &PingResponse{Pong: true}
}
