package domain

import (
	"maps"
	"slices"
	"strings"
	"time"

	regtypes "github.com/lonegunmanb/sofa/nib/actor/registry"
)

// ClaimSlotWithProjection evaluates Claim and returns the typed projection the
// generated actor uses to update its control state. snap is the control state
// captured before Claim so generation and drain ownership transitions can be
// derived without hidden request fields.
func ClaimSlotWithProjection(st *State, snap regtypes.ControlSnapshot, pol Policy, req *regtypes.ClaimSlotReq, now time.Time) (regtypes.ClaimProjection, *regtypes.ClaimSlotResp, error) {
	if req == nil {
		_, resp, err := Claim(st, pol, nil, now)
		return regtypes.NewClaimRejectedProjection(), resp, err
	}
	beforeHasActive, beforeMaxActive, beforeHasPending, beforeMaxPending :=
		OwnerGenerationSnapshotFor(st, req.OwnerNamespace, req.OwnerKind, req.RunID, req.NodeAddr)
	drainBefore := drainFingerprint(st.ActiveDrain)
	drainGenBefore := uint64(0)
	if st.ActiveDrain != nil {
		drainGenBefore = st.ActiveDrain.Generation
	}
	verdict, resp, err := Claim(st, pol, req, now)
	if err != nil {
		return regtypes.NewClaimRejectedProjection(), nil, err
	}
	leaseKey := strings.TrimSpace(req.LeaseKey)
	owner := OwnerScopeKeyFor(req.OwnerNamespace, req.OwnerKind, req.RunID, req.NodeAddr)
	gen := claimLeaseGen(st, snap, req, owner, verdict, leaseKey,
		beforeHasActive, beforeMaxActive, beforeHasPending, beforeMaxPending)
	proj := regtypes.ClaimProjection{OwnerKey: owner, LeaseGen: gen}
	if afterActive, _, _, _ := OwnerGenerationSnapshotFor(st, req.OwnerNamespace, req.OwnerKind, req.RunID, req.NodeAddr); afterActive && owner != "" {
		proj.OwnerActiveGen = max(snap.OwnerActiveGen[owner], 1)
	}
	outcome := claimOutcomeAfter(snap, st, req, leaseKey, verdict, &proj)
	assignDrainGeneration(st, snap, &proj.DrainHolderKey, &proj.DrainHolderGen, proj.LeaseGen, leaseKey)
	syncDrainEpoch(st, snap, drainBefore)
	stabilizeSameOwnerDrainGeneration(st, snap, &proj, outcome, owner, proj.LeaseGen, drainGenBefore)
	return claimProjectionFor(outcome, proj), resp, nil
}

// stabilizeSameOwnerDrainGeneration keeps a surviving drain reservation on the
// same owner ahead of the active and pending generations this transition
// projects. Without it, a fresh claim for an owner that already holds a drain
// could write a higher active generation than the reservation's generation and
// violate Inv_NoSupersededPendingOrDrain.
func stabilizeSameOwnerDrainGeneration(st *State, snap regtypes.ControlSnapshot, proj *regtypes.ClaimProjection,
	outcome regtypes.ClaimOutcome, owner string, leaseGen uint64, oldGen uint64) {
	if st == nil || st.ActiveDrain == nil || owner == "" || proj == nil {
		return
	}
	switch outcome {
	case regtypes.ClaimGrantedDraining, regtypes.ClaimQueuedDrainRetargeted:
	default:
		return
	}
	drainOwner := OwnerScopeKeyFor(st.ActiveDrain.OwnerNamespace, st.ActiveDrain.OwnerKind, st.ActiveDrain.RunID, st.ActiveDrain.NodeAddr)
	if drainOwner != owner || !IsCanonicalLeaseKey(st.ActiveDrain.LeaseKey) {
		return
	}
	need := max(st.ActiveDrain.Generation, leaseGen, proj.OwnerActiveGen,
		snap.OwnerActiveGen[owner], snap.OwnerPendingGen[owner])
	if st.ActiveDrain.Generation <= need {
		st.ActiveDrain.Generation = need + 1
	}
	proj.DrainHolderKey = st.ActiveDrain.LeaseKey
	proj.DrainHolderOwner = drainOwner
	proj.DrainHolderGen = st.ActiveDrain.Generation
	if st.ActiveDrain.Generation != oldGen {
		st.DrainEpoch = snap.DrainEpoch + 1
	}
}

