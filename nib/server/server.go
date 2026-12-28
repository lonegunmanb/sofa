package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dapr/go-sdk/service/common"
	daprhttp "github.com/dapr/go-sdk/service/http"
	"github.com/go-chi/chi/v5"

	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/relay"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/daprhost"
	"github.com/lonegunmanb/sofa/nib/protocol"
	"github.com/lonegunmanb/sofa/nib/webui"
)

// RelaySubscriber consumes the actor outbox and wake topics on the internal
// Dapr callback listener.
type RelaySubscriber interface {
	HandleOutboxEvent(ctx context.Context, event *common.TopicEvent) (bool, error)
	HandleWakeEvent(ctx context.Context, event *common.TopicEvent) (bool, error)
}

// Config configures the standalone nib work-plane HTTP/WebSocket server.
type Config struct {
	PublicAddr             string
	InternalAddr           string
	APIToken               string
	AuthPrincipals         []AuthPrincipal
	AppAPIToken            string
	AppAPITokenProvider    func() string
	DevMode                bool
	WebUI                  http.Handler
	DisableWebUI           bool
	Tasks                  TaskClient
	DepGate                DepGateClient
	Registry               RegistryClient
	Workers                WorkerInvoker
	Dispatcher             *Dispatcher
	BlobStore              blob.Store
	BlobLegacyReadPrefixes map[string][]string
	BlobSigningKey         []byte
	BlobPresignTTL         time.Duration
	Decisions              DecisionStore
	EventJournal           EventJournalStore
	Runs                   RunStore
	Schemas                SchemaStore
	StageSnapshotProvider  func(taskID string, generation uint64) json.RawMessage
	SSEKeepaliveInterval   time.Duration
	SSEPollInterval        time.Duration
	Clock                  func() time.Time
	RegisterInternal       func(common.Service) error
	RelayBus               RelaySubscriber
	ActorHost              *ActorHostConfig
	// WorkerEventsTopic overrides the PubSub topic worker lifecycle events are
	// published to. Blank falls back to ActorHost.WorkerEventsTopic and then to
	// registry.DefaultWorkerEventsTopic.
	WorkerEventsTopic string
	// WorkerShutdownReceiver handles a decoded nib.worker.shutdown event and
	// returns the Dapr retry decision (true = RETRY, false + error = DROP).
	WorkerShutdownReceiver func(context.Context, registry.WorkerShutdownEvent) (bool, error)
}

// Server manages isolated public REST/WebSocket and internal Dapr callback listeners.
type Server struct {
	cfg             Config
	auth            *authRegistry
	hub             *WSHub
	blobSigner      *blobCapabilitySigner
	blobGrantSigner *blob.GrantSigner
	actorBus        *relay.DaprRelayBus
	evacuation      *EvacuationCoordinator
	publicRouter    *chi.Mux
	internalMux     *chi.Mux
	internalSvc     common.Service
	appTokenValue   atomic.Value
	decisionGuard   decisionIDGuard
	sseDone         chan struct{}
	sseCloseOnce    sync.Once
	sseMu           sync.Mutex
	stopMu          sync.Mutex
	stopDone        chan struct{}
	stopErr         error

	mu                sync.Mutex
	started           bool
	publicStarted     bool
	internalStarted   bool
	publicLn          net.Listener
	publicHTTP        *http.Server
	publicAddr        string
	internalAddr      string
	internalErr       chan error
	publicErr         chan error
	taskEvents        *task.TaskEventBuffer
	taskEventsOnce    sync.Once
	taskEventIngestMu sync.Mutex
	// afterTaskEventAppend is a deterministic test hook: task event ingestion
	// invokes it after TaskEventBuffer.Append accepts an event and before
	// TaskStageAggregator.Observe projects it.
	afterTaskEventAppend func()
	stages               *TaskStageAggregator
	stagesOnce           sync.Once
	resumeReplays        map[resumeReplayKey]resumeReplayEntry

	gateMu             sync.Mutex
	gateActionMu       sync.Mutex
	gateQueue          chan struct{}
	gateStopCh         chan struct{}
	gateDone           chan struct{}
	gateDrainCtx       context.Context
	gateCancel         context.CancelFunc
	gateStarted        bool
	gateStopped        bool
	gateClosed         bool
	gateEvents         []depGateEvent
	gateSpool          *depGateSpool
	gateInFlight       depGateEventSource
	gatePendingActions []pendingGateAction
	gateReadyWitness   map[readyWitnessKey]struct{}
}

