package grpcutf8_test

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/lonegunmanb/sofa/pkg/grpcutf8"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/structpb"
)

type echoService interface {
	Echo(context.Context, *dynamicpb.Message) (*dynamicpb.Message, error)
	EchoStream(grpc.ServerStream) error
}

type echoServiceImpl struct {
	desc        protoreflect.MessageDescriptor
	mu          sync.Mutex
	seen        []bool
	replyDirty  bool
	replyStatus error
}

func newEchoService(t *testing.T) *echoServiceImpl {
	t.Helper()
	return &echoServiceImpl{desc: testRootDescriptor(t)}
}

func (s *echoServiceImpl) record(msg *dynamicpb.Message) {
	s.mu.Lock()
	s.seen = append(s.seen, grpcutf8.ValidUTF8(msg))
	s.mu.Unlock()
}

func (s *echoServiceImpl) allValid() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.seen) == 0 {
		return false
	}
	for _, valid := range s.seen {
		if !valid {
			return false
		}
	}
	return true
}

func (s *echoServiceImpl) reply(msg *dynamicpb.Message) (*dynamicpb.Message, error) {
	if s.replyStatus != nil {
		return nil, s.replyStatus
	}
	if !s.replyDirty {
		return msg, nil
	}
	dirty := dynamicpb.NewMessage(s.desc)
	dirty.Set(dirty.Descriptor().Fields().ByName("scalar"), protoreflect.ValueOfString("reply \xff"))
	return dirty, nil
}

func (s *echoServiceImpl) Echo(_ context.Context, req *dynamicpb.Message) (*dynamicpb.Message, error) {
	s.record(req)
	return s.reply(req)
}

func (s *echoServiceImpl) EchoStream(stream grpc.ServerStream) error {
	for {
		req := dynamicpb.NewMessage(s.desc)
		if err := stream.RecvMsg(req); err != nil {
			if errors.Is(err, io.EOF) || status.Code(err) == codes.Canceled {
				return nil
			}
			return err
		}
		s.record(req)
		reply, err := s.reply(req)
		if err != nil {
			return err
		}
		if err := stream.SendMsg(reply); err != nil {
			return err
		}
	}
}

const echoServiceName = "grpcutf8test.Echo"

var echoServiceDesc = grpc.ServiceDesc{
	ServiceName: echoServiceName,
	HandlerType: (*echoService)(nil),
	Methods: []grpc.MethodDesc{{
		MethodName: "Echo",
		Handler: func(srv any, ctx context.Context, dec func(any) error, interceptor grpc.UnaryServerInterceptor) (any, error) {
			in := dynamicpb.NewMessage(srv.(*echoServiceImpl).desc)
			if err := dec(in); err != nil {
				return nil, err
			}
			if interceptor == nil {
				return srv.(*echoServiceImpl).Echo(ctx, in)
			}
			info := &grpc.UnaryServerInfo{Server: srv, FullMethod: "/" + echoServiceName + "/Echo"}
			handler := func(ctx context.Context, req any) (any, error) {
				return srv.(*echoServiceImpl).Echo(ctx, req.(*dynamicpb.Message))
			}
			return interceptor(ctx, in, info, handler)
		},
	}},
	Streams: []grpc.StreamDesc{{
		StreamName:    "EchoStream",
		Handler:       func(srv any, stream grpc.ServerStream) error { return srv.(*echoServiceImpl).EchoStream(stream) },
		ServerStreams: true,
		ClientStreams: true,
	}},
}

func startEchoServer(t *testing.T, svc *echoServiceImpl) (*grpc.ClientConn, protoreflect.MessageDescriptor) {
	t.Helper()
	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer(
		grpc.ChainUnaryInterceptor(grpcutf8.UnaryServerInterceptor()),
		grpc.ChainStreamInterceptor(grpcutf8.StreamServerInterceptor()),
	)
	server.RegisterService(&echoServiceDesc, svc)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)

	conn, err := grpc.NewClient(
		"passthrough:///bufconn",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return listener.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithChainUnaryInterceptor(grpcutf8.UnaryClientInterceptor()),
		grpc.WithChainStreamInterceptor(grpcutf8.StreamClientInterceptor()),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn, svc.desc
}

