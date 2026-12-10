// Package protocol owns the pure, shared state-transition rules for cross-role
// handoffs. It has no transport, persistence, process, or runtime dependencies.
package protocol

import (
	"encoding/json"
	"time"
)

const (
	// DefaultStepRPCTimeout bounds one cross-actor or cross-service call.
	DefaultStepRPCTimeout = 30 * time.Second
	// DefaultRelayWakeDelay schedules the next actor turn after a relay handoff.
	DefaultRelayWakeDelay = 10 * time.Millisecond
	// DefaultOutboxRetryPeriod is the periodic resend cadence while an item lacks a settling ack.
	DefaultOutboxRetryPeriod = 5 * time.Second
	// DefaultFastActorRPCTimeout bounds a fast non-blocking Actor intake, reducer, or
	// AckOutbox turn.
	DefaultFastActorRPCTimeout = 5 * time.Second
	// DefaultRelayPublishTimeout bounds best-effort Dapr PubSub publish inside an Actor turn.
	DefaultRelayPublishTimeout = 2 * time.Second

	// TopicActorBus carries cross-actor OutboxEnvelope deliveries.
	TopicActorBus = "sofa.actor.bus"
	// TopicActorWake carries coalesced WakeEnvelope turns.
	TopicActorWake = "sofa.actor.wake"
)

// HandoffBoundary identifies one of the system's cross-role delivery boundaries.
type HandoffBoundary string

const (
	BoundaryWorkerToActor HandoffBoundary = "WORKER_TO_ACTOR"
	BoundaryNodeToRun     HandoffBoundary = "NODE_TO_RUN"
	BoundaryMergeToRun    HandoffBoundary = "MERGE_TO_RUN"
	// BoundaryRegistryToOwner carries ProcessRegistryActor loss notices to the
	// NodeActor/MergeActor that owns the dead worker.
	BoundaryRegistryToOwner HandoffBoundary = "REGISTRY_TO_OWNER"
	// BoundaryPublicationToMerge carries a confirmed publication version to the
	// MergeActor handoff.
	BoundaryPublicationToMerge HandoffBoundary = "PUBLICATION_TO_MERGE"
	// BoundaryPublicationToDownstream releases the confirmed publication version
	// to the downstream run.
	BoundaryPublicationToDownstream HandoffBoundary = "PUBLICATION_TO_DOWNSTREAM"
)

// AckVerdict is the receiver's decision for one delivered item.
type AckVerdict string

const (
	AckAccepted       AckVerdict = "ACK_ACCEPTED"
	AckDuplicateNoOp  AckVerdict = "ACK_DUPLICATE_NO_OP"
	AckStaleOrDeleted AckVerdict = "ACK_STALE_OR_DELETED"
	AckRetryableError AckVerdict = "ACK_RETRYABLE_ERROR"
)

// OutboxState is the sender-side state of one pending acknowledgement.
type OutboxState string

const (
	OutboxIdle       OutboxState = "IDLE"
	OutboxPendingAck OutboxState = "PENDING_ACK"
	OutboxSettled    OutboxState = "SETTLED"
)

// OutboxDirective is the table-authorized sender action after receiving a verdict.
type OutboxDirective struct {
	NextState          OutboxState
	ClearOutboxItem    bool
	ReleaseWorkerLease bool
	EnsureRetryTimer   bool
	UnregisterTimer    bool
}

// OutboxEnvelope carries a self-contained, idempotent event from a sender actor's
// durable outbox to a target actor without holding the sender's Dapr turn lock.
type OutboxEnvelope struct {
	MessageID       string          `json:"message_id"`
	Boundary        HandoffBoundary `json:"boundary"`
	SenderActorType string          `json:"sender_actor_type"`
	SenderActorID   string          `json:"sender_actor_id"`
	TargetActorType string          `json:"target_actor_type"`
	TargetActorID   string          `json:"target_actor_id"`
	TargetMethod    string          `json:"target_method"`
	Payload         json.RawMessage `json:"payload"`
	CreatedAt       time.Time       `json:"created_at"`
	// CorrelationID ties this notification back to the turn that produced it, so
	// a consumer's ack, log line and retry all name the same origin.
	CorrelationID string `json:"correlation_id,omitempty"`
}

// AckOutboxReq settles a delivered OutboxEnvelope on the sender actor.
type AckOutboxReq struct {
	MessageID string     `json:"message_id"`
	Verdict   AckVerdict `json:"verdict"`
}

// AckOutboxResp reports whether the sender cleared the item and whether its
// outbox is now empty.
type AckOutboxResp struct {
	Cleared bool `json:"cleared"`
	Empty   bool `json:"empty"`
}

// WakeEnvelope triggers an asynchronous execution turn on a target actor after
// the caller has already released its own turn lock.
type WakeEnvelope struct {
	TargetActorType string `json:"target_actor_type"`
	TargetActorID   string `json:"target_actor_id"`
	TargetMethod    string `json:"target_method"`
	Reason          string `json:"reason,omitempty"`
}

// MergeTrackState is the controlled lifecycle of one candidate at one merge/source epoch.
type MergeTrackState string

const (
	MergeTrackUntracked       MergeTrackState = "UNTRACKED"
	MergeTrackEnqueuing       MergeTrackState = "ENQUEUING"
	MergeTrackEnqueued        MergeTrackState = "ENQUEUED"
	MergeTrackReworkAdvancing MergeTrackState = "REWORK_ADVANCING"
	MergeTrackMerged          MergeTrackState = "MERGED"
	MergeTrackFailed          MergeTrackState = "FAILED"
)

// MergeEvent is one input to the merge tracking state table.
type MergeEvent string

const (
	MergeEvBeginEnqueue         MergeEvent = "BEGIN_ENQUEUE"
	MergeEvEnqueueRPCFailed     MergeEvent = "ENQUEUE_RPC_FAILED"
	MergeEvTicketActive         MergeEvent = "TICKET_ACTIVE"
	MergeEvTicketCompleted      MergeEvent = "TICKET_COMPLETED"
	MergeEvTicketReworkRequired MergeEvent = "TICKET_REWORK_REQUIRED"
	MergeEvTicketFailed         MergeEvent = "TICKET_FAILED"
	MergeEvTicketCancelled      MergeEvent = "TICKET_CANCELLED"
	MergeEvSourceEpochAdvanced  MergeEvent = "SOURCE_EPOCH_ADVANCED"
)

// MergeTransition is the exact next state and side-effect permissions for one merge event.
type MergeTransition struct {
	NextState              MergeTrackState
	Verdict                AckVerdict
	IncrementReworkCount   bool
	ClearNodeErrorMessage  bool
	RequestSourceAdvance   bool
	AllowSourceDispatch    bool
	AdvanceTargetTipSHA    bool
	FailMergeNodeAndRun    bool
	WakeReconcileImmediate bool
}