// New validates security invariants and builds the dual-listener server without binding sockets.
func New(cfg Config) (*Server, error) {
	applyServerDefaults(&cfg)
	if err := ValidateListenSecurityWithPrincipals(cfg.PublicAddr, cfg.InternalAddr, cfg.APIToken, len(cfg.AuthPrincipals), cfg.DevMode); err != nil {
		return nil, err
	}
	registry, err := newAuthRegistry(cfg.APIToken, cfg.AuthPrincipals, cfg.DevMode)
	if err != nil {
		return nil, err
	}
	if err := validateWorkerEventsTopic(cfg); err != nil {
		return nil, err
	}
	legacyPrefixes, err := normalizeBlobLegacyReadPrefixes(cfg.BlobLegacyReadPrefixes)
	if err != nil {
		return nil, err
	}
	cfg.BlobLegacyReadPrefixes = legacyPrefixes
	signer, err := newBlobCapabilitySigner(cfg.BlobSigningKey, cfg.APIToken, cfg.Clock)
	if err != nil {
		return nil, err
	}
	grantSigner, err := blob.NewGrantSigner(signer.key, cfg.Clock)
	if err != nil {
		return nil, fmt.Errorf("nib server: initialize blob grant signer: %w", err)
	}
	// The registry and blob signer now own the only copies of public bearer
	// credentials; drop them from the long-lived config retained by Server.
	cfg.APIToken = ""
	cfg.AuthPrincipals = nil
	s := &Server{
		cfg:             cfg,
		auth:            registry,
		hub:             NewWSHub(0),
		blobSigner:      signer,
		blobGrantSigner: grantSigner,
		sseDone:         make(chan struct{}),
		internalAddr:    strings.TrimSpace(cfg.InternalAddr),
		taskEvents:      task.NewTaskEventBuffer(512, 2048),
	}
	if s.cfg.StageSnapshotProvider == nil {
		s.cfg.StageSnapshotProvider = s.stageAggregator().SnapshotJSON
	}
	s.appTokenValue.Store(cfg.AppAPIToken)
	s.wireDispatcher()
	s.mountEvacuationCoordinator()
	s.publicRouter = s.buildPublicRouter()
	if err := s.initInternalService(); err != nil {
		return nil, err
	}
	return s, nil
}

func normalizeBlobLegacyReadPrefixes(prefixes map[string][]string) (map[string][]string, error) {
	if len(prefixes) == 0 {
		return nil, nil
	}
	keys := make([]string, 0, len(prefixes))
	for ns := range prefixes {
		keys = append(keys, ns)
	}
	sort.Strings(keys)
	normalized := make(map[string][]string, len(prefixes))
	for _, ns := range keys {
		rawPrefixes := prefixes[ns]
		if !validBlobNamespace(ns) {
			return nil, fmt.Errorf("nib server: invalid blob legacy read namespace %q", ns)
		}
		seen := make(map[string]struct{}, len(rawPrefixes))
		list := make([]string, 0, len(rawPrefixes))
		for _, raw := range rawPrefixes {
			prefix, err := blob.ValidateLegacyCompatPrefix(raw)
			if err != nil {
				return nil, fmt.Errorf("nib server: invalid blob legacy read prefix %q for namespace %q: %w", raw, ns, err)
			}
			if _, dup := seen[prefix]; dup {
				continue
			}
			seen[prefix] = struct{}{}
			list = append(list, prefix)
		}
		normalized[ns] = list
	}
	return normalized, nil
}

// validateWorkerEventsTopic rejects a silent split between an explicit server
// topic and an explicit actor-host topic.
func validateWorkerEventsTopic(cfg Config) error {
	serverTopic := strings.TrimSpace(cfg.WorkerEventsTopic)
	actorTopic := ""
	if cfg.ActorHost != nil {
		actorTopic = strings.TrimSpace(cfg.ActorHost.WorkerEventsTopic)
	}
	if serverTopic != "" && actorTopic != "" && serverTopic != actorTopic {
		return fmt.Errorf("nib server: worker events topic mismatch: server %q != actor host %q", serverTopic, actorTopic)
	}
	return nil
}

