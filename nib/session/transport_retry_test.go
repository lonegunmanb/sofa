package session

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/provider"
)

type transportTestSession struct {
	id string

	mu           sync.Mutex
	turnErrors   []error
	resumeErrors []error
	prompts      []string
	turns        int
	closeCalls   int
	resumeCalls  int
}

func (s *transportTestSession) ID() string { return s.id }

func (s *transportTestSession) RunTurn(_ context.Context, prompt string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
	s.mu.Lock()
	s.turns++
	idx := s.turns - 1
	s.prompts = append(s.prompts, prompt)
	var err error
	if idx < len(s.turnErrors) {
		err = s.turnErrors[idx]
	}
	s.mu.Unlock()
	if err != nil {
		return runtime.TurnSummary{}, err
	}
	return runtime.TurnSummary{TurnID: fmt.Sprintf("%s-turn-%d", s.id, idx+1), FinalContent: "ok"}, nil
}

func (s *transportTestSession) Abort(context.Context) error { return nil }

func (s *transportTestSession) Resume(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resumeCalls++
	if len(s.resumeErrors) > 0 {
		err := s.resumeErrors[0]
		s.resumeErrors = s.resumeErrors[1:]
		return err
	}
	return nil
}

func (s *transportTestSession) ReadMCPResource(context.Context, string, string) ([]runtime.MCPResourceContent, error) {
	return nil, nil
}

func (s *transportTestSession) Close(context.Context) error {
	s.mu.Lock()
	s.closeCalls++
	s.mu.Unlock()
	return nil
}

func (s *transportTestSession) snapshot() (turns, closeCalls, resumeCalls int, prompts []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.turns, s.closeCalls, s.resumeCalls, append([]string(nil), s.prompts...)
}

type transportEventRecorder struct {
	mu     sync.Mutex
	events []runtime.Event
}

func (r *transportEventRecorder) record(ev runtime.Event) {
	r.mu.Lock()
	r.events = append(r.events, ev)
	r.mu.Unlock()
}

func (r *transportEventRecorder) warnings() []runtime.Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []runtime.Event
	for _, ev := range r.events {
		if ev.Kind == runtime.EventSessionWarning {
			out = append(out, ev)
		}
	}
	return out
}

func newTransportRetryExecutor(t *testing.T, lifecycleRetries, modelCallRetries int) (*RetryExecutor, *[]time.Duration) {
	t.Helper()
	exec, err := NewRetryExecutor(provider.RetryPolicy{
		LifecycleRetries: lifecycleRetries,
		ModelCallRetries: modelCallRetries,
		Interval:         time.Millisecond,
		MaxInterval:      4 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewRetryExecutor: %v", err)
	}
	sleeps := make([]time.Duration, 0, 4)
	exec.Sleep = func(_ context.Context, d time.Duration) error {
		sleeps = append(sleeps, d)
		return nil
	}
	exec.Jitter = func(time.Duration) time.Duration { return 0 }
	return exec, &sleeps
}

func TestIsTransientTransportError(t *testing.T) {
	t.Parallel()

	exec, _ := newTransportRetryExecutor(t, 2, 2)
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{name: "grpc unavailable", err: status.Error(codes.Unavailable, "transport closed"), want: true},
		{name: "wrapped eof", err: fmt.Errorf("read response: %w", io.EOF), want: true},
		{name: "unexpected eof", err: io.ErrUnexpectedEOF, want: true},
		{name: "error reading from server", err: errors.New("rpc error: error reading from server: EOF"), want: true},
		{name: "transport closing", err: errors.New("TRANSPORT IS CLOSING"), want: true},
		{name: "connection reset", err: errors.New("read tcp: connection reset by peer"), want: true},
		{name: "broken pipe", err: errors.New("write stdio: broken pipe"), want: true},
		{name: "forcibly closed", err: errors.New("An existing connection was forcibly closed by the remote host"), want: true},
		{name: "auth handshake wrapped in unavailable", err: status.Error(codes.Unavailable, "authentication handshake failed"), want: true},
		{name: "auth handshake raw", err: errors.New("authentication handshake failed"), want: false},
		{name: "auth category", err: &runtime.HarnessError{Category: runtime.ErrorCategoryAuthentication, Message: "authentication handshake failed: EOF"}, want: false},
		{name: "invalid argument", err: status.Error(codes.InvalidArgument, "bad request"), want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := isTransientTransportError(tc.err); got != tc.want {
				t.Fatalf("isTransientTransportError(%v) = %v, want %v", tc.err, got, tc.want)
			}
			if !tc.want && exec.isModelCallRetryable(tc.err) {
				t.Fatalf("isModelCallRetryable(%v) unexpectedly retryable", tc.err)
			}
		})
	}
}

