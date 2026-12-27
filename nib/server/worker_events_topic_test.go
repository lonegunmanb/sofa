package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/dapr/go-sdk/actor"
	actorconfig "github.com/dapr/go-sdk/actor/config"
	"github.com/dapr/go-sdk/actor/runtime"
	daprclient "github.com/dapr/go-sdk/client"
	"github.com/dapr/go-sdk/service/common"
	"github.com/stretchr/testify/require"

	genregistry "github.com/lonegunmanb/sofa/nib/actor/gen/registry"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/daprhost"
)

const (
	legacyWorkerTopic281b = "sofa.worker.events"
	legacyWorkerRoute281b = "/pubsub/sofa-worker-events"
	workerRoute281b       = "/pubsub/nib-worker-events"
)

func TestWorkerTopic281bAdversarial(t *testing.T) {
	// Skip the SDK fallback state client's blocking dial; the registry binds ClientProvider.
	t.Setenv("DAPR_GRPC_ENDPOINT", "")
	// Probe 1: the matrix covers server and actor-host configs, including callback-only servers.
	// Probe 2: dispatch the same worker event through topic-filtered subscribers.
	// Probe 3: independently capture the actor's actual PubSub publish and the callback's serialized frame.
	// Probe 4: mismatched non-blank settings fail before internal registration.
	// Probe 5: drive the actor and PubSub callbacks on the server assembled by New.
	for _, tc := range []struct{ name, serverTopic, actorTopic, want string }{
		{"default", "", "", "nib.worker.events"},
		{"server_only", " \tcustom.worker.events ", "", "custom.worker.events"},
		{"actor_only", " \t", " \tsofa.worker.events ", "sofa.worker.events"},
		{"matching_after_trim", " research.worker.events ", "research.worker.events", "research.worker.events"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The Dapr SDK shares its actor runtime across servers; keep host rows sequential.
			sidecar := &workerTopicDapr281b{}
			cfg := Config{DevMode: true, ActorHost: &ActorHostConfig{
				ClientProvider: func() daprclient.Client { return sidecar },
			}}
			serverField := setWorkerTopic281b(&cfg, tc.serverTopic)
			actorField := setWorkerTopic281b(cfg.ActorHost, tc.actorTopic)
			srv, client := startWorkerTopicServer281b(t, cfg)
			grantWorkerSlotViaCallback281b(t, srv, client)
			published := sidecar.startedEvent(t)
			if !serverField && !actorField {
				require.Equal(t, legacyWorkerTopic281b, published.topic)
				checkWorkerTopicCallback281b(t, srv, client, legacyWorkerTopic281b, legacyWorkerRoute281b, published.body)
				t.Skip("PENDING_IMPL: one resolved worker topic reaches the registry publisher, Dapr discovery and WebSocket fan-out on /pubsub/nib-worker-events")
			}
			require.Equal(t, tc.want, published.topic)
			checkWorkerTopicCallback281b(t, srv, client, tc.want, workerRoute281b, published.body)
		})
	}
}

func TestWorkerTopicWithoutActorHost281b(t *testing.T) {
	const cloudEvent = `{
        "id":"embedded-event-281b","source":"registry","specversion":"1.0","type":"worker.lifecycle",
        "topic":%q,"pubsubname":"sofa-pubsub","datacontenttype":"application/json",
        "data":{"event_id":"embedded-event-281b","seq":1,"kind":"task_started","process_id":"worker-281b",
            "timestamp":"2026-01-01T00:00:00Z","lease_key":"lease-281b","run_id":"run-281b","node_addr":"node-a"}
    }`
	for _, tc := range []struct{ name, setting, want string }{
		{"explicit_sofa_topic", " 	sofa.worker.events ", "sofa.worker.events"},
		{"blank_defaults_to_nib", " 	", "nib.worker.events"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{DevMode: true}
			hasField := setWorkerTopic281b(&cfg, tc.setting)
			srv, client := startWorkerTopicServer281b(t, cfg)
			if !hasField {
				body := []byte(fmt.Sprintf(cloudEvent, legacyWorkerTopic281b))
				checkWorkerTopicCallback281b(t, srv, client, legacyWorkerTopic281b, legacyWorkerRoute281b, body)
				t.Skip("PENDING_IMPL: with no ActorHost, Config.WorkerEventsTopic is trimmed or defaults to nib.worker.events for discovery and /pubsub/nib-worker-events fan-out")
			}
			body := []byte(fmt.Sprintf(cloudEvent, tc.want))
			checkWorkerTopicCallback281b(t, srv, client, tc.want, workerRoute281b, body)
		})
	}
}

