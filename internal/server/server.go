package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dapr/go-sdk/service/common"
	daprhttp "github.com/dapr/go-sdk/service/http"
	"github.com/go-chi/chi/v5"
	"github.com/lonegunmanb/sofa/internal/actor/mcpjournal"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/mcpserver"
	"github.com/lonegunmanb/sofa/internal/version"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/daprhost"
	harnessinstaller "github.com/lonegunmanb/sofa/nib/harness/installer"
)

// daemonEventsTopicName is the WorkerDaemon streaming topic the board-chat frames arrive on.
const daemonEventsTopicName = runner.EventsTopic

// errRunObservationUnavailable is the best-effort sentinel for a frame that cannot be projected
// into a run snapshot. The ingestor is an observability sidecar, so this is never surfaced.
var errRunObservationUnavailable = errors.New("server: run observation unavailable")

// RelaySubscriber receives the detached actor outbox/wake deliveries. It is implemented by
// relay.DaprRelayBus and only ever mounted on the internal Dapr callback listener.
type RelaySubscriber interface {
	HandleOutboxEvent(context.Context, *common.TopicEvent) (bool, error)
	HandleWakeEvent(context.Context, *common.TopicEvent) (bool, error)
}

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
	// MCPMaxLineageDepth and MCPMaxActiveRuns are the opt-in MCP runaway fuses. Both default to 0
	// (disabled), so existing deployments keep their exact behaviour until an operator opts in.
	MCPMaxLineageDepth int
	MCPMaxActiveRuns   int
	// MCPSessionTimeout bounds how long an idle MCP Streamable HTTP session is retained before the
	// transport closes it. Zero keeps the 30-minute default.
	MCPSessionTimeout time.Duration
	// MCPStreamHeartbeatTickOverride overrides the internal SSE heartbeat ticker cadence for tests
	// while keeping the negotiated heartbeatMs wire value unchanged. Zero keeps the production default.
	MCPStreamHeartbeatTickOverride time.Duration
	// RegistryEstopRetryBase and RegistryEstopRetryMax override the background E-Stop registry
	// latch retry backoff. Zero keeps the production 100ms..2s defaults.
	RegistryEstopRetryBase time.Duration
	RegistryEstopRetryMax  time.Duration
	PreviewSecret          []byte
	PreviewTicketTTL       time.Duration
	MaxUploadBytes         int64
	Backend                Backend
	BlobStore              blob.Store
	// BlobSigningKey overrides the derived capability signing key for /api/v1/blobs routes.
	BlobSigningKey []byte
	// BlobPresignTTL bounds the lifetime of a minted blob capability. Zero keeps the nib default.
	BlobPresignTTL time.Duration
	// Workers is the read-only ProcessRegistryActor boundary backing GET /api/v1/workers.
	// A nil lister is a first-class 503 state (distributed mode without a reachable sidecar).
	Workers WorkerLister
	// NibClient is the standard nib HTTP client shared by the embedded --dev and
	// external --nib-endpoint control-plane modes. When set, Workers, Decisions and
	// Task status reads/writes go through it instead of local Actor stubs.
	NibClient        NibClient
	UIHandler        http.Handler
	RegisterInternal func(svc common.Service) error
	// WorkerShutdownHandler forwards raw Dapr events to the embedded nib server.
	WorkerShutdownHandler func(context.Context, json.RawMessage) (bool, error)
	RunDefaults           RunStartDefaults
	Clock                 func() time.Time
	// RelayBus subscribes the internal listener to the actor outbox/wake topics. A nil bus keeps the
	// legacy single-hop behaviour: no relay routes are registered at all.
	RelayBus RelaySubscriber
	// MCPJournal is the SEP-3415 event ledger. Nil falls back to the in-process memory ledger so a
	// single-node server still serves events/list, events/poll and events/stream.
	MCPJournal mcpjournal.JournalClient
	// MCPAllowInsecureWebhooks opts a non-dev server into plaintext SEP-3415 webhook callbacks.
	// Loopback targets stay blocked outside DevMode regardless of this flag.
	MCPAllowInsecureWebhooks bool
	// MCPBlockedLocalPorts reports additional control-plane ports a dev-mode loopback webhook must
	// never reach (the Dapr sidecar gRPC and HTTP ports). It is evaluated at dial time because the
	// sidecar ports only exist after the manager starts.
	MCPBlockedLocalPorts func() []int

	// MCPService overrides the control-plane port the MCP surface drives. A nil value makes the
	// shell serve its own generic service, which is enough for every substrate tool except the
	// domain extensions an embedding product overrides.
	MCPService mcpserver.Service

	// Build is the deployment metadata reported by /healthz and /api/v1/version. A zero value
	// reports empty strings so an embedding product can inject its own version string.
	Build BuildInfo

	// ForkRun materializes the derived Run of a fork. It is domain orchestration: the substrate owns
	// the fuse and lineage checks, the product owns the plan/variable rewrite.
	ForkRun func(ctx context.Context, in ForkRunInput) (*ForkRunOutcome, *APIError)

	// DivergeNode branches one node into a self-contained clone. Like ForkRun it is domain
	// orchestration supplied by the embedding product.
	DivergeNode func(ctx context.Context, in DivergeInput) (*run.DivergeRunResponse, *APIError)

	// ProjectNodeHCL renders the editable HCL of one plan node. A nil projection simply omits the
	// node HCL excerpt from the node read, so the shell never fails for a missing domain hook.
	ProjectNodeHCL func(ctx context.Context, runID, nodeAddr string) (*run.NodeHCLResponse, error)

	// StaticWorkerResolver projects the statically declared worker configuration of a plan node.
	// It is domain-supplied because the projection needs the domain HCL evaluation; a nil resolver
	// simply omits the static worker/session projection.
	StaticWorkerResolver StaticWorkerResolver

	// BranchAnchorer materializes the branch pointers a diverged Run depends on. It is nil when the
	// deployment cannot reach a Git remote, in which case `POST .../diverge` answers 503.
	BranchAnchorer BranchAnchorer

	// ExtendRoutes mounts domain-specific endpoints inside the authenticated /api/v1 group, e.g.
	// a product's `/runs/{run_id}/fork` or `/nodes/{node_id}/hcl` routes (see RouterExtension).
	ExtendRoutes RouterExtension
}

