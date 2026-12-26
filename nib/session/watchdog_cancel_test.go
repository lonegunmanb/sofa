package session

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/provider"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// cancelFakeSession is a local Session double for watchdog cancellation tests. It keeps its own
// state so it cannot interfere with the shared scriptedSession helper in session_test.go.
type cancelFakeSession struct {
	turn1   func(ctx context.Context) (runtime.TurnSummary, error)
	turn2   func(ctx context.Context) (runtime.TurnSummary, error)
	abortFn func(ctx context.Context) error

	mu         sync.Mutex
	turnCount  int
	abortTimes []time.Time
	resumeCnt  int
	prompts    []string
}

func (s *cancelFakeSession) ID() string { return "cancel-fake" }

func (s *cancelFakeSession) TurnCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.turnCount
}

func (s *cancelFakeSession) AbortCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.abortTimes)
}

func (s *cancelFakeSession) ResumeCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.resumeCnt
}

func (s *cancelFakeSession) FirstAbortAt() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.abortTimes) == 0 {
		return time.Time{}
	}
	return s.abortTimes[0]
}

func (s *cancelFakeSession) PromptAt(i int) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if i < 0 || i >= len(s.prompts) {
		return ""
	}
	return s.prompts[i]
}

func (s *cancelFakeSession) RunTurn(ctx context.Context, prompt string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
	s.mu.Lock()
	idx := s.turnCount
	s.turnCount++
	s.prompts = append(s.prompts, prompt)
	s.mu.Unlock()

	switch idx {
	case 0:
		if s.turn1 != nil {
			return s.turn1(ctx)
		}
	case 1:
		if s.turn2 != nil {
			return s.turn2(ctx)
		}
	}
	return runtime.TurnSummary{TurnID: "fallback", FinalContent: "fallback"}, nil
}

func (s *cancelFakeSession) Abort(ctx context.Context) error {
	s.mu.Lock()
	s.abortTimes = append(s.abortTimes, time.Now())
	s.mu.Unlock()
	if s.abortFn != nil {
		return s.abortFn(ctx)
	}
	return nil
}

func (s *cancelFakeSession) Resume(context.Context) error {
	s.mu.Lock()
	s.resumeCnt++
	s.mu.Unlock()
	return nil
}

func (s *cancelFakeSession) ReadMCPResource(context.Context, string, string) ([]runtime.MCPResourceContent, error) {
	return nil, nil
}

func (s *cancelFakeSession) Close(context.Context) error { return nil }

type watchdogTurnOutcome struct {
	summary runtime.TurnSummary
	err     error
}

// turnObservation records what a single fake turn returned and the state of its context at that
// moment, so tests can prove a turn kept its own result instead of being cancelled.
type turnObservation struct {
	summary runtime.TurnSummary
	err     error
	ctxErr  error
}

// runTurnWithTestGuard executes the turn loop with a hard 5s guard so that a missing watchdog
// cancellation fails the test instead of hanging CI forever.
func runTurnWithTestGuard(
	t *testing.T,
	ctx context.Context,
	exec *RetryExecutor,
	sess runtime.Session,
	prompt string,
	opts WatchdogTurnOptions,
) (runtime.TurnSummary, time.Duration, error) {
	t.Helper()

	out := make(chan watchdogTurnOutcome, 1)
	start := time.Now()
	go func() {
		summary, err := exec.RunTurnWithRetryAndWatchdog(ctx, sess, prompt, opts)
		out <- watchdogTurnOutcome{summary: summary, err: err}
	}()

	select {
	case res := <-out:
		return res.summary, time.Since(start), res.err
	case <-time.After(5 * time.Second):
		t.Fatal("RunTurnWithRetryAndWatchdog did not return within 5s: the watchdog never cancelled the stalled turn context")
		return runtime.TurnSummary{}, 0, nil
	}
}

func newCancelTestExecutor(t *testing.T, lifecycleRetries int) *RetryExecutor {
	t.Helper()
	exec, err := NewRetryExecutor(provider.RetryPolicy{
		LifecycleRetries: lifecycleRetries,
		ModelCallRetries: 0,
	})
	require.NoError(t, err)
	return exec
}

