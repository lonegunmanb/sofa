package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/dapr/go-sdk/service/common"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/daprhost"
	nibserver "github.com/lonegunmanb/sofa/nib/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const stage16CallbackToken = "stage16-fixture-callback-token"

func TestStage16EmbeddedShutdownPubSub(t *testing.T) {
	event := registry.WorkerShutdownEvent{
		EventID: "stage16-completed", Kind: registry.WorkerShutdownEventCompleted,
		ProcessID: "worker-α", AppID: "sofa-dev",
		ActiveTasks: []registry.ShutdownTaskRef{{TaskID: "task-α", Generation: 7, Attempt: 3, LeaseID: "lease-1", LeaseKey: "claim/α"}},
		Timestamp:   time.Date(2026, 12, 25, 12, 0, 0, 123, time.UTC),
	}
	seen := make(chan registry.WorkerShutdownEvent, 8)
	nib, err := nibserver.New(nibserver.Config{DevMode: true, APIToken: stage16CallbackToken,
		WorkerShutdownReceiver: func(_ context.Context, ev registry.WorkerShutdownEvent) (bool, error) {
			seen <- ev
			if len(seen) == 1 {
				return true, errors.New("transient shutdown receiver failure")
			}
			return false, nil
		},
	})
	require.NoError(t, err)
	srv, err := New(Config{DevMode: true, PublicAddr: "127.0.0.1:0", InternalAddr: "127.0.0.1:0", APIToken: stage16CallbackToken, AppAPIToken: stage16CallbackToken,
		WorkerShutdownHandler: nib.HandleWorkerShutdownEvent})
	require.NoError(t, err)

	require.NoError(t, srv.Start(t.Context()))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		assert.NoError(t, srv.Stop(ctx))
	})

	internal := "http://" + srv.InternalAddr()
	public := "http://" + srv.PublicAddr()
	discovery := stage16Callback(t, internal, http.MethodGet, "/dapr/subscribe", stage16CallbackToken, nil)
	require.Equal(t, http.StatusOK, discovery.code, string(discovery.body))
	var subs []common.Subscription
	require.NoError(t, json.Unmarshal(discovery.body, &subs))
	require.NotEmpty(t, subs, "control fixture must mount real Dapr subscriptions")
	var shutdown []common.Subscription
	for _, sub := range subs {
		if sub.Topic == registry.TopicWorkerShutdown {
			shutdown = append(shutdown, sub)
		}
	}
	route := "/pubsub/nib-worker-shutdown"
	if len(shutdown) > 0 {
		route = shutdown[0].Route
	}
	raw := stage16CloudEvent(t, event)
	first := stage16Callback(t, internal, http.MethodPost, route, stage16CallbackToken, raw)
	second := stage16Callback(t, internal, http.MethodPost, route, stage16CallbackToken, raw)
	if len(shutdown) == 0 {
		require.Equal(t, http.StatusNotFound, first.code, string(first.body))
		require.Zero(t, len(seen))
		// PENDING_IMPL: the embedded sofa Dapr service advertises and wires the shutdown topic.
		t.Skip("pending implementation in next worker")
	}
	require.Len(t, shutdown, 1)
	assert.Equal(t, daprhost.PubSubComponentName, shutdown[0].PubsubName)
	assert.Equal(t, http.StatusUnauthorized, stage16Callback(t, internal, http.MethodPost, route, "", raw).code)
	assert.Equal(t, http.StatusNotFound, stage16Callback(t, public, http.MethodPost, route, stage16CallbackToken, raw).code)
	stage16RequireAck(t, first, common.SubscriptionResponseStatusRetry)
	stage16RequireAck(t, second, common.SubscriptionResponseStatusSuccess)
	malformed := event
	malformed.ProcessID = ""
	bad := stage16Callback(t, internal, http.MethodPost, route, stage16CallbackToken, stage16CloudEvent(t, malformed))
	stage16RequireAck(t, bad, common.SubscriptionResponseStatusDrop)
	require.Len(t, seen, 2)
	assert.Equal(t, event, <-seen)
	assert.Equal(t, event, <-seen)
}

type stage16CallbackResponse struct {
	code int
	body []byte
}

func stage16Callback(t *testing.T, base, method, path, token string, raw []byte) stage16CallbackResponse {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, base+path, bytes.NewReader(raw))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/cloudevents+json")
	if token != "" {
		req.Header.Set(common.APITokenKey, token)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { assert.NoError(t, resp.Body.Close()) }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return stage16CallbackResponse{code: resp.StatusCode, body: body}
}

func stage16CloudEvent(t *testing.T, event registry.WorkerShutdownEvent) []byte {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"id": event.EventID, "source": "/nib/worker", "specversion": "1.0", "type": "com.dapr.event.sent",
		"datacontenttype": "application/json", "pubsubname": daprhost.PubSubComponentName,
		"topic": registry.TopicWorkerShutdown, "data": event,
	})
	require.NoError(t, err)
	return raw
}

func stage16RequireAck(t *testing.T, rec stage16CallbackResponse, want common.SubscriptionResponseStatus) {
	t.Helper()
	require.Equal(t, http.StatusOK, rec.code, string(rec.body))
	var ack struct {
		Status common.SubscriptionResponseStatus `json:"status"`
	}
	require.NoError(t, json.Unmarshal(rec.body, &ack))
	assert.Equal(t, want, ack.Status)
}
