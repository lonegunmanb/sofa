package protocol

import "fmt"

// ValidateAllTables validates the package's production defaults.
func ValidateAllTables() error {
	return ValidateTables(DefaultTables())
}

// ValidateTables validates a complete table set without mutating it. It is
// exported so tests and reviewers can inject deliberately damaged copies.
func ValidateTables(tables Tables) error {
	if err := validateOutboxTables(tables.Outbox); err != nil {
		return err
	}
	if err := validateMergeTables(tables.Merge); err != nil {
		return err
	}
	return nil
}

func validateOutboxTables(tables OutboxTable) error {
	if tables == nil {
		return fmt.Errorf("outbox coverage: table is nil")
	}

	for _, boundary := range allHandoffBoundaries {
		for _, state := range allOutboxStates {
			for _, verdict := range allAckVerdicts {
				if err := validateOutboxTransition(tables, boundary, state, verdict); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func validateOutboxTransition(
	tables OutboxTable,
	boundary HandoffBoundary,
	state OutboxState,
	verdict AckVerdict,
) error {
	key := OutboxTransitionKey{
		Boundary:     boundary,
		CurrentState: state,
		Verdict:      verdict,
	}
	directive, ok := tables[key]
	if !ok {
		return fmt.Errorf(
			"outbox coverage: missing %s/%s/%s",
			boundary,
			state,
			verdict,
		)
	}
	if !validOutboxState(directive.NextState) {
		return fmt.Errorf(
			"outbox coverage: %s/%s/%s has invalid next state %q",
			boundary,
			state,
			verdict,
			directive.NextState,
		)
	}
	return validateOutboxVerdictDirective(boundary, state, verdict, directive)
}

func validateOutboxVerdictDirective(
	boundary HandoffBoundary,
	state OutboxState,
	verdict AckVerdict,
	directive OutboxDirective,
) error {
	if verdict == AckRetryableError {
		if directive.ClearOutboxItem ||
			directive.ReleaseWorkerLease ||
			!directive.EnsureRetryTimer {
			return fmt.Errorf(
				"retryable outbox transition %s/%s clears, releases, or disables retry",
				boundary,
				state,
			)
		}
	}
	if verdict == AckDuplicateNoOp || verdict == AckStaleOrDeleted {
		if !directive.ClearOutboxItem {
			return fmt.Errorf(
				"outbox transition %s/%s/%s must clear the outbox item",
				boundary,
				state,
				verdict,
			)
		}
	}
	if boundary != BoundaryWorkerToActor && directive.ReleaseWorkerLease {
		return fmt.Errorf(
			"outbox transition %s/%s/%s releases a worker lease outside the worker boundary",
			boundary,
			state,
			verdict,
		)
	}
	return nil
}

func validateMergeTables(tables MergeTable) error {
	if tables == nil {
		return fmt.Errorf("merge coverage: table is nil")
	}

	for _, state := range allMergeTrackStates {
		for _, event := range allMergeEvents {
			for _, sameEpoch := range [...]bool{true, false} {
				key := MergeTransitionKey{
					CurrentState: state,
					Event:        event,
					SameEpoch:    sameEpoch,
				}
				transition, ok := tables[key]
				if !ok {
					return fmt.Errorf(
						"merge coverage: missing %s/%s/same_epoch=%t",
						state,
						event,
						sameEpoch,
					)
				}
				if !validMergeTrackState(transition.NextState) {
					return fmt.Errorf(
						"merge coverage: %s/%s/same_epoch=%t has invalid next state %q",
						state,
						event,
						sameEpoch,
						transition.NextState,
					)
				}
				if !validAckVerdict(transition.Verdict) {
					return fmt.Errorf(
						"merge coverage: %s/%s/same_epoch=%t has invalid verdict %q",
						state,
						event,
						sameEpoch,
						transition.Verdict,
					)
				}
				if !sameEpoch &&
					(transition.NextState != state ||
						transition.Verdict != AckStaleOrDeleted ||
						mergeTransitionHasSideEffects(transition)) {
					return fmt.Errorf(
						"merge coverage: older epoch %s/%s must retain state with no side effects",
						state,
						event,
					)
				}
			}
		}
	}

	if err := validateSingleEpochReworkIncrement(tables); err != nil {
		return err
	}
	return validateLateResponseImmunity(tables)
}

func validateSingleEpochReworkIncrement(tables MergeTable) error {
	type searchNode struct {
		state      MergeTrackState
		increments int
	}

	queue := []searchNode{{state: MergeTrackUntracked}}
	seen := map[searchNode]struct{}{queue[0]: {}}

	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]

		for _, event := range allMergeEvents {
			// This edge starts the next source epoch, so it is outside the
			// same-epoch cardinality proof.
			if event == MergeEvSourceEpochAdvanced {
				continue
			}
			transition := tables[MergeTransitionKey{
				CurrentState: current.state,
				Event:        event,
				SameEpoch:    true,
			}]
			increments := current.increments
			if transition.IncrementReworkCount {
				increments++
			}
			if increments > 1 {
				return fmt.Errorf(
					"rework invariant: reachable same-epoch path increments the rework count more than once at %s/%s",
					current.state,
					event,
				)
			}
			next := searchNode{
				state:      transition.NextState,
				increments: increments,
			}
			if _, ok := seen[next]; ok {
				continue
			}
			seen[next] = struct{}{}
			queue = append(queue, next)
		}
	}
	return nil
}

func validateLateResponseImmunity(tables MergeTable) error {
	protectedStates := [...]MergeTrackState{
		MergeTrackReworkAdvancing,
		MergeTrackMerged,
		MergeTrackFailed,
	}
	lateEvents := [...]MergeEvent{
		MergeEvEnqueueRPCFailed,
		MergeEvTicketActive,
	}

	for _, state := range protectedStates {
		for _, event := range lateEvents {
			transition := tables[MergeTransitionKey{
				CurrentState: state,
				Event:        event,
				SameEpoch:    true,
			}]
			if transition.NextState != state || mergeTransitionHasSideEffects(transition) {
				return fmt.Errorf(
					"late response invariant: %s/%s rolls back or authorizes side effects",
					state,
					event,
				)
			}
		}
	}
	return nil
}

func mergeTransitionHasSideEffects(transition MergeTransition) bool {
	return transition.IncrementReworkCount ||
		transition.ClearNodeErrorMessage ||
		transition.RequestSourceAdvance ||
		transition.AllowSourceDispatch ||
		transition.AdvanceTargetTipSHA ||
		transition.FailMergeNodeAndRun ||
		transition.WakeReconcileImmediate
}

func validOutboxState(state OutboxState) bool {
	for _, candidate := range allOutboxStates {
		if state == candidate {
			return true
		}
	}
	return false
}

func validAckVerdict(verdict AckVerdict) bool {
	for _, candidate := range allAckVerdicts {
		if verdict == candidate {
			return true
		}
	}
	return false
}

func validMergeTrackState(state MergeTrackState) bool {
	for _, candidate := range allMergeTrackStates {
		if state == candidate {
			return true
		}
	}
	return false
}
