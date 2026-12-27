package process

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"

	nibexecutorv1 "github.com/lonegunmanb/sofa/nib/pkg/nibexecutor/v1"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

type sandboxCall struct {
	method string
	input  any
}

type sandboxRPCSpy struct {
	fakeSandboxCapability
	calls chan sandboxCall
	err   error
}

var _ executor.SandboxManager = (*sandboxRPCSpy)(nil)

func (s *sandboxRPCSpy) record(ctx context.Context, method string, input any) error {
	select {
	case s.calls <- sandboxCall{method, input}:
	case <-ctx.Done():
		return ctx.Err()
	}
	return s.err
}

func (s *sandboxRPCSpy) CreateSandbox(ctx context.Context, req executor.SandboxCreateRequest) (executor.SandboxHandle, error) {
	return executor.SandboxHandle{SandboxID: "sb-7", NetworkName: "net-7", DockerHost: "tcp://dock:2376", DockerTLSCertSubpath: "certs/client"}, s.record(ctx, "CreateSandbox", req)
}

func (s *sandboxRPCSpy) CreateContainer(ctx context.Context, req executor.ContainerCreateRequest) (executor.ContainerHandle, error) {
	return executor.ContainerHandle{ContainerID: "ctr-4", ContainerName: "builder-4"}, s.record(ctx, "CreateContainer", req)
}

func (s *sandboxRPCSpy) StartContainer(ctx context.Context, id string) (executor.ContainerStartResult, error) {
	return executor.ContainerStartResult{ContainerID: id, ForwardedPorts: map[uint32]uint32{8080: 48080, 9090: 49090}, ContainerIP: "192.0.2.12"}, s.record(ctx, "StartContainer", id)
}

func (s *sandboxRPCSpy) ForwardEndpoint(ctx context.Context, req executor.ForwardEndpointRequest) (executor.ForwardEndpointResult, error) {
	result := executor.ForwardEndpointResult{HostEndpoint: "tcp://127.0.0.1:48080", ContainerEndpoint: "tcp://192.0.2.12:8080"}
	if req.ScratchUDSSubpath != "" {
		result = executor.ForwardEndpointResult{HostEndpoint: "unix:///scratch/svc.sock", ContainerEndpoint: "unix:///app/svc.sock"}
	}
	return result, s.record(ctx, "ForwardEndpoint", req)
}

func (s *sandboxRPCSpy) RemoveContainer(ctx context.Context, id string) (bool, error) {
	return id == "ctr-4", s.record(ctx, "RemoveContainer", id)
}

func (s *sandboxRPCSpy) DestroySandbox(ctx context.Context, id string) (bool, error) {
	return id == "sb-7", s.record(ctx, "DestroySandbox", id)
}

const sandboxChunksPerStream = 32

func (s *sandboxRPCSpy) ExecStream(ctx context.Context, req executor.ExecStreamRequest, onChunk func(executor.ExecStreamChunk) error) (executor.ExecStreamResult, error) {
	if err := s.record(ctx, "ExecStream", req); err != nil {
		return executor.ExecStreamResult{}, err
	}
	ready, done := make(chan struct{}, 2), make(chan error, 2)
	start := make(chan struct{})
	for idx, name := range []string{"stdout", "stderr"} {
		go func() {
			ready <- struct{}{}
			<-start
			for i := range sandboxChunksPerStream {
				if err := onChunk(executor.ExecStreamChunk{Stream: name, Data: []byte{byte(idx), byte(i), 0xff}}); err != nil {
					done <- err
					return
				}
			}
			done <- nil
		}()
	}
	<-ready
	<-ready
	close(start)
	first, second := <-done, <-done
	if first != nil {
		return executor.ExecStreamResult{}, first
	}
	if second != nil {
		return executor.ExecStreamResult{}, second
	}
	return executor.ExecStreamResult{ExitCode: 23, ErrorMessage: "exit: " + string([]byte{0xff}) + " 雪"}, nil
}

