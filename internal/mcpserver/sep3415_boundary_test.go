package mcpserver_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/mcpjournal"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/mcpserver"
	"github.com/lonegunmanb/sofa/internal/server"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
)

// countingProcessLister is the registry boundary the capacity sampler polls in production.
type countingProcessLister struct {
	calls atomic.Int64

	mu   sync.Mutex
	resp registry.ListProcessesResp
}

func (l *countingProcessLister) set(resp registry.ListProcessesResp) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.resp = resp
}

func (l *countingProcessLister) ListProcesses(context.Context, *registry.ListProcessesReq) (*registry.ListProcessesResp, error) {
	l.calls.Add(1)
	l.mu.Lock()
	out := l.resp
	l.mu.Unlock()
	return &out, nil
}

// runStateFixture is the run projection the pubsub seam is expected to read.
var runStateFixture = run.GetRunStateResp{
	RunID:     "run_pubsub",
	Namespace: "default",
	Status:    run.RunStatusRunning,
	Nodes: []run.NodeRunSummary{{
		CanonicalAddress: "worker.alpha",
		Status:           "RUNNING",
		CurrentEpoch:     1,
	}},
}

// unhealthyWorkers is a fleet with queued claims and no capacity to serve them.
var unhealthyWorkers = registry.ListProcessesResp{
	Processes: []registry.ProcessRecord{{
		ProcessID:      "proc_1",
		AppID:          "worker",
		MaxConcurrency: 1,
		ActiveSlots:    0,
		Attributes:     map[string]string{"hostname": "worker-1"},
		Status:         registry.StatusDead,
	}},
	PendingQueue: []registry.PendingClaim{{LeaseKey: "a"}, {LeaseKey: "b"}, {LeaseKey: "c"}},
}

// These tests pin the SEP-3415 boundary behaviours the design requires but that a happy-path wire
// test cannot see: cursor error taxonomy, bootstrap against a populated ledger, heartbeat clamping,
// session-scoped cancellation and admission/drain accounting.

const mcpSessionHeader = "Mcp-Session-Id"

// openMCPSession initializes one MCP session and returns its transport session id.
func openMCPSession(t *testing.T, url string) string {
	t.Helper()
	resp := postMCP(t, url, eventsHeaders(nil), mcpInitializeBody())
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	sessionID := resp.Header.Get(mcpSessionHeader)
	require.NotEmpty(t, sessionID, "initialize must return a session id")
	return sessionID
}

// openEventStream POSTs one events/stream request and returns the open SSE response.
func openEventStream(t *testing.T, url, sessionID, requestID string, params map[string]any) *http.Response {
	t.Helper()
	resp, err := postEventStreamRaw(t, url, sessionID, requestID, params)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Contains(t, resp.Header.Get("Content-Type"), "text/event-stream")
	return resp
}

// postEventStreamRaw POSTs an events/stream request and returns the raw response, so a caller can
// assert a non-SSE refusal without the SSE expectations openEventStream enforces.
func postEventStreamRaw(t *testing.T, url, sessionID, requestID string, params map[string]any) (*http.Response, error) {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      requestID,
		"method":  "events/stream",
		"params":  params,
	})
	require.NoError(t, err)
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(string(body)))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Authorization", "Bearer "+mcpTestToken)
	if name, ok := params["name"].(string); ok {
		req.Header.Set("Mcp-Name", name)
	}
	if sessionID != "" {
		req.Header.Set(mcpSessionHeader, sessionID)
	}
	return (&http.Client{Timeout: 0}).Do(req)
}

// nextFrame reads the next JSON SSE data frame, or nil when the deadline passes first.
func nextFrame(t *testing.T, reader *bufio.Reader, deadline time.Time) map[string]any {
	t.Helper()
	for time.Now().Before(deadline) {
		raw := readSSEData(t, reader, deadline)
		if raw == "" {
			return nil
		}
		var msg map[string]any
		if err := json.Unmarshal([]byte(raw), &msg); err != nil {
			continue
		}
		return msg
	}
	return nil
}

