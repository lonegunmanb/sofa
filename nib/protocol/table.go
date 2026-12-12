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
	table := make(OutboxTable, len(allHandoffBoundaries)*len(allOutboxStates)*len(allAckVerdicts))
	for _, rows := range []OutboxTable{
		outboxWorkerToActorRows(),
		outboxStandardRows(BoundaryNodeToRun),
		outboxStandardRows(BoundaryMergeToRun),
		outboxStandardRows(BoundaryRegistryToOwner),
		outboxStandardRows(BoundaryPublicationToMerge),
		outboxStandardRows(BoundaryPublicationToDownstream),
	} {
		for key, directive := range rows {
			table[key] = directive
		}
	}
	return table
}

func outboxWorkerToActorRows() OutboxTable {
	boundary := BoundaryWorkerToActor
	return OutboxTable{
		{boundary, OutboxIdle, AckAccepted}:       outboxSettled(false),
		{boundary, OutboxIdle, AckDuplicateNoOp}:  outboxSettled(false),
		{boundary, OutboxIdle, AckStaleOrDeleted}: outboxSettled(false),
		{boundary, OutboxIdle, AckRetryableError}: outboxRetry(OutboxIdle),

		{boundary, OutboxPendingAck, AckAccepted}:       outboxSettled(true),
		{boundary, OutboxPendingAck, AckDuplicateNoOp}:  outboxSettled(true),
		{boundary, OutboxPendingAck, AckStaleOrDeleted}: outboxSettled(true),
		{boundary, OutboxPendingAck, AckRetryableError}: outboxRetry(OutboxPendingAck),

		{boundary, OutboxSettled, AckAccepted}:       outboxSettled(false),
		{boundary, OutboxSettled, AckDuplicateNoOp}:  outboxSettled(false),
		{boundary, OutboxSettled, AckStaleOrDeleted}: outboxSettled(false),
		{boundary, OutboxSettled, AckRetryableError}: outboxRetry(OutboxSettled),
	}
}

func outboxStandardRows(boundary HandoffBoundary) OutboxTable {
	return OutboxTable{
		{boundary, OutboxIdle, AckAccepted}:       outboxSettled(false),
		{boundary, OutboxIdle, AckDuplicateNoOp}:  outboxSettled(false),
		{boundary, OutboxIdle, AckStaleOrDeleted}: outboxSettled(false),
		{boundary, OutboxIdle, AckRetryableError}: outboxRetry(OutboxIdle),

		{boundary, OutboxPendingAck, AckAccepted}:       outboxSettled(false),
		{boundary, OutboxPendingAck, AckDuplicateNoOp}:  outboxSettled(false),
		{boundary, OutboxPendingAck, AckStaleOrDeleted}: outboxSettled(false),
		{boundary, OutboxPendingAck, AckRetryableError}: outboxRetry(OutboxPendingAck),

		{boundary, OutboxSettled, AckAccepted}:       outboxSettled(false),
		{boundary, OutboxSettled, AckDuplicateNoOp}:  outboxSettled(false),
		{boundary, OutboxSettled, AckStaleOrDeleted}: outboxSettled(false),
		{boundary, OutboxSettled, AckRetryableError}: outboxRetry(OutboxSettled),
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
