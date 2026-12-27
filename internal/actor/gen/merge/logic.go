package merge

import (
	"errors"
	"strings"
	"time"

	mergedomain "github.com/lonegunmanb/sofa/internal/actor/gen/merge/domain"
)

// MergeDomain is the rich persisted decision core of the generated actor. It is
// the same value the pure internal/actor/gen/merge/domain package reasons about,
// so the generated turn never has to know about tickets or tasks.
type MergeDomain = mergedomain.State

// ActorType is the Dapr actor type served by the generated state machine. It has
// to match the //sofa:actor directive in contracts/actors/merge_spec.go, because
// the shared protocol DTOs and every host keep addressing "MergeActor".
const ActorType = "MergeActor"

// Reminder names. They have to match the reminder clauses of the specification:
// a reminder named differently here would never resume its action.
const (
	DefaultSlotRetryReminderName = "merge-slot-retry"
	DefaultAckRetryReminderName  = "merge-ack-retry"
	SubmitRetryReminderName      = "merge-task-submit-retry"
	PollReminderName             = "merge-task-poll"
	AdoptRetryReminderName       = "merge-adopt-retry"
	TaskAckRetryReminderName     = "merge-task-ack-retry"
	CancelRetryReminderName      = "merge-cancel-retry"
	DefaultSlotRetryInterval     = time.Second
)

// noneValue is the sentinel the control projection uses for "unset". It must
// never enter a durable set or map value.
const noneValue = "none"

var (
	// ErrNilRequest rejects an empty request on a facade that needs one.
	ErrNilRequest = errors.New("merge: request is nil")
	// ErrStagedTicketMissing means the admit facade never staged the rich ticket
	// the generated turn was asked to queue. That is a programming error, so it
	// surfaces instead of silently queueing empty coordinates.
	ErrStagedTicketMissing = errors.New("merge: staged ticket missing for AdmitTicket")
)

var _ MergeDomainLogic = (*MergeLogic)(nil)

// IsActorDomainLogic marks the type as generated-actor domain logic.
func (l *MergeLogic) IsActorDomainLogic() {}

// ClassifyEnqueue admits the staged ticket and reports whether it was queued.
func (l *MergeLogic) ClassifyEnqueue(ctrl MergeCtrl, dom MergeDomain, req AdmitTicketRequest) (MergeDomain, MergeEnqueueOutcome, *AdmitTicketAck, error) {
	stage, ok := l.held.takeAdmit(req.TicketID)
	if !ok {
		return dom, MergeEnqueueAccepted, nil, ErrStagedTicketMissing
	}
	next, admitted := dom.Admit(req.TicketID, req.RunID, req.TaskID, req.TaskGeneration, stage.candidate, stage.preRegistered, l.clock())
	if !admitted {
		return next, MergeEnqueueRejected, &AdmitTicketAck{Queued: false}, nil
	}
	return next, MergeEnqueueAccepted, &AdmitTicketAck{Queued: true}, nil
}

// BeginSubmit persists the deterministic task issuance before SubmitTask runs.
func (l *MergeLogic) BeginSubmit(ctrl MergeCtrl, dom MergeDomain, _ TryDispatchRequest) (MergeDomain, *TryDispatchAck, error) {
	ticketID, ok := queueHead(ctrl)
	if !ok {
		return dom, &TryDispatchAck{}, nil
	}
	next, _ := dom.BeginSubmit(ticketID, l.clock())
	return next, &TryDispatchAck{Dispatched: true}, nil
}

// SubmitAccepted records an accepted deterministic nib submission.
func (l *MergeLogic) SubmitAccepted(ctrl MergeCtrl, dom MergeDomain, _ SubmitTaskRequest) (MergeDomain, *SubmitTaskAck, error) {
	ticketID := inFlightTicket(ctrl)
	if ticketID == "" {
		return dom, &SubmitTaskAck{}, nil
	}
	stage := l.held.takeSubmit(ticketID)
	next, _ := dom.SubmitAccepted(ticketID, stage.taskStatus, l.clock())
	return next, &SubmitTaskAck{}, nil
}

