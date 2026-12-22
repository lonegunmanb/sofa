package domain

import (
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
		return regtypes.ClaimProjection{Outcome: regtypes.ClaimRejected}, resp, err
	}
	beforeHasActive, beforeMaxActive, beforeHasPending, beforeMaxPending :=
		OwnerGenerationSnapshotFor(st, req.OwnerNamespace, req.OwnerKind, req.RunID, req.NodeAddr)
	verdict, resp, err := Claim(st, pol, req, now)
	if err != nil {
		return regtypes.ClaimProjection{Outcome: regtypes.ClaimRejected}, nil, err
	}
	leaseKey := strings.TrimSpace(req.LeaseKey)
	owner := OwnerScopeKeyFor(req.OwnerNamespace, req.OwnerKind, req.RunID, req.NodeAddr)
	gen := claimLeaseGen(st, snap, req, owner, verdict, leaseKey,
		beforeHasActive, beforeMaxActive, beforeHasPending, beforeMaxPending)
	proj := regtypes.ClaimProjection{OwnerKey: owner, LeaseGen: gen}
	proj.Outcome = claimOutcomeAfter(snap, st, req, leaseKey, verdict, &proj)
	return proj, resp, nil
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
		for _, lease := range st.Leases {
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
	return proj, resp, nil
}
