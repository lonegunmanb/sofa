package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/lonegunmanb/sofa/nib/model"
	sofaexecutor "github.com/lonegunmanb/sofa/nib/worker/executor"
	nibexecutorv1 "github.com/lonegunmanb/sofa/pkg/nibexecutor/v1"
)

type fakeExecuteServer struct {
	ctx context.Context
}

type taskExecutorFunc func(context.Context, sofaexecutor.AssignedTask, sofaexecutor.Runtime) (sofaexecutor.Outcome, error)

func (f taskExecutorFunc) Execute(ctx context.Context, task sofaexecutor.AssignedTask, rt sofaexecutor.Runtime) (sofaexecutor.Outcome, error) {
	return f(ctx, task, rt)
}

func (f *fakeExecuteServer) Send(*nibexecutorv1.ExecuteEvent) error { return nil }
func (f *fakeExecuteServer) SetHeader(metadata.MD) error            { return nil }
func (f *fakeExecuteServer) SendHeader(metadata.MD) error           { return nil }
func (f *fakeExecuteServer) SetTrailer(metadata.MD)                 {}
func (f *fakeExecuteServer) Context() context.Context               { return f.ctx }
func (f *fakeExecuteServer) SendMsg(any) error                      { return nil }
func (f *fakeExecuteServer) RecvMsg(any) error                      { return nil }

func executeRequestFor(t *testing.T, executorName string) *nibexecutorv1.ExecuteRequest {
	t.Helper()
	specJSON, err := json.Marshal(model.TaskSpec{
		TaskID:   "task-1",
		Owner:    model.OwnerRef{Namespace: "default", Kind: "Run", ID: "run-1"},
		Executor: executorName,
	})
	require.NoError(t, err)
	return &nibexecutorv1.ExecuteRequest{
		Task: &nibexecutorv1.AssignedTask{
			TaskId:   "task-1",
			LeaseId:  "lease-1",
			SpecJson: specJSON,
		},
		RuntimeEndpoint: "unix:///tmp/runtime.sock",
	}
}

func TestExecutorServerHandshakeAdvertisesExactExecutors(t *testing.T) {
	server := newExecutorServer(nil)
	resp, err := server.Handshake(context.Background(), &nibexecutorv1.HandshakeRequest{
		ProtocolVersion: protocolVersion,
	})
	require.NoError(t, err)
	assert.Equal(t, pluginName, resp.GetPluginName())
	assert.Equal(t, protocolVersion, resp.GetProtocolVersion())
	assert.Equal(t, []string{"sofa.merge.v1", "sofa.worker.v1"}, resp.GetSupportedExecutors())

	_, err = server.Handshake(context.Background(), &nibexecutorv1.HandshakeRequest{
		ProtocolVersion: protocolVersion + 1,
	})
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
}

func TestExecutorServerExecuteValidationAndSkeletonDispatch(t *testing.T) {
	server := newExecutorServer(nil)
	stream := &fakeExecuteServer{ctx: context.Background()}

	err := server.Execute(&nibexecutorv1.ExecuteRequest{}, stream)
	assert.Equal(t, codes.InvalidArgument, status.Code(err))

	invalid := &nibexecutorv1.ExecuteRequest{Task: &nibexecutorv1.AssignedTask{SpecJson: []byte("{")}}
	err = server.Execute(invalid, stream)
	assert.Equal(t, codes.InvalidArgument, status.Code(err))

	err = server.Execute(executeRequestFor(t, "unknown.executor"), stream)
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
	assert.Contains(t, err.Error(), "unsupported executor")

	for _, name := range []string{"sofa.merge.v1", "sofa.worker.v1"} {
		err = server.Execute(executeRequestFor(t, name), stream)
		require.Error(t, err)
		assert.Equal(t, codes.Unimplemented, status.Code(err))
		assert.Contains(t, err.Error(), "slice 212")
	}
}

