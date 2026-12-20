package session

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/provider"
)

type issue121StallSession struct {
	id      string
	mu      sync.Mutex
	turns   int
	abortCh chan struct{}
}

func newIssue121StallSession(id string) *issue121StallSession {
	return &issue121StallSession{id: id, abortCh: make(chan struct{}, 1)}
}

func (s *issue121StallSession) ID() string { return s.id }

func (s *issue121StallSession) RunTurn(
	ctx context.Context,
	_ string,
	_ func(runtime.Event),
) (runtime.TurnSummary, error) {
	s.mu.Lock()
	turn := s.turns
	s.turns++
	s.mu.Unlock()
	if turn == 0 {
		select {
		case <-ctx.Done():
			return runtime.TurnSummary{}, ctx.Err()
		case <-s.abortCh:
			return runtime.TurnSummary{FinalContent: "aborted"}, nil
		}
	}
	return runtime.TurnSummary{FinalContent: "resumed"}, nil
}

func (s *issue121StallSession) Abort(context.Context) error {
	select {
	case s.abortCh <- struct{}{}:
	default:
	}
	return nil
}

func (s *issue121StallSession) Resume(context.Context) error { return nil }

func (s *issue121StallSession) ReadMCPResource(context.Context, string, string) ([]runtime.MCPResourceContent, error) {
	return nil, nil
}

func (s *issue121StallSession) Close(context.Context) error { return nil }

type issue121EventLog struct {
	mu     sync.Mutex
	events []runtime.Event
}

func (l *issue121EventLog) record(ev runtime.Event) {
	l.mu.Lock()
	l.events = append(l.events, ev)
	l.mu.Unlock()
}

func (l *issue121EventLog) snapshot() []runtime.Event {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]runtime.Event(nil), l.events...)
}

type issue121RelaunchOpener struct {
	mu               sync.Mutex
	dead             bool
	relaunchFailures int
	relaunches       int
	opens            int
}

func (o *issue121RelaunchOpener) Capabilities(context.Context) (runtime.Capabilities, error) {
	return withV2TestCapabilities(runtime.Capabilities{}), nil
}

func (o *issue121RelaunchOpener) Open(_ context.Context, cfg runtime.SessionConfig) (runtime.Session, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.opens++
	if o.dead {
		return nil, status.Error(codes.Unavailable, "dial unix /tmp/plugin.sock: connect: connection refused")
	}
	return newIssue121StallSession(cfg.ResumeSessionID), nil
}

func (o *issue121RelaunchOpener) Relaunch(context.Context) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.relaunches++
	if o.relaunchFailures > 0 {
		o.relaunchFailures--
		return status.Error(codes.Unavailable, "plugin relaunch temporarily unavailable")
	}
	o.dead = false
	return nil
}

func TestStallWatchdogEmitsWarningsOnTriggerAndRecovery_Issue121(t *testing.T) {
	sess := newIssue121StallSession("sess-issue121")
	exec, err := NewRetryExecutor(provider.RetryPolicy{
		LifecycleRetries: 2,
		Interval:         time.Millisecond,
	})
	require.NoError(t, err)

	var log issue121EventLog
	_, err = exec.RunTurnWithRetryAndWatchdog(context.Background(), sess, "hello", WatchdogTurnOptions{
		StallTimeout:     30 * time.Millisecond,
		CheckInterval:    5 * time.Millisecond,
		AbortGracePeriod: 200 * time.Millisecond,
		OnEvent:          log.record,
	})
	require.NoError(t, err)

	var triggerText, recoveryText string
	for _, ev := range log.snapshot() {
		if ev.Kind != runtime.EventSessionWarning {
			continue
		}
		if strings.Contains(ev.Text, "stall watchdog triggered after") {
			require.Equal(t, "sess-issue121", ev.SessionID)
			triggerText = ev.Text
		}
		if strings.Contains(ev.Text, "recovering stalled turn") {
			require.Equal(t, "sess-issue121", ev.SessionID)
			recoveryText = ev.Text
		}
	}
	require.Contains(t, triggerText, "stall watchdog triggered after ")
	require.Contains(t, triggerText, " silence; aborting turn")
	require.Equal(t, "recovering stalled turn (attempt 1/2): resuming session", recoveryText)
}

func TestReopenDeadSessionRelaunchesDeadHandle_Issue121(t *testing.T) {
	opener := &issue121RelaunchOpener{dead: true}
	exec, err := NewRetryExecutor(provider.RetryPolicy{
		LifecycleRetries: 3,
		Interval:         time.Millisecond,
	})
	require.NoError(t, err)

	reopen := newSessionReopenerWithSummary(exec, opener, runtime.SessionConfig{}, func() string { return "" }, nil, nil)
	attempts := 0
	fresh, err := exec.reopenDeadSession(
		context.Background(),
		WatchdogTurnOptions{Reopen: reopen},
		newIssue121StallSession("sess-issue121"),
		status.Error(codes.Unavailable, "connection refused"),
		&attempts,
	)
	require.NoError(t, err)
	require.NotNil(t, fresh)
	require.Equal(t, "sess-issue121", fresh.ID())
	require.Equal(t, 1, attempts)
	require.Equal(t, 1, opener.relaunches, "reopen must relaunch the dead plugin handle before opening")
}

func TestReopenDeadSessionRetriesTransientRelaunchFailure_Issue121(t *testing.T) {
	opener := &issue121RelaunchOpener{dead: true, relaunchFailures: 1}
	exec, err := NewRetryExecutor(provider.RetryPolicy{
		LifecycleRetries: 3,
		Interval:         time.Millisecond,
	})
	require.NoError(t, err)

	reopen := newSessionReopenerWithSummary(exec, opener, runtime.SessionConfig{}, func() string { return "" }, nil, nil)
	attempts := 0
	fresh, err := exec.reopenDeadSession(
		context.Background(),
		WatchdogTurnOptions{Reopen: reopen},
		newIssue121StallSession("sess-issue121"),
		status.Error(codes.Unavailable, "connection refused"),
		&attempts,
	)
	require.NoError(t, err)
	require.NotNil(t, fresh)
	require.Equal(t, "sess-issue121", fresh.ID())
	require.Equal(t, 2, attempts)
	require.Equal(t, 2, opener.relaunches)
}
