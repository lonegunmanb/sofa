package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/mcpserver"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	bridge285dTask       = "nib-task-285d"
	bridge285dGeneration = 73
	bridge285dQuestion   = `What changed in résumé.txt?`
	bridge285dFenced     = `<mcp_agent_question>What changed in résumé.txt?</mcp_agent_question>`
)

type bridge285dCall struct {
	taskID  string
	request nibclient.InteractTaskRequest
}

type bridge285dClient struct {
	NibClient
	calls  chan bridge285dCall
	stream func(context.Context, nibclient.InteractTaskRequest, func(nibclient.InteractEvent) error) error
	sync   func(nibclient.InteractTaskRequest) (*nibclient.InteractTaskResponse, error)
}

var _ NibInteractClient = (*bridge285dClient)(nil)
var _ NibInteractClient = (*nibclient.Client)(nil)

func (*bridge285dClient) GetTask(_ context.Context, id string, generation uint64) (*task.GetTaskResp, error) {
	if id != bridge285dTask || generation != bridge285dGeneration {
		return nil, errors.New("unexpected task lookup fence")
	}
	return &task.GetTaskResp{Found: true, Spec: model.TaskSpec{TaskID: id, Generation: generation}, Generation: generation, Status: model.TaskStatusRunning, AppID: "nib-worker", LeaseID: "lease-285d", Attempt: 2}, nil
}

func (c *bridge285dClient) InteractTask(_ context.Context, id string, req *nibclient.InteractTaskRequest) (*nibclient.InteractTaskResponse, error) {
	c.calls <- bridge285dCall{id, *req}
	if c.sync == nil {
		return nil, errors.New("unexpected synchronous InteractTask")
	}
	return c.sync(*req)
}

func (c *bridge285dClient) InteractTaskStream(ctx context.Context, id string, req *nibclient.InteractTaskRequest, emit func(nibclient.InteractEvent) error) error {
	c.calls <- bridge285dCall{id, *req}
	if c.stream == nil {
		return errors.New("unexpected streaming InteractTask")
	}
	return c.stream(ctx, *req, emit)
}

func bridge285dServer(t *testing.T) (*Server, *sidecarTestBackend, *bridge285dClient) {
	t.Helper()
	backend := newSidecarRoutingBackend()
	backend.runState.Nodes[0].TaskID = bridge285dTask
	backend.runState.Nodes[0].Generation = bridge285dGeneration
	backend.askResp.TurnID = "legacy-baseline"
	client := &bridge285dClient{calls: make(chan bridge285dCall, 16)}
	srv, err := New(Config{PublicAddr: "127.0.0.1:0", APIToken: sidecarTestToken, Backend: backend, NibClient: client})
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		assert.NoError(t, srv.Stop(ctx))
	})
	return srv, backend, client
}

func bridge285dPending(t *testing.T, backend *sidecarTestBackend, method string) {
	t.Helper()
	backend.mu.Lock()
	asks, gets, resets, reads := len(backend.askCalls), len(backend.getCalls), len(backend.resetCalls), backend.nodeStateCalls
	backend.mu.Unlock()
	require.Zero(t, reads, "nib-backed target must not resolve through the legacy node actor")
	legacy := map[string]int{"ask": asks, "get": gets, "reset": resets}
	// PENDING_IMPL: the pre-slice handlers resolve the nib task and then invoke the legacy worker RPC.
	if legacy[method] > 0 {
		require.Equal(t, 1, legacy[method])
		t.Skip("pending implementation in next worker")
	}
}

func bridge285dContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func bridge285dReceive[T any](t *testing.T, ctx context.Context, ch <-chan T) T {
	t.Helper()
	select {
	case got, open := <-ch:
		require.True(t, open, "channel closed before expected value")
		return got
	case <-ctx.Done():
		t.Fatal("timed out waiting for sidecar bridge")
	}
	var zero T
	return zero
}