func TestRunTurnReopensSessionAfterUnavailableEOF(t *testing.T) {
	t.Parallel()

	exec, sleeps := newTransportRetryExecutor(t, 2, 2)
	recorder := &transportEventRecorder{}
	first := &transportTestSession{
		id:         "sess-1",
		turnErrors: []error{status.Error(codes.Unavailable, "error reading from server: EOF")},
	}
	resumed := &transportTestSession{id: "sess-2"}

	var (
		reopenCalls  int
		resumeIDs    []string
		closeCalls   int
		firstClosedS bool
	)
	summary, err := exec.RunTurnWithRetryAndWatchdog(context.Background(), first, "start", WatchdogTurnOptions{
		OnEvent: recorder.record,
		CloseSession: func(s runtime.Session) {
			closeCalls++
			if s == first {
				firstClosedS = true
			}
			_ = s.Close(context.Background())
		},
		Reopen: func(_ context.Context, resumeSessionID string) (runtime.Session, error) {
			reopenCalls++
			resumeIDs = append(resumeIDs, resumeSessionID)
			return resumed, nil
		},
	})
	if err != nil {
		t.Fatalf("RunTurnWithRetryAndWatchdog: %v", err)
	}
	if summary.FinalContent != "ok" {
		t.Fatalf("summary = %+v, want successful continuation", summary)
	}
	if reopenCalls != 1 {
		t.Fatalf("reopen calls = %d, want 1", reopenCalls)
	}
	if len(resumeIDs) != 1 || resumeIDs[0] != "sess-1" {
		t.Fatalf("resume IDs = %v, want [sess-1]", resumeIDs)
	}
	if closeCalls != 1 || !firstClosedS {
		t.Fatalf("close calls = %d firstClosed=%v, want dead session closed once", closeCalls, firstClosedS)
	}
	if len(*sleeps) != 1 || (*sleeps)[0] != time.Millisecond {
		t.Fatalf("sleeps = %v, want one 1ms backoff", *sleeps)
	}
	_, resumedCloses, _, resumedPrompts := resumed.snapshot()
	if resumedCloses != 0 {
		t.Fatalf("resumed session close calls = %d, want 0", resumedCloses)
	}
	if len(resumedPrompts) != 1 || resumedPrompts[0] != defaultContinuationPrompt {
		t.Fatalf("resumed prompts = %v, want continuation prompt", resumedPrompts)
	}
	warnings := recorder.warnings()
	if len(warnings) != 1 {
		t.Fatalf("session warnings = %d, want 1: %+v", len(warnings), warnings)
	}
	text := strings.ToLower(warnings[0].Text)
	if !strings.Contains(text, "transport") || !strings.Contains(text, "reopen") {
		t.Fatalf("warning text = %q, want transport reopen detail", warnings[0].Text)
	}
	if warnings[0].ErrorMessage == "" {
		t.Fatal("warning missing structured error message")
	}
}

func TestRunTurnTransportRetryBudgetExhausted(t *testing.T) {
	t.Parallel()

	exec, sleeps := newTransportRetryExecutor(t, 2, 2)
	transportErr := status.Error(codes.Unavailable, "transport is closing")
	first := &transportTestSession{id: "sess-1", turnErrors: []error{transportErr}}
	reopenCalls := 0
	closeCalls := 0
	summary, err := exec.RunTurnWithRetryAndWatchdog(context.Background(), first, "start", WatchdogTurnOptions{
		CloseSession: func(s runtime.Session) {
			closeCalls++
			_ = s.Close(context.Background())
		},
		Reopen: func(context.Context, string) (runtime.Session, error) {
			reopenCalls++
			return &transportTestSession{id: fmt.Sprintf("sess-%d", reopenCalls+1), turnErrors: []error{transportErr}}, nil
		},
	})
	if err == nil {
		t.Fatal("expected transport retry exhaustion error")
	}
	if !strings.Contains(strings.ToLower(err.Error()), "unavailable") {
		t.Fatalf("error = %v, want underlying Unavailable failure", err)
	}
	if summary.FinalContent != "" {
		t.Fatalf("summary = %+v, want zero value", summary)
	}
	if reopenCalls != 2 {
		t.Fatalf("reopen calls = %d, want 2 (ModelCallRetries)", reopenCalls)
	}
	if closeCalls != 2 {
		t.Fatalf("close calls = %d, want 2", closeCalls)
	}
	if len(*sleeps) != 2 {
		t.Fatalf("sleeps = %d, want 2", len(*sleeps))
	}
}

