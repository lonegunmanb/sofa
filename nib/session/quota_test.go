package session

import (
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQuotaTrackerRejectsInvalidConfiguration(t *testing.T) {
	t.Parallel()

	_, err := NewQuotaTracker(map[string]int{" ": 1})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "empty tool name")

	_, err = NewQuotaTracker(map[string]int{"bash": -1})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "non-negative")

	tracker, err := NewQuotaTracker(map[string]int{"bash": 0})
	require.NoError(t, err)
	remaining, limited := tracker.Remaining("bash")
	assert.Equal(t, 0, remaining)
	assert.True(t, limited)
}

func TestQuotaTrackerReserveExhaustionSnapshotAndUnlimitedTools(t *testing.T) {
	t.Parallel()

	tracker, err := NewQuotaTracker(map[string]int{"bash": 2})
	require.NoError(t, err)

	require.NoError(t, tracker.Reserve("unconfigured"))
	_, limited := tracker.Remaining("unconfigured")
	assert.False(t, limited, "tools absent from the quota map must remain unlimited")

	require.NoError(t, tracker.Reserve("bash"))
	require.NoError(t, tracker.Reserve("bash"))
	err = tracker.Reserve("bash")
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrQuotaExhausted)

	snapshot := tracker.Snapshot()
	require.Equal(t, map[string]int{"bash": 0}, snapshot)
	snapshot["bash"] = 99
	remaining, _ := tracker.Remaining("bash")
	assert.Equal(t, 0, remaining, "Snapshot must return a defensive copy")
}

func TestQuotaTrackerRollbackClampsAtInitialLimit(t *testing.T) {
	t.Parallel()

	tracker, err := NewQuotaTracker(map[string]int{"bash": 2})
	require.NoError(t, err)
	require.NoError(t, tracker.Reserve("bash"))

	tracker.Rollback("bash")
	tracker.Rollback("bash")
	remaining, _ := tracker.Remaining("bash")
	assert.Equal(t, 2, remaining, "double rollback must clamp at the configured limit")

	tracker.Rollback("unconfigured")
	tracker.Rollback("bash")
	remaining, _ = tracker.Remaining("bash")
	assert.Equal(t, 2, remaining)

	var nilTracker *QuotaTracker
	require.NoError(t, nilTracker.Reserve("bash"))
	nilTracker.Rollback("bash")
	remaining, limited := nilTracker.Remaining("bash")
	assert.Zero(t, remaining)
	assert.False(t, limited)
	assert.Nil(t, nilTracker.Snapshot())
}

func TestQuotaTrackerConcurrentReserveAndRollback(t *testing.T) {
	t.Parallel()

	const limit = 16
	tracker, err := NewQuotaTracker(map[string]int{"bash": limit})
	require.NoError(t, err)

	start := make(chan struct{})
	results := make(chan error, 64)
	var reserveWG sync.WaitGroup
	for range 64 {
		reserveWG.Add(1)
		go func() {
			defer reserveWG.Done()
			<-start
			results <- tracker.Reserve("bash")
		}()
	}
	close(start)
	reserveWG.Wait()
	close(results)

	successes := 0
	for reserveErr := range results {
		if reserveErr == nil {
			successes++
			continue
		}
		assert.True(t, errors.Is(reserveErr, ErrQuotaExhausted), "unexpected error: %v", reserveErr)
	}
	assert.Equal(t, limit, successes, "concurrent reservations must never exceed the limit")

	var rollbackWG sync.WaitGroup
	for range 64 {
		rollbackWG.Add(1)
		go func() {
			defer rollbackWG.Done()
			tracker.Rollback("bash")
		}()
	}
	rollbackWG.Wait()
	remaining, _ := tracker.Remaining("bash")
	assert.Equal(t, limit, remaining, "concurrent rollbacks must converge at the limit")
}