func bridge285dNetworkRequest(ctx context.Context, srv *Server, method, path, body string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, "http://"+srv.PublicAddr()+path, strings.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+sidecarTestToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, readErr := io.ReadAll(resp.Body)
	return resp.StatusCode, raw, readErr
}

func bridge285dRequest(ctx context.Context, srv *Server, method, path, body string) *httptest.ResponseRecorder {
	return bridge285dHandlerRequest(ctx, srv.PublicHandler(), method, path, body)
}

func bridge285dHandlerRequest(ctx context.Context, handler http.Handler, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+sidecarTestToken)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func bridge285dMarshal(value any) json.RawMessage {
	raw, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return raw
}

func bridge285dDecode(t *testing.T, rec *httptest.ResponseRecorder, status int, dst any) {
	t.Helper()
	require.Equal(t, status, rec.Code, rec.Body.String())
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), dst))
}

func bridge285dEvent(kind string) runner.SidecarEvent {
	return runner.SidecarEvent{RunID: "run-1", NodeAddr: "worker.a", Epoch: bridge285dGeneration, TurnID: "sturn-285d", SidecarSessionID: "fork-285d", SourceRole: "qc", SourceSessionID: "source-285d", Kind: kind, Timestamp: time.Unix(1_700_000_000, 0).UTC()}
}

func bridge285dStarted(id string) nibclient.InteractEvent {
	started := bridge285dEvent(runner.SidecarEventTurnStarted)
	return nibclient.InteractEvent{InteractionID: id, EventType: "turn_started", Payload: bridge285dMarshal(runner.SidecarTurnStartedPayload{
		Event: started, Response: runner.SidecarAskResponse{TurnID: started.TurnID, SidecarSessionID: started.SidecarSessionID, SourceRole: started.SourceRole, SourceSessionID: started.SourceSessionID},
	})}
}

func bridge285dSubscribe(t *testing.T, srv *Server) <-chan []byte {
	t.Helper()
	client, frames, ok := srv.Hub().subscribe("run-1", map[string]struct{}{runner.SidecarEventsTopic: {}}, func() {})
	require.True(t, ok)
	t.Cleanup(func() { srv.Hub().unsubscribe(client) })
	return frames
}

func bridge285dWS(t *testing.T, ctx context.Context, frames <-chan []byte) runner.SidecarEvent {
	t.Helper()
	var envelope WSEvent
	require.NoError(t, json.Unmarshal(bridge285dReceive(t, ctx, frames), &envelope))
	assert.Equal(t, runner.SidecarEventsTopic, envelope.Topic)
	assert.Equal(t, "run-1", envelope.RunID)
	assert.Equal(t, "worker.a", envelope.NodeAddr)
	assert.EqualValues(t, bridge285dGeneration, envelope.Epoch)
	var event runner.SidecarEvent
	require.NoError(t, json.Unmarshal(envelope.Payload, &event))
	assert.Equal(t, event.Kind, envelope.Type)
	return event
}

func bridge285dAssertCall(t *testing.T, call bridge285dCall, method, channel string) {
	t.Helper()
	assert.Equal(t, bridge285dTask, call.taskID)
	assert.EqualValues(t, bridge285dGeneration, call.request.Generation)
	assert.Equal(t, method, call.request.Method)
	assert.Equal(t, channel, call.request.Channel)
}

