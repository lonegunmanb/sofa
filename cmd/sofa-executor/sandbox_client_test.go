package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	nibexecutorv1 "github.com/lonegunmanb/sofa/nib/pkg/nibexecutor/v1"
	sofaexecutor "github.com/lonegunmanb/sofa/nib/worker/executor"
)

type sandboxRequest288a struct {
	msg      proto.Message
	deadline time.Time
}

type sandboxRuntime288a struct {
	nibexecutorv1.UnimplementedRuntimeServiceServer
	requests    chan sandboxRequest288a
	rpcCanceled chan error
	faults      map[string]codes.Code
}

func (s *sandboxRuntime288a) record(ctx context.Context, msg proto.Message) {
	deadline, _ := ctx.Deadline()
	s.requests <- sandboxRequest288a{msg: msg, deadline: deadline}
}

func (s *sandboxRuntime288a) waitForCancellation(ctx context.Context) error {
	<-ctx.Done()
	err := ctx.Err()
	s.rpcCanceled <- err
	return err
}

func (*sandboxRuntime288a) Describe(context.Context, *nibexecutorv1.DescribeRuntimeRequest) (*nibexecutorv1.DescribeRuntimeResponse, error) {
	return &nibexecutorv1.DescribeRuntimeResponse{TaskId: "task-1", LeaseId: "lease-1", Capabilities: &nibexecutorv1.RuntimeCapabilities{
		Sandboxes: &nibexecutorv1.SandboxCapability{Available: true, Endpoint: "unix:///runtime.sock", ScratchDir: "/scratch",
			SupportedRuntimes: []string{"docker", "nerdctl"}, DockerNestingAllowed: true, NamedHostMounts: []string{"cache", "tools"}},
	}}, nil
}

func (s *sandboxRuntime288a) CreateSandbox(ctx context.Context, req *nibexecutorv1.CreateSandboxRequest) (*nibexecutorv1.CreateSandboxResponse, error) {
	s.record(ctx, req)
	return &nibexecutorv1.CreateSandboxResponse{SandboxId: "sandbox-1", NetworkName: "network-1", DockerHost: "tcp://engine:2376", DockerTlsCertSubpath: "tls/client"}, nil
}

func (s *sandboxRuntime288a) CreateContainer(ctx context.Context, req *nibexecutorv1.CreateContainerRequest) (*nibexecutorv1.CreateContainerResponse, error) {
	s.record(ctx, req)
	if req.GetRoleName() == "caller-cancel" {
		return nil, s.waitForCancellation(ctx)
	}
	return &nibexecutorv1.CreateContainerResponse{ContainerId: "container-1", ContainerName: "work-container"}, nil
}

func (s *sandboxRuntime288a) StartContainer(ctx context.Context, req *nibexecutorv1.StartContainerRequest) (*nibexecutorv1.StartContainerResponse, error) {
	s.record(ctx, req)
	return &nibexecutorv1.StartContainerResponse{ContainerId: "container-1", ForwardedPorts: map[uint32]uint32{19500: 41950}, ContainerIp: "10.0.0.12"}, nil
}

func (s *sandboxRuntime288a) ForwardEndpoint(ctx context.Context, req *nibexecutorv1.ForwardEndpointRequest) (*nibexecutorv1.ForwardEndpointResponse, error) {
	s.record(ctx, req)
	if req.GetScratchUdsSubpath() != "" {
		return &nibexecutorv1.ForwardEndpointResponse{HostEndpoint: "unix:///host/socket", ContainerEndpoint: "unix:///mount/socket"}, nil
	}
	return &nibexecutorv1.ForwardEndpointResponse{HostEndpoint: "127.0.0.1:41950", ContainerEndpoint: "10.0.0.12:19500"}, nil
}

func (s *sandboxRuntime288a) RemoveContainer(ctx context.Context, req *nibexecutorv1.RemoveContainerRequest) (*nibexecutorv1.RemoveContainerResponse, error) {
	s.record(ctx, req)
	if code, ok := s.faults[req.GetContainerId()]; ok {
		return nil, status.Error(code, "runtime refused operation")
	}
	return &nibexecutorv1.RemoveContainerResponse{Removed: req.GetContainerId() == "container-1"}, nil
}

