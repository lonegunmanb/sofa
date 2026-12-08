package cli_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCLIEventsWatch_NodeFilters covers Issue #23's CLI surface: the fine-grained node event, the
// node-narrowed aggregate subscription, and the server-side node_addr/target_states arguments.
func TestCLIEventsWatch_NodeFilters(t *testing.T) {
	t.Parallel()

	t.Run("single node event subscribes directly with node_addr", func(t *testing.T) {
		t.Parallel()
		fake := newStage8Fake(t)
		const occurrenceCursor = "v1:ep:2"
		fake.onStream(func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
			sseActiveFrame(w, "v1:ep:1", false)
			sseEventFrame(w, "evt_node_1", "sofa.node.state_changed", occurrenceCursor, map[string]any{
				"run_id": "r1", "node_addr": "worker.alpha", "status": "SUCCEEDED",
			})
			blockUntilDisconnect(r)
		})

		code, stdout, stderr := runWithFake(t, fake, "", "events", "watch",
			"--event", "sofa.node.state_changed", "--node", "worker.alpha", "--once")

		require.Equal(t, 0, code, "stderr=%s", stderr)
		line := decodeLine(t, singleLine(t, stdout))
		assert.Equal(t, "sofa.node.state_changed", line["name"])
		assert.Equal(t, "evt_node_1", line["eventId"])
		assert.Equal(t, occurrenceCursor, line["cursor"],
			"the one-line output must carry the occurrence frame cursor, not the active cursor")

		streams := fake.callsOf("events/stream")
		require.Len(t, streams, 1)
		assert.Equal(t, "sofa.node.state_changed", streams[0].Params["name"])
		arguments, ok := streams[0].Params["arguments"].(map[string]any)
		require.True(t, ok, "stream arguments: %v", streams[0].Params)
		assert.Equal(t, "worker.alpha", arguments["node_addr"])
	})

	t.Run("node event alone subscribes to the fine-grained name", func(t *testing.T) {
		t.Parallel()
		fake := newStage8Fake(t)
		fake.onStream(func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
			sseActiveFrame(w, "v1:ep:1", false)
			sseEventFrame(w, "evt_node_plain", "sofa.node.state_changed", "v1:ep:2", map[string]any{
				"run_id": "r1", "node_addr": "worker.alpha", "status": "RUNNING",
			})
			blockUntilDisconnect(r)
		})

		code, stdout, stderr := runWithFake(t, fake, "", "events", "watch",
			"--event", "sofa.node.state_changed", "--once")

		require.Equal(t, 0, code, "stderr=%s", stderr)
		assert.Equal(t, "evt_node_plain", decodeLine(t, singleLine(t, stdout))["eventId"])
		streams := fake.callsOf("events/stream")
		require.Len(t, streams, 1)
		assert.Equal(t, "sofa.node.state_changed", streams[0].Params["name"])
		arguments, _ := streams[0].Params["arguments"].(map[string]any)
		assert.Empty(t, arguments, "an unfiltered fine-grained subscription needs no arguments")
	})

	t.Run("node without an event narrows the aggregate to node-scoped events", func(t *testing.T) {
		t.Parallel()
		fake := newStage8Fake(t)
		fake.onStream(func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
			sseActiveFrame(w, "v1:ep:1", false)
			sseEventFrame(w, "evt_reply_1", "sofa.node.board_replied", "v1:ep:2", map[string]any{
				"run_id": "r1", "node_addr": "worker.alpha",
			})
			blockUntilDisconnect(r)
		})

		code, stdout, stderr := runWithFake(t, fake, "", "events", "watch",
			"--node", "worker.alpha", "--once")

		require.Equal(t, 0, code, "stderr=%s", stderr)
		require.NotEmpty(t, singleLine(t, stdout))

		streams := fake.callsOf("events/stream")
		require.Len(t, streams, 1)
		assert.Equal(t, "sofa.control.event", streams[0].Params["name"],
			"a multi-event node filter must ride the aggregate stream")
		arguments, ok := streams[0].Params["arguments"].(map[string]any)
		require.True(t, ok, "stream arguments: %v", streams[0].Params)
		assert.Equal(t, "worker.alpha", arguments["node_addr"])
		assert.ElementsMatch(t, []any{
			"sofa.node.state_changed",
			"sofa.node.attention_needed",
			"sofa.node.board_replied",
		}, arguments["event_names"], "run-level events would be silently dropped by the node filter")
	})

	t.Run("target-state narrows node statuses on the aggregate stream", func(t *testing.T) {
		t.Parallel()
		fake := newStage8Fake(t)
		fake.onStream(func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
			sseActiveFrame(w, "v1:ep:2", false)
			sseEventFrame(w, "evt_node_2", "sofa.node.state_changed", "v1:ep:3", map[string]any{
				"run_id": "r1", "node_addr": "worker.alpha", "status": "SUCCEEDED",
			})
			blockUntilDisconnect(r)
		})

		code, _, stderr := runWithFake(t, fake, "", "events", "watch",
			"--event", "sofa.node.state_changed", "--target-state", "SUCCEEDED",
			"--node", "worker.alpha", "--once")

		require.Equal(t, 0, code, "stderr=%s", stderr)
		streams := fake.callsOf("events/stream")
		require.Len(t, streams, 1)
		assert.Equal(t, "sofa.control.event", streams[0].Params["name"])
		arguments, ok := streams[0].Params["arguments"].(map[string]any)
		require.True(t, ok)
		assert.Equal(t, []any{"sofa.node.state_changed"}, arguments["event_names"])
		assert.Equal(t, []any{"SUCCEEDED"}, arguments["target_states"])
		assert.Equal(t, "worker.alpha", arguments["node_addr"])
	})

	t.Run("mixed selection with a node event still accepts --node", func(t *testing.T) {
		t.Parallel()
		fake := newStage8Fake(t)
		fake.onStream(func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
			sseActiveFrame(w, "v1:ep:1", false)
			sseEventFrame(w, "evt_node_mixed", "sofa.node.state_changed", "v1:ep:2", map[string]any{
				"run_id": "r1", "node_addr": "worker.alpha", "status": "RUNNING",
			})
			blockUntilDisconnect(r)
		})

		code, stdout, stderr := runWithFake(t, fake, "", "events", "watch",
			"--event", "sofa.run.state_changed,sofa.node.state_changed",
			"--node", "worker.alpha", "--once")

		require.Equal(t, 0, code, "a selection carrying a node-scoped event is valid: stderr=%s", stderr)
		assert.Equal(t, "sofa.node.state_changed", decodeLine(t, singleLine(t, stdout))["name"])

		streams := fake.callsOf("events/stream")
		require.Len(t, streams, 1)
		assert.Equal(t, "sofa.control.event", streams[0].Params["name"])
		arguments, ok := streams[0].Params["arguments"].(map[string]any)
		require.True(t, ok, "stream arguments: %v", streams[0].Params)
		assert.Equal(t, "worker.alpha", arguments["node_addr"])
		assert.ElementsMatch(t, []any{
			"sofa.run.state_changed",
			"sofa.node.state_changed",
		}, arguments["event_names"], "the selection is forwarded whole and narrowed server-side")
	})

	t.Run("mixed selection with the aggregate still accepts --node", func(t *testing.T) {
		t.Parallel()
		fake := newStage8Fake(t)
		fake.onStream(func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
			sseActiveFrame(w, "v1:ep:1", false)
			sseEventFrame(w, "evt_attn_1", "sofa.node.attention_needed", "v1:ep:2", map[string]any{
				"run_id": "r1", "node_addr": "worker.alpha", "reason": "rework",
			})
			blockUntilDisconnect(r)
		})

		code, stdout, stderr := runWithFake(t, fake, "", "events", "watch",
			"--event", "sofa.control.event,sofa.node.attention_needed",
			"--node", "worker.alpha", "--once")

		require.Equal(t, 0, code, "an explicit aggregate accepts --node: stderr=%s", stderr)
		assert.Equal(t, "sofa.node.attention_needed", decodeLine(t, singleLine(t, stdout))["name"])

		streams := fake.callsOf("events/stream")
		require.Len(t, streams, 1)
		assert.Equal(t, "sofa.control.event", streams[0].Params["name"])
		arguments, ok := streams[0].Params["arguments"].(map[string]any)
		require.True(t, ok, "stream arguments: %v", streams[0].Params)
		assert.Equal(t, "worker.alpha", arguments["node_addr"])
		assert.ElementsMatch(t, []any{
			"sofa.node.state_changed",
			"sofa.node.attention_needed",
			"sofa.node.board_replied",
		}, arguments["event_names"],
			"an explicit aggregate is resolved to the node-scoped catalogue, so a decision event carrying the same node_addr cannot satisfy --once")
	})

	t.Run("aggregate with a run-only event subscribes to a satisfiable selection", func(t *testing.T) {
		t.Parallel()
		fake := newStage8Fake(t)
		fake.onStream(func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
			sseActiveFrame(w, "v1:ep:1", false)
			sseEventFrame(w, "evt_node_agg", "sofa.node.state_changed", "v1:ep:2", map[string]any{
				"run_id": "r1", "node_addr": "worker.alpha", "status": "RUNNING",
			})
			blockUntilDisconnect(r)
		})

		code, stdout, stderr := runWithFake(t, fake, "", "events", "watch",
			"--event", "sofa.control.event,sofa.run.state_changed",
			"--node", "worker.alpha", "--once")

		require.Equal(t, 0, code, "the aggregate makes the selection valid: stderr=%s", stderr)
		assert.Equal(t, "sofa.node.state_changed", decodeLine(t, singleLine(t, stdout))["name"])

		streams := fake.callsOf("events/stream")
		require.Len(t, streams, 1)
		assert.Equal(t, "sofa.control.event", streams[0].Params["name"])
		arguments, ok := streams[0].Params["arguments"].(map[string]any)
		require.True(t, ok, "stream arguments: %v", streams[0].Params)
		assert.Equal(t, "worker.alpha", arguments["node_addr"])
		assert.ElementsMatch(t, []any{
			"sofa.node.state_changed",
			"sofa.node.attention_needed",
			"sofa.node.board_replied",
		}, arguments["event_names"],
			"narrowing to the run event would match nothing under --node, while omitting the filter would admit decision events")
	})

	t.Run("node with a run-only event exits 2 before any request", func(t *testing.T) {
		t.Parallel()
		fake := newStage8Fake(t)

		code, stdout, stderr := runWithFake(t, fake, "", "events", "watch",
			"--event", "sofa.run.state_changed", "--node", "worker.alpha")

		assert.Equal(t, 2, code)
		assert.Empty(t, stdout)
		assert.Contains(t, stderr, "--node")
		assert.Empty(t, fake.observed(), "validation must happen before any request")
	})

	t.Run("target-state without a state event exits 2 before any request", func(t *testing.T) {
		t.Parallel()
		fake := newStage8Fake(t)

		code, stdout, stderr := runWithFake(t, fake, "", "events", "watch",
			"--event", "sofa.node.attention_needed", "--target-state", "FAILED")

		assert.Equal(t, 2, code)
		assert.Empty(t, stdout)
		assert.Contains(t, stderr, "--target-state")
		assert.Empty(t, fake.observed(), "validation must happen before any request")
	})

	t.Run("blank node value is rejected as a usage error", func(t *testing.T) {
		t.Parallel()
		fake := newStage8Fake(t)

		code, _, stderr := runWithFake(t, fake, "", "events", "watch",
			"--event", "sofa.node.state_changed", "--node=")

		assert.Equal(t, 2, code)
		assert.True(t, strings.Contains(stderr, "node"), "stderr=%s", stderr)
		assert.Empty(t, fake.observed())
	})
}