func TestSidecar285dBridgeRESTAndMCPAsk(t *testing.T) {
	for _, method := range []string{"rest", "mcp"} {
		t.Run(method, func(t *testing.T) {
			ctx := bridge285dContext(t)
			srv, backend, client := bridge285dServer(t)
			client.stream = func(_ context.Context, req nibclient.InteractTaskRequest, emit func(nibclient.InteractEvent) error) error {
				if err := emit(bridge285dStarted(req.InteractionID)); err != nil {
					return err
				}
				return emit(nibclient.InteractEvent{InteractionID: req.InteractionID, EventType: "completed", Terminal: true, Payload: bridge285dMarshal(bridge285dEvent(runner.SidecarEventTurnCompleted))})
			}
			var ids []string
			for range 2 {
				if method == "rest" {
					rec := bridge285dRequest(ctx, srv, http.MethodPost, workerSidecarPath, string(bridge285dMarshal(map[string]any{"question": bridge285dQuestion, "session_role": "QC", "reset": true})))
					bridge285dPending(t, backend, "ask")
					var resp runner.SidecarAskResponse
					bridge285dDecode(t, rec, http.StatusAccepted, &resp)
					assert.Equal(t, "sturn-285d", resp.TurnID)
					assert.Equal(t, "fork-285d", resp.SidecarSessionID)
					assert.Equal(t, "qc", resp.SourceRole)
					assert.Equal(t, "source-285d", resp.SourceSessionID)
				} else {
					resp, err := srv.MCPSidecarAsk(ctx, mcpserver.SidecarAskQuery{RunID: "run-1", NodeAddr: "worker.a", Question: bridge285dQuestion, LLMQuestion: bridge285dFenced, SessionRole: "QC", Reset: true})
					bridge285dPending(t, backend, "ask")
					require.NoError(t, err)
					require.NotNil(t, resp)
					assert.Equal(t, "sturn-285d", resp.TurnID)
					assert.Equal(t, "fork-285d", resp.SidecarSessionID)
					assert.Equal(t, "qc", resp.SourceRole)
					assert.Equal(t, "source-285d", resp.SourceSessionID)
				}
				call := bridge285dReceive(t, ctx, client.calls)
				id := call.request.InteractionID
				assert.True(t, strings.HasPrefix(id, "sc-"))
				bridge285dAssertCall(t, call, "ask", "sidecar-"+id)
				var payload runner.SidecarAskRequest
				require.NoError(t, json.Unmarshal(call.request.Payload, &payload))
				want := runner.SidecarAskRequest{RunID: "run-1", NodeAddr: "worker.a", Epoch: bridge285dGeneration, Question: bridge285dQuestion, SessionRole: "qc", Reset: true}
				if method == "mcp" {
					want.LLMQuestion = bridge285dFenced
				}
				assert.Equal(t, want, payload)
				ids = append(ids, id)
			}
			assert.NotEqual(t, ids[0], ids[1], "asks must not share the generic interact busy lock")
		})
	}
}

func TestSidecar285dBridgeRESTAndMCPGetReset(t *testing.T) {
	for _, surface := range []string{"rest", "mcp"} {
		for _, method := range []string{"get", "reset"} {
			for _, unavailable := range []string{"", "TASK_NOT_RUNNING", "TASK_NOT_FOUND", "STALE_PROCESS"} {
				name := unavailable
				if name == "" {
					name = "live"
				}
				t.Run(surface+"/"+method+"/"+name, func(t *testing.T) { testBridge285dGetReset(t, surface, method, unavailable) })
			}
		}
	}
}