func (s *sandboxRuntime288a) DestroySandbox(ctx context.Context, req *nibexecutorv1.DestroySandboxRequest) (*nibexecutorv1.DestroySandboxResponse, error) {
	s.record(ctx, req)
	return &nibexecutorv1.DestroySandboxResponse{Destroyed: req.GetSandboxId() == "sandbox-1"}, nil
}

func (s *sandboxRuntime288a) ExecStream(req *nibexecutorv1.ExecStreamRequest, stream nibexecutorv1.RuntimeService_ExecStreamServer) error {
	s.record(stream.Context(), req)
	if code, ok := s.faults[req.GetContainerId()]; ok {
		return status.Error(code, "runtime refused operation")
	}
	if err := stream.Send(&nibexecutorv1.ExecStreamChunk{Stream: "stdout", Data: []byte("out")}); err != nil {
		return err
	}
	switch req.GetContainerId() {
	case "callback-stop", "caller-cancel":
		return s.waitForCancellation(stream.Context())
	case "truncated":
		return nil
	}
	if err := stream.Send(&nibexecutorv1.ExecStreamChunk{Stream: "stderr", Data: []byte("err")}); err != nil {
		return err
	}
	return stream.Send(&nibexecutorv1.ExecStreamChunk{Terminal: true, ExitCode: 17, ErrorMessage: "command failed", Data: []byte("terminal is not output")})
}

func dialSandboxRuntime288a(t *testing.T, ctx context.Context, srv *sandboxRuntime288a) *grpcRuntime {
	t.Helper()
	srv.requests = make(chan sandboxRequest288a, 32)
	srv.rpcCanceled = make(chan error, 1)
	path := startExecutorControlRuntimeServer(t, srv)
	rt, err := dialExecutorRuntime(ctx, sofaexecutor.AssignedTask{TaskID: "task-1", LeaseID: "lease-1"}, "unix://"+path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = rt.Close() })
	require.NoError(t, rt.verify(ctx))
	return rt
}

func requireSandboxRequest288a(t *testing.T, ctx context.Context, srv *sandboxRuntime288a, want proto.Message) {
	t.Helper()
	select {
	case got := <-srv.requests:
		require.True(t, proto.Equal(want, got.msg), "wire request = %v, want %v", got.msg, want)
		deadline, ok := ctx.Deadline()
		require.True(t, ok)
		// Check transmitted deadline metadata, allowing for gRPC's relative timeout encoding.
		require.WithinDuration(t, deadline, got.deadline, 2*time.Second, "RPC replaced the caller deadline")
	default:
		t.Fatal("sandbox runtime never received the request")
	}
}

func checkSandboxRPC288a[R any](t *testing.T, ctx context.Context, srv *sandboxRuntime288a, wantReq proto.Message, want R, call func() (R, error)) {
	t.Helper()
	got, err := call()
	// PENDING_IMPL: verify both sides of the protobuf round trip.
	pending288a(t, got, err)
	require.NoError(t, err)
	require.Equal(t, want, got)
	requireSandboxRequest288a(t, ctx, srv, wantReq)
}

