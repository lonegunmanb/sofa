package server

import (
	"sync"

	daprclient "github.com/dapr/go-sdk/client"
	"github.com/go-chi/chi/v5"

	"github.com/lonegunmanb/sofa/internal/version"
	nibserver "github.com/lonegunmanb/sofa/nib/server"
)

const (
	// DefaultStallTimeout bounds how long a harness session may stay silent before the
	// StallWatchdog aborts and resumes it.
	DefaultStallTimeout = nibserver.DefaultStallTimeout
	// DefaultWatchdogCheckInterval is how often the StallWatchdog samples session activity.
	DefaultWatchdogCheckInterval = nibserver.DefaultWatchdogCheckInterval
	// ArtifactPreviewCSP is the frozen zero-trust CSP of an agent-generated HTML preview.
	ArtifactPreviewCSP = nibserver.ArtifactPreviewCSP
)

// The substrate shell owns every generic control-plane primitive. They are re-exported here as
// real Go aliases so the `sofa` call sites keep compiling untouched (slice 191).
type (
	// Backend is the read/write Actor boundary the shell projects.
	Backend = nibserver.Backend
	// CachingBackend is the generation-fenced single-flight read cache.
	CachingBackend = nibserver.CachingBackend
	// StateCacheOptions tunes the CachingBackend.
	StateCacheOptions = nibserver.StateCacheOptions
	// RelaySubscriber receives the detached actor outbox/wake deliveries.
	RelaySubscriber = nibserver.RelaySubscriber
	// RunStartDefaults provides server-level defaults applied when invoking RunActor.StartRun.
	RunStartDefaults = nibserver.RunStartDefaults
	// WorkerLister is the read-only ProcessRegistryActor boundary backing GET /api/v1/workers.
	WorkerLister = nibserver.WorkerLister
	// WorkerTaintUpdater is the write boundary behind the worker taint endpoints.
	WorkerTaintUpdater = nibserver.WorkerTaintUpdater
	// WSHub is the WebSocket fan-out hub.
	WSHub = nibserver.WSHub
	// WSEvent is one WebSocket frame pushed to dashboard clients.
	WSEvent = nibserver.WSEvent
	// NodeSessionDetail is the projected session runtime of one plan node.
	NodeSessionDetail = nibserver.NodeSessionDetail
	// SessionPhase is the projected lifecycle phase of a node session.
	SessionPhase = nibserver.SessionPhase
	// SessionRuntimeStatus is the projected runtime status of a node session.
	SessionRuntimeStatus = nibserver.SessionRuntimeStatus
	// RunDetailResponse is the GET /api/v1/runs/{run_id} payload.
	RunDetailResponse = nibserver.RunDetailResponse
	// RunOutputView is the projected outputs of a Run.
	RunOutputView = nibserver.RunOutputView
	// NodeDetailResponse is the GET /api/v1/runs/{run_id}/nodes/{node_id} payload.
	NodeDetailResponse = nibserver.NodeDetailResponse
	// BoardConversationResponse is the node board conversation payload.
	BoardConversationResponse = nibserver.BoardConversationResponse
	// DecisionTarget names the object a decision resolves.
	DecisionTarget = nibserver.DecisionTarget
	// RespondDecisionRequest is the POST /api/v1/decisions/{id}/respond payload.
	RespondDecisionRequest = nibserver.RespondDecisionRequest
	// DecisionResolution is the recorded outcome of a human decision.
	DecisionResolution = nibserver.DecisionResolution
	// WorkersResponse is the GET /api/v1/workers payload.
	WorkersResponse = nibserver.WorkersResponse
	// WorkerView is one worker row of WorkersResponse.
	WorkerView = nibserver.WorkerView
	// WorkerTaintsResponse is the worker taint mutation payload.
	WorkerTaintsResponse = nibserver.WorkerTaintsResponse
	// ResourcesView is the probed hardware of one worker.
	ResourcesView = nibserver.ResourcesView
	// LeaseView is the currently held lease of one worker.
	LeaseView = nibserver.LeaseView
	// PlanUploadTicketClaims is the decoded `.sofaplan` upload ticket.
	PlanUploadTicketClaims = nibserver.PlanUploadTicketClaims
	// MCPQuotaExceededError is the MCP runaway fuse rejection.
	MCPQuotaExceededError = nibserver.MCPQuotaExceededError
	// ForkRunRequest is the payload of one fork.
	ForkRunRequest = nibserver.ForkRunRequest
	// ForkRunInput is one fork request plus the trusted caller provenance.
	ForkRunInput = nibserver.ForkRunInput
	// ForkRunOutcome is the projected result of a successful fork.
	ForkRunOutcome = nibserver.ForkRunOutcome
	// DivergeInput is one diverge request plus the trusted caller provenance.
	DivergeInput = nibserver.DivergeInput
	// PlacementRejectionsView always carries all seven scheduler funnel dimensions.
	PlacementRejectionsView = nibserver.PlacementRejectionsView
)

// NewCachingBackend wraps inner with the shell's generation-fenced single-flight read cache.
func NewCachingBackend(inner Backend, opts StateCacheOptions) *CachingBackend {
	return nibserver.NewCachingBackend(inner, opts)
}

// NewDaprBackend builds the production Backend over the Dapr actor client.
func NewDaprBackend(clientProvider func() daprclient.Client) Backend {
	return nibserver.NewDaprBackend(clientProvider)
}

// NewWSHub builds a WebSocket fan-out hub with the given per-client buffer.
func NewWSHub(bufferSize int) *WSHub { return nibserver.NewWSHub(bufferSize) }

// ValidateListenSecurity enforces the listen/addressing invariants of the dual-port server.
func ValidateListenSecurity(publicAddr, internalAddr, apiToken string, devMode bool) error {
	return nibserver.ValidateListenSecurity(publicAddr, internalAddr, apiToken, devMode)
}

// Config is the `sofa` control-plane configuration: the substrate shell configuration plus the
// domain extensions only `sofa` can supply.
type Config struct {
	nibserver.Config

	// BranchAnchorer materializes the branch pointers a diverged Run depends on. It is nil when the
	// deployment cannot reach a Git remote, in which case `POST .../diverge` answers 503.
	BranchAnchorer BranchAnchorer
}

// Server is the `sofa` control plane. The generic REST/WebSocket shell lives in nib/server; this
// type only adds the domain endpoints (fork, divergence, HCL projection, variables) and the domain
// MCP tools.
type Server struct {
	*nibserver.Server

	cfg Config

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
}

// New builds the dual-port Server without binding sockets yet.
func New(cfg Config) (*Server, error) {
	s := &Server{cfg: cfg}
	sub := cfg.Config
	sub.Build = nibserver.BuildInfo{Version: version.Version, Info: func() any { return version.Info() }}
	sub.StaticWorkerResolver = s.resolveStaticWorkerConfig
	sub.ForkRun = s.ForkRun
	sub.DivergeNode = s.DivergeNode
	sub.ProjectNodeHCL = s.projectNodeHCL
	sub.ExtendRoutes = s.extendPublicRoutes

	shell, err := nibserver.New(sub)
	if err != nil {
		return nil, err
	}
	s.Server = shell
	return s, nil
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