// BuildInfo is the build metadata a product injects into the control plane.
type BuildInfo struct {
	// Version is the short version string reported by /healthz.
	Version string
	// Info is the full /api/v1/version payload. Nil falls back to {"version": Version}.
	Info func() any
}

// StaticWorkerResolver projects the worker configuration and session details of one plan node.
type StaticWorkerResolver func(
	ctx context.Context,
	runState *run.GetRunStateResp,
	summary *run.NodeRunSummary,
	canon string,
) (*run.WorkerConfigSummary, *NodeSessionDetail, *NodeSessionDetail)

// RouterExtension mounts domain-specific routes on the authenticated public router.
type RouterExtension func(r chi.Router)

// Server manages physically isolated public REST/WebSocket and internal Dapr callback listeners.
type Server struct {
	cfg                Config
	nib                *nibProxy
	nibOnce            sync.Once
	hub                *WSHub
	ticketSigner       *previewTicketSigner
	uploadTicketSigner *planUploadTicketSigner
	blobSigner         *blobCapabilitySigner
	publicRouter       *chi.Mux
	internalMux        *chi.Mux

	// mcp serves the Streamable HTTP MCP endpoint. It is nil when no Actor backend is configured,
	// which makes `/mcp` a plain 503 rather than a half-working endpoint.
	mcp          *mcpserver.Handler
	mcpEvents    *mcpserver.EventIngestor
	stopCapacity func()

	// runObs* decouples sofa.run.events observation from the synchronous Dapr PubSub HTTP
	// handler. Calling Backend.GetRunState / ListDecisions inline on /pubsub/sofa-run-events
	// deadlocks Dapr's non-reentrant RunActor turn lock whenever RunActor publishes an event.
	runObsMu      sync.Mutex
	runObsPending map[string][]byte
	runObsOrder   []string
	runObsWake    chan struct{}
	runObsCtx     context.Context
	runObsCancel  context.CancelFunc
	runObsDone    chan struct{}
	runObsClosed  bool
	// blockedWebhookPorts is the live loopback port policy handed to the webhook dialer. It is kept
	// here so BlockedWebhookLocalPorts can report the exact policy the dialer enforces.
	blockedWebhookPorts func() []int
	internalSvc         common.Service
	appTokenValue       atomic.Value

	// registryLatch* cache the last (generation, enabled) successfully reconciled to the durable
	// ProcessRegistry E-Stop latch so ordinary status polls do not rewrite it; a failed reconcile
	// clears the flag so the next status read retries from the authoritative Operator generation.
	registryLatchMu         sync.Mutex
	registryLatchGen        uint64
	registryLatchEnabled    bool
	registryLatchReconciled bool

	// registryLatchLoop* own the background reconciler and durable retry lifecycle so a registry
	// latch write that failed during an outage is retried until it succeeds or is superseded, and
	// server shutdown never leaks retry goroutines.
	registryLatchLoopMu     sync.Mutex
	registryLatchLoopCtx    context.Context
	registryLatchLoopCancel context.CancelFunc
	registryLatchRetryMu    sync.Mutex
	registryLatchRetryGen   uint64
	registryLatchRetryStop  context.CancelFunc

	// mcpQuotaMu serializes the fuse check *and* the slot reservation so two concurrent MCP tool
	// calls cannot both slip under the same active-run limit.
	//
	// mcpQuotaReservations holds the run ids admitted but not yet visible in the durable run list.
	// It is guarded by mcpQuotaMu and drains itself on the first check that sees the run durably.
	mcpQuotaMu           sync.Mutex
	mcpQuotaReservations map[string]struct{}

	taskEvents         *task.TaskEventBuffer
	taskEventsOnce     sync.Once
	taskBridgeCancel   context.CancelFunc
	taskBridgeDone     chan struct{}
	qcVerdictPersistMu sync.Mutex

	boardDeliveryMu     sync.Mutex
	boardDeliveryState  *nibBoardDeliveryState
	boardDeliveryClosed bool

	sidecarStreamMu     sync.Mutex
	sidecarStreamCtx    context.Context
	sidecarStreamCancel context.CancelFunc
	sidecarStreamsWG    sync.WaitGroup
	sidecarStreamClosed bool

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

	planVarsMu      sync.Mutex
	planVarsEntries map[string]planVarsEntry
	planVarsOrder   []string

	planArchiveMu      sync.Mutex
	planArchiveEntries map[string]planArchiveEntry
	planArchiveOrder   []string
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
	uploadTickets, err := newPlanUploadTicketSigner(cfg.PreviewSecret, cfg.APIToken, cfg.Clock)
	if err != nil {
		return nil, err
	}
	blobSigner, err := newBlobCapabilitySigner(cfg.BlobSigningKey, cfg.APIToken, cfg.Clock)
	if err != nil {
		return nil, err
	}

	s := &Server{
		cfg:                cfg,
		nib:                newNibProxy(cfg.NibClient, cfg.Workers),
		taskEvents:         task.NewTaskEventBuffer(nibTaskEventMaxTasks, nibTaskEventMaxPerTask),
		hub:                NewWSHub(defaultWSClientBuffer),
		ticketSigner:       signer,
		uploadTicketSigner: uploadTickets,
		blobSigner:         blobSigner,
		internalAddr:       strings.TrimSpace(cfg.InternalAddr),
	}
	s.appTokenValue.Store(cfg.AppAPIToken)
	s.cfg.Build = BuildInfo{Version: version.Version, Info: func() any { return version.Info() }}
	s.cfg.StaticWorkerResolver = s.resolveStaticWorkerConfig
	s.cfg.ForkRun = s.ForkRun
	s.cfg.DivergeNode = s.DivergeNode
	s.cfg.ProjectNodeHCL = s.projectNodeHCLFromPlan
	s.cfg.ExtendRoutes = s.extendPublicRoutes

	mcpService := cfg.MCPService
	if mcpService == nil {
		mcpService = s
	}
	if cfg.Backend != nil && mcpService != nil {
		// The ingestor is mounted before the MCP handler so every transport path — REST poll and SSE
		// stream — reads the same journal-backed mirror.
		s.mcpEvents = mcpserver.NewEventIngestor(mcpserver.EventIngestorOptions{Journal: cfg.MCPJournal})
		s.stopCapacity = s.mcpEvents.StartCapacitySampler(context.Background(), cfg.Workers)
		s.blockedWebhookPorts = s.mcpBlockedLocalPorts(cfg)
		mcpHandler, mcpErr := mcpserver.New(mcpserver.Config{
			Service:                     mcpService,
			BlobStore:                   cfg.BlobStore,
			SessionTimeout:              cfg.MCPSessionTimeout,
			Events:                      s.mcpEvents,
			DevMode:                     cfg.DevMode,
			AllowInsecureWebhooks:       cfg.MCPAllowInsecureWebhooks,
			BlockedLocalPorts:           s.blockedWebhookPorts,
			StreamHeartbeatTickOverride: cfg.MCPStreamHeartbeatTickOverride,
		})
		if mcpErr != nil {
			return nil, fmt.Errorf("server: build mcp endpoint: %w", mcpErr)
		}
		s.mcp = mcpHandler
	}

	s.publicRouter = s.buildPublicRouter()

	if err := s.initInternalService(); err != nil {
		return nil, err
	}
	return s, nil
}

