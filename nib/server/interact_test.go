package server_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/server"
	"github.com/lonegunmanb/sofa/nib/worker"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

const (
	interactPath = "/api/v1/tasks/t1/interact"
	interactSSE  = "text/event-stream"
	interactAsk  = `{"method":"ask","interaction_id":"i1","channel":"work","payload":{"q":"status"}}`
)

func TestPublicInteractAdversarial(t *testing.T) {
	// Probe 1: N/A (the route owns no task state or background loop).
	// Probe 2: lookup rejects a stale generation; validation caps request bytes.
	// Probe 3: SSE observes commits/flushes, and worker errors use distinct wire fixtures.
	// Probe 4: SSE covers transport failure and cancellation after the first delta.
	// Probe 5: requests cross the authenticated Chi router and, for worker errors, the Dapr HTTP adapter.
	t.Run("validation", testPublicInteractValidation)
	t.Run("lookup", testPublicInteractLookup)
	t.Run("worker errors", testPublicInteractWorkerErrors)
	t.Run("response modes", testPublicInteractResponseModes)
	t.Run("SSE after first delta", testPublicInteractAfterDelta)
}

func testPublicInteractValidation(t *testing.T) {
	for _, tc := range []struct {
		name, body, code string
		status           int
		legacy, noTasks  bool
	}{
		{name: "method omitted", body: `{}`, code: "INVALID_ARGUMENT", status: 400},
		{name: "method empty", body: `{"method":""}`, code: "INVALID_ARGUMENT", status: 400},
		{name: "unknown field", body: `{"method":"get","generaton":7}`, code: "INVALID_ARGUMENT", status: 400},
		{name: "second JSON value", body: `{"method":"get"} null`, code: "INVALID_ARGUMENT", status: 400},
		{name: "oversize", body: `{"method":"get","payload":"` + strings.Repeat("x", 1<<20) + `"}`, code: "INVALID_ARGUMENT", status: 400},
		{name: "validate before capability check", body: `{`, code: "INVALID_ARGUMENT", status: 400, legacy: true},
		{name: "legacy worker", body: `{"method":"get"}`, code: "UNSUPPORTED_CAPABILITY", status: 422, legacy: true},
		{name: "require task service before decode", body: `{`, code: "TASK_SERVICE_UNAVAILABLE", status: 503, noTasks: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spy := &interactWorkerSpy{}
			lookup := runningInteractTasks()
			cfg := server.Config{Tasks: lookup, Workers: spy}
			if tc.noTasks {
				cfg.Tasks = nil
			}
			if tc.legacy {
				cfg.Workers = &fakeWorkerInvoker{}
			}
			w := &interactResponseSpy{ResponseRecorder: httptest.NewRecorder()}
			servePublicInteract(t, cfg, w, newPublicInteractRequest(tc.body, interactSSE))
			require.Empty(t, lookup.gets)
			require.Zero(t, spy.calls)
			requireInteractAPIError(t, w, tc.status, tc.code)
		})
	}
}

func testPublicInteractLookup(t *testing.T) {
	lease := runningInteractLease()
	notRunning, noApp, noLease := *lease, *lease, *lease
	notRunning.Status = model.TaskStatusQueued
	noApp.AppID = ""
	noLease.LeaseID = ""
	for _, tc := range []struct {
		name   string
		reply  *task.GetTaskResp
		err    error
		gen    string
		status int
		code   string
	}{
		{name: "RPC failure", err: errors.New("actor unavailable"), status: 502, code: "TASK_SERVICE_ERROR"},
		{name: "nil reply", status: 404, code: "TASK_NOT_FOUND"},
		{name: "unfound reply", reply: &task.GetTaskResp{}, status: 404, code: "TASK_NOT_FOUND"},
		{name: "not running", reply: &notRunning, status: 409, code: "TASK_NOT_RUNNING"},
		{name: "no app", reply: &noApp, status: 409, code: "TASK_NOT_RUNNING"},
		{name: "no lease", reply: &noLease, status: 409, code: "TASK_NOT_RUNNING"},
		{name: "stale generation", reply: lease, gen: `,"generation":6`, status: 409, code: "TASK_NOT_RUNNING"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tasks := &fakeTaskClient{getFn: func(context.Context, *task.GetTaskReq) (*task.GetTaskResp, error) {
				return tc.reply, tc.err
			}}
			spy := &interactWorkerSpy{}
			w := &interactResponseSpy{ResponseRecorder: httptest.NewRecorder()}
			req := newPublicInteractRequest(strings.TrimSuffix(interactAsk, "}")+tc.gen+"}", interactSSE)
			servePublicInteract(t, server.Config{Tasks: tasks, Workers: spy}, w, req)
			require.Equal(t, []task.GetTaskReq{{TaskID: "t1"}}, tasks.gets)
			require.Zero(t, spy.calls)
			requireInteractAPIError(t, w, tc.status, tc.code)
		})
	}
}

