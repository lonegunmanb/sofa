package session

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/provider"
)

type issue129ScriptedStep struct {
	stall           bool
	warningInterval time.Duration
	events          []runtime.Event
	result          string
}

type issue129Session struct {
	id        string
	mu        sync.Mutex
	steps     []issue129ScriptedStep
	stepIdx   int
	resumeCnt int
	closed    bool
	abortCh   chan struct{}
	onResume  func()
}

func newIssue129Session(id string, steps []issue129ScriptedStep) *issue129Session {
	return &issue129Session{
		id:      id,
		steps:   steps,
		abortCh: make(chan struct{}, 4),
	}
}

func (s *issue129Session) ID() string { return s.id }

func (s *issue129Session) RunTurn(
	ctx context.Context,
	_ string,
	onEvent func(runtime.Event),
) (runtime.TurnSummary, error) {
	s.mu.Lock()
	var step issue129ScriptedStep
	if s.stepIdx < len(s.steps) {
		step = s.steps[s.stepIdx]
		s.stepIdx++
	} else {
		step = issue129ScriptedStep{result: "done"}
	}
	s.mu.Unlock()

	for _, ev := range step.events {
		if onEvent != nil {
			onEvent(ev)
		}
	}
	if step.stall {
		var ticks <-chan time.Time
		if step.warningInterval > 0 {
			ticker := time.NewTicker(step.warningInterval)
			defer ticker.Stop()
			ticks = ticker.C
		}
		for {
			select {
			case <-ctx.Done():
				return runtime.TurnSummary{}, ctx.Err()
			case <-s.abortCh:
				return runtime.TurnSummary{FinalContent: "aborted"}, nil
			case <-ticks:
				if onEvent != nil {
					onEvent(runtime.Event{
						Kind: runtime.EventSessionWarning,
						Text: "retrying after error: Connection failed: error sending request",
					})
				}
			}
		}
	}
	return runtime.TurnSummary{FinalContent: step.result}, nil
}

func (s *issue129Session) Abort(context.Context) error {
	select {
	case s.abortCh <- struct{}{}:
	default:
	}
	return nil
}

func (s *issue129Session) Resume(context.Context) error {
	s.mu.Lock()
	s.resumeCnt++
	fn := s.onResume
	s.mu.Unlock()
	if fn != nil {
		fn()
	}
	return nil
}

func (s *issue129Session) resumes() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.resumeCnt
}

func (s *issue129Session) ReadMCPResource(context.Context, string, string) ([]runtime.MCPResourceContent, error) {
	return nil, nil
}

func (s *issue129Session) Close(context.Context) error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	return nil
}

type issue129Opener struct {
	mu           sync.Mutex
	relaunches   int
	opens        int
	nextSessions []*issue129Session
}

func (o *issue129Opener) Capabilities(context.Context) (runtime.Capabilities, error) {
	return withV2TestCapabilities(runtime.Capabilities{}), nil
}

func (o *issue129Opener) Open(_ context.Context, cfg runtime.SessionConfig) (runtime.Session, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.opens++
	if len(o.nextSessions) > 0 {
		sess := o.nextSessions[0]
		o.nextSessions = o.nextSessions[1:]
		if sess.id == "" {
			sess.id = cfg.ResumeSessionID
		}
		return sess, nil
	}
	return newIssue129Session(cfg.ResumeSessionID, []issue129ScriptedStep{{result: "recovered"}}), nil
}

func (o *issue129Opener) Relaunch(context.Context) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.relaunches++
	return nil
}

func TestStallWatchdogEscalatesConsecutiveZeroProgressStallsToRelaunch_Issue129(t *testing.T) {
	initial := newIssue129Session("sess-issue129", []issue129ScriptedStep{
		{stall: true}, // attempt 0: stalls -> ResumeSession (attempt 1/3)
		{stall: true}, // attempt 1: zero progress, stalls -> escalate to Relaunch (attempt 2/3)
	})
	fresh := newIssue129Session("sess-issue129", []issue129ScriptedStep{
		{result: "recovered after relaunch"},
	})
	opener := &issue129Opener{nextSessions: []*issue129Session{fresh}}

	exec, err := NewRetryExecutor(provider.RetryPolicy{
		LifecycleRetries: 3,
		Interval:         time.Millisecond,
	})
	require.NoError(t, err)

	var log issue121EventLog
	reopen := newSessionReopenerWithSummary(exec, opener, runtime.SessionConfig{}, func() string { return "" }, nil, nil)
	summary, err := exec.RunTurnWithRetryAndWatchdog(context.Background(), initial, "start", WatchdogTurnOptions{
		StallTimeout:     30 * time.Millisecond,
		CheckInterval:    5 * time.Millisecond,
		AbortGracePeriod: 150 * time.Millisecond,
		OnEvent:          log.record,
		Reopen:           reopen,
	})
	require.NoError(t, err)
	require.Equal(t, "recovered after relaunch", summary.FinalContent)
	require.Equal(t, 1, initial.resumes(), "first stall should use ResumeSession")
	require.Equal(t, 1, opener.relaunches, "second consecutive zero-progress stall must escalate to plugin Relaunch")
	require.Equal(t, 1, opener.opens, "relaunch must reopen the session")

	var warnings []string
	for _, ev := range log.snapshot() {
		if ev.Kind == runtime.EventSessionWarning {
			warnings = append(warnings, ev.Text)
		}
	}
	require.True(t, containsSubstring(warnings, "recovering stalled turn (attempt 1/3): resuming session"), "warnings=%v", warnings)
	require.True(t, containsSubstring(warnings, "consecutive zero-progress stall (attempt 2/3): escalating to plugin relaunch"), "warnings=%v", warnings)
}

