package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	sdk "github.com/github/copilot-sdk/go"
	"github.com/google/uuid"
	nibsdk "github.com/lonegunmanb/sofa/nib/sdk/go"
	harnessv2 "github.com/lonegunmanb/sofa/nib/sdk/go/harnessv2"
	"github.com/lonegunmanb/sofa-harness-copilot/internal/thinkingproxy"
)

const (
	customAgentName = "sofa_worker"
	defaultVersion  = "0.1.0"
	// defaultSDKStopTimeout bounds sdkSession.Disconnect() and sdkClient.Stop() during
	// CloseSession so a wedged SDK (e.g. copilot-runtime.exe holding a Windows pipe open) can
	// never deadlock the RPC.
	defaultSDKStopTimeout = 5 * time.Second
)

// Option configures a Server instance for production or testing.
type Option func(*Server)

// WithClientFactory overrides how Copilot SDK clients are constructed.
func WithClientFactory(fn sdkClientFactory) Option {
	return func(s *Server) {
		if fn != nil {
			s.clientFactory = fn
		}
	}
}

// WithExecutablePath overrides os.Executable for CLI path discovery tests.
func WithExecutablePath(fn func() (string, error)) Option {
	return func(s *Server) {
		if fn != nil {
			s.execPath = fn
		}
	}
}

// WithLookPath overrides exec.LookPath for CLI path discovery tests.
func WithLookPath(fn func(string) (string, error)) Option {
	return func(s *Server) {
		if fn != nil {
			s.lookPath = fn
		}
	}
}

// WithVersion sets the reported harness version in GetCapabilities.
func WithVersion(version string) Option {
	return func(s *Server) {
		if strings.TrimSpace(version) != "" {
			s.version = strings.TrimSpace(version)
		}
	}
}

// WithStopTimeout overrides how long CloseSession waits for the SDK session disconnect and client
// stop before reporting a timeout. Values <= 0 fall back to defaultSDKStopTimeout.
func WithStopTimeout(d time.Duration) Option {
	return func(s *Server) {
		if d > 0 {
			s.stopTimeout = d
		}
	}
}

// WithEndpointShim overrides the BYOK endpoint shim used by OpenSession (default: thinkingproxy.NewShim()).
func WithEndpointShim(shim thinkingproxy.ProviderEndpointShim) Option {
	return func(s *Server) {
		if shim != nil {
			s.endpointShim = thinkingproxy.AsSessionShim(shim)
		}
	}
}

// Server implements the 7-RPC AgentHarness gRPC service backed by copilot-sdk/go.
type Server struct {
	harnessv2.UnimplementedAgentHarnessServer

	version       string
	clientFactory sdkClientFactory
	execPath      func() (string, error)
	lookPath      func(string) (string, error)
	stopTimeout   time.Duration
	endpointShim  thinkingproxy.SessionEndpointShim

	mu       sync.RWMutex
	sessions map[string]*managedSession
}

