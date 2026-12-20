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
	goruntime "runtime"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/go-plugin"
	pluginrunner "github.com/hashicorp/go-plugin/runner"
	sdk "github.com/lonegunmanb/nib/sdk/go"
	harnessv2 "github.com/lonegunmanb/nib/sdk/go/harnessv2"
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
	// V2Only selects the nib.harness.v2 handshake exclusively instead of the default
	// v1-first automatic negotiation. Use this when a dual-protocol executable serves both
	// protocols and the caller requires the v2 harness client.
	V2Only bool
}

// defaultOpenSessionRPCTimeout bounds a single OpenSession RPC when the caller supplies no
// deadline. A dead plugin TCP endpoint must never be able to pin the host indefinitely.
const defaultOpenSessionRPCTimeout = 45 * time.Second

// Relauncher is implemented by session openers that can restart a dead underlying plugin
// process and reconnect before resuming a session.
type Relauncher interface {
	Relaunch(ctx context.Context) error
}

// GenerationRelauncher is implemented by session openers that can recover a dead plugin while
// ignoring stale failures from an already-replaced plugin generation. A failedGeneration of 0
// means the caller could not determine which generation failed.
type GenerationRelauncher interface {
	RelaunchGeneration(ctx context.Context, failedGeneration uint64) error
}

// SessionGenerationReporter is implemented by Session handles that report the plugin generation
// that created them so stale reopen failures can reuse a newer healthy generation.
type SessionGenerationReporter interface {
	SessionGeneration() uint64
}

// SessionGenerationLookup is optionally implemented by openers that remember which generation
// opened a session ID, letting reopen callers detect stale session handles by ID alone.
type SessionGenerationLookup interface {
	SessionGenerationByID(sessionID string) (uint64, bool)
}

type failedGenerationContextKey struct{}

// WithFailedGeneration annotates ctx with the plugin generation whose RPC failed.
func WithFailedGeneration(ctx context.Context, generation uint64) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, failedGenerationContextKey{}, generation)
}

// FailedGenerationFromContext returns the failed plugin generation carried by ctx, if any.
func FailedGenerationFromContext(ctx context.Context) (uint64, bool) {
	if ctx == nil {
		return 0, false
	}
	generation, ok := ctx.Value(failedGenerationContextKey{}).(uint64)
	return generation, ok
}

// SessionGeneration reports the plugin generation that created sess when it exposes one.
func SessionGeneration(sess Session) (uint64, bool) {
	reporter, ok := sess.(SessionGenerationReporter)
	if !ok {
		return 0, false
	}
	return reporter.SessionGeneration(), true
}

// ErrRelaunchUnsupported reports that an opener wraps an externally managed connection and has
// no launch template to restart. Callers fall back to opening again on the existing connection.
var ErrRelaunchUnsupported = errors.New("harness opener does not support relaunch")

// ErrOpenerClosed reports that an opener was explicitly closed and cannot implicitly restart its
// plugin again. Callers must issue an explicit Relaunch to start a new generation.
var ErrOpenerClosed = errors.New("harness opener is closed")

// GRPCClientOpener implements Opener over a hashicorp/go-plugin AutoMTLS gRPC client.
type GRPCClientOpener struct {
	mu                 sync.RWMutex
	pluginClient       *plugin.Client
	addr               net.Addr
	rpcClient          harnessv1.AgentHarnessClient
	rpcClientV2        harnessv2.AgentHarnessClient
	socketDir          string
	socketPath         string
	generation         uint64
	procCancel         context.CancelFunc
	forceStop          func(context.Context) error
	pendingRetire      <-chan struct{}
	closed             bool
	sessionGenerations map[string]uint64
	buildConfig        func() (*plugin.ClientConfig, error)
	appendSanitizers   bool
	runnerSocket       bool
	// OpenTimeout bounds OpenSession when ctx carries no deadline. Values <= 0 use a 45s default.
	OpenTimeout time.Duration

	relaunchOnce sync.Once
	relaunchSem  chan struct{}
}

var _ Opener = (*GRPCClientOpener)(nil)
var _ Relauncher = (*GRPCClientOpener)(nil)
var _ GenerationRelauncher = (*GRPCClientOpener)(nil)
var _ SessionGenerationLookup = (*GRPCClientOpener)(nil)

// NewGRPCClientOpener wraps an already-connected AgentHarnessClient as an Opener.
func NewGRPCClientOpener(client harnessv1.AgentHarnessClient) *GRPCClientOpener {
	return &GRPCClientOpener{rpcClient: client}
}

// NewGRPCClientOpenerV2 wraps an already-connected nib.harness.v2 AgentHarnessClient.
func NewGRPCClientOpenerV2(client harnessv2.AgentHarnessClient) *GRPCClientOpener {
	return &GRPCClientOpener{rpcClientV2: client}
}