func assertBetween(t *testing.T, name string, got, low, high time.Duration) {
	t.Helper()
	assert.GreaterOrEqual(t, got, low, "%s: %s is below the expected lower bound %s", name, got, low)
	assert.LessOrEqual(t, got, high, "%s: %s is above the expected upper bound %s", name, got, high)
}

// blockedTurn ignores every signal except its own context, simulating a plugin whose event loop is
// deadlocked.
func blockedTurn(ctx context.Context) (runtime.TurnSummary, error) {
	<-ctx.Done()
	return runtime.TurnSummary{}, ctx.Err()
}

func turnTwoSucceeds(content string) func(context.Context) (runtime.TurnSummary, error) {
	return func(context.Context) (runtime.TurnSummary, error) {
		return runtime.TurnSummary{TurnID: "turn-2", FinalContent: content}, nil
	}
}

// TestWatchdog_CancelsTurnCtxWhenAbortIgnoresStall is the core case: a plugin that neither honours
// Abort nor returns must still be unblocked by cancelling the single-turn context.
func TestWatchdog_CancelsTurnCtxWhenAbortIgnoresStall(t *testing.T) {
	exec := newCancelTestExecutor(t, 1)

	sess := &cancelFakeSession{
		turn1:   blockedTurn,
		turn2:   turnTwoSucceeds("recovered after hard cancel"),
		abortFn: func(context.Context) error { return errors.New("abort rpc timeout") },
	}

	summary, elapsed, err := runTurnWithTestGuard(t, context.Background(), exec, sess, "start", WatchdogTurnOptions{
		StallTimeout:     30 * time.Millisecond,
		CheckInterval:    5 * time.Millisecond,
		AbortGracePeriod: 20 * time.Millisecond,
	})

	require.NoError(t, err)
	assert.Equal(t, "recovered after hard cancel", summary.FinalContent)
	assertBetween(t, "total elapsed", elapsed, 0, 500*time.Millisecond)
	assert.Equal(t, 1, sess.AbortCount(), "Abort must still be attempted before the hard cancel")
	assert.Equal(t, 1, sess.ResumeCount(), "stalled session must be resumed exactly once")
	assert.Equal(t, 2, sess.TurnCount(), "recovery must run a second turn")
	assert.Contains(t, sess.PromptAt(1), "stalled", "second turn must receive the continuation prompt")
}

// TestWatchdog_GracefulAbortReturnsBeforeHardCancel proves the graceful path is preferred: when
// Abort makes the blocked turn return, the watchdog leaves early on turn completion instead of
// waiting out the grace timer and cancelling the turn context.
func TestWatchdog_GracefulAbortReturnsBeforeHardCancel(t *testing.T) {
	exec := newCancelTestExecutor(t, 1)

	const grace = 400 * time.Millisecond
	aborted := make(chan struct{})
	turn1Outcome := make(chan turnObservation, 1)

	sess := &cancelFakeSession{
		turn1: func(turnCtx context.Context) (runtime.TurnSummary, error) {
			select {
			case <-turnCtx.Done():
				turn1Outcome <- turnObservation{err: turnCtx.Err(), ctxErr: turnCtx.Err()}
				return runtime.TurnSummary{}, turnCtx.Err()
			case <-aborted:
				summary := runtime.TurnSummary{TurnID: "turn-1", FinalContent: "flushed tail gracefully"}
				turn1Outcome <- turnObservation{summary: summary, ctxErr: turnCtx.Err()}
				return summary, nil
			}
		},
		turn2: turnTwoSucceeds("recovered after graceful flush"),
		abortFn: func(context.Context) error {
			close(aborted)
			return nil
		},
	}

	summary, elapsed, err := runTurnWithTestGuard(t, context.Background(), exec, sess, "start", WatchdogTurnOptions{
		StallTimeout:     20 * time.Millisecond,
		CheckInterval:    5 * time.Millisecond,
		AbortGracePeriod: grace,
	})

	require.NoError(t, err)
	assert.Equal(t, "recovered after graceful flush", summary.FinalContent)

	turn1 := <-turn1Outcome
	require.NoError(t, turn1.err, "turn 1 must return its own result, not a cancellation error")
	assert.Equal(t, "flushed tail gracefully", turn1.summary.FinalContent, "turn 1 must keep the flushed summary")
	assert.NoError(t, turn1.ctxErr, "the watchdog must not cancel a turn that Abort released gracefully")

	assertBetween(t, "total elapsed", elapsed, 0, 250*time.Millisecond)
	assert.Equal(t, 1, sess.AbortCount())
	// One stall costs exactly one recovery attempt while the LifecycleRetries budget lasts.
	assert.Equal(t, 1, sess.ResumeCount(), "the graceful path must not need more than the single stall recovery")
	assert.Equal(t, 2, sess.TurnCount(), "the graceful path must not start an extra turn")
}

