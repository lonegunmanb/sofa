package runner

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/model"
	nibexecutor "github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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

func sidecar285dPending(t *testing.T, err error) {
	t.Helper()
	// PENDING_IMPL: remove once the manager and executor replace their compile stubs.
	if errors.Is(err, errSidecarPendingImplementation) {
		t.Skip("pending implementation in next worker")
	}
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
		sidecar285dPending(t, err)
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
	err := sidecar285dReceive(t, ctx, done)
	sidecar285dPending(t, err)
	require.ErrorIs(t, sidecar285dReceive(t, ctx, cancelled), context.Canceled)
	require.NoError(t, ctx.Err(), "emit failure must cancel the turn, not its parent")
	status, err := m.Get(ctx, sidecar285dTask)
	require.NoError(t, err)
	assert.True(t, status.Running, "a settled turn keeps its reusable fork open")
	assert.Equal(t, session.ID(), status.SessionID)
	assert.Equal(t, SidecarTurnFailed, status.Turns[0].Status)
	m.UnregisterTask(sidecar285dTask)
	status, err = m.Get(ctx, sidecar285dTask)
	require.NoError(t, err)
	assert.False(t, status.Running, "unregister explicitly closes the fork")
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
		sidecar285dPending(t, err)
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
	ctx := sidecar285dContext(t)
	entered, cancelled := make(chan struct{}), make(chan struct{})
	fork := &sidecar285dSession{id: "active-fork", turn: func(turnCtx context.Context, _ string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
		close(entered)
		<-turnCtx.Done()
		close(cancelled)
		return runtime.TurnSummary{}, turnCtx.Err()
	}}
	m := &SidecarManager{opener: sidecar285dOpenFunc(func(context.Context, LiveSessionRecord) (SidecarSessionHandle, error) { return fork, nil })}
	reg := sidecar285dRoles(t)
	sidecar285dRegister(m, ctx, sidecar285dTask, 71, reg, secrets.NewEmpty())
	req := sidecar285dAsk(SidecarRoleWork)
	done := make(chan error, 1)
	go func() {
		_, err := m.AskStream(ctx, sidecar285dTask, req, func(SidecarEvent) error { return nil })
		done <- err
	}()
	select {
	case err := <-done:
		sidecar285dPending(t, err)
		t.Fatalf("active turn returned before entering the harness: %v", err)
	case <-entered:
	case <-ctx.Done():
		t.Fatal("active turn never entered the harness")
	}
	cleanup := m.SnapshotCleanup()
	require.NotNil(t, cleanup)
	assert.Equal(t, 1, cleanup(ctx), "matching cleanup cancels an active turn")
	assert.Zero(t, cleanup(ctx), "replaying cleanup is idempotent")
	select {
	case <-cancelled:
	case <-ctx.Done():
		t.Fatal("snapshot cleanup did not cancel the active turn")
	}
	err := sidecar285dReceive(t, ctx, done)
	sidecar285dPending(t, err)
	require.Error(t, err)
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
	const proxy, inline = "synthetic-proxy-token-285d", "z9!"
	sec := secrets.NewEmpty()
	sec.AddRedactionValues([]string{proxy, inline})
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
	const reasoningSecret = "reasoning-split-secret-285d"
	wantReasoning := "thinking [REDACTED] done"
	var turnCalls atomic.Int32
	session := &sidecar285dSession{id: "projection-fork", turn: func(_ context.Context, got string, send func(runtime.Event)) (runtime.TurnSummary, error) {
		if turnCalls.Add(1) == 1 {
			assert.Equal(t, wantPrompt, got)
			send(runtime.Event{Kind: runtime.EventAssistantMessageDelta, Text: "prefix " + proxy[:12]})
			send(runtime.Event{Kind: runtime.EventAssistantMessageDelta, Text: proxy[12:] + " suffix"})
			send(runtime.Event{Kind: runtime.EventAssistantReasoningDelta, Text: "thinking " + reasoningSecret[:11]})
			send(runtime.Event{Kind: runtime.EventAssistantReasoningDelta, Text: reasoningSecret[11:] + " done"})
			send(runtime.Event{Kind: runtime.EventToolExecutionStart, ToolName: "tool-" + inline, ToolCallID: "call-1"})
			if fail {
				return runtime.TurnSummary{}, errors.New("harness failure " + inline)
			}
			return runtime.TurnSummary{FinalContent: rawAnswer}, nil
		}
		send(runtime.Event{Kind: runtime.EventAssistantMessageDelta, Text: "fresh answer"})
		send(runtime.Event{Kind: runtime.EventAssistantReasoningDelta, Text: "fresh reasoning"})
		return runtime.TurnSummary{FinalContent: "fresh answer"}, nil
	}}
	m := &SidecarManager{opener: sidecar285dOpenFunc(func(context.Context, LiveSessionRecord) (SidecarSessionHandle, error) { return session, nil })}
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
	sidecar285dPending(t, err)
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
	require.Len(t, last.status.Turns, 1)
	record := last.status.Turns[0]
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
		assert.NotContains(t, string(raw), "model-only wrapper")
	}
	assert.Equal(t, []string{"tool-[REDACTED]"}, tools)
	assert.Equal(t, wantReasoning, reasoning.String())
	assert.Equal(t, wantAnswer, deltas.String(), "answer deltas are scrubbed before publication")
	final, err := m.Get(ctx, sidecar285dTask)
	require.NoError(t, err)
	assert.True(t, final.Running)
	// Reuse the same fork for a fresh turn and prove no previous stream text leaks.
	freshReq := req
	freshReq.Question = "fresh question"
	freshReq.LLMQuestion = "fresh model question"
	var fresh []SidecarEvent
	_, err = m.AskStream(ctx, sidecar285dTask, freshReq, func(ev SidecarEvent) error {
		fresh = append(fresh, ev)
		return nil
	})
	sidecar285dPending(t, err)
	require.NoError(t, err)
	var freshText strings.Builder
	for _, ev := range fresh {
		freshText.WriteString(ev.Text)
	}
	assert.Contains(t, freshText.String(), "fresh answer")
	assert.NotContains(t, freshText.String(), proxy)
	assert.NotContains(t, freshText.String(), reasoningSecret)
	final, err = m.Get(ctx, sidecar285dTask)
	require.NoError(t, err)
	assert.True(t, final.Running)
	m.UnregisterTask(sidecar285dTask)
	final, err = m.Get(ctx, sidecar285dTask)
	require.NoError(t, err)
	assert.False(t, final.Running, "unregister explicitly closes the reused fork")
}

