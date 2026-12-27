package domain

import (
	"encoding/json"
	"fmt"
	"time"

	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/protocol"
)

const (
	// EventJournalTargetActorType is the logical event-journal route key. It is
	// dotted so RelayBus settles the row without a Dapr actor invocation.
	EventJournalTargetActorType = "nib.event_journal"
	// ReadinessChangedEventMethod is the event-journal method for readiness flips.
	ReadinessChangedEventMethod = "task.readiness_changed"
)

// AppendEvent stages one business outbox row. Independent EventIDs are never
// merged; only the durable retry wake may coalesce. The cap is checked before
// the event becomes part of the next atomic save.
func AppendEvent(st *State, ev tasktypes.PendingEvent, limit int) error {
	if st == nil {
		return fmt.Errorf("task: nil state")
	}
	if limit <= 0 {
		limit = tasktypes.MaxPendingOutboxEvents
	}
	if len(st.PendingEvents) >= limit {
		return tasktypes.ErrOutboxBackpressure
	}
	if ev.EventID == "" {
		st.NextEventSeq++
		ev.EventID = fmt.Sprintf("task-event-%d", st.NextEventSeq)
	}
	if ev.CreatedAt.IsZero() {
		ev.CreatedAt = time.Time{}
	}
	st.PendingEvents = append(st.PendingEvents, ev)
	return nil
}

// TerminalEvent builds the durable terminal notification event for an owner.
func TerminalEvent(rec *TaskRecord, receipt *tasktypes.TerminalReceipt) tasktypes.PendingEvent {
	if rec == nil || receipt == nil {
		return tasktypes.PendingEvent{}
	}
	payload, _ := json.Marshal(receipt)
	return tasktypes.PendingEvent{
		EventID:         fmt.Sprintf("%s/terminal/%d", receipt.TaskID, receipt.Generation),
		Boundary:        string(protocol.BoundaryWorkerToActor),
		TargetActorType: rec.Spec.Owner.Kind,
		TargetActorID:   rec.Spec.Owner.ID,
		TargetMethod:    "OnTaskTerminal",
		Payload:         payload,
		CreatedAt:       receipt.FinishedAt.UTC(),
	}
}

// ReadinessChangedEvent builds the durable event-journal notification for a
// readiness flip. The dotted TargetActorType routes the event to the event
// journal instead of a business actor, so RelayBus can never poison itself on
// an actor that does not implement task.readiness_changed.
func ReadinessChangedEvent(rec *TaskRecord, seq uint64, payload []byte, changedAt time.Time) tasktypes.PendingEvent {
	if rec == nil {
		return tasktypes.PendingEvent{}
	}
	return tasktypes.PendingEvent{
		EventID:         fmt.Sprintf("%s/readiness/%d/%d/%d", rec.TaskID, rec.Generation, rec.Attempt, seq),
		Boundary:        string(protocol.BoundaryWorkerToActor),
		TargetActorType: EventJournalTargetActorType,
		TargetActorID:   rec.TaskID,
		TargetMethod:    ReadinessChangedEventMethod,
		Payload:         payload,
		CreatedAt:       changedAt.UTC(),
	}
}
