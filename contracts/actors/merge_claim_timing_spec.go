// Package actors also holds TLA-only protocol models that have no production Go
// package. This file models the Issue #78 claim timing/identity protocol that
// the generated MergeActor domain now owns:
//
//   - one acquisition is identified by (ClaimKey, ClaimSeq);
//   - the first IssuedAt bound to that acquisition is immutable across every
//     retry of the same key, including a ClaimSlot RPC that was lost in flight;
//   - a launch rejection releases the exact granted key and only then may a new
//     acquisition key/sequence be allocated;
//   - terminal settlement with every outbox drained leaves ActiveSlots == 0.
//
// The frozen MergeRegistryCluster template cannot host new module-level
// operators, so the settlement liveness obligation stays there (explicitly
// selected by merge_registry_compose.go) while this focused model locks the
// retry-after-lost-RPC deadline and exact-release invariants that were the root
// cause of QC-026 and QC-029.
package actors

import (
	"github.com/lonegunmanb/sofa/nib/actorspec"
)

//sofa:actor name=MergeClaimTiming type=MergeClaimTimingActor package=mergeclaimtiming domain_type=MergeClaimTimingDomain constructor=manual
//tla:model_set Tickets = {t1}
//tla:model_set ClaimKeys = {c1, c2}
//tla:bound MaxNow = 6
//tla:bound MaxFirstIssuedAt = 6
//tla:bound MaxIssuedAt = 6
//tla:bound MaxGrantedAt = 6
//tla:bound MaxClaimSeq = 1
//tla:bound MaxActiveSlots = 1
//tla:bound MaxOutboxLen = 1
//tla:bound MaxProbeNonce = 1

// MergeClaimTimingCtrl is the finite claim-timing projection.
type MergeClaimTimingCtrl struct {
	Now             uint64            `tla:"kind=Scalar, desc=Discrete logical clock"`
	Phase           map[string]string `tla:"kind=Map, elem=Tickets, values={idle,issued,granted,releasing,settled}, desc=Acquisition lifecycle phase"`
	ClaimKey        map[string]string `tla:"kind=Map, elem=Tickets, values={none,c1,c2}, desc=Current acquisition key"`
	ClaimSeq        map[string]uint64 `tla:"kind=Map, elem=Tickets, desc=Bounded acquisition sequence"`
	FirstIssuedAt   map[string]uint64 `tla:"kind=Map, elem=Tickets, desc=Immutable first issuance bound to the current key"`
	IssuedAt        map[string]uint64 `tla:"kind=Map, elem=Tickets, desc=Issuance sent by the next ClaimSlot retry"`
	GrantedKey      map[string]string `tla:"kind=Map, elem=Tickets, values={none,c1,c2}, desc=Exact key the registry granted for the live attempt"`
	ReleaseKey      map[string]string `tla:"kind=Map, elem=Tickets, values={none,c1,c2}, desc=Exact granted key retained for ReleaseSlot"`
	GrantedAt       map[string]uint64 `tla:"kind=Map, elem=Tickets, desc=Logical grant instant checked against the first issuance"`
	ActiveSlots     uint64            `tla:"kind=Scalar, desc=Registry slots charged to this ticket"`
	PendingReleases []string          `tla:"kind=Set, elem=Tickets, desc=Terminal or rejected acquisitions owed a ReleaseSlot"`
	OutboxLen       uint64            `tla:"kind=Scalar, desc=Durable terminal outbox depth"`
	// ProbeNonce is an intentional unused decoy: the TLA backend synthesizes a
	// probe channel from the first numeric map unless a *Nonce counter exists.
	ProbeNonce map[string]uint64 `tla:"kind=Map, elem=Tickets, desc=Unused probe-channel decoy"`
}

// TimingRequest is the empty request of a lifecycle transition.
type TimingRequest struct{}

// TimingAck acknowledges one lifecycle transition.
type TimingAck struct{}

// AdvanceTimingClockRequest advances the discrete logical clock.
type AdvanceTimingClockRequest struct {
	Now uint64
}

