package grpcutf8

import (
	"context"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

// UnaryClientInterceptor sanitizes outgoing unary request messages without mutating callers.
func UnaryClientInterceptor() grpc.UnaryClientInterceptor {
	return func(
		ctx context.Context,
		method string,
		req, reply any,
		cc *grpc.ClientConn,
		invoker grpc.UnaryInvoker,
		opts ...grpc.CallOption,
	) error {
		return invoker(ctx, method, sanitizeOutgoing(req), reply, cc, opts...)
	}
}

// StreamClientInterceptor wraps ClientStream.SendMsg so every outgoing stream message is sanitized.
func StreamClientInterceptor() grpc.StreamClientInterceptor {
	return func(
		ctx context.Context,
		desc *grpc.StreamDesc,
		cc *grpc.ClientConn,
		method string,
		streamer grpc.Streamer,
		opts ...grpc.CallOption,
	) (grpc.ClientStream, error) {
		stream, err := streamer(ctx, desc, cc, method, opts...)
		if err != nil {
			return nil, err
		}
		return &sanitizingClientStream{ClientStream: stream}, nil
	}
}

type sanitizingClientStream struct {
	grpc.ClientStream
}

func (s *sanitizingClientStream) SendMsg(m any) error {
	return s.ClientStream.SendMsg(sanitizeOutgoing(m))
}

// UnaryServerInterceptor sanitizes outgoing unary responses and returned status errors.
func UnaryServerInterceptor() grpc.UnaryServerInterceptor {
	return func(
		ctx context.Context,
		req any,
		info *grpc.UnaryServerInfo,
		handler grpc.UnaryHandler,
	) (any, error) {
		resp, err := handler(ctx, req)
		if err != nil {
			return resp, sanitizeStatusError(err)
		}
		return sanitizeOutgoing(resp), nil
	}
}

// StreamServerInterceptor wraps ServerStream.SendMsg and sanitizes returned status errors.
func StreamServerInterceptor() grpc.StreamServerInterceptor {
	return func(srv any, stream grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		err := handler(srv, &sanitizingServerStream{ServerStream: stream})
		return sanitizeStatusError(err)
	}
}

type sanitizingServerStream struct {
	grpc.ServerStream
}

func (s *sanitizingServerStream) SendMsg(m any) error {
	return s.ServerStream.SendMsg(sanitizeOutgoing(m))
}

func sanitizeOutgoing(value any) any {
	msg, ok := value.(proto.Message)
	if !ok {
		return value
	}
	return SanitizeClone(msg)
}