// New constructs a Server with production defaults and optional overrides.
func New(opts ...Option) *Server {
	s := &Server{
		version:       defaultVersion,
		clientFactory: defaultClientFactory,
		execPath:      os.Executable,
		lookPath:      exec.LookPath,
		stopTimeout:   defaultSDKStopTimeout,
		endpointShim:  thinkingproxy.NewShim(),
		sessions:      make(map[string]*managedSession),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

type managedSession struct {
	id string
	// clientMu guards client so ResumeSession can swap in a freshly constructed client without
	// racing concurrent RPCs (CloseSession, ReadMCPResource) that read it.
	clientMu sync.RWMutex
	client   sdkClient
	// cliPath and childEnv are the metadata required to reconstruct the client after a transient
	// SDK pipe/subprocess teardown.
	cliPath           string
	childEnv          []string
	sdkMu             sync.RWMutex
	sdk               sdkSession
	resumeCfg         *sdk.ResumeSessionConfig
	hostToolNames     map[string]struct{}
	hostToolNamespace nibsdk.HostToolNamespace
	scrubber          *secretScrubber
	telemetry         *copilotTelemetry
	endpoint          *thinkingproxy.WrappedEndpoint

	turnMu   sync.Mutex
	activeMu sync.RWMutex
	active   *activeTurn
	// eventMu serializes SDK event routing with turn activation and completion so a pending
	// compaction notice is always sent before callbacks can observe or forward to the next turn.
	eventMu sync.Mutex

	interTurnEventHook func()

	listenerMu      sync.Mutex
	listenerSession sdkSession
	listenerUnsub   func()
}

func (m *managedSession) currentSDK() sdkSession {
	m.sdkMu.RLock()
	defer m.sdkMu.RUnlock()
	return m.sdk
}

func (m *managedSession) replaceSDK(next sdkSession) {
	m.detachSDKListener()
	m.sdkMu.Lock()
	m.sdk = next
	m.sdkMu.Unlock()
	if next != nil {
		m.attachSDKListener(next)
	}
}

func (m *managedSession) attachSDKListener(sdkSess sdkSession) {
	if sdkSess == nil {
		return
	}
	m.listenerMu.Lock()
	defer m.listenerMu.Unlock()
	if m.listenerSession == sdkSess && m.listenerUnsub != nil {
		return
	}
	if m.listenerUnsub != nil {
		m.listenerUnsub()
		m.listenerUnsub = nil
	}
	m.listenerSession = sdkSess
	m.listenerUnsub = sdkSess.On(func(ev sdk.SessionEvent) {
		m.handleSDKEvent(ev)
	})
}

func (m *managedSession) detachSDKListener() {
	m.listenerMu.Lock()
	defer m.listenerMu.Unlock()
	if m.listenerUnsub != nil {
		m.listenerUnsub()
		m.listenerUnsub = nil
	}
	m.listenerSession = nil
}

func (m *managedSession) currentClient() sdkClient {
	m.clientMu.RLock()
	defer m.clientMu.RUnlock()
	return m.client
}

func (m *managedSession) replaceClient(next sdkClient) {
	m.clientMu.Lock()
	m.client = next
	m.clientMu.Unlock()
}

func (m *managedSession) currentTurn() *activeTurn {
	m.activeMu.RLock()
	defer m.activeMu.RUnlock()
	return m.active
}

func (m *managedSession) setActiveTurn(t *activeTurn) {
	m.activeMu.Lock()
	m.active = t
	m.activeMu.Unlock()
}

func (m *managedSession) clearActiveTurn(t *activeTurn) {
	m.eventMu.Lock()
	defer m.eventMu.Unlock()
	m.activeMu.Lock()
	if m.active == t {
		m.active = nil
	}
	m.activeMu.Unlock()
}

func (m *managedSession) activateTurn(turn *activeTurn) error {
	m.eventMu.Lock()
	defer m.eventMu.Unlock()
	if m.telemetry.consumePendingCompaction() {
		if err := turn.forwarder.EmitEvent(pendingCompactionSessionEvent()); err != nil {
			m.telemetry.markPendingCompaction()
			return err
		}
	}
	m.setActiveTurn(turn)
	return nil
}

type activeTurn struct {
	turnID    string
	ctx       context.Context
	cancel    context.CancelFunc
	stream    harnessv2.AgentHarness_RunTurnServer
	forwarder *nibsdk.TurnForwarder
	pipe      *nibsdk.PipeChannel[*harnessv2.PluginTurnFrame]
	state     *turnStreamState

	modelStepSeq atomic.Uint64
}

func newActiveTurn(ctx context.Context, turnID string, stream harnessv2.AgentHarness_RunTurnServer, forwarder *nibsdk.TurnForwarder) (*activeTurn, error) {
	turnCtx, cancel := context.WithCancel(ctx)
	turn := &activeTurn{
		turnID:    turnID,
		ctx:       turnCtx,
		cancel:    cancel,
		stream:    stream,
		forwarder: forwarder,
		pipe:      nibsdk.NewPipeChannel[*harnessv2.PluginTurnFrame](),
	}
	if err := forwarder.RegisterFramePipe(turn.pipe); err != nil {
		cancel()
		return nil, err
	}
	return turn, nil
}

func (t *activeTurn) close() {
	t.cancel()
	if t.pipe != nil {
		_ = t.pipe.Close()
	}
}

func (t *activeTurn) emitEvent(event *harnessv2.SessionEvent) error {
	if event == nil {
		return nil
	}
	return t.pipe.Push(&harnessv2.PluginTurnFrame{
		Payload: &harnessv2.PluginTurnFrame_Event{Event: event},
	})
}

// drainEvents waits until every frame queued before the barrier has been sent.
func (t *activeTurn) drainEvents(ctx context.Context) {
	if t == nil || t.pipe == nil {
		return
	}
	barrier := t.pipe.InjectBarrier()
	select {
	case <-barrier:
	case <-ctx.Done():
	}
}

// GetCapabilities returns Copilot harness metadata and supported feature matrix.
func (s *Server) GetCapabilities(_ context.Context, _ *harnessv2.GetCapabilitiesRequest) (*harnessv2.GetCapabilitiesResponse, error) {
	return nibsdk.CapabilitiesBuilder{
		HarnessName:             "copilot",
		HarnessVersion:          s.version,
		SupportedProviderTypes:  []string{"openai", "azure", "anthropic"},
		SupportsSessionResume:   true,
		SupportsMcpServers:      true,
		SupportsMcpResources:    true,
		SupportsSkills:          true,
		SupportsSessionFork:     false,
		DenyFeedbackMode:        harnessv2.DenyFeedbackMode_DENY_FEEDBACK_MODE_INLINE,
		SupportsPostToolContext: true,
		BuiltinTools:            copilotBuiltinTools(),
	}.Build()
}

// OpenSession creates a new Copilot SDK session or resumes an existing one by ID.
func (s *Server) OpenSession(ctx context.Context, req *harnessv2.OpenSessionRequest) (*harnessv2.OpenSessionResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if detail := validateOpenSessionRequest(req); detail != nil {
		return &harnessv2.OpenSessionResponse{Error: detail}, nil
	}

	profile := req.GetProfile()
	if profile == "" {
		profile = req.GetModel()
	}

	sessionID := req.GetResumeSessionId()
	if sessionID == "" {
		sessionID = req.GetSessionId()
	}
	if sessionID == "" {
		sessionID = uuid.NewString()
	}

	providerCfg, errDetail := buildProviderConfig(req.GetProvider(), profile, req.GetModel())
	if errDetail != nil {
		return &harnessv2.OpenSessionResponse{Error: errDetail}, nil
	}

	mcpServers, detail := buildOpenSessionMCPServers(req.GetMcpServers())
	if detail != nil {
		return &harnessv2.OpenSessionResponse{Error: detail}, nil
	}

	cliPath, childEnv, client, endpoint, detail := s.prepareCopilotClient(ctx, req, sessionID)
	if detail != nil {
		return &harnessv2.OpenSessionResponse{Error: detail}, nil
	}
	if providerCfg != nil {
		providerCfg.BaseURL = endpoint.BaseURL
	}

	managed, sdkTools, detail := newManagedCopilotSession(req, client, cliPath, childEnv, sessionID)
	if detail != nil {
		_ = client.Stop()
		_ = endpoint.Close()
		return &harnessv2.OpenSessionResponse{Error: detail}, nil
	}
	managed.endpoint = endpoint

	sdkCfg := buildCopilotSDKConfig(req, profile, providerCfg, mcpServers, managed, sdkTools)
	return s.startCopilotSession(ctx, req, managed, sdkCfg)
}

func validateOpenSessionRequest(req *harnessv2.OpenSessionRequest) *harnessv2.ErrorDetail {
	if req == nil {
		return &harnessv2.ErrorDetail{
			Category:       harnessv2.ErrorCategory_ERROR_CATEGORY_INTERNAL,
			HttpStatusCode: 400,
			Message:        "open session request is required",
		}
	}
	// Copilot has no native session fork support; reject honestly instead of replaying a transcript.
	if strings.TrimSpace(req.GetForkFromSessionId()) != "" {
		return &harnessv2.ErrorDetail{
			Category:       harnessv2.ErrorCategory_ERROR_CATEGORY_UNSUPPORTED_CAPABILITY,
			HttpStatusCode: 422,
			Message:        "copilot harness does not support native session fork",
		}
	}
	return nil
}

func buildOpenSessionMCPServers(servers []*harnessv2.MCPServerConfig) (map[string]sdk.MCPServerConfig, *harnessv2.ErrorDetail) {
	mcpServers, err := buildMCPServers(servers)
	if err != nil {
		return nil, &harnessv2.ErrorDetail{
			Category:       harnessv2.ErrorCategory_ERROR_CATEGORY_INTERNAL,
			HttpStatusCode: 400,
			Message:        sanitizeUTF8(err.Error()),
		}
	}
	return mcpServers, nil
}

func newManagedCopilotSession(req *harnessv2.OpenSessionRequest, client sdkClient, cliPath string, childEnv []string, sessionID string) (*managedSession, []sdk.Tool, *harnessv2.ErrorDetail) {
	hostToolNames := make(map[string]struct{}, len(req.GetHostTools()))
	for _, ht := range req.GetHostTools() {
		if ht != nil && ht.GetName() != "" {
			hostToolNames[ht.GetName()] = struct{}{}
		}
	}

	managed := &managedSession{
		id:                sessionID,
		client:            client,
		cliPath:           cliPath,
		childEnv:          slices.Clone(childEnv),
		hostToolNames:     hostToolNames,
		hostToolNamespace: nibsdk.ResolveHostToolNamespace(req.GetHostToolNamespace()),
		scrubber:          scrubberForSession(req),
		telemetry:         newCopilotTelemetry(req.GetContextWindowTokens(), req.GetAutoCompactTokenLimit()),
	}
	sdkTools, err := buildHostSDKTools(req.GetHostTools(), managed)
	if err != nil {
		return nil, nil, &harnessv2.ErrorDetail{
			Category:       harnessv2.ErrorCategory_ERROR_CATEGORY_INTERNAL,
			HttpStatusCode: 400,
			Message:        sanitizeUTF8(err.Error()),
		}
	}
	return managed, sdkTools, nil
}

func buildCopilotSDKConfig(req *harnessv2.OpenSessionRequest, profile string, providerCfg *sdk.ProviderConfig, mcpServers map[string]sdk.MCPServerConfig, managed *managedSession, sdkTools []sdk.Tool) *sdk.SessionConfig {
	filteredSkills, normalizedDisabled := filterEnabledSkills(req.GetSkillDirectories(), req.GetSkills(), req.GetDisabledSkills())

	sdkCfg := &sdk.SessionConfig{
		SessionID:              managed.id,
		Model:                  req.GetModel(),
		ReasoningEffort:        req.GetReasoningEffort(),
		SystemMessage:          &sdk.SystemMessageConfig{Mode: "append", Content: req.GetSystemPrompt()},
		WorkingDirectory:       req.GetWorkingDirectory(),
		ConfigDirectory:        req.GetSessionStoreDirectory(),
		Streaming:              sdk.Bool(true),
		Provider:               providerCfg,
		Tools:                  sdkTools,
		AvailableTools:         buildToolFilter(req.GetAvailableTools()),
		ExcludedTools:          buildToolFilter(req.GetExcludedTools()),
		OnPermissionRequest:    sdk.PermissionHandler.ApproveAll,
		EnableSkills:           sdk.Bool(true),
		SkillDirectories:       slices.Clone(req.GetSkillDirectories()),
		DisabledSkills:         normalizedDisabled,
		EnableSessionStore:     sdk.Bool(false),
		SkipEmbeddingRetrieval: sdk.Bool(true),
		LargeOutput:            &sdk.LargeToolOutputConfig{Enabled: sdk.Bool(false)},
		Hooks:                  managed.buildSessionHooks(),
		MCPServers:             mcpServers,
	}
	if len(filteredSkills) > 0 {
		sdkCfg.CustomAgents = []sdk.CustomAgentConfig{{
			Name:            customAgentName,
			Prompt:          req.GetSystemPrompt(),
			Skills:          filteredSkills,
			Model:           profile,
			ReasoningEffort: req.GetReasoningEffort(),
		}}
		sdkCfg.Agent = customAgentName
	}
	return sdkCfg
}

func (s *Server) startCopilotSession(ctx context.Context, req *harnessv2.OpenSessionRequest, managed *managedSession, sdkCfg *sdk.SessionConfig) (*harnessv2.OpenSessionResponse, error) {
	resumeCfg := buildResumeSessionConfig(sdkCfg)
	managed.resumeCfg = resumeCfg

	if req.GetResumeSessionId() != "" {
		sess, resumeErr := managed.client.ResumeSession(ctx, req.GetResumeSessionId(), cloneResumeSessionConfig(resumeCfg))
		if resumeErr != nil {
			_ = cleanupManagedSession(managed, s.sdkStopTimeout())
			return &harnessv2.OpenSessionResponse{Error: classifyError(resumeErr)}, nil
		}
		managed.replaceSDK(sess)
		s.storeSession(managed)
		return &harnessv2.OpenSessionResponse{
			SessionId: req.GetResumeSessionId(),
			Resumed:   true,
		}, nil
	}

	sess, createErr := managed.client.CreateSession(ctx, sdkCfg)
	if createErr != nil {
		_ = cleanupManagedSession(managed, s.sdkStopTimeout())
		return &harnessv2.OpenSessionResponse{Error: classifyError(createErr)}, nil
	}
	managed.replaceSDK(sess)
	s.storeSession(managed)
	return &harnessv2.OpenSessionResponse{
		SessionId: managed.id,
		Resumed:   false,
	}, nil
}

func (s *Server) prepareCopilotClient(ctx context.Context, req *harnessv2.OpenSessionRequest, sessionID string) (string, []string, sdkClient, *thinkingproxy.WrappedEndpoint, *harnessv2.ErrorDetail) {
	cliPath, err := s.resolveCLIPath(req.GetHarnessOptionsJson())
	if err != nil {
		return "", nil, nil, nil, &harnessv2.ErrorDetail{
			Category: harnessv2.ErrorCategory_ERROR_CATEGORY_INTERNAL,
			Message:  sanitizeUTF8(err.Error()),
		}
	}

	copilotHome := EnsureCopilotHome()
	harnessEnv := maps.Clone(req.GetHarnessEnv())
	if harnessEnv == nil {
		harnessEnv = make(map[string]string)
	}
	if strings.TrimSpace(harnessEnv["COPILOT_HOME"]) == "" {
		if storeDir := strings.TrimSpace(req.GetSessionStoreDirectory()); storeDir != "" {
			harnessEnv["COPILOT_HOME"] = storeDir
		} else if copilotHome != "" {
			harnessEnv["COPILOT_HOME"] = copilotHome
		}
	}

	childEnv := buildChildEnv(os.Environ(), harnessEnv)
	provider := req.GetProvider()
	proxyScrubber := scrubberForSession(req)
	endpoint, err := s.endpointShim.WrapSession(ctx, thinkingproxy.WrapOptions{
		ProviderType: provider.GetType(), WireAPI: provider.GetWireApi(), BaseURL: provider.GetBaseUrl(), Transport: provider.GetTransport(),
		HarnessEnv: req.GetHarnessEnv(), ChildEnv: childEnv, SessionID: sessionID, SessionStoreDirectory: req.GetSessionStoreDirectory(),
		ScrubWarning: proxyScrubber.ScrubWarning,
		OnUpstreamError: func(msg string) {
			if managed, ok := s.getSession(sessionID); ok {
				managed.emitSessionWarning(msg)
			}
		},
	})
	if err != nil {
		return "", nil, nil, nil, classifyError(err)
	}
	childEnv = endpoint.ChildEnv
	client, err := s.clientFactory(cliPath, childEnv)
	if err != nil {
		_ = endpoint.Close()
		return "", nil, nil, nil, classifyError(err)
	}
	if err := client.Start(ctx); err != nil {
		_ = client.Stop()
		_ = endpoint.Close()
		return "", nil, nil, nil, classifyError(err)
	}
	return cliPath, childEnv, client, endpoint, nil
}

// RunTurn drives a single conversation turn over the bidirectional HostTurnFrame/PluginTurnFrame stream.
func (s *Server) RunTurn(stream harnessv2.AgentHarness_RunTurnServer) error {
	forwarder := nibsdk.NewTurnForwarder(stream)
	defer forwarder.Close()

	startReq, err := readStartTurnRequest(stream, forwarder)
	if err != nil {
		return err
	}

	managed, ok := s.getSession(startReq.GetSessionId())
	if !ok {
		return stream.Send(turnErrorFrame(startReq.GetTurnId(), &harnessv2.ErrorDetail{
			Category:       harnessv2.ErrorCategory_ERROR_CATEGORY_SESSION_NOT_FOUND,
			HttpStatusCode: 404,
			Message:        fmt.Sprintf("session %q not found", startReq.GetSessionId()),
		}))
	}
	if managed.scrubber != nil {
		forwarder.SetEventScrubber(managed.scrubber, maxEventFieldBytes)
	}

	managed.turnMu.Lock()
	defer managed.turnMu.Unlock()

	sdkSess := managed.currentSDK()
	if sdkSess == nil {
		return stream.Send(turnErrorFrame(startReq.GetTurnId(), &harnessv2.ErrorDetail{
			Category: harnessv2.ErrorCategory_ERROR_CATEGORY_TRANSIENT,
			Message:  "session is unavailable",
		}))
	}

	turn, err := newActiveTurn(stream.Context(), startReq.GetTurnId(), stream, forwarder)
	if err != nil {
		return err
	}
	turn.state = &turnStreamState{telemetry: managed.telemetry, scrubber: managed.scrubber}
	defer func() {
		turn.close()
		managed.clearActiveTurn(turn)
	}()
	if err := managed.activateTurn(turn); err != nil {
		return err
	}

	// Background stream reader routes hook decisions/acks, host tool responses and
	// flush requests concurrently while SendAndWait drives the turn.
	go readTurnFrames(stream, turn)

	waitCtx, cancelWait := ensureTurnDeadline(turn.ctx)
	//nolint:tmgocheck // managed.turnMu intentionally serializes RunTurn executions on this session
	finalEv, sendErr := sdkSess.SendAndWait(waitCtx, sdk.MessageOptions{Prompt: startReq.GetPrompt()})
	cancelWait()

	var result *harnessv2.TurnResult
	if sendErr != nil {
		result = turnErrorResult(startReq.GetTurnId(), turn.state.classifyTurnError(sendErr))
	} else {
		msgID, content := turn.state.finalMessage(finalEv)
		result = turnSuccessResult(startReq.GetTurnId(), msgID, content)
	}
	turn.drainEvents(turn.ctx)
	return forwarder.FinishTurn(result)
}

func readStartTurnRequest(stream harnessv2.AgentHarness_RunTurnServer, forwarder *nibsdk.TurnForwarder) (*harnessv2.StartTurnRequest, error) {
	for {
		frame, err := stream.Recv()
		if err != nil {
			return nil, err
		}
		if startReq := frame.GetStartTurn(); startReq != nil {
			return startReq, nil
		}
		if flushReq := frame.GetFlushRequest(); flushReq != nil {
			if err := forwarder.HandleFlushRequest(stream.Context(), flushReq); err != nil {
				return nil, err
			}
			continue
		}
		return nil, errors.New("expected StartTurnRequest as first RunTurn frame")
	}
}

func readTurnFrames(stream harnessv2.AgentHarness_RunTurnServer, turn *activeTurn) {
	for {
		frame, err := stream.Recv()
		if err != nil {
			turn.cancel()
			return
		}
		if err := turn.forwarder.HandleHostFrame(turn.ctx, frame); err != nil && !errors.Is(err, nibsdk.ErrUnsupportedHostFrame) {
			turn.cancel()
			return
		}
	}
}

func turnErrorFrame(turnID string, detail *harnessv2.ErrorDetail) *harnessv2.PluginTurnFrame {
	return &harnessv2.PluginTurnFrame{
		Payload: &harnessv2.PluginTurnFrame_TurnResult{TurnResult: turnErrorResult(turnID, detail)},
	}
}

func turnErrorResult(turnID string, detail *harnessv2.ErrorDetail) *harnessv2.TurnResult {
	return &harnessv2.TurnResult{
		TurnId: sanitizeUTF8(turnID),
		Error:  sanitizeErrorDetail(detail),
	}
}

func turnSuccessResult(turnID, messageID, content string) *harnessv2.TurnResult {
	return &harnessv2.TurnResult{
		TurnId:             sanitizeUTF8(turnID),
		AssistantMessageId: sanitizeUTF8(messageID),
		FinalContent:       sanitizeUTF8(content),
	}
}

type turnStreamState struct {
	mu               sync.Mutex
	telemetry        *copilotTelemetry
	scrubber         *secretScrubber
	lastMessageID    string
	lastContent      string
	lastSessionError *sdk.SessionErrorData
}

func (st *turnStreamState) observe(ev sdk.SessionEvent) {
	switch d := ev.Data.(type) {
	case *sdk.AssistantMessageData:
		if d != nil {
			st.mu.Lock()
			if d.MessageID != "" {
				st.lastMessageID = d.MessageID
			}
			st.lastContent = d.Content
			st.mu.Unlock()
		}
	case *sdk.SessionErrorData:
		if d != nil {
			cp := *d
			st.mu.Lock()
			st.lastSessionError = &cp
			st.mu.Unlock()
		}
	}
}

func (st *turnStreamState) forward(ev sdk.SessionEvent, turn *activeTurn) {
	st.observe(ev)
	for _, protoEv := range toProtoSessionEvents(ev, turn, st.telemetry, st.scrubber) {
		isCompaction := protoEv.GetKind() == harnessv2.SessionEventKind_SESSION_EVENT_KIND_COMPACTION_COMPLETED
		if pushErr := turn.emitEvent(protoEv); pushErr != nil {
			if isCompaction {
				st.telemetry.markPendingCompaction()
			}
			turn.cancel()
			return
		}
	}
}

func (st *turnStreamState) classifyTurnError(sendErr error) *harnessv2.ErrorDetail {
	var modelErr *modelCallError
	if errors.As(sendErr, &modelErr) {
		return classifyError(sendErr)
	}
	st.mu.Lock()
	sessErrData := st.lastSessionError
	st.mu.Unlock()
	if sessErrData != nil {
		return classifySessionErrorData(sessErrData)
	}
	return classifyError(sendErr)
}

func (st *turnStreamState) finalMessage(finalEv *sdk.SessionEvent) (string, string) {
	st.mu.Lock()
	msgID := st.lastMessageID
	content := st.lastContent
	st.mu.Unlock()
	if finalEv != nil {
		if d, ok := finalEv.Data.(*sdk.AssistantMessageData); ok && d != nil {
			if d.MessageID != "" {
				msgID = d.MessageID
			}
			content = d.Content
		}
	}
	return sanitizeUTF8(msgID), sanitizeUTF8(content)
}

// AbortTurn immediately aborts the active turn without acquiring RunTurn's turnMu.
func (s *Server) AbortTurn(ctx context.Context, req *harnessv2.AbortTurnRequest) (*harnessv2.AbortTurnResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	managed, ok := s.getSession(req.GetSessionId())
	if !ok {
		return &harnessv2.AbortTurnResponse{
			Error: &harnessv2.ErrorDetail{
				Category:       harnessv2.ErrorCategory_ERROR_CATEGORY_SESSION_NOT_FOUND,
				HttpStatusCode: 404,
				Message:        fmt.Sprintf("session %q not found", req.GetSessionId()),
			},
		}, nil
	}

	turn := managed.currentTurn()
	if req.GetTurnId() != "" {
		if turn == nil || turn.turnID != req.GetTurnId() {
			return &harnessv2.AbortTurnResponse{}, nil
		}
	}
	if turn != nil {
		turn.cancel()
	}

	sdkSess := managed.currentSDK()
	if sdkSess == nil {
		return &harnessv2.AbortTurnResponse{}, nil
	}
	if err := sdkSess.Abort(ctx); err != nil {
		return &harnessv2.AbortTurnResponse{Error: classifyError(err)}, nil
	}
	return &harnessv2.AbortTurnResponse{}, nil
}

// ResumeSession reconnects the stored session ID after retiring the current SDK handle. A
// transient failure (e.g. "failed to disconnect session: unknown error" leaving a dead stdio
// pipe behind) rebuilds the SDK client once and retries, so a poisoned handle never wedges the
// session permanently. The session itself is never silently re-created here: a missing session
// surfaces as ERROR_CATEGORY_SESSION_NOT_FOUND.
func (s *Server) ResumeSession(ctx context.Context, req *harnessv2.ResumeSessionRequest) (*harnessv2.ResumeSessionResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	managed, ok := s.getSession(req.GetSessionId())
	if !ok {
		return &harnessv2.ResumeSessionResponse{
			Error: &harnessv2.ErrorDetail{
				Category:       harnessv2.ErrorCategory_ERROR_CATEGORY_SESSION_NOT_FOUND,
				HttpStatusCode: 404,
				Message:        fmt.Sprintf("session %q not found", req.GetSessionId()),
			},
		}, nil
	}

	if cur := managed.currentSDK(); cur != nil {
		managed.detachSDKListener()
		if err := boundedSDKCall("disconnect", s.sdkStopTimeout(), cur.Disconnect); err != nil {
			log.Printf("copilot harness: warning: disconnect of session %q during resume failed (ignored): %v", managed.id, err)
		}
		// Drop the retired handle regardless of the disconnect outcome so a partially closed SDK
		// session can never be reused by a later retry.
		managed.replaceSDK(nil)
	}

	client := managed.currentClient()
	if client == nil {
		return &harnessv2.ResumeSessionResponse{Error: &harnessv2.ErrorDetail{
			Category: harnessv2.ErrorCategory_ERROR_CATEGORY_INTERNAL,
			Message:  fmt.Sprintf("session %q has no sdk client", managed.id),
		}}, nil
	}

	resumed, err := client.ResumeSession(ctx, managed.id, cloneResumeSessionConfig(managed.resumeCfg))
	if err == nil {
		managed.replaceSDK(resumed)
		return &harnessv2.ResumeSessionResponse{}, nil
	}
	if !isResumeRebuildable(err) {
		return &harnessv2.ResumeSessionResponse{Error: classifyError(err)}, nil
	}

	if stopErr := boundedSDKCall("stop", s.sdkStopTimeout(), client.Stop); stopErr != nil {
		log.Printf("copilot harness: warning: stopping stale sdk client for session %q failed (ignored): %v", managed.id, stopErr)
	}
	fresh, buildErr := s.clientFactory(managed.cliPath, slices.Clone(managed.childEnv))
	if buildErr != nil {
		return &harnessv2.ResumeSessionResponse{Error: classifyError(buildErr)}, nil
	}
	if startErr := fresh.Start(ctx); startErr != nil {
		_ = boundedSDKCall("stop", s.sdkStopTimeout(), fresh.Stop)
		return &harnessv2.ResumeSessionResponse{Error: classifyError(startErr)}, nil
	}
	managed.replaceClient(fresh)

	resumed, retryErr := fresh.ResumeSession(ctx, managed.id, cloneResumeSessionConfig(managed.resumeCfg))
	if retryErr != nil {
		return &harnessv2.ResumeSessionResponse{Error: classifyError(retryErr)}, nil
	}
	managed.replaceSDK(resumed)
	return &harnessv2.ResumeSessionResponse{}, nil
}

// isResumeRebuildable reports whether a failed ResumeSession warrants rebuilding the SDK client.
// Permanent failure categories and a genuinely missing session are final; everything else may be
// caused by a dead stdio pipe or exited child process.
func isResumeRebuildable(err error) bool {
	detail := classifyError(err)
	if detail == nil {
		return false
	}
	switch detail.Category {
	case harnessv2.ErrorCategory_ERROR_CATEGORY_AUTHENTICATION,
		harnessv2.ErrorCategory_ERROR_CATEGORY_AUTHORIZATION,
		harnessv2.ErrorCategory_ERROR_CATEGORY_QUOTA,
		harnessv2.ErrorCategory_ERROR_CATEGORY_CONTEXT_LIMIT,
		harnessv2.ErrorCategory_ERROR_CATEGORY_UNSUPPORTED_CAPABILITY,
		harnessv2.ErrorCategory_ERROR_CATEGORY_SESSION_NOT_FOUND:
		return false
	default:
		return true
	}
}

// ReadMCPResource reads a declared resource from an attached MCP server.
func (s *Server) ReadMCPResource(ctx context.Context, req *harnessv2.ReadMCPResourceRequest) (*harnessv2.ReadMCPResourceResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	managed, ok := s.getSession(req.GetSessionId())
	if !ok {
		return &harnessv2.ReadMCPResourceResponse{
			Error: &harnessv2.ErrorDetail{
				Category:       harnessv2.ErrorCategory_ERROR_CATEGORY_SESSION_NOT_FOUND,
				HttpStatusCode: 404,
				Message:        fmt.Sprintf("session %q not found", req.GetSessionId()),
			},
		}, nil
	}
	sdkSess := managed.currentSDK()
	if sdkSess == nil {
		return &harnessv2.ReadMCPResourceResponse{
			Error: &harnessv2.ErrorDetail{
				Category: harnessv2.ErrorCategory_ERROR_CATEGORY_TRANSIENT,
				Message:  "session is unavailable",
			},
		}, nil
	}

	contents, err := sdkSess.ReadMCPResource(ctx, req.GetServerName(), req.GetUri())
	if err != nil {
		return &harnessv2.ReadMCPResourceResponse{Error: classifyError(err)}, nil
	}
	return &harnessv2.ReadMCPResourceResponse{Contents: sanitizeMCPResourceContents(contents)}, nil
}

// CloseSession disconnects the Copilot SDK session and stops the underlying client process.
func (s *Server) CloseSession(_ context.Context, req *harnessv2.CloseSessionRequest) (*harnessv2.CloseSessionResponse, error) {
	managed, ok := s.deleteSession(req.GetSessionId())
	if !ok {
		return &harnessv2.CloseSessionResponse{}, nil
	}

	if err := cleanupManagedSession(managed, s.sdkStopTimeout()); err != nil {
		return &harnessv2.CloseSessionResponse{Error: classifyError(err)}, nil
	}
	return &harnessv2.CloseSessionResponse{}, nil
}

func (s *Server) sdkStopTimeout() time.Duration {
	if s.stopTimeout > 0 {
		return s.stopTimeout
	}
	return defaultSDKStopTimeout
}

func cleanupManagedSession(managed *managedSession, timeout time.Duration) error {
	if managed == nil {
		return nil
	}
	if turn := managed.currentTurn(); turn != nil {
		turn.cancel()
	}
	managed.detachSDKListener()
	if timeout <= 0 {
		timeout = defaultSDKStopTimeout
	}

	var errs []error
	if cur := managed.currentSDK(); cur != nil {
		if err := boundedSDKCall("disconnect", timeout, cur.Disconnect); err != nil {
			errs = append(errs, err)
		}
		managed.replaceSDK(nil)
	}
	if client := managed.currentClient(); client != nil {
		if err := boundedSDKCall("stop", timeout, client.Stop); err != nil {
			errs = append(errs, err)
		}
	}
	if managed.endpoint != nil {
		_ = managed.endpoint.Close()
	}
	return errors.Join(errs...)
}

// boundedSDKCall runs fn in its own goroutine and returns as soon as fn completes or the timeout
// elapses, whichever comes first. A hung SDK call can therefore never block CloseSession; the
// abandoned goroutine writes to a buffered channel that never blocks, so it exits cleanly once the
// underlying call returns.
func boundedSDKCall(op string, timeout time.Duration, fn func() error) error {
	done := make(chan error, 1)
	go func() {
		done <- fn()
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-timer.C:
		return fmt.Errorf("copilot sdk %s timed out after %s", op, timeout)
	}
}

func (s *Server) storeSession(m *managedSession) {
	s.mu.Lock()
	prev := s.sessions[m.id]
	s.sessions[m.id] = m
	s.mu.Unlock()
	if prev != nil && prev != m {
		_ = cleanupManagedSession(prev, s.sdkStopTimeout())
	}
}

func (s *Server) getSession(id string) (*managedSession, bool) {
	s.mu.RLock()
	m, ok := s.sessions[id]
	s.mu.RUnlock()
	return m, ok
}

func (s *Server) deleteSession(id string) (*managedSession, bool) {
	s.mu.Lock()
	m, ok := s.sessions[id]
	if ok {
		delete(s.sessions, id)
	}
	s.mu.Unlock()
	return m, ok
}

// EnsureCopilotHome ensures COPILOT_HOME is set to a writable directory in the
// plugin host process so copilot-sdk/go embeddedcli extracts runtime binaries into
// <COPILOT_HOME>/cache/copilot-sdk rather than a non-existent or read-only dir.
func EnsureCopilotHome() string {
	home := strings.TrimSpace(os.Getenv("COPILOT_HOME"))
	if home == "" {
		home = filepath.Join(os.TempDir(), "sofa-copilot")
		_ = os.Setenv("COPILOT_HOME", home)
	}
	_ = os.MkdirAll(home, 0o700) //nolint:gosec // G703: home is operator-configured COPILOT_HOME or the managed temp dir
	return home
}

func envValue(env []string, key string) string {
	prefix := key + "="
	for i := len(env) - 1; i >= 0; i-- {
		if strings.HasPrefix(env[i], prefix) {
			return env[i][len(prefix):]
		}
	}
	return ""
}

func (s *Server) resolveCLIPath(optionsJSON []byte) (string, error) {
	var opts struct {
		CLIPath    string `json:"cli_path"`
		UsePathCLI bool   `json:"use_path_cli"`
	}
	if len(optionsJSON) > 0 {
		_ = json.Unmarshal(optionsJSON, &opts)
	}
	if trimmed := strings.TrimSpace(opts.CLIPath); trimmed != "" {
		return trimmed, nil
	}

	if s.execPath != nil {
		if exePath, err := s.execPath(); err == nil && strings.TrimSpace(exePath) != "" {
			bundled := filepath.Join(filepath.Dir(exePath), "bin", "copilot")
			if info, statErr := os.Stat(bundled); statErr == nil && !info.IsDir() {
				return bundled, nil
			}
		}
	}

	if opts.UsePathCLI {
		if s.lookPath != nil {
			if found, err := s.lookPath("copilot"); err == nil && strings.TrimSpace(found) != "" {
				return strings.TrimSpace(found), nil
			}
		}
		return "", errors.New("copilot CLI binary not found on PATH (use_path_cli=true)")
	}

	return "", nil
}

func buildChildEnv(baseEnv []string, harnessEnv map[string]string) []string {
	merged := make(map[string]string, len(baseEnv)+len(harnessEnv))
	order := make([]string, 0, len(baseEnv)+len(harnessEnv))

	for _, entry := range baseEnv {
		k, v, ok := strings.Cut(entry, "=")
		if !ok || k == "" {
			continue
		}
		if k == nibsdk.Handshake.MagicCookieKey || strings.HasPrefix(k, "PLUGIN_") {
			continue
		}
		if _, exists := merged[k]; !exists {
			order = append(order, k)
		}
		merged[k] = v
	}

	if len(harnessEnv) > 0 {
		keys := make([]string, 0, len(harnessEnv))
		for k := range harnessEnv {
			if k != "" {
				keys = append(keys, k)
			}
		}
		slices.Sort(keys)
		for _, k := range keys {
			if _, exists := merged[k]; !exists {
				order = append(order, k)
			}
			merged[k] = harnessEnv[k]
		}
	}

	out := make([]string, 0, len(order))
	for _, k := range order {
		out = append(out, k+"="+merged[k])
	}
	return out
}

func buildProviderConfig(p *harnessv2.ProviderConfig, profile, model string) (*sdk.ProviderConfig, *harnessv2.ErrorDetail) {
	if p == nil {
		return nil, nil
	}
	providerType := strings.ToLower(strings.TrimSpace(p.GetType()))
	switch providerType {
	case "openai", "azure", "anthropic":
	default:
		return nil, &harnessv2.ErrorDetail{
			Category:       harnessv2.ErrorCategory_ERROR_CATEGORY_UNSUPPORTED_CAPABILITY,
			HttpStatusCode: 400,
			Message:        fmt.Sprintf("unsupported provider type %q", p.GetType()),
		}
	}

	modelID := p.GetModelId()
	if modelID == "" {
		modelID = profile
	}
	wireModel := p.GetWireModel()
	if wireModel == "" {
		wireModel = model
	}

	out := &sdk.ProviderConfig{
		Type:        providerType,
		BaseURL:     p.GetBaseUrl(),
		WireAPI:     strings.ToLower(strings.TrimSpace(p.GetWireApi())),
		Transport:   strings.ToLower(strings.TrimSpace(p.GetTransport())),
		Headers:     maps.Clone(p.GetHeaders()),
		ModelID:     modelID,
		WireModel:   wireModel,
		APIKey:      p.GetApiKey(),
		BearerToken: p.GetBearerToken(),
	}
	return out, nil
}

func filterEnabledSkills(skillDirs, skills, disabled []string) ([]string, []string) {
	disabledSet, normalizedDisabled := normalizeDisabledSkills(disabled)
	hasExistingDir, enabledByEffective, enabledByEntry := scanEnabledSkills(skillDirs, disabledSet)
	filtered := filterSkillNames(skills, disabledSet, hasExistingDir, enabledByEffective, enabledByEntry)
	return filtered, normalizedDisabled
}

func normalizeDisabledSkills(disabled []string) (map[string]struct{}, []string) {
	disabledSet := make(map[string]struct{}, len(disabled))
	var normalizedDisabled []string
	if disabled != nil {
		normalizedDisabled = make([]string, 0, len(disabled))
	}
	for _, raw := range disabled {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		if _, dup := disabledSet[trimmed]; dup {
			continue
		}
		disabledSet[trimmed] = struct{}{}
		normalizedDisabled = append(normalizedDisabled, trimmed)
	}
	return disabledSet, normalizedDisabled
}

func scanEnabledSkills(skillDirs []string, disabledSet map[string]struct{}) (bool, map[string]string, map[string]string) {
	hasExistingDir := false
	enabledByEffective := make(map[string]string)
	enabledByEntry := make(map[string]string)
	for _, rawDir := range skillDirs {
		dir := strings.TrimSpace(rawDir)
		if dir == "" {
			continue
		}
		info, err := os.Stat(dir)
		if err != nil || !info.IsDir() {
			continue
		}
		hasExistingDir = true
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, ent := range entries {
			if ent.Type()&os.ModeSymlink != 0 || !ent.IsDir() {
				continue
			}
			recordEnabledSkill(dir, ent.Name(), disabledSet, enabledByEffective, enabledByEntry)
		}
	}
	return hasExistingDir, enabledByEffective, enabledByEntry
}

func recordEnabledSkill(dir, entryName string, disabledSet map[string]struct{}, enabledByEffective, enabledByEntry map[string]string) {
	skillMDPath := filepath.Join(dir, entryName, "SKILL.md")
	mdInfo, mdErr := os.Lstat(skillMDPath)
	if mdErr != nil || mdInfo.Mode()&os.ModeSymlink != 0 || !mdInfo.Mode().IsRegular() {
		return
	}
	mdBytes, readErr := os.ReadFile(skillMDPath) //nolint:gosec // G304: skillMDPath is a regular non-symlink file under the managed skills dir
	if readErr != nil {
		return
	}
	effName := parseSkillFrontmatterName(string(mdBytes), entryName)
	if _, isDisabled := disabledSet[effName]; isDisabled {
		return
	}
	if _, isDisabled := disabledSet[entryName]; isDisabled {
		return
	}
	if _, exists := enabledByEffective[effName]; !exists {
		enabledByEffective[effName] = effName
	}
	if _, exists := enabledByEntry[entryName]; !exists {
		enabledByEntry[entryName] = effName
	}
}

func filterSkillNames(skills []string, disabledSet map[string]struct{}, hasExistingDir bool, enabledByEffective, enabledByEntry map[string]string) []string {
	var filteredSkills []string
	seen := make(map[string]struct{}, len(skills))
	for _, raw := range skills {
		resolved, ok := resolveEnabledSkill(raw, disabledSet, hasExistingDir, enabledByEffective, enabledByEntry)
		if !ok {
			continue
		}
		if _, dup := seen[resolved]; dup {
			continue
		}
		seen[resolved] = struct{}{}
		filteredSkills = append(filteredSkills, resolved)
	}
	return filteredSkills
}

func resolveEnabledSkill(raw string, disabledSet map[string]struct{}, hasExistingDir bool, enabledByEffective, enabledByEntry map[string]string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false
	}
	if _, isDisabled := disabledSet[trimmed]; isDisabled {
		return "", false
	}
	resolved := trimmed
	if hasExistingDir {
		if matched, ok := enabledByEffective[trimmed]; ok {
			resolved = matched
		} else if matched, ok := enabledByEntry[trimmed]; ok {
			resolved = matched
		} else {
			return "", false
		}
		if _, isDisabled := disabledSet[resolved]; isDisabled {
			return "", false
		}
	}
	return resolved, true
}

func parseSkillFrontmatterName(content, fallbackDirName string) string {
	normalized := strings.ReplaceAll(content, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	if !strings.HasPrefix(normalized, "---\n") {
		return fallbackDirName
	}
	rest := normalized[len("---\n"):]
	endIdx := strings.Index(rest, "\n---")
	if endIdx < 0 {
		return fallbackDirName
	}
	after := rest[endIdx+len("\n---"):]
	if after != "" && !strings.HasPrefix(after, "\n") {
		return fallbackDirName
	}
	block := rest[:endIdx]
	for _, line := range strings.Split(block, "\n") {
		if !strings.HasPrefix(line, "name:") {
			continue
		}
		val := strings.TrimSpace(strings.TrimPrefix(line, "name:"))
		if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) {
			val = val[1 : len(val)-1]
		}
		val = strings.TrimSpace(val)
		if val != "" {
			return val
		}
	}
	return fallbackDirName
}

func buildToolFilter(f *harnessv2.ToolFilter) []string {
	if f == nil || !f.GetConfigured() {
		return nil
	}
	if len(f.GetNames()) == 0 {
		return []string{}
	}
	return slices.Clone(f.GetNames())
}

func buildMCPServers(servers []*harnessv2.MCPServerConfig) (map[string]sdk.MCPServerConfig, error) {
	if len(servers) == 0 {
		return nil, nil
	}
	result := make(map[string]sdk.MCPServerConfig, len(servers))
	for _, srv := range servers {
		if srv == nil || srv.GetName() == "" {
			return nil, errors.New("mcp server name is required")
		}
		if _, exists := result[srv.GetName()]; exists {
			return nil, fmt.Errorf("duplicate mcp server %q", srv.GetName())
		}
		tools := slices.Clone(srv.GetTools())
		if tools == nil {
			tools = []string{}
		}
		timeout := int(srv.GetTimeoutMs())

		switch t := srv.GetTransport().(type) {
		case *harnessv2.MCPServerConfig_Http:
			if t.Http == nil {
				return nil, fmt.Errorf("mcp server %q http transport is nil", srv.GetName())
			}
			result[srv.GetName()] = sdk.MCPHTTPServerConfig{
				URL:     t.Http.GetUrl(),
				Headers: maps.Clone(t.Http.GetHeaders()),
				Tools:   tools,
				Timeout: timeout,
			}
		case *harnessv2.MCPServerConfig_Stdio:
			if t.Stdio == nil {
				return nil, fmt.Errorf("mcp server %q stdio transport is nil", srv.GetName())
			}
			result[srv.GetName()] = sdk.MCPStdioServerConfig{
				Command:          t.Stdio.GetCommand(),
				Args:             slices.Clone(t.Stdio.GetArgs()),
				Env:              maps.Clone(t.Stdio.GetEnv()),
				WorkingDirectory: t.Stdio.GetWorkingDirectory(),
				Tools:            tools,
				Timeout:          timeout,
			}
		default:
			return nil, fmt.Errorf("mcp server %q has unsupported transport", srv.GetName())
		}
	}
	return result, nil
}

func buildHostSDKTools(specs []*harnessv2.HostToolSpec, managed *managedSession) ([]sdk.Tool, error) {
	if len(specs) == 0 {
		return nil, nil
	}
	tools := make([]sdk.Tool, 0, len(specs))
	for _, spec := range specs {
		if spec == nil || spec.GetName() == "" {
			return nil, errors.New("host tool name is required")
		}
		var params map[string]any
		if len(spec.GetParametersJsonSchema()) > 0 {
			if err := json.Unmarshal(spec.GetParametersJsonSchema(), &params); err != nil {
				return nil, fmt.Errorf("unmarshal host tool %q parameters schema: %w", spec.GetName(), err)
			}
		}
		toolName := spec.GetName()
		tools = append(tools, sdk.Tool{
			Name:        toolName,
			Description: spec.GetDescription(),
			Parameters:  params,
			Handler:     managed.makeHostToolHandler(toolName),
		})
	}
	return tools, nil
}

func (m *managedSession) makeHostToolHandler(toolName string) sdk.ToolHandler {
	return func(invocation sdk.ToolInvocation) (sdk.ToolResult, error) {
		turn := m.currentTurn()
		if turn == nil {
			return sdk.ToolResult{}, fmt.Errorf("no active RunTurn for host tool %q", toolName)
		}

		toolCallID := sanitizeUTF8(invocation.ToolCallID)
		var argsBytes []byte
		if invocation.Arguments != nil {
			encoded, err := json.Marshal(invocation.Arguments)
			if err != nil {
				return sdk.ToolResult{}, fmt.Errorf("marshal arguments for host tool %q: %w", toolName, err)
			}
			argsBytes = encoded
		}

		ctx := invocation.TraceContext
		if ctx == nil {
			ctx = turn.ctx
		}
		resp, err := turn.forwarder.InvokeHostTool(ctx, &harnessv2.InvokeHostToolRequest{
			ToolCallId:    toolCallID,
			ToolName:      sanitizeUTF8(toolName),
			ArgumentsJson: argsBytes,
		})
		if err != nil {
			return sdk.ToolResult{}, err
		}
		if resp == nil {
			return sdk.ToolResult{}, errors.New("received empty host tool response")
		}
		resultType := "success"
		if resp.GetResultType() == harnessv2.HostToolResultType_HOST_TOOL_RESULT_TYPE_FAILURE {
			resultType = "failure"
		}
		out := sdk.ToolResult{
			TextResultForLLM: resp.GetTextResultForLlm(),
			ResultType:       resultType,
		}
		if resp.GetHandlerError() != "" {
			out.Error = resp.GetHandlerError()
		}
		return out, nil
	}
}

func (m *managedSession) buildSessionHooks() *sdk.SessionHooks {
	return &sdk.SessionHooks{
		OnPreToolUse: func(input sdk.PreToolUseHookInput, _ sdk.HookInvocation) (*sdk.PreToolUseHookOutput, error) {
			return m.handlePreToolUse(input)
		},
		OnPostToolUse: func(input sdk.PostToolUseHookInput, _ sdk.HookInvocation) (*sdk.PostToolUseHookOutput, error) {
			return m.handlePostToolUse(input)
		},
		OnPostToolUseFailure: func(input sdk.PostToolUseFailureHookInput, _ sdk.HookInvocation) (*sdk.PostToolUseFailureHookOutput, error) {
			return m.handlePostToolUseFailure(input)
		},
	}
}

func (m *managedSession) isHostToolName(toolName string) bool {
	trimmed := strings.TrimSpace(toolName)
	if trimmed == "" || m == nil {
		return false
	}
	if _, ok := m.hostToolNames[trimmed]; ok {
		return true
	}
	stripped, ok := m.hostToolNamespace.StripHostTool(trimmed)
	if !ok {
		return false
	}
	_, configured := m.hostToolNames[stripped]
	return configured
}

func (m *managedSession) subagentIDFor(sessionID string) string {
	trimmed := strings.TrimSpace(sessionID)
	if trimmed == "" || trimmed == m.id {
		return ""
	}
	return sanitizeUTF8(trimmed)
}

func (m *managedSession) handlePreToolUse(input sdk.PreToolUseHookInput) (*sdk.PreToolUseHookOutput, error) {
	if m.isHostToolName(input.ToolName) {
		return &sdk.PreToolUseHookOutput{PermissionDecision: "allow"}, nil
	}
	turn := m.currentTurn()
	if turn == nil {
		return &sdk.PreToolUseHookOutput{PermissionDecision: "allow"}, nil
	}

	argsBytes, err := m.marshalToolArgs(input.ToolName, input.ToolArgs)
	if err != nil {
		return nil, err
	}
	category, commandPreview := classifyCopilotTool(input.ToolName, argsBytes)
	decision, err := turn.forwarder.ObservePreTool(turn.ctx, &harnessv2.PreToolUseRequest{
		ToolCallId:     "",
		ToolName:       sanitizeUTF8(input.ToolName),
		ArgumentsJson:  argsBytes,
		ToolCategory:   category,
		CommandPreview: sanitizeUTF8(commandPreview),
		Channel:        harnessv2.ObservationChannel_OBSERVATION_CHANNEL_HOOK,
		SubagentId:     m.subagentIDFor(input.SessionID),
	})
	if err != nil {
		return nil, err
	}
	if decision == nil {
		return nil, errors.New("expected PreToolUseDecision frame")
	}
	if !decision.GetAllow() {
		return &sdk.PreToolUseHookOutput{
			PermissionDecision:       "deny",
			PermissionDecisionReason: denyReasonWithContext(decision),
		}, nil
	}
	var modifiedArgs any
	if len(decision.GetModifiedArgumentsJson()) > 0 {
		if err := json.Unmarshal(decision.GetModifiedArgumentsJson(), &modifiedArgs); err != nil {
			return nil, fmt.Errorf("unmarshal modified_arguments_json: %w", err)
		}
	}
	out := &sdk.PreToolUseHookOutput{
		PermissionDecision: "allow",
		AdditionalContext:  decision.GetAdditionalContext(),
	}
	if modifiedArgs != nil {
		out.ModifiedArgs = modifiedArgs
	}
	return out, nil
}

func denyReasonWithContext(dec *harnessv2.PreToolUseDecision) string {
	reason := dec.GetDenyReason()
	additional := dec.GetAdditionalContext()
	if additional == "" || strings.Contains(reason, additional) {
		return reason
	}
	if reason == "" {
		return additional
	}
	return reason + "\n\n" + additional
}

func (m *managedSession) handlePostToolUse(input sdk.PostToolUseHookInput) (*sdk.PostToolUseHookOutput, error) {
	if m.isHostToolName(input.ToolName) {
		return &sdk.PostToolUseHookOutput{}, nil
	}
	hookInput := postToolUseHookInput{
		sessionID: input.SessionID,
		toolName:  input.ToolName,
		toolArgs:  input.ToolArgs,
		succeeded: true,
	}
	if exitCode, ok := extractToolExitCode(input.ToolResult); ok {
		hookInput.exitCode = exitCode
		hookInput.hasExitCode = true
		hookInput.succeeded = exitCode == 0
	}
	additionalContext, err := m.sendPostToolUse(hookInput)
	if err != nil {
		return nil, err
	}
	return &sdk.PostToolUseHookOutput{AdditionalContext: additionalContext}, nil
}

func (m *managedSession) handlePostToolUseFailure(input sdk.PostToolUseFailureHookInput) (*sdk.PostToolUseFailureHookOutput, error) {
	if m.isHostToolName(input.ToolName) {
		return &sdk.PostToolUseFailureHookOutput{}, nil
	}
	additionalContext, err := m.sendPostToolUse(postToolUseHookInput{
		sessionID: input.SessionID,
		toolName:  input.ToolName,
		toolArgs:  input.ToolArgs,
		succeeded: false,
		errorMsg:  input.Error,
	})
	if err != nil {
		return nil, err
	}
	return &sdk.PostToolUseFailureHookOutput{AdditionalContext: additionalContext}, nil
}

type postToolUseHookInput struct {
	sessionID   string
	toolName    string
	toolArgs    any
	succeeded   bool
	errorMsg    string
	exitCode    int32
	hasExitCode bool
}

func (m *managedSession) sendPostToolUse(input postToolUseHookInput) (string, error) {
	turn := m.currentTurn()
	if turn == nil {
		return "", nil
	}
	argsBytes, err := m.marshalToolArgs(input.toolName, input.toolArgs)
	if err != nil {
		return "", err
	}
	_, commandPreview := classifyCopilotTool(input.toolName, argsBytes)
	ack, err := turn.forwarder.ObservePostTool(turn.ctx, &harnessv2.PostToolUseRequest{
		ToolCallId:     "",
		ToolName:       sanitizeUTF8(input.toolName),
		Succeeded:      input.succeeded,
		ErrorMessage:   sanitizeUTF8(input.errorMsg),
		CommandPreview: sanitizeUTF8(commandPreview),
		ExitCode:       input.exitCode,
		HasExitCode:    input.hasExitCode,
		Channel:        harnessv2.ObservationChannel_OBSERVATION_CHANNEL_HOOK,
		SubagentId:     m.subagentIDFor(input.sessionID),
		ArgumentsJson:  argsBytes,
	})
	if err != nil {
		return "", err
	}
	if ack == nil {
		return "", errors.New("expected PostToolUseAck frame")
	}
	return ack.GetAdditionalContext(), nil
}

func buildResumeSessionConfig(cfg *sdk.SessionConfig) *sdk.ResumeSessionConfig {
	return &sdk.ResumeSessionConfig{
		Model:                  cfg.Model,
		Tools:                  slices.Clone(cfg.Tools),
		SystemMessage:          cfg.SystemMessage,
		AvailableTools:         cloneToolFilterSlice(cfg.AvailableTools),
		ExcludedTools:          cloneToolFilterSlice(cfg.ExcludedTools),
		Provider:               cfg.Provider,
		ReasoningEffort:        cfg.ReasoningEffort,
		OnPermissionRequest:    cfg.OnPermissionRequest,
		Hooks:                  cfg.Hooks,
		MCPServers:             cloneMCPServers(cfg.MCPServers),
		WorkingDirectory:       cfg.WorkingDirectory,
		ConfigDirectory:        cfg.ConfigDirectory,
		EnableSkills:           cfg.EnableSkills,
		Streaming:              cfg.Streaming,
		CustomAgents:           slices.Clone(cfg.CustomAgents),
		Agent:                  cfg.Agent,
		SkillDirectories:       slices.Clone(cfg.SkillDirectories),
		DisabledSkills:         slices.Clone(cfg.DisabledSkills),
		ContinuePendingWork:    sdk.Bool(false),
		EnableSessionStore:     sdk.Bool(false),
		SkipEmbeddingRetrieval: sdk.Bool(true),
		LargeOutput:            &sdk.LargeToolOutputConfig{Enabled: sdk.Bool(false)},
	}
}

func cloneResumeSessionConfig(cfg *sdk.ResumeSessionConfig) *sdk.ResumeSessionConfig {
	if cfg == nil {
		return nil
	}
	clone := *cfg
	clone.Tools = slices.Clone(cfg.Tools)
	clone.AvailableTools = cloneToolFilterSlice(cfg.AvailableTools)
	clone.ExcludedTools = cloneToolFilterSlice(cfg.ExcludedTools)
	clone.CustomAgents = slices.Clone(cfg.CustomAgents)
	clone.SkillDirectories = slices.Clone(cfg.SkillDirectories)
	clone.DisabledSkills = slices.Clone(cfg.DisabledSkills)
	clone.MCPServers = cloneMCPServers(cfg.MCPServers)
	return &clone
}

func cloneToolFilterSlice(in []string) []string {
	if in == nil {
		return nil
	}
	if len(in) == 0 {
		return []string{}
	}
	return slices.Clone(in)
}

func cloneMCPServers(src map[string]sdk.MCPServerConfig) map[string]sdk.MCPServerConfig {
	if src == nil {
		return nil
	}
	out := make(map[string]sdk.MCPServerConfig, len(src))
	for name, srv := range src {
		switch cfg := srv.(type) {
		case sdk.MCPHTTPServerConfig:
			cfg.Tools = slices.Clone(cfg.Tools)
			cfg.Headers = maps.Clone(cfg.Headers)
			out[name] = cfg
		case sdk.MCPStdioServerConfig:
			cfg.Tools = slices.Clone(cfg.Tools)
			cfg.Args = slices.Clone(cfg.Args)
			cfg.Env = maps.Clone(cfg.Env)
			out[name] = cfg
		default:
			out[name] = srv
		}
	}
	return out
}

func toProtoSessionEvents(ev sdk.SessionEvent, turn *activeTurn, tel *copilotTelemetry, scrubber *secretScrubber) []*harnessv2.SessionEvent {
	if ev.Data == nil {
		return nil
	}

	out := &harnessv2.SessionEvent{
		EventId:           sanitizeUTF8(ev.ID),
		TimestampUnixNano: sessionEventTimestamp(ev),
	}
	// Warning events may contain provider diagnostics (message, retry reason,
	// headers) in their SDK data. The text is scrubbed below, so omit the raw
	// SDK payload rather than forwarding the unscrubbed original to the host.
	if !isScrubbedWarningData(ev.Data) {
		if raw, err := json.Marshal(ev); err == nil {
			out.RawSdkEventJson = raw
		}
	}
	return fillProtoSessionEvent(out, ev, turn, tel, scrubber)
}

func isScrubbedWarningData(data sdk.SessionEventData) bool {
	switch data.(type) {
	case *sdk.SessionWarningData, *sdk.AssistantTurnRetryData, *sdk.SessionErrorData:
		return true
	default:
		return false
	}
}

func sessionEventTimestamp(ev sdk.SessionEvent) int64 {
	ts := ev.Timestamp.UnixNano()
	if ev.Timestamp.IsZero() {
		ts = time.Now().UnixNano()
	}
	return ts
}

func fillProtoSessionEvent(out *harnessv2.SessionEvent, ev sdk.SessionEvent, turn *activeTurn, tel *copilotTelemetry, scrubber *secretScrubber) []*harnessv2.SessionEvent {
	isSubagent := tel.observeEvent(ev, out.GetRawSdkEventJson())
	if fillCoreSessionEvent(out, ev, turn, scrubber, isSubagent) {
		if pressure := tel.assistantUsageContextPressure(ev, isSubagent); pressure != nil {
			return []*harnessv2.SessionEvent{out, derivedContextPressureEvent(out, pressure)}
		}
		return []*harnessv2.SessionEvent{out}
	}
	if pressure := tel.sessionUsageContextPressure(ev, isSubagent); pressure != nil {
		out.Kind = harnessv2.SessionEventKind_SESSION_EVENT_KIND_CONTEXT_PRESSURE
		out.ContextPressure = pressure
		return []*harnessv2.SessionEvent{out}
	}
	return nil
}

// assistantTurnStartIsSubagent uses event-specific SDK attribution rather than
// the active-subagent usage heuristic, so a main-session model step is never
// dropped while a background child is running.
func assistantTurnStartIsSubagent(ev sdk.SessionEvent, d *sdk.AssistantTurnStartData) bool {
	if isExplicitSubagentEvent(ev) {
		return true
	}
	return d != nil && d.ParentToolCallID != nil && strings.TrimSpace(*d.ParentToolCallID) != ""
}

func fillCoreSessionEvent(out *harnessv2.SessionEvent, ev sdk.SessionEvent, turn *activeTurn, scrubber *secretScrubber, isSubagent bool) bool {
	switch d := ev.Data.(type) {
	case *sdk.AssistantTurnStartData:
		if assistantTurnStartIsSubagent(ev, d) {
			return false
		}
		out.Kind = harnessv2.SessionEventKind_SESSION_EVENT_KIND_MODEL_STEP_STARTED
		if turn != nil {
			out.EventId = fmt.Sprintf("model-step-%d", turn.modelStepSeq.Add(1))
		}
	case *sdk.AssistantMessageDeltaData:
		fillAssistantText(out, harnessv2.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_MESSAGE_DELTA, d.MessageID, d.DeltaContent)
	case *sdk.AssistantMessageData:
		fillAssistantText(out, harnessv2.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_MESSAGE, d.MessageID, d.Content)
	case *sdk.AssistantReasoningDeltaData:
		fillAssistantText(out, harnessv2.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_REASONING_DELTA, d.ReasoningID, d.DeltaContent)
	case *sdk.AssistantReasoningData:
		fillAssistantText(out, harnessv2.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_REASONING, d.ReasoningID, d.Content)
	case *sdk.AssistantUsageData:
		fillAssistantUsage(out, d)
	case *sdk.AssistantToolCallDeltaData:
		fillAssistantToolCallDelta(out, d)
	case *sdk.ToolExecutionStartData:
		fillToolExecutionStart(out, d, scrubber)
	case *sdk.ToolExecutionProgressData:
		fillToolText(out, harnessv2.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_PROGRESS, d.ToolCallID, d.ProgressMessage)
	case *sdk.ToolShellOutputData:
		fillToolText(out, harnessv2.SessionEventKind_SESSION_EVENT_KIND_TOOL_SHELL_OUTPUT, d.ToolCallID, d.Text)
	case *sdk.ToolExecutionPartialResultData:
		fillToolText(out, harnessv2.SessionEventKind_SESSION_EVENT_KIND_TOOL_SHELL_OUTPUT, d.ToolCallID, d.PartialOutput)
	case *sdk.ToolExecutionCompleteData:
		fillToolExecutionComplete(out, d)
	case *sdk.SubagentStartedData:
		fillSubagent(out, harnessv2.SessionEventKind_SESSION_EVENT_KIND_SUBAGENT_STARTED, d.ToolCallID, firstNonEmpty(d.AgentName, d.AgentDisplayName), "")
	case *sdk.SubagentCompletedData:
		fillSubagent(out, harnessv2.SessionEventKind_SESSION_EVENT_KIND_SUBAGENT_COMPLETED, d.ToolCallID, firstNonEmpty(d.AgentName, d.AgentDisplayName), "")
	case *sdk.SubagentFailedData:
		fillSubagent(out, harnessv2.SessionEventKind_SESSION_EVENT_KIND_SUBAGENT_FAILED, d.ToolCallID, firstNonEmpty(d.AgentName, d.AgentDisplayName), d.Error)
	case *sdk.SessionWarningData:
		if d == nil {
			return false
		}
		out.Kind = harnessv2.SessionEventKind_SESSION_EVENT_KIND_SESSION_WARNING
		out.Text = sanitizeUTF8(scrubber.ScrubWarning(d.Message))
	case *sdk.AssistantTurnRetryData:
		if d == nil {
			return false
		}
		out.Kind = harnessv2.SessionEventKind_SESSION_EVENT_KIND_SESSION_WARNING
		out.Text = sanitizeUTF8(scrubber.ScrubWarning(formatAssistantTurnRetryWarning(d)))
	case *sdk.SessionErrorData:
		if d == nil {
			return false
		}
		out.Kind = harnessv2.SessionEventKind_SESSION_EVENT_KIND_SESSION_WARNING
		out.Text = sanitizeUTF8(scrubber.ScrubWarning(formatSessionErrorWarning(d)))
	case *sdk.SessionIdleData:
		out.Kind = harnessv2.SessionEventKind_SESSION_EVENT_KIND_SESSION_IDLE
	case *sdk.SessionCompactionCompleteData:
		if isExplicitSubagentEvent(ev) {
			return false
		}
		out.Kind = harnessv2.SessionEventKind_SESSION_EVENT_KIND_COMPACTION_COMPLETED
	default:
		return false
	}
	return true
}

func formatAssistantTurnRetryWarning(d *sdk.AssistantTurnRetryData) string {
	parts := []string{"assistant turn retry"}
	if d.Reason != nil {
		if reason := strings.TrimSpace(*d.Reason); reason != "" {
			parts = append(parts, "reason="+reason)
		}
	}
	if d.Model != nil {
		if model := strings.TrimSpace(*d.Model); model != "" {
			parts = append(parts, "model="+model)
		}
	}
	if turnID := strings.TrimSpace(d.TurnID); turnID != "" {
		parts = append(parts, "turn="+turnID)
	}
	return strings.Join(parts, " ")
}

func formatSessionErrorWarning(d *sdk.SessionErrorData) string {
	parts := []string{"session error"}
	if errType := strings.TrimSpace(d.ErrorType); errType != "" {
		parts = append(parts, "type="+errType)
	}
	if d.StatusCode != nil {
		parts = append(parts, fmt.Sprintf("status=%d", *d.StatusCode))
	}
	if msg := strings.TrimSpace(d.Message); msg != "" {
		parts = append(parts, msg)
	}
	return strings.Join(parts, " ")
}

func fillAssistantText(out *harnessv2.SessionEvent, kind harnessv2.SessionEventKind, messageID, text string) {
	out.Kind = kind
	out.MessageId = sanitizeUTF8(messageID)
	out.Text = sanitizeUTF8(text)
}

func fillAssistantUsage(out *harnessv2.SessionEvent, d *sdk.AssistantUsageData) {
	out.Kind = harnessv2.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_USAGE
	out.Usage = &harnessv2.TokenUsage{
		Model:            sanitizeUTF8(d.Model),
		InputTokens:      int64Val(d.InputTokens),
		OutputTokens:     int64Val(d.OutputTokens),
		ReasoningTokens:  int64Val(d.ReasoningTokens),
		CacheReadTokens:  int64Val(d.CacheReadTokens),
		CacheWriteTokens: int64Val(d.CacheWriteTokens),
	}
	if d.APICallID != nil {
		out.Usage.ApiCallId = sanitizeUTF8(*d.APICallID)
	}
}

func fillAssistantToolCallDelta(out *harnessv2.SessionEvent, d *sdk.AssistantToolCallDeltaData) {
	out.Kind = harnessv2.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_TOOL_CALL_DELTA
	out.ToolCallId = sanitizeUTF8(d.ToolCallID)
	out.Text = sanitizeUTF8(d.InputDelta)
	if d.ToolName != nil {
		out.ToolName = sanitizeUTF8(*d.ToolName)
	}
}

func fillToolExecutionStart(out *harnessv2.SessionEvent, d *sdk.ToolExecutionStartData, scrubber *secretScrubber) {
	out.Kind = harnessv2.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_START
	out.ToolCallId = sanitizeUTF8(d.ToolCallID)
	out.ToolName = sanitizeUTF8(d.ToolName)
	if d.Arguments != nil {
		if argsJSON, err := json.Marshal(d.Arguments); err == nil {
			argsJSON = scrubber.scrubBytes(argsJSON)
			out.ArgumentsJson = argsJSON
			out.Text = sanitizeUTF8(summarizeToolArguments(d.ToolName, argsJSON))
		}
	}
}

func fillToolText(out *harnessv2.SessionEvent, kind harnessv2.SessionEventKind, toolCallID, text string) {
	out.Kind = kind
	out.ToolCallId = sanitizeUTF8(toolCallID)
	out.Text = sanitizeUTF8(text)
}

func fillToolExecutionComplete(out *harnessv2.SessionEvent, d *sdk.ToolExecutionCompleteData) {
	out.Kind = harnessv2.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_COMPLETE
	out.ToolCallId = sanitizeUTF8(d.ToolCallID)
	out.ResultJson, _ = json.Marshal(d)
	if d.Error != nil {
		out.ErrorMessage = sanitizeUTF8(d.Error.Message)
	}
}

func fillSubagent(out *harnessv2.SessionEvent, kind harnessv2.SessionEventKind, toolCallID, name, errorMessage string) {
	out.Kind = kind
	out.ToolCallId = sanitizeUTF8(toolCallID)
	out.SubagentName = sanitizeUTF8(name)
	out.ErrorMessage = sanitizeUTF8(errorMessage)
}

func int64Val(v *int64) int64 {
	if v == nil {
		return 0
	}
	return *v
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
