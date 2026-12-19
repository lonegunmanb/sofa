package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/go-plugin"
	mcppkg "github.com/lonegunmanb/sofa/nib/mcp"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	"github.com/lonegunmanb/sofa/pkg/grpcutf8"
	"github.com/lonegunmanb/sofa/pkg/harnessplugin"
	harnessv1 "github.com/lonegunmanb/sofa/pkg/harnessplugin/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// OpenerOptions tunes plugin startup and logging behavior for GRPCClientOpener.
type OpenerOptions struct {
	Logger hclog.Logger
	// SyncStderr receives the plugin subprocess' own stderr as well as its synced stderr, so
	// crash tracebacks and panics are observable instead of silently discarded.
	SyncStderr   io.Writer
	StartTimeout time.Duration
	RuntimeBin   string
}

// defaultOpenSessionRPCTimeout bounds a single OpenSession RPC when the caller supplies no
// deadline. A dead plugin TCP endpoint must never be able to pin the host indefinitely.
const defaultOpenSessionRPCTimeout = 45 * time.Second

// Relauncher is implemented by session openers that can restart a dead underlying plugin
// process and reconnect before resuming a session.
type Relauncher interface {
	Relaunch(ctx context.Context) error
}

// GRPCClientOpener implements Opener over a hashicorp/go-plugin AutoMTLS gRPC client.
type GRPCClientOpener struct {
	mu               sync.RWMutex
	pluginClient     *plugin.Client
	addr             net.Addr
	rpcClient        harnessv1.AgentHarnessClient
	buildConfig      func() (*plugin.ClientConfig, error)
	appendSanitizers bool
	// OpenTimeout bounds OpenSession when ctx carries no deadline. Values <= 0 use a 45s default.
	OpenTimeout time.Duration
}

var _ Opener = (*GRPCClientOpener)(nil)
var _ Relauncher = (*GRPCClientOpener)(nil)

// NewGRPCClientOpener wraps an already-connected AgentHarnessClient as an Opener.
func NewGRPCClientOpener(client harnessv1.AgentHarnessClient) *GRPCClientOpener {
	return &GRPCClientOpener{rpcClient: client}
}

// NewLocalSubprocessOpener starts a local plugin executable with SkipHostEnv and AutoMTLS.
func NewLocalSubprocessOpener(binPath string, args ...string) (*GRPCClientOpener, error) {
	return NewLocalSubprocessOpenerWithOptions(binPath, args, OpenerOptions{})
}

// NewLocalSubprocessOpenerWithOptions starts a local plugin executable using explicit options.
func NewLocalSubprocessOpenerWithOptions(binPath string, args []string, opts OpenerOptions) (*GRPCClientOpener, error) {
	if strings.TrimSpace(binPath) == "" {
		return nil, errors.New("plugin executable path is required")
	}
	cfg := baseClientConfig(opts)
	cfg.Cmd = exec.CommandContext(context.Background(), binPath, args...)
	return newOpenerFromClientConfig(cfg, false)
}

// SanitizeHostBaseEnv strips sofa/git control tokens from a host environment before launching a
// native subprocess. The canonical strip list lives in internal/sandbox/runtime to avoid an import
// cycle; this wrapper exposes it alongside the harness opener.
func SanitizeHostBaseEnv(environ []string) []string {
	return sandboxruntime.SanitizeHostBaseEnv(environ)
}

// NewHostSubprocessOpener starts a native harness plugin executable on the host. It runs in workDir
// with the sanitized base environment and reuses the SkipHostEnv/AutoMTLS client configuration.
func NewHostSubprocessOpener(binPath, workDir string, baseEnv []string, opts OpenerOptions) (*GRPCClientOpener, error) {
	if strings.TrimSpace(binPath) == "" {
		return nil, errors.New("plugin executable path is required")
	}
	if baseEnv == nil {
		baseEnv = os.Environ()
	}
	cfg := baseClientConfig(opts)
	cmd := exec.CommandContext(context.Background(), binPath)
	if workDir != "" {
		cmd.Dir = workDir
	}
	cmd.Env = SanitizeHostBaseEnv(baseEnv)
	cfg.Cmd = cmd
	return newOpenerFromClientConfig(cfg, false)
}

// NewContainerOpener starts a containerized plugin using ContainerRunner with SkipHostEnv and AutoMTLS.
func NewContainerOpener(layout sandboxruntime.SessionMountLayout, opts OpenerOptions) (*GRPCClientOpener, error) {
	cfg := baseClientConfig(opts)
	cfg.RunnerFunc = NewContainerRunnerFunc(layout, opts.RuntimeBin)
	return newOpenerFromClientConfig(cfg, false)
}

// NewClientConfig exposes the go-plugin client configuration built from opts. Callers that start a
// plugin themselves use it to pick up the same logger/stderr wiring as the built-in openers.
func NewClientConfig(opts OpenerOptions) *plugin.ClientConfig {
	return baseClientConfig(opts)
}

// StderrStreams is implemented by diagnostic sinks that keep the raw subprocess stderr and the
// muxer-synced stdio in separate line-assembly buffers. Implementations must be safe for concurrent
// use, because go-plugin feeds both channels from different goroutines.
type StderrStreams interface {
	SyncStderrWriter() io.Writer
}

func baseClientConfig(opts OpenerOptions) *plugin.ClientConfig {
	logger := opts.Logger
	if logger == nil {
		logger = hclog.NewNullLogger()
	}
	startTimeout := opts.StartTimeout
	if startTimeout <= 0 {
		startTimeout = 1 * time.Minute
	}
	var syncStderr io.Writer
	var rawStderr io.Writer
	if opts.SyncStderr != nil {
		// SyncStderr only carries stdio sync'd through the muxer; the raw subprocess stderr
		// (where panics and tracebacks surface) is only written to Stderr. Both channels are fed by
		// independent goroutines, so a sink that implements stderrStreams gets a separate writer for
		// the muxer channel instead of sharing one line-assembly buffer.
		syncStderr = opts.SyncStderr
		rawStderr = opts.SyncStderr
		if streams, ok := opts.SyncStderr.(StderrStreams); ok {
			if writer := streams.SyncStderrWriter(); writer != nil {
				syncStderr = writer
			}
		}
	}
	return &plugin.ClientConfig{
		HandshakeConfig: harnessplugin.Handshake,
		Plugins: plugin.PluginSet{
			harnessplugin.PluginName: &harnessplugin.GRPCPlugin{},
		},
		AllowedProtocols: []plugin.Protocol{plugin.ProtocolGRPC},
		SkipHostEnv:      true,
		AutoMTLS:         true,
		Logger:           logger,
		Stderr:           rawStderr,
		SyncStderr:       syncStderr,
		StartTimeout:     startTimeout,
		GRPCDialOptions: []grpc.DialOption{
			grpc.WithChainUnaryInterceptor(grpcutf8.UnaryClientInterceptor()),
			grpc.WithChainStreamInterceptor(grpcutf8.StreamClientInterceptor()),
		},
	}
}

