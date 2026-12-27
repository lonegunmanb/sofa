package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	harnessspec "github.com/lonegunmanb/sofa/internal/harness/spec"
	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/model"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	nibexecutor "github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
)

const sidecar285dTask = "task-285d"

type sidecar285dOpenFunc func(context.Context, LiveSessionRecord) (SidecarSessionHandle, error)

func (f sidecar285dOpenFunc) Open(ctx context.Context, rec LiveSessionRecord) (SidecarSessionHandle, error) {
	return f(ctx, rec)
}

type sidecar285dSession struct {
	id     string
	closes atomic.Int32
	turn   func(context.Context, string, func(runtime.Event)) (runtime.TurnSummary, error)
}

func (s *sidecar285dSession) ID() string                  { return s.id }
func (s *sidecar285dSession) Close(context.Context) error { s.closes.Add(1); return nil }
func (s *sidecar285dSession) RunTurn(ctx context.Context, prompt string, emit func(runtime.Event)) (runtime.TurnSummary, error) {
	if s.turn != nil {
		return s.turn(ctx, prompt, emit)
	}
	return runtime.TurnSummary{FinalContent: "test answer"}, nil
}

func sidecar285dContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func sidecar285dReceive[T any](t *testing.T, ctx context.Context, ch <-chan T) T {
	t.Helper()
	select {
	case got := <-ch:
		return got
	case <-ctx.Done():
		t.Fatal("timed out waiting for sidecar synchronization")
	}
	var zero T
	return zero
}

func sidecar285dRegistry(t *testing.T, records ...LiveSessionRecord) *LiveSessionRegistry {
	t.Helper()
	reg := NewLiveSessionRegistry()
	for _, rec := range records {
		require.True(t, reg.Register(rec))
	}
	return reg
}

func sidecar285dRoles(t *testing.T) *LiveSessionRegistry {
	t.Helper()
	return sidecar285dRegistry(t,
		LiveSessionRecord{Role: SidecarRoleQC, SessionID: "source-qc", SupportsSessionFork: true},
		LiveSessionRecord{Role: SidecarRoleWork, SessionID: "source-work", SupportsSessionFork: true})
}

func sidecar285dAsk(role string) SidecarAskRequest {
	return SidecarAskRequest{RunID: "run-285d", NodeAddr: "worker.test", Epoch: 71, SessionRole: role, Question: "What changed?"}
}

func sidecar285dRegister(m *SidecarManager, ctx context.Context, taskID string, epoch int64, reg *LiveSessionRegistry, sec nibexecutor.SecretAccess) {
	m.RegisterTask(taskID, "run-285d", "worker.test", epoch, ctx, reg, sec)
}

func TestSidecar285dAdversarialLifecycle(t *testing.T) {
	// Probe 1: active ask interleaved with Get and a competing ask.
	// Probe 2: identical task ID reused at a later generation; another task shares run/node identity.
	// Probe 3: the harness spy independently records closure and the prompt it receives.
	// Probe 4: role and reset preemption, emit cancellation, and stale cleanup replay.
	// Probe 5: the executor suite below checks serialized Interact frames; the manager is in memory.
	t.Run("same_role_busy", func(t *testing.T) { testSidecar285dCompetingAsk(t, SidecarRoleWork, false) })
	t.Run("switch_role", func(t *testing.T) { testSidecar285dCompetingAsk(t, SidecarRoleQC, false) })
	t.Run("reset_same_role", func(t *testing.T) { testSidecar285dCompetingAsk(t, SidecarRoleWork, true) })
	t.Run("snapshot_generation", testSidecar285dSnapshot)
	t.Run("snapshot_active_turn", testSidecar285dActiveSnapshot)
	t.Run("emit_error_cancels_turn", testSidecar285dEmitFailure)
}

func testSidecar285dCompetingAsk(t *testing.T, role string, reset bool) {
	ctx := sidecar285dContext(t)
	entered, cancelled := make(chan struct{}), make(chan struct{})
	old := &sidecar285dSession{id: "old-fork", turn: func(turnCtx context.Context, _ string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
		close(entered)
		<-turnCtx.Done()
		close(cancelled)
		return runtime.TurnSummary{}, turnCtx.Err()
	}}
	next := &sidecar285dSession{id: "next-fork"}
	var opens atomic.Int32
	m := &SidecarManager{opener: sidecar285dOpenFunc(func(_ context.Context, rec LiveSessionRecord) (SidecarSessionHandle, error) {
		if opens.Add(1) == 1 {
			return old, nil
		}
		assert.Equal(t, role, rec.Role)
		assert.EqualValues(t, 1, old.closes.Load(), "old fork closed before refork")
		return next, nil
	})}
	sidecar285dRegister(m, ctx, sidecar285dTask, 71, sidecar285dRoles(t), secrets.NewEmpty())
	t.Cleanup(func() { m.UnregisterTask(sidecar285dTask) })
	oldDone := make(chan error, 1)
	go func() {
		_, err := m.AskStream(ctx, sidecar285dTask, sidecar285dAsk(SidecarRoleWork), func(SidecarEvent) error { return nil })
		oldDone <- err
	}()
	select {
	case err := <-oldDone:
		t.Fatalf("first turn returned before entering the harness: %v", err)
	case <-entered:
	case <-ctx.Done():
		t.Fatal("first turn never entered harness")
	}
	status, err := m.Get(ctx, sidecar285dTask)
	require.NoError(t, err)
	require.True(t, status.Running)
	require.Equal(t, old.ID(), status.SessionID)
	require.Len(t, status.Roles, 2)
	assert.Equal(t, []string{SidecarRoleWork, SidecarRoleQC}, []string{status.Roles[0].Role, status.Roles[1].Role})
	req := sidecar285dAsk(role)
	req.Reset = reset
	var frames []SidecarEvent
	resp, err := m.AskStream(ctx, sidecar285dTask, req, func(ev SidecarEvent) error { frames = append(frames, ev); return nil })
	if !reset && role == SidecarRoleWork {
		code, ok := SidecarErrorCode(err)
		require.True(t, ok, "expected coded busy error: %v", err)
		assert.Equal(t, SidecarErrorBusy, code)
		assert.Empty(t, frames)
		assert.EqualValues(t, 1, opens.Load())
		assert.Zero(t, old.closes.Load())
		select {
		case <-cancelled:
			t.Fatal("busy rejection cancelled the incumbent turn")
		default:
		}
		return
	}
	require.NoError(t, err)
	sidecar285dReceive(t, ctx, cancelled)
	_ = sidecar285dReceive(t, ctx, oldDone) // Wait for the incumbent to return.
	require.GreaterOrEqual(t, len(frames), 3)
	assert.Equal(t, SidecarEventSessionClosed, frames[0].Kind)
	assert.Equal(t, old.ID(), frames[0].SidecarSessionID)
	assert.Equal(t, SidecarEventTurnStarted, frames[1].Kind)
	assert.Equal(t, next.ID(), frames[1].SidecarSessionID)
	assert.Equal(t, role, resp.SourceRole)
	assert.Equal(t, frames[1].TurnID, resp.TurnID)
	assert.Equal(t, SidecarEventTurnCompleted, frames[len(frames)-1].Kind)
	assert.EqualValues(t, 1, old.closes.Load())
}

func testSidecar285dEmitFailure(t *testing.T) {
	ctx := sidecar285dContext(t)
	emitErr := errors.New("subscriber disconnected")
	cancelled := make(chan error, 1)
	session := &sidecar285dSession{id: "cancel-fork", turn: func(turnCtx context.Context, _ string, send func(runtime.Event)) (runtime.TurnSummary, error) {
		send(runtime.Event{Kind: runtime.EventAssistantMessageDelta, Text: strings.Repeat("x", 2*DefaultSidecarStreamHoldback)})
		select {
		case <-turnCtx.Done():
			cancelled <- turnCtx.Err()
		case <-ctx.Done():
			cancelled <- ctx.Err()
		}
		return runtime.TurnSummary{}, context.Canceled
	}}
	m := &SidecarManager{opener: sidecar285dOpenFunc(func(context.Context, LiveSessionRecord) (SidecarSessionHandle, error) { return session, nil })}
	sidecar285dRegister(m, ctx, sidecar285dTask, 71, sidecar285dRoles(t), secrets.NewEmpty())
	t.Cleanup(func() { m.UnregisterTask(sidecar285dTask) })
	done := make(chan error, 1)
	go func() {
		_, err := m.AskStream(ctx, sidecar285dTask, sidecar285dAsk(SidecarRoleWork), func(ev SidecarEvent) error {
			if ev.Kind == SidecarEventDelta {
				return emitErr
			}
			return nil
		})
		done <- err
	}()
	_ = sidecar285dReceive(t, ctx, done)
	require.ErrorIs(t, sidecar285dReceive(t, ctx, cancelled), context.Canceled)
	require.NoError(t, ctx.Err(), "emit failure must cancel the turn, not its parent")
	status, err := m.Get(ctx, sidecar285dTask)
	require.NoError(t, err)
	require.Len(t, status.Turns, 1)
	assert.Equal(t, SidecarTurnFailed, status.Turns[0].Status)
	assert.NotNil(t, status.Turns[0].CompletedAt)
}