func TestSandboxRPCsRoundTrip(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	srv := &sandboxRuntime288a{}
	rt := dialSandboxRuntime288a(t, ctx, srv)
	mgr := &grpcSandboxManager{client: rt.client}
	t.Run("CreateSandbox", func(t *testing.T) {
		require.True(t, rt.capabilities.GetSandboxes().GetAvailable(), "Describe must advertise Sandbox support")
		advertisedMgr := rt.Sandboxes()
		if advertisedMgr == nil {
			// PENDING_IMPL: the available capability must return an operational manager.
			pending288a(t, advertisedMgr)
		}
		require.NotNil(t, advertisedMgr)
		req := sofaexecutor.SandboxCreateRequest{Runtime: "katacontainer", Driver: "nerdctl", Network: "bridge", DockerNesting: true,
			Resources: sofaexecutor.SandboxResources{MilliCPU: 1500, MemoryBytes: 1 << 32, Devices: []string{"vendor.test/device=one"}},
			Labels:    map[string]string{"name": "café"}}
		checkSandboxRPC288a(t, ctx, srv, &nibexecutorv1.CreateSandboxRequest{Runtime: "katacontainer", Driver: "nerdctl", Network: "bridge", DockerNesting: true,
			Resources: &nibexecutorv1.SandboxResources{MilliCpu: 1500, MemoryBytes: 1 << 32, Devices: []string{"vendor.test/device=one"}}, Labels: map[string]string{"name": "café"}},
			sofaexecutor.SandboxHandle{SandboxID: "sandbox-1", NetworkName: "network-1", DockerHost: "tcp://engine:2376", DockerTLSCertSubpath: "tls/client"},
			func() (sofaexecutor.SandboxHandle, error) { return advertisedMgr.CreateSandbox(ctx, req) })
	})
	t.Run("CreateContainer", func(t *testing.T) {
		req := sofaexecutor.ContainerCreateRequest{SandboxID: "sandbox-1", RoleName: "work", Image: "sample:v1", Command: []string{"/bin/app"}, Args: []string{"serve"},
			WorkingDir: "/workspace", Env: map[string]string{"MODE": "test"}, ExposePorts: []uint32{19500, 19501}, UseLLMProxy: true,
			Mounts: []sofaexecutor.ContainerMount{{HostSubpath: "work dir", ContainerPath: "/workspace"}, {NamedMount: "tools", ContainerPath: "/tools", ReadOnly: true}}}
		checkSandboxRPC288a(t, ctx, srv, &nibexecutorv1.CreateContainerRequest{SandboxId: "sandbox-1", RoleName: "work", Image: "sample:v1", Command: []string{"/bin/app"}, Args: []string{"serve"},
			WorkingDir: "/workspace", Env: map[string]string{"MODE": "test"}, ExposePorts: []uint32{19500, 19501}, UseLlmProxy: true,
			Mounts: []*nibexecutorv1.ContainerMount{{HostSubpath: "work dir", ContainerPath: "/workspace"}, {NamedMount: "tools", ContainerPath: "/tools", ReadOnly: true}}},
			sofaexecutor.ContainerHandle{ContainerID: "container-1", ContainerName: "work-container"},
			func() (sofaexecutor.ContainerHandle, error) { return mgr.CreateContainer(ctx, req) })
	})
	t.Run("StartContainer", func(t *testing.T) {
		checkSandboxRPC288a(t, ctx, srv, &nibexecutorv1.StartContainerRequest{ContainerId: "container-1"},
			sofaexecutor.ContainerStartResult{ContainerID: "container-1", ForwardedPorts: map[uint32]uint32{19500: 41950}, ContainerIP: "10.0.0.12"},
			func() (sofaexecutor.ContainerStartResult, error) { return mgr.StartContainer(ctx, "container-1") })
	})
	t.Run("ExecStream", func(t *testing.T) {
		req := sofaexecutor.ExecStreamRequest{ContainerID: "container-1", WorkingDir: "/workspace", Command: []string{"/bin/cat", "-"},
			Env: map[string]string{"MODE": "test"}, Stdin: []byte{0, 255, 42}, TimeoutSeconds: 19}
		var chunks []sofaexecutor.ExecStreamChunk
		got, err := mgr.ExecStream(ctx, req, func(chunk sofaexecutor.ExecStreamChunk) error {
			chunks = append(chunks, chunk)
			return nil
		})
		// PENDING_IMPL: nonterminal chunks reach the callback; terminal status is returned separately.
		pending288a(t, got, err)
		require.NoError(t, err)
		require.Equal(t, sofaexecutor.ExecStreamResult{ExitCode: 17, ErrorMessage: "command failed"}, got)
		require.Equal(t, []sofaexecutor.ExecStreamChunk{{Stream: "stdout", Data: []byte("out")}, {Stream: "stderr", Data: []byte("err")}}, chunks)
		requireSandboxRequest288a(t, ctx, srv, &nibexecutorv1.ExecStreamRequest{ContainerId: "container-1", WorkingDir: "/workspace", Command: []string{"/bin/cat", "-"},
			Env: map[string]string{"MODE": "test"}, Stdin: []byte{0, 255, 42}, TimeoutSeconds: 19})
	})
	t.Run("ForwardEndpoint/port", func(t *testing.T) {
		req := sofaexecutor.ForwardEndpointRequest{SandboxID: "sandbox-1", ContainerID: "container-1", ContainerPort: 19500}
		checkSandboxRPC288a(t, ctx, srv, &nibexecutorv1.ForwardEndpointRequest{SandboxId: "sandbox-1", ContainerId: "container-1", ContainerPort: 19500},
			sofaexecutor.ForwardEndpointResult{HostEndpoint: "127.0.0.1:41950", ContainerEndpoint: "10.0.0.12:19500"},
			func() (sofaexecutor.ForwardEndpointResult, error) { return mgr.ForwardEndpoint(ctx, req) })
	})
	t.Run("ForwardEndpoint/socket", func(t *testing.T) {
		req := sofaexecutor.ForwardEndpointRequest{SandboxID: "sandbox-1", ScratchUDSSubpath: "run/socket"}
		checkSandboxRPC288a(t, ctx, srv, &nibexecutorv1.ForwardEndpointRequest{SandboxId: "sandbox-1", ScratchUdsSubpath: "run/socket"},
			sofaexecutor.ForwardEndpointResult{HostEndpoint: "unix:///host/socket", ContainerEndpoint: "unix:///mount/socket"},
			func() (sofaexecutor.ForwardEndpointResult, error) { return mgr.ForwardEndpoint(ctx, req) })
	})
	for _, tc := range []struct {
		name, id string
		want     bool
	}{{"present", "container-1", true}, {"absent", "container-2", false}} {
		t.Run("RemoveContainer/"+tc.name, func(t *testing.T) {
			checkSandboxRPC288a(t, ctx, srv, &nibexecutorv1.RemoveContainerRequest{ContainerId: tc.id}, tc.want,
				func() (bool, error) { return mgr.RemoveContainer(ctx, tc.id) })
		})
	}
	for _, tc := range []struct {
		name, id string
		want     bool
	}{{"present", "sandbox-1", true}, {"absent", "sandbox-2", false}} {
		t.Run("DestroySandbox/"+tc.name, func(t *testing.T) {
			checkSandboxRPC288a(t, ctx, srv, &nibexecutorv1.DestroySandboxRequest{SandboxId: tc.id}, tc.want,
				func() (bool, error) { return mgr.DestroySandbox(ctx, tc.id) })
		})
	}
}