// NewOpenerFromClientConfig starts and connects a plugin.Client using the given configuration.
func NewOpenerFromClientConfig(cfg *plugin.ClientConfig) (*GRPCClientOpener, error) {
	return newOpenerFromClientConfig(cfg, true)
}

func newOpenerFromClientConfig(cfg *plugin.ClientConfig, appendSanitizers bool) (*GRPCClientOpener, error) {
	if cfg == nil {
		return nil, errors.New("plugin client config is required")
	}
	template := cloneClientConfig(cfg)
	client, addr, grpcClient, err := startPluginClient(cfg, appendSanitizers)
	if err != nil {
		return nil, err
	}
	return &GRPCClientOpener{
		pluginClient:     client,
		addr:             addr,
		rpcClient:        grpcClient,
		appendSanitizers: appendSanitizers,
		buildConfig: func() (*plugin.ClientConfig, error) {
			return cloneClientConfig(template), nil
		},
	}, nil
}

func startPluginClient(cfg *plugin.ClientConfig, appendSanitizers bool) (*plugin.Client, net.Addr, harnessv1.AgentHarnessClient, error) {
	clientCfg, err := prepareClientConfig(cfg, appendSanitizers)
	if err != nil {
		return nil, nil, nil, err
	}
	client := plugin.NewClient(clientCfg)
	addr, err := client.Start()
	if err != nil {
		client.Kill()
		return nil, nil, nil, fmt.Errorf("start harness plugin: %w", err)
	}
	rpcClientProtocol, err := client.Client()
	if err != nil {
		client.Kill()
		return nil, nil, nil, fmt.Errorf("connect harness plugin client: %w", err)
	}
	if err := waitForPluginPing(client, rpcClientProtocol, cfg.StartTimeout); err != nil {
		client.Kill()
		return nil, nil, nil, fmt.Errorf("wait for harness plugin health: %w", err)
	}
	raw, err := rpcClientProtocol.Dispense(harnessplugin.PluginName)
	if err != nil {
		client.Kill()
		return nil, nil, nil, fmt.Errorf("dispense %q plugin: %w", harnessplugin.PluginName, err)
	}
	grpcClient, ok := raw.(harnessv1.AgentHarnessClient)
	if !ok {
		client.Kill()
		return nil, nil, nil, fmt.Errorf("dispensed plugin %T does not implement AgentHarnessClient", raw)
	}
	return client, addr, grpcClient, nil
}

func cloneClientConfig(cfg *plugin.ClientConfig) *plugin.ClientConfig {
	if cfg == nil {
		return nil
	}
	cloned := *cfg
	cloned.Cmd = cloneExecCommand(cfg.Cmd)
	cloned.GRPCDialOptions = append([]grpc.DialOption(nil), cfg.GRPCDialOptions...)
	if cfg.Plugins != nil {
		cloned.Plugins = make(plugin.PluginSet, len(cfg.Plugins))
		for name, p := range cfg.Plugins {
			cloned.Plugins[name] = p
		}
	}
	if cfg.AllowedProtocols != nil {
		cloned.AllowedProtocols = append([]plugin.Protocol(nil), cfg.AllowedProtocols...)
	}
	return &cloned
}

func cloneExecCommand(cmd *exec.Cmd) *exec.Cmd {
	if cmd == nil {
		return nil
	}
	var args []string
	if len(cmd.Args) > 1 {
		args = append(args, cmd.Args[1:]...)
	}
	cloned := exec.CommandContext(context.Background(), cmd.Path, args...)
	if len(cmd.Args) > 0 {
		cloned.Args[0] = cmd.Args[0]
	}
	cloned.Dir = cmd.Dir
	cloned.Env = append([]string(nil), cmd.Env...)
	cloned.Stdin = cmd.Stdin
	cloned.Stdout = cmd.Stdout
	cloned.Stderr = cmd.Stderr
	cloned.ExtraFiles = append([]*os.File(nil), cmd.ExtraFiles...)
	cloned.SysProcAttr = cmd.SysProcAttr
	return cloned
}

func prepareClientConfig(cfg *plugin.ClientConfig, appendSanitizers bool) (*plugin.ClientConfig, error) {
	if cfg == nil {
		return nil, errors.New("plugin client config is required")
	}
	clientCfg := *cfg
	clientCfg.GRPCDialOptions = append([]grpc.DialOption(nil), cfg.GRPCDialOptions...)
	if appendSanitizers {
		clientCfg.GRPCDialOptions = append(
			clientCfg.GRPCDialOptions,
			grpc.WithChainUnaryInterceptor(grpcutf8.UnaryClientInterceptor()),
			grpc.WithChainStreamInterceptor(grpcutf8.StreamClientInterceptor()),
		)
	}
	return &clientCfg, nil
}

