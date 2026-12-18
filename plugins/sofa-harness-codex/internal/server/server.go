package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/lonegunmanb/sofa-harness-codex/internal/appserver"
	harnessv1 "github.com/lonegunmanb/sofa/pkg/harnessplugin/v1"
)

const (
	harnessName    = "sofa-harness-codex"
	defaultVersion = "0.1.0"
	protocolVer    = 1
	// hostToolTimeout bounds a blocked MCP host-tool round trip.
	hostToolTimeout = 30 * time.Minute
	// hookTimeout bounds a blocked PreToolUse/PostToolUse round trip.
	hookTimeout = 10 * time.Minute
	// pendingPostTimeout bounds how long a host tool call waits for earlier
	// PostToolUse frames to be acknowledged before it is forwarded.
	pendingPostTimeout = 30 * time.Second
	// eventBuffer bounds the per-turn notification queue.
	eventBuffer = 8192
	// turnInterruptSettleTimeout bounds how long a cancelled turn waits for the
	// matching turn/completed before the next turn may start on the same thread.
	turnInterruptSettleTimeout = 2 * time.Second
)

// Option customizes a Server for tests.
type Option func(*Server)

// WithExecPath overrides plugin executable discovery.
func WithExecPath(fn func() (string, error)) Option {
	return func(s *Server) {
		if fn != nil {
			s.execPath = fn
		}
	}
}

// WithLookPath overrides PATH lookup.
func WithLookPath(fn func(string) (string, error)) Option {
	return func(s *Server) {
		if fn != nil {
			s.lookPath = fn
		}
	}
}

// WithContainerDetector overrides sandbox-container detection.
func WithContainerDetector(fn containerDetector) Option {
	return func(s *Server) {
		if fn != nil {
			s.isContainer = fn
		}
	}
}

// WithVersion overrides the reported harness version.
func WithVersion(version string) Option {
	return func(s *Server) {
		if strings.TrimSpace(version) != "" {
			s.version = strings.TrimSpace(version)
		}
	}
}

// WithCodexResolver overrides how the bundled codex executable is located.
func WithCodexResolver(fn codexResolver) Option {
	return func(s *Server) {
		if fn != nil {
			s.resolveCodex = fn
		}
	}
}

// WithClock overrides the event clock.
func WithClock(fn func() time.Time) Option {
	return func(s *Server) {
		if fn != nil {
			s.clock = fn
		}
	}
}

// Server implements the 7-RPC AgentHarness service on top of codex app-server.
type Server struct {
	harnessv1.UnimplementedAgentHarnessServer

	version      string
	execPath     func() (string, error)
	lookPath     func(string) (string, error)
	isContainer  containerDetector
	clock        func() time.Time
	resolveCodex codexResolver

	mu       sync.Mutex
	sessions map[string]*session
}