func testPublicInteractWorkerErrors(t *testing.T) {
	for _, tc := range []struct {
		name, accept, body, code string
		workerStatus, wantStatus int
	}{
		{"bad input", "", `{"code":"BAD_INPUT"}`, "BAD_INPUT", 400, 400},
		{"busy", "", `{"code":"INTERACT_BUSY"}`, "INTERACT_BUSY", 409, 409},
		{"SSE stale lease before headers", interactSSE, `{"code":"TASK_NOT_RUNNING"}`, "TASK_NOT_RUNNING", 409, 409},
		{"SSE unsupported before headers", interactSSE, `{"code":"UNSUPPORTED_CAPABILITY"}`, "UNSUPPORTED_CAPABILITY", 422, 422},
		{"interaction timeout", "", `{"code":"INTERACT_TIMEOUT"}`, "INTERACT_TIMEOUT", 504, 504},
		{"Dapr direct invoke", "", `{"errorCode":"ERR_DIRECT_INVOKE"}`, "WORKER_UNAVAILABLE", 500, 503},
		{"unexpected worker error", "", `{"code":"INTERNAL"}`, "BAD_GATEWAY", 500, 502},
		{"bad gateway", "", "", "WORKER_UNAVAILABLE", 502, 503},
		{"unavailable", "", "", "WORKER_UNAVAILABLE", 503, 503},
		{"worker stopping", "", `{"code":"WORKER_STOPPING"}`, "WORKER_STOPPING", 503, 503},
		{"transport error", "", "", "WORKER_UNAVAILABLE", 0, 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			hc := &http.Client{Transport: interactDaprTransport(func(*http.Request) (*http.Response, error) {
				calls++
				if tc.workerStatus == 0 {
					return nil, errors.New("worker connection refused")
				}
				return daprInteractResponse(tc.workerStatus, io.NopCloser(strings.NewReader(tc.body))), nil
			})}
			inv := daprInteractInvoker(t, daprInteractConfig{port: 3500, client: hc})
			w := &interactResponseSpy{ResponseRecorder: httptest.NewRecorder()}
			servePublicInteract(t, server.Config{Tasks: runningInteractTasks(), Workers: inv}, w,
				newPublicInteractRequest(interactAsk, tc.accept))
			require.Equal(t, 1, calls, "the error must come from the worker HTTP request")
			requireInteractAPIError(t, w, tc.wantStatus, tc.code)
		})
	}
}

func testPublicInteractResponseModes(t *testing.T) {
	for _, accept := range []string{interactSSE, "application/json"} {
		t.Run(accept, func(t *testing.T) {
			response := interactWorkerReply()
			spy := &interactWorkerSpy{invoke: func(context.Context, *worker.InteractTaskReq, func(executor.InteractEvent) error) (*worker.InteractTaskResp, error) {
				return response, nil // No streaming callbacks in either mode.
			}}
			tasks := runningInteractTasks()
			w := &interactResponseSpy{ResponseRecorder: httptest.NewRecorder()}
			servePublicInteract(t, server.Config{Tasks: tasks, Workers: spy}, w,
				newPublicInteractRequest(strings.Replace(interactAsk, `"ask"`, `"get"`, 1), accept))
			require.Equal(t, []task.GetTaskReq{{TaskID: "t1"}}, tasks.gets)
			require.Equal(t, 1, spy.calls)
			require.Equal(t, "worker/prod", spy.appID)
			require.Equal(t, worker.InteractTaskReq{
				TaskID: "t1", Generation: 7, Attempt: 3, LeaseID: "lease7", ProcessID: "p3",
				InteractionID: "i1", Channel: "work", Method: "get", Payload: json.RawMessage(`{"q":"status"}`), Stream: accept == interactSSE,
			}, spy.request)
			if accept == interactSSE {
				requireInteractSSEHeaders(t, w)
				require.Empty(t, w.Body.String())
				require.Len(t, w.flushedBodies, 1)
				return
			}
			require.Equal(t, http.StatusOK, w.Code)
			require.Equal(t, "application/json", w.Result().Header.Get("Content-Type"))
			require.Equal(t, *interactWorkerReply(), decodeResponse[worker.InteractTaskResp](t, w.ResponseRecorder))
			require.Empty(t, w.flushedBodies)
		})
	}
}

