package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"

	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/grpcutf8"
	"github.com/lonegunmanb/sofa/nib/model"
	nibexecutorv1 "github.com/lonegunmanb/sofa/nib/pkg/nibexecutor/v1"
	sofaexecutor "github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/executor/grpccontrol"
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
	assert.True(t, utf8.ValidString(missing.GetReason()))
	missingPause, err := pauseServer.Pause(context.Background(), &nibexecutorv1.PauseRequest{TaskId: "missing"})
	require.NoError(t, err)
	assert.False(t, missingPause.GetAccepted())
	assert.True(t, utf8.ValidString(missingPause.GetReason()))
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

type recordingControlRuntimeServer struct {
	nibexecutorv1.UnimplementedRuntimeServiceServer

	mu        sync.Mutex
	saves     []*nibexecutorv1.SaveCheckpointRequest
	gets      []*nibexecutorv1.GetArtifactRequest
	puts      []*nibexecutorv1.PutArtifactRequest
	answers   []*nibexecutorv1.AnswerDecisionRequest
	decisions []*nibexecutorv1.Decision
}

func (s *recordingControlRuntimeServer) Describe(context.Context, *nibexecutorv1.DescribeRuntimeRequest) (*nibexecutorv1.DescribeRuntimeResponse, error) {
	return &nibexecutorv1.DescribeRuntimeResponse{
		TaskId:       "task-1",
		LeaseId:      "lease-1",
		Capabilities: &nibexecutorv1.RuntimeCapabilities{},
	}, nil
}

func (s *recordingControlRuntimeServer) SaveCheckpoint(_ context.Context, req *nibexecutorv1.SaveCheckpointRequest) (*nibexecutorv1.SaveCheckpointResponse, error) {
	s.mu.Lock()
	s.saves = append(s.saves, req)
	s.mu.Unlock()
	return &nibexecutorv1.SaveCheckpointResponse{Seq: req.GetSeq()}, nil
}

func (s *recordingControlRuntimeServer) GetArtifact(req *nibexecutorv1.GetArtifactRequest, stream grpc.ServerStreamingServer[nibexecutorv1.GetArtifactResponse]) error {
	s.mu.Lock()
	s.gets = append(s.gets, req)
	s.mu.Unlock()
	return stream.Send(&nibexecutorv1.GetArtifactResponse{
		Kind: &nibexecutorv1.GetArtifactResponse_Meta{Meta: &nibexecutorv1.ArtifactMeta{
			Key:    req.GetKey(),
			Sha256: req.GetExpectedSha256(),
		}},
	})
}

func (s *recordingControlRuntimeServer) PutArtifact(stream grpc.ClientStreamingServer[nibexecutorv1.PutArtifactRequest, nibexecutorv1.PutArtifactResponse]) error {
	var key string
	for {
		req, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return stream.SendAndClose(&nibexecutorv1.PutArtifactResponse{Key: key})
		}
		if err != nil {
			return err
		}
		key = req.GetKey()
		s.mu.Lock()
		s.puts = append(s.puts, req)
		s.mu.Unlock()
	}
}

func (s *recordingControlRuntimeServer) AnswerDecision(_ context.Context, req *nibexecutorv1.AnswerDecisionRequest) (*nibexecutorv1.AnswerDecisionResponse, error) {
	s.mu.Lock()
	s.answers = append(s.answers, req)
	s.mu.Unlock()
	return &nibexecutorv1.AnswerDecisionResponse{}, nil
}

func (s *recordingControlRuntimeServer) DrainDecisions(context.Context, *nibexecutorv1.DrainDecisionsRequest) (*nibexecutorv1.DrainDecisionsResponse, error) {
	s.mu.Lock()
	decisions := append([]*nibexecutorv1.Decision(nil), s.decisions...)
	s.mu.Unlock()
	return &nibexecutorv1.DrainDecisionsResponse{Decisions: decisions}, nil
}