// New constructs a Server.
func New(opts ...Option) *Server {
	s := &Server{
		version:      defaultVersion,
		execPath:     os.Executable,
		lookPath:     lookPathDefault,
		isContainer:  detectContainer,
		clock:        time.Now,
		resolveCodex: resolveCodexBinary,
		sessions:     make(map[string]*session),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

// GetCapabilities implements the capability handshake.
func (s *Server) GetCapabilities(context.Context, *harnessv1.GetCapabilitiesRequest) (*harnessv1.GetCapabilitiesResponse, error) {
	return &harnessv1.GetCapabilitiesResponse{
		HarnessName:            harnessName,
		HarnessVersion:         s.version,
		ProtocolVersion:        protocolVer,
		SupportedProviderTypes: []string{"openai", "azure"},
		SupportsSessionResume:  true,
		SupportsSessionFork:    true,
		SupportsMcpServers:     true,
		SupportsMcpResources:   false,
		SupportsSkills:         true,
		DenyFeedbackMode:       harnessv1.DenyFeedbackMode_DENY_FEEDBACK_MODE_INLINE,
		// Codex 0.174.0's PostToolUse additionalContext corrupts Responses API
		// function_call_output pairing on strict providers (e.g. DeepSeek
		// "No tool output found for tool call"). Keep PostToolUse silent and
		// let nib/session deliver advisories atomically via PreToolUse (Iron Rule #9).
		SupportsPostToolContext: false,
	}, nil
}

// OpenSession creates or resumes a codex thread.
func (s *Server) OpenSession(ctx context.Context, req *harnessv1.OpenSessionRequest) (*harnessv1.OpenSessionResponse, error) {
	st, detail := s.resolveOpenSession(req)
	if detail != nil {
		return &harnessv1.OpenSessionResponse{Error: detail}, nil
	}
	if detail := s.startSessionBroker(ctx, req, st); detail != nil {
		return &harnessv1.OpenSessionResponse{Error: detail}, nil
	}
	if detail := s.startSessionClient(ctx, req, st); detail != nil {
		return &harnessv1.OpenSessionResponse{Error: detail}, nil
	}
	defer st.initCancel()

	threadID, resumed, detail := s.openSessionThread(ctx, req, st)
	if detail != nil {
		return &harnessv1.OpenSessionResponse{Error: detail}, nil
	}

	st.sess.id = threadID
	st.sess.model = st.model
	st.sess.effort = strings.TrimSpace(req.GetReasoningEffort())
	if err := writeThreadRecord(st.sessDir, threadID); err != nil {
		st.sess.cleanup()
		return &harnessv1.OpenSessionResponse{Error: errorDetail(
			harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL, 500, "persist thread record: %v", err)}, nil
	}

	s.mu.Lock()
	s.sessions[threadID] = st.sess
	s.mu.Unlock()

	return &harnessv1.OpenSessionResponse{SessionId: threadID, Resumed: resumed}, nil
}

// openSessionState carries the resolved inputs and live runtime of one session.
type openSessionState struct {
	opts                  sessionOptions
	auth                  authResolution
	execPath              string
	codexBin              string
	sandboxMode           string
	resumeID              string
	forkID                string
	sessDir               string
	home                  string
	cwd                   string
	model                 string
	contextWindowTokens   int64
	autoCompactTokenLimit int64
	sess                  *session
	initCtx               context.Context
	initCancel            context.CancelFunc
}

func (s *Server) resolveOpenSession(req *harnessv1.OpenSessionRequest) (*openSessionState, *harnessv1.ErrorDetail) {
	opts, optErr := parseOptions(req.GetHarnessOptionsJson())
	if optErr != nil {
		return nil, optErr
	}
	contextWindow, autoCompact, windowErr := resolveContextWindowOptions(req)
	if windowErr != nil {
		return nil, windowErr
	}
	if strings.TrimSpace(req.GetModel()) == "" {
		return nil, invalidArgument("model is required")
	}
	container := s.isContainer()
	auth, authErr := resolveAuth(req, opts, container)
	if authErr != nil {
		return nil, authErr
	}
	execPath, err := s.execPath()
	if err != nil {
		return nil, invalidArgument("resolve plugin executable: %v", err)
	}
	codexBin, err := s.resolveCodex(opts, s.execPath, s.lookPath)
	if err != nil {
		return nil, errorDetail(
			harnessv1.ErrorCategory_ERROR_CATEGORY_UNSUPPORTED_CAPABILITY, 500,
			"bundled codex executable is missing: %v", err)
	}

	sandboxMode := "danger-full-access"
	if strings.EqualFold(strings.TrimSpace(req.GetPermissionMode()), "read_only") {
		sandboxMode = "read-only"
	}

	resumeID := strings.TrimSpace(req.GetResumeSessionId())
	forkID := strings.TrimSpace(req.GetForkFromSessionId())
	if resumeID != "" && forkID != "" {
		// Resuming the source and forking it in one call would let the sidecar
		// append to the very transcript the fork must leave untouched.
		return nil, errorDetail(
			harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL, 400,
			"resume_session_id and fork_from_session_id are mutually exclusive")
	}
	storeRoot := sessionStoreRoot(req.GetSessionStoreDirectory())
	var sessDir, home string
	var findErr *harnessv1.ErrorDetail
	if forkID != "" {
		sessDir, home, findErr = locateForkSession(storeRoot, forkID, auth)
	} else {
		sessDir, home, findErr = locateSession(storeRoot, resumeID, auth)
	}
	if findErr != nil {
		return nil, findErr
	}
	cwd := strings.TrimSpace(req.GetWorkingDirectory())
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	model := req.GetModel()
	if wire := strings.TrimSpace(req.GetProvider().GetWireModel()); wire != "" {
		model = wire
	}
	return &openSessionState{
		opts:                  opts,
		auth:                  auth,
		execPath:              execPath,
		codexBin:              codexBin,
		sandboxMode:           sandboxMode,
		resumeID:              resumeID,
		forkID:                forkID,
		sessDir:               sessDir,
		home:                  home,
		cwd:                   cwd,
		model:                 model,
		contextWindowTokens:   contextWindow,
		autoCompactTokenLimit: autoCompact,
	}, nil
}

func (s *Server) startSessionBroker(ctx context.Context, req *harnessv1.OpenSessionRequest, st *openSessionState) *harnessv1.ErrorDetail {
	st.sess = &session{
		server:                     s,
		dir:                        st.sessDir,
		home:                       st.home,
		codexBin:                   st.codexBin,
		execPath:                   st.execPath,
		cwd:                        st.cwd,
		hostTools:                  filterHostTools(req.GetHostTools(), req.GetAvailableTools(), req.GetExcludedTools()),
		readOnly:                   st.sandboxMode == "read-only",
		sandbox:                    st.sandboxMode,
		scrubber:                   scrubberForSession(req, st.auth),
		toolNames:                  map[string]string{},
		hookPosted:                 map[string]bool{},
		hookDeclined:               map[string]bool{},
		configuredContextWindow:    st.contextWindowTokens,
		configuredAutoCompactLimit: st.autoCompactTokenLimit,
		nativeOpenAIAuth:           st.auth.Mode == authModeHost,
	}
	br, brokerErr := startBroker(ctx, st.sess, filepath.Join(st.sessDir, "run"))
	if brokerErr != nil {
		_ = os.RemoveAll(st.sessDir)
		return errorDetail(harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL, 500, "start bridge socket: %v", brokerErr)
	}
	st.sess.broker = br
	return nil
}

func (s *Server) startSessionClient(ctx context.Context, req *harnessv1.OpenSessionRequest, st *openSessionState) *harnessv1.ErrorDetail {
	cfg := codexConfig{
		Executable:                 st.execPath,
		SocketPath:                 st.sess.broker.Path(),
		ProviderTable:              st.auth.ProviderConfigToml,
		ProviderName:               st.auth.ProviderName,
		Model:                      req.GetModel(),
		SandboxMode:                st.sandboxMode,
		WebSearch:                  st.opts.WebSearch,
		ModelContextWindow:         st.contextWindowTokens,
		ModelAutoCompactTokenLimit: st.autoCompactTokenLimit,
		TrustedProject:             st.cwd,
		MCPServers:                 req.GetMcpServers(),
	}
	if st.auth.Mode == authModeProvider {
		cfg.Provider = &st.auth.Provider
	}
	appArgs := []string{"app-server"}
	useOverrideArgs := st.auth.CodexHome != "" || st.forkID != ""
	if useOverrideArgs {
		// Host login and native forks reuse a CODEX_HOME that sofa does not own
		// (the operator's ~/.codex, or the source session's directory that a
		// fork must leave byte-identical), so session settings travel as -c
		// flags and pre-existing mcp_servers tables are disabled, never rewritten.
		appArgs = cfg.overrideArgs(rogueMCPNames(filepath.Join(st.home, "config.toml")))
	} else if err := writeConfig(st.home, cfg); err != nil {
		st.sess.cleanup()
		return errorDetail(harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL, 500, "write codex config: %v", err)
	}
	st.sess.hookConfig = cfg.trustedHookConfig(st.home, useOverrideArgs)

	// Non-credential harness_env entries (HTTP_PROXY/HTTPS_PROXY/NO_PROXY, custom
	// flags) must reach the codex child so its tools egress through the operator's
	// proxy. auth.ExtraEnv and CODEX_HOME are merged afterwards so resolveAuth
	// always owns the credential and the codex state directory.
	env := mergeEnv(sanitizeChildEnv(os.Environ()), forwardHarnessEnv(req.GetHarnessEnv()))
	env = mergeEnv(env, st.auth.ExtraEnv)
	env = mergeEnv(env, map[string]string{"CODEX_HOME": st.home, "RUST_LOG": "error", "RUST_BACKTRACE": "0"})

	client, startErr := appserver.Start(ctx, appserver.Options{
		Command:        st.codexBin,
		Args:           appArgs,
		Env:            env,
		Dir:            st.cwd,
		OnNotification: st.sess.onNotification,
		OnRequest:      st.sess.onServerRequest,
	})
	if startErr != nil {
		st.sess.cleanup()
		return classifyCodexError(startErr)
	}
	st.sess.client = client

	initCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	st.initCtx, st.initCancel = initCtx, cancel
	if err := client.Call(initCtx, "initialize", appserver.InitializeParams{
		ClientInfo:   appserver.ClientInfo{Name: harnessName, Title: "sofa", Version: s.version},
		Capabilities: initializeCapabilities(req.GetHarnessOptionsJson()),
	}, nil); err != nil {
		stderrTail := client.Stderr()
		st.sess.cleanup()
		detail := classifyCodexError(err)
		if stderrTail != "" {
			detail.Message = strings.TrimSpace(detail.Message + " | stderr: " + truncate(stderrTail, 1500))
		}
		cancel()
		return detail
	}
	return nil
}

func (s *Server) openSessionThread(ctx context.Context, req *harnessv1.OpenSessionRequest, st *openSessionState) (string, bool, *harnessv1.ErrorDetail) {
	if st.resumeID != "" {
		var resumedThread appserver.ThreadStartResult
		resumeParams := appserver.ThreadResumeParams{
			ThreadID:       st.resumeID,
			Model:          st.model,
			ModelProvider:  st.auth.ProviderName,
			Cwd:            st.cwd,
			ApprovalPolicy: "never",
			Sandbox:        st.sandboxMode,
			Config:         st.sess.hookConfig,
		}
		if err := st.sess.client.Call(st.initCtx, "thread/resume", resumeParams, &resumedThread); err != nil {
			st.sess.cleanup()
			detail := classifyCodexError(err)
			if detail.Category == harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL {
				detail = errorDetail(harnessv1.ErrorCategory_ERROR_CATEGORY_SESSION_NOT_FOUND, 404,
					"resume codex thread %q: %s", st.resumeID, detail.Message)
			}
			return "", false, detail
		}
		threadID := resumedThread.Thread.ID
		if threadID == "" {
			threadID = st.resumeID
		}
		return threadID, true, nil
	}
	if st.forkID != "" {
		var forked appserver.ThreadStartResult
		forkParams := appserver.ThreadForkParams{
			ThreadID:              st.forkID,
			Model:                 st.model,
			ModelProvider:         st.auth.ProviderName,
			Cwd:                   st.cwd,
			DeveloperInstructions: req.GetSystemPrompt(),
			ApprovalPolicy:        "never",
			Sandbox:               st.sandboxMode,
			Config:                st.sess.hookConfig,
		}
		if err := st.sess.client.Call(st.initCtx, "thread/fork", forkParams, &forked); err != nil {
			st.sess.cleanup()
			detail := classifyCodexError(err)
			if detail.Category == harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL {
				detail = errorDetail(harnessv1.ErrorCategory_ERROR_CATEGORY_SESSION_NOT_FOUND, 404,
					"fork codex thread %q: %s", st.forkID, detail.Message)
			}
			return "", false, detail
		}
		threadID := forked.Thread.ID
		if threadID == "" {
			st.sess.cleanup()
			return "", false, errorDetail(harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL, 500, "codex returned an empty fork thread id")
		}
		// codex builds that ignore developerInstructions on thread/fork would
		// otherwise run the fork without its read-only system prompt, so it is
		// injected into the first turn instead.
		st.sess.pendingSystemPrompt = strings.TrimSpace(req.GetSystemPrompt())
		return threadID, false, nil
	}
	var started appserver.ThreadStartResult
	startParams := appserver.ThreadStartParams{
		Model:                 st.model,
		ModelProvider:         st.auth.ProviderName,
		Cwd:                   st.cwd,
		DeveloperInstructions: req.GetSystemPrompt(),
		ApprovalPolicy:        "never",
		Sandbox:               st.sandboxMode,
		Config:                st.sess.hookConfig,
	}
	if err := st.sess.client.Call(st.initCtx, "thread/start", startParams, &started); err != nil {
		st.sess.cleanup()
		return "", false, classifyCodexError(err)
	}
	threadID := started.Thread.ID
	if threadID == "" {
		st.sess.cleanup()
		return "", false, errorDetail(harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL, 500, "codex returned an empty thread id")
	}
	return threadID, false, nil
}

// RunTurn executes one turn and streams events back to the host.
func (s *Server) RunTurn(stream harnessv1.AgentHarness_RunTurnServer) error {
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	start := first.GetStartTurn()
	if start == nil {
		return status.Error(codes.InvalidArgument, "the first RunTurn frame must be StartTurnRequest")
	}
	sess := s.session(start.GetSessionId())
	if sess == nil {
		_ = stream.Send(&harnessv1.PluginTurnFrame{Payload: &harnessv1.PluginTurnFrame_TurnResult{
			TurnResult: &harnessv1.TurnResult{
				TurnId: start.GetTurnId(),
				Error: errorDetail(harnessv1.ErrorCategory_ERROR_CATEGORY_SESSION_NOT_FOUND, 404,
					"unknown session %q", start.GetSessionId()),
			},
		}})
		return nil
	}

	router := newTurnRouter()
	sess.beginTurn(stream, router, start.GetTurnId())
	defer sess.endTurn()

	go func() {
		for {
			frame, recvErr := stream.Recv()
			if recvErr != nil {
				router.close()
				return
			}
			router.deliver(frame)
		}
	}()

	result := sess.runTurn(stream.Context(), start)
	sess.closeOutstandingToolCalls(stream.Context())
	_ = sess.send(&harnessv1.PluginTurnFrame{Payload: &harnessv1.PluginTurnFrame_TurnResult{TurnResult: result}})
	return nil
}

// AbortTurn interrupts the in-flight codex turn.
func (s *Server) AbortTurn(ctx context.Context, req *harnessv1.AbortTurnRequest) (*harnessv1.AbortTurnResponse, error) {
	sess := s.session(req.GetSessionId())
	if sess == nil {
		return &harnessv1.AbortTurnResponse{Error: errorDetail(
			harnessv1.ErrorCategory_ERROR_CATEGORY_SESSION_NOT_FOUND, 404, "unknown session %q", req.GetSessionId())}, nil
	}
	if err := sess.interrupt(ctx); err != nil {
		return &harnessv1.AbortTurnResponse{Error: classifyCodexError(err)}, nil
	}
	return &harnessv1.AbortTurnResponse{}, nil
}

// ResumeSession acknowledges that the session is still alive.
func (s *Server) ResumeSession(_ context.Context, req *harnessv1.ResumeSessionRequest) (*harnessv1.ResumeSessionResponse, error) {
	if s.session(req.GetSessionId()) == nil {
		return &harnessv1.ResumeSessionResponse{Error: errorDetail(
			harnessv1.ErrorCategory_ERROR_CATEGORY_SESSION_NOT_FOUND, 404, "unknown session %q", req.GetSessionId())}, nil
	}
	return &harnessv1.ResumeSessionResponse{}, nil
}

// ReadMCPResource is unsupported by codex; the host must handle resources.
func (s *Server) ReadMCPResource(_ context.Context, req *harnessv1.ReadMCPResourceRequest) (*harnessv1.ReadMCPResourceResponse, error) {
	return &harnessv1.ReadMCPResourceResponse{Error: errorDetail(
		harnessv1.ErrorCategory_ERROR_CATEGORY_UNSUPPORTED_CAPABILITY, 501,
		"codex app-server does not expose MCP resources for %q", req.GetUri())}, nil
}

// CloseSession terminates the codex process and removes scratch state.
func (s *Server) CloseSession(_ context.Context, req *harnessv1.CloseSessionRequest) (*harnessv1.CloseSessionResponse, error) {
	s.mu.Lock()
	sess := s.sessions[req.GetSessionId()]
	delete(s.sessions, req.GetSessionId())
	s.mu.Unlock()
	if sess == nil {
		return &harnessv1.CloseSessionResponse{}, nil
	}
	sess.shutdown()
	return &harnessv1.CloseSessionResponse{}, nil
}

func (s *Server) session(id string) *session {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sess, ok := s.sessions[id]; ok {
		return sess
	}
	return nil
}

// ---- session -------------------------------------------------------------

// appServerClient is the app-server surface a session depends on.
type appServerClient interface {
	Call(ctx context.Context, method string, params, out any) error
	CallLocked(ctx context.Context, method string, params, out any, lock sync.Locker, allowed func() bool) error
	Close() error
	Stderr() string
	Alive() bool
}

// postToolExchange carries the single host PostToolUse acknowledgement context
// from whichever reporter (item completion or hook) sent the frame to a hook
// that arrives later.
type postToolExchange struct {
	done    chan struct{}
	once    sync.Once
	context string
}

func newPostToolExchange() *postToolExchange {
	return &postToolExchange{done: make(chan struct{})}
}

func (e *postToolExchange) complete(additionalContext string) {
	if e == nil {
		return
	}
	e.once.Do(func() {
		e.context = additionalContext
		close(e.done)
	})
}

func (e *postToolExchange) wait(ctx context.Context) string {
	if e == nil {
		return ""
	}
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case <-e.done:
		return e.context
	case <-ctx.Done():
		return ""
	}
}

// session is one live codex thread plus its bridge plumbing.
type session struct {
	server   *Server
	id       string
	dir      string
	home     string
	execPath string
	codexBin string
	cwd      string
	model    string
	effort   string
	sandbox  string
	readOnly bool

	configuredContextWindow    int64
	configuredAutoCompactLimit int64
	nativeOpenAIAuth           bool
	compacting                 bool
	compactionFence            sync.Mutex

	client appServerClient
	broker *broker

	hostTools []*harnessv1.HostToolSpec

	// pendingSystemPrompt is prepended to the first turn input of a native fork.
	pendingSystemPrompt string

	sendMu sync.Mutex
	stream harnessv1.AgentHarness_RunTurnServer
	router *turnRouter
	turnID string
	// codexTurnID is the app-server turn id returned by turn/start, distinct
	// from the host turn id in turnID. It fences stale turn/completed events.
	codexTurnID string
	turnCtx     context.Context
	seq         int64

	notes        chan sequencedNote
	noteSeq      atomic.Uint64
	noteSync     chan chan struct{}
	noteLoopDone chan struct{}
	turnDone     chan appserver.TurnCompleted
	turnErrs     chan appserver.ErrorNotification

	eventsMu           sync.Mutex
	finalText          strings.Builder
	msgID              string
	scrubber           *secretScrubber
	toolNames          map[string]string
	toolOutputStreamed map[string]bool
	hookConfig         map[string]any
	hookPosted         map[string]bool
	hookDeclined       map[string]bool
	approvedTools      map[string]string
	gatePending        map[string]bool
	approvedAtSeq      map[string]uint64
	startedTools       map[string]bool
	unmatchedStarted   map[string]string
	itemAlias          map[string]string
	hookSeen           map[string]bool
	hookMissingWarned  map[string]bool
	stateMu            sync.Mutex

	// postMu tracks PostToolUse frames that were sent but not yet acknowledged
	// by the host. Host tool calls (notably sofa_complete_work) wait on this
	// barrier so they cannot race ahead of a release the host still counts as
	// an in-flight non-host reservation.
	postMu        sync.Mutex
	postPending   int
	postIdle      chan struct{}
	postExchanges map[string]*postToolExchange
}

type sequencedNote struct {
	seq  uint64
	note appserver.Notification
}

// beginTurn installs the streaming state for one turn.
func (s *session) beginTurn(stream harnessv1.AgentHarness_RunTurnServer, router *turnRouter, turnID string) {
	s.sendMu.Lock()
	s.stream = stream
	s.sendMu.Unlock()
	s.mu().Lock()
	s.turnCtx = stream.Context()
	s.mu().Unlock()
	s.notes = make(chan sequencedNote, eventBuffer)
	s.noteSeq.Store(0)
	// Leave headroom for stale turn/completed notifications that arrive before
	// turn/start returns the active app-server turn id.
	s.turnDone = make(chan appserver.TurnCompleted, 8)
	s.turnErrs = make(chan appserver.ErrorNotification, 8)
	s.eventsMu.Lock()
	s.finalText.Reset()
	s.msgID = ""
	s.eventsMu.Unlock()

	s.mu().Lock()
	s.router = router
	s.turnID = turnID
	s.codexTurnID = ""
	s.hookPosted = map[string]bool{}
	s.hookDeclined = map[string]bool{}
	s.approvedTools = map[string]string{}
	s.gatePending = map[string]bool{}
	s.approvedAtSeq = map[string]uint64{}
	s.startedTools = map[string]bool{}
	s.unmatchedStarted = map[string]string{}
	s.itemAlias = map[string]string{}
	s.hookSeen = map[string]bool{}
	s.hookMissingWarned = map[string]bool{}
	s.toolOutputStreamed = map[string]bool{}
	s.postExchanges = map[string]*postToolExchange{}
	s.mu().Unlock()
	s.setCompacting(false)
}

// endTurn clears the streaming state.
func (s *session) endTurn() {
	s.sendMu.Lock()
	s.stream = nil
	s.sendMu.Unlock()
	s.mu().Lock()
	s.router = nil
	s.turnID = ""
	s.codexTurnID = ""
	s.turnCtx = nil
	s.mu().Unlock()
	s.setCompacting(false)
}

func (s *session) mu() *sync.Mutex { return &s.stateMu }

func (s *session) turnContext() context.Context {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.turnCtx != nil {
		return s.turnCtx
	}
	return context.Background()
}

// send writes a frame to the host when a turn is active.
func (s *session) send(frame *harnessv1.PluginTurnFrame) error {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	if s.stream == nil {
		return nil
	}
	return s.stream.Send(frame)
}

// emitEvent sends one SessionEvent.
func (s *session) emitEvent(mutate func(*harnessv1.SessionEvent)) error {
	s.sendMu.Lock()
	if s.stream == nil {
		s.sendMu.Unlock()
		return nil
	}
	s.seq++
	event := &harnessv1.SessionEvent{
		EventId:           fmt.Sprintf("codex-%s-%d", s.id, s.seq),
		TimestampUnixNano: s.server.clock().UnixNano(),
	}
	mutate(event)
	stream := s.stream
	s.sendMu.Unlock()
	return stream.Send(&harnessv1.PluginTurnFrame{Payload: &harnessv1.PluginTurnFrame_Event{Event: event}})
}

// onNotification routes codex notifications into per-turn queues.
func (s *session) onNotification(method string, params json.RawMessage) {
	seq := s.noteSeq.Add(1)
	switch method {
	case "turn/completed":
		var payload appserver.TurnCompleted
		if err := json.Unmarshal(params, &payload); err != nil {
			return
		}
		if !s.acceptsTurnCompletion(payload.Turn.ID) {
			return
		}
		select {
		case s.turnDone <- payload:
		default:
		}
	case "error":
		var payload appserver.ErrorNotification
		if err := json.Unmarshal(params, &payload); err != nil {
			return
		}
		if s.turnErrs != nil {
			select {
			case s.turnErrs <- payload:
			default:
			}
		}
	default:
		if s.notes == nil {
			return
		}
		select {
		case s.notes <- sequencedNote{
			seq:  seq,
			note: appserver.Notification{Method: method, Params: params},
		}:
		default:
		}
	}
}

// onServerRequest answers codex-initiated approval requests.
func (s *session) onServerRequest(method string, _ json.RawMessage) (any, *appserver.RPCError) {
	switch method {
	case "item/commandExecution/requestApproval", "execCommandApproval", "applyPatchApproval",
		"item/fileChange/requestApproval":
		// approvals never happen with approval_policy=never; decline defensively.
		return map[string]any{"decision": "decline"}, nil
	case "mcpServer/elicitation/request":
		return map[string]any{"action": "decline"}, nil
	default:
		return nil, &appserver.RPCError{Code: -32601, Message: "unsupported server request: " + method}
	}
}

// runTurn drives one codex turn to completion.
func (s *session) runTurn(ctx context.Context, start *harnessv1.StartTurnRequest) *harnessv1.TurnResult {
	result := &harnessv1.TurnResult{TurnId: start.GetTurnId()}
	if s.client == nil {
		result.Error = errorDetail(harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL, 500, "session is not connected")
		return result
	}
	if s.notes == nil {
		result.Error = errorDetail(harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL, 500, "turn was not initialized")
		return result
	}

	prompt := start.GetPrompt()
	if s.pendingSystemPrompt != "" {
		prompt = "<system_instructions>\n" + s.pendingSystemPrompt + "\n</system_instructions>\n\n" + prompt
		s.pendingSystemPrompt = ""
	}
	params := appserver.TurnStartParams{
		ThreadID:       s.id,
		Input:          []appserver.TextUserInput{{Type: "text", Text: prompt}},
		Model:          s.model,
		Effort:         s.effort,
		ApprovalPolicy: "never",
		Cwd:            s.cwd,
		SandboxPolicy:  s.sandboxPolicyValue(),
	}
	var started appserver.TurnStartResult
	if err := s.client.Call(ctx, "turn/start", params, &started); err != nil {
		result.Error = classifyCodexError(err)
		return result
	}
	codexTurnID := strings.TrimSpace(started.Turn.ID)
	s.mu().Lock()
	s.codexTurnID = codexTurnID
	s.mu().Unlock()

	noteSync := make(chan chan struct{})
	noteLoopDone := make(chan struct{})
	s.mu().Lock()
	s.noteSync = noteSync
	s.noteLoopDone = noteLoopDone
	s.mu().Unlock()
	defer func() {
		s.mu().Lock()
		if s.noteSync == noteSync {
			s.noteSync = nil
			s.noteLoopDone = nil
		}
		s.mu().Unlock()
		close(noteLoopDone)
	}()

	for {
		select {
		case <-ctx.Done():
			result.FinalContent = s.collected()
			s.settleInterruptedTurn(codexTurnID)
			result.Error = errorDetail(harnessv1.ErrorCategory_ERROR_CATEGORY_TRANSIENT, 499, "turn cancelled")
			return result
		case note := <-s.notes:
			s.handleSequencedNotification(note)
		case done := <-noteSync:
			s.drainNotes()
			close(done)
		case completed := <-s.turnDone:
			if !turnCompletionMatches(codexTurnID, completed.Turn.ID) {
				continue
			}
			// Notifications are queued strictly before turn/completed, so drain
			// the remainder to keep every delta in the streamed transcript.
			s.drainNotes()
			return s.finishTurn(start.GetTurnId(), completed)
		case failure := <-s.turnErrs:
			if !failure.WillRetry && failure.Error != nil {
				_ = s.emitEvent(func(e *harnessv1.SessionEvent) {
					e.Kind = harnessv1.SessionEventKind_SESSION_EVENT_KIND_SESSION_WARNING
					e.Text = truncate(failure.Error.Message, 2000)
				})
			}
		}
	}
}

// acceptsTurnCompletion fences stale turn/completed notifications by the active
// app-server turn id. A missing turn id remains accepted for compatibility.
func (s *session) acceptsTurnCompletion(completedTurnID string) bool {
	s.mu().Lock()
	activeTurnID := s.codexTurnID
	s.mu().Unlock()
	return turnCompletionMatches(activeTurnID, completedTurnID)
}

func turnCompletionMatches(activeTurnID, completedTurnID string) bool {
	activeTurnID = strings.TrimSpace(activeTurnID)
	completedTurnID = strings.TrimSpace(completedTurnID)
	if activeTurnID == "" || completedTurnID == "" {
		return true
	}
	return activeTurnID == completedTurnID
}

// settleInterruptedTurn sends turn/interrupt and waits briefly for the matching
// turn/completed so the cancelled turn cannot race the next turn on this thread.
func (s *session) settleInterruptedTurn(activeTurnID string) {
	settleCtx, cancel := context.WithTimeout(context.Background(), turnInterruptSettleTimeout)
	defer cancel()
	_ = s.interrupt(settleCtx)
	for {
		select {
		case <-settleCtx.Done():
			return
		case completed := <-s.turnDone:
			if turnCompletionMatches(activeTurnID, completed.Turn.ID) {
				return
			}
		case <-s.notes:
		case <-s.turnErrs:
		}
	}
}

// drainNotes flushes notifications that arrived before turn/completed.
func (s *session) drainNotes() {
	for {
		select {
		case note := <-s.notes:
			s.handleSequencedNotification(note)
		default:
			return
		}
	}
}

// handleNotification converts one codex notification into sofa events.
func (s *session) handleNotification(note appserver.Notification) {
	s.handleSequencedNotification(sequencedNote{seq: s.noteSeq.Load(), note: note})
}

func (s *session) handleSequencedNotification(sequenced sequencedNote) {
	note := sequenced.note
	switch note.Method {
	case "item/agentMessage/delta":
		s.handleAgentMessageDelta(note.Params)
	case "item/reasoning/textDelta", "item/reasoning/summaryTextDelta":
		s.handleReasoningTextDelta(note.Params)
	case "item/commandExecution/outputDelta", "execCommandOutputDelta",
		"item/fileChange/outputDelta", "applyPatchOutputDelta":
		s.handleToolOutputDelta(note.Method, note.Params)
	case "item/started", "item/completed":
		s.handleItemNotificationAtSeq(note.Method == "item/started", note.Params, sequenced.seq)
	case "thread/tokenUsage/updated":
		s.handleTokenUsage(note.Params)
	}
}

func (s *session) handleAgentMessageDelta(params json.RawMessage) {
	var delta appserver.AgentMessageDelta
	if err := json.Unmarshal(params, &delta); err != nil {
		return
	}
	s.eventsMu.Lock()
	s.finalText.WriteString(delta.Delta)
	s.eventsMu.Unlock()
	_ = s.emitEvent(func(e *harnessv1.SessionEvent) {
		e.Kind = harnessv1.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_MESSAGE_DELTA
		e.MessageId = delta.ItemID
		e.Text = delta.Delta
	})
}

func (s *session) handleReasoningTextDelta(params json.RawMessage) {
	var delta appserver.ReasoningTextDelta
	if err := json.Unmarshal(params, &delta); err != nil {
		return
	}
	_ = s.emitEvent(func(e *harnessv1.SessionEvent) {
		e.Kind = harnessv1.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_REASONING_DELTA
		e.MessageId = delta.ItemID
		e.Text = delta.Delta
	})
}

func (s *session) handleToolOutputDelta(method string, params json.RawMessage) {
	var delta appserver.ToolOutputDelta
	if err := json.Unmarshal(params, &delta); err != nil {
		return
	}
	text := delta.TextDelta()
	if text == "" || delta.ItemID == "" {
		return
	}
	callID, reservedName, resolved := s.reservationForItem(delta.ItemID)
	if resolved {
		s.markStartedTool(callID)
	}
	toolName := s.toolNameFor(delta.ItemID, outputDeltaToolName(method))
	if resolved && reservedName != "" {
		toolName = reservedName
	}
	s.markToolOutputStreamed(delta.ItemID)
	_ = s.emitEvent(func(e *harnessv1.SessionEvent) {
		e.Kind = harnessv1.SessionEventKind_SESSION_EVENT_KIND_TOOL_SHELL_OUTPUT
		e.ToolCallId = delta.ItemID
		e.ToolName = toolName
		e.Text = s.scrubText(text)
	})
}

func (s *session) handleItemNotificationAtSeq(started bool, params json.RawMessage, noteSeq uint64) {
	var payload appserver.ItemNotification
	if err := json.Unmarshal(params, &payload); err != nil {
		return
	}
	if payload.Item.Type == "contextCompaction" && !s.isMainThreadID(payload.ThreadID) {
		return
	}
	if started && s.isMainThreadID(payload.ThreadID) &&
		(payload.Item.Type == "reasoning" || payload.Item.Type == "agentMessage") {
		s.releaseUnstartedApprovedTools(noteSeq)
	}
	s.handleItem(started, payload.Item)
}

func (s *session) handleTokenUsage(params json.RawMessage) {
	var usage appserver.TokenUsageNotification
	if err := json.Unmarshal(params, &usage); err != nil {
		return
	}
	if !s.isMainThreadUsage(usage) {
		return
	}
	last := usage.TokenUsage.EffectiveLast()
	_ = s.emitEvent(func(e *harnessv1.SessionEvent) {
		e.Kind = harnessv1.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_USAGE
		e.Usage = &harnessv1.TokenUsage{
			Model:           s.model,
			InputTokens:     last.InputTokens,
			OutputTokens:    last.OutputTokens,
			ReasoningTokens: last.ReasoningOutputTokens,
			CacheReadTokens: last.CachedInputTokens,
		}
	})
	if pressure, ok := s.computeContextPressure(usage); ok {
		_ = s.emitEvent(func(e *harnessv1.SessionEvent) {
			e.Kind = harnessv1.SessionEventKind_SESSION_EVENT_KIND_CONTEXT_PRESSURE
			e.ContextPressure = pressure
		})
	}
}

const (
	codexDefaultContextWindow = int64(272000)
	codexAutoCompactRatio     = 0.90
)

func (s *session) isMainThreadUsage(usage appserver.TokenUsageNotification) bool {
	return s.isMainThreadID(usage.ThreadID)
}

func (s *session) isMainThreadID(threadID string) bool {
	threadID = strings.TrimSpace(threadID)
	return threadID == "" || threadID == s.id
}

func (s *session) computeContextPressure(usage appserver.TokenUsageNotification) (*harnessv1.ContextPressure, bool) {
	if !s.isMainThreadUsage(usage) {
		return nil, false
	}
	current := usage.TokenUsage.EffectiveLast().CurrentWindowTokens()
	reported, limit, known := s.resolveContextWindow(usage)
	pressure := &harnessv1.ContextPressure{
		Known:                     known,
		CurrentContextTokens:      current,
		ReportedWindowTokens:      reported,
		EffectiveAutoCompactLimit: limit,
	}
	if known && limit > 0 {
		pressure.FillRatio = float64(current) / float64(limit)
	}
	return pressure, true
}

func (s *session) resolveContextWindow(usage appserver.TokenUsageNotification) (int64, int64, bool) {
	reported := s.configuredContextWindow
	if reported <= 0 {
		if underlying, ok := usage.TokenUsage.EffectiveModelContextWindow(); ok && underlying > 0 {
			reported = underlying
		}
	}
	if s.configuredAutoCompactLimit > 0 {
		return reported, s.configuredAutoCompactLimit, true
	}
	if reported <= 0 {
		return 0, 0, false
	}
	if s.configuredContextWindow <= 0 && !s.nativeOpenAIAuth && reported == codexDefaultContextWindow {
		return reported, 0, false
	}
	limit := int64(float64(reported) * codexAutoCompactRatio)
	return reported, limit, limit > 0
}

// handleItem converts a thread item lifecycle transition into sofa events.
//
// Codex does not guarantee that the app-server item id equals the hook
// tool_use_id that created the host reservation, and several tool item types
// (custom/dynamic tools, extensions) are not covered by itemToolName. Resolve
// the item against live reservations first so a completed tool can never leave
// a phantom reservation behind just because its type or id shape changed.
func (s *session) handleItem(started bool, item appserver.ThreadItem) {
	if s.handleNonToolItem(started, item) {
		return
	}
	toolName := itemToolName(item)
	callID := ""
	// Bind only on item/started. Binding on item/completed could misattribute a
	// completion whose PostToolUse hook already released a different call to an
	// unrelated live reservation.
	if toolName == "" {
		if id, name, ok := s.reservationForItem(item.ID); ok {
			callID = id
			toolName = name
		} else if started && isToolItemType(item.Type) {
			callID, _, _ = s.bindItem(item.ID, "")
		}
	} else if started {
		boundID, boundName, bound := s.bindItem(item.ID, toolName)
		callID = boundID
		if bound {
			toolName = boundName
		}
	}
	if started {
		if callID != "" {
			s.markStartedTool(callID)
		} else if isToolItemType(item.Type) && toolName != "" {
			s.stateMu.Lock()
			if s.unmatchedStarted == nil {
				s.unmatchedStarted = map[string]string{}
			}
			s.unmatchedStarted[item.ID] = toolName
			s.stateMu.Unlock()
		}
	} else if item.ID != "" {
		s.stateMu.Lock()
		delete(s.unmatchedStarted, item.ID)
		s.stateMu.Unlock()
	}
	if toolName == "" {
		s.handleAssistantMessage(started, item)
		return
	}
	s.warnIfHookMissing(toolName, item.ID)
	if started {
		s.handleItemStarted(item, toolName)
		return
	}
	s.handleItemCompleted(item, toolName)
}

func (s *session) handleNonToolItem(started bool, item appserver.ThreadItem) bool {
	switch item.Type {
	case "contextCompaction":
		s.handleContextCompaction(started)
		return true
	case "reasoning":
		s.handleReasoningItem(started, item)
		return true
	default:
		return false
	}
}

func (s *session) handleContextCompaction(started bool) {
	s.setCompacting(started)
	if started {
		return
	}
	_ = s.emitEvent(func(e *harnessv1.SessionEvent) {
		e.Kind = harnessv1.SessionEventKind_SESSION_EVENT_KIND_COMPACTION_COMPLETED
		e.Text = "codex context compaction completed"
	})
}

func (s *session) handleReasoningItem(started bool, item appserver.ThreadItem) {
	text := item.ReasoningText()
	if started || text == "" {
		return
	}
	_ = s.emitEvent(func(e *harnessv1.SessionEvent) {
		e.Kind = harnessv1.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_REASONING
		e.MessageId = item.ID
		e.Text = text
	})
}

func (s *session) setCompacting(compacting bool) {
	s.compactionFence.Lock()
	s.mu().Lock()
	s.compacting = compacting
	s.mu().Unlock()
	s.compactionFence.Unlock()
}

func (s *session) isCompacting() bool {
	s.mu().Lock()
	defer s.mu().Unlock()
	return s.compacting
}

// steerTurn appends user-visible input to the active turn unless codex is
// compacting, in which case turn/steer must be suppressed.
func (s *session) steerTurn(ctx context.Context, text string) error {
	text = strings.TrimSpace(text)
	if text == "" || s.isCompacting() || s.client == nil {
		return nil
	}
	s.mu().Lock()
	expectedTurnID := s.codexTurnID
	s.mu().Unlock()
	err := s.client.CallLocked(ctx, "turn/steer", appserver.TurnSteerParams{
		ThreadID:       s.id,
		Input:          []appserver.TextUserInput{{Type: "text", Text: text}},
		ExpectedTurnID: expectedTurnID,
	}, nil, &s.compactionFence, func() bool {
		return !s.isCompacting()
	})
	if errors.Is(err, appserver.ErrCallSuppressed) {
		return nil
	}
	return err
}

func initializeCapabilities(rawOptions []byte) *appserver.InitializeCapabilities {
	capabilities := &appserver.InitializeCapabilities{ExperimentalAPI: true}
	if !streamRawReasoningDeltas(rawOptions) {
		capabilities.OptOutNotificationMethods = []string{"item/reasoning/textDelta"}
	}
	return capabilities
}

func (s *session) handleAssistantMessage(started bool, item appserver.ThreadItem) {
	if started || item.Type != "agentMessage" {
		return
	}
	s.eventsMu.Lock()
	full := item.Text
	if full == "" {
		full = s.finalText.String()
	}
	s.msgID = item.ID
	s.finalText.Reset()
	s.finalText.WriteString(full)
	s.eventsMu.Unlock()
	_ = s.emitEvent(func(e *harnessv1.SessionEvent) {
		e.Kind = harnessv1.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_MESSAGE
		e.MessageId = item.ID
		e.Text = full
	})
}

func (s *session) handleItemStarted(item appserver.ThreadItem, toolName string) {
	s.stateMu.Lock()
	s.toolNames[item.ID] = toolName
	s.stateMu.Unlock()
	args := item.Arguments
	text := ""
	switch item.Type {
	case "commandExecution":
		args, text = commandExecutionObservability(item)
	case "fileChange":
		args, text = fileChangeObservability(item)
	case "mcpToolCall":
		if summary := mcpArgumentsSummary(item.Arguments); summary != "" {
			text = "arguments: " + summary
		}
	}
	args = s.scrubBytes(args)
	text = s.scrubText(text)
	_ = s.emitEvent(func(e *harnessv1.SessionEvent) {
		e.Kind = harnessv1.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_START
		e.ToolCallId = item.ID
		e.ToolName = toolName
		e.ArgumentsJson = args
		e.Text = text
	})
}

func (s *session) handleItemCompleted(item appserver.ThreadItem, toolName string) {
	if (item.Type == "commandExecution" || item.Type == "fileChange") && !s.toolOutputWasStreamed(item.ID) {
		if aggregate := aggregatedToolOutput(item); aggregate != "" {
			s.markToolOutputStreamed(item.ID)
			text := s.scrubText(aggregate)
			_ = s.emitEvent(func(e *harnessv1.SessionEvent) {
				e.Kind = harnessv1.SessionEventKind_SESSION_EVENT_KIND_TOOL_SHELL_OUTPUT
				e.ToolCallId = item.ID
				e.ToolName = toolName
				e.Text = text
			})
		}
	}

	failed, failure := toolFailure(item)
	text := toolCompletionText(item, failed, failure)
	_ = s.emitEvent(func(e *harnessv1.SessionEvent) {
		e.Kind = harnessv1.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_COMPLETE
		e.ToolCallId = item.ID
		e.ToolName = toolName
		e.ResultJson = s.scrubBytes(completionResultJSON(item))
		e.Text = s.scrubText(text)
		if failed {
			e.ErrorMessage = s.scrubText(failure)
		}
	})
	s.reportCompletedTool(item, toolName, failed, failure)
}

// reportCompletedTool releases the reservation that produced this completion.
// The PostToolUse frame must carry the original pre-tool call id, because that
// is the key the host reserved; sending the app-server item id instead would
// leave inFlightNonHost permanently elevated for the turn.
func (s *session) reportCompletedTool(item appserver.ThreadItem, toolName string, failed bool, failure string) {
	itemID := item.ID
	callID, reservedName, reserved := s.resolveCompletionReservation(itemID, toolName)
	reportID := itemID
	if reserved {
		reportID = callID
		if reservedName != "" {
			toolName = reservedName
		}
	} else if !failed || s.hasSameFamilyReservation(toolName) {
		// A failed item with no reservation is reported only when no live
		// same-family reservation exists; otherwise the terminal id is an
		// alias of that reservation and must never be misattributed.
		return
	}
	if !s.shouldReportCompletedTool(reportID, failed) {
		return
	}
	succeeded := !failed
	req := controlRequest{
		Op:        opPostToolUse,
		Tool:      toolName,
		CallID:    reportID,
		HookID:    reportID,
		Succeeded: &succeeded,
		Error:     s.scrubText(failure),
	}
	populatePostToolCommand(&req, item)
	s.afterToolAsync(s.turnContext(), req)
}

func populatePostToolCommand(req *controlRequest, item appserver.ThreadItem) {
	if item.Type != "commandExecution" {
		return
	}
	req.CommandPreview = commandPreviewFromItem(item)
	if code := commandExitCode(item); code != nil {
		req.ExitCode = int32(*code)
		req.HasExitCode = true
	}
}

func commandPreviewFromItem(item appserver.ThreadItem) string {
	raw := item.Command
	if len(raw) == 0 {
		raw = item.Arguments
	}
	return commandPreviewFromJSON(raw)
}

func commandPreviewFromJSON(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var single string
	if err := json.Unmarshal(raw, &single); err == nil {
		return strings.TrimSpace(single)
	}
	var parts []string
	if err := json.Unmarshal(raw, &parts); err == nil {
		return strings.TrimSpace(strings.Join(parts, " "))
	}
	return ""
}

func toolCompletionText(item appserver.ThreadItem, failed bool, failure string) string {
	switch item.Type {
	case "commandExecution":
		if code := commandExitCode(item); code != nil {
			return fmt.Sprintf("exit code %d", *code)
		}
		if failed {
			return failure
		}
	case "fileChange":
		_, text := fileChangeObservability(item)
		if failed {
			return strings.TrimSpace(text + " - " + failure)
		}
		return text
	case "mcpToolCall":
		if failed {
			return failure
		}
	}
	return ""
}

// finishTurn builds the final result for a completed turn.
func (s *session) finishTurn(turnID string, completed appserver.TurnCompleted) *harnessv1.TurnResult {
	result := &harnessv1.TurnResult{TurnId: turnID}
	s.eventsMu.Lock()
	result.FinalContent = s.finalText.String()
	result.AssistantMessageId = s.msgID
	s.eventsMu.Unlock()
	if completed.Turn.Error != nil {
		if detail := s.turnErrorDetail(completed.Turn.Error); detail != nil {
			result.Error = detail
			return result
		}
	}
	if completed.Turn.Status == "failed" {
		result.Error = errorDetail(harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL, 500, "codex turn failed without an error message")
	}
	return result
}

// turnErrorDetail classifies a turn error, consulting AdditionalDetail and
// CodexErrorInfo when Message is empty or generic. Detection copies are
// normalized; emitted diagnostics decode structured JSON, are scrubbed, then
// bounded.
func (s *session) turnErrorDetail(turnErr *appserver.TurnError) *harnessv1.ErrorDetail {
	primary := turnErr.Message
	extra := s.visibleTurnErrorExtra(turnErr)
	auxTruncated := turnErrorExtraIndicatesTruncation(turnErr)
	if strings.TrimSpace(primary) == "" {
		if strings.TrimSpace(extra) == "" {
			return nil
		}
		if detail, ok := authoritativeTurnErrorAuxDetail(turnErr); ok {
			return s.finishErrorDetail(detail.GetCategory(), detail.GetHttpStatusCode(), extra)
		}
		if auxTruncated {
			return s.finishErrorDetail(harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL, 0, extra)
		}
		detail := classifyMessage(extra, 0)
		return s.finishErrorDetail(detail.GetCategory(), detail.GetHttpStatusCode(), extra)
	}
	primaryDetail := classifyMessage(primary, 0)
	if !isGenericTurnPrimaryDetail(primaryDetail) {
		return s.finishErrorDetail(primaryDetail.GetCategory(), primaryDetail.GetHttpStatusCode(), primary)
	}
	combined := primary
	if extra != "" {
		combined = primary + " | " + extra
	}
	if detail, ok := authoritativeTurnErrorAuxDetail(turnErr); ok {
		return s.finishErrorDetail(detail.GetCategory(), detail.GetHttpStatusCode(), combined)
	}
	if auxTruncated {
		return s.finishErrorDetail(harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL, 0, combined)
	}
	return s.finishErrorDetail(primaryDetail.GetCategory(), primaryDetail.GetHttpStatusCode(), primary)
}

func (s *session) finishErrorDetail(cat harnessv1.ErrorCategory, status int32, rawMessage string) *harnessv1.ErrorDetail {
	return errorDetail(cat, status, "%s", truncate(s.scrubText(rawMessage), 2000))
}

func isGenericTurnPrimaryDetail(detail *harnessv1.ErrorDetail) bool {
	if detail == nil {
		return true
	}
	switch detail.GetCategory() {
	case harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL:
		return detail.GetHttpStatusCode() == 500
	case harnessv1.ErrorCategory_ERROR_CATEGORY_TRANSIENT:
		return detail.GetHttpStatusCode() == 503
	default:
		return false
	}
}

func authoritativeTurnErrorAuxDetail(turnErr *appserver.TurnError) (*harnessv1.ErrorDetail, bool) {
	for _, candidate := range []string{
		strings.TrimSpace(turnErr.AdditionalDetail),
		codexErrorInfoDetectionText(turnErr.CodexErrorInfo),
	} {
		if candidate == "" {
			continue
		}
		detail := classifyMessage(candidate, 0)
		if isPermanentNonTruncationDetail(detail) {
			return detail, true
		}
	}
	return nil, false
}

func isPermanentNonTruncationDetail(detail *harnessv1.ErrorDetail) bool {
	if detail == nil {
		return false
	}
	switch detail.GetCategory() {
	case harnessv1.ErrorCategory_ERROR_CATEGORY_AUTHENTICATION,
		harnessv1.ErrorCategory_ERROR_CATEGORY_AUTHORIZATION,
		harnessv1.ErrorCategory_ERROR_CATEGORY_QUOTA,
		harnessv1.ErrorCategory_ERROR_CATEGORY_RATE_LIMIT,
		harnessv1.ErrorCategory_ERROR_CATEGORY_SESSION_NOT_FOUND,
		harnessv1.ErrorCategory_ERROR_CATEGORY_UNSUPPORTED_CAPABILITY,
		harnessv1.ErrorCategory_ERROR_CATEGORY_CONTEXT_LIMIT:
		return true
	case harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL:
		return detail.GetHttpStatusCode() != 0 && detail.GetHttpStatusCode() != 500
	default:
		return false
	}
}

func (s *session) visibleTurnErrorExtra(turnErr *appserver.TurnError) string {
	parts := make([]string, 0, 2)
	if detail := strings.TrimSpace(turnErr.AdditionalDetail); detail != "" {
		parts = append(parts, s.scrubText(detail))
	}
	if info := s.codexErrorInfoVisibleText(turnErr.CodexErrorInfo); info != "" {
		parts = append(parts, info)
	}
	return strings.Join(parts, " | ")
}

func (s *session) codexErrorInfoVisibleText(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return strings.TrimSpace(s.scrubText(text))
	}
	var decoded any
	if json.Unmarshal(raw, &decoded) != nil {
		return s.scrubText(trimmed)
	}
	marshaled, err := json.Marshal(s.scrubJSONValue(decoded))
	if err != nil {
		return s.scrubText(trimmed)
	}
	return string(marshaled)
}