func testSidecar285dSnapshot(t *testing.T) {
	ctx := sidecar285dContext(t)
	old, fresh, sibling := &sidecar285dSession{id: "old"}, &sidecar285dSession{id: "fresh"}, &sidecar285dSession{id: "sibling"}
	entered, cancelled := make(chan struct{}), make(chan struct{})
	old.turn = func(turnCtx context.Context, _ string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
		close(entered)
		<-turnCtx.Done()
		close(cancelled)
		return runtime.TurnSummary{}, turnCtx.Err()
	}
	forks := []*sidecar285dSession{old, fresh, sibling}
	var opened atomic.Int32
	m := &SidecarManager{opener: sidecar285dOpenFunc(func(context.Context, LiveSessionRecord) (SidecarSessionHandle, error) {
		return forks[int(opened.Add(1))-1], nil
	})}
	reg := sidecar285dRoles(t)
	t.Cleanup(func() { m.CloseAll(context.Background()) })
	req := sidecar285dAsk(SidecarRoleWork)
	sidecar285dRegister(m, ctx, sidecar285dTask, req.Epoch, reg, secrets.NewEmpty())
	emit := func(SidecarEvent) error { return nil }
	oldReq := req
	oldDone := make(chan error, 1)
	go func() {
		_, err := m.AskStream(ctx, sidecar285dTask, oldReq, emit)
		oldDone <- err
	}()
	select {
	case err := <-oldDone:
		t.Fatalf("old turn returned before snapshot: %v", err)
	case <-entered:
	case <-ctx.Done():
		t.Fatal("old turn never entered harness")
	}
	stale := m.SnapshotCleanup()
	require.NotNil(t, stale)
	m.UnregisterTask(sidecar285dTask)
	require.EqualValues(t, 1, old.closes.Load(), "unregister must synchronously close the fork")
	sidecar285dReceive(t, ctx, cancelled)
	_ = sidecar285dReceive(t, ctx, oldDone) // Wait for the incumbent to return.
	_, err := m.AskStream(ctx, sidecar285dTask, req, emit)
	code, ok := SidecarErrorCode(err)
	require.True(t, ok)
	require.Equal(t, SidecarErrorNodeNotRunning, code)
	req.Epoch++
	sidecar285dRegister(m, ctx, sidecar285dTask, req.Epoch, reg, secrets.NewEmpty())

	_, err = m.AskStream(ctx, sidecar285dTask, req, emit)
	require.NoError(t, err)
	matching := m.SnapshotCleanup()
	require.NotNil(t, matching)
	sidecar285dRegister(m, ctx, "other-task", req.Epoch, reg, secrets.NewEmpty())
	_, err = m.AskStream(ctx, "other-task", req, emit)
	require.NoError(t, err)
	assert.Zero(t, stale(ctx))
	assert.Zero(t, stale(ctx))
	for taskID, fork := range map[string]*sidecar285dSession{sidecar285dTask: fresh, "other-task": sibling} {
		status, err := m.Get(ctx, taskID)
		require.NoError(t, err)
		assert.Equal(t, fork.ID(), status.SessionID)
		assert.Zero(t, fork.closes.Load())
	}
	assert.Equal(t, 1, matching(ctx))
	assert.Zero(t, matching(ctx))
	assert.EqualValues(t, 1, fresh.closes.Load())
	assert.Zero(t, sibling.closes.Load())
	assert.Equal(t, 1, m.CloseAll(ctx))
	assert.Zero(t, m.CloseAll(ctx))
	assert.EqualValues(t, 1, fresh.closes.Load())
	assert.EqualValues(t, 1, sibling.closes.Load())
}

func testSidecar285dActiveSnapshot(t *testing.T) {
	caller := t.Context()
	watchdog := sidecar285dContext(t)
	entered := make(chan struct{})
	cancelled := make(chan error, 1)
	fork := &sidecar285dSession{id: "active-fork", turn: func(turnCtx context.Context, _ string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
		close(entered)
		<-turnCtx.Done()
		err := turnCtx.Err()
		cancelled <- err
		return runtime.TurnSummary{}, err
	}}
	m := &SidecarManager{opener: sidecar285dOpenFunc(func(context.Context, LiveSessionRecord) (SidecarSessionHandle, error) { return fork, nil })}
	reg := sidecar285dRoles(t)
	sidecar285dRegister(m, caller, sidecar285dTask, 71, reg, secrets.NewEmpty())
	t.Cleanup(func() { m.UnregisterTask(sidecar285dTask) })
	req := sidecar285dAsk(SidecarRoleWork)
	done := make(chan error, 1)
	go func() {
		_, err := m.AskStream(caller, sidecar285dTask, req, func(SidecarEvent) error { return nil })
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("active turn returned before entering the harness: %v", err)
	case <-entered:
	case <-watchdog.Done():
		t.Fatal("active turn never entered the harness")
	}
	cleanup := m.SnapshotCleanup()
	require.NotNil(t, cleanup)
	runCleanup := func() int {
		closed := make(chan int, 1)
		go func() { closed <- cleanup(watchdog) }()
		return sidecar285dReceive(t, watchdog, closed)
	}
	require.Equal(t, 1, runCleanup(), "matching snapshot must close the active fork")
	require.ErrorIs(t, sidecar285dReceive(t, watchdog, cancelled), context.Canceled, "snapshot must cancel RunTurn")
	_ = sidecar285dReceive(t, watchdog, done) // AskStream must exit before replay or unregister.
	require.NoError(t, caller.Err(), "the task and ask caller must still be live")
	require.NoError(t, watchdog.Err(), "the ask must exit before the watchdog expires")
	assert.Zero(t, runCleanup(), "replaying cleanup is idempotent")
	assert.EqualValues(t, 1, fork.closes.Load())
	m.UnregisterTask(sidecar285dTask)
	assert.EqualValues(t, 1, fork.closes.Load(), "unregister must not close an already cleaned fork")
}

func TestSidecar285dPromptRedactionAndProjectionOrdering(t *testing.T) {
	for _, tc := range []struct {
		name, prompt string
		fail         bool
	}{
		{name: "completed_with_LLMQuestion", prompt: "<mcp_agent_question>model-only wrapper</mcp_agent_question>"},
		{name: "failed_with_Question_fallback", fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) { testSidecar285dProjection(t, tc.prompt, tc.fail) })
	}
}

func testSidecar285dProjection(t *testing.T, prompt string, fail bool) {
	ctx := sidecar285dContext(t)
	const proxy, inline, reasoningSecret = "synthetic-proxy-token-285d", "z9!", "reasoning-split-secret-285d"
	sec := secrets.NewEmpty()
	sec.AddRedactionValues([]string{proxy, inline, reasoningSecret})
	t.Cleanup(sec.Clear)
	req := sidecar285dAsk(SidecarRoleWork)
	req.Question = "operator asks about " + proxy + " and " + inline
	req.LLMQuestion = prompt
	wantPrompt := prompt
	if wantPrompt == "" {
		wantPrompt = req.Question
	}
	rawAnswer := "prefix " + proxy + " suffix"
	wantAnswer := "prefix [REDACTED] suffix"
	wantReasoning := "thinking [REDACTED] done"
	var turnCalls atomic.Int32
	session := &sidecar285dSession{id: "projection-fork", turn: func(_ context.Context, got string, send func(runtime.Event)) (runtime.TurnSummary, error) {
		if turnCalls.Add(1) == 1 {
			assert.Equal(t, wantPrompt, got)
			send(runtime.Event{Kind: runtime.EventAssistantMessageDelta, Text: "prefix " + proxy[:12]})
			send(runtime.Event{Kind: runtime.EventAssistantReasoningDelta, Text: "thinking " + reasoningSecret[:11]})
			send(runtime.Event{Kind: runtime.EventAssistantMessageDelta, Text: proxy[12:] + " suffix"})
			send(runtime.Event{Kind: runtime.EventAssistantReasoningDelta, Text: reasoningSecret[11:] + " done"})
			send(runtime.Event{Kind: runtime.EventToolExecutionStart, ToolName: "tool-" + inline, ToolCallID: "call-1"})
			if fail {
				return runtime.TurnSummary{}, errors.New("harness failure " + inline)
			}
			return runtime.TurnSummary{FinalContent: rawAnswer}, nil
		}
		assert.Equal(t, "fresh model question", got)
		send(runtime.Event{Kind: runtime.EventAssistantMessageDelta, Text: "fresh answer"})
		send(runtime.Event{Kind: runtime.EventAssistantReasoningDelta, Text: "fresh reasoning"})
		return runtime.TurnSummary{FinalContent: "fresh answer"}, nil
	}}
	var opens atomic.Int32
	m := &SidecarManager{opener: sidecar285dOpenFunc(func(context.Context, LiveSessionRecord) (SidecarSessionHandle, error) {
		opens.Add(1)
		return session, nil
	})}
	sidecar285dRegister(m, ctx, sidecar285dTask, 71, sidecar285dRoles(t), sec)
	t.Cleanup(func() { m.UnregisterTask(sidecar285dTask) })
	type observation struct {
		ev     SidecarEvent
		status SidecarGetResponse
		err    error
	}
	var observed []observation
	done := make(chan error, 1)
	go func() {
		_, err := m.AskStream(ctx, sidecar285dTask, req, func(ev SidecarEvent) error {
			status, err := m.Get(ctx, sidecar285dTask)
			observed = append(observed, observation{ev, status, err})
			return nil
		})
		done <- err
	}()
	err := sidecar285dReceive(t, ctx, done)
	if !fail {
		require.NoError(t, err)
	}
	require.GreaterOrEqual(t, len(observed), 3)
	first, last := observed[0], observed[len(observed)-1]
	require.Equal(t, SidecarEventTurnStarted, first.ev.Kind)
	require.True(t, first.status.Running)
	require.Equal(t, session.ID(), first.status.SessionID)
	require.Len(t, first.status.Turns, 1)
	assert.Equal(t, SidecarTurnRunning, first.status.Turns[0].Status)
	assert.Nil(t, first.status.Turns[0].CompletedAt)
	assert.Equal(t, "operator asks about [REDACTED] and [REDACTED]", first.status.Turns[0].Question)
	require.NotEmpty(t, first.ev.TurnID)
	require.True(t, last.status.Running, "terminal record and reusable fork are visible together")
	assert.Equal(t, session.ID(), last.status.SessionID)
	assert.Equal(t, session.ID(), last.ev.SidecarSessionID)
	require.Len(t, last.status.Turns, 1)
	record := last.status.Turns[0]
	assert.Equal(t, session.ID(), record.SidecarSessionID)
	assert.Equal(t, first.ev.TurnID, last.ev.TurnID)
	assert.Equal(t, last.ev.TurnID, record.TurnID)
	assert.NotNil(t, record.CompletedAt)
	assert.Equal(t, first.status.Turns[0].Question, record.Question)
	if fail {
		assert.Equal(t, SidecarTurnFailed, record.Status)
		assert.Equal(t, SidecarEventTurnFailed, last.ev.Kind)
		assert.Contains(t, last.ev.Error, "harness failure [REDACTED]")
		assert.Contains(t, record.Error, "harness failure [REDACTED]")
	} else {
		assert.Equal(t, SidecarTurnCompleted, record.Status)
		assert.Equal(t, SidecarEventTurnCompleted, last.ev.Kind)
		assert.Equal(t, wantAnswer, record.Answer)
		assert.Equal(t, wantAnswer, last.ev.Text)
	}
	var deltas, reasoning strings.Builder
	var tools []string
	for _, item := range observed {
		require.NoError(t, item.err)
		if item.ev.Kind == SidecarEventDelta {
			deltas.WriteString(item.ev.Text)
		}
		if item.ev.Kind == SidecarEventReasoningDelta {
			reasoning.WriteString(item.ev.Text)
		}
		if item.ev.Kind == SidecarEventToolStart {
			tools = append(tools, item.ev.ToolName)
		}
		raw, err := json.Marshal(item.ev)
		require.NoError(t, err)
		assert.NotContains(t, string(raw), proxy)
		assert.NotContains(t, string(raw), inline)
		assert.NotContains(t, string(raw), reasoningSecret)
		assert.NotContains(t, string(raw), "model-only wrapper")
	}
	assert.Equal(t, []string{"tool-[REDACTED]"}, tools)
	assert.Equal(t, wantReasoning, reasoning.String())
	assert.Equal(t, wantAnswer, deltas.String(), "answer deltas are scrubbed before publication")
	testSidecar285dReusedProjection(t, ctx, m, req, session.ID(), record.TurnID)
	assert.EqualValues(t, 1, opens.Load(), "both turns must run in the original fork")
}