func startSandboxRPCFixture(t *testing.T, rt executor.Runtime) (context.Context, *grpc.ClientConn, *nibexecutorv1.SandboxCapability) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	srv, err := startRuntimeServer(ctx, runtimeTestTask(), rt, t.TempDir())
	require.NoError(t, err)
	t.Cleanup(srv.stop)
	conn, err := dialProtoEndpoint(srv.endpoint)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	got, err := nibexecutorv1.NewRuntimeServiceClient(conn).Describe(ctx, &nibexecutorv1.DescribeRuntimeRequest{})
	require.NoError(t, err)
	require.Equal(t, runtimeTestTask().TaskID, got.GetTaskId())
	require.NotNil(t, got.GetCapabilities().GetSandboxes())
	return ctx, conn, got.GetCapabilities().GetSandboxes()
}

func sandboxRuntimeMethod(t *testing.T, name string) protoreflect.MethodDescriptor {
	t.Helper()
	service := nibexecutorv1.File_nib_executor_v1_executor_proto.Services().ByName("RuntimeService")
	require.NotNil(t, service)
	// PENDING_IMPL: once the sandbox descriptors are generated, exercise the actual wire methods.
	if service.Methods().ByName("CreateSandbox") == nil && service.Methods().ByName("ExecStream") == nil {
		t.Skip("pending implementation in next worker")
	}
	method := service.Methods().ByName(protoreflect.Name(name))
	require.NotNil(t, method, "missing RuntimeService.%s", name)
	return method
}

func sandboxProto(t *testing.T, desc protoreflect.MessageDescriptor, json string) *dynamicpb.Message {
	t.Helper()
	msg := dynamicpb.NewMessage(desc)
	require.NoError(t, protojson.Unmarshal([]byte(json), msg))
	return msg
}

const sandboxProtoPackage = "nib.executor.v1"
const sandboxProxyField = "use_llm_proxy=10:bool"

// Frozen 286a schema. Tokens are field_name=tag:kind; [] denotes repeated.
// Message kinds name their target; map kinds name both entry field kinds.
var sandboxWireSchema = map[protoreflect.Name]string{
	"SandboxCapability":       "available=1:bool endpoint=2:string scratch_dir=3:string supported_runtimes=4:[]string docker_nesting_allowed=5:bool named_host_mounts=6:[]string",
	"SandboxResources":        "milli_cpu=1:int64 memory_bytes=2:uint64 devices=3:[]string",
	"CreateSandboxRequest":    "runtime=1:string driver=2:string network=3:string docker_nesting=4:bool resources=5:nib.executor.v1.SandboxResources labels=6:map<string,string>",
	"CreateSandboxResponse":   "sandbox_id=1:string network_name=2:string docker_host=3:string docker_tls_cert_subpath=4:string",
	"ContainerMount":          "host_subpath=1:string named_mount=2:string container_path=3:string read_only=4:bool",
	"CreateContainerRequest":  "sandbox_id=1:string role_name=2:string image=3:string command=4:[]string args=5:[]string working_dir=6:string env=7:map<string,string> mounts=8:[]nib.executor.v1.ContainerMount expose_ports=9:[]uint32 " + sandboxProxyField,
	"CreateContainerResponse": "container_id=1:string container_name=2:string",
	"StartContainerRequest":   "container_id=1:string",
	"StartContainerResponse":  "container_id=1:string forwarded_ports=2:map<uint32,uint32> container_ip=3:string",
	"ExecStreamRequest":       "container_id=1:string working_dir=2:string command=3:[]string env=4:map<string,string> stdin=5:bytes timeout_seconds=6:int32",
	"ExecStreamChunk":         "stream=1:string data=2:bytes terminal=3:bool exit_code=4:int32 error_message=5:string",
	"ForwardEndpointRequest":  "sandbox_id=1:string container_id=2:string container_port=3:uint32 scratch_uds_subpath=4:string",
	"ForwardEndpointResponse": "host_endpoint=1:string container_endpoint=2:string",
	"RemoveContainerRequest":  "container_id=1:string",
	"RemoveContainerResponse": "removed=1:bool",
	"DestroySandboxRequest":   "sandbox_id=1:string",
	"DestroySandboxResponse":  "destroyed=1:bool",
}

