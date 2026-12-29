// Command sofa-executor is the thin standalone executor plugin binary that
// speaks the local UDS/gRPC executor protocol. Slice 209 wires only the
// handshake and dispatch skeleton; slice 212 registers the real sofa handlers.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/brand"
	"github.com/lonegunmanb/sofa/nib/grpcutf8"
	harnessinstaller "github.com/lonegunmanb/sofa/nib/harness/installer"
	"github.com/lonegunmanb/sofa/nib/model"
	nibexecutorv1 "github.com/lonegunmanb/sofa/nib/pkg/nibexecutor/v1"
	sofaexecutor "github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/executor/grpccontrol"
)

const (
	pluginName                    = "sofa-executor"
	pluginVersion                 = "0.1.0-stage13-skeleton"
	protocolVersion        uint32 = 2
	shutdownTimeout               = 3 * time.Second
	runtimeRPCTimeout             = 5 * time.Second
	heartbeatInterval             = 10 * time.Second
	artifactChunkBytes            = 32 * 1024
	pauseWatchRetryInitial        = 50 * time.Millisecond
	pauseWatchRetryMax            = time.Second
)

var supportedExecutors = []string{"sofa.merge.v1", "sofa.worker.v1"}

type executionRequest struct {
	task            *nibexecutorv1.AssignedTask
	spec            model.TaskSpec
	runtimeEndpoint string
	pause           <-chan struct{}
}

type executionHandler func(ctx context.Context, request *executionRequest, stream nibexecutorv1.ExecutorPlugin_ExecuteServer) error

type activeExecution struct {
	taskID    string
	leaseID   string
	ctx       context.Context
	exec      sofaexecutor.TaskExecutor
	cancel    context.CancelFunc
	pauseCh   chan struct{}
	pauseOnce sync.Once
}

type executorServer struct {
	nibexecutorv1.UnimplementedExecutorPluginServer
	handlers  map[string]executionHandler
	executors map[string]sofaexecutor.TaskExecutor
	mu        sync.Mutex
	active    []*activeExecution
}

func newExecutorServer(handlers map[string]executionHandler) *executorServer {
	return newExecutorServerWithExecutors(handlers, nil)
}

func newExecutorServerWithExecutors(
	handlers map[string]executionHandler,
	executors map[string]sofaexecutor.TaskExecutor,
) *executorServer {
	copiedHandlers := make(map[string]executionHandler, len(handlers))
	for name, handler := range handlers {
		if handler != nil {
			copiedHandlers[name] = handler
		}
	}
	copiedExecutors := make(map[string]sofaexecutor.TaskExecutor, len(executors))
	for name, exec := range executors {
		if exec != nil {
			copiedExecutors[name] = exec
		}
	}
	return &executorServer{handlers: copiedHandlers, executors: copiedExecutors}
}

func (s *executorServer) Handshake(_ context.Context, req *nibexecutorv1.HandshakeRequest) (*nibexecutorv1.HandshakeResponse, error) {
	if req.GetProtocolVersion() != protocolVersion {
		return nil, status.Errorf(codes.FailedPrecondition,
			"sofa-executor: unsupported protocol version %d (want %d)", req.GetProtocolVersion(), protocolVersion)
	}
	return &nibexecutorv1.HandshakeResponse{
		PluginName:         pluginName,
		PluginVersion:      pluginVersion,
		ProtocolVersion:    protocolVersion,
		SupportedExecutors: append([]string(nil), supportedExecutors...),
	}, nil
}

func (s *executorServer) Execute(req *nibexecutorv1.ExecuteRequest, stream nibexecutorv1.ExecutorPlugin_ExecuteServer) error {
	task := req.GetTask()
	if task == nil {
		return status.Error(codes.InvalidArgument, "execute request is missing task")
	}
	var spec model.TaskSpec
	if err := json.Unmarshal(task.GetSpecJson(), &spec); err != nil {
		return status.Errorf(codes.InvalidArgument, "decode task spec: %v", err)
	}
	if strings.TrimSpace(spec.Executor) == "" {
		return status.Error(codes.InvalidArgument, "task spec executor is required")
	}
	if !isSupportedExecutor(spec.Executor) {
		return status.Errorf(codes.InvalidArgument, "unsupported executor %q", spec.Executor)
	}
	handler := s.handlers[spec.Executor]
	if handler == nil {
		return status.Errorf(codes.Unimplemented,
			"executor %q is not implemented in this sofa-executor build (wired in slice 212)", spec.Executor)
	}
	return s.runExecution(req, task, spec, handler, stream)
}

