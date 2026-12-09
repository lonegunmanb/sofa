// Package qualifiedreq is the slice 129d fixture for a request struct that the
// specification does not declare itself: the //sofa:rpc binding points at the
// frozen production protocol type, so the TLA+ backend must resolve the struct
// fields through the imported package instead of assuming the field list lives
// in the spec file.
package qualifiedreq

import (
	regtypes "github.com/lonegunmanb/sofa/internal/actor/registry"
	"github.com/lonegunmanb/sofa/internal/actorspec"
)

//sofa:actor name=QualifiedReq type=QualifiedReqActor package=qualifiedreq domain_type=QualifiedReqDomain
//tla:model_set Claims = {c1, c2}
//tla:model_set LeaseKeys = {c1, c2}

// QualifiedReqCtrl is the orthogonal control-state snapshot.
type QualifiedReqCtrl struct {
	ClaimHeld map[string]bool `tla:"kind=Map, elem=Claim, desc=Whether a claim key is leased" json:"claim_held,omitempty"`
}

// LeaseOutcome is the total lease verdict enum.
type LeaseOutcome string

// LeaseOutcome values.
const (
	LeaseGranted  LeaseOutcome = "granted"
	LeaseRejected LeaseOutcome = "rejected"
)

// QualifiedReqDomain is the pure decision core.
type QualifiedReqDomain interface {
	actorspec.Domain
	Classify(req *regtypes.ClaimSlotReq) LeaseOutcome
}

//sofa:rpc method=ClaimSlot req=*regtypes.ClaimSlotReq resp=*regtypes.ClaimSlotResp
func OnClaimSlot(s *actorspec.Ctx, ctrl *QualifiedReqCtrl, dom QualifiedReqDomain, req *regtypes.ClaimSlotReq) *regtypes.ClaimSlotResp {
	outcome := actorspec.Eval[LeaseOutcome](dom.Classify(req))
	switch outcome {
	case LeaseGranted:
		actorspec.MapSet(&ctrl.ClaimHeld, req.LeaseKey, true)
	case LeaseRejected:
		actorspec.MapSet(&ctrl.ClaimHeld, req.LeaseKey, false)
	}
	return actorspec.DomainResp[*regtypes.ClaimSlotResp]()
}
