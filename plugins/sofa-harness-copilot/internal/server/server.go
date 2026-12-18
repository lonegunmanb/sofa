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
	"time"

	sdk "github.com/github/copilot-sdk/go"
	"github.com/google/uuid"
	"github.com/lonegunmanb/sofa-harness-copilot/internal/thinkingproxy"
	"github.com/lonegunmanb/sofa/pkg/harnessplugin"
	harnessv1 "github.com/lonegunmanb/sofa/pkg/harnessplugin/v1"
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
	harnessv1.UnimplementedAgentHarnessServer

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
	cliPath       string
	childEnv      []string
	sdkMu         sync.RWMutex
	sdk           sdkSession
	resumeCfg     *sdk.ResumeSessionConfig
	hostToolNames map[string]struct{}
	telemetry     *copilotTelemetry
	endpoint      *thinkingproxy.WrappedEndpoint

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
		if err := turn.sendFrame(&harnessv1.PluginTurnFrame{
			Payload: &harnessv1.PluginTurnFrame_Event{Event: pendingCompactionSessionEvent()},
		}); err != nil {
			m.telemetry.markPendingCompaction()
			return err
		}
	}
	m.setActiveTurn(turn)
	return nil
}

const fallbackHookToolCallIDPrefix = "hook-tc-"

type startedToolCall struct {
	toolCallID    string
	toolName      string
	canonicalArgs string
}

type inflightToolCall struct {
	toolCallID    string
	toolName      string
	canonicalArgs []string
}

type activeTurn struct {
	turnID string
	ctx    context.Context
	cancel context.CancelFunc
	stream harnessv1.AgentHarness_RunTurnServer
	state  *turnStreamState

	sendMu    sync.Mutex
	completed bool

	pendingMu            sync.Mutex
	pendingHooks         map[string]chan *harnessv1.HostTurnFrame
	pendingTools         map[string]chan *harnessv1.InvokeHostToolResponse
	pendingStarts        []startedToolCall
	inflightTools        []inflightToolCall
	skippedSubagentIDs   map[string]struct{}
	skippedSubagentReads map[string]int
	toolNames            map[string]string
}

func newActiveTurn(ctx context.Context, turnID string, stream harnessv1.AgentHarness_RunTurnServer) *activeTurn {
	turnCtx, cancel := context.WithCancel(ctx)
	return &activeTurn{
		turnID:               turnID,
		ctx:                  turnCtx,
		cancel:               cancel,
		stream:               stream,
		pendingHooks:         make(map[string]chan *harnessv1.HostTurnFrame),
		pendingTools:         make(map[string]chan *harnessv1.InvokeHostToolResponse),
		skippedSubagentIDs:   make(map[string]struct{}),
		skippedSubagentReads: make(map[string]int),
		toolNames:            make(map[string]string),
	}
}

func (t *activeTurn) sendFrame(frame *harnessv1.PluginTurnFrame) error {
	t.sendMu.Lock()
	defer t.sendMu.Unlock()
	return t.stream.Send(frame)
}

func (t *activeTurn) sendEventFrame(frame *harnessv1.PluginTurnFrame) (bool, error) {
	t.sendMu.Lock()
	defer t.sendMu.Unlock()
	if t.completed {
		return false, nil
	}
	return true, t.stream.Send(frame)
}

func (t *activeTurn) finishWithFrame(frame *harnessv1.PluginTurnFrame) error {
	t.sendMu.Lock()
	defer t.sendMu.Unlock()
	t.completed = true
	return t.stream.Send(frame)
}

func (t *activeTurn) registerHook(hookCallID string) chan *harnessv1.HostTurnFrame {
	ch := make(chan *harnessv1.HostTurnFrame, 1)
	t.pendingMu.Lock()
	t.pendingHooks[hookCallID] = ch
	t.pendingMu.Unlock()
	return ch
}

func (t *activeTurn) unregisterHook(hookCallID string) {
	t.pendingMu.Lock()
	delete(t.pendingHooks, hookCallID)
	t.pendingMu.Unlock()
}

func (t *activeTurn) deliverHook(hookCallID string, frame *harnessv1.HostTurnFrame) {
	t.pendingMu.Lock()
	ch := t.pendingHooks[hookCallID]
	delete(t.pendingHooks, hookCallID)
	t.pendingMu.Unlock()
	if ch != nil {
		ch <- frame
	}
}

func (t *activeTurn) registerTool(toolCallID string) chan *harnessv1.InvokeHostToolResponse {
	ch := make(chan *harnessv1.InvokeHostToolResponse, 1)
	t.pendingMu.Lock()
	t.pendingTools[toolCallID] = ch
	t.pendingMu.Unlock()
	return ch
}

func (t *activeTurn) unregisterTool(toolCallID string) {
	t.pendingMu.Lock()
	delete(t.pendingTools, toolCallID)
	t.pendingMu.Unlock()
}

func (t *activeTurn) deliverTool(resp *harnessv1.InvokeHostToolResponse) {
	if resp == nil {
		return
	}
	t.pendingMu.Lock()
	ch := t.pendingTools[resp.GetToolCallId()]
	delete(t.pendingTools, resp.GetToolCallId())
	t.pendingMu.Unlock()
	if ch != nil {
		ch <- resp
	}
}

func (t *activeTurn) recordToolName(toolCallID, toolName string) {
	if toolCallID == "" || toolName == "" {
		return
	}
	t.pendingMu.Lock()
	t.toolNames[toolCallID] = toolName
	t.pendingMu.Unlock()
}

func (t *activeTurn) lookupToolName(toolCallID string) string {
	if toolCallID == "" {
		return ""
	}
	t.pendingMu.Lock()
	name := t.toolNames[toolCallID]
	t.pendingMu.Unlock()
	return name
}

func normalizeToolName(toolName string) string {
	return strings.ToLower(strings.TrimSpace(toolName))
}

func fallbackHookToolCallID() string {
	return fallbackHookToolCallIDPrefix + uuid.NewString()
}

func isFallbackToolCallID(toolCallID string) bool {
	return strings.HasPrefix(toolCallID, fallbackHookToolCallIDPrefix)
}

func uniqueCanonicalArgKeys(args, modifiedArgs any) []string {
	keys := []string{canonicalToolArgs(args)}
	if modifiedArgs == nil {
		return keys
	}
	modified := canonicalToolArgs(modifiedArgs)
	if modified != keys[0] {
		keys = append(keys, modified)
	}
	return keys
}

