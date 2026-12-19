package worker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/redact"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

const qcSidecarDynamicMarker = "QC215c-synthetic-redact-only-marker"

type recordingSidecarSink struct {
	mu     sync.Mutex
	events []SidecarEvent
}

func (s *recordingSidecarSink) EmitSidecarEvent(_ context.Context, event SidecarEvent) error {
	s.mu.Lock()
	s.events = append(s.events, event)
	s.mu.Unlock()
	return nil
}

func (s *recordingSidecarSink) snapshot() []SidecarEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]SidecarEvent(nil), s.events...)
}

type scriptedSidecarSession struct {
	id     string
	run    func(ctx context.Context, onEvent func(SidecarStreamEvent)) (SidecarTurnSummary, error)
	closed atomic.Int32
}

func (s *scriptedSidecarSession) ID() string { return s.id }

func (s *scriptedSidecarSession) RunTurn(ctx context.Context, _ string, onEvent func(SidecarStreamEvent)) (SidecarTurnSummary, error) {
	if s.run != nil {
		return s.run(ctx, onEvent)
	}
	return SidecarTurnSummary{TurnID: s.id, FinalContent: "done"}, nil
}

func (s *scriptedSidecarSession) Close(context.Context) error {
	s.closed.Add(1)
	return nil
}

type scriptedSidecarOpener struct {
	mu       sync.Mutex
	opens    int
	entered  chan struct{}
	release  chan struct{}
	ctxDone  chan struct{}
	sessions []*scriptedSidecarSession
	once     sync.Once
	cancel   sync.Once
}

func newScriptedOpener() *scriptedSidecarOpener {
	return &scriptedSidecarOpener{
		entered: make(chan struct{}),
		release: make(chan struct{}),
		ctxDone: make(chan struct{}),
	}
}

func (o *scriptedSidecarOpener) Open(ctx context.Context, rec SidecarOpenRecord) (SidecarSession, error) {
	o.mu.Lock()
	o.opens++
	o.mu.Unlock()
	if o.entered != nil {
		o.once.Do(func() { close(o.entered) })
	}
	if o.release != nil {
		for {
			select {
			case <-o.release:
				return o.recordSession(rec.SessionID), nil
			case <-ctx.Done():
				o.cancel.Do(func() { close(o.ctxDone) })
				ctx = context.Background()
			}
		}
	}
	return o.recordSession(rec.SessionID), nil
}

func (o *scriptedSidecarOpener) recordSession(sourceID string) *scriptedSidecarSession {
	sess := &scriptedSidecarSession{id: "fork-" + sourceID}
	o.mu.Lock()
	o.sessions = append(o.sessions, sess)
	o.mu.Unlock()
	return sess
}

func (o *scriptedSidecarOpener) lastSession() *scriptedSidecarSession {
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.sessions) == 0 {
		return nil
	}
	return o.sessions[len(o.sessions)-1]
}

func (o *scriptedSidecarOpener) openCount() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.opens
}

func TestSlice215cSidecarLiveRedactionAnswerAndSplitStreams(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		run  func(ctx context.Context, onEvent func(SidecarStreamEvent)) (SidecarTurnSummary, error)
	}{
		{
			name: "answer",
			run: func(context.Context, func(SidecarStreamEvent)) (SidecarTurnSummary, error) {
				return SidecarTurnSummary{TurnID: "t-answer", FinalContent: "claim " + qcSidecarDynamicMarker + " end"}, nil
			},
		},
		{
			name: "split-deltas-and-error",
			run: func(_ context.Context, onEvent func(SidecarStreamEvent)) (SidecarTurnSummary, error) {
				onEvent(SidecarStreamEvent{Kind: "assistant_delta", Text: qcSidecarDynamicMarker[:12]})
				onEvent(SidecarStreamEvent{Kind: "assistant_delta", Text: qcSidecarDynamicMarker[12:], Error: qcSidecarDynamicMarker})
				return SidecarTurnSummary{}, errors.New("turn failed " + qcSidecarDynamicMarker)
			},
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			runSidecarRedactionCase(t, tc.run)
		})
	}
}