// workerEventsTopic resolves the single authoritative worker lifecycle topic.
func (s *Server) workerEventsTopic() string {
	if s == nil {
		return registry.DefaultWorkerEventsTopic
	}
	if topic := strings.TrimSpace(s.cfg.WorkerEventsTopic); topic != "" {
		return topic
	}
	if s.cfg.ActorHost != nil {
		if topic := strings.TrimSpace(s.cfg.ActorHost.WorkerEventsTopic); topic != "" {
			return topic
		}
	}
	return registry.DefaultWorkerEventsTopic
}

func applyServerDefaults(cfg *Config) {
	if cfg == nil {
		return
	}
	if strings.TrimSpace(cfg.PublicAddr) == "" {
		cfg.PublicAddr = "127.0.0.1:8080"
	}
	if strings.TrimSpace(cfg.InternalAddr) == "" {
		cfg.InternalAddr = "127.0.0.1:0"
	}
	if cfg.Clock == nil {
		cfg.Clock = func() time.Time { return time.Now().UTC() }
	}
	if cfg.BlobPresignTTL <= 0 {
		cfg.BlobPresignTTL = blob.DefaultPresignTTL
	}
	if cfg.Decisions == nil {
		cfg.Decisions = NewMemoryDecisionStore(cfg.Clock)
	}
	if cfg.EventJournal == nil {
		cfg.EventJournal = NewMemoryEventJournalStore(EventJournalConfig{Clock: cfg.Clock})
	}
	if cfg.Runs == nil {
		cfg.Runs = NewMemoryRunStore(RunStoreConfig{Clock: cfg.Clock})
	}
	if cfg.Schemas == nil {
		cfg.Schemas = NewMemorySchemaStore(SchemaStoreConfig{Clock: cfg.Clock})
	}
	if cfg.SSEKeepaliveInterval <= 0 {
		cfg.SSEKeepaliveInterval = 15 * time.Second
	}
	if cfg.SSEPollInterval <= 0 {
		cfg.SSEPollInterval = 500 * time.Millisecond
	}
	if cfg.DisableWebUI {
		cfg.WebUI = nil
	} else if cfg.WebUI == nil {
		cfg.WebUI = webui.NewHandler()
	}
}

func (s *Server) mountEvacuationCoordinator() {
	if s.cfg.WorkerShutdownReceiver != nil {
		return
	}
	reg, ok := s.cfg.Registry.(ShutdownRegistryClient)
	if !ok || reg == nil || s.cfg.Tasks == nil || s.cfg.Workers == nil || s.cfg.Dispatcher == nil {
		return
	}
	coord := NewEvacuationCoordinator(EvacuationCoordinatorConfig{
		Registry:          reg,
		Tasks:             s.cfg.Tasks,
		Workers:           s.cfg.Workers,
		Dispatcher:        s.cfg.Dispatcher,
		WorkerEventsTopic: s.workerEventsTopic(),
		Clock:             s.cfg.Clock,
	})
	s.evacuation = coord
	s.cfg.WorkerShutdownReceiver = coord.HandleShutdownEvent
}

func (s *Server) wireDispatcher() {
	d := s.cfg.Dispatcher
	if d == nil {
		return
	}
	if d.Tasks == nil {
		d.Tasks = s.cfg.Tasks
	}
	if d.Registry == nil {
		d.Registry = s.cfg.Registry
	}
	if d.Workers == nil {
		d.Workers = s.cfg.Workers
	}
	if d.BlobStore == nil {
		d.BlobStore = s.cfg.BlobStore
	}
	if d.Clock == nil {
		d.Clock = s.cfg.Clock
	}
	if d.Hub == nil {
		d.Hub = s.hub
	}
}