var sandboxRPCNames = []protoreflect.Name{
	"CreateSandbox", "CreateContainer", "StartContainer", "ExecStream",
	"ForwardEndpoint", "RemoveContainer", "DestroySandbox",
}

func testSandboxWireSchema(t *testing.T) {
	file := nibexecutorv1.File_nib_executor_v1_executor_proto
	service := file.Services().ByName("RuntimeService")
	require.NotNil(t, service)
	require.Equal(t, protoreflect.FullName(sandboxProtoPackage+".RuntimeService"), service.FullName())
	caps := file.Messages().ByName("SandboxCapability")
	require.NoError(t, checkSandboxWireFields(caps, "available=1:bool endpoint=2:string", false))
	// PENDING_IMPL: skip only the legacy descriptor baseline. Partial schemas fail below.
	if sandboxSchemaPending(file, service, caps) {
		t.Skip("pending implementation in next worker")
	}
	for name, expected := range sandboxWireSchema {
		require.NoError(t, checkSandboxWireFields(file.Messages().ByName(name), expected, true), string(name))
	}
	for _, name := range sandboxRPCNames {
		method := service.Methods().ByName(name)
		require.NotNil(t, method, "missing RuntimeService.%s", name)
		exec := name == "ExecStream"
		output := name + "Response"
		if exec {
			output = "ExecStreamChunk"
		}
		require.Equal(t, service.ParentFile().Package().Append(name+"Request"), method.Input().FullName())
		require.Equal(t, service.ParentFile().Package().Append(output), method.Output().FullName())
		require.False(t, method.IsStreamingClient(), string(name))
		require.Equal(t, exec, method.IsStreamingServer(), string(name))
	}
}

func sandboxSchemaPending(file protoreflect.FileDescriptor, service protoreflect.ServiceDescriptor, caps protoreflect.MessageDescriptor) bool {
	if caps.Fields().Len() != 2 {
		return false
	}
	for name := range sandboxWireSchema {
		if name != caps.Name() && file.Messages().ByName(name) != nil {
			return false
		}
	}
	for _, name := range sandboxRPCNames {
		if service.Methods().ByName(name) != nil {
			return false
		}
	}
	return true
}

func checkSandboxWireFields(msg protoreflect.MessageDescriptor, expected string, exact bool) error {
	if msg == nil {
		return fmt.Errorf("missing message descriptor")
	}
	fields := msg.Fields()
	wantFields := strings.Fields(expected)
	if exact && fields.Len() != len(wantFields) {
		return fmt.Errorf("%s: got %d fields, want %d", msg.FullName(), fields.Len(), len(wantFields))
	}
	for _, want := range wantFields {
		name, _, _ := strings.Cut(want, "=")
		field := fields.ByName(protoreflect.Name(name))
		if field == nil {
			return fmt.Errorf("%s: missing field %s", msg.FullName(), name)
		}
		if got := sandboxWireField(field); got != want {
			return fmt.Errorf("%s: got %s, want %s", msg.FullName(), got, want)
		}
	}
	return nil
}

func sandboxWireField(field protoreflect.FieldDescriptor) string {
	kind := field.Kind().String()
	switch {
	case field.IsMap():
		kind = fmt.Sprintf("map<%s,%s>", field.MapKey().Kind(), field.MapValue().Kind())
	case field.Kind() == protoreflect.MessageKind:
		kind = string(field.Message().FullName())
	}
	switch {
	case field.IsList():
		kind = "[]" + kind
	case field.Cardinality() == protoreflect.Required:
		kind = "required " + kind
	case field.ContainingOneof() != nil || field.HasOptionalKeyword():
		kind = "oneof/explicit optional " + kind
	}
	return fmt.Sprintf("%s=%d:%s", field.Name(), field.Number(), kind)
}