func TestUnaryChainInterceptorsSanitizeRequestAndResponse(t *testing.T) {
	t.Parallel()
	svc := newEchoService(t)
	svc.replyDirty = true
	conn, desc := startEchoServer(t, svc)
	request := dirtyRootMessage(t)
	snapshot := proto.Clone(request).(*dynamicpb.Message)

	reply := dynamicpb.NewMessage(desc)
	err := conn.Invoke(context.Background(), "/"+echoServiceName+"/Echo", request, reply)
	require.NoError(t, err)
	assert.True(t, svc.allValid(), "server must receive a valid UTF-8 request")
	assert.True(t, grpcutf8.ValidUTF8(reply), "server interceptor must sanitize the response")
	assert.True(t, proto.Equal(request, snapshot), "client interceptor must not mutate the caller request")
}

func TestStreamChainInterceptorsSanitizeSendMsgBothDirections(t *testing.T) {
	t.Parallel()
	svc := newEchoService(t)
	svc.replyDirty = true
	conn, desc := startEchoServer(t, svc)

	stream, err := conn.NewStream(context.Background(), &grpc.StreamDesc{
		StreamName:    "EchoStream",
		ServerStreams: true,
		ClientStreams: true,
	}, "/"+echoServiceName+"/EchoStream")
	require.NoError(t, err)

	request := dirtyRootMessage(t)
	snapshot := proto.Clone(request).(*dynamicpb.Message)
	require.NoError(t, stream.SendMsg(request))
	require.NoError(t, stream.CloseSend())
	assert.True(t, proto.Equal(request, snapshot), "stream client interceptor must not mutate the caller request")

	reply := dynamicpb.NewMessage(desc)
	require.NoError(t, stream.RecvMsg(reply))
	assert.True(t, svc.allValid(), "server must receive valid UTF-8 from SendMsg")
	assert.True(t, grpcutf8.ValidUTF8(reply), "client must receive sanitized server SendMsg data")
}