// nibProxy returns the control-plane nib/client adapter. Direct Server literals in
// tests may not pass through New, so a missing instance is derived from Config.
func (s *Server) nibProxy() *nibProxy {
	if s == nil {
		return newNibProxy(nil, nil)
	}
	if s.nib != nil {
		return s.nib
	}
	s.nibOnce.Do(func() {
		if s.nib == nil {
			s.nib = newNibProxy(s.cfg.NibClient, s.cfg.Workers)
		}
	})
	return s.nib
}

// buildInfo returns the /api/v1/version payload injected through Config.Build.
func (s *Server) buildInfo() any {
	if s.cfg.Build.Info != nil {
		return s.cfg.Build.Info()
	}
	return map[string]string{"version": s.cfg.Build.Version}
}

func (s *Server) buildPublicRouter() *chi.Mux {
	r := chi.NewRouter()
	r.Get("/healthz", s.handleHealthz)

	// Explicitly block Dapr actor/runtime paths on the public listener even when UIHandler is set.
	r.HandleFunc("/actors/*", http.NotFound)
	r.HandleFunc("/dapr/*", http.NotFound)

	// The MCP Streamable HTTP endpoint lives outside /api/v1 so MCP clients can use the canonical
	// `/mcp` path. It is token-gated (401) whenever APIToken is set and rejects cross-origin
	// requests on every method, including GET and DELETE session traffic.
	r.Handle(mcpserver.MCPEndpointPath, mcpOriginMiddleware(bearerAuthMiddleware(s.cfg.APIToken)(s.mcpHandler())))

	r.Route("/api/v1", s.mountAPIRoutes)
	r.NotFound(s.handlePublicNotFound)
	return r
}