func startWorkerTopicServer281b(t *testing.T, cfg Config) (*Server, *http.Client) {
	t.Helper()
	srv, err := New(cfg)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, srv.Stop(context.Background())) })
	require.NoError(t, srv.StartInternal(t.Context()))
	client := &http.Client{Timeout: 3 * time.Second}
	t.Cleanup(client.CloseIdleConnections)
	return srv, client
}

func checkWorkerTopicCallback281b(t *testing.T, srv *Server, client *http.Client, topic, route string, body []byte) {
	t.Helper()
	base := "http://" + srv.InternalAddr()
	discovery := requestWorkerCallback281b(t, client, http.MethodGet, base+"/dapr/subscribe", nil)
	require.Equal(t, http.StatusOK, discovery.status, string(discovery.body))
	var subscriptions []common.Subscription
	require.NoError(t, json.Unmarshal(discovery.body, &subscriptions))

	sub, frames, ok := srv.hub.subscribe(parseWSTopics(topic), nil)
	require.True(t, ok)
	t.Cleanup(func() { srv.hub.unsubscribe(sub) })
	if route == legacyWorkerRoute281b {
		missing := requestWorkerCallback281b(t, client, http.MethodPost, base+workerRoute281b, body)
		require.Equal(t, http.StatusNotFound, missing.status)
	}
	callback := requestWorkerCallback281b(t, client, http.MethodPost, base+route, body)
	requireWorkerDelivery281b(t, callback, frames, subscriptions, topic, route)
}

func TestActorHostWorkerTopic281b(t *testing.T) {
	for _, tc := range []struct{ setting, want string }{
		{" \t", "nib.worker.events"},
		{" \tstandalone.worker.events ", "standalone.worker.events"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			cfg := Config{ActorHost: &ActorHostConfig{}}
			hasField := setWorkerTopic281b(cfg.ActorHost, tc.setting)
			published := publishDirectRegistryWorkerEvent281b(t, *cfg.ActorHost)
			if !hasField {
				require.Equal(t, legacyWorkerTopic281b, published.topic)
				t.Skip("PENDING_IMPL: RegisterActors trims ActorHostConfig.WorkerEventsTopic and defaults blank values to nib.worker.events")
			}
			require.Equal(t, tc.want, published.topic)
		})
	}
}

func TestWorkerTopicMismatch281b(t *testing.T) {
	registrations := 0
	cfg := Config{DevMode: true, ActorHost: &ActorHostConfig{}, RegisterInternal: func(common.Service) error {
		registrations++
		return nil
	}}
	serverField := setWorkerTopic281b(&cfg, " custom.worker.events ")
	actorField := setWorkerTopic281b(cfg.ActorHost, "sofa.worker.events")
	srv, err := New(cfg)
	if srv != nil {
		t.Cleanup(func() { require.NoError(t, srv.Stop(context.Background())) })
	}
	if !serverField && !actorField {
		require.NoError(t, err)
		require.NotNil(t, srv.RelayBus())
		require.Equal(t, 1, registrations)
		t.Skip("PENDING_IMPL: server.New rejects mismatched non-blank server and actor-host worker topics")
	}
	require.Error(t, err)
	require.Nil(t, srv)
	require.Zero(t, registrations)
}

func setWorkerTopic281b(cfg any, topic string) bool {
	field := reflect.ValueOf(cfg).Elem().FieldByName("WorkerEventsTopic")
	if !field.IsValid() {
		return false
	}
	field.SetString(topic)
	return true
}