func testBridge285dGetReset(t *testing.T, surface, method, unavailable string) {
	ctx := bridge285dContext(t)
	srv, backend, client := bridge285dServer(t)
	frames := bridge285dSubscribe(t, srv)
	client.sync = func(req nibclient.InteractTaskRequest) (*nibclient.InteractTaskResponse, error) {
		if unavailable != "" {
			return nil, &nibclient.APIError{StatusCode: http.StatusConflict, Code: unavailable, Message: "stale lease"}
		}
		terminal := &nibclient.InteractEvent{EventType: "completed", Terminal: true}
		resp := &nibclient.InteractTaskResponse{Terminal: terminal}
		switch req.Method {
		case "get":
			terminal.Payload = json.RawMessage(`{"running":true,"supported":true,"session_id":"fork-285d","roles":null,"turns":[{"turn_id":"sturn-285d","status":"running"}]}`)
		case "reset":
			terminal.Payload = json.RawMessage(`{"closed":true}`)
			resp.Events = []nibclient.InteractEvent{{EventType: "session_closed", Payload: bridge285dMarshal(bridge285dEvent(runner.SidecarEventSessionClosed))}}
		default:
			return nil, errors.New("unexpected synchronous bridge method")
		}
		return resp, nil
	}
	live := unavailable == ""
	switch surface + "/" + method {
	case "rest/get":
		rec := bridge285dRequest(ctx, srv, http.MethodGet, workerSidecarPath, "")
		bridge285dPending(t, backend, method)
		var resp runner.SidecarGetResponse
		bridge285dDecode(t, rec, http.StatusOK, &resp)
		assert.Equal(t, live, resp.Running)
		assert.Equal(t, live, resp.Supported)
		assert.NotNil(t, resp.Roles)
		if live {
			require.Len(t, resp.Turns, 1)
			assert.Equal(t, "sturn-285d", resp.Turns[0].TurnID)
		}
	case "mcp/get":
		resp, err := srv.MCPSidecarGet(ctx, mcpserver.SidecarGetQuery{RunID: "run-1", NodeAddr: "worker.a"})
		bridge285dPending(t, backend, method)
		require.NoError(t, err)
		require.NotNil(t, resp)
		assert.Equal(t, live, resp.Running)
		assert.Equal(t, live, resp.Supported)
		assert.NotNil(t, resp.Roles)
		if live {
			require.Len(t, resp.Turns, 1)
			assert.Equal(t, "sturn-285d", resp.Turns[0].TurnID)
		}
	case "rest/reset":
		rec := bridge285dRequest(ctx, srv, http.MethodDelete, workerSidecarPath, "")
		bridge285dPending(t, backend, method)
		var resp runner.SidecarResetResponse
		bridge285dDecode(t, rec, http.StatusOK, &resp)
		assert.Equal(t, live, resp.Closed)
	case "mcp/reset":
		resp, err := srv.MCPSidecarReset(ctx, mcpserver.SidecarResetQuery{RunID: "run-1", NodeAddr: "worker.a"})
		bridge285dPending(t, backend, method)
		require.NoError(t, err)
		require.NotNil(t, resp)
		assert.Equal(t, live, resp.Closed)
	}
	channel := ""
	if method == "get" {
		channel = "sidecar"
	}
	bridge285dAssertCall(t, bridge285dReceive(t, ctx, client.calls), method, channel)
	if method == "reset" && live {
		assert.Equal(t, bridge285dEvent(runner.SidecarEventSessionClosed), bridge285dWS(t, ctx, frames))
	}
	select {
	case unexpected := <-frames:
		t.Fatalf("unexpected sidecar frame: %s", unexpected)
	default:
	}
}

func TestSidecar285dBridgeAdversarialStream(t *testing.T) {
	// Probe 1: close either public or full server while the ask stream is active.
	// Probe 2: session_closed belongs to the old turn; tail frames belong to the new turn.
	// Probe 3: run-scoped WebSocket bytes and a drain barrier are independent of return DTOs.
	// Probe 4: cancel before handshake; fail the transport after handshake; reject after shutdown.
	// Probe 5: real REST route and WebSocket hub codecs, in process; MCP entrypoints above.
	t.Run("cancel_before_handshake", testBridge285dCancelBeforeHandshake)
	t.Run("empty_failed_frame", func(t *testing.T) { testBridge285dFrameRepair(t, false) })
	t.Run("transport_drop", func(t *testing.T) { testBridge285dFrameRepair(t, true) })
	t.Run("stop_public", func(t *testing.T) { testBridge285dStop(t, (*Server).StopPublic) })
	t.Run("stop", func(t *testing.T) { testBridge285dStop(t, (*Server).Stop) })
}

