package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	daprclient "github.com/dapr/go-sdk/client"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/server"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	sandboxspec "github.com/lonegunmanb/sofa/nib/sandbox/spec"
)

func TestSofaBrandCompatibilityAdversarial(t *testing.T) {
	// Probe 1: the server advertises the worker topic and the standalone worker publishes on the same component.
	// Probe 2: the worker lifecycle and sidecar event subscriptions have separate routes.
	// Probe 3: literal expectations are independent of brand defaults.
	// Probe 4: N/A (discovery, publication and mount rendering do not update persisted state).
	// Probe 5: use both server constructors and their HTTP callbacks, standalone worker startup, and executor's shared mount renderer.
	t.Run("server subscription", assertSofaServerBrand301b)
	t.Run("distributed server subscription", assertDistributedSofaServerBrand301b)
	t.Run("standalone worker publish", assertSofaWorkerBrand301b)
	t.Run("executor sandbox mounts", assertSofaExecutorMountBrand301b)
}

func assertSofaServerBrand301b(t *testing.T) {
	t.Helper()
	cfg := devServerConfig{PublicAddr: "127.0.0.1:0", InternalAddr: "127.0.0.1:0", AllowHostSandbox: true}
	env := &devEnvironment{absStateDir: t.TempDir(), maxConc: 1, tempDir: t.TempDir()}
	provider := func() daprclient.Client { return nil }
	plane, err := newDevNibWorkPlane(t.Context(), cfg, env, provider)
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, plane.stop(ctx))
	})
	srv, err := newDevServer(cfg, Options{}, env, provider, &daprControlPlaneAdapter{provider: provider},
		nil, nil, nil, controlPlaneWiring{}, plane)
	require.NoError(t, err)
	srv.SetAppAPIToken(stage16DevCallbackToken)
	assertSofaSubscriptionDiscovery301b(t, srv, true)
}

func assertDistributedSofaServerBrand301b(t *testing.T) {
	t.Helper()
	stateDir := t.TempDir()
	cfg := distributedServerConfig{
		PublicAddr:   "127.0.0.1:0",
		InternalAddr: "127.0.0.1:0",
		APIToken:     "brand-compat-test",
		AppAPIToken:  stage16DevCallbackToken,
		StateDir:     stateDir,
		RuntimeBin:   filepath.Join(stateDir, "unavailable-runtime"),
	}
	env, err := prepareDistributedEnvironment(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = env.Close() })
	provider := func() daprclient.Client { return nil }
	srv, err := newDistributedServer(cfg, Options{}, env, provider, nil, nil, controlPlaneWiring{}, nil)
	require.NoError(t, err)
	assertSofaSubscriptionDiscovery301b(t, srv, false)
}

func assertSofaSubscriptionDiscovery301b(t *testing.T, srv *server.Server, embedded bool) {
	t.Helper()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, srv.Stop(ctx))
	})

	require.NoError(t, srv.StartInternal(t.Context()))

	code, raw := stage16DevCallback(t, http.MethodGet, "http://"+srv.InternalAddr()+"/dapr/subscribe", nil)
	require.Equal(t, http.StatusOK, code, string(raw))
	type routeRule struct {
		Match string `json:"match"`
		Path  string `json:"path"`
	}
	var subscriptions []struct {
		PubSubName string `json:"pubsubname"`
		Route      string `json:"route"`
		Topic      string `json:"topic"`
		Routes     struct {
			Default string      `json:"default"`
			Rules   []routeRule `json:"rules"`
		} `json:"routes"`
	}
	require.NoError(t, json.Unmarshal(raw, &subscriptions))
	wantRoutes := map[string]string{"sofa.worker.events": "/pubsub/sofa-worker-events"}
	if embedded {
		wantRoutes["sofa.node.sidecar"] = "/pubsub/sofa-node-sidecar"
	}
	seen := make(map[string]bool)
	for _, sub := range subscriptions {
		want, ok := wantRoutes[sub.Topic]
		if !ok {
			continue
		}
		require.False(t, seen[sub.Topic], "duplicate subscription for %q", sub.Topic)
		require.Equal(t, "sofa-pubsub", sub.PubSubName, "topic %q", sub.Topic)
		route := sub.Route
		if route == "" {
			route = sub.Routes.Default
		}
		require.Equal(t, want, route, "topic %q", sub.Topic)
		seen[sub.Topic] = true
		if embedded && sub.Topic == "sofa.worker.events" {
			require.Contains(t, sub.Routes.Rules, routeRule{"true", "/pubsub/sofa-worker-events-journal"})
		}
	}
	require.Len(t, seen, len(wantRoutes), string(raw))
}

func assertSofaWorkerBrand301b(t *testing.T) {
	t.Helper()
	spy := &recordedPubSub{}
	client := &recordingDaprClient{pubsub: spy}
	opts := captureFactoryOptions(t, func() error {
		return startStandaloneWorker(t.Context(), nil,
			&workerCommandConfig{runtimeBin: "/nonexistent-podman-brand"},
			&workerStartup{listen: "127.0.0.1:0", tempDir: t.TempDir()}, nil,
			func() daprclient.Client { return client })
	})
	require.NotNil(t, opts.SidecarEventSink)
	event := runner.SidecarEvent{
		RunID: "brand-run", NodeAddr: "worker.brand", Epoch: 1, Kind: "session_closed",
		Timestamp: time.Unix(1, 0).UTC(),
	}
	require.NoError(t, opts.SidecarEventSink.EmitSidecarEvent(t.Context(), event))
	require.Equal(t, []pubSubRecord{{pubsub: "sofa-pubsub", topic: "sofa.node.sidecar", data: event}}, spy.snapshot())
}

func assertSofaExecutorMountBrand301b(t *testing.T) {
	t.Helper()
	// The renderer is shared by the runner used in the sofa-executor command.
	ro, rw := t.TempDir(), t.TempDir()
	spec := runner.BuildManagedContainerSpec(runner.SofaNodeContainerSpec{
		Sandbox: sandboxspec.SandboxConfig{Runtime: "docker", Image: "alpine:3", Network: "bridge"},
		HostOS:  "linux", HostWorkspaceDir: t.TempDir(), ContainerName: "brand-test",
		SofaRORootDir: ro, SofaRWRootDir: rw,
	})
	mounts, err := sandboxruntime.ManagedContainerMountDescriptors(spec, t.TempDir())
	require.NoError(t, err)
	layout, err := sandboxruntime.ManagedContainerLayout(spec)
	require.NoError(t, err)
	require.Equal(t, "/.sofa", layout.ContainerRoot)
	for _, want := range []sandboxspec.MountDescriptor{
		{Source: ro, Target: "/.sofa/ro", ReadOnly: true},
		{Source: rw, Target: "/.sofa/rw"},
	} {
		require.Contains(t, mounts, want)
	}
}
