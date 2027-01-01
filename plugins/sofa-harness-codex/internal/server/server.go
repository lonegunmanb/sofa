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

	nibsdk "github.com/lonegunmanb/sofa/nib/sdk/go"
	harnessv2 "github.com/lonegunmanb/sofa/nib/sdk/go/harnessv2"
	"github.com/lonegunmanb/sofa-harness-codex/internal/appserver"
)

const (
	harnessName    = "sofa-harness-codex"
	defaultVersion = "0.1.0"
	protocolVer    = 2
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
	// defaultAppServerLivenessTimeout bounds control RPCs (turn/interrupt,
	// thread/resume, turn/start) to codex app-server so a wedged child is killed
	// and surfaced as codes.Unavailable instead of hanging indefinitely.
	defaultAppServerLivenessTimeout = 10 * time.Second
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

// WithLivenessTimeout overrides the bounded liveness timeout for codex app-server
// control RPCs (turn/interrupt, initialize/thread/resume, turn/start).
func WithLivenessTimeout(d time.Duration) Option {
	return func(s *Server) {
		if d > 0 {
			s.livenessTimeout = d
		}
	}
}

// Server implements the 7-RPC AgentHarness service on top of codex app-server.
type Server struct {
	harnessv2.UnimplementedAgentHarnessServer

	version         string
	execPath        func() (string, error)
	lookPath        func(string) (string, error)
	isContainer     containerDetector
	clock           func() time.Time
	resolveCodex    codexResolver
	livenessTimeout time.Duration

	mu       sync.Mutex
	sessions map[string]*session
}

// New constructs a Server.
func New(opts ...Option) *Server {
	s := &Server{
		version:         defaultVersion,
		execPath:        os.Executable,
		lookPath:        lookPathDefault,
		isContainer:     detectContainer,
		clock:           time.Now,
		resolveCodex:    resolveCodexBinary,
		livenessTimeout: defaultAppServerLivenessTimeout,
		sessions:        make(map[string]*session),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

// GetCapabilities implements the capability handshake.
func (s *Server) GetCapabilities(context.Context, *harnessv2.GetCapabilitiesRequest) (*harnessv2.GetCapabilitiesResponse, error) {
	resp, err := nibsdk.CapabilitiesBuilder{
		HarnessName:            harnessName,
		HarnessVersion:         s.version,
		SupportedProviderTypes: []string{"openai", "azure"},
		SupportsSessionResume:  true,
		SupportsSessionFork:    true,
		SupportsMcpServers:     true,
		SupportsMcpResources:   false,
		SupportsSkills:         true,
		DenyFeedbackMode:       harnessv2.DenyFeedbackMode_DENY_FEEDBACK_MODE_INLINE,
		// Codex 0.174.0's PostToolUse additionalContext corrupts Responses API
		// function_call_output pairing on strict providers (e.g. DeepSeek
		// "No tool output found for tool call"). Keep PostToolUse silent and
		// let nib/session deliver advisories atomically via PreToolUse (Iron Rule #9).
		SupportsPostToolContext: false,
		BuiltinTools:            codexBuiltinTools(),
	}.Build()
	if err != nil {
		return nil, status.Errorf(codes.Internal, "build capabilities: %v", err)
	}
	return resp, nil
}

// OpenSession creates or resumes a codex thread.
func (s *Server) OpenSession(ctx context.Context, req *harnessv2.OpenSessionRequest) (*harnessv2.OpenSessionResponse, error) {
	st, detail := s.resolveOpenSession(req)
	if detail != nil {
		return &harnessv2.OpenSessionResponse{Error: detail}, nil
	}
	if detail := s.startSessionBroker(ctx, req, st); detail != nil {
		return &harnessv2.OpenSessionResponse{Error: detail}, nil
	}
	if detail := s.startSessionClient(ctx, req, st); detail != nil {
		return &harnessv2.OpenSessionResponse{Error: detail}, nil
	}
	defer st.initCancel()

	threadID, resumed, detail := s.openSessionThread(ctx, req, st)
	if detail != nil {
		return &harnessv2.OpenSessionResponse{Error: detail}, nil
	}

	st.sess.id = threadID
	st.sess.model = st.model
	st.sess.effort = strings.TrimSpace(req.GetReasoningEffort())
	if err := writeThreadRecord(st.sessDir, threadID); err != nil {
		st.sess.cleanup()
		return &harnessv2.OpenSessionResponse{Error: errorDetail(
			harnessv2.ErrorCategory_ERROR_CATEGORY_INTERNAL, 500, "persist thread record: %v", err)}, nil
	}

	s.mu.Lock()
	s.sessions[threadID] = st.sess
	s.mu.Unlock()

	return &harnessv2.OpenSessionResponse{SessionId: threadID, Resumed: resumed}, nil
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

func (s *Server) resolveOpenSession(req *harnessv2.OpenSessionRequest) (*openSessionState, *harnessv2.ErrorDetail) {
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
			harnessv2.ErrorCategory_ERROR_CATEGORY_UNSUPPORTED_CAPABILITY, 500,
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
			harnessv2.ErrorCategory_ERROR_CATEGORY_INTERNAL, 400,
			"resume_session_id and fork_from_session_id are mutually exclusive")
	}
	storeRoot := sessionStoreRoot(req.GetSessionStoreDirectory())
	var sessDir, home string
	var findErr *harnessv2.ErrorDetail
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

func (s *Server) startSessionBroker(ctx context.Context, req *harnessv2.OpenSessionRequest, st *openSessionState) *harnessv2.ErrorDetail {
	st.sess = &session{
		server:                     s,
		hostToolNamespace:          req.GetHostToolNamespace(),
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
		configuredContextWindow:    st.contextWindowTokens,
		configuredAutoCompactLimit: st.autoCompactTokenLimit,
		nativeOpenAIAuth:           st.auth.Mode == authModeHost,
	}
	br, brokerErr := startBroker(ctx, st.sess, filepath.Join(st.sessDir, "run"))
	if brokerErr != nil {
		_ = os.RemoveAll(st.sessDir)
		return errorDetail(harnessv2.ErrorCategory_ERROR_CATEGORY_INTERNAL, 500, "start bridge socket: %v", brokerErr)
	}
	st.sess.broker = br
	return nil
}

func (s *Server) startSessionClient(ctx context.Context, req *harnessv2.OpenSessionRequest, st *openSessionState) *harnessv2.ErrorDetail {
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
		HostToolNamespace:          st.sess.hostToolNamespace,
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
		appArgs = cfg.overrideArgs(rogueMCPNames(filepath.Join(st.home, "config.toml"), cfg.HostToolNamespace))
	} else if err := writeConfig(st.home, cfg); err != nil {
		st.sess.cleanup()
		return errorDetail(harnessv2.ErrorCategory_ERROR_CATEGORY_INTERNAL, 500, "write codex config: %v", err)
	}
	st.sess.hookConfig = cfg.trustedHookConfig(st.home, useOverrideArgs)

	// Non-credential harness_env entries (HTTP_PROXY/HTTPS_PROXY/NO_PROXY, custom
	// flags) must reach the codex child so its tools egress through the operator's
	// proxy. auth.ExtraEnv and CODEX_HOME are merged afterwards so resolveAuth
	// always owns the credential and the codex state directory.
	env := mergeEnv(sanitizeChildEnv(os.Environ()), forwardHarnessEnv(req.GetHarnessEnv()))
	env = mergeEnv(env, st.auth.ExtraEnv)
	env = mergeEnv(env, map[string]string{"CODEX_HOME": st.home, "RUST_LOG": "error", "RUST_BACKTRACE": "0"})
	launch := &clientLaunchSpec{
		command:      st.codexBin,
		args:         appArgs,
		env:          env,
		dir:          st.cwd,
		capabilities: initializeCapabilities(req.GetHarnessOptionsJson()),
		providerName: st.auth.ProviderName,
	}
	st.sess.ensureLifecycle()

	client, startErr := appserver.Start(ctx, appserver.Options{
		Command:        launch.command,
		Args:           launch.args,
		Env:            launch.env,
		Dir:            launch.dir,
		OnNotification: st.sess.onNotification,
		OnRequest:      st.sess.onServerRequest,
	})
	if startErr != nil {
		st.sess.cleanup()
		return classifyCodexError(startErr)
	}
	st.sess.launch = launch
	st.sess.setClient(client)

	initCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	st.initCtx, st.initCancel = initCtx, cancel
	if err := client.Call(initCtx, "initialize", appserver.InitializeParams{
		ClientInfo:   appserver.ClientInfo{Name: harnessName, Title: "sofa", Version: s.version},
		Capabilities: launch.capabilities,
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

func (s *Server) openSessionThread(ctx context.Context, req *harnessv2.OpenSessionRequest, st *openSessionState) (string, bool, *harnessv2.ErrorDetail) {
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
			if detail.Category == harnessv2.ErrorCategory_ERROR_CATEGORY_INTERNAL {
				detail = errorDetail(harnessv2.ErrorCategory_ERROR_CATEGORY_SESSION_NOT_FOUND, 404,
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
			if detail.Category == harnessv2.ErrorCategory_ERROR_CATEGORY_INTERNAL {
				detail = errorDetail(harnessv2.ErrorCategory_ERROR_CATEGORY_SESSION_NOT_FOUND, 404,
					"fork codex thread %q: %s", st.forkID, detail.Message)
			}
			return "", false, detail
		}
		threadID := forked.Thread.ID
		if threadID == "" {
			st.sess.cleanup()
			return "", false, errorDetail(harnessv2.ErrorCategory_ERROR_CATEGORY_INTERNAL, 500, "codex returned an empty fork thread id")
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
		return "", false, errorDetail(harnessv2.ErrorCategory_ERROR_CATEGORY_INTERNAL, 500, "codex returned an empty thread id")
	}
	return threadID, false, nil
}

// RunTurn executes one turn and streams events back to the host.
func (s *Server) RunTurn(stream harnessv2.AgentHarness_RunTurnServer) error {
	forwarder := nibsdk.NewTurnForwarder(stream)
	defer forwarder.Close()
	start, err := waitForTurnStart(stream, forwarder)
	if err != nil {
		return err
	}
	sess := s.session(start.GetSessionId())
	if sess == nil {
		finishTurnWithError(forwarder, start.GetTurnId(), errorDetail(
			harnessv2.ErrorCategory_ERROR_CATEGORY_SESSION_NOT_FOUND, 404, "unknown session %q", start.GetSessionId()))
		return nil
	}
	if sess.scrubber != nil {
		forwarder.SetEventScrubber(sess.scrubber, maxEventFieldBytes)
	}

	if err := sess.acquireTurn(stream.Context()); err != nil {
		finishTurnWithError(forwarder, start.GetTurnId(), contextErrorDetail(err))
		return nil
	}
	defer sess.releaseTurn()
	if err := stream.Context().Err(); err != nil {
		finishTurnWithError(forwarder, start.GetTurnId(), contextErrorDetail(err))
		return nil
	}
	if detail := sess.admissionError(); detail != nil {
		finishTurnWithError(forwarder, start.GetTurnId(), detail)
		return nil
	}

	turnCtx, cancelTurn := sess.operationContext(stream.Context())
	defer cancelTurn()
	pipe := nibsdk.NewPipeChannel[*harnessv2.PluginTurnFrame]()
	if err := forwarder.RegisterFramePipe(pipe); err != nil {
		return status.Errorf(codes.Internal, "register turn frame pipe: %v", err)
	}
	defer func() { _ = pipe.Close() }()
	forwarder.AddPreFlushHook(sess.flushPreFlush)
	turnGen := sess.beginTurn(stream, forwarder, pipe, start.GetTurnId())
	defer sess.endTurnFor(turnGen)

	go readHostFrames(stream, forwarder, turnCtx, cancelTurn)

	result, rpcErr := sess.runTurn(turnCtx, start)
	if rpcErr != nil || sess.forcedClose.Load() {
		return rpcErr
	}
	sess.drainEvents(turnCtx)
	if sess.forcedClose.Load() {
		return nil
	}
	if err := forwarder.FinishTurn(result); err != nil {
		if sess.forcedClose.Load() {
			return nil
		}
		return err
	}
	return nil
}

func finishTurnWithError(forwarder *nibsdk.TurnForwarder, turnID string, detail *harnessv2.ErrorDetail) {
	if forwarder == nil || detail == nil {
		return
	}
	_ = forwarder.FinishTurn(&harnessv2.TurnResult{TurnId: turnID, Error: detail})
}

func readHostFrames(stream harnessv2.AgentHarness_RunTurnServer, forwarder *nibsdk.TurnForwarder, turnCtx context.Context, cancel context.CancelFunc) {
	for {
		frame, recvErr := stream.Recv()
		if recvErr != nil {
			cancel()
			return
		}
		if err := forwarder.HandleHostFrame(turnCtx, frame); err != nil && !errors.Is(err, nibsdk.ErrUnsupportedHostFrame) {
			cancel()
			return
		}
	}
}

func waitForTurnStart(stream harnessv2.AgentHarness_RunTurnServer, forwarder *nibsdk.TurnForwarder) (*harnessv2.StartTurnRequest, error) {
	for {
		frame, recvErr := stream.Recv()
		if recvErr != nil {
			return nil, recvErr
		}
		if flushReq := frame.GetFlushRequest(); flushReq != nil {
			if err := forwarder.HandleFlushRequest(stream.Context(), flushReq); err != nil {
				return nil, err
			}
			continue
		}
		start := frame.GetStartTurn()
		if start == nil {
			return nil, status.Error(codes.InvalidArgument, "RunTurn frames before StartTurnRequest may only be FlushRequest")
		}
		return start, nil
	}
}

// AbortTurn interrupts the in-flight codex turn.
func (s *Server) AbortTurn(ctx context.Context, req *harnessv2.AbortTurnRequest) (*harnessv2.AbortTurnResponse, error) {
	sess := s.session(req.GetSessionId())
	if sess == nil {
		return &harnessv2.AbortTurnResponse{Error: errorDetail(
			harnessv2.ErrorCategory_ERROR_CATEGORY_SESSION_NOT_FOUND, 404, "unknown session %q", req.GetSessionId())}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := sess.abortTurn(ctx, req.GetTurnId()); err != nil {
		if errors.Is(err, errAppServerUnresponsive) {
			return nil, status.Errorf(codes.Unavailable, "%v", err)
		}
		return &harnessv2.AbortTurnResponse{Error: contextErrorDetail(err)}, nil
	}
	return &harnessv2.AbortTurnResponse{}, nil
}

// ResumeSession waits for any interrupted turn to settle and restarts the
// codex app-server subprocess when the live client is dead or wedged.
func (s *Server) ResumeSession(ctx context.Context, req *harnessv2.ResumeSessionRequest) (*harnessv2.ResumeSessionResponse, error) {
	sess := s.session(req.GetSessionId())
	if sess == nil {
		return &harnessv2.ResumeSessionResponse{Error: errorDetail(
			harnessv2.ErrorCategory_ERROR_CATEGORY_SESSION_NOT_FOUND, 404, "unknown session %q", req.GetSessionId())}, nil
	}
	if err := sess.ensureLiveClient(ctx); err != nil {
		if sess.closed.Load() {
			return &harnessv2.ResumeSessionResponse{Error: errorDetail(
				harnessv2.ErrorCategory_ERROR_CATEGORY_SESSION_NOT_FOUND, 404, "session %q is closed", req.GetSessionId())}, nil
		}
		if errors.Is(err, errAppServerUnresponsive) {
			return nil, status.Errorf(codes.Unavailable, "%v", err)
		}
		return &harnessv2.ResumeSessionResponse{Error: contextErrorDetail(err)}, nil
	}
	return &harnessv2.ResumeSessionResponse{}, nil
}

// ReadMCPResource is unsupported by codex; the host must handle resources.
func (s *Server) ReadMCPResource(_ context.Context, req *harnessv2.ReadMCPResourceRequest) (*harnessv2.ReadMCPResourceResponse, error) {
	return &harnessv2.ReadMCPResourceResponse{Error: errorDetail(
		harnessv2.ErrorCategory_ERROR_CATEGORY_UNSUPPORTED_CAPABILITY, 501,
		"codex app-server does not expose MCP resources for %q", req.GetUri())}, nil
}

// CloseSession terminates the codex process and removes scratch state.
func (s *Server) CloseSession(ctx context.Context, req *harnessv2.CloseSessionRequest) (*harnessv2.CloseSessionResponse, error) {
	s.mu.Lock()
	sess := s.sessions[req.GetSessionId()]
	delete(s.sessions, req.GetSessionId())
	s.mu.Unlock()
	if sess == nil {
		return &harnessv2.CloseSessionResponse{}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	sess.markClosed()
	if err := sess.acquireTurn(ctx); err != nil {
		sess.detachTurn()
		sess.shutdown()
	} else {
		sess.shutdown()
		sess.releaseTurn()
	}
	return &harnessv2.CloseSessionResponse{}, nil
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
	FlushStdoutFence(ctx context.Context) error
	Call(ctx context.Context, method string, params, out any) error
	CallLocked(ctx context.Context, method string, params, out any, lock sync.Locker, allowed func() bool) error
	Close() error
	Stderr() string
	Alive() bool
}

// clientLaunchSpec captures everything needed to restart the app-server child
// with the same configuration as the original OpenSession.
type clientLaunchSpec struct {
	command      string
	args         []string
	env          []string
	dir          string
	capabilities *appserver.InitializeCapabilities
	providerName string
}

// session is one live codex thread plus its bridge plumbing.
type session struct {
	server            *Server
	hostToolNamespace string
	id                string
	dir               string
	home              string
	execPath          string
	codexBin          string
	cwd               string
	model             string
	effort            string
	sandbox           string
	readOnly          bool

	launch      *clientLaunchSpec
	wedged      atomic.Bool
	closed      atomic.Bool
	forcedClose atomic.Bool

	lifecycleMu     sync.Mutex
	lifecycleCtx    context.Context
	lifecycleCancel context.CancelFunc

	turnGateOnce sync.Once
	turnGate     chan struct{}
	turnGen      atomic.Uint64
	shutdownOnce sync.Once

	configuredContextWindow    int64
	configuredAutoCompactLimit int64
	nativeOpenAIAuth           bool
	compacting                 bool
	compactionFence            sync.Mutex

	client      appServerClient
	broker      *broker
	cleanupOnce sync.Once

	hostTools []*harnessv2.HostToolSpec

	// pendingSystemPrompt is prepended to the first turn input of a native fork.
	pendingSystemPrompt string

	sendMu    sync.Mutex
	stream    harnessv2.AgentHarness_RunTurnServer
	forwarder *nibsdk.TurnForwarder
	pipe      *nibsdk.PipeChannel[*harnessv2.PluginTurnFrame]
	turnID    string
	// codexTurnID is the app-server turn id returned by turn/start, distinct
	// from the host turn id in turnID. It fences stale turn/completed events.
	codexTurnID  string
	turnCtx      context.Context
	abortPending bool
	seq          int64

	notes        chan sequencedNote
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
	stateMu            sync.Mutex
}

type sequencedNote struct {
	note appserver.Notification
}

var (
	errSessionClosed         = errors.New("session is closed")
	errAppServerUnresponsive = errors.New("codex app-server unresponsive")
)

func (s *session) livenessTimeout() time.Duration {
	if s != nil && s.server != nil && s.server.livenessTimeout > 0 {
		return s.server.livenessTimeout
	}
	return defaultAppServerLivenessTimeout
}

// killClientIfCurrent terminates a wedged app-server subprocess only if it is
// still the session's active client, so late timeouts never kill a successor.
func (s *session) killClientIfCurrent(client appServerClient) {
	if client == nil {
		return
	}
	s.mu().Lock()
	if s.client != client {
		s.mu().Unlock()
		return
	}
	s.wedged.Store(true)
	s.client = nil
	s.mu().Unlock()
	forceCloseClient(client)
}

func (s *session) gateCh() chan struct{} {
	s.turnGateOnce.Do(func() {
		s.turnGate = make(chan struct{}, 1)
		s.turnGate <- struct{}{}
	})
	return s.turnGate
}

func (s *session) acquireTurn(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	gate := s.gateCh()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-gate:
	}
	if err := ctx.Err(); err != nil {
		gate <- struct{}{}
		return err
	}
	return nil
}

func (s *session) releaseTurn() { s.gateCh() <- struct{}{} }

func (s *session) ensureLifecycle() context.Context {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	if s.lifecycleCtx == nil {
		s.lifecycleCtx, s.lifecycleCancel = context.WithCancel(context.Background())
	}
	return s.lifecycleCtx
}

func (s *session) markClosed() {
	s.lifecycleMu.Lock()
	s.closed.Store(true)
	if s.lifecycleCtx == nil {
		s.lifecycleCtx, s.lifecycleCancel = context.WithCancel(context.Background())
	}
	cancel := s.lifecycleCancel
	s.lifecycleMu.Unlock()
	cancel()
}

func (s *session) operationContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	lifecycle := s.ensureLifecycle()
	opCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(lifecycle, cancel)
	if lifecycle.Err() != nil {
		cancel()
	}
	return opCtx, func() {
		stop()
		cancel()
	}
}

func (s *session) publishClient(client appServerClient) bool {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	if s.closed.Load() {
		return false
	}
	s.stateMu.Lock()
	s.client = client
	s.stateMu.Unlock()
	return true
}

// beginTurn installs the streaming state for one turn and returns its
// generation token so stale cleanup cannot clobber a newer turn.
func (s *session) beginTurn(stream harnessv2.AgentHarness_RunTurnServer, forwarder *nibsdk.TurnForwarder, pipe *nibsdk.PipeChannel[*harnessv2.PluginTurnFrame], turnID string) uint64 {
	gen := s.turnGen.Add(1)
	s.sendMu.Lock()
	if !s.forcedClose.Load() {
		s.stream = stream
		s.forwarder = forwarder
		s.pipe = pipe
	}
	s.sendMu.Unlock()
	s.eventsMu.Lock()
	s.finalText.Reset()
	s.msgID = ""
	s.eventsMu.Unlock()

	turnCtx := context.Background()
	if stream != nil && stream.Context() != nil {
		turnCtx = stream.Context()
	}
	s.mu().Lock()
	s.turnCtx = turnCtx
	s.notes = make(chan sequencedNote, eventBuffer)
	// Leave headroom for stale turn/completed notifications that arrive before
	// turn/start returns the active app-server turn id.
	s.turnDone = make(chan appserver.TurnCompleted, 8)
	s.turnErrs = make(chan appserver.ErrorNotification, 8)
	s.turnID = turnID
	s.codexTurnID = ""
	s.abortPending = false
	s.toolOutputStreamed = map[string]bool{}
	s.mu().Unlock()
	s.setCompacting(false)
	return gen
}

// endTurnFor clears the streaming state only if gen is still the active turn.
func (s *session) endTurnFor(gen uint64) {
	s.sendMu.Lock()
	if s.turnGen.Load() != gen {
		s.sendMu.Unlock()
		return
	}
	s.stream = nil
	s.forwarder = nil
	pipe := s.pipe
	s.pipe = nil
	s.sendMu.Unlock()
	if pipe != nil {
		_ = pipe.Close()
	}
	s.mu().Lock()
	if s.turnGen.Load() != gen {
		s.mu().Unlock()
		return
	}
	s.turnID = ""
	s.codexTurnID = ""
	s.turnCtx = nil
	s.abortPending = false
	s.notes = nil
	s.turnDone = nil
	s.turnErrs = nil
	s.noteSync = nil
	s.noteLoopDone = nil
	s.mu().Unlock()
	s.setCompacting(false)
}

func (s *session) mu() *sync.Mutex { return &s.stateMu }

func (s *session) currentClient() appServerClient {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return s.client
}

func (s *session) setClient(client appServerClient) {
	s.stateMu.Lock()
	s.client = client
	s.stateMu.Unlock()
}

// forceCloseClient promptly terminates a child process and waits for it to be
// reaped instead of waiting on protocol shutdown or turn barriers.
func forceCloseClient(client appServerClient) {
	if client == nil {
		return
	}
	if killer, ok := client.(interface{ Kill() error }); ok {
		_ = killer.Kill()
		return
	}
	_ = client.Close()
}

func (s *session) admissionError() *harnessv2.ErrorDetail {
	if s.closed.Load() {
		return errorDetail(harnessv2.ErrorCategory_ERROR_CATEGORY_INTERNAL, 503, "session is closed")
	}
	if s.wedged.Load() {
		return errorDetail(harnessv2.ErrorCategory_ERROR_CATEGORY_TRANSIENT, 503,
			"codex app-server is wedged; call ResumeSession")
	}
	client := s.currentClient()
	if client == nil || !client.Alive() {
		return errorDetail(harnessv2.ErrorCategory_ERROR_CATEGORY_TRANSIENT, 503,
			"codex app-server is not available; call ResumeSession")
	}
	return nil
}

// ensureLiveClient serializes against any settling turn, then restarts the
// app-server subprocess and re-attaches the thread if the client died or a
// cancelled turn left it wedged.
func (s *session) ensureLiveClient(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if s.closed.Load() {
		return errSessionClosed
	}
	if err := s.acquireTurn(ctx); err != nil {
		return err
	}
	defer s.releaseTurn()
	if s.closed.Load() {
		return errSessionClosed
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	client := s.currentClient()
	if client != nil && client.Alive() && !s.wedged.Load() {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.restartClient(ctx)
}

// restartClient replaces the app-server subprocess and re-attaches the same
// codex thread. Callers must hold the turn gate.
func (s *session) restartClient(ctx context.Context) error {
	launch := s.launch
	if launch == nil {
		return errors.New("session has no launch configuration")
	}
	if s.closed.Load() {
		return errSessionClosed
	}
	if old := s.currentClient(); old != nil {
		forceCloseClient(old)
		s.setClient(nil)
	}
	opCtx, cancel := s.operationContext(ctx)
	defer cancel()
	if err := s.opErr(opCtx); err != nil {
		return err
	}
	client, err := appserver.Start(opCtx, appserver.Options{
		Command:        launch.command,
		Args:           launch.args,
		Env:            launch.env,
		Dir:            launch.dir,
		OnNotification: s.onNotification,
		OnRequest:      s.onServerRequest,
	})
	if err != nil {
		return err
	}
	published := false
	defer func() {
		if !published {
			forceCloseClient(client)
		}
	}()
	if err := s.attachReplacement(opCtx, client, launch); err != nil {
		return err
	}
	if err := s.opErr(opCtx); err != nil {
		return err
	}
	if !s.publishClient(client) {
		return errSessionClosed
	}
	published = true
	s.wedged.Store(false)
	return nil
}

func (s *session) opErr(ctx context.Context) error {
	if s.closed.Load() {
		return errSessionClosed
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return nil
}

func (s *session) attachReplacement(ctx context.Context, client appServerClient, launch *clientLaunchSpec) error {
	callCtx, cancel := context.WithTimeout(ctx, s.livenessTimeout())
	defer cancel()
	if err := client.Call(callCtx, "initialize", appserver.InitializeParams{
		ClientInfo:   appserver.ClientInfo{Name: harnessName, Title: "sofa", Version: s.server.version},
		Capabilities: launch.capabilities,
	}, nil); err != nil {
		if errors.Is(err, context.DeadlineExceeded) && !s.closed.Load() {
			return fmt.Errorf("%w: initialize timed out: %w", errAppServerUnresponsive, err)
		}
		return err
	}
	if err := s.opErr(ctx); err != nil {
		return err
	}
	var resumed appserver.ThreadStartResult
	if err := client.Call(callCtx, "thread/resume", appserver.ThreadResumeParams{
		ThreadID:       s.id,
		Model:          s.model,
		ModelProvider:  launch.providerName,
		Cwd:            s.cwd,
		ApprovalPolicy: "never",
		Sandbox:        s.sandbox,
		Config:         s.hookConfig,
	}, &resumed); err != nil {
		if errors.Is(err, context.DeadlineExceeded) && !s.closed.Load() {
			return fmt.Errorf("%w: thread/resume timed out: %w", errAppServerUnresponsive, err)
		}
		return err
	}
	return s.opErr(ctx)
}

func contextErrorDetail(err error) *harnessv2.ErrorDetail {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return errorDetail(harnessv2.ErrorCategory_ERROR_CATEGORY_TRANSIENT, 504, "request deadline exceeded")
	}
	if errors.Is(err, context.Canceled) {
		return errorDetail(harnessv2.ErrorCategory_ERROR_CATEGORY_TRANSIENT, 499, "turn cancelled")
	}
	if errors.Is(err, errSessionClosed) {
		return errorDetail(harnessv2.ErrorCategory_ERROR_CATEGORY_SESSION_NOT_FOUND, 404, "session is closed")
	}
	return classifyCodexError(err)
}

func (s *session) turnContext() context.Context {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.turnCtx != nil {
		return s.turnCtx
	}
	return context.Background()
}

// emitEvent queues one SessionEvent on the active frame pipe so the
// TurnForwarder pump preserves causal ordering with hook and host-tool frames.
func (s *session) emitEvent(mutate func(*harnessv2.SessionEvent)) error {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	if s.pipe == nil || s.forcedClose.Load() {
		return nil
	}
	s.seq++
	event := &harnessv2.SessionEvent{
		EventId:           fmt.Sprintf("codex-%s-%d", s.id, s.seq),
		TimestampUnixNano: s.server.clock().UnixNano(),
	}
	mutate(event)
	err := s.pipe.Push(&harnessv2.PluginTurnFrame{Payload: &harnessv2.PluginTurnFrame_Event{Event: event}})
	if errors.Is(err, nibsdk.ErrPipeClosed) {
		return nil
	}
	return err
}

func (s *session) currentForwarder() *nibsdk.TurnForwarder {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	if s.forwarder == nil || s.forcedClose.Load() {
		return nil
	}
	return s.forwarder
}

func (s *session) currentPipe() *nibsdk.PipeChannel[*harnessv2.PluginTurnFrame] {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	if s.pipe == nil || s.forcedClose.Load() {
		return nil
	}
	return s.pipe
}

func (s *session) drainEvents(ctx context.Context) {
	pipe := s.currentPipe()
	if pipe == nil {
		return
	}
	select {
	case <-pipe.InjectBarrier():
	case <-ctx.Done():
	}
}

// onNotification routes codex notifications into per-turn queues. Channel
// publication is guarded by stateMu so beginTurn/endTurn cannot race the
// app-server reader.
func (s *session) onNotification(method string, params json.RawMessage) {
	switch method {
	case "turn/completed":
		var payload appserver.TurnCompleted
		if err := json.Unmarshal(params, &payload); err != nil {
			return
		}
		s.mu().Lock()
		activeTurnID := s.codexTurnID
		turnDone := s.turnDone
		s.mu().Unlock()
		if turnDone == nil || !turnCompletionMatches(activeTurnID, payload.Turn.ID) {
			return
		}
		select {
		case turnDone <- payload:
		default:
		}
	case "error":
		var payload appserver.ErrorNotification
		if err := json.Unmarshal(params, &payload); err != nil {
			return
		}
		s.mu().Lock()
		activeTurnID := s.codexTurnID
		turnErrs := s.turnErrs
		s.mu().Unlock()
		if turnErrs == nil || !turnCompletionMatches(activeTurnID, payload.TurnID) {
			return
		}
		select {
		case turnErrs <- payload:
		default:
		}
	default:
		s.mu().Lock()
		notes := s.notes
		activeTurnID := s.codexTurnID
		s.mu().Unlock()
		if notes == nil {
			return
		}
		if turnID := notificationTurnID(params); activeTurnID != "" && turnID != "" && turnID != activeTurnID {
			return
		}
		select {
		case notes <- sequencedNote{note: appserver.Notification{Method: method, Params: params}}:
		default:
		}
	}
}

func notificationTurnID(params json.RawMessage) string {
	var meta struct {
		TurnID string `json:"turnId"`
	}
	if err := json.Unmarshal(params, &meta); err != nil {
		return ""
	}
	return strings.TrimSpace(meta.TurnID)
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
func (s *session) namespace() nibsdk.HostToolNamespace {
	return nibsdk.ResolveHostToolNamespace(s.hostToolNamespace)
}

func (s *session) isHostTool(toolName string) bool {
	return s.namespace().IsHostTool(toolName)
}

// flushPreFlush runs before the TurnForwarder drains the frame pipe: it
// fences app-server stdout and drains queued codex notifications into the pipe
// so every prior event precedes the FlushAck on the wire.
func (s *session) flushPreFlush(ctx context.Context) error {
	if client := s.currentClient(); client != nil {
		if err := client.FlushStdoutFence(ctx); err != nil {
			return fmt.Errorf("flush codex stdout fence: %w", err)
		}
	}
	s.syncNotifications(ctx)
	return nil
}

func (s *session) runTurn(ctx context.Context, start *harnessv2.StartTurnRequest) (*harnessv2.TurnResult, error) {
	result := &harnessv2.TurnResult{TurnId: start.GetTurnId()}
	client := s.currentClient()
	if client == nil {
		result.Error = errorDetail(harnessv2.ErrorCategory_ERROR_CATEGORY_INTERNAL, 500, "session is not connected")
		return result, nil
	}
	s.mu().Lock()
	notes, turnDone, turnErrs := s.notes, s.turnDone, s.turnErrs
	s.mu().Unlock()
	if notes == nil {
		result.Error = errorDetail(harnessv2.ErrorCategory_ERROR_CATEGORY_INTERNAL, 500, "turn was not initialized")
		return result, nil
	}
	prompt, err := s.consumeTurnPrompt(ctx, start.GetPrompt())
	if err != nil {
		result.Error = contextErrorDetail(err)
		return result, nil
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
	startCtx, cancelStart := context.WithTimeout(ctx, s.livenessTimeout())
	startErr := client.Call(startCtx, "turn/start", params, &started)
	cancelStart()
	if startErr != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			// turn/start may already have reached the child; without a known
			// Codex turn id this child cannot be settled safely.
			s.wedged.Store(true)
			result.Error = contextErrorDetail(ctxErr)
			return result, nil
		}
		if errors.Is(startErr, context.DeadlineExceeded) {
			s.killClientIfCurrent(client)
			return nil, status.Errorf(codes.Unavailable, "%v: turn/start timed out: %v", errAppServerUnresponsive, startErr)
		}
		result.Error = classifyCodexError(startErr)
		return result, nil
	}
	codexTurnID := strings.TrimSpace(started.Turn.ID)
	s.mu().Lock()
	s.codexTurnID = codexTurnID
	abortPending := s.abortPending
	s.abortPending = false
	s.mu().Unlock()
	if abortPending && codexTurnID != "" {
		if err := s.interruptTurn(ctx, client, codexTurnID); err != nil {
			s.markWedgedIfActive(client, start.GetTurnId(), codexTurnID)
		}
	}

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

	return s.awaitTurn(ctx, start.GetTurnId(), codexTurnID, client, notes, turnDone, turnErrs, noteSync, noteLoopDone, result), nil
}

func (s *session) consumeTurnPrompt(ctx context.Context, raw string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	s.mu().Lock()
	defer s.mu().Unlock()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	prompt := raw
	if s.pendingSystemPrompt != "" {
		prompt = "<system_instructions>\n" + s.pendingSystemPrompt + "\n</system_instructions>\n\n" + prompt
		s.pendingSystemPrompt = ""
	}
	return prompt, nil
}

func (s *session) awaitTurn(ctx context.Context, hostTurnID, codexTurnID string, client appServerClient, notes chan sequencedNote, turnDone chan appserver.TurnCompleted, turnErrs chan appserver.ErrorNotification, noteSync chan chan struct{}, noteLoopDone chan struct{}, result *harnessv2.TurnResult) *harnessv2.TurnResult {
	for {
		select {
		case <-ctx.Done():
			result.FinalContent = s.collected()
			if !s.closed.Load() {
				s.settleInterruptedTurn(client, hostTurnID, codexTurnID, notes, turnDone, turnErrs)
			}
			result.Error = contextErrorDetail(ctx.Err())
			return result
		case note := <-notes:
			s.handleTurnNote(note, codexTurnID)
		case done := <-noteSync:
			s.drainNotesFor(notes, codexTurnID)
			close(done)
		case completed := <-turnDone:
			if !turnCompletionMatches(codexTurnID, completed.Turn.ID) {
				continue
			}
			// Notifications are queued strictly before turn/completed, so drain
			// the remainder to keep every delta in the streamed transcript.
			s.drainNotesFor(notes, codexTurnID)
			return s.finishTurn(hostTurnID, completed)
		case failure := <-turnErrs:
			if !turnCompletionMatches(codexTurnID, failure.TurnID) {
				continue
			}
			if failure.Error == nil {
				continue
			}
			message := truncate(s.scrubText(failure.Error.Message), 2000)
			if failure.WillRetry {
				if strings.TrimSpace(message) == "" {
					continue
				}
				message = "retrying after error: " + message
			}
			_ = s.emitEvent(func(e *harnessv2.SessionEvent) {
				e.Kind = harnessv2.SessionEventKind_SESSION_EVENT_KIND_SESSION_WARNING
				e.Text = message
			})
		case <-noteLoopDone:
			return result
		}
	}
}

func (s *session) handleTurnNote(note sequencedNote, activeTurnID string) {
	if turnID := notificationTurnID(note.note.Params); activeTurnID != "" && turnID != "" && turnID != activeTurnID {
		return
	}
	s.handleSequencedNotification(note)
}

func turnCompletionMatches(activeTurnID, completedTurnID string) bool {
	activeTurnID = strings.TrimSpace(activeTurnID)
	completedTurnID = strings.TrimSpace(completedTurnID)
	if activeTurnID == "" || completedTurnID == "" {
		return true
	}
	return activeTurnID == completedTurnID
}

// settleInterruptedTurn interrupts the acknowledged Codex turn id and waits
// briefly for its matching turn/completed. An unacknowledged turn is marked
// wedged so ResumeSession replaces the child instead of sending an unscoped
// interrupt.
func (s *session) settleInterruptedTurn(client appServerClient, hostTurnID, activeTurnID string, notes chan sequencedNote, turnDone chan appserver.TurnCompleted, turnErrs chan appserver.ErrorNotification) {
	if client == nil || strings.TrimSpace(activeTurnID) == "" {
		s.markWedgedIfActive(client, hostTurnID, activeTurnID)
		return
	}
	settleCtx, cancel := s.operationContext(context.Background())
	defer cancel()
	settleCtx, timeoutCancel := context.WithTimeout(settleCtx, turnInterruptSettleTimeout)
	defer timeoutCancel()
	if err := s.interruptTurn(settleCtx, client, activeTurnID); err != nil {
		s.markWedgedIfActive(client, hostTurnID, activeTurnID)
		return
	}
	for {
		select {
		case <-settleCtx.Done():
			s.markWedgedIfActive(client, hostTurnID, activeTurnID)
			return
		case completed := <-turnDone:
			if turnCompletionMatches(activeTurnID, completed.Turn.ID) {
				return
			}
		case <-notes:
		case <-turnErrs:
		}
	}
}

// markWedgedIfActive marks the session wedged only when the captured client and
// owning host turn are still the active turn. Late failures for retired turns
// must not poison a healthy successor. It reports whether the client was marked.
func (s *session) markWedgedIfActive(client appServerClient, hostTurnID, codexTurnID string) bool {
	if s.closed.Load() {
		return false
	}
	hostTurnID = strings.TrimSpace(hostTurnID)
	codexTurnID = strings.TrimSpace(codexTurnID)
	s.mu().Lock()
	defer s.mu().Unlock()
	if s.closed.Load() || client == nil || s.client != client {
		return false
	}
	if hostTurnID == "" || s.turnID != hostTurnID {
		return false
	}
	if codexTurnID != "" && s.codexTurnID != "" && s.codexTurnID != codexTurnID {
		return false
	}
	s.wedged.Store(true)
	return true
}

// drainNotesFor flushes notifications that arrived before turn/completed.
func (s *session) drainNotesFor(notes chan sequencedNote, activeTurnID string) {
	for {
		select {
		case note := <-notes:
			s.handleTurnNote(note, activeTurnID)
		default:
			return
		}
	}
}

// handleNotification converts one codex notification into sofa events.
func (s *session) handleNotification(note appserver.Notification) {
	s.handleSequencedNotification(sequencedNote{note: note})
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
		s.handleItemNotification(note.Method == "item/started", note.Params)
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
	_ = s.emitEvent(func(e *harnessv2.SessionEvent) {
		e.Kind = harnessv2.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_MESSAGE_DELTA
		e.MessageId = delta.ItemID
		e.Text = delta.Delta
	})
}

func (s *session) handleReasoningTextDelta(params json.RawMessage) {
	var delta appserver.ReasoningTextDelta
	if err := json.Unmarshal(params, &delta); err != nil {
		return
	}
	_ = s.emitEvent(func(e *harnessv2.SessionEvent) {
		e.Kind = harnessv2.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_REASONING_DELTA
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
	toolName := s.toolNameFor(delta.ItemID, outputDeltaToolName(method))
	s.markToolOutputStreamed(delta.ItemID)
	_ = s.emitEvent(func(e *harnessv2.SessionEvent) {
		e.Kind = harnessv2.SessionEventKind_SESSION_EVENT_KIND_TOOL_SHELL_OUTPUT
		e.ToolCallId = delta.ItemID
		e.ToolName = toolName
		e.Text = s.scrubText(text)
	})
}

func (s *session) handleItemNotification(started bool, params json.RawMessage) {
	var payload appserver.ItemNotification
	if err := json.Unmarshal(params, &payload); err != nil {
		return
	}
	if payload.Item.Type == "contextCompaction" && !s.isMainThreadID(payload.ThreadID) {
		return
	}
	if started && s.isMainThreadID(payload.ThreadID) &&
		(payload.Item.Type == "reasoning" || payload.Item.Type == "agentMessage") {
		_ = s.emitEvent(func(e *harnessv2.SessionEvent) {
			e.Kind = harnessv2.SessionEventKind_SESSION_EVENT_KIND_MODEL_STEP_STARTED
			e.MessageId = payload.Item.ID
		})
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
	_ = s.emitEvent(func(e *harnessv2.SessionEvent) {
		e.Kind = harnessv2.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_USAGE
		e.Usage = &harnessv2.TokenUsage{
			Model:           s.model,
			InputTokens:     last.InputTokens,
			OutputTokens:    last.OutputTokens,
			ReasoningTokens: last.ReasoningOutputTokens,
			CacheReadTokens: last.CachedInputTokens,
		}
	})
	if pressure, ok := s.computeContextPressure(usage); ok {
		_ = s.emitEvent(func(e *harnessv2.SessionEvent) {
			e.Kind = harnessv2.SessionEventKind_SESSION_EVENT_KIND_CONTEXT_PRESSURE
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

func (s *session) computeContextPressure(usage appserver.TokenUsageNotification) (*harnessv2.ContextPressure, bool) {
	if !s.isMainThreadUsage(usage) {
		return nil, false
	}
	current := usage.TokenUsage.EffectiveLast().CurrentWindowTokens()
	reported, limit, known := s.resolveContextWindow(usage)
	pressure := &harnessv2.ContextPressure{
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

// handleItem converts a thread item lifecycle transition into observability
// events using the native app-server item id as ToolCallId.
func (s *session) handleItem(started bool, item appserver.ThreadItem) {
	if s.handleNonToolItem(started, item) {
		return
	}
	toolName := itemToolName(item, s.namespace())
	if toolName == "" {
		s.handleAssistantMessage(started, item)
		return
	}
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
	_ = s.emitEvent(func(e *harnessv2.SessionEvent) {
		e.Kind = harnessv2.SessionEventKind_SESSION_EVENT_KIND_COMPACTION_COMPLETED
		e.Text = "codex context compaction completed"
	})
}

func (s *session) handleReasoningItem(started bool, item appserver.ThreadItem) {
	text := item.ReasoningText()
	if started || text == "" {
		return
	}
	_ = s.emitEvent(func(e *harnessv2.SessionEvent) {
		e.Kind = harnessv2.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_REASONING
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
	client := s.currentClient()
	if text == "" || s.isCompacting() || client == nil {
		return nil
	}
	s.mu().Lock()
	expectedTurnID := s.codexTurnID
	s.mu().Unlock()
	err := client.CallLocked(ctx, "turn/steer", appserver.TurnSteerParams{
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
	_ = s.emitEvent(func(e *harnessv2.SessionEvent) {
		e.Kind = harnessv2.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_MESSAGE
		e.MessageId = item.ID
		e.Text = full
	})
}

func (s *session) handleItemStarted(item appserver.ThreadItem, toolName string) {
	s.scrubThreadItem(&item)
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
	_ = s.emitEvent(func(e *harnessv2.SessionEvent) {
		e.Kind = harnessv2.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_START
		e.ToolCallId = item.ID
		e.ToolName = toolName
		e.ArgumentsJson = args
		e.Text = text
	})
}

func (s *session) handleItemCompleted(item appserver.ThreadItem, toolName string) {
	s.scrubThreadItem(&item)
	if (item.Type == "commandExecution" || item.Type == "fileChange") && !s.toolOutputWasStreamed(item.ID) {
		if aggregate := aggregatedToolOutput(item); aggregate != "" {
			s.markToolOutputStreamed(item.ID)
			text := s.scrubText(aggregate)
			_ = s.emitEvent(func(e *harnessv2.SessionEvent) {
				e.Kind = harnessv2.SessionEventKind_SESSION_EVENT_KIND_TOOL_SHELL_OUTPUT
				e.ToolCallId = item.ID
				e.ToolName = toolName
				e.Text = text
			})
		}
	}

	failed, failure := toolFailure(item)
	text := toolCompletionText(item, failed, failure)
	_ = s.emitEvent(func(e *harnessv2.SessionEvent) {
		e.Kind = harnessv2.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_COMPLETE
		e.ToolCallId = item.ID
		e.ToolName = toolName
		e.ResultJson = s.scrubBytes(completionResultJSON(item))
		e.Text = s.scrubText(text)
		if failed {
			e.ErrorMessage = s.scrubText(failure)
		}
	})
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
func (s *session) finishTurn(turnID string, completed appserver.TurnCompleted) *harnessv2.TurnResult {
	result := &harnessv2.TurnResult{TurnId: turnID}
	s.eventsMu.Lock()
	result.FinalContent = s.finalText.String()
	result.AssistantMessageId = s.msgID
	s.eventsMu.Unlock()
	if detail := classifyTurnError(completed.Turn.Error); detail != nil {
		result.Error = detail
		return result
	}
	if completed.Turn.Status == "failed" {
		result.Error = errorDetail(harnessv2.ErrorCategory_ERROR_CATEGORY_INTERNAL, 500, "codex turn failed without an error message")
	}
	return result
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

// abortTurn interrupts only the requested host turn using its acknowledged
// Codex turn id. A delayed abort for an older turn is a no-op and never targets
// a successor.
func (s *session) abortTurn(ctx context.Context, requestedTurnID string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu().Lock()
	if err := ctx.Err(); err != nil {
		s.mu().Unlock()
		return err
	}
	activeHostID := s.turnID
	activeCodexID := strings.TrimSpace(s.codexTurnID)
	client := s.client
	if activeHostID == "" || (requestedTurnID != "" && requestedTurnID != activeHostID) {
		s.mu().Unlock()
		return nil
	}
	if activeCodexID == "" {
		s.abortPending = true
		s.mu().Unlock()
		return nil
	}
	s.mu().Unlock()
	err := s.interruptTurn(ctx, client, activeCodexID)
	if err != nil {
		if s.markWedgedIfActive(client, activeHostID, activeCodexID) && errors.Is(err, errAppServerUnresponsive) {
			s.killClientIfCurrent(client)
		}
	}
	return err
}

func (s *session) interruptTurn(ctx context.Context, client appServerClient, codexTurnID string) error {
	codexTurnID = strings.TrimSpace(codexTurnID)
	if client == nil {
		return nil
	}
	if codexTurnID == "" {
		return errors.New("codex turn id is not acknowledged")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	sendCtx, cancel := context.WithTimeout(ctx, s.livenessTimeout())
	defer cancel()
	err := client.Call(sendCtx, "turn/interrupt", appserver.TurnInterruptParams{
		ThreadID: s.id,
		TurnID:   codexTurnID,
	}, nil)
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%w: turn/interrupt timed out: %w", errAppServerUnresponsive, err)
	}
	return err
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
func (s *session) findHostTool(name string) *harnessv2.HostToolSpec {
	for _, spec := range s.hostTools {
		if spec.GetName() == name {
			return spec
		}
	}
	return nil
}

// callHostTool forwards an MCP tool call to the host over the turn forwarder.
func (s *session) callHostTool(req controlRequest) controlResponse {
	name := strings.TrimSpace(req.Tool)
	if name == "" {
		return controlResponse{Error: "call_tool requires a tool name"}
	}
	if s.findHostTool(name) == nil {
		return controlResponse{Error: "unknown host tool " + name}
	}
	forwarder := s.currentForwarder()
	if forwarder == nil {
		return controlResponse{Error: "no active turn for host tool " + name}
	}
	ctx := s.turnContext()
	s.syncNotifications(ctx)
	s.drainEvents(ctx)

	args := req.Args
	if len(args) == 0 {
		args = []byte("{}")
	}
	callCtx, cancel := context.WithTimeout(ctx, hostToolTimeout)
	defer cancel()
	resp, err := forwarder.InvokeHostTool(callCtx, &harnessv2.InvokeHostToolRequest{
		ToolCallId:    req.CallID,
		ToolName:      name,
		ArgumentsJson: args,
	})
	if err != nil {
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			return controlResponse{Error: "host tool " + name + " timed out"}
		case errors.Is(err, context.Canceled), errors.Is(err, nibsdk.ErrForwarderClosed),
			errors.Is(err, nibsdk.ErrPipeClosed):
			return controlResponse{Error: "turn ended before host tool " + name + " completed"}
		default:
			return controlResponse{Error: "send host tool request: " + err.Error()}
		}
	}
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
}

func (s *session) syncNotifications(ctx context.Context) {
	s.stateMu.Lock()
	noteSync, noteLoopDone := s.noteSync, s.noteLoopDone
	s.stateMu.Unlock()
	if noteSync == nil || noteLoopDone == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	waitCtx, cancel := context.WithTimeout(ctx, pendingPostTimeout)
	defer cancel()
	done := make(chan struct{})
	select {
	case noteSync <- done:
	case <-noteLoopDone:
		return
	case <-waitCtx.Done():
		return
	}
	select {
	case <-done:
	case <-noteLoopDone:
	case <-waitCtx.Done():
	}
}

// gateTool asks the host whether a built-in tool may run.
func (s *session) gateTool(ctx context.Context, req controlRequest) controlResponse {
	name := strings.TrimSpace(req.Tool)
	if name == "" {
		return controlResponse{Error: "pre_tool_use requires a tool name"}
	}
	if s.isHostTool(name) || s.findHostTool(name) != nil {
		// Anti-double-interception: host tools never pass through agent hooks.
		return controlResponse{Allow: true, OK: true}
	}
	forwarder := s.currentForwarder()
	if forwarder == nil {
		return controlResponse{Allow: true, OK: true}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	hookCtx, cancel := context.WithTimeout(ctx, hookTimeout)
	defer cancel()
	args := s.scrubBytes(req.Args)
	if len(args) == 0 {
		args = []byte("{}")
	}
	decision, err := forwarder.ObservePreTool(hookCtx, &harnessv2.PreToolUseRequest{
		HookCallId:     req.HookID,
		ToolCallId:     req.CallID,
		ToolName:       name,
		ArgumentsJson:  args,
		ToolCategory:   toolCategoryFromControl(req.Category),
		CommandPreview: req.CommandPreview,
		Channel:        harnessv2.ObservationChannel_OBSERVATION_CHANNEL_HOOK,
		SubagentId:     s.subagentIDFor(req.SessionID),
	})
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return controlResponse{Allow: false, Reason: "sofa host did not answer the pre-tool-use gate in time"}
		}
		return controlResponse{Allow: false, Reason: "sofa host turn ended before the tool gate resolved"}
	}
	if decision == nil {
		decision = &harnessv2.PreToolUseDecision{}
	}
	return controlResponse{
		Allow:       decision.GetAllow(),
		Reason:      decision.GetDenyReason(),
		Context:     decision.GetAdditionalContext(),
		UpdatedArgs: json.RawMessage(decision.GetModifiedArgumentsJson()),
		OK:          true,
	}
}

// afterTool forwards a PostToolUse hook observation to the host and returns any
// additional context the host attaches to that acknowledgement.
func (s *session) afterTool(ctx context.Context, req controlRequest) controlResponse {
	name := strings.TrimSpace(req.Tool)
	if name == "" || s.isHostTool(name) || s.findHostTool(name) != nil {
		return controlResponse{OK: true}
	}
	forwarder := s.currentForwarder()
	if forwarder == nil {
		return controlResponse{OK: true}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	hookCtx, cancel := context.WithTimeout(ctx, hookTimeout)
	defer cancel()
	succeeded := true
	if req.Succeeded != nil {
		succeeded = *req.Succeeded
	}
	args := s.scrubBytes(req.Args)
	if len(args) == 0 {
		args = []byte("{}")
	}
	ack, err := forwarder.ObservePostTool(hookCtx, &harnessv2.PostToolUseRequest{
		HookCallId:     req.HookID,
		ToolCallId:     req.CallID,
		ToolName:       name,
		Succeeded:      succeeded,
		ErrorMessage:   s.scrubText(req.Error),
		CommandPreview: req.CommandPreview,
		ExitCode:       req.ExitCode,
		HasExitCode:    req.HasExitCode,
		ArgumentsJson:  args,
		Channel:        harnessv2.ObservationChannel_OBSERVATION_CHANNEL_HOOK,
		SubagentId:     s.subagentIDFor(req.SessionID),
	})
	if err != nil || ack == nil {
		return controlResponse{OK: true}
	}
	return controlResponse{OK: true, Context: ack.GetAdditionalContext()}
}

func (s *session) subagentIDFor(sessionID string) string {
	trimmed := strings.TrimSpace(sessionID)
	if trimmed == "" || trimmed == s.id {
		return ""
	}
	return strings.ToValidUTF8(trimmed, "\uFFFD")
}

func unsuccessfulToolStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "failed", "declined", "cancelled", "canceled":
		return true
	default:
		return false
	}
}

// detachTurn fences late outbound frames and unblocks in-flight host exchanges
// when a close deadline expires before RunTurn unwinds. It never waits on the
// turn gate or the host stream.
func (s *session) detachTurn() {
	s.forcedClose.Store(true)
	s.sendMu.Lock()
	s.stream = nil
	forwarder := s.forwarder
	pipe := s.pipe
	s.forwarder = nil
	s.pipe = nil
	s.sendMu.Unlock()
	if forwarder != nil {
		forwarder.Close()
	}
	if pipe != nil {
		_ = pipe.Close()
	}
}

// cleanup releases bridge resources for a failed OpenSession.
func (s *session) cleanup() {
	s.cleanupOnce.Do(func() {
		s.markClosed()
		if client := s.currentClient(); client != nil {
			forceCloseClient(client)
			s.setClient(nil)
		}
		if s.broker != nil {
			_ = s.broker.Close()
			s.broker = nil
		}
	})
}

// shutdown releases all session resources once.
func (s *session) shutdown() {
	s.shutdownOnce.Do(func() {
		s.cleanup()
		if s.dir != "" {
			_ = os.RemoveAll(s.dir)
		}
	})
}

// ---- helpers -------------------------------------------------------------

// itemToolName maps a thread item to the tool name it represents, or "".
func itemToolName(item appserver.ThreadItem, ns nibsdk.HostToolNamespace) string {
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
		if server == "" || server == ns.Name() {
			return ns.MCPToolName(item.Tool)
		}
		return "mcp__" + server + "__" + item.Tool
	case "webSearch":
		return "web_search"
	default:
		return ""
	}
}

// filterHostTools applies the host's available/excluded tool filters.
func filterHostTools(specs []*harnessv2.HostToolSpec, available, excluded *harnessv2.ToolFilter) []*harnessv2.HostToolSpec {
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
	out := make([]*harnessv2.HostToolSpec, 0, len(specs))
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
func locateSession(storeRoot, resumeID string, auth authResolution) (string, string, *harnessv2.ErrorDetail) {
	sessionsDir := filepath.Join(storeRoot, "sessions")
	if err := os.MkdirAll(sessionsDir, 0o700); err != nil {
		return "", "", errorDetail(harnessv2.ErrorCategory_ERROR_CATEGORY_INTERNAL, 500,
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
		return "", "", errorDetail(harnessv2.ErrorCategory_ERROR_CATEGORY_SESSION_NOT_FOUND, 404,
			"no local state for codex thread %q", resumeID)
	}
	dir := filepath.Join(sessionsDir, newSessionToken())
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", "", errorDetail(harnessv2.ErrorCategory_ERROR_CATEGORY_INTERNAL, 500,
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
func locateForkSession(storeRoot, forkFromID string, auth authResolution) (string, string, *harnessv2.ErrorDetail) {
	sessionsDir := filepath.Join(storeRoot, "sessions")
	if err := os.MkdirAll(sessionsDir, 0o700); err != nil {
		return "", "", errorDetail(harnessv2.ErrorCategory_ERROR_CATEGORY_INTERNAL, 500,
			"create session store %q: %v", sessionsDir, err)
	}
	sourceHome := auth.CodexHome
	if sourceHome == "" {
		dir, ok := findThreadDir(sessionsDir, forkFromID)
		if !ok {
			return "", "", errorDetail(harnessv2.ErrorCategory_ERROR_CATEGORY_SESSION_NOT_FOUND, 404,
				"no local state for codex thread %q", forkFromID)
		}
		sourceHome = filepath.Join(dir, "codex-home")
	}
	dir := filepath.Join(sessionsDir, newSessionToken())
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", "", errorDetail(harnessv2.ErrorCategory_ERROR_CATEGORY_INTERNAL, 500,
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
		payload, readErr := os.ReadFile(filepath.Join(dir, "thread.json")) //nolint:gosec // G304: path is within the managed sessions directory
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

// lookPathDefault wraps exec.LookPath without importing os/exec elsewhere.
func lookPathDefault(name string) (string, error) {
	return execLookPath(name)
}