func TestRunTurnReopenFailureIsBoundedByLifecycleRetries(t *testing.T) {
	t.Parallel()

	exec, sleeps := newTransportRetryExecutor(t, 2, 5)
	first := &transportTestSession{id: "sess-1", turnErrors: []error{status.Error(codes.Unavailable, "broken pipe")}}
	reopenCalls := 0
	_, err := exec.RunTurnWithRetryAndWatchdog(context.Background(), first, "start", WatchdogTurnOptions{
		Reopen: func(context.Context, string) (runtime.Session, error) {
			reopenCalls++
			return nil, status.Error(codes.Unavailable, "transport is closing")
		},
	})
	if err == nil {
		t.Fatal("expected reopen exhaustion error")
	}
	if !strings.Contains(err.Error(), "reopen") {
		t.Fatalf("error = %v, want reopen context", err)
	}
	if reopenCalls != 2 {
		t.Fatalf("reopen calls = %d, want 2 (LifecycleRetries)", reopenCalls)
	}
	if len(*sleeps) != 2 {
		t.Fatalf("sleeps = %d, want 2", len(*sleeps))
	}
}

func TestResumeWithRetryReopensSessionAfterTransportFailure(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		err  error
	}{
		{name: "unavailable", err: status.Error(codes.Unavailable, "transport is closing")},
		{name: "forcibly closed", err: errors.New("An existing connection was forcibly closed by the remote host")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			exec, sleeps := newTransportRetryExecutor(t, 2, 1)
			recorder := &transportEventRecorder{}
			old := &transportTestSession{id: "sess-old", resumeErrors: []error{tc.err}}
			fresh := &transportTestSession{id: "sess-fresh"}
			var resumeIDs []string
			closeCalls := 0

			got, err := exec.resumeWithRetry(context.Background(), old, WatchdogTurnOptions{
				OnEvent: recorder.record,
				CloseSession: func(s runtime.Session) {
					closeCalls++
					_ = s.Close(context.Background())
				},
				Reopen: func(_ context.Context, resumeSessionID string) (runtime.Session, error) {
					resumeIDs = append(resumeIDs, resumeSessionID)
					return fresh, nil
				},
			})
			if err != nil {
				t.Fatalf("resumeWithRetry: %v", err)
			}
			if got != fresh {
				t.Fatalf("resumeWithRetry returned %p, want fresh session %p", got, fresh)
			}
			if len(resumeIDs) != 1 || resumeIDs[0] != "sess-old" {
				t.Fatalf("resume IDs = %v, want [sess-old]", resumeIDs)
			}
			if closeCalls != 1 {
				t.Fatalf("close calls = %d, want 1", closeCalls)
			}
			if len(*sleeps) != 1 {
				t.Fatalf("sleeps = %d, want 1", len(*sleeps))
			}
			if warnings := recorder.warnings(); len(warnings) != 1 {
				t.Fatalf("session warnings = %d, want 1: %+v", len(warnings), warnings)
			}
		})
	}
}

func TestRunTurnPermanentErrorsDoNotReopen(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		err  error
	}{
		{name: "authentication", err: &runtime.HarnessError{Category: runtime.ErrorCategoryAuthentication, Message: "bad token"}},
		{name: "invalid argument", err: status.Error(codes.InvalidArgument, "malformed request")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			exec, sleeps := newTransportRetryExecutor(t, 2, 5)
			sess := &transportTestSession{id: "sess-1", turnErrors: []error{tc.err}}
			reopenCalls := 0
			_, err := exec.RunTurnWithRetryAndWatchdog(context.Background(), sess, "start", WatchdogTurnOptions{
				Reopen: func(context.Context, string) (runtime.Session, error) {
					reopenCalls++
					return &transportTestSession{id: "unused"}, nil
				},
			})
			if !errors.Is(err, tc.err) {
				t.Fatalf("error = %v, want original %v", err, tc.err)
			}
			if reopenCalls != 0 {
				t.Fatalf("reopen calls = %d, want 0 for permanent error", reopenCalls)
			}
			if len(*sleeps) != 0 {
				t.Fatalf("sleeps = %v, want none", *sleeps)
			}
			turns, _, _, _ := sess.snapshot()
			if turns != 1 {
				t.Fatalf("turns = %d, want 1", turns)
			}
		})
	}
}