func TestSandboxWireSchemaRejectsProxyTagDrift(t *testing.T) {
	fixture := &descriptorpb.FileDescriptorProto{
		Name: proto.String("sandbox_schema_test.proto"), Package: proto.String(sandboxProtoPackage), Syntax: proto.String("proto3"),
		MessageType: []*descriptorpb.DescriptorProto{{
			Name: proto.String("CreateContainerRequest"),
			Field: []*descriptorpb.FieldDescriptorProto{{
				Name: proto.String("use_llm_proxy"), Number: proto.Int32(10),
				Label: descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(), Type: descriptorpb.FieldDescriptorProto_TYPE_BOOL.Enum(),
			}},
		}},
	}
	file, err := protodesc.NewFile(fixture, nil)
	require.NoError(t, err)
	require.NoError(t, checkSandboxWireFields(file.Messages().ByName("CreateContainerRequest"), sandboxProxyField, true))

	fixture.MessageType[0].Field[0].Number = proto.Int32(11)
	file, err = protodesc.NewFile(fixture, nil)
	require.NoError(t, err)
	require.EqualError(t, checkSandboxWireFields(file.Messages().ByName("CreateContainerRequest"), sandboxProxyField, true),
		"nib.executor.v1.CreateContainerRequest: got use_llm_proxy=11:bool, want use_llm_proxy=10:bool")
}

func requireSandboxWireEqual(t *testing.T, msg proto.Message, expectedJSON string) {
	t.Helper()
	want := sandboxProto(t, msg.ProtoReflect().Descriptor(), expectedJSON)
	require.True(t, proto.Equal(want, msg), "wire response: got %s, want %s", msg, want)
}

func requireSandboxCall(t *testing.T, spy *sandboxRPCSpy, method string, input any) {
	t.Helper()
	select {
	case call := <-spy.calls:
		require.Equal(t, sandboxCall{method, input}, call)
	default:
		t.Fatalf("RuntimeService.%s did not reach the SandboxManager", method)
	}
	require.Empty(t, spy.calls, "unexpected extra SandboxManager calls")
}

type sandboxUnaryCase struct {
	method        string
	input, output string
	wantCall      any
}

func sandboxUnaryCases() []sandboxUnaryCase {
	return []sandboxUnaryCase{
		{"CreateSandbox",
			`{"runtime":"katacontainer","driver":"nerdctl","network":"bridge","docker_nesting":true,"resources":{"milli_cpu":"1500","memory_bytes":"5368709120","devices":["gpu-1","gpu-2"]},"labels":{"owner":"équipe","tier":"batch"}}`,
			`{"sandbox_id":"sb-7","network_name":"net-7","docker_host":"tcp://dock:2376","docker_tls_cert_subpath":"certs/client"}`,
			executor.SandboxCreateRequest{Runtime: "katacontainer", Driver: "nerdctl", Network: "bridge", DockerNesting: true,
				Resources: executor.SandboxResources{MilliCPU: 1500, MemoryBytes: 5368709120, Devices: []string{"gpu-1", "gpu-2"}}, Labels: map[string]string{"owner": "équipe", "tier": "batch"}}},
		{"CreateContainer",
			`{"sandbox_id":"sb-7","role_name":"builder","image":"example.invalid/image:v1","command":["/bin/tool","run"],"args":["--mode","quick"],"working_dir":"/app","env":{"MODE":"ci","LANG":"C.UTF-8"},"mounts":[{"host_subpath":"input","container_path":"/app/input"},{"named_mount":"cache","container_path":"/app/cache","read_only":true}],"expose_ports":[8080,9090],"use_llm_proxy":true}`,
			`{"container_id":"ctr-4","container_name":"builder-4"}`,
			executor.ContainerCreateRequest{SandboxID: "sb-7", RoleName: "builder", Image: "example.invalid/image:v1", Command: []string{"/bin/tool", "run"}, Args: []string{"--mode", "quick"}, WorkingDir: "/app", Env: map[string]string{"MODE": "ci", "LANG": "C.UTF-8"},
				Mounts: []executor.ContainerMount{{HostSubpath: "input", ContainerPath: "/app/input"}, {NamedMount: "cache", ContainerPath: "/app/cache", ReadOnly: true}}, ExposePorts: []uint32{8080, 9090}, UseLLMProxy: true}},
		{"StartContainer", `{"container_id":"ctr-4"}`, `{"container_id":"ctr-4","forwarded_ports":{"8080":48080,"9090":49090},"container_ip":"192.0.2.12"}`, "ctr-4"},
		{"ForwardEndpoint", `{"sandbox_id":"sb-7","container_id":"ctr-4","container_port":8080}`,
			`{"host_endpoint":"tcp://127.0.0.1:48080","container_endpoint":"tcp://192.0.2.12:8080"}`,
			executor.ForwardEndpointRequest{SandboxID: "sb-7", ContainerID: "ctr-4", ContainerPort: 8080}},
		{"ForwardEndpoint", `{"sandbox_id":"sb-7","scratch_uds_subpath":"run/svc.sock"}`,
			`{"host_endpoint":"unix:///scratch/svc.sock","container_endpoint":"unix:///app/svc.sock"}`,
			executor.ForwardEndpointRequest{SandboxID: "sb-7", ScratchUDSSubpath: "run/svc.sock"}},
		{"RemoveContainer", `{"container_id":"ctr-4"}`, `{"removed":true}`, "ctr-4"},
		{"RemoveContainer", `{"container_id":"ctr-absent"}`, `{"removed":false}`, "ctr-absent"},
		{"DestroySandbox", `{"sandbox_id":"sb-7"}`, `{"destroyed":true}`, "sb-7"},
		{"DestroySandbox", `{"sandbox_id":"sb-absent"}`, `{"destroyed":false}`, "sb-absent"},
	}
}

