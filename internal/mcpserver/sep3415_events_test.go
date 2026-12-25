package mcpserver_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/mcpjournal"
	"github.com/lonegunmanb/sofa/internal/mcpserver"
	"github.com/lonegunmanb/sofa/internal/server"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
)

// ---------------------------------------------------------------------------
// RED test 2: zero-intrusion state-diff ingestion
// ---------------------------------------------------------------------------

func newTestIngestor(t *testing.T) (*mcpserver.EventIngestor, func() time.Time) {
	t.Helper()
	now := time.Date(2026, 7, 28, 10, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	// The journal must share the ingestor's clock: retention is 72h, so a journal on the wall clock
	// would treat every record produced by a fixed-clock ingestor as expired.
	journal := mcpjournal.NewMemoryJournal()
	journal.SetClock(clock)
	ing := mcpserver.NewEventIngestor(mcpserver.EventIngestorOptions{
		Journal: journal,
		Now:     clock,
	})
	return ing, func() time.Time { return now }
}

// pollAll replays every retained occurrence of one event name. A nil cursor means "start at the
// tail" per SEP-3415, so the helper first bootstraps to learn the journal epoch and then replays
// from sequence 0 of that same epoch.
func pollAll(t *testing.T, ing *mcpserver.EventIngestor, name string, args map[string]any) *mcpserver.PollResult {
	t.Helper()
	boot, err := ing.Poll(context.Background(), mcpserver.PollRequest{Name: name, Arguments: args, MaxEvents: 500})
	require.NoError(t, err)
	parts, err := mcpjournal.DecodeCursor(boot.Cursor)
	require.NoError(t, err)
	cursor := mcpjournal.EncodeCursor(parts.Epoch, 0)
	res, err := ing.Poll(context.Background(), mcpserver.PollRequest{
		Name:      name,
		Arguments: args,
		Cursor:    &cursor,
		MaxEvents: 500,
	})
	require.NoError(t, err)
	return res
}

// eventsHeaders authenticates the hand-rolled events/* requests the same way the SDK client does.
func eventsHeaders(extra map[string]string) map[string]string {
	headers := map[string]string{"Authorization": "Bearer " + mcpTestToken}
	for key, value := range extra {
		headers[key] = value
	}
	return headers
}

func eventNames(events []mcpserver.EventOccurrence) []string {
	names := make([]string, 0, len(events))
	for _, ev := range events {
		names = append(names, ev.Name)
	}
	return names
}

func eventData(t *testing.T, ev mcpserver.EventOccurrence) map[string]any {
	t.Helper()
	var out map[string]any
	require.NoError(t, json.Unmarshal(ev.Data, &out))
	return out
}

func TestEventIngestor_StateDiffBoardReplyAndCapacityCooldown(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ing, now := newTestIngestor(t)

	running := mcpserver.RunObservation{
		RunID:     "run_1",
		Namespace: "ns-1",
		Status:    "RUNNING",
		PlanSHA:   "sha-1",
		Nodes:     []mcpserver.NodeObservation{{NodeAddr: "worker.alpha", Status: "RUNNING", Epoch: 1}},
	}
	require.NoError(t, ing.ObserveRun(ctx, running))
	require.Empty(t, pollAll(t, ing, "sofa.control.event", nil).Events, "the first observation is a baseline")

	waiting := mcpserver.RunObservation{
		RunID:     "run_1",
		Namespace: "ns-1",
		Status:    "WAITING_HUMAN",
		PlanSHA:   "sha-1",
		Nodes:     []mcpserver.NodeObservation{{NodeAddr: "worker.alpha", Status: "FAILED", Epoch: 1, ReworkCount: 0, QCOpenBlockers: 2}},
		Decisions: []mcpserver.DecisionObservation{{
			CardID:    "card_1",
			NodeAddr:  "worker.alpha",
			Kind:      "qc_rework",
			Category:  "quality",
			Tags:      []string{"qc"},
			HasWidget: true,
			Status:    "PENDING",
			// These fields exist on the projection but must never reach the event payload.
			Question:   "should we ship?",
			Context:    "long private context",
			WidgetHTML: "<html>secret</html>",
		}},
	}
	require.NoError(t, ing.ObserveRun(ctx, waiting))

	resumed := waiting
	resumed.Status = "RUNNING"
	resumed.Nodes = []mcpserver.NodeObservation{{NodeAddr: "worker.alpha", Status: "RUNNING", Epoch: 2, ReworkCount: 1}}
	require.NoError(t, ing.ObserveRun(ctx, resumed))

	succeeded := resumed
	succeeded.Status = "SUCCEEDED"
	succeeded.Decisions = []mcpserver.DecisionObservation{{
		CardID:     "card_1",
		NodeAddr:   "worker.alpha",
		Kind:       "qc_rework",
		Category:   "quality",
		HasWidget:  true,
		Status:     "ANSWERED",
		ResolvedBy: "alice",
	}}
	require.NoError(t, ing.ObserveRun(ctx, succeeded))

	require.NoError(t, ing.ObserveBoardMessage(ctx, mcpserver.BoardMessageObservation{
		RunID:               "run_1",
		NodeAddr:            "worker.alpha",
		Epoch:               2,
		TimelineSeq:         42,
		EntryID:             "entry_9",
		WaitForConfirmation: true,
		Timestamp:           now(),
	}))

	offline := mcpserver.CapacitySnapshot{
		Processes: []mcpserver.ProcessObservation{{
			ProcessID:      "proc_1",
			Hostname:       "worker-1",
			Status:         "offline",
			MaxConcurrency: 2,
		}},
		PendingQueueDepth: 7,
	}
	require.NoError(t, ing.ObserveCapacity(ctx, offline))
	require.NoError(t, ing.ObserveCapacity(ctx, offline))

	all := pollAll(t, ing, "sofa.control.event", nil)
	names := eventNames(all.Events)
	assert.Equal(t, []string{
		"sofa.run.state_changed",
		"sofa.decision.requested",
		"sofa.node.state_changed",
		"sofa.node.attention_needed",
		"sofa.run.state_changed",
		"sofa.node.state_changed",
		"sofa.node.attention_needed",
		"sofa.run.state_changed",
		"sofa.decision.resolved",
		"sofa.node.board_replied",
		"sofa.cluster.capacity_alert",
		"sofa.cluster.capacity_alert",
	}, names)

	// Umbrella payloads name the underlying event and reuse its dedup key.
	for _, ev := range all.Events {
		data := eventData(t, ev)
		assert.Equal(t, ev.Name, data["event_name"])
		raw := string(ev.Data)
		for _, forbidden := range []string{"question", "context", "widget_html", "priority"} {
			assert.NotContains(t, raw, forbidden, "event payload leaked %q", forbidden)
		}
	}

	var requested, resolved, failedNode, reworkNode, board, capacity, blocked map[string]any
	for _, ev := range all.Events {
		data := eventData(t, ev)
		switch ev.Name {
		case "sofa.decision.requested":
			requested = data
		case "sofa.decision.resolved":
			resolved = data
		case "sofa.node.attention_needed":
			switch data["reason"] {
			case "failed":
				failedNode = data
			case "rework":
				reworkNode = data
			}
		case "sofa.node.board_replied":
			board = data
		case "sofa.cluster.capacity_alert":
			switch data["alert_kind"] {
			case "queue_blocked":
				blocked = data
			default:
				capacity = data
			}
		}
	}
	require.NotNil(t, requested)
	assert.Equal(t, "card_1", requested["card_id"])
	assert.Equal(t, "/decisions/card_1?run=run_1&node=worker.alpha", requested["deeplink"])
	assert.EqualValues(t, true, requested["has_widget"])
	assert.Equal(t, "ns-1", requested["namespace"])
	require.NotNil(t, resolved)
	assert.Equal(t, "answered", resolved["resolution"])
	assert.Equal(t, "alice", resolved["resolved_by"])
	require.NotNil(t, failedNode)
	assert.EqualValues(t, 1, failedNode["epoch"])
	assert.EqualValues(t, 2, failedNode["qc_open_blockers"])
	require.NotNil(t, reworkNode)
	assert.EqualValues(t, 2, reworkNode["epoch"])
	assert.EqualValues(t, 1, reworkNode["rework_count"])
	require.NotNil(t, board)
	assert.Equal(t, "ns-1", board["namespace"], "namespace comes from the cached run observation")
	assert.EqualValues(t, 42, board["timeline_seq"])
	assert.Equal(t, "entry_9", board["entry_id"])
	assert.EqualValues(t, true, board["wait_for_confirmation"])
	require.NotNil(t, capacity)
	assert.Equal(t, "proc_1", capacity["process_id"])
	assert.Equal(t, "worker-1", capacity["hostname"])
	assert.Equal(t, "worker_offline", capacity["alert_kind"])
	assert.EqualValues(t, 7, capacity["pending_queue_depth"], "the global queue depth is projected once")
	require.NotNil(t, blocked, "an offline-only cluster with queued claims must still raise queue_blocked")
	assert.Equal(t, "global", blocked["process_id"])
	assert.EqualValues(t, 7, blocked["pending_queue_depth"], "the global depth must not be multiplied per process")

	// A repeated identical snapshot inside the 5 minute cooldown is suppressed.
	require.Len(t, pollAll(t, ing, "sofa.cluster.capacity_alert", nil).Events, 2)

	// Filtering: fine-grained name + reasons, and the aggregate target-states filter.
	assert.Len(t, pollAll(t, ing, "sofa.node.attention_needed", map[string]any{"reasons": []any{"failed"}}).Events, 1)
	assert.Len(t, pollAll(t, ing, "sofa.run.state_changed", map[string]any{"target_states": []any{"SUCCEEDED"}}).Events, 1)
	assert.Len(t, pollAll(t, ing, "sofa.decision.requested", map[string]any{"categories": []any{"quality"}}).Events, 1)
	assert.Empty(t, pollAll(t, ing, "sofa.decision.requested", map[string]any{"categories": []any{"security"}}).Events)
}

// ---------------------------------------------------------------------------
// RED test 3: SEP-3415 wire protocol
// ---------------------------------------------------------------------------

func decodeMCPBody(t *testing.T, resp *http.Response) map[string]any {
	t.Helper()
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	text := string(raw)
	if strings.HasPrefix(text, "event:") || strings.Contains(text, "\ndata:") {
		for _, line := range strings.Split(text, "\n") {
			if rest, ok := strings.CutPrefix(line, "data:"); ok {
				text = strings.TrimSpace(rest)
				break
			}
		}
	}
	var out map[string]any
	require.NoError(t, json.Unmarshal([]byte(text), &out), "body: %s", text)
	return out
}

func readSSEData(t *testing.T, reader *bufio.Reader, deadline time.Time) string {
	t.Helper()
	for time.Now().Before(deadline) {
		type result struct {
			line string
			err  error
		}
		ch := make(chan result, 1)
		go func() {
			line, err := reader.ReadString('\n')
			ch <- result{line, err}
		}()
		select {
		case r := <-ch:
			if r.err != nil && r.line == "" {
				return ""
			}
			line := strings.TrimSpace(r.line)
			if rest, ok := strings.CutPrefix(line, "data:"); ok {
				return strings.TrimSpace(rest)
			}
		case <-time.After(time.Until(deadline)):
			return ""
		}
	}
	return ""
}

func TestSEP3415_PollStreamUmbrellaEventAndStopPublicDrain(t *testing.T) {
	f := newMCPFixture(t, func(cfg *server.Config) {
		cfg.MCPStreamHeartbeatTickOverride = 450 * time.Millisecond
	})
	url := f.endpoint()

	t.Run("initialize declares the events extension", func(t *testing.T) {
		env := decodeMCPBody(t, postMCP(t, url, eventsHeaders(nil), mcpInitializeBody()))
		result, ok := env["result"].(map[string]any)
		require.True(t, ok, "initialize must succeed: %v", env)
		caps, ok := result["capabilities"].(map[string]any)
		require.True(t, ok)
		ext, ok := caps["extensions"].(map[string]any)
		require.True(t, ok, "capabilities.extensions must be declared")
		events, ok := ext["io.modelcontextprotocol/events"].(map[string]any)
		require.True(t, ok)
		assert.Equal(t, false, events["listChanged"])
	})

	t.Run("events/list advertises the fifteen descriptors", func(t *testing.T) {
		env := decodeMCPBody(t, postMCP(t, url, eventsHeaders(nil), `{"jsonrpc":"2.0","id":1,"method":"events/list"}`))
		result, ok := env["result"].(map[string]any)
		require.True(t, ok, "events/list must succeed: %v", env)
		assert.Equal(t, "complete", result["resultType"])
		events, ok := result["events"].([]any)
		require.True(t, ok)
		require.Len(t, events, 15)
		names := make([]string, 0, len(events))
		for _, raw := range events {
			desc := raw.(map[string]any)
			names = append(names, desc["name"].(string))
			assert.Equal(t, []any{"poll", "push", "webhook"}, desc["delivery"])
			assert.NotContains(t, desc, "x-mcp-header")
			assert.NotNil(t, desc["inputSchema"])
		}
		assert.Equal(t, []string{
			"sofa.run.state_changed",
			"sofa.decision.requested",
			"sofa.decision.resolved",
			"sofa.node.attention_needed",
			"sofa.node.board_replied",
			"sofa.node.state_changed",
			"sofa.cluster.capacity_alert",
			"sofa.worker.task_started",
			"sofa.worker.drained",
			"sofa.worker.taints_cleared",
			"sofa.worker.liveness_changed",
			"sofa.worker.shutdown_requested",
			"sofa.worker.shutdown_completed",
			"sofa.qc.verdict",
			"sofa.control.event",
		}, names)
	})

	t.Run("null cursor bootstraps at the tail", func(t *testing.T) {
		env := decodeMCPBody(t, postMCP(t, url, eventsHeaders(nil),
			`{"jsonrpc":"2.0","id":2,"method":"events/poll","params":{"name":"sofa.control.event","cursor":null}}`))
		result, ok := env["result"].(map[string]any)
		require.True(t, ok, "poll must succeed: %v", env)
		assert.Equal(t, "complete", result["resultType"])
		assert.Empty(t, result["events"])
		cursor, _ := result["cursor"].(string)
		assert.True(t, strings.HasPrefix(cursor, "v1:"), "cursor: %q", cursor)
		assert.Equal(t, false, result["truncated"])
		assert.Equal(t, false, result["hasMore"])
		assert.EqualValues(t, 30000, result["nextPollMs"], "no active run means the idle cadence")
	})

	t.Run("Mcp-Name mismatch returns 400 and -32020", func(t *testing.T) {
		resp := postMCP(t, url, eventsHeaders(map[string]string{"Mcp-Name": "sofa.run.state_changed"}),
			`{"jsonrpc":"2.0","id":3,"method":"events/poll","params":{"name":"sofa.control.event","cursor":null}}`)
		require.Equal(t, http.StatusBadRequest, resp.StatusCode)
		env := decodeMCPBody(t, resp)
		errObj, ok := env["error"].(map[string]any)
		require.True(t, ok, "expected a JSON-RPC error: %v", env)
		assert.EqualValues(t, -32020, errObj["code"])
	})

	t.Run("stream delivers active, live event, heartbeat and drains under 100ms", func(t *testing.T) {
		body := `{"jsonrpc":"2.0","id":7,"method":"events/stream","params":{"name":"sofa.control.event","cursor":null,"heartbeatMs":5000}}`
		req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "text/event-stream")
		req.Header.Set("Mcp-Name", "sofa.control.event")
		req.Header.Set("Authorization", "Bearer "+mcpTestToken)
		client := &http.Client{Timeout: 0}
		resp, err := client.Do(req)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.Contains(t, resp.Header.Get("Content-Type"), "text/event-stream")

		reader := bufio.NewReader(resp.Body)
		deadline := time.Now().Add(10 * time.Second)
		// The active frame is the first data frame of the stream: nothing may precede it.
		active := readSSEData(t, reader, deadline)
		require.Contains(t, active, "notifications/events/active",
			"the active frame must be the first data frame, got %q", active)
		var activeMsg struct {
			Method string `json:"method"`
			Params struct {
				Cursor    string            `json:"cursor"`
				Truncated bool              `json:"truncated"`
				Heartbeat int               `json:"heartbeatMs"`
				Meta      map[string]string `json:"_meta"`
			} `json:"params"`
		}
		require.NoError(t, json.Unmarshal([]byte(active), &activeMsg))
		assert.Equal(t, "notifications/events/active", activeMsg.Method)
		assert.Equal(t, "7", activeMsg.Params.Meta["io.modelcontextprotocol/subscriptionId"])
		assert.EqualValues(t, 5000, activeMsg.Params.Heartbeat)
		assert.True(t, strings.HasPrefix(activeMsg.Params.Cursor, "v1:"))

		ing := f.srv.MCPEventIngestor()
		require.NotNil(t, ing)
		require.NoError(t, ing.ObserveRun(context.Background(), mcpserver.RunObservation{
			RunID: "run_stream", Namespace: "default", Status: "RUNNING",
		}))
		require.NoError(t, ing.ObserveRun(context.Background(), mcpserver.RunObservation{
			RunID: "run_stream", Namespace: "default", Status: "SUCCEEDED",
		}))
		require.NoError(t, ing.ObserveRun(context.Background(), mcpserver.RunObservation{
			RunID: "run_stream", Namespace: "default", Status: "WAITING_HUMAN",
		}))

		// Both transitions arrive as ordered per-item frames; the heartbeat is 5s away, so the
		// first two data frames after the active frame are exactly those events.
		for _, want := range []string{"SUCCEEDED", "WAITING_HUMAN"} {
			eventFrame := readSSEData(t, reader, deadline)
			require.Contains(t, eventFrame, "notifications/events/event",
				"expected the %s transition before any other frame, got %q", want, eventFrame)
			var evMsg struct {
				Method string `json:"method"`
				Params struct {
					EventID string            `json:"eventId"`
					Name    string            `json:"name"`
					Cursor  string            `json:"cursor"`
					Data    map[string]any    `json:"data"`
					Meta    map[string]string `json:"_meta"`
				} `json:"params"`
			}
			require.NoError(t, json.Unmarshal([]byte(eventFrame), &evMsg))
			assert.Equal(t, "notifications/events/event", evMsg.Method)
			assert.Equal(t, "7", evMsg.Params.Meta["io.modelcontextprotocol/subscriptionId"])
			assert.True(t, strings.HasPrefix(evMsg.Params.Cursor, "v1:"), "per-item cursor is required on stream frames")
			assert.Equal(t, "sofa.run.state_changed", evMsg.Params.Name)
			assert.Equal(t, want, evMsg.Params.Data["status"], "transitions must be delivered in order")
		}

		heartbeat := ""
		heartbeatDeadline := time.Now().Add(9 * time.Second)
		for heartbeat == "" && time.Now().Before(heartbeatDeadline) {
			frame := readSSEData(t, reader, heartbeatDeadline)
			if strings.Contains(frame, "notifications/events/heartbeat") {
				heartbeat = frame
			}
		}
		require.NotEmpty(t, heartbeat, "a silent stream must emit heartbeats")
		var beatMsg struct {
			Method string `json:"method"`
			Params struct {
				Cursor string            `json:"cursor"`
				Meta   map[string]string `json:"_meta"`
			} `json:"params"`
		}
		require.NoError(t, json.Unmarshal([]byte(heartbeat), &beatMsg))
		assert.Equal(t, "notifications/events/heartbeat", beatMsg.Method)
		assert.Equal(t, "7", beatMsg.Params.Meta["io.modelcontextprotocol/subscriptionId"],
			"heartbeats must name their subscription")
		assert.True(t, strings.HasPrefix(beatMsg.Params.Cursor, "v1:"))

		start := time.Now()
		require.NoError(t, f.srv.StopPublic(context.Background()))
		elapsed := time.Since(start)
		assert.Less(t, elapsed, 100*time.Millisecond, "StopPublic must drain active SSE streams under 100ms")

		// The drain must write the final result and then close the connection; a stream that stays
		// open (or closes without the final frame) is the failure mode this contract forbids.
		rest, err := readUntilEOF(t, resp.Body, time.Now().Add(2*time.Second))
		require.NoError(t, err, "shutdown must close the SSE response body")
		require.Contains(t, rest, "StreamEventsResult", "the drain must write the final result, body: %q", rest)
		assert.Contains(t, rest, "server_shutdown")
		assert.Contains(t, rest, `"complete"`)
	})
}