func (t *activeTurn) registerToolStart(toolCallID, toolName string, args any) {
	id := strings.TrimSpace(toolCallID)
	name := normalizeToolName(toolName)
	if id == "" || name == "" {
		return
	}
	canonicalArgs := canonicalToolArgs(args)
	t.pendingMu.Lock()
	defer t.pendingMu.Unlock()
	for _, start := range t.pendingStarts {
		if start.toolCallID == id {
			return
		}
	}
	for _, inflight := range t.inflightTools {
		if inflight.toolCallID == id {
			return
		}
		if isFallbackToolCallID(inflight.toolCallID) && inflight.toolName == name && slices.Contains(inflight.canonicalArgs, canonicalArgs) {
			return
		}
	}
	t.pendingStarts = append(t.pendingStarts, startedToolCall{
		toolCallID:    id,
		toolName:      name,
		canonicalArgs: canonicalArgs,
	})
}

func (t *activeTurn) claimToolCallID(toolName string, args any) string {
	name := normalizeToolName(toolName)
	if name == "" {
		return ""
	}
	canonicalArgs := canonicalToolArgs(args)
	t.pendingMu.Lock()
	defer t.pendingMu.Unlock()
	for i, start := range t.pendingStarts {
		if start.toolName != name || start.canonicalArgs != canonicalArgs {
			continue
		}
		t.pendingStarts = slices.Delete(t.pendingStarts, i, i+1)
		return start.toolCallID
	}
	return ""
}

func (t *activeTurn) hasPendingStartFor(toolName string, args any) bool {
	name := normalizeToolName(toolName)
	if name == "" {
		return false
	}
	canonicalArgs := canonicalToolArgs(args)
	t.pendingMu.Lock()
	defer t.pendingMu.Unlock()
	for _, start := range t.pendingStarts {
		if start.toolName == name && start.canonicalArgs == canonicalArgs {
			return true
		}
	}
	return false
}

func (t *activeTurn) enqueueHookToolCall(toolName, toolCallID string, args, modifiedArgs any) {
	name := normalizeToolName(toolName)
	id := strings.TrimSpace(toolCallID)
	if name == "" || id == "" {
		return
	}
	t.pendingMu.Lock()
	t.inflightTools = append(t.inflightTools, inflightToolCall{
		toolCallID:    id,
		toolName:      name,
		canonicalArgs: uniqueCanonicalArgKeys(args, modifiedArgs),
	})
	t.pendingMu.Unlock()
}

func (t *activeTurn) dequeueHookToolCall(toolName string, args any) string {
	name := normalizeToolName(toolName)
	if name == "" {
		return ""
	}
	canonicalArgs := canonicalToolArgs(args)
	t.pendingMu.Lock()
	defer t.pendingMu.Unlock()
	if canonicalArgs != "" {
		for i, call := range t.inflightTools {
			if call.toolName == name && slices.Contains(call.canonicalArgs, canonicalArgs) {
				return removeInflightTool(&t.inflightTools, i)
			}
		}
		return ""
	}
	for i, call := range t.inflightTools {
		if call.toolName == name {
			return removeInflightTool(&t.inflightTools, i)
		}
	}
	return ""
}

func removeInflightTool(calls *[]inflightToolCall, index int) string {
	id := (*calls)[index].toolCallID
	*calls = slices.Delete(*calls, index, index+1)
	return id
}

func skippedSubagentReadKey(toolName string, args any) string {
	return normalizeToolName(toolName) + "\x00" + canonicalToolArgs(args)
}

func (t *activeTurn) markSkippedSubagentRead(toolName string, args any) {
	if normalizeToolName(toolName) == "" {
		return
	}
	key := skippedSubagentReadKey(toolName, args)
	t.pendingMu.Lock()
	t.skippedSubagentReads[key]++
	t.pendingMu.Unlock()
}

func (t *activeTurn) consumeSkippedSubagentRead(toolName string, args any) bool {
	if normalizeToolName(toolName) == "" {
		return false
	}
	key := skippedSubagentReadKey(toolName, args)
	t.pendingMu.Lock()
	defer t.pendingMu.Unlock()
	return decrementSkippedReadLocked(t.skippedSubagentReads, key)
}

func (t *activeTurn) hasSkippedSubagentRead(toolName string, args any) bool {
	key := skippedSubagentReadKey(toolName, args)
	t.pendingMu.Lock()
	defer t.pendingMu.Unlock()
	return t.skippedSubagentReads[key] > 0
}

func (t *activeTurn) hasSkippedSubagentReadForTool(toolName string) bool {
	name := normalizeToolName(toolName)
	if name == "" {
		return false
	}
	prefix := name + "\x00"
	t.pendingMu.Lock()
	defer t.pendingMu.Unlock()
	for key, count := range t.skippedSubagentReads {
		if count > 0 && strings.HasPrefix(key, prefix) {
			return true
		}
	}
	return false
}

func (t *activeTurn) markSkippedSubagentStart(toolCallID string) {
	id := strings.TrimSpace(toolCallID)
	if id == "" {
		return
	}
	t.pendingMu.Lock()
	t.skippedSubagentIDs[id] = struct{}{}
	t.pendingMu.Unlock()
}

func (t *activeTurn) consumeSkippedSubagentCall(toolCallID string, subagent bool, toolName string) bool {
	id := strings.TrimSpace(toolCallID)
	t.pendingMu.Lock()
	defer t.pendingMu.Unlock()
	if toolName == "" && id != "" {
		toolName = t.toolNames[id]
	}
	if id != "" {
		if _, ok := t.skippedSubagentIDs[id]; ok {
			delete(t.skippedSubagentIDs, id)
			consumeSkippedReadForToolLocked(t.skippedSubagentReads, toolName)
			return true
		}
	}
	if !subagent {
		return false
	}
	if isUnambiguouslyReadOnlyCopilotTool(toolName) {
		return true
	}
	return consumeSkippedReadForToolLocked(t.skippedSubagentReads, toolName)
}

func decrementSkippedReadLocked(counts map[string]int, key string) bool {
	count := counts[key]
	if count <= 0 {
		return false
	}
	if count == 1 {
		delete(counts, key)
	} else {
		counts[key] = count - 1
	}
	return true
}

