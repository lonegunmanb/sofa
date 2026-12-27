package session

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/provider"
)

func unavailableSession() *transportTestSession {
	return &transportTestSession{
		id:         "sess-dead",
		turnErrors: []error{status.Error(codes.Unavailable, "connection refused: actively refused")},
	}
}

func TestReopenHangingSessionTimesOutPerAttempt(t *testing.T) {
	t.Parallel()

	// The test clock cannot advance until the reopen callback has parked.
	synctest.Test(t, func(t *testing.T) {
		const attemptTimeout = 25 * time.Millisecond
		exec, _ := newTransportRetryExecutor(t, 10, 5)
		release := make(chan struct{})
		defer close(release)
		var calls atomic.Int32
		start := time.Now()
		_, err := exec.RunTurnWithRetryAndWatchdog(t.Context(), unavailableSession(), "start", WatchdogTurnOptions{
			ReopenAttemptTimeout: attemptTimeout,
			MaxReopenAttempts:    1,
			Reopen: func(context.Context, string) (runtime.Session, error) {
				calls.Add(1)
				<-release // deliberately ignores context cancellation
				return &transportTestSession{id: "late"}, nil
			},
		})
		if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "reopen session") {
			t.Fatalf("error = %v, want deadline exceeded while reopening session", err)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("reopen calls = %d, want 1 (MaxReopenAttempts)", got)
		}
		if elapsed := time.Since(start); elapsed != attemptTimeout {
			t.Fatalf("elapsed test time = %s, want %s", elapsed, attemptTimeout)
		}
	})
}

func TestReopenContextCancellationReturnsPromptly(t *testing.T) {
	t.Parallel()

	exec, _ := newTransportRetryExecutor(t, 10, 5)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	release := make(chan struct{})
	defer close(release)

	var started sync.Once
	startedCh := make(chan struct{})

	go func() {
		<-startedCh
		cancel()
	}()

	start := time.Now()
	_, err := exec.RunTurnWithRetryAndWatchdog(ctx, unavailableSession(), "start", WatchdogTurnOptions{
		ReopenAttemptTimeout: 10 * time.Second,
		MaxReopenAttempts:    3,
		Reopen: func(context.Context, string) (runtime.Session, error) {
			started.Do(func() { close(startedCh) })
			<-release // deadline-unaware: only the caller-side cancellation can unblock RunTurn
			return &transportTestSession{id: "late"}, nil
		},
	})
	elapsed := time.Since(start)

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if elapsed > time.Second {
		t.Fatalf("elapsed = %s, want prompt cancellation", elapsed)
	}
}

func TestReopenCanceledDuringBlockedCloseReturnsPromptly(t *testing.T) {
	t.Parallel()

	exec, _ := newTransportRetryExecutor(t, 10, 5)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	release := make(chan struct{})
	defer close(release)

	var started sync.Once
	closeStarted := make(chan struct{})

	go func() {
		<-closeStarted
		cancel()
	}()

	start := time.Now()
	_, err := exec.RunTurnWithRetryAndWatchdog(ctx, unavailableSession(), "start", WatchdogTurnOptions{
		ReopenAttemptTimeout: 10 * time.Second,
		MaxReopenAttempts:    3,
		CloseSession: func(runtime.Session) {
			started.Do(func() { close(closeStarted) })
			<-release // deadline-unaware close must not hold the runner hostage
		},
		Reopen: func(context.Context, string) (runtime.Session, error) {
			t.Error("reopen must not run after cancellation during close")
			return &transportTestSession{id: "unused"}, nil
		},
	})
	elapsed := time.Since(start)

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if elapsed > time.Second {
		t.Fatalf("elapsed = %s, want prompt cancellation during close", elapsed)
	}
}