func (s *executorServer) runExecution(
	req *nibexecutorv1.ExecuteRequest,
	task *nibexecutorv1.AssignedTask,
	spec model.TaskSpec,
	handler executionHandler,
	stream nibexecutorv1.ExecutorPlugin_ExecuteServer,
) error {
	ctx, cancel := context.WithCancel(stream.Context())
	defer cancel()
	active := &activeExecution{
		taskID:  task.GetTaskId(),
		leaseID: task.GetLeaseId(),
		ctx:     ctx,
		exec:    s.executors[spec.Executor],
		cancel:  cancel,
		pauseCh: make(chan struct{}),
	}
	s.registerActive(active)
	defer s.unregisterActive(active)
	return handler(ctx, &executionRequest{
		task:            task,
		spec:            spec,
		runtimeEndpoint: req.GetRuntimeEndpoint(),
		pause:           active.pauseCh,
	}, stream)
}

func (s *executorServer) registerActive(execution *activeExecution) {
	s.mu.Lock()
	s.active = append(s.active, execution)
	s.mu.Unlock()
}

func (s *executorServer) unregisterActive(target *activeExecution) {
	s.mu.Lock()
	for index, execution := range s.active {
		if execution == target {
			s.active = append(s.active[:index], s.active[index+1:]...)
			break
		}
	}
	s.mu.Unlock()
}

func (s *executorServer) findActive(taskID, leaseID string) *activeExecution {
	if taskID == "" && leaseID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, execution := range s.active {
		if taskID != "" && execution.taskID != taskID {
			continue
		}
		if leaseID != "" && execution.leaseID != leaseID {
			continue
		}
		return execution
	}
	return nil
}

func (s *executorServer) Cancel(_ context.Context, req *nibexecutorv1.CancelRequest) (*nibexecutorv1.CancelResponse, error) {
	execution := s.findActive(req.GetTaskId(), req.GetLeaseId())
	if execution == nil {
		return &nibexecutorv1.CancelResponse{
			Accepted: false,
			Reason:   strings.ToValidUTF8("no active execution", "\uFFFD"),
		}, nil
	}
	execution.cancel()
	return &nibexecutorv1.CancelResponse{Accepted: true}, nil
}

func (s *executorServer) Pause(_ context.Context, req *nibexecutorv1.PauseRequest) (*nibexecutorv1.PauseResponse, error) {
	execution := s.findActive(req.GetTaskId(), req.GetLeaseId())
	if execution == nil {
		return &nibexecutorv1.PauseResponse{
			Accepted: false,
			Reason:   strings.ToValidUTF8("no active execution", "\uFFFD"),
		}, nil
	}
	execution.pauseOnce.Do(func() { close(execution.pauseCh) })
	return &nibexecutorv1.PauseResponse{Accepted: true}, nil
}

func isSupportedExecutor(name string) bool {
	for _, supported := range supportedExecutors {
		if supported == name {
			return true
		}
	}
	return false
}

type endpointListener struct {
	listener net.Listener
	endpoint string
	cleanup  func()
	once     sync.Once
}

func (l *endpointListener) close() {
	if l == nil {
		return
	}
	l.once.Do(func() {
		if l.listener != nil {
			_ = l.listener.Close()
		}
		if l.cleanup != nil {
			l.cleanup()
		}
	})
}

func listenEndpoint(ctx context.Context, raw string) (*endpointListener, error) {
	raw = strings.TrimSpace(raw)
	switch {
	case strings.HasPrefix(raw, "unix://"):
		return listenUnixEndpoint(ctx, strings.TrimPrefix(raw, "unix://"))
	case strings.HasPrefix(raw, "tcp://"):
		return listenTCPEndpoint(ctx, strings.TrimPrefix(raw, "tcp://"))
	default:
		return nil, fmt.Errorf("listen endpoint %q must use unix:///abs/path or tcp://127.0.0.1:port", raw)
	}
}

func listenUnixEndpoint(ctx context.Context, path string) (*endpointListener, error) {
	if !filepath.IsAbs(path) || path == string(filepath.Separator) {
		return nil, fmt.Errorf("unix listen endpoint %q must be an absolute file path", path)
	}
	parent := rawUnixSocketParent(path)
	if parent == "" || parent == path {
		return nil, fmt.Errorf("unix listen endpoint %q must name a socket file", path)
	}
	// Preserve the configured path verbatim so OS symlink resolution (including a symlink followed
	// by "..") binds the same effective socket location the operator and client resolve.
	//nolint:gosec // G703: path is an operator-supplied absolute UNIX socket endpoint, not untrusted input
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return nil, fmt.Errorf("create unix socket dir: %w", err)
	}
	if err := removeStaleSocket(path); err != nil {
		return nil, err
	}
	var lc net.ListenConfig
	listener, err := lc.Listen(ctx, "unix", path)
	if err != nil {
		return nil, fmt.Errorf("listen unix %q: %w", path, err)
	}
	//nolint:gosec // G703: path is a validated absolute UNIX socket endpoint supplied by the operator
	if err := os.Chmod(path, 0o600); err != nil {
		_ = listener.Close()
		_ = os.Remove(path) //nolint:gosec // G703: cleanup of the validated absolute UNIX socket endpoint
		return nil, fmt.Errorf("chmod unix socket %q: %w", path, err)
	}
	return &endpointListener{
		listener: listener,
		endpoint: "unix://" + path,
		//nolint:gosec // G703: cleanup of the validated absolute UNIX socket endpoint
		cleanup: func() { _ = os.Remove(path) },
	}, nil
}