// v2GRPCPlugin adapts the nib.harness.v2 client for hashicorp/go-plugin's Dispense boundary.
type v2GRPCPlugin struct {
	plugin.NetRPCUnsupportedPlugin
}

func (p *v2GRPCPlugin) GRPCServer(_ *plugin.GRPCBroker, _ *grpc.Server) error {
	return errors.New("v2 harness plugin server is not supported by the host client")
}

func (p *v2GRPCPlugin) GRPCClient(_ context.Context, _ *plugin.GRPCBroker, conn *grpc.ClientConn) (any, error) {
	return harnessv2.NewAgentHarnessClient(conn), nil
}

func isHarnessV1Config(cfg *plugin.ClientConfig) bool {
	if cfg == nil {
		return false
	}
	return cfg.MagicCookieKey == harnessplugin.Handshake.MagicCookieKey
}

func v2ClientConfig(cfg *plugin.ClientConfig) *plugin.ClientConfig {
	cloned := cloneClientConfig(cfg)
	cloned.HandshakeConfig = sdk.Handshake
	cloned.Plugins = plugin.PluginSet{sdk.PluginName: &v2GRPCPlugin{}}
	return cloned
}

func isV2ClientConfig(cfg *plugin.ClientConfig) bool {
	return cfg != nil && cfg.MagicCookieKey == sdk.Handshake.MagicCookieKey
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
	cfg := &plugin.ClientConfig{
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
	if opts.V2Only {
		return v2ClientConfig(cfg)
	}
	return cfg
}

// NewOpenerFromClientConfig starts and connects a plugin.Client using the given configuration.
func NewOpenerFromClientConfig(cfg *plugin.ClientConfig) (*GRPCClientOpener, error) {
	return newOpenerFromClientConfig(cfg, true)
}

// NewRunnerOpener starts and connects a plugin using a caller-supplied runner factory while
// retaining the runtime's owned short socket directory setup and default v1-to-v2 negotiation.
// Set OpenerOptions.V2Only to select the v2 handshake exclusively.
func NewRunnerOpener(
	runnerFunc func(hclog.Logger, *exec.Cmd, string) (pluginrunner.Runner, error),
	opts OpenerOptions,
) (*GRPCClientOpener, error) {
	if runnerFunc == nil {
		return nil, errors.New("plugin runner function is required")
	}
	cfg := baseClientConfig(opts)
	cfg.RunnerFunc = runnerFunc
	return newOpenerFromClientConfigOptions(cfg, true, true)
}

func newOpenerFromClientConfig(cfg *plugin.ClientConfig, appendSanitizers bool) (*GRPCClientOpener, error) {
	return newOpenerFromClientConfigOptions(cfg, appendSanitizers, false)
}

func newOpenerFromClientConfigOptions(cfg *plugin.ClientConfig, appendSanitizers, ownRunnerSocket bool) (*GRPCClientOpener, error) {
	if cfg == nil {
		return nil, errors.New("plugin client config is required")
	}
	template := cloneClientConfig(cfg)
	started, err := startPluginClientWithOptions(context.Background(), cfg, appendSanitizers, ownRunnerSocket)
	if err != nil {
		return nil, err
	}
	return &GRPCClientOpener{
		pluginClient:     started.client,
		addr:             started.addr,
		rpcClient:        started.rpcClient,
		rpcClientV2:      started.rpcClientV2,
		socketDir:        started.socketDir,
		socketPath:       started.socketPath,
		generation:       1,
		procCancel:       started.cancel,
		forceStop:        started.forceStop,
		appendSanitizers: appendSanitizers,
		runnerSocket:     ownRunnerSocket,
		buildConfig: func() (*plugin.ClientConfig, error) {
			return cloneClientConfig(template), nil
		},
	}, nil
}

// RPCClientV2 returns the current raw v2 harness client, or nil for v1-only or closed openers.
func (o *GRPCClientOpener) RPCClientV2() harnessv2.AgentHarnessClient {
	client, _ := o.snapshotRPCClientV2()
	return client
}

type startedPlugin struct {
	client      *plugin.Client
	addr        net.Addr
	rpcClient   harnessv1.AgentHarnessClient
	rpcClientV2 harnessv2.AgentHarnessClient
	socketDir   string
	socketPath  string
	cancel      context.CancelFunc
	forceStop   func(context.Context) error
}

func (s startedPlugin) close() {
	stopOwnedPlugin(s.client, s.socketDir, s.socketPath, s.cancel, s.forceStop)
}

const forceStopTimeout = 5 * time.Second

func stopOwnedPlugin(
	client *plugin.Client,
	socketDir, socketPath string,
	procCancel context.CancelFunc,
	forceStop func(context.Context) error,
) {
	if procCancel != nil {
		procCancel()
	}
	if forceStop != nil {
		stopCtx, cancel := context.WithTimeout(context.Background(), forceStopTimeout)
		_ = forceStop(stopCtx)
		cancel()
	}
	if client != nil {
		client.Kill()
	}
	removeOwnedSocket(socketDir, socketPath)
}

// removeOwnedSocket removes only the private launch directory or the exact socket file owned by
// one plugin generation. A shared epoch socket directory is never removed, preserving siblings.
func removeOwnedSocket(socketDir, socketPath string) {
	if socketDir != "" {
		_ = os.RemoveAll(socketDir)
		return
	}
	if socketPath != "" {
		_ = os.Remove(socketPath)
	}
}

func unixSocketPath(addr net.Addr) string {
	if unixAddr, ok := addr.(*net.UnixAddr); ok && unixAddr != nil {
		return unixAddr.Name
	}
	return ""
}

type runnerCapture struct {
	mu     sync.Mutex
	runner pluginrunner.Runner
}

func (c *runnerCapture) set(r pluginrunner.Runner) {
	c.mu.Lock()
	c.runner = r
	c.mu.Unlock()
}

func (c *runnerCapture) forceStop(ctx context.Context) error {
	c.mu.Lock()
	r := c.runner
	c.mu.Unlock()
	if r == nil {
		return nil
	}
	stopper, ok := r.(interface{ ForceStop(context.Context) error })
	if !ok {
		return nil
	}
	return stopper.ForceStop(ctx)
}

type launchResources struct {
	socketDir string
	capture   *runnerCapture
}

type launchCancelGuard struct {
	ctx       context.Context
	cancel    context.CancelFunc
	mu        sync.Mutex
	committed bool
	stopped   bool
	stop      chan struct{}
	done      chan struct{}
}

func newLaunchCancelGuard(ctx context.Context, cancel context.CancelFunc) *launchCancelGuard {
	guard := &launchCancelGuard{
		ctx:    ctx,
		cancel: cancel,
		stop:   make(chan struct{}),
		done:   make(chan struct{}),
	}
	go func() {
		defer close(guard.done)
		select {
		case <-ctx.Done():
			guard.mu.Lock()
			if !guard.committed {
				guard.cancel()
			}
			guard.mu.Unlock()
		case <-guard.stop:
		}
	}()
	return guard
}

func (g *launchCancelGuard) commit() error {
	g.mu.Lock()
	if err := g.ctx.Err(); err != nil {
		g.mu.Unlock()
		return err
	}
	g.committed = true
	g.mu.Unlock()
	g.stopWatcher()
	return nil
}

func (g *launchCancelGuard) finish() {
	g.mu.Lock()
	wasCommitted := g.committed
	g.committed = true
	g.mu.Unlock()
	g.stopWatcher()
	if !wasCommitted && g.cancel != nil {
		g.cancel()
	}
}

func (g *launchCancelGuard) stopWatcher() {
	g.mu.Lock()
	if !g.stopped {
		g.stopped = true
		close(g.stop)
	}
	g.mu.Unlock()
	<-g.done
}

func startPluginClientWithOptions(
	ctx context.Context,
	cfg *plugin.ClientConfig,
	appendSanitizers, ownRunnerSocket bool,
) (startedPlugin, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	started, err := startPluginClientOnce(ctx, cfg, appendSanitizers, ownRunnerSocket)
	if err == nil || ctx.Err() != nil || !isHarnessV1Config(cfg) {
		return started, err
	}
	v2Started, v2Err := startPluginClientOnce(ctx, v2ClientConfig(cfg), appendSanitizers, ownRunnerSocket)
	if v2Err == nil {
		return v2Started, nil
	}
	if ctx.Err() != nil {
		return startedPlugin{}, ctx.Err()
	}
	return startedPlugin{}, err
}

func startPluginClientOnce(
	ctx context.Context,
	cfg *plugin.ClientConfig,
	appendSanitizers, ownRunnerSocket bool,
) (startedPlugin, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	procCtx, procCancel := context.WithCancel(context.Background())
	guard := newLaunchCancelGuard(ctx, procCancel)
	defer guard.finish()
	clientCfg, resources, err := prepareClientConfigForLaunch(ctx, procCtx, cfg, appendSanitizers, ownRunnerSocket)
	socketDir := resources.socketDir
	if err != nil {
		return startedPlugin{}, err
	}
	var forceStop func(context.Context) error
	if resources.capture != nil {
		forceStop = resources.capture.forceStop
	}
	if err := ctx.Err(); err != nil {
		removeOwnedSocket(socketDir, "")
		return startedPlugin{}, err
	}
	client := plugin.NewClient(clientCfg)
	started := startedPlugin{socketDir: socketDir, cancel: procCancel, forceStop: forceStop}
	failStart := func(stage string, cause error) (startedPlugin, error) {
		stopOwnedPlugin(client, socketDir, started.socketPath, procCancel, forceStop)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return startedPlugin{}, ctxErr
		}
		return startedPlugin{}, fmt.Errorf("%s: %w", stage, cause)
	}
	addr, err := client.Start()
	if err != nil {
		return failStart("start harness plugin", err)
	}
	started.client = client
	started.addr = addr
	started.socketPath = unixSocketPath(addr)
	rpcClientProtocol, err := client.Client()
	if err != nil {
		return failStart("connect harness plugin client", err)
	}
	if err := waitForPluginPing(ctx, client, rpcClientProtocol, clientCfg.StartTimeout); err != nil {
		return failStart("wait for harness plugin health", err)
	}
	if isV2ClientConfig(clientCfg) {
		return dispenseV2(started, client, rpcClientProtocol, socketDir, procCancel, forceStop, guard)
	}
	raw, err := rpcClientProtocol.Dispense(harnessplugin.PluginName)
	if err != nil {
		return failStart(fmt.Sprintf("dispense %q plugin", harnessplugin.PluginName), err)
	}
	grpcClient, ok := raw.(harnessv1.AgentHarnessClient)
	if !ok {
		return failStart("dispense harness plugin", fmt.Errorf("dispensed plugin %T does not implement AgentHarnessClient", raw))
	}
	if err := guard.commit(); err != nil {
		stopOwnedPlugin(client, socketDir, started.socketPath, procCancel, forceStop)
		return startedPlugin{}, err
	}
	started.rpcClient = grpcClient
	return started, nil
}