func testSidecar285dReusedProjection(t *testing.T, ctx context.Context, m *SidecarManager, req SidecarAskRequest, forkID, previousTurn string) {
	t.Helper()
	req.Question = "fresh question"
	req.LLMQuestion = "fresh model question"
	var answer, reasoning strings.Builder
	resp, err := m.AskStream(ctx, sidecar285dTask, req, func(ev SidecarEvent) error {
		switch ev.Kind {
		case SidecarEventDelta:
			answer.WriteString(ev.Text)
		case SidecarEventReasoningDelta:
			reasoning.WriteString(ev.Text)
		}
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, forkID, resp.SidecarSessionID)
	assert.NotEmpty(t, resp.TurnID)
	assert.NotEqual(t, previousTurn, resp.TurnID)
	assert.Equal(t, "fresh answer", answer.String())
	assert.Equal(t, "fresh reasoning", reasoning.String())
	final, err := m.Get(ctx, sidecar285dTask)
	require.NoError(t, err)
	assert.True(t, final.Running)
	assert.Equal(t, forkID, final.SessionID)
	m.UnregisterTask(sidecar285dTask)
	final, err = m.Get(ctx, sidecar285dTask)
	require.NoError(t, err)
	assert.False(t, final.Running, "unregister explicitly closes the reused fork")
	assert.NotEqual(t, forkID, final.SessionID)
}

func sidecar285dInteract(t *testing.T, e *SofaWorkerExecutor, taskID, method string, payload []byte) []nibexecutor.InteractEvent {
	t.Helper()
	var events []nibexecutor.InteractEvent
	err := e.Interact(sidecar285dContext(t), nibexecutor.InteractRequest{TaskID: taskID, Method: method, InteractionID: "sc-runner-test", Channel: "sidecar-sc-runner-test", PayloadJSON: payload}, func(ev nibexecutor.InteractEvent) error {
		events = append(events, ev)
		return nil
	})
	require.NoError(t, err)
	require.NotEmpty(t, events)
	for i, ev := range events {
		assert.Equal(t, "sc-runner-test", ev.InteractionID)
		assert.Equal(t, i == len(events)-1, ev.Terminal, "only the last event is terminal")
	}
	return events
}

// Find the manager after the real Interact probe has passed, without adding a production fixture stub.
func sidecar285dExecutorManager(t *testing.T, e nibexecutor.InteractiveExecutor) *SidecarManager {
	t.Helper()
	fixture, ok := e.(interface{ ensureSidecarManager() *SidecarManager })
	require.True(t, ok, `Interact implementation must expose its manager for fixture setup`)
	m := fixture.ensureSidecarManager()
	require.NotNil(t, m)
	return m
}

func sidecar285dJSON(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	require.NoError(t, err)
	return raw
}

func TestSofaWorker285dInteractAskGetReset(t *testing.T) {
	ctx := sidecar285dContext(t)
	e := &SofaWorkerExecutor{}
	// Exercise the public SPI before accessing the pending fixture seam.
	sidecar285dAssertRejected(t, sidecar285dInteract(t, e, sidecar285dTask, "unknown", nil), SidecarErrorInvalidArgument)
	m := sidecar285dExecutorManager(t, e)
	session := &sidecar285dSession{id: "wire-fork", turn: func(_ context.Context, prompt string, send func(runtime.Event)) (runtime.TurnSummary, error) {
		if prompt == "fail" {
			return runtime.TurnSummary{}, errors.New("wire harness failure")
		}
		send(runtime.Event{Kind: runtime.EventAssistantMessageDelta, Text: "wire answer"})
		send(runtime.Event{Kind: runtime.EventAssistantReasoningDelta, Text: "wire reasoning"})
		send(runtime.Event{Kind: runtime.EventToolExecutionStart, ToolCallID: "call-1", ToolName: "pwd"})
		send(runtime.Event{Kind: runtime.EventToolExecutionComplete, ToolCallID: "call-1", ToolName: "pwd"})
		return runtime.TurnSummary{FinalContent: "wire answer"}, nil
	}}
	m.opener = sidecar285dOpenFunc(func(context.Context, LiveSessionRecord) (SidecarSessionHandle, error) { return session, nil })
	sidecar285dRegister(m, ctx, sidecar285dTask, 71, sidecar285dRoles(t), secrets.NewEmpty())
	t.Cleanup(func() { m.UnregisterTask(sidecar285dTask) })
	req := sidecar285dAsk(SidecarRoleWork)
	events := sidecar285dInteract(t, e, sidecar285dTask, "ask", sidecar285dJSON(t, req))
	accepted := sidecar285dCheckAskFrames(t, events)
	req.Question = "fail"
	failure := sidecar285dInteract(t, e, sidecar285dTask, "ask", sidecar285dJSON(t, req))
	assert.Equal(t, "turn_started", failure[0].EventType)
	last := failure[len(failure)-1]
	assert.Equal(t, "failed", last.EventType)
	assert.NotEmpty(t, last.ErrorCode)
	assert.Contains(t, last.ErrorMessage, "wire harness failure")
	get := sidecar285dInteract(t, e, sidecar285dTask, "get", nil)
	require.Len(t, get, 1)
	assert.Equal(t, "completed", get[0].EventType)
	var status SidecarGetResponse
	require.NoError(t, json.Unmarshal(get[0].PayloadJSON, &status))
	require.Len(t, status.Turns, 2)
	assert.Equal(t, accepted.TurnID, status.Turns[0].TurnID)
	assert.Equal(t, SidecarTurnFailed, status.Turns[1].Status)
	assert.NotNil(t, status.Roles)
}

func TestSofaWorker285dInteractResetFrames(t *testing.T) {
	ctx := sidecar285dContext(t)
	e := &SofaWorkerExecutor{}
	sidecar285dAssertRejected(t, sidecar285dInteract(t, e, sidecar285dTask, "unknown", nil), SidecarErrorInvalidArgument)
	m := sidecar285dExecutorManager(t, e)
	session := &sidecar285dSession{id: "reset-fork"}
	m.opener = sidecar285dOpenFunc(func(context.Context, LiveSessionRecord) (SidecarSessionHandle, error) { return session, nil })
	sidecar285dRegister(m, ctx, sidecar285dTask, 71, sidecar285dRoles(t), secrets.NewEmpty())
	t.Cleanup(func() { m.UnregisterTask(sidecar285dTask) })
	sidecar285dInteract(t, e, sidecar285dTask, "ask", sidecar285dJSON(t, sidecar285dAsk(SidecarRoleWork)))
	reset := sidecar285dInteract(t, e, sidecar285dTask, "reset", nil)
	require.Len(t, reset, 2)
	assert.Equal(t, "session_closed", reset[0].EventType)
	var closed SidecarEvent
	require.NoError(t, json.Unmarshal(reset[0].PayloadJSON, &closed))
	assert.Equal(t, SidecarEventSessionClosed, closed.Kind)
	assert.Equal(t, session.ID(), closed.SidecarSessionID)
	assert.Equal(t, "completed", reset[1].EventType)
	var result SidecarResetResponse
	require.NoError(t, json.Unmarshal(reset[1].PayloadJSON, &result))
	assert.True(t, result.Closed)
	again := sidecar285dInteract(t, e, sidecar285dTask, "reset", nil)
	require.Len(t, again, 1)
	assert.Equal(t, "completed", again[0].EventType)
	require.NoError(t, json.Unmarshal(again[0].PayloadJSON, &result))
	assert.False(t, result.Closed)
	assert.EqualValues(t, 1, session.closes.Load())
}

func sidecar285dCheckAskFrames(t *testing.T, frames []nibexecutor.InteractEvent) SidecarAskResponse {
	t.Helper()
	require.Equal(t, "turn_started", frames[0].EventType)
	var started SidecarTurnStartedPayload
	require.NoError(t, json.Unmarshal(frames[0].PayloadJSON, &started))
	assert.Equal(t, SidecarEventTurnStarted, started.Event.Kind)
	assert.Equal(t, "wire-fork", started.Response.SidecarSessionID)
	assert.Equal(t, "source-work", started.Response.SourceSessionID)
	assert.Equal(t, SidecarRoleWork, started.Response.SourceRole)
	require.NotEmpty(t, started.Response.TurnID)
	assert.Equal(t, started.Response.TurnID, started.Event.TurnID)
	var delta, reasoning strings.Builder
	var toolKinds []string
	for _, frame := range frames[1 : len(frames)-1] {
		var ev SidecarEvent
		require.NoError(t, json.Unmarshal(frame.PayloadJSON, &ev))
		switch frame.EventType {
		case "delta":
			delta.WriteString(ev.Text)
		case "reasoning_delta":
			reasoning.WriteString(ev.Text)
		case "tool_event":
			toolKinds = append(toolKinds, ev.Kind)
			assert.Equal(t, "call-1", ev.ToolCallID)
		default:
			t.Errorf("unexpected ask event type %q", frame.EventType)
		}
	}
	assert.Equal(t, "wire answer", delta.String())
	assert.Equal(t, "wire reasoning", reasoning.String())
	assert.Equal(t, []string{SidecarEventToolStart, SidecarEventToolComplete}, toolKinds)
	last := frames[len(frames)-1]
	assert.Equal(t, "completed", last.EventType)
	var completed SidecarEvent
	require.NoError(t, json.Unmarshal(last.PayloadJSON, &completed))
	assert.Equal(t, SidecarEventTurnCompleted, completed.Kind)
	assert.Equal(t, started.Response.TurnID, completed.TurnID)
	assert.Equal(t, "wire answer", completed.Text)
	return started.Response
}

func sidecar285dAssertRejected(t *testing.T, events []nibexecutor.InteractEvent, code string) {
	t.Helper()
	require.Len(t, events, 1)
	assert.Equal(t, "rejected", events[0].EventType)
	assert.True(t, events[0].Terminal)
	assert.Equal(t, code, events[0].ErrorCode)
	assert.NotEmpty(t, events[0].ErrorMessage)
}

func TestSofaWorker285dInteractPreflightRejections(t *testing.T) {
	for _, tc := range []struct {
		name, method, code string
		payload            []byte
		registry           *LiveSessionRegistry
	}{
		{name: "unknown_method", method: "other", code: "INVALID_ARGUMENT"},
		{name: "malformed_payload", method: "ask", code: "INVALID_ARGUMENT", payload: []byte(`{`)},
		{name: "task_not_registered", method: "ask", code: "NODE_NOT_RUNNING"},
		{name: "session_not_found", method: "ask", code: "SESSION_NOT_FOUND", registry: NewLiveSessionRegistry()},
		{name: "fork_unsupported", method: "ask", code: "UNSUPPORTED_CAPABILITY", registry: sidecar285dRegistry(t, LiveSessionRecord{Role: SidecarRoleWork, SessionID: "no-fork"})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := &SofaWorkerExecutor{}
			ctx := sidecar285dContext(t)
			if tc.registry != nil {
				sidecar285dAssertRejected(t, sidecar285dInteract(t, e, sidecar285dTask, "other", nil), SidecarErrorInvalidArgument)
				m := sidecar285dExecutorManager(t, e)
				sidecar285dRegister(m, ctx, sidecar285dTask, 71, tc.registry, secrets.NewEmpty())
				t.Cleanup(func() { m.UnregisterTask(sidecar285dTask) })
			}
			payload := tc.payload
			if payload == nil {
				payload = sidecar285dJSON(t, sidecar285dAsk(SidecarRoleWork))
			}
			sidecar285dAssertRejected(t, sidecar285dInteract(t, e, sidecar285dTask, tc.method, payload), tc.code)
		})
	}
	t.Run("busy", testSofaWorker285dInteractBusy)
}

