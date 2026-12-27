package process

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/lonegunmanb/sofa/nib/grpcutf8"
	nibexecutorv1 "github.com/lonegunmanb/sofa/nib/pkg/nibexecutor/v1"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/executor/grpccontrol"
)

// ProtocolVersion is the executor plugin protocol version spoken by this host.
const ProtocolVersion uint32 = 2

const (
	controlRPCTimeout   = 2 * time.Second
	forceKillReapPeriod = 2 * time.Second
	pauseRetryInitial   = 10 * time.Millisecond
	pauseRetryMax       = 250 * time.Millisecond
	connectBackoffBase  = 25 * time.Millisecond
	connectBackoffMax   = 200 * time.Millisecond
)

var inheritedEnvAllowlist = []string{
	"PATH", "HOME", "TMPDIR", "TEMP", "TMP", "USER", "LOGNAME",
	"SystemRoot", "ComSpec", "PATHEXT", "LANG", "LC_ALL", "TZ",
}

type pluginOptions struct {
	socketDir        string
	handshakeTimeout time.Duration
	shutdownTimeout  time.Duration
	hostName         string
	hostVersion      string
	onDead           func(*pluginInstance)
}

type handshakeResult struct {
	response *nibexecutorv1.HandshakeResponse
	err      error
}

type pluginInstance struct {
	cfg                       PluginConfig
	opts                      pluginOptions
	pluginName                string
	pluginVersion             string
	negotiatedProtocolVersion uint32
	executors                 []string
	pctx                      context.Context
	pcancel                   context.CancelFunc
	cmd                       *exec.Cmd
	conn                      *grpc.ClientConn
	client                    nibexecutorv1.ExecutorPluginClient
	endpoint                  *allocatedEndpoint
	done                      chan struct{}
	exited                    atomic.Bool
	mu                        sync.Mutex
	waitErr                   error
	cleanupOnce               sync.Once
	onDead                    func(*pluginInstance)
	shutdownTimeout           time.Duration
}

func startPlugin(startCtx context.Context, cfg PluginConfig, opts pluginOptions) (*pluginInstance, error) {
	command := strings.TrimSpace(cfg.Command)
	if command == "" {
		return nil, errors.New("process executor: plugin command is required")
	}
	endpoint, err := allocateEndpoint(startCtx, opts.socketDir)
	if err != nil {
		return nil, err
	}
	conn, err := dialPlugin(endpoint.network, endpoint.address)
	if err != nil {
		endpoint.release()
		return nil, err
	}
	pctx, pcancel := context.WithCancel(context.Background())
	cmd := newPluginCommand(pctx, cfg, command, endpoint.endpoint)
	if err := cmd.Start(); err != nil {
		pcancel()
		_ = conn.Close()
		endpoint.release()
		return nil, fmt.Errorf("process executor: start plugin %q: %w", cfg.Name, err)
	}
	inst := newPluginInstance(cfg, opts, endpoint, conn, pctx, pcancel, cmd)
	go inst.wait()
	resp, err := inst.handshake(startCtx, opts.handshakeTimeout)
	if err != nil {
		inst.terminate()
		return nil, fmt.Errorf("process executor: plugin %q handshake: %w", inst.name(), err)
	}
	if err := inst.applyHandshake(resp); err != nil {
		inst.terminate()
		return nil, fmt.Errorf("process executor: plugin %q handshake: %w", inst.name(), err)
	}
	if err := inst.secureSocket(); err != nil {
		inst.terminate()
		return nil, err
	}
	if !inst.alive() {
		inst.terminate()
		return nil, fmt.Errorf("process executor: plugin %q exited immediately after handshake", inst.name())
	}
	return inst, nil
}