func consumeSkippedReadForToolLocked(counts map[string]int, toolName string) bool {
	name := normalizeToolName(toolName)
	if name == "" {
		return false
	}
	prefix := name + "\x00"
	for key, count := range counts {
		if count > 0 && strings.HasPrefix(key, prefix) {
			return decrementSkippedReadLocked(counts, key)
		}
	}
	return false
}

// GetCapabilities returns Copilot harness metadata and supported feature matrix.
func (s *Server) GetCapabilities(_ context.Context, _ *harnessv1.GetCapabilitiesRequest) (*harnessv1.GetCapabilitiesResponse, error) {
	return &harnessv1.GetCapabilitiesResponse{
		HarnessName:             "copilot",
		HarnessVersion:          s.version,
		ProtocolVersion:         1,
		SupportedProviderTypes:  []string{"openai", "azure", "anthropic"},
		SupportsSessionResume:   true,
		SupportsMcpServers:      true,
		SupportsMcpResources:    true,
		SupportsSkills:          true,
		SupportsSessionFork:     false,
		DenyFeedbackMode:        harnessv1.DenyFeedbackMode_DENY_FEEDBACK_MODE_INLINE,
		SupportsPostToolContext: true,
	}, nil
}

// OpenSession creates a new Copilot SDK session or resumes an existing one by ID.
func (s *Server) OpenSession(ctx context.Context, req *harnessv1.OpenSessionRequest) (*harnessv1.OpenSessionResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if detail := validateOpenSessionRequest(req); detail != nil {
		return &harnessv1.OpenSessionResponse{Error: detail}, nil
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
		return &harnessv1.OpenSessionResponse{Error: errDetail}, nil
	}

	mcpServers, detail := buildOpenSessionMCPServers(req.GetMcpServers())
	if detail != nil {
		return &harnessv1.OpenSessionResponse{Error: detail}, nil
	}

	cliPath, childEnv, client, endpoint, detail := s.prepareCopilotClient(ctx, req, sessionID)
	if detail != nil {
		return &harnessv1.OpenSessionResponse{Error: detail}, nil
	}
	if providerCfg != nil {
		providerCfg.BaseURL = endpoint.BaseURL
	}

	managed, sdkTools, detail := newManagedCopilotSession(req, client, cliPath, childEnv, sessionID)
	if detail != nil {
		_ = client.Stop()
		_ = endpoint.Close()
		return &harnessv1.OpenSessionResponse{Error: detail}, nil
	}
	managed.endpoint = endpoint

	sdkCfg := buildCopilotSDKConfig(req, profile, providerCfg, mcpServers, managed, sdkTools)
	return s.startCopilotSession(ctx, req, managed, sdkCfg)
}

func validateOpenSessionRequest(req *harnessv1.OpenSessionRequest) *harnessv1.ErrorDetail {
	if req == nil {
		return &harnessv1.ErrorDetail{
			Category:       harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL,
			HttpStatusCode: 400,
			Message:        "open session request is required",
		}
	}
	// Copilot has no native session fork support; reject honestly instead of replaying a transcript.
	if strings.TrimSpace(req.GetForkFromSessionId()) != "" {
		return &harnessv1.ErrorDetail{
			Category:       harnessv1.ErrorCategory_ERROR_CATEGORY_UNSUPPORTED_CAPABILITY,
			HttpStatusCode: 422,
			Message:        "copilot harness does not support native session fork",
		}
	}
	return nil
}

func buildOpenSessionMCPServers(servers []*harnessv1.MCPServerConfig) (map[string]sdk.MCPServerConfig, *harnessv1.ErrorDetail) {
	mcpServers, err := buildMCPServers(servers)
	if err != nil {
		return nil, &harnessv1.ErrorDetail{
			Category:       harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL,
			HttpStatusCode: 400,
			Message:        sanitizeUTF8(err.Error()),
		}
	}
	return mcpServers, nil
}

func newManagedCopilotSession(req *harnessv1.OpenSessionRequest, client sdkClient, cliPath string, childEnv []string, sessionID string) (*managedSession, []sdk.Tool, *harnessv1.ErrorDetail) {
	hostToolNames := make(map[string]struct{}, len(req.GetHostTools()))
	for _, ht := range req.GetHostTools() {
		if ht != nil && ht.GetName() != "" {
			hostToolNames[ht.GetName()] = struct{}{}
		}
	}

	managed := &managedSession{
		id:            sessionID,
		client:        client,
		cliPath:       cliPath,
		childEnv:      slices.Clone(childEnv),
		hostToolNames: hostToolNames,
		telemetry:     newCopilotTelemetry(req.GetContextWindowTokens(), req.GetAutoCompactTokenLimit()),
	}
	sdkTools, err := buildHostSDKTools(req.GetHostTools(), managed)
	if err != nil {
		return nil, nil, &harnessv1.ErrorDetail{
			Category:       harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL,
			HttpStatusCode: 400,
			Message:        sanitizeUTF8(err.Error()),
		}
	}
	return managed, sdkTools, nil
}

