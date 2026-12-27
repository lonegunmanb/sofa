package worker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/redact"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	domain "github.com/lonegunmanb/sofa/nib/worker/gen/workerstate/domain"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
)

const (
	interactPath      = "/interact_task"
	interactCanary    = "dummy-interact-canary-73faa9"
	interactSecretRef = "TEST_INTERACT_CANARY"
)

type interactFixtureRequest = executor.InteractRequest

type interactFixtureEvent = executor.InteractEvent

type interactScript func(context.Context, interactFixtureRequest, func(interactFixtureEvent) error) error

type interactFixtureExecutor struct {
	executor.TaskExecutor
	run   interactScript
	calls atomic.Int32
}

func (e *interactFixtureExecutor) Interact(ctx context.Context, req interactFixtureRequest, emit func(interactFixtureEvent) error) error {
	e.calls.Add(1)
	return e.run(ctx, req, emit)
}

type interactWorkerFixture struct {
	w       *TaskWorker
	mux     *chi.Mux
	req     StartTaskReq
	act     *activeTask
	exec    *interactFixtureExecutor
	entered chan executor.SecretAccess
	finish  func()
	ctx     context.Context
}

func newInteractWorkerFixture(t *testing.T, script interactScript, configure func(*Options)) *interactWorkerFixture {
	t.Helper()
	f := &interactWorkerFixture{entered: make(chan executor.SecretAccess, 1)}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	f.ctx = ctx
	finish := make(chan struct{})
	f.finish = sync.OnceFunc(func() { close(finish) })
	execute := testExec(func(_ context.Context, _ executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		f.entered <- rt.(executor.SecretRuntime).Secrets()
		select {
		case <-finish:
		case <-ctx.Done():
			return executor.Outcome{}, ctx.Err()
		}
		return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
	})
	var selected executor.TaskExecutor = execute
	if script != nil {
		f.exec = &interactFixtureExecutor{TaskExecutor: execute, run: script}
		selected = f.exec
	}
	f.w = newTestWorkerWithOptions(t, &fakeRegistry{}, &fakeTasks{}, selected, func(opts *Options) {
		opts.SecretResolver = secrets.NewHostResolver(secrets.HostResolverOptions{LookupEnv: func(key string) (string, bool) {
			if key != interactSecretRef {
				return "", false
			}
			return interactCanary, true
		}})
		if configure != nil {
			configure(opts)
		}
	})
	t.Cleanup(func() {
		defer cancel()
		f.finish()
		if f.act != nil {
			awaitInteract(t, f.act.done)
		}
	})
	f.mux = f.w.Mux()
	f.req = secretStartRequest(model.OwnerRef{Namespace: "test", Kind: "test.task", ID: "owner"}, []model.SecretRef{{
		Name: "canary", Source: interactSecretRef, Scope: model.SecretScopeRedactOnly,
	}})
	return f
}

func (f *interactWorkerFixture) start(t *testing.T) executor.SecretAccess {
	t.Helper()
	return f.running(t, postJSON(t, f.mux, "/start_task", f.req))
}

func (f *interactWorkerFixture) running(t *testing.T, rec *httptest.ResponseRecorder) executor.SecretAccess {
	t.Helper()
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var accepted StartTaskResp
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &accepted))
	require.True(t, accepted.Accepted)
	require.False(t, accepted.Duplicate)
	require.Equal(t, f.req.ProcessID, accepted.ProcessID)
	access := awaitInteract(t, f.entered)
	act, phase, fenced := f.active()
	f.act = act
	require.NotNil(t, f.act)
	require.Equal(t, domain.PhaseRunning, phase)
	require.False(t, fenced)
	require.False(t, interactClosed(f.act.done))
	return access
}

func (f *interactWorkerFixture) active() (*activeTask, domain.EntryPhase, bool) {
	f.w.mu.Lock()
	defer f.w.mu.Unlock()
	for _, act := range f.w.active {
		if act.assign.TaskID == f.req.TaskID {
			return act, act.phase, act.fenced
		}
	}
	return nil, "", false
}

func (f *interactWorkerFixture) body(method, channel string, stream bool) map[string]any {
	return map[string]any{"task_id": f.req.TaskID, "generation": f.req.Generation, "attempt": f.req.Attempt,
		"lease_id": f.req.LeaseID, "process_id": f.req.ProcessID, "method": method, "channel": channel, "stream": stream,
	}
}

func awaitInteract[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for interaction fixture barrier")
	}
	var zero T
	return zero
}

func interactClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func pendingInteractRoute(t *testing.T, f *interactWorkerFixture, _ *httptest.ResponseRecorder, requirement string) {
	t.Helper()
	require.True(t, f.mux.Match(chi.NewRouteContext(), http.MethodPost, interactPath), requirement)
}

func requireInteractMediaType(t *testing.T, h http.Header, want string) {
	t.Helper()
	got, _, err := mime.ParseMediaType(h.Get("Content-Type"))
	require.NoError(t, err)
	require.Equal(t, want, got)
}