// rawUnixSocketParent returns path without its final element, preserving the original path syntax
// instead of lexically cleaning it before the OS resolves symlinks.
func rawUnixSocketParent(socketPath string) string {
	index := -1
	for i := len(socketPath) - 1; i >= 0; i-- {
		if os.IsPathSeparator(socketPath[i]) {
			index = i
			break
		}
	}
	if index < 0 {
		return ""
	}
	if index == 0 {
		return socketPath[:1]
	}
	return socketPath[:index]
}

func removeStaleSocket(path string) error {
	//nolint:gosec // G703: path is a validated absolute UNIX socket endpoint supplied by the operator
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat unix socket %q: %w", path, err)
	}
	if info.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("refusing to remove non-socket path %q", path)
	}
	//nolint:gosec // G703: path is a validated absolute UNIX socket endpoint supplied by the operator
	if err := os.Remove(path); err != nil {
		return fmt.Errorf("remove stale unix socket %q: %w", path, err)
	}
	return nil
}

func listenTCPEndpoint(ctx context.Context, address string) (*endpointListener, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil || port == "" {
		return nil, fmt.Errorf("invalid tcp listen endpoint %q", address)
	}
	if !isLoopbackHost(host) {
		return nil, fmt.Errorf("tcp listen endpoint %q must bind loopback only", address)
	}
	var lc net.ListenConfig
	listener, err := lc.Listen(ctx, "tcp", address)
	if err != nil {
		return nil, fmt.Errorf("listen tcp %q: %w", address, err)
	}
	return &endpointListener{
		listener: listener,
		endpoint: "tcp://" + listener.Addr().String(),
	}, nil
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}

func run(ctx context.Context, args []string) error {
	if len(args) > 0 && args[0] == "host-helper" {
		return runHostHelperCommand(ctx, args[1:])
	}
	flags := flag.NewFlagSet("sofa-executor", flag.ContinueOnError)
	listenFlag := flags.String("listen", os.Getenv("NIB_EXECUTOR_ENDPOINT"),
		"local listen endpoint (unix:///absolute/path.sock or tcp://127.0.0.1:port; env: NIB_EXECUTOR_ENDPOINT)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	endpoint := strings.TrimSpace(*listenFlag)
	if endpoint == "" {
		return errors.New("--listen or NIB_EXECUTOR_ENDPOINT is required")
	}
	runCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	listener, err := listenEndpoint(runCtx, endpoint)
	if err != nil {
		return err
	}
	defer listener.close()
	handlers, executors, err := newRuntimeExecutorHandlers()
	if err != nil {
		return err
	}
	server := newExecutorGRPCServerWithExecutors(handlers, executors)
	serveErr := make(chan error, 1)
	go func() { serveErr <- server.Serve(listener.listener) }()
	select {
	case <-runCtx.Done():
		return shutdownGRPC(server)
	case err := <-serveErr:
		if err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			return fmt.Errorf("serve executor plugin: %w", err)
		}
		return nil
	}
}

func newExecutorGRPCServer(handlers map[string]executionHandler) *grpc.Server {
	return newExecutorGRPCServerWithExecutors(handlers, nil)
}

func newExecutorGRPCServerWithExecutors(
	handlers map[string]executionHandler,
	executors map[string]sofaexecutor.TaskExecutor,
) *grpc.Server {
	server := grpc.NewServer(
		grpc.ChainUnaryInterceptor(
			grpcutf8.UnaryServerInterceptor(),
			grpccontrol.UnaryServerInterceptor(),
		),
		grpc.ChainStreamInterceptor(
			grpcutf8.StreamServerInterceptor(),
			grpccontrol.StreamServerInterceptor(),
		),
	)
	nibexecutorv1.RegisterExecutorPluginServer(server, newExecutorServerWithExecutors(handlers, executors))
	return server
}

var errRuntimeIdentityMismatch = errors.New("runtime identity mismatch")

