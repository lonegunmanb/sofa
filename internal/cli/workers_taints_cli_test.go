package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/cli"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fleetWorker is the mutable state the fake serves through GET /api/v1/workers.
type fleetWorker struct {
	ProcessID      string
	Status         string
	Taints         []string
	ActiveSlots    int
	MaxConcurrency int
}

// fleetWrite is one observed taint mutation, recorded so tests can pin the REST verb and body.
type fleetWrite struct {
	Method string
	Path   string
	Body   map[string]any
}

// fleetFake is a server double exposing the taint REST surface shipped by slice 148 plus the
// SEP-3415 /mcp transport `wait-idle` and `events watch` speak. onStream runs after the fake has
// replayed the journal from the requested cursor, so a test can script the events that settle a
// drain wait.
type fleetFake struct {
	server *httptest.Server

	mu      sync.Mutex
	order   []string
	workers map[string]*fleetWorker
	journal []fakeEvent
	calls   []fakeCall
	writes  []fleetWrite
	reads   int

	onStream func(w http.ResponseWriter, r *http.Request, f *fleetFake)
}

func newFleetFake(t *testing.T, workers ...fleetWorker) *fleetFake {
	t.Helper()
	f := &fleetFake{workers: map[string]*fleetWorker{}}
	for _, worker := range workers {
		worker := worker
		if worker.Status == "" {
			worker.Status = "HEALTHY"
		}
		if worker.MaxConcurrency == 0 {
			worker.MaxConcurrency = 8
		}
		if worker.Taints == nil {
			worker.Taints = []string{}
		}
		f.order = append(f.order, worker.ProcessID)
		f.workers[worker.ProcessID] = &worker
	}
	f.server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fleetFake) addr() string { return f.server.URL }

func (f *fleetFake) setWorker(processID string, mutate func(*fleetWorker)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if worker, ok := f.workers[processID]; ok {
		mutate(worker)
		worker.Taints = sortedCopy(worker.Taints)
	}
}

// emit appends one journal entry and returns its cursor.
func (f *fleetFake) emit(name string, data map[string]any) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	seq := len(f.journal) + 1
	cursor := "v1:ep:" + strconv.Itoa(seq)
	f.journal = append(f.journal, fakeEvent{
		id:     "evt_" + strconv.Itoa(seq),
		name:   name,
		cursor: cursor,
		data:   data,
	})
	return cursor
}

func (f *fleetFake) record(call fakeCall) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call)
}

func (f *fleetFake) observed() []fakeCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeCall(nil), f.calls...)
}

func (f *fleetFake) callsOf(kind string) []fakeCall {
	var out []fakeCall
	for _, call := range f.observed() {
		if call.Kind == kind {
			out = append(out, call)
		}
	}
	return out
}

func (f *fleetFake) snapshotCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads
}

// awaitReads blocks until the fake has served atLeast workers snapshots, which pins the
// reconciliation read that follows an event the script just emitted.
func (f *fleetFake) awaitReads(t *testing.T, atLeast int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if f.snapshotCount() >= atLeast {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Errorf("timed out waiting for %d workers snapshot reads (have %d)", atLeast, f.snapshotCount())
}

func (f *fleetFake) writesOf() []fleetWrite {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fleetWrite(nil), f.writes...)
}

