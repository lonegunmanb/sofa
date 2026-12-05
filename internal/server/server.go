package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dapr/go-sdk/service/common"
	daprhttp "github.com/dapr/go-sdk/service/http"
	"github.com/go-chi/chi/v5"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/blob"
	harnessinstaller "github.com/lonegunmanb/sofa/internal/harness/installer"
)

const (
	// DefaultStallTimeout bounds how long a harness session may stay silent before the
	// StallWatchdog aborts and resumes it. 10m covers a single non-streaming reasoning window
	// of slow models while still self-healing a genuine deadlock within ten minutes instead of
	// hanging the run indefinitely.
	DefaultStallTimeout = 10 * time.Minute
	// DefaultWatchdogCheckInterval is how often the StallWatchdog samples session activity.
	DefaultWatchdogCheckInterval = 1 * time.Second
)

// RunStartDefaults provides server-level defaults applied when invoking RunActor.StartRun.
type RunStartDefaults struct {
	RequiredArch          string
	TargetPlatform        *harnessinstaller.Platform
	MaxGatekeeperReworks  int
	MaxArtifactReworks    int
	StallTimeout          time.Duration
	WatchdogCheckInterval time.Duration
}

// RelaySubscriber consumes the async Actor relay topics that arrive on the internal Dapr
// callback listener. *relay.DaprRelayBus satisfies it; a nil value disables the subscriptions.
type RelaySubscriber interface {
	HandleOutboxEvent(ctx context.Context, event *common.TopicEvent) (bool, error)
	HandleWakeEvent(ctx context.Context, event *common.TopicEvent) (bool, error)
}

// Config configures the dual-port REST/WebSocket and Dapr internal callback Server.
type Config struct {
	PublicAddr          string
	InternalAddr        string
	APIToken            string
	AppAPIToken         string
	AppAPITokenProvider func() string
	DevMode             bool
	// AllowHostSandbox opts a distributed (non-dev) server into accepting plans that declare a
	// `runtime = "host"` sandbox. It is always true in dev mode; see hostSandboxAllowed.
	AllowHostSandbox bool
	PreviewSecret    []byte
	PreviewTicketTTL time.Duration
	MaxUploadBytes   int64
	Backend          Backend
	BlobStore        blob.Store
	// RelayBus consumes `sofa.actor.bus` / `sofa.actor.wake` PubSub traffic on the internal Dapr
	// listener only. It is nil in deployments without an async relay.
	RelayBus RelaySubscriber
	// Workers is the read-only ProcessRegistryActor boundary backing GET /api/v1/workers.
	// A nil lister is a first-class 503 state (distributed mode without a reachable sidecar).
	Workers          WorkerLister
	UIHandler        http.Handler
	RegisterInternal func(svc common.Service) error
	RunDefaults      RunStartDefaults
	Clock            func() time.Time
	// BranchAnchorer materializes the branch pointers a diverged Run depends on. It is nil when the
	// deployment cannot reach a Git remote, in which case `POST .../diverge` answers 503.
	BranchAnchorer BranchAnchorer
}

// Server manages physically isolated public REST/WebSocket and internal Dapr callback listeners.
// relayDispatchQueueCapacity bounds the async relay delivery backlog. Overflow falls back to an
// inline delivery so an envelope is never dropped.
const relayDispatchQueueCapacity = 1024

type Server struct {
	cfg           Config
	hub           *WSHub
	ticketSigner  *previewTicketSigner
	publicRouter  *chi.Mux
	internalMux   *chi.Mux
	internalSvc   common.Service
	appTokenValue atomic.Value

	mu              sync.Mutex
	started         bool
	publicStarted   bool
	internalStarted bool
	publicLn        net.Listener
	publicHTTP      *http.Server
	publicAddr      string
	internalAddr    string
	internalErr     chan error
	publicErr       chan error

	// sessionRuntimeMu guards the lazily-initialised session-runtime digest cache. It is never
	// held across blob I/O: lookups and stores are short critical sections.
	sessionRuntimeMu      sync.Mutex
	sessionRuntimeEntries map[string]sessionRuntimeCacheEntry
	sessionRuntimeOrder   []string

	// planVarsMu guards the bounded immutable per-PlanSHA256 input-variable projection cache. It is
	// never held across blob I/O: lookups and stores are short critical sections.
	planVarsMu      sync.Mutex
	planVarsEntries map[string]planVarsEntry
	planVarsOrder   []string

	// planArchiveMu guards the bounded per-PlanSHA256 compiled-archive cache so opening the node
	// editor twice never re-downloads or re-unpacks the same plan. It is never held across blob I/O.
	planArchiveMu      sync.Mutex
	planArchiveEntries map[string]planArchiveEntry
	planArchiveOrder   []string

	// relayQueue serialises relay envelope delivery off the publisher's actor turn. Dapr's
	// in-memory pubsub delivers synchronously, so invoking the target actor inline from the
	// subscription handler blocks the publisher, and a self-addressed wake can only time out.
	relayOnce   sync.Once
	relayMu     sync.Mutex
	relayCancel context.CancelFunc
	relayWG     sync.WaitGroup
	relayQueue  chan relayJob
}

