package run_test

import (
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newIssue211Operator(t *testing.T, opts run.OperatorOptions, sm *actorrt.MemStateManager) *run.OperatorActor {
	t.Helper()
	op := run.NewOperatorActor(opts)
	op.SetID(run.GlobalOperatorActorID)
	op.SetStateManager(sm)
	return op
}

func TestIssue211OperatorDivergeReservationIsAtomicUnderConcurrency(t *testing.T) {
	ctx := t.Context()
	op := newIssue211Operator(t, run.OperatorOptions{}, actorrt.NewMemStateManager())

	const workers = 16
	start := make(chan struct{})
	type outcome struct {
		resp *run.ReserveDivergeOperationResp
		err  error
	}
	outcomes := make(chan outcome, workers)
	for i := 0; i < workers; i++ {
		go func() {
			<-start
			resp, err := op.ReserveDivergeOperation(ctx, &run.ReserveDivergeOperationReq{
				OperationIdentity:  "key:race",
				RequestFingerprint: "fp-race",
				SourceRunID:        "run-1",
				NodeAddr:           "worker.impl",
				LeaseSeconds:       600,
			})
			outcomes <- outcome{resp: resp, err: err}
		}()
	}
	close(start)

	winners := 0
	targetIDs := make(map[string]struct{})
	for i := 0; i < workers; i++ {
		got := <-outcomes
		require.NoError(t, got.err)
		require.NotNil(t, got.resp)
		require.Empty(t, got.resp.ErrorCode)
		require.NotEmpty(t, got.resp.TargetRunID)
		targetIDs[got.resp.TargetRunID] = struct{}{}
		if got.resp.Reserved {
			winners++
			assert.NotEmpty(t, got.resp.OwnerToken)
		} else {
			assert.True(t, got.resp.InProgress, "every non-winner must observe the active reservation")
		}
	}
	assert.Equal(t, 1, winners, "exactly one concurrent reservation may win")
	assert.Len(t, targetIDs, 1, "all concurrent requests must share one deterministic target run id")
}

func TestIssue211OperatorDivergeDurableAcrossActorRestart(t *testing.T) {
	ctx := t.Context()
	sm := actorrt.NewMemStateManager()
	op := newIssue211Operator(t, run.OperatorOptions{}, sm)

	reserved, err := op.ReserveDivergeOperation(ctx, &run.ReserveDivergeOperationReq{
		OperationIdentity:  "key:restart",
		RequestFingerprint: "fp-restart",
		SourceRunID:        "run-1",
		NodeAddr:           "worker.impl",
		LeaseSeconds:       600,
	})
	require.NoError(t, err)
	require.True(t, reserved.Reserved)
	targetRunID := reserved.TargetRunID
	require.NotEmpty(t, targetRunID)

	result := &run.DivergeRunResponse{
		RunID:            targetRunID,
		ParentRunID:      "run-1",
		DivergedFromNode: "worker.impl",
		BaseMode:         run.DivergeBaseModeWorkHead,
		Namespace:        "default",
		Status:           run.RunStatusRunning,
	}
	completed, err := op.CompleteDivergeOperation(ctx, &run.CompleteDivergeOperationReq{
		OperationIdentity: "key:restart",
		OwnerToken:        reserved.OwnerToken,
		Result:            result,
	})
	require.NoError(t, err)
	require.True(t, completed.OK)
	assert.Contains(t, sm.Keys(), "diverge_operations_v1", "operation records must persist under a durable state key")

	// Simulate an actor/server restart against the same durable state store.
	restarted := newIssue211Operator(t, run.OperatorOptions{}, sm.SimulateDeactivate())

	got, err := restarted.GetDivergeOperation(ctx, &run.GetDivergeOperationReq{OperationIdentity: "key:restart"})
	require.NoError(t, err)
	require.True(t, got.Found)
	require.NotNil(t, got.Record)
	assert.Equal(t, run.DivergeOperationPhaseCommitted, got.Record.Phase)
	assert.Equal(t, targetRunID, got.Record.TargetRunID)
	require.NotNil(t, got.Record.Result)
	assert.Equal(t, *result, *got.Record.Result)

	replay, err := restarted.ReserveDivergeOperation(ctx, &run.ReserveDivergeOperationReq{
		OperationIdentity:  "key:restart",
		RequestFingerprint: "fp-restart",
		SourceRunID:        "run-1",
		NodeAddr:           "worker.impl",
		LeaseSeconds:       600,
	})
	require.NoError(t, err)
	require.True(t, replay.Replayed, "identical retry after restart must replay the committed operation")
	assert.Equal(t, targetRunID, replay.TargetRunID)
	assert.Empty(t, replay.OwnerToken, "a replayed operation must not start a new reservation")

	conflict, err := restarted.ReserveDivergeOperation(ctx, &run.ReserveDivergeOperationReq{
		OperationIdentity:  "key:restart",
		RequestFingerprint: "fp-different",
		SourceRunID:        "run-1",
		NodeAddr:           "worker.impl",
		LeaseSeconds:       600,
	})
	require.NoError(t, err)
	require.True(t, conflict.Conflict, "same identity with a different fingerprint must conflict")
	assert.Equal(t, run.ErrCodeIdempotencyConflict, conflict.ErrorCode)
	assert.Equal(t, targetRunID, conflict.TargetRunID)

	// Completion is idempotent after restart and preserves the originally stored result.
	again, err := restarted.CompleteDivergeOperation(ctx, &run.CompleteDivergeOperationReq{
		OperationIdentity: "key:restart",
		Result:            &run.DivergeRunResponse{RunID: targetRunID, Status: run.RunStatusSucceeded},
	})
	require.NoError(t, err)
	require.True(t, again.OK)
	require.NotNil(t, again.Record)
	require.NotNil(t, again.Record.Result)
	assert.Equal(t, *result, *again.Record.Result, "repeated completion must not overwrite the first stored result")
}

func TestIssue211OperatorDivergeLeaseTakeoverFailureAndTargetOwnership(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	op := newIssue211Operator(t, run.OperatorOptions{Clock: func() time.Time { return now }}, actorrt.NewMemStateManager())

	const identity = "key:lease"
	first, err := op.ReserveDivergeOperation(ctx, &run.ReserveDivergeOperationReq{
		OperationIdentity:  identity,
		RequestFingerprint: "fp-lease",
		TargetRunID:        "run-deterministic",
		LeaseSeconds:       5,
	})
	require.NoError(t, err)
	require.True(t, first.Reserved)
	assert.Equal(t, "run-deterministic", first.TargetRunID)
	require.NotEmpty(t, first.OwnerToken)

	now = now.Add(2 * time.Second)
	inProgress, err := op.ReserveDivergeOperation(ctx, &run.ReserveDivergeOperationReq{
		OperationIdentity:  identity,
		RequestFingerprint: "fp-lease",
		TargetRunID:        "run-deterministic",
		LeaseSeconds:       5,
	})
	require.NoError(t, err)
	assert.True(t, inProgress.InProgress, "an unexpired reservation must stay single-flight")
	assert.Empty(t, inProgress.OwnerToken)

	now = now.Add(4 * time.Second)
	takeover, err := op.ReserveDivergeOperation(ctx, &run.ReserveDivergeOperationReq{
		OperationIdentity:  identity,
		RequestFingerprint: "fp-lease",
		TargetRunID:        "run-deterministic",
		LeaseSeconds:       5,
	})
	require.NoError(t, err)
	require.True(t, takeover.Reserved, "an expired lease must be recoverable")
	assert.True(t, takeover.Takeover)
	assert.Equal(t, "run-deterministic", takeover.TargetRunID)
	assert.NotEqual(t, first.OwnerToken, takeover.OwnerToken)

	stale, err := op.CompleteDivergeOperation(ctx, &run.CompleteDivergeOperationReq{
		OperationIdentity: identity,
		OwnerToken:        first.OwnerToken,
		Result:            &run.DivergeRunResponse{RunID: "run-deterministic"},
	})
	require.NoError(t, err)
	assert.False(t, stale.OK, "a superseded owner must not complete the operation")
	assert.Equal(t, run.ErrCodeConflict, stale.ErrorCode)

	failed, err := op.FailDivergeOperation(ctx, &run.FailDivergeOperationReq{
		OperationIdentity: identity,
		OwnerToken:        takeover.OwnerToken,
		ErrorCode:         run.ErrCodeConfigConflict,
		ErrorMessage:      "missing required credential",
	})
	require.NoError(t, err)
	require.True(t, failed.OK)
	assert.Equal(t, run.DivergeOperationPhaseFailed, failed.Record.Phase)

	retry, err := op.ReserveDivergeOperation(ctx, &run.ReserveDivergeOperationReq{
		OperationIdentity:  identity,
		RequestFingerprint: "fp-lease",
		TargetRunID:        "run-deterministic",
		LeaseSeconds:       5,
	})
	require.NoError(t, err)
	require.True(t, retry.Reserved, "a failed operation must be re-claimable")
	assert.True(t, retry.Takeover)
	assert.Equal(t, "run-deterministic", retry.TargetRunID, "retry must reuse the same deterministic target run id")
	assert.NotEqual(t, takeover.OwnerToken, retry.OwnerToken)

	result := &run.DivergeRunResponse{
		RunID:            "run-deterministic",
		ParentRunID:      "run-1",
		DivergedFromNode: "worker.impl",
		BaseMode:         run.DivergeBaseModeWorkHead,
		Namespace:        "default",
		Status:           run.RunStatusRunning,
	}
	done, err := op.CompleteDivergeOperation(ctx, &run.CompleteDivergeOperationReq{
		OperationIdentity: identity,
		OwnerToken:        retry.OwnerToken,
		Result:            result,
	})
	require.NoError(t, err)
	require.True(t, done.OK)
	assert.Equal(t, run.DivergeOperationPhaseCommitted, done.Record.Phase)
	require.NotNil(t, done.Record.Result)
	assert.Equal(t, *result, *done.Record.Result)

	// A late failure notification must never downgrade a committed operation.
	lateFail, err := op.FailDivergeOperation(ctx, &run.FailDivergeOperationReq{
		OperationIdentity: identity,
		OwnerToken:        retry.OwnerToken,
		ErrorMessage:      "late failure",
	})
	require.NoError(t, err)
	require.True(t, lateFail.OK)
	assert.Equal(t, run.DivergeOperationPhaseCommitted, lateFail.Record.Phase)

	// Another identity may not hijack an already-owned deterministic target run id.
	other, err := op.ReserveDivergeOperation(ctx, &run.ReserveDivergeOperationReq{
		OperationIdentity:  "key:other",
		RequestFingerprint: "fp-other",
		TargetRunID:        "run-deterministic",
		LeaseSeconds:       5,
	})
	require.NoError(t, err)
	assert.True(t, other.Conflict)
	assert.Equal(t, run.ErrCodeIdempotencyConflict, other.ErrorCode)

	// A takeover may not silently change the target run id.
	rebind, err := op.ReserveDivergeOperation(ctx, &run.ReserveDivergeOperationReq{
		OperationIdentity:  "key:new-target",
		RequestFingerprint: "fp-new-target",
		TargetRunID:        "run-other",
		LeaseSeconds:       5,
	})
	require.NoError(t, err)
	require.True(t, rebind.Reserved)
	// Reusing the same identity with the same fingerprint but a different target id conflicts.
	_, err = op.FailDivergeOperation(ctx, &run.FailDivergeOperationReq{
		OperationIdentity: "key:new-target",
		OwnerToken:        rebind.OwnerToken,
	})
	require.NoError(t, err)
	changedTarget, err := op.ReserveDivergeOperation(ctx, &run.ReserveDivergeOperationReq{
		OperationIdentity:  "key:new-target",
		RequestFingerprint: "fp-new-target",
		TargetRunID:        "run-other-2",
		LeaseSeconds:       5,
	})
	require.NoError(t, err)
	assert.True(t, changedTarget.Conflict)
	assert.Equal(t, run.ErrCodeIdempotencyConflict, changedTarget.ErrorCode)

	invalid, err := op.ReserveDivergeOperation(ctx, &run.ReserveDivergeOperationReq{
		OperationIdentity:  "",
		RequestFingerprint: "fp",
	})
	require.NoError(t, err)
	assert.Equal(t, run.ErrCodeInvalidInput, invalid.ErrorCode)

	invalidFP, err := op.ReserveDivergeOperation(ctx, &run.ReserveDivergeOperationReq{
		OperationIdentity:  "key:empty-fp",
		RequestFingerprint: "",
	})
	require.NoError(t, err)
	assert.Equal(t, run.ErrCodeInvalidInput, invalidFP.ErrorCode)
}

func TestIssue211OperatorDivergeConcurrentCompletionAndFailAreSerialized(t *testing.T) {
	ctx := t.Context()
	op := newIssue211Operator(t, run.OperatorOptions{}, actorrt.NewMemStateManager())

	reserved, err := op.ReserveDivergeOperation(ctx, &run.ReserveDivergeOperationReq{
		OperationIdentity:  "key:terminal-race",
		RequestFingerprint: "fp-terminal",
		LeaseSeconds:       600,
	})
	require.NoError(t, err)
	require.True(t, reserved.Reserved)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = op.CompleteDivergeOperation(ctx, &run.CompleteDivergeOperationReq{
			OperationIdentity: "key:terminal-race",
			OwnerToken:        reserved.OwnerToken,
			Result:            &run.DivergeRunResponse{RunID: reserved.TargetRunID, Status: run.RunStatusRunning},
		})
	}()
	go func() {
		defer wg.Done()
		_, _ = op.FailDivergeOperation(ctx, &run.FailDivergeOperationReq{
			OperationIdentity: "key:terminal-race",
			OwnerToken:        reserved.OwnerToken,
			ErrorMessage:      "concurrent failure",
		})
	}()
	wg.Wait()

	got, err := op.GetDivergeOperation(ctx, &run.GetDivergeOperationReq{OperationIdentity: "key:terminal-race"})
	require.NoError(t, err)
	require.True(t, got.Found)
	require.NotNil(t, got.Record)
	assert.Contains(t, []string{run.DivergeOperationPhaseCommitted, run.DivergeOperationPhaseFailed}, got.Record.Phase,
		"concurrent terminal transitions must resolve to one consistent durable phase")
	if got.Record.Phase == run.DivergeOperationPhaseCommitted {
		require.NotNil(t, got.Record.Result, "a committed operation must retain its exact result")
		assert.Equal(t, reserved.TargetRunID, got.Record.Result.RunID)
	}
}