func (f *fleetFake) serve(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/api/v1/workers":
		f.serveWorkers(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/v1/workers/") && strings.HasSuffix(r.URL.Path, "/taints"):
		f.serveTaints(w, r)
	case r.URL.Path == "/mcp":
		f.serveMCP(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (f *fleetFake) serveWorkers(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.reads++
	workers := make([]any, 0, len(f.order))
	for _, processID := range f.order {
		worker := f.workers[processID]
		workers = append(workers, map[string]any{
			"process_id": worker.ProcessID,
			"app_id":     "sofa-worker",
			"status":     worker.Status,
			"attributes": map[string]string{"os": "linux", "hostname": worker.ProcessID + "-host"},
			"resources": map[string]any{
				"active_slots":    worker.ActiveSlots,
				"max_concurrency": worker.MaxConcurrency,
			},
			"active_leases": []any{},
			"devices":       []any{},
			"taints":        append([]string{}, worker.Taints...),
		})
	}
	f.mu.Unlock()

	f.record(fakeCall{Kind: "snapshot", Headers: r.Header.Clone(), Query: r.URL.Query()})

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"workers":             workers,
		"pending_queue_depth": 0,
		"pending_claims":      []any{},
	})
}

func (f *fleetFake) serveTaints(w http.ResponseWriter, r *http.Request) {
	processID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/v1/workers/"), "/taints")

	var body map[string]any
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&body)
	}

	f.mu.Lock()
	f.writes = append(f.writes, fleetWrite{Method: r.Method, Path: r.URL.Path, Body: body})
	worker, found := f.workers[processID]
	if !found {
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"worker not found"}`))
		return
	}
	previous := append([]string{}, worker.Taints...)
	switch r.Method {
	case http.MethodPut:
		worker.Taints = stringSlice(body["taints"])
	case http.MethodPatch:
		worker.Taints = applyTaints(worker.Taints, stringSlice(body["add"]), stringSlice(body["remove"]))
	default:
		f.mu.Unlock()
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	worker.Taints = sortedCopy(worker.Taints)
	response := map[string]any{
		"process_id":      worker.ProcessID,
		"status":          worker.Status,
		"taints":          append([]string{}, worker.Taints...),
		"previous_taints": previous,
		"active_slots":    worker.ActiveSlots,
		"max_concurrency": worker.MaxConcurrency,
		"drained":         worker.Status != "DEAD" && worker.ActiveSlots == 0 && len(worker.Taints) > 0,
	}
	f.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(response)
}

func stringSlice(raw any) []string {
	items, ok := raw.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		if value, ok := item.(string); ok {
			out = append(out, value)
		}
	}
	return out
}

func applyTaints(current, add, remove []string) []string {
	set := map[string]struct{}{}
	for _, token := range current {
		set[token] = struct{}{}
	}
	for _, token := range add {
		set[token] = struct{}{}
	}
	for _, token := range remove {
		delete(set, token)
	}
	out := make([]string, 0, len(set))
	for token := range set {
		out = append(out, token)
	}
	return out
}

func sortedCopy(tokens []string) []string {
	out := append([]string{}, tokens...)
	sort.Strings(out)
	return out
}

func (f *fleetFake) serveMCP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params map[string]any  `json:"params"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	f.record(fakeCall{Kind: req.Method, Method: req.Method, Params: req.Params, Headers: r.Header.Clone()})

	switch req.Method {
	case "events/poll":
		result := map[string]any{"resultType": "complete", "events": []any{}, "cursor": f.tailCursor()}
		cursor, _ := req.Params["cursor"].(string)
		if strings.TrimSpace(cursor) != "" {
			events, next, hasMore := f.page(cursor, 1)
			result["events"] = events
			result["cursor"] = next
			result["hasMore"] = hasMore
		}
		writeFakeRPC(w, req.ID, result)
	case "events/stream":
		cursor, _ := req.Params["cursor"].(string)
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		events, next, _ := f.page(cursor, 64)
		for _, event := range events {
			data, _ := event["data"].(map[string]any)
			sseEventFrame(w, event["eventId"].(string), event["name"].(string),
				event["cursor"].(string), data)
		}
		sseActiveFrame(w, next, false)
		if f.onStream != nil {
			f.onStream(w, r, f)
		}
		blockUntilDisconnect(r)
	default:
		http.Error(w, "method not found", http.StatusNotFound)
	}
}

func (f *fleetFake) tailCursor() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.journal) == 0 {
		return "v1:ep:0"
	}
	return f.journal[len(f.journal)-1].cursor
}