func runSidecarRedactionCase(t *testing.T, run func(context.Context, func(SidecarStreamEvent)) (SidecarTurnSummary, error)) {
	t.Helper()
	reg := &fakeRegistry{}
	tasks := &fakeTasks{}
	sink := &recordingSidecarSink{}
	opener := &scriptedSidecarOpener{release: make(chan struct{})}
	close(opener.release)
	taskStarted := make(chan struct{})
	taskRelease := make(chan struct{})
	exec := testExec(func(ctx context.Context, _ executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		registrar, ok := rt.Sessions().(executor.SessionRegistrar)
		require.True(t, ok)
		require.NoError(t, registrar.RegisterSession(ctx, executor.SessionRegistration{
			Role: "work", SessionID: "work-1", SupportsSessionFork: true, HarnessName: "codex",
			RecordJSON: json.RawMessage(`{"harness":"codex"}`),
		}))
		secretRuntime, ok := rt.(executor.SecretRuntime)
		require.True(t, ok)
		redaction, ok := secretRuntime.Secrets().(executor.SecretRedactionRegistrar)
		require.True(t, ok)
		redaction.AddRedactionValues([]string{qcSidecarDynamicMarker})
		close(taskStarted)
		<-taskRelease
		return executor.Outcome{Status: "SUCCEEDED"}, nil
	})
	builtin := executor.NewBuiltinExecutor()
	require.NoError(t, builtin.Register("test.exec", exec))
	manager := NewSidecarManager(SidecarManagerOptions{
		Opener: sidecarScriptedOpenerFunc(func(context.Context, SidecarOpenRecord) (SidecarSession, error) {
			return &scriptedSidecarSession{id: "fork-work-1", run: run}, nil
		}),
		EventSink: sink,
	})
	w, err := NewTaskWorker(Options{
		ProcessID: "qc-worker", AppID: "qc-app", Executors: builtin,
		Capacity: Capacity{MaxConcurrency: 1, Arch: "amd64", AllowHostSandbox: true},
		Registry: reg, Tasks: tasks, SidecarManager: manager,
	})
	require.NoError(t, err)
	_ = opener
	h := w.MuxWithAppToken("app-secret")
	req := startTaskRequest("qc-worker", "task-1", "lease-1")
	req.Spec.Payload = json.RawMessage(`{"run_id":"r","node_addr":"worker.a","epoch":1}`)
	startRec := postSidecar(t, h, "/start_task", "app-secret", req)
	require.Equal(t, http.StatusOK, startRec.Code, startRec.Body.String())
	<-taskStarted

	askRec := postSidecar(t, h, "/sidecar_ask", "app-secret", map[string]any{"run_id": "r", "node_addr": "worker.a", "epoch": 1, "question": "status?"})
	require.Equal(t, http.StatusOK, askRec.Code, askRec.Body.String())
	require.Eventually(t, func() bool {
		rec := postSidecar(t, h, "/sidecar_get", "app-secret", map[string]any{"run_id": "r", "node_addr": "worker.a", "epoch": 1})
		var got SidecarGetResponse
		return json.Unmarshal(rec.Body.Bytes(), &got) == nil && len(got.Turns) == 1 && got.Turns[0].Status != SidecarTurnRunning
	}, 2*time.Second, 5*time.Millisecond)

	getRec := postSidecar(t, h, "/sidecar_get", "app-secret", map[string]any{"run_id": "r", "node_addr": "worker.a", "epoch": 1})
	require.Equal(t, http.StatusOK, getRec.Code)
	var getResp SidecarGetResponse
	require.NoError(t, json.Unmarshal(getRec.Body.Bytes(), &getResp))
	assert.NotContains(t, getRec.Body.String(), qcSidecarDynamicMarker)
	assert.Contains(t, getResp.Turns[0].Answer+getResp.Turns[0].Error, redact.Placeholder)

	var joined strings.Builder
	events := sink.snapshot()
	require.NotEmpty(t, events)
	for _, ev := range events {
		joined.WriteString(ev.Text)
		joined.WriteString(ev.Error)
		assert.NotContains(t, ev.Text, qcSidecarDynamicMarker)
		assert.NotContains(t, ev.Error, qcSidecarDynamicMarker)
		assert.False(t, ev.Timestamp.IsZero())
	}
	assert.Contains(t, joined.String(), redact.Placeholder)

	close(taskRelease)
	w.Stop()
}

type sidecarScriptedOpenerFunc func(context.Context, SidecarOpenRecord) (SidecarSession, error)

func (f sidecarScriptedOpenerFunc) Open(ctx context.Context, rec SidecarOpenRecord) (SidecarSession, error) {
	return f(ctx, rec)
}

