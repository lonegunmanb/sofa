// Package grpccontrol rejects invalid UTF-8 in nib.executor.v1 control fields
// before grpcutf8 sanitizes free-form text on the wire.
package grpccontrol

import (
	"context"
	"fmt"
	"unicode/utf8"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// freeTextFields lists the only nib.executor.v1 fields that may be repaired by grpcutf8.
var freeTextFields = map[protoreflect.FullName]map[protoreflect.FieldNumber]bool{
	"nib.executor.v1.Heartbeat":             {4: true},
	"nib.executor.v1.Progress":              {3: true},
	"nib.executor.v1.CancelRequest":         {3: true},
	"nib.executor.v1.CancelResponse":        {2: true},
	"nib.executor.v1.PauseRequest":          {3: true},
	"nib.executor.v1.PauseResponse":         {2: true},
	"nib.executor.v1.InteractEvent":         {6: true},
	"nib.executor.v1.PauseEvent":            {2: true},
	"nib.executor.v1.Decision":              {2: true},
	"nib.executor.v1.AnswerDecisionRequest": {2: true},
	"nib.executor.v1.ExecStreamChunk":       {5: true},
	"nib.executor.v1.StatusReport":          {5: true},
	"nib.executor.v1.AssignedTask":          {13: true},
}

// ValidateMessage rejects invalid UTF-8 in every string control field reachable from msg.
func ValidateMessage(msg proto.Message) error {
	if msg == nil {
		return nil
	}
	m := msg.ProtoReflect()
	if m == nil || !m.IsValid() {
		return nil
	}
	return validateMessage(m)
}

func validateMessage(m protoreflect.Message) error {
	var err error
	m.Range(func(fd protoreflect.FieldDescriptor, value protoreflect.Value) bool {
		err = validateField(fd, value)
		return err == nil
	})
	return err
}

func validateField(fd protoreflect.FieldDescriptor, value protoreflect.Value) error {
	switch {
	case fd.IsMap():
		return validateMap(fd, value.Map())
	case fd.IsList():
		list := value.List()
		for i := 0; i < list.Len(); i++ {
			if err := validateValue(fd, list.Get(i)); err != nil {
				return err
			}
		}
		return nil
	default:
		return validateValue(fd, value)
	}
}

func validateMap(fd protoreflect.FieldDescriptor, mp protoreflect.Map) error {
	keyFD := fd.MapKey()
	valueFD := fd.MapValue()
	var err error
	mp.Range(func(key protoreflect.MapKey, value protoreflect.Value) bool {
		if keyFD.Kind() == protoreflect.StringKind && !utf8.ValidString(key.String()) {
			err = fmt.Errorf("invalid UTF-8 in %s key", fd.FullName())
			return false
		}
		err = validateValue(valueFD, value)
		return err == nil
	})
	return err
}

func validateValue(fd protoreflect.FieldDescriptor, value protoreflect.Value) error {
	switch fd.Kind() {
	case protoreflect.StringKind:
		if isFreeText(fd) {
			return nil
		}
		if !utf8.ValidString(value.String()) {
			return fmt.Errorf("invalid UTF-8 in %s", fd.FullName())
		}
	case protoreflect.MessageKind, protoreflect.GroupKind:
		if !value.IsValid() {
			return nil
		}
		sub := value.Message()
		if !sub.IsValid() {
			return nil
		}
		return validateMessage(sub)
	}
	return nil
}

func isFreeText(fd protoreflect.FieldDescriptor) bool {
	fields := freeTextFields[fd.ContainingMessage().FullName()]
	return fields != nil && fields[fd.Number()]
}

func validateOutgoing(value any) error {
	msg, ok := value.(proto.Message)
	if !ok {
		return nil
	}
	return ValidateMessage(msg)
}

func invalidArgument(err error) error {
	return status.Error(codes.InvalidArgument, err.Error())
}

// UnaryClientInterceptor rejects malformed control fields before grpcutf8 sanitizes requests.
func UnaryClientInterceptor() grpc.UnaryClientInterceptor {
	return func(
		ctx context.Context,
		method string,
		req, reply any,
		cc *grpc.ClientConn,
		invoker grpc.UnaryInvoker,
		opts ...grpc.CallOption,
	) error {
		if err := validateOutgoing(req); err != nil {
			return invalidArgument(err)
		}
		return invoker(ctx, method, req, reply, cc, opts...)
	}
}

// StreamClientInterceptor validates every outgoing stream message before sanitization.
func StreamClientInterceptor() grpc.StreamClientInterceptor {
	return func(
		ctx context.Context,
		desc *grpc.StreamDesc,
		cc *grpc.ClientConn,
		method string,
		streamer grpc.Streamer,
		opts ...grpc.CallOption,
	) (grpc.ClientStream, error) {
		streamCtx, cancel := context.WithCancel(ctx)
		stream, err := streamer(streamCtx, desc, cc, method, opts...)
		if err != nil {
			cancel()
			return nil, err
		}
		return &validatingClientStream{
			ClientStream:  stream,
			cancel:        cancel,
			serverStreams: desc != nil && desc.ServerStreams,
		}, nil
	}
}

type validatingClientStream struct {
	grpc.ClientStream
	cancel        context.CancelFunc
	serverStreams bool
}

func (s *validatingClientStream) SendMsg(m any) error {
	if err := validateOutgoing(m); err != nil {
		s.cancel()
		return invalidArgument(err)
	}
	return s.ClientStream.SendMsg(m)
}

func (s *validatingClientStream) Header() (metadata.MD, error) {
	md, err := s.ClientStream.Header()
	if err != nil {
		s.cancel()
	}
	return md, err
}

func (s *validatingClientStream) CloseSend() error {
	err := s.ClientStream.CloseSend()
	if err != nil {
		s.cancel()
	}
	return err
}

func (s *validatingClientStream) RecvMsg(m any) error {
	err := s.ClientStream.RecvMsg(m)
	if err != nil || !s.serverStreams {
		s.cancel()
	}
	return err
}

// UnaryServerInterceptor validates request and response control fields around the handler.
func UnaryServerInterceptor() grpc.UnaryServerInterceptor {
	return func(
		ctx context.Context,
		req any,
		info *grpc.UnaryServerInfo,
		handler grpc.UnaryHandler,
	) (any, error) {
		if err := validateOutgoing(req); err != nil {
			return nil, invalidArgument(err)
		}
		resp, err := handler(ctx, req)
		if err != nil {
			return resp, err
		}
		if err := validateOutgoing(resp); err != nil {
			return nil, invalidArgument(err)
		}
		return resp, nil
	}
}

// StreamServerInterceptor validates received requests and messages sent by the handler.
func StreamServerInterceptor() grpc.StreamServerInterceptor {
	return func(srv any, stream grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		return handler(srv, &validatingServerStream{ServerStream: stream})
	}
}

type validatingServerStream struct {
	grpc.ServerStream
}

func (s *validatingServerStream) RecvMsg(m any) error {
	if err := s.ServerStream.RecvMsg(m); err != nil {
		return err
	}
	if err := validateOutgoing(m); err != nil {
		return invalidArgument(err)
	}
	return nil
}

func (s *validatingServerStream) SendMsg(m any) error {
	if err := validateOutgoing(m); err != nil {
		return invalidArgument(err)
	}
	return s.ServerStream.SendMsg(m)
}
