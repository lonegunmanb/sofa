package protocol

// OutboxTransitionKey identifies one sender outbox transition.
type OutboxTransitionKey struct {
	Boundary     HandoffBoundary
	CurrentState OutboxState
	Verdict      AckVerdict
}

// MergeTransitionKey identifies one merge tracking transition. SameEpoch is
// false when the event belongs to an older merge/source epoch.
type MergeTransitionKey struct {
	CurrentState MergeTrackState
	Event        MergeEvent
	SameEpoch    bool
}

// OutboxTable is the complete sender outbox transition table.
type OutboxTable map[OutboxTransitionKey]OutboxDirective

// MergeTable is the complete merge tracking transition table.
type MergeTable map[MergeTransitionKey]MergeTransition

// Tables is a cloneable pair of complete protocol tables.
type Tables struct {
	Outbox OutboxTable
	Merge  MergeTable
}

var (
	allHandoffBoundaries = [...]HandoffBoundary{
		BoundaryWorkerToActor,
		BoundaryNodeToRun,
		BoundaryMergeToRun,
		BoundaryRegistryToOwner,
		BoundaryPublicationToMerge,
		BoundaryPublicationToDownstream,
	}
	allAckVerdicts = [...]AckVerdict{
		AckAccepted,
		AckDuplicateNoOp,
		AckStaleOrDeleted,
		AckRetryableError,
	}
	allOutboxStates = [...]OutboxState{
		OutboxIdle,
		OutboxPendingAck,
		OutboxSettled,
	}
	allMergeTrackStates = [...]MergeTrackState{
		MergeTrackUntracked,
		MergeTrackEnqueuing,
		MergeTrackEnqueued,
		MergeTrackReworkAdvancing,
		MergeTrackMerged,
		MergeTrackFailed,
	}
	allMergeEvents = [...]MergeEvent{
		MergeEvBeginEnqueue,
		MergeEvEnqueueRPCFailed,
		MergeEvTicketActive,
		MergeEvTicketCompleted,
		MergeEvTicketReworkRequired,
		MergeEvTicketFailed,
		MergeEvTicketCancelled,
		MergeEvSourceEpochAdvanced,
	}

	defaultTables = Tables{
		Outbox: buildOutboxTable(),
		Merge:  buildMergeTable(),
	}
)

// DefaultTables returns a copy that callers may modify without changing the
// package's immutable production defaults.
func DefaultTables() Tables {
	outbox := make(OutboxTable, len(defaultTables.Outbox))
	for key, directive := range defaultTables.Outbox {
		outbox[key] = directive
	}
	merge := make(MergeTable, len(defaultTables.Merge))
	for key, transition := range defaultTables.Merge {
		merge[key] = transition
	}
	return Tables{Outbox: outbox, Merge: merge}
}

// LookupOutboxTransition performs a direct lookup with no fallback state logic.
func LookupOutboxTransition(
	boundary HandoffBoundary,
	curState OutboxState,
	verdict AckVerdict,
) OutboxDirective {
	return defaultTables.Outbox[OutboxTransitionKey{
		Boundary:     boundary,
		CurrentState: curState,
		Verdict:      verdict,
	}]
}

// LookupMergeTransition performs a direct lookup with no runtime transition or
// epoch branches.
func LookupMergeTransition(
	curState MergeTrackState,
	event MergeEvent,
	sameEpoch bool,
) MergeTransition {
	return defaultTables.Merge[MergeTransitionKey{
		CurrentState: curState,
		Event:        event,
		SameEpoch:    sameEpoch,
	}]
}