func (s *session) scrubJSONValue(value any) any {
	switch typed := value.(type) {
	case string:
		return s.scrubText(typed)
	case []any:
		out := make([]any, len(typed))
		for i, item := range typed {
			out[i] = s.scrubJSONValue(item)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(typed))
		for key, item := range typed {
			out[s.scrubText(key)] = s.scrubJSONValue(item)
		}
		return out
	default:
		return value
	}
}

func codexErrorInfoDetectionText(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return camelCaseToSnakeCase(strings.TrimSpace(text))
	}
	return camelCaseToSnakeCase(trimmed)
}

func turnErrorExtraIndicatesTruncation(turnErr *appserver.TurnError) bool {
	for _, field := range []string{
		strings.TrimSpace(turnErr.AdditionalDetail),
		codexErrorInfoDetectionText(turnErr.CodexErrorInfo),
	} {
		lower := strings.ToLower(strings.TrimSpace(field))
		if lower == "" {
			continue
		}
		if isIsolatedTruncationSentinel(lower) || isOutputTruncatedMessage(lower) {
			return true
		}
	}
	return false
}

func isIsolatedTruncationSentinel(lower string) bool {
	switch lower {
	case "max_output_tokens", "max output tokens", "maximum output tokens",
		"output token limit", "output tokens limit":
		return true
	}
	compact := strings.Join(strings.Fields(lower), "")
	return compact == `{"type":"max_output_tokens"}` || compact == `{"type":"maxoutputtokens"}`
}