func newRuntimeExecutorHandlers() (map[string]executionHandler, map[string]sofaexecutor.TaskExecutor, error) {
	worker := &runner.SofaWorkerExecutor{
		SidecarOpener: &runner.SofaSidecarOpener{
			Executor: &runner.SidecarExecutor{
				Installer:    harnessinstaller.NewInstaller(),
				StartTimeout: 2 * time.Minute,
				Brand:        brand.DefaultSofa(),
			},
		},
	}
	builtins, err := runner.NewSofaBuiltinExecutorsWith(worker, &runner.SofaMergeTaskExecutor{})
	if err != nil {
		return nil, nil, fmt.Errorf("register sofa executors: %w", err)
	}
	handlers := make(map[string]executionHandler, len(supportedExecutors))
	executors := make(map[string]sofaexecutor.TaskExecutor, len(supportedExecutors))
	for _, name := range supportedExecutors {
		exec, ok := builtins.Lookup(name)
		if !ok {
			return nil, nil, fmt.Errorf("sofa executor %q is not registered", name)
		}
		handlers[name] = newTaskExecutionHandler(exec)
		executors[name] = exec
	}
	return handlers, executors, nil
}

func newTaskExecutionHandler(exec sofaexecutor.TaskExecutor) executionHandler {
	return func(ctx context.Context, request *executionRequest, stream nibexecutorv1.ExecutorPlugin_ExecuteServer) error {
		task, err := assignedTaskFromRequest(request)
		if err != nil {
			return status.Errorf(codes.InvalidArgument, "decode assigned task: %v", err)
		}
		execRT, err := dialExecutorRuntime(ctx, task, request.runtimeEndpoint)
		if err != nil {
			return status.Errorf(codes.InvalidArgument, "runtime endpoint: %v", err)
		}
		defer func() { _ = execRT.Close() }()
		execRT.bindPause(request.pause)
		if err := verifyExecutorRuntime(ctx, execRT); err != nil {
			if errors.Is(err, errRuntimeIdentityMismatch) {
				return status.Error(codes.FailedPrecondition, err.Error())
			}
			return status.Errorf(codes.Unavailable, "describe runtime: %v", err)
		}
		emitter := startExecutionEmitter(stream, request.task)
		defer emitter.stopHeartbeat()
		execRT.onProgress = emitter.progress
		outcome, execErr := exec.Execute(ctx, task, execRT)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		outcome, err = normalizePluginOutcome(outcome, execErr)
		if err != nil {
			return status.Errorf(codes.Internal, "executor outcome: %v", err)
		}
		return emitter.finish(outcome)
	}
}

func verifyExecutorRuntime(ctx context.Context, execRT *grpcRuntime) error {
	return execRT.verify(ctx)
}

func assignedTaskFromRequest(request *executionRequest) (sofaexecutor.AssignedTask, error) {
	if request == nil || request.task == nil {
		return sofaexecutor.AssignedTask{}, errors.New("execution request is missing task")
	}
	task := request.task
	if strings.TrimSpace(task.GetTaskId()) == "" {
		return sofaexecutor.AssignedTask{}, errors.New("assigned task_id is required")
	}
	return sofaexecutor.AssignedTask{
		TaskID:            task.GetTaskId(),
		Spec:              request.spec,
		Generation:        task.GetGeneration(),
		Attempt:           task.GetAttempt(),
		LeaseID:           task.GetLeaseId(),
		LeaseKey:          task.GetLeaseKey(),
		ProcessID:         task.GetProcessId(),
		AppID:             task.GetAppId(),
		CheckpointSeq:     task.GetCheckpointSeq(),
		CheckpointDigest:  task.GetCheckpointDigest(),
		CheckpointBlobKey: task.GetCheckpointBlobKey(),
		DecisionAnswer:    append(json.RawMessage(nil), task.GetDecisionAnswerJson()...),
		LastAttemptReason: task.GetLastAttemptReason(),
	}, nil
}

func parseRuntimeEndpoint(raw string) (string, string, error) {
	raw = strings.TrimSpace(raw)
	switch {
	case strings.HasPrefix(raw, "unix://"):
		path := strings.TrimPrefix(raw, "unix://")
		if !filepath.IsAbs(path) {
			return "", "", fmt.Errorf("unix runtime endpoint %q must be absolute", raw)
		}
		return "unix", path, nil
	case strings.HasPrefix(raw, "tcp://"):
		address := strings.TrimPrefix(raw, "tcp://")
		host, port, err := net.SplitHostPort(address)
		if err != nil || port == "" || !isLoopbackHost(host) {
			return "", "", fmt.Errorf("tcp runtime endpoint %q must be loopback", raw)
		}
		return "tcp", address, nil
	default:
		return "", "", fmt.Errorf("runtime endpoint %q must use unix:// or tcp://", raw)
	}
}

func dialExecutorRuntime(ctx context.Context, task sofaexecutor.AssignedTask, endpoint string) (*grpcRuntime, error) {
	network, address, err := parseRuntimeEndpoint(endpoint)
	if err != nil {
		return nil, err
	}
	dialer := func(dialCtx context.Context, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(dialCtx, network, address)
	}
	conn, err := grpc.NewClient(
		"passthrough:///nib-runtime",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(dialer),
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
		return nil, fmt.Errorf("create runtime client: %w", err)
	}
	rtCtx, cancel := context.WithCancel(ctx)
	return &grpcRuntime{
		conn:    conn,
		client:  nibexecutorv1.NewRuntimeServiceClient(conn),
		task:    task,
		ctx:     rtCtx,
		cancel:  cancel,
		pauseCh: make(chan struct{}),
	}, nil
}

