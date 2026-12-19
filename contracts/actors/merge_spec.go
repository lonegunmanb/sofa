// Package actors holds the model-driven actor specifications consumed by
// `sofa-spec-gen`. The file in this package is never imported by production
// code: it is the single source of truth that generates both
// internal/actor/gen/merge/*_actor.gen.go and the TLA+ model under
// verification/tla/generated/Merge.
//
// Stage 13 slice 213a decouples MergeActor from ProcessRegistryActor. Merge
// work is submitted to nib through the standard client boundary as opaque
// `sofa.merge.v1` tasks. The generated state machine tracks the task snapshot
// through GetTask, adopts a terminal result only after an upper-layer artifact
// pin is established and the adopted result is persisted, and acknowledges the
// nib terminal receipt last through AckTaskTerminal.
//
// The orchestration is split into single-cut actions so the frozen TLA+
// extractor only ever reasons about a single-stack-frame transition:
//
//	TryDispatch      : moves the queue head into the durable SUBMITTING slot.
//	SubmitTask       : submits the deterministic model.TaskSpec via nib/client.
//	TrackTask        : polls GetTask and moves terminal snapshots to ADOPTING.
//	AdoptTerminal    : pins artifacts, persists adoption, then wakes AckTerminal.
//	AckTerminal      : acknowledges the adopted nib terminal receipt last.
//	CancelQueued     : removes a never-submitted queue entry locally.
//	CancelInFlight   : cancels an active nib task and waits for adoption/ACK.
package actors

import (
	"time"

	"github.com/lonegunmanb/sofa/nib/actorspec"
)

//sofa:actor name=Merge type=MergeActor package=merge domain_type=MergeDomain constructor=manual
//tla:model_set Tickets = {t1, t2}
//tla:model_set Runs = {r1}
//tla:bound MaxQueue = 2
//tla:bound MaxOutbox = 1
//tla:bound MaxEpoch = 1
//tla:bound MaxLatestEpoch = 1
//tla:bound MaxFaults = 1

// AdmitTicketRequest asks the state machine to append one freshly minted ticket
// to the dispatch queue. TaskID and TaskGeneration are the deterministic nib
// task identity derived from the actor and ticket; they are persisted with the
// ticket so retries and recovery never mint a second execution.
type AdmitTicketRequest struct {
	TicketID       string
	RunID          string
	TaskID         string
	TaskGeneration uint64
	Reason         string
}

// AdmitTicketAck reports whether the ticket was queued.
type AdmitTicketAck struct {
	Queued bool
}

// TryDispatchRequest drives the transition that promotes the queue head into
// the durable SUBMITTING slot before the nib SubmitTask RPC crosses the process
// boundary.
type TryDispatchRequest struct{}

// TryDispatchAck acknowledges one dispatch promotion.
type TryDispatchAck struct {
	Dispatched bool
}

// SubmitTaskRequest drives the single nib/client SubmitTask cut for the
// in-flight ticket.
type SubmitTaskRequest struct{}

// SubmitTaskAck acknowledges one submission attempt.
type SubmitTaskAck struct{}

// TrackTaskRequest drives one nib/client GetTask poll for the in-flight task.
type TrackTaskRequest struct{}

// TrackTaskAck reports whether a terminal snapshot reached adoption.
type TrackTaskAck struct {
	Terminal bool
}

// AdoptTerminalRequest drives the artifact-pin and durable terminal-adoption
// turn. The effect pins any consumed artifacts before the generated state
// machine persists the adopted result.
type AdoptTerminalRequest struct{}

// AdoptTerminalAck reports whether the terminal result was adopted locally.
type AdoptTerminalAck struct {
	Adopted bool
}

// AckTerminalRequest drives one nib/client AckTaskTerminal cut for the head of
// the durable pending-ack obligation set.
type AckTerminalRequest struct{}