func TestSandboxExecStreamAdversarial(t *testing.T) {
	// Probe 1: callback failure explicitly cancels the sibling server stream.
	// Probe 2: N/A; chunks are sequential and have no shared namespace or quota.
	// Probe 3: observe the remote stream context and independently count callbacks.
	// Probe 4: EOF after output must surface an error, even with no callback.
	// Probe 5: all three scenarios exercise a protobuf stream on the runtime socket.
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	srv := &sandboxRuntime288a{}
	mgr := &grpcSandboxManager{client: dialSandboxRuntime288a(t, ctx, srv).client}
	t.Run("callback error", func(t *testing.T) {
		stop := errors.New("stop receiving")
		var chunks []sofaexecutor.ExecStreamChunk
		_, err := mgr.ExecStream(ctx, sofaexecutor.ExecStreamRequest{ContainerID: "callback-stop"}, func(chunk sofaexecutor.ExecStreamChunk) error {
			chunks = append(chunks, chunk)
			return stop
		})
		// PENDING_IMPL: preserve the exact callback error and cancel only the stream.
		pending288a(t, err)
		require.Same(t, stop, err, "return the original callback error")
		require.Equal(t, []sofaexecutor.ExecStreamChunk{{Stream: "stdout", Data: []byte("out")}}, chunks)
		requireSandboxRequest288a(t, ctx, srv, &nibexecutorv1.ExecStreamRequest{ContainerId: "callback-stop"})
		select {
		case remoteErr := <-srv.rpcCanceled:
			require.ErrorIs(t, remoteErr, context.Canceled)
			require.NoError(t, ctx.Err())
		case <-ctx.Done():
			t.Fatal("runtime did not observe stream cancellation while the caller was live")
		}
	})
	t.Run("nil callback", func(t *testing.T) {
		got, err := mgr.ExecStream(ctx, sofaexecutor.ExecStreamRequest{ContainerID: "container-1"}, nil)
		// PENDING_IMPL: consume through terminal even when no callback is installed.
		pending288a(t, got, err)
		require.NoError(t, err)
		require.Equal(t, sofaexecutor.ExecStreamResult{ExitCode: 17, ErrorMessage: "command failed"}, got)
		requireSandboxRequest288a(t, ctx, srv, &nibexecutorv1.ExecStreamRequest{ContainerId: "container-1"})
	})
	t.Run("premature EOF", func(t *testing.T) {
		got, err := mgr.ExecStream(ctx, sofaexecutor.ExecStreamRequest{ContainerID: "truncated"}, nil)
		// PENDING_IMPL: a successful gRPC close without a terminal frame is not command success.
		pending288a(t, got, err)
		require.ErrorContains(t, err, "exec stream closed without terminal chunk", "result = %+v", got)
		requireSandboxRequest288a(t, ctx, srv, &nibexecutorv1.ExecStreamRequest{ContainerId: "truncated"})
	})
}