func TestExecutorServerCancelAndPauseTrackActiveExecutions(t *testing.T) {
	started := make(chan struct{})
	handler := func(ctx context.Context, _ *executionRequest, _ nibexecutorv1.ExecutorPlugin_ExecuteServer) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	}
	server := newExecutorServer(map[string]executionHandler{"sofa.worker.v1": handler})
	runErr := make(chan error, 1)
	req := executeRequestFor(t, "sofa.worker.v1")
	go func() {
		runErr <- server.runExecution(req, req.GetTask(), model.TaskSpec{Executor: "sofa.worker.v1"}, handler, &fakeExecuteServer{ctx: context.Background()})
	}()
	<-started
	cancelResp, err := server.Cancel(context.Background(), &nibexecutorv1.CancelRequest{TaskId: "task-1", LeaseId: "lease-1"})
	require.NoError(t, err)
	assert.True(t, cancelResp.GetAccepted())
	assert.ErrorIs(t, <-runErr, context.Canceled)

	pauseStarted := make(chan struct{})
	pauseHandler := func(_ context.Context, req *executionRequest, _ nibexecutorv1.ExecutorPlugin_ExecuteServer) error {
		close(pauseStarted)
		<-req.pause
		return nil
	}
	pauseServer := newExecutorServer(map[string]executionHandler{"sofa.worker.v1": pauseHandler})
	pauseErr := make(chan error, 1)
	pauseReq := executeRequestFor(t, "sofa.worker.v1")
	go func() {
		pauseErr <- pauseServer.runExecution(pauseReq, pauseReq.GetTask(), model.TaskSpec{Executor: "sofa.worker.v1"}, pauseHandler, &fakeExecuteServer{ctx: context.Background()})
	}()
	<-pauseStarted
	pauseResp, err := pauseServer.Pause(context.Background(), &nibexecutorv1.PauseRequest{TaskId: "task-1", LeaseId: "lease-1"})
	require.NoError(t, err)
	assert.True(t, pauseResp.GetAccepted())
	require.NoError(t, <-pauseErr)

	missing, err := pauseServer.Cancel(context.Background(), &nibexecutorv1.CancelRequest{TaskId: "missing"})
	require.NoError(t, err)
	assert.False(t, missing.GetAccepted())
	missingPause, err := pauseServer.Pause(context.Background(), &nibexecutorv1.PauseRequest{TaskId: "missing"})
	require.NoError(t, err)
	assert.False(t, missingPause.GetAccepted())
}

func TestExecutorServerActiveLookupRequiresIdentity(t *testing.T) {
	server := newExecutorServer(nil)
	execution := &activeExecution{taskID: "task-1", leaseID: "lease-1"}
	server.registerActive(execution)
	assert.Nil(t, server.findActive("", ""))
	assert.Equal(t, execution, server.findActive("task-1", ""))
	assert.Equal(t, execution, server.findActive("", "lease-1"))
	assert.Nil(t, server.findActive("task-2", "lease-1"))
	server.unregisterActive(execution)
	assert.Nil(t, server.findActive("task-1", "lease-1"))
}

type fakePauseRuntimeServer struct {
	nibexecutorv1.UnimplementedRuntimeServiceServer
	taskID  string
	leaseID string
	pause   bool
	watchFn func(nibexecutorv1.RuntimeService_WatchPauseServer) error
}

func (s *fakePauseRuntimeServer) Describe(context.Context, *nibexecutorv1.DescribeRuntimeRequest) (*nibexecutorv1.DescribeRuntimeResponse, error) {
	return &nibexecutorv1.DescribeRuntimeResponse{
		TaskId:       s.taskID,
		LeaseId:      s.leaseID,
		Capabilities: &nibexecutorv1.RuntimeCapabilities{Pause: s.pause},
	}, nil
}

func (s *fakePauseRuntimeServer) WatchPause(_ *nibexecutorv1.WatchPauseRequest, stream nibexecutorv1.RuntimeService_WatchPauseServer) error {
	if s.watchFn != nil {
		return s.watchFn(stream)
	}
	return stream.Send(&nibexecutorv1.PauseEvent{Paused: true, Reason: "paused"})
}