func TestSlice215cSidecarBusyClaimResetFenceAndIdleClose(t *testing.T) {
	t.Parallel()

	t.Run("busy reserve reset fence", func(t *testing.T) {
		t.Parallel()
		manager, sessions, opener, sink := newDirectSidecarManager(t)
		require.NoError(t, sessions.RegisterSession(context.Background(), executor.SessionRegistration{
			Role: "work", SessionID: "work-1", SupportsSessionFork: true, HarnessName: "codex",
		}))
		var firstErr error
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, firstErr = manager.Ask(context.Background(), SidecarAskRequest{RunID: "r", NodeAddr: "worker.a", Epoch: 1, Question: "status?"})
		}()
		<-opener.entered
		_, busyErr := manager.Ask(context.Background(), SidecarAskRequest{RunID: "r", NodeAddr: "worker.a", Epoch: 1, Question: "status?"})
		require.ErrorIs(t, busyErr, ErrSidecarBusy)
		code, ok := SidecarErrorCode(busyErr)
		require.True(t, ok)
		assert.Equal(t, SidecarErrorBusy, code)
		assert.Equal(t, 1, opener.openCount(), "a busy sidecar must not open a second fork")

		resetDone := make(chan struct{})
		go func() {
			_, _ = manager.Reset(context.Background(), SidecarResetRequest{RunID: "r", NodeAddr: "worker.a", Epoch: 1})
			close(resetDone)
		}()
		select {
		case <-opener.ctxDone:
		case <-time.After(2 * time.Second):
			t.Fatal("reset did not cancel the pending sidecar opener")
		}
		close(opener.release)
		select {
		case <-resetDone:
		case <-time.After(2 * time.Second):
			t.Fatal("reset did not settle after release")
		}
		wg.Wait()
		require.Error(t, firstErr)
		require.NotNil(t, opener.lastSession())
		require.Eventually(t, func() bool { return opener.lastSession().closed.Load() == 1 }, time.Second, 5*time.Millisecond, "a preempted late fork must close exactly once")
		_ = sink
		got, err := manager.Get(context.Background(), SidecarGetRequest{RunID: "r", NodeAddr: "worker.a", Epoch: 1})
		require.NoError(t, err)
		assert.False(t, got.Running, "a preempted late fork must never repopulate the slot")
		assert.Len(t, got.Turns, 0)
	})

	t.Run("idle close once", func(t *testing.T) {
		t.Parallel()
		manager, sessions, opener, sink := newDirectSidecarManager(t)
		require.NoError(t, sessions.RegisterSession(context.Background(), executor.SessionRegistration{
			Role: "work", SessionID: "work-1", SupportsSessionFork: true, HarnessName: "codex",
		}))
		close(opener.release)
		manager.idleTimeout = 30 * time.Millisecond
		_, err := manager.Ask(context.Background(), SidecarAskRequest{RunID: "r", NodeAddr: "worker.a", Epoch: 1, Question: "status?"})
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			got, getErr := manager.Get(context.Background(), SidecarGetRequest{RunID: "r", NodeAddr: "worker.a", Epoch: 1})
			return getErr == nil && !got.Running
		}, 2*time.Second, 5*time.Millisecond)
		countClosed := func() int {
			closed := 0
			for _, ev := range sink.snapshot() {
				if ev.Kind == SidecarEventSessionClosed {
					closed++
				}
			}
			return closed
		}
		require.Eventually(t, func() bool { return countClosed() == 1 }, time.Second, 5*time.Millisecond,
			"idle reclaim must publish a session_closed event")
		assert.Equal(t, 1, countClosed(), "idle reclaim must publish exactly one session_closed event")
	})
}

func newDirectSidecarManager(t *testing.T) (*SidecarManager, *executor.SessionRegistry, *scriptedSidecarOpener, *recordingSidecarSink) {
	t.Helper()
	sink := &recordingSidecarSink{}
	opener := newScriptedOpener()
	manager := NewSidecarManager(SidecarManagerOptions{Opener: opener, EventSink: sink, IdleTimeout: time.Minute, LifecycleTimeout: 40 * time.Millisecond})
	sessions := executor.NewSessionRegistry()
	manager.RegisterNode(SidecarNodeRegistration{
		RunID: "r", NodeAddr: "worker.a", Epoch: 1, Context: context.Background(),
		Sessions: sessions, Redactor: redact.New(nil),
	})
	return manager, sessions, opener, sink
}

func TestSlice215cNibWorkerDefaultAppIDBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name     string
		appID    string
		expected string
	}{
		{name: "default-nib-prefix", appID: "", expected: "nib-worker-qc-worker"},
		{name: "explicit-preserved", appID: "qc-explicit-app", expected: "qc-explicit-app"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := &fakeRegistry{}
			w, err := NewTaskWorker(Options{
				ProcessID: "qc-worker",
				AppID:     tc.appID,
				Registry:  reg,
				Tasks:     &fakeTasks{},
			})
			require.NoError(t, err)
			t.Cleanup(w.Stop)
			assert.Equal(t, tc.expected, w.AppID())
			_, err = w.RegisterOnce(context.Background())
			require.NoError(t, err)
			reg.mu.Lock()
			defer reg.mu.Unlock()
			require.Len(t, reg.regs, 1)
			assert.Equal(t, tc.expected, reg.regs[0].AppID)
		})
	}
}