func startExecutorControlRuntimeServer(t *testing.T, srv nibexecutorv1.RuntimeServiceServer) string {
	t.Helper()
	listener, err := net.Listen("unix", filepath.Join(t.TempDir(), "runtime.sock"))
	require.NoError(t, err)
	server := grpc.NewServer(
		grpc.MaxConcurrentStreams(1),
		grpc.ChainUnaryInterceptor(
			grpcutf8.UnaryServerInterceptor(),
			grpccontrol.UnaryServerInterceptor(),
		),
		grpc.ChainStreamInterceptor(
			grpcutf8.StreamServerInterceptor(),
			grpccontrol.StreamServerInterceptor(),
		),
	)
	nibexecutorv1.RegisterRuntimeServiceServer(server, srv)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() {
		server.Stop()
		_ = listener.Close()
	})
	return listener.Addr().String()
}

func TestDialExecutorRuntimeRejectsMalformedControlBeforeSanitization(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	srv := &recordingControlRuntimeServer{
		decisions: []*nibexecutorv1.Decision{{Id: "decision-1", Prompt: "drain \xff", Target: "qc"}},
	}
	path := startExecutorControlRuntimeServer(t, srv)
	rt, err := dialExecutorRuntime(ctx, sofaexecutor.AssignedTask{TaskID: "task-1", LeaseID: "lease-1"}, "unix://"+path)
	require.NoError(t, err)
	defer func() { _ = rt.Close() }()

	_, err = rt.client.SaveCheckpoint(ctx, &nibexecutorv1.SaveCheckpointRequest{Seq: 1, OutcomeDigest: "digest\xff", BlobKey: "blob\xfe"})
	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
	_, err = rt.client.GetArtifact(ctx, &nibexecutorv1.GetArtifactRequest{Key: "file\xff", ExpectedSha256: "abc\xfe"})
	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
	put, err := rt.client.PutArtifact(ctx)
	require.NoError(t, err)
	err = put.Send(&nibexecutorv1.PutArtifactRequest{Key: "file\xff", ExpectedSha256: "abc\xfe"})
	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
	require.NoError(t, ctx.Err(), "rejection must not cancel the caller context")
	describeCtx, describeCancel := context.WithTimeout(ctx, time.Second)
	defer describeCancel()
	described, err := rt.client.Describe(describeCtx, &nibexecutorv1.DescribeRuntimeRequest{})
	require.NoError(t, err)
	assert.Equal(t, "task-1", described.GetTaskId())
	_, err = rt.client.AnswerDecision(ctx, &nibexecutorv1.AnswerDecisionRequest{Id: "answer\xff", Prompt: "ok"})
	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, status.Code(err))

	srv.mu.Lock()
	assert.Empty(t, srv.saves)
	assert.Empty(t, srv.gets)
	assert.Empty(t, srv.puts)
	assert.Empty(t, srv.answers)
	srv.mu.Unlock()

	_, err = rt.client.AnswerDecision(ctx, &nibexecutorv1.AnswerDecisionRequest{Id: "answer-1", Prompt: "question \xff"})
	require.NoError(t, err)
	drained, err := rt.client.DrainDecisions(ctx, &nibexecutorv1.DrainDecisionsRequest{})
	require.NoError(t, err)
	require.Len(t, drained.GetDecisions(), 1)
	assert.True(t, utf8.ValidString(drained.GetDecisions()[0].GetPrompt()))
	assert.Equal(t, "drain \uFFFD", drained.GetDecisions()[0].GetPrompt())
	srv.mu.Lock()
	require.Len(t, srv.answers, 1)
	assert.True(t, utf8.ValidString(srv.answers[0].GetPrompt()))
	assert.Equal(t, "question \uFFFD", srv.answers[0].GetPrompt())
	srv.mu.Unlock()
}