// relayJob is one relay envelope waiting to be handled out of the publisher's turn. ctx is detached
// from the delivery request so the handler is not cancelled the moment Dapr has been acknowledged.
type relayJob struct {
	ctx     context.Context
	event   *common.TopicEvent
	handler func(context.Context, *common.TopicEvent) (bool, error)
}

// New validates security invariants and builds the dual-port Server without binding sockets yet.
func New(cfg Config) (*Server, error) {
	if strings.TrimSpace(cfg.PublicAddr) == "" {
		cfg.PublicAddr = "127.0.0.1:8080"
	}
	if err := ValidateListenSecurity(cfg.PublicAddr, cfg.InternalAddr, cfg.APIToken, cfg.DevMode); err != nil {
		return nil, err
	}
	if cfg.PreviewTicketTTL <= 0 {
		cfg.PreviewTicketTTL = 5 * time.Minute
	}
	if cfg.MaxUploadBytes <= 0 {
		cfg.MaxUploadBytes = defaultMaxUploadBytes
	}
	if cfg.Clock == nil {
		cfg.Clock = func() time.Time { return time.Now().UTC() }
	}

	signer, err := newPreviewTicketSigner(cfg.PreviewSecret, cfg.APIToken, cfg.Clock)
	if err != nil {
		return nil, err
	}

	s := &Server{
		cfg:          cfg,
		hub:          NewWSHub(defaultWSClientBuffer),
		ticketSigner: signer,
		internalAddr: strings.TrimSpace(cfg.InternalAddr),
		relayQueue:   make(chan relayJob, relayDispatchQueueCapacity),
	}
	s.appTokenValue.Store(cfg.AppAPIToken)

	s.publicRouter = s.buildPublicRouter()

	if err := s.initInternalService(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Server) buildPublicRouter() *chi.Mux {
	r := chi.NewRouter()
	r.Get("/healthz", s.handleHealthz)

	// Explicitly block Dapr actor/runtime paths on the public listener even when UIHandler is set.
	r.HandleFunc("/actors/*", http.NotFound)
	r.HandleFunc("/dapr/*", http.NotFound)

	r.Route("/api/v1", func(api chi.Router) {
		api.Use(originAntiCSRFMiddleware())

		// WebSocket route authenticates via Bearer header or Sec-WebSocket-Protocol subprotocol.
		api.Get("/ws", s.handleWebSocket)

		// Artifact preview content route authenticates via Bearer header or scoped ?ticket=.
		api.Get("/runs/{run_id}/artifacts/{artifact_id}/content", s.handleArtifactContent)

		// Decision widget content is agent-authored HTML and is ticket-only (zero egress).
		api.Get("/runs/{run_id}/decisions/{card_id}/widget", s.handleDecisionWidgetContent)

		// All remaining /api/v1/* endpoints strictly enforce Bearer auth when APIToken is set.
		api.Group(func(authed chi.Router) {
			authed.Use(bearerAuthMiddleware(s.cfg.APIToken))

			authed.Post("/runs", s.handleCreateRun)
			authed.Get("/runs", s.handleListRuns)
			authed.Get("/runs/{run_id}", s.handleGetRun)
			authed.Post("/runs/{run_id}/pause", s.handlePauseRun)
			authed.Post("/runs/{run_id}/resume", s.handleResumeRun)
			authed.Delete("/runs/{run_id}", s.handleDeleteRun)

			authed.Get("/runs/{run_id}/nodes/{node_id}", s.handleGetNode)
			authed.Get("/runs/{run_id}/nodes/{node_id}/logs", s.handleGetNodeLogs)
			authed.Get("/runs/{run_id}/nodes/{node_id}/hcl", s.handleNodeHCL)
			authed.Post("/runs/{run_id}/nodes/{node_id}/diverge", s.handleDivergeRun)
			authed.Post("/runs/{run_id}/nodes/{node_id}/rerun", s.handleRerunNode)
			authed.Get("/runs/{run_id}/nodes/{node_id}/messages", s.handleListBoardMessages)
			authed.Post("/runs/{run_id}/nodes/{node_id}/messages", s.handlePostBoardMessage)
			authed.Post("/runs/{run_id}/nodes/{node_id}/diary-messages", s.handlePostBoardMessage)

			authed.Post("/runs/{run_id}/artifacts/{artifact_id}/preview-ticket", s.handleMintPreviewTicket)

			authed.Get("/workers", s.handleListWorkers)

			authed.Get("/decisions", s.handleListDecisions)
			authed.Get("/decisions/{id}", s.handleGetDecision)
			authed.Post("/decisions/{id}/respond", s.handleRespondDecision)
			authed.Post("/runs/{run_id}/decisions/{card_id}/widget-ticket", s.handleMintDecisionWidgetTicket)

			authed.Get("/envs", s.handleListEnvs)
			authed.Put("/envs", s.handleUpsertEnvs)
			authed.Put("/envs/{name}", s.handleUpsertEnvs)
			authed.Delete("/envs", s.handleDeleteEnvs)
			authed.Delete("/envs/{name}", s.handleDeleteEnvs)

			authed.Get("/secrets", s.handleListSecrets)
			authed.Put("/secrets", s.handleUpsertSecrets)
			authed.Put("/secrets/{name}", s.handleUpsertSecrets)
			authed.Delete("/secrets", s.handleDeleteSecrets)
			authed.Delete("/secrets/{name}", s.handleDeleteSecrets)

			authed.Get("/vars", s.handleListVars)
			authed.Put("/vars", s.handleUpsertVars)
			authed.Delete("/vars/{name}", s.handleDeleteVar)
			authed.Get("/runs/{run_id}/vars", s.handleGetRunVars)
			authed.Post("/runs/{run_id}/fork", s.handleForkRun)
		})
	})

	r.NotFound(func(w http.ResponseWriter, req *http.Request) {
		p := ""
		if req != nil && req.URL != nil {
			p = req.URL.Path
		}
		if isReservedPublicPrefix(p) {
			writeJSONError(w, http.StatusNotFound, "not found")
			return
		}
		if s.cfg.UIHandler != nil {
			s.cfg.UIHandler.ServeHTTP(w, req)
			return
		}
		http.NotFound(w, req)
	})
	return r
}

func isReservedPublicPrefix(p string) bool {
	for _, prefix := range []string{"/api", "/actors", "/dapr", "/pubsub"} {
		if p == prefix || strings.HasPrefix(p, prefix+"/") {
			return true
		}
	}
	return false
}

func (s *Server) initInternalService() error {
	internalMux := chi.NewRouter()
	internalMux.Use(internalAppTokenMiddleware(func() string {
		if s.cfg.AppAPITokenProvider != nil {
			if v := s.cfg.AppAPITokenProvider(); v != "" {
				return v
			}
		}
		tok, _ := s.appTokenValue.Load().(string)
		return tok
	}))

	addr := s.internalAddr
	if addr == "" {
		addr = "127.0.0.1:0"
	}
	if strings.HasSuffix(addr, ":0") {
		port, err := reserveLoopbackPort()
		if err != nil {
			return fmt.Errorf("server: reserve internal callback port: %w", err)
		}
		host, _, _ := net.SplitHostPort(addr)
		addr = net.JoinHostPort(host, fmt.Sprintf("%d", port))
		if s.internalAddr != "" {
			s.internalAddr = addr
		}
	}

	svc := daprhttp.NewServiceWithMux(addr, internalMux)
	if err := s.registerPubSubHandlers(svc); err != nil {
		return err
	}
	if s.cfg.RegisterInternal != nil {
		if err := s.cfg.RegisterInternal(svc); err != nil {
			return fmt.Errorf("server: register internal handlers: %w", err)
		}
	}
	s.internalMux = internalMux
	s.internalSvc = svc
	return nil
}

// SetAppAPIToken updates the expected dapr-api-token on the internal callback listener.
func (s *Server) SetAppAPIToken(token string) {
	s.appTokenValue.Store(token)
}

// PublicHandler returns the public HTTP/WebSocket router (without /actors/* or /dapr/*).
func (s *Server) PublicHandler() http.Handler {
	return s.publicRouter
}

// InternalHandler returns the APP_API_TOKEN-protected Dapr callback router.
func (s *Server) InternalHandler() http.Handler {
	return s.internalMux
}

// InternalService returns the underlying Dapr common.Service attached to the internal listener.
func (s *Server) InternalService() common.Service {
	return s.internalSvc
}

// Hub returns the WebSocket fan-out hub.
func (s *Server) Hub() *WSHub {
	return s.hub
}

// PublicAddr returns the bound public listener address after Start (or configured address before Start).
func (s *Server) PublicAddr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.publicAddr != "" {
		return s.publicAddr
	}
	return s.cfg.PublicAddr
}