type workerCallbackResponse281b struct {
	status int
	body   []byte
}

func requestWorkerCallback281b(t *testing.T, client *http.Client, method, url string, body []byte) workerCallbackResponse281b {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, url, bytes.NewReader(body))
	require.NoError(t, err)
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/cloudevents+json")
	} else if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return workerCallbackResponse281b{status: resp.StatusCode, body: raw}
}

func requireWorkerDelivery281b(t *testing.T, callback workerCallbackResponse281b, frames <-chan []byte, subs []common.Subscription, topic, route string) {
	t.Helper()
	var workerTopics []string
	for _, sub := range subs {
		if sub.Route == legacyWorkerRoute281b || sub.Route == workerRoute281b {
			require.Equal(t, route, sub.Route)
			require.Equal(t, daprhost.PubSubComponentName, sub.PubsubName)
			workerTopics = append(workerTopics, sub.Topic)
		}
	}
	require.Equal(t, []string{topic}, workerTopics)
	require.Equal(t, http.StatusOK, callback.status, string(callback.body))
	var response common.SubscriptionResponse
	require.NoError(t, json.Unmarshal(callback.body, &response))
	require.Equal(t, common.SubscriptionResponseStatusSuccess, response.Status)
	select {
	case raw := <-frames:
		var frame WSEvent
		require.NoError(t, json.Unmarshal(raw, &frame))
		require.Equal(t, topic, frame.Topic)
		require.Equal(t, registry.WorkerEventTaskStarted, frame.Type)
		var payload registry.WorkerLifecycleEvent
		require.NoError(t, json.Unmarshal(frame.Payload, &payload))
		require.Equal(t, "worker-281b", payload.ProcessID)
		require.Equal(t, "lease-281b", payload.LeaseKey)
		require.Equal(t, "run-281b", payload.RunID)
		require.Equal(t, "node-a", payload.NodeAddr)
	default:
		t.Fatal("callback did not fan out to a subscriber filtered to the expected topic")
	}
	require.Empty(t, frames, "one callback must deliver exactly one frame")
}

type workerActorFactory281b struct {
	common.Service
	newRegistry actor.FactoryContext
}

func (s *workerActorFactory281b) RegisterActorImplFactoryContext(factory actor.FactoryContext, _ ...actorconfig.Option) {
	if factory().Type() == registry.ActorType {
		s.newRegistry = factory
	}
}

type publishedWorkerEvent281b struct {
	topic, pubsub string
	body          []byte
}

// workerTopicDapr281b replaces only the sidecar boundary: actor state and outbound publication.
type workerTopicDapr281b struct {
	daprclient.Client
	mu     sync.Mutex
	state  map[string][]byte
	events []publishedWorkerEvent281b
}

func (p *workerTopicDapr281b) GetActorState(_ context.Context, req *daprclient.GetActorStateRequest) (*daprclient.GetActorStateResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return &daprclient.GetActorStateResponse{Data: slices.Clone(p.state[req.KeyName])}, nil
}

func (p *workerTopicDapr281b) SaveStateTransactionally(_ context.Context, _, _ string, ops []*daprclient.ActorStateOperation) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.state == nil {
		p.state = make(map[string][]byte)
	}
	for _, op := range ops {
		switch op.OperationType {
		case "delete":
			delete(p.state, op.Key)
		case "upsert":
			p.state[op.Key] = slices.Clone(op.Value)
		default:
			return fmt.Errorf("unexpected registry state operation %q", op.OperationType)
		}
	}
	return nil
}

func (p *workerTopicDapr281b) PublishEvent(_ context.Context, pubsub, topic string, data any, _ ...daprclient.PublishEventOption) error {
	event, ok := data.(registry.WorkerLifecycleEvent)
	if !ok || event.Kind != registry.WorkerEventTaskStarted {
		return nil
	}
	body, err := json.Marshal(map[string]any{
		"id": event.EventID, "source": "registry", "specversion": "1.0", "type": "worker.lifecycle",
		"topic": topic, "pubsubname": pubsub, "datacontenttype": "application/json", "data": event,
	})
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.events = append(p.events, publishedWorkerEvent281b{topic: topic, pubsub: pubsub, body: body})
	return nil
}

