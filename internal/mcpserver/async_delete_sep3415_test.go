package mcpserver_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/mcpserver"
)

// TestAsyncDeleteRunStateReachesSEP3415Wire proves the async-delete lifecycle a `sofa events watch`
// consumer depends on actually crosses the SEP-3415 boundary: a DELETING/DELETED run frame is
// delivered through the production pubsub handler, ingested into the MCP event journal, and then
// read back through `events/poll` on the real /mcp endpoint.
func TestAsyncDeleteRunStateReachesSEP3415Wire(t *testing.T) {
	f := newMCPFixture(t, nil)
	url := f.endpoint()
	ctx := context.Background()

	const runID = "run_async_delete"
	f.backend.mu.Lock()
	f.backend.runState = &run.GetRunStateResp{
		RunID:     runID,
		Namespace: "default",
		Status:    run.RunStatusRunning,
	}
	f.backend.mu.Unlock()

	// Capture the initial RUNNING baseline deterministically before changing the fixture: the
	// observation worker processes queued run IDs in order, so once the sentinel's GetRunState
	// has been entered the RUNNING observation has fully completed.
	baseReads := f.backend.runStateReadCount()
	require.NoError(t, f.srv.HandlePubSubEvent(ctx, run.DefaultRunEventsTopic,
		[]byte(`{"run_id":"`+runID+`"}`)))
	const barrierRunID = "run_async_delete_observer_barrier"
	require.NoError(t, f.srv.HandlePubSubEvent(ctx, run.DefaultRunEventsTopic,
		[]byte(`{"run_id":"`+barrierRunID+`"}`)))
	require.Eventually(t, func() bool {
		return f.backend.runStateReadCount() == baseReads+2
	}, 5*time.Second, 10*time.Millisecond,
		"the initial RUNNING observation must complete before the fixture changes")

	poll := func(cursor string) map[string]any {
		t.Helper()
		payload := `{"name":"` + mcpserver.EventRunStateChanged + `","cursor":null,"max_events":100}`
		if cursor != "" {
			payload = `{"name":"` + mcpserver.EventRunStateChanged + `","cursor":"` + cursor + `","max_events":100}`
		}
		env := decodeMCPBody(t, postMCP(t, url, eventsHeaders(nil),
			`{"jsonrpc":"2.0","id":41,"method":"events/poll","params":`+payload+`}`))
		result, ok := env["result"].(map[string]any)
		require.True(t, ok, "events/poll must succeed over the wire: %v", env)
		return result
	}

	// Bootstrap the cursor at the current tail, exactly as a watching CLI does before it waits.
	boot := poll("")
	bootCursor := fmt.Sprint(boot["cursor"])
	require.NotEmpty(t, bootCursor)

	setStatus := func(status run.RunStatus) {
		t.Helper()
		f.backend.mu.Lock()
		next := *f.backend.runState
		next.Status = status
		f.backend.runState = &next
		f.backend.mu.Unlock()
	}

	statuses := func(cursor string) ([]string, map[string]map[string]any, string) {
		t.Helper()
		page := poll(cursor)
		raws, ok := page["events"].([]any)
		require.True(t, ok, "a poll page must carry an events array: %v", page)
		order := make([]string, 0, len(raws))
		byStatus := make(map[string]map[string]any, len(raws))
		for _, raw := range raws {
			data, ok := raw.(map[string]any)["data"].(map[string]any)
			require.True(t, ok, "each occurrence must carry its data payload: %v", raw)
			status := fmt.Sprint(data["status"])
			order = append(order, status)
			byStatus[status] = data
		}
		return order, byStatus, fmt.Sprint(page["cursor"])
	}

	awaitStatus := func(cursor, want string) (map[string]map[string]any, string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			order, byStatus, next := statuses(cursor)
			if len(order) == 1 && order[0] == want {
				return byStatus, next
			}
			if time.Now().After(deadline) {
				require.FailNow(t, "transition not observable over SEP-3415",
					"want=%s got=%v", want, order)
			}
			<-time.After(10 * time.Millisecond)
		}
	}

	// The actor's async delete publishes DELETING before it starts the background cleanup.
	setStatus(run.RunStatusDeleting)
	require.NoError(t, f.srv.HandlePubSubEvent(ctx, run.DefaultRunEventsTopic,
		[]byte(`{"run_id":"`+runID+`"}`)))

	byStatus, cursor := awaitStatus(bootCursor, string(run.RunStatusDeleting))
	assert.Equal(t, string(run.RunStatusRunning), fmt.Sprint(byStatus[string(run.RunStatusDeleting)]["prev_status"]))
	assert.Equal(t, runID, fmt.Sprint(byStatus[string(run.RunStatusDeleting)]["run_id"]))

	// The completion of the background cleanup publishes DELETED; `sofa events watch` must see it.
	setStatus(run.RunStatusDeleted)
	require.NoError(t, f.srv.HandlePubSubEvent(ctx, run.DefaultRunEventsTopic,
		[]byte(`{"run_id":"`+runID+`"}`)))

	byStatus, _ = awaitStatus(cursor, string(run.RunStatusDeleted))
	assert.Equal(t, string(run.RunStatusDeleting), fmt.Sprint(byStatus[string(run.RunStatusDeleted)]["prev_status"]),
		"the DELETED observation must diff against DELETING, not against RUNNING")
	assert.Equal(t, "default", fmt.Sprint(byStatus[string(run.RunStatusDeleted)]["namespace"]))
}
