// Package grpcutf8 forwards to github.com/lonegunmanb/sofa/nib/grpcutf8 for
// backward compatibility. New code should import the nib package directly.
package grpcutf8

import (
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"

	nibgrpcutf8 "github.com/lonegunmanb/sofa/nib/grpcutf8"
)

// UnaryClientInterceptor sanitizes outgoing unary request messages without mutating callers.
func UnaryClientInterceptor() grpc.UnaryClientInterceptor {
	return nibgrpcutf8.UnaryClientInterceptor()
}

// StreamClientInterceptor wraps ClientStream.SendMsg so every outgoing stream message is sanitized.
func StreamClientInterceptor() grpc.StreamClientInterceptor {
	return nibgrpcutf8.StreamClientInterceptor()
}

// UnaryServerInterceptor sanitizes outgoing unary responses and returned status errors.
func UnaryServerInterceptor() grpc.UnaryServerInterceptor {
	return nibgrpcutf8.UnaryServerInterceptor()
}

// StreamServerInterceptor wraps ServerStream.SendMsg and sanitizes returned status errors.
func StreamServerInterceptor() grpc.StreamServerInterceptor {
	return nibgrpcutf8.StreamServerInterceptor()
}

// SanitizeClone returns msg unchanged when it is already valid UTF-8. Otherwise it sanitizes a
// proto.Clone so the caller's message is never mutated.
func SanitizeClone(msg proto.Message) proto.Message {
	return nibgrpcutf8.SanitizeClone(msg)
}

// ValidUTF8 reports whether every string field reachable from msg is valid UTF-8.
func ValidUTF8(msg proto.Message) bool {
	return nibgrpcutf8.ValidUTF8(msg)
}
