// Package actors holds the model-driven actor specifications consumed by
// `sofa-spec-gen`. This file is deliberately TLA-only: ClaimLifecycleGC has no
// production Go package, because it models the bounded-collection proof of the
// ProcessRegistryActor ClosedClaims ledger rather than a second running Actor.
//
// Slice 202 introduces the two-layer proof matrix from the Stage 13 design:
//
//  1. ProcessRegistry proves the clock-free closure safety: a key that entered
//     ClosedClaims is never re-granted while its tombstone exists.
//  2. ClaimLifecycleGC proves the time-bounded collection safety: when
//     ClosedClaimTTL > MaxClaimLifetime + 2*MaxClockSkew, collecting an expired
//     tombstone cannot let a late or retransmitted Claim(ClaimKey) acquire a
//     lease, and a claim that legally entered PendingQueue is never evicted by
//     the passage of time.
//
// The model uses a discrete logical clock bounded by MaxNow. Claim deadlines are
// absolute logical-time values supplied by the environment; a new admission must
// satisfy Now <= Deadline <= Now + (MaxClaimLifetime + MaxClockSkew), which is the
// production first-admission rule. A queued claim keeps its original deadline and
// is granted without re-checking Now, which is exactly why a long GPU wait never
// expires. Issued/Deadline model the bounded immutable first-issuance fence: they
// outlive ClosedClaims collection, so a replay that arrives after the tombstone is
// gone is still revalidated against its original first-admission deadline. ClosedAt
// and Closed are the only fields the bounded GC timer collects; Issued and Deadline
// are the explicitly bounded first-issuance fence, not a second tombstone ledger.
//
// Slice 202 QC round 6 additionally models the pre-Slice-202 zero-IssuedAt
// compatibility path. Legacy admissions are marked with a permanent witness:
// unlike a caller-supplied IssuedAt, their timestamp cannot be revalidated after
// collection. Explicit-IssuedAt callers use the prunable fence. MaxNow now runs
// beyond the whole retention window, so TLC checks replay rejection after both
// the ClosedClaims tombstone and any prunable evidence are gone.
package claimgc

import (
	"time"

	"github.com/lonegunmanb/sofa/nib/actorspec"
)

//sofa:actor name=ClaimLifecycleGC type=ClaimLifecycleGCActor package=claimgc domain_type=ClaimGCDomain constructor=manual
//tla:model_set ClaimKeys = {c1}
//tla:bound MaxNow = 20
//tla:bound MaxDeadline = 23
//tla:bound MaxAdmittedAt = 20
//tla:bound MaxClosedAt = 20
//tla:bound MaxChecked = 20
//tla:bound MaxProbeNonce = 1

// ClaimGCMaxClaimLifetime is the model's logical MaxClaimLifetime.
const ClaimGCMaxClaimLifetime = 2

// ClaimGCMaxClockSkew is the model's logical MaxClockSkew.
const ClaimGCMaxClockSkew = 1

// ClaimGCClosedClaimTTL is the model's logical ClosedClaimTTL. It is strictly
// greater than MaxClaimLifetime + 2*MaxClockSkew, the production invariant.
const ClaimGCClosedClaimTTL = 5