func testPublicInteractAfterDelta(t *testing.T) {
	for _, canceled := range []bool{false, true} {
		t.Run(fmt.Sprintf("canceled=%t", canceled), func(t *testing.T) {
			w := &interactResponseSpy{ResponseRecorder: httptest.NewRecorder()}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			delta := executor.InteractEvent{InteractionID: "i1", EventType: "delta", PayloadJSON: []byte(`{"n":1}`)}
			broke := errors.New("worker stream broke")
			spy := &interactWorkerSpy{invoke: func(ctx context.Context, _ *worker.InteractTaskReq, emit func(executor.InteractEvent) error) (*worker.InteractTaskResp, error) {
				require.False(t, w.committed, "no headers may commit before the first callback")
				require.Empty(t, w.flushedBodies)
				require.Empty(t, w.Body.String())
				require.NoError(t, emit(delta))
				require.Len(t, w.flushedBodies, 1, "flush the delta before returning from the invoker")
				require.Equal(t, []executor.InteractEvent{delta}, decodeInteractSSE(t, w.flushedBodies[0]))
				if canceled {
					cancel()
					require.ErrorIs(t, ctx.Err(), context.Canceled)
				}
				return nil, broke
			}}
			servePublicInteract(t, server.Config{Tasks: runningInteractTasks(), Workers: spy}, w,
				newPublicInteractRequest(interactAsk, interactSSE).WithContext(ctx))
			require.Equal(t, 1, spy.calls)
			requireInteractSSEHeaders(t, w)
			events := decodeInteractSSE(t, w.Body.String())
			if canceled {
				require.Equal(t, []executor.InteractEvent{delta}, events)
				require.Len(t, w.flushedBodies, 1)
				return
			}
			require.Len(t, events, 2)
			require.Equal(t, delta, events[0])
			require.NotEmpty(t, events[1].ErrorMessage)
			require.Equal(t, executor.InteractEvent{
				InteractionID: "i1", EventType: "failed", Terminal: true,
				ErrorCode: "WORKER_UNAVAILABLE", ErrorMessage: events[1].ErrorMessage,
			}, events[1])
			require.Len(t, w.flushedBodies, 2)
			require.Equal(t, w.Body.String(), w.flushedBodies[1], "flush the terminal after writing it")
		})
	}
}

// Require the entire body to be complete interact frames; any appended JSON
// or extra framing fails even when the expected events were present.
func decodeInteractSSE(t *testing.T, body string) []executor.InteractEvent {
	t.Helper()
	var out []executor.InteractEvent
	for body != "" {
		frame, rest, ok := strings.Cut(body, "\n\n")
		require.True(t, ok, "unterminated SSE frame: %q", body)
		data, ok := strings.CutPrefix(frame, "event: interact\ndata: ")
		require.True(t, ok, "unexpected SSE frame: %q", frame)
		require.NotContains(t, data, "\n")
		var ev executor.InteractEvent
		require.NoError(t, json.Unmarshal([]byte(data), &ev))
		out = append(out, ev)
		body = rest
	}
	return out
}

func newPublicInteractRequest(body, accept string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, interactPath, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+testAPIToken)
	r.Header.Set("Content-Type", "application/json")
	if accept != "" {
		r.Header.Set("Accept", accept)
	}
	return r
}

func servePublicInteract(t *testing.T, cfg server.Config, w *interactResponseSpy, r *http.Request) {
	t.Helper()
	h := newTestServer(t, cfg).PublicHandler()
	routes, ok := h.(chi.Routes)
	require.True(t, ok, "the public handler must expose its Chi route registration")
	h.ServeHTTP(w, r)
	if !routes.Match(chi.NewRouteContext(), r.Method, r.URL.Path) {
		require.Equal(t, http.StatusNotFound, w.Code)
		require.Equal(t, "NOT_FOUND", decodeResponse[map[string]string](t, w.ResponseRecorder)["code"])
		t.Skip("PENDING_IMPL: mount authenticated POST /api/v1/tasks/{task_id}/interact")
	}
}