func startPauseRuntimeServer(
	t *testing.T,
	taskID, leaseID string,
	pause bool,
	watchFn func(nibexecutorv1.RuntimeService_WatchPauseServer) error,
) (string, func()) {
	t.Helper()
	listener, err := net.Listen("unix", filepath.Join(t.TempDir(), "runtime.sock"))
	require.NoError(t, err)
	server := grpc.NewServer()
	nibexecutorv1.RegisterRuntimeServiceServer(server, &fakePauseRuntimeServer{
		taskID: taskID, leaseID: leaseID, pause: pause, watchFn: watchFn,
	})
	go func() { _ = server.Serve(listener) }()
	return listener.Addr().String(), func() {
		server.Stop()
		_ = listener.Close()
	}
}

func TestGRPCRuntimePauseRequestedBridgesBoundLocalPause(t *testing.T) {
	runtime := &grpcRuntime{capabilities: &nibexecutorv1.RuntimeCapabilities{}, pauseCh: make(chan struct{})}
	local := make(chan struct{})
	runtime.bindPause(local)
	pauseRequested := runtime.PauseRequested()
	require.NotNil(t, pauseRequested)
	close(local)
	select {
	case <-pauseRequested:
	case <-time.After(time.Second):
		t.Fatal("bound local pause signal did not reach PauseRequested")
	}
	runtime.signalPause()
	assert.Nil(t, (&grpcRuntime{}).PauseRequested(), "pause must be opt-in when neither capability nor local signal exists")
}

func TestGRPCRuntimePauseRequestedReconnectsWatchPause(t *testing.T) {
	var calls atomic.Int32
	path, stop := startPauseRuntimeServer(t, "task-watch", "lease-watch", true,
		func(stream nibexecutorv1.RuntimeService_WatchPauseServer) error {
			if calls.Add(1) == 1 {
				return status.Error(codes.Unavailable, "transient watch failure")
			}
			return stream.Send(&nibexecutorv1.PauseEvent{Paused: true, Reason: "operator pause"})
		})
	defer stop()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	conn, err := grpc.NewClient(
		"passthrough:///nib-runtime",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(dialCtx context.Context, _ string) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(dialCtx, "unix", path)
		}),
	)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	runtime := &grpcRuntime{
		client:       nibexecutorv1.NewRuntimeServiceClient(conn),
		capabilities: &nibexecutorv1.RuntimeCapabilities{Pause: true},
		ctx:          ctx,
		pauseCh:      make(chan struct{}),
	}
	pauseRequested := runtime.PauseRequested()
	require.NotNil(t, pauseRequested)
	select {
	case <-pauseRequested:
	case <-time.After(2 * time.Second):
		t.Fatal("PauseRequested did not recover after a transient WatchPause error")
	}
	assert.GreaterOrEqual(t, calls.Load(), int32(2))
}