func dispenseV2(
	started startedPlugin,
	client *plugin.Client,
	proto plugin.ClientProtocol,
	socketDir string,
	procCancel context.CancelFunc,
	forceStop func(context.Context) error,
	guard *launchCancelGuard,
) (startedPlugin, error) {
	raw, err := proto.Dispense(sdk.PluginName)
	if err != nil {
		stopOwnedPlugin(client, socketDir, started.socketPath, procCancel, forceStop)
		return startedPlugin{}, fmt.Errorf("dispense %q plugin: %w", sdk.PluginName, err)
	}
	grpcClient, ok := raw.(harnessv2.AgentHarnessClient)
	if !ok {
		stopOwnedPlugin(client, socketDir, started.socketPath, procCancel, forceStop)
		return startedPlugin{}, fmt.Errorf("dispensed plugin %T does not implement v2 AgentHarnessClient", raw)
	}
	if err := guard.commit(); err != nil {
		stopOwnedPlugin(client, socketDir, started.socketPath, procCancel, forceStop)
		return startedPlugin{}, err
	}
	started.rpcClientV2 = grpcClient
	return started, nil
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
	return cloneExecCommandContext(context.Background(), cmd)
}

func cloneExecCommandContext(ctx context.Context, cmd *exec.Cmd) *exec.Cmd {
	if cmd == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var args []string
	if len(cmd.Args) > 1 {
		args = append(args, cmd.Args[1:]...)
	}
	cloned := exec.CommandContext(ctx, cmd.Path, args...)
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

func prepareClientConfigBase(ctx context.Context, cfg *plugin.ClientConfig, appendSanitizers bool) (*plugin.ClientConfig, error) {
	if cfg == nil {
		return nil, errors.New("plugin client config is required")
	}
	clientCfg := cloneClientConfig(cfg)
	clientCfg.Cmd = cloneExecCommandContext(ctx, cfg.Cmd)
	if appendSanitizers {
		clientCfg.GRPCDialOptions = append(
			clientCfg.GRPCDialOptions,
			grpc.WithChainUnaryInterceptor(grpcutf8.UnaryClientInterceptor()),
			grpc.WithChainStreamInterceptor(grpcutf8.StreamClientInterceptor()),
		)
	}
	return clientCfg, nil
}

func prepareClientConfigForLaunch(
	startCtx, procCtx context.Context,
	cfg *plugin.ClientConfig,
	appendSanitizers, ownRunnerSocket bool,
) (*plugin.ClientConfig, launchResources, error) {
	clientCfg, err := prepareClientConfigBase(procCtx, cfg, appendSanitizers)
	if err != nil {
		return nil, launchResources{}, err
	}
	var resources launchResources
	if goruntime.GOOS != "windows" && clientCfg.RunnerFunc == nil && clientCfg.Cmd != nil {
		dir, err := createPluginSocketDirWithBudget(pluginSocketDirMaxLen)
		if err != nil {
			return nil, launchResources{}, fmt.Errorf("create plugin socket dir: %w", err)
		}
		resources.socketDir = dir
		// A private socket directory per owned launch guarantees a crashed plugin's Unix socket
		// is removed with the directory instead of leaking in a shared TMPDIR.
		clientCfg.Cmd.Env = setEnvEntry(clientCfg.Cmd.Env, plugin.EnvUnixSocketDir, dir)
	}
	if goruntime.GOOS != "windows" && ownRunnerSocket && clientCfg.RunnerFunc != nil {
		// go-plugin nests plugin-dirXXXX/pluginXXXX under TempDir when a runner factory is used,
		// so reserve the extra bytes inside the OS Unix socket path limit.
		dir, err := createPluginSocketDirWithBudget(runnerSocketDirMaxLen)
		if err != nil {
			return nil, launchResources{}, fmt.Errorf("create plugin socket dir: %w", err)
		}
		resources.socketDir = dir
		clientCfg.UnixSocketConfig = &plugin.UnixSocketConfig{TempDir: dir}
	}
	if clientCfg.RunnerFunc != nil {
		capture := &runnerCapture{}
		orig := clientCfg.RunnerFunc
		clientCfg.RunnerFunc = func(l hclog.Logger, cmd *exec.Cmd, tmpDir string) (pluginrunner.Runner, error) {
			r, err := orig(l, cmd, tmpDir)
			if err == nil {
				capture.set(r)
			}
			return r, err
		}
		resources.capture = capture
	}
	clampStartTimeout(startCtx, clientCfg)
	if err := startCtx.Err(); err != nil {
		removeOwnedSocket(resources.socketDir, "")
		return nil, launchResources{}, err
	}
	return clientCfg, resources, nil
}

const (
	pluginSocketDirMaxLen = 80 // PLUGIN_UNIX_SOCKET_DIR/<pluginXXXXXXXXXX>
	runnerSocketDirMaxLen = 60 // TempDir/plugin-dirXXXXXXXXXX/pluginXXXXXXXXXX
)

func createPluginSocketDirWithBudget(maxSocketDirLen int) (string, error) {
	// Unix socket paths are capped near 108 bytes; a deeply nested TMPDIR plus go-plugin's
	// socket path can exceed that limit, so fall back to the short /tmp path.
	dir, err := os.MkdirTemp("", "s-")
	if err == nil {
		if len(dir) <= maxSocketDirLen {
			return dir, nil
		}
		_ = os.RemoveAll(dir)
	}
	if goruntime.GOOS != "windows" && os.TempDir() != "/tmp" {
		if shortDir, shortErr := os.MkdirTemp("/tmp", "s-"); shortErr == nil {
			return shortDir, nil
		}
	}
	if err != nil {
		return "", err
	}
	return "", errors.New("plugin socket directory path is too long")
}

func setEnvEntry(env []string, key, value string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	for _, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			continue
		}
		out = append(out, entry)
	}
	return append(out, prefix+value)
}

