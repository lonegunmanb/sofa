package client_test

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
	"time"

	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/client"
)

const (
	clientInteractDelta    = `{"interaction_id":"i1","event_type":"delta","payload":{"n":1}}`
	clientInteractTerminal = `{"interaction_id":"i1","event_type":"failed","terminal":true,"payload":{"partial":true},"error_code":"INTERNAL","error_message":"incomplete"}`
	clientInteractReply    = `{"interaction_id":"i1","events":[` + clientInteractDelta + `],"terminal":` + clientInteractTerminal + `}`
	clientInteractFrame    = "event: interact\ndata: " + clientInteractDelta + "\n\n"
)

type clientInteractMode struct {
	method, verb, accept, responseType, response string
}

var (
	clientInteractSync   = clientInteractMode{"InteractTask", "get", "", "application/json", clientInteractReply}
	clientInteractStream = clientInteractMode{"InteractTaskStream", "ask", "text/event-stream", "text/event-stream", clientInteractFrame}
)

func (m clientInteractMode) request() string {
	return `{"generation":7,"interaction_id":"i1","channel":"work","method":"` + m.verb + `","payload":{"q":"status"}}`
}

func TestClientInteractAdversarial(t *testing.T) {
	// Probe 1: both SDK methods must preserve the client configuration used by sibling operations.
	// Probe 2: SSE tests cover the bounded data value separately from framing and the aggregate event bound.
	// Probe 3: the independent HTTP transport captures serialized requests and caller deadlines.
	// Probe 4: cancellation while the transport is blocked and early stream stop cover cleanup.
	// Probe 5: both SDK methods cross the HTTP seam for success and structured non-200 responses.
	for _, mode := range []clientInteractMode{clientInteractSync, clientInteractStream} {
		t.Run(mode.method, func(t *testing.T) {
			t.Run("wire and caller deadline", func(t *testing.T) { testClientInteractWire(t, mode) })
			t.Run("API error", func(t *testing.T) { testClientInteractAPIError(t, mode) })
			t.Run("in-flight cancellation", func(t *testing.T) { testClientInteractCancel(t, mode) })
		})
	}
	t.Run("SSE comments multiline and EOF", testClientInteractSSEParser)
	t.Run("SSE standard lines", testClientInteractSSEStandardLines)
	t.Run("SSE scanner limit", testClientInteractSSELimit)
	t.Run("SSE aggregate limit", testClientInteractSSEAggregateLimit)
	t.Run("SSE early stop and body close", testClientInteractSSEEarlyStop)
}

func TestClientInteractSSEHTTPStatus(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		wantError  bool
		wantStatus int
	}{
		{name: "no content is not SSE success", status: http.StatusNoContent, wantError: true, wantStatus: http.StatusNoContent},
		{name: "empty 200 SSE is success", status: http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.status == http.StatusOK {
					w.Header().Set("Content-Type", "text/event-stream")
				}
				w.WriteHeader(tc.status)
			}))
			defer srv.Close()
			calls := 0
			err := client.New(srv.URL, "").InteractTaskStream(
				context.Background(), "t1", &client.InteractTaskRequest{Method: "ask"},
				func(client.InteractEvent) error { calls++; return nil },
			)
			require.Zero(t, calls)
			if !tc.wantError {
				require.NoError(t, err)
				return
			}
			var apiErr *client.APIError
			require.ErrorAs(t, err, &apiErr)
			require.Equal(t, tc.wantStatus, apiErr.StatusCode)
		})
	}
}

func testClientInteractWire(t *testing.T, mode clientInteractMode) {
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(time.Minute))
	defer cancel()
	callerDeadline, _ := ctx.Deadline()
	var got clientInteractRequest
	calls := 0
	transport := &clientInteractRT{roundTrip: func(r *http.Request) (*http.Response, error) {
		calls++
		var err error
		got, err = captureClientInteractRequest(r)
		if err != nil {
			return nil, err
		}
		return clientInteractHTTPReply(200, mode.responseType, io.NopCloser(strings.NewReader(mode.response))), nil
	}}
	c := client.New("http://nib.example", "tok")
	original := &http.Client{Timeout: 5 * time.Second, Transport: transport}
	c.HTTPClient = original
	var events []reflect.Value
	call := prepareClientInteract(t, c, mode, func(ev reflect.Value) error { events = append(events, ev); return nil })
	resp, err := call(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, calls)
	require.Equal(t, http.MethodPost, got.method)
	require.Equal(t, "/api/v1/tasks/t1/interact", got.path)
	require.Equal(t, "Bearer tok", got.authorization)
	require.Equal(t, "application/json", got.contentType)
	if mode.accept != "" {
		require.Equal(t, mode.accept, got.accept)
	} else {
		require.NotContains(t, got.accept, "text/event-stream", "sync requests must not negotiate SSE")
	}
	require.JSONEq(t, mode.request(), got.body)
	require.True(t, got.hasDeadline)
	require.Equal(t, callerDeadline, got.deadline)
	requireClientInteractConfig(t, c, original, transport)
	if mode.accept != "" {
		require.Len(t, events, 1)
		requireClientInteractJSON(t, clientInteractDelta, events[0])
		return
	}
	require.Empty(t, events)
	requireClientInteractJSON(t, clientInteractReply, resp)
}