func TestStallWatchdogProgressBetweenStallsResetsEscalation_Issue129(t *testing.T) {
	sess := newIssue129Session("sess-issue129-progress", []issue129ScriptedStep{
		{stall: true}, // stall 1 -> ResumeSession
		{
			stall: true,
			events: []runtime.Event{
				{Kind: runtime.EventAssistantMessageDelta, Text: "making progress"},
			},
		}, // made real progress before stalling -> resets zero-progress counter, still ResumeSession
		{result: "finished without relaunch"},
	})
	opener := &issue129Opener{}

	exec, err := NewRetryExecutor(provider.RetryPolicy{
		LifecycleRetries: 3,
		Interval:         time.Millisecond,
	})
	require.NoError(t, err)

	reopen := newSessionReopenerWithSummary(exec, opener, runtime.SessionConfig{}, func() string { return "" }, nil, nil)
	summary, err := exec.RunTurnWithRetryAndWatchdog(context.Background(), sess, "start", WatchdogTurnOptions{
		StallTimeout:     30 * time.Millisecond,
		CheckInterval:    5 * time.Millisecond,
		AbortGracePeriod: 150 * time.Millisecond,
		Reopen:           reopen,
	})
	require.NoError(t, err)
	require.Equal(t, "finished without relaunch", summary.FinalContent)
	require.Equal(t, 2, sess.resumes(), "both stalls should use ResumeSession when real progress occurred between them")
	require.Equal(t, 0, opener.relaunches, "Relaunch must NOT be triggered when progress reset the counter")
}

func TestStallWatchdogNonProgressEventsDoNotResetEscalation_Issue129(t *testing.T) {
	initial := newIssue129Session("sess-issue129-nonprogress", []issue129ScriptedStep{
		{stall: true},
		{
			stall: true,
			events: []runtime.Event{
				{Kind: runtime.EventSessionWarning, Text: "transient notice"},
				{Kind: runtime.EventSessionIdle},
			},
		},
	})
	fresh := newIssue129Session("sess-issue129-nonprogress", []issue129ScriptedStep{
		{result: "relaunched"},
	})
	opener := &issue129Opener{nextSessions: []*issue129Session{fresh}}

	exec, err := NewRetryExecutor(provider.RetryPolicy{
		LifecycleRetries: 3,
		Interval:         time.Millisecond,
	})
	require.NoError(t, err)

	reopen := newSessionReopenerWithSummary(exec, opener, runtime.SessionConfig{}, func() string { return "" }, nil, nil)
	summary, err := exec.RunTurnWithRetryAndWatchdog(context.Background(), initial, "start", WatchdogTurnOptions{
		StallTimeout:     30 * time.Millisecond,
		CheckInterval:    5 * time.Millisecond,
		AbortGracePeriod: 150 * time.Millisecond,
		Reopen:           reopen,
	})
	require.NoError(t, err)
	require.Equal(t, "relaunched", summary.FinalContent)
	require.Equal(t, 1, initial.resumes())
	require.Equal(t, 1, opener.relaunches, "non-progress events must not reset consecutive zero-progress counter")
}

func TestStallWatchdogFallsBackToResumeWhenReopenUnavailable_Issue129(t *testing.T) {
	sess := newIssue129Session("sess-issue129-noreopen", []issue129ScriptedStep{
		{stall: true},
		{stall: true},
		{result: "resumed without reopen"},
	})
	exec, err := NewRetryExecutor(provider.RetryPolicy{
		LifecycleRetries: 3,
		Interval:         time.Millisecond,
	})
	require.NoError(t, err)

	summary, err := exec.RunTurnWithRetryAndWatchdog(context.Background(), sess, "start", WatchdogTurnOptions{
		StallTimeout:     30 * time.Millisecond,
		CheckInterval:    5 * time.Millisecond,
		AbortGracePeriod: 150 * time.Millisecond,
	})
	require.NoError(t, err)
	require.Equal(t, "resumed without reopen", summary.FinalContent)
	require.Equal(t, 2, sess.resumes(), "without Reopen support, watchdog must fall back gracefully to ResumeSession")
}

func containsSubstring(items []string, needle string) bool {
	for _, item := range items {
		if strings.Contains(item, needle) {
			return true
		}
	}
	return false
}