type interactResponseSpy struct {
	*httptest.ResponseRecorder
	committed     bool
	flushedBodies []string
}

func (w *interactResponseSpy) WriteHeader(status int) {
	w.committed = true
	w.ResponseRecorder.WriteHeader(status)
}

func (w *interactResponseSpy) Write(data []byte) (int, error) {
	w.committed = true
	return w.ResponseRecorder.Write(data)
}

func (w *interactResponseSpy) WriteString(data string) (int, error) {
	w.committed = true
	return w.ResponseRecorder.WriteString(data)
}

func (w *interactResponseSpy) Flush() {
	w.committed = true
	w.flushedBodies = append(w.flushedBodies, w.Body.String())
	w.ResponseRecorder.Flush()
}

func requireInteractSSEHeaders(t *testing.T, w *interactResponseSpy) {
	t.Helper()
	require.Equal(t, http.StatusOK, w.Code)
	h := w.Result().Header
	require.Equal(t, interactSSE, h.Get("Content-Type"))
	require.Equal(t, "no-cache", h.Get("Cache-Control"))
	require.Equal(t, "no", h.Get("X-Accel-Buffering"))
}

func requireInteractAPIError(t *testing.T, w *interactResponseSpy, status int, code string) {
	t.Helper()
	require.Equal(t, status, w.Code)
	require.Equal(t, "application/json", w.Result().Header.Get("Content-Type"))
	require.Equal(t, code, decodeResponse[map[string]string](t, w.ResponseRecorder)["code"])
	require.Empty(t, w.flushedBodies)
}

type interactWorkerSpy struct {
	fakeWorkerInvoker
	calls   int
	appID   string
	request worker.InteractTaskReq
	invoke  func(context.Context, *worker.InteractTaskReq, func(executor.InteractEvent) error) (*worker.InteractTaskResp, error)
}

func (f *interactWorkerSpy) InteractTask(ctx context.Context, appID string, req *worker.InteractTaskReq, emit func(executor.InteractEvent) error) (*worker.InteractTaskResp, error) {
	f.calls++
	f.appID, f.request = appID, *req
	if f.invoke == nil {
		return nil, errors.New("unexpected worker call")
	}
	return f.invoke(ctx, req, emit)
}

func runningInteractLease() *task.GetTaskResp {
	return &task.GetTaskResp{Found: true, Status: model.TaskStatusRunning, Generation: 7, Attempt: 3, LeaseID: "lease7", ProcessID: "p3", AppID: "worker/prod"}
}

func runningInteractTasks() *fakeTaskClient {
	return &fakeTaskClient{getFn: func(context.Context, *task.GetTaskReq) (*task.GetTaskResp, error) {
		return runningInteractLease(), nil
	}}
}

func interactWorkerReply() *worker.InteractTaskResp {
	return &worker.InteractTaskResp{
		InteractionID: "i1",
		Events:        []executor.InteractEvent{{InteractionID: "i1", EventType: "delta", PayloadJSON: []byte(`{"n":1}`)}},
		Terminal:      &executor.InteractEvent{InteractionID: "i1", EventType: "failed", PayloadJSON: []byte(`{"partial":true}`), Terminal: true, ErrorCode: "INTERNAL", ErrorMessage: "incomplete"},
	}
}

func TestDaprInteractAdversarial(t *testing.T) {
	// Probe 1: N/A (the invoker owns no mutable task or worker state).
	// Probe 2: scanner limit tests the exact line-size boundary including JSON and delimiters.
	// Probe 3: transport requests and body reads/close are observed independently.
	// Probe 4: a callback error stops reads and closes a stream that has not reached EOF.
	// Probe 5: tests cross Dapr HTTP serialization with escaped app IDs, port fallbacks and error envelopes.
	t.Run("incremental NDJSON", testDaprInteractEarlyStop)
	t.Run("NDJSON scanner limit", testDaprInteractScannerLimit)
	t.Run("port selection and sync wire", testDaprInteractSyncWire)
	t.Run("no usable port", testDaprInteractInvalidPort)
	t.Run("structured Dapr error", testDaprInteractErrorEnvelope)
}