func TestSandboxRuntimeAdversarial(t *testing.T) {
	// Probe 1: ReverseRPCs exercises the lifecycle and sibling forwarding methods on one runtime.
	// Probe 2: N/A (the RPC adapter owns no resource registry, keyspace, or quota).
	// Probe 3: WireSchema pins descriptor fields; SerializedExec observes overlapping sends at the sink.
	// Probe 4: StatusCodes injects wrapped manager failures on an active caller context.
	// Probe 5: ReverseRPCs and ConcurrentExec drive the real reverse gRPC server over its production local transport.
	t.Run("WireSchema", testSandboxWireSchema)
	t.Run("ReverseRPCs", testSandboxReverseRPCs)
	t.Run("ConcurrentExec", testSandboxConcurrentExec)
	t.Run("SerializedExec", testSandboxSerializedExec)
	t.Run("Capabilities", testSandboxCapabilities)
	t.Run("StatusCodes", testSandboxStatusCodes)
}

func testSandboxReverseRPCs(t *testing.T) {
	spy := &sandboxRPCSpy{calls: make(chan sandboxCall, 8)}
	ctx, conn, caps := startSandboxRPCFixture(t, &fakeRuntime{sandboxes: spy})
	require.True(t, caps.GetAvailable())
	for _, tc := range sandboxUnaryCases() {
		method := sandboxRuntimeMethod(t, tc.method)
		require.False(t, method.IsStreamingClient() || method.IsStreamingServer())
		got := dynamicpb.NewMessage(method.Output())
		err := conn.Invoke(ctx, sandboxRPCPath(tc.method), sandboxProto(t, method.Input(), tc.input), got)
		require.NoError(t, err, tc.method)
		requireSandboxCall(t, spy, tc.method, tc.wantCall)
		requireSandboxWireEqual(t, got, tc.output)
	}
}

func sandboxRPCPath(method string) string { return "/nib.executor.v1.RuntimeService/" + method }

const sandboxExecJSON = `{"container_id":"ctr-4","working_dir":"/app/build","command":["tool","check"],"env":{"MODE":"exec"},"stdin":"AP9B","timeout_seconds":17}`

func sandboxExecInput() executor.ExecStreamRequest {
	return executor.ExecStreamRequest{ContainerID: "ctr-4", WorkingDir: "/app/build", Command: []string{"tool", "check"}, Env: map[string]string{"MODE": "exec"}, Stdin: []byte{0, 0xff, 'A'}, TimeoutSeconds: 17}
}

func startSandboxExecRPC(t *testing.T, ctx context.Context, conn *grpc.ClientConn, method protoreflect.MethodDescriptor) grpc.ClientStream {
	t.Helper()
	require.True(t, method.IsStreamingServer())
	require.False(t, method.IsStreamingClient())
	stream, err := conn.NewStream(ctx, &grpc.StreamDesc{StreamName: "ExecStream", ServerStreams: true}, sandboxRPCPath("ExecStream"))
	require.NoError(t, err)
	require.NoError(t, stream.SendMsg(sandboxProto(t, method.Input(), sandboxExecJSON)))
	require.NoError(t, stream.CloseSend())
	return stream
}