func camelCaseToSnakeCase(value string) string {
	var builder strings.Builder
	builder.Grow(len(value) + 8)
	for i := 0; i < len(value); i++ {
		c := value[i]
		if c >= 'A' && c <= 'Z' {
			if i > 0 {
				prev := value[i-1]
				nextLower := i+1 < len(value) && value[i+1] >= 'a' && value[i+1] <= 'z'
				if (prev >= 'a' && prev <= 'z') || (prev >= '0' && prev <= '9') || nextLower {
					builder.WriteByte('_')
				}
			}
			builder.WriteByte(c + ('a' - 'A'))
			continue
		}
		builder.WriteByte(c)
	}
	return builder.String()
}

// collected returns the assistant text accumulated so far.
func (s *session) collected() string {
	s.eventsMu.Lock()
	defer s.eventsMu.Unlock()
	return s.finalText.String()
}

// sandboxPolicyValue maps the session sandbox mode onto a turn sandbox policy.
func (s *session) sandboxPolicyValue() *appserver.SandboxPolicy {
	if s.readOnly {
		return appserver.ReadOnlySandbox()
	}
	return appserver.DangerFullAccess()
}

// interrupt cancels the in-flight codex turn.
func (s *session) interrupt(ctx context.Context) error {
	if s.client == nil {
		return nil
	}
	sendCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return s.client.Call(sendCtx, "turn/interrupt", appserver.TurnInterruptParams{ThreadID: s.id}, nil)
}