// ClaimGCSeqCtrl is the finite control projection of the lifecycle model.
type ClaimGCSeqCtrl struct {
	Now        uint64            `tla:"kind=Scalar, desc=Discrete logical clock"`
	Issued     map[string]bool   `tla:"kind=Map, elem=ClaimKey, desc=Whether the bounded first-issuance fence exists"`
	Queued     map[string]bool   `tla:"kind=Map, elem=ClaimKey, desc=Whether the ClaimKey waits in PendingQueue"`
	Leased     map[string]bool   `tla:"kind=Map, elem=ClaimKey, desc=Whether the ClaimKey holds a lease"`
	Closed     map[string]bool   `tla:"kind=Map, elem=ClaimKey, desc=Whether the ClaimKey carries a ClosedClaims tombstone"`
	ClosedOnce map[string]bool   `tla:"kind=Map, elem=ClaimKey, desc=Whether the ClaimKey was ever closed"`
	Released   map[string]bool   `tla:"kind=Map, elem=ClaimKey, desc=Durable release witness that outlives tombstone collection"`
	Legacy     map[string]bool   `tla:"kind=Map, elem=ClaimKey, desc=Zero-IssuedAt compatibility witness that is never time-pruned"`
	Rejected   map[string]bool   `tla:"kind=Map, elem=ClaimKey, desc=Whether a late claim was rejected"`
	Deadline   map[string]uint64 `tla:"kind=Map, elem=ClaimKey, desc=Immutable first-admission ClaimDeadline fence"`
	AdmittedAt map[string]uint64 `tla:"kind=Map, elem=ClaimKey, desc=Logical time of the current admission"`
	ClosedAt   map[string]uint64 `tla:"kind=Map, elem=ClaimKey, desc=Logical time the tombstone was written"`
	Checked    map[string]uint64 `tla:"kind=Map, elem=ClaimKey, desc=Logical time of the last GC or evidence-pressure decision"`
	// ProbeNonce is an intentional unused decoy: the TLA backend synthesizes a probe
	// channel from the first numeric map unless a *Nonce counter exists. Without it the
	// logical-time gauges above would be mistaken for probe slots and throttle the clock.
	ProbeNonce map[string]uint64 `tla:"kind=Map, elem=ClaimKey, desc=Unused probe-channel decoy"`
}

// AdvanceClockRequest is the environment tick.
type AdvanceClockRequest struct {
	Now uint64
}

// AdvanceClockResponse is an empty ack.
type AdvanceClockResponse struct{}

// AdmitClaimRequest asks the registry to admit or reject one ClaimKey.
type AdmitClaimRequest struct {
	ClaimKey string
	Deadline uint64
	Legacy   bool
}

// AdmitClaimResponse is an empty ack.
type AdmitClaimResponse struct{}

// GrantClaimRequest promotes one queued claim to a lease.
type GrantClaimRequest struct {
	ClaimKey string
}

// GrantClaimResponse is an empty ack.
type GrantClaimResponse struct{}

// ReleaseClaimRequest closes one claim through any of the three closure paths.
type ReleaseClaimRequest struct {
	ClaimKey string
}

// ReleaseClaimResponse is an empty ack.
type ReleaseClaimResponse struct{}

// CollectClosedRequest asks the bounded GC reminder to collect one tombstone.
type CollectClosedRequest struct {
	ClaimKey string
}

// CollectClosedResponse is an empty ack.
type CollectClosedResponse struct{}

// GCAdmitOutcome is the total first-admission verdict enum.
type GCAdmitOutcome string

// GCAdmitOutcome values.
const (
	GCAdmitQueuedNew     GCAdmitOutcome = "queued_new"
	GCAdmitQueuedRetry   GCAdmitOutcome = "queued_retry"
	GCAdmitRejectedNew   GCAdmitOutcome = "rejected_new"
	GCAdmitRejectedRetry GCAdmitOutcome = "rejected_retry"
	GCAdmitTracked       GCAdmitOutcome = "tracked"
)

// GCGrantOutcome is the total grant verdict enum.
type GCGrantOutcome string

// GCGrantOutcome values.
const (
	GCGrantLeased GCGrantOutcome = "leased"
	GCGrantMissed GCGrantOutcome = "missed"
)

// GCSweepOutcome is the total tombstone collection verdict enum.
type GCSweepOutcome string

// GCSweepOutcome values.
const (
	GCSweepCollected GCSweepOutcome = "collected"
	GCSweepSkipped   GCSweepOutcome = "skipped"
)

// EvictEvidenceRequest asks the bounded evidence cache to prune one stale fence.
type EvictEvidenceRequest struct {
	ClaimKey string
}

// EvictEvidenceResponse is an empty ack.
type EvictEvidenceResponse struct{}

// GCEvictOutcome is the total evidence-prune verdict enum.
type GCEvictOutcome string

// GCEvictOutcome values.
const (
	GCEvictPruned   GCEvictOutcome = "pruned"
	GCEvictRetained GCEvictOutcome = "retained"
)

// GCReleaseOutcome is the total release verdict enum of the lifecycle model.
type GCReleaseOutcome string

// GCReleaseOutcome values.
const (
	GCReleaseTrackedClosed   GCReleaseOutcome = "tracked_closed"
	GCReleaseUntrackedClosed GCReleaseOutcome = "untracked_closed"
	GCReleaseIdleClosed      GCReleaseOutcome = "idle_closed"
)