func newPluginInstance(
	cfg PluginConfig,
	opts pluginOptions,
	endpoint *allocatedEndpoint,
	conn *grpc.ClientConn,
	pctx context.Context,
	pcancel context.CancelFunc,
	cmd *exec.Cmd,
) *pluginInstance {
	timeout := opts.shutdownTimeout
	if timeout <= 0 {
		timeout = defaultShutdownTimeout
	}
	return &pluginInstance{
		cfg:             cfg,
		opts:            opts,
		pctx:            pctx,
		pcancel:         pcancel,
		cmd:             cmd,
		conn:            conn,
		client:          nibexecutorv1.NewExecutorPluginClient(conn),
		endpoint:        endpoint,
		done:            make(chan struct{}),
		onDead:          opts.onDead,
		shutdownTimeout: timeout,
	}
}

func newPluginCommand(ctx context.Context, cfg PluginConfig, command, endpoint string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, command, cfg.Args...) //nolint:gosec // G204: command is the configured executor plugin executable launched over go-plugin
	cmd.Env = childEnv(cfg.Env, endpoint)
	return cmd
}

func dialPlugin(network, address string) (*grpc.ClientConn, error) {
	dialer := func(ctx context.Context, _ string) (net.Conn, error) {
		var dialer net.Dialer
		return dialer.DialContext(ctx, network, address)
	}
	conn, err := grpc.NewClient(
		"passthrough:///nib-executor",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(dialer),
		grpc.WithConnectParams(grpc.ConnectParams{
			Backoff: backoff.Config{
				BaseDelay:  connectBackoffBase,
				Multiplier: 1.6,
				Jitter:     0.2,
				MaxDelay:   connectBackoffMax,
			},
		}),
		grpc.WithChainUnaryInterceptor(
			grpccontrol.UnaryClientInterceptor(),
			grpcutf8.UnaryClientInterceptor(),
		),
		grpc.WithChainStreamInterceptor(
			grpccontrol.StreamClientInterceptor(),
			grpcutf8.StreamClientInterceptor(),
		),
	)
	if err != nil {
		return nil, fmt.Errorf("process executor: create grpc client: %w", err)
	}
	return conn, nil
}

func childEnv(overrides map[string]string, endpoint string) []string {
	values := make(map[string]string, len(inheritedEnvAllowlist)+len(overrides)+1)
	for _, key := range inheritedEnvAllowlist {
		if value, ok := os.LookupEnv(key); ok {
			values[key] = value
		}
	}
	for key, value := range overrides {
		if validEnvKey(key) {
			values[key] = value
		}
	}
	values["NIB_EXECUTOR_ENDPOINT"] = endpoint
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	env := make([]string, 0, len(keys))
	for _, key := range keys {
		env = append(env, key+"="+values[key])
	}
	return env
}

func validEnvKey(key string) bool {
	return strings.TrimSpace(key) != "" && !strings.ContainsAny(key, "=\x00")
}

func (p *pluginInstance) wait() {
	err := p.cmd.Wait()
	p.mu.Lock()
	p.waitErr = err
	p.mu.Unlock()
	p.exited.Store(true)
	p.cleanup()
	close(p.done)
	if p.onDead != nil {
		p.onDead(p)
	}
}

func (p *pluginInstance) cleanup() {
	p.cleanupOnce.Do(func() {
		if p.conn != nil {
			_ = p.conn.Close()
		}
		p.pcancel()
		if p.endpoint != nil {
			p.endpoint.release()
		}
	})
}

func (p *pluginInstance) handshake(ctx context.Context, timeout time.Duration) (*nibexecutorv1.HandshakeResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if timeout <= 0 {
		timeout = defaultHandshakeTimeout
	}
	hsCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	resp, err := p.handshakeOnce(hsCtx, ProtocolVersion)
	if err != nil && status.Code(err) == codes.FailedPrecondition && hsCtx.Err() == nil {
		resp, err = p.handshakeOnce(hsCtx, 1)
	}
	if err != nil {
		if hsCtx.Err() != nil {
			return nil, hsCtx.Err()
		}
		if status.Code(err) == codes.DeadlineExceeded {
			return nil, context.DeadlineExceeded
		}
		return nil, p.classifyHandshakeError(err)
	}
	return resp, nil
}