// TestWatchdog_TurnContextLiveThroughAbortAndUntilGrace enforces the Abort -> grace -> cancel
// ordering: the turn context stays live while Abort runs and through most of the shared post-stall
// window, and is only cancelled when that window is nearly over.
func TestWatchdog_TurnContextLiveThroughAbortAndUntilGrace(t *testing.T) {
	const grace = 300 * time.Millisecond
	exec := newCancelTestExecutor(t, 1)

	aborted := make(chan struct{})
	errAtAbort := make(chan error, 1)
	errMidGrace := make(chan error, 1)
	errLateGrace := make(chan error, 1)
	cancelDelay := make(chan time.Duration, 1)

	var sess *cancelFakeSession
	sess = &cancelFakeSession{
		turn1: func(turnCtx context.Context) (runtime.TurnSummary, error) {
			<-aborted
			errAtAbort <- turnCtx.Err() // live while Abort runs
			time.Sleep(grace / 3)
			errMidGrace <- turnCtx.Err() // live a third into the window
			time.Sleep(grace / 3)
			errLateGrace <- turnCtx.Err() // live two thirds into the window
			<-turnCtx.Done()
			cancelDelay <- time.Since(sess.FirstAbortAt())
			return runtime.TurnSummary{}, turnCtx.Err()
		},
		turn2: turnTwoSucceeds("recovered"),
		abortFn: func(context.Context) error {
			close(aborted)
			return errors.New("abort rpc timeout")
		},
	}

	summary, _, err := runTurnWithTestGuard(t, context.Background(), exec, sess, "start", WatchdogTurnOptions{
		StallTimeout:     20 * time.Millisecond,
		CheckInterval:    5 * time.Millisecond,
		AbortGracePeriod: grace,
	})

	require.NoError(t, err)
	assert.Equal(t, "recovered", summary.FinalContent)
	assert.NoError(t, <-errAtAbort, "the turn context must still be live when Abort runs")
	assert.NoError(t, <-errMidGrace, "the turn context must not be cancelled a third into the grace window")
	assert.NoError(t, <-errLateGrace, "the turn context must not be cancelled two thirds into the grace window")
	// The hard cancel must land at the end of the window, not early: a cancel at half the window is
	// a regression this bound catches.
	assertBetween(t, "cancel delay after Abort", <-cancelDelay, 3*grace/4, grace+500*time.Millisecond)
	assert.Equal(t, 1, sess.ResumeCount())
}