// ClaimGCDomain is the pure decision interface of the lifecycle model.
type ClaimGCDomain interface {
	actorspec.Domain
	AdmitClaim(req AdmitClaimRequest) GCAdmitOutcome
	GrantClaim(req GrantClaimRequest) GCGrantOutcome
	ReleaseClaim(req ReleaseClaimRequest) GCReleaseOutcome
	CollectClosed(req CollectClosedRequest) GCSweepOutcome
	EvictEvidence(req EvictEvidenceRequest) GCEvictOutcome
}

// OnAdvanceClock moves the discrete logical clock forward. It never moves it
// backwards; a stale tick is rejected by the guard.
//
//sofa:rpc method=AdvanceClock req=AdvanceClockRequest resp=*AdvanceClockResponse
func OnAdvanceClock(s *actorspec.Ctx, ctrl *ClaimGCSeqCtrl, dom ClaimGCDomain, req AdvanceClockRequest) *AdvanceClockResponse {
	s.Require(req.Now >= ctrl.Now)
	ctrl.Now = req.Now
	return &AdvanceClockResponse{}
}

// OnAdmitClaim applies the first-admission / retry / late-rejection split. Every
// branch carries a firewall that makes the model choose only the verdict its
// state agrees with.
//
//sofa:rpc method=AdmitClaim req=AdmitClaimRequest resp=*AdmitClaimResponse
func OnAdmitClaim(s *actorspec.Ctx, ctrl *ClaimGCSeqCtrl, dom ClaimGCDomain, req AdmitClaimRequest) *AdmitClaimResponse {
	outcome := actorspec.Eval[GCAdmitOutcome](dom.AdmitClaim(req))
	switch outcome {
	case GCAdmitQueuedNew:
		s.BranchRequire(!ctrl.Released[req.ClaimKey] && !ctrl.Issued[req.ClaimKey] && !ctrl.Closed[req.ClaimKey] &&
			ctrl.Now <= req.Deadline && req.Deadline <= ctrl.Now+2+1)
		actorspec.MapSet(&ctrl.Issued, req.ClaimKey, true)
		actorspec.MapSet(&ctrl.Queued, req.ClaimKey, true)
		actorspec.MapSet(&ctrl.Rejected, req.ClaimKey, false)
		actorspec.MapSet(&ctrl.Legacy, req.ClaimKey, req.Legacy)
		actorspec.MapSet(&ctrl.Deadline, req.ClaimKey, req.Deadline)
		actorspec.MapSet(&ctrl.AdmittedAt, req.ClaimKey, ctrl.Now)
	case GCAdmitQueuedRetry:
		s.BranchRequire(!ctrl.Released[req.ClaimKey] && ctrl.Issued[req.ClaimKey] && !ctrl.Closed[req.ClaimKey] &&
			!ctrl.Leased[req.ClaimKey] && !ctrl.Rejected[req.ClaimKey] && ctrl.Now <= ctrl.Deadline[req.ClaimKey])
		actorspec.MapSet(&ctrl.Queued, req.ClaimKey, true)
		actorspec.MapSet(&ctrl.AdmittedAt, req.ClaimKey, ctrl.Now)
	case GCAdmitRejectedNew:
		s.BranchRequire(!ctrl.Released[req.ClaimKey] && !ctrl.Issued[req.ClaimKey] && !ctrl.Closed[req.ClaimKey] &&
			ctrl.Now > req.Deadline)
		actorspec.MapSet(&ctrl.Issued, req.ClaimKey, true)
		actorspec.MapSet(&ctrl.Rejected, req.ClaimKey, true)
		actorspec.MapSet(&ctrl.Deadline, req.ClaimKey, req.Deadline)
	case GCAdmitRejectedRetry:
		// A released key (early-closed or previously granted) carries its durable
		// witness even after the ClosedClaims tombstone is collected, so its replay
		// is refused instead of being mistaken for a first admission.
		s.BranchRequire((ctrl.Issued[req.ClaimKey] || ctrl.Released[req.ClaimKey]) && !ctrl.Closed[req.ClaimKey] &&
			!ctrl.Queued[req.ClaimKey] && !ctrl.Leased[req.ClaimKey] && !ctrl.Rejected[req.ClaimKey] &&
			ctrl.Now > ctrl.Deadline[req.ClaimKey])
		actorspec.MapSet(&ctrl.Rejected, req.ClaimKey, true)
	case GCAdmitTracked:
		s.BranchRequire(ctrl.Queued[req.ClaimKey] || ctrl.Leased[req.ClaimKey] || ctrl.Released[req.ClaimKey] ||
			ctrl.Closed[req.ClaimKey] || ctrl.Rejected[req.ClaimKey])
	}
	return actorspec.DomainResp[*AdmitClaimResponse]()
}

