// Package actors holds the model-driven actor specifications consumed by
// `sofa-spec-gen`. The file in this package is never imported by production
// code: it is the single source of truth that generates both
// internal/actor/gen/merge/*_actor.gen.go and the TLA+ model under
// verification/tla/generated/Merge.
//
// Stage 9 slice 129c removes the slice-127 `//sofa:compose_only` provisional
// status and turns MergeActor into a real top-level single-cut state machine.
// The old hand-written internal/actor/merge package stays in place as the
// shared protocol DTO anchor; this specification owns the production state
// machine that internal/actor/gen/merge hard-wires into every host.
//
// The background orchestration is split into three top-level actions that each
// contain exactly one domain/effects cut point, so the frozen TLA+ extractor
// only ever has to reason about a single-stack-frame transition:
//
//	TryDispatch   : claims one registry slot for the queue head, then hands the
//	                claimed ticket to the launch stage.
//	LaunchClaimed : pushes the claimed ticket to the worker dispatcher.
//	SweepReleases : compensates every retained claim release, one at a time.
//
// Every dispatch-rollback path that fails after the registry granted a slot
// retains the claim in ctrl.PendingReleases and arms the durable
// "merge-claim-release-retry" reminder instead of dropping the release error,
// which is what removes the six swallowed ReleaseSlot errors of the legacy
// hand-written loop.
package actors

import (
	"time"

	"github.com/lonegunmanb/sofa/nib/actorspec"
)

//sofa:actor name=Merge type=MergeActor package=merge domain_type=MergeDomain constructor=manual
//tla:model_set Workers = {w1}
//tla:model_set Tickets = {t1, t2}
//tla:model_set Claims = {c1, c2}
//tla:model_set ClaimKeys = {c1, c2}
//tla:model_set Runs = {r1}
//tla:bound MaxQueue = 2
//tla:bound MaxOutbox = 1
//tla:bound MaxEpoch = 1
//tla:bound MaxLatestEpoch = 1
//tla:bound MaxFaults = 1

// AdmitTicketRequest asks the state machine to append one freshly minted ticket
// to the dispatch queue.
type AdmitTicketRequest struct {
	TicketID string
	RunID    string
	ClaimKey string
	Reason   string
}

// AdmitTicketAck reports whether the ticket was queued.
type AdmitTicketAck struct {
	Queued bool
}

// ReportOutcomeRequest asks the state machine to apply one worker outcome for
// the named ticket.
type ReportOutcomeRequest struct {
	TicketID string
	RunID    string
}

// ReportOutcomeAck reports whether the outcome settled the in-flight ticket.
type ReportOutcomeAck struct {
	Accepted bool
}

// CancelTicketRequest asks the state machine to cancel one queued or in-flight
// ticket of a run.
type CancelTicketRequest struct {
	TicketID string
	RunID    string
	Reason   string
}

// CancelTicketAck reports whether the ticket was queued or in flight.
type CancelTicketAck struct {
	CancelledPending  bool
	CancelledInFlight bool
}

// WorkerDeadTicketRequest asks the state machine to requeue the in-flight
// ticket whose worker was reported dead.
type WorkerDeadTicketRequest struct {
	TicketID string
}

// WorkerDeadTicketAck reports whether a ticket was requeued.
type WorkerDeadTicketAck struct {
	Requeued bool
}

// TryDispatchRequest drives one claim attempt for the queue head. It carries no
// payload: the durable slot-retry reminder and the relay wake both deliver an
// empty envelope, and the state machine reads everything from its control
// projection.
type TryDispatchRequest struct{}

// TryDispatchAck acknowledges one dispatch attempt.
type TryDispatchAck struct {
	Dispatched bool
}

// LaunchClaimedRequest drives the second dispatch stage for the claimed ticket.
type LaunchClaimedRequest struct{}

// LaunchClaimedAck acknowledges one launch attempt.
type LaunchClaimedAck struct {
	Launched bool
}

// SweepReleasesRequest drives one compensation step for the pending release set.
type SweepReleasesRequest struct{}

// SweepReleasesAck acknowledges one compensation step.
type SweepReleasesAck struct {
	Released bool
}