func testDaprInteractEarlyStop(t *testing.T) {
	const frame = `{"interaction_id":"i1","event_type":"delta","payload":{"n":1}}` + "\n"
	body := &openInteractBody{frame: strings.NewReader(frame)}
	var request *http.Request
	hc := &http.Client{Transport: interactDaprTransport(func(r *http.Request) (*http.Response, error) {
		request = r
		return daprInteractResponse(http.StatusOK, body), nil
	})}
	stop := errors.New("stop after first delta")
	var seen []executor.InteractEvent
	req := &worker.InteractTaskReq{TaskID: "t1", Method: "ask", Stream: true}
	emit := func(ev executor.InteractEvent) error {
		require.False(t, body.closed)
		require.Zero(t, body.readsPastFrame, "deliver the delta while the downstream stream is still open")
		seen = append(seen, ev)
		return stop
	}
	inv := requireDaprInteract(t, daprInteractInvoker(t, daprInteractConfig{port: 3500, client: hc}))
	_, err := inv.InteractTask(context.Background(), "worker/prod", req, emit)
	require.NotNil(t, request)
	require.Equal(t, http.MethodPost, request.Method)
	require.Equal(t, "/v1.0/invoke/worker%2Fprod/method/interact_task", request.URL.EscapedPath())
	require.Equal(t, "application/x-ndjson", request.Header.Get("Accept"))
	require.Same(t, stop, err, "callback error must be returned unchanged")
	require.Equal(t, []executor.InteractEvent{{InteractionID: "i1", EventType: "delta", PayloadJSON: []byte(`{"n":1}`)}}, seen)
	require.Zero(t, body.readsPastFrame)
	require.True(t, body.closed)
}

// The first frame is available immediately. Reading again before the callback
// stops the scan fails explicitly, so a buffering adapter cannot hang the test.
type openInteractBody struct {
	frame          *strings.Reader
	readsPastFrame int
	closed         bool
}

func (b *openInteractBody) Read(p []byte) (int, error) {
	if b.frame.Len() == 0 {
		b.readsPastFrame++
		return 0, errors.New("read past the only frame available on the open stream")
	}
	return b.frame.Read(p)
}

func (b *openInteractBody) Close() error {
	b.closed = true
	return nil
}

func testDaprInteractScannerLimit(t *testing.T) {
	const maxLine = 4 << 20
	const head = `{"interaction_id":"i1","event_type":"delta","payload":`
	for _, tc := range []struct {
		name      string
		lineBytes int // includes the newline
		wantError bool
	}{
		{"just under 4 MiB", maxLine - 1, false},
		{"over 4 MiB", maxLine + 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := `"` + strings.Repeat("x", tc.lineBytes-len(head)-len("\"\"}\n")) + `"`
			line := head + payload + "}\n"
			require.Len(t, line, tc.lineBytes)
			require.True(t, json.Valid([]byte(line)))
			hc := &http.Client{Transport: interactDaprTransport(func(*http.Request) (*http.Response, error) {
				return daprInteractResponse(http.StatusOK, io.NopCloser(strings.NewReader(line))), nil
			})}
			var seen []executor.InteractEvent
			req := &worker.InteractTaskReq{TaskID: "t1", Method: "ask", Stream: true}
			emit := func(ev executor.InteractEvent) error { seen = append(seen, ev); return nil }
			inv := requireDaprInteract(t, daprInteractInvoker(t, daprInteractConfig{port: 3500, client: hc}))
			_, err := inv.InteractTask(context.Background(), "worker", req, emit)
			if tc.wantError {
				require.ErrorIs(t, err, bufio.ErrTooLong)
				require.Empty(t, seen)
				return
			}
			require.NoError(t, err)
			require.Len(t, seen, 1)
			require.True(t, payload == string(seen[0].PayloadJSON), "want %d exact payload bytes, got %d", len(payload), len(seen[0].PayloadJSON))
			require.Equal(t, "i1", seen[0].InteractionID)
			require.Equal(t, "delta", seen[0].EventType)
		})
	}
}