// OnGrantClaim promotes a queued claim. It deliberately does not re-check the
// claim deadline: once a claim legally entered the queue it waits as long as GPU
// capacity takes.
//
//sofa:rpc method=GrantClaim req=GrantClaimRequest resp=*GrantClaimResponse
func OnGrantClaim(s *actorspec.Ctx, ctrl *ClaimGCSeqCtrl, dom ClaimGCDomain, req GrantClaimRequest) *GrantClaimResponse {
	outcome := actorspec.Eval[GCGrantOutcome](dom.GrantClaim(req))
	switch outcome {
	case GCGrantLeased:
		s.BranchRequire(ctrl.Queued[req.ClaimKey] && !ctrl.Closed[req.ClaimKey] && !ctrl.Released[req.ClaimKey])
		actorspec.MapSet(&ctrl.Queued, req.ClaimKey, false)
		actorspec.MapSet(&ctrl.Leased, req.ClaimKey, true)
	case GCGrantMissed:
		s.BranchRequire(!ctrl.Queued[req.ClaimKey])
	}
	return actorspec.DomainResp[*GrantClaimResponse]()
}

// OnReleaseClaim closes a tracked or untracked claim. All three production paths
// converge on the same tombstone write and arm the durable collector reminder.
//
//sofa:rpc method=ReleaseClaim req=ReleaseClaimRequest resp=*ReleaseClaimResponse
func OnReleaseClaim(s *actorspec.Ctx, ctrl *ClaimGCSeqCtrl, dom ClaimGCDomain, req ReleaseClaimRequest) *ReleaseClaimResponse {
	outcome := actorspec.Eval[GCReleaseOutcome](dom.ReleaseClaim(req))
	switch outcome {
	case GCReleaseTrackedClosed:
		s.BranchRequire(ctrl.Issued[req.ClaimKey] && (ctrl.Queued[req.ClaimKey] || ctrl.Leased[req.ClaimKey]))
		actorspec.MapSet(&ctrl.Queued, req.ClaimKey, false)
		actorspec.MapSet(&ctrl.Leased, req.ClaimKey, false)
		actorspec.MapSet(&ctrl.AdmittedAt, req.ClaimKey, 0)
		actorspec.MapSet(&ctrl.Closed, req.ClaimKey, true)
		actorspec.MapSet(&ctrl.ClosedOnce, req.ClaimKey, true)
		actorspec.MapSet(&ctrl.Released, req.ClaimKey, true)
		actorspec.MapSet(&ctrl.ClosedAt, req.ClaimKey, ctrl.Now)
		s.ScheduleReminder("claim-gc-sweep", time.Minute)
	case GCReleaseUntrackedClosed:
		s.BranchRequire(!ctrl.Issued[req.ClaimKey])
		actorspec.MapSet(&ctrl.Issued, req.ClaimKey, true)
		actorspec.MapSet(&ctrl.Legacy, req.ClaimKey, true)
		actorspec.MapSet(&ctrl.Deadline, req.ClaimKey, ctrl.Now)
		actorspec.MapSet(&ctrl.Closed, req.ClaimKey, true)
		actorspec.MapSet(&ctrl.ClosedOnce, req.ClaimKey, true)
		actorspec.MapSet(&ctrl.Released, req.ClaimKey, true)
		actorspec.MapSet(&ctrl.ClosedAt, req.ClaimKey, ctrl.Now)
		s.ScheduleReminder("claim-gc-sweep", time.Minute)
	case GCReleaseIdleClosed:
		// ReleaseClosed is not a no-op: production re-writes the tombstone for a known key
		// with no live lease or queued claim, even after an earlier tombstone was collected.
		s.BranchRequire(ctrl.Issued[req.ClaimKey] && !ctrl.Queued[req.ClaimKey] && !ctrl.Leased[req.ClaimKey])
		actorspec.MapSet(&ctrl.AdmittedAt, req.ClaimKey, 0)
		actorspec.MapSet(&ctrl.Closed, req.ClaimKey, true)
		actorspec.MapSet(&ctrl.ClosedOnce, req.ClaimKey, true)
		actorspec.MapSet(&ctrl.Released, req.ClaimKey, true)
		actorspec.MapSet(&ctrl.ClosedAt, req.ClaimKey, ctrl.Now)
		s.ScheduleReminder("claim-gc-sweep", time.Minute)
	}
	return actorspec.DomainResp[*ReleaseClaimResponse]()
}