// AdvanceTimingClockAck acknowledges one clock advance.
type AdvanceTimingClockAck struct{}

// MergeClaimTimingDomain is the marker domain of the TLA-only model.
type MergeClaimTimingDomain interface {
	actorspec.Domain
}

// OnAdvanceTimingClock moves the logical clock forward without moving it back.
//
//sofa:rpc method=AdvanceTimingClock req=AdvanceTimingClockRequest resp=*AdvanceTimingClockAck
func OnTimingAdvanceClock(s *actorspec.Ctx, ctrl *MergeClaimTimingCtrl, dom MergeClaimTimingDomain, req *AdvanceTimingClockRequest) *AdvanceTimingClockAck {
	s.Require(req.Now >= ctrl.Now)
	ctrl.Now = req.Now
	return &AdvanceTimingClockAck{}
}

// OnBeginClaim allocates the first or next acquisition. A retry key is only
// allocated after the previous grant has been released, which is what keeps the
// pending-release token bound to exactly one live acquisition.
//
//sofa:rpc method=TimingBeginClaim req=TimingRequest resp=*TimingAck
func OnTimingBeginClaim(s *actorspec.Ctx, ctrl *MergeClaimTimingCtrl, dom MergeClaimTimingDomain, req *TimingRequest) *TimingAck {
	s.Require(actorspec.MapGet(ctrl.Phase, "t1") == "idle")
	if actorspec.MapGet(ctrl.ClaimKey, "t1") == "none" {
		actorspec.MapSet(&ctrl.ClaimKey, "t1", "c1")
		actorspec.MapSet(&ctrl.ClaimSeq, "t1", 0)
	} else {
		nextSeq := actorspec.MapGet(ctrl.ClaimSeq, "t1") + 1
		actorspec.MapSet(&ctrl.ClaimSeq, "t1", nextSeq)
		if actorspec.MapGet(ctrl.ClaimKey, "t1") == "c1" {
			actorspec.MapSet(&ctrl.ClaimKey, "t1", "c2")
		} else {
			actorspec.MapSet(&ctrl.ClaimKey, "t1", "c1")
		}
	}
	issuedAt := ctrl.Now + 1
	actorspec.MapSet(&ctrl.FirstIssuedAt, "t1", issuedAt)
	actorspec.MapSet(&ctrl.IssuedAt, "t1", issuedAt)
	actorspec.MapSet(&ctrl.GrantedAt, "t1", 0)
	actorspec.MapSet(&ctrl.Phase, "t1", "issued")
	return &TimingAck{}
}

// OnRetryIssuedClaim models a ClaimSlot RPC that was lost before delivery. The
// retry re-sends the immutable first issuance for the same (ClaimKey, ClaimSeq)
// instead of sampling a fresh deadline.
//
//sofa:rpc method=TimingRetryIssuedClaim req=TimingRequest resp=*TimingAck
func OnTimingRetryIssuedClaim(s *actorspec.Ctx, ctrl *MergeClaimTimingCtrl, dom MergeClaimTimingDomain, req *TimingRequest) *TimingAck {
	s.Require(actorspec.MapGet(ctrl.Phase, "t1") == "issued")
	s.Require(actorspec.MapGet(ctrl.FirstIssuedAt, "t1") != 0)
	actorspec.MapSet(&ctrl.IssuedAt, "t1", actorspec.MapGet(ctrl.FirstIssuedAt, "t1"))
	return &TimingAck{}
}

