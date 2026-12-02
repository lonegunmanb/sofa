package protocol

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidateAllTables(t *testing.T) {
	t.Parallel()

	require.NoError(t, ValidateAllTables())
	require.NoError(t, ValidateTables(DefaultTables()))

	t.Run("missing outbox coverage", func(t *testing.T) {
		t.Parallel()
		tables := DefaultTables()
		delete(tables.Outbox, OutboxTransitionKey{
			Boundary:     BoundaryWorkerToActor,
			CurrentState: OutboxPendingAck,
			Verdict:      AckAccepted,
		})

		err := ValidateTables(tables)
		require.ErrorContains(t, err, "outbox coverage")
	})

	t.Run("missing merge coverage", func(t *testing.T) {
		t.Parallel()
		tables := DefaultTables()
		delete(tables.Merge, MergeTransitionKey{
			CurrentState: MergeTrackMerged,
			Event:        MergeEvTicketCompleted,
			SameEpoch:    true,
		})

		err := ValidateTables(tables)
		require.ErrorContains(t, err, "merge coverage")
	})

	t.Run("retryable error cannot clear or release", func(t *testing.T) {
		t.Parallel()
		tables := DefaultTables()
		key := OutboxTransitionKey{
			Boundary:     BoundaryWorkerToActor,
			CurrentState: OutboxPendingAck,
			Verdict:      AckRetryableError,
		}
		tables.Outbox[key] = OutboxDirective{
			NextState:          OutboxPendingAck,
			ClearOutboxItem:    true,
			ReleaseWorkerLease: true,
			EnsureRetryTimer:   false,
		}

		err := ValidateTables(tables)
		require.ErrorContains(t, err, "retryable")
	})

	t.Run("stale verdict must clear outbox item", func(t *testing.T) {
		t.Parallel()
		tables := DefaultTables()
		key := OutboxTransitionKey{
			Boundary:     BoundaryNodeToRun,
			CurrentState: OutboxPendingAck,
			Verdict:      AckStaleOrDeleted,
		}
		tables.Outbox[key] = OutboxDirective{
			NextState:        OutboxPendingAck,
			ClearOutboxItem:  false,
			EnsureRetryTimer: true,
		}

		err := ValidateTables(tables)
		require.ErrorContains(t, err, "clear")
	})

	t.Run("duplicate rework cannot increment twice", func(t *testing.T) {
		t.Parallel()
		tables := DefaultTables()
		key := MergeTransitionKey{
			CurrentState: MergeTrackReworkAdvancing,
			Event:        MergeEvTicketReworkRequired,
			SameEpoch:    true,
		}
		transition := tables.Merge[key]
		transition.IncrementReworkCount = true
		tables.Merge[key] = transition

		err := ValidateTables(tables)
		require.ErrorContains(t, err, "rework")
	})

	t.Run("late response cannot roll terminal state back", func(t *testing.T) {
		t.Parallel()
		tables := DefaultTables()
		key := MergeTransitionKey{
			CurrentState: MergeTrackMerged,
			Event:        MergeEvTicketActive,
			SameEpoch:    true,
		}
		tables.Merge[key] = MergeTransition{
			NextState: MergeTrackUntracked,
			Verdict:   AckAccepted,
		}

		err := ValidateTables(tables)
		require.ErrorContains(t, err, "late")
	})

	t.Run("late response cannot authorize side effects", func(t *testing.T) {
		t.Parallel()
		tables := DefaultTables()
		key := MergeTransitionKey{
			CurrentState: MergeTrackFailed,
			Event:        MergeEvEnqueueRPCFailed,
			SameEpoch:    true,
		}
		tables.Merge[key] = MergeTransition{
			NextState:             MergeTrackFailed,
			Verdict:               AckDuplicateNoOp,
			ClearNodeErrorMessage: true,
		}

		err := ValidateTables(tables)
		require.ErrorContains(t, err, "late")
	})
}