func (s *Server) buildPublicRouter() *chi.Mux {
	r := chi.NewRouter()
	r.Get("/healthz", s.handleHealthz)
	r.HandleFunc("/actors/*", http.NotFound)
	r.HandleFunc("/dapr/*", http.NotFound)
	r.Route("/api/v1", func(api chi.Router) {
		api.Use(originAntiCSRFMiddleware())
		api.NotFound(func(w http.ResponseWriter, _ *http.Request) {
			writeAPIError(w, http.StatusNotFound, "NOT_FOUND", "not found")
		})
		api.Get("/ws", s.handleWebSocket)
		api.HandleFunc("/blobs/*", s.handleBlobPath)
		s.mountAuthedRoutes(api)
	})
	r.NotFound(s.handlePublicNotFound)
	return r
}

func (s *Server) handlePublicNotFound(w http.ResponseWriter, r *http.Request) {
	if r == nil || r.URL == nil {
		writeAPIError(w, http.StatusNotFound, "NOT_FOUND", "not found")
		return
	}
	raw := r.URL.Path
	cleaned := path.Clean("/" + raw)
	if isAPIPath(raw) || isAPIPath(cleaned) {
		writeAPIError(w, http.StatusNotFound, "NOT_FOUND", "not found")
		return
	}
	if isNonAPIPublicPath(raw) || isNonAPIPublicPath(cleaned) {
		http.NotFound(w, r)
		return
	}
	if s != nil && s.cfg.WebUI != nil {
		s.cfg.WebUI.ServeHTTP(w, r)
		return
	}
	writeAPIError(w, http.StatusNotFound, "NOT_FOUND", "not found")
}

func isAPIPath(p string) bool {
	return p == "/api" || strings.HasPrefix(p, "/api/")
}

func isNonAPIPublicPath(p string) bool {
	for _, prefix := range []string{"/actors", "/dapr", "/healthz", "/pubsub"} {
		if p == prefix || strings.HasPrefix(p, prefix+"/") {
			return true
		}
	}
	return false
}

func (s *Server) mountAuthedRoutes(api chi.Router) {
	api.Group(func(authed chi.Router) {
		authed.Use(bearerAuthMiddleware(s.auth))
		authed.Post("/tasks", s.handleSubmitTask)
		authed.Post("/tasks:batch", s.handleSubmitTasks)
		authed.Post("/runs", s.handleUpsertRun)
		authed.Get("/runs", s.handleListRuns)
		authed.Get("/runs/{run_id}", withNormalizedRunID(s.handleGetRun))
		authed.Get("/runs/{run_id}/topology", withNormalizedRunID(s.handleGetRunTopology))
		authed.Get("/tasks/{task_id}", s.handleGetTask)
		authed.Get("/tasks/{task_id}/events", s.handleListTaskEvents)
		authed.Get("/events", s.handleEvents)
		authed.Post("/tasks/{task_id}/pause", s.handlePauseTask)
		authed.Post("/tasks/{task_id}/resume", s.handleResumeTask)
		authed.Post("/tasks/{task_id}/cancel", s.handleCancelTask)
		authed.Post("/tasks/{task_id}/ack", s.handleAckTask)
		authed.Post("/tasks/{task_id}/decisions", s.handleEnqueueTaskDecision)
		authed.Post("/tasks/{task_id}/interact", s.handleInteractTask)
		authed.Get("/workers", s.handleListWorkers)
		authed.Put("/workers/{process_id}/taints", s.handleUpdateWorkerTaints)
		authed.Patch("/workers/{process_id}/taints", s.handleUpdateWorkerTaints)
		authed.Put("/system/auto-resume-blocked", s.handleSetAutoResumeBlocked)
		authed.Get("/decisions", s.handleListDecisions)
		authed.Post("/decisions", s.handleCreateDecision)
		authed.Post("/decisions/{id}/answer", s.handleAnswerDecision)
		authed.Put("/schemas/{service}/{executor}", s.handlePutSchema)
		authed.Get("/catalog", s.handleGetCatalog)
	})
}

func withNormalizedRunID(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		normalizeRunIDParam(r)
		next(w, r)
	}
}

func normalizeRunIDParam(r *http.Request) {
	if r == nil || r.URL == nil || r.URL.RawPath == "" {
		return
	}
	rctx := chi.RouteContext(r.Context())
	if rctx == nil {
		return
	}
	for index := len(rctx.URLParams.Keys) - 1; index >= 0; index-- {
		if rctx.URLParams.Keys[index] != "run_id" {
			continue
		}
		if decoded, err := url.PathUnescape(rctx.URLParams.Values[index]); err == nil {
			rctx.URLParams.Values[index] = decoded
		}
		return
	}
}

