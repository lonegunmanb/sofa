package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/mcpjournal"
	"github.com/lonegunmanb/sofa/internal/mcpserver"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
)

func TestSlice272ShutdownSEP3415Adversarial(t *testing.T) {
	// Probe 1: Existing worker lifecycle events still traverse the same production relay.
	// Probe 2: Two processes share the app and sequence; neither process steals the other's event.
	// Probe 3: Public polling observes journaled identity and data independently of the relay ACK.
	// Probe 4: Redeliver the exact same bytes and exclude false run provenance.
	// Probe 5: HandlePubSubEvent and the /mcp route mounted by Server.New cross JSON wire boundaries.
	journal := mcpjournal.NewMemoryJournal()
	srv, err := New(Config{DevMode: true, Backend: &observationBackend{}, MCPJournal: journal})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, srv.Stop(context.Background())) })

	cursor := shutdown272DrainedBaseline(t, srv)
	const process, sibling = "worker/雪", "worker/other"
	kinds := []string{"shutdown_requested", "shutdown_completed"}
	// Stay inside the journal retention window while exercising an offset.
	happenedAt := time.Now().In(time.FixedZone("UTC+8", 8*60*60)).Truncate(time.Second)
	for _, kind := range kinds {
		first := shutdown272LifecycleJSON(kind, process, happenedAt)
		require.NoError(t, srv.HandlePubSubEvent(t.Context(), shutdown272WorkerTopic, first))
		require.NoError(t, srv.HandlePubSubEvent(t.Context(), shutdown272WorkerTopic, first))
		require.NoError(t, srv.HandlePubSubEvent(t.Context(), shutdown272WorkerTopic, shutdown272LifecycleJSON(kind, sibling, happenedAt)))
	}
	public := srv.PublicHandler()
	for _, kind := range kinds {
		shutdown272WaitForEvents(t, public, "sofa.worker."+kind, &cursor, 2)
	}
	names := shutdown272EventNames(t, public)
	require.Contains(t, names, "sofa.worker.drained")
	for _, kind := range kinds {
		t.Run(kind, func(t *testing.T) {
			name := "sofa.worker." + kind
			result := shutdown272Poll(t, public, name, &cursor, nil)
			filtered := shutdown272Poll(t, public, name, &cursor, map[string]string{"process_id": process})
			runScoped := shutdown272Poll(t, public, name, &cursor, map[string]string{"run_id": "unrelated-run"})

			for _, response := range []shutdown272RPCResponse{result, filtered, runScoped} {
				require.NotEqual(t, len(response.Result) > 0, len(response.Error) > 0,
					"expected exactly one JSON-RPC result or error")
			}

			assert.Contains(t, names, name, "events/list must advertise the public name")
			events := result.pollResult(t).Events
			require.Len(t, events, 2)
			assertShutdown272Occurrence(t, events[0], name, kind, process, happenedAt)
			assertShutdown272Occurrence(t, events[1], name, kind, sibling, happenedAt)
			require.Equal(t, events[:1], filtered.pollResult(t).Events)
			require.Empty(t, runScoped.pollResult(t).Events, "shutdown events must never acquire run scope")
		})
	}
}

const shutdown272WorkerTopic = "sofa.worker.events"

func shutdown272DrainedBaseline(t *testing.T, srv *Server) string {
	t.Helper()
	const drained = "sofa.worker.drained"
	public := srv.PublicHandler()
	boot := shutdown272Poll(t, public, drained, nil, nil).pollResult(t)
	require.NotEmpty(t, boot.Cursor)
	require.Empty(t, boot.Events)
	ready := []byte(`{"event_id":"evt-272-ready","kind":"drained","process_id":"ready"}`)
	require.NoError(t, srv.HandlePubSubEvent(t.Context(), shutdown272WorkerTopic, ready))
	baseline := shutdown272Poll(t, public, drained, &boot.Cursor, nil).pollResult(t)
	require.Len(t, baseline.Events, 1)
	require.Equal(t, "evt-272-ready", baseline.Events[0].EventID)
	require.NotEqual(t, boot.Cursor, baseline.Cursor)
	require.NotEmpty(t, baseline.Cursor)
	return baseline.Cursor
}

func shutdown272EventNames(t *testing.T, public http.Handler) []string {
	t.Helper()
	var catalog struct {
		Events []struct {
			Name string `json:"name"`
		} `json:"events"`
	}
	shutdown272EventRPC(t, public, "events/list", nil).requireResult(t, &catalog)
	names := make([]string, 0, len(catalog.Events))
	for _, event := range catalog.Events {
		names = append(names, event.Name)
	}
	return names
}

func shutdown272LifecycleJSON(kind, process string, happenedAt time.Time) []byte {
	return fmt.Appendf(nil, ` {"event_id":%q,"seq":7,"kind":%q,"process_id":%q,"app_id":"shared-worker-app","timestamp":%q,"run_id":"unrelated-run","node_addr":"worker.unrelated"}`,
		kind+"/"+process, kind, process, happenedAt.Format(time.RFC3339))
}

