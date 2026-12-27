package session

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// closeTestSession is a minimal runtime.Session double whose Close can block forever, fail, or
// succeed. It records whether Close was invoked so fast-close paths can be asserted.
type closeTestSession struct {
	id           string
	cfg          runtime.SessionConfig
	closeFn      func(ctx context.Context) error
	turnFn       func(ctx context.Context, cfg runtime.SessionConfig) (runtime.TurnSummary, error)
	closed       atomic.Bool
	closeStarted chan struct{}
	startOnce    sync.Once
}

func newCloseTestSession(id string) *closeTestSession {
	return &closeTestSession{id: id, closeStarted: make(chan struct{})}
}

func (s *closeTestSession) ID() string { return s.id }

func (s *closeTestSession) RunTurn(ctx context.Context, _ string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
	if s.turnFn == nil {
		return runtime.TurnSummary{TurnID: "turn-1", FinalContent: "done"}, nil
	}
	return s.turnFn(ctx, s.cfg)
}

func (s *closeTestSession) Abort(context.Context) error  { return nil }
func (s *closeTestSession) Resume(context.Context) error { return nil }
func (s *closeTestSession) Flush(context.Context) error  { return nil }

func (s *closeTestSession) ReadMCPResource(context.Context, string, string) ([]runtime.MCPResourceContent, error) {
	return nil, nil
}

func (s *closeTestSession) Close(ctx context.Context) error {
	s.startOnce.Do(func() { close(s.closeStarted) })
	s.closed.Store(true)
	if s.closeFn == nil {
		return nil
	}
	return s.closeFn(ctx)
}

// closeTestOpener returns a single pre-built session and hands it the assembled SessionConfig.
type closeTestOpener struct{ sess runtime.Session }

func (o *closeTestOpener) Capabilities(context.Context) (runtime.Capabilities, error) {
	return withV2TestCapabilities(runtime.Capabilities{HarnessName: "close-test"}), nil
}

func (o *closeTestOpener) Open(_ context.Context, cfg runtime.SessionConfig) (runtime.Session, error) {
	if s, ok := o.sess.(*closeTestSession); ok {
		s.cfg = cfg
	}
	return o.sess, nil
}

type closeEventRecorder struct {
	mu     sync.Mutex
	events []runtime.Event
}

func (r *closeEventRecorder) onEvent(ev runtime.Event) {
	r.mu.Lock()
	r.events = append(r.events, ev)
	r.mu.Unlock()
}