func (s *Server) initInternalService() error {
	internalMux := chi.NewRouter()
	internalMux.Use(internalAppTokenMiddleware(s.appToken))
	addr, err := concreteInternalAddr(s.internalAddr)
	if err != nil {
		return err
	}
	svc := daprhttp.NewServiceWithMux(addr, internalMux)
	if err := s.registerActorHost(svc); err != nil {
		return err
	}
	if err := s.registerPubSubHandlers(svc); err != nil {
		return err
	}
	if s.cfg.RegisterInternal != nil {
		if err := s.cfg.RegisterInternal(svc); err != nil {
			return fmt.Errorf("nib server: register internal handlers: %w", err)
		}
	}
	s.internalMux = internalMux
	s.internalSvc = svc
	s.internalAddr = addr
	return nil
}

func concreteInternalAddr(addr string) (string, error) {
	if strings.TrimSpace(addr) == "" {
		addr = "127.0.0.1:0"
	}
	if !strings.HasSuffix(addr, ":0") {
		return addr, nil
	}
	port, err := reserveLoopbackPort()
	if err != nil {
		return "", fmt.Errorf("nib server: reserve internal callback port: %w", err)
	}
	host, _, splitErr := net.SplitHostPort(addr)
	if splitErr != nil {
		return "", fmt.Errorf("nib server: parse internal callback addr %q: %w", addr, splitErr)
	}
	return net.JoinHostPort(host, strconv.Itoa(port)), nil
}

func (s *Server) registerActorHost(svc common.Service) error {
	if s.cfg.ActorHost == nil {
		return nil
	}
	actorCfg := *s.cfg.ActorHost
	actorCfg.WorkerEventsTopic = s.workerEventsTopic()
	actorCfg.TerminalNotifier = s.combineTerminalNotifiers(
		s.withTaskTerminalEvents(actorCfg.TerminalNotifier),
		s.TaskTerminalNotifier(),
	)
	actorCfg.ReadinessNotifier = s.combineReadinessNotifiers(
		actorCfg.ReadinessNotifier,
		s.TaskReadinessNotifier(),
	)
	actorCfg.JournalNotifier = s.combineJournalNotifiers(
		s.TaskJournalNotifier(),
		actorCfg.JournalNotifier,
	)
	bus, err := RegisterActors(svc, actorCfg)
	if err != nil {
		return err
	}
	s.actorBus = bus
	if s.cfg.RelayBus == nil {
		s.cfg.RelayBus = bus
	}
	return nil
}

type pubSubSubscription struct {
	topic  string
	route  string
	handle common.TopicEventHandler
}

func (s *Server) registerPubSubHandlers(svc common.Service) error {
	for _, sub := range s.pubSubSubscriptions() {
		handler := sub.handle
		err := svc.AddTopicEventHandler(&common.Subscription{
			PubsubName: daprhost.PubSubComponentName,
			Topic:      sub.topic,
			Route:      sub.route,
		}, func(ctx context.Context, event *common.TopicEvent) (bool, error) {
			if event == nil {
				return false, nil
			}
			return handler(ctx, event)
		})
		if err != nil {
			return fmt.Errorf("nib server: subscribe topic %q: %w", sub.topic, err)
		}
	}
	return nil
}

func (s *Server) pubSubSubscriptions() []pubSubSubscription {
	workerTopic := s.workerEventsTopic()
	subs := []pubSubSubscription{
		{
			topic: workerTopic,
			route: "/pubsub/nib-worker-events",
			handle: func(ctx context.Context, event *common.TopicEvent) (bool, error) {
				if event == nil {
					return false, nil
				}
				return s.handleWorkerLifecycleEvent(ctx, workerTopic, event.RawData)
			},
		},
		{
			topic: registry.TopicWorkerShutdown,
			route: "/pubsub/nib-worker-shutdown",
			handle: func(ctx context.Context, event *common.TopicEvent) (bool, error) {
				if event == nil {
					return false, nil
				}
				return s.HandleWorkerShutdownEvent(ctx, event.RawData)
			},
		},
		{
			topic: TopicTaskLogs,
			route: "/pubsub/nib-task-logs",
			handle: func(ctx context.Context, event *common.TopicEvent) (bool, error) {
				if event == nil {
					return false, nil
				}
				return false, s.handleTaskLogsPubSub(ctx, event.RawData)
			},
		},
	}
	if s.cfg.RelayBus != nil {
		subs = append(subs,
			pubSubSubscription{topic: protocol.TopicActorBus, route: "/pubsub/sofa-actor-bus", handle: s.cfg.RelayBus.HandleOutboxEvent},
			pubSubSubscription{topic: protocol.TopicActorWake, route: "/pubsub/sofa-actor-wake", handle: s.cfg.RelayBus.HandleWakeEvent},
		)
	}
	return subs
}