type grpcRuntime struct {
	conn         *grpc.ClientConn
	client       nibexecutorv1.RuntimeServiceClient
	task         sofaexecutor.AssignedTask
	ctx          context.Context
	cancel       context.CancelFunc
	capabilities *nibexecutorv1.RuntimeCapabilities
	onProgress   func(uint64)
	pauseOnce    sync.Once
	pauseClose   sync.Once
	pauseCh      chan struct{}
	pauseMu      sync.Mutex
	localPause   <-chan struct{}
}

func (r *grpcRuntime) Close() error {
	if r == nil {
		return nil
	}
	if r.cancel != nil {
		r.cancel()
	}
	if r.conn == nil {
		return nil
	}
	return r.conn.Close()
}

func (r *grpcRuntime) verify(ctx context.Context) error {
	callCtx, cancel := context.WithTimeout(ctx, runtimeRPCTimeout)
	defer cancel()
	resp, err := r.client.Describe(callCtx, &nibexecutorv1.DescribeRuntimeRequest{})
	if err != nil {
		return fmt.Errorf("describe runtime: %w", err)
	}
	if resp.GetTaskId() != r.task.TaskID || resp.GetLeaseId() != r.task.LeaseID {
		return fmt.Errorf("%w: task_id=%q lease_id=%q", errRuntimeIdentityMismatch, resp.GetTaskId(), resp.GetLeaseId())
	}
	r.capabilities = resp.GetCapabilities()
	return nil
}

func (r *grpcRuntime) Sandboxes() sofaexecutor.SandboxManager {
	if r == nil || r.client == nil || !r.capabilities.GetSandboxes().GetAvailable() {
		return nil
	}
	return &grpcSandboxManager{client: r.client, caps: r.capabilities.GetSandboxes()}
}

func (r *grpcRuntime) LLMProxy() sofaexecutor.LLMProxyManager {
	capability := r.capabilities.GetLlmProxy()
	if !capability.GetAvailable() {
		return nil
	}
	return &grpcLLMProxy{capability: capability}
}

func (r *grpcRuntime) Artifacts() sofaexecutor.ArtifactStore {
	if !r.capabilities.GetArtifacts() {
		return nil
	}
	return &grpcArtifactStore{client: r.client}
}

func (r *grpcRuntime) Checkpoints() sofaexecutor.CheckpointStore {
	if !r.capabilities.GetCheckpoints() {
		return nil
	}
	return &grpcCheckpointStore{client: r.client, onProgress: r.reportProgress}
}

func (r *grpcRuntime) Events() sofaexecutor.EventSink {
	if !r.capabilities.GetEvents() {
		return nil
	}
	return grpcEventSink{client: r.client}
}

func (r *grpcRuntime) Decisions() sofaexecutor.DecisionClient {
	if !r.capabilities.GetDecisions() {
		return nil
	}
	return grpcDecisionClient{client: r.client}
}

func (r *grpcRuntime) PrepareHostHelper(
	ctx context.Context,
	req sofaexecutor.HostHelperRequest,
) (sofaexecutor.HostHelperResult, error) {
	if !r.capabilities.GetHostHelper() {
		return sofaexecutor.HostHelperResult{}, errors.New("host helper runtime is unavailable")
	}
	callCtx, cancel := context.WithTimeout(ctx, runtimeRPCTimeout)
	defer cancel()
	response, err := r.client.PrepareHostHelper(callCtx, &nibexecutorv1.PrepareHostHelperRequest{
		Helper:      req.Helper,
		SecretName:  req.SecretName,
		SecretScope: req.SecretScope,
		Parameters:  maps.Clone(req.Parameters),
	})
	if err != nil {
		return sofaexecutor.HostHelperResult{}, fmt.Errorf("prepare host helper: %w", err)
	}
	return sofaexecutor.HostHelperResult{Env: append([]string(nil), response.GetEnv()...)}, nil
}

func (r *grpcRuntime) PauseRequested() <-chan struct{} {
	r.pauseMu.Lock()
	local := r.localPause
	if r.pauseCh == nil {
		r.pauseCh = make(chan struct{})
	}
	r.pauseMu.Unlock()
	if !r.pauseCapability() && local == nil {
		return nil
	}
	r.pauseOnce.Do(func() { go r.watchPause() })
	return r.pauseCh
}

func (r *grpcRuntime) pauseCapability() bool {
	return r != nil && r.capabilities != nil && r.capabilities.GetPause()
}

func (r *grpcRuntime) pauseContext() context.Context {
	if r != nil && r.ctx != nil {
		return r.ctx
	}
	return context.Background()
}