func (r *closeEventRecorder) warnings() []runtime.Event {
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

func invokeHostTool(t *testing.T, cfg runtime.SessionConfig, name string, args any) runtime.ToolOutput {
	t.Helper()
	raw, err := json.Marshal(args)
	require.NoError(t, err)
	h, ok := cfg.ToolHandlers[name]
	require.True(t, ok, "host tool %q must be mounted", name)
	out, err := h(context.Background(), runtime.ToolInvocation{ToolCallID: "call-" + name, ToolName: name, ArgumentsJSON: raw})
	require.NoError(t, err)
	return out
}

// --- Phase-level behavior ---

func TestRunWorkPhaseReturnsResultWhenCloseBlocks(t *testing.T) {
	release := make(chan struct{})
	defer close(release)

	sess := newCloseTestSession("work-blocked")
	sess.closeFn = func(context.Context) error { <-release; return nil }
	sess.turnFn = func(ctx context.Context, cfg runtime.SessionConfig) (runtime.TurnSummary, error) {
		require.Equal(t, runtime.HostToolResultSuccess, invokeHostTool(t, cfg, DefaultProtocolToolNames().Checkpoint, map[string]any{
			"completed":  []string{"implemented feature"},
			"next_steps": []string{"hand off to QC"},
		}).ResultType)
		require.Equal(t, runtime.HostToolResultSuccess, invokeHostTool(t, cfg, DefaultProtocolToolNames().Complete, map[string]any{
			"summary": "all done",
		}).ResultType)
		return runtime.TurnSummary{TurnID: "turn-1", FinalContent: "work complete"}, nil
	}

	rec := &closeEventRecorder{}
	start := time.Now()
	res, err := runGenericWorkPhase(context.Background(), GenericPhaseConfig{
		Opener:              &closeTestOpener{sess: sess},
		Prompt:              "implement feature",
		SessionCloseTimeout: 50 * time.Millisecond,
		OnEvent:             rec.onEvent,
		SessionRole:         "work",
		Round:               1,
		Model:               "test-model",
	})
	elapsed := time.Since(start)

	require.NoError(t, err, "a blocked close must never turn a successful Work phase into an error")
	assert.Equal(t, "work-blocked", res.SessionID)
	assert.Equal(t, OutcomeSucceeded, res.Outcome.Status)
	assert.NotEmpty(t, res.Diaries, "diaries recorded before close must be preserved")

	warns := rec.warnings()
	require.Len(t, warns, 1, "a timed-out close must emit exactly one warning")
	assert.Contains(t, warns[0].Text, "session close timed out")
	assert.Contains(t, warns[0].Text, "50ms")
	assert.Equal(t, "work", warns[0].SessionRole)
	assert.Equal(t, 1, warns[0].Round)
	assert.Equal(t, "test-model", warns[0].Model)
	assert.Equal(t, "work-blocked", warns[0].SessionID)
	assert.Less(t, elapsed, 500*time.Millisecond, "RunWorkPhase must not block on a wedged session close")
}

func TestRunGenericPhaseReturnsOutcomeWhenCloseBlocks(t *testing.T) {
	release := make(chan struct{})
	defer close(release)

	sess := newCloseTestSession("qc-blocked")
	sess.closeFn = func(context.Context) error { <-release; return nil }
	sess.turnFn = func(ctx context.Context, cfg runtime.SessionConfig) (runtime.TurnSummary, error) {
		out := invokeHostTool(t, cfg, "test_submit_verdict", map[string]any{
			"decision": "pass",
			"summary":  "no issues found",
		})
		require.Equal(t, runtime.HostToolResultSuccess, out.ResultType)
		return runtime.TurnSummary{TurnID: "qc-turn-1", FinalContent: "audit complete"}, nil
	}

	rec := &closeEventRecorder{}
	start := time.Now()
	res, err := RunGenericPhase(context.Background(), GenericPhaseConfig{
		Opener:                 &closeTestOpener{sess: sess},
		Prompt:                 "audit the change",
		SessionCloseTimeout:    50 * time.Millisecond,
		OnEvent:                rec.onEvent,
		SessionRole:            "qc",
		Round:                  2,
		Model:                  "qc-model",
		ReadOnly:               true,
		ReadOnlyCheckpointRole: true,
		Policy:                 SessionPolicy{ReviewOnly: true, SuppressDiarySummary: true},
		NativeTerminalTool:     "test_submit_verdict",
		BuildProtocolTools: func(gates *GateController) ([]runtime.HostToolSpec, map[string]runtime.ToolHandler) {
			specs := []runtime.HostToolSpec{{Name: "test_submit_verdict", RequiresNonHostDrain: true}}
			handlers := map[string]runtime.ToolHandler{
				"test_submit_verdict": gates.WrapHostTool("test_submit_verdict", HostToolHandoff, "", func(_ context.Context, _ runtime.ToolInvocation) (runtime.ToolOutput, error) {
					gates.CompleteRound(PhaseOutcome{Status: OutcomeSucceeded, Summary: "no issues found", Payload: "pass"})
					return modelAcceptedJSON(map[string]any{"accepted": true}), nil
				}),
			}
			gates.RegisterHostToolSpecs(specs)
			return specs, handlers
		},
	})
	elapsed := time.Since(start)

	require.NoError(t, err, "a blocked close must never turn a successful generic phase into an error")
	assert.Equal(t, "qc-blocked", res.SessionID)
	assert.Equal(t, "pass", res.Outcome.Payload)

	warns := rec.warnings()
	require.Len(t, warns, 1, "a timed-out close must emit exactly one warning")
	assert.Contains(t, warns[0].Text, "session close timed out")
	assert.Equal(t, "qc", warns[0].SessionRole)
	assert.Equal(t, 2, warns[0].Round)
	assert.Equal(t, "qc-model", warns[0].Model)
	assert.Less(t, elapsed, 500*time.Millisecond, "RunGenericPhase must not block on a wedged session close")
}

func TestRunWorkPhaseDefaultCloseTimeoutIsTenSeconds(t *testing.T) {
	sess := newCloseTestSession("work-fast")
	sess.turnFn = func(ctx context.Context, cfg runtime.SessionConfig) (runtime.TurnSummary, error) {
		require.Equal(t, runtime.HostToolResultSuccess, invokeHostTool(t, cfg, DefaultProtocolToolNames().Complete, map[string]any{
			"summary": "done",
		}).ResultType)
		return runtime.TurnSummary{FinalContent: "done"}, nil
	}

	rec := &closeEventRecorder{}
	start := time.Now()
	res, err := runGenericWorkPhase(context.Background(), GenericPhaseConfig{
		Opener:              &closeTestOpener{sess: sess},
		Prompt:              "quick work",
		SessionCloseTimeout: 0, // must fall back to the 10s default, not "unbounded"
		OnEvent:             rec.onEvent,
	})
	elapsed := time.Since(start)

	require.NoError(t, err)
	assert.Equal(t, OutcomeSucceeded, res.Outcome.Status)
	assert.True(t, sess.closed.Load(), "a fast close must still run")
	assert.Less(t, elapsed, 500*time.Millisecond)
	assert.Empty(t, rec.warnings(), "a clean close must not emit a warning")
}

func TestRunWorkPhaseNilOnEventIsSafeWithBlockedClose(t *testing.T) {
	release := make(chan struct{})
	defer close(release)

	sess := newCloseTestSession("work-nil-callback")
	sess.closeFn = func(context.Context) error { <-release; return nil }
	sess.turnFn = func(ctx context.Context, cfg runtime.SessionConfig) (runtime.TurnSummary, error) {
		require.Equal(t, runtime.HostToolResultSuccess, invokeHostTool(t, cfg, DefaultProtocolToolNames().Complete, map[string]any{
			"summary": "done",
		}).ResultType)
		return runtime.TurnSummary{FinalContent: "done"}, nil
	}

	start := time.Now()
	res, err := runGenericWorkPhase(context.Background(), GenericPhaseConfig{
		Opener:              &closeTestOpener{sess: sess},
		Prompt:              "work",
		SessionCloseTimeout: 30 * time.Millisecond,
		OnEvent:             nil, // nil callback must not panic on a close timeout
	})

	require.NoError(t, err)
	assert.Equal(t, OutcomeSucceeded, res.Outcome.Status)
	assert.Less(t, time.Since(start), 500*time.Millisecond)
}

// --- Direct helper contract ---

func TestCloseSessionBoundedNilSessionIsNoop(t *testing.T) {
	var events atomic.Int32
	done := make(chan struct{})
	go func() {
		defer close(done)
		closeSessionBounded(nil, time.Millisecond, func(runtime.Event) { events.Add(1) }, "work", 1, "m")
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("closeSessionBounded(nil) must return immediately")
	}
	assert.Zero(t, events.Load())
}

func TestCloseSessionBoundedNilCallbackIsSafe(t *testing.T) {
	sess := newCloseTestSession("nil-callback")

	done := make(chan struct{})
	go func() {
		defer close(done)
		closeSessionBounded(sess, 20*time.Millisecond, nil, "work", 1, "m")
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("closeSessionBounded must not block with a nil callback")
	}
	assert.True(t, sess.closed.Load(), "nil callback must not skip the close")
}

func TestCloseSessionBoundedTimeoutEmitsExactlyOneWarning(t *testing.T) {
	release := make(chan struct{})
	defer close(release)

	sess := newCloseTestSession("timeout")
	sess.closeFn = func(context.Context) error { <-release; return nil }

	var mu sync.Mutex
	var events []runtime.Event
	closeSessionBounded(sess, 20*time.Millisecond, func(ev runtime.Event) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	}, "qc", 3, "model-x")

	mu.Lock()
	got := append([]runtime.Event(nil), events...)
	mu.Unlock()

	require.Len(t, got, 1, "a timeout must emit exactly one warning")
	assert.Equal(t, runtime.EventSessionWarning, got[0].Kind)
	assert.Contains(t, got[0].Text, "session close timed out after 20ms")
	assert.Equal(t, "qc", got[0].SessionRole)
	assert.Equal(t, 3, got[0].Round)
	assert.Equal(t, "model-x", got[0].Model)
}