func TestResumeWithRetryPermanentErrorsDoNotReopen(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		err  error
	}{
		{name: "authentication", err: &runtime.HarnessError{Category: runtime.ErrorCategoryAuthentication, Message: "bad token"}},
		{name: "invalid argument", err: status.Error(codes.InvalidArgument, "malformed resume")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			exec, sleeps := newTransportRetryExecutor(t, 2, 2)
			sess := &transportTestSession{id: "sess-1", resumeErrors: []error{tc.err}}
			reopenCalls := 0
			got, err := exec.resumeWithRetry(context.Background(), sess, WatchdogTurnOptions{
				Reopen: func(context.Context, string) (runtime.Session, error) {
					reopenCalls++
					return &transportTestSession{id: "unused"}, nil
				},
			})
			if got != nil {
				t.Fatalf("resumeWithRetry returned %v, want nil", got)
			}
			if !errors.Is(err, tc.err) {
				t.Fatalf("error = %v, want original %v", err, tc.err)
			}
			if reopenCalls != 0 {
				t.Fatalf("reopen calls = %d, want 0 for permanent error", reopenCalls)
			}
			if len(*sleeps) != 0 {
				t.Fatalf("sleeps = %v, want none", *sleeps)
			}
			if _, _, resumeCalls, _ := sess.snapshot(); resumeCalls != 1 {
				t.Fatalf("resume calls = %d, want 1", resumeCalls)
			}
		})
	}
}

func TestRunTurnContextCancellationDuringBackoff(t *testing.T) {
	t.Parallel()

	exec, _ := newTransportRetryExecutor(t, 2, 2)
	ctx, cancel := context.WithCancel(context.Background())
	exec.Sleep = func(sleepCtx context.Context, _ time.Duration) error {
		cancel()
		<-sleepCtx.Done()
		return sleepCtx.Err()
	}
	sess := &transportTestSession{id: "sess-1", turnErrors: []error{status.Error(codes.Unavailable, "EOF")}}
	reopenCalls := 0
	_, err := exec.RunTurnWithRetryAndWatchdog(ctx, sess, "start", WatchdogTurnOptions{
		Reopen: func(context.Context, string) (runtime.Session, error) {
			reopenCalls++
			return &transportTestSession{id: "unused"}, nil
		},
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if reopenCalls != 0 {
		t.Fatalf("reopen calls = %d, want 0 after cancellation", reopenCalls)
	}
}

type transportTestOpener struct {
	mu       sync.Mutex
	configs  []runtime.SessionConfig
	next     runtime.Session
	caps     runtime.Capabilities
	openErrs []error
}

func (o *transportTestOpener) Capabilities(context.Context) (runtime.Capabilities, error) {
	return o.caps, nil
}

func (o *transportTestOpener) Open(_ context.Context, cfg runtime.SessionConfig) (runtime.Session, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.configs = append(o.configs, cfg)
	if len(o.openErrs) > 0 {
		err := o.openErrs[0]
		o.openErrs = o.openErrs[1:]
		if err != nil {
			return nil, err
		}
	}
	return o.next, nil
}

func TestSessionReopenerUsesLatestIDAndNotifiesOnlyOnChange(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name         string
		freshID      string
		wantCallback bool
	}{
		{name: "same id", freshID: "sess-1", wantCallback: false},
		{name: "new id", freshID: "sess-2", wantCallback: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			exec, _ := newTransportRetryExecutor(t, 2, 2)
			fresh := &transportTestSession{id: tc.freshID}
			opener := &transportTestOpener{next: fresh, caps: withV2TestCapabilities(runtime.Capabilities{HarnessName: "test"})}
			var active runtime.Session
			var opened string
			reopen := newSessionReopenerWithSummary(
				exec,
				opener,
				runtime.SessionConfig{SessionID: "stale", ResumeSessionID: "stale-resume"},
				func() string { return "" },
				func(sessionID string, _ runtime.Capabilities) { opened = sessionID },
				func(s runtime.Session) error { active = s; return nil },
			)
			got, err := reopen(context.Background(), "sess-1")
			if err != nil {
				t.Fatalf("reopen: %v", err)
			}
			if got != fresh || active != fresh {
				t.Fatalf("reopen returned %p active %p, want %p", got, active, fresh)
			}
			if len(opener.configs) != 1 {
				t.Fatalf("open configs = %d, want 1", len(opener.configs))
			}
			cfg := opener.configs[0]
			if cfg.SessionID != "" {
				t.Fatalf("SessionID = %q, want empty", cfg.SessionID)
			}
			if cfg.ResumeSessionID != "sess-1" {
				t.Fatalf("ResumeSessionID = %q, want sess-1", cfg.ResumeSessionID)
			}
			if tc.wantCallback && opened != tc.freshID {
				t.Fatalf("OnSessionOpened = %q, want %q", opened, tc.freshID)
			}
			if !tc.wantCallback && opened != "" {
				t.Fatalf("OnSessionOpened = %q, want no callback for unchanged ID", opened)
			}
		})
	}
}