func (r *grpcRuntime) bindPause(local <-chan struct{}) {
	if r == nil || local == nil {
		return
	}
	r.pauseMu.Lock()
	r.localPause = local
	r.pauseMu.Unlock()
}

func (r *grpcRuntime) reportProgress(seq uint64) {
	if r.onProgress != nil {
		r.onProgress(seq)
	}
}

func (r *grpcRuntime) watchPause() {
	r.pauseMu.Lock()
	local := r.localPause
	r.pauseMu.Unlock()
	if local != nil {
		go r.watchLocalPause(local)
	}
	if r.pauseCapability() && r.client != nil {
		go r.watchHostPause()
	}
}

func (r *grpcRuntime) watchLocalPause(local <-chan struct{}) {
	select {
	case <-local:
		r.signalPause()
	case <-r.pauseContext().Done():
	}
}

func (r *grpcRuntime) watchHostPause() {
	backoff := pauseWatchRetryInitial
	for {
		if r.pauseContext().Err() != nil {
			return
		}
		if r.watchHostPauseOnce() {
			r.signalPause()
			return
		}
		if !r.waitPauseRetry(backoff) {
			return
		}
		backoff = min(backoff*2, pauseWatchRetryMax)
	}
}

func (r *grpcRuntime) watchHostPauseOnce() bool {
	stream, err := r.client.WatchPause(r.pauseContext(), &nibexecutorv1.WatchPauseRequest{
		TaskId:  r.task.TaskID,
		LeaseId: r.task.LeaseID,
	})
	if err != nil {
		return false
	}
	for {
		event, recvErr := stream.Recv()
		if recvErr != nil {
			return false
		}
		if event.GetPaused() {
			return true
		}
	}
}

func (r *grpcRuntime) waitPauseRetry(backoff time.Duration) bool {
	timer := time.NewTimer(backoff)
	defer timer.Stop()
	select {
	case <-r.pauseCh:
		return false
	case <-r.pauseContext().Done():
		return false
	case <-timer.C:
		return true
	}
}

func (r *grpcRuntime) signalPause() {
	r.pauseClose.Do(func() { close(r.pauseCh) })
}

type grpcLLMProxy struct {
	capability *nibexecutorv1.LLMProxyCapability
}

func (p *grpcLLMProxy) SocketPath() string          { return p.capability.GetSocketPath() }
func (p *grpcLLMProxy) ContainerSocketPath() string { return p.capability.GetContainerSocketPath() }
func (p *grpcLLMProxy) VirtualToken() string        { return p.capability.GetVirtualToken() }
func (p *grpcLLMProxy) PrimaryUpstreamHost() string { return p.capability.GetPrimaryUpstreamHost() }
func (p *grpcLLMProxy) ContainerEnv() []string {
	return append([]string(nil), p.capability.GetEnv()...)
}

type grpcCheckpointStore struct {
	client     nibexecutorv1.RuntimeServiceClient
	onProgress func(uint64)
}

func (s *grpcCheckpointStore) Save(ctx context.Context, checkpoint sofaexecutor.Checkpoint) (uint64, error) {
	request := &nibexecutorv1.SaveCheckpointRequest{
		Seq:           checkpoint.Seq,
		OutcomeDigest: checkpoint.OutcomeDigest,
		BlobKey:       checkpoint.BlobKey,
		Data:          append([]byte(nil), checkpoint.Data...),
	}
	if !checkpoint.SavedAt.IsZero() {
		request.SavedAtUnixNano = checkpoint.SavedAt.UnixNano()
	}
	response, err := s.client.SaveCheckpoint(ctx, request)
	if err != nil {
		return 0, fmt.Errorf("save checkpoint: %w", err)
	}
	seq := response.GetSeq()
	if s.onProgress != nil {
		s.onProgress(seq)
	}
	return seq, nil
}

type grpcEventSink struct {
	client nibexecutorv1.RuntimeServiceClient
}

func (s grpcEventSink) Emit(ctx context.Context, event sofaexecutor.Event) error {
	request := &nibexecutorv1.EmitEventRequest{
		Type:    event.Type,
		Payload: append([]byte(nil), event.Payload...),
	}
	if !event.CreatedAt.IsZero() {
		request.CreatedAtUnixNano = event.CreatedAt.UnixNano()
	}
	if _, err := s.client.EmitEvent(ctx, request); err != nil {
		return fmt.Errorf("emit event %q: %w", event.Type, err)
	}
	return nil
}

type grpcDecisionClient struct {
	client nibexecutorv1.RuntimeServiceClient
}

func (c grpcDecisionClient) Answer(ctx context.Context, decision sofaexecutor.Decision) error {
	request := &nibexecutorv1.AnswerDecisionRequest{
		Id:         decision.ID,
		Prompt:     strings.ToValidUTF8(decision.Prompt, "\uFFFD"),
		AnswerJson: append([]byte(nil), decision.Answer...),
	}
	if _, err := c.client.AnswerDecision(ctx, request); err != nil {
		return fmt.Errorf("answer decision %q: %w", decision.ID, err)
	}
	return nil
}