func (f *fleetFake) page(cursor string, max int) ([]map[string]any, string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]map[string]any, 0, max)
	next := cursor
	for _, event := range f.journal {
		if cursorSeq(event.cursor) <= cursorSeq(cursor) {
			continue
		}
		if len(out) >= max {
			return out, next, true
		}
		out = append(out, map[string]any{
			"eventId":   event.id,
			"name":      event.name,
			"timestamp": time.Now().UTC().Format(time.RFC3339Nano),
			"cursor":    event.cursor,
			"data":      event.data,
		})
		next = event.cursor
	}
	return out, next, false
}

func runFleetCLI(t *testing.T, fake *fleetFake, stdin string, args ...string) (int, string, string) {
	t.Helper()
	return runFleetCLICtx(t, context.Background(), fake, stdin, args...)
}

func runFleetCLICtx(
	t *testing.T,
	ctx context.Context,
	fake *fleetFake,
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

func TestCLIWorkersTaintAndUntaintRESTVerbs(t *testing.T) {
	t.Parallel()

	newTainted := func(t *testing.T) *fleetFake {
		return newFleetFake(t, fleetWorker{ProcessID: "w1", ActiveSlots: 2})
	}

	t.Run("taint adds with PATCH and sorts the tokens", func(t *testing.T) {
		t.Parallel()
		fake := newTainted(t)

		code, stdout, stderr := runFleetCLI(t, fake, "", "workers", "taint", "w1", "upgrading,canary")
		require.Equal(t, cli.ExitSuccess, code, stderr)

		writes := fake.writesOf()
		require.Len(t, writes, 1)
		assert.Equal(t, http.MethodPatch, writes[0].Method)
		assert.Equal(t, "/api/v1/workers/w1/taints", writes[0].Path)
		assert.Equal(t, []any{"canary", "upgrading"}, writes[0].Body["add"])
		assert.NotContains(t, writes[0].Body, "remove")

		line := singleLine(t, stdout)
		assert.Contains(t, line, "w1")
		assert.Contains(t, line, "taints=canary,upgrading")
		assert.Contains(t, line, "active_slots=2")
	})

	t.Run("taint --replace sets the whole set with PUT", func(t *testing.T) {
		t.Parallel()
		fake := newTainted(t)

		code, _, stderr := runFleetCLI(t, fake, "", "workers", "taint", "w1", "upgrading", "canary", "--replace")
		require.Equal(t, cli.ExitSuccess, code, stderr)

		writes := fake.writesOf()
		require.Len(t, writes, 1)
		assert.Equal(t, http.MethodPut, writes[0].Method)
		assert.Equal(t, []any{"canary", "upgrading"}, writes[0].Body["taints"])
	})

	t.Run("taint --json prints one compact document", func(t *testing.T) {
		t.Parallel()
		fake := newTainted(t)

		code, stdout, stderr := runFleetCLI(t, fake, "", "workers", "taint", "w1", "upgrading", "--json")
		require.Equal(t, cli.ExitSuccess, code, stderr)

		payload := decodeLine(t, singleLine(t, stdout))
		assert.Equal(t, "w1", payload["process_id"])
		assert.Equal(t, "HEALTHY", payload["status"])
		assert.Equal(t, []any{"upgrading"}, payload["taints"])
		assert.EqualValues(t, 2, payload["active_slots"])
	})

	t.Run("untaint with named tokens removes with PATCH", func(t *testing.T) {
		t.Parallel()
		fake := newFleetFake(t, fleetWorker{ProcessID: "w1", Taints: []string{"canary", "upgrading"}})

		code, _, stderr := runFleetCLI(t, fake, "", "workers", "untaint", "w1", "canary")
		require.Equal(t, cli.ExitSuccess, code, stderr)

		writes := fake.writesOf()
		require.Len(t, writes, 1)
		assert.Equal(t, http.MethodPatch, writes[0].Method)
		assert.Equal(t, []any{"canary"}, writes[0].Body["remove"])
		assert.NotContains(t, writes[0].Body, "add")
	})

	t.Run("untaint --all clears with PUT", func(t *testing.T) {
		t.Parallel()
		fake := newFleetFake(t, fleetWorker{ProcessID: "w1", Taints: []string{"canary", "upgrading"}})

		code, _, stderr := runFleetCLI(t, fake, "", "workers", "untaint", "w1", "--all")
		require.Equal(t, cli.ExitSuccess, code, stderr)

		writes := fake.writesOf()
		require.Len(t, writes, 1)
		assert.Equal(t, http.MethodPut, writes[0].Method)
		assert.Equal(t, []any{}, writes[0].Body["taints"])
	})

	t.Run("untaint rejects --all combined with positional tokens", func(t *testing.T) {
		t.Parallel()
		fake := newTainted(t)

		code, stdout, _ := runFleetCLI(t, fake, "", "workers", "untaint", "w1", "canary", "--all")
		assert.Equal(t, cli.ExitUsage, code)
		assert.Empty(t, stdout)
		assert.Empty(t, fake.writesOf(), "usage validation must precede any request")
	})

	t.Run("untaint with neither tokens nor --all is a usage error", func(t *testing.T) {
		t.Parallel()
		fake := newTainted(t)

		code, _, _ := runFleetCLI(t, fake, "", "workers", "untaint", "w1")
		assert.Equal(t, cli.ExitUsage, code)
		assert.Empty(t, fake.writesOf())
	})

	t.Run("invalid taint token exits 2 without a request", func(t *testing.T) {
		t.Parallel()
		fake := newTainted(t)

		code, stdout, _ := runFleetCLI(t, fake, "", "workers", "taint", "w1", "bad taint")
		assert.Equal(t, cli.ExitUsage, code)
		assert.Empty(t, stdout)
		assert.Empty(t, fake.writesOf())
	})

	t.Run("taint requires at least one token", func(t *testing.T) {
		t.Parallel()
		fake := newTainted(t)

		code, _, _ := runFleetCLI(t, fake, "", "workers", "taint", "w1")
		assert.Equal(t, cli.ExitUsage, code)
		assert.Empty(t, fake.writesOf())
	})

	t.Run("server rejection is an ordinary failure", func(t *testing.T) {
		t.Parallel()
		fake := newTainted(t)

		code, stdout, stderr := runFleetCLI(t, fake, "", "workers", "taint", "missing", "upgrading")
		assert.Equal(t, cli.ExitFailure, code)
		assert.Empty(t, stdout)
		assert.Contains(t, stderr, "404")
	})
}

// TestCLIWorkersWaitIdleSubscribeBeforeSnapshotOrdering pins the linearizable protocol: the journal
// tail is anchored before the authoritative snapshot is read, and the subscription never carries
// `tainted_only` (which would filter `sofa.worker.taints_cleared` away).
func TestCLIWorkersWaitIdleSubscribeBeforeSnapshotOrdering(t *testing.T) {
	t.Parallel()
	fake := newFleetFake(t, fleetWorker{ProcessID: "w1", Taints: []string{"upgrading"}})

	code, stdout, stderr := runFleetCLI(t, fake, "", "workers", "wait-idle", "w1")
	require.Equal(t, cli.ExitSuccess, code, stderr)

	observed := fake.observed()
	require.GreaterOrEqual(t, len(observed), 2)
	assert.Equal(t, "events/poll", observed[0].Kind, "the tail anchor must be the first call")
	assert.Equal(t, "snapshot", observed[1].Kind, "the snapshot must be read after the anchor")

	payload := decodeLine(t, singleLine(t, stdout))
	assert.Equal(t, "w1", payload["process_id"])
	assert.Equal(t, "HEALTHY", payload["status"])
	assert.Equal(t, []any{"upgrading"}, payload["taints"])
	assert.EqualValues(t, 0, payload["active_slots"])
	assert.Equal(t, true, payload["drained"])
	assert.Equal(t, true, payload["settled"])

	polls := fake.callsOf("events/poll")
	require.Len(t, polls, 1)
	assert.Equal(t, "sofa.control.event", polls[0].Params["name"])
	assert.Nil(t, polls[0].Params["cursor"], "the tail anchor must send cursor: null")
	arguments, ok := polls[0].Params["arguments"].(map[string]any)
	require.True(t, ok, "arguments: %v", polls[0].Params)
	assert.Equal(t, "w1", arguments["process_id"])
	assert.Equal(t, []any{"sofa.worker.drained", "sofa.worker.taints_cleared", "sofa.worker.liveness_changed"},
		arguments["event_names"])
	assert.NotContains(t, arguments, "tainted_only",
		"tainted_only would filter taints_cleared out of the wait subscription")

	snapshots := fake.callsOf("snapshot")
	require.Len(t, snapshots, 1)
	assert.Equal(t, "true", snapshots[0].Query.Get("include_dead"))
	assert.Contains(t, snapshots[0].Headers.Get("Cache-Control"), "no-cache",
		"the drain snapshot must bypass the projection cache")
	assert.Empty(t, fake.callsOf("events/stream"), "an already idle machine must not open a stream")
}

func TestCLIWorkersWaitIdleNotFound(t *testing.T) {
	t.Parallel()
	fake := newFleetFake(t, fleetWorker{ProcessID: "other", ActiveSlots: 1})

	code, stdout, _ := runFleetCLI(t, fake, "", "workers", "wait-idle", "w1")

	assert.Equal(t, cli.ExitFailure, code)
	assert.Equal(t, `{"process_id":"w1","settled":false,"aborted_reason":"not_found"}`, singleLine(t, stdout))
}

func TestCLIWorkersTaintWaitDrainsOnEvent(t *testing.T) {
	t.Parallel()
	fake := newFleetFake(t, fleetWorker{ProcessID: "w1", ActiveSlots: 1})
	fake.onStream = func(w http.ResponseWriter, r *http.Request, f *fleetFake) {
		f.setWorker("w1", func(worker *fleetWorker) { worker.ActiveSlots = 0 })
		cursor := f.emit("sofa.worker.drained", map[string]any{
			"process_id": "w1", "reason": "tasks_completed", "active_slots": 0,
		})
		sseEventFrame(w, "evt_drained", "sofa.worker.drained", cursor,
			map[string]any{"process_id": "w1", "active_slots": 0})
		sseActiveFrame(w, cursor, false)
	}

	code, stdout, stderr := runFleetCLI(t, fake, "", "workers", "taint", "w1", "upgrading", "--wait")

	require.Equal(t, cli.ExitSuccess, code, stderr)
	payload := decodeLine(t, singleLine(t, stdout))
	assert.Equal(t, "w1", payload["process_id"])
	assert.Equal(t, []any{"upgrading"}, payload["taints"])
	assert.EqualValues(t, 0, payload["active_slots"])
	assert.Equal(t, true, payload["drained"])
	assert.Equal(t, true, payload["settled"])

	writes := fake.writesOf()
	require.Len(t, writes, 1)
	assert.Equal(t, http.MethodPatch, writes[0].Method)
	assert.Equal(t, []any{"upgrading"}, writes[0].Body["add"])
}

func TestCLIWorkersWaitIdleConcurrentClearAborts(t *testing.T) {
	t.Parallel()

	t.Run("already untainted before start exits 3", func(t *testing.T) {
		t.Parallel()
		fake := newFleetFake(t, fleetWorker{ProcessID: "w1", ActiveSlots: 1})

		code, stdout, _ := runFleetCLI(t, fake, "", "workers", "wait-idle", "w1")

		assert.Equal(t, cli.ExitTaintsCleared, code)
		assert.Equal(t, `{"process_id":"w1","status":"HEALTHY","taints":[],"active_slots":1,"settled":false,`+
			`"aborted_reason":"taints_cleared"}`, singleLine(t, stdout))
	})

	t.Run("--allow-untainted waits for the drain instead", func(t *testing.T) {
		t.Parallel()
		fake := newFleetFake(t, fleetWorker{ProcessID: "w1", ActiveSlots: 1})
		fake.onStream = func(w http.ResponseWriter, r *http.Request, f *fleetFake) {
			f.setWorker("w1", func(worker *fleetWorker) { worker.ActiveSlots = 0 })
			cursor := f.emit("sofa.worker.drained", map[string]any{"process_id": "w1", "active_slots": 0})
			sseEventFrame(w, "evt_drained", "sofa.worker.drained", cursor,
				map[string]any{"process_id": "w1", "active_slots": 0})
			sseActiveFrame(w, cursor, false)
		}

		code, stdout, stderr := runFleetCLI(t, fake, "", "workers", "wait-idle", "w1", "--allow-untainted")

		require.Equal(t, cli.ExitSuccess, code, stderr)
		payload := decodeLine(t, singleLine(t, stdout))
		assert.Equal(t, true, payload["settled"])
		assert.Equal(t, []any{}, payload["taints"])
		assert.Equal(t, false, payload["drained"])
	})

	t.Run("taints_cleared while waiting exits 3", func(t *testing.T) {
		t.Parallel()
		fake := newFleetFake(t, fleetWorker{
			ProcessID: "w1", ActiveSlots: 1, Taints: []string{"upgrading"}})
		fake.onStream = func(w http.ResponseWriter, r *http.Request, f *fleetFake) {
			f.setWorker("w1", func(worker *fleetWorker) { worker.Taints = []string{} })
			cursor := f.emit("sofa.worker.taints_cleared", map[string]any{
				"process_id": "w1", "previous_taints": []string{"upgrading"}, "taints": []string{},
			})
			sseEventFrame(w, "evt_cleared", "sofa.worker.taints_cleared", cursor,
				map[string]any{"process_id": "w1", "taints": []string{}})
			sseActiveFrame(w, cursor, false)
		}

		code, stdout, _ := runFleetCLI(t, fake, "", "workers", "wait-idle", "w1")

		assert.Equal(t, cli.ExitTaintsCleared, code)
		payload := decodeLine(t, singleLine(t, stdout))
		assert.Equal(t, "w1", payload["process_id"])
		assert.Equal(t, "taints_cleared", payload["aborted_reason"])
		assert.Equal(t, false, payload["settled"])
		assert.Equal(t, []any{}, payload["taints"])
	})
}

func TestCLIWorkersWaitIdleSuspectBusyThenDead(t *testing.T) {
	t.Parallel()

	t.Run("SUSPECT keeps waiting and a reoccupied slot keeps waiting", func(t *testing.T) {
		t.Parallel()
		fake := newFleetFake(t, fleetWorker{
			ProcessID: "w1", ActiveSlots: 1, Taints: []string{"upgrading"}})
		fake.onStream = func(w http.ResponseWriter, r *http.Request, f *fleetFake) {
			cursor := f.emit("sofa.worker.liveness_changed", map[string]any{
				"process_id": "w1", "status": "SUSPECT", "prev_status": "HEALTHY",
			})
			sseEventFrame(w, "evt_suspect", "sofa.worker.liveness_changed", cursor,
				map[string]any{"process_id": "w1", "status": "SUSPECT"})

			// First drained edge: the snapshot review still sees a busy machine, because a new
			// tolerating task already re-occupied the slot.
			cursor = f.emit("sofa.worker.drained", map[string]any{"process_id": "w1", "active_slots": 0})
			sseEventFrame(w, "evt_drain_1", "sofa.worker.drained", cursor,
				map[string]any{"process_id": "w1", "active_slots": 0})
			f.awaitReads(t, 2)

			f.setWorker("w1", func(worker *fleetWorker) { worker.ActiveSlots = 0 })
			cursor = f.emit("sofa.worker.drained", map[string]any{"process_id": "w1", "active_slots": 0})
			sseEventFrame(w, "evt_drain_2", "sofa.worker.drained", cursor,
				map[string]any{"process_id": "w1", "active_slots": 0})
			sseActiveFrame(w, cursor, false)
		}

		code, stdout, stderr := runFleetCLI(t, fake, "", "workers", "wait-idle", "w1")

		require.Equal(t, cli.ExitSuccess, code, stderr)
		payload := decodeLine(t, singleLine(t, stdout))
		assert.Equal(t, true, payload["settled"])
		assert.EqualValues(t, 0, payload["active_slots"])
		assert.GreaterOrEqual(t, fake.snapshotCount(), 3,
			"a busy reconciliation must re-read the snapshot instead of settling")
	})

	t.Run("DEAD aborts with exit 1", func(t *testing.T) {
		t.Parallel()
		fake := newFleetFake(t, fleetWorker{
			ProcessID: "w1", ActiveSlots: 1, Taints: []string{"upgrading"}})
		fake.onStream = func(w http.ResponseWriter, r *http.Request, f *fleetFake) {
			cursor := f.emit("sofa.worker.liveness_changed", map[string]any{
				"process_id": "w1", "status": "DEAD", "prev_status": "HEALTHY",
			})
			sseEventFrame(w, "evt_dead", "sofa.worker.liveness_changed", cursor,
				map[string]any{"process_id": "w1", "status": "DEAD", "prev_status": "HEALTHY"})
			sseActiveFrame(w, cursor, false)
		}

		code, stdout, _ := runFleetCLI(t, fake, "", "workers", "wait-idle", "w1")

		assert.Equal(t, cli.ExitFailure, code)
		payload := decodeLine(t, singleLine(t, stdout))
		assert.Equal(t, "worker_dead", payload["aborted_reason"])
		assert.Equal(t, false, payload["settled"])
	})
}

func TestCLIWorkersWaitIdleTimeout(t *testing.T) {
	t.Parallel()
	fake := newFleetFake(t, fleetWorker{
		ProcessID: "w1", ActiveSlots: 1, Taints: []string{"upgrading"}})

	code, stdout, _ := runFleetCLI(t, fake, "", "workers", "wait-idle", "w1", "--timeout", "120ms")

	assert.Equal(t, cli.ExitTimeout, code)
	assert.Equal(t, `{"process_id":"w1","settled":false,"aborted_reason":"timeout"}`, singleLine(t, stdout))
}

func TestCLIWorkersWaitIdleReadsStdinProcessID(t *testing.T) {
	t.Parallel()

	t.Run("plain process id", func(t *testing.T) {
		t.Parallel()
		fake := newFleetFake(t, fleetWorker{ProcessID: "w1", Taints: []string{"upgrading"}})

		code, stdout, stderr := runFleetCLI(t, fake, "w1\n", "workers", "wait-idle")

		require.Equal(t, cli.ExitSuccess, code, stderr)
		assert.Equal(t, "w1", decodeLine(t, singleLine(t, stdout))["process_id"])
	})

	t.Run("json document from taint --json", func(t *testing.T) {
		t.Parallel()
		fake := newFleetFake(t, fleetWorker{ProcessID: "w1", Taints: []string{"upgrading"}})

		code, stdout, stderr := runFleetCLI(t, fake,
			`{"process_id":"w1","status":"HEALTHY","taints":["upgrading"],"active_slots":0}`+"\n",
			"workers", "wait-idle")

		require.Equal(t, cli.ExitSuccess, code, stderr)
		assert.Equal(t, "w1", decodeLine(t, singleLine(t, stdout))["process_id"])
	})

	t.Run("missing id is a usage error", func(t *testing.T) {
		t.Parallel()
		fake := newFleetFake(t)

		code, _, _ := runFleetCLI(t, fake, "", "workers", "wait-idle")
		assert.Equal(t, cli.ExitUsage, code)
		assert.Empty(t, fake.observed())
	})
}

// TestCLIEventsWatchWorkerTaintedOnly covers the two new worker-scoped watch filters and proves all
// four worker lifecycle names are accepted by the --event whitelist.
func TestCLIEventsWatchWorkerTaintedOnly(t *testing.T) {
	t.Parallel()

	t.Run("single worker event with both filters", func(t *testing.T) {
		t.Parallel()
		fake := newFleetFake(t)
		fake.emit("sofa.worker.drained", map[string]any{"process_id": "w1", "active_slots": 0})

		code, stdout, stderr := runFleetCLI(t, fake, "",
			"events", "watch", "--event", "sofa.worker.drained",
			"--worker", "w1", "--tainted-only", "--once")

		require.Equal(t, cli.ExitSuccess, code, stderr)
		payload := decodeLine(t, singleLine(t, stdout))
		assert.Equal(t, "sofa.worker.drained", payload["name"])
		assert.Equal(t, "w1", payload["data"].(map[string]any)["process_id"])

		streams := fake.callsOf("events/stream")
		require.Len(t, streams, 1)
		assert.Equal(t, "sofa.worker.drained", streams[0].Params["name"])
		arguments, ok := streams[0].Params["arguments"].(map[string]any)
		require.True(t, ok, "arguments: %v", streams[0].Params)
		assert.Equal(t, "w1", arguments["process_id"])
		assert.Equal(t, true, arguments["tainted_only"])
	})

	t.Run("all four worker event names are accepted", func(t *testing.T) {
		t.Parallel()
		fake := newFleetFake(t)
		fake.emit("sofa.worker.task_started", map[string]any{"process_id": "w1"})

		code, stdout, stderr := runFleetCLI(t, fake, "",
			"events", "watch",
			"--event", "sofa.worker.task_started",
			"--event", "sofa.worker.drained",
			"--event", "sofa.worker.taints_cleared",
			"--event", "sofa.worker.liveness_changed",
			"--once")

		require.Equal(t, cli.ExitSuccess, code, stderr)
		assert.Equal(t, "sofa.worker.task_started", decodeLine(t, singleLine(t, stdout))["name"])

		streams := fake.callsOf("events/stream")
		require.Len(t, streams, 1)
		assert.Equal(t, "sofa.control.event", streams[0].Params["name"])
		arguments, ok := streams[0].Params["arguments"].(map[string]any)
		require.True(t, ok, "arguments: %v", streams[0].Params)
		assert.Equal(t, []any{
			"sofa.worker.task_started",
			"sofa.worker.drained",
			"sofa.worker.taints_cleared",
			"sofa.worker.liveness_changed",
		}, arguments["event_names"])
	})

	t.Run("empty --worker is a usage error", func(t *testing.T) {
		t.Parallel()
		fake := newFleetFake(t)

		code, _, _ := runFleetCLI(t, fake, "", "events", "watch", "--event", "sofa.worker.drained", "--worker=", "--once")
		assert.Equal(t, cli.ExitUsage, code)
		assert.Empty(t, fake.observed())
	})

	t.Run("--worker with a non-worker event is a usage error", func(t *testing.T) {
		t.Parallel()
		fake := newFleetFake(t)

		code, _, _ := runFleetCLI(t, fake, "",
			"events", "watch", "--event", "sofa.run.state_changed", "--worker", "w1", "--once")
		assert.Equal(t, cli.ExitUsage, code)
		assert.Empty(t, fake.observed())
	})
}
