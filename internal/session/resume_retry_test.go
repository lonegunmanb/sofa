package session_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/provider"
	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stallResumeSession stalls its first turn until the watchdog aborts it, then exposes a
// configurable Resume behaviour so resumeWithRetry can be exercised without a real plugin.
type stallResumeSession struct {
	aborted chan struct{}

	mu          sync.Mutex
	turnCount   int
	resumeErrs  []error
	resumeCalls int
}

func newStallResumeSession(resumeErrs ...error) *stallResumeSession {
	return &stallResumeSession{aborted: make(chan struct{}, 8), resumeErrs: resumeErrs}
}

func (s *stallResumeSession) ID() string { return "stall-resume" }

func (s *stallResumeSession) RunTurn(ctx context.Context, _ string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
	s.mu.Lock()
	s.turnCount++
	turn := s.turnCount
	s.mu.Unlock()

	if turn == 1 {
		select {
		case <-s.aborted:
		case <-ctx.Done():
		}
		return runtime.TurnSummary{}, errors.New("aborted due to stall")
	}
	return runtime.TurnSummary{TurnID: "turn-2", FinalContent: "recovered"}, nil
}

func (s *stallResumeSession) Abort(context.Context) error {
	select {
	case s.aborted <- struct{}{}:
	default:
	}
	return nil
}

func (s *stallResumeSession) Resume(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resumeCalls++
	if len(s.resumeErrs) > 0 {
		err := s.resumeErrs[0]
		s.resumeErrs = s.resumeErrs[1:]
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *stallResumeSession) Flush(context.Context) error { return nil }

func (s *stallResumeSession) ReadMCPResource(context.Context, string, string) ([]runtime.MCPResourceContent, error) {
	return nil, nil
}

func (s *stallResumeSession) Close(context.Context) error { return nil }

func (s *stallResumeSession) ResumeCalls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.resumeCalls
}

func runStalledTurn(t *testing.T, retries int, sess *stallResumeSession) (runtime.TurnSummary, []time.Duration, error) {
	t.Helper()

	exec, err := session.NewRetryExecutor(provider.RetryPolicy{
		LifecycleRetries: retries,
		ModelCallRetries: 1,
		Interval:         time.Millisecond,
		MaxInterval:      4 * time.Millisecond,
	})
	require.NoError(t, err)

	var sleeps []time.Duration
	exec.Sleep = func(_ context.Context, d time.Duration) error {
		sleeps = append(sleeps, d)
		return nil
	}
	exec.Jitter = func(time.Duration) time.Duration { return 0 }

	summary, err := exec.RunTurnWithRetryAndWatchdog(context.Background(), sess, "start", session.WatchdogTurnOptions{
		StallTimeout:  20 * time.Millisecond,
		CheckInterval: 3 * time.Millisecond,
	})
	return summary, sleeps, err
}

func TestStallResumeRetriesTransientResumeFailureThenContinues(t *testing.T) {
	t.Parallel()

	sess := newStallResumeSession(
		&runtime.HarnessError{Category: runtime.ErrorCategoryTransient, Message: "failed to disconnect session: closed pipe"},
		nil,
	)
	summary, sleeps, err := runStalledTurn(t, 2, sess)

	require.NoError(t, err)
	assert.Equal(t, "recovered", summary.FinalContent)
	assert.Equal(t, 2, sess.ResumeCalls(), "a transient Resume failure is retried")
	require.Len(t, sleeps, 1, "the retry sleeps with backoff before reconnecting")
	assert.Equal(t, time.Millisecond, sleeps[0])
}

func TestStallResumeDoesNotRetrySessionNotFound(t *testing.T) {
	t.Parallel()

	sess := newStallResumeSession(
		&runtime.HarnessError{Category: runtime.ErrorCategorySessionNotFound, Message: "session not found"},
		nil,
	)
	_, sleeps, err := runStalledTurn(t, 2, sess)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "resume stalled session")
	assert.Equal(t, 1, sess.ResumeCalls(), "SESSION_NOT_FOUND must never be retried")
	assert.Empty(t, sleeps)
}

func TestStallResumeDoesNotRetryPermanentErrors(t *testing.T) {
	t.Parallel()

	sess := newStallResumeSession(
		&runtime.HarnessError{Category: runtime.ErrorCategoryAuthentication, HTTPStatusCode: 401, Message: "bad token"},
		nil,
	)
	_, sleeps, err := runStalledTurn(t, 2, sess)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "resume stalled session")
	assert.Equal(t, 1, sess.ResumeCalls(), "permanent failures must never be retried")
	assert.Empty(t, sleeps)
}

func TestStallResumeExhaustsLifecycleRetries(t *testing.T) {
	t.Parallel()

	transient := &runtime.HarnessError{Category: runtime.ErrorCategoryTransient, Message: "client is not running"}
	sess := newStallResumeSession(transient, transient, transient)
	_, sleeps, err := runStalledTurn(t, 1, sess)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "resume stalled session")
	assert.Equal(t, 2, sess.ResumeCalls(), "LifecycleRetries=1 allows exactly one resume retry")
	assert.Len(t, sleeps, 1)
}

func TestStallResumeUsesIndependentBudgetFromStallRecoveries(t *testing.T) {
	t.Parallel()

	// The resume retry budget must not be consumed by stallRecoveries: the single stall recovery
	// still gets its own full LifecycleRetries of resume attempts.
	transient := errors.New("process exited unexpectedly")
	sess := newStallResumeSession(transient, transient, nil)
	summary, _, err := runStalledTurn(t, 2, sess)

	require.NoError(t, err)
	assert.Equal(t, "recovered", summary.FinalContent)
	assert.Equal(t, 3, sess.ResumeCalls())
}
