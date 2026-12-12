// Package protocol is the compatibility facade kept for the gradual Stage 12
// migration to the nib substrate.
//
// Deprecated: every symbol below is a real Go type alias or a plain constant /
// function forward to github.com/lonegunmanb/sofa/nib/protocol. New code must
// import nib/protocol directly; slice 191 deletes this package.
package protocol

import (
	"context"
	"time"

	nibprotocol "github.com/lonegunmanb/sofa/nib/protocol"
)

const (
	// DefaultStepRPCTimeout bounds one cross-actor or cross-service call.
	DefaultStepRPCTimeout = nibprotocol.DefaultStepRPCTimeout
	// DefaultRelayWakeDelay schedules the next actor turn after a relay handoff.
	DefaultRelayWakeDelay = nibprotocol.DefaultRelayWakeDelay
	// DefaultOutboxRetryPeriod is the periodic resend cadence while an item lacks a settling ack.
	DefaultOutboxRetryPeriod = nibprotocol.DefaultOutboxRetryPeriod
	// DefaultFastActorRPCTimeout bounds a fast non-blocking Actor intake, reducer, or
	// AckOutbox turn.
	DefaultFastActorRPCTimeout = nibprotocol.DefaultFastActorRPCTimeout
	// DefaultRelayPublishTimeout bounds best-effort Dapr PubSub publish inside an Actor turn.
	DefaultRelayPublishTimeout = nibprotocol.DefaultRelayPublishTimeout

	// TopicActorBus carries cross-actor OutboxEnvelope deliveries.
	TopicActorBus = nibprotocol.TopicActorBus
	// TopicActorWake carries coalesced WakeEnvelope turns.
	TopicActorWake = nibprotocol.TopicActorWake
)

const (
	BoundaryWorkerToActor           = nibprotocol.BoundaryWorkerToActor
	BoundaryNodeToRun               = nibprotocol.BoundaryNodeToRun
	BoundaryMergeToRun              = nibprotocol.BoundaryMergeToRun
	BoundaryRegistryToOwner         = nibprotocol.BoundaryRegistryToOwner
	BoundaryPublicationToMerge      = nibprotocol.BoundaryPublicationToMerge
	BoundaryPublicationToDownstream = nibprotocol.BoundaryPublicationToDownstream
)

const (
	AckAccepted       = nibprotocol.AckAccepted
	AckDuplicateNoOp  = nibprotocol.AckDuplicateNoOp
	AckStaleOrDeleted = nibprotocol.AckStaleOrDeleted
	AckRetryableError = nibprotocol.AckRetryableError
)

const (
	OutboxIdle       = nibprotocol.OutboxIdle
	OutboxPendingAck = nibprotocol.OutboxPendingAck
	OutboxSettled    = nibprotocol.OutboxSettled
)

const (
	MergeTrackUntracked       = nibprotocol.MergeTrackUntracked
	MergeTrackEnqueuing       = nibprotocol.MergeTrackEnqueuing
	MergeTrackEnqueued        = nibprotocol.MergeTrackEnqueued
	MergeTrackReworkAdvancing = nibprotocol.MergeTrackReworkAdvancing
	MergeTrackMerged          = nibprotocol.MergeTrackMerged
	MergeTrackFailed          = nibprotocol.MergeTrackFailed
)

const (
	MergeEvBeginEnqueue         = nibprotocol.MergeEvBeginEnqueue
	MergeEvEnqueueRPCFailed     = nibprotocol.MergeEvEnqueueRPCFailed
	MergeEvTicketActive         = nibprotocol.MergeEvTicketActive
	MergeEvTicketCompleted      = nibprotocol.MergeEvTicketCompleted
	MergeEvTicketReworkRequired = nibprotocol.MergeEvTicketReworkRequired
	MergeEvTicketFailed         = nibprotocol.MergeEvTicketFailed
	MergeEvTicketCancelled      = nibprotocol.MergeEvTicketCancelled
	MergeEvSourceEpochAdvanced  = nibprotocol.MergeEvSourceEpochAdvanced
)

// HandoffBoundary identifies one of the system's cross-role delivery boundaries.
type HandoffBoundary = nibprotocol.HandoffBoundary

// AckVerdict is the receiver's decision for one delivered item.
type AckVerdict = nibprotocol.AckVerdict

// OutboxState is the sender-side state of one pending acknowledgement.
type OutboxState = nibprotocol.OutboxState

// OutboxDirective is the table-authorized sender action after receiving a verdict.
type OutboxDirective = nibprotocol.OutboxDirective

// OutboxEnvelope carries a self-contained, idempotent event from a sender actor's
// durable outbox to a target actor without holding the sender's Dapr turn lock.
type OutboxEnvelope = nibprotocol.OutboxEnvelope

// AckOutboxReq settles a delivered OutboxEnvelope on the sender actor.
type AckOutboxReq = nibprotocol.AckOutboxReq

// AckOutboxResp reports whether the sender cleared the item and whether its
// outbox is now empty.
type AckOutboxResp = nibprotocol.AckOutboxResp

// WakeEnvelope triggers an asynchronous execution turn on a target actor after
// the caller has already released its own turn lock.
type WakeEnvelope = nibprotocol.WakeEnvelope

// MergeTrackState is the controlled lifecycle of one candidate at one merge/source epoch.
type MergeTrackState = nibprotocol.MergeTrackState

// MergeEvent is one input to the merge tracking state table.
type MergeEvent = nibprotocol.MergeEvent

// MergeTransition is the exact next state and side-effect permissions for one merge event.
type MergeTransition = nibprotocol.MergeTransition

// OutboxTransitionKey identifies one sender outbox transition.
type OutboxTransitionKey = nibprotocol.OutboxTransitionKey

// MergeTransitionKey identifies one merge tracking transition. SameEpoch is
// false when the event belongs to an older merge/source epoch.
type MergeTransitionKey = nibprotocol.MergeTransitionKey

// OutboxTable is the complete sender outbox transition table.
type OutboxTable = nibprotocol.OutboxTable

// MergeTable is the complete merge tracking transition table.
type MergeTable = nibprotocol.MergeTable

// Tables is a cloneable pair of complete protocol tables.
type Tables = nibprotocol.Tables

// NewStepContext creates an independently timed context for one outbound step.
func NewStepContext(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	return nibprotocol.NewStepContext(ctx, timeout)
}

// NextBackoff returns the deterministic delay for a zero-based retry attempt.
func NextBackoff(attempt int, initial, max time.Duration) time.Duration {
	return nibprotocol.NextBackoff(attempt, initial, max)
}

// DefaultTables returns a copy that callers may modify without changing the
// package's immutable production defaults.
func DefaultTables() Tables {
	return nibprotocol.DefaultTables()
}

// LookupOutboxTransition performs a direct lookup with no fallback state logic.
func LookupOutboxTransition(
	boundary HandoffBoundary,
	curState OutboxState,
	verdict AckVerdict,
) OutboxDirective {
	return nibprotocol.LookupOutboxTransition(boundary, curState, verdict)
}

// LookupMergeTransition performs a direct lookup with no runtime transition or
// epoch branches.
func LookupMergeTransition(
	curState MergeTrackState,
	event MergeEvent,
	sameEpoch bool,
) MergeTransition {
	return nibprotocol.LookupMergeTransition(curState, event, sameEpoch)
}

// ValidateAllTables validates the package's production defaults.
func ValidateAllTables() error {
	return nibprotocol.ValidateAllTables()
}

// ValidateTables validates a complete table set without mutating it.
func ValidateTables(tables Tables) error {
	return nibprotocol.ValidateTables(tables)
}