func sidecar285dInteract(t *testing.T, e *SofaWorkerExecutor, taskID, method string, payload []byte) []nibexecutor.InteractEvent {
	t.Helper()
	var events []nibexecutor.InteractEvent
	err := e.Interact(sidecar285dContext(t), nibexecutor.InteractRequest{TaskID: taskID, Method: method, InteractionID: "sc-runner-test", Channel: "sidecar-sc-runner-test", PayloadJSON: payload}, func(ev nibexecutor.InteractEvent) error {
		events = append(events, ev)
		return nil
	})
	sidecar285dPending(t, err)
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
			sidecar285dPending(t, err)
			require.NoError(t, err)
			sidecar285dAssertRejected(t, probe, SidecarErrorInvalidArgument)
			m := sidecar285dExecutorManager(t, e)
			oldEntered := make(chan struct{})
			oldCancelled := make(chan struct{})
			allowReplacement := make(chan struct{})
			frameEmitted := make(chan struct{})
			replacementObserved := make(chan nibexecutor.InteractEvent, 1)
			old := &sidecar285dSession{id: "wire-old-fork", turn: func(turnCtx context.Context, _ string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
				close(oldEntered)
				<-turnCtx.Done()
				close(oldCancelled)
				return runtime.TurnSummary{}, turnCtx.Err()
			}}
			next := &sidecar285dSession{id: "wire-next-fork"}
			var opens atomic.Int32
			m.opener = sidecar285dOpenFunc(func(openCtx context.Context, _ LiveSessionRecord) (SidecarSessionHandle, error) {
				if opens.Add(1) == 1 {
					return old, nil
				}
				select {
				case <-frameEmitted:
				case <-openCtx.Done():
					return nil, openCtx.Err()
				}
				<-allowReplacement
				return next, nil
			})
			sidecar285dRegister(m, ctx, sidecar285dTask, 71, sidecar285dRoles(t), secrets.NewEmpty())
			t.Cleanup(func() { m.UnregisterTask(sidecar285dTask) })
			oldReq := sidecar285dAsk(SidecarRoleWork)
			oldEvents := make(chan []nibexecutor.InteractEvent, 1)
			go func() {
				var events []nibexecutor.InteractEvent
				err := e.Interact(ctx, nibexecutor.InteractRequest{TaskID: sidecar285dTask, Method: "ask", InteractionID: "old-wire", PayloadJSON: sidecar285dJSON(t, oldReq)}, func(ev nibexecutor.InteractEvent) error {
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
			case <-ctx.Done():
				t.Fatal("old turn never entered")
			}
			newReq := sidecar285dAsk(tc.role)
			newReq.Reset = tc.reset
			newEvents := make(chan []nibexecutor.InteractEvent, 1)
			go func() {
				var events []nibexecutor.InteractEvent
				err := e.Interact(ctx, nibexecutor.InteractRequest{TaskID: sidecar285dTask, Method: "ask", InteractionID: "new-wire", PayloadJSON: sidecar285dJSON(t, newReq)}, func(ev nibexecutor.InteractEvent) error {
					if ev.EventType == "session_closed" {
						replacementObserved <- ev
						close(frameEmitted)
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
			var firstClosed nibexecutor.InteractEvent
			select {
			case firstClosed = <-replacementObserved:
				assert.Equal(t, "session_closed", firstClosed.EventType)
				assert.False(t, firstClosed.Terminal)
			case <-ctx.Done():
				t.Fatal("replacement opener did not observe session_closed first")
			}
			close(allowReplacement)
			select {
			case <-oldCancelled:
			case <-ctx.Done():
				t.Fatal("preemption did not cancel old turn")
			}
			_ = sidecar285dReceive(t, ctx, oldEvents)
			frames := sidecar285dReceive(t, ctx, newEvents)
			require.GreaterOrEqual(t, len(frames), 3)
			assert.Equal(t, "session_closed", frames[0].EventType)
			assert.False(t, frames[0].Terminal)
			require.Equal(t, "turn_started", frames[1].EventType)
			assert.Equal(t, "completed", frames[len(frames)-1].EventType)
			for i, frame := range frames {
				assert.Equal(t, i == len(frames)-1, frame.Terminal)
			}
		})
	}
}

func TestSofaWorker285dExecuteWiresLiveSessionInteract(t *testing.T) {
	ctx := sidecar285dContext(t)
	e := &SofaWorkerExecutor{}
	task := nibexecutor.AssignedTask{
		TaskID: "task-execute-interact", Generation: 7, Attempt: 1, LeaseID: "lease-execute-interact",
		Spec: model.TaskSpec{TaskID: "task-execute-interact", Executor: SofaWorkerExecutorName, Generation: 7},
	}
	task.Spec.Payload, _ = EncodeSofaWorkerTaskPayload(NewSofaWorkerTaskPayload(task, NodeExecutionRequest{
		RunID: "run-execute-interact", NodeAddr: "worker.execute", Epoch: 0,
	}))
	// Exercise Execute through its public assignment boundary before the pending wiring oracle.
	_, execErr := e.Execute(ctx, task, nil)
	require.Error(t, execErr)
	askPayload := SidecarAskRequest{
		RunID: "run-execute-interact", NodeAddr: "worker.execute", Epoch: 0,
		SessionRole: SidecarRoleWork, Question: "live session question",
	}
	var events []nibexecutor.InteractEvent
	err := e.Interact(ctx, nibexecutor.InteractRequest{
		TaskID:        "task-execute-interact",
		Method:        "ask",
		InteractionID: "execute-wire",
		PayloadJSON:   sidecar285dJSON(t, askPayload),
	}, func(ev nibexecutor.InteractEvent) error {
		events = append(events, ev)
		return nil
	})
	// PENDING_IMPL: the implementation worker must hold Execute's real assignment open,
	// register its shared LiveSessionRegistry, and make this ask reach the live work session.
	if errors.Is(err, errSidecarPendingImplementation) {
		t.Skip("pending implementation in next worker")
	}
	require.NoError(t, err)
	require.NotEmpty(t, events)
	require.Equal(t, "turn_started", events[0].EventType)
	var started SidecarTurnStartedPayload
	require.NoError(t, json.Unmarshal(events[0].PayloadJSON, &started))
	assert.Equal(t, SidecarRoleWork, started.Response.SourceRole)
	assert.NotEmpty(t, started.Response.SourceSessionID)
	assert.NotEmpty(t, started.Event.TurnID)

	// The Execute teardown must unregister the shared task slot; a subsequent ask is fenced.
	var rejected []nibexecutor.InteractEvent
	err = e.Interact(ctx, nibexecutor.InteractRequest{
		TaskID:        "task-execute-interact",
		Method:        "ask",
		InteractionID: "after-execute",
		PayloadJSON:   sidecar285dJSON(t, askPayload),
	}, func(ev nibexecutor.InteractEvent) error {
		rejected = append(rejected, ev)
		return nil
	})
	require.NoError(t, err)
	require.Len(t, rejected, 1)
	assert.Equal(t, SidecarErrorNodeNotRunning, rejected[0].ErrorCode)
}