// awaitFrame reads frames in order until the named method arrives. Frames read on the way are
// returned as skipped so a caller can assert that earlier substantive frames were not ignored.
func awaitFrame(t *testing.T, reader *bufio.Reader, method string, deadline time.Time) (map[string]any, []map[string]any) {
	t.Helper()
	skipped := make([]map[string]any, 0, 4)
	for time.Now().Before(deadline) {
		msg := nextFrame(t, reader, deadline)
		if msg == nil {
			return nil, skipped
		}
		if msg["method"] == method {
			return msg, skipped
		}
		if strings.Contains(fmt.Sprint(msg["method"]), "StreamEventsResult") || msg["result"] != nil {
			return nil, skipped
		}
		skipped = append(skipped, msg)
	}
	return nil, skipped
}

func frameParams(t *testing.T, frame map[string]any) map[string]any {
	t.Helper()
	params, ok := frame["params"].(map[string]any)
	require.True(t, ok, "frame must carry params: %v", frame)
	return params
}

func subscriptionMeta(t *testing.T, params map[string]any) string {
	t.Helper()
	meta, ok := params["_meta"].(map[string]any)
	require.True(t, ok, "every stream frame must carry _meta: %v", params)
	return fmt.Sprint(meta["io.modelcontextprotocol/subscriptionId"])
}

// readUntilEOF drains the rest of the response body and reports whether the server closed it.
// A drain that never closes is the failure the shutdown contract forbids, so the timeout is as
// important as the payload.
func readUntilEOF(t *testing.T, body io.Reader, deadline time.Time) (string, error) {
	t.Helper()
	type result struct {
		text string
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		raw, err := io.ReadAll(body)
		ch <- result{string(raw), err}
	}()
	select {
	case r := <-ch:
		return r.text, r.err
	case <-time.After(time.Until(deadline)):
		return "", context.DeadlineExceeded
	}
}