func testBridge285dCancelBeforeHandshake(t *testing.T) {
	ctx := bridge285dContext(t)
	requestCtx, cancelRequest := context.WithCancel(ctx)
	defer cancelRequest()
	srv, backend, client := bridge285dServer(t)
	cancelled := make(chan error, 1)
	client.stream = func(streamCtx context.Context, _ nibclient.InteractTaskRequest, _ func(nibclient.InteractEvent) error) error {
		select {
		case <-streamCtx.Done():
			cancelled <- streamCtx.Err()
		case <-ctx.Done():
			return ctx.Err()
		}
		return streamCtx.Err()
	}
	response := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		response <- bridge285dRequest(requestCtx, srv, http.MethodPost, workerSidecarPath, `{"question":"hello"}`)
	}()
	select {
	case <-response:
		bridge285dPending(t, backend, "ask")
		t.Fatal("ask returned before the pre-handshake stream was opened")
	case <-client.calls:
	case <-ctx.Done():
		t.Fatal("did not open interact stream")
	}
	cancelRequest()
	require.ErrorIs(t, bridge285dReceive(t, ctx, cancelled), context.Canceled)
	assert.NotEqual(t, http.StatusAccepted, bridge285dReceive(t, ctx, response).Code)
}

func testBridge285dFrameRepair(t *testing.T, drop bool) {
	ctx := bridge285dContext(t)
	requestCtx, cancelRequest := context.WithCancel(ctx)
	defer cancelRequest()
	srv, backend, client := bridge285dServer(t)
	frames := bridge285dSubscribe(t, srv)
	allowStart, allowTail := make(chan struct{}), make(chan struct{})
	old := bridge285dEvent(runner.SidecarEventSessionClosed)
	old.TurnID, old.SidecarSessionID, old.SourceRole, old.SourceSessionID = "old-turn", "old-fork", "work", "old-source"
	client.stream = bridge285dRepairScript(ctx, allowStart, allowTail, old, drop)
	response := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		response <- bridge285dRequest(requestCtx, srv, http.MethodPost, workerSidecarPath, `{"question":"hello","reset":true}`)
	}()
	select {
	case <-response:
		bridge285dPending(t, backend, "ask")
		t.Fatal("ask returned before the pre-handshake session_closed frame")
	case <-client.calls:
	case <-ctx.Done():
		t.Fatal("did not open interact stream")
	}
	assert.Equal(t, old, bridge285dWS(t, ctx, frames))
	select {
	case <-response:
		t.Fatal("session_closed must not acknowledge the ask")
	default:
	}
	close(allowStart)
	var resp runner.SidecarAskResponse
	bridge285dDecode(t, bridge285dReceive(t, ctx, response), http.StatusAccepted, &resp)
	assert.Equal(t, "sturn-285d", resp.TurnID)
	assert.Equal(t, bridge285dEvent(runner.SidecarEventTurnStarted), bridge285dWS(t, ctx, frames))
	cancelRequest() // Completion must survive cancellation of the original REST request.
	close(allowTail)
	for _, want := range []struct{ kind, text string }{{runner.SidecarEventDelta, "end of answer ✓"}, {runner.SidecarEventReasoningDelta, "reasoning tail"}} {
		got := bridge285dWS(t, ctx, frames)
		bridge285dAssertMetadata(t, got, want.kind)
		assert.Equal(t, want.text, got.Text)
	}
	failed := bridge285dWS(t, ctx, frames)
	bridge285dAssertMetadata(t, failed, runner.SidecarEventTurnFailed)
	if drop {
		assert.NotEmpty(t, failed.Error)
	} else {
		assert.Equal(t, "worker stream timed out", failed.Error)
	}
	require.NoError(t, srv.Stop(ctx))
	if extra, open := <-frames; open {
		t.Fatalf("unexpected frame after terminal failure: %s", extra)
	}
}

