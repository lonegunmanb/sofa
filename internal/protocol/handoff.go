// Package protocol owns the pure, shared state-transition rules for cross-role
// handoffs. It has no transport, persistence, process, or runtime dependencies.
package protocol

import "time"

const (
	// DefaultStepRPCTimeout bounds one cross-actor or cross-service call.
	DefaultStepRPCTimeout = 30 * time.Second
	// DefaultRelayWakeDelay schedules the next actor turn after a relay handoff.
	DefaultRelayWakeDelay = 10 * time.Millisecond
	// DefaultOutboxRetryPeriod is the periodic resend cadence while an item lacks a settling ack.
	DefaultOutboxRetryPeriod = 5 * time.Second
)

// HandoffBoundary identifies one of the system's cross-role delivery boundaries.
type HandoffBoundary string

const (
	BoundaryWorkerToActor HandoffBoundary = "WORKER_TO_ACTOR"
	BoundaryNodeToRun     HandoffBoundary = "NODE_TO_RUN"
	BoundaryMergeToRun    HandoffBoundary = "MERGE_TO_RUN"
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