// TestSEP3415_PollCursorErrorsAndPopulatedBootstrap covers the poll boundary: a null cursor against
// a populated ledger must still bootstrap at the tail, a malformed cursor is a protocol error, and
// a cursor this journal cannot honour is reported as truncation with a usable replacement.
func TestSEP3415_PollCursorErrorsAndPopulatedBootstrap(t *testing.T) {
	f := newMCPFixture(t, nil)
	url := f.endpoint()
	ing := f.srv.MCPEventIngestor()
	require.NotNil(t, ing)
	ctx := context.Background()
	require.NoError(t, ing.ObserveRun(ctx, mcpserver.RunObservation{RunID: "run_p", Namespace: "default", Status: "RUNNING"}))
	require.NoError(t, ing.ObserveRun(ctx, mcpserver.RunObservation{RunID: "run_p", Namespace: "default", Status: "WAITING_HUMAN"}))
	require.NoError(t, ing.ObserveRun(ctx, mcpserver.RunObservation{RunID: "run_p", Namespace: "default", Status: "RUNNING"}))

	pollBody := func(params string) map[string]any {
		t.Helper()
		return decodeMCPBody(t, postMCP(t, url, eventsHeaders(nil),
			`{"jsonrpc":"2.0","id":11,"method":"events/poll","params":`+params+`}`))
	}

	t.Run("null cursor on a populated ledger bootstraps at the tail", func(t *testing.T) {
		env := pollBody(`{"name":"sofa.control.event","cursor":null}`)
		result, ok := env["result"].(map[string]any)
		require.True(t, ok, "poll must succeed: %v", env)
		assert.Empty(t, result["events"], "a null cursor never replays history")
		cursor := fmt.Sprint(result["cursor"])
		assert.Equal(t, "v1:", cursor[:3])
		assert.Equal(t, 2, strings.Count(cursor, ":"), "cursor is v1:<epoch>:<seq>")
		assert.False(t, result["truncated"].(bool))
		// run_p is mid-flight, so the caller is told to poll on the active cadence.
		assert.EqualValues(t, 5000, result["nextPollMs"])

		// Replaying from sequence 0 of that epoch yields both transitions in order.
		parts := strings.Split(cursor, ":")
		replay := pollBody(`{"name":"sofa.control.event","cursor":"v1:` + parts[1] + `:0"}`)
		replayResult, ok := replay["result"].(map[string]any)
		require.True(t, ok, "replay must succeed: %v", replay)
		events := replayResult["events"].([]any)
		require.Len(t, events, 2)
		assert.Equal(t, "WAITING_HUMAN", events[0].(map[string]any)["data"].(map[string]any)["status"])
		assert.Equal(t, "RUNNING", events[1].(map[string]any)["data"].(map[string]any)["status"])
	})

	t.Run("a malformed cursor is an invalid-params error", func(t *testing.T) {
		env := pollBody(`{"name":"sofa.control.event","cursor":"not-a-cursor"}`)
		errObj, ok := env["error"].(map[string]any)
		require.True(t, ok, "a malformed cursor must not be treated as a bootstrap: %v", env)
		assert.EqualValues(t, -32602, errObj["code"])
	})

	t.Run("an unknown epoch is truncated and hands back a usable cursor", func(t *testing.T) {
		env := pollBody(`{"name":"sofa.control.event","cursor":"v1:deadbeefdeadbeef:0"}`)
		result, ok := env["result"].(map[string]any)
		require.True(t, ok, "a foreign epoch is not a client error: %v", env)
		assert.True(t, result["truncated"].(bool), "a rotated epoch must be reported")
		cursor := fmt.Sprint(result["cursor"])
		assert.NotContains(t, cursor, "deadbeef", "the replacement cursor must belong to this journal")
	})

	t.Run("a cursor past the tail cannot hide future events", func(t *testing.T) {
		// An old high sequence after an epoch rotation must not park the caller above the tail:
		// the returned cursor is the real tail, so the next transition is still delivered.
		env := pollBody(`{"name":"sofa.control.event","cursor":"v1:` + strings.Split(fmt.Sprint(pollBody(`{"name":"sofa.control.event","cursor":null}`)["result"].(map[string]any)["cursor"]), ":")[1] + `:999"}`)
		result, ok := env["result"].(map[string]any)
		require.True(t, ok)
		assert.True(t, result["truncated"].(bool))
		assert.Empty(t, result["events"])
		cursor := fmt.Sprint(result["cursor"])
		parts := strings.Split(cursor, ":")
		assert.Equal(t, "2", parts[2], "the cursor must be the journal tail, not the foreign sequence")

		require.NoError(t, ing.ObserveRun(ctx, mcpserver.RunObservation{RunID: "run_p", Namespace: "default", Status: "SUCCEEDED"}))
		next := pollBody(`{"name":"sofa.control.event","cursor":"` + cursor + `"}`)
		nextResult, ok := next["result"].(map[string]any)
		require.True(t, ok)
		events := nextResult["events"].([]any)
		require.Len(t, events, 1, "the transition appended after the reconvergence must be delivered")
		assert.Equal(t, "SUCCEEDED", events[0].(map[string]any)["data"].(map[string]any)["status"])
	})
}