func testSofaWorker285dInteractBusy(t *testing.T) {
	ctx := sidecar285dContext(t)
	e := &SofaWorkerExecutor{}
	sidecar285dAssertRejected(t, sidecar285dInteract(t, e, sidecar285dTask, "other", nil), SidecarErrorInvalidArgument)
	m := sidecar285dExecutorManager(t, e)
	entered, release := make(chan struct{}), make(chan struct{})
	session := &sidecar285dSession{id: "busy-fork", turn: func(turnCtx context.Context, _ string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
		close(entered)
		select {
		case <-release:
			return runtime.TurnSummary{FinalContent: "still live"}, nil
		case <-turnCtx.Done():
			return runtime.TurnSummary{}, turnCtx.Err()
		}
	}}
	m.opener = sidecar285dOpenFunc(func(context.Context, LiveSessionRecord) (SidecarSessionHandle, error) { return session, nil })
	sidecar285dRegister(m, ctx, sidecar285dTask, 71, sidecar285dRoles(t), secrets.NewEmpty())
	t.Cleanup(func() { m.UnregisterTask(sidecar285dTask) })
	payload := sidecar285dJSON(t, sidecar285dAsk(SidecarRoleWork))
	done := make(chan error, 1)
	go func() {
		done <- e.Interact(ctx, nibexecutor.InteractRequest{TaskID: sidecar285dTask, InteractionID: "incumbent", Method: "ask", PayloadJSON: payload}, func(nibexecutor.InteractEvent) error { return nil })
	}()
	sidecar285dReceive(t, ctx, entered)
	sidecar285dAssertRejected(t, sidecar285dInteract(t, e, sidecar285dTask, "ask", payload), SidecarErrorBusy)
	close(release)
	require.NoError(t, sidecar285dReceive(t, ctx, done))
}

func TestSofaWorker285dInteractAskPreemptionWireOrder(t *testing.T) {
	for _, tc := range []struct {
		name  string
		role  string
		reset bool
	}{
		{name: "role_switch", role: SidecarRoleQC},
		{name: "reset", role: SidecarRoleWork, reset: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := sidecar285dContext(t)
			e := &SofaWorkerExecutor{}
			// Run the public Interact entrypoint before using the fixture seam.
			var probe []nibexecutor.InteractEvent
			err := e.Interact(ctx, nibexecutor.InteractRequest{TaskID: sidecar285dTask, Method: "unknown"}, func(ev nibexecutor.InteractEvent) error {
				probe = append(probe, ev)
				return nil
			})
			require.NoError(t, err)
			sidecar285dAssertRejected(t, probe, SidecarErrorInvalidArgument)
			m := sidecar285dExecutorManager(t, e)
			oldEntered := make(chan struct{})
			oldCancelled := make(chan struct{})
			closureFrames := make(chan nibexecutor.InteractEvent, 1)
			replacementObserved := make(chan nibexecutor.InteractEvent, 1)
			old := &sidecar285dSession{id: "wire-old-fork", turn: func(turnCtx context.Context, _ string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
				close(oldEntered)
				<-turnCtx.Done()
				close(oldCancelled)
				return runtime.TurnSummary{}, turnCtx.Err()
			}}
			next := &sidecar285dSession{id: "wire-next-fork"}
			var opens atomic.Int32
			m.opener = sidecar285dOpenFunc(func(context.Context, LiveSessionRecord) (SidecarSessionHandle, error) {
				if opens.Add(1) == 1 {
					return old, nil
				}
				// Inspect at opener entry; waiting here would hide a late closure.
				select {
				case frame := <-closureFrames:
					replacementObserved <- frame
				default:
					return nil, errors.New("replacement opener entered before session_closed was emitted")
				}
				return next, nil
			})
			sidecar285dRegister(m, ctx, sidecar285dTask, 71, sidecar285dRoles(t), secrets.NewEmpty())
			t.Cleanup(func() { m.UnregisterTask(sidecar285dTask) })
			oldReq := sidecar285dAsk(SidecarRoleWork)
			oldPayload := sidecar285dJSON(t, oldReq)
			oldEvents := make(chan []nibexecutor.InteractEvent, 1)
			go func() {
				var events []nibexecutor.InteractEvent
				err := e.Interact(ctx, nibexecutor.InteractRequest{TaskID: sidecar285dTask, Method: "ask", InteractionID: "old-wire", PayloadJSON: oldPayload}, func(ev nibexecutor.InteractEvent) error {
					events = append(events, ev)
					return nil
				})
				if err != nil {
					oldEvents <- nil
					return
				}
				oldEvents <- events
			}()
			select {
			case <-oldEntered:
			case <-oldEvents:
				t.Fatal("incumbent exited before reaching the harness")
			case <-ctx.Done():
				t.Fatal("old turn never entered")
			}
			newReq := sidecar285dAsk(tc.role)
			newReq.Reset = tc.reset
			newPayload := sidecar285dJSON(t, newReq)
			newEvents := make(chan []nibexecutor.InteractEvent, 1)
			go func() {
				var events []nibexecutor.InteractEvent
				err := e.Interact(ctx, nibexecutor.InteractRequest{TaskID: sidecar285dTask, Method: "ask", InteractionID: "new-wire", PayloadJSON: newPayload}, func(ev nibexecutor.InteractEvent) error {
					if ev.EventType == "session_closed" {
						select {
						case closureFrames <- ev:
						default:
							return errors.New("duplicate session_closed frame")
						}
					}
					events = append(events, ev)
					return nil
				})
				if err != nil {
					newEvents <- nil
					return
				}
				newEvents <- events
			}()
			frames := sidecar285dReceive(t, ctx, newEvents)
			require.GreaterOrEqual(t, len(frames), 3, "expected closure, replacement handshake and completion: %+v", frames)
			var firstClosed nibexecutor.InteractEvent
			select {
			case firstClosed = <-replacementObserved:
			default:
				t.Fatal("replacement opener did not observe session_closed first")
			}
			select {
			case <-oldCancelled:
			case <-ctx.Done():
				t.Fatal("preemption did not cancel old turn")
			}
			_ = sidecar285dReceive(t, ctx, oldEvents)
			assert.EqualValues(t, 2, opens.Load())
			assert.EqualValues(t, 1, old.closes.Load())
			sidecar285dAssertPreemptionFrames(t, frames, firstClosed, old.ID(), next.ID())
		})
	}
}

func sidecar285dAssertPreemptionFrames(t *testing.T, frames []nibexecutor.InteractEvent, closed nibexecutor.InteractEvent, oldID, nextID string) {
	t.Helper()
	assert.Equal(t, frames[0], closed)
	assert.Equal(t, "session_closed", closed.EventType)
	var closedEvent SidecarEvent
	require.NoError(t, json.Unmarshal(closed.PayloadJSON, &closedEvent))
	assert.Equal(t, SidecarEventSessionClosed, closedEvent.Kind)
	assert.Equal(t, oldID, closedEvent.SidecarSessionID)
	require.Equal(t, "turn_started", frames[1].EventType)
	var started SidecarTurnStartedPayload
	require.NoError(t, json.Unmarshal(frames[1].PayloadJSON, &started))
	assert.Equal(t, nextID, started.Response.SidecarSessionID)
	assert.Equal(t, nextID, started.Event.SidecarSessionID)
	assert.Equal(t, "completed", frames[len(frames)-1].EventType)
	for i, frame := range frames {
		assert.Equal(t, "new-wire", frame.InteractionID)
		assert.Equal(t, i == len(frames)-1, frame.Terminal)
		if i > 0 {
			assert.NotEqual(t, "session_closed", frame.EventType)
		}
	}
}