// ---------------------------------------------------------------------------
// Slice 149: the four first-class worker lifecycle events
// ---------------------------------------------------------------------------

// workerLifecycleEvent builds the flat payload the generated ProcessRegistryActor publishes to
// sofa.worker.events, including the deterministic event id the journal deduplicates on.
func workerLifecycleEvent(kind, processID string, seq uint64) registry.WorkerLifecycleEvent {
	prefixes := map[string]string{
		registry.WorkerEventTaskStarted:     "evt_wtask",
		registry.WorkerEventDrained:         "evt_wdrain",
		registry.WorkerEventTaintsCleared:   "evt_wtclear",
		registry.WorkerEventLivenessChanged: "evt_wlive",
	}
	return registry.WorkerLifecycleEvent{
		EventID:   fmt.Sprintf("%s_%s_%d", prefixes[kind], processID, seq),
		Seq:       seq,
		Kind:      kind,
		ProcessID: processID,
		Hostname:  processID + "-host",
		// The fixture server runs on the wall clock, and the journal drops anything older than its
		// retention window, so a pinned date would make every record expire on read.
		Timestamp:      time.Now().UTC(),
		MaxConcurrency: 16,
		Taints:         []string{},
	}
}

func TestSEP3415WorkerLifecycleCatalogueFiltersAndPoll(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newMCPFixture(t, nil)
	url := f.endpoint()

	descriptors := []struct {
		name       string
		properties []string
	}{
		{mcpserver.EventWorkerTaskStarted, []string{"process_id", "run_id", "task_kinds", "tainted_only"}},
		{mcpserver.EventWorkerDrained, []string{"process_id", "reasons", "tainted_only"}},
		{mcpserver.EventWorkerTaintsCleared, []string{"process_id"}},
		{mcpserver.EventWorkerLivenessChanged, []string{"process_id", "target_statuses"}},
	}
	for _, tc := range descriptors {
		desc := nodeDescriptor(t, url, tc.name)
		assert.Equal(t, []any{"poll", "push", "webhook"}, desc["delivery"], tc.name)
		schema, ok := desc["inputSchema"].(map[string]any)
		require.True(t, ok)
		assert.Equal(t, false, schema["additionalProperties"], tc.name)
		properties, ok := schema["properties"].(map[string]any)
		require.True(t, ok)
		for _, key := range tc.properties {
			assert.Contains(t, properties, key, "%s must document the %s filter", tc.name, key)
		}
	}

	// wait-idle (slice 150) watches one worker on ONE cursor, so the aggregate schema has to carry
	// the same worker filters the fine-grained descriptors do.
	aggregate := nodeDescriptor(t, url, mcpserver.EventControlAggregate)
	aggregateProps, ok := aggregate["inputSchema"].(map[string]any)["properties"].(map[string]any)
	require.True(t, ok)
	assert.Contains(t, aggregateProps, "process_id")
	taintedOnly, ok := aggregateProps["tainted_only"].(map[string]any)
	require.True(t, ok, "the aggregate must accept tainted_only")
	assert.Equal(t, "boolean", taintedOnly["type"])

	ing := f.srv.MCPEventIngestor()
	require.NotNil(t, ing)

	started := workerLifecycleEvent(registry.WorkerEventTaskStarted, "w1", 1)
	started.ActiveSlots = 1
	started.LeaseID = "lease-1"
	started.LeaseKey = "lease-key-1"
	started.TaskKind = registry.TaskKindMerge
	started.RunID = "run_1"
	started.NodeAddr = "node-a"
	require.NoError(t, ing.ObserveWorkerEvent(ctx, started))

	drainedTainted := workerLifecycleEvent(registry.WorkerEventDrained, "w1", 2)
	drainedTainted.Reason = registry.WorkerDrainReasonTaintedWhileIdle
	drainedTainted.Taints = []string{"maint"}
	drainedTainted.Tainted = true
	require.NoError(t, ing.ObserveWorkerEvent(ctx, drainedTainted))

	drainedIdle := workerLifecycleEvent(registry.WorkerEventDrained, "w2", 3)
	drainedIdle.Reason = registry.WorkerDrainReasonTasksCompleted
	require.NoError(t, ing.ObserveWorkerEvent(ctx, drainedIdle))

	cleared := workerLifecycleEvent(registry.WorkerEventTaintsCleared, "w1", 4)
	cleared.PreviousTaints = []string{"maint"}
	require.NoError(t, ing.ObserveWorkerEvent(ctx, cleared))

	dead := workerLifecycleEvent(registry.WorkerEventLivenessChanged, "w1", 5)
	dead.PrevStatus = "HEALTHY"
	dead.Status = "DEAD"
	dead.PurgedLeases = 2
	require.NoError(t, ing.ObserveWorkerEvent(ctx, dead))

	taintedDrains := pollAll(t, ing, mcpserver.EventWorkerDrained, map[string]any{"tainted_only": true})
	require.Len(t, taintedDrains.Events, 1, "tainted_only must drop the untainted idle drain")
	assert.Equal(t, "evt_wdrain_w1_2", taintedDrains.Events[0].EventID)
	taintedData := eventData(t, taintedDrains.Events[0])
	assert.Equal(t, "w1", taintedData["process_id"])
	assert.Equal(t, "w1-host", taintedData["hostname"])
	assert.Equal(t, registry.WorkerDrainReasonTaintedWhileIdle, taintedData["reason"])
	assert.Equal(t, true, taintedData["tainted"])
	assert.Equal(t, []any{"maint"}, taintedData["taints"])

	assert.Len(t, pollAll(t, ing, mcpserver.EventWorkerDrained, nil).Events, 2)
	completed := pollAll(t, ing, mcpserver.EventWorkerDrained, map[string]any{"reasons": []any{"tasks_completed"}})
	require.Len(t, completed.Events, 1, "reasons must select the natural drain only")
	assert.Equal(t, "w2", eventData(t, completed.Events[0])["process_id"])

	taskStarted := pollAll(t, ing, mcpserver.EventWorkerTaskStarted, map[string]any{"run_id": "run_1"})
	require.Len(t, taskStarted.Events, 1)
	startedData := eventData(t, taskStarted.Events[0])
	assert.Equal(t, registry.TaskKindMerge, startedData["task_kind"])
	assert.Equal(t, "lease-1", startedData["lease_id"])
	assert.Equal(t, "lease-key-1", startedData["lease_key"])
	assert.Equal(t, "node-a", startedData["node_addr"])
	assert.EqualValues(t, 1, startedData["active_slots"])
	assert.Empty(t, pollAll(t, ing, mcpserver.EventWorkerTaskStarted, map[string]any{"task_kinds": []any{"worker"}}).Events,
		"a task_kinds mismatch must be filtered")

	clearedEvents := pollAll(t, ing, mcpserver.EventWorkerTaintsCleared, nil)
	require.Len(t, clearedEvents.Events, 1)
	assert.Contains(t, string(clearedEvents.Events[0].Data), `"taints":[]`,
		"taints must always serialize as [] and never null")
	assert.Equal(t, []any{"maint"}, eventData(t, clearedEvents.Events[0])["previous_taints"])
	assert.Equal(t, false, eventData(t, clearedEvents.Events[0])["tainted"])

	assert.Len(t, pollAll(t, ing, mcpserver.EventWorkerLivenessChanged, map[string]any{"target_statuses": []any{"DEAD"}}).Events, 1)
	assert.Empty(t, pollAll(t, ing, mcpserver.EventWorkerLivenessChanged, map[string]any{"target_statuses": []any{"SUSPECT"}}).Events,
		"a target_statuses mismatch must be filtered")

	watchArgs := map[string]any{
		"process_id": "w1",
		"event_names": []any{
			mcpserver.EventWorkerDrained,
			mcpserver.EventWorkerTaintsCleared,
			mcpserver.EventWorkerLivenessChanged,
		},
	}
	aggregateEvents := pollAll(t, ing, mcpserver.EventControlAggregate, watchArgs)
	assert.Equal(t, []string{
		mcpserver.EventWorkerDrained,
		mcpserver.EventWorkerTaintsCleared,
		mcpserver.EventWorkerLivenessChanged,
	}, eventNames(aggregateEvents.Events), "one cursor must replay w1's lifecycle in causal order")
	assert.Len(t, pollAll(t, ing, mcpserver.EventControlAggregate, map[string]any{"tainted_only": true}).Events, 1,
		"tainted_only must keep only the tainted drain across every event name")
}