func awaitSandboxSignal288a[T any](t *testing.T, ctx context.Context, signal <-chan T, earlyResult <-chan error, waitingFor string) T {
	t.Helper()
	var got T
	select {
	case got = <-signal:
	case err := <-earlyResult:
		if status.Code(err) == codes.Unimplemented {
			// PENDING_IMPL: the compile-only stub returns before reaching the host.
			pending288a(t, err)
		}
		t.Fatalf(`Sandbox RPC returned before %s: %v`, waitingFor, err)
	case <-ctx.Done():
		t.Fatalf(`timed out waiting for %s: %v`, waitingFor, ctx.Err())
	}
	return got
}

func TestSandboxRPCCallerCancellation(t *testing.T) {
	cases := []struct {
		name        string
		wantRequest proto.Message
		streaming   bool
		call        func(context.Context, *grpcSandboxManager, chan<- sofaexecutor.ExecStreamChunk) error
	}{
		{
			name:        "CreateContainer",
			wantRequest: &nibexecutorv1.CreateContainerRequest{SandboxId: "sandbox-1", RoleName: "caller-cancel", Image: "sample:v1"},
			call: func(ctx context.Context, mgr *grpcSandboxManager, _ chan<- sofaexecutor.ExecStreamChunk) error {
				_, err := mgr.CreateContainer(ctx, sofaexecutor.ContainerCreateRequest{SandboxID: "sandbox-1", RoleName: "caller-cancel", Image: "sample:v1"})
				return err
			},
		},
		{
			name:        "ExecStream",
			wantRequest: &nibexecutorv1.ExecStreamRequest{ContainerId: "caller-cancel", Command: []string{"/bin/cat"}},
			streaming:   true,
			call: func(ctx context.Context, mgr *grpcSandboxManager, chunks chan<- sofaexecutor.ExecStreamChunk) error {
				_, err := mgr.ExecStream(ctx, sofaexecutor.ExecStreamRequest{ContainerID: "caller-cancel", Command: []string{"/bin/cat"}}, func(chunk sofaexecutor.ExecStreamChunk) error {
					select {
					case chunks <- chunk:
					case <-ctx.Done():
					}
					return nil
				})
				return err
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			waitCtx, stopWaiting := context.WithTimeout(t.Context(), 10*time.Second)
			defer stopWaiting()
			srv := &sandboxRuntime288a{}
			mgr := &grpcSandboxManager{client: dialSandboxRuntime288a(t, waitCtx, srv).client}
			// The caller stays live past the assertion window unless explicitly canceled.
			caller, cancelCaller := context.WithTimeout(t.Context(), time.Minute)
			defer cancelCaller()
			result := make(chan error, 1)
			chunks := make(chan sofaexecutor.ExecStreamChunk, 1)
			go func() { result <- tc.call(caller, mgr, chunks) }()

			request := awaitSandboxSignal288a(t, waitCtx, srv.requests, result, "the host handler to enter")
			require.True(t, proto.Equal(tc.wantRequest, request.msg), "wire request = %v, want %v", request.msg, tc.wantRequest)
			if tc.streaming {
				chunk := awaitSandboxSignal288a(t, waitCtx, chunks, result, "the stdout callback")
				require.Equal(t, sofaexecutor.ExecStreamChunk{Stream: "stdout", Data: []byte("out")}, chunk)
			}
			cancelCaller()
			remoteErr := awaitSandboxSignal288a(t, waitCtx, srv.rpcCanceled, nil, "host cancellation")
			clientErr := awaitSandboxSignal288a(t, waitCtx, result, nil, "the client RPC to return")
			// PENDING_IMPL: cancellation reaches the host and is mapped back to context.Canceled.
			pending288a(t, remoteErr, clientErr)
			require.ErrorIs(t, remoteErr, context.Canceled)
			require.ErrorIs(t, clientErr, context.Canceled)
		})
	}
}