// TestWatchdog_CompletionBeforeGraceExpiryIsNotCancelled covers the observable half of the expiry
// arbitration: a turn that returns before the hard-cancel decision keeps its own result and its
// context is still live at that moment. The other half (a cancel issued after publication) is not
// observable, because cancelTurn is also deferred on return; the guarantee is therefore stated as
// mutex-ordered publication in contracts/watchdog-turn-cancel.md §2.2.
func TestWatchdog_CompletionBeforeGraceExpiryIsNotCancelled(t *testing.T) {
	const grace = 300 * time.Millisecond
	exec := newCancelTestExecutor(t, 1)

	aborted := make(chan struct{})
	turn1Outcome := make(chan turnObservation, 1)
	sess := &cancelFakeSession{
		turn1: func(turnCtx context.Context) (runtime.TurnSummary, error) {
			// Return late in the window, after Abort was attempted but before expiry.
			<-aborted
			time.Sleep(grace / 2)
			summary := runtime.TurnSummary{TurnID: "turn-1", FinalContent: "finished before expiry"}
			turn1Outcome <- turnObservation{summary: summary, ctxErr: turnCtx.Err()}
			return summary, nil
		},
		turn2: turnTwoSucceeds("recovered after boundary completion"),
		abortFn: func(context.Context) error {
			close(aborted)
			return errors.New("abort rpc timeout")
		},
	}

	summary, elapsed, err := runTurnWithTestGuard(t, context.Background(), exec, sess, "start", WatchdogTurnOptions{
		StallTimeout:     20 * time.Millisecond,
		CheckInterval:    5 * time.Millisecond,
		AbortGracePeriod: grace,
	})

	require.NoError(t, err)
	assert.Equal(t, "recovered after boundary completion", summary.FinalContent)

	turn1 := <-turn1Outcome
	require.NoError(t, turn1.err, "the turn returned before expiry, so it must not be cancelled")
	assert.Equal(t, "finished before expiry", turn1.summary.FinalContent)
	assert.NoError(t, turn1.ctxErr, "the turn context must still be live when the turn returns inside the window")

	assert.Equal(t, 1, sess.AbortCount())
	assert.Equal(t, 1, sess.ResumeCount(), "one stall costs exactly one recovery while the retry budget lasts")
	assertBetween(t, "total elapsed", elapsed, grace/2, grace+500*time.Millisecond)
}

// TestWatchdog_StallRecoveryRequiresLifecycleBudget pins the recovery accounting the docs rely on:
// a stall consumes the LifecycleRetries budget, so with no budget left the call fails with
// ErrStallRecoveryExhausted and never resumes.
func TestWatchdog_StallRecoveryRequiresLifecycleBudget(t *testing.T) {
	exec := newCancelTestExecutor(t, 0)

	sess := &cancelFakeSession{
		turn1:   blockedTurn,
		turn2:   turnTwoSucceeds("must not run"),
		abortFn: func(context.Context) error { return errors.New("abort rpc timeout") },
	}

	_, elapsed, err := runTurnWithTestGuard(t, context.Background(), exec, sess, "start", WatchdogTurnOptions{
		StallTimeout:     20 * time.Millisecond,
		CheckInterval:    5 * time.Millisecond,
		AbortGracePeriod: 20 * time.Millisecond,
	})

	require.Error(t, err)
	assert.ErrorIs(t, err, ErrStallRecoveryExhausted)
	assert.Zero(t, sess.ResumeCount(), "an exhausted recovery budget must not resume the session")
	assert.Equal(t, 1, sess.TurnCount(), "an exhausted recovery budget must not start a continuation turn")
	assertBetween(t, "total elapsed", elapsed, 0, 500*time.Millisecond)
}