func (s *Server) mountAPIRoutes(api chi.Router) {
	api.Use(originAntiCSRFMiddleware())
	s.mountPublicAPIRoutes(api)

	// All remaining /api/v1/* endpoints strictly enforce Bearer auth when APIToken is set.
	api.Group(func(authed chi.Router) {
		authed.Use(bearerAuthMiddleware(s.cfg.APIToken))
		s.mountAuthedRunRoutes(authed)
		s.mountAuthedNodeRoutes(authed)
		s.mountAuthedWorkerRoutes(authed)
		s.mountAuthedDecisionRoutes(authed)
		s.mountAuthedConfigRoutes(authed)
		s.mountExtendedRoutes(authed)
	})
}

func (s *Server) mountPublicAPIRoutes(api chi.Router) {
	// WebSocket route authenticates via Bearer header or Sec-WebSocket-Protocol subprotocol.
	api.Get("/ws", s.handleWebSocket)

	// Artifact preview content route authenticates via Bearer header or scoped ?ticket=.
	api.Get("/runs/{run_id}/artifacts/{artifact_id}/content", s.handleArtifactContent)

	// Decision widget content is agent-authored HTML and is ticket-only (zero egress).
	api.Get("/runs/{run_id}/decisions/{card_id}/widget", s.handleDecisionWidgetContent)

	// Agent `.sofaplan` uploads authenticate with the single-use HMAC ticket only: the caller
	// never holds a bearer token and can never pass envs/secrets alongside the archive.
	api.Post("/runs/upload-tickets/{ticket}", s.handleRedeemUploadTicket)

	// Build metadata is public, like /healthz: it carries no tenant data and lets operators
	// verify which binary a deployment is actually running.
	api.Get("/version", s.handleVersion)

	// Zero-credential blob transfer: presign requires ******, while object transfer is
	// authenticated by the minted capability token.
	api.HandleFunc("/blobs/*", s.handleBlobPath)
}