const (
	sidecar285dExecuteTask = "task-execute-interact"
	sidecar285dExecuteRun  = "run-execute-interact"
	sidecar285dExecuteNode = "worker.execute"
	sidecar285dMainSession = "live-work-execute"
	sidecar285dGeneration  = 7
)

type sidecar285dExecuteRuntime struct {
	outcomeEventRuntime
	sessions *nibexecutor.SessionRegistry
}

func (r *sidecar285dExecuteRuntime) Sessions() nibexecutor.SessionManager { return r.sessions }
func (*sidecar285dExecuteRuntime) Events() nibexecutor.EventSink          { return nil }

func sidecar285dExecuteFixture(t *testing.T, entered chan<- struct{}) *SofaWorkerExecutor {
	t.Helper()
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	main := &sidecarFakeSession{id: sidecar285dMainSession, onTurn: func(ctx context.Context, _ runtime.SessionConfig) (runtime.TurnSummary, error) {
		close(entered) // The work hook has already registered this session.
		<-ctx.Done()
		return runtime.TurnSummary{}, ctx.Err()
	}}
	return &SofaWorkerExecutor{
		GitAdapter:    &roundDisciplineGitAdapter{},
		BlobStore:     store,
		SandboxEngine: &sandboxruntime.HostEngine{},
		SessionLauncher: &sidecarRecordingLauncher{opener: &sidecarFakeOpener{
			caps: V2TestCapabilitiesForTest(runtime.Capabilities{HarnessName: "claude", SupportsSessionFork: true}),
			sess: main,
		}},
	}
}

func sidecar285dAssignment(t *testing.T, epoch uint64) nibexecutor.AssignedTask {
	t.Helper()
	task := nibexecutor.AssignedTask{
		TaskID: sidecar285dExecuteTask, Generation: sidecar285dGeneration, Attempt: 1, LeaseID: "lease-execute-interact",
		Spec: model.TaskSpec{TaskID: sidecar285dExecuteTask, Executor: SofaWorkerExecutorName, Generation: sidecar285dGeneration},
	}
	req := NodeExecutionRequest{
		RunID: sidecar285dExecuteRun, NodeAddr: sidecar285dExecuteNode, Epoch: epoch,
		RepoURL: "https://example.invalid/repo.git", BasedSource: "main", TempRoot: t.TempDir(),
		Sandboxes: map[string]sandboxspec.SandboxConfig{"sandbox.local": {Runtime: sandboxspec.HostRuntime}},
		Harnesses: map[string]harnessspec.HarnessConfig{"harness.h": {Name: "claude"}},
		Worker: workerspec.Config{
			Sandbox: cty.ObjectVal(map[string]cty.Value{"address": cty.StringVal("sandbox.local")}),
			Harness: cty.ObjectVal(map[string]cty.Value{"address": cty.StringVal("harness.h")}),
			Model:   "test-model", SystemPrompt: cty.StringVal("system"), Prompt: cty.StringVal("work"),
		},
	}
	raw, err := EncodeSofaWorkerTaskPayload(NewSofaWorkerTaskPayload(task, req))
	require.NoError(t, err)
	if epoch == 0 {
		var payload map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(raw, &payload))
		delete(payload, "epoch")
		raw = sidecar285dJSON(t, payload)
	}
	task.Spec.Payload = raw
	return task
}

func TestSofaWorker285dExecuteWiresLiveSessionInteract(t *testing.T) {
	t.Run("explicit_epoch", func(t *testing.T) { testSidecar285dExecuteInteract(t, 71, 71) })
	t.Run("omitted_epoch_uses_generation", func(t *testing.T) { testSidecar285dExecuteInteract(t, 0, sidecar285dGeneration) })
}

func testSidecar285dExecuteInteract(t *testing.T, epoch uint64, eventEpoch int64) {
	t.Helper()
	ctx := sidecar285dContext(t)
	entered := make(chan struct{})
	e := sidecar285dExecuteFixture(t, entered)
	rt := &sidecar285dExecuteRuntime{sessions: nibexecutor.NewSessionRegistry()}
	_, err := rt.sessions.Resolve(SidecarRoleWork)
	require.ErrorIs(t, err, nibexecutor.ErrSessionNotFound)
	fork := &sidecar285dSession{id: "execute-sidecar-fork"}
	opened := make(chan LiveSessionRecord, 1)
	opener := sidecar285dOpenFunc(func(_ context.Context, source LiveSessionRecord) (SidecarSessionHandle, error) {
		select {
		case opened <- source:
			return fork, nil
		default:
			return nil, errors.New("unexpected second fork")
		}
	})
	// The blueprint's opener field is outside this test author's write scope.
	field := reflect.ValueOf(e).Elem().FieldByName("SidecarOpener")
	if field.IsValid() {
		field.Set(reflect.ValueOf(opener))
	}
	task := sidecar285dAssignment(t, epoch)
	execCtx, cancel := context.WithCancel(ctx)
	var execErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, execErr = e.Execute(execCtx, task, rt)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("Execute did not exit during fixture cleanup")
		}
	})
	// Leave the ask epoch absent so the event identity comes from task registration.
	payload := []byte(`{"question":"live session question","session_role":"work"}`)
	select {
	case <-entered:
	case <-done:
		t.Fatalf("Execute returned before opening the work session: %v", execErr)
	case <-ctx.Done():
		t.Fatal("Execute never reached the work harness")
	}
	registered, err := rt.sessions.Resolve(SidecarRoleWork)
	require.NoError(t, err)
	require.Equal(t, sidecar285dMainSession, registered.SessionID)
	require.True(t, registered.SupportsSessionFork)
	events := sidecar285dInteract(t, e, task.TaskID, "ask", payload)
	require.True(t, field.IsValid(), "the production executor must expose its opener injection")
	sidecar285dAssertExecuteEvents(t, ctx, events, opened, fork.ID(), eventEpoch)
	assert.Zero(t, fork.closes.Load(), "settling the sidecar turn keeps the fork open")
	cancel()
	sidecar285dReceive(t, ctx, done)
	require.ErrorIs(t, execErr, context.Canceled)
	require.EqualValues(t, 1, fork.closes.Load(), "Execute teardown synchronously closes the fork")
	sidecar285dAssertRejected(t, sidecar285dInteract(t, e, task.TaskID, "ask", payload), SidecarErrorNodeNotRunning)
}

func sidecar285dAssertExecuteEvents(t *testing.T, ctx context.Context, events []nibexecutor.InteractEvent, opened <-chan LiveSessionRecord, forkID string, epoch int64) {
	t.Helper()
	require.Equal(t, "turn_started", events[0].EventType, "live assignment should accept the ask: %+v", events[0])
	source := sidecar285dReceive(t, ctx, opened)
	assert.Equal(t, sidecar285dMainSession, source.SessionID)
	assert.Equal(t, SidecarRoleWork, source.Role)
	assert.True(t, source.SupportsSessionFork)
	var started SidecarTurnStartedPayload
	require.NoError(t, json.Unmarshal(events[0].PayloadJSON, &started))
	assert.Equal(t, forkID, started.Response.SidecarSessionID)
	assert.Equal(t, sidecar285dMainSession, started.Response.SourceSessionID)
	assert.Equal(t, SidecarRoleWork, started.Response.SourceRole)
	require.NotEmpty(t, started.Response.TurnID)
	assert.Equal(t, started.Response.TurnID, started.Event.TurnID)
	assert.Equal(t, forkID, started.Event.SidecarSessionID)
	assert.Equal(t, sidecar285dMainSession, started.Event.SourceSessionID)
	assert.Equal(t, SidecarRoleWork, started.Event.SourceRole)
	assert.Equal(t, sidecar285dExecuteRun, started.Event.RunID)
	assert.Equal(t, sidecar285dExecuteNode, started.Event.NodeAddr)
	assert.Equal(t, epoch, started.Event.Epoch)
	assert.Equal(t, "completed", events[len(events)-1].EventType)
}

type sidecar285dEventSink struct {
	mu     sync.Mutex
	events []SidecarEvent
}

func (s *sidecar285dEventSink) EmitSidecarEvent(_ context.Context, event SidecarEvent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, event)
	return nil
}

func (s *sidecar285dEventSink) snapshot() []SidecarEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]SidecarEvent(nil), s.events...)
}

func TestSidecar285dQC001ForkWindowPreemptible(t *testing.T) {
	t.Run("second_work_ask_busy", testQC001BusyDuringFork)
	t.Run("reset_ask_cancels_fork", func(t *testing.T) { testQC001PreemptDuringFork(t, "reset_ask") })
	t.Run("role_switch_cancels_fork", func(t *testing.T) { testQC001PreemptDuringFork(t, "role_switch") })
	t.Run("delete_cancels_fork", func(t *testing.T) { testQC001PreemptDuringFork(t, "delete") })
}