// SubmitRetry records a transient submission failure.
func (l *MergeLogic) SubmitRetry(ctrl MergeCtrl, dom MergeDomain, _ SubmitTaskRequest) (MergeDomain, *SubmitTaskAck, error) {
	ticketID := inFlightTicket(ctrl)
	if ticketID == "" {
		return dom, &SubmitTaskAck{}, nil
	}
	stage := l.held.takeSubmit(ticketID)
	next, _ := dom.SubmitRetry(ticketID, stage.errMsg, l.clock())
	return next, &SubmitTaskAck{}, nil
}

// SubmitRejected fails the ticket whose submission was permanently rejected.
func (l *MergeLogic) SubmitRejected(ctrl MergeCtrl, dom MergeDomain, _ SubmitTaskRequest) (MergeDomain, *SubmitTaskAck, error) {
	ticketID := inFlightTicket(ctrl)
	if ticketID == "" {
		return dom, &SubmitTaskAck{}, nil
	}
	stage := l.held.takeSubmit(ticketID)
	next, _ := dom.SubmitRejected(ticketID, stage.errMsg, l.clock())
	return next, &SubmitTaskAck{}, nil
}

// TaskPending records one non-terminal nib snapshot.
func (l *MergeLogic) TaskPending(ctrl MergeCtrl, dom MergeDomain, _ TrackTaskRequest) (MergeDomain, *TrackTaskAck, error) {
	ticketID := inFlightTicket(ctrl)
	if ticketID == "" {
		return dom, &TrackTaskAck{}, nil
	}
	stage := l.held.takePoll(ticketID)
	next, _ := dom.TaskPending(ticketID, stage.taskStatus, l.clock())
	return next, &TrackTaskAck{}, nil
}

// TaskTerminal records a terminal nib snapshot for the adoption turn.
func (l *MergeLogic) TaskTerminal(ctrl MergeCtrl, dom MergeDomain, _ TrackTaskRequest) (MergeDomain, *TrackTaskAck, error) {
	ticketID := inFlightTicket(ctrl)
	if ticketID == "" {
		return dom, &TrackTaskAck{}, nil
	}
	stage := l.held.takePoll(ticketID)
	next, _ := dom.TaskTerminal(ticketID, stage.taskStatus, stage.checkpointBlobKey, l.clock())
	return next, &TrackTaskAck{Terminal: true}, nil
}

// TaskMissing fails a running ticket whose nib task disappeared.
func (l *MergeLogic) TaskMissing(ctrl MergeCtrl, dom MergeDomain, _ TrackTaskRequest) (MergeDomain, *TrackTaskAck, error) {
	ticketID := inFlightTicket(ctrl)
	if ticketID == "" {
		return dom, &TrackTaskAck{}, nil
	}
	next, _ := dom.TaskMissing(ticketID, l.clock())
	return next, &TrackTaskAck{}, nil
}

// TaskRetry records a transient GetTask failure.
func (l *MergeLogic) TaskRetry(ctrl MergeCtrl, dom MergeDomain, _ TrackTaskRequest) (MergeDomain, *TrackTaskAck, error) {
	ticketID := inFlightTicket(ctrl)
	if ticketID == "" {
		return dom, &TrackTaskAck{}, nil
	}
	stage := l.held.takePoll(ticketID)
	next, _ := dom.TaskRetry(ticketID, stage.errMsg, l.clock())
	return next, &TrackTaskAck{}, nil
}

// TaskCancelMissing drops a cancelling ticket whose nib task does not exist.
func (l *MergeLogic) TaskCancelMissing(ctrl MergeCtrl, dom MergeDomain, _ TrackTaskRequest) (MergeDomain, *TrackTaskAck, error) {
	ticketID := inFlightTicket(ctrl)
	if ticketID == "" {
		return dom, &TrackTaskAck{}, nil
	}
	next, _ := dom.TaskCancelMissing(ticketID, l.clock())
	return next, &TrackTaskAck{}, nil
}