func TestCloseSessionBoundedErrorEmitsExactlyOneWarning(t *testing.T) {
	sess := newCloseTestSession("error")
	sess.closeFn = func(context.Context) error { return errors.New("socket closed") }

	var mu sync.Mutex
	var events []runtime.Event
	closeSessionBounded(sess, time.Second, func(ev runtime.Event) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	}, "work", 4, "model-y")

	mu.Lock()
	got := append([]runtime.Event(nil), events...)
	mu.Unlock()

	require.Len(t, got, 1, "a close error must emit exactly one warning")
	assert.Equal(t, runtime.EventSessionWarning, got[0].Kind)
	assert.Contains(t, got[0].Text, "session close failed")
	assert.Contains(t, got[0].Text, "socket closed")
	assert.Equal(t, "work", got[0].SessionRole)
	assert.Equal(t, 4, got[0].Round)
	assert.Equal(t, "model-y", got[0].Model)
}

func TestCloseSessionBoundedFastCloseEmitsNoWarning(t *testing.T) {
	sess := newCloseTestSession("fast")
	var events atomic.Int32

	closeSessionBounded(sess, time.Second, func(runtime.Event) { events.Add(1) }, "work", 1, "m")

	assert.True(t, sess.closed.Load())
	assert.Zero(t, events.Load(), "a clean close must not emit a warning")
}

