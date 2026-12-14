package mcpserver

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/mcpjournal"
)

// TestSEP3415Webhook_NodeStateChangedFilteredDelivery proves the webhook path honours the
// node_addr and target_states subscription arguments of sofa.node.state_changed and still advances
// its safe watermark across the entries it skipped.
func TestSEP3415Webhook_NodeStateChangedFilteredDelivery(t *testing.T) {
	ctx := context.Background()
	journal := mcpjournal.NewMemoryJournal()
	ing := NewEventIngestor(EventIngestorOptions{Journal: journal})
	secret := webhookTestSecret(t, 23)

	disp := NewMCPWebhookDispatcher(MCPWebhookDispatcherOptions{
		Ingestor:       ing,
		DevMode:        true,
		PollInterval:   10 * time.Millisecond,
		RetryBase:      10 * time.Millisecond,
		RequestTimeout: 5 * time.Second,
	})
	t.Cleanup(func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = disp.Shutdown(shutCtx)
	})

	observe := func(alpha, beta string) {
		t.Helper()
		require.NoError(t, ing.ObserveRun(ctx, RunObservation{
			RunID:     "run_1",
			Namespace: "ns-1",
			Status:    "RUNNING",
			Nodes: []NodeObservation{
				{NodeAddr: "worker.alpha", Status: alpha, Epoch: 1, NodeKind: "worker"},
				{NodeAddr: "worker.beta", Status: beta, Epoch: 1, NodeKind: "worker"},
			},
		}))
	}

	// The baseline observation of the run emits nothing; every later diff appends one entry per
	// changed node.
	observe("PENDING", "PENDING")

	matching := newWebhookEndpoint(t, func(webhookCaptured) int { return http.StatusOK })
	args := map[string]any{"node_addr": "worker.alpha", "target_states": []any{"SUCCEEDED"}}
	anchor, err := disp.Subscribe(ctx, WebhookSubscribeRequest{
		Principal: DevPrincipal,
		Name:      EventNodeStateChanged,
		Arguments: args,
		URL:       matching.URL(),
		Secret:    secret,
		TTLMs:     int64Ptr(60_000),
	})
	require.NoError(t, err)
	anchorSeq := mustCursorSeq(t, anchor.Cursor)

	// seq+1: the right status on the wrong node must be filtered by node_addr.
	observe("PENDING", "SUCCEEDED")
	// seq+2: the right node with a non-target status must be filtered by target_states.
	observe("RUNNING", "SUCCEEDED")
	// seq+3: the only delivery this subscription may accept.
	observe("SUCCEEDED", "SUCCEEDED")

	require.Eventually(t, func() bool {
		return len(matching.records()) >= 1
	}, 5*time.Second, 10*time.Millisecond)
	time.Sleep(80 * time.Millisecond)
	records := matching.records()
	require.Len(t, records, 1, "only the matching node state transition may be delivered")
	assert.Equal(t, EventNodeStateChanged, records[0].Payload.Name)
	assert.Equal(t, "worker.alpha", fmt.Sprint(records[0].Payload.Data["node_addr"]))
	assert.Equal(t, "RUNNING", fmt.Sprint(records[0].Payload.Data["prev_status"]))
	assert.Equal(t, "SUCCEEDED", fmt.Sprint(records[0].Payload.Data["status"]))
	assert.Equal(t, "worker", fmt.Sprint(records[0].Payload.Data["node_kind"]))

	// The skipped entries must not hold the watermark back: it walks to the last matching sequence.
	renewed, err := disp.Subscribe(ctx, WebhookSubscribeRequest{
		Principal: DevPrincipal,
		Name:      EventNodeStateChanged,
		Arguments: args,
		URL:       matching.URL(),
		Secret:    secret,
		TTLMs:     int64Ptr(60_000),
	})
	require.NoError(t, err)
	assert.Equal(t, anchorSeq+3, mustCursorSeq(t, renewed.Cursor),
		"the safe watermark must cross the filtered entries")
}