func testSandboxConcurrentExec(t *testing.T) {
	spy := &sandboxRPCSpy{calls: make(chan sandboxCall, 8)}
	ctx, conn, caps := startSandboxRPCFixture(t, &fakeRuntime{sandboxes: spy})
	require.True(t, caps.GetAvailable())
	method := sandboxRuntimeMethod(t, "ExecStream")
	stream := startSandboxExecRPC(t, ctx, conn, method)
	fields := method.Output().Fields()
	byStream := map[string][]byte{}
	for range 2 * sandboxChunksPerStream {
		got := dynamicpb.NewMessage(method.Output())
		require.NoError(t, stream.RecvMsg(got))
		require.False(t, got.Get(fields.ByName("terminal")).Bool(), "terminal arrived before all data")
		require.Zero(t, got.Get(fields.ByName("exit_code")).Int())
		require.Empty(t, got.Get(fields.ByName("error_message")).String())
		name := got.Get(fields.ByName("stream")).String()
		data := got.Get(fields.ByName("data")).Bytes()
		byStream[name] = append(byStream[name], data...)
	}
	require.Len(t, byStream, 2)
	for idx, name := range []string{"stdout", "stderr"} {
		want := make([]byte, 0, 3*sandboxChunksPerStream)
		for i := range sandboxChunksPerStream {
			want = append(want, byte(idx), byte(i), 0xff)
		}
		require.Equal(t, want, byStream[name], name)
	}
	terminal := dynamicpb.NewMessage(method.Output())
	require.NoError(t, stream.RecvMsg(terminal))
	requireSandboxWireEqual(t, terminal, `{"terminal":true,"exit_code":23,"error_message":"exit: � 雪"}`)
	require.ErrorIs(t, stream.RecvMsg(dynamicpb.NewMessage(method.Output())), io.EOF)
	requireSandboxCall(t, spy, "ExecStream", sandboxExecInput())
}

type sandboxExecContention struct {
	sandboxRPCSpy
	stdoutSending chan struct{}
	stderrOffered chan struct{}
}

func (s *sandboxExecContention) ExecStream(ctx context.Context, req executor.ExecStreamRequest, onChunk func(executor.ExecStreamChunk) error) (executor.ExecStreamResult, error) {
	if err := s.record(ctx, "ExecStream", req); err != nil {
		return executor.ExecStreamResult{}, err
	}
	stdoutDone := make(chan error, 1)
	go func() {
		stdoutDone <- onChunk(executor.ExecStreamChunk{Stream: "stdout", Data: []byte("one")})
	}()
	select {
	case <-s.stdoutSending:
	case err := <-stdoutDone:
		return executor.ExecStreamResult{}, errors.Join(errors.New("stdout callback returned before entering SendMsg"), err)
	case <-ctx.Done():
		return executor.ExecStreamResult{}, ctx.Err()
	}
	close(s.stderrOffered)
	stderrErr := onChunk(executor.ExecStreamChunk{Stream: "stderr", Data: []byte("two")})
	return executor.ExecStreamResult{ExitCode: 23}, errors.Join(<-stdoutDone, stderrErr)
}

type sandboxSendProbe struct {
	grpc.ServerStream
	stdoutSending chan struct{}
	stderrOffered <-chan struct{}
	overlap       chan struct{}
	first         atomic.Bool
	inFlight      atomic.Int32
	peak          atomic.Int32
}

func (s *sandboxSendProbe) SendMsg(msg any) error {
	active := s.inFlight.Add(1)
	defer s.inFlight.Add(-1)
	for peak := s.peak.Load(); active > peak && !s.peak.CompareAndSwap(peak, active); peak = s.peak.Load() {
	}
	if active > 1 {
		select {
		case s.overlap <- struct{}{}:
		default:
		}
		// Record the violation before it can race inside grpc-go.
		return status.Error(codes.Internal, "overlapping ExecStream SendMsg calls")
	}
	if s.first.CompareAndSwap(false, true) {
		if err := s.holdFirstSend(); err != nil {
			return err
		}
	}
	return s.ServerStream.SendMsg(msg)
}