// InternalAddr returns the bound internal Dapr callback address.
func (s *Server) InternalAddr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.internalAddr
}

// HandlePubSubEvent injects a raw PubSub event payload into the WebSocket hub. Run-state events
// also invalidate the cached projection first, so the very first refetch a live dashboard makes
// after the event already observes the new state.
func (s *Server) HandlePubSubEvent(ctx context.Context, topic string, rawData []byte) error {
	if topic == run.DefaultRunEventsTopic {
		var payload struct {
			RunID string `json:"run_id"`
		}
		if err := json.Unmarshal(rawData, &payload); err == nil {
			s.invalidateRunCache(payload.RunID)
		}
	}
	return s.hub.HandlePubSubEvent(ctx, topic, rawData)
}

// invalidateRunCache drops the cached projection of one Run when the backend caches at all.
func (s *Server) invalidateRunCache(runID string) {
	id := strings.TrimSpace(runID)
	if id == "" {
		return
	}
	if invalidator, ok := s.cfg.Backend.(RunCacheInvalidator); ok {
		invalidator.InvalidateRun(id)
	}
}

// MintPreviewTicket creates a short-lived HMAC-SHA256 preview ticket scoped strictly to (runID, artifactID).
func (s *Server) MintPreviewTicket(runID, artifactID string, ttl time.Duration) (string, time.Time, error) {
	return s.ticketSigner.mint(runID, artifactID, ttl)
}