func (c grpcDecisionClient) DrainDecisions(ctx context.Context) ([]sofaexecutor.Decision, error) {
	response, err := c.client.DrainDecisions(ctx, &nibexecutorv1.DrainDecisionsRequest{})
	if err != nil {
		return nil, fmt.Errorf("drain decisions: %w", err)
	}
	items := response.GetDecisions()
	out := make([]sofaexecutor.Decision, 0, len(items))
	for _, item := range items {
		if item == nil {
			continue
		}
		out = append(out, sofaexecutor.Decision{
			ID:               item.GetId(),
			Prompt:           strings.ToValidUTF8(item.GetPrompt(), "\uFFFD"),
			Answer:           append(json.RawMessage(nil), item.GetAnswerJson()...),
			Target:           item.GetTarget(),
			SourceKind:       item.GetSourceKind(),
			SourceClientName: item.GetSourceClientName(),
		})
	}
	return out, nil
}

type grpcArtifactStore struct {
	client nibexecutorv1.RuntimeServiceClient
}

func (s *grpcArtifactStore) Put(ctx context.Context, key string, reader io.Reader, expectedSHA256 string) (blob.ObjectMeta, error) {
	stream, err := s.client.PutArtifact(ctx)
	if err != nil {
		return blob.ObjectMeta{}, fmt.Errorf("open artifact upload: %w", err)
	}
	if err := stream.Send(&nibexecutorv1.PutArtifactRequest{Key: key, ExpectedSha256: expectedSHA256}); err != nil {
		return blob.ObjectMeta{}, fmt.Errorf("send artifact metadata: %w", err)
	}
	if err := sendArtifactChunks(stream, reader); err != nil {
		return blob.ObjectMeta{}, err
	}
	response, err := stream.CloseAndRecv()
	if err != nil {
		return blob.ObjectMeta{}, fmt.Errorf("finish artifact upload: %w", err)
	}
	return blob.ObjectMeta{Key: response.GetKey(), SHA256: response.GetSha256(), SizeBytes: response.GetSizeBytes()}, nil
}

func sendArtifactChunks(stream nibexecutorv1.RuntimeService_PutArtifactClient, reader io.Reader) error {
	buffer := make([]byte, artifactChunkBytes)
	for {
		n, readErr := reader.Read(buffer)
		if n > 0 {
			chunk := append([]byte(nil), buffer[:n]...)
			if err := stream.Send(&nibexecutorv1.PutArtifactRequest{Chunk: chunk}); err != nil {
				return fmt.Errorf("send artifact chunk: %w", err)
			}
		}
		if errors.Is(readErr, io.EOF) {
			return nil
		}
		if readErr != nil {
			return fmt.Errorf("read artifact content: %w", readErr)
		}
	}
}

func (s *grpcArtifactStore) Get(ctx context.Context, key, expectedSHA256 string) (io.ReadCloser, blob.ObjectMeta, error) {
	streamCtx, cancel := context.WithCancel(ctx)
	stream, err := s.client.GetArtifact(streamCtx, &nibexecutorv1.GetArtifactRequest{Key: key, ExpectedSha256: expectedSHA256})
	if err != nil {
		cancel()
		return nil, blob.ObjectMeta{}, fmt.Errorf("open artifact stream: %w", err)
	}
	first, err := stream.Recv()
	if err != nil {
		cancel()
		return nil, blob.ObjectMeta{}, fmt.Errorf("read artifact metadata: %w", err)
	}
	meta := first.GetMeta()
	if meta == nil {
		cancel()
		return nil, blob.ObjectMeta{}, errors.New("artifact stream did not start with metadata")
	}
	reader := &grpcArtifactReader{stream: stream, cancel: cancel, key: key}
	return reader, blob.ObjectMeta{Key: meta.GetKey(), SHA256: meta.GetSha256(), SizeBytes: meta.GetSizeBytes()}, nil
}

type grpcArtifactReader struct {
	stream nibexecutorv1.RuntimeService_GetArtifactClient
	cancel context.CancelFunc
	key    string
	buf    []byte
	closed bool
	err    error
}

func (r *grpcArtifactReader) Read(target []byte) (int, error) {
	if r.closed {
		return 0, io.ErrClosedPipe
	}
	if r.err != nil {
		return 0, r.err
	}
	for len(r.buf) == 0 {
		response, err := r.stream.Recv()
		if err != nil {
			r.err = err
			return 0, err
		}
		if response.GetMeta() != nil {
			r.err = fmt.Errorf("artifact %q stream returned duplicate metadata", r.key)
			return 0, r.err
		}
		if chunk := response.GetChunk(); len(chunk) > 0 {
			r.buf = chunk
		}
	}
	n := copy(target, r.buf)
	r.buf = r.buf[n:]
	return n, nil
}