// OnCollectClosed models the bounded-GC collection trigger. Production drives it
// from a durable reminder; the proof exposes it as an environment action so TLC
// can reach both the collected and skipped branches. A queued or leased claim can
// never match the collected guard.
//
//sofa:rpc method=CollectClosed req=CollectClosedRequest resp=*CollectClosedResponse
func OnCollectClosed(s *actorspec.Ctx, ctrl *ClaimGCSeqCtrl, dom ClaimGCDomain, req CollectClosedRequest) *CollectClosedResponse {
	outcome := actorspec.Eval[GCSweepOutcome](dom.CollectClosed(req))
	switch outcome {
	case GCSweepCollected:
		s.BranchRequire(ctrl.Closed[req.ClaimKey] && ctrl.Now >= ctrl.ClosedAt[req.ClaimKey]+5)
		actorspec.MapSet(&ctrl.Closed, req.ClaimKey, false)
		actorspec.MapSet(&ctrl.ClosedAt, req.ClaimKey, 0)
		actorspec.MapSet(&ctrl.Checked, req.ClaimKey, ctrl.Now)
		s.CancelReminder("claim-gc-sweep")
	case GCSweepSkipped:
		s.BranchRequire(!ctrl.Closed[req.ClaimKey] || ctrl.Now < ctrl.ClosedAt[req.ClaimKey]+5)
		actorspec.MapSet(&ctrl.Checked, req.ClaimKey, ctrl.Now)
	}
	return actorspec.DomainResp[*CollectClosedResponse]()
}

// OnEvictEvidence models the bounded ClaimIssuances cache. Production never
// evicts a still-relevant fence: it refuses the new admission instead. The model
// exposes pruning as an environment action guarded to unreleased fences whose
// first-admission window has certainly passed, so TLC proves a released grant can
// never lose its evidence and be re-admitted as a stranger.
//
//sofa:rpc method=EvictEvidence req=EvictEvidenceRequest resp=*EvictEvidenceResponse
func OnEvictEvidence(s *actorspec.Ctx, ctrl *ClaimGCSeqCtrl, dom ClaimGCDomain, req EvictEvidenceRequest) *EvictEvidenceResponse {
	outcome := actorspec.Eval[GCEvictOutcome](dom.EvictEvidence(req))
	switch outcome {
	case GCEvictPruned:
		s.BranchRequire(ctrl.Issued[req.ClaimKey] && !ctrl.Legacy[req.ClaimKey] && !ctrl.Released[req.ClaimKey] && !ctrl.Closed[req.ClaimKey] &&
			!ctrl.Queued[req.ClaimKey] && !ctrl.Leased[req.ClaimKey] &&
			ctrl.Now > ctrl.Deadline[req.ClaimKey]+1+1)
		actorspec.MapSet(&ctrl.Issued, req.ClaimKey, false)
		actorspec.MapSet(&ctrl.Deadline, req.ClaimKey, 0)
		actorspec.MapSet(&ctrl.Legacy, req.ClaimKey, false)
		actorspec.MapSet(&ctrl.Checked, req.ClaimKey, ctrl.Now)
	case GCEvictRetained:
		s.BranchRequire(ctrl.Legacy[req.ClaimKey] || !ctrl.Issued[req.ClaimKey] || ctrl.Released[req.ClaimKey] || ctrl.Closed[req.ClaimKey] ||
			ctrl.Queued[req.ClaimKey] || ctrl.Leased[req.ClaimKey] ||
			ctrl.Now <= ctrl.Deadline[req.ClaimKey]+1+1)
		actorspec.MapSet(&ctrl.Checked, req.ClaimKey, ctrl.Now)
	}
	return actorspec.DomainResp[*EvictEvidenceResponse]()
}