// hostToolList renders the host tools for codex's MCP tool discovery.
func (s *session) hostToolList() []controlTool {
	out := make([]controlTool, 0, len(s.hostTools))
	for _, spec := range s.hostTools {
		schema := spec.GetParametersJsonSchema()
		if len(schema) == 0 {
			schema = []byte(`{"type":"object","properties":{}}`)
		}
		out = append(out, controlTool{
			Name:        spec.GetName(),
			Description: spec.GetDescription(),
			InputSchema: json.RawMessage(schema),
		})
	}
	return out
}

// findHostTool looks up a declared host tool by name.
func (s *session) findHostTool(name string) *harnessv1.HostToolSpec {
	for _, spec := range s.hostTools {
		if spec.GetName() == name {
			return spec
		}
	}
	return nil
}

// callHostTool forwards an MCP tool call to the host over RunTurn.
func (s *session) callHostTool(req controlRequest) controlResponse {
	name := strings.TrimSpace(req.Tool)
	if name == "" {
		return controlResponse{Error: "call_tool requires a tool name"}
	}
	if s.findHostTool(name) == nil {
		return controlResponse{Error: "unknown host tool " + name}
	}
	router := s.currentRouter()
	if router == nil {
		return controlResponse{Error: "no active turn for host tool " + name}
	}
	// Serialize a handoff/completion call behind every PostToolUse frame that
	// has already been sent. The host dispatches PostToolUse and InvokeHostTool
	// on independent goroutines, so without this barrier sofa_complete_work
	// could observe the just-finished tool as still in flight.
	s.syncNotifications(router)
	s.waitForPendingPosts(router)
	callID := strings.TrimSpace(req.CallID)
	if callID == "" {
		callID = newCallID("tool")
	}
	ch := router.registerTool(callID)
	defer router.dropTool(callID)

	args := req.Args
	if len(args) == 0 {
		args = []byte("{}")
	}
	if err := s.send(&harnessv1.PluginTurnFrame{Payload: &harnessv1.PluginTurnFrame_InvokeHostTool{
		InvokeHostTool: &harnessv1.InvokeHostToolRequest{
			ToolCallId:    callID,
			ToolName:      name,
			ArgumentsJson: args,
		},
	}}); err != nil {
		return controlResponse{Error: "send host tool request: " + err.Error()}
	}

	select {
	case resp := <-ch:
		payload, err := json.Marshal(map[string]any{"text": resp.GetTextResultForLlm()})
		if err != nil {
			return controlResponse{Error: err.Error()}
		}
		return controlResponse{
			ResultType: int32(resp.GetResultType()),
			Text:       string(payload),
			HandlerErr: resp.GetHandlerError(),
			OK:         true,
		}
	case <-time.After(hostToolTimeout):
		return controlResponse{Error: "host tool " + name + " timed out"}
	case <-router.closedCh():
		return controlResponse{Error: "turn ended before host tool " + name + " completed"}
	}
}