func buildOutboxTable() OutboxTable {
	return OutboxTable{
		{BoundaryWorkerToActor, OutboxIdle, AckAccepted}:       outboxSettled(false),
		{BoundaryWorkerToActor, OutboxIdle, AckDuplicateNoOp}:  outboxSettled(false),
		{BoundaryWorkerToActor, OutboxIdle, AckStaleOrDeleted}: outboxSettled(false),
		{BoundaryWorkerToActor, OutboxIdle, AckRetryableError}: outboxRetry(OutboxIdle),

		{BoundaryWorkerToActor, OutboxPendingAck, AckAccepted}:       outboxSettled(true),
		{BoundaryWorkerToActor, OutboxPendingAck, AckDuplicateNoOp}:  outboxSettled(true),
		{BoundaryWorkerToActor, OutboxPendingAck, AckStaleOrDeleted}: outboxSettled(true),
		{BoundaryWorkerToActor, OutboxPendingAck, AckRetryableError}: outboxRetry(OutboxPendingAck),

		{BoundaryWorkerToActor, OutboxSettled, AckAccepted}:       outboxSettled(false),
		{BoundaryWorkerToActor, OutboxSettled, AckDuplicateNoOp}:  outboxSettled(false),
		{BoundaryWorkerToActor, OutboxSettled, AckStaleOrDeleted}: outboxSettled(false),
		{BoundaryWorkerToActor, OutboxSettled, AckRetryableError}: outboxRetry(OutboxSettled),

		{BoundaryNodeToRun, OutboxIdle, AckAccepted}:       outboxSettled(false),
		{BoundaryNodeToRun, OutboxIdle, AckDuplicateNoOp}:  outboxSettled(false),
		{BoundaryNodeToRun, OutboxIdle, AckStaleOrDeleted}: outboxSettled(false),
		{BoundaryNodeToRun, OutboxIdle, AckRetryableError}: outboxRetry(OutboxIdle),

		{BoundaryNodeToRun, OutboxPendingAck, AckAccepted}:       outboxSettled(false),
		{BoundaryNodeToRun, OutboxPendingAck, AckDuplicateNoOp}:  outboxSettled(false),
		{BoundaryNodeToRun, OutboxPendingAck, AckStaleOrDeleted}: outboxSettled(false),
		{BoundaryNodeToRun, OutboxPendingAck, AckRetryableError}: outboxRetry(OutboxPendingAck),

		{BoundaryNodeToRun, OutboxSettled, AckAccepted}:       outboxSettled(false),
		{BoundaryNodeToRun, OutboxSettled, AckDuplicateNoOp}:  outboxSettled(false),
		{BoundaryNodeToRun, OutboxSettled, AckStaleOrDeleted}: outboxSettled(false),
		{BoundaryNodeToRun, OutboxSettled, AckRetryableError}: outboxRetry(OutboxSettled),

		{BoundaryMergeToRun, OutboxIdle, AckAccepted}:       outboxSettled(false),
		{BoundaryMergeToRun, OutboxIdle, AckDuplicateNoOp}:  outboxSettled(false),
		{BoundaryMergeToRun, OutboxIdle, AckStaleOrDeleted}: outboxSettled(false),
		{BoundaryMergeToRun, OutboxIdle, AckRetryableError}: outboxRetry(OutboxIdle),

		{BoundaryMergeToRun, OutboxPendingAck, AckAccepted}:       outboxSettled(false),
		{BoundaryMergeToRun, OutboxPendingAck, AckDuplicateNoOp}:  outboxSettled(false),
		{BoundaryMergeToRun, OutboxPendingAck, AckStaleOrDeleted}: outboxSettled(false),
		{BoundaryMergeToRun, OutboxPendingAck, AckRetryableError}: outboxRetry(OutboxPendingAck),

		{BoundaryMergeToRun, OutboxSettled, AckAccepted}:       outboxSettled(false),
		{BoundaryMergeToRun, OutboxSettled, AckDuplicateNoOp}:  outboxSettled(false),
		{BoundaryMergeToRun, OutboxSettled, AckStaleOrDeleted}: outboxSettled(false),
		{BoundaryMergeToRun, OutboxSettled, AckRetryableError}: outboxRetry(OutboxSettled),

		{BoundaryRegistryToOwner, OutboxIdle, AckAccepted}:       outboxSettled(false),
		{BoundaryRegistryToOwner, OutboxIdle, AckDuplicateNoOp}:  outboxSettled(false),
		{BoundaryRegistryToOwner, OutboxIdle, AckStaleOrDeleted}: outboxSettled(false),
		{BoundaryRegistryToOwner, OutboxIdle, AckRetryableError}: outboxRetry(OutboxIdle),

		{BoundaryRegistryToOwner, OutboxPendingAck, AckAccepted}:       outboxSettled(false),
		{BoundaryRegistryToOwner, OutboxPendingAck, AckDuplicateNoOp}:  outboxSettled(false),
		{BoundaryRegistryToOwner, OutboxPendingAck, AckStaleOrDeleted}: outboxSettled(false),
		{BoundaryRegistryToOwner, OutboxPendingAck, AckRetryableError}: outboxRetry(OutboxPendingAck),

		{BoundaryRegistryToOwner, OutboxSettled, AckAccepted}:       outboxSettled(false),
		{BoundaryRegistryToOwner, OutboxSettled, AckDuplicateNoOp}:  outboxSettled(false),
		{BoundaryRegistryToOwner, OutboxSettled, AckStaleOrDeleted}: outboxSettled(false),
		{BoundaryRegistryToOwner, OutboxSettled, AckRetryableError}: outboxRetry(OutboxSettled),

		{BoundaryPublicationToMerge, OutboxIdle, AckAccepted}:       outboxSettled(false),
		{BoundaryPublicationToMerge, OutboxIdle, AckDuplicateNoOp}:  outboxSettled(false),
		{BoundaryPublicationToMerge, OutboxIdle, AckStaleOrDeleted}: outboxSettled(false),
		{BoundaryPublicationToMerge, OutboxIdle, AckRetryableError}: outboxRetry(OutboxIdle),

		{BoundaryPublicationToMerge, OutboxPendingAck, AckAccepted}:       outboxSettled(false),
		{BoundaryPublicationToMerge, OutboxPendingAck, AckDuplicateNoOp}:  outboxSettled(false),
		{BoundaryPublicationToMerge, OutboxPendingAck, AckStaleOrDeleted}: outboxSettled(false),
		{BoundaryPublicationToMerge, OutboxPendingAck, AckRetryableError}: outboxRetry(OutboxPendingAck),

		{BoundaryPublicationToMerge, OutboxSettled, AckAccepted}:       outboxSettled(false),
		{BoundaryPublicationToMerge, OutboxSettled, AckDuplicateNoOp}:  outboxSettled(false),
		{BoundaryPublicationToMerge, OutboxSettled, AckStaleOrDeleted}: outboxSettled(false),
		{BoundaryPublicationToMerge, OutboxSettled, AckRetryableError}: outboxRetry(OutboxSettled),

		{BoundaryPublicationToDownstream, OutboxIdle, AckAccepted}:       outboxSettled(false),
		{BoundaryPublicationToDownstream, OutboxIdle, AckDuplicateNoOp}:  outboxSettled(false),
		{BoundaryPublicationToDownstream, OutboxIdle, AckStaleOrDeleted}: outboxSettled(false),
		{BoundaryPublicationToDownstream, OutboxIdle, AckRetryableError}: outboxRetry(OutboxIdle),

		{BoundaryPublicationToDownstream, OutboxPendingAck, AckAccepted}:       outboxSettled(false),
		{BoundaryPublicationToDownstream, OutboxPendingAck, AckDuplicateNoOp}:  outboxSettled(false),
		{BoundaryPublicationToDownstream, OutboxPendingAck, AckStaleOrDeleted}: outboxSettled(false),
		{BoundaryPublicationToDownstream, OutboxPendingAck, AckRetryableError}: outboxRetry(OutboxPendingAck),

		{BoundaryPublicationToDownstream, OutboxSettled, AckAccepted}:       outboxSettled(false),
		{BoundaryPublicationToDownstream, OutboxSettled, AckDuplicateNoOp}:  outboxSettled(false),
		{BoundaryPublicationToDownstream, OutboxSettled, AckStaleOrDeleted}: outboxSettled(false),
		{BoundaryPublicationToDownstream, OutboxSettled, AckRetryableError}: outboxRetry(OutboxSettled),
	}
}