func clampStartTimeout(ctx context.Context, cfg *plugin.ClientConfig) {
	deadline, ok := ctx.Deadline()
	if !ok {
		return
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		remaining = time.Nanosecond
	}
	if cfg.StartTimeout <= 0 || remaining < cfg.StartTimeout {
		cfg.StartTimeout = remaining
	}
}

func waitForPluginPing(ctx context.Context, client *plugin.Client, proto plugin.ClientProtocol, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	if timeout > 10*time.Second {
		timeout = 10 * time.Second
	}
	deadline := time.Now().Add(timeout)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := pingPlugin(ctx, proto)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if client.Exited() || time.Now().After(deadline) {
			return err
		}
		timer := time.NewTimer(50 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func pingPlugin(ctx context.Context, proto plugin.ClientProtocol) error {
	errCh := make(chan error, 1)
	go func() {
		errCh <- proto.Ping()
	}()
	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (o *GRPCClientOpener) snapshotRPCClient() (harnessv1.AgentHarnessClient, uint64) {
	if o == nil {
		return nil, 0
	}
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.rpcClient, o.generation
}

func (o *GRPCClientOpener) snapshotRPCClientV2() (harnessv2.AgentHarnessClient, uint64) {
	if o == nil {
		return nil, 0
	}
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.rpcClientV2, o.generation
}

func (o *GRPCClientOpener) canRelaunch() bool {
	if o == nil {
		return false
	}
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.buildConfig != nil
}

func (o *GRPCClientOpener) relaunchGate() chan struct{} {
	o.relaunchOnce.Do(func() {
		o.relaunchSem = make(chan struct{}, 1)
	})
	return o.relaunchSem
}

func (o *GRPCClientOpener) acquireRelaunch(ctx context.Context) error {
	gate := o.relaunchGate()
	select {
	case gate <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (o *GRPCClientOpener) deadState() (uint64, bool) {
	if o == nil {
		return 0, false
	}
	o.mu.RLock()
	defer o.mu.RUnlock()
	if o.buildConfig == nil {
		return 0, false
	}
	dead := o.pluginClient == nil || (o.rpcClient == nil && o.rpcClientV2 == nil) || o.pluginClient.Exited()
	return o.generation, dead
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
	if ctx == nil {
		ctx = context.Background()
	}
	gen, dead := o.deadState()
	if !dead {
		return nil
	}
	return o.ensureReplacement(ctx, gen)
}

func (o *GRPCClientOpener) ensureReplacement(ctx context.Context, failedGen uint64) error {
	return o.relaunch(ctx, false, failedGen)
}

// Relaunch kills the current plugin client and starts a fresh one from the opener's template
// configuration, preserving its command, environment, sandbox runner, and proxy wiring.
func (o *GRPCClientOpener) Relaunch(ctx context.Context) error {
	return o.relaunch(ctx, true, 0)
}

// RelaunchGeneration replaces the plugin only when the failed generation is still current, so a
// late error from an old handle never kills a healthy newer replacement.
func (o *GRPCClientOpener) RelaunchGeneration(ctx context.Context, failedGeneration uint64) error {
	return o.relaunch(ctx, false, failedGeneration)
}

const detachedClientKillTimeout = 2 * time.Second

type oldPluginLaunch struct {
	client     *plugin.Client
	socketDir  string
	socketPath string
	procCancel context.CancelFunc
	forceStop  func(context.Context) error
}

func (o *GRPCClientOpener) relaunch(ctx context.Context, force bool, failedGen uint64) error {
	if o == nil {
		return errors.New("opener is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := o.acquireRelaunch(ctx); err != nil {
		return err
	}
	defer func() { <-o.relaunchGate() }()
	if err := o.waitPendingRetire(ctx); err != nil {
		return err
	}
	cfg, old, skip, err := o.beginRelaunch(ctx, force, failedGen)
	if retireErr := o.retireOldPlugin(ctx, old); retireErr != nil {
		return retireErr
	}
	if err != nil || skip {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	started, err := launchWithContextOptions(ctx, cfg, o.appendSanitizers, o.runnerSocket)
	if err != nil {
		return err
	}
	o.publishRelaunch(started)
	return nil
}

func (o *GRPCClientOpener) waitPendingRetire(ctx context.Context) error {
	o.mu.Lock()
	pending := o.pendingRetire
	o.mu.Unlock()
	if pending == nil {
		return nil
	}
	select {
	case <-pending:
		o.mu.Lock()
		if o.pendingRetire == pending {
			o.pendingRetire = nil
		}
		o.mu.Unlock()
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// retireOldPlugin removes the old generation's owned socket and shuts its client down without
// letting a wedged controller Shutdown hold the relaunch gate forever. Cancellation returns
// promptly while an owned exec process is force-stopped in the background; the next relaunch
// fences on that completion before binding a replacement on the same fixed role port.
func (o *GRPCClientOpener) retireOldPlugin(ctx context.Context, old oldPluginLaunch) error {
	removeOwnedSocket(old.socketDir, old.socketPath)
	if old.procCancel != nil {
		old.procCancel()
	}
	if old.client == nil {
		o.stopRetiredPlugin(old)
		return nil
	}
	done := make(chan struct{})
	go func() {
		old.client.Kill()
		close(done)
	}()
	timer := time.NewTimer(detachedClientKillTimeout)
	defer timer.Stop()
	select {
	case <-done:
		return nil
	case <-timer.C:
		o.stopRetiredPlugin(old)
		return nil
	case <-ctx.Done():
		o.startPendingRetire(old)
		return ctx.Err()
	}
}

func (o *GRPCClientOpener) stopRetiredPlugin(old oldPluginLaunch) {
	if old.forceStop == nil {
		return
	}
	stopCtx, cancel := context.WithTimeout(context.Background(), forceStopTimeout)
	defer cancel()
	_ = old.forceStop(stopCtx)
}

func (o *GRPCClientOpener) startPendingRetire(old oldPluginLaunch) {
	if old.forceStop == nil {
		return
	}
	done := make(chan struct{})
	o.mu.Lock()
	o.pendingRetire = done
	o.mu.Unlock()
	go func() {
		defer close(done)
		o.stopRetiredPlugin(old)
	}()
}

type pluginStartResult struct {
	started startedPlugin
	err     error
}

// launchWithContext starts the plugin in the background so an attempt's cancellation returns
// promptly even if go-plugin's handshake blocks. A late success is closed, never published.
func launchWithContextOptions(
	ctx context.Context,
	cfg *plugin.ClientConfig,
	appendSanitizers, ownRunnerSocket bool,
) (startedPlugin, error) {
	results := make(chan pluginStartResult, 1)
	go func() {
		started, err := startPluginClientWithOptions(ctx, cfg, appendSanitizers, ownRunnerSocket)
		results <- pluginStartResult{started: started, err: err}
	}()
	select {
	case <-ctx.Done():
		go func() {
			if res := <-results; res.err == nil {
				res.started.close()
			}
		}()
		return startedPlugin{}, ctx.Err()
	case res := <-results:
		if res.err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return startedPlugin{}, ctxErr
			}
			return startedPlugin{}, res.err
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			res.started.close()
			return startedPlugin{}, ctxErr
		}
		return res.started, nil
	}
}

func (o *GRPCClientOpener) beginRelaunch(
	ctx context.Context,
	force bool,
	failedGen uint64,
) (*plugin.ClientConfig, oldPluginLaunch, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, oldPluginLaunch{}, false, err
	}
	o.mu.Lock()
	if o.buildConfig == nil {
		o.mu.Unlock()
		return nil, oldPluginLaunch{}, false, ErrRelaunchUnsupported
	}
	if o.closed && !force {
		o.mu.Unlock()
		return nil, oldPluginLaunch{}, false, ErrOpenerClosed
	}
	alive := o.pluginClient != nil && (o.rpcClient != nil || o.rpcClientV2 != nil) && !o.pluginClient.Exited()
	if !force && o.generation != failedGen && alive {
		o.mu.Unlock()
		return nil, oldPluginLaunch{}, true, nil
	}
	old := oldPluginLaunch{
		client:     o.pluginClient,
		socketDir:  o.socketDir,
		socketPath: o.socketPath,
		procCancel: o.procCancel,
		forceStop:  o.forceStop,
	}
	o.pluginClient = nil
	o.addr = nil
	o.rpcClient = nil
	o.rpcClientV2 = nil
	o.socketDir = ""
	o.socketPath = ""
	o.forceStop = nil
	o.procCancel = nil
	buildConfig := o.buildConfig
	o.mu.Unlock()
	cfg, err := buildConfig()
	if err != nil {
		return nil, old, false, err
	}
	return cfg, old, false, nil
}

func (o *GRPCClientOpener) publishRelaunch(started startedPlugin) {
	o.mu.Lock()
	o.pluginClient = started.client
	o.addr = started.addr
	o.rpcClient = started.rpcClient
	o.rpcClientV2 = started.rpcClientV2
	o.socketDir = started.socketDir
	o.socketPath = started.socketPath
	o.procCancel = started.cancel
	o.forceStop = started.forceStop
	o.generation++
	o.closed = false
	o.mu.Unlock()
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
	gate := o.relaunchGate()
	gate <- struct{}{}
	defer func() { <-gate }()
	o.mu.Lock()
	client := o.pluginClient
	socketDir := o.socketDir
	socketPath := o.socketPath
	procCancel := o.procCancel
	forceStop := o.forceStop
	o.pluginClient = nil
	o.addr = nil
	o.rpcClient = nil
	o.rpcClientV2 = nil
	o.socketDir = ""
	o.socketPath = ""
	o.procCancel = nil
	o.forceStop = nil
	o.closed = true
	o.mu.Unlock()
	if client != nil {
		client.Kill()
	}
	if procCancel != nil {
		procCancel()
	}
	if forceStop != nil {
		stopCtx, cancel := context.WithTimeout(context.Background(), forceStopTimeout)
		_ = forceStop(stopCtx)
		cancel()
	}
	removeOwnedSocket(socketDir, socketPath)
	return nil
}

func (o *GRPCClientOpener) rememberSessionGeneration(sessionID string, generation uint64) {
	if o == nil || sessionID == "" {
		return
	}
	o.mu.Lock()
	if o.sessionGenerations == nil {
		o.sessionGenerations = make(map[string]uint64)
	}
	o.sessionGenerations[sessionID] = generation
	o.mu.Unlock()
}

// SessionGenerationByID returns the plugin generation that last opened sessionID.
func (o *GRPCClientOpener) SessionGenerationByID(sessionID string) (uint64, bool) {
	if o == nil || sessionID == "" {
		return 0, false
	}
	o.mu.RLock()
	defer o.mu.RUnlock()
	generation, ok := o.sessionGenerations[sessionID]
	return generation, ok
}

func (o *GRPCClientOpener) getCapabilitiesRPC(ctx context.Context) (*harnessv1.GetCapabilitiesResponse, uint64, error) {
	rpcClient, gen := o.snapshotRPCClient()
	if rpcClient == nil {
		return nil, gen, errors.New("harness opener is not connected")
	}
	resp, err := rpcClient.GetCapabilities(ctx, &harnessv1.GetCapabilitiesRequest{})
	return resp, gen, err
}

// Capabilities queries the plugin's GetCapabilities RPC.
func (o *GRPCClientOpener) Capabilities(ctx context.Context) (Capabilities, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := o.EnsureAlive(ctx); err != nil {
		return Capabilities{}, err
	}
	if v2Client, _ := o.snapshotRPCClientV2(); v2Client != nil {
		return o.capabilitiesV2(ctx)
	}
	resp, gen, err := o.getCapabilitiesRPC(ctx)
	if err != nil && o.canRelaunch() && ctx.Err() == nil && isRelaunchableTransportError(err) {
		if relaunchErr := o.ensureReplacement(ctx, gen); relaunchErr == nil {
			resp, _, err = o.getCapabilitiesRPC(ctx)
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

func (o *GRPCClientOpener) getCapabilitiesRPCV2(ctx context.Context) (*harnessv2.GetCapabilitiesResponse, uint64, error) {
	rpcClient, gen := o.snapshotRPCClientV2()
	if rpcClient == nil {
		return nil, gen, errors.New("harness opener is not connected")
	}
	resp, err := rpcClient.GetCapabilities(ctx, &harnessv2.GetCapabilitiesRequest{})
	return resp, gen, err
}

func (o *GRPCClientOpener) capabilitiesV2(ctx context.Context) (Capabilities, error) {
	resp, gen, err := o.getCapabilitiesRPCV2(ctx)
	if err != nil && o.canRelaunch() && ctx.Err() == nil && isRelaunchableTransportError(err) {
		if relaunchErr := o.ensureReplacement(ctx, gen); relaunchErr == nil {
			resp, _, err = o.getCapabilitiesRPCV2(ctx)
		}
	}
	if err != nil {
		return Capabilities{}, err
	}
	return fromV2GetCapabilitiesResponse(resp), nil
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
	if v2Client, _ := o.snapshotRPCClientV2(); v2Client != nil {
		return o.openSessionV2(ctx, cfg)
	}
	req := toProtoOpenSessionRequest(cfg)
	resp, rpcClient, gen, err := o.openSessionRPC(ctx, req)
	if err != nil && o.canRelaunch() && ctx.Err() == nil && isRelaunchableTransportError(err) {
		if relaunchErr := o.ensureReplacement(ctx, gen); relaunchErr == nil {
			resp, rpcClient, gen, err = o.openSessionRPC(ctx, req)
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
	o.rememberSessionGeneration(sessionID, gen)

	handlers := make(map[string]ToolHandler, len(cfg.ToolHandlers))
	for name, h := range cfg.ToolHandlers {
		handlers[name] = h
	}

	return &GRPCSession{
		id:                     sessionID,
		client:                 rpcClient,
		generation:             gen,
		preToolUseHook:         cfg.PreToolUseHook,
		preToolUseRewriteHook:  cfg.PreToolUseRewriteHook,
		postToolUseHook:        cfg.PostToolUseHook,
		postToolUseContextHook: cfg.PostToolUseContextHook,
		toolHandlers:           handlers,
	}, nil
}

func (o *GRPCClientOpener) openSessionV2(ctx context.Context, cfg SessionConfig) (Session, error) {
	req := toV2ProtoOpenSessionRequest(cfg)
	resp, rpcClient, gen, err := o.openSessionRPCV2(ctx, req)
	if err != nil && o.canRelaunch() && ctx.Err() == nil && isRelaunchableTransportError(err) {
		if relaunchErr := o.ensureReplacement(ctx, gen); relaunchErr == nil {
			resp, rpcClient, gen, err = o.openSessionRPCV2(ctx, req)
		}
	}
	if err != nil {
		return nil, err
	}
	if resp.GetError() != nil {
		return nil, fromV2ProtoError(resp.GetError())
	}
	sessionID := resp.GetSessionId()
	if sessionID == "" {
		sessionID = cfg.SessionID
	}
	o.rememberSessionGeneration(sessionID, gen)
	return newV2GRPCSession(sessionID, rpcClient, gen, cfg), nil
}

func (o *GRPCClientOpener) openSessionRPCV2(
	ctx context.Context,
	req *harnessv2.OpenSessionRequest,
) (*harnessv2.OpenSessionResponse, harnessv2.AgentHarnessClient, uint64, error) {
	rpcClient, gen := o.snapshotRPCClientV2()
	if rpcClient == nil {
		return nil, nil, gen, errors.New("harness opener is not connected")
	}
	callCtx, cancel := o.openCallContext(ctx)
	defer cancel()
	resp, err := rpcClient.OpenSession(callCtx, req)
	return resp, rpcClient, gen, err
}

func (o *GRPCClientOpener) openSessionRPC(
	ctx context.Context,
	req *harnessv1.OpenSessionRequest,
) (*harnessv1.OpenSessionResponse, harnessv1.AgentHarnessClient, uint64, error) {
	rpcClient, gen := o.snapshotRPCClient()
	if rpcClient == nil {
		return nil, nil, gen, errors.New("harness opener is not connected")
	}
	callCtx, cancel := o.openCallContext(ctx)
	defer cancel()
	resp, err := rpcClient.OpenSession(callCtx, req)
	return resp, rpcClient, gen, err
}

func isRelaunchableTransportError(err error) bool {
	if err == nil {
		return false
	}
	if _, ok := status.FromError(err); ok {
		return status.Code(err) == codes.Unavailable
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