func requireInteractError(t *testing.T, rec *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	require.Equal(t, status, rec.Code, rec.Body.String())
	requireInteractMediaType(t, rec.Header(), "application/json")
	var body map[string]string
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.Equal(t, code, body["code"])
}

func unforeseenInteract(_ context.Context, _ interactFixtureRequest, _ func(interactFixtureEvent) error) error {
	return errors.New("rejected request reached executor")
}

func TestInteractTaskAdversarialAdmission(t *testing.T) {
	// Probe 1: live, reserving, fenced and stopped worker states.
	// Probe 2: generation, attempt and lease changes each fail independently.
	// Probe 3: inspect the actual HTTP envelope and independent dispatch count.
	// Probe 4: reserving and fenced assignments cannot start interactions.
	// Probe 5: start and interact through the production mux.
	cases := []struct {
		name, key string
		value     any
		status    int
		code      string
	}{
		{"no task ID", "task_id", nil, 400, "INVALID_INPUT"},
		{"no method", "method", nil, 400, "INVALID_INPUT"},
		{"missing task", "task_id", "unknown-task", 409, "TASK_NOT_RUNNING"},
		{"different generation", "generation", 2, 409, "TASK_NOT_RUNNING"},
		{"different attempt", "attempt", 2, 409, "TASK_NOT_RUNNING"},
		{"different lease", "lease_id", "old-lease", 409, "TASK_NOT_RUNNING"},
		{"different process", "process_id", "old-process", 409, "STALE_PROCESS"},
		{"fenced", "", nil, 409, "TASK_NOT_RUNNING"},
		{"stopped", "", nil, 503, "WORKER_STOPPING"},
		{"legacy executor", "", nil, 422, "UNSUPPORTED_CAPABILITY"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			script := interactScript(unforeseenInteract)
			if tc.name == "legacy executor" {
				script = nil
			}
			f := newInteractWorkerFixture(t, script, nil)
			f.start(t)
			switch tc.name {
			case "fenced":
				f.w.mu.Lock()
				f.act.fenced = true
				f.w.mu.Unlock()
				_, phase, fenced := f.active()
				require.Equal(t, domain.PhaseRunning, phase)
				require.True(t, fenced)
			case "stopped":
				f.w.Stop()
			}
			body := f.body("ask", "work", true)
			if tc.key != "" {
				if tc.value == nil {
					delete(body, tc.key)
				} else {
					body[tc.key] = tc.value
				}
			}
			rec := postJSON(t, f.mux, interactPath, body)
			pendingInteractRoute(t, f, rec, "POST /interact_task returns "+tc.code+" without dispatch for "+tc.name)
			requireInteractError(t, rec, tc.status, tc.code)
			if f.exec != nil {
				require.Zero(t, f.exec.calls.Load())
			}
		})
	}
}

type interactResolverFunc func(context.Context, model.OwnerRef, []model.SecretRef) (*secrets.ResolvedSecrets, error)

func (f interactResolverFunc) Resolve(ctx context.Context, owner model.OwnerRef, refs []model.SecretRef) (*secrets.ResolvedSecrets, error) {
	return f(ctx, owner, refs)
}

func TestInteractTaskRejectsReservingAssignment(t *testing.T) {
	reserving, release := make(chan struct{}), make(chan struct{})
	allow := sync.OnceFunc(func() { close(release) })
	f := newInteractWorkerFixture(t, unforeseenInteract, func(opts *Options) {
		resolver := opts.SecretResolver
		opts.SecretResolver = interactResolverFunc(func(ctx context.Context, owner model.OwnerRef, refs []model.SecretRef) (*secrets.ResolvedSecrets, error) {
			close(reserving)
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return resolver.Resolve(ctx, owner, refs)
		})
	})
	start := f.postAsync(t, "/start_task", f.req)
	defer allow()
	awaitInteract(t, reserving)
	act, phase, fenced := f.active()
	require.NotNil(t, act)
	require.Equal(t, domain.PhaseReserving, phase)
	require.False(t, fenced)
	rec := postJSON(t, f.mux, interactPath, f.body("get", "work", false))
	allow()
	f.running(t, awaitInteract(t, start))
	pendingInteractRoute(t, f, rec, "a matching lease in PhaseReserving returns 409 TASK_NOT_RUNNING without dispatch")
	requireInteractError(t, rec, 409, "TASK_NOT_RUNNING")
	require.Zero(t, f.exec.calls.Load())
}

func (f *interactWorkerFixture) postAsync(t *testing.T, path string, body any) <-chan *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	req := httptest.NewRequestWithContext(f.ctx, http.MethodPost, path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	result := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		rec := httptest.NewRecorder()
		f.mux.ServeHTTP(rec, req)
		result <- rec
	}()
	return result
}

func checkInteractRoute(t *testing.T, f *interactWorkerFixture, _ map[string]any, requirement string) {
	t.Helper()
	require.True(t, f.mux.Match(chi.NewRouteContext(), http.MethodPost, interactPath), requirement)
}