func (s *session) syncNotifications(router *turnRouter) {
	s.stateMu.Lock()
	noteSync, noteLoopDone := s.noteSync, s.noteLoopDone
	s.stateMu.Unlock()
	if noteSync == nil {
		return
	}
	done := make(chan struct{})
	select {
	case noteSync <- done:
	case <-noteLoopDone:
		return
	case <-router.closedCh():
		return
	case <-time.After(pendingPostTimeout):
		return
	}
	select {
	case <-done:
	case <-noteLoopDone:
	case <-router.closedCh():
	case <-time.After(pendingPostTimeout):
	}
}

// gateTool asks the host whether a built-in tool may run.
func (s *session) gateTool(ctx context.Context, req controlRequest) controlResponse {
	name := strings.TrimSpace(req.Tool)
	if name == "" {
		return controlResponse{Error: "pre_tool_use requires a tool name"}
	}
	if isHostTool(name) || s.findHostTool(name) != nil {
		// Anti-double-interception: host tools never pass through agent hooks.
		return controlResponse{Allow: true, OK: true}
	}
	router := s.currentRouter()
	if router == nil {
		return controlResponse{Allow: true, OK: true}
	}
	hookID := strings.TrimSpace(req.HookID)
	if hookID == "" {
		hookID = newCallID("hook")
	}
	ch := router.registerHook(hookID)
	defer router.dropHook(hookID)

	args := req.Args
	if len(args) == 0 {
		args = []byte("{}")
	}
	if err := s.send(&harnessv1.PluginTurnFrame{Payload: &harnessv1.PluginTurnFrame_PreToolUse{
		PreToolUse: &harnessv1.PreToolUseRequest{
			HookCallId:     hookID,
			ToolCallId:     req.CallID,
			ToolName:       name,
			ArgumentsJson:  args,
			ToolCategory:   toolCategoryFromControl(req.Category),
			CommandPreview: req.CommandPreview,
		},
	}}); err != nil {
		return controlResponse{Error: "send pre-tool-use request: " + err.Error()}
	}
	// Reserve locally as soon as the host is asked to reserve. If the decision
	// frame is lost or times out after the host already recorded the call, a
	// later item completion can still release it instead of leaking until turn
	// end.
	s.noteGatePending(req.CallID, name)

	select {
	case decision := <-ch:
		s.recordGateDecision(req.CallID, name, decision.GetAllow())
		return controlResponse{
			Allow:       decision.GetAllow(),
			Reason:      decision.GetDenyReason(),
			Context:     decision.GetAdditionalContext(),
			UpdatedArgs: json.RawMessage(decision.GetModifiedArgumentsJson()),
			OK:          true,
		}
	case <-time.After(hookTimeout):
		return controlResponse{Allow: false, Reason: "sofa host did not answer the pre-tool-use gate in time"}
	case <-router.closedCh():
		return controlResponse{Allow: false, Reason: "sofa host turn ended before the tool gate resolved"}
	}
}

type postToolPost struct {
	router   *turnRouter
	waitCh   chan string
	hookID   string
	exchange *postToolExchange
}

// afterTool reports a completed tool execution to the host and returns any
// additional context the host attaches to the single PostToolUse exchange.
func (s *session) afterTool(ctx context.Context, req controlRequest) controlResponse {
	if shared := s.takePostToolExchange(req.CallID); shared != nil {
		return controlResponse{OK: true, Context: shared.wait(ctx)}
	}
	post, ok := s.beginAfterTool(req, false)
	if ok {
		additionalContext := s.finishOwnedPost(ctx, post)
		return controlResponse{OK: true, Context: additionalContext}
	}
	// Another reporter may have published the exchange between the first lookup
	// and beginAfterTool.
	if shared := s.takePostToolExchange(req.CallID); shared != nil {
		return controlResponse{OK: true, Context: shared.wait(ctx)}
	}
	return controlResponse{OK: true}
}

func (s *session) finishOwnedPost(ctx context.Context, post *postToolPost) string {
	defer func() {
		post.router.dropAck(post.hookID)
		s.endPostPending()
	}()
	additionalContext := s.waitPostToolAck(ctx, post.router, post.waitCh)
	post.exchange.complete(additionalContext)
	return additionalContext
}

// afterToolAsync publishes the PostToolUse frame before returning, but waits
// for the host acknowledgement in a goroutine so app-server notifications are
// never held behind a slow host.
func (s *session) afterToolAsync(ctx context.Context, req controlRequest) {
	post, ok := s.beginAfterTool(req, true)
	if !ok {
		return
	}
	go func() {
		defer func() {
			post.router.dropAck(post.hookID)
			s.endPostPending()
		}()
		post.exchange.complete(s.waitPostToolAck(ctx, post.router, post.waitCh))
	}()
}

func (s *session) beginAfterTool(req controlRequest, publish bool) (*postToolPost, bool) {
	name := strings.TrimSpace(req.Tool)
	if name == "" || isHostTool(name) || s.findHostTool(name) != nil {
		return nil, false
	}
	exchange, claimed := s.claimPostTool(req.CallID, publish)
	if !claimed {
		return nil, false
	}
	router := s.currentRouter()
	if router == nil {
		exchange.complete("")
		s.forgetPostToolExchange(req.CallID, exchange)
		return nil, false
	}
	hookID := strings.TrimSpace(req.HookID)
	if hookID == "" {
		hookID = newCallID("hook")
	}
	succeeded := true
	if req.Succeeded != nil {
		succeeded = *req.Succeeded
	}
	// Register the pending barrier before Send so a concurrent host tool call
	// cannot slip between the frame write and the counter increment.
	s.beginPostPending()
	waitCh := router.registerAck(hookID)
	if err := s.send(s.postToolUseFrame(req, name, hookID, succeeded)); err != nil {
		router.dropAck(hookID)
		s.endPostPending()
		// The release never reached the host; restore the reservation so the
		// turn-end sweep can retry it instead of leaking it permanently.
		s.unmarkHookPosted(req.CallID, name)
		s.forgetPostToolExchange(req.CallID, exchange)
		exchange.complete("")
		return nil, false
	}
	return &postToolPost{router: router, waitCh: waitCh, hookID: hookID, exchange: exchange}, true
}

func (s *session) postToolUseFrame(req controlRequest, name, hookID string, succeeded bool) *harnessv1.PluginTurnFrame {
	return &harnessv1.PluginTurnFrame{Payload: &harnessv1.PluginTurnFrame_PostToolUse{
		PostToolUse: &harnessv1.PostToolUseRequest{
			HookCallId:     hookID,
			ToolCallId:     req.CallID,
			ToolName:       name,
			Succeeded:      succeeded,
			ErrorMessage:   req.Error,
			CommandPreview: req.CommandPreview,
			ExitCode:       req.ExitCode,
			HasExitCode:    req.HasExitCode,
		},
	}}
}

func (s *session) waitPostToolAck(ctx context.Context, router *turnRouter, waitCh chan string) string {
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case additionalContext := <-waitCh:
		return additionalContext
	case <-time.After(30 * time.Second):
	case <-router.closedCh():
	case <-ctx.Done():
	}
	return ""
}

// beginPostPending registers an in-flight PostToolUse frame.
func (s *session) beginPostPending() {
	s.postMu.Lock()
	defer s.postMu.Unlock()
	if s.postPending == 0 {
		s.postIdle = make(chan struct{})
	}
	s.postPending++
}

