// Package invalidrenamedparams declares actions that rename the Ctx and Ctrl
// parameters. Role classification must follow the typed parameter objects, so
// the renamed action keeps its s.SingleFlight() stage and its guard is still
// checked for ordering.
package invalidrenamedparams

import "github.com/lonegunmanb/sofa/internal/actorspec"

//sofa:actor name=RenamedActor type=RenamedActor package=invalidrenamedparams domain_type=RenamedDomain

// RenamedRequest is the inbound command payload.
type RenamedRequest struct {
	TicketID string
}

// RenamedResponse acknowledges the command.
type RenamedResponse struct {
	Accepted bool
}

// RenamedCtrl is the control-state snapshot.
type RenamedCtrl struct {
	Queue []string `tla:"kind=Seq, elem=TicketID" json:"queue,omitempty"`
}

// RenamedDomain is the pure decision core.
type RenamedDomain interface {
	actorspec.Domain
	Classify(size int) bool
}

// RenamedEffects is the boundary call surface.
type RenamedEffects interface {
	actorspec.Effects
	//tla:rpc target=WorkerPool.ClaimSlot
	ClaimSlot(ticketID string) bool
}

//sofa:rpc method=Conventional req=RenamedRequest resp=RenamedResponse
func OnConventional(s *actorspec.Ctx, ctrl *RenamedCtrl, dom RenamedDomain, fx RenamedEffects, req RenamedRequest) RenamedResponse {
	s.SingleFlight()
	_ = fx.ClaimSlot(req.TicketID)
	ctrl.Queue = actorspec.SeqAppend(ctrl.Queue, req.TicketID)
	return RenamedResponse{Accepted: true}
}

//sofa:rpc method=Renamed req=RenamedRequest resp=RenamedResponse
func OnRenamed(ctx *actorspec.Ctx, state *RenamedCtrl, dom RenamedDomain, fx RenamedEffects, req RenamedRequest) RenamedResponse {
	ctx.SingleFlight()
	_ = fx.ClaimSlot(req.TicketID)
	state.Queue = actorspec.SeqAppend(state.Queue, req.TicketID)
	return RenamedResponse{Accepted: true}
}

//sofa:rpc method=RenamedGuard req=RenamedRequest resp=RenamedResponse
func OnRenamedGuard(ctx *actorspec.Ctx, state *RenamedCtrl, dom RenamedDomain, fx RenamedEffects, req RenamedRequest) RenamedResponse {
	state.Queue = actorspec.SeqAppend(state.Queue, req.TicketID)
	ctx.Require(len(state.Queue) < 4)
	return RenamedResponse{Accepted: true}
}