func interactFrame(req interactFixtureRequest, event string, payload json.RawMessage, terminal bool) interactFixtureEvent {
	return interactFixtureEvent{InteractionID: req.InteractionID, EventType: event, PayloadJSON: payload, Terminal: terminal}
}

func completeInteraction(req interactFixtureRequest, emit func(interactFixtureEvent) error) error {
	return emit(interactFrame(req, "completed", json.RawMessage(`{"ok":true}`), true))
}

type heldInteractAsk struct {
	ctx     context.Context
	release chan struct{}
}

func TestInteractTaskChannelLockAndReset(t *testing.T) {
	asks := make(chan heldInteractAsk, 8)
	resets := make(chan interactResetProbe, 1)
	f := newInteractWorkerFixture(t, func(ctx context.Context, req interactFixtureRequest, emit func(interactFixtureEvent) error) error {
		switch req.Method {
		case "ask":
			release := make(chan struct{})
			asks <- heldInteractAsk{ctx, release}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-release:
			}
		case "reset":
			select {
			case probe := <-resets:
				var snapshot []error
				for _, ask := range probe.asks {
					snapshot = append(snapshot, ask.ctx.Err())
				}
				probe.observed <- snapshot
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return completeInteraction(req, emit)
	}, nil)
	f.start(t)
	checkInteractRoute(t, f, f.body("ask", " Work ", false), "get shares an active ask, normalized asks conflict, and reset cancels the selected channel or all channels before forwarding")
	work, workResult := beginHeldAsk(t, f, asks, " Work ")
	get := awaitInteract(t, f.postAsync(t, interactPath, f.body("get", "work", false)))
	require.Equal(t, http.StatusOK, get.Code, get.Body.String())
	require.NoError(t, work.ctx.Err(), "get must not cancel the ask")
	rejectBusyAsk(t, f, "WORK")
	qc, qcResult := beginHeldAsk(t, f, asks, "qc")
	resetHeldAsks(t, f, resets, "work", []heldInteractAsk{work}, []heldInteractAsk{qc})
	awaitInteract(t, workResult)
	next, nextResult := beginHeldAsk(t, f, asks, "work")
	resetHeldAsks(t, f, resets, "", []heldInteractAsk{next, qc}, nil)
	awaitInteract(t, qcResult)
	awaitInteract(t, nextResult)
	verifyInteractDefaultChannel(t, f, asks)
}

func beginHeldAsk(t *testing.T, f *interactWorkerFixture, asks <-chan heldInteractAsk, channel string) (heldInteractAsk, <-chan *httptest.ResponseRecorder) {
	t.Helper()
	result := f.postAsync(t, interactPath, f.body("ask", channel, false))
	select {
	case ask := <-asks:
		require.NoError(t, ask.ctx.Err())
		return ask, result
	case rec := <-result:
		t.Fatalf("ask %q finished before dispatch: %d %s", channel, rec.Code, rec.Body)
	case <-f.ctx.Done():
		t.Fatal("ask did not enter executor")
	}
	return heldInteractAsk{}, nil
}

func rejectBusyAsk(t *testing.T, f *interactWorkerFixture, channel string) {
	t.Helper()
	calls := f.exec.calls.Load()
	rec := awaitInteract(t, f.postAsync(t, interactPath, f.body("ask", channel, false)))
	requireInteractError(t, rec, 409, "INTERACT_BUSY")
	require.Equal(t, calls, f.exec.calls.Load(), "busy ask was dispatched")
}

func verifyInteractDefaultChannel(t *testing.T, f *interactWorkerFixture, asks <-chan heldInteractAsk) {
	t.Helper()
	first, firstResult := beginHeldAsk(t, f, asks, "")
	rejectBusyAsk(t, f, "_default")
	close(first.release)
	require.Equal(t, http.StatusOK, awaitInteract(t, firstResult).Code)
	second, secondResult := beginHeldAsk(t, f, asks, "_default")
	close(second.release)
	require.Equal(t, http.StatusOK, awaitInteract(t, secondResult).Code)
}

type interactResetProbe struct {
	asks     []heldInteractAsk
	observed chan []error
}

func resetHeldAsks(t *testing.T, f *interactWorkerFixture, resets chan<- interactResetProbe, channel string, canceled, active []heldInteractAsk) {
	t.Helper()
	probe := interactResetProbe{asks: append(append([]heldInteractAsk(nil), canceled...), active...), observed: make(chan []error, 1)}
	resets <- probe
	rec := awaitInteract(t, f.postAsync(t, interactPath, f.body("reset", channel, false)))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	snapshot := awaitInteract(t, probe.observed)
	require.Len(t, snapshot, len(probe.asks))
	for _, err := range snapshot[:len(canceled)] {
		require.ErrorIs(t, err, context.Canceled, "reset dispatched before canceling an ask")
	}
	for _, err := range snapshot[len(canceled):] {
		require.NoError(t, err, "reset canceled an unrelated ask")
	}
}

var errInteractFixtureUnsupported = executor.ErrUnsupportedCapability

func TestInteractTaskErrorBeforeHeaders(t *testing.T) {
	cases := []struct {
		name   string
		stream bool
		err    error
		status int
		code   string
	}{
		{"unsupported before first frame", true, errInteractFixtureUnsupported, 422, "UNSUPPORTED_CAPABILITY"},
		{"sync deadline without terminal", false, context.DeadlineExceeded, 504, "INTERACT_TIMEOUT"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newInteractWorkerFixture(t, func(context.Context, interactFixtureRequest, func(interactFixtureEvent) error) error { return tc.err }, nil)
			f.start(t)
			rec := postJSON(t, f.mux, interactPath, f.body("get", "work", tc.stream))
			pendingInteractRoute(t, f, rec, "pre-frame executor error returns JSON "+tc.code+" without committing NDJSON")
			requireInteractError(t, rec, tc.status, tc.code)

			require.EqualValues(t, 1, f.exec.calls.Load())
		})
	}
}