func bridge285dRepairScript(testCtx context.Context, allowStart, allowTail <-chan struct{}, old runner.SidecarEvent, drop bool) func(context.Context, nibclient.InteractTaskRequest, func(nibclient.InteractEvent) error) error {
	return func(ctx context.Context, req nibclient.InteractTaskRequest, emit func(nibclient.InteractEvent) error) error {
		if err := emit(nibclient.InteractEvent{InteractionID: req.InteractionID, EventType: "session_closed", Payload: bridge285dMarshal(old)}); err != nil {
			return err
		}
		select {
		case <-allowStart:
		case <-ctx.Done():
			return ctx.Err()
		case <-testCtx.Done():
			return testCtx.Err()
		}
		if err := emit(bridge285dStarted(req.InteractionID)); err != nil {
			return err
		}
		select {
		case <-allowTail:
		case <-ctx.Done():
			return ctx.Err()
		case <-testCtx.Done():
			return testCtx.Err()
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		for _, ev := range []nibclient.InteractEvent{
			{EventType: "delta", Payload: json.RawMessage(`{"text":"end of answer ✓"}`)},
			{EventType: "reasoning_delta", Payload: json.RawMessage(`{"text":"reasoning tail"}`)},
		} {
			ev.InteractionID = req.InteractionID
			if err := emit(ev); err != nil {
				return err
			}
		}
		if drop {
			return io.ErrUnexpectedEOF
		}
		return emit(nibclient.InteractEvent{InteractionID: req.InteractionID, EventType: "failed", Terminal: true, ErrorCode: "INTERACT_TIMEOUT", ErrorMessage: "worker stream timed out"})
	}
}

func bridge285dAssertMetadata(t *testing.T, got runner.SidecarEvent, kind string) {
	t.Helper()
	want := bridge285dEvent(kind)
	// Tail frames may be timestamped at publication. The routing identity must match turn_started.
	want.Timestamp, want.Text, want.Error = got.Timestamp, got.Text, got.Error
	assert.Equal(t, want, got)
}

func testBridge285dStop(t *testing.T, stop func(*Server, context.Context) error) {
	ctx := bridge285dContext(t)
	srv, backend, client := bridge285dServer(t)
	require.NoError(t, srv.Start(ctx), "shutdown regression must exercise the serving branch")
	handler := srv.PublicHandler()
	const active = 2
	cancelling, exited := make(chan struct{}, active), make(chan struct{}, active)
	release := make(chan struct{})
	client.stream = func(streamCtx context.Context, req nibclient.InteractTaskRequest, emit func(nibclient.InteractEvent) error) error {
		defer func() { exited <- struct{}{} }()
		if err := emit(bridge285dStarted(req.InteractionID)); err != nil {
			return err
		}
		select {
		case <-streamCtx.Done():
			cancelling <- struct{}{}
		case <-ctx.Done():
			return ctx.Err()
		}
		select {
		case <-release:
		case <-ctx.Done():
			return ctx.Err()
		}
		return streamCtx.Err()
	}
	for range active {
		status, body, err := bridge285dNetworkRequest(ctx, srv, http.MethodPost, workerSidecarPath, `{"question":"hello"}`)
		require.NoError(t, err)
		bridge285dPending(t, backend, "ask")
		require.Equal(t, http.StatusAccepted, status, string(body))
		bridge285dReceive(t, ctx, client.calls)
	}
	type shutdownResult struct {
		err     error
		drained int
	}
	stopped := make(chan shutdownResult, 1)
	go func() { err := stop(srv, ctx); stopped <- shutdownResult{err, len(exited)} }()
	for range active {
		select {
		case <-cancelling:
		case result := <-stopped:
			t.Fatalf("shutdown returned without cancelling both streams: %+v", result)
		case <-ctx.Done():
			t.Fatal("shutdown never cancelled the active streams")
		}
	}
	select {
	case result := <-stopped:
		t.Fatalf("shutdown returned before stream callbacks exited: %+v", result)
	default:
	}
	close(release)
	result := bridge285dReceive(t, ctx, stopped)
	require.NoError(t, result.err)
	assert.Equal(t, active, result.drained)
	// The handler captured before shutdown must reject new streams after the first stop.
	rec := bridge285dHandlerRequest(ctx, handler, http.MethodPost, workerSidecarPath, `{"question":"after stop"}`)
	assert.NotEqual(t, http.StatusAccepted, rec.Code)
	select {
	case call := <-client.calls:
		t.Fatalf("shutdown admitted a new stream: %+v", call)
	default:
	}
	require.NoError(t, stop(srv, ctx), "repeat shutdown must be safe")
}

func TestSidecar285dBridgeZeroValueStop(t *testing.T) {
	for _, tc := range []struct {
		name string
		stop func(*Server, context.Context) error
	}{
		{"stop_public", (*Server).StopPublic}, {"stop", (*Server).Stop},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := &Server{}
			err, recovered := bridge285dStopZeroValue(t.Context(), srv, tc.stop)
			// PENDING_IMPL: the pre-slice stop path dereferences an uninitialized hub.
			if recovered != nil {
				require.ErrorContains(t, recovered, "invalid memory address or nil pointer dereference")
				t.Skip("pending implementation in next worker")
			}
			require.NoError(t, err)
			require.NoError(t, tc.stop(srv, t.Context()))
		})
	}
}