// TestWatchdog_GraceBudgetIsSharedWithAbort pins that the Abort RPC is charged to the same
// AbortGracePeriod budget, so a blocking AbortTurn cannot push the watchdog past one grace window.
func TestWatchdog_GraceBudgetIsSharedWithAbort(t *testing.T) {
	const grace = 200 * time.Millisecond
	exec := newCancelTestExecutor(t, 1)

	var abortDeadline time.Duration // written by the watchdog goroutine, read after watchWg.Wait

	sess := &cancelFakeSession{
		turn1: blockedTurn,
		turn2: turnTwoSucceeds("recovered after blocking abort"),
		abortFn: func(abortCtx context.Context) error {
			if deadline, ok := abortCtx.Deadline(); ok {
				abortDeadline = time.Until(deadline)
			} else {
				abortDeadline = -1
			}
			<-abortCtx.Done() // Abort consumes its whole budget and still ignores the stall
			return errors.New("abort rpc deadline exceeded")
		},
	}

	summary, elapsed, err := runTurnWithTestGuard(t, context.Background(), exec, sess, "start", WatchdogTurnOptions{
		StallTimeout:     20 * time.Millisecond,
		CheckInterval:    5 * time.Millisecond,
		AbortGracePeriod: grace,
	})

	require.NoError(t, err)
	assert.Equal(t, "recovered after blocking abort", summary.FinalContent)
	assertBetween(t, "Abort deadline", abortDeadline, grace-50*time.Millisecond, grace+100*time.Millisecond)
	// Shared budget: stall detection + one grace window. A post-Abort grace would take ~2x grace.
	assertBetween(t, "total elapsed", elapsed, 0, 20*time.Millisecond+grace+150*time.Millisecond)
	assert.Equal(t, 1, sess.ResumeCount())
}

// TestWatchdog_AbortDeadlineCappedAtFiveSeconds pins the 5s ceiling for large grace values.
func TestWatchdog_AbortDeadlineCappedAtFiveSeconds(t *testing.T) {
	const grace = 10 * time.Second
	exec := newCancelTestExecutor(t, 1)

	flushed := make(chan struct{})
	var abortDeadline time.Duration

	sess := &cancelFakeSession{
		turn1: func(context.Context) (runtime.TurnSummary, error) {
			<-flushed
			return runtime.TurnSummary{TurnID: "turn-1", FinalContent: "flushed within grace"}, nil
		},
		turn2: turnTwoSucceeds("recovered"),
		abortFn: func(abortCtx context.Context) error {
			if deadline, ok := abortCtx.Deadline(); ok {
				abortDeadline = time.Until(deadline)
			} else {
				abortDeadline = -1
			}
			close(flushed)
			return nil
		},
	}

	summary, elapsed, err := runTurnWithTestGuard(t, context.Background(), exec, sess, "start", WatchdogTurnOptions{
		StallTimeout:     20 * time.Millisecond,
		CheckInterval:    5 * time.Millisecond,
		AbortGracePeriod: grace,
	})

	require.NoError(t, err)
	assert.Equal(t, "recovered", summary.FinalContent)
	assertBetween(t, "Abort deadline", abortDeadline, 4500*time.Millisecond, 5*time.Second+100*time.Millisecond)
	assertBetween(t, "total elapsed", elapsed, 0, 500*time.Millisecond)
}

// TestWatchdog_DefaultAbortGracePeriodIsTwoSeconds pins that an omitted grace resolves to 2s.
func TestWatchdog_DefaultAbortGracePeriodIsTwoSeconds(t *testing.T) {
	exec := newCancelTestExecutor(t, 1)

	flushed := make(chan struct{})
	var abortDeadline time.Duration

	sess := &cancelFakeSession{
		turn1: func(context.Context) (runtime.TurnSummary, error) {
			<-flushed
			return runtime.TurnSummary{TurnID: "turn-1", FinalContent: "flushed"}, nil
		},
		turn2: turnTwoSucceeds("recovered"),
		abortFn: func(abortCtx context.Context) error {
			if deadline, ok := abortCtx.Deadline(); ok {
				abortDeadline = time.Until(deadline)
			} else {
				abortDeadline = -1
			}
			close(flushed)
			return nil
		},
	}

	summary, _, err := runTurnWithTestGuard(t, context.Background(), exec, sess, "start", WatchdogTurnOptions{
		StallTimeout:  20 * time.Millisecond,
		CheckInterval: 5 * time.Millisecond,
	})

	require.NoError(t, err)
	assert.Equal(t, "recovered", summary.FinalContent)
	assertBetween(t, "Abort deadline", abortDeadline, 1500*time.Millisecond, 2500*time.Millisecond)
}