// OnGrantClaim grants the current acquisition inside its immutable first
// issuance deadline.
//
//sofa:rpc method=TimingGrantClaim req=TimingRequest resp=*TimingAck
func OnTimingGrantClaim(s *actorspec.Ctx, ctrl *MergeClaimTimingCtrl, dom MergeClaimTimingDomain, req *TimingRequest) *TimingAck {
	s.Require(actorspec.MapGet(ctrl.Phase, "t1") == "issued")
	s.Require(actorspec.MapGet(ctrl.FirstIssuedAt, "t1") != 0)
	s.Require(ctrl.Now <= actorspec.MapGet(ctrl.FirstIssuedAt, "t1")+2+1)
	s.Require(ctrl.ActiveSlots == 0)
	actorspec.MapSet(&ctrl.GrantedKey, "t1", actorspec.MapGet(ctrl.ClaimKey, "t1"))
	actorspec.MapSet(&ctrl.GrantedAt, "t1", ctrl.Now)
	ctrl.ActiveSlots = ctrl.ActiveSlots + 1
	actorspec.MapSet(&ctrl.Phase, "t1", "granted")
	return &TimingAck{}
}

// OnLaunchRejected retains the exact granted key for compensation and blocks a
// new acquisition until that release is confirmed.
//
//sofa:rpc method=TimingLaunchRejected req=TimingRequest resp=*TimingAck
func OnTimingLaunchRejected(s *actorspec.Ctx, ctrl *MergeClaimTimingCtrl, dom MergeClaimTimingDomain, req *TimingRequest) *TimingAck {
	s.Require(actorspec.MapGet(ctrl.Phase, "t1") == "granted")
	s.Require(actorspec.MapGet(ctrl.GrantedKey, "t1") != "none")
	actorspec.MapSet(&ctrl.ReleaseKey, "t1", actorspec.MapGet(ctrl.GrantedKey, "t1"))
	actorspec.SetAdd(&ctrl.PendingReleases, "t1")
	actorspec.MapSet(&ctrl.Phase, "t1", "releasing")
	return &TimingAck{}
}

// OnReleaseRejectedClaim releases the exact key retained by the rejection.
//
//sofa:rpc method=TimingReleaseRejectedClaim req=TimingRequest resp=*TimingAck
func OnTimingReleaseRejectedClaim(s *actorspec.Ctx, ctrl *MergeClaimTimingCtrl, dom MergeClaimTimingDomain, req *TimingRequest) *TimingAck {
	s.Require(actorspec.MapGet(ctrl.Phase, "t1") == "releasing")
	s.Require(actorspec.SetHas(ctrl.PendingReleases, "t1"))
	s.Require(actorspec.MapGet(ctrl.ReleaseKey, "t1") == actorspec.MapGet(ctrl.GrantedKey, "t1"))
	s.Require(ctrl.ActiveSlots > 0)
	ctrl.ActiveSlots = ctrl.ActiveSlots - 1
	actorspec.SetDel(&ctrl.PendingReleases, "t1")
	actorspec.MapSet(&ctrl.ReleaseKey, "t1", "none")
	actorspec.MapSet(&ctrl.Phase, "t1", "idle")
	return &TimingAck{}
}

// OnSettleClaim settles the live acquisition and publishes one terminal outbox
// row. The exact granted key remains the release target.
//
//sofa:rpc method=TimingSettleClaim req=TimingRequest resp=*TimingAck
func OnTimingSettleClaim(s *actorspec.Ctx, ctrl *MergeClaimTimingCtrl, dom MergeClaimTimingDomain, req *TimingRequest) *TimingAck {
	s.Require(actorspec.MapGet(ctrl.Phase, "t1") == "granted")
	s.Require(actorspec.MapGet(ctrl.GrantedKey, "t1") != "none")
	actorspec.MapSet(&ctrl.ReleaseKey, "t1", actorspec.MapGet(ctrl.GrantedKey, "t1"))
	actorspec.SetAdd(&ctrl.PendingReleases, "t1")
	actorspec.MapSet(&ctrl.Phase, "t1", "settled")
	ctrl.OutboxLen = ctrl.OutboxLen + 1
	return &TimingAck{}
}