// AdoptCompleted persists the adopted terminal result and its artifact pin.
func (l *MergeLogic) AdoptCompleted(ctrl MergeCtrl, dom MergeDomain, _ AdoptTerminalRequest) (MergeDomain, *AdoptTerminalAck, error) {
	ticketID := inFlightTicket(ctrl)
	if ticketID == "" {
		return dom, &AdoptTerminalAck{}, nil
	}
	stage := l.held.takeAdopt(ticketID)
	next, _ := dom.AdoptCompleted(ticketID, stage.adoption, l.clock())
	return next, &AdoptTerminalAck{Adopted: true}, nil
}

// AdoptCancelled persists an adopted CANCELED terminal receipt.
func (l *MergeLogic) AdoptCancelled(ctrl MergeCtrl, dom MergeDomain, _ AdoptTerminalRequest) (MergeDomain, *AdoptTerminalAck, error) {
	ticketID := inFlightTicket(ctrl)
	if ticketID == "" {
		return dom, &AdoptTerminalAck{}, nil
	}
	stage := l.held.takeAdopt(ticketID)
	next, _ := dom.AdoptCancelled(ticketID, stage.adoption, l.clock())
	return next, &AdoptTerminalAck{Adopted: true}, nil
}

// AdoptRetry records a transient adoption failure.
func (l *MergeLogic) AdoptRetry(ctrl MergeCtrl, dom MergeDomain, _ AdoptTerminalRequest) (MergeDomain, *AdoptTerminalAck, error) {
	ticketID := inFlightTicket(ctrl)
	if ticketID == "" {
		return dom, &AdoptTerminalAck{}, nil
	}
	stage := l.held.takeAdopt(ticketID)
	next, _ := dom.AdoptRetry(ticketID, stage.errMsg, l.clock())
	return next, &AdoptTerminalAck{}, nil
}

// AckAccepted clears one acknowledged terminal obligation.
func (l *MergeLogic) AckAccepted(ctrl MergeCtrl, dom MergeDomain, _ AckTerminalRequest) (MergeDomain, *AckTerminalAck, error) {
	ticketID, _ := l.takeStagedAck(ctrl)
	if ticketID == "" {
		return dom, &AckTerminalAck{}, nil
	}
	next, _ := dom.AckAccepted(ticketID, l.clock())
	return next, &AckTerminalAck{Acked: true}, nil
}

// AckRetry records a transient AckTaskTerminal failure.
func (l *MergeLogic) AckRetry(ctrl MergeCtrl, dom MergeDomain, _ AckTerminalRequest) (MergeDomain, *AckTerminalAck, error) {
	ticketID, stage := l.takeStagedAck(ctrl)
	if ticketID == "" {
		return dom, &AckTerminalAck{}, nil
	}
	next, _ := dom.AckRetry(ticketID, stage.errMsg, l.clock())
	return next, &AckTerminalAck{}, nil
}

// AckAbsent clears an obligation whose terminal receipt no longer exists.
func (l *MergeLogic) AckAbsent(ctrl MergeCtrl, dom MergeDomain, _ AckTerminalRequest) (MergeDomain, *AckTerminalAck, error) {
	ticketID, _ := l.takeStagedAck(ctrl)
	if ticketID == "" {
		return dom, &AckTerminalAck{}, nil
	}
	next, _ := dom.AckAbsent(ticketID, l.clock())
	return next, &AckTerminalAck{Acked: true}, nil
}

func (l *MergeLogic) takeStagedAck(ctrl MergeCtrl) (string, stagedAck) {
	if l != nil && l.held != nil {
		if stage, ok := l.held.takeAckIn(ctrl); ok {
			if ticketID := strings.TrimSpace(stage.ticketID); ticketID != "" {
				return ticketID, stage
			}
		}
		if stage, ok := l.held.takeAnyAck(); ok {
			if ticketID := strings.TrimSpace(stage.ticketID); ticketID != "" {
				return ticketID, stage
			}
		}
	}
	return "", stagedAck{}
}