// GetStateRequest asks for the merge control projection.
type GetStateRequest struct{}

// GetStateResponse reports the control projection an operator can inspect. The
// rich ticket view is produced by the hand-written Dapr adapter, which owns the
// persisted domain state.
type GetStateResponse struct {
	QueuedTickets   []string
	InFlight        string
	InFlightClaim   string
	DispatchPhase   string
	PendingReleases []string
	LatestEpoch     uint64
}

// MergeEnqueueOutcome is the total admission verdict enum.
type MergeEnqueueOutcome string

// MergeEnqueueOutcome values.
const (
	MergeEnqueueAccepted MergeEnqueueOutcome = "accepted"
	MergeEnqueueRejected MergeEnqueueOutcome = "rejected"
)

// MergeClaimOutcome is the total verdict of the first dispatch stage. It stays
// merge-local instead of extending the shared registry ClaimOutcome because the
// ProcessRegistry specification switches exhaustively over that frozen enum.
type MergeClaimOutcome string

// MergeClaimOutcome values.
const (
	MergeClaimGranted   MergeClaimOutcome = "granted"
	MergeClaimSaturated MergeClaimOutcome = "saturated"
	MergeClaimPrepFault MergeClaimOutcome = "prep_fault"
)

// MergeLaunchOutcome is the total verdict of the second dispatch stage.
type MergeLaunchOutcome string

// MergeLaunchOutcome values.
const (
	MergeLaunchAccepted     MergeLaunchOutcome = "accepted"
	MergeLaunchRejected     MergeLaunchOutcome = "rejected"
	MergeLaunchNoDispatcher MergeLaunchOutcome = "no_dispatcher"
)

// MergeReleaseOutcome is the total verdict of one compensated claim release.
// A retained value means the registry did not confirm the release, so the claim
// must stay in ctrl.PendingReleases for the next retry pass.
type MergeReleaseOutcome string

// MergeReleaseOutcome values.
const (
	MergeReleaseFreed    MergeReleaseOutcome = "freed"
	MergeReleaseEmpty    MergeReleaseOutcome = "already_empty"
	MergeReleaseRetained MergeReleaseOutcome = "retained"
)

// MergeReportOutcome is the total verdict of one worker outcome report.
type MergeReportOutcome string

// MergeReportOutcome values.
const (
	MergeReportSettled MergeReportOutcome = "settled"
	MergeReportStale   MergeReportOutcome = "stale"
)

// MergeCancelOutcome is the total verdict of one ticket cancellation.
type MergeCancelOutcome string

// MergeCancelOutcome values.
const (
	MergeCancelQueued   MergeCancelOutcome = "queued"
	MergeCancelInFlight MergeCancelOutcome = "in_flight"
	MergeCancelAbsent   MergeCancelOutcome = "absent"
)

// MergeWorkerDeadOutcome is the total verdict of one dead-worker notice.
type MergeWorkerDeadOutcome string

// MergeWorkerDeadOutcome values.
const (
	MergeWorkerDeadRequeued MergeWorkerDeadOutcome = "requeued"
	MergeWorkerDeadIgnored  MergeWorkerDeadOutcome = "ignored"
)

// MergeCtrl is the orthogonal control-state projection. It keeps only the
// finite shape the TLA+ model can exhaust; every rich ticket field lives in
// MergeDomain so the model stays small enough for TLC.
type MergeCtrl struct {
	Queue           []string          `tla:"kind=Seq, elem=Tickets, desc=Pending FIFO dispatch queue" json:"queue,omitempty"`
	TicketClaims    map[string]string `tla:"kind=Map, elem=Tickets, values={none,c1,c2}, desc=Deterministic claim key per queued or in-flight ticket" json:"ticket_claims,omitempty"`
	TicketRuns      map[string]string `tla:"kind=Map, elem=Tickets, values={none,r1}, desc=Owning run per ticket" json:"ticket_runs,omitempty"`
	DispatchPhase   string            `tla:"kind=Scalar, values={IDLE,CLAIMED,RUNNING}, desc=Two-stage single-cut dispatch phase" json:"dispatch_phase,omitempty"`
	InFlight        string            `tla:"kind=Scalar, values={none,t1,t2}, desc=Ticket currently claimed or running" json:"in_flight,omitempty"`
	InFlightClaim   string            `tla:"kind=Scalar, values={none,c1,c2}, desc=Claim key leased by InFlight" json:"in_flight_claim,omitempty"`
	LatestEpoch     uint64            `tla:"kind=Scalar, desc=Monotonic target merge epoch" json:"latest_epoch,omitempty"`
	PendingReleases []string          `tla:"kind=Set, elem=Tickets, desc=Ticket acquisitions awaiting a compensated ReleaseSlot" json:"pending_releases,omitempty"`
}