// TestSEP3415_StreamHeartbeatDefaultsAndClamp pins the heartbeat negotiation: an omitted value
// defaults to 30s and out-of-range values clamp into [5s, 60s], and every frame names its
// subscription.
func TestSEP3415_StreamHeartbeatDefaultsAndClamp(t *testing.T) {
	f := newMCPFixture(t, nil)
	url := f.endpoint()
	sessionID := openMCPSession(t, url)

	cases := []struct {
		name      string
		params    string
		heartbeat int
	}{
		{"omitted defaults to 30s", `{"name":"sofa.control.event","cursor":null}`, 30000},
		{"below the floor clamps to 5s", `{"name":"sofa.control.event","cursor":null,"heartbeatMs":100}`, 5000},
		{"above the ceiling clamps to 60s", `{"name":"sofa.control.event","cursor":null,"heartbeatMs":999999}`, 60000},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			requestID := fmt.Sprintf("%d", 100+i)
			var params map[string]any
			require.NoError(t, json.Unmarshal([]byte(tc.params), &params))
			resp := openEventStream(t, url, sessionID, requestID, params)
			defer func() { _ = resp.Body.Close() }()
			reader := bufio.NewReader(resp.Body)

			active, skipped := awaitFrame(t, reader, "notifications/events/active", time.Now().Add(5*time.Second))
			require.NotNil(t, active, "first frame must be notifications/events/active")
			assert.Empty(t, skipped, "nothing may precede the active frame")
			paramsOut := frameParams(t, active)
			assert.EqualValues(t, tc.heartbeat, paramsOut["heartbeatMs"])
			assert.Equal(t, requestID, subscriptionMeta(t, paramsOut))
			assert.True(t, strings.HasPrefix(fmt.Sprint(paramsOut["cursor"]), "v1:"))
		})
	}

	// Cancelling every stream keeps the drain set empty for the checks below.
	require.Eventually(t, func() bool { return f.srv.MCPHandler().ActiveEventStreams() == 0 },
		5*time.Second, 20*time.Millisecond, "cancelling an ignored stream must release its slot")
}

// TestSEP3415_StreamCancellationIsSessionScoped proves a cancellation is bound to the owning
// session: two clients may reuse JSON-RPC id 7, and cancelling one must leave the other open.
func TestSEP3415_StreamCancellationIsSessionScoped(t *testing.T) {
	f := newMCPFixture(t, nil)
	url := f.endpoint()
	handler := f.srv.MCPHandler()
	ing := f.srv.MCPEventIngestor()
	require.NotNil(t, ing)

	owner := openMCPSession(t, url)
	other := openMCPSession(t, url)
	require.NotEqual(t, owner, other)

	params := map[string]any{"name": "sofa.control.event", "cursor": nil, "heartbeatMs": 5000}
	ownerStream := openEventStream(t, url, owner, "7", params)
	defer func() { _ = ownerStream.Body.Close() }()
	otherStream := openEventStream(t, url, other, "7", params)
	defer func() { _ = otherStream.Body.Close() }()

	ownerReader := bufio.NewReader(ownerStream.Body)
	otherReader := bufio.NewReader(otherStream.Body)
	ownerActive, _ := awaitFrame(t, ownerReader, "notifications/events/active", time.Now().Add(5*time.Second))
	require.NotNil(t, ownerActive)
	otherActive, _ := awaitFrame(t, otherReader, "notifications/events/active", time.Now().Add(5*time.Second))
	require.NotNil(t, otherActive)
	require.Eventually(t, func() bool { return handler.ActiveEventStreams() == 2 }, 5*time.Second, 10*time.Millisecond)

	// The id type is part of the request identity: a numeric cancellation must not match the
	// string ids these streams were opened with.
	numericCancel := `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":7}}`
	resp := postMCP(t, url, eventsHeaders(map[string]string{mcpSessionHeader: owner}), numericCancel)
	require.Equal(t, http.StatusAccepted, resp.StatusCode)
	_ = resp.Body.Close()
	require.Equal(t, 2, handler.ActiveEventStreams(), "the id type is part of the cancellation identity")

	// Cancel id "7" in the owner's session only.
	cancelBody := `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"7"}}`
	resp = postMCP(t, url, eventsHeaders(map[string]string{mcpSessionHeader: owner}), cancelBody)
	require.Equal(t, http.StatusAccepted, resp.StatusCode)
	_ = resp.Body.Close()

	final, err := readUntilEOF(t, ownerStream.Body, time.Now().Add(5*time.Second))
	require.NoError(t, err, "the cancelled stream must reach EOF")
	assert.NotEmpty(t, final, "the drain must write the final frame before EOF")
	assert.Contains(t, final, "StreamEventsResult", "cancellation must still emit the final result")
	assert.Contains(t, final, "client_cancelled", "the final frame must name the real reason")

	// The other session's stream must be untouched: it still delivers a live event.
	require.Eventually(t, func() bool { return handler.ActiveEventStreams() == 1 }, 5*time.Second, 10*time.Millisecond,
		"cancelling one session must not disturb another session's identically numbered stream")
	require.NoError(t, ing.ObserveRun(context.Background(), mcpserver.RunObservation{RunID: "run_scope", Namespace: "default", Status: "RUNNING"}))
	require.NoError(t, ing.ObserveRun(context.Background(), mcpserver.RunObservation{RunID: "run_scope", Namespace: "default", Status: "SUCCEEDED"}))
	live, skipped := awaitFrame(t, otherReader, "notifications/events/event", time.Now().Add(10*time.Second))
	require.NotNil(t, live, "the surviving stream must still receive events (skipped: %v)", skipped)
	assert.Equal(t, "7", subscriptionMeta(t, frameParams(t, live)))

	// A disconnect releases the slot even without an explicit cancellation.
	_ = otherStream.Body.Close()
	require.Eventually(t, func() bool { return handler.ActiveEventStreams() == 0 }, 10*time.Second, 20*time.Millisecond,
		"a disconnected stream must be released")
}