func buildMergeTable() MergeTable {
	table := MergeTable{
		{MergeTrackUntracked, MergeEvBeginEnqueue, true}:         mergeAccepted(MergeTrackEnqueuing),
		{MergeTrackUntracked, MergeEvEnqueueRPCFailed, true}:     mergeRetryable(MergeTrackUntracked),
		{MergeTrackUntracked, MergeEvTicketActive, true}:         mergeAccepted(MergeTrackEnqueued),
		{MergeTrackUntracked, MergeEvTicketCompleted, true}:      mergeCompleted(),
		{MergeTrackUntracked, MergeEvTicketReworkRequired, true}: mergeReworkFirst(),
		{MergeTrackUntracked, MergeEvTicketFailed, true}:         mergeFailed(),
		{MergeTrackUntracked, MergeEvTicketCancelled, true}:      mergeDuplicate(MergeTrackUntracked),
		{MergeTrackUntracked, MergeEvSourceEpochAdvanced, true}:  mergeDuplicate(MergeTrackUntracked),

		{MergeTrackEnqueuing, MergeEvBeginEnqueue, true}:         mergeDuplicate(MergeTrackEnqueuing),
		{MergeTrackEnqueuing, MergeEvEnqueueRPCFailed, true}:     mergeRetryable(MergeTrackUntracked),
		{MergeTrackEnqueuing, MergeEvTicketActive, true}:         mergeAccepted(MergeTrackEnqueued),
		{MergeTrackEnqueuing, MergeEvTicketCompleted, true}:      mergeCompleted(),
		{MergeTrackEnqueuing, MergeEvTicketReworkRequired, true}: mergeReworkFirst(),
		{MergeTrackEnqueuing, MergeEvTicketFailed, true}:         mergeFailed(),
		{MergeTrackEnqueuing, MergeEvTicketCancelled, true}:      mergeCancelled(),
		{MergeTrackEnqueuing, MergeEvSourceEpochAdvanced, true}:  mergeDuplicate(MergeTrackEnqueuing),

		{MergeTrackEnqueued, MergeEvBeginEnqueue, true}:         mergeDuplicate(MergeTrackEnqueued),
		{MergeTrackEnqueued, MergeEvEnqueueRPCFailed, true}:     mergeDuplicate(MergeTrackEnqueued),
		{MergeTrackEnqueued, MergeEvTicketActive, true}:         mergeDuplicate(MergeTrackEnqueued),
		{MergeTrackEnqueued, MergeEvTicketCompleted, true}:      mergeCompleted(),
		{MergeTrackEnqueued, MergeEvTicketReworkRequired, true}: mergeReworkFirst(),
		{MergeTrackEnqueued, MergeEvTicketFailed, true}:         mergeFailed(),
		{MergeTrackEnqueued, MergeEvTicketCancelled, true}:      mergeCancelled(),
		{MergeTrackEnqueued, MergeEvSourceEpochAdvanced, true}:  mergeDuplicate(MergeTrackEnqueued),

		{MergeTrackReworkAdvancing, MergeEvBeginEnqueue, true}:         mergeDuplicate(MergeTrackReworkAdvancing),
		{MergeTrackReworkAdvancing, MergeEvEnqueueRPCFailed, true}:     mergeDuplicate(MergeTrackReworkAdvancing),
		{MergeTrackReworkAdvancing, MergeEvTicketActive, true}:         mergeDuplicate(MergeTrackReworkAdvancing),
		{MergeTrackReworkAdvancing, MergeEvTicketCompleted, true}:      mergeDuplicate(MergeTrackReworkAdvancing),
		{MergeTrackReworkAdvancing, MergeEvTicketReworkRequired, true}: mergeReworkDuplicate(),
		{MergeTrackReworkAdvancing, MergeEvTicketFailed, true}:         mergeFailed(),
		{MergeTrackReworkAdvancing, MergeEvTicketCancelled, true}:      mergeDuplicate(MergeTrackReworkAdvancing),
		{MergeTrackReworkAdvancing, MergeEvSourceEpochAdvanced, true}:  mergeSourceAdvanced(),

		{MergeTrackMerged, MergeEvBeginEnqueue, true}:         mergeDuplicate(MergeTrackMerged),
		{MergeTrackMerged, MergeEvEnqueueRPCFailed, true}:     mergeDuplicate(MergeTrackMerged),
		{MergeTrackMerged, MergeEvTicketActive, true}:         mergeDuplicate(MergeTrackMerged),
		{MergeTrackMerged, MergeEvTicketCompleted, true}:      mergeDuplicate(MergeTrackMerged),
		{MergeTrackMerged, MergeEvTicketReworkRequired, true}: mergeDuplicate(MergeTrackMerged),
		{MergeTrackMerged, MergeEvTicketFailed, true}:         mergeDuplicate(MergeTrackMerged),
		{MergeTrackMerged, MergeEvTicketCancelled, true}:      mergeDuplicate(MergeTrackMerged),
		{MergeTrackMerged, MergeEvSourceEpochAdvanced, true}:  mergeDuplicate(MergeTrackMerged),

		{MergeTrackFailed, MergeEvBeginEnqueue, true}:         mergeDuplicate(MergeTrackFailed),
		{MergeTrackFailed, MergeEvEnqueueRPCFailed, true}:     mergeDuplicate(MergeTrackFailed),
		{MergeTrackFailed, MergeEvTicketActive, true}:         mergeDuplicate(MergeTrackFailed),
		{MergeTrackFailed, MergeEvTicketCompleted, true}:      mergeDuplicate(MergeTrackFailed),
		{MergeTrackFailed, MergeEvTicketReworkRequired, true}: mergeDuplicate(MergeTrackFailed),
		{MergeTrackFailed, MergeEvTicketFailed, true}:         mergeDuplicate(MergeTrackFailed),
		{MergeTrackFailed, MergeEvTicketCancelled, true}:      mergeDuplicate(MergeTrackFailed),
		{MergeTrackFailed, MergeEvSourceEpochAdvanced, true}:  mergeDuplicate(MergeTrackFailed),
	}

	for _, state := range allMergeTrackStates {
		for _, event := range allMergeEvents {
			table[MergeTransitionKey{state, event, false}] = MergeTransition{
				NextState: state,
				Verdict:   AckStaleOrDeleted,
			}
		}
	}
	return table
}