// MergeDomain is the pure decision core owned by
// internal/actor/gen/merge/domain. Every transition returns a total verdict and
// never performs I/O; the rich ticket records live in the domain state.
type MergeDomain interface {
	actorspec.Domain
	ClassifyEnqueue(req AdmitTicketRequest) MergeEnqueueOutcome
	BeginClaim(ticketID string) MergeEnqueueOutcome
	PrepFault(ticketID string) MergeEnqueueOutcome
	CommitClaimed(ticketID string) MergeEnqueueOutcome
	RequeueAfterLaunchReject(ticketID string) MergeEnqueueOutcome
	FailDispatcherUnavailable(ticketID string) MergeEnqueueOutcome
	ClassifyReport(ticketID string) MergeReportOutcome
	ClassifyCancel(ticketID string) MergeCancelOutcome
	ClassifyWorkerDead(ticketID string) MergeWorkerDeadOutcome
	ProjectState(req GetStateRequest) GetStateResponse
}

// MergeEffects is the cross-actor boundary surface. ClaimSlot, ReleaseClaim and
// ReportSuspect keep the exact names contracts/actors/merge_registry_compose.go
// wires to ProcessRegistryActor. ClaimSlot and ReleaseClaim receive the durable
// ticket id: the domain owns the exact acquisition ClaimKey and first-issuance
// IssuedAt, so the adapter never derives a retry key or samples a fresh clock.
type MergeEffects interface {
	actorspec.Effects
	ClaimSlot(ticketID string) (MergeClaimOutcome, error)
	ReleaseClaim(ticketID string) (MergeReleaseOutcome, error)
	ReportSuspect(ticketID string) (SuspectOutcome, error)
	LaunchWorker(ticketID, claimKey string) (MergeLaunchOutcome, error)
}