func TestInteractTaskSyncGetGeneratesUUID(t *testing.T) {
	received := make(chan interactFixtureRequest, 1)
	f := newInteractWorkerFixture(t, func(_ context.Context, req interactFixtureRequest, emit func(interactFixtureEvent) error) error {
		received <- req
		if err := emit(interactFrame(req, "tool_event", json.RawMessage(`{"state":"ready"}`), false)); err != nil {
			return err
		}
		return completeInteraction(req, emit)
	}, nil)
	f.start(t)
	rec := postJSON(t, f.mux, interactPath, f.body("get", "work", false))
	pendingInteractRoute(t, f, rec, "sync get returns {interaction_id, events, terminal} with one generated UUID shared by the executor and every frame")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	requireInteractMediaType(t, rec.Header(), "application/json")
	var result struct {
		InteractionID string                 `json:"interaction_id"`
		Events        []interactFixtureEvent `json:"events"`
		Terminal      *interactFixtureEvent  `json:"terminal"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &result))
	id, err := uuid.Parse(result.InteractionID)
	require.NoError(t, err)
	require.NotEqual(t, uuid.Nil, id)
	require.Equal(t, id.String(), result.InteractionID)
	req := awaitInteract(t, received)
	require.Equal(t, result.InteractionID, req.InteractionID)
	require.Equal(t, "get", req.Method)
	require.Equal(t, f.req.TaskID, req.TaskID)
	require.Equal(t, f.req.LeaseID, req.LeaseID)
	require.Len(t, result.Events, 1)
	require.Equal(t, interactFrame(req, "tool_event", result.Events[0].PayloadJSON, false), result.Events[0])
	require.JSONEq(t, `{"state":"ready"}`, string(result.Events[0].PayloadJSON))
	require.NotNil(t, result.Terminal)
	requireInteractTerminal(t, *result.Terminal, id.String(), "completed", "")
	require.JSONEq(t, `{"ok":true}`, string(result.Terminal.PayloadJSON))
}

type interactNDJSON struct{ scanner *bufio.Scanner }

func openInteractStream(t *testing.T, f *interactWorkerFixture, body map[string]any) interactNDJSON {
	t.Helper()
	server := httptest.NewServer(f.mux)
	t.Cleanup(server.Close)
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(f.ctx, http.MethodPost, server.URL+interactPath, bytes.NewReader(raw))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	resp, err := server.Client().Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })
	require.Equal(t, http.StatusOK, resp.StatusCode)
	requireInteractMediaType(t, resp.Header, "application/x-ndjson")
	return interactNDJSON{scanner: bufio.NewScanner(resp.Body)}
}

func (s interactNDJSON) read(t *testing.T) interactFixtureEvent {
	t.Helper()
	require.True(t, s.scanner.Scan(), "expected NDJSON frame: %v", s.scanner.Err())
	return s.decode(t)
}

func (s interactNDJSON) decode(t *testing.T) interactFixtureEvent {
	t.Helper()
	line := s.scanner.Bytes()
	require.NotContains(t, string(line), interactCanary, "canary escaped into the serialized response")
	var event interactFixtureEvent
	require.NoError(t, json.Unmarshal(line, &event))
	require.NotContains(t, event.ErrorMessage, interactCanary)
	require.NotContains(t, string(event.PayloadJSON), interactCanary)
	return event
}

func (s interactNDJSON) remaining(t *testing.T) []interactFixtureEvent {
	t.Helper()
	var events []interactFixtureEvent
	for s.scanner.Scan() {
		events = append(events, s.decode(t))
	}
	require.NoError(t, s.scanner.Err())
	return events
}

func TestInteractTaskStreamSynthesizesTerminalAfterHeaders(t *testing.T) {
	for _, tc := range []struct {
		name, code string
		err        error
	}{
		{"deadline", "INTERACT_TIMEOUT", context.DeadlineExceeded},
		{"executor error", "INTERNAL", errors.New("stream failed: " + interactCanary)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			release, returned := make(chan struct{}), make(chan struct{})
			allowReturn := sync.OnceFunc(func() { close(release) })
			defer allowReturn()
			f := newInteractWorkerFixture(t, func(ctx context.Context, req interactFixtureRequest, emit func(interactFixtureEvent) error) error {
				defer close(returned)
				if err := emit(interactFrame(req, "delta", json.RawMessage(`{"sequence":1}`), false)); err != nil {
					return err
				}
				select {
				case <-release:
					return tc.err
				case <-ctx.Done():
					return ctx.Err()
				}
			}, nil)
			f.start(t)
			body := f.body("ask", "work", true)
			const id = "stream-error-id"
			body["interaction_id"] = id
			checkInteractRoute(t, f, body, "after flushing 200 NDJSON and a delta, stream errors produce one synthetic failed terminal with the original ID")
			stream := openInteractStream(t, f, body)
			first := stream.read(t)
			require.Equal(t, id, first.InteractionID)
			require.Equal(t, "delta", first.EventType)
			require.False(t, first.Terminal)
			require.JSONEq(t, `{"sequence":1}`, string(first.PayloadJSON))
			require.False(t, interactClosed(returned), "headers and first frame must flush before executor returns")
			allowReturn()
			terminal := stream.remaining(t)
			require.Len(t, terminal, 1)
			requireInteractTerminal(t, terminal[0], id, "failed", tc.code)
			require.NotEmpty(t, terminal[0].ErrorMessage)
			require.EqualValues(t, 1, f.exec.calls.Load())
		})
	}
}

func requireInteractTerminal(t *testing.T, event interactFixtureEvent, id, eventType, errorCode string) {
	t.Helper()
	require.True(t, event.Terminal)
	require.Equal(t, id, event.InteractionID)
	require.Equal(t, eventType, event.EventType)
	require.Equal(t, errorCode, event.ErrorCode)
}

const interactHeldSuffix = "dummy-interact-" // proper canary prefix, harmless at EOF

func redactionFixtureScript(fail bool) interactScript {
	return func(_ context.Context, req interactFixtureRequest, emit func(interactFixtureEvent) error) error {
		const split = 11
		for _, frame := range []interactFixtureEvent{
			interactFrame(req, "delta", json.RawMessage(fmt.Sprintf(`{"text":%q,"content":"safe content","sibling":%q,"seq":1,"meta":{"ok":true,"values":[null,2,"safe"]}}`, "lead "+interactCanary[:split], interactCanary)), false),
			interactFrame(req, "reasoning_delta", json.RawMessage(`{"text":"safe reasoning","seq":2}`), false),
			interactFrame(req, "delta", json.RawMessage(fmt.Sprintf(`{"text":%q,"seq":3}`, interactCanary[split:]+" end "+interactHeldSuffix)), false),
			interactFrame(req, "tool_event", json.RawMessage(fmt.Sprintf(`{"text":%q,"safe":"unchanged"}`, interactCanary)), false),
		} {
			if err := emit(frame); err != nil {
				return err
			}
		}
		if fail {
			return errors.New("executor failed: " + interactCanary)
		}
		terminal := interactFrame(req, "completed", json.RawMessage(fmt.Sprintf(`{"summary":%q,"ok":true}`, interactCanary)), true)
		terminal.ErrorMessage = "diagnostic: " + interactCanary
		return emit(terminal)
	}
}

func TestInteractTaskStreamPreservesJSONAndFlushesRedaction(t *testing.T) {
	for _, tc := range []struct {
		name, terminal, code string
		fail                 bool
	}{
		{"executor terminal", "completed", "", false},
		{"synthetic terminal", "failed", "INTERNAL", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newInteractWorkerFixture(t, redactionFixtureScript(tc.fail), nil)
			access := f.start(t)
			require.Equal(t, redact.Placeholder, access.Scrub(interactCanary), "the active task must actually have the canary configured")
			body := f.body("ask", "work", true)
			const id = "redaction-stream-id"
			body["interaction_id"] = id
			checkInteractRoute(t, f, body, "NDJSON redacts JSON leaves across frames, scrubs siblings and discrete frames, and flushes held text before the terminal")
			frames := openInteractStream(t, f, body).remaining(t)
			require.NotEmpty(t, frames)
			last := frames[len(frames)-1]
			assertInteractRedactionDeltas(t, frames[:len(frames)-1], id)
			requireInteractTerminal(t, last, id, tc.terminal, tc.code)
			require.Contains(t, last.ErrorMessage, redact.Placeholder)
			if !tc.fail {
				require.JSONEq(t, fmt.Sprintf(`{"summary":%q,"ok":true}`, redact.Placeholder), string(last.PayloadJSON))
				require.Equal(t, "diagnostic: "+redact.Placeholder, last.ErrorMessage)
			}
		})
	}
}

func assertInteractRedactionDeltas(t *testing.T, frames []interactFixtureEvent, id string) {
	t.Helper()
	var delta, reasoning, content strings.Builder
	var order []string
	for _, frame := range frames {
		require.Equal(t, id, frame.InteractionID)
		require.False(t, frame.Terminal, "a terminal must be the last frame")
		var payload struct {
			Text     string          `json:"text"`
			Content  string          `json:"content"`
			Sequence int             `json:"seq"`
			Sibling  string          `json:"sibling"`
			Metadata json.RawMessage `json:"meta"`
		}
		require.NoError(t, json.Unmarshal(frame.PayloadJSON, &payload))
		switch frame.EventType {
		case "delta":
			delta.WriteString(payload.Text)
			content.WriteString(payload.Content)
			switch payload.Sequence {
			case 1:
				require.Equal(t, redact.Placeholder, payload.Sibling)
				require.JSONEq(t, `{"ok":true,"values":[null,2,"safe"]}`, string(payload.Metadata))
				order = append(order, "first delta")
			case 3:
				require.NotContains(t, payload.Text, interactHeldSuffix, "a partial canary must wait for the stream tail flush")
				order = append(order, "second delta")
			case 0:
				if payload.Text == interactHeldSuffix {
					order = append(order, "tail")
				}
			default:
				t.Fatalf("unexpected delta sequence %d", payload.Sequence)
			}
		case "reasoning_delta":
			reasoning.WriteString(payload.Text)
			require.Equal(t, 2, payload.Sequence)
			order = append(order, "reasoning")
		case "tool_event":
			require.JSONEq(t, fmt.Sprintf(`{"text":%q,"safe":"unchanged"}`, redact.Placeholder), string(frame.PayloadJSON))
			order = append(order, "discrete")
		default:
			t.Fatalf("unexpected nonterminal frame %q", frame.EventType)
		}
	}
	require.Equal(t, []string{"first delta", "reasoning", "second delta", "discrete", "tail"}, order)
	require.Equal(t, "lead "+redact.Placeholder+" end "+interactHeldSuffix, delta.String())
	require.Equal(t, "safe reasoning", reasoning.String())
	require.Equal(t, "safe content", content.String())
}

func TestInteractTaskNestedStreamRedaction(t *testing.T) {
	const (
		nestedSecretPrefix = "TEST_INTERACT_"
		nestedSecretSuffix = "CANARY"
		nestedSecret       = nestedSecretPrefix + nestedSecretSuffix
		id                 = "nested-redaction-stream-id"
	)
	script := func(_ context.Context, req interactFixtureRequest, emit func(interactFixtureEvent) error) error {
		frames := []interactFixtureEvent{
			interactFrame(req, "delta", json.RawMessage(fmt.Sprintf(
				`{"content":{"text":%q,"sibling":%q,"safe":"unchanged"},"meta":{"note":%q}}`,
				nestedSecretPrefix, nestedSecret, nestedSecret,
			)), false),
			interactFrame(req, "delta", json.RawMessage(fmt.Sprintf(
				`{"content":{"text":%q,"sibling":%q,"safe":"unchanged"},"meta":{"note":%q}}`,
				nestedSecretSuffix, "still "+nestedSecret, "still "+nestedSecret,
			)), false),
		}
		for _, frame := range frames {
			if err := emit(frame); err != nil {
				return err
			}
		}
		return emit(interactFrame(req, "completed", json.RawMessage(fmt.Sprintf(`{"summary":%q,"ok":true}`, nestedSecret)), true))
	}
	f := newInteractWorkerFixture(t, script, func(opts *Options) {
		opts.SecretResolver = secrets.NewHostResolver(secrets.HostResolverOptions{LookupEnv: func(key string) (string, bool) {
			if key != interactSecretRef {
				return "", false
			}
			return nestedSecret, true
		}})
	})
	access := f.start(t)
	require.Equal(t, redact.Placeholder, access.Scrub(nestedSecret), "TEST_INTERACT_CANARY must be configured for redaction")
	body := f.body("ask", "work", true)
	body["interaction_id"] = id
	frames := openInteractStream(t, f, body).remaining(t)
	require.Len(t, frames, 3, "two nested delta frames and a terminal are expected")
	assertNestedContentTextRedaction(t, frames[:2], nestedSecret, nestedSecretPrefix, nestedSecretSuffix)
	requireInteractTerminal(t, frames[2], id, "completed", "")
	require.JSONEq(t, fmt.Sprintf(`{"summary":%q,"ok":true}`, redact.Placeholder), string(frames[2].PayloadJSON))
}

func assertNestedContentTextRedaction(
	t *testing.T,
	frames []interactFixtureEvent,
	secret, prefix, suffix string,
) {
	t.Helper()
	var joined strings.Builder
	for index, frame := range frames {
		require.True(t, json.Valid(frame.PayloadJSON), "frame %d must remain valid JSON: %s", index, frame.PayloadJSON)
		require.NotContains(t, string(frame.PayloadJSON), secret)
		var payload struct {
			Content struct {
				Text    string `json:"text"`
				Sibling string `json:"sibling"`
				Safe    string `json:"safe"`
			} `json:"content"`
			Meta struct {
				Note string `json:"note"`
			} `json:"meta"`
		}
		require.NoError(t, json.Unmarshal(frame.PayloadJSON, &payload))
		require.NotContains(t, payload.Content.Text, prefix)
		require.NotContains(t, payload.Content.Text, suffix)
		require.NotContains(t, payload.Content.Sibling, secret)
		require.Contains(t, payload.Content.Sibling, redact.Placeholder)
		require.NotContains(t, payload.Meta.Note, secret)
		require.Contains(t, payload.Meta.Note, redact.Placeholder)
		require.Equal(t, "unchanged", payload.Content.Safe)
		joined.WriteString(payload.Content.Text)
	}
	require.NotContains(t, joined.String(), secret)
	require.Equal(t, redact.Placeholder, joined.String())
}

func TestInteractTaskNestedArrayStreamPaths(t *testing.T) {
	split := len(interactHeldSuffix)
	firstHalf, secondHalf := interactCanary[:split], interactCanary[split:]
	script := func(_ context.Context, req interactFixtureRequest, emit func(interactFixtureEvent) error) error {
		frames := []interactFixtureEvent{
			interactFrame(req, "delta", json.RawMessage(fmt.Sprintf(
				`{"choices":[{"delta":{"content":%q}},{"delta":{"content":%q}}]}`,
				"lead "+firstHalf, "other "+interactCanary,
			)), false),
			interactFrame(req, "delta", json.RawMessage(fmt.Sprintf(
				`{"choices":[{"delta":{"content":%q}},{"delta":{"content":"done"}}]}`,
				secondHalf,
			)), false),
		}
		for _, frame := range frames {
			if err := emit(frame); err != nil {
				return err
			}
		}
		return emit(interactFrame(req, "completed", json.RawMessage(`{"ok":true}`), true))
	}
	f := newInteractWorkerFixture(t, script, nil)
	f.start(t)
	body := f.body("ask", "work", true)
	const id = "nested-array-redaction-id"
	body["interaction_id"] = id
	frames := openInteractStream(t, f, body).remaining(t)
	require.GreaterOrEqual(t, len(frames), 3)
	nonTerminal := frames[:len(frames)-1]
	var choiceZero, choiceOne strings.Builder
	for _, frame := range nonTerminal {
		require.Equal(t, "delta", frame.EventType)
		require.False(t, frame.Terminal)
		require.True(t, json.Valid(frame.PayloadJSON), "nested array frame must remain valid JSON: %s", frame.PayloadJSON)
		var payload struct {
			Choices []*struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
			} `json:"choices"`
		}
		require.NoError(t, json.Unmarshal(frame.PayloadJSON, &payload))
		if len(payload.Choices) > 0 && payload.Choices[0] != nil {
			choiceZero.WriteString(payload.Choices[0].Delta.Content)
		}
		if len(payload.Choices) > 1 && payload.Choices[1] != nil {
			choiceOne.WriteString(payload.Choices[1].Delta.Content)
		}
	}
	var first struct {
		Choices []struct {
			Delta struct {
				Content string `json:"content"`
			} `json:"delta"`
		} `json:"choices"`
	}
	require.NoError(t, json.Unmarshal(nonTerminal[0].PayloadJSON, &first))
	require.Len(t, first.Choices, 2)
	require.Equal(t, "lead ", first.Choices[0].Delta.Content)
	require.Equal(t, "other "+redact.Placeholder, first.Choices[1].Delta.Content)
	require.NotContains(t, choiceZero.String(), interactCanary)
	require.Equal(t, "lead "+redact.Placeholder, choiceZero.String())
	require.NotContains(t, choiceOne.String(), interactCanary)
	require.Equal(t, "other "+redact.Placeholder+"done", choiceOne.String())
	requireInteractTerminal(t, frames[len(frames)-1], id, "completed", "")
}

func TestInteractTaskNestedTailFlush(t *testing.T) {
	script := func(_ context.Context, req interactFixtureRequest, emit func(interactFixtureEvent) error) error {
		payload := json.RawMessage(fmt.Sprintf(
			`{"choices":[{"delta":{"content":%q}}]}`,
			"prefix "+interactHeldSuffix,
		))
		if err := emit(interactFrame(req, "delta", payload, false)); err != nil {
			return err
		}
		return emit(interactFrame(req, "completed", json.RawMessage(`{"ok":true}`), true))
	}
	f := newInteractWorkerFixture(t, script, nil)
	f.start(t)
	body := f.body("ask", "work", true)
	const id = "nested-tail-flush-id"
	body["interaction_id"] = id
	frames := openInteractStream(t, f, body).remaining(t)
	require.Len(t, frames, 3, "the held nested tail must flush before the sole terminal")
	require.True(t, json.Valid(frames[0].PayloadJSON))
	require.True(t, json.Valid(frames[1].PayloadJSON))
	var first, tail struct {
		Choices []struct {
			Delta struct {
				Content string `json:"content"`
			} `json:"delta"`
		} `json:"choices"`
	}
	require.NoError(t, json.Unmarshal(frames[0].PayloadJSON, &first))
	require.NoError(t, json.Unmarshal(frames[1].PayloadJSON, &tail))
	require.Len(t, first.Choices, 1)
	require.Len(t, tail.Choices, 1)
	require.Equal(t, "prefix ", first.Choices[0].Delta.Content)
	require.Equal(t, interactHeldSuffix, tail.Choices[0].Delta.Content)
	require.Equal(t, "delta", frames[0].EventType)
	require.Equal(t, "delta", frames[1].EventType)
	require.False(t, frames[1].Terminal)
	requireInteractTerminal(t, frames[2], id, "completed", "")
}

func TestInteractTaskExitOrdering(t *testing.T) {
	for _, mode := range []string{"completion", "abort", "emergency stop", "self fence", "stop"} {
		t.Run(mode, func(t *testing.T) { testInteractTaskExit(t, mode) })
	}
}

func testInteractTaskExit(t *testing.T, mode string) {
	t.Helper()
	release, canceled := make(chan struct{}), make(chan error, 1)
	allowReturn := sync.OnceFunc(func() { close(release) })
	defer allowReturn()
	f := newInteractWorkerFixture(t, func(ctx context.Context, req interactFixtureRequest, emit func(interactFixtureEvent) error) error {
		payload := json.RawMessage(fmt.Sprintf(`{"text":%q,"sibling":%q}`, "lead "+interactHeldSuffix, interactCanary))
		if err := emit(interactFrame(req, "delta", payload, false)); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			canceled <- ctx.Err()
		case <-release:
			return errors.New("fixture released before interaction cancellation")
		}
		<-release
		return errors.New("executor exit: " + interactCanary)
	}, nil)
	access := f.start(t)
	require.Equal(t, redact.Placeholder, access.Scrub(interactCanary))
	body := f.body("ask", "work", true)
	const id = "task-exit-stream-id"
	body["interaction_id"] = id
	checkInteractRoute(t, f, body, "task "+mode+" cancels active Interact; completion removes admission and waits for the redacted final flush before clearing secrets and closing done")
	stream := openInteractStream(t, f, body)
	first := stream.read(t)
	require.Equal(t, id, first.InteractionID)
	require.Equal(t, "delta", first.EventType)
	require.False(t, first.Terminal)
	require.JSONEq(t, fmt.Sprintf(`{"text":"lead ","sibling":%q}`, redact.Placeholder), string(first.PayloadJSON))
	triggerInteractTaskExit(t, f, mode)
	require.ErrorIs(t, awaitInteract(t, canceled), context.Canceled)
	f.finish()
	if mode == "completion" {
		active, _, _ := f.active()
		require.Nil(t, active, "completion must remove the task before canceling Interact")
		calls := f.exec.calls.Load()
		rec := awaitInteract(t, f.postAsync(t, interactPath, f.body("get", "work", false)))
		requireInteractError(t, rec, 409, "TASK_NOT_RUNNING")
		require.Equal(t, calls, f.exec.calls.Load(), "a request after removal must not dispatch")
	}
	require.False(t, interactClosed(f.act.done), "task completed before the in-flight interaction returned")
	require.Equal(t, redact.Placeholder, access.Scrub(interactCanary), "secrets must remain available during the final flush")
	allowReturn()
	assertInteractTaskExitOutput(t, stream.remaining(t), id)
	awaitInteract(t, f.act.done)
	require.Equal(t, interactCanary, access.Scrub(interactCanary), "task secret state must already be cleared when done closes")
}

func triggerInteractTaskExit(t *testing.T, f *interactWorkerFixture, mode string) {
	t.Helper()
	switch mode {
	case "completion":
		f.finish()
	case "abort":
		rec := postJSON(t, f.mux, "/abort_task", ControlTaskReq{TaskID: f.req.TaskID, Generation: f.req.Generation, Attempt: f.req.Attempt, LeaseID: f.req.LeaseID, ProcessID: f.req.ProcessID})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var result ControlTaskResp
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &result))
		require.True(t, result.Accepted)
		require.True(t, result.Found)
	case "emergency stop":
		rec := postJSON(t, f.mux, "/emergency_stop", EmergencyStopReq{Generation: 1})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var result EmergencyStopResp
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &result))
		require.True(t, result.Accepted)
		require.False(t, result.Stale)
		require.Equal(t, []string{f.req.TaskID}, result.KilledTaskIDs)
	case "self fence":
		require.NoError(t, f.w.selfFence(f.ctx, nil, false))
		require.NotEqual(t, f.req.ProcessID, f.w.ProcessID())
	case "stop":
		f.w.Stop()
	default:
		t.Fatalf("unknown task exit mode %q", mode)
	}
}

func assertInteractTaskExitOutput(t *testing.T, frames []interactFixtureEvent, id string) {
	t.Helper()
	require.Len(t, frames, 2, "held text must flush before the sole terminal")
	require.Equal(t, id, frames[0].InteractionID)
	require.Equal(t, "delta", frames[0].EventType)
	require.False(t, frames[0].Terminal)
	require.JSONEq(t, fmt.Sprintf(`{"text":%q}`, interactHeldSuffix), string(frames[0].PayloadJSON))
	requireInteractTerminal(t, frames[1], id, "failed", "INTERNAL")
	require.Contains(t, frames[1].ErrorMessage, redact.Placeholder)
}