func testClientInteractAPIError(t *testing.T, mode clientInteractMode) {
	const rejected = `{"code":"TASK_NOT_RUNNING","message":"not running"}`
	require.True(t, json.Valid([]byte(rejected)))
	requests := 0
	c := client.New("http://nib.example", "tok")
	c.HTTPClient = &http.Client{Transport: &clientInteractRT{roundTrip: func(r *http.Request) (*http.Response, error) {
		requests++
		if _, err := captureClientInteractRequest(r); err != nil {
			return nil, err
		}
		return clientInteractHTTPReply(http.StatusConflict, "application/json", io.NopCloser(strings.NewReader(rejected))), nil
	}}}
	callbacks := 0
	call := prepareClientInteract(t, c, mode, func(reflect.Value) error { callbacks++; return nil })
	_, err := call(context.Background())
	var apiErr *client.APIError
	require.ErrorAs(t, err, &apiErr)
	require.Equal(t, &client.APIError{StatusCode: http.StatusConflict, Code: "TASK_NOT_RUNNING", Message: "not running"}, apiErr)
	require.Equal(t, 1, requests)
	require.Zero(t, callbacks)
}

func testClientInteractCancel(t *testing.T, mode clientInteractMode) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	guard, release := context.WithTimeout(context.Background(), 10*time.Second)
	defer release()
	started := make(chan struct{}, 1)
	transport := &clientInteractRT{roundTrip: func(r *http.Request) (*http.Response, error) {
		if _, err := captureClientInteractRequest(r); err != nil {
			return nil, err
		}
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-r.Context().Done():
			return nil, r.Context().Err()
		case <-guard.Done():
			return nil, errors.New("transport did not observe caller cancellation")
		}
	}}
	c := client.New("http://nib.example", "tok")
	original := &http.Client{Timeout: 5 * time.Second, Transport: transport}
	c.HTTPClient = original
	call := prepareClientInteract(t, c, mode, nil)
	done := make(chan error, 1)
	go func() { _, err := call(ctx); done <- err }()
	select {
	case <-started:
		cancel()
	case err := <-done:
		t.Fatalf("interaction completed before transport was ready: %v", err)
	case <-guard.Done():
		t.Fatal("interaction did not reach the configured transport")
	}
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-guard.Done():
		t.Fatal("interaction did not finish after caller cancellation")
	}
	requireClientInteractConfig(t, c, original, transport)
}

func testClientInteractSSEParser(t *testing.T) {
	const wire = ": keepalive\n\n" +
		"event: interact\ndata: {\"interaction_id\":\"i1\",\n" +
		"data: \"event_type\":\"delta\",\"payload\":{\"n\":1}}\n\n" +
		"event: interact\ndata: " + clientInteractTerminal // No trailing newline or blank separator.
	c := clientWithSSEBody(io.NopCloser(strings.NewReader(wire)))
	var events []reflect.Value
	call := prepareClientInteract(t, c, clientInteractStream, func(ev reflect.Value) error { events = append(events, ev); return nil })
	_, err := call(context.Background())
	require.NoError(t, err)
	require.Len(t, events, 2)
	requireClientInteractJSON(t, clientInteractDelta, events[0])
	requireClientInteractJSON(t, clientInteractTerminal, events[1])
}