// AckTerminalAck reports whether one terminal receipt was acknowledged.
type AckTerminalAck struct {
	Acked bool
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

// GetStateRequest asks for the merge control projection.
type GetStateRequest struct{}

// GetStateResponse reports the task-backed control projection an operator can
// inspect. The rich ticket view is produced by the hand-written facade, which
// owns the persisted domain state.
type GetStateResponse struct {
	QueuedTickets []string
	InFlight      string
	DispatchPhase string
	PendingAcks   []string
	LatestEpoch   uint64
}

// MergeEnqueueOutcome is the total admission verdict enum.
type MergeEnqueueOutcome string

// MergeEnqueueOutcome values.
const (
	MergeEnqueueAccepted MergeEnqueueOutcome = "accepted"
	MergeEnqueueRejected MergeEnqueueOutcome = "rejected"
)

// MergeSubmitOutcome is the total verdict of one nib SubmitTask attempt.
type MergeSubmitOutcome string

// MergeSubmitOutcome values.
const (
	MergeSubmitAccepted  MergeSubmitOutcome = "accepted"
	MergeSubmitDuplicate MergeSubmitOutcome = "duplicate"
	MergeSubmitRetry     MergeSubmitOutcome = "retry"
	MergeSubmitRejected  MergeSubmitOutcome = "rejected"
)

// MergePollOutcome is the total verdict of one nib GetTask poll.
type MergePollOutcome string

// MergePollOutcome values.
const (
	MergePollPending  MergePollOutcome = "pending"
	MergePollTerminal MergePollOutcome = "terminal"
	MergePollMissing  MergePollOutcome = "missing"
	MergePollUnknown  MergePollOutcome = "unknown"
	MergePollRetry    MergePollOutcome = "retry"
)

// MergeAdoptOutcome is the total verdict of one terminal adoption attempt.
type MergeAdoptOutcome string

// MergeAdoptOutcome values.
const (
	MergeAdoptCompleted MergeAdoptOutcome = "completed"
	MergeAdoptCancelled MergeAdoptOutcome = "cancelled"
	MergeAdoptRetry     MergeAdoptOutcome = "retry"
)

// MergeAckOutcome is the total verdict of one AckTaskTerminal attempt.
type MergeAckOutcome string

// MergeAckOutcome values.
const (
	MergeAckAccepted MergeAckOutcome = "accepted"
	MergeAckRetry    MergeAckOutcome = "retry"
	MergeAckAbsent   MergeAckOutcome = "absent"
)

// MergeCancelTaskOutcome is the total verdict of one nib CancelTask attempt.
type MergeCancelTaskOutcome string

// MergeCancelTaskOutcome values.
const (
	MergeCancelTaskRequested MergeCancelTaskOutcome = "requested"
	MergeCancelTaskUnknown   MergeCancelTaskOutcome = "unknown"
	MergeCancelTaskRetry     MergeCancelTaskOutcome = "retry"
	MergeCancelTaskMissing   MergeCancelTaskOutcome = "missing"
)

// MergeCancelIntentOutcome is the total verdict of recording an in-flight
// cancellation intent durably before the nib CancelTask cut.
type MergeCancelIntentOutcome string

// MergeCancelIntentOutcome values.
const (
	MergeCancelIntentRecorded MergeCancelIntentOutcome = "recorded"
	MergeCancelIntentRejected MergeCancelIntentOutcome = "rejected"
)

// MergeCtrl is the orthogonal control-state projection. It keeps only the
// finite shape the TLA+ model can exhaust; every rich ticket, task identity and
// terminal receipt lives in MergeDomain so the model stays small enough for TLC.
type MergeCtrl struct {
	Queue         []string          `tla:"kind=Seq, elem=Tickets, desc=Pending FIFO dispatch queue" json:"queue,omitempty"`
	TicketRuns    map[string]string `tla:"kind=Map, elem=Tickets, values={none,r1}, desc=Owning run per ticket" json:"ticket_runs,omitempty"`
	DispatchPhase string            `tla:"kind=Scalar, values={IDLE,SUBMITTING,RUNNING,ADOPTING,CANCELING}, desc=Task-backed single-flight dispatch phase" json:"dispatch_phase,omitempty"`
	CancelPending bool              `tla:"kind=Scalar, desc=Durable intent to invoke nib CancelTask for the in-flight ticket" json:"cancel_pending,omitempty"`
	InFlight      string            `tla:"kind=Scalar, values={none,t1,t2}, desc=Ticket currently tracked by nib" json:"in_flight,omitempty"`
	PendingAcks   []string          `tla:"kind=Set, elem=Tickets, desc=Adopted terminal receipts awaiting AckTaskTerminal" json:"pending_acks,omitempty"`
	LatestEpoch   uint64            `tla:"kind=Scalar, desc=Monotonic target merge epoch" json:"latest_epoch,omitempty"`
}

// MergeDomain is the pure decision core owned by
// internal/actor/gen/merge/domain. Every transition returns a total verdict and
// never performs I/O; the rich ticket records live in the domain state.
type MergeDomain interface {
	actorspec.Domain
	ClassifyEnqueue(req AdmitTicketRequest) MergeEnqueueOutcome
	BeginSubmit(ticketID string) MergeSubmitOutcome
	SubmitAccepted(ticketID string) MergeSubmitOutcome
	SubmitRetry(ticketID string) MergeSubmitOutcome
	SubmitRejected(ticketID string) MergeSubmitOutcome
	TaskPending(ticketID string) MergePollOutcome
	TaskTerminal(ticketID string) MergePollOutcome
	TaskMissing(ticketID string) MergePollOutcome
	TaskRetry(ticketID string) MergePollOutcome
	AdoptCompleted(ticketID string) MergeAdoptOutcome
	AdoptCancelled(ticketID string) MergeAdoptOutcome
	AdoptRetry(ticketID string) MergeAdoptOutcome
	AckAccepted(ticketID string) MergeAckOutcome
	AckRetry(ticketID string) MergeAckOutcome
	AckAbsent(ticketID string) MergeAckOutcome
	CancelledPending(ticketID string) MergeEnqueueOutcome
	CancelIntent(ticketID string) MergeCancelIntentOutcome
	CancelRequested(ticketID string) MergeCancelTaskOutcome
	CancelRetry(ticketID string) MergeCancelTaskOutcome
	CancelMissing(ticketID string) MergeCancelTaskOutcome
	TaskCancelMissing(ticketID string) MergePollOutcome
	ProjectState(req GetStateRequest) GetStateResponse
}

// MergeEffects is the nib/client task boundary surface. Every method receives
// the durable ticket id; the adapter resolves the persisted deterministic task
// identity and never derives a fresh task id or samples a fresh clock.
type MergeEffects interface {
	actorspec.Effects
	SubmitTask(ticketID string) (MergeSubmitOutcome, error)
	TrackTask(ticketID string) (MergePollOutcome, error)
	AdoptTerminal(ticketID string) (MergeAdoptOutcome, error)
	AckTaskTerminal(ticketID string) (MergeAckOutcome, error)
	CancelTask(ticketID string) (MergeCancelTaskOutcome, error)
}

// OnTryDispatch promotes the queue head into the durable SUBMITTING slot. The
// domain persists the deterministic TaskID/Generation and first IssuedAt before
// the SubmitTask RPC leaves the actor, so a lost RPC retries idempotently.
//
//sofa:rpc method=TryDispatch req=TryDispatchRequest resp=*TryDispatchAck coalesced_resp=coalescedTryDispatchResp
func OnTryDispatch(s *actorspec.Ctx, ctrl *MergeCtrl, dom MergeDomain, eff MergeEffects, req *TryDispatchRequest) *TryDispatchAck {
	s.SingleFlight()
	s.Require(ctrl.DispatchPhase == "IDLE" && ctrl.InFlight == "none" && actorspec.SeqLen(ctrl.Queue) > 0)
	ticketID := actorspec.PinID(actorspec.SeqHead(ctrl.Queue))
	s.Require(!actorspec.SetHas(ctrl.PendingAcks, ticketID))
	dom.BeginSubmit(ticketID)
	ctrl.Queue = actorspec.SeqRemove(ctrl.Queue, ticketID)
	ctrl.DispatchPhase = "SUBMITTING"
	ctrl.InFlight = ticketID
	ctrl.CancelPending = false
	if actorspec.SeqLen(ctrl.Queue) == 0 {
		s.CancelReminder("merge-slot-retry")
	}
	s.WakeSelf("SubmitTask", "dispatch_started")
	return &TryDispatchAck{Dispatched: true}
}

// OnSubmitTask is the single nib/client SubmitTask cut. A duplicate response is
// success because the deterministic task identity already exists in nib.
//
//sofa:rpc method=SubmitTask req=SubmitTaskRequest resp=*SubmitTaskAck coalesced_resp=coalescedSubmitTaskResp retry_reminder=merge-task-submit-retry
func OnMergeSubmitTask(s *actorspec.Ctx, ctrl *MergeCtrl, dom MergeDomain, eff MergeEffects, req *SubmitTaskRequest) *SubmitTaskAck {
	s.SingleFlight()
	s.Require(ctrl.DispatchPhase == "SUBMITTING" && ctrl.InFlight != "none")
	ticketID := actorspec.PinID(ctrl.InFlight)
	outcome := actorspec.Eval[MergeSubmitOutcome](eff.SubmitTask(ticketID))
	switch outcome {
	case MergeSubmitAccepted:
		if ctrl.DispatchPhase == "SUBMITTING" && ctrl.InFlight == ticketID {
			dom.SubmitAccepted(ticketID)
			ctrl.DispatchPhase = "RUNNING"
			s.CancelReminder("merge-task-submit-retry")
			s.WakeSelf("TrackTask", "submitted")
		}
	case MergeSubmitDuplicate:
		if ctrl.DispatchPhase == "SUBMITTING" && ctrl.InFlight == ticketID {
			dom.SubmitAccepted(ticketID)
			ctrl.DispatchPhase = "RUNNING"
			s.CancelReminder("merge-task-submit-retry")
			s.WakeSelf("TrackTask", "submitted_duplicate")
		}
	case MergeSubmitRetry:
		if ctrl.DispatchPhase == "SUBMITTING" && ctrl.InFlight == ticketID {
			dom.SubmitRetry(ticketID)
			s.ScheduleReminder("merge-task-submit-retry", time.Minute)
		}
	case MergeSubmitRejected:
		if ctrl.DispatchPhase == "SUBMITTING" && ctrl.InFlight == ticketID {
			dom.SubmitRejected(ticketID)
			ctrl.CancelPending = false
			ctrl.DispatchPhase = "IDLE"
			ctrl.InFlight = "none"
			s.Emit("MERGE_TO_RUN", "RunActor", actorspec.MapGet(ctrl.TicketRuns, ticketID), "OnMergeCandidateResult", ticketID)
			actorspec.MapSet(&ctrl.TicketRuns, ticketID, "none")
			s.CancelReminder("merge-task-submit-retry")
			if actorspec.SeqLen(ctrl.Queue) > 0 {
				s.WakeSelf("TryDispatch", "after_submit_reject")
			}
		}
	}
	return &SubmitTaskAck{}
}

// OnTrackTask polls nib for the in-flight task snapshot. A terminal snapshot is
// recorded durably and moved to ADOPTING; adoption runs in its own turn so the
// artifact pin and persisted result strictly precede AckTaskTerminal.
//
//sofa:rpc method=TrackTask req=TrackTaskRequest resp=*TrackTaskAck coalesced_resp=coalescedTrackTaskResp retry_reminder=merge-task-poll
func OnTrackTask(s *actorspec.Ctx, ctrl *MergeCtrl, dom MergeDomain, eff MergeEffects, req *TrackTaskRequest) *TrackTaskAck { //nolint:gocognit // one specgen action body so generated TLA+/Go proof artifacts stay byte-identical
	s.SingleFlight()
	s.Require(ctrl.InFlight != "none" &&
		(ctrl.DispatchPhase == "RUNNING" || (ctrl.DispatchPhase == "CANCELING" && !ctrl.CancelPending)))
	ticketID := actorspec.PinID(ctrl.InFlight)
	outcome := actorspec.Eval[MergePollOutcome](eff.TrackTask(ticketID))
	switch outcome {
	case MergePollPending:
		if ctrl.InFlight == ticketID && ctrl.DispatchPhase != "IDLE" && ctrl.DispatchPhase != "ADOPTING" {
			dom.TaskPending(ticketID)
			s.ScheduleReminder("merge-task-poll", time.Minute)
		}
	case MergePollTerminal:
		if ctrl.InFlight == ticketID && ctrl.DispatchPhase != "IDLE" && ctrl.DispatchPhase != "ADOPTING" {
			dom.TaskTerminal(ticketID)
			ctrl.CancelPending = false
			ctrl.DispatchPhase = "ADOPTING"
			s.CancelReminder("merge-cancel-retry")
			s.CancelReminder("merge-task-poll")
			s.WakeSelf("AdoptTerminal", "terminal_received")
		}
	case MergePollMissing:
		if ctrl.DispatchPhase == "CANCELING" && ctrl.InFlight == ticketID {
			dom.TaskCancelMissing(ticketID)
			ctrl.CancelPending = false
			ctrl.DispatchPhase = "IDLE"
			ctrl.InFlight = "none"
			actorspec.MapSet(&ctrl.TicketRuns, ticketID, "none")
			s.CancelReminder("merge-cancel-retry")
			s.CancelReminder("merge-task-poll")
			if actorspec.SeqLen(ctrl.Queue) > 0 {
				s.WakeSelf("TryDispatch", "cancel_missing")
			}
		}
		if ctrl.DispatchPhase == "RUNNING" && ctrl.InFlight == ticketID {
			dom.TaskMissing(ticketID)
			ctrl.CancelPending = false
			ctrl.DispatchPhase = "IDLE"
			ctrl.InFlight = "none"
			s.Emit("MERGE_TO_RUN", "RunActor", actorspec.MapGet(ctrl.TicketRuns, ticketID), "OnMergeCandidateResult", ticketID)
			actorspec.MapSet(&ctrl.TicketRuns, ticketID, "none")
			s.CancelReminder("merge-cancel-retry")
			s.CancelReminder("merge-task-poll")
			if actorspec.SeqLen(ctrl.Queue) > 0 {
				s.WakeSelf("TryDispatch", "task_missing")
			}
		}
	case MergePollUnknown:
		if ctrl.DispatchPhase == "CANCELING" && ctrl.InFlight == ticketID {
			dom.TaskCancelMissing(ticketID)
			ctrl.CancelPending = false
			ctrl.DispatchPhase = "IDLE"
			ctrl.InFlight = "none"
			s.Emit("MERGE_TO_RUN", "RunActor", actorspec.MapGet(ctrl.TicketRuns, ticketID), "OnMergeCandidateResult", ticketID)
			actorspec.MapSet(&ctrl.TicketRuns, ticketID, "none")
			s.CancelReminder("merge-cancel-retry")
			s.CancelReminder("merge-task-poll")
			if actorspec.SeqLen(ctrl.Queue) > 0 {
				s.WakeSelf("TryDispatch", "cancel_result_unknown")
			}
		}
		if ctrl.DispatchPhase == "RUNNING" && ctrl.InFlight == ticketID {
			dom.TaskMissing(ticketID)
			ctrl.CancelPending = false
			ctrl.DispatchPhase = "IDLE"
			ctrl.InFlight = "none"
			s.Emit("MERGE_TO_RUN", "RunActor", actorspec.MapGet(ctrl.TicketRuns, ticketID), "OnMergeCandidateResult", ticketID)
			actorspec.MapSet(&ctrl.TicketRuns, ticketID, "none")
			s.CancelReminder("merge-cancel-retry")
			s.CancelReminder("merge-task-poll")
			if actorspec.SeqLen(ctrl.Queue) > 0 {
				s.WakeSelf("TryDispatch", "task_result_unknown")
			}
		}
	case MergePollRetry:
		if ctrl.InFlight == ticketID && ctrl.DispatchPhase != "IDLE" && ctrl.DispatchPhase != "ADOPTING" {
			dom.TaskRetry(ticketID)
			s.ScheduleReminder("merge-task-poll", time.Minute)
		}
	}
	return &TrackTaskAck{}
}

// OnAdoptTerminal pins any consumed output artifacts, persists the adopted
// terminal result, adds the ticket to PendingAcks, and only then wakes
// AckTerminal. A failed adoption remains retryable without resubmitting.
//
//sofa:rpc method=AdoptTerminal req=AdoptTerminalRequest resp=*AdoptTerminalAck coalesced_resp=coalescedAdoptTerminalResp retry_reminder=merge-adopt-retry
func OnAdoptTerminal(s *actorspec.Ctx, ctrl *MergeCtrl, dom MergeDomain, eff MergeEffects, req *AdoptTerminalRequest) *AdoptTerminalAck {
	s.SingleFlight()
	s.Require(ctrl.DispatchPhase == "ADOPTING" && ctrl.InFlight != "none")
	ticketID := actorspec.PinID(ctrl.InFlight)
	outcome := actorspec.Eval[MergeAdoptOutcome](eff.AdoptTerminal(ticketID))
	switch outcome {
	case MergeAdoptRetry:
		if ctrl.DispatchPhase == "ADOPTING" && ctrl.InFlight == ticketID {
			dom.AdoptRetry(ticketID)
			s.ScheduleReminder("merge-adopt-retry", time.Minute)
		}
	case MergeAdoptCompleted:
		if ctrl.DispatchPhase == "ADOPTING" && ctrl.InFlight == ticketID {
			dom.AdoptCompleted(ticketID)
			ctrl.CancelPending = false
			s.Emit("MERGE_TO_RUN", "RunActor", actorspec.MapGet(ctrl.TicketRuns, ticketID), "OnMergeCandidateResult", ticketID)
			actorspec.SetAdd(&ctrl.PendingAcks, ticketID)
			actorspec.MapSet(&ctrl.TicketRuns, ticketID, "none")
			ctrl.DispatchPhase = "IDLE"
			ctrl.InFlight = "none"
			s.CancelReminder("merge-adopt-retry")
			s.CancelReminder("merge-task-poll")
			s.WakeSelf("AckTerminal", "terminal_adopted")
			if actorspec.SeqLen(ctrl.Queue) > 0 {
				s.WakeSelf("TryDispatch", "terminal_adopted")
			}
		}
	case MergeAdoptCancelled:
		if ctrl.DispatchPhase == "ADOPTING" && ctrl.InFlight == ticketID {
			dom.AdoptCancelled(ticketID)
			ctrl.CancelPending = false
			actorspec.SetAdd(&ctrl.PendingAcks, ticketID)
			actorspec.MapSet(&ctrl.TicketRuns, ticketID, "none")
			ctrl.DispatchPhase = "IDLE"
			ctrl.InFlight = "none"
			s.CancelReminder("merge-adopt-retry")
			s.CancelReminder("merge-task-poll")
			s.WakeSelf("AckTerminal", "terminal_adopted_cancelled")
			if actorspec.SeqLen(ctrl.Queue) > 0 {
				s.WakeSelf("TryDispatch", "terminal_adopted_cancelled")
			}
		}
	}
	return &AdoptTerminalAck{}
}

// OnAckTerminal acknowledges the oldest adopted terminal receipt through
// nib/client.AckTaskTerminal. An unacknowledged receipt stays in PendingAcks and
// is retried by its durable reminder; it is never resubmitted.
//
//sofa:rpc method=AckTerminal req=AckTerminalRequest resp=*AckTerminalAck coalesced_resp=coalescedAckTerminalResp retry_reminder=merge-task-ack-retry
func OnAckTerminal(s *actorspec.Ctx, ctrl *MergeCtrl, dom MergeDomain, eff MergeEffects, req *AckTerminalRequest) *AckTerminalAck {
	s.SingleFlight()
	s.Require(actorspec.SetLen(ctrl.PendingAcks) > 0)
	ticketID := actorspec.PinID(actorspec.SetPeek(ctrl.PendingAcks))
	outcome := actorspec.Eval[MergeAckOutcome](eff.AckTaskTerminal(ticketID))
	switch outcome {
	case MergeAckAccepted:
		if actorspec.SetHas(ctrl.PendingAcks, ticketID) {
			dom.AckAccepted(ticketID)
			actorspec.SetDel(&ctrl.PendingAcks, ticketID)
			if actorspec.SetLen(ctrl.PendingAcks) > 0 {
				s.WakeSelf("AckTerminal", "drain_next")
			} else {
				s.CancelReminder("merge-task-ack-retry")
				if ctrl.DispatchPhase == "IDLE" && ctrl.InFlight == "none" && actorspec.SeqLen(ctrl.Queue) > 0 {
					s.WakeSelf("TryDispatch", "ack_drained")
				}
			}
		}
	case MergeAckRetry:
		dom.AckRetry(ticketID)
		s.ScheduleReminder("merge-task-ack-retry", time.Minute)
	case MergeAckAbsent:
		if actorspec.SetHas(ctrl.PendingAcks, ticketID) {
			dom.AckAbsent(ticketID)
			actorspec.SetDel(&ctrl.PendingAcks, ticketID)
			if actorspec.SetLen(ctrl.PendingAcks) > 0 {
				s.WakeSelf("AckTerminal", "drain_next")
			} else {
				s.CancelReminder("merge-task-ack-retry")
				if ctrl.DispatchPhase == "IDLE" && ctrl.InFlight == "none" && actorspec.SeqLen(ctrl.Queue) > 0 {
					s.WakeSelf("TryDispatch", "ack_drained")
				}
			}
		}
	}
	return &AckTerminalAck{}
}

// OnAdmitTicket appends one minted ticket to the dispatch queue.
//
//sofa:rpc method=AdmitTicket req=AdmitTicketRequest resp=*AdmitTicketAck
func OnAdmitTicket(s *actorspec.Ctx, ctrl *MergeCtrl, dom MergeDomain, eff MergeEffects, req *AdmitTicketRequest) *AdmitTicketAck {
	s.Require(req.TicketID != "" && req.RunID != "")
	outcome := actorspec.Eval[MergeEnqueueOutcome](dom.ClassifyEnqueue(*req))
	switch outcome {
	case MergeEnqueueAccepted:
		s.BranchRequire(!actorspec.SeqHas(ctrl.Queue, req.TicketID))
		if ctrl.InFlight != req.TicketID && !actorspec.SetHas(ctrl.PendingAcks, req.TicketID) {
			ctrl.Queue = actorspec.SeqAppend(ctrl.Queue, req.TicketID)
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

// OnCancelQueuedTicket cancels a never-submitted queue entry locally. Queued
// tickets have not yet crossed into nib, so no task exists to cancel.
//
//sofa:rpc method=CancelQueuedTicket req=CancelTicketRequest resp=*CancelTicketAck
func OnCancelQueuedTicket(s *actorspec.Ctx, ctrl *MergeCtrl, dom MergeDomain, eff MergeEffects, req *CancelTicketRequest) *CancelTicketAck {
	s.Require(req.TicketID != "" && actorspec.SeqHas(ctrl.Queue, req.TicketID))
	dom.CancelledPending(req.TicketID)
	ctrl.Queue = actorspec.SeqRemove(ctrl.Queue, req.TicketID)
	actorspec.MapSet(&ctrl.TicketRuns, req.TicketID, "none")
	if actorspec.SeqLen(ctrl.Queue) == 0 {
		s.CancelReminder("merge-slot-retry")
	}
	if ctrl.DispatchPhase == "IDLE" && actorspec.SeqLen(ctrl.Queue) > 0 {
		s.WakeSelf("TryDispatch", "cancel_advance")
	}
	return &CancelTicketAck{CancelledPending: true}
}

// OnRequestCancelInFlight records the durable cancellation intent for the
// active nib merge task and wakes the single-flight CancelInFlightTask cut.
// Recording the intent before the effect lets recovery re-arm a crash between
// the RPC and the nib CancelTask call without minting a second task.
//
//sofa:rpc method=RequestCancelInFlight req=CancelTicketRequest resp=*CancelTicketAck
func OnRequestCancelInFlight(s *actorspec.Ctx, ctrl *MergeCtrl, dom MergeDomain, eff MergeEffects, req *CancelTicketRequest) *CancelTicketAck {
	s.Require(req.TicketID != "" && ctrl.InFlight == req.TicketID &&
		(ctrl.DispatchPhase == "SUBMITTING" || ctrl.DispatchPhase == "RUNNING" || ctrl.DispatchPhase == "CANCELING"))
	outcome := actorspec.Eval[MergeCancelIntentOutcome](dom.CancelIntent(req.TicketID))
	switch outcome {
	case MergeCancelIntentRecorded:
		ctrl.CancelPending = true
		ctrl.DispatchPhase = "CANCELING"
		s.WakeSelf("CancelInFlightTask", "cancel_requested")
	case MergeCancelIntentRejected:
	}
	return &CancelTicketAck{CancelledInFlight: true}
}

// OnCancelInFlightTask cancels the active nib merge task through
// nib/client.CancelTask. A requested or retried cancellation converges by
// polling the task snapshot, adopting the CANCELED receipt, and acknowledging it
// through the same three-step terminal protocol.
//
//sofa:rpc method=CancelInFlightTask req=CancelTicketRequest resp=*CancelTicketAck coalesced_resp=coalescedCancelInFlightTaskResp retry_reminder=merge-cancel-retry
func OnCancelInFlightTask(s *actorspec.Ctx, ctrl *MergeCtrl, dom MergeDomain, eff MergeEffects, req *CancelTicketRequest) *CancelTicketAck {
	s.SingleFlight()
	s.Require(ctrl.CancelPending && ctrl.InFlight != "none" && ctrl.DispatchPhase == "CANCELING")
	ticketID := actorspec.PinID(ctrl.InFlight)
	outcome := actorspec.Eval[MergeCancelTaskOutcome](eff.CancelTask(ticketID))
	switch outcome {
	case MergeCancelTaskRequested:
		if ctrl.InFlight == ticketID && ctrl.DispatchPhase == "CANCELING" && ctrl.CancelPending {
			dom.CancelRequested(ticketID)
			ctrl.CancelPending = false
			s.CancelReminder("merge-cancel-retry")
			s.ScheduleReminder("merge-task-poll", time.Minute)
			s.WakeSelf("TrackTask", "cancel_requested")
		}
	case MergeCancelTaskRetry:
		if ctrl.InFlight == ticketID && ctrl.DispatchPhase == "CANCELING" && ctrl.CancelPending {
			dom.CancelRetry(ticketID)
			ctrl.CancelPending = true
			s.ScheduleReminder("merge-cancel-retry", time.Minute)
		}
	case MergeCancelTaskMissing:
		if ctrl.InFlight == ticketID && ctrl.DispatchPhase == "CANCELING" && ctrl.CancelPending {
			dom.CancelMissing(ticketID)
			ctrl.CancelPending = false
			ctrl.DispatchPhase = "IDLE"
			ctrl.InFlight = "none"
			actorspec.MapSet(&ctrl.TicketRuns, ticketID, "none")
			s.CancelReminder("merge-cancel-retry")
			s.CancelReminder("merge-task-poll")
			if actorspec.SeqLen(ctrl.Queue) > 0 {
				s.WakeSelf("TryDispatch", "cancel_missing")
			}
		}
	case MergeCancelTaskUnknown:
		if ctrl.InFlight == ticketID && ctrl.DispatchPhase == "CANCELING" && ctrl.CancelPending {
			dom.CancelMissing(ticketID)
			ctrl.CancelPending = false
			ctrl.DispatchPhase = "IDLE"
			ctrl.InFlight = "none"
			s.Emit("MERGE_TO_RUN", "RunActor", actorspec.MapGet(ctrl.TicketRuns, ticketID), "OnMergeCandidateResult", ticketID)
			actorspec.MapSet(&ctrl.TicketRuns, ticketID, "none")
			s.CancelReminder("merge-cancel-retry")
			s.CancelReminder("merge-task-poll")
			if actorspec.SeqLen(ctrl.Queue) > 0 {
				s.WakeSelf("TryDispatch", "cancel_result_unknown")
			}
		}
	}
	return &CancelTicketAck{CancelledInFlight: true}
}

// Query_GetState projects the merge control state.
//
//sofa:rpc method=GetMergeState req=GetStateRequest resp=GetStateResponse
func Query_GetState(s *actorspec.Ctx, ctrl *MergeCtrl, dom MergeDomain, eff MergeEffects, req GetStateRequest) GetStateResponse {
	return dom.ProjectState(req)
}