func (s *Server) mountAuthedRunRoutes(authed chi.Router) {
	authed.Post("/runs", s.handleCreateRun)
	authed.Get("/runs", s.handleListRuns)
	authed.Get("/runs/{run_id}", s.handleGetRun)
	authed.Post("/runs/{run_id}/pause", s.handlePauseRun)
	authed.Post("/runs/{run_id}/resume", s.handleResumeRun)
	authed.Get("/system/pause", s.handleGetSystemPause)
	authed.Post("/system/pause", s.handleSystemPause)
	authed.Post("/system/emergency-stop", s.handleSystemEmergencyStop)
	authed.Post("/system/resume", s.handleSystemResume)
	authed.Delete("/runs/{run_id}", s.handleDeleteRun)
	authed.Post("/runs/{run_id}/artifacts/{artifact_id}/preview-ticket", s.handleMintPreviewTicket)
}

func (s *Server) mountAuthedNodeRoutes(authed chi.Router) {
	authed.Get("/runs/{run_id}/nodes/{node_id}", s.handleGetNode)
	authed.Get("/runs/{run_id}/nodes/{node_id}/logs", s.handleGetNodeLogs)
	authed.Post("/runs/{run_id}/nodes/{node_id}/rerun", s.handleRerunNode)
	authed.Post("/runs/{run_id}/nodes/{node_id}/resume", s.handleResumeNode)
	authed.Post("/runs/{run_id}/nodes/{node_id}/force-succeed", s.handleForceSucceedNode)
	authed.Post("/runs/{run_id}/nodes/{node_id}/writable-paths", s.handleGrantNodeWritablePaths)
	authed.Get("/runs/{run_id}/nodes/{node_id}/messages", s.handleListBoardMessages)
	authed.Post("/runs/{run_id}/nodes/{node_id}/messages", s.handlePostBoardMessage)
	authed.Post("/runs/{run_id}/nodes/{node_id}/diary-messages", s.handlePostBoardMessage)
	authed.Post("/runs/{run_id}/nodes/{node_id}/interject", s.handlePostBoardMessage)

	// Read-only sidecar conversation: the worker daemon that leases the node is the single
	// source of truth for fork capability and in-memory turn history.
	authed.Post("/runs/{run_id}/nodes/{node_id}/sidecar-ask", s.handleSidecarAsk)
	authed.Get("/runs/{run_id}/nodes/{node_id}/sidecar-ask", s.handleSidecarGet)
	authed.Delete("/runs/{run_id}/nodes/{node_id}/sidecar-ask", s.handleSidecarReset)
}

func (s *Server) mountAuthedWorkerRoutes(authed chi.Router) {
	authed.Get("/workers", s.handleListWorkers)
	authed.Put("/workers/{process_id}/taints", s.handlePutWorkerTaints)
	authed.Patch("/workers/{process_id}/taints", s.handlePatchWorkerTaints)
}

func (s *Server) mountAuthedDecisionRoutes(authed chi.Router) {
	authed.Get("/decisions", s.handleListDecisions)
	authed.Get("/decisions/{id}", s.handleGetDecision)
	authed.Post("/decisions/{id}/respond", s.handleRespondDecision)
	authed.Post("/runs/{run_id}/decisions/{card_id}/widget-ticket", s.handleMintDecisionWidgetTicket)
}

