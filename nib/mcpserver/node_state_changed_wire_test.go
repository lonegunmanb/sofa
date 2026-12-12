package mcpserver_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/mcpjournal"
	"github.com/lonegunmanb/sofa/internal/mcpserver"
)

// nodeDescriptor finds one events/list descriptor by name.
func nodeDescriptor(t *testing.T, url, name string) map[string]any {
	t.Helper()
	env := decodeMCPBody(t, postMCP(t, url, eventsHeaders(nil),
		`{"jsonrpc":"2.0","id":1,"method":"events/list"}`))
	result, ok := env["result"].(map[string]any)
	require.True(t, ok, "events/list must succeed: %v", env)
	events, ok := result["events"].([]any)
	require.True(t, ok)
	for _, raw := range events {
		desc, ok := raw.(map[string]any)
		require.True(t, ok)
		if desc["name"] == name {
			return desc
		}
	}
	t.Fatalf("events/list does not advertise %s", name)
	return nil
}

// TestSEP3415NodeStateChangedCatalogueAndPoll covers the events/list descriptor and the
// events/poll delivery path, including the node_addr and target_states filters.
func TestSEP3415NodeStateChangedCatalogueAndPoll(t *testing.T) {
	t.Parallel()
	f := newMCPFixture(t, nil)
	url := f.endpoint()

	desc := nodeDescriptor(t, url, mcpserver.EventNodeStateChanged)
	require.NotNil(t, desc)
	assert.Equal(t, []any{"poll", "push", "webhook"}, desc["delivery"])
	schema, ok := desc["inputSchema"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, false, schema["additionalProperties"])
	properties, ok := schema["properties"].(map[string]any)
	require.True(t, ok)
	for _, key := range []string{"namespace", "run_id", "node_addr", "target_states"} {
		assert.Contains(t, properties, key, "the descriptor must document the %s filter", key)
	}

	aggregate := nodeDescriptor(t, url, mcpserver.EventControlAggregate)
	aggregateProps, ok := aggregate["inputSchema"].(map[string]any)["properties"].(map[string]any)
	require.True(t, ok)
	assert.Contains(t, aggregateProps, "node_addr", "the aggregate subscription must accept the node filter")
	assert.Contains(t, aggregateProps, "target_states")

	ing := f.srv.MCPEventIngestor()
	require.NotNil(t, ing)
	ctx := context.Background()
	baseline := mcpserver.RunObservation{
		RunID: "run_wire", Namespace: "default", Status: "RUNNING",
		Nodes: []mcpserver.NodeObservation{{NodeAddr: "worker.alpha", Status: "PENDING", Epoch: 1}},
	}
	require.NoError(t, ing.ObserveRun(ctx, baseline))
	baseline.Nodes[0] = mcpserver.NodeObservation{
		NodeAddr: "worker.alpha", Status: "SUCCEEDED", Epoch: 1,
		NodeKind: "worker", WorkBranch: "sofa/work/alpha", ErrorMessage: "boom",
	}
	require.NoError(t, ing.ObserveRun(ctx, baseline))

	bootstrap := decodeMCPBody(t, postMCP(t, url, eventsHeaders(nil),
		`{"jsonrpc":"2.0","id":2,"method":"events/poll","params":{"name":"sofa.node.state_changed","cursor":null}}`))
	bootResult, ok := bootstrap["result"].(map[string]any)
	require.True(t, ok, "poll must succeed: %v", bootstrap)
	parts, err := mcpjournal.DecodeCursor(bootResult["cursor"].(string))
	require.NoError(t, err)
	from := mcpjournal.EncodeCursor(parts.Epoch, 0)

	poll := func(argumentsJSON string) []any {
		t.Helper()
		body := fmt.Sprintf(
			`{"jsonrpc":"2.0","id":3,"method":"events/poll","params":{"name":"sofa.node.state_changed","cursor":%q,"arguments":%s}}`,
			from, argumentsJSON)
		env := decodeMCPBody(t, postMCP(t, url, eventsHeaders(nil), body))
		result, ok := env["result"].(map[string]any)
		require.True(t, ok, "poll must succeed: %v", env)
		events, _ := result["events"].([]any)
		return events
	}

	all := poll(`{}`)
	require.Len(t, all, 1, "the baseline must not be replayed, the transition must be delivered")
	occurrence := all[0].(map[string]any)
	assert.Equal(t, "sofa.node.state_changed", occurrence["name"])
	assert.Equal(t, "evt_node_run_wire_worker.alpha_SUCCEEDED_1", occurrence["eventId"])
	data, ok := occurrence["data"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "worker.alpha", data["node_addr"])
	assert.Equal(t, "worker", data["node_kind"])
	assert.Equal(t, "PENDING", data["prev_status"])
	assert.Equal(t, "SUCCEEDED", data["status"])
	assert.Equal(t, "sofa/work/alpha", data["work_branch"])
	assert.Equal(t, "boom", data["error_message"])

	assert.Len(t, poll(`{"target_states":["SUCCEEDED"]}`), 1)
	assert.Empty(t, poll(`{"target_states":["FAILED"]}`), "a non-matching status must be filtered")
	assert.Len(t, poll(`{"node_addr":"worker.alpha"}`), 1)
	assert.Empty(t, poll(`{"node_addr":"worker.beta"}`), "a non-matching node must be filtered")
}