func claimProjectionFor(outcome regtypes.ClaimOutcome, p regtypes.ClaimProjection) regtypes.ClaimProjection {
	switch outcome {
	case regtypes.ClaimGranted:
		return regtypes.NewClaimGrantedProjection(p.OwnerKey, p.LeaseGen, p.OwnerActiveGen)
	case regtypes.ClaimGrantedDraining:
		return regtypes.NewClaimGrantedDrainingProjection(p.OwnerKey, p.LeaseGen, p.OwnerActiveGen, p.DrainHolderKey, p.DrainHolderOwner, p.DrainHolderGen)
	case regtypes.ClaimIdempotent:
		return regtypes.NewClaimIdempotentProjection(p.OwnerKey, p.LeaseGen, p.OwnerActiveGen)
	case regtypes.ClaimQueued:
		return regtypes.NewClaimQueuedProjection(p.OwnerKey, p.LeaseGen, p.OwnerActiveGen)
	case regtypes.ClaimQueuedReserved:
		return regtypes.NewClaimQueuedReservedProjection(p.OwnerKey, p.LeaseGen, p.OwnerActiveGen)
	case regtypes.ClaimQueuedNoDrain:
		return regtypes.NewClaimQueuedNoDrainProjection(p.OwnerKey, p.LeaseGen, p.OwnerActiveGen)
	case regtypes.ClaimQueuedDrainRetargeted:
		return regtypes.NewClaimQueuedDrainRetargetedProjection(p.OwnerKey, p.LeaseGen, p.OwnerActiveGen, p.DrainHolderKey, p.DrainHolderOwner, p.DrainHolderGen)
	case regtypes.ClaimDrainBlocked:
		return regtypes.NewClaimDrainBlockedProjection()
	case regtypes.ClaimRejectedDrainCleared:
		return regtypes.NewClaimRejectedDrainClearedProjection()
	case regtypes.ClaimRejectedDrainRetargeted:
		return regtypes.NewClaimRejectedDrainRetargetedProjection(p.OwnerKey, p.LeaseGen, p.OwnerActiveGen, p.DrainHolderKey, p.DrainHolderOwner, p.DrainHolderGen)
	case regtypes.ClaimNoFit:
		return regtypes.NewClaimNoFitProjection()
	default:
		return regtypes.NewClaimRejectedProjection()
	}
}

func drainFingerprint(drain *regtypes.DrainReservation) string {
	if drain == nil {
		return ""
	}
	return strings.Join([]string{
		drain.LeaseKey, drain.OwnerNamespace, drain.OwnerKind, drain.RunID, drain.NodeAddr,
		drain.TargetProcessID,
	}, "|")
}

// syncDrainEpoch mirrors the generated control-state fence: the epoch advances
// exactly when this transition actually changed the drain reservation.
func syncDrainEpoch(st *State, snap regtypes.ControlSnapshot, before string) {
	if st == nil {
		return
	}
	st.DrainEpoch = snap.DrainEpoch
	if drainFingerprint(st.ActiveDrain) != before {
		st.DrainEpoch = snap.DrainEpoch + 1
	}
}

// assignDrainGeneration persists the generation the generated control update
// will expose so strict parity can compare DrainGen exactly.
func assignDrainGeneration(st *State, snap regtypes.ControlSnapshot, holderKey *string, holderGen *uint64, leaseGen uint64, leaseKey string) {
	if st == nil || st.ActiveDrain == nil {
		return
	}
	if holderKey != nil && holderGen != nil && *holderGen > 0 && *holderKey == st.ActiveDrain.LeaseKey {
		st.ActiveDrain.Generation = *holderGen
		return
	}
	if st.ActiveDrain.LeaseKey == leaseKey && leaseGen > 0 {
		st.ActiveDrain.Generation = leaseGen
		return
	}
	if st.ActiveDrain.Generation == 0 {
		var key, owner string
		var gen uint64
		populateDrainProjection(snap, st, &key, &owner, &gen)
		st.ActiveDrain.Generation = gen
	}
}

