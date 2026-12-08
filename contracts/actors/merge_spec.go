// Package actors holds the model-driven actor specifications consumed by
// `sofa-spec-gen`. Nothing in this package is imported by production code: the
// files are the single source of truth for the generated Actor code and for the
// TLA+ models under verification/tla/generated/.
//
// Stage 9 slice 129 adds the M2b cross-actor cluster: MergeActor owns the
// dispatch queue and consumes the ProcessRegistryActor's `OnWorkerDead` outbox,
// so the two actors are verified together by MergeRegistryCluster.tla.
//
// Slice 127 documented that a MergeActor spec cannot be lowered by the shipped
// single-actor backends (its lease compensation loop needs a set-valued pending
// container, which the single-model generator does not model). That verdict is
// preserved instead of invented around: the file carries `//sofa:compose_only`,
// so it is parsed, validated and composed but never rendered as a standalone Go
// package or a standalone TLA+ module.
package actors

import "github.com/lonegunmanb/sofa/internal/actorspec"

//sofa:actor name=Merge type=MergeActor package=merge domain_type=MergeDomain
//sofa:compose_only
//tla:model_set Workers = {w1}
//tla:model_set Tickets = {t1, t2}
//tla:model_set Claims = {c1, c2}
//tla:bound MaxQueue = 2
//tla:bound MaxPendingReleases = 2
//tla:bound MaxOutbox = 2
//tla:bound MaxFaults = 2

// EnqueueRequest appends one ticket to the dispatch queue.
type EnqueueRequest struct {
	TicketID string
}

// EnqueueAck reports whether the ticket entered the queue.
type EnqueueAck struct {
	Accepted bool
}

// LaunchWorkerRequest asks the effects boundary to start the worker that runs
// one ticket on one granted claim.
type LaunchWorkerRequest struct {
	TicketID string
	ClaimKey string
	WorkerID string
}

// LaunchWorkerAck reports whether the worker process started.
type LaunchWorkerAck struct {
	Accepted bool
}

// WorkerDeadNotice is the payload of the ProcessRegistryActor
// REGISTRY_TO_OWNER notice: it names the claim whose lease died with the worker.
type WorkerDeadNotice struct {
	TicketID string
	ClaimKey string
}

// WorkerDeadAck reports whether the owner healed the dead lease.
type WorkerDeadAck struct {
	Handled bool
}

// MergeResultRequest publishes one completed candidate to the merge boundary.
type MergeResultRequest struct {
	TicketID string
}

// MergeResultAck reports whether the merge result was handed off.
type MergeResultAck struct {
	Queued bool
}

// EnqueueOutcome is the total enqueue verdict enum.
type EnqueueOutcome string

// EnqueueOutcome values.
const (
	EnqueueAccepted  EnqueueOutcome = "accepted"
	EnqueueDuplicate EnqueueOutcome = "duplicate"
	EnqueueFull      EnqueueOutcome = "full"
)

// LaunchOutcome is the total worker launch verdict enum. LaunchRejected is the
// branch that needs the lease compensation loop, so it must stay explicit.
type LaunchOutcome string

// LaunchOutcome values.
const (
	LaunchAccepted LaunchOutcome = "accepted"
	LaunchRejected LaunchOutcome = "rejected"
)

// MergeReleaseOutcome is the total claim release verdict enum.
type MergeReleaseOutcome string

// MergeReleaseOutcome values.
const (
	MergeReleaseSucceeded MergeReleaseOutcome = "succeeded"
	MergeReleaseFailed    MergeReleaseOutcome = "failed"
)

// mergeQueueCapacity mirrors the production dispatch queue bound. It is a real
// constant (not a model bound) because it appears in executable guards.
const mergeQueueCapacity = 2

// MergeCtrl is the orthogonal control-state snapshot of MergeActor. It carries
// only the finite projection the TLA+ model can exhaust.
type MergeCtrl struct {
	Queue           []string `tla:"kind=Seq, elem=Tickets, desc=Pending dispatch queue" json:"queue,omitempty"`
	InFlight        string   `tla:"kind=Scalar, values={none,t1,t2}, desc=Ticket currently running" json:"in_flight,omitempty"`
	InFlightClaim   string   `tla:"kind=Scalar, values={none,c1,c2}, desc=Claim leased by the running ticket" json:"in_flight_claim,omitempty"`
	PendingReleases []string `tla:"kind=Seq, elem=Claims, desc=Claims whose release compensation is still pending" json:"pending_releases,omitempty"`
}

// MergeDomain is the pure decision core owned by internal/actor/merge/domain.
type MergeDomain interface {
	actorspec.Domain
	ClassifyEnqueue(ticketID string) EnqueueOutcome
	ClassifyLaunch(ticketID string, granted bool) LaunchOutcome
	ClassifyRelease(released bool) MergeReleaseOutcome
}

// MergeEffects is the boundary MergeActor uses to reach the other actors. The
// `//tla:rpc target=` annotations are what the cluster generator reads to build
// the interaction graph, so the callee is never guessed from the method name.
type MergeEffects interface {
	//tla:rpc target=ProcessRegistryActor.OnClaimSlot
	ClaimSlot(claimKey string) ClaimOutcome
	//tla:rpc target=ProcessRegistryActor.OnReleaseSlot
	ReleaseClaim(claimKey string) ReleaseOutcome
	//tla:rpc target=ProcessRegistryActor.OnReportSuspect
	ReportSuspect(workerID string) SuspectOutcome
	LaunchWorker(ticketID, claimKey string) LaunchOutcome
}