func (s *Server) mountAuthedConfigRoutes(authed chi.Router) {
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
}

func (s *Server) mountExtendedRoutes(authed chi.Router) {
	// Domain endpoints of the embedding product (fork, HCL projection, variables, ...).
	if s.cfg.ExtendRoutes != nil {
		s.cfg.ExtendRoutes(authed)
	}
}

func (s *Server) handlePublicNotFound(w http.ResponseWriter, req *http.Request) {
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
}

// mcpHandler returns the mounted MCP handler, or a JSON 503 shim when the control plane has no
// Actor backend so MCP clients get a clean protocol-level failure instead of SPA HTML.
func (s *Server) mcpHandler() http.Handler {
	if s.mcp != nil {
		return s.mcp
	}
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeJSONError(w, http.StatusServiceUnavailable, "mcp backend unavailable")
	})
}

// closeMCP terminates every live MCP session and the capacity sampler. It is idempotent and safe
// on nil wiring.
//
// MCP teardown runs first: it writes each SSE stream's final StreamEventsResult, and StopPublic
// budgets the whole drain well under 100ms, so no sampler wait may sit in front of it. The sampler
// stop is still synchronous but only after the streams are already closed.
func (s *Server) closeMCP() {
	if s.mcp != nil {
		_ = s.mcp.Close()
	}
	if s.stopCapacity != nil {
		s.stopCapacity()
		s.stopCapacity = nil
	}
	s.stopRunObserver()
}

// MCPEventIngestor exposes the SEP-3415 ingestor for observability and tests. It is nil when the
// server was built without an Actor backend.
func (s *Server) MCPEventIngestor() *mcpserver.EventIngestor {
	return s.mcpEvents
}

// MCPWebhookDispatcher exposes the SEP-3415 webhook dispatcher so the CLI can drain it in the
// Stage 3 shutdown step. It is nil when the endpoint is disabled.
func (s *Server) MCPWebhookDispatcher() *mcpserver.MCPWebhookDispatcher {
	if s.mcp == nil {
		return nil
	}
	return s.mcp.Webhooks()
}

// mcpBlockedLocalPorts composes the live port policy handed to the webhook dialer. The public and
// internal listener ports are read from the bound listeners at dial time, because the dev CLI binds
// both on port 0: only the resolved address in s.publicAddr/s.internalAddr names the real
// control-plane port (FR-014). The configured addresses are still included for the window before the
// listeners bind, and the CLI supplies the Dapr sidecar ports through MCPBlockedLocalPorts.
func (s *Server) mcpBlockedLocalPorts(cfg Config) func() []int {
	extra := cfg.MCPBlockedLocalPorts
	return func() []int {
		s.mu.Lock()
		bound := []string{s.publicAddr, s.internalAddr}
		s.mu.Unlock()
		ports := make([]int, 0, 4)
		for _, addr := range bound {
			ports = append(ports, listenerPort(addr))
		}
		for _, addr := range []string{cfg.PublicAddr, cfg.InternalAddr} {
			ports = append(ports, listenerPort(addr))
		}
		if extra != nil {
			ports = append(ports, extra()...)
		}
		return dedupeListenerPorts(ports)
	}
}

// BlockedWebhookLocalPorts reports the loopback control-plane ports the SEP-3415 webhook dialer
// refuses. It evaluates the same live policy the dialer uses, so callers (and tests) observe the
// bound listener ports rather than the configured ones.
func (s *Server) BlockedWebhookLocalPorts() []int {
	if s.blockedWebhookPorts == nil {
		return nil
	}
	return s.blockedWebhookPorts()
}

// listenerPort extracts the port from a "host:port" listener address, returning 0 when the address
// is empty or unbounded (port 0), which is never a real control-plane port.
func listenerPort(addr string) int {
	trimmed := strings.TrimSpace(addr)
	if trimmed == "" {
		return 0
	}
	_, port, err := net.SplitHostPort(trimmed)
	if err != nil {
		return 0
	}
	value, err := strconv.Atoi(port)
	if err != nil || value <= 0 {
		return 0
	}
	return value
}