func waitForPluginPing(client *plugin.Client, proto plugin.ClientProtocol, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	if timeout > 10*time.Second {
		timeout = 10 * time.Second
	}
	deadline := time.Now().Add(timeout)
	for {
		if err := proto.Ping(); err == nil {
			return nil
		} else if client.Exited() || time.Now().After(deadline) {
			return err
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (o *GRPCClientOpener) currentRPCClient() harnessv1.AgentHarnessClient {
	if o == nil {
		return nil
	}
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.rpcClient
}

func (o *GRPCClientOpener) canRelaunch() bool {
	if o == nil {
		return false
	}
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.buildConfig != nil
}

func (o *GRPCClientOpener) needsRelaunch() bool {
	if o == nil {
		return false
	}
	o.mu.RLock()
	defer o.mu.RUnlock()
	if o.buildConfig == nil {
		return false
	}
	return o.pluginClient == nil || o.pluginClient.Exited()
}

// Exited reports whether the underlying plugin process has exited.
func (o *GRPCClientOpener) Exited() bool {
	if o == nil {
		return false
	}
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.pluginClient != nil && o.pluginClient.Exited()
}

// EnsureAlive relaunches a dead plugin process when the opener supports relaunch.
func (o *GRPCClientOpener) EnsureAlive(ctx context.Context) error {
	if !o.needsRelaunch() {
		return nil
	}
	return o.Relaunch(ctx)
}

// Relaunch kills the dead plugin client and starts a fresh one from the opener's template
// configuration, preserving its command, environment, sandbox runner, and proxy wiring.
func (o *GRPCClientOpener) Relaunch(ctx context.Context) error {
	if o == nil {
		return errors.New("opener is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.buildConfig == nil {
		return errors.New("harness opener does not support relaunch")
	}
	if o.pluginClient != nil {
		o.pluginClient.Kill()
		o.pluginClient = nil
	}
	o.addr = nil
	o.rpcClient = nil
	cfg, err := o.buildConfig()
	if err != nil {
		return err
	}
	client, addr, rpcClient, err := startPluginClient(cfg, o.appendSanitizers)
	if err != nil {
		return err
	}
	o.pluginClient = client
	o.addr = addr
	o.rpcClient = rpcClient
	return nil
}

// Addr returns the host-reachable network address of the connected plugin server.
func (o *GRPCClientOpener) Addr() net.Addr {
	if o == nil {
		return nil
	}
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.addr
}

// ContainerID returns the running container or process ID reported by go-plugin's runner.
func (o *GRPCClientOpener) ContainerID() string {
	if o == nil {
		return ""
	}
	o.mu.RLock()
	defer o.mu.RUnlock()
	if o.pluginClient == nil {
		return ""
	}
	return o.pluginClient.ID()
}

// Close shuts down the underlying go-plugin client and removes any spawned container.
func (o *GRPCClientOpener) Close() error {
	if o == nil {
		return nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.pluginClient == nil {
		return nil
	}
	o.pluginClient.Kill()
	o.pluginClient = nil
	o.addr = nil
	o.rpcClient = nil
	return nil
}

func (o *GRPCClientOpener) getCapabilitiesRPC(ctx context.Context) (*harnessv1.GetCapabilitiesResponse, error) {
	rpcClient := o.currentRPCClient()
	if rpcClient == nil {
		return nil, errors.New("harness opener is not connected")
	}
	return rpcClient.GetCapabilities(ctx, &harnessv1.GetCapabilitiesRequest{})
}

// Capabilities queries the plugin's GetCapabilities RPC.
func (o *GRPCClientOpener) Capabilities(ctx context.Context) (Capabilities, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := o.EnsureAlive(ctx); err != nil {
		return Capabilities{}, err
	}
	resp, err := o.getCapabilitiesRPC(ctx)
	if err != nil && o.canRelaunch() && ctx.Err() == nil && isRelaunchableTransportError(err) {
		if relaunchErr := o.Relaunch(ctx); relaunchErr == nil {
			resp, err = o.getCapabilitiesRPC(ctx)
		}
	}
	if err != nil {
		return Capabilities{}, err
	}
	return Capabilities{
		HarnessName:             resp.GetHarnessName(),
		HarnessVersion:          resp.GetHarnessVersion(),
		ProtocolVersion:         resp.GetProtocolVersion(),
		SupportedProviderTypes:  append([]string(nil), resp.GetSupportedProviderTypes()...),
		SupportsSessionResume:   resp.GetSupportsSessionResume(),
		SupportsMCPServers:      resp.GetSupportsMcpServers(),
		SupportsMCPResources:    resp.GetSupportsMcpResources(),
		SupportsSkills:          resp.GetSupportsSkills(),
		SupportsSessionFork:     resp.GetSupportsSessionFork(),
		DenyFeedbackMode:        fromProtoDenyFeedbackMode(resp.GetDenyFeedbackMode()),
		SupportsPostToolContext: resp.GetSupportsPostToolContext(),
	}, nil
}

// Open invokes OpenSession over the AutoMTLS gRPC channel and returns a Session handle.
func (o *GRPCClientOpener) Open(ctx context.Context, cfg SessionConfig) (Session, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(cfg.ResumeSessionID) != "" && strings.TrimSpace(cfg.ForkFromSessionID) != "" {
		return nil, fmt.Errorf(
			"fork_from_session_id %q is mutually exclusive with resume_session_id %q",
			cfg.ForkFromSessionID, cfg.ResumeSessionID,
		)
	}
	if err := validateContextWindowConfig(cfg); err != nil {
		return nil, err
	}
	if cfg.LLMProxy != nil {
		adapted, err := ApplyLLMProxyToSession(cfg, *cfg.LLMProxy)
		if err != nil {
			return nil, err
		}
		cfg = adapted
	}
	if err := validateSessionConfig(cfg); err != nil {
		return nil, err
	}
	if err := o.EnsureAlive(ctx); err != nil {
		return nil, err
	}
	req := toProtoOpenSessionRequest(cfg)
	resp, rpcClient, err := o.openSessionRPC(ctx, req)
	if err != nil && o.canRelaunch() && ctx.Err() == nil && isRelaunchableTransportError(err) {
		if relaunchErr := o.Relaunch(ctx); relaunchErr == nil {
			resp, rpcClient, err = o.openSessionRPC(ctx, req)
		}
	}
	if err != nil {
		return nil, err
	}
	if resp.GetError() != nil {
		return nil, fromProtoError(resp.GetError())
	}
	sessionID := resp.GetSessionId()
	if sessionID == "" {
		sessionID = cfg.SessionID
	}

	handlers := make(map[string]ToolHandler, len(cfg.ToolHandlers))
	for name, h := range cfg.ToolHandlers {
		handlers[name] = h
	}

	return &GRPCSession{
		id:                     sessionID,
		client:                 rpcClient,
		preToolUseHook:         cfg.PreToolUseHook,
		postToolUseHook:        cfg.PostToolUseHook,
		postToolUseContextHook: cfg.PostToolUseContextHook,
		toolHandlers:           handlers,
	}, nil
}

func (o *GRPCClientOpener) openSessionRPC(
	ctx context.Context,
	req *harnessv1.OpenSessionRequest,
) (*harnessv1.OpenSessionResponse, harnessv1.AgentHarnessClient, error) {
	rpcClient := o.currentRPCClient()
	if rpcClient == nil {
		return nil, nil, errors.New("harness opener is not connected")
	}
	callCtx, cancel := o.openCallContext(ctx)
	defer cancel()
	resp, err := rpcClient.OpenSession(callCtx, req)
	return resp, rpcClient, err
}

func isRelaunchableTransportError(err error) bool {
	if err == nil {
		return false
	}
	if status.Code(err) == codes.Unavailable {
		return true
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, marker := range []string{
		"connection refused",
		"transport is closing",
		"transport is closed",
		"broken pipe",
		"connection reset by peer",
		"error reading from server: eof",
	} {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}

func validateContextWindowConfig(cfg SessionConfig) error {
	if cfg.ContextWindowTokens > 0 && cfg.AutoCompactTokenLimit > 0 &&
		cfg.AutoCompactTokenLimit > cfg.ContextWindowTokens {
		return fmt.Errorf(
			"auto_compact_token_limit (%d) must not exceed context_window_tokens (%d)",
			cfg.AutoCompactTokenLimit, cfg.ContextWindowTokens,
		)
	}
	return nil
}

func (o *GRPCClientOpener) openCallContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	timeout := o.OpenTimeout
	if timeout <= 0 {
		timeout = defaultOpenSessionRPCTimeout
	}
	return context.WithTimeout(ctx, timeout)
}

// GRPCSession implements Session over AgentHarness gRPC.
type GRPCSession struct {
	id                     string
	client                 harnessv1.AgentHarnessClient
	preToolUseHook         PreToolUseHook
	postToolUseHook        PostToolUseHook
	postToolUseContextHook PostToolUseContextHook
	toolHandlers           map[string]ToolHandler

	turnMu       sync.Mutex
	activeTurnMu sync.Mutex
	activeTurnID string
}

var _ Session = (*GRPCSession)(nil)

type turnRunState struct {
	session *GRPCSession
	ctx     context.Context
	cancel  context.CancelFunc
	stream  harnessv1.AgentHarness_RunTurnClient
	onEvent func(Event)

	sendMu sync.Mutex
	wg     sync.WaitGroup

	toolCompleteMu sync.Mutex
	toolCompleted  map[string]bool

	sendErrMu    sync.Mutex
	firstSendErr error
}

func (s *turnRunState) send(frame *harnessv1.HostTurnFrame) error {
	// The frame is send-only, so normalizing it here is safe and covers every host message of
	// the turn in one place.
	sanitizeHostTurnFrame(frame)
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	return s.stream.Send(frame)
}

func (s *turnRunState) closeSend() {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	_ = s.stream.CloseSend()
}

func (s *turnRunState) recordSendErr(err error) {
	if err == nil {
		return
	}
	s.sendErrMu.Lock()
	if s.firstSendErr == nil {
		s.firstSendErr = err
	}
	s.sendErrMu.Unlock()
	s.cancel()
}

func (s *turnRunState) takeSendErr() error {
	s.sendErrMu.Lock()
	defer s.sendErrMu.Unlock()
	return s.firstSendErr
}

func (s *turnRunState) receiveFailure(parentCtx context.Context, recvErr error) error {
	s.cancel()
	s.wg.Wait()
	if sendErr := s.takeSendErr(); sendErr != nil && parentCtx.Err() == nil {
		return sendErr
	}
	return recvErr
}

func (s *turnRunState) handleFrame(frame *harnessv1.PluginTurnFrame) (TurnSummary, bool, error) {
	switch p := frame.GetPayload().(type) {
	case *harnessv1.PluginTurnFrame_Event:
		if p.Event != nil {
			s.reconcileToolCompletionEvent(p.Event)
			if s.onEvent != nil {
				s.onEvent(fromProtoEvent(p.Event))
			}
		}
	case *harnessv1.PluginTurnFrame_PreToolUse:
		s.startPreToolUse(p.PreToolUse)
	case *harnessv1.PluginTurnFrame_PostToolUse:
		s.startPostToolUse(p.PostToolUse)
	case *harnessv1.PluginTurnFrame_InvokeHostTool:
		s.startInvokeHostTool(p.InvokeHostTool)
	case *harnessv1.PluginTurnFrame_TurnResult:
		summary, err := s.finishTurn(p.TurnResult)
		return summary, true, err
	}
	return TurnSummary{}, false, nil
}

// reconcileToolCompletionEvent is a fallback for plugins that emit a
// TOOL_EXECUTION_COMPLETE event but omit the PostToolUseRequest frame. A real
// PostToolUseRequest always takes precedence: it is never shadowed by this
// fallback, so the definitive Succeeded/ErrorMessage outcome still reaches the
// host hook even when the event arrives first (the gate applies any pending
// quota rollback when that definitive failure arrives). The hook runs
// synchronously on the Recv loop so the reservation is released before any
// subsequent frame in the same turn is processed.
func (s *turnRunState) reconcileToolCompletionEvent(event *harnessv1.SessionEvent) {
	if event.GetKind() != harnessv1.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_COMPLETE {
		return
	}
	callID := strings.TrimSpace(event.GetToolCallId())
	if callID == "" {
		return
	}
	if s.session.findToolHandler(event.GetToolName()) != nil {
		// Host tools never traverse the PreToolUse/PostToolUse hooks.
		return
	}
	if !s.claimEventFallback(callID) {
		return
	}
	_, _ = s.session.invokePostToolHook(s.ctx, &harnessv1.PostToolUseRequest{
		HookCallId:   "event-" + callID,
		ToolCallId:   callID,
		ToolName:     event.GetToolName(),
		Succeeded:    strings.TrimSpace(event.GetErrorMessage()) == "",
		ErrorMessage: event.GetErrorMessage(),
	})
}

// claimEventFallback marks callID as handled by the event fallback. It returns
// false when a real PostToolUseRequest already ran the hook for callID.
func (s *turnRunState) claimEventFallback(callID string) bool {
	s.toolCompleteMu.Lock()
	defer s.toolCompleteMu.Unlock()
	if s.toolCompleted == nil {
		s.toolCompleted = make(map[string]bool)
	}
	if s.toolCompleted[callID] {
		return false
	}
	s.toolCompleted[callID] = true
	return true
}

func (s *turnRunState) startPreToolUse(req *harnessv1.PreToolUseRequest) {
	if req == nil {
		return
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		out := s.session.decidePreToolUse(s.ctx, req)
		err := s.send(&harnessv1.HostTurnFrame{
			Payload: &harnessv1.HostTurnFrame_PreToolUseDecision{
				PreToolUseDecision: &harnessv1.PreToolUseDecision{
					HookCallId:            req.GetHookCallId(),
					Allow:                 out.Allow,
					DenyReason:            out.DenyReason,
					ModifiedArgumentsJson: append([]byte(nil), out.ModifiedArgumentsJSON...),
					AdditionalContext:     out.AdditionalContext,
				},
			},
		})
		s.recordSendErr(err)
	}()
}

func (s *turnRunState) startPostToolUse(req *harnessv1.PostToolUseRequest) {
	if req == nil {
		return
	}
	s.toolCompleteMu.Lock()
	if s.toolCompleted == nil {
		s.toolCompleted = make(map[string]bool)
	}
	s.toolCompleted[strings.TrimSpace(req.GetToolCallId())] = true
	s.toolCompleteMu.Unlock()
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		// The explicit PostToolUseRequest carries the definitive outcome and
		// always runs the hook, even if the event fallback fired first.
		additionalContext, _ := s.session.invokePostToolHook(s.ctx, req)
		err := s.send(&harnessv1.HostTurnFrame{
			Payload: &harnessv1.HostTurnFrame_PostToolUseAck{
				PostToolUseAck: &harnessv1.PostToolUseAck{
					HookCallId:        req.GetHookCallId(),
					AdditionalContext: additionalContext,
				},
			},
		})
		s.recordSendErr(err)
	}()
}

func (s *turnRunState) startInvokeHostTool(req *harnessv1.InvokeHostToolRequest) {
	if req == nil {
		return
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		err := s.send(&harnessv1.HostTurnFrame{
			Payload: &harnessv1.HostTurnFrame_InvokeHostToolResponse{
				InvokeHostToolResponse: s.session.invokeHostTool(s.ctx, req),
			},
		})
		s.recordSendErr(err)
	}()
}

func (s *turnRunState) finishTurn(tr *harnessv1.TurnResult) (TurnSummary, error) {
	s.wg.Wait()
	s.closeSend()
	if sendErr := s.takeSendErr(); sendErr != nil {
		return TurnSummary{}, sendErr
	}
	if tr == nil {
		return TurnSummary{}, errors.New("plugin returned empty turn_result")
	}
	if tr.GetError() != nil {
		return TurnSummary{}, fromProtoError(tr.GetError())
	}
	return TurnSummary{
		TurnID:             tr.GetTurnId(),
		AssistantMessageID: tr.GetAssistantMessageId(),
		FinalContent:       tr.GetFinalContent(),
	}, nil
}

func (s *GRPCSession) decidePreToolUse(ctx context.Context, req *harnessv1.PreToolUseRequest) PreToolUseOutput {
	if s.preToolUseHook == nil {
		return PreToolUseOutput{Allow: true}
	}
	out, err := s.preToolUseHook(ctx, PreToolUseInput{
		HookCallID:     req.GetHookCallId(),
		ToolCallID:     req.GetToolCallId(),
		ToolName:       req.GetToolName(),
		ArgumentsJSON:  append([]byte(nil), req.GetArgumentsJson()...),
		Category:       fromProtoToolCategory(req.GetToolCategory()),
		CommandPreview: req.GetCommandPreview(),
	})
	if err != nil {
		return PreToolUseOutput{Allow: false, DenyReason: err.Error()}
	}
	return out
}

// findToolHandler returns the host-managed handler for toolName, or nil when
// toolName is a non-host tool. Codex/Claude namespace host tool events with the
// "mcp__sofa__" prefix, so that prefix is stripped before the lookup.
func (s *GRPCSession) findToolHandler(toolName string) ToolHandler {
	name := strings.TrimSpace(toolName)
	name = strings.TrimPrefix(name, "mcp__sofa__")
	return s.toolHandlers[name]
}

func (s *GRPCSession) invokePostToolHook(ctx context.Context, req *harnessv1.PostToolUseRequest) (string, error) {
	input := PostToolUseInput{
		HookCallID:     req.GetHookCallId(),
		ToolCallID:     req.GetToolCallId(),
		ToolName:       req.GetToolName(),
		Succeeded:      req.GetSucceeded(),
		ErrorMessage:   req.GetErrorMessage(),
		CommandPreview: req.GetCommandPreview(),
		ExitCode:       req.GetExitCode(),
		HasExitCode:    req.GetHasExitCode(),
	}
	if s.postToolUseContextHook != nil {
		out, err := s.postToolUseContextHook(ctx, input)
		if err != nil {
			return "", err
		}
		return sandboxruntime.SanitizeProcessOutput(out.AdditionalContext), nil
	}
	if s.postToolUseHook != nil {
		return "", s.postToolUseHook(ctx, input)
	}
	return "", nil
}

// ID returns the effective session identifier.
func (s *GRPCSession) ID() string {
	return s.id
}

// RunTurn executes a single turn over the bidirectional RunTurn stream.
// At most one RunTurn stream is active per session at any time.
func (s *GRPCSession) RunTurn(ctx context.Context, prompt string, onEvent func(Event)) (TurnSummary, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	s.turnMu.Lock()
	defer s.turnMu.Unlock()

	turnID := "turn-" + uuid.NewString()
	s.setActiveTurnID(turnID)
	defer s.setActiveTurnID("")

	turnCtx, cancelTurn := context.WithCancel(ctx)
	defer cancelTurn()

	stream, err := s.client.RunTurn(turnCtx)
	if err != nil {
		return TurnSummary{}, err
	}

	state := &turnRunState{
		session: s,
		ctx:     turnCtx,
		cancel:  cancelTurn,
		stream:  stream,
		onEvent: onEvent,
	}

	if err := state.send(&harnessv1.HostTurnFrame{
		Payload: &harnessv1.HostTurnFrame_StartTurn{
			StartTurn: &harnessv1.StartTurnRequest{
				SessionId: s.id,
				TurnId:    turnID,
				Prompt:    prompt,
			},
		},
	}); err != nil {
		return TurnSummary{}, err
	}

	for {
		frame, recvErr := stream.Recv()
		if recvErr != nil {
			return TurnSummary{}, state.receiveFailure(ctx, recvErr)
		}
		summary, done, err := state.handleFrame(frame)
		if done {
			return summary, err
		}
	}
}

func (s *GRPCSession) invokeHostTool(ctx context.Context, req *harnessv1.InvokeHostToolRequest) *harnessv1.InvokeHostToolResponse {
	handler := s.toolHandlers[req.GetToolName()]
	if handler == nil {
		return &harnessv1.InvokeHostToolResponse{
			ToolCallId:       req.GetToolCallId(),
			ResultType:       harnessv1.HostToolResultType_HOST_TOOL_RESULT_TYPE_FAILURE,
			TextResultForLlm: fmt.Sprintf("host tool %q is not registered", req.GetToolName()),
			HandlerError:     fmt.Sprintf("unknown host tool %q", req.GetToolName()),
		}
	}

	out, err := handler(ctx, ToolInvocation{
		ToolCallID:    req.GetToolCallId(),
		ToolName:      req.GetToolName(),
		ArgumentsJSON: append([]byte(nil), req.GetArgumentsJson()...),
	})
	if err != nil {
		errMsg := out.HandlerError
		if errMsg == "" {
			errMsg = err.Error()
		}
		text := out.TextResultForLLM
		if text == "" {
			text = errMsg
		}
		return &harnessv1.InvokeHostToolResponse{
			ToolCallId:       req.GetToolCallId(),
			ResultType:       harnessv1.HostToolResultType_HOST_TOOL_RESULT_TYPE_FAILURE,
			TextResultForLlm: text,
			HandlerError:     errMsg,
		}
	}

	resultType := toProtoHostToolResultType(out.ResultType)
	if resultType == harnessv1.HostToolResultType_HOST_TOOL_RESULT_TYPE_UNSPECIFIED {
		resultType = harnessv1.HostToolResultType_HOST_TOOL_RESULT_TYPE_SUCCESS
	}
	return &harnessv1.InvokeHostToolResponse{
		ToolCallId:       req.GetToolCallId(),
		ResultType:       resultType,
		TextResultForLlm: out.TextResultForLLM,
		HandlerError:     out.HandlerError,
	}
}

func (s *GRPCSession) setActiveTurnID(turnID string) {
	s.activeTurnMu.Lock()
	s.activeTurnID = turnID
	s.activeTurnMu.Unlock()
}

func (s *GRPCSession) currentTurnID() string {
	s.activeTurnMu.Lock()
	defer s.activeTurnMu.Unlock()
	return s.activeTurnID
}

// Abort invokes unary AbortTurn without acquiring the RunTurn mutex so StallWatchdog
// or immediate human pause can interrupt a blocked turn immediately.
func (s *GRPCSession) Abort(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	sessionID := s.id
	turnID := s.currentTurnID()
	if err := validateAbortTurn(sessionID, turnID); err != nil {
		return err
	}
	resp, err := s.client.AbortTurn(ctx, &harnessv1.AbortTurnRequest{
		SessionId: sessionID,
		TurnId:    turnID,
	})
	if err != nil {
		return err
	}
	if resp.GetError() != nil {
		return fromProtoError(resp.GetError())
	}
	return nil
}

// Resume invokes unary ResumeSession for the session.
func (s *GRPCSession) Resume(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateSessionID(s.id); err != nil {
		return err
	}
	resp, err := s.client.ResumeSession(ctx, &harnessv1.ResumeSessionRequest{
		SessionId: s.id,
	})
	if err != nil {
		return err
	}
	if resp.GetError() != nil {
		return fromProtoError(resp.GetError())
	}
	return nil
}

// ReadMCPResource invokes unary ReadMCPResource for the session.
func (s *GRPCSession) ReadMCPResource(ctx context.Context, serverName, uri string) ([]MCPResourceContent, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateReadMCPResource(s.id, serverName, uri); err != nil {
		return nil, err
	}
	resp, err := s.client.ReadMCPResource(ctx, &harnessv1.ReadMCPResourceRequest{
		SessionId:  s.id,
		ServerName: serverName,
		Uri:        uri,
	})
	if err != nil {
		return nil, err
	}
	if resp.GetError() != nil {
		return nil, fromProtoError(resp.GetError())
	}
	contents := make([]MCPResourceContent, 0, len(resp.GetContents()))
	for _, item := range resp.GetContents() {
		contents = append(contents, MCPResourceContent{
			URI:      item.GetUri(),
			MIMEType: item.GetMimeType(),
			Text:     item.GetText(),
			Blob:     append([]byte(nil), item.GetBlob()...),
			Meta:     maps.Clone(item.GetMeta()),
		})
	}
	return contents, nil
}

// Close destroys the plugin session via CloseSession.
func (s *GRPCSession) Close(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateSessionID(s.id); err != nil {
		return err
	}
	resp, err := s.client.CloseSession(ctx, &harnessv1.CloseSessionRequest{
		SessionId: s.id,
	})
	if err != nil {
		return err
	}
	if resp.GetError() != nil {
		return fromProtoError(resp.GetError())
	}
	return nil
}

// MaterializeProviderConfig resolves provider secret references in memory via lookupEnv
// for delivery solely over AutoMTLS OpenSessionRequest. Headers must already be
// converted from cty by the internal/harness adapter.
func MaterializeProviderConfig(
	cfg ProviderInput,
	wireModel, modelID string,
	lookupEnv func(string) (string, bool),
) (ProviderConfig, error) {
	if lookupEnv == nil {
		lookupEnv = os.LookupEnv
	}
	out := ProviderConfig{
		Type:      cfg.Type,
		BaseURL:   cfg.Endpoint,
		Headers:   maps.Clone(cfg.Headers),
		ModelID:   modelID,
		WireModel: wireModel,
	}
	if cfg.WireAPI != nil {
		out.WireAPI = *cfg.WireAPI
	}
	if cfg.Transport != nil {
		out.Transport = *cfg.Transport
	}

	switch {
	case cfg.APIKey != nil:
		out.APIKey = *cfg.APIKey
	case cfg.APIKeyRef != nil:
		val, ok := lookupEnv(*cfg.APIKeyRef)
		if !ok || strings.TrimSpace(val) == "" {
			return ProviderConfig{}, fmt.Errorf("provider api_key_ref environment variable %q is not set or empty", *cfg.APIKeyRef)
		}
		out.APIKey = val
	case cfg.BearerToken != nil:
		out.BearerToken = *cfg.BearerToken
	case cfg.BearerTokenRef != nil:
		val, ok := lookupEnv(*cfg.BearerTokenRef)
		if !ok || strings.TrimSpace(val) == "" {
			return ProviderConfig{}, fmt.Errorf("provider bearer_token_ref environment variable %q is not set or empty", *cfg.BearerTokenRef)
		}
		out.BearerToken = val
	}
	return out, nil
}

// MaterializeMCPServerConfig resolves MCP HTTP bearer token and stdio env_refs in memory.
func MaterializeMCPServerConfig(cfg mcppkg.Config, lookupEnv func(string) (string, bool)) (MCPServerConfig, error) {
	if lookupEnv == nil {
		lookupEnv = os.LookupEnv
	}
	name := cfg.RuntimeName
	if strings.TrimSpace(name) == "" {
		name = cfg.Name
	}
	out := MCPServerConfig{
		Name:    name,
		Tools:   append([]string(nil), cfg.Tools...),
		Timeout: cfg.Timeout,
	}

	switch cfg.Transport {
	case mcppkg.TransportHTTP:
		if cfg.HTTP == nil {
			return MCPServerConfig{}, fmt.Errorf("mcp server %q http config is nil", name)
		}
		headers := maps.Clone(cfg.HTTP.Headers)
		if headers == nil {
			headers = make(map[string]string)
		}
		if cfg.HTTP.BearerToken != nil {
			headers["Authorization"] = "Bearer " + *cfg.HTTP.BearerToken
		} else if cfg.HTTP.BearerTokenRef != nil {
			token, ok := lookupEnv(*cfg.HTTP.BearerTokenRef)
			if !ok || strings.TrimSpace(token) == "" {
				return MCPServerConfig{}, fmt.Errorf("mcp server %q bearer_token_ref %q is not set or empty", name, *cfg.HTTP.BearerTokenRef)
			}
			headers["Authorization"] = "Bearer " + token
		}
		out.HTTP = &MCPHTTPConfig{
			URL:     cfg.HTTP.URL,
			Headers: headers,
		}

	case mcppkg.TransportStdio:
		if cfg.Stdio == nil {
			return MCPServerConfig{}, fmt.Errorf("mcp server %q stdio config is nil", name)
		}
		env := maps.Clone(cfg.Stdio.Env)
		if env == nil {
			env = make(map[string]string)
		}
		for dstKey, srcEnv := range cfg.Stdio.EnvRefs {
			val, ok := lookupEnv(srcEnv)
			if !ok || strings.TrimSpace(val) == "" {
				return MCPServerConfig{}, fmt.Errorf("mcp server %q env_refs[%q] (%q) is not set or empty", name, dstKey, srcEnv)
			}
			env[dstKey] = val
		}
		out.Stdio = &MCPStdioConfig{
			Command:          cfg.Stdio.Command,
			Args:             append([]string(nil), cfg.Stdio.Args...),
			Env:              env,
			WorkingDirectory: cfg.Stdio.WorkingDirectory,
		}

	default:
		return MCPServerConfig{}, fmt.Errorf("mcp server %q has unsupported transport %q", name, cfg.Transport)
	}

	return out, nil
}

// MaterializeHarnessEnv resolves harness.env_refs from host environment into an in-memory map.
func MaterializeHarnessEnv(envRefs map[string]string, lookupEnv func(string) (string, bool)) (map[string]string, error) {
	if len(envRefs) == 0 {
		return map[string]string{}, nil
	}
	if lookupEnv == nil {
		lookupEnv = os.LookupEnv
	}
	out := make(map[string]string, len(envRefs))
	for dstKey, srcEnv := range envRefs {
		val, ok := lookupEnv(srcEnv)
		if !ok || strings.TrimSpace(val) == "" {
			return nil, fmt.Errorf("harness env_refs[%q] (%q) is not set or empty", dstKey, srcEnv)
		}
		out[dstKey] = val
	}
	return out, nil
}

func toProtoOpenSessionRequest(cfg SessionConfig) *harnessv1.OpenSessionRequest {
	req := &harnessv1.OpenSessionRequest{
		SessionId:             cfg.SessionID,
		ResumeSessionId:       cfg.ResumeSessionID,
		ForkFromSessionId:     cfg.ForkFromSessionID,
		Model:                 cfg.Model,
		Profile:               cfg.Profile,
		ReasoningEffort:       cfg.ReasoningEffort,
		SystemPrompt:          strings.ToValidUTF8(cfg.SystemPrompt, "\uFFFD"),
		WorkingDirectory:      cfg.WorkingDirectory,
		SessionStoreDirectory: cfg.SessionStoreDirectory,
		PermissionMode:        cfg.PermissionMode,
		ContextWindowTokens:   cfg.ContextWindowTokens,
		AutoCompactTokenLimit: cfg.AutoCompactTokenLimit,
		HarnessEnv:            maps.Clone(cfg.HarnessEnv),
		HarnessOptionsJson:    append([]byte(nil), cfg.HarnessOptionsJSON...),
		SkillDirectories:      append([]string(nil), cfg.SkillDirectories...),
		Skills:                append([]string(nil), cfg.Skills...),
		DisabledSkills:        append([]string(nil), cfg.DisabledSkills...),
	}

	if cfg.Provider != nil {
		req.Provider = toProtoProviderConfig(cfg.Provider)
	}

	for _, ht := range cfg.HostTools {
		req.HostTools = append(req.HostTools, toProtoHostToolSpec(ht))
	}

	req.AvailableTools = toProtoToolFilter(cfg.AvailableTools)
	req.ExcludedTools = toProtoToolFilter(cfg.ExcludedTools)

	for _, srv := range cfg.MCPServers {
		req.McpServers = append(req.McpServers, toProtoMCPServerConfig(srv))
	}

	return req
}

func toProtoProviderConfig(cfg *ProviderConfig) *harnessv1.ProviderConfig {
	provider := &harnessv1.ProviderConfig{
		Type:      cfg.Type,
		BaseUrl:   cfg.BaseURL,
		WireApi:   cfg.WireAPI,
		Transport: cfg.Transport,
		Headers:   maps.Clone(cfg.Headers),
		ModelId:   cfg.ModelID,
		WireModel: cfg.WireModel,
	}
	switch {
	case cfg.APIKey != "":
		provider.Auth = &harnessv1.ProviderConfig_ApiKey{ApiKey: cfg.APIKey}
	case cfg.BearerToken != "":
		provider.Auth = &harnessv1.ProviderConfig_BearerToken{BearerToken: cfg.BearerToken}
	}
	return provider
}

func toProtoHostToolSpec(cfg HostToolSpec) *harnessv1.HostToolSpec {
	return &harnessv1.HostToolSpec{
		Name:                 cfg.Name,
		Description:          strings.ToValidUTF8(cfg.Description, "\uFFFD"),
		ParametersJsonSchema: append([]byte(nil), cfg.ParametersJSONSchema...),
	}
}

func toProtoToolFilter(cfg ToolFilter) *harnessv1.ToolFilter {
	if !cfg.Configured {
		return nil
	}
	return &harnessv1.ToolFilter{
		Configured: true,
		Names:      append([]string(nil), cfg.Names...),
	}
}

func toProtoMCPServerConfig(cfg MCPServerConfig) *harnessv1.MCPServerConfig {
	server := &harnessv1.MCPServerConfig{
		Name:      cfg.Name,
		Tools:     append([]string(nil), cfg.Tools...),
		TimeoutMs: int32(cfg.Timeout / time.Millisecond),
	}
	if cfg.HTTP != nil {
		server.Transport = &harnessv1.MCPServerConfig_Http{
			Http: &harnessv1.MCPHTTPTransport{
				Url:     cfg.HTTP.URL,
				Headers: maps.Clone(cfg.HTTP.Headers),
			},
		}
	} else if cfg.Stdio != nil {
		server.Transport = &harnessv1.MCPServerConfig_Stdio{
			Stdio: &harnessv1.MCPStdioTransport{
				Command:          cfg.Stdio.Command,
				Args:             append([]string(nil), cfg.Stdio.Args...),
				Env:              maps.Clone(cfg.Stdio.Env),
				WorkingDirectory: cfg.Stdio.WorkingDirectory,
			},
		}
	}
	return server
}

func toProtoHostToolResultType(t HostToolResultType) harnessv1.HostToolResultType {
	switch t {
	case HostToolResultSuccess:
		return harnessv1.HostToolResultType_HOST_TOOL_RESULT_TYPE_SUCCESS
	case HostToolResultFailure:
		return harnessv1.HostToolResultType_HOST_TOOL_RESULT_TYPE_FAILURE
	default:
		return harnessv1.HostToolResultType_HOST_TOOL_RESULT_TYPE_UNSPECIFIED
	}
}

func fromProtoEvent(ev *harnessv1.SessionEvent) Event {
	out := Event{
		EventID:           ev.GetEventId(),
		TimestampUnixNano: ev.GetTimestampUnixNano(),
		Kind:              fromProtoEventKind(ev.GetKind()),
		MessageID:         ev.GetMessageId(),
		ToolCallID:        ev.GetToolCallId(),
		ToolName:          ev.GetToolName(),
		SubagentName:      ev.GetSubagentName(),
		Text:              ev.GetText(),
		ArgumentsJSON:     append([]byte(nil), ev.GetArgumentsJson()...),
		ResultJSON:        append([]byte(nil), ev.GetResultJson()...),
		ErrorMessage:      ev.GetErrorMessage(),
		RawSDKEventJSON:   append([]byte(nil), ev.GetRawSdkEventJson()...),
		ContextPressure:   fromProtoContextPressure(ev.GetContextPressure()),
	}
	if u := ev.GetUsage(); u != nil {
		out.Usage = &TokenUsage{
			Model:            u.GetModel(),
			APICallID:        u.GetApiCallId(),
			InputTokens:      u.GetInputTokens(),
			OutputTokens:     u.GetOutputTokens(),
			ReasoningTokens:  u.GetReasoningTokens(),
			CacheReadTokens:  u.GetCacheReadTokens(),
			CacheWriteTokens: u.GetCacheWriteTokens(),
		}
	}
	return out
}

func fromProtoDenyFeedbackMode(m harnessv1.DenyFeedbackMode) DenyFeedbackMode {
	switch m {
	case harnessv1.DenyFeedbackMode_DENY_FEEDBACK_MODE_INLINE:
		return DenyFeedbackInline
	case harnessv1.DenyFeedbackMode_DENY_FEEDBACK_MODE_BLIND:
		return DenyFeedbackBlind
	default:
		return DenyFeedbackUnspecified
	}
}

func fromProtoToolCategory(c harnessv1.ToolCategory) ToolCategory {
	switch c {
	case harnessv1.ToolCategory_TOOL_CATEGORY_READ:
		return ToolCategoryRead
	case harnessv1.ToolCategory_TOOL_CATEGORY_WRITE:
		return ToolCategoryWrite
	case harnessv1.ToolCategory_TOOL_CATEGORY_EXEC:
		return ToolCategoryExec
	default:
		return ToolCategoryUnspecified
	}
}

func fromProtoContextPressure(p *harnessv1.ContextPressure) *ContextPressure {
	if p == nil {
		return nil
	}
	return &ContextPressure{
		Known:                     p.GetKnown(),
		CurrentContextTokens:      p.GetCurrentContextTokens(),
		ReportedWindowTokens:      p.GetReportedWindowTokens(),
		EffectiveAutoCompactLimit: p.GetEffectiveAutoCompactLimit(),
		FillRatio:                 p.GetFillRatio(),
	}
}

func fromProtoEventKind(k harnessv1.SessionEventKind) EventKind {
	switch k {
	case harnessv1.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_MESSAGE_DELTA:
		return EventAssistantMessageDelta
	case harnessv1.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_MESSAGE:
		return EventAssistantMessage
	case harnessv1.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_REASONING_DELTA:
		return EventAssistantReasoningDelta
	case harnessv1.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_REASONING:
		return EventAssistantReasoning
	case harnessv1.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_USAGE:
		return EventAssistantUsage
	case harnessv1.SessionEventKind_SESSION_EVENT_KIND_ASSISTANT_TOOL_CALL_DELTA:
		return EventAssistantToolCallDelta
	case harnessv1.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_START:
		return EventToolExecutionStart
	case harnessv1.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_PROGRESS:
		return EventToolExecutionProgress
	case harnessv1.SessionEventKind_SESSION_EVENT_KIND_TOOL_SHELL_OUTPUT:
		return EventToolShellOutput
	case harnessv1.SessionEventKind_SESSION_EVENT_KIND_TOOL_EXECUTION_COMPLETE:
		return EventToolExecutionComplete
	case harnessv1.SessionEventKind_SESSION_EVENT_KIND_SUBAGENT_STARTED:
		return EventSubagentStarted
	case harnessv1.SessionEventKind_SESSION_EVENT_KIND_SUBAGENT_COMPLETED:
		return EventSubagentCompleted
	case harnessv1.SessionEventKind_SESSION_EVENT_KIND_SUBAGENT_FAILED:
		return EventSubagentFailed
	case harnessv1.SessionEventKind_SESSION_EVENT_KIND_SESSION_WARNING:
		return EventSessionWarning
	case harnessv1.SessionEventKind_SESSION_EVENT_KIND_SESSION_IDLE:
		return EventSessionIdle
	case harnessv1.SessionEventKind_SESSION_EVENT_KIND_CONTEXT_PRESSURE:
		return EventContextPressure
	case harnessv1.SessionEventKind_SESSION_EVENT_KIND_COMPACTION_COMPLETED:
		return EventCompactionCompleted
	default:
		return EventUnspecified
	}
}

func fromProtoError(ed *harnessv1.ErrorDetail) *HarnessError {
	if ed == nil {
		return nil
	}
	return &HarnessError{
		Category:       fromProtoErrorCategory(ed.GetCategory()),
		HTTPStatusCode: ed.GetHttpStatusCode(),
		Message:        ed.GetMessage(),
	}
}

// IsUnsupportedCapability reports whether err carries the structured
// ERROR_CATEGORY_UNSUPPORTED_CAPABILITY harness error. It unwraps, so callers never need to match
// error strings when mapping unsupported features to HTTP 422.
func IsUnsupportedCapability(err error) bool {
	return hasErrorCategory(err, ErrorCategoryUnsupportedCapability)
}

// IsSessionNotFound reports whether err carries the structured
// ERROR_CATEGORY_SESSION_NOT_FOUND harness error, for mapping to HTTP 404.
func IsSessionNotFound(err error) bool {
	return hasErrorCategory(err, ErrorCategorySessionNotFound)
}

func hasErrorCategory(err error, category ErrorCategory) bool {
	if err == nil {
		return false
	}
	var harnessErr *HarnessError
	if !errors.As(err, &harnessErr) || harnessErr == nil {
		return false
	}
	return harnessErr.Category == category
}

func fromProtoErrorCategory(c harnessv1.ErrorCategory) ErrorCategory {
	switch c {
	case harnessv1.ErrorCategory_ERROR_CATEGORY_TRANSIENT:
		return ErrorCategoryTransient
	case harnessv1.ErrorCategory_ERROR_CATEGORY_RATE_LIMIT:
		return ErrorCategoryRateLimit
	case harnessv1.ErrorCategory_ERROR_CATEGORY_AUTHENTICATION:
		return ErrorCategoryAuthentication
	case harnessv1.ErrorCategory_ERROR_CATEGORY_AUTHORIZATION:
		return ErrorCategoryAuthorization
	case harnessv1.ErrorCategory_ERROR_CATEGORY_QUOTA:
		return ErrorCategoryQuota
	case harnessv1.ErrorCategory_ERROR_CATEGORY_CONTEXT_LIMIT:
		return ErrorCategoryContextLimit
	case harnessv1.ErrorCategory_ERROR_CATEGORY_SESSION_NOT_FOUND:
		return ErrorCategorySessionNotFound
	case harnessv1.ErrorCategory_ERROR_CATEGORY_UNSUPPORTED_CAPABILITY:
		return ErrorCategoryUnsupportedCapability
	case harnessv1.ErrorCategory_ERROR_CATEGORY_INTERNAL:
		return ErrorCategoryInternal
	default:
		return ErrorCategoryUnspecified
	}
}