// errShutdownRetryRequested carries the receiver's explicit retry decision to
// the Dapr SDK, which only considers the retry flag alongside a non-nil error.
var errShutdownRetryRequested = errors.New("nib server: worker shutdown receiver requested retry")

// errShutdownMalformed marks a structurally incomplete shutdown event; the
// error yields DROP at the Dapr boundary so the payload is never redelivered.
var errShutdownMalformed = errors.New("nib server: malformed worker shutdown event")

// HandleWorkerShutdownEvent decodes one nib.worker.shutdown raw payload and
// forwards it to the configured receiver. Malformed or structurally incomplete
// payloads never reach the receiver and are dropped by the caller.
func (s *Server) HandleWorkerShutdownEvent(ctx context.Context, raw json.RawMessage) (bool, error) {
	var event registry.WorkerShutdownEvent
	if err := json.Unmarshal(raw, &event); err != nil {
		return false, err
	}
	if strings.TrimSpace(event.EventID) == "" || strings.TrimSpace(event.Kind) == "" || strings.TrimSpace(event.ProcessID) == "" {
		return false, errShutdownMalformed
	}
	if s.cfg.WorkerShutdownReceiver == nil {
		return false, nil
	}
	retry, err := s.cfg.WorkerShutdownReceiver(ctx, event)
	if retry && err == nil {
		return true, errShutdownRetryRequested
	}
	return retry, err
}

// SetAppAPIToken updates the expected dapr-api-token on the internal callback listener.
func (s *Server) SetAppAPIToken(token string) {
	s.appTokenValue.Store(token)
}

func (s *Server) appToken() string {
	if s.cfg.AppAPITokenProvider != nil {
		if token := s.cfg.AppAPITokenProvider(); token != "" {
			return token
		}
	}
	token, _ := s.appTokenValue.Load().(string)
	return token
}

func (s *Server) now() time.Time {
	if s.cfg.Clock != nil {
		return s.cfg.Clock().UTC()
	}
	return time.Now().UTC()
}

func (s *Server) stageAggregator() *TaskStageAggregator {
	s.stagesOnce.Do(func() {
		if s.stages == nil {
			s.stages = NewTaskStageAggregator(0, 0)
		}
	})
	return s.stages
}

// authenticateBearer resolves the bearer credential on r into a tokenless
// principal. It fails closed when no registry is configured.
func (s *Server) authenticateBearer(r *http.Request) (*AuthPrincipal, bool) {
	if s == nil || s.auth == nil {
		return nil, false
	}
	return s.auth.authenticateRequest(r)
}

// EventJournal returns the configured event journal store.
func (s *Server) EventJournal() EventJournalStore {
	if s == nil {
		return nil
	}
	return s.cfg.EventJournal
}

func (s *Server) closeSSE() {
	if s == nil || s.sseDone == nil {
		return
	}
	s.sseMu.Lock()
	defer s.sseMu.Unlock()
	s.sseCloseOnce.Do(func() { close(s.sseDone) })
}

func (s *Server) sseStopped() bool {
	if s == nil || s.sseDone == nil {
		return false
	}
	select {
	case <-s.sseDone:
		return true
	default:
		return false
	}
}

// BlobGrantSigner returns the signer used for blob grants.
func (s *Server) BlobGrantSigner() *blob.GrantSigner {
	if s == nil {
		return nil
	}
	return s.blobGrantSigner
}

// PublicHandler returns the public HTTP/WebSocket router.
func (s *Server) PublicHandler() http.Handler { return s.publicRouter }