// OnTryDispatch is dispatch stage one: it claims one registry slot for the
// queue head and hands the claimed ticket to the launch stage.
//
//sofa:rpc method=TryDispatch req=TryDispatchRequest resp=*TryDispatchAck coalesced_resp=coalescedTryDispatchResp retry_reminder=merge-slot-retry
func OnTryDispatch(s *actorspec.Ctx, ctrl *MergeCtrl, dom MergeDomain, eff MergeEffects, req *TryDispatchRequest) *TryDispatchAck {
	s.SingleFlight()
	s.Require(ctrl.DispatchPhase == "IDLE" && ctrl.InFlight == "none" && actorspec.SeqLen(ctrl.Queue) > 0)
	// A ticket with an outstanding compensation must not acquire a second
	// lease: the pending-release token identifies the acquisition that is still
	// live, so re-dispatching before its sweep would overwrite that evidence and
	// leak the first slot. The release reminder re-arms the dispatch wake once the
	// set drains.
	s.Require(!actorspec.SetHas(ctrl.PendingReleases, actorspec.SeqHead(ctrl.Queue)))
	// The claim key must still be live when the turn starts: a CancelTicket or a
	// ReportOutcome that landed first clears it, and pinning "none" would make the
	// compensation branches park the sentinel in PendingReleases.
	s.Require(actorspec.MapGet(ctrl.TicketClaims, actorspec.SeqHead(ctrl.Queue)) != "none")
	ticketID := actorspec.PinID(actorspec.SeqHead(ctrl.Queue))
	// Persist the first issuance timestamp for this acquisition key before the
	// ClaimSlot effect crosses the process boundary. A dropped RPC then retries
	// with the same immutable IssuedAt instead of minting a fresh deadline.
	dom.BeginClaim(ticketID)
	claimKey := actorspec.PinID(actorspec.MapGet(ctrl.TicketClaims, ticketID))
	outcome := actorspec.Eval[MergeClaimOutcome](eff.ClaimSlot(ticketID))
	switch outcome {
	case MergeClaimPrepFault:
		if ctrl.DispatchPhase == "IDLE" && actorspec.SeqLen(ctrl.Queue) > 0 && actorspec.SeqHead(ctrl.Queue) == ticketID {
			dom.PrepFault(ticketID)
			ctrl.Queue = actorspec.SeqTail(ctrl.Queue)
			actorspec.MapSet(&ctrl.TicketClaims, ticketID, "none")
			s.Emit("MERGE_TO_RUN", "RunActor", actorspec.MapGet(ctrl.TicketRuns, ticketID), "OnMergeCandidateResult", ticketID)
			actorspec.MapSet(&ctrl.TicketRuns, ticketID, "none")
		}
		if actorspec.SeqLen(ctrl.Queue) > 0 {
			s.WakeSelf("TryDispatch", "after_prep_fault")
		}
	case MergeClaimSaturated:
		if !actorspec.SeqHas(ctrl.Queue, ticketID) {
			actorspec.SetAdd(&ctrl.PendingReleases, ticketID)
			s.ScheduleReminder("merge-claim-release-retry", time.Minute)
			s.WakeSelf("SweepReleases", "cancelled_pending_claim")
			if ctrl.DispatchPhase == "IDLE" && actorspec.SeqLen(ctrl.Queue) > 0 {
				s.WakeSelf("TryDispatch", "cancelled_claim_advance")
			}
		} else {
			if actorspec.SeqLen(ctrl.Queue) > 0 && actorspec.SeqHead(ctrl.Queue) == ticketID {
				s.ScheduleReminder("merge-slot-retry", time.Minute)
			} else {
				s.WakeSelf("TryDispatch", "head_changed")
			}
		}
	case MergeClaimGranted:
		if ctrl.DispatchPhase == "IDLE" && ctrl.InFlight == "none" && actorspec.SeqLen(ctrl.Queue) > 0 && actorspec.SeqHead(ctrl.Queue) == ticketID {
			dom.CommitClaimed(ticketID)
			ctrl.Queue = actorspec.SeqTail(ctrl.Queue)
			ctrl.DispatchPhase = "CLAIMED"
			ctrl.InFlight = ticketID
			ctrl.InFlightClaim = claimKey
			s.CancelReminder("merge-slot-retry")
			s.WakeSelf("LaunchClaimed", "claimed")
		} else {
			actorspec.SetAdd(&ctrl.PendingReleases, ticketID)
			s.ScheduleReminder("merge-claim-release-retry", time.Minute)
			s.WakeSelf("SweepReleases", "stale_granted_claim")
			if ctrl.DispatchPhase == "IDLE" && actorspec.SeqLen(ctrl.Queue) > 0 {
				s.WakeSelf("TryDispatch", "stale_claim_advance")
			}
		}
	}
	return &TryDispatchAck{}
}