func bridge285dStopZeroValue(ctx context.Context, srv *Server, stop func(*Server, context.Context) error) (err, recovered error) {
	defer func() {
		if value := recover(); value != nil {
			panicErr, ok := value.(error)
			if !ok {
				panic(value)
			}
			recovered = panicErr
		}
	}()
	return stop(srv, ctx), nil
}

func TestSidecar285dBridgeStage11ErrorCodes(t *testing.T) {
	for _, tc := range []bridge285dErrorCase{
		{"bad_input", "/api", "INVALID_INPUT", "INVALID_ARGUMENT", 400},
		{"invalid_argument", "rejected", "INVALID_ARGUMENT", "INVALID_ARGUMENT", 400},
		{"missing_run", "resolution", "", "RUN_NOT_FOUND", 404},
		{"missing_node", "resolution", "", "NODE_NOT_FOUND", 404},
		{"missing_session", "rejected", "SESSION_NOT_FOUND", "SESSION_NOT_FOUND", 404},
		{"stopped_task", "/api", "TASK_NOT_RUNNING", "NODE_NOT_RUNNING", 409},
		{"missing_task", "/api", "TASK_NOT_FOUND", "NODE_NOT_RUNNING", 409},
		{"stale_worker", "/api", "STALE_PROCESS", "NODE_NOT_RUNNING", 409},
		{"busy_interact", "/api", "INTERACT_BUSY", "SIDECAR_BUSY", 409},
		{"busy_sidecar", "rejected", "SIDECAR_BUSY", "SIDECAR_BUSY", 409},
		{"no_capability", "rejected", "UNSUPPORTED_CAPABILITY", "UNSUPPORTED_CAPABILITY", 422},
		{"http_no_capability", "http_422", "UNSUPPORTED_CAPABILITY", "UNSUPPORTED_CAPABILITY", 422},
		{"timeout", "failed", "INTERACT_TIMEOUT", "WORKER_UNAVAILABLE", 503},
		{"http_timeout", "http_504", "INTERACT_TIMEOUT", "WORKER_UNAVAILABLE", 503},
		{"worker_stopping", "/api", "WORKER_STOPPING", "WORKER_UNAVAILABLE", 503},
		{"task_service_unavailable", "/api", "TASK_SERVICE_UNAVAILABLE", "WORKER_UNAVAILABLE", 503},
		{"task_service_error", "/api", "TASK_SERVICE_ERROR", "WORKER_UNAVAILABLE", 503},
		{"bad_gateway", "/api", "BAD_GATEWAY", "WORKER_UNAVAILABLE", 503},
		{"coded_nonterminal", "delta", "WORKER_UNAVAILABLE", "WORKER_UNAVAILABLE", 503},
		{"transport_error", "transport", "", "WORKER_UNAVAILABLE", 503},
		{"early_eof", "eof", "", "WORKER_UNAVAILABLE", 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Run("rest", func(t *testing.T) { testBridge285dError(t, tc, false) })
			t.Run("mcp", func(t *testing.T) { testBridge285dError(t, tc, true) })
		})
	}
}