func assertShutdown272Occurrence(t *testing.T, event mcpserver.EventOccurrence, name, kind, process string, happenedAt time.Time) {
	t.Helper()
	require.Equal(t, name, event.Name)
	require.Equal(t, kind+"/"+process, event.EventID)
	require.True(t, happenedAt.Equal(event.Timestamp), "event timestamp: %s", event.Timestamp)
	var data map[string]any
	require.NoError(t, json.Unmarshal(event.Data, &data))
	require.Equal(t, process, data["process_id"])
	require.NotContains(t, data, "run_id")
	require.NotContains(t, data, "node_addr")
}

type shutdown272RPCResponse struct {
	Version string          `json:"jsonrpc"`
	ID      int             `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   json.RawMessage `json:"error"`
}

func (r shutdown272RPCResponse) requireResult(t *testing.T, result any) {
	t.Helper()
	require.Empty(t, r.Error, "JSON-RPC error: %s", r.Error)
	require.NotEmpty(t, r.Result, "missing JSON-RPC result")
	require.NotEqual(t, "null", string(r.Result))
	require.NoError(t, json.Unmarshal(r.Result, result))
}

func (r shutdown272RPCResponse) pollResult(t *testing.T) mcpserver.PollResult {
	t.Helper()
	var result mcpserver.PollResult
	r.requireResult(t, &result)
	require.NotNil(t, result.Events, "events/poll must return an events array")
	return result
}

func TestQC272ShutdownWSIndependentOfJournal(t *testing.T) {
	journal := &shutdown272GatedJournal{
		MemoryJournal: mcpjournal.NewMemoryJournal(),
		started:       make(chan struct{}),
		release:       make(chan struct{}),
	}
	released := false
	release := func() {
		if !released {
			released = true
			close(journal.release)
		}
	}
	t.Cleanup(release)
	ing := mcpserver.NewEventIngestor(mcpserver.EventIngestorOptions{
		Journal:                journal,
		ShutdownJournalTimeout: 2 * time.Second,
	})
	srv := &Server{hub: NewWSHub(8), mcpEvents: ing}
	topic := registry.DefaultWorkerEventsTopic
	sub, frames, ok := srv.hub.subscribe("", map[string]struct{}{shutdown272WorkerTopic: {}}, nil)
	require.True(t, ok)
	defer srv.hub.unsubscribe(sub)

	req := mcpserver.PollRequest{Name: mcpserver.EventWorkerShutdownRequested}
	boot, err := ing.Poll(t.Context(), req)
	require.NoError(t, err)
	req.Cursor = &boot.Cursor

	feed := func(eventID, processID string) chan struct{} {
		done := make(chan struct{})
		raw := json.RawMessage(fmt.Sprintf(`{"event_id":%q,"process_id":%q,"kind":"shutdown_requested"}`, eventID, processID))
		go func() {
			defer close(done)
			srv.consumeNibClientFrame(nibclient.WSEvent{Topic: topic, Type: registry.WorkerEventShutdownRequested, Payload: raw})
		}()
		return done
	}

	firstDone := feed("qc-drain-begin", "worker-12")
	select {
	case <-journal.started:
	case <-time.After(time.Second):
		t.Fatal("bridge never attempted journal append")
	}
	select {
	case frame := <-frames:
		require.Contains(t, string(frame), "qc-drain-begin")
	case <-time.After(300 * time.Millisecond):
		t.Fatal("shutdown frame cannot reach SOFA WebSocket while journal append is in flight")
	}
	select {
	case <-firstDone:
	case <-time.After(time.Second):
		t.Fatal("nib bridge reader stalled on shutdown journal append")
	}

	secondDone := feed("qc-drain-next", "worker-13")
	select {
	case frame := <-frames:
		require.Contains(t, string(frame), "qc-drain-next")
	case <-time.After(300 * time.Millisecond):
		t.Fatal("following bridge frame stalled while journal append is in flight")
	}
	select {
	case <-secondDone:
	case <-time.After(time.Second):
		t.Fatal("following bridge frame did not complete while journal append is in flight")
	}

	release()
	var result *mcpserver.PollResult
	require.Eventually(t, func() bool {
		polled, pollErr := ing.Poll(t.Context(), req)
		if pollErr != nil || polled == nil || len(polled.Events) < 2 {
			return false
		}
		result = polled
		return true
	}, 3*time.Second, 5*time.Millisecond)
	ids := make([]string, 0, len(result.Events))
	for _, event := range result.Events {
		ids = append(ids, event.EventID)
	}
	require.Contains(t, ids, "qc-drain-begin")
	require.Contains(t, ids, "qc-drain-next")
}

type shutdown272GatedJournal struct {
	*mcpjournal.MemoryJournal
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (j *shutdown272GatedJournal) Append(ctx context.Context, req *mcpjournal.AppendReq) (*mcpjournal.AppendResp, error) {
	j.once.Do(func() { close(j.started) })
	select {
	case <-j.release:
		return j.MemoryJournal.Append(ctx, req)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestQC272ShutdownSEPDoesNotReportBusyWorkerAsIdle(t *testing.T) {
	ing := mcpserver.NewEventIngestor(mcpserver.EventIngestorOptions{Journal: mcpjournal.NewMemoryJournal()})
	srv := &Server{hub: NewWSHub(8), mcpEvents: ing}
	kinds := []struct {
		kind       string
		eventID    string
		wantSlots  float64
		allowSlots bool
	}{
		{kind: registry.WorkerEventShutdownRequested, eventID: "qc-busy-request", wantSlots: 1, allowSlots: true},
		{kind: registry.WorkerEventShutdownCompleted, eventID: "qc-busy-complete", wantSlots: 0, allowSlots: true},
	}
	cursors := make(map[string]string, len(kinds))
	for _, tc := range kinds {
		name := "sofa.worker." + tc.kind
		boot, err := ing.Poll(t.Context(), mcpserver.PollRequest{Name: name})
		require.NoError(t, err)
		cursors[name] = boot.Cursor
	}
	activeTasks := []registry.ShutdownTaskRef{{
		TaskID: "task-12", Generation: 1, Attempt: 1, LeaseID: "lease-12", LeaseKey: "key-12",
	}}
	for _, tc := range kinds {
		raw, err := json.Marshal(registry.WorkerShutdownEvent{
			EventID:     tc.eventID,
			Kind:        tc.kind,
			ProcessID:   "worker-12",
			AppID:       "nib-worker",
			Timestamp:   time.Now().UTC(),
			ActiveTasks: activeTasks,
		})
		require.NoError(t, err)
		srv.consumeNibClientFrame(nibclient.WSEvent{Topic: registry.DefaultWorkerEventsTopic, Type: tc.kind, Payload: raw})
	}
	for _, tc := range kinds {
		t.Run(tc.kind, func(t *testing.T) {
			name := "sofa.worker." + tc.kind
			cursor := cursors[name]
			req := mcpserver.PollRequest{Name: name, Cursor: &cursor}
			var result *mcpserver.PollResult
			require.Eventually(t, func() bool {
				polled, err := ing.Poll(t.Context(), req)
				if err != nil || polled == nil || len(polled.Events) != 1 {
					return false
				}
				result = polled
				return true
			}, 2*time.Second, 5*time.Millisecond)
			event := result.Events[0]
			require.Equal(t, name, event.Name)
			require.Equal(t, tc.eventID, event.EventID)
			var data map[string]any
			require.NoError(t, json.Unmarshal(event.Data, &data))
			require.Equal(t, "worker-12", data["process_id"])
			require.Equal(t, tc.eventID, data["event_id"])
			if slots, exists := data["active_slots"]; exists {
				require.True(t, tc.allowSlots)
				require.Equal(t, tc.wantSlots, slots, "shutdown event reported an untruthful active_slots count")
			}
		})
	}
}

func shutdown272WaitForEvents(t *testing.T, public http.Handler, name string, cursor *string, want int) {
	t.Helper()
	require.Eventually(t, func() bool {
		body, err := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      272,
			"method":  "events/poll",
			"params":  map[string]any{"name": name, "cursor": cursor},
		})
		if err != nil {
			return false
		}
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/mcp", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		w := httptest.NewRecorder()
		public.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			return false
		}
		var response shutdown272RPCResponse
		if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
			return false
		}
		if len(response.Error) > 0 && string(response.Error) != "null" {
			return false
		}
		var result mcpserver.PollResult
		if err := json.Unmarshal(response.Result, &result); err != nil {
			return false
		}
		return len(result.Events) >= want
	}, 3*time.Second, 5*time.Millisecond)
}

func shutdown272Poll(t *testing.T, public http.Handler, name string, cursor *string, args map[string]string) shutdown272RPCResponse {
	t.Helper()
	params := map[string]any{"name": name, "cursor": cursor}
	if args != nil {
		params["arguments"] = args
	}
	return shutdown272EventRPC(t, public, "events/poll", params)
}

func shutdown272EventRPC(t *testing.T, public http.Handler, method string, params map[string]any) shutdown272RPCResponse {
	t.Helper()
	const requestID = 272
	message := map[string]any{"jsonrpc": "2.0", "id": requestID, "method": method}
	if params != nil {
		message["params"] = params
	}
	body, err := json.Marshal(message)
	require.NoError(t, err)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/mcp", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	w := httptest.NewRecorder()
	public.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, "%s: %s", method, w.Body.String())
	var response shutdown272RPCResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response), "%s: %s", method, w.Body.String())
	require.Equal(t, "2.0", response.Version)
	require.Equal(t, requestID, response.ID)
	return response
}