// OnLaunchClaimed is dispatch stage two: it pushes the claimed ticket to a
// worker and either marks the ticket RUNNING or compensates the claim.
//
//sofa:rpc method=LaunchClaimed req=LaunchClaimedRequest resp=*LaunchClaimedAck coalesced_resp=coalescedLaunchClaimedResp
func OnLaunchClaimed(s *actorspec.Ctx, ctrl *MergeCtrl, dom MergeDomain, eff MergeEffects, req *LaunchClaimedRequest) *LaunchClaimedAck {
	s.SingleFlight()
	s.Require(ctrl.DispatchPhase == "CLAIMED" && ctrl.InFlight != "none" && ctrl.InFlightClaim != "none")
	ticketID := actorspec.PinID(ctrl.InFlight)
	claimKey := actorspec.PinID(ctrl.InFlightClaim)
	outcome := actorspec.Eval[MergeLaunchOutcome](eff.LaunchWorker(ticketID, claimKey))
	switch outcome {
	case MergeLaunchAccepted:
		if ctrl.DispatchPhase == "CLAIMED" && ctrl.InFlight == ticketID && ctrl.InFlightClaim == claimKey {
			ctrl.DispatchPhase = "RUNNING"
		}
	case MergeLaunchRejected:
		actorspec.SetAdd(&ctrl.PendingReleases, ticketID)
		dom.RequeueAfterLaunchReject(ticketID)
		if ctrl.InFlight == ticketID && ctrl.InFlightClaim == claimKey {
			ctrl.DispatchPhase = "IDLE"
			ctrl.InFlight = "none"
			ctrl.InFlightClaim = "none"
			ctrl.Queue = actorspec.SeqPrepend(ticketID, ctrl.Queue)
		}
		s.ScheduleReminder("merge-slot-retry", time.Minute)
		s.ScheduleReminder("merge-claim-release-retry", time.Minute)
		s.WakeSelf("SweepReleases", "launch_rejected")
	case MergeLaunchNoDispatcher:
		actorspec.SetAdd(&ctrl.PendingReleases, ticketID)
		dom.FailDispatcherUnavailable(ticketID)
		if ctrl.InFlight == ticketID && ctrl.InFlightClaim == claimKey {
			s.Emit("MERGE_TO_RUN", "RunActor", actorspec.MapGet(ctrl.TicketRuns, ticketID), "OnMergeCandidateResult", ticketID)
			actorspec.MapSet(&ctrl.TicketRuns, ticketID, "none")
			actorspec.MapSet(&ctrl.TicketClaims, ticketID, "none")
			ctrl.DispatchPhase = "IDLE"
			ctrl.InFlight = "none"
			ctrl.InFlightClaim = "none"
		}
		s.ScheduleReminder("merge-claim-release-retry", time.Minute)
		s.WakeSelf("SweepReleases", "dispatcher_unavailable")
		if actorspec.SeqLen(ctrl.Queue) > 0 {
			s.WakeSelf("TryDispatch", "after_dispatcher_unavailable")
		}
	}
	return &LaunchClaimedAck{}
}

// OnSweepReleases compensates one retained claim release per turn. A release
// the registry does not confirm stays in the pending set, so the durable
// reminder keeps retrying it until the lease is gone.
//
//sofa:rpc method=SweepReleases req=SweepReleasesRequest resp=*SweepReleasesAck coalesced_resp=coalescedSweepReleasesResp retry_reminder=merge-claim-release-retry
func OnSweepReleases(s *actorspec.Ctx, ctrl *MergeCtrl, dom MergeDomain, eff MergeEffects, req *SweepReleasesRequest) *SweepReleasesAck {
	s.SingleFlight()
	s.Require(actorspec.SetLen(ctrl.PendingReleases) > 0)
	ticketID := actorspec.PinID(actorspec.SetPeek(ctrl.PendingReleases))
	outcome := actorspec.Eval[MergeReleaseOutcome](eff.ReleaseClaim(ticketID))
	switch outcome {
	case MergeReleaseFreed, MergeReleaseEmpty:
		actorspec.SetDel(&ctrl.PendingReleases, ticketID)
		if actorspec.SetLen(ctrl.PendingReleases) > 0 {
			s.WakeSelf("SweepReleases", "drain_next")
		} else {
			s.CancelReminder("merge-claim-release-retry")
			// The pending set was the only reason the queue head could not be
			// dispatched. Re-arm the durable slot retry once the last
			// compensation is confirmed: a requeued ticket can then progress
			// without waking TryDispatch inline, which would spin forever if the
			// worker dispatcher rejected every launch.
			if ctrl.DispatchPhase == "IDLE" && ctrl.InFlight == "none" && actorspec.SeqLen(ctrl.Queue) > 0 {
				s.ScheduleReminder("merge-slot-retry", time.Minute)
			}
		}
	case MergeReleaseRetained:
		s.ScheduleReminder("merge-claim-release-retry", time.Minute)
	}
	return &SweepReleasesAck{}
}