// TestSEP3415_DuplicateStreamAdmissionRejectedAndDrainCoversStream pins exclusivity of the stream
// registry. A retried or concurrent events/stream that reuses a live (session, request id) pair must
// be refused before any SSE body is written, because the alternative — overwriting the registry
// entry — orphans the first stream: it keeps running outside the drain set and never receives its
// final StreamEventsResult.
func TestSEP3415_DuplicateStreamAdmissionRejectedAndDrainCoversStream(t *testing.T) {
	f := newMCPFixture(t, nil)
	url := f.endpoint()
	handler := f.srv.MCPHandler()
	ing := f.srv.MCPEventIngestor()
	require.NotNil(t, ing)

	session := openMCPSession(t, url)
	params := map[string]any{"name": "sofa.control.event", "cursor": nil, "heartbeatMs": 5000}
	first := openEventStream(t, url, session, "dup", params)
	defer func() { _ = first.Body.Close() }()
	reader := bufio.NewReader(first.Body)
	active, _ := awaitFrame(t, reader, "notifications/events/active", time.Now().Add(5*time.Second))
	require.NotNil(t, active)
	require.Eventually(t, func() bool { return handler.ActiveEventStreams() == 1 }, 5*time.Second, 10*time.Millisecond)

	duplicate, err := postEventStreamRaw(t, url, session, "dup", params)
	require.NoError(t, err)
	defer func() { _ = duplicate.Body.Close() }()
	assert.Equal(t, http.StatusOK, duplicate.StatusCode)
	assert.NotContains(t, duplicate.Header.Get("Content-Type"), "text/event-stream",
		"a refused duplicate must not open a second SSE body")
	// Bounded read: a leaked second SSE body would block forever here instead of failing.
	rawRefusal, readErr := readUntilEOF(t, duplicate.Body, time.Now().Add(3*time.Second))
	require.NoError(t, readErr, "a refused duplicate must close its response instead of holding an SSE body open")
	var refusal map[string]any
	require.NoError(t, json.Unmarshal([]byte(rawRefusal), &refusal), "body: %s", rawRefusal)
	assert.Nil(t, refusal["result"], "a duplicate must be refused, not accepted: %v", refusal)
	rpcErr, ok := refusal["error"].(map[string]any)
	require.True(t, ok, "a duplicate must carry a JSON-RPC error: %v", refusal)
	assert.Equal(t, float64(-32600), rpcErr["code"], "a duplicate request id is an invalid request")
	assert.Contains(t, fmt.Sprint(rpcErr["message"]), "dup")

	assert.Equal(t, 1, handler.ActiveEventStreams(),
		"a refused duplicate must not add a registry entry")

	// The already-admitted stream is untouched: it still receives live notifications.
	require.NoError(t, ing.ObserveRun(context.Background(), mcpserver.RunObservation{RunID: "run_dup", Namespace: "default", Status: "RUNNING"}))
	require.NoError(t, ing.ObserveRun(context.Background(), mcpserver.RunObservation{RunID: "run_dup", Namespace: "default", Status: "WAITING_HUMAN"}))
	live, skipped := awaitFrame(t, reader, "notifications/events/event", time.Now().Add(10*time.Second))
	require.NotNil(t, live, "the surviving stream must still receive events (skipped: %v)", skipped)

	// StopPublic must still drain the surviving stream with its final result and EOF.
	start := time.Now()
	require.NoError(t, f.srv.StopPublic(context.Background()))
	assert.Less(t, time.Since(start), 100*time.Millisecond, "StopPublic must drain active SSE streams under 100ms")
	final, err := readUntilEOF(t, first.Body, time.Now().Add(5*time.Second))
	require.NoError(t, err, "the drained stream must reach EOF")
	assert.Contains(t, final, "StreamEventsResult", "shutdown must emit the final result")
	assert.Contains(t, final, "server_shutdown", "the final frame must name the shutdown reason")
	assert.Equal(t, 0, handler.ActiveEventStreams(), "the drain must release every registration")
}

