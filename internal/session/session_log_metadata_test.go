package session_test

import (
	"context"
	"sync"
	"testing"

	"github.com/lonegunmanb/sofa/internal/harness/runtime"
	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type eventCollector struct {
	mu     sync.Mutex
	events []runtime.Event
}

func (c *eventCollector) collect(ev runtime.Event) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.events = append(c.events, ev)
}

func (c *eventCollector) snapshot() []runtime.Event {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]runtime.Event, len(c.events))
	copy(out, c.events)
	return out
}

// TestRunWorkPhase_StampsSessionMetadata asserts every forwarded work event carries the configured
// role/round/model plus the opened session id.
func TestRunWorkPhase_StampsSessionMetadata(t *testing.T) {
	ctx := context.Background()
	collector := &eventCollector{}
	sess := newScriptedSession("work-1", runtime.SessionConfig{}, func(ctx context.Context, s *scriptedSession, _ string, emit func(runtime.Event)) (runtime.TurnSummary, error) {
		require.NotNil(t, emit)
		emit(runtime.Event{EventID: "w1", Kind: runtime.EventAssistantMessageDelta, Text: "hello"})
		emit(runtime.Event{EventID: "w2", Kind: runtime.EventToolShellOutput, Text: "out"})
		_, err := callHostTool(ctx, s.cfg, "tc-done", session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
		require.NoError(t, err)
		return runtime.TurnSummary{}, nil
	})
	opener := &scriptedOpener{openFn: func(_ context.Context, cfg runtime.SessionConfig, _ int) (runtime.Session, error) {
		sess.cfg = cfg
		return sess, nil
	}}

	_, err := session.RunWorkPhase(ctx, session.WorkSessionConfig{
		Opener:      opener,
		Prompt:      "work",
		OnEvent:     collector.collect,
		SessionRole: "worker",
		Round:       1,
		Model:       "gpt-work",
	})
	require.NoError(t, err)

	events := collector.snapshot()
	require.Len(t, events, 2)
	for _, ev := range events {
		assert.Equal(t, "worker", ev.SessionRole)
		assert.Equal(t, 1, ev.Round)
		assert.Equal(t, "gpt-work", ev.Model)
		assert.Equal(t, "work-1", ev.SessionID)
	}
}

// TestRunQCPhase_StampsSessionMetadata asserts QC events carry the QC role, QC round/model, and the
// QC session id.
func TestRunQCPhase_StampsSessionMetadata(t *testing.T) {
	ctx := context.Background()
	collector := &eventCollector{}
	sess := newScriptedSession("qc-1", runtime.SessionConfig{}, func(ctx context.Context, s *scriptedSession, _ string, emit func(runtime.Event)) (runtime.TurnSummary, error) {
		require.NotNil(t, emit)
		emit(runtime.Event{EventID: "q1", Kind: runtime.EventAssistantReasoningDelta, Text: "thinking"})
		_, err := callHostTool(ctx, s.cfg, "tc-pass", session.ToolSofaQCSubmitVerdict, map[string]any{"decision": "pass", "summary": "ok"})
		require.NoError(t, err)
		return runtime.TurnSummary{}, nil
	})
	opener := &scriptedOpener{openFn: func(_ context.Context, cfg runtime.SessionConfig, _ int) (runtime.Session, error) {
		sess.cfg = cfg
		return sess, nil
	}}
	ledger, err := session.NewQCLedger(map[string]string{"tests": "pass"})
	require.NoError(t, err)

	_, err = session.RunQCPhase(ctx, session.QCSessionConfig{
		Opener:      opener,
		Prompt:      "audit",
		Ledger:      ledger,
		OnEvent:     collector.collect,
		SessionRole: "qc",
		Round:       2,
		Model:       "gpt-qc",
	})
	require.NoError(t, err)

	events := collector.snapshot()
	require.Len(t, events, 1)
	assert.Equal(t, "qc", events[0].SessionRole)
	assert.Equal(t, 2, events[0].Round)
	assert.Equal(t, "gpt-qc", events[0].Model)
	assert.Equal(t, "qc-1", events[0].SessionID)
}

// TestRunWorkPhase_NoMetadataKeepsLegacyEvents asserts that omitting role/round/model leaves events
// byte-identical to the legacy shape (nothing stamped).
func TestRunWorkPhase_NoMetadataKeepsLegacyEvents(t *testing.T) {
	ctx := context.Background()
	collector := &eventCollector{}
	sess := newScriptedSession("work-legacy", runtime.SessionConfig{}, func(ctx context.Context, s *scriptedSession, _ string, emit func(runtime.Event)) (runtime.TurnSummary, error) {
		require.NotNil(t, emit)
		emit(runtime.Event{EventID: "l1", Kind: runtime.EventAssistantMessage, Text: "done"})
		_, err := callHostTool(ctx, s.cfg, "tc-legacy", session.ToolSofaCompleteWork, map[string]any{"summary": "done"})
		require.NoError(t, err)
		return runtime.TurnSummary{}, nil
	})
	opener := &scriptedOpener{openFn: func(_ context.Context, cfg runtime.SessionConfig, _ int) (runtime.Session, error) {
		sess.cfg = cfg
		return sess, nil
	}}

	_, err := session.RunWorkPhase(ctx, session.WorkSessionConfig{
		Opener:  opener,
		Prompt:  "work",
		OnEvent: collector.collect,
	})
	require.NoError(t, err)

	events := collector.snapshot()
	require.Len(t, events, 1)
	assert.Empty(t, events[0].SessionRole)
	assert.Zero(t, events[0].Round)
	assert.Empty(t, events[0].Model)
	assert.Empty(t, events[0].SessionID)
}