// OnAdmitTicket appends one minted ticket to the dispatch queue.
//
//sofa:rpc method=AdmitTicket req=AdmitTicketRequest resp=*AdmitTicketAck
func OnAdmitTicket(s *actorspec.Ctx, ctrl *MergeCtrl, dom MergeDomain, eff MergeEffects, req *AdmitTicketRequest) *AdmitTicketAck {
	s.Require(req.TicketID != "" && req.ClaimKey != "" && req.RunID != "")
	outcome := actorspec.Eval[MergeEnqueueOutcome](dom.ClassifyEnqueue(*req))
	switch outcome {
	case MergeEnqueueAccepted:
		s.BranchRequire(!actorspec.SeqHas(ctrl.Queue, req.TicketID))
		// ClassifyEnqueue is nondeterministic in the TLA projection, so the
		// verdict can name a ticket that already left the queue for the launch
		// stage. Re-appending it would inject a phantom queue entry whose claim
		// was never granted, so the append is gated on it not being in flight.
		if ctrl.InFlight != req.TicketID {
			ctrl.Queue = actorspec.SeqAppend(ctrl.Queue, req.TicketID)
			actorspec.MapSet(&ctrl.TicketClaims, req.TicketID, req.ClaimKey)
			actorspec.MapSet(&ctrl.TicketRuns, req.TicketID, req.RunID)
			s.WakeSelf("TryDispatch", "ticket_admitted")
		}
		return &AdmitTicketAck{Queued: true}
	case MergeEnqueueRejected:
		s.BranchRequire(actorspec.SeqHas(ctrl.Queue, req.TicketID) || ctrl.InFlight == req.TicketID)
		return &AdmitTicketAck{Queued: false}
	}
	return &AdmitTicketAck{}
}

// OnReportCandidateResult applies one worker outcome for the named ticket.
//
//sofa:rpc method=ReportOutcome req=ReportOutcomeRequest resp=*ReportOutcomeAck
func OnReportCandidateResult(s *actorspec.Ctx, ctrl *MergeCtrl, dom MergeDomain, eff MergeEffects, req *ReportOutcomeRequest) *ReportOutcomeAck {
	s.Require(req.TicketID != "")
	outcome := actorspec.Eval[MergeReportOutcome](dom.ClassifyReport(req.TicketID))
	switch outcome {
	case MergeReportSettled:
		// ClassifyReport is nondeterministic in the TLA projection, so only the
		// ticket that is genuinely in flight may settle. Gating every side effect
		// -- claim release, queue removal, run notification and wake-ups -- on
		// that condition keeps a phantom result from minting a ghost outbox
		// message and a full reminders bitmap.
		if ctrl.InFlight == req.TicketID {
			if actorspec.MapGet(ctrl.TicketClaims, req.TicketID) != "none" {
				actorspec.SetAdd(&ctrl.PendingReleases, req.TicketID)
				s.ScheduleReminder("merge-claim-release-retry", time.Minute)
				s.WakeSelf("SweepReleases", "candidate_done")
			}
			ctrl.Queue = actorspec.SeqRemove(ctrl.Queue, req.TicketID)
			ctrl.DispatchPhase = "IDLE"
			ctrl.InFlight = "none"
			ctrl.InFlightClaim = "none"
			actorspec.MapSet(&ctrl.TicketClaims, req.TicketID, "none")
			s.Emit("MERGE_TO_RUN", "RunActor", actorspec.MapGet(ctrl.TicketRuns, req.TicketID), "OnMergeCandidateResult", req.TicketID)
			actorspec.MapSet(&ctrl.TicketRuns, req.TicketID, "none")
			if actorspec.SeqLen(ctrl.Queue) > 0 {
				s.WakeSelf("TryDispatch", "candidate_done")
			}
		}
		return &ReportOutcomeAck{Accepted: true}
	case MergeReportStale:
		return &ReportOutcomeAck{Accepted: false}
	}
	return &ReportOutcomeAck{}
}

