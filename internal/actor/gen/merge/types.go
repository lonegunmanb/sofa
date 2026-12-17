package merge

// The request and response DTOs below mirror contracts/actors/merge_spec.go
// one-for-one. The generator only emits the actor, the control state and the
// logic/effects interfaces, so the wire types stay hand-written and reviewable
// — and production code never imports the contracts package.

// AdmitTicketRequest asks the state machine to append one freshly minted ticket
// to the dispatch queue. TaskID and TaskGeneration are the deterministic nib
// task identity derived from the actor and ticket; they are persisted with the
// ticket so retries and recovery never mint a second execution.
type AdmitTicketRequest struct {
	TicketID       string `json:"ticket_id"`
	RunID          string `json:"run_id"`
	TaskID         string `json:"task_id"`
	TaskGeneration uint64 `json:"task_generation"`
	Reason         string `json:"reason,omitempty"`
}

// AdmitTicketAck reports whether the ticket was queued.
type AdmitTicketAck struct {
	Queued bool `json:"queued"`
}

// TryDispatchRequest drives the transition that promotes the queue head into
// the durable SUBMITTING slot before the nib SubmitTask RPC crosses the process
// boundary.
type TryDispatchRequest struct{}

// TryDispatchAck acknowledges one dispatch promotion.
type TryDispatchAck struct {
	Dispatched bool `json:"dispatched"`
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
	Terminal bool `json:"terminal"`
}

// AdoptTerminalRequest drives the artifact-pin and durable terminal-adoption
// turn. The effect pins any consumed artifacts before the generated state
// machine persists the adopted result.
type AdoptTerminalRequest struct{}

// AdoptTerminalAck reports whether the terminal result was adopted locally.
type AdoptTerminalAck struct {
	Adopted bool `json:"adopted"`
}

// AckTerminalRequest drives one nib/client AckTaskTerminal cut for the head of
// the durable pending-ack obligation set.
type AckTerminalRequest struct{}

// AckTerminalAck reports whether one terminal receipt was acknowledged.
type AckTerminalAck struct {
	Acked bool `json:"acked"`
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

// GetStateRequest asks for the merge control projection.
type GetStateRequest struct{}

// GetStateResponse reports the task-backed control projection an operator can
// inspect. The rich ticket view is produced by the hand-written facade, which
// owns the persisted domain state.
type GetStateResponse struct {
	QueuedTickets []string `json:"queued_tickets,omitempty"`
	InFlight      string   `json:"in_flight,omitempty"`
	DispatchPhase string   `json:"dispatch_phase,omitempty"`
	PendingAcks   []string `json:"pending_acks,omitempty"`
	LatestEpoch   uint64   `json:"latest_epoch,omitempty"`
}