func testQC001BusyDuringFork(t *testing.T) {
	ctx := sidecar285dContext(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	first := &sidecar285dSession{id: "qc001-first"}
	var opens atomic.Int32
	m := &SidecarManager{opener: sidecar285dOpenFunc(func(openCtx context.Context, _ LiveSessionRecord) (SidecarSessionHandle, error) {
		if opens.Add(1) == 1 {
			close(entered)
			select {
			case <-openCtx.Done():
				return nil, openCtx.Err()
			case <-release:
				return first, nil
			}
		}
		return nil, errors.New("unexpected second open")
	})}
	sidecar285dRegister(m, ctx, sidecar285dTask, 71, sidecar285dRoles(t), secrets.NewEmpty())
	t.Cleanup(func() { m.UnregisterTask(sidecar285dTask) })
	firstDone := make(chan error, 1)
	go func() {
		_, err := m.AskStream(ctx, sidecar285dTask, sidecar285dAsk(SidecarRoleWork), func(SidecarEvent) error { return nil })
		firstDone <- err
	}()
	sidecar285dReceive(t, ctx, entered)
	_, err := m.AskStream(ctx, sidecar285dTask, sidecar285dAsk(SidecarRoleWork), func(SidecarEvent) error { return nil })
	code, ok := SidecarErrorCode(err)
	require.True(t, ok, "expected coded busy error while the first fork is in flight: %v", err)
	assert.Equal(t, SidecarErrorBusy, code)
	close(release)
	require.NoError(t, sidecar285dReceive(t, ctx, firstDone))
	status, err := m.Get(ctx, sidecar285dTask)
	require.NoError(t, err)
	assert.True(t, status.Running)
	assert.Equal(t, first.ID(), status.SessionID)
	assert.EqualValues(t, 1, opens.Load())
	assert.Zero(t, first.closes.Load())
}

func testQC001PreemptDuringFork(t *testing.T, mode string) {
	ctx := sidecar285dContext(t)
	entered := make(chan struct{})
	openCanceled := make(chan error, 1)
	release := make(chan struct{})
	first := &sidecar285dSession{id: "qc001-stale"}
	next := &sidecar285dSession{id: "qc001-winner"}
	var opens atomic.Int32
	var firstStarted atomic.Bool
	m := &SidecarManager{opener: sidecar285dOpenFunc(func(openCtx context.Context, _ LiveSessionRecord) (SidecarSessionHandle, error) {
		if opens.Add(1) == 1 {
			close(entered)
			select {
			case <-openCtx.Done():
				openCanceled <- openCtx.Err()
				return nil, openCtx.Err()
			case <-release:
				return first, nil
			}
		}
		return next, nil
	})}
	sidecar285dRegister(m, ctx, sidecar285dTask, 71, sidecar285dRoles(t), secrets.NewEmpty())
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
		m.UnregisterTask(sidecar285dTask)
	})
	firstFrames := make(chan []SidecarEvent, 1)
	firstDone := make(chan error, 1)
	go func() {
		var frames []SidecarEvent
		_, err := m.AskStream(ctx, sidecar285dTask, sidecar285dAsk(SidecarRoleWork), func(ev SidecarEvent) error {
			if ev.Kind == SidecarEventTurnStarted {
				firstStarted.Store(true)
			}
			frames = append(frames, ev)
			return nil
		})
		firstFrames <- frames
		firstDone <- err
	}()
	sidecar285dReceive(t, ctx, entered)
	switch mode {
	case "reset_ask":
		req := sidecar285dAsk(SidecarRoleWork)
		req.Reset = true
		_, err := m.AskStream(ctx, sidecar285dTask, req, func(SidecarEvent) error { return nil })
		require.NoError(t, err)
	case "role_switch":
		_, err := m.AskStream(ctx, sidecar285dTask, sidecar285dAsk(SidecarRoleQC), func(SidecarEvent) error { return nil })
		require.NoError(t, err)
	case "delete":
		resp, err := m.Reset(ctx, sidecar285dTask)
		require.NoError(t, err)
		assert.False(t, resp.Closed)
	}
	select {
	case err := <-openCanceled:
		require.ErrorIs(t, err, context.Canceled)
	case <-ctx.Done():
		t.Fatal("preemption did not cancel the in-flight fork")
	}
	firstErr := sidecar285dReceive(t, ctx, firstDone)
	require.Error(t, firstErr)
	assert.False(t, firstStarted.Load(), "a canceled in-flight fork must not emit turn_started")
	assert.Empty(t, sidecar285dReceive(t, ctx, firstFrames))
	assert.Zero(t, first.closes.Load(), "the stale fork was never attached")
	status, err := m.Get(ctx, sidecar285dTask)
	require.NoError(t, err)
	if mode == "delete" {
		assert.False(t, status.Running)
		_, err = m.AskStream(ctx, sidecar285dTask, sidecar285dAsk(SidecarRoleWork), func(SidecarEvent) error { return nil })
		require.NoError(t, err)
		status, err = m.Get(ctx, sidecar285dTask)
		require.NoError(t, err)
	}
	assert.True(t, status.Running)
	assert.Equal(t, next.ID(), status.SessionID)
	assert.EqualValues(t, 2, opens.Load())
	assert.Zero(t, next.closes.Load())
}

func TestSidecar285dQC002InteractionContextCancellation(t *testing.T) {
	t.Run("cancel_during_fork", testQC002CancelDuringFork)
	t.Run("cancel_during_turn", testQC002CancelDuringTurn)
}

func testQC002CancelDuringFork(t *testing.T) {
	watchdog := sidecar285dContext(t)
	taskCtx, taskCancel := context.WithCancel(t.Context())
	defer taskCancel()
	askCtx, askCancel := context.WithCancel(t.Context())
	defer askCancel()
	entered := make(chan struct{})
	openCanceled := make(chan error, 1)
	next := &sidecar285dSession{id: "qc002-next"}
	var opens atomic.Int32
	m := &SidecarManager{opener: sidecar285dOpenFunc(func(openCtx context.Context, _ LiveSessionRecord) (SidecarSessionHandle, error) {
		if opens.Add(1) == 1 {
			close(entered)
			<-openCtx.Done()
			openCanceled <- openCtx.Err()
			return nil, openCtx.Err()
		}
		return next, nil
	})}
	sidecar285dRegister(m, taskCtx, sidecar285dTask, 71, sidecar285dRoles(t), secrets.NewEmpty())
	t.Cleanup(func() { m.UnregisterTask(sidecar285dTask) })
	var frames []SidecarEvent
	done := make(chan error, 1)
	go func() {
		_, err := m.AskStream(askCtx, sidecar285dTask, sidecar285dAsk(SidecarRoleWork), func(ev SidecarEvent) error {
			frames = append(frames, ev)
			return nil
		})
		done <- err
	}()
	sidecar285dReceive(t, watchdog, entered)
	askCancel()
	require.ErrorIs(t, sidecar285dReceive(t, watchdog, openCanceled), context.Canceled)
	require.Error(t, sidecar285dReceive(t, watchdog, done))
	assert.Empty(t, frames, "cancelled fork must not emit turn_started")
	require.NoError(t, taskCtx.Err(), "task context must remain live")
	status, err := m.Get(t.Context(), sidecar285dTask)
	require.NoError(t, err)
	assert.False(t, status.Running)
	_, err = m.AskStream(t.Context(), sidecar285dTask, sidecar285dAsk(SidecarRoleWork), func(SidecarEvent) error { return nil })
	require.NoError(t, err)
	status, err = m.Get(t.Context(), sidecar285dTask)
	require.NoError(t, err)
	assert.True(t, status.Running)
	assert.Equal(t, next.ID(), status.SessionID)
}

func testQC002CancelDuringTurn(t *testing.T) {
	watchdog := sidecar285dContext(t)
	taskCtx, taskCancel := context.WithCancel(t.Context())
	defer taskCancel()
	askCtx, askCancel := context.WithCancel(t.Context())
	defer askCancel()
	turnEntered := make(chan struct{})
	turnCanceled := make(chan error, 1)
	var turns atomic.Int32
	fork := &sidecar285dSession{id: "qc002-turn-fork", turn: func(turnCtx context.Context, _ string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
		if turns.Add(1) == 1 {
			close(turnEntered)
			<-turnCtx.Done()
			turnCanceled <- turnCtx.Err()
			return runtime.TurnSummary{}, turnCtx.Err()
		}
		return runtime.TurnSummary{FinalContent: "after cancel"}, nil
	}}
	m := &SidecarManager{opener: sidecar285dOpenFunc(func(context.Context, LiveSessionRecord) (SidecarSessionHandle, error) { return fork, nil })}
	sidecar285dRegister(m, taskCtx, sidecar285dTask, 71, sidecar285dRoles(t), secrets.NewEmpty())
	t.Cleanup(func() { m.UnregisterTask(sidecar285dTask) })
	var started atomic.Bool
	done := make(chan error, 1)
	go func() {
		_, err := m.AskStream(askCtx, sidecar285dTask, sidecar285dAsk(SidecarRoleWork), func(ev SidecarEvent) error {
			if ev.Kind == SidecarEventTurnStarted {
				started.Store(true)
			}
			return nil
		})
		done <- err
	}()
	sidecar285dReceive(t, watchdog, turnEntered)
	require.True(t, started.Load())
	askCancel()
	require.ErrorIs(t, sidecar285dReceive(t, watchdog, turnCanceled), context.Canceled)
	_ = sidecar285dReceive(t, watchdog, done)
	require.NoError(t, taskCtx.Err(), "task context must remain live")
	_, err := m.AskStream(t.Context(), sidecar285dTask, sidecar285dAsk(SidecarRoleWork), func(SidecarEvent) error { return nil })
	require.NoError(t, err)
}

func TestSidecar285dQC004ProxyWrapperRedaction(t *testing.T) {
	t.Run("stream_and_history", testQC004StreamAndHistory)
	t.Run("opener_diagnostic", testQC004OpenerDiagnostic)
}