func (r *grpcArtifactReader) Close() error {
	if r.closed {
		return nil
	}
	r.closed = true
	r.cancel()
	return nil
}

type executionEmitter struct {
	stream   nibexecutorv1.ExecutorPlugin_ExecuteServer
	task     *nibexecutorv1.AssignedTask
	mu       sync.Mutex
	stop     chan struct{}
	done     chan struct{}
	stopOnce sync.Once
}

func startExecutionEmitter(stream nibexecutorv1.ExecutorPlugin_ExecuteServer, task *nibexecutorv1.AssignedTask) *executionEmitter {
	emitter := &executionEmitter{
		stream: stream,
		task:   task,
		stop:   make(chan struct{}),
		done:   make(chan struct{}),
	}
	go emitter.heartbeat()
	return emitter
}

func (e *executionEmitter) heartbeat() {
	defer close(e.done)
	ticker := time.NewTicker(heartbeatInterval)
	defer ticker.Stop()
	e.sendHeartbeat()
	for {
		select {
		case <-e.stop:
			return
		case <-e.stream.Context().Done():
			return
		case <-ticker.C:
			e.sendHeartbeat()
		}
	}
}

func (e *executionEmitter) sendHeartbeat() {
	e.mu.Lock()
	defer e.mu.Unlock()
	_ = e.stream.Send(&nibexecutorv1.ExecuteEvent{Kind: &nibexecutorv1.ExecuteEvent_Heartbeat{
		Heartbeat: &nibexecutorv1.Heartbeat{
			TaskId:     e.task.GetTaskId(),
			Generation: e.task.GetGeneration(),
			Attempt:    e.task.GetAttempt(),
			Message:    strings.ToValidUTF8("running", "\uFFFD"),
		},
	}})
}

func (e *executionEmitter) progress(seq uint64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	_ = e.stream.Send(&nibexecutorv1.ExecuteEvent{Kind: &nibexecutorv1.ExecuteEvent_Progress{
		Progress: &nibexecutorv1.Progress{
			TaskId:        e.task.GetTaskId(),
			CheckpointSeq: seq,
			Message:       strings.ToValidUTF8("checkpoint saved", "\uFFFD"),
		},
	}})
}

func (e *executionEmitter) stopHeartbeat() {
	e.stopOnce.Do(func() { close(e.stop) })
	<-e.done
}

func (e *executionEmitter) finish(outcome sofaexecutor.Outcome) error {
	e.stopHeartbeat()
	event, err := outcomeToProto(outcome)
	if err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.stream.Send(event)
}

func normalizePluginOutcome(outcome sofaexecutor.Outcome, execErr error) (sofaexecutor.Outcome, error) {
	if err := sofaexecutor.ValidateOutcome(outcome); err == nil {
		return outcome, nil
	} else if execErr == nil {
		return sofaexecutor.Outcome{}, err
	}
	sum := sha256.Sum256([]byte(execErr.Error()))
	return sofaexecutor.Outcome{
		Status:        model.TaskStatusFailed,
		OutcomeDigest: hex.EncodeToString(sum[:]),
		FinishedAt:    time.Now().UTC(),
	}, nil
}

func outcomeToProto(outcome sofaexecutor.Outcome) (*nibexecutorv1.ExecuteEvent, error) {
	refs := make([]*nibexecutorv1.ArtifactRef, 0, len(outcome.ArtifactRefs))
	for _, ref := range outcome.ArtifactRefs {
		refs = append(refs, &nibexecutorv1.ArtifactRef{
			Name:      ref.Name,
			BlobKey:   ref.BlobKey,
			Digest:    ref.Digest,
			SizeBytes: ref.SizeBytes,
		})
	}
	protoOutcome := &nibexecutorv1.Outcome{
		Status:        string(outcome.Status),
		OutcomeDigest: outcome.OutcomeDigest,
		ArtifactRefs:  refs,
	}
	if !outcome.FinishedAt.IsZero() {
		protoOutcome.FinishedAtUnixNano = outcome.FinishedAt.UnixNano()
	}
	return &nibexecutorv1.ExecuteEvent{Kind: &nibexecutorv1.ExecuteEvent_Outcome{Outcome: protoOutcome}}, nil
}

func shutdownGRPC(server *grpc.Server) error {
	done := make(chan struct{})
	go func() {
		server.GracefulStop()
		close(done)
	}()
	timer := time.NewTimer(shutdownTimeout)
	defer timer.Stop()
	select {
	case <-done:
		return nil
	case <-timer.C:
		server.Stop()
		return nil
	}
}

func main() {
	if err := run(context.Background(), os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "sofa-executor: %v\n", err)
		os.Exit(1)
	}
}