// dedupeListenerPorts drops zero and repeated ports while preserving order.
func dedupeListenerPorts(ports []int) []int {
	seen := make(map[int]struct{}, len(ports))
	out := make([]int, 0, len(ports))
	for _, port := range ports {
		if port <= 0 {
			continue
		}
		if _, ok := seen[port]; ok {
			continue
		}
		seen[port] = struct{}{}
		out = append(out, port)
	}
	return out
}

// MCPHandler exposes the MCP endpoint handler for observability and tests. It is nil when the
// endpoint is disabled.
func (s *Server) MCPHandler() *mcpserver.Handler {
	return s.mcp
}

// MCPSessionCount reports how many live MCP sessions the endpoint currently tracks. It exists for
// observability and tests, and is 0 when the endpoint is disabled.
func (s *Server) MCPSessionCount() int {
	if s.mcp == nil {
		return 0
	}
	return s.mcp.SessionCount()
}

// MCPSessionInfo reports the authenticated identity recorded for an MCP session id, so callers can
// audit who is attached to a session without ever materialising the credential itself.
func (s *Server) MCPSessionInfo(sessionID string) (mcpserver.SessionInfo, bool) {
	if s.mcp == nil {
		return mcpserver.SessionInfo{}, false
	}
	return s.mcp.SessionInfo(sessionID)
}