// Runs returns the configured run store.
func (s *Server) Runs() RunStore { return s.cfg.Runs }

// Schemas returns the configured executor schema store.
func (s *Server) Schemas() SchemaStore {
	if s == nil {
		return nil
	}
	return s.cfg.Schemas
}

// InternalHandler returns the APP_API_TOKEN-protected Dapr callback router.
func (s *Server) InternalHandler() http.Handler { return s.internalMux }

// InternalService returns the Dapr callback service after construction.
func (s *Server) InternalService() common.Service { return s.internalSvc }

// Hub returns the live WebSocket event hub.
func (s *Server) Hub() *WSHub { return s.hub }

// RelayBus returns the actor relay bus created by the actor host, if any.
func (s *Server) RelayBus() *relay.DaprRelayBus { return s.actorBus }

// PublicAddr returns the bound public listener address after StartPublic.
func (s *Server) PublicAddr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.publicAddr != "" {
		return s.publicAddr
	}
	return s.cfg.PublicAddr
}

// InternalAddr returns the concrete internal Dapr callback address.
func (s *Server) InternalAddr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.internalAddr
}

// StartInternal begins serving only the internal Dapr callback listener.
func (s *Server) StartInternal(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.startInternalLocked(ctx)
}

// StartPublic begins serving only the public HTTP/WebSocket listener.
func (s *Server) StartPublic(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.startPublicLocked(ctx)
}

// Start begins serving both the public and internal listeners.
func (s *Server) Start(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started || s.publicStarted || s.internalStarted {
		return errors.New("nib server: already started")
	}
	if err := s.startPublicLocked(ctx); err != nil {
		return err
	}
	if err := s.startInternalLocked(ctx); err != nil {
		if s.publicHTTP != nil {
			_ = s.publicHTTP.Close()
		}
		s.publicStarted = false
		s.started = false
		s.publicLn = nil
		s.publicHTTP = nil
		return err
	}
	s.started = true
	return nil
}

func (s *Server) startPublicLocked(ctx context.Context) error {
	if s.publicStarted {
		return errors.New("nib server: public listener already started")
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", s.cfg.PublicAddr)
	if err != nil {
		return fmt.Errorf("nib server: listen public %q: %w", s.cfg.PublicAddr, err)
	}
	pubHTTP := &http.Server{Handler: s.publicRouter, ReadHeaderTimeout: 10 * time.Second}
	pubErr := make(chan error, 1)
	go func() {
		serveErr := pubHTTP.Serve(ln)
		if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			pubErr <- serveErr
		}
		close(pubErr)
	}()
	s.publicLn = ln
	s.publicHTTP = pubHTTP
	s.publicAddr = ln.Addr().String()
	s.publicErr = pubErr
	s.publicStarted = true
	s.started = true
	return nil
}

func (s *Server) startInternalLocked(ctx context.Context) error {
	if s.internalStarted {
		return errors.New("nib server: internal listener already started")
	}
	if s.internalAddr == "" || s.internalSvc == nil {
		return nil
	}
	intErr := make(chan error, 1)
	go func() {
		serveErr := s.internalSvc.Start()
		if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			intErr <- serveErr
		}
		close(intErr)
	}()
	if err := waitTCPReady(ctx, s.internalAddr, 5*time.Second); err != nil {
		_ = s.internalSvc.Stop()
		return fmt.Errorf("nib server: wait internal callback listener %q: %w", s.internalAddr, err)
	}
	s.internalErr = intErr
	s.internalStarted = true
	s.started = true
	return nil
}

// StopPublic gracefully closes the public listener and its subscribers.
func (s *Server) StopPublic(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.closeSSE()
	s.mu.Lock()
	pubHTTP := s.publicHTTP
	pubErr := s.publicErr
	s.publicHTTP = nil
	s.publicLn = nil
	s.publicErr = nil
	s.publicStarted = false
	if !s.internalStarted {
		s.started = false
	}
	s.mu.Unlock()

	s.hub.Close()
	var errs []error
	if pubHTTP != nil {
		errs = append(errs, shutdownPublicHTTP(ctx, pubHTTP, pubErr)...)
	}
	return errors.Join(errs...)
}