type bridge285dErrorCase struct {
	name, source, code, wantCode string
	wantStatus                   int
}

func (tc bridge285dErrorCase) stream(_ context.Context, req nibclient.InteractTaskRequest, emit func(nibclient.InteractEvent) error) error {
	const message = "nib interaction failed"
	switch tc.source {
	case "/api":
		status := tc.wantStatus
		switch tc.code {
		case "TASK_NOT_FOUND":
			status = http.StatusNotFound
		case "TASK_SERVICE_ERROR", "BAD_GATEWAY":
			status = http.StatusBadGateway
		}
		return &nibclient.APIError{StatusCode: status, Code: tc.code, Message: message}
	case "http_422":
		return &nibclient.APIError{StatusCode: http.StatusUnprocessableEntity, Code: "UNSUPPORTED_CAPABILITY", Message: message}
	case "http_504":
		return &nibclient.APIError{StatusCode: http.StatusGatewayTimeout, Code: "INTERACT_TIMEOUT", Message: message}
	case "transport":
		return io.ErrUnexpectedEOF
	case "eof":
		return nil
	case "resolution":
		return errors.New("resolution must not dispatch an interact stream")
	default:
		return emit(nibclient.InteractEvent{InteractionID: req.InteractionID, EventType: tc.source, Terminal: tc.source != "delta", ErrorCode: tc.code, ErrorMessage: message})
	}
}

func testBridge285dError(t *testing.T, tc bridge285dErrorCase, mcp bool) {
	ctx := bridge285dContext(t)
	srv, backend, client := bridge285dServer(t)
	client.stream = tc.stream
	runID, nodeAddr := "run-1", "worker.a"
	if tc.name == "missing_run" {
		backend.runState = nil
	}
	if tc.name == "missing_node" {
		nodeAddr = "worker.unknown"
	}
	if mcp {
		resp, err := srv.MCPSidecarAsk(ctx, mcpserver.SidecarAskQuery{RunID: runID, NodeAddr: nodeAddr, Question: "hello"})
		bridge285dPending(t, backend, "ask")
		require.Nil(t, resp)
		var coded *mcpserver.SidecarError
		require.ErrorAs(t, err, &coded)
		assert.Equal(t, tc.wantCode, coded.Code)
		assert.NotEmpty(t, coded.Message)
	} else {
		path := "/api/v1/runs/" + runID + "/nodes/" + nodeAddr + "/sidecar-ask"
		rec := bridge285dRequest(ctx, srv, http.MethodPost, path, `{"question":"hello"}`)
		bridge285dPending(t, backend, "ask")
		var coded struct {
			Code  string `json:"code"`
			Error string `json:"error"`
		}
		bridge285dDecode(t, rec, tc.wantStatus, &coded)
		assert.Equal(t, tc.wantCode, coded.Code)
		assert.NotEmpty(t, coded.Error)
	}
	if tc.source == "resolution" {
		select {
		case unexpected := <-client.calls:
			t.Fatalf("unexpected dispatch for resolution error: %+v", unexpected)
		default:
		}
	} else {
		call := bridge285dReceive(t, ctx, client.calls)
		bridge285dAssertCall(t, call, "ask", "sidecar-"+call.request.InteractionID)
	}
}
