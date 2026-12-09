// Package tlaseqops is the slice-129c TLA+ backend fixture. It exercises the
// ordered-sequence reader markers actorspec.SeqLen / actorspec.SeqHas plus the
// actorspec.SeqTail container operation that the generated MergeActor dispatch
// loop needs.
//
// It is consumed by gen_tla_slice129c_test.go only: the module is deliberately
// small so the structural assertions stay readable.
package tlaseqops

import (
	"github.com/lonegunmanb/sofa/internal/actorspec"
)

//sofa:actor name=SeqActor type=SeqActor package=tlaseqops domain_type=SeqDomain
//tla:model_set Tickets = {t1, t2}
//tla:bound MaxQueue = 2

// AdmitRequest asks the actor to append one ticket.
type AdmitRequest struct {
	TicketID string
}

// AdmitResponse acknowledges the admission.
type AdmitResponse struct {
	Queued bool
}

// PopRequest asks the actor to pop the queue head.
type PopRequest struct{}

// PopResponse acknowledges the pop.
type PopResponse struct {
	Popped bool
}

// ClaimRequest drives one single-flight claim attempt for the queue head.
type ClaimRequest struct{}

// ClaimResponse acknowledges one claim attempt.
type ClaimResponse struct {
	Claimed bool
}

// ClaimOutcome is the total boundary verdict enum of one claim attempt.
type ClaimOutcome string

// ClaimOutcome values.
const (
	ClaimGranted ClaimOutcome = "granted"
	ClaimRefused ClaimOutcome = "refused"
)

// SeqCtrl is the orthogonal control-state snapshot.
type SeqCtrl struct {
	Queue        []string          `tla:"kind=Seq, elem=Tickets, desc=FIFO queue" json:"queue,omitempty"`
	TicketRuns   map[string]string `tla:"kind=Map, elem=Tickets, values={none,r1}, desc=owning run per ticket" json:"ticket_runs,omitempty"`
	TicketClaims map[string]string `tla:"kind=Map, elem=Tickets, values={none,c1,c2}, desc=next claim key per ticket" json:"ticket_claims,omitempty"`
}

// SeqDomain is the pure decision core.
type SeqDomain interface {
	actorspec.Domain
}

// SeqEffects is the boundary call surface.
type SeqEffects interface {
	actorspec.Effects
	//tla:rpc target=WorkerPool.Claim
	ClaimSlot(claimKey string) (ClaimOutcome, error)
}

//sofa:rpc method=Admit req=AdmitRequest resp=AdmitResponse
func OnAdmit(s *actorspec.Ctx, ctrl *SeqCtrl, dom SeqDomain, fx SeqEffects, req *AdmitRequest) AdmitResponse {
	s.Require(req.TicketID != "" && !actorspec.SeqHas(ctrl.Queue, req.TicketID))
	ctrl.Queue = actorspec.SeqAppend(ctrl.Queue, req.TicketID)
	actorspec.MapSet(&ctrl.TicketRuns, req.TicketID, "r1")
	s.Emit("MERGE_TO_RUN", "RunActor", actorspec.MapGet(ctrl.TicketRuns, req.TicketID), "OnMergeCandidateFinished")
	return AdmitResponse{Queued: true}
}

//sofa:rpc method=Correlate req=AdmitRequest resp=AdmitResponse
func OnCorrelate(s *actorspec.Ctx, ctrl *SeqCtrl, dom SeqDomain, fx SeqEffects, req *AdmitRequest) AdmitResponse {
	s.Require(req.TicketID != "")
	actorspec.MapSet(&ctrl.TicketRuns, req.TicketID, "r1")
	s.Emit("MERGE_TO_RUN", "RunActor", actorspec.MapGet(ctrl.TicketRuns, req.TicketID), "OnMergeCandidateResult", req.TicketID)
	return AdmitResponse{Queued: true}
}

//sofa:rpc method=Push req=AdmitRequest resp=AdmitResponse
func OnPush(s *actorspec.Ctx, ctrl *SeqCtrl, dom SeqDomain, fx SeqEffects, req *AdmitRequest) AdmitResponse {
	s.Require(req.TicketID != "")
	ctrl.Queue = actorspec.SeqPrepend(req.TicketID, ctrl.Queue)
	return AdmitResponse{Queued: true}
}

//sofa:rpc method=Pop req=PopRequest resp=PopResponse
func OnPop(s *actorspec.Ctx, ctrl *SeqCtrl, dom SeqDomain, fx SeqEffects, req *PopRequest) PopResponse {
	s.SingleFlight()
	s.Require(actorspec.SeqLen(ctrl.Queue) > 0)
	ctrl.Queue = actorspec.SeqTail(ctrl.Queue)
	if actorspec.SeqLen(ctrl.Queue) > 0 {
		s.WakeSelf("Pop", "drain_next")
	}
	return PopResponse{Popped: true}
}

//sofa:rpc method=Claim req=ClaimRequest resp=ClaimResponse
func OnClaim(s *actorspec.Ctx, ctrl *SeqCtrl, dom SeqDomain, fx SeqEffects, req *ClaimRequest) ClaimResponse {
	s.SingleFlight()
	s.Require(actorspec.SeqLen(ctrl.Queue) > 0)
	ticketID := actorspec.PinID(actorspec.SeqHead(ctrl.Queue))
	claimKey := actorspec.PinID(actorspec.MapGet(ctrl.TicketClaims, ticketID))
	outcome := actorspec.Eval[ClaimOutcome](fx.ClaimSlot(claimKey))
	switch outcome {
	case ClaimGranted:
		if actorspec.SeqHead(ctrl.Queue) == ticketID {
			ctrl.Queue = actorspec.SeqTail(ctrl.Queue)
		}
		return ClaimResponse{Claimed: true}
	case ClaimRefused:
		return ClaimResponse{}
	}
	return ClaimResponse{}
}