func TestReopenRepeatedUnavailableFailsFast(t *testing.T) {
	t.Parallel()

	exec, _ := newTransportRetryExecutor(t, 10, 5)
	var calls atomic.Int32
	start := time.Now()
	_, err := exec.RunTurnWithRetryAndWatchdog(context.Background(), unavailableSession(), "start", WatchdogTurnOptions{
		ReopenAttemptTimeout: 50 * time.Millisecond,
		MaxReopenAttempts:    3,
		Reopen: func(context.Context, string) (runtime.Session, error) {
			calls.Add(1)
			return nil, status.Error(codes.Unavailable, "connection refused: actively refused")
		},
	})
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected bounded reopen failure")
	}
	if !strings.Contains(err.Error(), "reopen session") {
		t.Fatalf("error = %v, want reopen context", err)
	}
	if calls.Load() != 3 {
		t.Fatalf("reopen calls = %d, want 3 (MaxReopenAttempts), not LifecycleRetries", calls.Load())
	}
	if elapsed > time.Second {
		t.Fatalf("elapsed = %s, want fast-fail", elapsed)
	}
}

func TestReopenBackoffRespectsContextCancellation(t *testing.T) {
	t.Parallel()

	exec, _ := newTransportRetryExecutor(t, 10, 5)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	exec.Sleep = func(sleepCtx context.Context, _ time.Duration) error {
		cancel()
		<-sleepCtx.Done()
		return sleepCtx.Err()
	}

	var calls atomic.Int32
	start := time.Now()
	_, err := exec.RunTurnWithRetryAndWatchdog(ctx, unavailableSession(), "start", WatchdogTurnOptions{
		ReopenAttemptTimeout: 10 * time.Second,
		Reopen: func(context.Context, string) (runtime.Session, error) {
			calls.Add(1)
			return nil, status.Error(codes.Unavailable, "connection refused")
		},
	})
	elapsed := time.Since(start)

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("reopen calls = %d, want 0 after cancellation during backoff", calls.Load())
	}
	if elapsed > time.Second {
		t.Fatalf("elapsed = %s, want prompt cancellation", elapsed)
	}
}

type blockingOpenOpener struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
	calls   atomic.Int32
}

func (o *blockingOpenOpener) Capabilities(context.Context) (runtime.Capabilities, error) {
	return withV2TestCapabilities(runtime.Capabilities{}), nil
}

func (o *blockingOpenOpener) Open(context.Context, runtime.SessionConfig) (runtime.Session, error) {
	o.calls.Add(1)
	o.once.Do(func() { close(o.started) })
	<-o.release
	return &transportTestSession{id: "late"}, nil
}

func TestOpenWithRetryHungOpenTimesOutPerAttempt(t *testing.T) {
	t.Parallel()

	exec, err := NewRetryExecutor(provider.RetryPolicy{
		LifecycleRetries: 1,
		Interval:         time.Millisecond,
		MaxInterval:      time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewRetryExecutor: %v", err)
	}
	exec.Sleep = func(context.Context, time.Duration) error { return nil }
	exec.Jitter = func(time.Duration) time.Duration { return 0 }
	exec.OpenAttemptTimeout = 25 * time.Millisecond

	opener := &blockingOpenOpener{started: make(chan struct{}), release: make(chan struct{})}
	defer close(opener.release)

	start := time.Now()
	_, _, openErr := exec.OpenWithRetry(context.Background(), opener, runtime.SessionConfig{}, "")
	elapsed := time.Since(start)

	if openErr == nil {
		t.Fatal("expected a bounded open timeout error")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("elapsed = %s, want bounded OpenSession timeout", elapsed)
	}
	if opener.calls.Load() != 2 {
		t.Fatalf("open calls = %d, want 2 (initial + one lifecycle retry)", opener.calls.Load())
	}
}

func TestOpenWithRetryOnceDoesNotNestTransportRetries(t *testing.T) {
	t.Parallel()

	exec, _ := newTransportRetryExecutor(t, 10, 5)
	opener := &transportTestOpener{
		next:     &transportTestSession{id: "sess-1"},
		openErrs: []error{status.Error(codes.Unavailable, "connection refused"), status.Error(codes.Unavailable, "connection refused")},
	}
	if _, _, err := exec.OpenWithRetryOnce(context.Background(), opener, runtime.SessionConfig{}, ""); err == nil {
		t.Fatal("expected transient open failure to surface")
	}
	if len(opener.configs) != 1 {
		t.Fatalf("open calls = %d, want 1: reopenDeadSession owns transport retries", len(opener.configs))
	}
}
