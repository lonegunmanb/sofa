// Package invalevalidity declares outcome switches whose case values are not
// the same typed enum object, an inferred actorspec.Eval call with a default
// branch, and a switch tag bound only after the switch.
package invalevalidity

import (
	"github.com/lonegunmanb/sofa/internal/actorspec"

	"github.com/lonegunmanb/sofa/internal/specgen/testdata/enumhelper"
)

//sofa:actor name=IdentityActor type=IdentityActor package=invalevalidity domain_type=IdentityDomain
//tla:bound MaxEpoch = 2

// IdentityOutcome is the finite domain verdict enum.
type IdentityOutcome string

// IdentityOutcome values.
const (
	IdentityPending IdentityOutcome = "pending"
	IdentityClaimed IdentityOutcome = "claimed"
	IdentityExpired IdentityOutcome = "expired"
)

// IdentityRequest is the inbound command payload.
type IdentityRequest struct {
	TicketID string
}

// IdentityResponse acknowledges the command.
type IdentityResponse struct {
	Accepted bool
}

// IdentityCtrl is the control-state snapshot.
type IdentityCtrl struct {
	Queue []string `tla:"kind=Seq, elem=TicketID" json:"queue,omitempty"`
}

// IdentityDomain is the pure decision core.
type IdentityDomain interface {
	actorspec.Domain
	Classify(size int) IdentityOutcome
}

//sofa:rpc method=Inferred req=IdentityRequest resp=IdentityResponse
func OnInferred(s *actorspec.Ctx, ctrl *IdentityCtrl, dom IdentityDomain, req IdentityRequest) IdentityResponse {
	outcome := actorspec.Eval(dom.Classify(len(ctrl.Queue)))
	switch outcome {
	case IdentityPending:
		return IdentityResponse{Accepted: true}
	case IdentityClaimed:
		return IdentityResponse{Accepted: true}
	default:
		return IdentityResponse{Accepted: false}
	}
}

//sofa:rpc method=Foreign req=IdentityRequest resp=IdentityResponse
func OnForeign(s *actorspec.Ctx, ctrl *IdentityCtrl, dom IdentityDomain, req IdentityRequest) IdentityResponse {
	outcome := actorspec.Eval[IdentityOutcome](dom.Classify(len(ctrl.Queue)))
	switch outcome {
	case IdentityPending:
		return IdentityResponse{Accepted: true}
	case IdentityClaimed:
		return IdentityResponse{Accepted: true}
	case enumhelper.MergeExpired:
		return IdentityResponse{Accepted: false}
	}
	return IdentityResponse{Accepted: false}
}

//sofa:rpc method=InitBound req=IdentityRequest resp=IdentityResponse
func OnInitBound(s *actorspec.Ctx, ctrl *IdentityCtrl, dom IdentityDomain, req IdentityRequest) IdentityResponse {
	switch outcome := actorspec.Eval[IdentityOutcome](dom.Classify(len(ctrl.Queue))); outcome {
	case IdentityPending:
		return IdentityResponse{Accepted: true}
	case IdentityClaimed:
		return IdentityResponse{Accepted: true}
	case IdentityExpired:
		return IdentityResponse{Accepted: false}
	default:
		return IdentityResponse{Accepted: false}
	}
}

//sofa:rpc method=LateBinding req=IdentityRequest resp=IdentityResponse
func OnLateBinding(s *actorspec.Ctx, ctrl *IdentityCtrl, dom IdentityDomain, req IdentityRequest) IdentityResponse {
	outcome := IdentityOutcome(req.TicketID)
	switch outcome {
	case IdentityPending:
		return IdentityResponse{Accepted: true}
	}
	outcome = actorspec.Eval[IdentityOutcome](dom.Classify(len(ctrl.Queue)))
	_ = outcome
	return IdentityResponse{Accepted: false}
}