func TestOutboxTransitionDirectives(t *testing.T) {
	t.Parallel()

	t.Run("accepted worker delivery settles and releases", func(t *testing.T) {
		t.Parallel()
		directive := LookupOutboxTransition(BoundaryWorkerToActor, OutboxPendingAck, AckAccepted)

		assert.Equal(t, OutboxSettled, directive.NextState)
		assert.True(t, directive.ClearOutboxItem)
		assert.True(t, directive.ReleaseWorkerLease)
		assert.False(t, directive.EnsureRetryTimer)
		assert.True(t, directive.UnregisterTimer)
	})

	t.Run("accepted node delivery never releases a worker lease", func(t *testing.T) {
		t.Parallel()
		directive := LookupOutboxTransition(BoundaryNodeToRun, OutboxPendingAck, AckAccepted)

		assert.Equal(t, OutboxSettled, directive.NextState)
		assert.True(t, directive.ClearOutboxItem)
		assert.False(t, directive.ReleaseWorkerLease)
		assert.False(t, directive.EnsureRetryTimer)
	})

	t.Run("retryable delivery retains queue and lease", func(t *testing.T) {
		t.Parallel()
		for _, boundary := range []HandoffBoundary{
			BoundaryWorkerToActor,
			BoundaryNodeToRun,
			BoundaryMergeToRun,
		} {
			directive := LookupOutboxTransition(boundary, OutboxPendingAck, AckRetryableError)

			assert.Equal(t, OutboxPendingAck, directive.NextState)
			assert.False(t, directive.ClearOutboxItem)
			assert.False(t, directive.ReleaseWorkerLease)
			assert.True(t, directive.EnsureRetryTimer)
			assert.False(t, directive.UnregisterTimer)
		}
	})

	t.Run("duplicate and stale verdicts settle without retrying", func(t *testing.T) {
		t.Parallel()
		for _, verdict := range []AckVerdict{AckDuplicateNoOp, AckStaleOrDeleted} {
			directive := LookupOutboxTransition(BoundaryMergeToRun, OutboxPendingAck, verdict)

			assert.Equal(t, OutboxSettled, directive.NextState)
			assert.True(t, directive.ClearOutboxItem)
			assert.False(t, directive.ReleaseWorkerLease)
			assert.False(t, directive.EnsureRetryTimer)
			assert.True(t, directive.UnregisterTimer)
		}
	})
}

func TestMergeProtocol_ReplayProductionContextCanceledScenario(t *testing.T) {
	t.Parallel()

	state := MergeTrackUntracked

	begin := LookupMergeTransition(state, MergeEvBeginEnqueue, true)
	require.Equal(t, MergeTrackEnqueuing, begin.NextState)
	require.Equal(t, AckAccepted, begin.Verdict)
	state = begin.NextState

	canceled := LookupMergeTransition(state, MergeEvEnqueueRPCFailed, true)
	require.Equal(t, MergeTrackUntracked, canceled.NextState)
	require.Equal(t, AckRetryableError, canceled.Verdict)
	state = canceled.NextState

	historical := LookupMergeTransition(state, MergeEvTicketCompleted, true)
	assert.Equal(t, MergeTrackMerged, historical.NextState)
	assert.Equal(t, AckAccepted, historical.Verdict)
	assert.True(t, historical.ClearNodeErrorMessage)
	assert.True(t, historical.AdvanceTargetTipSHA)
	assert.True(t, historical.WakeReconcileImmediate)
	assert.False(t, historical.IncrementReworkCount)
	assert.False(t, historical.FailMergeNodeAndRun)
}

func TestMergeProtocol_LateEnqueueResponseNeverOverwritesReworkOrMerged(t *testing.T) {
	t.Parallel()

	targets := []struct {
		name  string
		state MergeTrackState
	}{
		{
			name:  "rework",
			state: LookupMergeTransition(MergeTrackEnqueuing, MergeEvTicketReworkRequired, true).NextState,
		},
		{
			name:  "merged",
			state: LookupMergeTransition(MergeTrackEnqueuing, MergeEvTicketCompleted, true).NextState,
		},
	}
	lateEvents := []MergeEvent{MergeEvTicketActive, MergeEvEnqueueRPCFailed}

	for _, target := range targets {
		target := target
		t.Run(target.name, func(t *testing.T) {
			t.Parallel()
			for _, event := range lateEvents {
				event := event
				t.Run(string(event), func(t *testing.T) {
					t.Parallel()
					transition := LookupMergeTransition(target.state, event, true)

					assert.Equal(t, target.state, transition.NextState)
					assert.Equal(t, AckDuplicateNoOp, transition.Verdict)
					assertMergeTransitionHasNoSideEffects(t, transition)
				})
			}
		})
	}
}