func testClientInteractSSELimit(t *testing.T) {
	const limit = 4 << 20
	const head = `{"interaction_id":"i1","event_type":"delta","payload":"`
	const suffix = `"}`
	for _, tc := range []struct {
		name      string
		dataSize  int // length of the SSE data field value, excluding "data: " and delimiter
		wantError bool
	}{
		{"max worker NDJSON payload", limit - 1, false},
		{"full 4 MiB payload", limit, false},
		{"over 4 MiB payload", limit + 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := strings.Repeat("x", tc.dataSize-len(head)-len(suffix))
			dataValue := head + payload + suffix
			require.Len(t, dataValue, tc.dataSize)
			require.True(t, json.Valid([]byte(dataValue)))
			wire := "event: interact\ndata: " + dataValue + "\n\n"
			c := clientWithSSEBody(io.NopCloser(strings.NewReader(wire)))
			var seen []reflect.Value
			call := prepareClientInteract(t, c, clientInteractStream, func(ev reflect.Value) error { seen = append(seen, ev); return nil })
			_, err := call(context.Background())
			if tc.wantError {
				require.ErrorIs(t, err, bufio.ErrTooLong)
				require.Empty(t, seen)
				return
			}
			require.NoError(t, err)
			require.Len(t, seen, 1)
			data, err := json.Marshal(seen[0].Interface())
			require.NoError(t, err)
			var event struct {
				InteractionID string `json:"interaction_id"`
				EventType     string `json:"event_type"`
				Payload       string `json:"payload"`
			}
			require.NoError(t, json.Unmarshal(data, &event))
			require.True(t, payload == event.Payload, "want %d exact payload bytes, got %d", len(payload), len(event.Payload))
			require.Equal(t, "i1", event.InteractionID)
			require.Equal(t, "delta", event.EventType)
		})
	}
}

func testClientInteractSSEStandardLines(t *testing.T) {
	for _, tc := range []struct {
		name string
		wire string
	}{
		{
			name: "bare CR line endings",
			wire: strings.Join([]string{"event: interact", "data: " + clientInteractTerminal, "", ""}, "\r"),
		},
		{
			name: "CRLF line endings",
			wire: strings.Join([]string{"event: interact", "data: " + clientInteractTerminal, "", ""}, "\r\n"),
		},
		{
			name: "leading BOM before first data field",
			wire: "\uFEFFdata: " + clientInteractTerminal + "\n\n",
		},
		{
			name: "leading BOM before comment",
			wire: "\uFEFF: keepalive\n\ndata: " + clientInteractTerminal + "\n\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := clientWithSSEBody(io.NopCloser(strings.NewReader(tc.wire)))
			var events []client.InteractEvent
			err := c.InteractTaskStream(
				context.Background(), "t1", &client.InteractTaskRequest{Method: "ask"},
				func(ev client.InteractEvent) error { events = append(events, ev); return nil },
			)
			require.NoError(t, err)
			require.Len(t, events, 1)
			require.True(t, events[0].Terminal)
			require.Equal(t, "failed", events[0].EventType)
		})
	}
}

func testClientInteractSSEAggregateLimit(t *testing.T) {
	const limit = 4 << 20
	line := "data: " + strings.Repeat("x", (limit/2)+1) + "\n"
	c := clientWithSSEBody(io.NopCloser(strings.NewReader(line + line + "\n")))
	var seen []reflect.Value
	call := prepareClientInteract(t, c, clientInteractStream, func(ev reflect.Value) error { seen = append(seen, ev); return nil })
	_, err := call(context.Background())
	require.ErrorIs(t, err, bufio.ErrTooLong)
	require.Empty(t, seen)
}

func testClientInteractSSEEarlyStop(t *testing.T) {
	body := &clientInteractOpenBody{frame: strings.NewReader(clientInteractFrame)}
	c := clientWithSSEBody(body)
	stop := errors.New("stop after first delta")
	var events []reflect.Value
	call := prepareClientInteract(t, c, clientInteractStream, func(ev reflect.Value) error {
		require.False(t, body.closed)
		require.Zero(t, body.readsPastFrame)
		events = append(events, ev)
		return stop
	})
	_, err := call(context.Background())
	require.ErrorIs(t, err, stop)
	require.Len(t, events, 1)
	requireClientInteractJSON(t, clientInteractDelta, events[0])
	require.Zero(t, body.readsPastFrame)
	require.True(t, body.closed)
}

type clientInteractOpenBody struct {
	frame          *strings.Reader
	readsPastFrame int
	closed         bool
}

func (b *clientInteractOpenBody) Read(p []byte) (int, error) {
	if b.frame.Len() == 0 {
		b.readsPastFrame++
		return 0, errors.New("read past the only frame available on the open stream")
	}
	return b.frame.Read(p)
}

func (b *clientInteractOpenBody) Close() error {
	b.closed = true
	return nil
}

type clientInteractRT struct {
	roundTrip func(*http.Request) (*http.Response, error)
}

func (rt *clientInteractRT) RoundTrip(r *http.Request) (*http.Response, error) {
	return rt.roundTrip(r)
}

type clientInteractRequest struct {
	method, path, authorization, accept, contentType, body string
	deadline                                               time.Time
	hasDeadline                                            bool
}