// endPostPending marks one PostToolUse frame as fully acknowledged.
func (s *session) endPostPending() {
	s.postMu.Lock()
	defer s.postMu.Unlock()
	if s.postPending <= 0 {
		return
	}
	s.postPending--
	if s.postPending == 0 && s.postIdle != nil {
		close(s.postIdle)
		s.postIdle = nil
	}
}

// waitForPendingPosts blocks a host tool call until every PostToolUse frame
// sent earlier has been acknowledged by the host, so the host gate has already
// released those reservations before it evaluates the handoff barrier.
func (s *session) waitForPendingPosts(router *turnRouter) {
	s.postMu.Lock()
	if s.postPending == 0 {
		s.postMu.Unlock()
		return
	}
	idle := s.postIdle
	s.postMu.Unlock()
	select {
	case <-idle:
	case <-time.After(pendingPostTimeout):
	case <-router.closedCh():
	}
}

func (s *session) claimPostTool(callID string, publish bool) (*postToolExchange, bool) {
	exchange := newPostToolExchange()
	if callID == "" {
		return exchange, true
	}
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.hookPosted[callID] || s.hookDeclined[callID] {
		return nil, false
	}
	s.hookPosted[callID] = true
	delete(s.approvedTools, callID)
	if publish {
		if s.postExchanges == nil {
			s.postExchanges = make(map[string]*postToolExchange)
		}
		s.postExchanges[callID] = exchange
	}
	return exchange, true
}

func (s *session) takePostToolExchange(callID string) *postToolExchange {
	if callID == "" {
		return nil
	}
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	exchange := s.postExchanges[callID]
	if exchange != nil {
		delete(s.postExchanges, callID)
	}
	return exchange
}

func (s *session) forgetPostToolExchange(callID string, exchange *postToolExchange) {
	if callID == "" {
		return
	}
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.postExchanges[callID] == exchange {
		delete(s.postExchanges, callID)
	}
}

// unmarkHookPosted restores a reservation whose PostToolUse frame could not be
// sent, so a later turn-end sweep can still release it on the host.
func (s *session) unmarkHookPosted(callID, toolName string) {
	if callID == "" {
		return
	}
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.hookDeclined[callID] {
		return
	}
	delete(s.hookPosted, callID)
	if _, exists := s.approvedTools[callID]; !exists && toolName != "" {
		s.approvedTools[callID] = toolName
	}
}

func (s *session) shouldReportCompletedTool(callID string, failed bool) bool {
	if callID == "" {
		return false
	}
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.hookPosted[callID] || s.hookDeclined[callID] {
		return false
	}
	if !failed && s.approvedTools[callID] == "" {
		return false
	}
	return true
}

func (s *session) noteGatePending(callID, toolName string) {
	if callID == "" {
		return
	}
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.hookPosted[callID] || s.hookDeclined[callID] {
		return
	}
	if s.gatePending == nil {
		s.gatePending = map[string]bool{}
	}
	if s.approvedTools == nil {
		s.approvedTools = map[string]string{}
	}
	if s.unmatchedStarted == nil {
		s.unmatchedStarted = map[string]string{}
	}
	if s.startedTools == nil {
		s.startedTools = map[string]bool{}
	}
	s.hookSeen[callID] = true
	s.approvedTools[callID] = toolName
	s.gatePending[callID] = true
	var matchID string
	family := toolFamily(toolName)
	for itemID, startedName := range s.unmatchedStarted {
		if itemID == callID {
			matchID = itemID
			break
		}
		if family == "" || toolFamily(startedName) != family {
			continue
		}
		if matchID != "" {
			matchID = ""
			break
		}
		matchID = itemID
	}
	if matchID != "" {
		if s.itemAlias == nil {
			s.itemAlias = map[string]string{}
		}
		s.itemAlias[matchID] = callID
		s.startedTools[callID] = true
		delete(s.unmatchedStarted, matchID)
	}
}

func (s *session) recordGateDecision(callID, toolName string, allowed bool) {
	if callID == "" {
		return
	}
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.hookSeen == nil {
		s.hookSeen = map[string]bool{}
	}
	if s.hookDeclined == nil {
		s.hookDeclined = map[string]bool{}
	}
	if s.approvedTools == nil {
		s.approvedTools = map[string]string{}
	}
	if s.gatePending == nil {
		s.gatePending = map[string]bool{}
	}
	if s.approvedAtSeq == nil {
		s.approvedAtSeq = map[string]uint64{}
	}
	s.hookSeen[callID] = true
	delete(s.gatePending, callID)
	if !allowed {
		s.hookDeclined[callID] = true
		delete(s.approvedTools, callID)
		return
	}
	if s.hookPosted[callID] || s.hookDeclined[callID] {
		return
	}
	s.approvedTools[callID] = toolName
	delete(s.gatePending, callID)
	s.approvedAtSeq[callID] = s.noteSeq.Load()
}

func (s *session) closeOutstandingToolCalls(ctx context.Context) {
	s.stateMu.Lock()
	outstanding := make(map[string]string, len(s.approvedTools))
	for callID, toolName := range s.approvedTools {
		outstanding[callID] = toolName
	}
	s.stateMu.Unlock()

	callIDs := make([]string, 0, len(outstanding))
	for callID := range outstanding {
		callIDs = append(callIDs, callID)
	}
	sort.Strings(callIDs)
	succeeded := false
	for _, callID := range callIDs {
		if !s.toolCallOutstanding(callID) {
			continue
		}
		s.afterTool(ctx, controlRequest{
			Op:        opPostToolUse,
			Tool:      outstanding[callID],
			CallID:    callID,
			HookID:    "turn-end-" + callID,
			Succeeded: &succeeded,
			Error:     "codex turn ended before the tool reported completion",
		})
	}
}

func (s *session) toolCallOutstanding(callID string) bool {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return !s.hookPosted[callID] && !s.hookDeclined[callID] && s.approvedTools[callID] != ""
}

func (s *session) markStartedTool(callID string) {
	if callID == "" {
		return
	}
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.startedTools == nil {
		s.startedTools = map[string]bool{}
	}
	s.startedTools[callID] = true
}

func (s *session) releaseUnstartedApprovedTools(noteSeq uint64) {
	if noteSeq == 0 {
		return
	}
	s.stateMu.Lock()
	callIDs := make([]string, 0)
	tools := make(map[string]string)
	for callID, toolName := range s.approvedTools {
		approvedSeq, approved := s.approvedAtSeq[callID]
		if !approved || approvedSeq >= noteSeq ||
			s.hookPosted[callID] || s.hookDeclined[callID] ||
			s.gatePending[callID] || s.startedTools[callID] ||
			!isItemStartedToolFamily(toolName) {
			continue
		}
		callIDs = append(callIDs, callID)
		tools[callID] = toolName
	}
	s.stateMu.Unlock()

	sort.Strings(callIDs)
	succeeded := false
	for _, callID := range callIDs {
		s.afterToolAsync(s.turnContext(), controlRequest{
			Op:        opPostToolUse,
			Tool:      tools[callID],
			CallID:    callID,
			HookID:    "unstarted-" + callID,
			Succeeded: &succeeded,
			Error:     "codex tool did not start execution before next model step",
		})
	}
}

func isItemStartedToolFamily(name string) bool {
	name = strings.ToLower(strings.TrimSpace(name))
	family := toolFamily(name)
	return family == "shell" || family == "apply_patch" || family == "web_search" ||
		strings.HasPrefix(name, "mcp__")
}

// hasSameFamilyReservation reports whether a live reservation shares the
// completed item's tool family, which means the item is an id alias rather than
// an independent unreserved call.
func (s *session) hasSameFamilyReservation(toolName string) bool {
	family := toolFamily(toolName)
	if family == "" {
		return false
	}
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	for callID, name := range s.approvedTools {
		if s.hookPosted[callID] || s.hookDeclined[callID] {
			continue
		}
		if toolFamily(name) == family {
			return true
		}
	}
	return false
}

// reservationForItem resolves an app-server item id to the live pre-tool
// reservation that owns it. Exact ids are the common case; itemAlias covers
// harnesses (or future codex versions) that report a different id from the
// hook tool_use_id.
func (s *session) reservationForItem(itemID string) (string, string, bool) {
	if itemID == "" {
		return "", "", false
	}
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return s.reservationForItemLocked(itemID)
}

func (s *session) reservationForItemLocked(itemID string) (string, string, bool) {
	if itemID == "" || s.approvedTools == nil {
		return "", "", false
	}
	if alias, ok := s.itemAlias[itemID]; ok {
		if s.hookPosted[alias] || s.hookDeclined[alias] {
			s.hookPosted[itemID] = true
			return "", "", false
		}
		if name, live := s.approvedTools[alias]; live {
			return alias, name, true
		}
		delete(s.itemAlias, itemID)
	}
	if name, live := s.approvedTools[itemID]; live {
		return itemID, name, true
	}
	return "", "", false
}

// resolveCompletionReservation returns the reservation bound to a completed
// item. It only trusts an exact id or an alias established on item/started:
// binding at completion could steal an unrelated live reservation.
func (s *session) resolveCompletionReservation(itemID, toolName string) (string, string, bool) {
	if id, name, ok := s.reservationForItem(itemID); ok {
		return id, name, true
	}
	return "", "", false
}

// bindItem associates an app-server item id with a live reservation. It is
// idempotent and returns false when no compatible reservation exists.
func (s *session) bindItem(itemID, toolName string) (string, string, bool) {
	if itemID == "" {
		return "", "", false
	}
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.hookPosted[itemID] || s.hookDeclined[itemID] {
		return "", "", false
	}
	if id, name, ok := s.reservationForItemLocked(itemID); ok {
		return id, name, true
	}
	matches := s.unboundReservationsLocked(toolName)
	if len(matches) == 0 {
		return "", "", false
	}
	if s.itemAlias == nil {
		s.itemAlias = map[string]string{}
	}
	s.itemAlias[itemID] = matches[0]
	return matches[0], s.approvedTools[matches[0]], true
}

// unboundReservationsLocked returns the live reservations that are neither
// posted nor already bound to another app-server item. When toolName is set,
// same-family reservations take precedence; otherwise only a single overall
// unbound reservation is accepted.
func (s *session) unboundReservationsLocked(toolName string) []string {
	bound := make(map[string]bool, len(s.itemAlias))
	for _, callID := range s.itemAlias {
		bound[callID] = true
	}
	family := toolFamily(toolName)
	matches := make([]string, 0, len(s.approvedTools))
	unbound := make([]string, 0, len(s.approvedTools))
	for callID := range s.approvedTools {
		if s.hookPosted[callID] || s.hookDeclined[callID] || bound[callID] {
			continue
		}
		unbound = append(unbound, callID)
		if family != "" && toolFamily(s.approvedTools[callID]) == family {
			matches = append(matches, callID)
		}
	}
	if family != "" {
		if len(matches) == 0 {
			return nil
		}
		// Bind started items in sorted order so two genuinely concurrent
		// same-family calls each get a distinct reservation instead of both
		// leaking when the harness reports ids that differ from the hooks.
		sort.Strings(matches)
		return matches
	}
	if len(unbound) == 1 {
		return unbound
	}
	return nil
}