func (s *sandboxSendProbe) holdFirstSend() error {
	ctx := s.Context()
	close(s.stdoutSending)
	select {
	case <-s.stderrOffered:
	case <-ctx.Done():
		return ctx.Err()
	}
	// A serialized stderr callback cannot enter SendMsg until stdout is released.
	// Bound the hold after stderr offers its chunk; the oracle is the entry count.
	release := time.NewTimer(500 * time.Millisecond)
	defer release.Stop()
	select {
	case <-s.overlap:
	case <-release.C:
	case <-ctx.Done():
		return ctx.Err()
	}
	return nil
}

func startSandboxSendFixture(t *testing.T, manager *sandboxExecContention, probe *sandboxSendProbe) *grpc.ClientConn {
	t.Helper()
	listener := bufconn.Listen(64 * 1024)
	server := grpc.NewServer(grpc.StreamInterceptor(func(srv any, stream grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		if info.FullMethod != sandboxRPCPath("ExecStream") {
			return handler(srv, stream)
		}
		probe.ServerStream = stream
		return handler(srv, probe)
	}))
	nibexecutorv1.RegisterRuntimeServiceServer(server, &runtimeHandler{
		task: runtimeTestTask(), rt: &fakeRuntime{sandboxes: manager}, stopCh: make(chan struct{}),
	})
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() {
		server.Stop()
		_ = listener.Close()
	})
	conn, err := grpc.NewClient("passthrough:///sandbox-send-probe", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func newSandboxSendProbe() (*sandboxExecContention, *sandboxSendProbe) {
	manager := &sandboxExecContention{
		sandboxRPCSpy: sandboxRPCSpy{calls: make(chan sandboxCall, 1)},
		stdoutSending: make(chan struct{}), stderrOffered: make(chan struct{}),
	}
	probe := &sandboxSendProbe{stdoutSending: manager.stdoutSending, stderrOffered: manager.stderrOffered, overlap: make(chan struct{}, 1)}
	return manager, probe
}

type sandboxDiscardStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s sandboxDiscardStream) Context() context.Context { return s.ctx }
func (sandboxDiscardStream) SendMsg(any) error          { return nil }

func TestSandboxSendProbeDetectsOverlap(t *testing.T) {
	// Exercise the probe before generation with a callback that omits serialization.
	manager, probe := newSandboxSendProbe()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	probe.ServerStream = sandboxDiscardStream{ctx: ctx}
	_, err := manager.ExecStream(ctx, sandboxExecInput(), func(chunk executor.ExecStreamChunk) error {
		return probe.SendMsg(chunk)
	})
	require.ErrorContains(t, err, "overlapping ExecStream SendMsg calls")
	require.Equal(t, int32(2), probe.peak.Load())
}

func testSandboxSerializedExec(t *testing.T) {
	manager, probe := newSandboxSendProbe()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	conn := startSandboxSendFixture(t, manager, probe)
	desc, err := nibexecutorv1.NewRuntimeServiceClient(conn).Describe(ctx, &nibexecutorv1.DescribeRuntimeRequest{})
	require.NoError(t, err)
	require.True(t, desc.GetCapabilities().GetSandboxes().GetAvailable())
	method := sandboxRuntimeMethod(t, "ExecStream")
	stream := startSandboxExecRPC(t, ctx, conn, method)
	var frames []*dynamicpb.Message
	for range 4 {
		frame := dynamicpb.NewMessage(method.Output())
		if err = stream.RecvMsg(frame); err != nil {
			break
		}
		frames = append(frames, frame)
	}
	require.Equal(t, int32(1), probe.peak.Load(), "concurrent SendMsg entries on one ExecStream")
	require.ErrorIs(t, err, io.EOF)
	require.Len(t, frames, 3)
	requireSandboxWireEqual(t, frames[0], `{"stream":"stdout","data":"b25l"}`)
	requireSandboxWireEqual(t, frames[1], `{"stream":"stderr","data":"dHdv"}`)
	requireSandboxWireEqual(t, frames[2], `{"terminal":true,"exit_code":23}`)
	requireSandboxCall(t, &manager.sandboxRPCSpy, "ExecStream", sandboxExecInput())
}