// TestSEP3415NodeStateChangedStream covers the events/stream delivery path for the fine-grained event.
func TestSEP3415NodeStateChangedStream(t *testing.T) {
	t.Parallel()
	f := newMCPFixture(t, nil)
	url := f.endpoint()

	ing := f.srv.MCPEventIngestor()
	require.NotNil(t, ing)
	ctx := context.Background()
	require.NoError(t, ing.ObserveRun(ctx, mcpserver.RunObservation{
		RunID: "run_live", Namespace: "default", Status: "RUNNING",
		Nodes: []mcpserver.NodeObservation{{NodeAddr: "worker.alpha", Status: "PENDING", Epoch: 1}},
	}))

	body := `{"jsonrpc":"2.0","id":11,"method":"events/stream","params":{"name":"sofa.node.state_changed",` +
		`"cursor":null,"heartbeatMs":5000,"arguments":{"node_addr":"worker.alpha"}}}`
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Mcp-Name", "sofa.node.state_changed")
	req.Header.Set("Authorization", "Bearer "+mcpTestToken)
	client := &http.Client{Timeout: 0}
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Contains(t, resp.Header.Get("Content-Type"), "text/event-stream")

	reader := bufio.NewReader(resp.Body)
	deadline := time.Now().Add(10 * time.Second)
	active := readSSEData(t, reader, deadline)
	require.Contains(t, active, "notifications/events/active")

	require.NoError(t, ing.ObserveRun(ctx, mcpserver.RunObservation{
		RunID: "run_live", Namespace: "default", Status: "RUNNING",
		Nodes: []mcpserver.NodeObservation{{NodeAddr: "worker.alpha", Status: "RUNNING", Epoch: 1}},
	}))

	frame := readSSEData(t, reader, deadline)
	require.Contains(t, frame, "notifications/events/event", "expected a live node transition, got %q", frame)
	var msg struct {
		Method string `json:"method"`
		Params struct {
			EventID string         `json:"eventId"`
			Name    string         `json:"name"`
			Cursor  string         `json:"cursor"`
			Data    map[string]any `json:"data"`
		} `json:"params"`
	}
	require.NoError(t, json.Unmarshal([]byte(frame), &msg))
	assert.Equal(t, "sofa.node.state_changed", msg.Params.Name)
	assert.True(t, strings.HasPrefix(msg.Params.Cursor, "v1:"))
	assert.Equal(t, "worker.alpha", msg.Params.Data["node_addr"])
	assert.Equal(t, "PENDING", msg.Params.Data["prev_status"])
	assert.Equal(t, "RUNNING", msg.Params.Data["status"])

	require.NoError(t, f.srv.StopPublic(context.Background()))
}