// OnEnqueue appends a ticket to the dispatch queue, refusing duplicates and a
// full queue.
//
//sofa:rpc method=OnEnqueue req=EnqueueRequest resp=EnqueueAck
func OnEnqueue(s *actorspec.Ctx, ctrl *MergeCtrl, dom MergeDomain, req EnqueueRequest) EnqueueAck {
	s.Require(req.TicketID != "")
	outcome := actorspec.Eval[EnqueueOutcome](dom.ClassifyEnqueue(req.TicketID))
	switch outcome {
	case EnqueueDuplicate:
		s.BranchRequire(actorspec.SeqHas(ctrl.Queue, req.TicketID))
		return EnqueueAck{Accepted: false}
	case EnqueueFull:
		s.BranchRequire(actorspec.SeqLen(ctrl.Queue) >= mergeQueueCapacity)
		return EnqueueAck{Accepted: false}
	case EnqueueAccepted:
		s.BranchRequire(!actorspec.SeqHas(ctrl.Queue, req.TicketID) && actorspec.SeqLen(ctrl.Queue) < mergeQueueCapacity)
		ctrl.Queue = actorspec.SeqAppend(ctrl.Queue, req.TicketID)
		return EnqueueAck{Accepted: true}
	}
	return EnqueueAck{}
}

// OnLaunchWorker starts the worker for the head ticket. A rejected launch keeps
// the claim in `PendingReleases` so the compensation loop still owns it.
//
//sofa:rpc method=OnLaunchWorker req=LaunchWorkerRequest resp=LaunchWorkerAck
func OnLaunchWorker(s *actorspec.Ctx, ctrl *MergeCtrl, dom MergeDomain, eff MergeEffects, req LaunchWorkerRequest) LaunchWorkerAck {
	s.SingleFlight()
	s.Require(req.TicketID != "")
	outcome := actorspec.Eval[LaunchOutcome](eff.LaunchWorker(req.TicketID, req.ClaimKey))
	switch outcome {
	case LaunchRejected:
		s.BranchRequire(ctrl.InFlight == "none")
		actorspec.SetAdd(&ctrl.PendingReleases, req.ClaimKey)
		return LaunchWorkerAck{Accepted: false}
	case LaunchAccepted:
		s.BranchRequire(ctrl.InFlight == "none" && ctrl.InFlightClaim == req.ClaimKey)
		ctrl.Queue = actorspec.SeqTail(ctrl.Queue)
		ctrl.InFlight = req.TicketID
		return LaunchWorkerAck{Accepted: true}
	}
	return LaunchWorkerAck{}
}

// OnWorkerDead is the consuming REGISTRY_TO_OWNER outbox handler: it releases
// the dead lease and requeues the interrupted ticket, so no claim is leaked
// when a worker is retired under an in-flight ticket.
//
//sofa:rpc method=OnWorkerDead req=WorkerDeadNotice resp=WorkerDeadAck
func OnWorkerDead(s *actorspec.Ctx, ctrl *MergeCtrl, dom MergeDomain, eff MergeEffects, req WorkerDeadNotice) WorkerDeadAck {
	s.SingleFlight()
	s.Require(req.ClaimKey != "")
	outcome := actorspec.Eval[ReleaseOutcome](eff.ReleaseClaim(req.ClaimKey))
	switch outcome {
	case ReleaseReservation:
		s.BranchRequire(!actorspec.SeqHas(ctrl.PendingReleases, req.ClaimKey) || ctrl.InFlightClaim == req.ClaimKey)
		actorspec.SetAdd(&ctrl.PendingReleases, req.ClaimKey)
		return WorkerDeadAck{Handled: false}
	case ReleaseFreed:
		s.BranchRequire(ctrl.InFlightClaim == req.ClaimKey || !actorspec.SeqHas(ctrl.PendingReleases, req.ClaimKey))
		if ctrl.InFlightClaim == req.ClaimKey && ctrl.InFlight != "none" {
			ctrl.Queue = actorspec.SeqPrepend(ctrl.InFlight, ctrl.Queue)
			ctrl.InFlight = "none"
			ctrl.InFlightClaim = "none"
		}
		actorspec.SetDel(&ctrl.PendingReleases, req.ClaimKey)
		return WorkerDeadAck{Handled: true}
	case ReleaseAlreadyEmpty:
		s.BranchRequire(ctrl.InFlightClaim == req.ClaimKey || !actorspec.SeqHas(ctrl.PendingReleases, req.ClaimKey))
		actorspec.SetDel(&ctrl.PendingReleases, req.ClaimKey)
		return WorkerDeadAck{Handled: true}
	}
	return WorkerDeadAck{}
}

// Inv_PendingReleasesBounded asserts the compensation backlog stays inside the
// finite projection the model can enumerate.
func Inv_PendingReleasesBounded(ctrl *MergeCtrl) bool {
	return actorspec.SeqLen(ctrl.PendingReleases) <= 2
}

// Live_PendingReleasesDrain asserts every pending release compensation is
// eventually served.
func Live_PendingReleasesDrain(ctrl *MergeCtrl) bool {
	return actorspec.LeadsTo(actorspec.SeqLen(ctrl.PendingReleases) > 0, actorspec.SeqLen(ctrl.PendingReleases) == 0)
}