// TestWatchdog_DisabledWatchdogReleasesTurnContext covers StallTimeout == 0: no watchdog goroutine,
// no Abort/Resume, and the per-turn context is released once the turn loop returns.
func TestWatchdog_DisabledWatchdogReleasesTurnContext(t *testing.T) {
	exec := newCancelTestExecutor(t, 1)

	var turnCtxSeen context.Context
	sess := &cancelFakeSession{
		turn1: func(turnCtx context.Context) (runtime.TurnSummary, error) {
			turnCtxSeen = turnCtx
			time.Sleep(60 * time.Millisecond) // longer than any derived check interval
			return runtime.TurnSummary{TurnID: "turn-1", FinalContent: "no watchdog"}, nil
		},
	}

	summary, elapsed, err := runTurnWithTestGuard(t, context.Background(), exec, sess, "hi", WatchdogTurnOptions{})

	require.NoError(t, err)
	assert.Equal(t, "no watchdog", summary.FinalContent, "a disabled watchdog must never cancel a running turn")
	assertBetween(t, "total elapsed", elapsed, 60*time.Millisecond, time.Second)
	assert.Zero(t, sess.AbortCount())
	assert.Zero(t, sess.ResumeCount())
	assert.Equal(t, 1, sess.TurnCount())
	require.NotNil(t, turnCtxSeen)
	assert.ErrorIs(t, turnCtxSeen.Err(), context.Canceled,
		"the per-turn context must be released when the turn loop returns")
}

// TestWatchdog_ParentCancelInsideGraceWindow covers parent cancellation while the watchdog waits
// out the grace period: return promptly, never resume, and do not fire a second Abort.
func TestWatchdog_ParentCancelInsideGraceWindow(t *testing.T) {
	exec := newCancelTestExecutor(t, 2)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stallSeen := make(chan struct{})
	sess := &cancelFakeSession{
		turn1: blockedTurn,
		abortFn: func(context.Context) error {
			close(stallSeen)
			return errors.New("abort rpc timeout")
		},
	}

	go func() {
		<-stallSeen
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()

	_, elapsed, err := runTurnWithTestGuard(t, ctx, exec, sess, "start", WatchdogTurnOptions{
		StallTimeout:     20 * time.Millisecond,
		CheckInterval:    5 * time.Millisecond,
		AbortGracePeriod: 2 * time.Second,
	})

	require.Error(t, err)
	assert.ErrorIs(t, err, context.Canceled)
	assert.Zero(t, sess.ResumeCount(), "parent cancellation must never resume the session")
	assert.Equal(t, 1, sess.AbortCount(), "parent cancellation must not trigger an extra Abort")
	assertBetween(t, "total elapsed", elapsed, 0, 500*time.Millisecond)
}

// TestWatchdog_ParentContextCancelDoesNotResume pins the existing parent-cancellation semantics.
func TestWatchdog_ParentContextCancelDoesNotResume(t *testing.T) {
	exec := newCancelTestExecutor(t, 2)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	started := make(chan struct{})
	var startOnce sync.Once
	sess := &cancelFakeSession{
		turn1: func(turnCtx context.Context) (runtime.TurnSummary, error) {
			startOnce.Do(func() { close(started) })
			<-turnCtx.Done()
			return runtime.TurnSummary{}, turnCtx.Err()
		},
	}

	go func() {
		<-started
		cancel()
	}()

	_, elapsed, err := runTurnWithTestGuard(t, ctx, exec, sess, "start", WatchdogTurnOptions{
		StallTimeout:     5 * time.Second,
		CheckInterval:    10 * time.Millisecond,
		AbortGracePeriod: 50 * time.Millisecond,
	})

	require.Error(t, err)
	assert.ErrorIs(t, err, context.Canceled, "expected context.Canceled, got %v", err)
	assertBetween(t, "total elapsed", elapsed, 0, time.Second)
	assert.Zero(t, sess.ResumeCount(), "parent cancellation must never resume the session")
	assert.Zero(t, sess.AbortCount(), "parent cancellation must not be treated as a stall")
	assert.Equal(t, "start", sess.PromptAt(0))
}