func TestConcurrentSharedDirtyRequestThroughInterceptorChains(t *testing.T) {
	t.Parallel()
	svc := newEchoService(t)
	svc.replyDirty = true
	conn, desc := startEchoServer(t, svc)
	request := dirtyRootMessage(t)
	snapshot := proto.Clone(request)

	const workers = 8
	const iterations = 4
	errCh := make(chan error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < iterations; j++ {
				if err := invokeAndStreamEcho(conn, desc, request); err != nil {
					errCh <- err
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		require.NoError(t, err)
	}
	assert.True(t, svc.allValid(), "every concurrent request must reach the server valid")
	assert.True(t, proto.Equal(request, snapshot), "concurrent interceptor chains must not mutate the shared request")
}

func invokeAndStreamEcho(conn *grpc.ClientConn, desc protoreflect.MessageDescriptor, request *dynamicpb.Message) error {
	reply := dynamicpb.NewMessage(desc)
	if err := conn.Invoke(context.Background(), "/"+echoServiceName+"/Echo", request, reply); err != nil {
		return err
	}
	if !grpcutf8.ValidUTF8(reply) {
		return errors.New("unary reply is not valid UTF-8")
	}
	stream, err := conn.NewStream(context.Background(), &grpc.StreamDesc{
		StreamName:    "EchoStream",
		ServerStreams: true,
		ClientStreams: true,
	}, "/"+echoServiceName+"/EchoStream")
	if err != nil {
		return err
	}
	if err := stream.SendMsg(request); err != nil {
		return err
	}
	if err := stream.CloseSend(); err != nil {
		return err
	}
	streamReply := dynamicpb.NewMessage(desc)
	if err := stream.RecvMsg(streamReply); err != nil {
		return err
	}
	if !grpcutf8.ValidUTF8(streamReply) {
		return errors.New("stream reply is not valid UTF-8")
	}
	return nil
}

func TestServerInterceptorSanitizesStatusErrorAndDetails(t *testing.T) {
	t.Parallel()
	svc := newEchoService(t)
	svc.replyStatus = dirtyStatusError()
	conn, desc := startEchoServer(t, svc)

	reply := dynamicpb.NewMessage(desc)
	err := conn.Invoke(context.Background(), "/"+echoServiceName+"/Echo", dynamicpb.NewMessage(desc), reply)
	require.Error(t, err)
	st, ok := status.FromError(err)
	require.True(t, ok)
	assert.Equal(t, codes.Internal, st.Code())
	assert.True(t, utf8.ValidString(st.Message()))
	assert.Equal(t, "status \uFFFD", st.Message())

	details := st.Details()
	require.Len(t, details, 2)
	detail, ok := details[0].(*descriptorpb.FileDescriptorProto)
	require.True(t, ok, "detail 0 must decode after raw Any sanitization: %T", details[0])
	assert.Equal(t, "detail \uFFFD", detail.GetName())
	typeURLs := st.Proto().GetDetails()
	require.Len(t, typeURLs, 2)
	assert.True(t, utf8.ValidString(typeURLs[1].GetTypeUrl()))
}

func TestServerInterceptorStatusDetailMapCollisionPrefersValidKey(t *testing.T) {
	t.Parallel()
	orders := []struct {
		name    string
		entries [][2]string
	}{
		{name: "valid then dirty", entries: [][2]string{{"\uFFFD", "valid"}, {"\xff", "dirty"}}},
		{name: "dirty then valid", entries: [][2]string{{"\xff", "dirty"}, {"\uFFFD", "valid"}}},
	}
	for _, order := range orders {
		order := order
		t.Run(order.name, func(t *testing.T) {
			t.Parallel()
			svc := newEchoService(t)
			svc.replyStatus = dirtyStructStatusError(order.entries)
			conn, desc := startEchoServer(t, svc)

			reply := dynamicpb.NewMessage(desc)
			err := conn.Invoke(context.Background(), "/"+echoServiceName+"/Echo", dynamicpb.NewMessage(desc), reply)
			require.Error(t, err)
			st, ok := status.FromError(err)
			require.True(t, ok)
			details := st.Details()
			require.Len(t, details, 1)
			got, ok := details[0].(*structpb.Struct)
			require.True(t, ok, "detail must decode as Struct after wire fallback sanitization")
			require.Len(t, got.GetFields(), 1)
			assert.Equal(t, "valid", got.GetFields()["\uFFFD"].GetStringValue())
		})
	}
}

func dirtyStructStatusError(entries [][2]string) error {
	sp := status.New(codes.Internal, "map collision").Proto()
	sp.Details = append(sp.Details, &anypb.Any{
		TypeUrl: "type.googleapis.com/google.protobuf.Struct",
		Value:   wireStructWithEntries(entries),
	})
	return status.ErrorProto(sp)
}

func wireStructWithEntries(entries [][2]string) []byte {
	var raw []byte
	for _, entry := range entries {
		var mapEntry []byte
		mapEntry = protowire.AppendTag(mapEntry, 1, protowire.BytesType)
		mapEntry = protowire.AppendBytes(mapEntry, []byte(entry[0]))
		value := protowire.AppendString(protowire.AppendTag(nil, 3, protowire.BytesType), entry[1])
		mapEntry = protowire.AppendTag(mapEntry, 2, protowire.BytesType)
		mapEntry = protowire.AppendBytes(mapEntry, value)
		raw = protowire.AppendTag(raw, 1, protowire.BytesType)
		raw = protowire.AppendBytes(raw, mapEntry)
	}
	return raw
}

func dirtyStatusError() error {
	sp := status.New(codes.Internal, "status \xff").Proto()
	sp.Details = append(sp.Details, &anypb.Any{
		TypeUrl: "type.googleapis.com/google.protobuf.FileDescriptorProto",
		Value:   protowire.AppendString(protowire.AppendTag(nil, 1, protowire.BytesType), "detail \xff"),
	})
	sp.Details = append(sp.Details, &anypb.Any{TypeUrl: "type.googleapis.com/bad\xff"})
	return status.ErrorProto(sp)
}