func (p *pluginInstance) handshakeOnce(ctx context.Context, version uint32) (*nibexecutorv1.HandshakeResponse, error) {
	results := make(chan handshakeResult, 1)
	go func() {
		resp, err := p.client.Handshake(ctx, &nibexecutorv1.HandshakeRequest{
			ProtocolVersion: version,
			HostName:        p.opts.hostName,
			HostVersion:     p.opts.hostVersion,
		}, grpc.WaitForReady(true))
		results <- handshakeResult{response: resp, err: err}
	}()
	select {
	case result := <-results:
		return result.response, result.err
	case <-p.done:
		return nil, p.exitError()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (p *pluginInstance) classifyHandshakeError(err error) error {
	if p.exited.Load() {
		return p.exitError()
	}
	if status.Code(err) != codes.Unavailable {
		return err
	}
	if exitErr := p.exitErrorWithin(forceKillReapPeriod); exitErr != nil {
		return exitErr
	}
	return err
}

func (p *pluginInstance) exitErrorWithin(limit time.Duration) error {
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case <-p.done:
		return p.exitError()
	case <-timer.C:
		return nil
	}
}

func (p *pluginInstance) secureSocket() error {
	if p.endpoint == nil || p.endpoint.network != "unix" {
		return nil
	}
	if err := os.Chmod(p.endpoint.address, 0o600); err != nil {
		return fmt.Errorf("process executor: secure plugin socket %q: %w", p.endpoint.address, err)
	}
	return nil
}

func (p *pluginInstance) applyHandshake(resp *nibexecutorv1.HandshakeResponse) error {
	if resp == nil {
		return errors.New("empty handshake response")
	}
	if resp.ProtocolVersion != 1 && resp.ProtocolVersion != 2 {
		return fmt.Errorf("unsupported protocol version %d (want 1 or 2)", resp.ProtocolVersion)
	}
	executors := normalizeExecutors(resp.SupportedExecutors)
	if len(executors) == 0 {
		return errors.New("plugin advertised no supported executors")
	}
	p.pluginName = strings.TrimSpace(resp.PluginName)
	p.pluginVersion = strings.TrimSpace(resp.PluginVersion)
	p.negotiatedProtocolVersion = resp.ProtocolVersion
	p.executors = executors
	return nil
}

func normalizeExecutors(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	for _, name := range in {
		trimmed := strings.TrimSpace(name)
		if trimmed != "" {
			seen[trimmed] = struct{}{}
		}
	}
	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

func (p *pluginInstance) name() string {
	if p.pluginName != "" {
		return p.pluginName
	}
	if name := strings.TrimSpace(p.cfg.Name); name != "" {
		return name
	}
	if p.cfg.Command != "" {
		return filepath.Base(p.cfg.Command)
	}
	return "plugin"
}

func (p *pluginInstance) alive() bool {
	return !p.exited.Load()
}

func (p *pluginInstance) exitError() error {
	p.mu.Lock()
	waitErr := p.waitErr
	p.mu.Unlock()
	if waitErr != nil {
		return fmt.Errorf("%w: %s: %w", ErrPluginExited, p.name(), waitErr)
	}
	return fmt.Errorf("%w: %s", ErrPluginExited, p.name())
}

func (p *pluginInstance) supports(name string) bool {
	return p.alive() && slices.Contains(p.executors, name)
}

func (p *pluginInstance) terminate() {
	select {
	case <-p.done:
		return
	default:
	}
	_ = p.forceKillAndWait()
}

func (p *pluginInstance) stop(ctx context.Context) error {
	select {
	case <-p.done:
		return nil
	default:
	}
	if p.conn != nil {
		_ = p.conn.Close()
	}
	if p.cmd != nil && p.cmd.Process != nil {
		_ = p.cmd.Process.Signal(os.Interrupt)
	}
	timer := time.NewTimer(p.shutdownTimeout)
	defer timer.Stop()
	select {
	case <-p.done:
		return nil
	case <-ctx.Done():
		return p.forceKillAndWait()
	case <-timer.C:
		return p.forceKillAndWait()
	}
}

func (p *pluginInstance) forceKillAndWait() error {
	p.pcancel()
	if p.cmd != nil && p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
	}
	timer := time.NewTimer(forceKillReapPeriod)
	defer timer.Stop()
	select {
	case <-p.done:
		return nil
	case <-timer.C:
		return fmt.Errorf("process executor: plugin %q did not exit after kill", p.name())
	}
}

// Execute runs one task over the plugin's server-streaming Execute RPC while
// hosting the per-execution reverse RuntimeService endpoint.
func (p *pluginInstance) Execute(ctx context.Context, task executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if !p.supports(task.Spec.Executor) {
		return executor.Outcome{}, fmt.Errorf("%w: %q", executor.ErrUnknownExecutor, task.Spec.Executor)
	}
	protoTask, err := taskToProto(task)
	if err != nil {
		return executor.Outcome{}, err
	}
	runtimeServer, err := startRuntimeServer(ctx, task, rt, p.opts.socketDir)
	if err != nil {
		return executor.Outcome{}, err
	}
	defer runtimeServer.stop()

	streamCtx, cancelStream := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelStream()
	stream, err := p.client.Execute(streamCtx, &nibexecutorv1.ExecuteRequest{
		Task:            protoTask,
		RuntimeEndpoint: runtimeServer.endpoint,
	})
	if err != nil {
		return executor.Outcome{}, fmt.Errorf("process executor: execute %q: %w", p.name(), err)
	}
	var pause <-chan struct{}
	if rt != nil {
		pause = rt.PauseRequested()
	}
	return p.collectExecution(ctx, task, stream, cancelStream, pause)
}

// Interact forwards one side-channel interaction over the v2 streaming RPC.
// A plugin that negotiated protocol v1 cannot dispatch Interact and reports
// ErrUnsupportedCapability without touching the wire.
func (p *pluginInstance) Interact(ctx context.Context, req executor.InteractRequest, emit func(executor.InteractEvent) error) error {
	if p.negotiatedProtocolVersion < 2 || p.client == nil {
		return executor.ErrUnsupportedCapability
	}
	if ctx == nil {
		ctx = context.Background()
	}
	streamCtx, cancelStream := context.WithCancel(ctx)
	defer cancelStream()
	stream, err := p.client.Interact(streamCtx, &nibexecutorv1.InteractRequest{
		TaskId:        req.TaskID,
		LeaseId:       req.LeaseID,
		InteractionId: req.InteractionID,
		Channel:       req.Channel,
		Method:        req.Method,
		PayloadJson:   req.PayloadJSON,
	})
	if err != nil {
		return p.mapInteractError(err)
	}
	for {
		event, recvErr := stream.Recv()
		if recvErr != nil {
			if errors.Is(recvErr, io.EOF) {
				return nil
			}
			return p.mapInteractError(recvErr)
		}
		if emit == nil {
			continue
		}
		if emitErr := emit(executor.InteractEvent{
			InteractionID: event.GetInteractionId(),
			EventType:     event.GetEventType(),
			PayloadJSON:   append([]byte(nil), event.GetPayloadJson()...),
			Terminal:      event.GetTerminal(),
			ErrorCode:     event.GetErrorCode(),
			ErrorMessage:  event.GetErrorMessage(),
		}); emitErr != nil {
			return emitErr
		}
	}
}

func (p *pluginInstance) mapInteractError(err error) error {
	if status.Code(err) == codes.Unimplemented {
		return executor.ErrUnsupportedCapability
	}
	return fmt.Errorf("process executor: interact %q: %w", p.name(), err)
}

type executeEventResult struct {
	event *nibexecutorv1.ExecuteEvent
	err   error
}

func (p *pluginInstance) collectExecution(
	ctx context.Context,
	task executor.AssignedTask,
	stream nibexecutorv1.ExecutorPlugin_ExecuteClient,
	cancel context.CancelFunc,
	pause <-chan struct{},
) (executor.Outcome, error) {
	events := make(chan executeEventResult, 8)
	pumpDone := make(chan struct{})
	stopPump := make(chan struct{})
	go pumpExecuteStream(stream, events, pumpDone, stopPump)
	var cancelPause context.CancelFunc
	defer func() {
		if cancelPause != nil {
			cancelPause()
		}
		close(stopPump)
		cancel()
		waitForPump(pumpDone)
	}()
	for {
		select {
		case <-ctx.Done():
			p.cancelTask(task, "host context canceled")
			return executor.Outcome{}, ctx.Err()
		case <-p.done:
			return executor.Outcome{}, p.exitError()
		case <-pause:
			pause = nil
			cancelPause = p.startPauseRetry(ctx, task)
		case result := <-events:
			if result.err != nil {
				return executor.Outcome{}, p.streamError(ctx, result.err)
			}
			outcome, terminal, err := outcomeFromEvent(result.event)
			if err != nil {
				return executor.Outcome{}, fmt.Errorf("process executor: plugin %q: %w", p.name(), err)
			}
			if terminal {
				return outcome, nil
			}
		}
	}
}

func pumpExecuteStream(
	stream nibexecutorv1.ExecutorPlugin_ExecuteClient,
	out chan<- executeEventResult,
	done chan<- struct{},
	stop <-chan struct{},
) {
	defer close(done)
	for {
		event, err := stream.Recv()
		select {
		case out <- executeEventResult{event: event, err: err}:
		case <-stop:
			return
		}
		if err != nil {
			return
		}
	}
}

func waitForPump(done <-chan struct{}) {
	timer := time.NewTimer(forceKillReapPeriod)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	}
}