func TestSandboxRPCErrorMapping(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cases := []struct {
		code codes.Code
		want error
	}{
		{codes.PermissionDenied, sofaexecutor.ErrSandboxPermissionDenied},
		{codes.InvalidArgument, sofaexecutor.ErrSandboxInvalidArgument},
		{codes.NotFound, sofaexecutor.ErrSandboxNotFound},
		{codes.Canceled, context.Canceled},
		{codes.DeadlineExceeded, context.DeadlineExceeded},
	}
	srv := &sandboxRuntime288a{faults: make(map[string]codes.Code, len(cases))}
	for _, tc := range cases {
		srv.faults[tc.code.String()] = tc.code
	}
	mgr := &grpcSandboxManager{client: dialSandboxRuntime288a(t, ctx, srv).client}
	for _, tc := range cases {
		t.Run(tc.code.String(), func(t *testing.T) {
			id := tc.code.String()
			_, unaryErr := mgr.RemoveContainer(ctx, id)
			_, streamErr := mgr.ExecStream(ctx, sofaexecutor.ExecStreamRequest{ContainerID: id}, nil)
			// PENDING_IMPL: preserve errors.Is and status text across both unary and streaming RPCs.
			pending288a(t, unaryErr, streamErr)
			require.ErrorIs(t, unaryErr, tc.want)
			require.ErrorContains(t, unaryErr, "runtime refused operation")
			require.ErrorIs(t, streamErr, tc.want)
			require.ErrorContains(t, streamErr, "runtime refused operation")
			require.NoError(t, ctx.Err(), "gRPC status came from the server, not the caller")
			requireSandboxRequest288a(t, ctx, srv, &nibexecutorv1.RemoveContainerRequest{ContainerId: id})
			requireSandboxRequest288a(t, ctx, srv, &nibexecutorv1.ExecStreamRequest{ContainerId: id})
		})
	}
}

func TestGRPCRuntimeSandboxCapabilities(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	rt := dialSandboxRuntime288a(t, ctx, &sandboxRuntime288a{})
	t.Run("available and copied", func(t *testing.T) {
		advertised := rt.capabilities.GetSandboxes()
		require.True(t, advertised.GetAvailable(), "Describe must have advertised Sandboxes")
		mgr := rt.Sandboxes()
		// PENDING_IMPL: Sandboxes assembles a live adapter and capabilities do not alias it.
		pending288a(t, mgr)
		require.IsType(t, &grpcSandboxManager{}, mgr)
		require.NotNil(t, mgr)
		want := sofaexecutor.SandboxCapabilities{Endpoint: "unix:///runtime.sock", ScratchDir: "/scratch",
			SupportedRuntimes: []string{"docker", "nerdctl"}, DockerNestingAllowed: true, NamedHostMounts: []string{"cache", "tools"}}
		got := mgr.Capabilities()
		require.Equal(t, want, got)
		got.SupportedRuntimes[0] = "changed"
		got.NamedHostMounts[0] = "changed"
		require.Equal(t, want, mgr.Capabilities())
		require.Equal(t, want.SupportedRuntimes, advertised.GetSupportedRuntimes())
		require.Equal(t, want.NamedHostMounts, advertised.GetNamedHostMounts())
	})
	for _, tc := range []struct {
		name    string
		runtime *grpcRuntime
	}{
		{"nil receiver", nil},
		{"nil client", &grpcRuntime{capabilities: rt.capabilities}},
		{"nil capabilities", &grpcRuntime{client: rt.client}},
		{"nil sandbox capability", &grpcRuntime{client: rt.client, capabilities: &nibexecutorv1.RuntimeCapabilities{}}},
		{"unavailable sandbox", &grpcRuntime{client: rt.client, capabilities: &nibexecutorv1.RuntimeCapabilities{Sandboxes: &nibexecutorv1.SandboxCapability{Endpoint: "unix:///runtime.sock"}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.runtime.Sandboxes()
			// PENDING_IMPL: only the combination of a live client and available Sandboxes enables the SPI.
			pending288a(t, got)
			require.True(t, got == nil, "expected nil interface; got %T", got)
		})
	}
}