// TestSEP3415NodeAggregateSubscriptionExcludesDecisionEvents pins the subscription the CLI resolves
// for `--node` combined with an explicit aggregate: node-scoped names plus node_addr. Both decision
// event types also carry a node_addr, so a filter that relied on the address alone would let a
// decision occurrence satisfy a node-scoped watch.
func TestSEP3415NodeAggregateSubscriptionExcludesDecisionEvents(t *testing.T) {
	t.Parallel()
	f := newMCPFixture(t, nil)
	url := f.endpoint()

	ing := f.srv.MCPEventIngestor()
	require.NotNil(t, ing)
	ctx := context.Background()
	require.NoError(t, ing.ObserveRun(ctx, mcpserver.RunObservation{
		RunID: "run_agg", Namespace: "default", Status: "RUNNING",
		Nodes: []mcpserver.NodeObservation{{NodeAddr: "worker.alpha", Status: "PENDING", Epoch: 1}},
	}))
	require.NoError(t, ing.ObserveRun(ctx, mcpserver.RunObservation{
		RunID: "run_agg", Namespace: "default", Status: "RUNNING",
		Nodes: []mcpserver.NodeObservation{{NodeAddr: "worker.alpha", Status: "PENDING", Epoch: 1}},
		Decisions: []mcpserver.DecisionObservation{{
			CardID: "card_1", NodeAddr: "worker.alpha", Kind: "human", Status: "PENDING",
		}},
	}))
	require.NoError(t, ing.ObserveRun(ctx, mcpserver.RunObservation{
		RunID: "run_agg", Namespace: "default", Status: "RUNNING",
		Nodes: []mcpserver.NodeObservation{{NodeAddr: "worker.alpha", Status: "RUNNING", Epoch: 1}},
		Decisions: []mcpserver.DecisionObservation{{
			CardID: "card_1", NodeAddr: "worker.alpha", Kind: "human", Status: "PENDING",
		}},
	}))

	bootstrap := decodeMCPBody(t, postMCP(t, url, eventsHeaders(nil),
		`{"jsonrpc":"2.0","id":21,"method":"events/poll","params":{"name":"sofa.control.event","cursor":null}}`))
	bootResult, ok := bootstrap["result"].(map[string]any)
	require.True(t, ok, "poll must succeed: %v", bootstrap)
	parts, err := mcpjournal.DecodeCursor(bootResult["cursor"].(string))
	require.NoError(t, err)
	from := mcpjournal.EncodeCursor(parts.Epoch, 0)

	poll := func(argumentsJSON string) []map[string]any {
		t.Helper()
		body := fmt.Sprintf(
			`{"jsonrpc":"2.0","id":22,"method":"events/poll","params":{"name":"sofa.control.event","cursor":%q,"arguments":%s}}`,
			from, argumentsJSON)
		env := decodeMCPBody(t, postMCP(t, url, eventsHeaders(nil), body))
		result, ok := env["result"].(map[string]any)
		require.True(t, ok, "poll must succeed: %v", env)
		raw, _ := result["events"].([]any)
		out := make([]map[string]any, 0, len(raw))
		for _, item := range raw {
			occurrence, _ := item.(map[string]any)
			out = append(out, occurrence)
		}
		return out
	}

	addressOnly := poll(`{"node_addr":"worker.alpha"}`)
	require.NotEmpty(t, addressOnly)
	names := make([]string, 0, len(addressOnly))
	for _, occurrence := range addressOnly {
		names = append(names, occurrence["name"].(string))
	}
	assert.Contains(t, names, "sofa.decision.requested",
		"the fixture must publish a decision occurrence carrying the same node_addr")

	narrowed := poll(`{"node_addr":"worker.alpha",` +
		`"event_names":["sofa.node.state_changed","sofa.node.attention_needed","sofa.node.board_replied"]}`)
	require.Len(t, narrowed, 1, "only the node transition may match the resolved subscription")
	occurrence := narrowed[0]
	assert.Equal(t, "sofa.node.state_changed", occurrence["name"])
	assert.Equal(t, "evt_node_run_agg_worker.alpha_RUNNING_1", occurrence["eventId"])
	data, ok := occurrence["data"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "worker.alpha", data["node_addr"])
	assert.Equal(t, "RUNNING", data["status"])

	require.NoError(t, f.srv.StopPublic(context.Background()))
}