// TestEventIngestor_ProductionPubSubAndSamplerSeams drives the observation path the way production
// does — through the pubsub classification and the registry sampler — and asserts the projection
// never touches an Actor it does not need.
func TestEventIngestor_ProductionPubSubAndSamplerSeams(t *testing.T) {
	lister := &countingProcessLister{}
	lister.set(unhealthyWorkers)
	f := newMCPFixture(t, func(cfg *server.Config) { cfg.Workers = lister })
	ctx := context.Background()
	ing := f.srv.MCPEventIngestor()
	require.NotNil(t, ing)

	f.backend.mu.Lock()
	f.backend.runState = &runStateFixture
	f.backend.decisions = nil
	f.backend.mu.Unlock()

	// Non-board daemon frames are broadcast but never observed.
	for _, raw := range []string{
		`{"kind":"assistant_message_delta","run_id":"run_pubsub"}`,
		`{"kind":"tool_shell_output","run_id":"run_pubsub"}`,
		`{"kind":"interjection","run_id":"run_pubsub"}`,
		`{"not_board":"x"}`,
	} {
		require.NoError(t, f.srv.HandlePubSubEvent(ctx, runner.EventsTopic, []byte(raw)))
	}
	assert.Zero(t, f.backend.runStateReadCount(), "a non-board frame must not read run state")

	// A board frame is classified and observed without the ingestor reading run state. The
	// websocket hub may still refresh its decision projection, so only the delta below is pinned.
	require.NoError(t, f.srv.HandlePubSubEvent(ctx, runner.EventsTopic,
		[]byte(`{"kind":"board_message","run_id":"run_pubsub","node_addr":"worker.alpha","epoch":1,"timeline_seq":7,"entry_id":"entry_1"}`)))
	afterBoard := f.backend.runStateReadCount()

	// A run frame is the only frame the ingestor projects from run state, and it reads exactly once
	// asynchronously (observation is coalesced off the Dapr PubSub delivery goroutine). Queue a
	// sentinel frame behind it on the single observation worker so the target observation has fully
	// drained before the exact read delta is asserted.
	require.NoError(t, f.srv.HandlePubSubEvent(ctx, run.DefaultRunEventsTopic, []byte(`{"run_id":"run_pubsub"}`)))
	const barrierRunID = "run_pubsub_observer_barrier"
	require.NoError(t, f.srv.HandlePubSubEvent(ctx, run.DefaultRunEventsTopic, []byte(`{"run_id":"`+barrierRunID+`"}`)))
	require.Eventually(t, func() bool {
		return f.backend.runStateReadCount() == afterBoard+2
	}, 5*time.Second, 10*time.Millisecond,
		"one target read plus one barrier read must be visible after the target observation drains")
	assert.Equal(t, afterBoard+2, f.backend.runStateReadCount(),
		"one run frame is one state read")

	// The registry sampler is the production capacity seam wired by Server.New: it must surface
	// the global queue depth even when no worker is healthy.
	require.Eventually(t, func() bool { return lister.calls.Load() >= 1 }, 5*time.Second, 10*time.Millisecond,
		"the server must sample the worker registry")

	boot, err := ing.Poll(ctx, mcpserver.PollRequest{Name: mcpserver.EventClusterCapacity})
	require.NoError(t, err)
	parts, err := mcpjournal.DecodeCursor(boot.Cursor)
	require.NoError(t, err)
	fromStart := mcpjournal.EncodeCursor(parts.Epoch, 0)
	page, err := ing.Poll(ctx, mcpserver.PollRequest{Name: mcpserver.EventClusterCapacity, Cursor: &fromStart, MaxEvents: 100})
	require.NoError(t, err)
	kinds := make(map[string]map[string]any, len(page.Events))
	for _, ev := range page.Events {
		data := eventData(t, ev)
		kinds[fmt.Sprint(data["alert_kind"])] = data
	}
	require.Contains(t, kinds, "queue_blocked", "an offline fleet with queued claims must still alert")
	assert.Equal(t, "global", kinds["queue_blocked"]["process_id"])
	assert.EqualValues(t, 3, kinds["queue_blocked"]["pending_queue_depth"])
}