func shutdownPublicHTTP(ctx context.Context, srv *http.Server, errCh chan error) []error {
	var errs []error
	shutCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	if err := srv.Shutdown(shutCtx); err != nil {
		errs = append(errs, fmt.Errorf("shutdown public server: %w", err))
	}
	cancel()
	if errCh == nil {
		return errs
	}
	select {
	case err := <-errCh:
		if err != nil {
			errs = append(errs, err)
		}
	case <-time.After(2 * time.Second):
	}
	return errs
}

// Stop gracefully closes WebSocket subscribers, both listeners, and the actor relay bus.
func (s *Server) Stop(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.closeSSE()
	done, owner := s.beginStop()
	if !owner {
		return s.waitForStop(ctx, done)
	}
	err := s.stopOwned(ctx)
	s.stopMu.Lock()
	s.stopErr = err
	close(done)
	s.stopMu.Unlock()
	return err
}

func (s *Server) beginStop() (chan struct{}, bool) {
	s.stopMu.Lock()
	defer s.stopMu.Unlock()
	if s.stopDone != nil {
		return s.stopDone, false
	}
	s.stopDone = make(chan struct{})
	return s.stopDone, true
}

func (s *Server) waitForStop(ctx context.Context, done <-chan struct{}) error {
	select {
	case <-done:
		return s.stopResult()
	default:
	}
	select {
	case <-done:
		return s.stopResult()
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Server) stopResult() error {
	s.stopMu.Lock()
	defer s.stopMu.Unlock()
	return s.stopErr
}

func (s *Server) stopOwned(ctx context.Context) error {
	s.mu.Lock()
	notStarted := !s.started && !s.publicStarted && !s.internalStarted
	pubHTTP := s.publicHTTP
	pubErr := s.publicErr
	internalSvc := s.internalSvc
	intErr := s.internalErr
	hasInternal := s.internalStarted && s.internalAddr != ""
	s.started = false
	s.publicStarted = false
	s.internalStarted = false
	s.publicLn = nil
	s.publicHTTP = nil
	s.publicErr = nil
	s.mu.Unlock()

	s.hub.Close()
	var errs []error
	if s.evacuation != nil {
		if err := s.evacuation.stop(ctx); err != nil {
			errs = append(errs, fmt.Errorf("stop evacuation coordinator: %w", err))
		}
	}
	if pubHTTP != nil {
		errs = append(errs, shutdownPublicHTTP(ctx, pubHTTP, pubErr)...)
	}
	if err := s.stopDepGateForwarder(ctx); err != nil {
		errs = append(errs, fmt.Errorf("stop dependency gate forwarder: %w", err))
	}
	if !notStarted && hasInternal && internalSvc != nil {
		errs = append(errs, stopInternalDaprService(internalSvc, intErr)...)
	}
	if s.actorBus != nil {
		s.actorBus.Shutdown()
	}
	if journal := s.EventJournal(); journal != nil {
		if err := journal.Close(); err != nil {
			errs = append(errs, fmt.Errorf("close event journal: %w", err))
		}
	}
	if runs := s.Runs(); runs != nil {
		if err := runs.Close(); err != nil {
			errs = append(errs, fmt.Errorf("close run store: %w", err))
		}
	}
	if schemas := s.Schemas(); schemas != nil {
		if err := schemas.Close(); err != nil {
			errs = append(errs, fmt.Errorf("close schema store: %w", err))
		}
	}
	return errors.Join(errs...)
}

func stopInternalDaprService(svc common.Service, errCh chan error) []error {
	var errs []error
	if err := svc.Stop(); err != nil {
		errs = append(errs, fmt.Errorf("stop internal dapr service: %w", err))
	}
	if errCh == nil {
		return errs
	}
	select {
	case err := <-errCh:
		if err != nil {
			errs = append(errs, err)
		}
	case <-time.After(2 * time.Second):
	}
	return errs
}

func reserveLoopbackPort() (int, error) {
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port, nil
}

func waitTCPReady(ctx context.Context, addr string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		dialer := net.Dialer{Timeout: 100 * time.Millisecond}
		conn, err := dialer.DialContext(ctx, "tcp", addr)
		if err == nil {
			_ = conn.Close()
			return nil
		}
		if time.Now().After(deadline) {
			return err
		}
		time.Sleep(15 * time.Millisecond)
	}
}
