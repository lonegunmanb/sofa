package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/cli"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeEvent is one journal entry the fake serves to events/poll and events/stream.
type fakeEvent struct {
	id     string
	name   string
	cursor string
	data   map[string]any
}

// fakeCall is one observed request. Order matters: it is what proves Subscribe-Before-Snapshot and
// that an active frame alone never triggers a reconciliation read.
type fakeCall struct {
	Kind    string // poll | stream | snapshot
	Method  string
	ID      string
	Params  map[string]any
	Headers http.Header
	Query   url.Values
	RunID   string
}

// stage8Fake is a minimal server double exposing the SEP-3415 event methods over /mcp plus the
// no-cache run snapshot endpoint.
type stage8Fake struct {
	t      *testing.T
	server *httptest.Server

	handlers struct {
		sync.Mutex
		poll   func(params map[string]any) map[string]any
		stream func(w http.ResponseWriter, r *http.Request, params map[string]any)
		// refusal answers events/stream with an HTTP 200 JSON-RPC error instead of an SSE body,
		// which is how the frozen handler refuses a stream admission or a malformed cursor.
		refusal func(w http.ResponseWriter, id json.RawMessage)
		snap    func(r *http.Request, runID string) (int, any)
	}

	mu       sync.Mutex
	calls    []fakeCall
	journal  []fakeEvent
	snapshot int
}

func newStage8Fake(t *testing.T) *stage8Fake {
	t.Helper()
	f := &stage8Fake{t: t}
	f.server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.server.Close)
	return f
}

func (f *stage8Fake) addr() string { return f.server.URL }

func (f *stage8Fake) onPoll(fn func(map[string]any) map[string]any) {
	f.handlers.Lock()
	defer f.handlers.Unlock()
	f.handlers.poll = fn
}

func (f *stage8Fake) onStream(fn func(http.ResponseWriter, *http.Request, map[string]any)) {
	f.handlers.Lock()
	defer f.handlers.Unlock()
	f.handlers.stream = fn
}

func (f *stage8Fake) onStreamRefusal(fn func(http.ResponseWriter, json.RawMessage)) {
	f.handlers.Lock()
	defer f.handlers.Unlock()
	f.handlers.refusal = fn
}

func (f *stage8Fake) onSnapshot(fn func(*http.Request, string) (int, any)) {
	f.handlers.Lock()
	defer f.handlers.Unlock()
	f.handlers.snap = fn
}

func (f *stage8Fake) setJournal(events ...fakeEvent) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.journal = append([]fakeEvent(nil), events...)
}

// journalPoll serves events/poll with the frozen journal semantics: a nil cursor anchors the tail
// without replaying, a cursor returns the entries after it, and the page cursor belongs to the last
// returned entry.
func (f *stage8Fake) journalPoll() {
	f.onPoll(func(params map[string]any) map[string]any {
		f.mu.Lock()
		events := append([]fakeEvent(nil), f.journal...)
		f.mu.Unlock()

		cursor, _ := params["cursor"].(string)
		pageSize := 3
		if value, ok := params["maxEvents"].(float64); ok && int(value) > 0 {
			pageSize = int(value)
		}
		tail := "v1:ep:0"
		if len(events) > 0 {
			tail = events[len(events)-1].cursor
		}
		if strings.TrimSpace(cursor) == "" {
			return map[string]any{"resultType": "complete", "events": []any{}, "cursor": tail}
		}
		page := make([]fakeEvent, 0, pageSize)
		hasMore := false
		for _, event := range events {
			if cursorSeq(event.cursor) <= cursorSeq(cursor) {
				continue
			}
			if len(page) >= pageSize {
				hasMore = true
				break
			}
			page = append(page, event)
		}
		next := cursor
		if len(page) > 0 {
			next = page[len(page)-1].cursor
		}
		payload := make([]any, 0, len(page))
		for _, event := range page {
			payload = append(payload, map[string]any{
				"eventId":   event.id,
				"name":      event.name,
				"timestamp": time.Now().UTC().Format(time.RFC3339Nano),
				"data":      event.data,
			})
		}
		return map[string]any{
			"resultType": "complete",
			"events":     payload,
			"cursor":     next,
			"hasMore":    hasMore,
		}
	})
}

func cursorSeq(cursor string) int {
	parts := strings.Split(cursor, ":")
	if len(parts) != 3 {
		return 0
	}
	seq, err := strconv.Atoi(parts[2])
	if err != nil {
		return 0
	}
	return seq
}

func (f *stage8Fake) record(call fakeCall) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call)
}

func (f *stage8Fake) observed() []fakeCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeCall(nil), f.calls...)
}

func (f *stage8Fake) callsOf(kind string) []fakeCall {
	var out []fakeCall
	for _, call := range f.observed() {
		if call.Kind == kind {
			out = append(out, call)
		}
	}
	return out
}

func (f *stage8Fake) kinds() []string {
	var out []string
	for _, call := range f.observed() {
		out = append(out, call.Kind)
	}
	return out
}

func (f *stage8Fake) snapshotCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.snapshot
}

