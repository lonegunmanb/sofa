// Package legaleffectstail is a finding-free spec: the ordinary command does
// all of its state work first and closes with a lock-free Effects tail call, so
// no s.SingleFlight() is required by [SPEC004].
package legaleffectstail

import (
	"time"

	"github.com/lonegunmanb/sofa/internal/actorspec"
)

//sofa:actor name=TailActor type=TailActor package=legaleffectstail domain_type=TailDomain

// TailRequest is the inbound command payload.
type TailRequest struct {
	TicketID string
}

// TailResponse acknowledges the command.
type TailResponse struct {
	Recorded bool
}

// TailCtrl is the control-state snapshot.
type TailCtrl struct {
	Queue  []string `tla:"kind=Seq, elem=TicketID" json:"queue,omitempty"`
	Closed bool     `tla:"kind=Scalar, desc=Closed flag" json:"closed,omitempty"`
}

// TailDomain is the pure decision core.
type TailDomain interface {
	actorspec.Domain
	Classify(size int) bool
}

// TailEffects is the boundary call surface.
type TailEffects interface {
	actorspec.Effects
	//tla:rpc target=AuditLog.Append
	Append(entry string) bool
}

//sofa:rpc method=Record req=TailRequest resp=TailResponse
func OnRecord(s *actorspec.Ctx, ctrl *TailCtrl, dom TailDomain, fx TailEffects, req TailRequest) TailResponse {
	s.Require(!ctrl.Closed)
	ctrl.Queue = actorspec.SeqAppend(ctrl.Queue, req.TicketID)
	s.ScheduleReminder("reap", time.Minute)
	// The trailing Effects call changes no ctrl state and schedules nothing, so
	// it is the legal lock-free tail of an ordinary command.
	_ = fx.Append(req.TicketID)
	return TailResponse{Recorded: true}
}
