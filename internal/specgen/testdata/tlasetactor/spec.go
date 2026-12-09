// Package tlasetactor is the slice-129b TLA+ backend fixture. It exercises the
// unordered `kind=Set` control field, actorspec.SetPeek existential pinning,
// multiple PinID slots inside one single-flight action and the own-guard
// liveness antecedent.
//
// It is consumed by gen_tla_test.go only: the module is deliberately small so
// the structural assertions stay readable.
package tlasetactor

import (
	"time"

	"github.com/lonegunmanb/sofa/internal/actorspec"
)

//sofa:actor name=SetActor type=SetActor package=tlasetactor domain_type=SetDomain
//tla:model_set Tickets = {t1, t2}
//tla:bound MaxQueue = 2
//tla:bound MaxEpoch = 2

// EnqueueRequest asks the actor to queue one release candidate.
type EnqueueRequest struct {
	TicketID string
}

// EnqueueResponse acknowledges the enqueue.
type EnqueueResponse struct {
	Queued bool
}

// SweepRequest asks the actor to release one pending ticket.
type SweepRequest struct {
	Reason string
}

// SweepResponse reports the sweep outcome.
type SweepResponse struct {
	Released bool
}

// RetryReminder is the durable reminder payload delivered back to the actor.
type RetryReminder struct {
	Name  string
	Epoch uint64
}

// ReminderAck acknowledges one reminder delivery.
type ReminderAck struct {
	Accepted bool
}

// ReleaseOutcome is the total boundary verdict enum.
type ReleaseOutcome string

// ReleaseOutcome values. Every value must be handled by an actorspec.Eval switch.
const (
	ReleaseGranted  ReleaseOutcome = "granted"
	ReleaseDeferred ReleaseOutcome = "deferred"
)

// SetCtrl is the orthogonal control-state snapshot.
type SetCtrl struct {
	Queue           []string `tla:"kind=Seq, elem=TicketID, desc=FIFO candidate queue" json:"queue,omitempty"`
	PendingReleases []string `tla:"kind=Set, elem=TicketID, desc=unordered pending release set" json:"pending_releases,omitempty"`
	InFlight        string   `tla:"kind=Scalar, values={NONE,t1,t2}, desc=ticket currently held" json:"in_flight,omitempty"`
	Epoch           uint64   `tla:"kind=Scalar, desc=Epoch generation" json:"epoch,omitempty"`
}

// SetDomain is the pure decision core.
type SetDomain interface {
	actorspec.Domain
	Classify(pending int) ReleaseOutcome
}

// SetEffects is the boundary call surface.
type SetEffects interface {
	actorspec.Effects
	//tla:rpc target=WorkerPool.Release
	Release(ticketID string) (ReleaseOutcome, error)
}

//sofa:rpc method=Enqueue req=EnqueueRequest resp=EnqueueResponse
func OnEnqueue(s *actorspec.Ctx, ctrl *SetCtrl, dom SetDomain, fx SetEffects, req EnqueueRequest) EnqueueResponse {
	s.Require(actorspec.SetLen(ctrl.PendingReleases) < 2)
	queued := false
	if !actorspec.SetHas(ctrl.PendingReleases, req.TicketID) {
		// The duplicate branch is a pure early return, so the state writes live
		// in the if body only: the generated model keeps the else disjunct
		// stuttering instead of repeating the enqueue.
		ctrl.Queue = actorspec.SeqAppend(ctrl.Queue, req.TicketID)
		actorspec.SetAdd(&ctrl.PendingReleases, req.TicketID)
		s.WakeSelf("SweepReleases", "ticket_enqueued")
		queued = true
	}
	return EnqueueResponse{Queued: queued}
}

//sofa:rpc method=SweepReleases req=SweepRequest resp=SweepResponse retry_reminder=release-retry
func OnSweepReleases(s *actorspec.Ctx, ctrl *SetCtrl, dom SetDomain, fx SetEffects, req SweepRequest) SweepResponse {
	s.SingleFlight()
	s.Require(len(ctrl.PendingReleases) > 0)
	ticketID := actorspec.PinID(actorspec.SetPeek(ctrl.PendingReleases))
	head := actorspec.PinID(actorspec.SeqHead(ctrl.Queue))
	outcome := actorspec.Eval[ReleaseOutcome](fx.Release(ticketID))
	switch outcome {
	case ReleaseGranted:
		actorspec.SetDel(&ctrl.PendingReleases, ticketID)
		ctrl.InFlight = head
		s.WakeSelf("SweepReleases", "released")
	case ReleaseDeferred:
		actorspec.SetDel(&ctrl.PendingReleases, ticketID)
		s.ScheduleReminder("release-retry", time.Minute, ctrl.Epoch)
	}
	return SweepResponse{Released: true}
}

//sofa:rpc method=OnRetryReminder req=RetryReminder resp=ReminderAck reminder=release-retry
func OnRetryReminder(s *actorspec.Ctx, ctrl *SetCtrl, dom SetDomain, fx SetEffects, req RetryReminder) ReminderAck {
	s.Require(req.Epoch == ctrl.Epoch)
	ctrl.Epoch = req.Epoch
	return ReminderAck{Accepted: true}
}

// Inv_PendingBounded asserts the pending set never exceeds the ticket domain.
func Inv_PendingBounded(ctrl *SetCtrl) bool {
	return len(ctrl.PendingReleases) <= 2
}