func (f *stage8Fake) serve(w http.ResponseWriter, r *http.Request) {
	switch {
	case strings.HasPrefix(r.URL.Path, "/api/v1/runs/"):
		f.serveSnapshot(w, r)
	case r.URL.Path == "/mcp":
		f.serveMCP(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (f *stage8Fake) serveSnapshot(w http.ResponseWriter, r *http.Request) {
	runID := strings.TrimPrefix(r.URL.Path, "/api/v1/runs/")
	f.mu.Lock()
	f.snapshot++
	f.mu.Unlock()
	f.record(fakeCall{
		Kind:    "snapshot",
		Headers: r.Header.Clone(),
		Query:   r.URL.Query(),
		RunID:   runID,
	})
	f.handlers.Lock()
	fn := f.handlers.snap
	f.handlers.Unlock()
	if fn == nil {
		http.Error(w, "no snapshot handler", http.StatusNotFound)
		return
	}
	status, body := fn(r, runID)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func (f *stage8Fake) serveMCP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Method  string          `json:"method"`
		Params  map[string]any  `json:"params"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	f.record(fakeCall{
		Kind:    req.Method,
		Method:  req.Method,
		ID:      string(req.ID),
		Params:  req.Params,
		Headers: r.Header.Clone(),
		Query:   r.URL.Query(),
	})

	switch req.Method {
	case "events/poll":
		f.handlers.Lock()
		fn := f.handlers.poll
		f.handlers.Unlock()
		result := map[string]any{"resultType": "complete", "events": []any{}, "cursor": "v1:ep:0"}
		if fn != nil {
			result = fn(req.Params)
		}
		writeFakeRPC(w, req.ID, result)
	case "events/stream":
		f.handlers.Lock()
		fn := f.handlers.stream
		refusal := f.handlers.refusal
		f.handlers.Unlock()
		if refusal != nil {
			refusal(w, req.ID)
			return
		}
		if fn == nil {
			// An unavailable stream endpoint must drive the client onto events/poll.
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      json.RawMessage(req.ID),
				"error":   map[string]any{"code": -32000, "message": "streaming unavailable"},
			})
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		fn(w, r, req.Params)
	default:
		http.Error(w, "method not found", http.StatusNotFound)
	}
}

func writeFakeRPC(w http.ResponseWriter, id json.RawMessage, result any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"jsonrpc": "2.0",
		"id":      json.RawMessage(id),
		"result":  result,
	})
}

// writeFakeRPCRefusal mirrors the frozen handler: a refused events/stream is an HTTP 200 JSON-RPC
// error document, never an event-stream body.
func writeFakeRPCRefusal(w http.ResponseWriter, id json.RawMessage, code int, message string) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"jsonrpc": "2.0",
		"id":      json.RawMessage(id),
		"error":   map[string]any{"code": code, "message": message},
	})
}

func writeSSE(w http.ResponseWriter, payload map[string]any) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return
	}
	_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", raw)
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
}

func sseEventFrame(w http.ResponseWriter, eventID, name, cursor string, data map[string]any) {
	writeSSE(w, map[string]any{
		"jsonrpc": "2.0",
		"method":  "notifications/events/event",
		"params": map[string]any{
			"eventId":   eventID,
			"name":      name,
			"timestamp": time.Now().UTC().Format(time.RFC3339Nano),
			"cursor":    cursor,
			"data":      data,
		},
	})
}

func sseActiveFrame(w http.ResponseWriter, cursor string, truncated bool) {
	writeSSE(w, map[string]any{
		"jsonrpc": "2.0",
		"method":  "notifications/events/active",
		"params": map[string]any{
			"cursor":      cursor,
			"truncated":   truncated,
			"heartbeatMs": 30000,
		},
	})
}

func sseHeartbeatFrame(w http.ResponseWriter, cursor string) {
	writeSSE(w, map[string]any{
		"jsonrpc": "2.0",
		"method":  "notifications/events/heartbeat",
		"params":  map[string]any{"cursor": cursor},
	})
}

// hijackAndClose drops the connection without finishing the chunked body, which is what an abrupt
// network failure looks like to the client (scanner.Err() rather than a clean EOF).
func hijackAndClose(t *testing.T, w http.ResponseWriter) {
	t.Helper()
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		t.Errorf("test server must support hijacking")
		return
	}
	conn, buf, err := hijacker.Hijack()
	if err != nil {
		t.Errorf("hijack: %v", err)
		return
	}
	if err := buf.Flush(); err != nil {
		t.Errorf("flush: %v", err)
	}
	_ = conn.Close()
}

// blockUntilDisconnect keeps a stream handler open until the client goes away, so the test server
// shutdown never waits on a leftover handler.
func blockUntilDisconnect(r *http.Request) {
	<-r.Context().Done()
}

func runWithFake(t *testing.T, fake *stage8Fake, stdin string, args ...string) (int, string, string) {
	t.Helper()
	return runWithFakeCtx(t, context.Background(), fake, stdin, args...)
}

func runWithFakeCtx(
	t *testing.T,
	ctx context.Context,
	fake *stage8Fake,
	stdin string,
	args ...string,
) (code int, stdout, stderr string) {
	t.Helper()
	var out, errBuf bytes.Buffer
	code = cli.Run(ctx, args, strings.NewReader(stdin), &out, &errBuf, cli.Options{
		LookupEnv: func(key string) (string, bool) {
			if key == "SOFA_SERVER_ADDR" {
				return fake.addr(), true
			}
			return "", false
		},
	})
	return code, out.String(), errBuf.String()
}

func snapshotJSON(status string, outputs map[string]any) map[string]any {
	return map[string]any{
		"run_id":    "r1",
		"namespace": "default",
		"status":    status,
		"outputs":   outputs,
	}
}

func singleLine(t *testing.T, stdout string) string {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	require.Len(t, lines, 1, "stdout must be exactly one line: %q", stdout)
	return lines[0]
}

func decodeLine(t *testing.T, line string) map[string]any {
	t.Helper()
	var payload map[string]any
	require.NoError(t, json.Unmarshal([]byte(line), &payload))
	return payload
}

func requireNoCacheSnapshots(t *testing.T, fake *stage8Fake) {
	t.Helper()
	snapshots := fake.callsOf("snapshot")
	require.NotEmpty(t, snapshots)
	for _, call := range snapshots {
		assert.Contains(t, call.Headers.Get("Cache-Control"), "no-cache",
			"every runs wait snapshot must bypass the cache")
	}
}

// TestCLIRunsWait_NoCacheLinearizabilityStdinAndDeletedSemantics keeps the blueprint's first case:
// the stdin handoff, strict Subscribe-Before-Snapshot ordering, reveal scope, and the deletion shapes.
func TestCLIRunsWait_NoCacheLinearizabilityStdinAndDeletedSemantics(t *testing.T) {
	t.Parallel()

	t.Run("stdin json id is served from the no-cache passthrough", func(t *testing.T) {
		t.Parallel()
		fake := newStage8Fake(t)
		fake.onPoll(func(map[string]any) map[string]any {
			return map[string]any{"resultType": "complete", "events": []any{}, "cursor": "v1:ep:5"}
		})
		fake.onSnapshot(func(*http.Request, string) (int, any) {
			return http.StatusOK, snapshotJSON("SUCCEEDED", map[string]any{
				"answer": map[string]any{"name": "answer", "sensitive": false, "value": "42"},
			})
		})

		code, stdout, stderr := runWithFake(t, fake, `{"run_id":"r1"}`, "runs", "wait",
			"--output", "outputs", "--reveal-sensitive")

		require.Equal(t, 0, code, "SUCCEEDED must exit 0; stderr=%s", stderr)
		assert.Empty(t, strings.TrimSpace(stderr))
		outputs := decodeLine(t, singleLine(t, stdout))
		answer, ok := outputs["answer"].(map[string]any)
		require.True(t, ok, "outputs payload: %v", outputs)
		assert.Equal(t, "42", answer["value"])

		// Subscribe-Before-Snapshot: the tail anchor is polled first and must not replay history.
		ordered := fake.observed()
		require.GreaterOrEqual(t, len(ordered), 2)
		assert.Equal(t, "events/poll", ordered[0].Kind)
		assert.Nil(t, ordered[0].Params["cursor"], "the initial poll must anchor the tail with null")
		arguments, ok := ordered[0].Params["arguments"].(map[string]any)
		require.True(t, ok, "poll arguments: %v", ordered[0].Params)
		assert.Equal(t, "r1", arguments["run_id"])
		assert.Equal(t, "snapshot", ordered[1].Kind)

		// A pre-settled run never opens a stream.
		assert.Empty(t, fake.callsOf("events/stream"))

		requireNoCacheSnapshots(t, fake)
		// reveal_sensitive is a human REST projection concern and must never reach /mcp.
		for _, call := range fake.callsOf("snapshot") {
			assert.Equal(t, "true", call.Query.Get("reveal_sensitive"))
		}
		for _, call := range fake.callsOf("events/poll") {
			assert.Empty(t, call.Query.Get("reveal_sensitive"), "/mcp must not carry reveal_sensitive")
		}
	})

	t.Run("unknown run exits 1 with empty stdout", func(t *testing.T) {
		t.Parallel()
		fake := newStage8Fake(t)
		fake.onPoll(func(map[string]any) map[string]any {
			return map[string]any{"resultType": "complete", "events": []any{}, "cursor": "v1:ep:0"}
		})
		fake.onSnapshot(func(*http.Request, string) (int, any) {
			return http.StatusNotFound, map[string]any{"error": "run not found"}
		})

		code, stdout, stderr := runWithFake(t, fake, "", "runs", "wait", "missing-run")

		assert.Equal(t, 1, code)
		assert.Empty(t, stdout, "a never-existing run must not write stdout")
		assert.Contains(t, stderr, "missing-run")
	})

	t.Run("deleted mid-wait prints the compact deletion document", func(t *testing.T) {
		t.Parallel()
		fake := newStage8Fake(t)
		fake.onPoll(func(map[string]any) map[string]any {
			return map[string]any{"resultType": "complete", "events": []any{}, "cursor": "v1:ep:3"}
		})
		fake.onSnapshot(func(*http.Request, string) (int, any) {
			if fake.snapshotCount() == 1 {
				return http.StatusOK, snapshotJSON("RUNNING", nil)
			}
			return http.StatusNotFound, map[string]any{"error": "run not found"}
		})
		fake.onStream(func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
			// The active frame alone must not reconcile; the heartbeat is what discovers deletion.
			sseActiveFrame(w, "v1:ep:3", false)
			time.Sleep(100 * time.Millisecond)
			if fake.snapshotCount() != 1 {
				t.Errorf("an untruncated active frame must not trigger a snapshot")
			}
			sseHeartbeatFrame(w, "v1:ep:3")
			blockUntilDisconnect(r)
		})

		code, stdout, stderr := runWithFake(t, fake, "", "runs", "wait", "r1")

		assert.Equal(t, 1, code)
		assert.Equal(t, map[string]any{"run_id": "r1", "status": "DELETED"},
			decodeLine(t, singleLine(t, stdout)),
			"a synthetic deletion must be the compact two-field document")
		assert.Equal(t, 1, strings.Count(stderr, "error:"),
			"cli.Run must print the failure exactly once: %q", stderr)
		requireNoCacheSnapshots(t, fake)
	})

	t.Run("deleted mid-wait outputs mode prints an empty object", func(t *testing.T) {
		t.Parallel()
		fake := newStage8Fake(t)
		fake.onPoll(func(map[string]any) map[string]any {
			return map[string]any{"resultType": "complete", "events": []any{}, "cursor": "v1:ep:3"}
		})
		fake.onSnapshot(func(*http.Request, string) (int, any) {
			if fake.snapshotCount() == 1 {
				return http.StatusOK, snapshotJSON("RUNNING", nil)
			}
			return http.StatusNotFound, map[string]any{"error": "run not found"}
		})
		fake.onStream(func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
			sseActiveFrame(w, "v1:ep:3", false)
			sseHeartbeatFrame(w, "v1:ep:3")
			blockUntilDisconnect(r)
		})

		code, stdout, _ := runWithFake(t, fake, "", "runs", "wait", "r1", "--output", "outputs")

		assert.Equal(t, 1, code)
		assert.Empty(t, decodeLine(t, singleLine(t, stdout)), "a deleted run has no outputs")
	})
}

// TestCLIRunsWait_HeartbeatReconciliation proves an active frame is not a reconciliation trigger,
// while a heartbeat and a truncation notice are, and that Outputs come from the final read.
func TestCLIRunsWait_HeartbeatReconciliation(t *testing.T) {
	t.Parallel()

	t.Run("heartbeat reconciles but the active frame does not", func(t *testing.T) {
		t.Parallel()
		fake := newStage8Fake(t)
		fake.onPoll(func(params map[string]any) map[string]any {
			assert.Nil(t, params["cursor"])
			return map[string]any{"resultType": "complete", "events": []any{}, "cursor": "v1:ep:5"}
		})
		fake.onSnapshot(func(*http.Request, string) (int, any) {
			if fake.snapshotCount() >= 3 {
				return http.StatusOK, snapshotJSON("SUCCEEDED", map[string]any{
					"done": map[string]any{"name": "done", "value": "yes"},
				})
			}
			return http.StatusOK, snapshotJSON("RUNNING", nil)
		})
		fake.onStream(func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
			sseActiveFrame(w, "v1:ep:5", false)
			time.Sleep(100 * time.Millisecond)
			if fake.snapshotCount() != 1 {
				t.Errorf("an untruncated active frame must not reconcile")
			}
			sseHeartbeatFrame(w, "v1:ep:5")
			time.Sleep(100 * time.Millisecond)
			if fake.snapshotCount() != 2 {
				t.Errorf("a heartbeat must reconcile")
			}
			sseHeartbeatFrame(w, "v1:ep:5")
			blockUntilDisconnect(r)
		})

		code, stdout, stderr := runWithFake(t, fake, "", "runs", "wait", "r1")

		require.Equal(t, 0, code, "stderr=%s", stderr)
		assert.Contains(t, singleLine(t, stdout), `"status":"SUCCEEDED"`)
		assert.Contains(t, stdout, `"done"`, "the final read supplies the settled outputs")
		assert.Equal(t, []string{"events/poll", "snapshot", "events/stream", "snapshot", "snapshot"},
			fake.kinds())
		streams := fake.callsOf("events/stream")
		require.Len(t, streams, 1)
		assert.Equal(t, "v1:ep:5", streams[0].Params["cursor"])
		requireNoCacheSnapshots(t, fake)
	})

	t.Run("truncated active frame reconciles immediately", func(t *testing.T) {
		t.Parallel()
		fake := newStage8Fake(t)
		fake.onPoll(func(map[string]any) map[string]any {
			return map[string]any{"resultType": "complete", "events": []any{}, "cursor": "v1:ep:5"}
		})
		fake.onSnapshot(func(*http.Request, string) (int, any) {
			if fake.snapshotCount() >= 2 {
				return http.StatusOK, snapshotJSON("SUCCEEDED", nil)
			}
			return http.StatusOK, snapshotJSON("RUNNING", nil)
		})
		fake.onStream(func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
			sseActiveFrame(w, "v1:ep:5", true)
			blockUntilDisconnect(r)
		})

		code, stdout, stderr := runWithFake(t, fake, "", "runs", "wait", "r1")

		require.Equal(t, 0, code, "stderr=%s", stderr)
		assert.Contains(t, singleLine(t, stdout), `"status":"SUCCEEDED"`)
		assert.Equal(t, []string{"events/poll", "snapshot", "events/stream", "snapshot"}, fake.kinds())
		requireNoCacheSnapshots(t, fake)
	})
}

// TestCLIRunsWait_CursorAcrossDisconnectPlusTimeout covers cursor-preserving reconnects across both a
// clean and an abrupt disconnect, and the 124 timeout contract including a stalling final read.
func TestCLIRunsWait_CursorAcrossDisconnectPlusTimeout(t *testing.T) {
	t.Parallel()

	t.Run("clean disconnect reconnects from the last cursor", func(t *testing.T) {
		t.Parallel()
		fake := newStage8Fake(t)
		fake.onPoll(func(map[string]any) map[string]any {
			return map[string]any{"resultType": "complete", "events": []any{}, "cursor": "v1:ep:5"}
		})
		fake.onSnapshot(func(*http.Request, string) (int, any) {
			if fake.snapshotCount() == 1 {
				return http.StatusOK, snapshotJSON("RUNNING", nil)
			}
			return http.StatusOK, snapshotJSON("SUCCEEDED", map[string]any{
				"answer": map[string]any{"name": "answer", "value": "42"},
			})
		})
		var streams atomic.Int32
		fake.onStream(func(w http.ResponseWriter, r *http.Request, params map[string]any) {
			switch streams.Add(1) {
			case 1:
				assert.Equal(t, "v1:ep:5", params["cursor"], "the stream opens at the polled tail")
				sseActiveFrame(w, "v1:ep:5", false)
				sseEventFrame(w, "evt_run_r1_6", "sofa.run.state_changed", "v1:ep:6", map[string]any{
					"run_id": "r1", "status": "RUNNING",
				})
				// Return: the stream closes cleanly and the run finishes in the gap.
			default:
				assert.Equal(t, "v1:ep:6", params["cursor"], "reconnect must carry the last cursor")
				sseActiveFrame(w, "v1:ep:6", false)
				sseEventFrame(w, "evt_run_r1_7", "sofa.run.state_changed", "v1:ep:7", map[string]any{
					"run_id": "r1", "status": "SUCCEEDED",
				})
				blockUntilDisconnect(r)
			}
		})

		code, stdout, stderr := runWithFake(t, fake, "", "runs", "wait", "r1", "--timeout", "5s")

		require.Equal(t, 0, code, "stderr=%s stdout=%s", stderr, stdout)
		assert.Contains(t, singleLine(t, stdout), `"status":"SUCCEEDED"`)
		streamsSeen := fake.callsOf("events/stream")
		require.GreaterOrEqual(t, len(streamsSeen), 2)
		assert.Equal(t, "v1:ep:6", streamsSeen[1].Params["cursor"])
		requireNoCacheSnapshots(t, fake)
	})

	t.Run("abrupt disconnect keeps the last cursor for the poll fallback", func(t *testing.T) {
		t.Parallel()
		fake := newStage8Fake(t)
		var polls atomic.Int32
		fake.onPoll(func(map[string]any) map[string]any {
			if polls.Add(1) == 1 {
				return map[string]any{"resultType": "complete", "events": []any{}, "cursor": "v1:ep:5"}
			}
			return map[string]any{
				"resultType": "complete",
				"cursor":     "v1:ep:7",
				"events": []any{map[string]any{
					"eventId": "evt_run_r1_7", "name": "sofa.run.state_changed",
					"data": map[string]any{"run_id": "r1", "status": "SUCCEEDED"},
				}},
			}
		})
		fake.onSnapshot(func(*http.Request, string) (int, any) {
			if fake.snapshotCount() == 1 {
				return http.StatusOK, snapshotJSON("RUNNING", nil)
			}
			return http.StatusOK, snapshotJSON("SUCCEEDED", nil)
		})
		fake.onStream(func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
			sseActiveFrame(w, "v1:ep:5", false)
			sseEventFrame(w, "evt_run_r1_6", "sofa.run.state_changed", "v1:ep:6", map[string]any{
				"run_id": "r1", "status": "RUNNING",
			})
			hijackAndClose(t, w)
		})

		code, stdout, stderr := runWithFake(t, fake, "", "runs", "wait", "r1", "--timeout", "5s")

		require.Equal(t, 0, code, "stderr=%s stdout=%s", stderr, stdout)
		assert.Contains(t, singleLine(t, stdout), `"status":"SUCCEEDED"`)
		pollsSeen := fake.callsOf("events/poll")
		require.GreaterOrEqual(t, len(pollsSeen), 2)
		assert.Equal(t, "v1:ep:6", pollsSeen[1].Params["cursor"],
			"the fallback must resume from the last delivered cursor")
		assert.Equal(t, float64(1), pollsSeen[1].Params["maxEvents"],
			"one event per page keeps every printed checkpoint exact")
	})

	t.Run("timeout returns 124", func(t *testing.T) {
		t.Parallel()
		fake := newStage8Fake(t)
		fake.onPoll(func(map[string]any) map[string]any {
			return map[string]any{"resultType": "complete", "events": []any{}, "cursor": "v1:ep:5"}
		})
		fake.onSnapshot(func(*http.Request, string) (int, any) {
			return http.StatusOK, snapshotJSON("RUNNING", nil)
		})
		fake.onStream(func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
			sseActiveFrame(w, "v1:ep:5", false)
			blockUntilDisconnect(r)
		})

		code, stdout, _ := runWithFake(t, fake, "", "runs", "wait", "r1", "--timeout", "40ms")

		assert.Equal(t, 124, code)
		assert.Empty(t, stdout, "a timed-out wait must not write stdout")
	})

	t.Run("terminal event followed by a stalling final snapshot returns 124", func(t *testing.T) {
		t.Parallel()
		fake := newStage8Fake(t)
		fake.onPoll(func(map[string]any) map[string]any {
			return map[string]any{"resultType": "complete", "events": []any{}, "cursor": "v1:ep:5"}
		})
		fake.onSnapshot(func(r *http.Request, _ string) (int, any) {
			if fake.snapshotCount() == 1 {
				return http.StatusOK, snapshotJSON("RUNNING", nil)
			}
			// The final read stalls until the wait deadline cancels it.
			<-r.Context().Done()
			return http.StatusOK, snapshotJSON("SUCCEEDED", nil)
		})
		fake.onStream(func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
			sseActiveFrame(w, "v1:ep:5", false)
			sseEventFrame(w, "evt_run_r1_6", "sofa.run.state_changed", "v1:ep:6", map[string]any{
				"run_id": "r1", "status": "SUCCEEDED",
			})
			blockUntilDisconnect(r)
		})

		code, stdout, _ := runWithFake(t, fake, "", "runs", "wait", "r1", "--timeout", "300ms")

		assert.Equal(t, 124, code, "a deadline during the final read is still a wait timeout")
		assert.Empty(t, stdout)
		// Exactly one read after the terminal event, plus the startup read.
		assert.Equal(t, 2, fake.snapshotCount())
	})
}

// TestCLIRunsWait_StreamRefusalAndUniqueSessionlessIDs covers QC-001: a 200 JSON-RPC refusal must be
// decoded (not mistaken for a clean close), permanent refusals must fail fast, and concurrent
// sessionless clients must not collide on the (session="", requestID) admission key.
func TestCLIRunsWait_StreamRefusalAndUniqueSessionlessIDs(t *testing.T) {
	t.Parallel()

	t.Run("HTTP 200 stream refusal falls back to poll", func(t *testing.T) {
		t.Parallel()
		fake := newStage8Fake(t)
		var polls atomic.Int32
		fake.onPoll(func(map[string]any) map[string]any {
			if polls.Add(1) == 1 {
				return map[string]any{"resultType": "complete", "events": []any{}, "cursor": "v1:ep:5"}
			}
			return map[string]any{
				"resultType": "complete",
				"cursor":     "v1:ep:6",
				"events": []any{map[string]any{
					"eventId": "evt_run_r1_6", "name": "sofa.run.state_changed",
					"data": map[string]any{"run_id": "r1", "status": "SUCCEEDED"},
				}},
			}
		})
		fake.onSnapshot(func(*http.Request, string) (int, any) {
			if fake.snapshotCount() == 1 {
				return http.StatusOK, snapshotJSON("RUNNING", nil)
			}
			return http.StatusOK, snapshotJSON("SUCCEEDED", nil)
		})
		// The frozen handler refuses a duplicate admission exactly like this.
		fake.onStreamRefusal(func(w http.ResponseWriter, id json.RawMessage) {
			writeFakeRPCRefusal(w, id, -32600, "request id already has an open events/stream")
		})

		code, stdout, stderr := runWithFake(t, fake, "", "runs", "wait", "r1", "--timeout", "3s")

		require.Equal(t, 0, code, "stderr=%s stdout=%s", stderr, stdout)
		assert.Contains(t, singleLine(t, stdout), `"status":"SUCCEEDED"`)
		require.Len(t, fake.callsOf("events/stream"), 1, "a refusal must not be retried forever")
		pollsSeen := fake.callsOf("events/poll")
		require.GreaterOrEqual(t, len(pollsSeen), 2)
		assert.Equal(t, "v1:ep:5", pollsSeen[1].Params["cursor"], "fallback resumes at the anchor")
	})

	t.Run("malformed cursor fails fast without polling", func(t *testing.T) {
		t.Parallel()
		fake := newStage8Fake(t)
		fake.onStreamRefusal(func(w http.ResponseWriter, id json.RawMessage) {
			writeFakeRPCRefusal(w, id, -32602, "Invalid params: bad cursor")
		})

		code, stdout, stderr := runWithFake(t, fake, "", "events", "watch", "--cursor", "v1:bad", "--once")

		assert.Equal(t, 1, code, "a permanent refusal must surface instead of looping")
		assert.Empty(t, stdout)
		assert.Contains(t, stderr, "Invalid params")
		require.Len(t, fake.callsOf("events/stream"), 1)
		assert.Empty(t, fake.callsOf("events/poll"), "a permanent refusal must not degrade to polling")
	})

	t.Run("concurrent sessionless clients use distinct stream ids", func(t *testing.T) {
		t.Parallel()
		fake := newStage8Fake(t)
		fake.onStream(func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
			sseActiveFrame(w, "v1:ep:5", false)
			sseEventFrame(w, "evt_1", "sofa.run.state_changed", "v1:ep:6", map[string]any{
				"run_id": "r1", "status": "RUNNING",
			})
			blockUntilDisconnect(r)
		})

		var wg sync.WaitGroup
		codes := make([]int, 2)
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func(index int) {
				defer wg.Done()
				var out, errBuf bytes.Buffer
				codes[index] = cli.Run(context.Background(),
					[]string{"events", "watch", "--event", "sofa.run.state_changed", "--once"},
					strings.NewReader(""), &out, &errBuf, cli.Options{
						LookupEnv: func(key string) (string, bool) {
							if key == "SOFA_SERVER_ADDR" {
								return fake.addr(), true
							}
							return "", false
						},
					})
			}(i)
		}
		wg.Wait()

		assert.Equal(t, []int{0, 0}, codes)
		streams := fake.callsOf("events/stream")
		require.Len(t, streams, 2)
		assert.NotEqual(t, streams[0].ID, streams[1].ID,
			"concurrent sessionless clients must not open the same JSON-RPC stream id")
	})
}

// TestCLIRunsWait_FailedRunAndCancellationExitCodes covers the remaining exit-code contract.
func TestCLIRunsWait_FailedRunAndCancellationExitCodes(t *testing.T) {
	t.Parallel()

	t.Run("FAILED run exits 1 with JSON on stdout", func(t *testing.T) {
		t.Parallel()
		fake := newStage8Fake(t)
		fake.onPoll(func(map[string]any) map[string]any {
			return map[string]any{"resultType": "complete", "events": []any{}, "cursor": "v1:ep:5"}
		})
		fake.onSnapshot(func(*http.Request, string) (int, any) {
			if fake.snapshotCount() == 1 {
				return http.StatusOK, snapshotJSON("RUNNING", nil)
			}
			failed := snapshotJSON("FAILED", nil)
			failed["error_message"] = "boom"
			return http.StatusOK, failed
		})
		fake.onStream(func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
			sseActiveFrame(w, "v1:ep:5", false)
			sseEventFrame(w, "evt_run_r1_6", "sofa.run.state_changed", "v1:ep:6", map[string]any{
				"run_id": "r1", "status": "FAILED",
			})
			blockUntilDisconnect(r)
		})

		code, stdout, stderr := runWithFake(t, fake, "", "runs", "wait", "r1")

		assert.Equal(t, 1, code)
		assert.Contains(t, singleLine(t, stdout), `"status":"FAILED"`)
		assert.Contains(t, stderr, "boom")
		assert.Equal(t, 1, strings.Count(stderr, "error:"))
	})

	t.Run("cancelled context exits 130", func(t *testing.T) {
		t.Parallel()
		fake := newStage8Fake(t)
		fake.onPoll(func(map[string]any) map[string]any {
			return map[string]any{"resultType": "complete", "events": []any{}, "cursor": "v1:ep:5"}
		})
		fake.onSnapshot(func(*http.Request, string) (int, any) {
			return http.StatusOK, snapshotJSON("RUNNING", nil)
		})
		fake.onStream(func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
			sseActiveFrame(w, "v1:ep:5", false)
			blockUntilDisconnect(r)
		})

		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(50 * time.Millisecond)
			cancel()
		}()
		defer cancel()

		code, stdout, _ := runWithFakeCtx(t, ctx, fake, "", "runs", "wait", "r1")

		assert.Equal(t, 130, code)
		assert.Empty(t, stdout)
	})
}

// TestCLIEventsWatch_UmbrellaCursorOnceAndInvalidEventExit2 keeps the blueprint's third case: the
// umbrella subscription shape, a cursor-tagged NDJSON line, and exit 2 validation.
func TestCLIEventsWatch_UmbrellaCursorOnceAndInvalidEventExit2(t *testing.T) {
	t.Parallel()

	t.Run("target state failure prints one cursor-tagged line", func(t *testing.T) {
		t.Parallel()
		fake := newStage8Fake(t)
		fake.onStream(func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
			sseActiveFrame(w, "v1:ep:2", false)
			sseEventFrame(w, "evt_fail_1", "sofa.run.state_changed", "v1:ep:2", map[string]any{
				"run_id": "r1", "status": "FAILED",
			})
			blockUntilDisconnect(r)
		})

		code, stdout, stderr := runWithFake(t, fake, "", "events", "watch",
			"--event", "sofa.run.state_changed", "--target-state", "FAILED", "--once")

		require.Equal(t, 0, code, "stderr=%s", stderr)
		line := decodeLine(t, singleLine(t, stdout))
		assert.Equal(t, "evt_fail_1", line["eventId"])
		assert.Equal(t, "v1:ep:2", line["cursor"], "an NDJSON line must carry its own cursor")

		streams := fake.callsOf("events/stream")
		require.Len(t, streams, 1)
		assert.Equal(t, "sofa.control.event", streams[0].Params["name"])
		arguments, ok := streams[0].Params["arguments"].(map[string]any)
		require.True(t, ok, "stream arguments: %v", streams[0].Params)
		assert.Equal(t, []any{"sofa.run.state_changed"}, arguments["event_names"])
		assert.Equal(t, []any{"FAILED"}, arguments["target_states"])
	})

	t.Run("unknown event exits 2 with no network call", func(t *testing.T) {
		t.Parallel()
		fake := newStage8Fake(t)

		code, stdout, _ := runWithFake(t, fake, "", "events", "watch", "--event", "sofa.bad.name")

		assert.Equal(t, 2, code)
		assert.Empty(t, stdout)
		assert.Empty(t, fake.observed(), "validation must happen before any request")
	})

	t.Run("explicitly empty event exits 2 with no network call", func(t *testing.T) {
		t.Parallel()
		for _, value := range []string{"", ",", " ", " , "} {
			value := value
			t.Run(fmt.Sprintf("%q", value), func(t *testing.T) {
				t.Parallel()
				fake := newStage8Fake(t)

				code, stdout, _ := runWithFake(t, fake, "", "events", "watch", "--event="+value)

				assert.Equal(t, 2, code)
				assert.Empty(t, stdout)
				assert.Empty(t, fake.observed(),
					"an empty selection must not widen into an unfiltered subscription")
			})
		}
	})
}

// TestCLIEventsWatch_CursorResumeCountTimeout covers QC-003 plus the remaining watch contract:
// exact-once resume across single-event poll pages, --count, --timeout, and the poll fallback.
func TestCLIEventsWatch_CursorResumeCountTimeout(t *testing.T) {
	t.Parallel()

	queued := []fakeEvent{
		{id: "evt_1", name: "sofa.run.state_changed", cursor: "v1:ep:1",
			data: map[string]any{"run_id": "r1", "status": "RUNNING"}},
		{id: "evt_2", name: "sofa.run.state_changed", cursor: "v1:ep:2",
			data: map[string]any{"run_id": "r1", "status": "RUNNING"}},
		{id: "evt_3", name: "sofa.run.state_changed", cursor: "v1:ep:3",
			data: map[string]any{"run_id": "r1", "status": "SUCCEEDED"}},
	}

	t.Run("once then resume from the printed cursor skips nothing", func(t *testing.T) {
		t.Parallel()
		first := newStage8Fake(t)
		first.setJournal(queued...)
		first.journalPoll()

		code, stdout, stderr := runWithFake(t, first, "", "events", "watch",
			"--event", "sofa.run.state_changed", "--cursor", "v1:ep:0", "--once")
		require.Equal(t, 0, code, "stderr=%s", stderr)
		firstLine := decodeLine(t, singleLine(t, stdout))
		assert.Equal(t, "evt_1", firstLine["eventId"])
		assert.Equal(t, "v1:ep:1", firstLine["cursor"])

		resume := newStage8Fake(t)
		resume.setJournal(queued...)
		resume.journalPoll()

		code, stdout, stderr = runWithFake(t, resume, "", "events", "watch",
			"--event", "sofa.run.state_changed", "--cursor", firstLine["cursor"].(string), "--once")
		require.Equal(t, 0, code, "stderr=%s", stderr)
		second := decodeLine(t, singleLine(t, stdout))
		assert.Equal(t, "evt_2", second["eventId"], "resuming must not skip or replay events")
		assert.Equal(t, "v1:ep:2", second["cursor"])
	})

	t.Run("count two delivers two lines then exits 0", func(t *testing.T) {
		t.Parallel()
		fake := newStage8Fake(t)
		fake.setJournal(queued...)
		fake.journalPoll()

		code, stdout, stderr := runWithFake(t, fake, "", "events", "watch",
			"--event", "sofa.run.state_changed", "--cursor", "v1:ep:0", "--count", "2")

		require.Equal(t, 0, code, "stderr=%s", stderr)
		lines := strings.Split(strings.TrimSpace(stdout), "\n")
		require.Len(t, lines, 2)
		assert.Equal(t, "evt_1", decodeLine(t, lines[0])["eventId"])
		assert.Equal(t, "evt_2", decodeLine(t, lines[1])["eventId"])
	})

	t.Run("timeout exits 124", func(t *testing.T) {
		t.Parallel()
		fake := newStage8Fake(t)
		fake.setJournal(queued...)
		fake.journalPoll()

		code, stdout, _ := runWithFake(t, fake, "", "events", "watch",
			"--event", "sofa.run.state_changed", "--cursor", "v1:ep:3", "--timeout", "40ms")

		assert.Equal(t, 124, code)
		assert.Empty(t, stdout)
	})
}

// waitSubscriptionNames returns the event_names the wait asked the aggregate to deliver.
func waitSubscriptionNames(t *testing.T, fake *stage8Fake) []any {
	t.Helper()
	polls := fake.callsOf("events/poll")
	require.NotEmpty(t, polls)
	arguments, ok := polls[0].Params["arguments"].(map[string]any)
	require.True(t, ok, "poll arguments: %v", polls[0].Params)
	names, ok := arguments["event_names"].([]any)
	require.True(t, ok, "the wait subscribes to the aggregate with an event_names filter: %v", arguments)
	return names
}

func waitingHumanSnapshot(outputs map[string]any) map[string]any {
	detail := snapshotJSON("WAITING_HUMAN", outputs)
	detail["nodes"] = []any{map[string]any{"address": "worker.alpha", "status": "WAITING_HUMAN"}}
	return detail
}

// TestCLIRunsWait_WaitingHumanExitCode3 covers GitHub issue #24: a run parked on a human decision
// ends the wait promptly with the settled snapshot on stdout and the dedicated exit code 3, whether
// it is discovered at startup, through the run projection, through a decision card, or by a
// reconciling snapshot read.
func TestCLIRunsWait_WaitingHumanExitCode3(t *testing.T) {
	t.Parallel()

	t.Run("already WAITING_HUMAN at startup prints the snapshot and exits 3", func(t *testing.T) {
		t.Parallel()
		fake := newStage8Fake(t)
		fake.onPoll(func(map[string]any) map[string]any {
			return map[string]any{"resultType": "complete", "events": []any{}, "cursor": "v1:ep:4"}
		})
		fake.onSnapshot(func(*http.Request, string) (int, any) {
			return http.StatusOK, waitingHumanSnapshot(map[string]any{
				"answer": map[string]any{"name": "answer", "value": "42"},
			})
		})

		code, stdout, stderr := runWithFake(t, fake, "", "runs", "wait", "r1")

		require.Equal(t, 3, code, "a parked run must exit 3; stderr=%s", stderr)
		assert.Empty(t, stderr, "exit 3 is an outcome, not an error line")
		payload := decodeLine(t, singleLine(t, stdout))
		assert.Equal(t, "WAITING_HUMAN", payload["status"])
		assert.Equal(t, "r1", payload["run_id"])

		assert.Equal(t, []string{"events/poll", "snapshot"}, fake.kinds(),
			"a run parked before the subscription opened needs no stream")
		assert.Empty(t, fake.callsOf("events/stream"))
		requireNoCacheSnapshots(t, fake)
	})

	t.Run("--output outputs still exits 3 with the parked outputs", func(t *testing.T) {
		t.Parallel()
		fake := newStage8Fake(t)
		fake.onPoll(func(map[string]any) map[string]any {
			return map[string]any{"resultType": "complete", "events": []any{}, "cursor": "v1:ep:4"}
		})
		fake.onSnapshot(func(*http.Request, string) (int, any) {
			return http.StatusOK, waitingHumanSnapshot(map[string]any{
				"partial": map[string]any{"name": "partial", "value": "draft"},
			})
		})

		code, stdout, stderr := runWithFake(t, fake, "", "runs", "wait", "r1", "--output", "outputs")

		require.Equal(t, 3, code, "stderr=%s", stderr)
		assert.Empty(t, stderr)
		outputs := decodeLine(t, singleLine(t, stdout))
		partial, ok := outputs["partial"].(map[string]any)
		require.True(t, ok, "outputs payload: %v", outputs)
		assert.Equal(t, "draft", partial["value"])
	})

	t.Run("WAITING_HUMAN run state event settles after one final read", func(t *testing.T) {
		t.Parallel()
		fake := newStage8Fake(t)
		fake.onPoll(func(map[string]any) map[string]any {
			return map[string]any{"resultType": "complete", "events": []any{}, "cursor": "v1:ep:5"}
		})
		fake.onSnapshot(func(*http.Request, string) (int, any) {
			if fake.snapshotCount() == 1 {
				return http.StatusOK, snapshotJSON("RUNNING", nil)
			}
			return http.StatusOK, waitingHumanSnapshot(map[string]any{
				"answer": map[string]any{"name": "answer", "value": "42"},
			})
		})
		fake.onStream(func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
			sseActiveFrame(w, "v1:ep:5", false)
			sseEventFrame(w, "evt_run_r1_6", "sofa.run.state_changed", "v1:ep:6", map[string]any{
				"run_id": "r1", "prev_status": "RUNNING", "status": "WAITING_HUMAN",
			})
			blockUntilDisconnect(r)
		})

		code, stdout, stderr := runWithFake(t, fake, "", "runs", "wait", "r1")

		require.Equal(t, 3, code, "stderr=%s", stderr)
		assert.Empty(t, stderr)
		payload := decodeLine(t, singleLine(t, stdout))
		assert.Equal(t, "WAITING_HUMAN", payload["status"])
		assert.Contains(t, stdout, `"answer"`, "the final read supplies the settled outputs")
		assert.Equal(t, 2, fake.snapshotCount(), "the event is followed by exactly one final read")

		streams := fake.callsOf("events/stream")
		require.Len(t, streams, 1)
		assert.Equal(t, "sofa.control.event", streams[0].Params["name"],
			"the wait watches the run projection and the decision card on one cursor")
		names := waitSubscriptionNames(t, fake)
		assert.ElementsMatch(t, []any{"sofa.run.state_changed", "sofa.decision.requested"}, names)
	})

	t.Run("decision card event reconciles before it can settle the wait", func(t *testing.T) {
		t.Parallel()
		fake := newStage8Fake(t)
		fake.onPoll(func(map[string]any) map[string]any {
			return map[string]any{"resultType": "complete", "events": []any{}, "cursor": "v1:ep:5"}
		})
		fake.onSnapshot(func(*http.Request, string) (int, any) {
			switch fake.snapshotCount() {
			case 1:
				return http.StatusOK, snapshotJSON("RUNNING", nil)
			default:
				return http.StatusOK, waitingHumanSnapshot(nil)
			}
		})
		fake.onStream(func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
			sseActiveFrame(w, "v1:ep:5", false)
			sseEventFrame(w, "evt_decreq_r1_card1", "sofa.decision.requested", "v1:ep:6", map[string]any{
				"card_id": "card1", "run_id": "r1", "node_addr": "worker.alpha",
				"decision_kind": "request_decision",
			})
			blockUntilDisconnect(r)
		})

		code, stdout, stderr := runWithFake(t, fake, "", "runs", "wait", "r1")

		require.Equal(t, 3, code, "stderr=%s", stderr)
		assert.Empty(t, stderr)
		assert.Equal(t, "WAITING_HUMAN", decodeLine(t, singleLine(t, stdout))["status"])
		assert.Equal(t, 2, fake.snapshotCount(),
			"the decision card is not authoritative: it settles only after the run projection agrees")
	})

	t.Run("a heartbeat snapshot discovering WAITING_HUMAN settles with exit 3", func(t *testing.T) {
		t.Parallel()
		fake := newStage8Fake(t)
		fake.onPoll(func(map[string]any) map[string]any {
			return map[string]any{"resultType": "complete", "events": []any{}, "cursor": "v1:ep:5"}
		})
		fake.onSnapshot(func(*http.Request, string) (int, any) {
			if fake.snapshotCount() == 1 {
				return http.StatusOK, snapshotJSON("RUNNING", nil)
			}
			return http.StatusOK, waitingHumanSnapshot(nil)
		})
		fake.onStream(func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
			sseActiveFrame(w, "v1:ep:5", false)
			sseHeartbeatFrame(w, "v1:ep:5")
			blockUntilDisconnect(r)
		})

		code, stdout, stderr := runWithFake(t, fake, "", "runs", "wait", "r1")

		require.Equal(t, 3, code, "stderr=%s", stderr)
		assert.Empty(t, stderr)
		assert.Equal(t, "WAITING_HUMAN", decodeLine(t, singleLine(t, stdout))["status"])
	})
}

// TestCLIRunsWait_IgnoreWaitingHuman keeps the opt-in escape hatch: --ignore-waiting-human waits
// past every human intervention until the run settles terminally.
func TestCLIRunsWait_IgnoreWaitingHuman(t *testing.T) {
	t.Parallel()

	t.Run("already WAITING_HUMAN keeps waiting until SUCCEEDED", func(t *testing.T) {
		t.Parallel()
		fake := newStage8Fake(t)
		fake.onPoll(func(map[string]any) map[string]any {
			return map[string]any{"resultType": "complete", "events": []any{}, "cursor": "v1:ep:4"}
		})
		fake.onSnapshot(func(*http.Request, string) (int, any) {
			if fake.snapshotCount() == 1 {
				return http.StatusOK, waitingHumanSnapshot(nil)
			}
			return http.StatusOK, snapshotJSON("SUCCEEDED", map[string]any{
				"answer": map[string]any{"name": "answer", "value": "42"},
			})
		})
		fake.onStream(func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
			sseActiveFrame(w, "v1:ep:4", false)
			sseEventFrame(w, "evt_run_r1_5", "sofa.run.state_changed", "v1:ep:5", map[string]any{
				"run_id": "r1", "prev_status": "WAITING_HUMAN", "status": "RUNNING",
			})
			sseEventFrame(w, "evt_run_r1_6", "sofa.run.state_changed", "v1:ep:6", map[string]any{
				"run_id": "r1", "prev_status": "RUNNING", "status": "SUCCEEDED",
			})
			blockUntilDisconnect(r)
		})

		code, stdout, stderr := runWithFake(t, fake, "", "runs", "wait", "r1", "--ignore-waiting-human")

		require.Equal(t, 0, code, "stderr=%s", stderr)
		assert.Empty(t, stderr)
		payload := decodeLine(t, singleLine(t, stdout))
		assert.Equal(t, "SUCCEEDED", payload["status"])
		assert.Contains(t, stdout, `"answer"`)
	})

	t.Run("WAITING_HUMAN transitions are ignored until a terminal event", func(t *testing.T) {
		t.Parallel()
		fake := newStage8Fake(t)
		fake.onPoll(func(map[string]any) map[string]any {
			return map[string]any{"resultType": "complete", "events": []any{}, "cursor": "v1:ep:5"}
		})
		fake.onSnapshot(func(*http.Request, string) (int, any) {
			if fake.snapshotCount() == 1 {
				return http.StatusOK, snapshotJSON("RUNNING", nil)
			}
			return http.StatusOK, snapshotJSON("FAILED", nil)
		})
		fake.onStream(func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
			sseActiveFrame(w, "v1:ep:5", false)
			sseEventFrame(w, "evt_run_r1_6", "sofa.run.state_changed", "v1:ep:6", map[string]any{
				"run_id": "r1", "status": "WAITING_HUMAN",
			})
			sseEventFrame(w, "evt_run_r1_7", "sofa.run.state_changed", "v1:ep:7", map[string]any{
				"run_id": "r1", "status": "FAILED",
			})
			blockUntilDisconnect(r)
		})

		code, stdout, stderr := runWithFake(t, fake, "", "runs", "wait", "r1", "--ignore-waiting-human")

		assert.Equal(t, 1, code, "a FAILED run is still a failure: %s", stderr)
		assert.Equal(t, "FAILED", decodeLine(t, singleLine(t, stdout))["status"])
	})

	t.Run("a decision card alone never reconciles or settles", func(t *testing.T) {
		t.Parallel()
		fake := newStage8Fake(t)
		fake.onPoll(func(map[string]any) map[string]any {
			return map[string]any{"resultType": "complete", "events": []any{}, "cursor": "v1:ep:5"}
		})
		fake.onSnapshot(func(*http.Request, string) (int, any) {
			if fake.snapshotCount() == 1 {
				return http.StatusOK, snapshotJSON("RUNNING", nil)
			}
			return http.StatusOK, snapshotJSON("SUCCEEDED", nil)
		})
		fake.onStream(func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
			sseActiveFrame(w, "v1:ep:5", false)
			sseEventFrame(w, "evt_decreq_r1_card1", "sofa.decision.requested", "v1:ep:6", map[string]any{
				"card_id": "card1", "run_id": "r1", "decision_kind": "request_decision",
			})
			time.Sleep(100 * time.Millisecond)
			if fake.snapshotCount() != 1 {
				t.Errorf("--ignore-waiting-human must not reconcile on a decision card")
			}
			sseEventFrame(w, "evt_run_r1_7", "sofa.run.state_changed", "v1:ep:7", map[string]any{
				"run_id": "r1", "status": "SUCCEEDED",
			})
			blockUntilDisconnect(r)
		})

		code, stdout, stderr := runWithFake(t, fake, "", "runs", "wait", "r1", "--ignore-waiting-human")

		require.Equal(t, 0, code, "stderr=%s", stderr)
		assert.Equal(t, "SUCCEEDED", decodeLine(t, singleLine(t, stdout))["status"])
	})

	t.Run("still honours the timeout with 124", func(t *testing.T) {
		t.Parallel()
		fake := newStage8Fake(t)
		fake.onPoll(func(map[string]any) map[string]any {
			return map[string]any{"resultType": "complete", "events": []any{}, "cursor": "v1:ep:4"}
		})
		fake.onSnapshot(func(*http.Request, string) (int, any) {
			return http.StatusOK, waitingHumanSnapshot(nil)
		})
		fake.onStream(func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
			sseActiveFrame(w, "v1:ep:4", false)
			blockUntilDisconnect(r)
		})

		code, stdout, _ := runWithFake(t, fake, "", "runs", "wait", "r1",
			"--ignore-waiting-human", "--timeout", "40ms")

		assert.Equal(t, 124, code)
		assert.Empty(t, stdout, "a timed-out wait must not write stdout")
	})
}