func claimLeaseGen(st *State, snap regtypes.ControlSnapshot, req *regtypes.ClaimSlotReq,
	owner string, verdict Verdict, leaseKey string,
	beforeHasActive bool, beforeMaxActive string, beforeHasPending bool, beforeMaxPending string) uint64 {
	if owner == "" || !IsCanonicalLeaseKey(leaseKey) {
		return 0
	}
	prevActive := snap.OwnerActiveGen[owner]
	prevPending := snap.OwnerPendingGen[owner]
	nextOrd := max(prevActive, prevPending) + 1
	switch verdict {
	case ClaimGranted:
		if beforeHasActive && prevActive > 0 && prevPending == 0 &&
			!LeaseKeySupersedes(leaseKey, beforeMaxActive) {
			return prevActive
		}
		return nextOrd
	case ClaimIdempotent:
		return idempotentLeaseGen(st, req, prevActive, prevPending, nextOrd, leaseKey)
	case ClaimQueued:
		if beforeHasPending && leaseKey == beforeMaxPending && prevPending > prevActive {
			return prevPending
		}
		return nextOrd
	default:
		return prevActive
	}
}

func idempotentLeaseGen(st *State, req *regtypes.ClaimSlotReq,
	prevActive, prevPending, nextOrd uint64, leaseKey string) uint64 {
	_, _, afterHasPending, afterMaxPending :=
		OwnerGenerationSnapshotFor(st, req.OwnerNamespace, req.OwnerKind, req.RunID, req.NodeAddr)
	if afterHasPending && LeaseKeySupersedes(afterMaxPending, leaseKey) {
		return prevActive
	}
	if prevActive > 0 && prevPending == 0 {
		return prevActive
	}
	return nextOrd
}

func claimOutcomeAfter(snap regtypes.ControlSnapshot, st *State, req *regtypes.ClaimSlotReq,
	leaseKey string, verdict Verdict, proj *regtypes.ClaimProjection) regtypes.ClaimOutcome {
	switch verdict {
	case ClaimGranted:
		return claimGrantedOutcome(snap, st, proj, leaseKey)
	case ClaimIdempotent:
		return regtypes.ClaimIdempotent
	case ClaimQueued:
		return claimQueuedOutcome(snap, st, proj, leaseKey)
	case ClaimDrainBlocked:
		return regtypes.ClaimDrainBlocked
	case ClaimNoFit:
		return regtypes.ClaimNoFit
	default:
		return claimRejectedOutcome(snap, st, proj, leaseKey)
	}
}

func claimGrantedOutcome(snap regtypes.ControlSnapshot, st *State, proj *regtypes.ClaimProjection, leaseKey string) regtypes.ClaimOutcome {
	if st.ActiveDrain == nil || st.ActiveDrain.LeaseKey == leaseKey {
		return regtypes.ClaimGranted
	}
	key, owner, gen := "", "", uint64(0)
	populateDrainProjection(snap, st, &key, &owner, &gen)
	if snap.DrainActive && snap.DrainHolder == key && snap.DrainOwner == owner && snap.DrainGen == gen {
		return regtypes.ClaimGrantedDraining
	}
	proj.DrainHolderKey, proj.DrainHolderOwner, proj.DrainHolderGen = key, owner, gen
	return regtypes.ClaimGrantedDraining
}

func claimQueuedOutcome(snap regtypes.ControlSnapshot, st *State, proj *regtypes.ClaimProjection, leaseKey string) regtypes.ClaimOutcome {
	if st.ActiveDrain == nil {
		return regtypes.ClaimQueuedNoDrain
	}
	if st.ActiveDrain.LeaseKey == leaseKey {
		return regtypes.ClaimQueuedReserved
	}
	if !snap.DrainActive || snap.DrainHolder != st.ActiveDrain.LeaseKey {
		populateDrainProjection(snap, st, &proj.DrainHolderKey, &proj.DrainHolderOwner, &proj.DrainHolderGen)
		return regtypes.ClaimQueuedDrainRetargeted
	}
	return regtypes.ClaimQueued
}

func claimRejectedOutcome(snap regtypes.ControlSnapshot, st *State, proj *regtypes.ClaimProjection, leaseKey string) regtypes.ClaimOutcome {
	if st.ActiveDrain == nil {
		if snap.DrainActive {
			return regtypes.ClaimRejectedDrainCleared
		}
		return regtypes.ClaimRejected
	}
	holder := st.ActiveDrain.LeaseKey
	if holder == "" || holder == leaseKey || (snap.DrainActive && snap.DrainHolder == holder) {
		return regtypes.ClaimRejected
	}
	populateDrainProjection(snap, st, &proj.DrainHolderKey, &proj.DrainHolderOwner, &proj.DrainHolderGen)
	return regtypes.ClaimRejectedDrainRetargeted
}