// TestSEP3415_PollRetentionAndStreamGap covers the two boundaries a happy-path poll cannot reach:
// a cursor that has fallen out of the 72h retention window, and a stream whose cursor falls out of
// the bounded ring, which must be re-signalled with a fresh notifications/events/active frame
// instead of silently skipping the records it lost.
func TestSEP3415_PollRetentionAndStreamGap(t *testing.T) {
	journal := mcpjournal.NewMemoryJournal()
	f := newMCPFixture(t, func(cfg *server.Config) { cfg.MCPJournal = journal })
	url := f.endpoint()
	ctx := context.Background()
	ing := f.srv.MCPEventIngestor()
	require.NotNil(t, ing)

	poll := func(cursor string) map[string]any {
		t.Helper()
		payload := `{"name":"sofa.control.event","cursor":null}`
		if cursor != "" {
			payload = `{"name":"sofa.control.event","cursor":"` + cursor + `"}`
		}
		env := decodeMCPBody(t, postMCP(t, url, eventsHeaders(nil),
			`{"jsonrpc":"2.0","id":31,"method":"events/poll","params":`+payload+`}`))
		result, ok := env["result"].(map[string]any)
		require.True(t, ok, "poll must succeed: %v", env)
		return result
	}

	require.NoError(t, ing.ObserveRun(ctx, mcpserver.RunObservation{RunID: "run_retain", Namespace: "default", Status: "RUNNING"}))
	require.NoError(t, ing.ObserveRun(ctx, mcpserver.RunObservation{RunID: "run_retain", Namespace: "default", Status: "SUCCEEDED"}))
	require.NoError(t, ing.ObserveRun(ctx, mcpserver.RunObservation{RunID: "run_retain", Namespace: "default", Status: "WAITING_HUMAN"}))

	boot := poll("")
	parts, err := mcpjournal.DecodeCursor(fmt.Sprint(boot["cursor"]))
	require.NoError(t, err)

	// A cursor behind retained records must replay them, in order.
	start := poll(mcpjournal.EncodeCursor(parts.Epoch, 0))
	retained, ok := start["events"].([]any)
	require.True(t, ok)
	require.Len(t, retained, 2, "both retained transitions must be replayed")
	statuses := make([]string, 0, 2)
	for _, raw := range retained {
		statuses = append(statuses, fmt.Sprint(raw.(map[string]any)["data"].(map[string]any)["status"]))
	}
	assert.Equal(t, []string{"SUCCEEDED", "WAITING_HUMAN"}, statuses, "replay must preserve order")
	atTail := fmt.Sprint(start["cursor"])

	// A producer timestamp older than MaxJournalAge is never delivered, even when it is appended
	// after fresher records.
	_, err = journal.Append(ctx, &mcpjournal.AppendReq{Entries: []mcpjournal.AppendEntry{{
		EventID:   "evt_stale_retention",
		Name:      mcpserver.EventRunStateChanged,
		Namespace: "default",
		RunID:     "run_retain",
		Timestamp: time.Now().Add(-mcpjournal.MaxJournalAge - time.Hour),
	}}})
	require.NoError(t, err)

	expired := poll(atTail)
	require.True(t, expired["truncated"].(bool), "skipping an expired record is a truncation, not silence")
	expiredEvents, _ := expired["events"].([]any)
	assert.Empty(t, expiredEvents, "an expired record must never be replayed")
	for _, raw := range expiredEvents {
		assert.NotEqual(t, "evt_stale_retention", fmt.Sprint(raw.(map[string]any)["eventId"]))
	}

	// The cursor handed back must be able to see what happens next.
	require.NoError(t, ing.ObserveRun(ctx, mcpserver.RunObservation{RunID: "run_retain", Namespace: "default", Status: "RUNNING"}))
	after := poll(fmt.Sprint(expired["cursor"]))
	fresh, _ := after["events"].([]any)
	require.Len(t, fresh, 1, "the post-truncation cursor must observe new events")
	assert.Equal(t, "RUNNING", fresh[0].(map[string]any)["data"].(map[string]any)["status"])

	// Mid-stream ring gap: the stream's cursor falls out of the retained window, so the stream must
	// re-signal with a truncated active frame rather than silently jump forward.
	sessionID := openMCPSession(t, url)
	stream := openEventStream(t, url, sessionID, "gap", map[string]any{
		"name": "sofa.control.event", "cursor": nil, "heartbeatMs": 5000,
	})
	defer func() { _ = stream.Body.Close() }()
	reader := bufio.NewReader(stream.Body)
	first, _ := awaitFrame(t, reader, "notifications/events/active", time.Now().Add(5*time.Second))
	require.NotNil(t, first)
	assert.False(t, frameParams(t, first)["truncated"].(bool))

	overflow := make([]mcpjournal.AppendEntry, 0, mcpjournal.MaxJournalEntries+64)
	for i := 0; i < mcpjournal.MaxJournalEntries+64; i++ {
		overflow = append(overflow, mcpjournal.AppendEntry{
			EventID:   fmt.Sprintf("evt_overflow_%04d", i),
			Name:      mcpserver.EventControlAggregate,
			Namespace: "default",
			RunID:     "run_overflow",
		})
	}
	_, err = journal.Append(ctx, &mcpjournal.AppendReq{Entries: overflow})
	require.NoError(t, err)

	reactivated, skipped := awaitFrame(t, reader, "notifications/events/active", time.Now().Add(10*time.Second))
	require.NotNil(t, reactivated, "a lost cursor must be re-signalled with a new active frame")
	assert.True(t, frameParams(t, reactivated)["truncated"].(bool),
		"the re-signal must report the gap, skipped frames: %v", skipped)
	assert.Equal(t, "gap", subscriptionMeta(t, frameParams(t, reactivated)))

	live, _ := awaitFrame(t, reader, "notifications/events/event", time.Now().Add(10*time.Second))
	require.NotNil(t, live, "the re-signalled stream must keep delivering events")
	liveParams := frameParams(t, live)
	cursor := fmt.Sprint(liveParams["cursor"])
	resumed, err := mcpjournal.DecodeCursor(cursor)
	require.NoError(t, err)
	opened, err := mcpjournal.DecodeCursor(fmt.Sprint(frameParams(t, first)["cursor"]))
	require.NoError(t, err)
	assert.Greater(t, resumed.Seq, opened.Seq, "the resumed cursor must advance past the lost window")
	assert.True(t, strings.HasPrefix(fmt.Sprint(liveParams["eventId"]), "evt_overflow_"),
		"the resumed stream must deliver retained ring records, never a replayed stale one")
}