func isReservedPublicPrefix(p string) bool {
	for _, prefix := range []string{"/api", "/actors", "/dapr", "/pubsub", "/mcp"} {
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
	if s.cfg.WorkerShutdownHandler != nil {
		if err := svc.AddTopicEventHandler(&common.Subscription{
			PubsubName: daprhost.PubSubComponentName,
			Topic:      registry.TopicWorkerShutdown,
			Route:      "/pubsub/nib-worker-shutdown",
		}, func(ctx context.Context, e *common.TopicEvent) (bool, error) {
			if e == nil {
				return false, nil
			}
			return s.cfg.WorkerShutdownHandler(ctx, e.RawData)
		}); err != nil {
			return fmt.Errorf("server: subscribe topic %q: %w", registry.TopicWorkerShutdown, err)
		}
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

// HandlePubSubEvent invalidates the run projection cache for run lifecycle events, then fans the
// event out to WebSocket subscribers. Daemon tool-log events are high frequency and never affect a
// run projection, so they must not invalidate.
func (s *Server) HandlePubSubEvent(ctx context.Context, topic string, rawData []byte) error {
	if topic == task.TopicTaskLogs {
		return s.handleNibTaskLogsPayload(ctx, rawData)
	}
	if topic == run.DefaultRunEventsTopic {
		var meta struct {
			RunID string `json:"run_id"`
		}
		if err := json.Unmarshal(rawData, &meta); err == nil {
			s.invalidateRunCache(meta.RunID)
		}
	}
	s.observeForEvents(ctx, topic, rawData)
	return s.hub.HandlePubSubEvent(ctx, topic, rawData)
}

// invalidateRunCache drops the cached projection for runID when the configured backend supports it.
func (s *Server) invalidateRunCache(runID string) {
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return
	}
	if inv, ok := s.cfg.Backend.(RunCacheInvalidator); ok {
		inv.InvalidateRun(runID)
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

// Start begins serving the public HTTP/WebSocket listener and, when configured, the internal Dapr callback server.
func (s *Server) Start(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started || s.publicStarted || s.internalStarted {
		return errors.New("server: already started")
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
		s.stopNibBoardDeliveryRetries()
		return err
	}

	s.started = true
	return nil
}

func (s *Server) startPublicLocked(ctx context.Context) error {
	if s.publicStarted {
		return errors.New("server: public listener already started")
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", s.cfg.PublicAddr)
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
	s.boardDeliveryMu.Lock()
	s.boardDeliveryClosed = false
	s.boardDeliveryMu.Unlock()
	s.startNibTaskEventBridgeLocked()
	s.startRegistryLatchReconciler()
	return nil
}

func (s *Server) startInternalLocked(ctx context.Context) error {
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
		if err := waitTCPReady(ctx, s.internalAddr, 5*time.Second); err != nil {
			_ = s.internalSvc.Stop()
			return fmt.Errorf("server: wait internal callback listener %q: %w", s.internalAddr, err)
		}
		s.internalErr = intErr
		s.internalStarted = true
		s.started = true
	}
	return nil
}

// beginSidecarStream registers a detached sidecar ask stream with the server lifetime. It fails
// once the server has begun draining so a handler captured before shutdown cannot open new work.
func (s *Server) beginSidecarStream() (context.Context, func(), bool) {
	if s == nil {
		return nil, nil, false
	}
	s.sidecarStreamMu.Lock()
	defer s.sidecarStreamMu.Unlock()
	if s.sidecarStreamClosed {
		return nil, nil, false
	}
	if s.sidecarStreamCtx == nil {
		s.sidecarStreamCtx, s.sidecarStreamCancel = context.WithCancel(context.Background())
	}
	s.sidecarStreamsWG.Add(1)
	var once sync.Once
	release := func() { once.Do(s.sidecarStreamsWG.Done) }
	return s.sidecarStreamCtx, release, true
}

func (s *Server) sidecarStreamsClosed() bool {
	if s == nil {
		return true
	}
	s.sidecarStreamMu.Lock()
	defer s.sidecarStreamMu.Unlock()
	return s.sidecarStreamClosed
}

// stopSidecarStreams cancels every detached sidecar ask stream and waits for their callbacks to
// exit. It is idempotent and safe on a zero-value Server.
func (s *Server) stopSidecarStreams() {
	if s == nil {
		return
	}
	s.sidecarStreamMu.Lock()
	s.sidecarStreamClosed = true
	cancel := s.sidecarStreamCancel
	s.sidecarStreamMu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.sidecarStreamsWG.Wait()
}

func (s *Server) closeSidecarStreamsAndHub() {
	s.stopSidecarStreams()
	if s.hub != nil {
		s.hub.Close()
	}
}

func (s *Server) stopIdleResources() {
	s.stopNibTaskEventBridge()
	s.closeSidecarStreamsAndHub()
	s.closeMCP()
	s.stopNibBoardDeliveryRetries()
	s.stopRegistryLatchReconciler()
}

// StopPublic gracefully closes only the public REST/WebSocket listener and its subscribers. The
// internal Dapr callback listener keeps running so late actor callbacks (Git results, outbox acks,
// probe reports) can still land during an ordered shutdown. Calling it repeatedly is safe.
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
	if !s.internalStarted {
		s.started = false
	}
	s.mu.Unlock()

	s.stopNibTaskEventBridge()
	s.closeSidecarStreamsAndHub()
	// MCP sessions are pinned to the public listener's lifetime: closing them here guarantees that a
	// StopPublic drain also terminates every in-flight Streamable HTTP session instead of leaking it.
	s.closeMCP()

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
	s.stopNibBoardDeliveryRetries()
	s.stopRegistryLatchReconciler()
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
		s.stopIdleResources()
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

	s.stopNibTaskEventBridge()
	s.closeSidecarStreamsAndHub()
	s.closeMCP()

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
	s.stopNibBoardDeliveryRetries()
	s.stopRegistryLatchReconciler()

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

// extendPublicRoutes mounts the `sofa`-specific endpoints on the authenticated /api/v1 group.
func (s *Server) extendPublicRoutes(r chi.Router) {
	r.Get("/runs/{run_id}/nodes/{node_id}/hcl", s.handleNodeHCL)
	r.Post("/runs/{run_id}/nodes/{node_id}/diverge", s.handleDivergeRun)

	r.Get("/vars", s.handleListVars)
	r.Put("/vars", s.handleUpsertVars)
	r.Delete("/vars/{name}", s.handleDeleteVar)
	r.Get("/runs/{run_id}/vars", s.handleGetRunVars)
	r.Post("/runs/{run_id}/fork", s.handleForkRun)
}