func (*workerTopicDapr281b) RegisterActorReminder(context.Context, *daprclient.RegisterActorReminderRequest) error {
	return nil
}

func (p *workerTopicDapr281b) startedEvent(t *testing.T) publishedWorkerEvent281b {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	require.Len(t, p.events, 1, "slot grant must publish exactly one task_started CloudEvent")
	require.Equal(t, daprhost.PubSubComponentName, p.events[0].pubsub)
	return p.events[0]
}

func registerWorkerRequest281b() *registry.RegisterProcessReq {
	return &registry.RegisterProcessReq{
		ProcessID: "worker-281b", AppID: "worker-app", Arch: "linux/amd64", MaxConcurrency: 1,
		AllocatableMilliCPU: 1000, AllocatableMemoryBytes: 1 << 30,
	}
}

func claimWorkerRequest281b() *registry.ClaimSlotReq {
	return &registry.ClaimSlotReq{
		LeaseKey: "lease-281b", OwnerActorType: "TaskActor", OwnerActorID: "task-281b",
		RunID: "run-281b", NodeAddr: "node-a", NoQueue: true, MilliCPU: 100, MemoryBytes: 64 << 20,
	}
}

func grantWorkerSlotViaCallback281b(t *testing.T, srv *Server, client *http.Client) {
	t.Helper()
	// Deactivate the SDK's shared actor instance before another row replaces the factory.
	t.Cleanup(func() {
		_ = runtime.GetActorRuntimeInstanceContext().Deactivate(context.Background(), registry.ActorType, registry.GlobalActorID)
	})
	actorURL := "http://" + srv.InternalAddr() + "/actors/" + registry.ActorType + "/" + registry.GlobalActorID + "/method/"
	var registration registry.RegisterProcessResp
	invokeWorkerActor281b(t, client, actorURL+"RegisterProcess", registerWorkerRequest281b(), &registration)
	require.True(t, registration.Registered)
	var claim registry.ClaimSlotResp
	invokeWorkerActor281b(t, client, actorURL+"ClaimSlot", claimWorkerRequest281b(), &claim)
	require.True(t, claim.Granted, "%+v", claim)
	require.Equal(t, "worker-281b", claim.ProcessID)
}

func invokeWorkerActor281b(t *testing.T, client *http.Client, url string, req, reply any) {
	t.Helper()
	body, err := json.Marshal(req)
	require.NoError(t, err)
	response := requestWorkerCallback281b(t, client, http.MethodPut, url, body)
	require.Equal(t, http.StatusOK, response.status, string(response.body))
	require.NoError(t, json.Unmarshal(response.body, reply))
}

func publishDirectRegistryWorkerEvent281b(t *testing.T, host ActorHostConfig) publishedWorkerEvent281b {
	t.Helper()
	sidecar := &workerTopicDapr281b{}
	host.ClientProvider = func() daprclient.Client { return sidecar }
	capture := &workerActorFactory281b{}
	bus, err := RegisterActors(capture, host)
	require.NoError(t, err)
	t.Cleanup(bus.Shutdown)
	require.NotNil(t, capture.newRegistry)
	registryActor, ok := capture.newRegistry().(*genregistry.ProcessRegistryActor)
	require.True(t, ok)
	registryActor.SetID(registry.GlobalActorID)
	registryActor.SetStateManager(nil) // This actor binds the injected Dapr client on activation.
	registration, err := registryActor.RegisterProcess(t.Context(), registerWorkerRequest281b())
	require.NoError(t, err)
	require.True(t, registration.Registered)
	claim, err := registryActor.ClaimSlot(t.Context(), claimWorkerRequest281b())
	require.NoError(t, err)
	require.True(t, claim.Granted, "%+v", claim)
	return sidecar.startedEvent(t)
}