// CancelledPending removes a never-submitted queued ticket locally.
func (l *MergeLogic) CancelledPending(_ MergeCtrl, dom MergeDomain, req CancelTicketRequest) (MergeDomain, *CancelTicketAck, error) {
	if strings.TrimSpace(req.TicketID) == "" {
		return dom, &CancelTicketAck{}, nil
	}
	next, _ := dom.CancelledPending(req.TicketID, req.Reason, l.clock())
	return next, &CancelTicketAck{CancelledPending: true}, nil
}

// CancelRequested records an accepted CancelTask request.
// CancelIntent durably records the cancellation intent before the CancelTask
// effect runs so recovery can re-arm the single-flight cut after a crash.
func (l *MergeLogic) CancelIntent(ctrl MergeCtrl, dom MergeDomain, _ CancelTicketRequest) (MergeDomain, MergeCancelIntentOutcome, *CancelTicketAck, error) {
	ticketID := inFlightTicket(ctrl)
	if ticketID == "" {
		return dom, MergeCancelIntentRejected, &CancelTicketAck{CancelledInFlight: true}, nil
	}
	next, recorded := dom.CancelIntent(ticketID, l.clock())
	if !recorded {
		return next, MergeCancelIntentRejected, &CancelTicketAck{CancelledInFlight: true}, nil
	}
	return next, MergeCancelIntentRecorded, &CancelTicketAck{CancelledInFlight: true}, nil
}

func (l *MergeLogic) CancelRequested(ctrl MergeCtrl, dom MergeDomain, req CancelTicketRequest) (MergeDomain, *CancelTicketAck, error) {
	ticketID := inFlightTicket(ctrl)
	if ticketID == "" {
		return dom, &CancelTicketAck{}, nil
	}
	stage := l.held.takeCancel(ticketID)
	next, _ := dom.CancelRequested(ticketID, stage.controlVersion, defaultText(req.Reason, stage.reason), l.clock())
	return next, &CancelTicketAck{CancelledInFlight: true}, nil
}

// CancelRetry records a transient CancelTask failure.
func (l *MergeLogic) CancelRetry(ctrl MergeCtrl, dom MergeDomain, _ CancelTicketRequest) (MergeDomain, *CancelTicketAck, error) {
	ticketID := inFlightTicket(ctrl)
	if ticketID == "" {
		return dom, &CancelTicketAck{}, nil
	}
	stage := l.held.takeCancel(ticketID)
	next, _ := dom.CancelRetry(ticketID, stage.controlVersion, stage.errMsg, l.clock())
	return next, &CancelTicketAck{CancelledInFlight: true}, nil
}

// CancelMissing drops a cancelling ticket whose nib task does not exist.
func (l *MergeLogic) CancelMissing(ctrl MergeCtrl, dom MergeDomain, req CancelTicketRequest) (MergeDomain, *CancelTicketAck, error) {
	ticketID := inFlightTicket(ctrl)
	if ticketID == "" {
		return dom, &CancelTicketAck{}, nil
	}
	next, _ := dom.CancelMissing(ticketID, req.Reason, l.clock())
	return next, &CancelTicketAck{CancelledInFlight: true}, nil
}

// QueryProjectState projects the merge control state.
func (l *MergeLogic) QueryProjectState(ctrl MergeCtrl, dom MergeDomain, _ GetStateRequest) (GetStateResponse, error) {
	return GetStateResponse{
		QueuedTickets: append([]string{}, ctrl.Queue...),
		InFlight:      ctrl.InFlight,
		DispatchPhase: ctrl.DispatchPhase,
		PendingAcks:   append([]string{}, ctrl.PendingAcks...),
		LatestEpoch:   dom.LatestEpoch(ctrl.LatestEpoch),
	}, nil
}

func queueHead(ctrl MergeCtrl) (string, bool) {
	if len(ctrl.Queue) == 0 {
		return "", false
	}
	head := strings.TrimSpace(ctrl.Queue[0])
	return head, head != ""
}

func inFlightTicket(ctrl MergeCtrl) string {
	id := strings.TrimSpace(ctrl.InFlight)
	if id == "" || id == noneValue {
		return ""
	}
	return id
}

func defaultText(value, fallback string) string {
	if strings.TrimSpace(value) != "" {
		return value
	}
	return fallback
}
