// Command sofa-executor is the thin standalone executor plugin binary that
// speaks the local UDS/gRPC executor protocol. Slice 209 wires only the
// handshake and dispatch skeleton; slice 212 registers the real sofa handlers.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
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
	"google.golang.org/grpc/status"

	"github.com/lonegunmanb/sofa/nib/model"
	nibexecutorv1 "github.com/lonegunmanb/sofa/pkg/nibexecutor/v1"
)

const (
	pluginName             = "sofa-executor"
	pluginVersion          = "0.1.0-stage13-skeleton"
	protocolVersion uint32 = 1
	shutdownTimeout        = 3 * time.Second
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
	cancel    context.CancelFunc
	pauseCh   chan struct{}
	pauseOnce sync.Once
}

type executorServer struct {
	nibexecutorv1.UnimplementedExecutorPluginServer
	handlers map[string]executionHandler
	mu       sync.Mutex
	active   []*activeExecution
}

func newExecutorServer(handlers map[string]executionHandler) *executorServer {
	copied := make(map[string]executionHandler, len(handlers))
	for name, handler := range handlers {
		if handler != nil {
			copied[name] = handler
		}
	}
	return &executorServer{handlers: copied}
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
		return &nibexecutorv1.CancelResponse{Accepted: false, Reason: "no active execution"}, nil
	}
	execution.cancel()
	return &nibexecutorv1.CancelResponse{Accepted: true}, nil
}

func (s *executorServer) Pause(_ context.Context, req *nibexecutorv1.PauseRequest) (*nibexecutorv1.PauseResponse, error) {
	execution := s.findActive(req.GetTaskId(), req.GetLeaseId())
	if execution == nil {
		return &nibexecutorv1.PauseResponse{Accepted: false, Reason: "no active execution"}, nil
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
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("unix listen endpoint %q must be an absolute path", path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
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
	if err := os.Chmod(path, 0o600); err != nil {
		_ = listener.Close()
		_ = os.Remove(path)
		return nil, fmt.Errorf("chmod unix socket %q: %w", path, err)
	}
	return &endpointListener{
		listener: listener,
		endpoint: "unix://" + path,
		cleanup:  func() { _ = os.Remove(path) },
	}, nil
}

func removeStaleSocket(path string) error {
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
	server := grpc.NewServer()
	nibexecutorv1.RegisterExecutorPluginServer(server, newExecutorServer(nil))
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