func TestSEP3415WorkerLifecycleUmbrellaStreamAndIdempotentReplay(t *testing.T) {
	t.Parallel()
	f := newMCPFixture(t, nil)
	url := f.endpoint()
	ing := f.srv.MCPEventIngestor()
	require.NotNil(t, ing)
	ctx := context.Background()

	body := `{"jsonrpc":"2.0","id":31,"method":"events/stream","params":{"name":"sofa.control.event",` +
		`"cursor":null,"heartbeatMs":5000,"arguments":{"process_id":"w1",` +
		`"event_names":["sofa.worker.drained","sofa.worker.taints_cleared","sofa.worker.liveness_changed"]}}}`
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Mcp-Name", "sofa.control.event")
	req.Header.Set("Authorization", "Bearer "+mcpTestToken)
	resp, err := (&http.Client{Timeout: 0}).Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	reader := bufio.NewReader(resp.Body)
	deadline := time.Now().Add(10 * time.Second)
	require.Contains(t, readSSEData(t, reader, deadline), "notifications/events/active")

	drained := workerLifecycleEvent(registry.WorkerEventDrained, "w1", 11)
	drained.Reason = registry.WorkerDrainReasonTaintedWhileIdle
	drained.Taints = []string{"maint"}
	drained.Tainted = true
	cleared := workerLifecycleEvent(registry.WorkerEventTaintsCleared, "w1", 12)
	cleared.PreviousTaints = []string{"maint"}
	dead := workerLifecycleEvent(registry.WorkerEventLivenessChanged, "w1", 13)
	dead.PrevStatus = "HEALTHY"
	dead.Status = "DEAD"
	other := workerLifecycleEvent(registry.WorkerEventDrained, "w2", 14)
	other.Reason = registry.WorkerDrainReasonTasksCompleted

	feed := func(events ...registry.WorkerLifecycleEvent) {
		t.Helper()
		for _, event := range events {
			require.NoError(t, ing.ObserveWorkerEvent(ctx, event))
		}
	}
	feed(drained, other, cleared, dead)

	var frames []struct {
		Method string `json:"method"`
		Params struct {
			Name   string         `json:"name"`
			Cursor string         `json:"cursor"`
			Data   map[string]any `json:"data"`
		} `json:"params"`
	}
	for len(frames) < 3 && time.Now().Before(deadline) {
		raw := readSSEData(t, reader, deadline)
		if !strings.Contains(raw, "notifications/events/event") {
			continue
		}
		var msg struct {
			Method string `json:"method"`
			Params struct {
				Name   string         `json:"name"`
				Cursor string         `json:"cursor"`
				Data   map[string]any `json:"data"`
			} `json:"params"`
		}
		require.NoError(t, json.Unmarshal([]byte(raw), &msg))
		frames = append(frames, msg)
	}
	require.Len(t, frames, 3, "the w2 drain must be filtered out of w1's stream")

	wantNames := []string{
		mcpserver.EventWorkerDrained,
		mcpserver.EventWorkerTaintsCleared,
		mcpserver.EventWorkerLivenessChanged,
	}
	lastSeq := uint64(0)
	for index, frame := range frames {
		assert.Equal(t, wantNames[index], frame.Params.Name, "frames must arrive in causal order")
		assert.Equal(t, "w1", frame.Params.Data["process_id"])
		assert.Equal(t, wantNames[index], frame.Params.Data["event_name"], "the aggregate frame must name its source event")
		parts, err := mcpjournal.DecodeCursor(frame.Params.Cursor)
		require.NoError(t, err, "every frame must carry a cursor")
		assert.Greater(t, parts.Seq, lastSeq, "each frame must advance the cursor")
		lastSeq = parts.Seq
	}

	// A redelivered (process_id, seq) pair is a journal duplicate: the mirror must not grow and a
	// replay must still serve exactly one occurrence.
	before := ing.MirrorSize()
	feed(drained, cleared, dead)
	assert.Equal(t, before, ing.MirrorSize(), "an identical (process_id, seq) must not append a second entry")
	assert.Len(t, pollAll(t, ing, mcpserver.EventWorkerDrained, map[string]any{"process_id": "w1"}).Events, 1)

	require.NoError(t, f.srv.StopPublic(context.Background()))
}