// --- Phase-level close error, not just timeout ---

func TestRunWorkPhaseCloseErrorEmitsSingleWarningAndKeepsResult(t *testing.T) {
	sess := newCloseTestSession("work-close-error")
	sess.closeFn = func(context.Context) error { return errors.New("close boom") }
	sess.turnFn = func(ctx context.Context, cfg runtime.SessionConfig) (runtime.TurnSummary, error) {
		require.Equal(t, runtime.HostToolResultSuccess, invokeHostTool(t, cfg, DefaultProtocolToolNames().Complete, map[string]any{
			"summary": "done",
		}).ResultType)
		return runtime.TurnSummary{FinalContent: "done"}, nil
	}

	rec := &closeEventRecorder{}
	res, err := runGenericWorkPhase(context.Background(), GenericPhaseConfig{
		Opener:      &closeTestOpener{sess: sess},
		Prompt:      "work",
		OnEvent:     rec.onEvent,
		SessionRole: "work",
		Round:       5,
		Model:       "model-z",
	})

	require.NoError(t, err, "a failing close must not fail an already-successful phase")
	assert.Equal(t, "work-close-error", res.SessionID)
	assert.Equal(t, OutcomeSucceeded, res.Outcome.Status)

	warns := rec.warnings()
	require.Len(t, warns, 1, "a close error must emit exactly one warning")
	assert.Contains(t, warns[0].Text, "session close failed")
	assert.Contains(t, warns[0].Text, "close boom")
	assert.Equal(t, "work", warns[0].SessionRole)
	assert.Equal(t, 5, warns[0].Round)
	assert.Equal(t, "model-z", warns[0].Model)
}

func TestRunGenericPhaseCloseErrorKeepsOutcome(t *testing.T) {
	sess := newCloseTestSession("qc-close-error")
	sess.closeFn = func(context.Context) error { return errors.New("disconnect failed") }
	sess.turnFn = func(ctx context.Context, cfg runtime.SessionConfig) (runtime.TurnSummary, error) {
		require.Equal(t, runtime.HostToolResultSuccess, invokeHostTool(t, cfg, "test_submit_verdict", map[string]any{
			"decision": "pass",
			"summary":  "clean",
		}).ResultType)
		return runtime.TurnSummary{FinalContent: "done"}, nil
	}

	rec := &closeEventRecorder{}
	res, err := RunGenericPhase(context.Background(), GenericPhaseConfig{
		Opener:                 &closeTestOpener{sess: sess},
		Prompt:                 "audit",
		OnEvent:                rec.onEvent,
		ReadOnly:               true,
		ReadOnlyCheckpointRole: true,
		Policy:                 SessionPolicy{ReviewOnly: true, SuppressDiarySummary: true},
		NativeTerminalTool:     "test_submit_verdict",
		BuildProtocolTools: func(gates *GateController) ([]runtime.HostToolSpec, map[string]runtime.ToolHandler) {
			specs := []runtime.HostToolSpec{{Name: "test_submit_verdict", RequiresNonHostDrain: true}}
			handlers := map[string]runtime.ToolHandler{
				"test_submit_verdict": gates.WrapHostTool("test_submit_verdict", HostToolHandoff, "", func(_ context.Context, _ runtime.ToolInvocation) (runtime.ToolOutput, error) {
					gates.CompleteRound(PhaseOutcome{Status: OutcomeSucceeded, Summary: "clean", Payload: "pass"})
					return modelAcceptedJSON(map[string]any{"accepted": true}), nil
				}),
			}
			gates.RegisterHostToolSpecs(specs)
			return specs, handlers
		},
	})

	require.NoError(t, err)
	assert.Equal(t, "pass", res.Outcome.Payload)
	require.Len(t, rec.warnings(), 1)
	assert.Contains(t, rec.warnings()[0].Text, "session close failed")
}