// OnCancelByRun cancels one queued or in-flight ticket of a run and retains its
// claim for the compensation sweep.
//
//sofa:rpc method=CancelTicket req=CancelTicketRequest resp=*CancelTicketAck
func OnCancelByRun(s *actorspec.Ctx, ctrl *MergeCtrl, dom MergeDomain, eff MergeEffects, req *CancelTicketRequest) *CancelTicketAck {
	s.Require(req.TicketID != "")
	outcome := actorspec.Eval[MergeCancelOutcome](dom.ClassifyCancel(req.TicketID))
	switch outcome {
	case MergeCancelQueued:
		if actorspec.SeqHas(ctrl.Queue, req.TicketID) {
			if actorspec.MapGet(ctrl.TicketClaims, req.TicketID) != "none" {
				actorspec.SetAdd(&ctrl.PendingReleases, req.TicketID)
				s.ScheduleReminder("merge-claim-release-retry", time.Minute)
				s.WakeSelf("SweepReleases", "cancel_by_run")
			}
			ctrl.Queue = actorspec.SeqRemove(ctrl.Queue, req.TicketID)
			actorspec.MapSet(&ctrl.TicketClaims, req.TicketID, "none")
			actorspec.MapSet(&ctrl.TicketRuns, req.TicketID, "none")
			if ctrl.DispatchPhase == "IDLE" && actorspec.SeqLen(ctrl.Queue) > 0 {
				s.WakeSelf("TryDispatch", "cancel_advance")
			}
		}
		return &CancelTicketAck{CancelledPending: true}
	case MergeCancelInFlight:
		if ctrl.InFlight == req.TicketID {
			if actorspec.MapGet(ctrl.TicketClaims, req.TicketID) != "none" {
				actorspec.SetAdd(&ctrl.PendingReleases, req.TicketID)
				s.ScheduleReminder("merge-claim-release-retry", time.Minute)
				s.WakeSelf("SweepReleases", "cancel_in_flight")
			}
			actorspec.MapSet(&ctrl.TicketClaims, req.TicketID, "none")
			actorspec.MapSet(&ctrl.TicketRuns, req.TicketID, "none")
			ctrl.DispatchPhase = "IDLE"
			ctrl.InFlight = "none"
			ctrl.InFlightClaim = "none"
			if actorspec.SeqLen(ctrl.Queue) > 0 {
				s.WakeSelf("TryDispatch", "cancel_advance")
			}
		}
		return &CancelTicketAck{CancelledInFlight: true}
	case MergeCancelAbsent:
		return &CancelTicketAck{}
	}
	return &CancelTicketAck{}
}

// OnWorkerDead requeues the in-flight ticket whose worker was reported dead.
//
//sofa:rpc method=WorkerDeadTicket req=WorkerDeadTicketRequest resp=*WorkerDeadTicketAck
func OnWorkerDead(s *actorspec.Ctx, ctrl *MergeCtrl, dom MergeDomain, eff MergeEffects, req *WorkerDeadTicketRequest) *WorkerDeadTicketAck {
	s.Require(req.TicketID != "")
	outcome := actorspec.Eval[MergeWorkerDeadOutcome](dom.ClassifyWorkerDead(req.TicketID))
	switch outcome {
	case MergeWorkerDeadRequeued:
		if ctrl.InFlight == req.TicketID {
			if actorspec.MapGet(ctrl.TicketClaims, req.TicketID) != "none" {
				actorspec.SetAdd(&ctrl.PendingReleases, req.TicketID)
				s.ScheduleReminder("merge-claim-release-retry", time.Minute)
				s.WakeSelf("SweepReleases", "worker_dead")
			}
			ctrl.DispatchPhase = "IDLE"
			ctrl.InFlight = "none"
			ctrl.InFlightClaim = "none"
			ctrl.Queue = actorspec.SeqPrepend(req.TicketID, ctrl.Queue)
			s.WakeSelf("TryDispatch", "worker_dead")
		}
		return &WorkerDeadTicketAck{Requeued: true}
	case MergeWorkerDeadIgnored:
		return &WorkerDeadTicketAck{}
	}
	return &WorkerDeadTicketAck{}
}

// Query_GetState projects the merge control state.
//
//sofa:rpc method=GetMergeState req=GetStateRequest resp=GetStateResponse
func Query_GetState(s *actorspec.Ctx, ctrl *MergeCtrl, dom MergeDomain, eff MergeEffects, req GetStateRequest) GetStateResponse {
	return dom.ProjectState(req)
}