// VerifyPreviewTicket validates a preview ticket's signature, expiry, and (runID, artifactID) scope.
func (s *Server) VerifyPreviewTicket(ticket, runID, artifactID string) error {
	return s.ticketSigner.verify(ticket, runID, artifactID)
}

// StartInternal begins serving only the internal Dapr callback server.
func (s *Server) StartInternal(_ context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.startInternalLocked()
}

// StartPublic begins serving only the public HTTP/WebSocket listener.
func (s *Server) StartPublic(_ context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.startPublicLocked()
}

// Start begins serving the public HTTP/WebSocket listener and, when configured, the internal Dapr callback server.
func (s *Server) Start(_ context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started || s.publicStarted || s.internalStarted {
		return errors.New("server: already started")
	}

	if err := s.startPublicLocked(); err != nil {
		return err
	}
	if err := s.startInternalLocked(); err != nil {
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

func (s *Server) startPublicLocked() error {
	if s.publicStarted {
		return errors.New("server: public listener already started")
	}
	ln, err := net.Listen("tcp", s.cfg.PublicAddr)
	if err != nil {
		return fmt.Errorf("server: listen public %q: %w", s.cfg.PublicAddr, err)
	}
	pubHTTP := &http.Server{
		Handler:           s.publicRouter,
		ReadHeaderTimeout: 10 * time.Second,
	}
	pubErr := make(chan error, 1)
	go func() {
		err := pubHTTP.Serve(ln)
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			pubErr <- err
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

func (s *Server) startInternalLocked() error {
	if s.internalStarted {
		return errors.New("server: internal listener already started")
	}
	if s.internalAddr != "" && s.internalSvc != nil {
		intErr := make(chan error, 1)
		go func() {
			err := s.internalSvc.Start()
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				intErr <- err
			}
			close(intErr)
		}()
		if err := waitTCPReady(s.internalAddr, 5*time.Second); err != nil {
			_ = s.internalSvc.Stop()
			return fmt.Errorf("server: wait internal callback listener %q: %w", s.internalAddr, err)
		}
		s.internalErr = intErr
		s.internalStarted = true
		s.started = true
	}
	return nil
}

// StopPublic gracefully closes only the public listener and the WebSocket hub, leaving the internal
// Dapr callback server alive so in-flight async work can still report. It is idempotent.
func (s *Server) StopPublic(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	pubHTTP := s.publicHTTP
	pubErr := s.publicErr
	s.publicHTTP = nil
	s.publicLn = nil
	s.publicErr = nil
	s.publicStarted = false
	s.mu.Unlock()

	s.hub.Close()

	var errs []error
	if pubHTTP != nil {
		shutCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		if err := pubHTTP.Shutdown(shutCtx); err != nil && !errors.Is(err, context.Canceled) {
			errs = append(errs, fmt.Errorf("shutdown public server: %w", err))
		}
		cancel()
		if pubErr != nil {
			select {
			case err := <-pubErr:
				if err != nil {
					errs = append(errs, err)
				}
			case <-time.After(2 * time.Second):
			}
		}
	}
	return errors.Join(errs...)
}

// Stop gracefully closes WebSocket subscribers, the public listener, and the internal Dapr callback server.
func (s *Server) Stop(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	if !s.started && !s.publicStarted && !s.internalStarted {
		s.mu.Unlock()
		s.stopRelay(ctx)
		s.hub.Close()
		return nil
	}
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
	s.mu.Unlock()

	// The relay worker must finish while the internal Dapr app is still serving actor invocations.
	s.stopRelay(ctx)
	s.hub.Close()

	var errs []error
	if pubHTTP != nil {
		shutCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		if err := pubHTTP.Shutdown(shutCtx); err != nil {
			errs = append(errs, fmt.Errorf("shutdown public server: %w", err))
		}
		cancel()
		if pubErr != nil {
			select {
			case err := <-pubErr:
				if err != nil {
					errs = append(errs, err)
				}
			case <-time.After(2 * time.Second):
			}
		}
	}

	if hasInternal && internalSvc != nil {
		if err := internalSvc.Stop(); err != nil {
			errs = append(errs, fmt.Errorf("stop internal dapr service: %w", err))
		}
		if intErr != nil {
			select {
			case err := <-intErr:
				if err != nil {
					errs = append(errs, err)
				}
			case <-time.After(2 * time.Second):
			}
		}
	}

	return errors.Join(errs...)
}

// enqueueRelay hands one relay envelope to the serial delivery worker so the publishing actor turn
// never waits for the target actor. A saturated queue falls back to an inline delivery: correctness
// (an envelope must reach its target) outranks latency under backpressure.
func (s *Server) enqueueRelay(handler func(context.Context, *common.TopicEvent) (bool, error), ctx context.Context, event *common.TopicEvent) {
	if handler == nil || event == nil {
		return
	}
	s.relayOnce.Do(s.startRelayWorker)
	job := relayJob{ctx: context.WithoutCancel(ctx), event: event, handler: handler}
	select {
	case s.relayQueue <- job:
	default:
		_, _ = job.handler(job.ctx, job.event)
	}
}

func (s *Server) startRelayWorker() {
	ctx, cancel := context.WithCancel(context.Background())
	s.relayMu.Lock()
	s.relayCancel = cancel
	s.relayMu.Unlock()

	s.relayWG.Add(1)
	go func() {
		defer s.relayWG.Done()
		for {
			select {
			case <-ctx.Done():
				s.drainRelayQueue()
				return
			case job := <-s.relayQueue:
				_, _ = job.handler(job.ctx, job.event)
			}
		}
	}()
}

// drainRelayQueue delivers whatever was already accepted before shutdown. It never blocks on new
// work: the worker is the only consumer and no producer can enqueue once Stop has been entered.
func (s *Server) drainRelayQueue() {
	for {
		select {
		case job := <-s.relayQueue:
			_, _ = job.handler(job.ctx, job.event)
		default:
			return
		}
	}
}

// stopRelay stops accepting deliveries and waits for the in-flight one, bounded by ctx.
func (s *Server) stopRelay(ctx context.Context) {
	s.relayMu.Lock()
	cancel := s.relayCancel
	s.relayCancel = nil
	s.relayMu.Unlock()
	if cancel == nil {
		return
	}
	cancel()

	done := make(chan struct{})
	go func() {
		s.relayWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

func reserveLoopbackPort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port, nil
}

func waitTCPReady(addr string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		conn, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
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