func TestExecutorGRPCServerRejectsControlAndSanitizesStreamEvents(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	specJSON, err := json.Marshal(model.TaskSpec{TaskID: "task-1", Executor: "sofa.worker.v1"})
	require.NoError(t, err)

	var handlerCalls atomic.Int32
	var invalidControl atomic.Bool
	handler := func(_ context.Context, _ *executionRequest, stream nibexecutorv1.ExecutorPlugin_ExecuteServer) error {
		handlerCalls.Add(1)
		if invalidControl.Load() {
			return stream.Send(&nibexecutorv1.ExecuteEvent{
				Kind: &nibexecutorv1.ExecuteEvent_Heartbeat{Heartbeat: &nibexecutorv1.Heartbeat{TaskId: "task\xff"}},
			})
		}
		for _, event := range []*nibexecutorv1.ExecuteEvent{
			{Kind: &nibexecutorv1.ExecuteEvent_Heartbeat{Heartbeat: &nibexecutorv1.Heartbeat{TaskId: "task-1", Message: "beat \xff"}}},
			{Kind: &nibexecutorv1.ExecuteEvent_Progress{Progress: &nibexecutorv1.Progress{TaskId: "task-1", Message: "progress \xff"}}},
			{Kind: &nibexecutorv1.ExecuteEvent_Outcome{Outcome: &nibexecutorv1.Outcome{Status: "succeeded", OutcomeDigest: "digest-1"}}},
		} {
			if err := stream.Send(event); err != nil {
				return err
			}
		}
		return nil
	}

	listener := bufconn.Listen(1 << 20)
	server := newExecutorGRPCServer(map[string]executionHandler{"sofa.worker.v1": handler})
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	conn, err := grpc.NewClient(
		"passthrough:///bufconn",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return listener.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithChainUnaryInterceptor(
			grpccontrol.UnaryClientInterceptor(),
			grpcutf8.UnaryClientInterceptor(),
		),
		grpc.WithChainStreamInterceptor(
			grpccontrol.StreamClientInterceptor(),
			grpcutf8.StreamClientInterceptor(),
		),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	client := nibexecutorv1.NewExecutorPluginClient(conn)

	_, err = client.Cancel(ctx, &nibexecutorv1.CancelRequest{TaskId: "task\xff", LeaseId: "lease-1"})
	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
	_, err = client.Pause(ctx, &nibexecutorv1.PauseRequest{TaskId: "task-1", LeaseId: "lease\xfe"})
	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, status.Code(err))

	_, err = client.Execute(ctx, &nibexecutorv1.ExecuteRequest{
		Task: &nibexecutorv1.AssignedTask{TaskId: "task\xff", LeaseId: "lease-1", SpecJson: specJSON},
	})
	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
	assert.Zero(t, handlerCalls.Load(), "malformed execute ids must never reach a handler")

	validRequest := &nibexecutorv1.ExecuteRequest{
		Task: &nibexecutorv1.AssignedTask{TaskId: "task-1", LeaseId: "lease-1", SpecJson: specJSON},
	}
	stream, err := client.Execute(ctx, validRequest)
	require.NoError(t, err)
	var heartbeatMessage, progressMessage string
	for {
		event, recvErr := stream.Recv()
		if errors.Is(recvErr, io.EOF) {
			break
		}
		require.NoError(t, recvErr)
		if event.GetHeartbeat() != nil {
			heartbeatMessage = event.GetHeartbeat().GetMessage()
		}
		if event.GetProgress() != nil {
			progressMessage = event.GetProgress().GetMessage()
		}
	}
	assert.True(t, utf8.ValidString(heartbeatMessage))
	assert.Equal(t, "beat \uFFFD", heartbeatMessage)
	assert.True(t, utf8.ValidString(progressMessage))
	assert.Equal(t, "progress \uFFFD", progressMessage)
	assert.Equal(t, int32(1), handlerCalls.Load())

	invalidControl.Store(true)
	stream, err = client.Execute(ctx, validRequest)
	require.NoError(t, err)
	_, err = stream.Recv()
	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, status.Code(err), "server control response must be rejected instead of sanitized")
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