func testDaprInteractSyncWire(t *testing.T) {
	const requestJSON = `{"task_id":"t1","generation":7,"attempt":3,"lease_id":"lease7","process_id":"p3","interaction_id":"i1","channel":"work","method":"get","payload":{"q":"status"}}`
	const replyJSON = `{"interaction_id":"i1","events":[{"interaction_id":"i1","event_type":"delta","payload":{"n":1}}],"terminal":{"interaction_id":"i1","event_type":"failed","payload":{"partial":true},"terminal":true,"error_code":"INTERNAL","error_message":"incomplete"}}`
	var req worker.InteractTaskReq
	require.NoError(t, json.Unmarshal([]byte(requestJSON), &req))
	require.True(t, json.Valid([]byte(replyJSON)))
	t.Setenv("DAPR_HTTP_PORT", "3301")
	providerPort, providerToken := 3303, "managed-first"
	var requests []daprInteractRequest
	hc := &http.Client{Transport: interactDaprTransport(func(r *http.Request) (*http.Response, error) {
		var data []byte
		if r.Body != nil {
			var err error
			data, err = io.ReadAll(r.Body)
			if err != nil {
				return nil, err
			}
		}
		requests = append(requests, daprInteractRequest{r.Method, r.URL.Scheme, r.URL.Host, r.URL.EscapedPath(), r.Header.Get("dapr-api-token"), string(data)})
		return daprInteractResponse(http.StatusOK, io.NopCloser(strings.NewReader(replyJSON))), nil
	})}
	inv := requireDaprInteract(t, daprInteractInvoker(t, daprInteractConfig{
		port: 3302, token: "configured", client: hc,
		portProvider: func() int { return providerPort }, tokenProvider: func() string { return providerToken },
	}))
	configured := requireDaprInteract(t, daprInteractInvoker(t, daprInteractConfig{
		port: 3302, token: "configured", client: hc, portProvider: func() int { return 0 },
	}))
	external := requireDaprInteract(t, daprInteractInvoker(t, daprInteractConfig{client: hc}))
	for _, step := range []struct {
		name, wantPort, wantToken string
		port                      int
		token                     string
		caller                    interactWorkerAPI
	}{
		{"provider beats configured and env", "3303", "managed-first", 3303, "managed-first", inv},
		{"provider changes between requests", "3304", "managed-second", 3304, "managed-second", inv},
		{"configured beats env", "3302", "configured", 0, "", configured},
		{"env fallback", "3301", "", 0, "", external},
	} {
		t.Run(step.name, func(t *testing.T) {
			providerPort, providerToken = step.port, step.token
			requests = nil
			callbacks := 0
			resp, err := step.caller.InteractTask(context.Background(), "worker/prod", &req, func(executor.InteractEvent) error {
				callbacks++
				return nil
			})
			require.NoError(t, err)
			require.Len(t, requests, 1)
			got := requests[0]
			require.Equal(t, http.MethodPost, got.method)
			require.Equal(t, "http", got.scheme)
			require.Equal(t, "127.0.0.1:"+step.wantPort, got.host)
			require.Equal(t, "/v1.0/invoke/worker%2Fprod/method/interact_task", got.path)
			require.Equal(t, step.wantToken, got.token)
			require.JSONEq(t, requestJSON, got.body)
			require.Zero(t, callbacks)
			require.Equal(t, interactWorkerReply(), resp)
		})
	}
}

type daprInteractRequest struct {
	method, scheme, host, path, token, body string
}

func testDaprInteractInvalidPort(t *testing.T) {
	for _, env := range []string{"", "0", "-1"} {
		t.Run(fmt.Sprintf("env=%q", env), func(t *testing.T) {
			t.Setenv("DAPR_HTTP_PORT", env)
			calls := 0
			hc := &http.Client{Transport: interactDaprTransport(func(*http.Request) (*http.Response, error) {
				calls++
				return nil, errors.New("unexpected downstream request")
			})}
			req := &worker.InteractTaskReq{TaskID: "t1", Method: "ask", Stream: true}
			inv := requireDaprInteract(t, daprInteractInvoker(t, daprInteractConfig{client: hc, portProvider: func() int { return 0 }}))
			callbacks := 0
			_, err := inv.InteractTask(context.Background(), "worker", req, func(executor.InteractEvent) error {
				callbacks++
				return nil
			})
			require.Error(t, err)
			require.False(t, workerHTTPStatusValue(err).IsValid(), "missing port must be a transport error")
			require.Zero(t, calls)
			require.Zero(t, callbacks)
		})
	}
}