// toolFamily normalizes the names different codex versions use for one logical
// tool so an item completion can be matched to a reservation by tool as well as
// by call id.
func toolFamily(name string) string {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "bash", "shell", "exec_command", "unified_exec", "local_shell", "local_shell_call", "locallshellcall":
		return "shell"
	case "apply_patch", "applypatch", "filechange", "file_change", "patch":
		return "apply_patch"
	case "web_search", "websearch":
		return "web_search"
	case "commandexecution", "command_execution":
		return "shell"
	default:
		return strings.ToLower(strings.TrimSpace(name))
	}
}

// isToolItemType reports whether an app-server item type can represent a tool
// invocation. Assistant/reasoning/user items are excluded so they never consume
// an unrelated reservation.
func isToolItemType(itemType string) bool {
	switch itemType {
	case "", "agentMessage", "reasoning", "userMessage", "hookPrompt", "contextCompaction",
		"enteredReviewMode", "exitedReviewMode", "subAgentActivity":
		return false
	default:
		return true
	}
}

func (s *session) warnIfHookMissing(toolName, callID string) {
	if callID == "" || isHostTool(toolName) || s.findHostTool(toolName) != nil {
		return
	}
	s.stateMu.Lock()
	if s.hookSeen[callID] || s.hookMissingWarned[callID] {
		s.stateMu.Unlock()
		return
	}
	s.hookMissingWarned[callID] = true
	s.stateMu.Unlock()
	_ = s.emitEvent(func(e *harnessv1.SessionEvent) {
		e.Kind = harnessv1.SessionEventKind_SESSION_EVENT_KIND_SESSION_WARNING
		e.Text = fmt.Sprintf("codex tool %q (%s) was observed without a PreToolUse hook; sofa gates may have been bypassed", toolName, callID)
	})
}

func unsuccessfulToolStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "failed", "declined", "cancelled", "canceled":
		return true
	default:
		return false
	}
}

func (s *session) currentRouter() *turnRouter {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return s.router
}

// cleanup releases bridge resources for a failed OpenSession.
func (s *session) cleanup() {
	if s.client != nil {
		_ = s.client.Close()
		s.client = nil
	}
	if s.broker != nil {
		_ = s.broker.Close()
		s.broker = nil
	}
}

// shutdown releases all session resources.
func (s *session) shutdown() {
	s.cleanup()
	if s.dir != "" {
		_ = os.RemoveAll(s.dir)
	}
}

// ---- helpers -------------------------------------------------------------

// turnRouter correlates host replies with plugin requests within one turn.
type turnRouter struct {
	mu     sync.Mutex
	hooks  map[string]chan *harnessv1.PreToolUseDecision
	tools  map[string]chan *harnessv1.InvokeHostToolResponse
	acks   map[string]chan string
	closed chan struct{}
	once   sync.Once
}

func newTurnRouter() *turnRouter {
	return &turnRouter{
		hooks:  make(map[string]chan *harnessv1.PreToolUseDecision),
		tools:  make(map[string]chan *harnessv1.InvokeHostToolResponse),
		acks:   make(map[string]chan string),
		closed: make(chan struct{}),
	}
}

func (r *turnRouter) closedCh() <-chan struct{} { return r.closed }

func (r *turnRouter) close() {
	if r == nil {
		return
	}
	r.once.Do(func() { close(r.closed) })
}

func (r *turnRouter) registerHook(id string) chan *harnessv1.PreToolUseDecision {
	ch := make(chan *harnessv1.PreToolUseDecision, 1)
	r.mu.Lock()
	r.hooks[id] = ch
	r.mu.Unlock()
	return ch
}

func (r *turnRouter) dropHook(id string) {
	r.mu.Lock()
	delete(r.hooks, id)
	r.mu.Unlock()
}

func (r *turnRouter) registerTool(id string) chan *harnessv1.InvokeHostToolResponse {
	ch := make(chan *harnessv1.InvokeHostToolResponse, 1)
	r.mu.Lock()
	r.tools[id] = ch
	r.mu.Unlock()
	return ch
}

func (r *turnRouter) dropTool(id string) {
	r.mu.Lock()
	delete(r.tools, id)
	r.mu.Unlock()
}

func (r *turnRouter) registerAck(id string) chan string {
	ch := make(chan string, 1)
	r.mu.Lock()
	r.acks[id] = ch
	r.mu.Unlock()
	return ch
}

func (r *turnRouter) dropAck(id string) {
	r.mu.Lock()
	delete(r.acks, id)
	r.mu.Unlock()
}

// deliver routes one inbound host frame to the waiting caller.
func (r *turnRouter) deliver(frame *harnessv1.HostTurnFrame) {
	if frame == nil {
		return
	}
	switch payload := frame.GetPayload().(type) {
	case *harnessv1.HostTurnFrame_PreToolUseDecision:
		decision := payload.PreToolUseDecision
		r.mu.Lock()
		ch := r.hooks[decision.GetHookCallId()]
		r.mu.Unlock()
		if ch != nil {
			select {
			case ch <- decision:
			default:
			}
		}
	case *harnessv1.HostTurnFrame_InvokeHostToolResponse:
		resp := payload.InvokeHostToolResponse
		r.mu.Lock()
		ch := r.tools[resp.GetToolCallId()]
		r.mu.Unlock()
		if ch != nil {
			select {
			case ch <- resp:
			default:
			}
		}
	case *harnessv1.HostTurnFrame_PostToolUseAck:
		ack := payload.PostToolUseAck
		if ack == nil {
			return
		}
		r.mu.Lock()
		ch := r.acks[ack.GetHookCallId()]
		r.mu.Unlock()
		if ch != nil {
			select {
			case ch <- ack.GetAdditionalContext():
			default:
			}
		}
	}
}

// itemToolName maps a thread item to the tool name it represents, or "".
func itemToolName(item appserver.ThreadItem) string {
	switch item.Type {
	case "commandExecution":
		return "shell"
	case "fileChange":
		return "apply_patch"
	case "mcpToolCall":
		if item.Tool == "" {
			return ""
		}
		server := strings.TrimSpace(item.Server)
		if server == "" {
			server = "sofa"
		}
		return "mcp__" + server + "__" + item.Tool
	case "webSearch":
		return "web_search"
	default:
		return ""
	}
}

// filterHostTools applies the host's available/excluded tool filters.
func filterHostTools(specs []*harnessv1.HostToolSpec, available, excluded *harnessv1.ToolFilter) []*harnessv1.HostToolSpec {
	if len(specs) == 0 {
		return nil
	}
	allow := map[string]struct{}{}
	if available.GetConfigured() {
		for _, name := range available.GetNames() {
			allow[name] = struct{}{}
		}
	}
	deny := map[string]struct{}{}
	if excluded.GetConfigured() {
		for _, name := range excluded.GetNames() {
			deny[name] = struct{}{}
		}
	}
	out := make([]*harnessv1.HostToolSpec, 0, len(specs))
	for _, spec := range specs {
		name := spec.GetName()
		if name == "" {
			continue
		}
		if len(allow) > 0 {
			if _, ok := allow[name]; !ok {
				continue
			}
		}
		if _, blocked := deny[name]; blocked {
			continue
		}
		out = append(out, spec)
	}
	return out
}

// sessionStoreRoot resolves where per-session state lives.
func sessionStoreRoot(configured string) string {
	root := strings.TrimSpace(configured)
	if root == "" {
		root = os.TempDir()
	}
	return filepath.Join(root, "harness-codex")
}

// locateSession returns the state directory and codex home for a session.
func locateSession(storeRoot, resumeID string, auth authResolution) (string, string, *harnessv1.ErrorDetail) {
	sessionsDir := filepath.Join(storeRoot, "sessions")
	if err := os.MkdirAll(sessionsDir, 0o700); err != nil {
		return "", "", errorDetail(harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL, 500,
			"create session store %q: %v", sessionsDir, err)
	}
	if resumeID != "" {
		if dir, ok := findThreadDir(sessionsDir, resumeID); ok {
			home := auth.CodexHome
			if home == "" {
				home = filepath.Join(dir, "codex-home")
			}
			return dir, home, nil
		}
		return "", "", errorDetail(harnessv1.ErrorCategory_ERROR_CATEGORY_SESSION_NOT_FOUND, 404,
			"no local state for codex thread %q", resumeID)
	}
	dir := filepath.Join(sessionsDir, newSessionToken())
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", "", errorDetail(harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL, 500,
			"create session dir %q: %v", dir, err)
	}
	home := auth.CodexHome
	if home == "" {
		home = filepath.Join(dir, "codex-home")
	}
	return dir, home, nil
}

// locateForkSession returns a fresh state directory for a native fork of
// forkFromID, plus the CODEX_HOME the fork must read the source thread from.
//
// The fork never reuses the source session directory: its own thread record,
// bridge socket and config stay isolated, and CloseSession therefore cannot
// delete the source. The source CODEX_HOME is reused read-only (see
// overrideArgs), never rewritten.
func locateForkSession(storeRoot, forkFromID string, auth authResolution) (string, string, *harnessv1.ErrorDetail) {
	sessionsDir := filepath.Join(storeRoot, "sessions")
	if err := os.MkdirAll(sessionsDir, 0o700); err != nil {
		return "", "", errorDetail(harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL, 500,
			"create session store %q: %v", sessionsDir, err)
	}
	sourceHome := auth.CodexHome
	if sourceHome == "" {
		dir, ok := findThreadDir(sessionsDir, forkFromID)
		if !ok {
			return "", "", errorDetail(harnessv1.ErrorCategory_ERROR_CATEGORY_SESSION_NOT_FOUND, 404,
				"no local state for codex thread %q", forkFromID)
		}
		sourceHome = filepath.Join(dir, "codex-home")
	}
	dir := filepath.Join(sessionsDir, newSessionToken())
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", "", errorDetail(harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL, 500,
			"create session dir %q: %v", dir, err)
	}
	return dir, sourceHome, nil
}

// threadRecord is the durable thread-to-directory mapping.
type threadRecord struct {
	ThreadID string `json:"thread_id"`
}

func writeThreadRecord(dir, threadID string) error {
	payload, err := json.Marshal(threadRecord{ThreadID: threadID})
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "thread.json"), payload, 0o600)
}

// findThreadDir locates the session directory that owns threadID.
func findThreadDir(sessionsDir, threadID string) (string, bool) {
	entries, err := os.ReadDir(sessionsDir)
	if err != nil {
		return "", false
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			names = append(names, entry.Name())
		}
	}
	sort.Strings(names)
	for _, name := range names {
		dir := filepath.Join(sessionsDir, name)
		payload, readErr := os.ReadFile(filepath.Join(dir, "thread.json"))
		if readErr != nil {
			continue
		}
		var record threadRecord
		if json.Unmarshal(payload, &record) == nil && record.ThreadID == threadID {
			return dir, true
		}
	}
	return "", false
}

// newSessionToken returns a random 16-byte hex token.
func newSessionToken() string {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("sess-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}

// newCallID mints a correlation id for a hook or tool call.
func newCallID(prefix string) string {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano())
	}
	return prefix + "-" + hex.EncodeToString(buf)
}

// lookPathDefault wraps exec.LookPath without importing os/exec elsewhere.
func lookPathDefault(name string) (string, error) {
	return execLookPath(name)
}