func TestListenEndpointPreservesUnixSocketPathThroughSymlinkedReleaseParent(t *testing.T) {
	root, err := os.MkdirTemp("", "execsock")
	require.NoError(t, err)
	defer func() { _ = os.RemoveAll(root) }()
	releases := filepath.Join(root, "releases")
	current := filepath.Join(releases, "current")
	require.NoError(t, os.MkdirAll(current, 0o750))
	link := filepath.Join(root, "current")
	require.NoError(t, os.Symlink(current, link))

	configured := link + string(filepath.Separator) + ".." + string(filepath.Separator) + "executor.sock"
	listener, err := listenEndpoint(context.Background(), "unix://"+configured)
	require.NoError(t, err)
	defer listener.close()

	assert.Equal(t, "unix://"+configured, listener.endpoint)
	info, statErr := os.Lstat(filepath.Join(releases, "executor.sock"))
	require.NoError(t, statErr, "the socket must bind where the OS resolves the configured path")
	assert.NotZero(t, info.Mode()&os.ModeSocket)
	_, wrongErr := os.Lstat(filepath.Join(root, "executor.sock"))
	assert.ErrorIs(t, wrongErr, os.ErrNotExist, "lexically cleaning the endpoint must not relocate the socket")
}

type fakeRuntimeDecisionServer struct {
	nibexecutorv1.UnimplementedRuntimeServiceServer
	decisions         []*nibexecutorv1.Decision
	answered          []*nibexecutorv1.AnswerDecisionRequest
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

func (s *fakeRuntimeDecisionServer) AnswerDecision(_ context.Context, req *nibexecutorv1.AnswerDecisionRequest) (*nibexecutorv1.AnswerDecisionResponse, error) {
	s.answered = append(s.answered, req)
	return &nibexecutorv1.AnswerDecisionResponse{}, nil
}

func TestGRPCDecisionClientDrainDecisions(t *testing.T) {
	ctx := context.Background()
	listener := bufconn.Listen(1024 * 1024)
	server := grpc.NewServer()
	fakeServer := &fakeRuntimeDecisionServer{decisions: []*nibexecutorv1.Decision{{
		Id:               "decision-1",
		Prompt:           "continue?",
		AnswerJson:       []byte(`"yes"`),
		Target:           "qc",
		SourceKind:       "mcp",
		SourceClientName: "mcp-client",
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
	assert.Equal(t, "mcp", decisions[0].SourceKind)
	assert.Equal(t, "mcp-client", decisions[0].SourceClientName)
	assert.JSONEq(t, `"yes"`, string(decisions[0].Answer))

}

func TestGRPCDecisionClientSanitizesFreeFormPrompts(t *testing.T) {
	ctx := context.Background()
	listener := bufconn.Listen(1024 * 1024)
	server := grpc.NewServer(
		grpc.ChainUnaryInterceptor(grpcutf8.UnaryServerInterceptor()),
		grpc.ChainStreamInterceptor(grpcutf8.StreamServerInterceptor()),
	)
	fakeServer := &fakeRuntimeDecisionServer{decisions: []*nibexecutorv1.Decision{{
		Id:     "decision-1",
		Prompt: "drain \xff",
		Target: "qc",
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
	err = client.Answer(ctx, sofaexecutor.Decision{ID: "answer-1", Prompt: "answer \xfe"})
	require.NoError(t, err)
	require.Len(t, fakeServer.answered, 1)
	assert.Equal(t, "answer-1", fakeServer.answered[0].GetId())
	assert.True(t, utf8.ValidString(fakeServer.answered[0].GetPrompt()))
	assert.Equal(t, "answer \uFFFD", fakeServer.answered[0].GetPrompt())

	decisions, err := client.DrainDecisions(ctx)
	require.NoError(t, err)
	require.Len(t, decisions, 1)
	assert.Equal(t, "decision-1", decisions[0].ID)
	assert.True(t, utf8.ValidString(decisions[0].Prompt))
	assert.Equal(t, "drain \uFFFD", decisions[0].Prompt)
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

func pending288a(t *testing.T, observed ...any) {
	t.Helper()
	t.Log("observed before implementation:", observed)
	t.Skip("pending implementation in next worker")
}

func TestExecutorServerHandshakeV2(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	client := executorClient288a(t, newExecutorServer(nil))
	v2, v2Err := client.Handshake(ctx, &nibexecutorv1.HandshakeRequest{ProtocolVersion: 2})
	_, v1Err := client.Handshake(ctx, &nibexecutorv1.HandshakeRequest{ProtocolVersion: 1})
	// PENDING_IMPL: negotiate v2 exclusively.
	pending288a(t, v2, v2Err, v1Err)
	require.Equal(t, uint32(2), protocolVersion)
	require.NoError(t, v2Err)
	require.Equal(t, uint32(2), v2.GetProtocolVersion())
	require.Equal(t, codes.FailedPrecondition, status.Code(v1Err))
}

type interactiveExecutor288a struct {
	sofaexecutor.TaskExecutor
	interact func(context.Context, sofaexecutor.InteractRequest, func(sofaexecutor.InteractEvent) error) error
}

func (e interactiveExecutor288a) Interact(ctx context.Context, req sofaexecutor.InteractRequest, emit func(sofaexecutor.InteractEvent) error) error {
	return e.interact(ctx, req, emit)
}

func executorClient288a(t *testing.T, srv *executorServer) nibexecutorv1.ExecutorPluginClient {
	t.Helper()
	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer()
	nibexecutorv1.RegisterExecutorPluginServer(server, srv)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	conn, err := grpc.NewClient("passthrough:///executor-288a", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return nibexecutorv1.NewExecutorPluginClient(conn)
}

// Start a real Execute RPC and leave its handler active until cleanup, even if Cancel is called.
func startActive288a(t *testing.T, ctx context.Context, name string, exec sofaexecutor.TaskExecutor) (nibexecutorv1.ExecutorPluginClient, *executorServer) {
	t.Helper()
	started := make(chan struct{})
	release := make(chan struct{})
	handler := func(ctx context.Context, _ *executionRequest, _ nibexecutorv1.ExecutorPlugin_ExecuteServer) error {
		close(started)
		<-release
		return ctx.Err()
	}
	srv := newExecutorServerWithExecutors(map[string]executionHandler{name: handler}, map[string]sofaexecutor.TaskExecutor{name: exec})
	client := executorClient288a(t, srv)
	t.Cleanup(func() { close(release) })
	_, err := client.Execute(ctx, executeRequestFor(t, name))
	require.NoError(t, err)
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatalf("Execute did not start: %v", ctx.Err())
	}
	require.NotNil(t, srv.findActive("task-1", "lease-1"))
	return client, srv
}

func interactRequest288a() *nibexecutorv1.InteractRequest {
	return &nibexecutorv1.InteractRequest{TaskId: "task-1", LeaseId: "lease-1", InteractionId: "ask-1",
		Channel: "work", Method: "ask", PayloadJson: []byte(`{"question":"café?"}`)}
}

func TestExecutorServerInteractStreamsEvents(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	received := make(chan sofaexecutor.InteractRequest, 1)
	exec := interactiveExecutor288a{interact: func(_ context.Context, req sofaexecutor.InteractRequest, emit func(sofaexecutor.InteractEvent) error) error {
		received <- req
		if err := emit(sofaexecutor.InteractEvent{EventType: "delta", PayloadJSON: []byte(`{"text":"café"}`)}); err != nil {
			return err
		}
		return emit(sofaexecutor.InteractEvent{InteractionID: "terminal-1", EventType: "failed", Terminal: true,
			ErrorCode: "SIDECAR_FAILED", ErrorMessage: "bad byte \xff"})
	}}
	client, _ := startActive288a(t, ctx, "sofa.worker.v1", exec)
	stream, err := client.Interact(ctx, interactRequest288a())
	require.NoError(t, err)
	delta, err := stream.Recv()
	// PENDING_IMPL: forward request fields and both frames on the wire.
	pending288a(t, delta, err)
	require.NoError(t, err)
	require.True(t, proto.Equal(&nibexecutorv1.InteractEvent{InteractionId: "ask-1", EventType: "delta", PayloadJson: []byte(`{"text":"café"}`)}, delta), "delta = %v", delta)
	terminal, err := stream.Recv()
	require.NoError(t, err)
	require.True(t, proto.Equal(&nibexecutorv1.InteractEvent{InteractionId: "terminal-1", EventType: "failed", Terminal: true,
		ErrorCode: "SIDECAR_FAILED", ErrorMessage: "bad byte �"}, terminal), "terminal = %v", terminal)
	_, err = stream.Recv()
	require.ErrorIs(t, err, io.EOF)
	select {
	case got := <-received:
		require.Equal(t, sofaexecutor.InteractRequest{TaskID: "task-1", LeaseID: "lease-1", InteractionID: "ask-1",
			Channel: "work", Method: "ask", PayloadJSON: []byte(`{"question":"café?"}`)}, got)
	default:
		t.Fatal("executor never received the interaction")
	}
}

func TestExecutorServerInteractAdversarial(t *testing.T) {
	// Probe 1: sibling Cancel while Execute and Interact are running (separate test below).
	// Probe 2: wrong task with live lease and wrong lease with live task.
	// Probe 3: executor call counter and stream status are independent oracles.
	// Probe 4: reject the canceled execution even while it is still registered.
	// Probe 5: all requests cross the real gRPC serialization boundary.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var calls atomic.Int32
	exec := interactiveExecutor288a{interact: func(context.Context, sofaexecutor.InteractRequest, func(sofaexecutor.InteractEvent) error) error {
		calls.Add(1)
		return nil
	}}
	client, _ := startActive288a(t, ctx, "sofa.worker.v1", exec)
	for _, tc := range []struct {
		name                string
		task, lease, method string
		code                codes.Code
	}{
		{"missing task", "", "lease-1", "ask", codes.InvalidArgument},
		{"missing lease", "task-1", "", "ask", codes.InvalidArgument},
		{"missing method", "task-1", "lease-1", "", codes.InvalidArgument},
		{"blank task", " \t", "lease-1", "ask", codes.InvalidArgument},
		{"blank lease", "task-1", " \t", "ask", codes.InvalidArgument},
		{"blank method", "task-1", "lease-1", " \t", codes.InvalidArgument},
		{"unknown task", "task-2", "lease-1", "ask", codes.FailedPrecondition},
		{"unknown lease", "task-1", "lease-2", "ask", codes.FailedPrecondition},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := interactRequest288a()
			req.TaskId, req.LeaseId, req.Method = tc.task, tc.lease, tc.method
			stream, err := client.Interact(ctx, req)
			require.NoError(t, err)
			_, err = stream.Recv()
			require.Zero(t, calls.Load(), "rejected input reached the executor")
			// PENDING_IMPL: validate identity and method before dispatch.
			pending288a(t, err)
			require.Equal(t, tc.code, status.Code(err), "%v", err)
		})
	}
	t.Run("canceled execution", func(t *testing.T) {
		cancelActive288a(t, ctx, client)
		stream, err := client.Interact(ctx, interactRequest288a())
		require.NoError(t, err)
		_, err = stream.Recv()
		require.Zero(t, calls.Load(), "canceled execution received an interaction")
		// PENDING_IMPL: a canceled execution is ineligible before Execute returns.
		pending288a(t, err)
		require.Equal(t, codes.FailedPrecondition, status.Code(err), "%v", err)
	})
}

func TestExecutorServerInteractRejectsMerge(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	client, _ := startActive288a(t, ctx, "sofa.merge.v1", &runner.SofaMergeTaskExecutor{})
	stream, err := client.Interact(ctx, interactRequest288a())
	require.NoError(t, err)
	_, err = stream.Recv()
	// PENDING_IMPL: reject an active executor without the optional SPI.
	pending288a(t, err)
	require.Equal(t, codes.Unimplemented, status.Code(err), "%v", err)
}

func cancelActive288a(t *testing.T, ctx context.Context, client nibexecutorv1.ExecutorPluginClient) {
	t.Helper()
	resp, err := client.Cancel(ctx, &nibexecutorv1.CancelRequest{TaskId: "task-1", LeaseId: "lease-1"})
	require.NoError(t, err)
	require.True(t, resp.GetAccepted(), "%v", resp)
}

func TestExecutorServerCancelStopsInFlightInteract(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	observed := make(chan error, 1)
	exec := interactiveExecutor288a{interact: func(ctx context.Context, _ sofaexecutor.InteractRequest, emit func(sofaexecutor.InteractEvent) error) error {
		if err := emit(sofaexecutor.InteractEvent{EventType: "delta"}); err != nil {
			return err
		}
		<-ctx.Done()
		observed <- ctx.Err()
		return ctx.Err()
	}}
	client, _ := startActive288a(t, ctx, "sofa.worker.v1", exec)
	stream, err := client.Interact(ctx, interactRequest288a())
	require.NoError(t, err)
	first, firstErr := stream.Recv() // The frame proves Interact entered before Cancel.
	cancelActive288a(t, ctx, client)
	// PENDING_IMPL: Cancel propagates while Execute and the caller context are still live.
	pending288a(t, first, firstErr)
	require.NoError(t, firstErr)
	require.Equal(t, "delta", first.GetEventType())
	_, err = stream.Recv()
	require.Equal(t, codes.Canceled, status.Code(err), "%v", err)
	require.NoError(t, ctx.Err(), "caller context canceled or timed out")
	select {
	case err := <-observed:
		require.ErrorIs(t, err, context.Canceled)
	default:
		t.Fatal("interaction executor did not observe cancellation")
	}
}

func TestRuntimeExecutorHandlersInjectActiveSidecarOpener(t *testing.T) {
	var handlers map[string]executionHandler
	var executors map[string]sofaexecutor.TaskExecutor
	var err error
	// The legacy factory exposes closures only. The implementation adds the executor bindings.
	switch factory := any(newRuntimeExecutorHandlers).(type) {
	case func() (map[string]executionHandler, error):
		handlers, err = factory()
	case func() (map[string]executionHandler, map[string]sofaexecutor.TaskExecutor, error):
		handlers, executors, err = factory()
	default:
		t.Fatal("unexpected runtime handler factory signature")
	}
	require.NoError(t, err)
	require.NotNil(t, handlers[runner.SofaWorkerExecutorName])
	// PENDING_IMPL: inspect the worker instance bound by the production factory.
	pending288a(t, len(executors))
	worker, ok := executors[runner.SofaWorkerExecutorName].(*runner.SofaWorkerExecutor)
	require.True(t, ok, "worker executor = %T", executors[runner.SofaWorkerExecutorName])
	require.NotNil(t, worker)
	opener, ok := worker.SidecarOpener.(*runner.SofaSidecarOpener)
	require.True(t, ok, "sidecar opener = %T", worker.SidecarOpener)
	require.NotNil(t, opener)
	require.NotNil(t, opener.Executor)
	require.NotNil(t, opener.Executor.Installer)
	require.Equal(t, 2*time.Minute, opener.Executor.StartTimeout)
}

func TestExecutorServerInteractErrorMapping(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cases := []struct {
		method string
		err    error
		code   codes.Code
	}{
		{"unsupported", errors.Join(errors.New("not available"), sofaexecutor.ErrUnsupportedCapability), codes.Unimplemented},
		{"status", status.Error(codes.Aborted, "executor rejected request"), codes.Aborted},
		{"canceled", context.Canceled, codes.Canceled},
		{"deadline", context.DeadlineExceeded, codes.DeadlineExceeded},
		{"other", errors.New("unexpected executor failure"), codes.Internal},
	}
	exec := interactiveExecutor288a{interact: func(_ context.Context, req sofaexecutor.InteractRequest, _ func(sofaexecutor.InteractEvent) error) error {
		for _, tc := range cases {
			if tc.method == req.Method {
				return tc.err
			}
		}
		return status.Error(codes.NotFound, "test method not found")
	}}
	client, _ := startActive288a(t, ctx, "sofa.worker.v1", exec)
	for _, tc := range cases {
		t.Run(tc.method, func(t *testing.T) {
			req := interactRequest288a()
			req.Method = tc.method
			stream, err := client.Interact(ctx, req)
			require.NoError(t, err)
			_, err = stream.Recv()
			// PENDING_IMPL: errors map to their contract statuses; existing statuses are preserved.
			pending288a(t, err)
			require.Equal(t, tc.code, status.Code(err), "%v", err)
			if want, ok := status.FromError(tc.err); ok {
				require.Equal(t, want.Message(), status.Convert(err).Message())
			}
			require.NoError(t, ctx.Err())
		})
	}
}

type interactSendSpy288a struct {
	nibexecutorv1.ExecutorPlugin_InteractServer
	ctx  context.Context
	send func(*nibexecutorv1.InteractEvent) error
}

func (s interactSendSpy288a) Context() context.Context                   { return s.ctx }
func (s interactSendSpy288a) Send(ev *nibexecutorv1.InteractEvent) error { return s.send(ev) }

func TestExecutorServerInteractCopiesPayloadAndPropagatesSendError(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	blocked := status.Error(codes.ResourceExhausted, "stream send failed")
	exec := interactiveExecutor288a{interact: func(_ context.Context, _ sofaexecutor.InteractRequest, emit func(sofaexecutor.InteractEvent) error) error {
		payload := []byte(`{"value":1}`)
		if err := emit(sofaexecutor.InteractEvent{PayloadJSON: payload, EventType: "delta"}); err != nil {
			return err
		}
		payload[len(payload)-2] = '2'
		return emit(sofaexecutor.InteractEvent{PayloadJSON: payload, EventType: "delta"})
	}}
	_, srv := startActive288a(t, ctx, "sofa.worker.v1", exec)
	var sent []*nibexecutorv1.InteractEvent
	err := srv.Interact(interactRequest288a(), interactSendSpy288a{ctx: ctx, send: func(ev *nibexecutorv1.InteractEvent) error {
		sent = append(sent, ev) // The spy deliberately does not copy the payload.
		if len(sent) == 2 {
			return blocked
		}
		return nil
	}})
	// PENDING_IMPL: preserve the status from Send and isolate the previously forwarded buffer.
	pending288a(t, err)
	require.True(t, proto.Equal(status.Convert(blocked).Proto(), status.Convert(err).Proto()), "send error = %v", err)
	require.Len(t, sent, 2)
	require.Equal(t, []byte(`{"value":1}`), sent[0].GetPayloadJson())
	require.Equal(t, []byte(`{"value":2}`), sent[1].GetPayloadJson())
}

func TestExecutorServerInteractSerializesConcurrentEmits(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	ids := []string{"alpha", "beta", "gamma", "delta", "epsilon", "zeta", "eta", "theta"}
	exec := interactiveExecutor288a{interact: func(_ context.Context, _ sofaexecutor.InteractRequest, emit func(sofaexecutor.InteractEvent) error) error {
		start := make(chan struct{})
		results := make(chan error, len(ids))
		for _, id := range ids {
			go func() {
				<-start
				results <- emit(sofaexecutor.InteractEvent{InteractionID: id, EventType: "delta"})
			}()
		}
		close(start)
		var err error
		for range ids {
			err = errors.Join(err, <-results)
		}
		return err
	}}
	client, _ := startActive288a(t, ctx, "sofa.worker.v1", exec)
	stream, err := client.Interact(ctx, interactRequest288a())
	require.NoError(t, err)
	first, err := stream.Recv()
	// PENDING_IMPL: concurrent callbacks must send each distinct frame once without a transport race.
	pending288a(t, first, err)
	require.NoError(t, err)
	got := []string{first.GetInteractionId()}
	for range len(ids) - 1 {
		frame, err := stream.Recv()
		require.NoError(t, err)
		got = append(got, frame.GetInteractionId())
	}
	require.ElementsMatch(t, ids, got)
	_, err = stream.Recv()
	require.ErrorIs(t, err, io.EOF)
}