// OnReleaseSettledClaim releases the exact key of a terminal settlement.
//
//sofa:rpc method=TimingReleaseSettledClaim req=TimingRequest resp=*TimingAck
func OnTimingReleaseSettledClaim(s *actorspec.Ctx, ctrl *MergeClaimTimingCtrl, dom MergeClaimTimingDomain, req *TimingRequest) *TimingAck {
	s.Require(actorspec.MapGet(ctrl.Phase, "t1") == "settled")
	s.Require(actorspec.SetHas(ctrl.PendingReleases, "t1"))
	s.Require(actorspec.MapGet(ctrl.ReleaseKey, "t1") == actorspec.MapGet(ctrl.GrantedKey, "t1"))
	s.Require(ctrl.ActiveSlots > 0)
	ctrl.ActiveSlots = ctrl.ActiveSlots - 1
	actorspec.SetDel(&ctrl.PendingReleases, "t1")
	return &TimingAck{}
}

// OnDrainTimingOutbox drains one terminal outbox row.
//
//sofa:rpc method=TimingDrainOutbox req=TimingRequest resp=*TimingAck
func OnTimingDrainOutbox(s *actorspec.Ctx, ctrl *MergeClaimTimingCtrl, dom MergeClaimTimingDomain, req *TimingRequest) *TimingAck {
	s.Require(ctrl.OutboxLen > 0)
	ctrl.OutboxLen = ctrl.OutboxLen - 1
	return &TimingAck{}
}

// Inv_RetryIssuanceStable asserts every live attempt still carries the first
// issuance bound to its acquisition key.
func Inv_RetryIssuanceStable(ctrl *MergeClaimTimingCtrl) bool {
	return actorspec.Implies(actorspec.MapGet(ctrl.Phase, "t1") == "issued" || actorspec.MapGet(ctrl.Phase, "t1") == "granted",
		actorspec.MapGet(ctrl.IssuedAt, "t1") != 0 &&
			actorspec.MapGet(ctrl.IssuedAt, "t1") == actorspec.MapGet(ctrl.FirstIssuedAt, "t1"))
}

// Inv_GrantWithinFirstIssuance asserts a grant never uses a refreshed deadline.
func Inv_GrantWithinFirstIssuance(ctrl *MergeClaimTimingCtrl) bool {
	return actorspec.Implies(actorspec.MapGet(ctrl.Phase, "t1") == "granted" ||
		actorspec.MapGet(ctrl.Phase, "t1") == "releasing" ||
		actorspec.MapGet(ctrl.Phase, "t1") == "settled",
		actorspec.MapGet(ctrl.GrantedAt, "t1") <= actorspec.MapGet(ctrl.FirstIssuedAt, "t1")+2+1)
}

// Inv_ReleaseTargetsExactGrant asserts a pending release always names the exact
// key the registry granted, including a retry acquisition.
func Inv_ReleaseTargetsExactGrant(ctrl *MergeClaimTimingCtrl) bool {
	return actorspec.Implies(actorspec.SetHas(ctrl.PendingReleases, "t1"),
		actorspec.MapGet(ctrl.ReleaseKey, "t1") != "none" &&
			actorspec.MapGet(ctrl.ReleaseKey, "t1") == actorspec.MapGet(ctrl.GrantedKey, "t1"))
}

// Inv_DrainedSettlementNoLeak asserts terminal settlement with every outbox
// drained leaves no charged slot behind.
func Inv_DrainedSettlementNoLeak(ctrl *MergeClaimTimingCtrl) bool {
	return actorspec.Implies(actorspec.MapGet(ctrl.Phase, "t1") == "settled" &&
		actorspec.SetLen(ctrl.PendingReleases) == 0 && ctrl.OutboxLen == 0,
		ctrl.ActiveSlots == 0)
}

// Live_DrainedSettlementNoLeak is the henceforth form of the settlement safety
// obligation: no drained terminal state may ever keep an active slot.
func Live_DrainedSettlementNoLeak(ctrl *MergeClaimTimingCtrl) bool {
	return actorspec.Always(actorspec.Implies(actorspec.MapGet(ctrl.Phase, "t1") == "settled" &&
		actorspec.SetLen(ctrl.PendingReleases) == 0 && ctrl.OutboxLen == 0,
		ctrl.ActiveSlots == 0))
}