func testQC004StreamAndHistory(t *testing.T) {
	ctx := sidecar285dContext(t)
	const baseSecret = "synthetic-base-secret-qc004"
	const proxySecret = "synthetic-proxy-token-qc004"
	base := secrets.NewEmpty()
	base.AddRedactionValues([]string{baseSecret})
	t.Cleanup(base.Clear)
	wrapped := wrapSecretAccessWithProxy(base, &llmProxyInfo{virtualToken: proxySecret})
	_, isProxyWrapper := wrapped.(*proxyScrubbingSecrets)
	require.True(t, isProxyWrapper, "regression must exercise the production proxy wrapper")
	strict, ok := wrapped.(nibexecutor.SecretStrictScrubber)
	require.True(t, ok, "proxy wrapper must implement strict scrubbing")
	scrubbed := normalizeSidecarRedaction(strict.ScrubStrict("prefix " + proxySecret + " suffix"))
	assert.NotContains(t, scrubbed, proxySecret)
	assert.Contains(t, scrubbed, "[REDACTED]")
	fork := &sidecar285dSession{id: "qc004-fork", turn: func(_ context.Context, _ string, send func(runtime.Event)) (runtime.TurnSummary, error) {
		send(runtime.Event{Kind: runtime.EventAssistantMessageDelta, Text: "unrelated prefix " + proxySecret[:9]})
		send(runtime.Event{Kind: runtime.EventAssistantMessageDelta, Text: proxySecret[9:] + " unrelated suffix"})
		send(runtime.Event{Kind: runtime.EventAssistantMessageDelta, Text: " plus " + baseSecret})
		return runtime.TurnSummary{FinalContent: "final " + proxySecret + " and " + baseSecret}, nil
	}}
	m := &SidecarManager{opener: sidecar285dOpenFunc(func(context.Context, LiveSessionRecord) (SidecarSessionHandle, error) { return fork, nil })}
	sidecar285dRegister(m, ctx, sidecar285dTask, 71, sidecar285dRoles(t), wrapped)
	t.Cleanup(func() { m.UnregisterTask(sidecar285dTask) })
	req := sidecar285dAsk(SidecarRoleWork)
	req.Question = "operator question with " + proxySecret + " and " + baseSecret
	req.LLMQuestion = "model prompt with " + proxySecret + " and " + baseSecret
	var deltas strings.Builder
	_, err := m.AskStream(ctx, sidecar285dTask, req, func(ev SidecarEvent) error {
		if ev.Kind == SidecarEventDelta {
			deltas.WriteString(ev.Text)
			assert.NotContains(t, ev.Text, proxySecret)
			assert.NotContains(t, ev.Text, baseSecret)
		}
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, "unrelated prefix [REDACTED] unrelated suffix plus [REDACTED]", deltas.String())
	status, err := m.Get(ctx, sidecar285dTask)
	require.NoError(t, err)
	require.Len(t, status.Turns, 1)
	turn := status.Turns[0]
	assert.NotContains(t, turn.Question, proxySecret)
	assert.NotContains(t, turn.Question, baseSecret)
	assert.NotContains(t, turn.Answer, proxySecret)
	assert.NotContains(t, turn.Answer, baseSecret)
	assert.Equal(t, "final [REDACTED] and [REDACTED]", turn.Answer)
	assert.Contains(t, turn.Question, "operator question with [REDACTED] and [REDACTED]")
}

func testQC004OpenerDiagnostic(t *testing.T) {
	ctx := sidecar285dContext(t)
	const proxySecret = "synthetic-diagnostic-proxy-qc004"
	base := secrets.NewEmpty()
	t.Cleanup(base.Clear)
	wrapped := wrapSecretAccessWithProxy(base, &llmProxyInfo{virtualToken: proxySecret})
	opener := sidecar285dOpenFunc(func(context.Context, LiveSessionRecord) (SidecarSessionHandle, error) {
		return nil, NewSidecarError(SidecarErrorUnsupported, ErrSidecarUnsupported, "fork diagnostic leaked %s", proxySecret)
	})
	e := &SofaWorkerExecutor{SidecarOpener: opener}
	m := sidecar285dExecutorManager(t, e)
	sidecar285dRegister(m, ctx, sidecar285dTask, 71, sidecar285dRoles(t), wrapped)
	t.Cleanup(func() { m.UnregisterTask(sidecar285dTask) })
	events := sidecar285dInteract(t, e, sidecar285dTask, "ask", sidecar285dJSON(t, sidecar285dAsk(SidecarRoleWork)))
	require.Len(t, events, 1)
	assert.Equal(t, "rejected", events[0].EventType)
	assert.Equal(t, SidecarErrorUnsupported, events[0].ErrorCode)
	assert.Contains(t, events[0].ErrorMessage, "[REDACTED]")
	assert.NotContains(t, events[0].ErrorMessage, proxySecret)
}

func TestSidecar285dQC005ConcurrentOpenerAndPoll(t *testing.T) {
	ctx := sidecar285dContext(t)
	var opens atomic.Int32
	opener := sidecar285dOpenFunc(func(_ context.Context, rec LiveSessionRecord) (SidecarSessionHandle, error) {
		opens.Add(1)
		return &sidecar285dSession{id: "fork-" + rec.SessionID}, nil
	})
	e := &SofaWorkerExecutor{SidecarOpener: opener}
	m := sidecar285dExecutorManager(t, e)
	require.NotNil(t, m)
	regA := sidecar285dRegistry(t, LiveSessionRecord{Role: SidecarRoleWork, SessionID: "source-a", SupportsSessionFork: true})
	regB := sidecar285dRegistry(t, LiveSessionRecord{Role: SidecarRoleWork, SessionID: "source-b", SupportsSessionFork: true})
	sidecar285dRegister(m, ctx, "task-a", 71, regA, secrets.NewEmpty())
	sidecar285dRegister(m, ctx, "task-b", 71, regB, secrets.NewEmpty())
	t.Cleanup(func() {
		m.UnregisterTask("task-a")
		m.UnregisterTask("task-b")
	})
	payload := sidecar285dJSON(t, sidecar285dAsk(SidecarRoleWork))
	start := make(chan struct{})
	errCh := make(chan error, 10)
	var wg sync.WaitGroup
	for _, task := range []struct{ id, fork string }{{"task-a", "fork-source-a"}, {"task-b", "fork-source-b"}} {
		wg.Add(1)
		go func(taskID, wantFork string) {
			defer wg.Done()
			<-start
			var events []nibexecutor.InteractEvent
			err := e.Interact(ctx, nibexecutor.InteractRequest{TaskID: taskID, Method: "ask", InteractionID: "ask-" + taskID, PayloadJSON: payload}, func(ev nibexecutor.InteractEvent) error {
				events = append(events, ev)
				return nil
			})
			if err != nil {
				errCh <- err
				return
			}
			if len(events) == 0 || events[0].EventType != "turn_started" {
				errCh <- fmt.Errorf("%s: expected turn_started, got %+v", taskID, events)
				return
			}
			var started SidecarTurnStartedPayload
			if err := json.Unmarshal(events[0].PayloadJSON, &started); err != nil {
				errCh <- err
				return
			}
			if started.Response.SidecarSessionID != wantFork {
				errCh <- fmt.Errorf("%s: session = %q, want %q", taskID, started.Response.SidecarSessionID, wantFork)
			}
		}(task.id, task.fork)
		for range 4 {
			wg.Add(1)
			go func(taskID, wantFork string) {
				defer wg.Done()
				<-start
				for {
					var events []nibexecutor.InteractEvent
					err := e.Interact(ctx, nibexecutor.InteractRequest{TaskID: taskID, Method: "get", InteractionID: "get-" + taskID}, func(ev nibexecutor.InteractEvent) error {
						events = append(events, ev)
						return nil
					})
					if err != nil {
						errCh <- err
						return
					}
					if len(events) == 0 {
						continue
					}
					var status SidecarGetResponse
					if err := json.Unmarshal(events[0].PayloadJSON, &status); err != nil {
						errCh <- err
						return
					}
					if status.Running && status.SessionID == wantFork {
						return
					}
					select {
					case <-ctx.Done():
						errCh <- fmt.Errorf("%s: poll never observed %q", taskID, wantFork)
						return
					default:
					}
				}
			}(task.id, task.fork)
		}
	}
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		require.NoError(t, err)
	}
	statusA, err := m.Get(ctx, "task-a")
	require.NoError(t, err)
	assert.Equal(t, "fork-source-a", statusA.SessionID)
	statusB, err := m.Get(ctx, "task-b")
	require.NoError(t, err)
	assert.Equal(t, "fork-source-b", statusB.SessionID)
	assert.EqualValues(t, 2, opens.Load())
}

func TestSidecar285dQC006SnapshotSettledFork(t *testing.T) {
	t.Run("settled_before_cleanup", testQC006SettledBeforeCleanup)
	t.Run("reset_refork_before_cleanup", testQC006ResetReforkBeforeCleanup)
	t.Run("newer_turn_reuses_fork", testQC006NewerTurnReusesFork)
}

func testQC006SettledBeforeCleanup(t *testing.T) {
	ctx := sidecar285dContext(t)
	turnEntered := make(chan struct{})
	releaseTurn := make(chan struct{})
	fork := &sidecar285dSession{id: "qc006-settled", turn: func(turnCtx context.Context, _ string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
		close(turnEntered)
		select {
		case <-releaseTurn:
			return runtime.TurnSummary{FinalContent: "settled answer"}, nil
		case <-turnCtx.Done():
			return runtime.TurnSummary{}, turnCtx.Err()
		}
	}}
	m := &SidecarManager{opener: sidecar285dOpenFunc(func(context.Context, LiveSessionRecord) (SidecarSessionHandle, error) { return fork, nil })}
	sidecar285dRegister(m, ctx, sidecar285dTask, 71, sidecar285dRoles(t), secrets.NewEmpty())
	t.Cleanup(func() { m.UnregisterTask(sidecar285dTask) })
	done := make(chan error, 1)
	go func() {
		_, err := m.AskStream(ctx, sidecar285dTask, sidecar285dAsk(SidecarRoleWork), func(SidecarEvent) error { return nil })
		done <- err
	}()
	sidecar285dReceive(t, ctx, turnEntered)
	cleanup := m.SnapshotCleanup()
	require.NotNil(t, cleanup)
	close(releaseTurn)
	require.NoError(t, sidecar285dReceive(t, ctx, done))
	status, err := m.Get(ctx, sidecar285dTask)
	require.NoError(t, err)
	assert.True(t, status.Running)
	assert.Equal(t, fork.ID(), status.SessionID)
	assert.Zero(t, fork.closes.Load())
	assert.Equal(t, 1, cleanup(ctx), "a captured turn that settled to idle must still be closed")
	assert.EqualValues(t, 1, fork.closes.Load())
	status, err = m.Get(ctx, sidecar285dTask)
	require.NoError(t, err)
	assert.False(t, status.Running)
	assert.Empty(t, status.SessionID)
	assert.Zero(t, cleanup(ctx), "replaying cleanup must be idempotent")
	assert.EqualValues(t, 1, fork.closes.Load())
}