func outboxSettled(releaseWorkerLease bool) OutboxDirective {
	return OutboxDirective{
		NextState:          OutboxSettled,
		ClearOutboxItem:    true,
		ReleaseWorkerLease: releaseWorkerLease,
		UnregisterTimer:    true,
	}
}

func outboxRetry(state OutboxState) OutboxDirective {
	return OutboxDirective{
		NextState:        state,
		EnsureRetryTimer: true,
	}
}

func mergeAccepted(next MergeTrackState) MergeTransition {
	return MergeTransition{NextState: next, Verdict: AckAccepted}
}

func mergeDuplicate(state MergeTrackState) MergeTransition {
	return MergeTransition{NextState: state, Verdict: AckDuplicateNoOp}
}

func mergeRetryable(state MergeTrackState) MergeTransition {
	return MergeTransition{NextState: state, Verdict: AckRetryableError}
}

func mergeCompleted() MergeTransition {
	return MergeTransition{
		NextState:              MergeTrackMerged,
		Verdict:                AckAccepted,
		ClearNodeErrorMessage:  true,
		AdvanceTargetTipSHA:    true,
		WakeReconcileImmediate: true,
	}
}

func mergeReworkFirst() MergeTransition {
	return MergeTransition{
		NextState:             MergeTrackReworkAdvancing,
		Verdict:               AckAccepted,
		IncrementReworkCount:  true,
		ClearNodeErrorMessage: true,
		RequestSourceAdvance:  true,
	}
}

func mergeReworkDuplicate() MergeTransition {
	return MergeTransition{
		NextState:            MergeTrackReworkAdvancing,
		Verdict:              AckDuplicateNoOp,
		RequestSourceAdvance: true,
	}
}

func mergeFailed() MergeTransition {
	return MergeTransition{
		NextState:           MergeTrackFailed,
		Verdict:             AckAccepted,
		FailMergeNodeAndRun: true,
	}
}

func mergeCancelled() MergeTransition {
	return MergeTransition{
		NextState:             MergeTrackUntracked,
		Verdict:               AckAccepted,
		ClearNodeErrorMessage: true,
	}
}

func mergeSourceAdvanced() MergeTransition {
	return MergeTransition{
		NextState:              MergeTrackUntracked,
		Verdict:                AckAccepted,
		ClearNodeErrorMessage:  true,
		AllowSourceDispatch:    true,
		WakeReconcileImmediate: true,
	}
}