// Inv_GCNoOverlap asserts the four lifecycle flags stay mutually exclusive and
// the tombstone never coexists with a lease or a queue slot.
func Inv_GCNoOverlap(ctrl *ClaimGCSeqCtrl) bool {
	return actorspec.Implies(ctrl.Queued["c1"], !ctrl.Leased["c1"] && !ctrl.Closed["c1"]) &&
		actorspec.Implies(ctrl.Leased["c1"], !ctrl.Queued["c1"] && !ctrl.Closed["c1"]) &&
		actorspec.Implies(ctrl.Closed["c1"], !ctrl.Queued["c1"] && !ctrl.Leased["c1"])
}

// Inv_GCAdmittedWithinDeadline asserts a queued or leased claim was admitted
// inside its first-admission deadline. It deliberately compares AdmittedAt, not
// Now, so a long GPU wait does not look like a violation.
func Inv_GCAdmittedWithinDeadline(ctrl *ClaimGCSeqCtrl) bool {
	return actorspec.Implies(ctrl.Queued["c1"] || ctrl.Leased["c1"],
		ctrl.AdmittedAt["c1"] <= ctrl.Deadline["c1"])
}

// Inv_GCRejectedNeverLeased asserts a late claim stays out of the lease set.
func Inv_GCRejectedNeverLeased(ctrl *ClaimGCSeqCtrl) bool {
	return actorspec.Implies(ctrl.Rejected["c1"], !ctrl.Leased["c1"])
}

// Inv_GCTombstoneAlwaysIssued asserts a tombstone always leaves a durable
// Issued/Deadline record behind, so collecting it cannot erase the deadline
// evidence needed to reject a late retransmission.
func Inv_GCTombstoneAlwaysIssued(ctrl *ClaimGCSeqCtrl) bool {
	return actorspec.Implies(ctrl.Closed["c1"], ctrl.Issued["c1"])
}

// Inv_GCNoRegrantAfterCollect asserts that once a ClaimKey was closed and its
// tombstone has actually been collected, the same key is never queued or leased
// again. It is the invariant the bounded-GC proof exists to establish.
func Inv_GCNoRegrantAfterCollect(ctrl *ClaimGCSeqCtrl) bool {
	return actorspec.Implies(ctrl.ClosedOnce["c1"] && !ctrl.Closed["c1"],
		!ctrl.Queued["c1"] && !ctrl.Leased["c1"])
}

// Inv_GCLongQueueSurvives asserts a claim that legally entered PendingQueue stays
// there until it is granted or explicitly released. Advancing Now past Deadline
// must not move it into Closed or Rejected.
func Inv_GCLongQueueSurvives(ctrl *ClaimGCSeqCtrl) bool {
	return actorspec.Implies(ctrl.Queued["c1"], ctrl.Issued["c1"] && !ctrl.Closed["c1"] &&
		!ctrl.Leased["c1"] && !ctrl.Rejected["c1"])
}

// Inv_GCReleasedNeverLive asserts a key that carries the durable release witness
// can never be queued or leased again, even after its collectible tombstone is
// gone. This is the early-close-after-GC guarantee.
func Inv_GCReleasedNeverLive(ctrl *ClaimGCSeqCtrl) bool {
	return actorspec.Implies(ctrl.Released["c1"], !ctrl.Queued["c1"] && !ctrl.Leased["c1"])
}

// Inv_GCReleasedEvidenceSurvivesPressure asserts the bounded evidence cache never
// prunes a released fence, so a previously granted key keeps the evidence needed
// to refuse a post-collection replay no matter how many newer claims arrive.
func Inv_GCReleasedEvidenceSurvivesPressure(ctrl *ClaimGCSeqCtrl) bool {
	return actorspec.Implies(ctrl.Released["c1"], ctrl.Issued["c1"])
}

// Inv_GCLegacyEvidenceNeverPruned asserts the zero-IssuedAt compatibility
// witness survives past the entire ordinary retention window. Without it an
// unchanged legacy replay would be indistinguishable from a new first admission.
func Inv_GCLegacyEvidenceNeverPruned(ctrl *ClaimGCSeqCtrl) bool {
	return actorspec.Implies(ctrl.Legacy["c1"], ctrl.Issued["c1"])
}