func testSandboxCapabilities(t *testing.T) {
	const legacy = "unix:///legacy.sock"
	for _, tc := range []struct{ name, endpoint, wantEndpoint string }{
		{"preferred", "unix:///preferred.sock", "unix:///preferred.sock"},
		{"fallback", "", legacy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := &fakeRuntime{sandboxes: fakeSandboxCapability{endpoint: legacy, caps: executor.SandboxCapabilities{
				Endpoint: tc.endpoint, ScratchDir: "/scratch/attempt-4", SupportedRuntimes: []string{"podman", "nerdctl"},
				DockerNestingAllowed: true, NamedHostMounts: []string{"cache", "tools"},
			}}}
			_, _, got := startSandboxRPCFixture(t, rt)
			require.True(t, got.GetAvailable())
			if tc.endpoint == "" {
				require.Equal(t, legacy, got.GetEndpoint())
			}
			_ = sandboxRuntimeMethod(t, "CreateSandbox")
			requireSandboxWireEqual(t, got, fmt.Sprintf(`{"available":true,"endpoint":%q,"scratch_dir":"/scratch/attempt-4","supported_runtimes":["podman","nerdctl"],"docker_nesting_allowed":true,"named_host_mounts":["cache","tools"]}`, tc.wantEndpoint))
		})
	}
}

func testSandboxStatusCodes(t *testing.T) {
	t.Run("managerMissing", func(t *testing.T) {
		requireSandboxStatuses(t, &fakeRuntime{}, nil, codes.Unavailable)
	})
	t.Run("runtimeMissing", func(t *testing.T) {
		requireSandboxStatuses(t, nil, nil, codes.Unavailable)
	})
	for _, tc := range []struct {
		name  string
		cause error
		code  codes.Code
	}{
		{"permission", executor.ErrSandboxPermissionDenied, codes.PermissionDenied},
		{"argument", executor.ErrSandboxInvalidArgument, codes.InvalidArgument},
		{"notFound", executor.ErrSandboxNotFound, codes.NotFound},
		{"canceled", context.Canceled, codes.Canceled},
		{"deadline", context.DeadlineExceeded, codes.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spy := &sandboxRPCSpy{calls: make(chan sandboxCall, 8), err: fmt.Errorf("manager operation: %w", tc.cause)}
			requireSandboxStatuses(t, &fakeRuntime{sandboxes: spy}, spy, tc.code)
		})
	}
}

func requireSandboxStatuses(t *testing.T, rt executor.Runtime, spy *sandboxRPCSpy, want codes.Code) {
	t.Helper()
	ctx, conn, caps := startSandboxRPCFixture(t, rt)
	require.Equal(t, spy != nil, caps.GetAvailable())
	if spy == nil {
		require.Empty(t, caps.GetEndpoint())
	}
	for _, tc := range sandboxUnaryCases() {
		method := sandboxRuntimeMethod(t, tc.method)
		err := conn.Invoke(ctx, sandboxRPCPath(tc.method), sandboxProto(t, method.Input(), tc.input), dynamicpb.NewMessage(method.Output()))
		require.Equal(t, want, status.Code(err), "%s: %v", tc.method, err)
		if spy != nil {
			requireSandboxCall(t, spy, tc.method, tc.wantCall)
		}
	}
	method := sandboxRuntimeMethod(t, "ExecStream")
	stream := startSandboxExecRPC(t, ctx, conn, method)
	err := stream.RecvMsg(dynamicpb.NewMessage(method.Output()))
	require.Equal(t, want, status.Code(err), "ExecStream must return a status without sending any chunks: %v", err)
	if spy != nil {
		requireSandboxCall(t, spy, "ExecStream", sandboxExecInput())
	}
	require.NoError(t, ctx.Err(), "caller context must stay live to test server error mapping")
}
