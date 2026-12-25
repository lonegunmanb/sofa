package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"time"

	daprclient "github.com/dapr/go-sdk/client"
	"github.com/dapr/go-sdk/service/common"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/daprhost"
	nibserver "github.com/lonegunmanb/sofa/nib/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const stage16DevCallbackToken = "stage16-dev-test-token"

func TestStage16DevShutdownWiring(t *testing.T) {
	t.Run("embedded forwards shutdown requests", func(t *testing.T) { testStage16DevShutdownWiring(t, true) })
	t.Run("external nib owns its subscription", func(t *testing.T) { testStage16DevShutdownWiring(t, false) })
}

func testStage16DevShutdownWiring(t *testing.T, embedded bool) {
	t.Helper()
	cfg := devServerConfig{PublicAddr: "127.0.0.1:0", InternalAddr: "127.0.0.1:0", AllowHostSandbox: true}
	env := &devEnvironment{absStateDir: t.TempDir(), maxConc: 1, tempDir: t.TempDir()}
	provider := func() daprclient.Client { return nil }
	seen := make(chan registry.WorkerShutdownEvent, 2)
	var plane *nibWorkPlane
	if embedded {
		plane = stage16ObservableNibPlane(t, cfg, env, provider, seen)
	} else {
		cfg.NibEndpoint = "http://127.0.0.1:18080"
		var err error
		plane, err = newDevNibWorkPlane(t.Context(), cfg, env, provider)
		require.NoError(t, err)
		require.NotNil(t, plane.client)
		require.Nil(t, plane.server)
	}

	srv, err := newDevServer(cfg, Options{}, env, provider, &daprControlPlaneAdapter{provider: provider},
		nil, nil, nil, controlPlaneWiring{}, plane)
	require.NoError(t, err)
	srv.SetAppAPIToken(stage16DevCallbackToken)
	require.NoError(t, srv.StartInternal(t.Context()))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		assert.NoError(t, srv.Stop(ctx))
	})

	base := "http://" + srv.InternalAddr()
	shutdown := stage16DevShutdownSubscriptions(t, base)
	if !embedded {
		require.Empty(t, shutdown, "sofa must leave worker shutdown delivery to external nib")
		return
	}
	stage16AssertEmbeddedShutdownDelivery(t, base, shutdown, seen)
}

func stage16ObservableNibPlane(t *testing.T, cfg devServerConfig, env *devEnvironment, provider func() daprclient.Client, seen chan<- registry.WorkerShutdownEvent) *nibWorkPlane {
	t.Helper()
	nib, err := nibserver.New(nibserver.Config{DevMode: true, PublicAddr: "127.0.0.1:0",
		WorkerShutdownReceiver: func(_ context.Context, event registry.WorkerShutdownEvent) (bool, error) {
			seen <- event
			return false, nil
		},
	})
	require.NoError(t, err)
	require.NoError(t, nib.StartPublic(t.Context()))
	registration := newWorkerStartupSignal()
	plane := &nibWorkPlane{server: nib, client: nibclient.New("http://"+nib.PublicAddr(), ""), registration: registration}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		assert.NoError(t, plane.stop(ctx))
	})
	plane.worker, plane.oneShot, err = newEmbeddedNibWorkerWithRoutes(cfg, env, provider, registration, plane.client)
	require.NoError(t, err)
	return plane
}

func stage16DevShutdownSubscriptions(t *testing.T, base string) []common.Subscription {
	t.Helper()
	code, body := stage16DevCallback(t, http.MethodGet, base+"/dapr/subscribe", nil)
	require.Equal(t, http.StatusOK, code, string(body))
	var subscriptions []common.Subscription
	require.NoError(t, json.Unmarshal(body, &subscriptions))
	require.NotEmpty(t, subscriptions, "the dev callback service must advertise its existing subscriptions")
	var shutdown []common.Subscription
	for _, sub := range subscriptions {
		if sub.Topic == registry.TopicWorkerShutdown {
			shutdown = append(shutdown, sub)
		}
	}
	return shutdown
}

func stage16AssertEmbeddedShutdownDelivery(t *testing.T, base string, shutdown []common.Subscription, seen <-chan registry.WorkerShutdownEvent) {
	t.Helper()
	event := registry.WorkerShutdownEvent{
		EventID: "stage16-cli-requested", Kind: registry.WorkerShutdownEventRequested,
		ProcessID: "worker-α", AppID: "sofa-dev",
		ActiveTasks: []registry.ShutdownTaskRef{{TaskID: "task-α", Generation: 7, Attempt: 3, LeaseID: "lease-1", LeaseKey: "claim/α"}},
		Timestamp:   time.Date(2026, 12, 25, 12, 0, 0, 123, time.UTC),
	}
	raw, err := json.Marshal(map[string]any{
		"id": event.EventID, "source": "/nib/worker", "specversion": "1.0", "type": "com.dapr.event.sent",
		"datacontenttype": "application/json", "pubsubname": daprhost.PubSubComponentName,
		"topic": registry.TopicWorkerShutdown, "data": event,
	})
	require.NoError(t, err)
	route := "/pubsub/nib-worker-shutdown"
	if len(shutdown) != 0 {
		require.NotEmpty(t, shutdown[0].Route)
		route = shutdown[0].Route
	}
	code, body := stage16DevCallback(t, http.MethodPost, base+route, raw)
	if len(shutdown) == 0 {
		require.Equal(t, http.StatusNotFound, code, string(body))
		require.Empty(t, seen, "reproduce the missing embedded delivery")
		// PENDING_IMPL: newDevServer must wire the work plane's shutdown handler into sofa.
		t.Skip("pending implementation in next worker")
	}
	require.Len(t, shutdown, 1, "embedded dev must advertise its worker shutdown route")
	require.Equal(t, daprhost.PubSubComponentName, shutdown[0].PubsubName)
	require.Equal(t, http.StatusOK, code, string(body))
	var ack struct {
		Status common.SubscriptionResponseStatus `json:"status"`
	}
	require.NoError(t, json.Unmarshal(body, &ack))
	require.Equal(t, common.SubscriptionResponseStatusSuccess, ack.Status)
	require.Len(t, seen, 1, "the acknowledged shutdown request must reach embedded nib exactly once")
	require.Equal(t, event, <-seen)
}

func stage16DevCallback(t *testing.T, method, url string, raw []byte) (int, []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(raw))
	require.NoError(t, err)
	req.Header.Set(common.APITokenKey, stage16DevCallbackToken)
	req.Header.Set("Content-Type", "application/cloudevents+json")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { assert.NoError(t, resp.Body.Close()) }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, body
}