func TestExecutorHandlerBridgesPauseRPCToExecutingRuntime(t *testing.T) {
	path, stop := startPauseRuntimeServer(t, "task-pause", "lease-pause", true,
		func(stream nibexecutorv1.RuntimeService_WatchPauseServer) error {
			<-stream.Context().Done()
			return nil
		})
	defer stop()
	started := make(chan struct{})
	pauseDelivered := make(chan struct{})
	exec := taskExecutorFunc(func(ctx context.Context, _ sofaexecutor.AssignedTask, rt sofaexecutor.Runtime) (sofaexecutor.Outcome, error) {
		close(started)
		pause := rt.PauseRequested()
		if pause == nil {
			return sofaexecutor.Outcome{}, errors.New("runtime did not expose a pause channel")
		}
		select {
		case <-pause:
			close(pauseDelivered)
		case <-ctx.Done():
			return sofaexecutor.Outcome{}, ctx.Err()
		}
		return sofaexecutor.Outcome{Status: model.TaskStatusCanceled, OutcomeDigest: "paused"}, nil
	})
	server := newExecutorServer(map[string]executionHandler{"sofa.worker.v1": newTaskExecutionHandler(exec)})
	specJSON, err := json.Marshal(model.TaskSpec{TaskID: "task-pause", Executor: "sofa.worker.v1"})
	require.NoError(t, err)
	request := &nibexecutorv1.ExecuteRequest{
		Task: &nibexecutorv1.AssignedTask{
			TaskId: "task-pause", LeaseId: "lease-pause", Generation: 1, Attempt: 1, SpecJson: specJSON,
		},
		RuntimeEndpoint: "unix://" + path,
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	execErr := make(chan error, 1)
	go func() { execErr <- server.Execute(request, &fakeExecuteServer{ctx: ctx}) }()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("executor did not start")
	}
	first, err := server.Pause(ctx, &nibexecutorv1.PauseRequest{TaskId: "task-pause", LeaseId: "lease-pause"})
	require.NoError(t, err)
	assert.True(t, first.GetAccepted())
	duplicate, err := server.Pause(ctx, &nibexecutorv1.PauseRequest{TaskId: "task-pause", LeaseId: "lease-pause"})
	require.NoError(t, err)
	assert.True(t, duplicate.GetAccepted())
	select {
	case <-pauseDelivered:
	case <-time.After(2 * time.Second):
		t.Fatal("accepted Pause RPC did not reach the executing runtime")
	}
	select {
	case err := <-execErr:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("execution did not finish after pause")
	}
}

func TestListenEndpointValidation(t *testing.T) {
	ctx := context.Background()
	_, err := listenEndpoint(ctx, "relative.sock")
	require.Error(t, err)
	_, err = listenEndpoint(ctx, "tcp://0.0.0.0:12345")
	require.Error(t, err)
	_, err = listenEndpoint(ctx, "unix://relative/path.sock")
	require.Error(t, err)
}

type fakeRuntimeDecisionServer struct {
	nibexecutorv1.UnimplementedRuntimeServiceServer
	decisions         []*nibexecutorv1.Decision
	registered        []*nibexecutorv1.SessionRecord
	hostHelperEnv     []string
	hostHelperErr     error
	hostHelperRequest *nibexecutorv1.PrepareHostHelperRequest
}

func (s *fakeRuntimeDecisionServer) PrepareHostHelper(_ context.Context, req *nibexecutorv1.PrepareHostHelperRequest) (*nibexecutorv1.PrepareHostHelperResponse, error) {
	s.hostHelperRequest = req
	if s.hostHelperErr != nil {
		return nil, s.hostHelperErr
	}
	return &nibexecutorv1.PrepareHostHelperResponse{Env: append([]string(nil), s.hostHelperEnv...)}, nil
}

func (s *fakeRuntimeDecisionServer) DrainDecisions(context.Context, *nibexecutorv1.DrainDecisionsRequest) (*nibexecutorv1.DrainDecisionsResponse, error) {
	return &nibexecutorv1.DrainDecisionsResponse{Decisions: s.decisions}, nil
}

func (s *fakeRuntimeDecisionServer) RegisterSession(_ context.Context, req *nibexecutorv1.RegisterSessionRequest) (*nibexecutorv1.RegisterSessionResponse, error) {
	s.registered = append(s.registered, req.GetSession())
	return &nibexecutorv1.RegisterSessionResponse{Accepted: true}, nil
}