func buildCopilotSDKConfig(req *harnessv1.OpenSessionRequest, profile string, providerCfg *sdk.ProviderConfig, mcpServers map[string]sdk.MCPServerConfig, managed *managedSession, sdkTools []sdk.Tool) *sdk.SessionConfig {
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

func (s *Server) startCopilotSession(ctx context.Context, req *harnessv1.OpenSessionRequest, managed *managedSession, sdkCfg *sdk.SessionConfig) (*harnessv1.OpenSessionResponse, error) {
	resumeCfg := buildResumeSessionConfig(sdkCfg)
	managed.resumeCfg = resumeCfg

	if req.GetResumeSessionId() != "" {
		sess, resumeErr := managed.client.ResumeSession(ctx, req.GetResumeSessionId(), cloneResumeSessionConfig(resumeCfg))
		if resumeErr != nil {
			_ = cleanupManagedSession(managed, s.sdkStopTimeout())
			return &harnessv1.OpenSessionResponse{Error: classifyError(resumeErr)}, nil
		}
		managed.replaceSDK(sess)
		s.storeSession(managed)
		return &harnessv1.OpenSessionResponse{
			SessionId: req.GetResumeSessionId(),
			Resumed:   true,
		}, nil
	}

	sess, createErr := managed.client.CreateSession(ctx, sdkCfg)
	if createErr != nil {
		_ = cleanupManagedSession(managed, s.sdkStopTimeout())
		return &harnessv1.OpenSessionResponse{Error: classifyError(createErr)}, nil
	}
	managed.replaceSDK(sess)
	s.storeSession(managed)
	return &harnessv1.OpenSessionResponse{
		SessionId: managed.id,
		Resumed:   false,
	}, nil
}

func (s *Server) prepareCopilotClient(ctx context.Context, req *harnessv1.OpenSessionRequest, sessionID string) (string, []string, sdkClient, *thinkingproxy.WrappedEndpoint, *harnessv1.ErrorDetail) {
	cliPath, err := s.resolveCLIPath(req.GetHarnessOptionsJson())
	if err != nil {
		return "", nil, nil, nil, &harnessv1.ErrorDetail{
			Category: harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL,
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
	endpoint, err := s.endpointShim.WrapSession(ctx, thinkingproxy.WrapOptions{
		ProviderType: provider.GetType(), WireAPI: provider.GetWireApi(), BaseURL: provider.GetBaseUrl(), Transport: provider.GetTransport(),
		HarnessEnv: req.GetHarnessEnv(), ChildEnv: childEnv, SessionID: sessionID, SessionStoreDirectory: req.GetSessionStoreDirectory(),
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
func (s *Server) RunTurn(stream harnessv1.AgentHarness_RunTurnServer) error {
	startReq, err := readStartTurnRequest(stream)
	if err != nil {
		return err
	}

	managed, ok := s.getSession(startReq.GetSessionId())
	if !ok {
		return stream.Send(turnErrorFrame(startReq.GetTurnId(), &harnessv1.ErrorDetail{
			Category:       harnessv1.ErrorCategory_ERROR_CATEGORY_SESSION_NOT_FOUND,
			HttpStatusCode: 404,
			Message:        fmt.Sprintf("session %q not found", startReq.GetSessionId()),
		}))
	}

	managed.turnMu.Lock()
	defer managed.turnMu.Unlock()

	sdkSess := managed.currentSDK()
	if sdkSess == nil {
		return stream.Send(turnErrorFrame(startReq.GetTurnId(), &harnessv1.ErrorDetail{
			Category: harnessv1.ErrorCategory_ERROR_CATEGORY_TRANSIENT,
			Message:  "session is unavailable",
		}))
	}

	turn := newActiveTurn(stream.Context(), startReq.GetTurnId(), stream)
	turn.state = &turnStreamState{telemetry: managed.telemetry}
	defer func() {
		turn.cancel()
		managed.clearActiveTurn(turn)
	}()
	if err := managed.activateTurn(turn); err != nil {
		return err
	}

	// Background stream reader routes hook decisions/acks and host tool responses
	// concurrently while SendAndWait drives the turn.
	go readTurnFrames(stream, turn)

	waitCtx, cancelWait := ensureTurnDeadline(turn.ctx)
	finalEv, sendErr := sdkSess.SendAndWait(waitCtx, sdk.MessageOptions{Prompt: startReq.GetPrompt()})
	cancelWait()

	if sendErr != nil {
		return turn.finishWithFrame(turnErrorFrame(startReq.GetTurnId(), turn.state.classifyTurnError(sendErr)))
	}

	msgID, content := turn.state.finalMessage(finalEv)
	return turn.finishWithFrame(turnSuccessFrame(startReq.GetTurnId(), msgID, content))
}

func readStartTurnRequest(stream harnessv1.AgentHarness_RunTurnServer) (*harnessv1.StartTurnRequest, error) {
	firstFrame, err := stream.Recv()
	if err != nil {
		return nil, err
	}
	startReq := firstFrame.GetStartTurn()
	if startReq == nil {
		return nil, errors.New("expected StartTurnRequest as first RunTurn frame")
	}
	return startReq, nil
}

func readTurnFrames(stream harnessv1.AgentHarness_RunTurnServer, turn *activeTurn) {
	for {
		frame, err := stream.Recv()
		if err != nil {
			turn.cancel()
			return
		}
		switch p := frame.GetPayload().(type) {
		case *harnessv1.HostTurnFrame_PreToolUseDecision:
			if p.PreToolUseDecision != nil {
				turn.deliverHook(p.PreToolUseDecision.GetHookCallId(), frame)
			}
		case *harnessv1.HostTurnFrame_PostToolUseAck:
			if p.PostToolUseAck != nil {
				turn.deliverHook(p.PostToolUseAck.GetHookCallId(), frame)
			}
		case *harnessv1.HostTurnFrame_InvokeHostToolResponse:
			if p.InvokeHostToolResponse != nil {
				turn.deliverTool(p.InvokeHostToolResponse)
			}
		}
	}
}

func turnErrorFrame(turnID string, detail *harnessv1.ErrorDetail) *harnessv1.PluginTurnFrame {
	return &harnessv1.PluginTurnFrame{
		Payload: &harnessv1.PluginTurnFrame_TurnResult{
			TurnResult: &harnessv1.TurnResult{
				TurnId: sanitizeUTF8(turnID),
				Error:  sanitizeErrorDetail(detail),
			},
		},
	}
}

func turnSuccessFrame(turnID, messageID, content string) *harnessv1.PluginTurnFrame {
	return &harnessv1.PluginTurnFrame{
		Payload: &harnessv1.PluginTurnFrame_TurnResult{
			TurnResult: &harnessv1.TurnResult{
				TurnId:             sanitizeUTF8(turnID),
				AssistantMessageId: sanitizeUTF8(messageID),
				FinalContent:       sanitizeUTF8(content),
			},
		},
	}
}

type turnStreamState struct {
	mu               sync.Mutex
	telemetry        *copilotTelemetry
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
	for _, protoEv := range toProtoSessionEvents(ev, turn, st.telemetry) {
		isCompaction := protoEv.GetKind() == harnessv1.SessionEventKind_SESSION_EVENT_KIND_COMPACTION_COMPLETED
		sent, sendErr := turn.sendEventFrame(&harnessv1.PluginTurnFrame{
			Payload: &harnessv1.PluginTurnFrame_Event{Event: protoEv},
		})
		if !sent {
			if isCompaction {
				st.telemetry.markPendingCompaction()
			}
			continue
		}
		if sendErr != nil {
			if isCompaction {
				st.telemetry.markPendingCompaction()
			}
			turn.cancel()
			return
		}
	}
}

func (st *turnStreamState) classifyTurnError(sendErr error) *harnessv1.ErrorDetail {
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
func (s *Server) AbortTurn(ctx context.Context, req *harnessv1.AbortTurnRequest) (*harnessv1.AbortTurnResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	managed, ok := s.getSession(req.GetSessionId())
	if !ok {
		return &harnessv1.AbortTurnResponse{
			Error: &harnessv1.ErrorDetail{
				Category:       harnessv1.ErrorCategory_ERROR_CATEGORY_SESSION_NOT_FOUND,
				HttpStatusCode: 404,
				Message:        fmt.Sprintf("session %q not found", req.GetSessionId()),
			},
		}, nil
	}

	turn := managed.currentTurn()
	if req.GetTurnId() != "" {
		if turn == nil || turn.turnID != req.GetTurnId() {
			return &harnessv1.AbortTurnResponse{}, nil
		}
	}
	if turn != nil {
		turn.cancel()
	}

	sdkSess := managed.currentSDK()
	if sdkSess == nil {
		return &harnessv1.AbortTurnResponse{}, nil
	}
	if err := sdkSess.Abort(ctx); err != nil {
		return &harnessv1.AbortTurnResponse{Error: classifyError(err)}, nil
	}
	return &harnessv1.AbortTurnResponse{}, nil
}

// ResumeSession reconnects the stored session ID after retiring the current SDK handle. A
// transient failure (e.g. "failed to disconnect session: unknown error" leaving a dead stdio
// pipe behind) rebuilds the SDK client once and retries, so a poisoned handle never wedges the
// session permanently. The session itself is never silently re-created here: a missing session
// surfaces as ERROR_CATEGORY_SESSION_NOT_FOUND.
func (s *Server) ResumeSession(ctx context.Context, req *harnessv1.ResumeSessionRequest) (*harnessv1.ResumeSessionResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	managed, ok := s.getSession(req.GetSessionId())
	if !ok {
		return &harnessv1.ResumeSessionResponse{
			Error: &harnessv1.ErrorDetail{
				Category:       harnessv1.ErrorCategory_ERROR_CATEGORY_SESSION_NOT_FOUND,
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
		return &harnessv1.ResumeSessionResponse{Error: &harnessv1.ErrorDetail{
			Category: harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL,
			Message:  fmt.Sprintf("session %q has no sdk client", managed.id),
		}}, nil
	}

	resumed, err := client.ResumeSession(ctx, managed.id, cloneResumeSessionConfig(managed.resumeCfg))
	if err == nil {
		managed.replaceSDK(resumed)
		return &harnessv1.ResumeSessionResponse{}, nil
	}
	if !isResumeRebuildable(err) {
		return &harnessv1.ResumeSessionResponse{Error: classifyError(err)}, nil
	}

	if stopErr := boundedSDKCall("stop", s.sdkStopTimeout(), client.Stop); stopErr != nil {
		log.Printf("copilot harness: warning: stopping stale sdk client for session %q failed (ignored): %v", managed.id, stopErr)
	}
	fresh, buildErr := s.clientFactory(managed.cliPath, slices.Clone(managed.childEnv))
	if buildErr != nil {
		return &harnessv1.ResumeSessionResponse{Error: classifyError(buildErr)}, nil
	}
	if startErr := fresh.Start(ctx); startErr != nil {
		_ = boundedSDKCall("stop", s.sdkStopTimeout(), fresh.Stop)
		return &harnessv1.ResumeSessionResponse{Error: classifyError(startErr)}, nil
	}
	managed.replaceClient(fresh)

	resumed, retryErr := fresh.ResumeSession(ctx, managed.id, cloneResumeSessionConfig(managed.resumeCfg))
	if retryErr != nil {
		return &harnessv1.ResumeSessionResponse{Error: classifyError(retryErr)}, nil
	}
	managed.replaceSDK(resumed)
	return &harnessv1.ResumeSessionResponse{}, nil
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
	case harnessv1.ErrorCategory_ERROR_CATEGORY_AUTHENTICATION,
		harnessv1.ErrorCategory_ERROR_CATEGORY_AUTHORIZATION,
		harnessv1.ErrorCategory_ERROR_CATEGORY_QUOTA,
		harnessv1.ErrorCategory_ERROR_CATEGORY_CONTEXT_LIMIT,
		harnessv1.ErrorCategory_ERROR_CATEGORY_UNSUPPORTED_CAPABILITY,
		harnessv1.ErrorCategory_ERROR_CATEGORY_SESSION_NOT_FOUND:
		return false
	default:
		return true
	}
}

// ReadMCPResource reads a declared resource from an attached MCP server.
func (s *Server) ReadMCPResource(ctx context.Context, req *harnessv1.ReadMCPResourceRequest) (*harnessv1.ReadMCPResourceResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	managed, ok := s.getSession(req.GetSessionId())
	if !ok {
		return &harnessv1.ReadMCPResourceResponse{
			Error: &harnessv1.ErrorDetail{
				Category:       harnessv1.ErrorCategory_ERROR_CATEGORY_SESSION_NOT_FOUND,
				HttpStatusCode: 404,
				Message:        fmt.Sprintf("session %q not found", req.GetSessionId()),
			},
		}, nil
	}
	sdkSess := managed.currentSDK()
	if sdkSess == nil {
		return &harnessv1.ReadMCPResourceResponse{
			Error: &harnessv1.ErrorDetail{
				Category: harnessv1.ErrorCategory_ERROR_CATEGORY_TRANSIENT,
				Message:  "session is unavailable",
			},
		}, nil
	}

	contents, err := sdkSess.ReadMCPResource(ctx, req.GetServerName(), req.GetUri())
	if err != nil {
		return &harnessv1.ReadMCPResourceResponse{Error: classifyError(err)}, nil
	}
	return &harnessv1.ReadMCPResourceResponse{Contents: sanitizeMCPResourceContents(contents)}, nil
}

// CloseSession disconnects the Copilot SDK session and stops the underlying client process.
func (s *Server) CloseSession(_ context.Context, req *harnessv1.CloseSessionRequest) (*harnessv1.CloseSessionResponse, error) {
	managed, ok := s.deleteSession(req.GetSessionId())
	if !ok {
		return &harnessv1.CloseSessionResponse{}, nil
	}

	if err := cleanupManagedSession(managed, s.sdkStopTimeout()); err != nil {
		return &harnessv1.CloseSessionResponse{Error: classifyError(err)}, nil
	}
	return &harnessv1.CloseSessionResponse{}, nil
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
	_ = os.MkdirAll(home, 0o700)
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
		if k == harnessplugin.Handshake.MagicCookieKey || strings.HasPrefix(k, "PLUGIN_") {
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

func buildProviderConfig(p *harnessv1.ProviderConfig, profile, model string) (*sdk.ProviderConfig, *harnessv1.ErrorDetail) {
	if p == nil {
		return nil, nil
	}
	providerType := strings.ToLower(strings.TrimSpace(p.GetType()))
	switch providerType {
	case "openai", "azure", "anthropic":
	default:
		return nil, &harnessv1.ErrorDetail{
			Category:       harnessv1.ErrorCategory_ERROR_CATEGORY_UNSUPPORTED_CAPABILITY,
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
	mdBytes, readErr := os.ReadFile(skillMDPath)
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

func buildToolFilter(f *harnessv1.ToolFilter) []string {
	if f == nil || !f.GetConfigured() {
		return nil
	}
	if len(f.GetNames()) == 0 {
		return []string{}
	}
	return slices.Clone(f.GetNames())
}

func buildMCPServers(servers []*harnessv1.MCPServerConfig) (map[string]sdk.MCPServerConfig, error) {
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
		case *harnessv1.MCPServerConfig_Http:
			if t.Http == nil {
				return nil, fmt.Errorf("mcp server %q http transport is nil", srv.GetName())
			}
			result[srv.GetName()] = sdk.MCPHTTPServerConfig{
				URL:     t.Http.GetUrl(),
				Headers: maps.Clone(t.Http.GetHeaders()),
				Tools:   tools,
				Timeout: timeout,
			}
		case *harnessv1.MCPServerConfig_Stdio:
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

func buildHostSDKTools(specs []*harnessv1.HostToolSpec, managed *managedSession) ([]sdk.Tool, error) {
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
		if toolCallID == "" {
			toolCallID = "host-" + uuid.NewString()
		}

		var argsBytes []byte
		if invocation.Arguments != nil {
			encoded, err := json.Marshal(invocation.Arguments)
			if err != nil {
				return sdk.ToolResult{}, fmt.Errorf("marshal arguments for host tool %q: %w", toolName, err)
			}
			argsBytes = encoded
		}

		respCh := turn.registerTool(toolCallID)
		defer turn.unregisterTool(toolCallID)

		if err := turn.sendFrame(&harnessv1.PluginTurnFrame{
			Payload: &harnessv1.PluginTurnFrame_InvokeHostTool{
				InvokeHostTool: &harnessv1.InvokeHostToolRequest{
					ToolCallId:    toolCallID,
					ToolName:      sanitizeUTF8(toolName),
					ArgumentsJson: argsBytes,
				},
			},
		}); err != nil {
			return sdk.ToolResult{}, err
		}

		ctx := invocation.TraceContext
		if ctx == nil {
			ctx = turn.ctx
		}

		select {
		case resp := <-respCh:
			if resp == nil {
				return sdk.ToolResult{}, errors.New("received empty host tool response")
			}
			resultType := "success"
			if resp.GetResultType() == harnessv1.HostToolResultType_HOST_TOOL_RESULT_TYPE_FAILURE {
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
		case <-turn.ctx.Done():
			return sdk.ToolResult{}, turn.ctx.Err()
		case <-ctx.Done():
			return sdk.ToolResult{}, ctx.Err()
		}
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

func (m *managedSession) handlePreToolUse(input sdk.PreToolUseHookInput) (*sdk.PreToolUseHookOutput, error) {
	if _, isHost := m.hostToolNames[input.ToolName]; isHost {
		return &sdk.PreToolUseHookOutput{PermissionDecision: "allow"}, nil
	}
	turn := m.currentTurn()
	if turn == nil {
		return &sdk.PreToolUseHookOutput{PermissionDecision: "allow"}, nil
	}

	argsBytes, err := marshalHookArgs(input.ToolName, input.ToolArgs)
	if err != nil {
		return nil, err
	}
	category, _ := classifyCopilotTool(input.ToolName, argsBytes)
	if m.isSubagentHook(input.SessionID) && category == harnessv1.ToolCategory_TOOL_CATEGORY_READ {
		if !turn.hasPendingStartFor(input.ToolName, input.ToolArgs) {
			turn.markSkippedSubagentRead(input.ToolName, input.ToolArgs)
		}
		return &sdk.PreToolUseHookOutput{PermissionDecision: "allow"}, nil
	}

	hookCallID := "pre-" + uuid.NewString()
	toolCallID := turn.claimToolCallID(input.ToolName, input.ToolArgs)
	if toolCallID == "" {
		toolCallID = fallbackHookToolCallID()
	}

	respCh := turn.registerHook(hookCallID)
	defer turn.unregisterHook(hookCallID)

	if err := sendPreToolUseRequest(turn, hookCallID, toolCallID, input.ToolName, argsBytes); err != nil {
		return nil, err
	}
	return awaitPreToolUseDecision(turn, respCh, input.ToolName, toolCallID, input.ToolArgs)
}

func (m *managedSession) isSubagentHook(sessionID string) bool {
	trimmed := strings.TrimSpace(sessionID)
	return trimmed != "" && trimmed != m.id
}

func (m *managedSession) shouldSkipSubagentReadHook(sessionID, toolName string, args any) bool {
	if !m.isSubagentHook(sessionID) {
		return false
	}
	if argsBytes, err := marshalHookArgs(toolName, args); err == nil {
		category, _ := classifyCopilotTool(toolName, argsBytes)
		if category == harnessv1.ToolCategory_TOOL_CATEGORY_READ {
			return true
		}
	}
	turn := m.currentTurn()
	if turn == nil {
		return false
	}
	if canonicalToolArgs(args) == "" {
		return turn.hasSkippedSubagentReadForTool(toolName)
	}
	return turn.hasSkippedSubagentRead(toolName, args)
}

func marshalHookArgs(toolName string, args any) ([]byte, error) {
	if args == nil {
		return nil, nil
	}
	encoded, err := json.Marshal(args)
	if err != nil {
		return nil, fmt.Errorf("marshal preToolUse args for %q: %w", toolName, err)
	}
	return encoded, nil
}

func sendPreToolUseRequest(turn *activeTurn, hookCallID, toolCallID, toolName string, argsBytes []byte) error {
	category, commandPreview := classifyCopilotTool(toolName, argsBytes)
	return turn.sendFrame(&harnessv1.PluginTurnFrame{
		Payload: &harnessv1.PluginTurnFrame_PreToolUse{
			PreToolUse: &harnessv1.PreToolUseRequest{
				HookCallId:     sanitizeUTF8(hookCallID),
				ToolCallId:     sanitizeUTF8(toolCallID),
				ToolName:       sanitizeUTF8(toolName),
				ArgumentsJson:  argsBytes,
				ToolCategory:   category,
				CommandPreview: sanitizeUTF8(commandPreview),
			},
		},
	})
}

func awaitPreToolUseDecision(turn *activeTurn, respCh chan *harnessv1.HostTurnFrame, toolName, toolCallID string, args any) (*sdk.PreToolUseHookOutput, error) {
	select {
	case frame := <-respCh:
		dec := frame.GetPreToolUseDecision()
		if dec == nil {
			return nil, errors.New("expected PreToolUseDecision frame")
		}
		if !dec.GetAllow() {
			return &sdk.PreToolUseHookOutput{
				PermissionDecision:       "deny",
				PermissionDecisionReason: denyReasonWithContext(dec),
			}, nil
		}
		var modifiedArgs any
		if len(dec.GetModifiedArgumentsJson()) > 0 {
			if err := json.Unmarshal(dec.GetModifiedArgumentsJson(), &modifiedArgs); err != nil {
				return nil, fmt.Errorf("unmarshal modified_arguments_json: %w", err)
			}
		}
		turn.enqueueHookToolCall(toolName, toolCallID, args, modifiedArgs)
		out := &sdk.PreToolUseHookOutput{
			PermissionDecision: "allow",
			AdditionalContext:  dec.GetAdditionalContext(),
		}
		if modifiedArgs != nil {
			out.ModifiedArgs = modifiedArgs
		}
		return out, nil
	case <-turn.ctx.Done():
		return nil, turn.ctx.Err()
	}
}

func denyReasonWithContext(dec *harnessv1.PreToolUseDecision) string {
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
	if _, isHost := m.hostToolNames[input.ToolName]; isHost {
		return &sdk.PostToolUseHookOutput{}, nil
	}
	if m.shouldSkipSubagentReadHook(input.SessionID, input.ToolName, input.ToolArgs) {
		return &sdk.PostToolUseHookOutput{}, nil
	}
	hookInput := postToolUseHookInput{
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
	if _, isHost := m.hostToolNames[input.ToolName]; isHost {
		return &sdk.PostToolUseFailureHookOutput{}, nil
	}
	if m.shouldSkipSubagentReadHook(input.SessionID, input.ToolName, input.ToolArgs) {
		return &sdk.PostToolUseFailureHookOutput{}, nil
	}
	additionalContext, err := m.sendPostToolUse(postToolUseHookInput{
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
	hookCallID := "post-" + uuid.NewString()
	toolCallID := turn.dequeueHookToolCall(input.toolName, input.toolArgs)
	argsBytes, err := marshalHookArgs(input.toolName, input.toolArgs)
	if err != nil {
		return "", err
	}
	_, commandPreview := classifyCopilotTool(input.toolName, argsBytes)
	respCh := turn.registerHook(hookCallID)
	defer turn.unregisterHook(hookCallID)

	if err := turn.sendFrame(&harnessv1.PluginTurnFrame{
		Payload: &harnessv1.PluginTurnFrame_PostToolUse{
			PostToolUse: &harnessv1.PostToolUseRequest{
				HookCallId:     sanitizeUTF8(hookCallID),
				ToolCallId:     sanitizeUTF8(toolCallID),
				ToolName:       sanitizeUTF8(input.toolName),
				Succeeded:      input.succeeded,
				ErrorMessage:   sanitizeUTF8(input.errorMsg),
				CommandPreview: sanitizeUTF8(commandPreview),
				ExitCode:       input.exitCode,
				HasExitCode:    input.hasExitCode,
			},
		},
	}); err != nil {
		return "", err
	}

	select {
	case frame := <-respCh:
		ack := frame.GetPostToolUseAck()
		if ack == nil {
			return "", errors.New("expected PostToolUseAck frame")
		}
		return ack.GetAdditionalContext(), nil
	case <-turn.ctx.Done():
		return "", turn.ctx.Err()
	}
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

func toProtoSessionEvents(ev sdk.SessionEvent, turn *activeTurn, tel *copilotTelemetry) []*harnessv1.SessionEvent {
	if ev.Data == nil {
		return nil
	}

	out := &harnessv1.SessionEvent{
		EventId:           sanitizeUTF8(ev.ID),
		TimestampUnixNano: sessionEventTimestamp(ev),
	}
	if raw, err := json.Marshal(ev); err == nil {
		out.RawSdkEventJson = raw
	}
	return fillProtoSessionEvent(out, ev, turn, tel)
}

func sessionEventTimestamp(ev sdk.SessionEvent) int64 {
	ts := ev.Timestamp.UnixNano()
	if ev.Timestamp.IsZero() {
		ts = time.Now().UnixNano()
	}
	return ts
}

func fillProtoSessionEvent(out *harnessv1.SessionEvent, ev sdk.SessionEvent, turn *activeTurn, tel *copilotTelemetry) []*harnessv1.SessionEvent {
	isSubagent := tel.observeEvent(ev, out.GetRawSdkEventJson())
	if fillCoreSessionEvent(out, ev, turn) {
		if pressure := tel.assistantUsageContextPressure(ev, isSubagent); pressure != nil {
			return []*harnessv1.SessionEvent{out, derivedContextPressureEvent(out, pressure)}
		}
		return []*harnessv1.SessionEvent{out}
	}
	if pressure := tel.sessionUsageContextPressure(ev, isSubagent); pressure != nil {
		out.Kind = harnessv1.SessionEventKind_SESSION_EVENT_KIND_CONTEXT_PRESSURE
		out.ContextPressure = pressure
		return []*harnessv1.SessionEvent{out}
	}
	return nil
}

func fillCoreSessionEvent(out *harnessv1.SessionEvent, ev sdk.SessionEvent, turn *activeTurn) bool {
	switch d := ev.Data.(type) {
	case *sdk.AssistantMessageDeltaData:
		fillAssistantText(out, harnessv1.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_MESSAGE_DELTA, d.MessageID, d.DeltaContent)
	case *sdk.AssistantMessageData:
		fillAssistantText(out, harnessv1.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_MESSAGE, d.MessageID, d.Content)
	case *sdk.AssistantReasoningDeltaData:
		fillAssistantText(out, harnessv1.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_REASONING_DELTA, d.ReasoningID, d.DeltaContent)
	case *sdk.AssistantReasoningData:
		fillAssistantText(out, harnessv1.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_REASONING, d.ReasoningID, d.Content)
	case *sdk.AssistantUsageData:
		fillAssistantUsage(out, d)
	case *sdk.AssistantToolCallDeltaData:
		fillAssistantToolCallDelta(out, d, turn)
	case *sdk.ToolExecutionStartData:
		fillToolExecutionStart(out, d, turn, isSubagentToolEvent(ev))
	case *sdk.ToolExecutionProgressData:
		fillToolText(out, harnessv1.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_PROGRESS, d.ToolCallID, d.ProgressMessage, turn)
	case *sdk.ToolShellOutputData:
		fillToolText(out, harnessv1.SessionEventKind_SESSION_EVENT_KIND_TOOL_SHELL_OUTPUT, d.ToolCallID, d.Text, turn)
	case *sdk.ToolExecutionPartialResultData:
		fillToolText(out, harnessv1.SessionEventKind_SESSION_EVENT_KIND_TOOL_SHELL_OUTPUT, d.ToolCallID, d.PartialOutput, turn)
	case *sdk.ToolExecutionCompleteData:
		if turn != nil && turn.consumeSkippedSubagentCall(d.ToolCallID, isSubagentToolEvent(ev), turn.lookupToolName(d.ToolCallID)) {
			return false
		}
		fillToolExecutionComplete(out, d, turn)
	case *sdk.SubagentStartedData:
		fillSubagent(out, harnessv1.SessionEventKind_SESSION_EVENT_KIND_SUBAGENT_STARTED, d.ToolCallID, firstNonEmpty(d.AgentName, d.AgentDisplayName), "")
	case *sdk.SubagentCompletedData:
		fillSubagent(out, harnessv1.SessionEventKind_SESSION_EVENT_KIND_SUBAGENT_COMPLETED, d.ToolCallID, firstNonEmpty(d.AgentName, d.AgentDisplayName), "")
	case *sdk.SubagentFailedData:
		fillSubagent(out, harnessv1.SessionEventKind_SESSION_EVENT_KIND_SUBAGENT_FAILED, d.ToolCallID, firstNonEmpty(d.AgentName, d.AgentDisplayName), d.Error)
	case *sdk.SessionWarningData:
		out.Kind = harnessv1.SessionEventKind_SESSION_EVENT_KIND_SESSION_WARNING
		out.Text = sanitizeUTF8(d.Message)
	case *sdk.SessionIdleData:
		out.Kind = harnessv1.SessionEventKind_SESSION_EVENT_KIND_SESSION_IDLE
	case *sdk.SessionCompactionCompleteData:
		if isExplicitSubagentEvent(ev) {
			return false
		}
		out.Kind = harnessv1.SessionEventKind_SESSION_EVENT_KIND_COMPACTION_COMPLETED
	default:
		return false
	}
	return true
}

func fillAssistantText(out *harnessv1.SessionEvent, kind harnessv1.SessionEventKind, messageID, text string) {
	out.Kind = kind
	out.MessageId = sanitizeUTF8(messageID)
	out.Text = sanitizeUTF8(text)
}

func fillAssistantUsage(out *harnessv1.SessionEvent, d *sdk.AssistantUsageData) {
	out.Kind = harnessv1.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_USAGE
	out.Usage = &harnessv1.TokenUsage{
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

func fillAssistantToolCallDelta(out *harnessv1.SessionEvent, d *sdk.AssistantToolCallDeltaData, turn *activeTurn) {
	out.Kind = harnessv1.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_TOOL_CALL_DELTA
	out.ToolCallId = sanitizeUTF8(d.ToolCallID)
	out.Text = sanitizeUTF8(d.InputDelta)
	if d.ToolName != nil {
		out.ToolName = sanitizeUTF8(*d.ToolName)
		turn.recordToolName(d.ToolCallID, *d.ToolName)
	}
}

func fillToolExecutionStart(out *harnessv1.SessionEvent, d *sdk.ToolExecutionStartData, turn *activeTurn, subagent bool) {
	out.Kind = harnessv1.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_START
	out.ToolCallId = sanitizeUTF8(d.ToolCallID)
	out.ToolName = sanitizeUTF8(d.ToolName)
	if d.Arguments != nil {
		if argsJSON, err := json.Marshal(d.Arguments); err == nil {
			out.ArgumentsJson = argsJSON
			out.Text = sanitizeUTF8(summarizeToolArguments(d.ToolName, argsJSON))
		}
	}
	if turn == nil {
		return
	}
	turn.recordToolName(d.ToolCallID, d.ToolName)
	category, _ := classifyCopilotTool(d.ToolName, out.ArgumentsJson)
	if shouldSkipSubagentReadStart(category, subagent, turn, d) {
		turn.markSkippedSubagentStart(d.ToolCallID)
		return
	}
	turn.registerToolStart(d.ToolCallID, d.ToolName, d.Arguments)
}

func shouldSkipSubagentReadStart(category harnessv1.ToolCategory, subagent bool, turn *activeTurn, d *sdk.ToolExecutionStartData) bool {
	if category != harnessv1.ToolCategory_TOOL_CATEGORY_READ {
		return false
	}
	matchedHook := turn.consumeSkippedSubagentRead(d.ToolName, d.Arguments)
	return subagent || matchedHook
}

func fillToolText(out *harnessv1.SessionEvent, kind harnessv1.SessionEventKind, toolCallID, text string, turn *activeTurn) {
	out.Kind = kind
	out.ToolCallId = sanitizeUTF8(toolCallID)
	out.ToolName = sanitizeUTF8(turn.lookupToolName(toolCallID))
	out.Text = sanitizeUTF8(text)
}

func fillToolExecutionComplete(out *harnessv1.SessionEvent, d *sdk.ToolExecutionCompleteData, turn *activeTurn) {
	out.Kind = harnessv1.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_COMPLETE
	out.ToolCallId = sanitizeUTF8(d.ToolCallID)
	out.ToolName = sanitizeUTF8(turn.lookupToolName(d.ToolCallID))
	out.ResultJson, _ = json.Marshal(d)
	if d.Error != nil {
		out.ErrorMessage = sanitizeUTF8(d.Error.Message)
	}
}

func fillSubagent(out *harnessv1.SessionEvent, kind harnessv1.SessionEventKind, toolCallID, name, errorMessage string) {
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