func (p *pluginInstance) streamError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if !p.alive() {
		return fmt.Errorf("%w: %s: %w", ErrPluginExited, p.name(), err)
	}
	if status.Code(err) == codes.Unavailable {
		if exitErr := p.exitErrorWithin(forceKillReapPeriod); exitErr != nil {
			return exitErr
		}
	}
	if errors.Is(err, io.EOF) {
		return fmt.Errorf("process executor: plugin %q closed stream without terminal outcome", p.name())
	}
	return fmt.Errorf("process executor: execute %q: %w", p.name(), err)
}

func (p *pluginInstance) cancelTask(task executor.AssignedTask, reason string) {
	if p.client == nil {
		return
	}
	ctx, cancelCtx := context.WithTimeout(context.Background(), controlRPCTimeout)
	defer cancelCtx()
	_, _ = p.client.Cancel(ctx, &nibexecutorv1.CancelRequest{
		TaskId:  task.TaskID,
		LeaseId: task.LeaseID,
		Reason:  strings.ToValidUTF8(reason, "\uFFFD"),
	})
}

func (p *pluginInstance) startPauseRetry(ctx context.Context, task executor.AssignedTask) context.CancelFunc {
	retryCtx, cancel := context.WithCancel(ctx)
	go p.retryPause(retryCtx, task)
	return cancel
}

func (p *pluginInstance) retryPause(ctx context.Context, task executor.AssignedTask) {
	backoff := pauseRetryInitial
	for {
		if p.pauseTask(ctx, task) || ctx.Err() != nil || !p.alive() {
			return
		}
		timer := time.NewTimer(backoff)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return
		}
		backoff = min(backoff*2, pauseRetryMax)
	}
}

func (p *pluginInstance) pauseTask(ctx context.Context, task executor.AssignedTask) bool {
	if p.client == nil {
		return false
	}
	callCtx, cancel := context.WithTimeout(ctx, controlRPCTimeout)
	defer cancel()
	resp, err := p.client.Pause(callCtx, &nibexecutorv1.PauseRequest{
		TaskId:  task.TaskID,
		LeaseId: task.LeaseID,
		Reason:  strings.ToValidUTF8("cooperative pause requested", "\uFFFD"),
	})
	return err == nil && resp.GetAccepted()
}
