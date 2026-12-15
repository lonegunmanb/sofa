package main

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/lonegunmanb/sofa/nib/model"
	nibexecutorv1 "github.com/lonegunmanb/sofa/pkg/nibexecutor/v1"
)

type fakeExecuteServer struct {
	ctx context.Context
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

func TestListenEndpointValidation(t *testing.T) {
	ctx := context.Background()
	_, err := listenEndpoint(ctx, "relative.sock")
	require.Error(t, err)
	_, err = listenEndpoint(ctx, "tcp://0.0.0.0:12345")
	require.Error(t, err)
	_, err = listenEndpoint(ctx, "unix://relative/path.sock")
	require.Error(t, err)
}
