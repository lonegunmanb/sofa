package merge

// The request and response DTOs below mirror contracts/actors/merge_spec.go
// one-for-one. The generator only emits the actor, the control state and the
// logic/effects interfaces, so the wire types stay hand-written and reviewable
// — and production code never imports the contracts package.

// AdmitTicketRequest asks the state machine to append one freshly minted ticket
// to the dispatch queue.
type AdmitTicketRequest struct {
	TicketID string `json:"ticket_id"`
	RunID    string `json:"run_id"`
	ClaimKey string `json:"claim_key"`
	Reason   string `json:"reason,omitempty"`
}

// AdmitTicketAck reports whether the ticket was queued.
type AdmitTicketAck struct {
	Queued bool `json:"queued"`
}

// ReportOutcomeRequest asks the state machine to apply one worker outcome for
// the named ticket.
type ReportOutcomeRequest struct {
	TicketID string `json:"ticket_id"`
	RunID    string `json:"run_id"`
}

// ReportOutcomeAck reports whether the outcome settled the in-flight ticket.
type ReportOutcomeAck struct {
	Accepted bool `json:"accepted"`
}

// CancelTicketRequest asks the state machine to cancel one queued or in-flight
// ticket of a run.
type CancelTicketRequest struct {
	TicketID string `json:"ticket_id"`
	RunID    string `json:"run_id"`
	Reason   string `json:"reason,omitempty"`
}

// CancelTicketAck reports whether the ticket was queued or in flight.
type CancelTicketAck struct {
	CancelledPending  bool `json:"cancelled_pending"`
	CancelledInFlight bool `json:"cancelled_in_flight"`
}

// WorkerDeadTicketRequest asks the state machine to requeue the in-flight
// ticket whose worker was reported dead.
type WorkerDeadTicketRequest struct {
	TicketID string `json:"ticket_id"`
}

// WorkerDeadTicketAck reports whether a ticket was requeued.
type WorkerDeadTicketAck struct {
	Requeued bool `json:"requeued"`
}

// TryDispatchRequest drives one claim attempt for the queue head. It carries no
// payload: the durable slot-retry reminder and the relay wake both deliver an
// empty envelope, and the state machine reads everything from its control
// projection.
type TryDispatchRequest struct{}

// TryDispatchAck acknowledges one dispatch attempt.
type TryDispatchAck struct {
	Dispatched bool `json:"dispatched"`
}

// LaunchClaimedRequest drives the second dispatch stage for the claimed ticket.
type LaunchClaimedRequest struct{}

// LaunchClaimedAck acknowledges one launch attempt.
type LaunchClaimedAck struct {
	Launched bool `json:"launched"`
}

// SweepReleasesRequest drives one compensation step for the pending release set.
type SweepReleasesRequest struct{}

// SweepReleasesAck acknowledges one compensation step.
type SweepReleasesAck struct {
	Released bool `json:"released"`
}

// GetStateRequest asks for the merge control projection.
type GetStateRequest struct{}

// GetStateResponse reports the control projection an operator can inspect. The
// rich ticket view is produced by the facade, which owns the persisted domain
// state.
type GetStateResponse struct {
	QueuedTickets   []string `json:"queued_tickets,omitempty"`
	InFlight        string   `json:"in_flight,omitempty"`
	InFlightClaim   string   `json:"in_flight_claim,omitempty"`
	DispatchPhase   string   `json:"dispatch_phase,omitempty"`
	PendingReleases []string `json:"pending_releases,omitempty"`
	LatestEpoch     uint64   `json:"latest_epoch,omitempty"`
}

// SuspectOutcome is the total suspect verdict shared with ProcessRegistryActor.
type SuspectOutcome string

// SuspectOutcome values.
const (
	SuspectMarked  SuspectOutcome = "marked"
	SuspectIgnored SuspectOutcome = "ignored"
)