func testQC006ResetReforkBeforeCleanup(t *testing.T) {
	ctx := sidecar285dContext(t)
	turnEntered := make(chan struct{})
	turnCanceled := make(chan error, 1)
	oldFork := &sidecar285dSession{id: "qc006-old", turn: func(turnCtx context.Context, _ string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
		close(turnEntered)
		<-turnCtx.Done()
		turnCanceled <- turnCtx.Err()
		return runtime.TurnSummary{}, turnCtx.Err()
	}}
	freshFork := &sidecar285dSession{id: "qc006-fresh"}
	var opens atomic.Int32
	m := &SidecarManager{opener: sidecar285dOpenFunc(func(context.Context, LiveSessionRecord) (SidecarSessionHandle, error) {
		if opens.Add(1) == 1 {
			return oldFork, nil
		}
		return freshFork, nil
	})}
	sidecar285dRegister(m, ctx, sidecar285dTask, 71, sidecar285dRoles(t), secrets.NewEmpty())
	t.Cleanup(func() { m.UnregisterTask(sidecar285dTask) })
	oldDone := make(chan error, 1)
	go func() {
		_, err := m.AskStream(ctx, sidecar285dTask, sidecar285dAsk(SidecarRoleWork), func(SidecarEvent) error { return nil })
		oldDone <- err
	}()
	sidecar285dReceive(t, ctx, turnEntered)
	cleanup := m.SnapshotCleanup()
	require.NotNil(t, cleanup)
	resetResp, _, err := m.ResetWithEvent(ctx, sidecar285dTask)
	require.NoError(t, err)
	assert.True(t, resetResp.Closed)
	require.ErrorIs(t, sidecar285dReceive(t, ctx, turnCanceled), context.Canceled)
	_ = sidecar285dReceive(t, ctx, oldDone)
	_, err = m.AskStream(ctx, sidecar285dTask, sidecar285dAsk(SidecarRoleWork), func(SidecarEvent) error { return nil })
	require.NoError(t, err)
	status, err := m.Get(ctx, sidecar285dTask)
	require.NoError(t, err)
	assert.True(t, status.Running)
	assert.Equal(t, freshFork.ID(), status.SessionID)
	assert.Zero(t, cleanup(ctx), "a newer fork must not be closed by an older snapshot")
	assert.Zero(t, freshFork.closes.Load())
	status, err = m.Get(ctx, sidecar285dTask)
	require.NoError(t, err)
	assert.True(t, status.Running)
	assert.Equal(t, freshFork.ID(), status.SessionID)
}

func testQC006NewerTurnReusesFork(t *testing.T) {
	ctx := sidecar285dContext(t)
	firstEntered := make(chan struct{})
	releaseFirst := make(chan struct{})
	secondEntered := make(chan struct{})
	releaseSecond := make(chan struct{})
	var turns atomic.Int32
	fork := &sidecar285dSession{id: "qc006-reuse", turn: func(turnCtx context.Context, _ string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
		if turns.Add(1) == 1 {
			close(firstEntered)
			select {
			case <-releaseFirst:
				return runtime.TurnSummary{FinalContent: "first"}, nil
			case <-turnCtx.Done():
				return runtime.TurnSummary{}, turnCtx.Err()
			}
		}
		close(secondEntered)
		select {
		case <-releaseSecond:
			return runtime.TurnSummary{FinalContent: "second"}, nil
		case <-turnCtx.Done():
			return runtime.TurnSummary{}, turnCtx.Err()
		}
	}}
	m := &SidecarManager{opener: sidecar285dOpenFunc(func(context.Context, LiveSessionRecord) (SidecarSessionHandle, error) { return fork, nil })}
	sidecar285dRegister(m, ctx, sidecar285dTask, 71, sidecar285dRoles(t), secrets.NewEmpty())
	t.Cleanup(func() { m.UnregisterTask(sidecar285dTask) })
	firstDone := make(chan error, 1)
	go func() {
		_, err := m.AskStream(ctx, sidecar285dTask, sidecar285dAsk(SidecarRoleWork), func(SidecarEvent) error { return nil })
		firstDone <- err
	}()
	sidecar285dReceive(t, ctx, firstEntered)
	cleanup := m.SnapshotCleanup()
	require.NotNil(t, cleanup)
	close(releaseFirst)
	require.NoError(t, sidecar285dReceive(t, ctx, firstDone))
	secondDone := make(chan error, 1)
	go func() {
		_, err := m.AskStream(ctx, sidecar285dTask, sidecar285dAsk(SidecarRoleWork), func(SidecarEvent) error { return nil })
		secondDone <- err
	}()
	sidecar285dReceive(t, ctx, secondEntered)
	assert.Zero(t, cleanup(ctx), "a newer active turn on the same fork must be protected")
	assert.Zero(t, fork.closes.Load())
	close(releaseSecond)
	require.NoError(t, sidecar285dReceive(t, ctx, secondDone))
	assert.Zero(t, fork.closes.Load())
}

func TestSidecar285dQC007IdleCloseEvent(t *testing.T) {
	ctx := sidecar285dContext(t)
	sink := &sidecar285dEventSink{}
	fork := &sidecar285dSession{id: "qc007-fork"}
	m := &SidecarManager{
		opener:    sidecar285dOpenFunc(func(context.Context, LiveSessionRecord) (SidecarSessionHandle, error) { return fork, nil }),
		eventSink: sink,
	}
	fire := make(chan func(), 1)
	m.idleAfterFunc = func(_ time.Duration, fn func()) *time.Timer {
		fire <- fn
		return time.NewTimer(time.Hour)
	}
	sidecar285dRegister(m, ctx, sidecar285dTask, 71, sidecar285dRoles(t), secrets.NewEmpty())
	t.Cleanup(func() { m.UnregisterTask(sidecar285dTask) })
	var frames []SidecarEvent
	_, err := m.AskStream(ctx, sidecar285dTask, sidecar285dAsk(SidecarRoleWork), func(ev SidecarEvent) error {
		frames = append(frames, ev)
		return nil
	})
	require.NoError(t, err)
	require.NotEmpty(t, frames)
	assert.Equal(t, SidecarEventTurnCompleted, frames[len(frames)-1].Kind)
	assert.Empty(t, sink.snapshot(), "stream completion must not publish session_closed")
	reclaim := sidecar285dReceive(t, ctx, fire)
	status, err := m.Get(ctx, sidecar285dTask)
	require.NoError(t, err)
	assert.True(t, status.Running)
	assert.Equal(t, fork.ID(), status.SessionID)
	reclaim()
	assert.EqualValues(t, 1, fork.closes.Load())
	status, err = m.Get(ctx, sidecar285dTask)
	require.NoError(t, err)
	assert.False(t, status.Running)
	assert.Empty(t, status.SessionID)
	events := sink.snapshot()
	require.Len(t, events, 1)
	closed := events[0]
	assert.Equal(t, SidecarEventSessionClosed, closed.Kind)
	assert.Equal(t, "run-285d", closed.RunID)
	assert.Equal(t, "worker.test", closed.NodeAddr)
	assert.EqualValues(t, 71, closed.Epoch)
	assert.Equal(t, fork.ID(), closed.SidecarSessionID)
	assert.Equal(t, SidecarRoleWork, closed.SourceRole)
	assert.Equal(t, "source-work", closed.SourceSessionID)
	m.UnregisterTask(sidecar285dTask)
	assert.Len(t, sink.snapshot(), 1, "unregister after reclamation must not duplicate session_closed")
	sidecar285dRegister(m, ctx, sidecar285dTask, 71, sidecar285dRoles(t), secrets.NewEmpty())
	_, err = m.AskStream(ctx, sidecar285dTask, sidecar285dAsk(SidecarRoleWork), func(SidecarEvent) error { return nil })
	require.NoError(t, err)
	resetResp, closedEvent, err := m.ResetWithEvent(ctx, sidecar285dTask)
	require.NoError(t, err)
	assert.True(t, resetResp.Closed)
	require.NotNil(t, closedEvent)
	assert.Len(t, sink.snapshot(), 1, "explicit reset returns its event to the caller without automatic republication")
}

type sidecar285dCancelOnAttachScrubber struct {
	*secrets.ResolvedSecrets
	beforeAttach func()
}

func (s sidecar285dCancelOnAttachScrubber) ScrubStrict(text string) string {
	if text == "cancel this ask" {
		s.beforeAttach()
	}
	return s.ResolvedSecrets.ScrubStrict(text)
}

func TestSidecar285dQC011CancelledReuseRestoresIdleReclamation(t *testing.T) {
	ctx := sidecar285dContext(t)
	askCtx, cancelAsk := context.WithCancel(ctx)
	defer cancelAsk()
	fork := &sidecar285dSession{id: "qc011-idle-fork"}
	sink := &sidecar285dEventSink{}
	timers := make(chan func(), 4)
	m := &SidecarManager{
		opener:        sidecar285dOpenFunc(func(context.Context, LiveSessionRecord) (SidecarSessionHandle, error) { return fork, nil }),
		eventSink:     sink,
		idleAfterFunc: func(_ time.Duration, fire func()) *time.Timer { timers <- fire; return time.NewTimer(time.Hour) },
	}
	scrubber := sidecar285dCancelOnAttachScrubber{ResolvedSecrets: secrets.NewEmpty(), beforeAttach: func() {
		task := m.lookupTask(sidecar285dTask)
		task.mu.Lock()
		claim := task.claim
		task.mu.Unlock()
		cancelAsk()
		if claim != nil {
			sidecar285dReceive(t, ctx, claim.ctx.Done())
		}
	}}
	sidecar285dRegister(m, ctx, sidecar285dTask, 71, sidecar285dRoles(t), scrubber)
	t.Cleanup(func() { m.UnregisterTask(sidecar285dTask) })
	_, err := m.AskStream(ctx, sidecar285dTask, sidecar285dAsk(SidecarRoleWork), nil)
	require.NoError(t, err)
	initialTimer := sidecar285dReceive(t, ctx, timers)
	req := sidecar285dAsk(SidecarRoleWork)
	req.Question = "cancel this ask"
	var frames []SidecarEvent
	_, err = m.AskStream(askCtx, sidecar285dTask, req, func(ev SidecarEvent) error { frames = append(frames, ev); return nil })
	require.Error(t, err)
	require.Empty(t, frames)
	require.NoError(t, ctx.Err(), "task context must remain live")
	initialTimer()
	select {
	case rearmed := <-timers:
		rearmed()
	default:
	}
	require.EqualValues(t, 1, fork.closes.Load(), "a cancelled reuse must restore idle reclamation")
	status, err := m.Get(ctx, sidecar285dTask)
	require.NoError(t, err)
	require.False(t, status.Running)
	require.Empty(t, status.SessionID)
	events := sink.snapshot()
	require.Len(t, events, 1)
	assert.Equal(t, SidecarEventSessionClosed, events[0].Kind)
	assert.Equal(t, fork.ID(), events[0].SidecarSessionID)
}