func captureClientInteractRequest(r *http.Request) (clientInteractRequest, error) {
	got := clientInteractRequest{
		method: r.Method, path: r.URL.EscapedPath(), authorization: r.Header.Get("Authorization"),
		accept: r.Header.Get("Accept"), contentType: r.Header.Get("Content-Type"),
	}
	got.deadline, got.hasDeadline = r.Context().Deadline()
	if r.Body == nil {
		return got, errors.New("interact request had no body")
	}
	defer func() { _ = r.Body.Close() }()
	data, err := io.ReadAll(r.Body)
	got.body = string(data)
	return got, err
}

func clientInteractHTTPReply(status int, contentType string, body io.ReadCloser) *http.Response {
	return &http.Response{
		StatusCode: status, Status: fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Header: http.Header{"Content-Type": {contentType}}, Body: body,
	}
}

func clientWithSSEBody(body io.ReadCloser) *client.Client {
	c := client.New("http://nib.example", "tok")
	c.HTTPClient = &http.Client{Transport: &clientInteractRT{roundTrip: func(r *http.Request) (*http.Response, error) {
		if _, err := captureClientInteractRequest(r); err != nil {
			return nil, err
		}
		return clientInteractHTTPReply(http.StatusOK, "text/event-stream", body), nil
	}}}
	return c
}

func requireClientInteractConfig(t *testing.T, c *client.Client, original *http.Client, transport *clientInteractRT) {
	t.Helper()
	require.Same(t, original, c.HTTPClient)
	require.Same(t, transport, original.Transport)
	require.Equal(t, 5*time.Second, original.Timeout)
}

func requireClientInteractJSON(t *testing.T, want string, value reflect.Value) {
	t.Helper()
	require.True(t, value.IsValid())
	data, err := json.Marshal(value.Interface())
	require.NoError(t, err)
	require.JSONEq(t, want, string(data))
}

// Reflection is confined to the pre-implementation bridge. An added method
// with an incompatible signature fails rather than producing a pending skip.
func prepareClientInteract(t *testing.T, c *client.Client, mode clientInteractMode, callback func(reflect.Value) error) func(context.Context) (reflect.Value, error) {
	t.Helper()
	require.True(t, json.Valid([]byte(mode.request())))
	method := reflect.ValueOf(c).MethodByName(mode.method)
	stream := mode.accept == "text/event-stream"
	require.True(t, method.IsValid(), "Client.%s must be implemented", mode.method)
	typ := method.Type()
	wantIn, wantOut := 3, 2
	if stream {
		wantIn, wantOut = 4, 1
	}
	require.Equal(t, wantIn, typ.NumIn(), mode.method)
	require.Equal(t, wantOut, typ.NumOut(), mode.method)
	require.Equal(t, reflect.TypeFor[context.Context](), typ.In(0))
	require.Equal(t, reflect.TypeFor[string](), typ.In(1))
	require.Equal(t, reflect.TypeFor[error](), typ.Out(wantOut-1))
	requestType := requireClientInteractDTO(t, typ.In(2), "InteractTaskRequest")
	req := reflect.New(requestType)
	require.NoError(t, json.Unmarshal([]byte(mode.request()), req.Interface()))
	if typ.In(2).Kind() != reflect.Pointer {
		req = req.Elem()
	}
	args := []reflect.Value{reflect.ValueOf("t1"), req}
	if stream {
		args = append(args, clientInteractCallback(t, typ.In(3), callback))
	} else {
		requireClientInteractDTO(t, typ.Out(0), "InteractTaskResponse")
	}
	return func(ctx context.Context) (reflect.Value, error) {
		out := method.Call(append([]reflect.Value{reflect.ValueOf(ctx)}, args...))
		var err error
		if !out[wantOut-1].IsNil() {
			err, _ = out[wantOut-1].Interface().(error)
		}
		if stream {
			return reflect.Value{}, err
		}
		return out[0], err
	}
}

func clientInteractCallback(t *testing.T, typ reflect.Type, callback func(reflect.Value) error) reflect.Value {
	t.Helper()
	require.Equal(t, reflect.Func, typ.Kind())
	require.Equal(t, 1, typ.NumIn())
	require.Equal(t, 1, typ.NumOut())
	require.Equal(t, reflect.TypeFor[error](), typ.Out(0))
	requireClientInteractDTO(t, typ.In(0), "InteractEvent")
	return reflect.MakeFunc(typ, func(args []reflect.Value) []reflect.Value {
		var err error
		if callback != nil {
			err = callback(args[0])
		}
		return []reflect.Value{reflect.ValueOf(&err).Elem()}
	})
}

func requireClientInteractDTO(t *testing.T, typ reflect.Type, name string) reflect.Type {
	t.Helper()
	if typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	require.Equal(t, reflect.Struct, typ.Kind())
	require.Equal(t, reflect.TypeFor[client.Client]().PkgPath(), typ.PkgPath())
	require.Equal(t, name, typ.Name())
	return typ
}