func TestGRPCDecisionClientDrainDecisions(t *testing.T) {
	ctx := context.Background()
	listener := bufconn.Listen(1024 * 1024)
	server := grpc.NewServer()
	fakeServer := &fakeRuntimeDecisionServer{decisions: []*nibexecutorv1.Decision{{
		Id:         "decision-1",
		Prompt:     "continue?",
		AnswerJson: []byte(`"yes"`),
		Target:     "qc",
	}}}
	nibexecutorv1.RegisterRuntimeServiceServer(server, fakeServer)
	go func() { _ = server.Serve(listener) }()
	defer server.Stop()

	conn, err := grpc.NewClient(
		"passthrough:///bufnet",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	client := grpcDecisionClient{client: nibexecutorv1.NewRuntimeServiceClient(conn)}
	decisions, err := client.DrainDecisions(ctx)
	require.NoError(t, err)
	require.Len(t, decisions, 1)
	assert.Equal(t, "decision-1", decisions[0].ID)
	assert.Equal(t, "continue?", decisions[0].Prompt)
	assert.Equal(t, "qc", decisions[0].Target)
	assert.JSONEq(t, `"yes"`, string(decisions[0].Answer))

	sessionClient := grpcSessionManager{client: nibexecutorv1.NewRuntimeServiceClient(conn)}
	err = sessionClient.RegisterSession(ctx, sofaexecutor.SessionRegistration{
		Role: "work", SessionID: "grpc-work-session", SupportsSessionFork: true, HarnessName: "codex",
	})
	require.NoError(t, err)
	require.Len(t, fakeServer.registered, 1)
	assert.Equal(t, "grpc-work-session", fakeServer.registered[0].GetSessionId())
	assert.Equal(t, "work", fakeServer.registered[0].GetRole())
}

var _ sofaexecutor.HostHelperRuntime = (*grpcRuntime)(nil)

func TestGRPCRuntimePrepareHostHelper(t *testing.T) {
	ctx := context.Background()
	listener := bufconn.Listen(1024 * 1024)
	server := grpc.NewServer()
	fakeServer := &fakeRuntimeDecisionServer{hostHelperEnv: []string{
		"HELPER_ENDPOINT=unix:///host/helper.sock",
	}}
	nibexecutorv1.RegisterRuntimeServiceServer(server, fakeServer)
	go func() { _ = server.Serve(listener) }()
	defer server.Stop()

	conn, err := grpc.NewClient(
		"passthrough:///bufnet",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	runtime := &grpcRuntime{
		client:       nibexecutorv1.NewRuntimeServiceClient(conn),
		capabilities: &nibexecutorv1.RuntimeCapabilities{HostHelper: true},
	}
	result, err := runtime.PrepareHostHelper(ctx, sofaexecutor.HostHelperRequest{
		Helper:      "git-credential",
		SecretName:  "git_token",
		SecretScope: "git_cred_helper",
		Parameters: map[string]string{
			"kind":       "token",
			"remote_url": "https://github.com/acme/repo.git",
		},
	})
	require.NoError(t, err)
	assert.Equal(t, fakeServer.hostHelperEnv, result.Env)
	require.NotNil(t, fakeServer.hostHelperRequest)
	assert.Equal(t, "git-credential", fakeServer.hostHelperRequest.GetHelper())
	assert.Equal(t, "git_token", fakeServer.hostHelperRequest.GetSecretName())
	assert.Equal(t, "git_cred_helper", fakeServer.hostHelperRequest.GetSecretScope())
	assert.Equal(t, map[string]string{
		"kind":       "token",
		"remote_url": "https://github.com/acme/repo.git",
	}, fakeServer.hostHelperRequest.GetParameters())

	runtime.capabilities = &nibexecutorv1.RuntimeCapabilities{}
	_, err = runtime.PrepareHostHelper(ctx, sofaexecutor.HostHelperRequest{
		Helper: "git-credential", SecretName: "git_token", SecretScope: "git_cred_helper",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unavailable")

	fakeServer.hostHelperErr = status.Error(codes.FailedPrecondition, "secret missing")
	runtime.capabilities = &nibexecutorv1.RuntimeCapabilities{HostHelper: true}
	_, err = runtime.PrepareHostHelper(ctx, sofaexecutor.HostHelperRequest{
		Helper: "git-credential", SecretName: "git_token", SecretScope: "git_cred_helper",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "secret missing")
}