func testDaprInteractErrorEnvelope(t *testing.T) {
	const raw = `{"errorCode":"ERR_DIRECT_INVOKE","message":"worker unavailable"}`
	require.True(t, json.Valid([]byte(raw)))
	hc := &http.Client{Transport: interactDaprTransport(func(*http.Request) (*http.Response, error) {
		return daprInteractResponse(http.StatusInternalServerError, io.NopCloser(strings.NewReader(raw))), nil
	})}
	req := &worker.InteractTaskReq{TaskID: "t1", Method: "get"}
	inv := requireDaprInteract(t, daprInteractInvoker(t, daprInteractConfig{port: 3500, client: hc}))
	_, err := inv.InteractTask(context.Background(), "worker", req, nil)
	require.Error(t, err)
	v := workerHTTPStatusValue(err)
	require.True(t, v.IsValid() && v.Kind() == reflect.Pointer && !v.IsNil(), "expected *server.WorkerHTTPStatusError, got %T", err)
	fields := v.Elem()
	for name, want := range map[string]any{"StatusCode": http.StatusInternalServerError, "Code": "ERR_DIRECT_INVOKE", "Message": "worker unavailable"} {
		f := fields.FieldByName(name)
		require.True(t, f.IsValid() && f.CanInterface(), "WorkerHTTPStatusError must expose %s", name)
		require.Equal(t, want, f.Interface(), name)
	}
}

func workerHTTPStatusValue(err error) reflect.Value {
	for err != nil {
		v := reflect.ValueOf(err)
		typ := v.Type()
		if typ.Kind() == reflect.Pointer {
			typ = typ.Elem()
		}
		if typ.PkgPath() == reflect.TypeOf(server.DaprWorkerInvoker{}).PkgPath() && typ.Name() == "WorkerHTTPStatusError" {
			return v
		}
		err = errors.Unwrap(err)
	}
	return reflect.Value{}
}

type interactWorkerAPI interface {
	InteractTask(context.Context, string, *worker.InteractTaskReq, func(executor.InteractEvent) error) (*worker.InteractTaskResp, error)
}

func requireDaprInteract(t *testing.T, inv server.DaprWorkerInvoker) interactWorkerAPI {
	t.Helper()
	if _, present := reflect.TypeOf(inv).MethodByName("InteractTask"); !present {
		t.Skip("PENDING_IMPL: DaprWorkerInvoker.InteractTask performs streaming Dapr HTTP service invocation with the caller context")
	}
	api, ok := any(inv).(interactWorkerAPI)
	require.True(t, ok, "DaprWorkerInvoker.InteractTask must match WorkerInteractInvoker")
	return api
}

type daprInteractConfig struct {
	port          int
	portProvider  func() int
	token         string
	tokenProvider func() string
	client        *http.Client
}

func daprInteractInvoker(t *testing.T, cfg daprInteractConfig) server.DaprWorkerInvoker {
	t.Helper()
	var inv server.DaprWorkerInvoker
	if _, present := reflect.TypeOf(inv).MethodByName("InteractTask"); !present {
		return inv // The public route test can still issue its request before gating on registration.
	}
	v := reflect.ValueOf(&inv).Elem()
	for name, value := range map[string]any{
		"HTTPPort": cfg.port, "HTTPPortProvider": cfg.portProvider, "APIToken": cfg.token,
		"APITokenProvider": cfg.tokenProvider, "HTTPClient": cfg.client,
	} {
		field, val := v.FieldByName(name), reflect.ValueOf(value)
		require.True(t, field.IsValid() && field.CanSet() && field.Type() == val.Type(), "DaprWorkerInvoker.%s must be a settable %s", name, val.Type())
		field.Set(val)
	}
	return inv
}

type interactDaprTransport func(*http.Request) (*http.Response, error)

func (f interactDaprTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		defer func() { _ = r.Body.Close() }()
	}
	return f(r)
}

func daprInteractResponse(status int, body io.ReadCloser) *http.Response {
	return &http.Response{StatusCode: status, Status: fmt.Sprintf("%d %s", status, http.StatusText(status)), Header: make(http.Header), Body: body}
}