func populateDrainProjection(snap regtypes.ControlSnapshot, st *State, keyOut *string, ownerOut *string, genOut *uint64) {
	if st == nil || st.ActiveDrain == nil {
		*keyOut, *ownerOut, *genOut = "", "", 0
		return
	}
	holder := st.ActiveDrain
	*keyOut = holder.LeaseKey
	dOwner := OwnerScopeKeyFor(holder.OwnerNamespace, holder.OwnerKind, holder.RunID, holder.NodeAddr)
	if dOwner == "" || !IsCanonicalLeaseKey(holder.LeaseKey) {
		*ownerOut = ""
		*genOut = 0
		return
	}
	*ownerOut = dOwner
	active := snap.OwnerActiveGen[dOwner]
	pending := snap.OwnerPendingGen[dOwner]
	if pending > active {
		*genOut = pending
		return
	}
	*genOut = max(active, pending) + 1
}

func locateReleaseOwner(st *State, req *regtypes.ReleaseSlotReq) (string, string, string, string) {
	leaseID := strings.TrimSpace(req.LeaseID)
	leaseKey := strings.TrimSpace(req.LeaseKey)
	if leaseID != "" {
		if lease, ok := st.Leases[leaseID]; ok {
			return lease.OwnerNamespace, lease.OwnerKind, lease.RunID, lease.NodeAddr
		}
	}
	if leaseKey != "" {
		for _, id := range slices.Sorted(maps.Keys(st.Leases)) {
			lease := st.Leases[id]
			if lease.LeaseKey == leaseKey {
				return lease.OwnerNamespace, lease.OwnerKind, lease.RunID, lease.NodeAddr
			}
		}
		for _, claim := range st.PendingQueue {
			if claim.LeaseKey == leaseKey {
				return claim.OwnerNamespace, claim.OwnerKind, claim.RunID, claim.NodeAddr
			}
		}
		if fence, ok := st.ClaimIssuances[leaseKey]; ok {
			return fence.OwnerNamespace, fence.OwnerKind, fence.RunID, fence.NodeAddr
		}
	}
	return "", "", "", ""
}

// ReleaseSlotWithProjection evaluates Release and returns the typed projection
// for the generated control-state patch.
func ReleaseSlotWithProjection(st *State, snap regtypes.ControlSnapshot, pol Policy, req *regtypes.ReleaseSlotReq, now time.Time) (regtypes.ReleaseProjection, *regtypes.ReleaseSlotResp, error) {
	if req == nil {
		_, resp, err := Release(st, pol, nil, now)
		return regtypes.ReleaseProjection{Outcome: regtypes.ReleaseAlreadyEmpty}, resp, err
	}
	relNamespace, relKind, relRunID, relNodeAddr := locateReleaseOwner(st, req)
	drainBefore := drainFingerprint(st.ActiveDrain)
	verdict, resp, err := Release(st, pol, req, now)
	if err != nil {
		return regtypes.ReleaseProjection{Outcome: regtypes.ReleaseAlreadyEmpty}, nil, err
	}
	owner := OwnerScopeKeyFor(relNamespace, relKind, relRunID, relNodeAddr)
	proj := regtypes.ReleaseProjection{OwnerKey: owner}
	hasActive, _, hasPending, _ := OwnerGenerationSnapshotFor(st, relNamespace, relKind, relRunID, relNodeAddr)
	if hasActive {
		proj.RemainingActiveGen = snap.OwnerActiveGen[owner]
	}
	if hasPending {
		proj.RemainingPendingGen = snap.OwnerPendingGen[owner]
	}
	switch verdict {
	case ReleaseFreed:
		proj.Outcome = regtypes.ReleaseFreed
	case ReleaseReservation:
		if st.ActiveDrain != nil && st.ActiveDrain.LeaseKey != strings.TrimSpace(req.LeaseKey) {
			populateDrainProjection(snap, st, &proj.DrainHolderKey, &proj.DrainHolderOwner, &proj.DrainHolderGen)
			proj.Outcome = regtypes.ReleaseReservationRetargeted
		} else {
			proj.Outcome = regtypes.ReleaseReservation
		}
	case ReleaseClosed:
		proj.Outcome = regtypes.ReleaseClosed
	default:
		proj.Outcome = regtypes.ReleaseAlreadyEmpty
	}
	assignDrainGeneration(st, snap, &proj.DrainHolderKey, &proj.DrainHolderGen, 0, strings.TrimSpace(req.LeaseKey))
	syncDrainEpoch(st, snap, drainBefore)
	return proj, resp, nil
}