func TestMergeProtocol_DuplicateReworkIncrementsCounterExactlyOnce(t *testing.T) {
	t.Parallel()

	state := MergeTrackEnqueuing
	first := LookupMergeTransition(state, MergeEvTicketReworkRequired, true)
	require.Equal(t, MergeTrackReworkAdvancing, first.NextState)
	require.True(t, first.IncrementReworkCount)
	require.Equal(t, AckAccepted, first.Verdict)
	require.True(t, first.RequestSourceAdvance)
	require.True(t, first.ClearNodeErrorMessage)
	state = first.NextState

	for delivery := 2; delivery <= 5; delivery++ {
		duplicate := LookupMergeTransition(state, MergeEvTicketReworkRequired, true)
		assert.Equal(t, MergeTrackReworkAdvancing, duplicate.NextState, "delivery %d must retain the state", delivery)
		assert.Equal(t, AckDuplicateNoOp, duplicate.Verdict, "delivery %d must receive a duplicate no-op verdict", delivery)
		assert.False(t, duplicate.IncrementReworkCount, "delivery %d must not increment the rework counter", delivery)
		assert.True(t, duplicate.RequestSourceAdvance, "delivery %d must remain able to repair the source advance", delivery)
		state = duplicate.NextState
	}
}

func TestStepContext_DecoupledFromCallerDeadline(t *testing.T) {
	t.Parallel()

	parent, cancelParent := context.WithTimeout(context.Background(), 5*time.Millisecond)
	defer cancelParent()

	const stepTimeout = 80 * time.Millisecond
	start := time.Now()
	stepCtx, cancelStep := NewStepContext(parent, stepTimeout)
	defer cancelStep()

	select {
	case <-parent.Done():
		require.ErrorIs(t, parent.Err(), context.DeadlineExceeded)
	case <-time.After(time.Second):
		t.Fatal("caller deadline did not expire")
	}

	select {
	case <-stepCtx.Done():
		t.Fatalf("step context expired with caller: %v", stepCtx.Err())
	default:
	}

	select {
	case <-stepCtx.Done():
		assert.ErrorIs(t, stepCtx.Err(), context.DeadlineExceeded)
		assert.GreaterOrEqual(t, time.Since(start), stepTimeout)
	case <-time.After(stepTimeout + time.Second):
		t.Fatal("step context did not honor its independent timeout")
	}
}

func TestNextBackoff(t *testing.T) {
	t.Parallel()

	assert.Equal(t, 500*time.Millisecond, NextBackoff(0, 500*time.Millisecond, 5*time.Second))
	assert.Equal(t, time.Second, NextBackoff(1, 500*time.Millisecond, 5*time.Second))
	assert.Equal(t, 2*time.Second, NextBackoff(2, 500*time.Millisecond, 5*time.Second))
	assert.Equal(t, 4*time.Second, NextBackoff(3, 500*time.Millisecond, 5*time.Second))
	assert.Equal(t, 5*time.Second, NextBackoff(4, 500*time.Millisecond, 5*time.Second))
	assert.Equal(t, 5*time.Second, NextBackoff(1000, 500*time.Millisecond, 5*time.Second))
	assert.Equal(t, 500*time.Millisecond, NextBackoff(-1, 500*time.Millisecond, 5*time.Second))
	assert.Equal(t, 2*time.Second, NextBackoff(0, 3*time.Second, 2*time.Second))
	assert.Zero(t, NextBackoff(1, 0, 5*time.Second))
	assert.Zero(t, NextBackoff(1, 500*time.Millisecond, 0))
}

func assertMergeTransitionHasNoSideEffects(t *testing.T, transition MergeTransition) {
	t.Helper()
	assert.False(t, transition.IncrementReworkCount)
	assert.False(t, transition.ClearNodeErrorMessage)
	assert.False(t, transition.RequestSourceAdvance)
	assert.False(t, transition.AllowSourceDispatch)
	assert.False(t, transition.AdvanceTargetTipSHA)
	assert.False(t, transition.FailMergeNodeAndRun)
	assert.False(t, transition.WakeReconcileImmediate)
}

func TestMergeProtocol_OlderEpochIsStaleAndSideEffectFree(t *testing.T) {
	t.Parallel()

	for _, state := range []MergeTrackState{
		MergeTrackUntracked,
		MergeTrackEnqueuing,
		MergeTrackEnqueued,
		MergeTrackReworkAdvancing,
		MergeTrackMerged,
		MergeTrackFailed,
	} {
		transition := LookupMergeTransition(state, MergeEvTicketCompleted, false)
		assert.Equal(t, state, transition.NextState)
		assert.Equal(t, AckStaleOrDeleted, transition.Verdict)
		assertMergeTransitionHasNoSideEffects(t, transition)
	}
}

func TestStepContext_DefaultsNonPositiveTimeout(t *testing.T) {
	t.Parallel()

	stepCtx, cancel := NewStepContext(context.Background(), 0)
	defer cancel()

	deadline, ok := stepCtx.Deadline()
	require.True(t, ok)
	remaining := time.Until(deadline)
	assert.Greater(t, remaining, 25*time.Second)
	assert.LessOrEqual(t, remaining, DefaultStepRPCTimeout)
}
