package process

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/lonegunmanb/sofa/nib/grpcutf8"
	nibexecutorv1 "github.com/lonegunmanb/sofa/nib/pkg/nibexecutor/v1"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/executor/grpccontrol"
)

const artifactDownloadChunkBytes = 32 * 1024

type runtimeServer struct {
	server   *grpc.Server
	lsn      *localListener
	endpoint string
	stopCh   chan struct{}
	stopOnce sync.Once
}

func (s *runtimeServer) stop() {
	s.stopOnce.Do(func() {
		close(s.stopCh)
		s.server.Stop()
		s.lsn.close()
	})
}

func startRuntimeServer(ctx context.Context, task executor.AssignedTask, rt executor.Runtime, socketDir string) (*runtimeServer, error) {
	lsn, err := listenLocal(ctx, socketDir)
	if err != nil {
		return nil, err
	}
	stopCh := make(chan struct{})
	server := grpc.NewServer(
		grpc.ChainUnaryInterceptor(
			grpcutf8.UnaryServerInterceptor(),
			grpccontrol.UnaryServerInterceptor(),
		),
		grpc.ChainStreamInterceptor(
			grpcutf8.StreamServerInterceptor(),
			grpccontrol.StreamServerInterceptor(),
		),
	)
	nibexecutorv1.RegisterRuntimeServiceServer(server, &runtimeHandler{
		task:   task,
		rt:     rt,
		stopCh: stopCh,
	})
	go func() {
		_ = server.Serve(lsn.listener)
	}()
	return &runtimeServer{
		server:   server,
		lsn:      lsn,
		endpoint: lsn.endpoint,
		stopCh:   stopCh,
	}, nil
}

type runtimeHandler struct {
	nibexecutorv1.UnimplementedRuntimeServiceServer
	task   executor.AssignedTask
	rt     executor.Runtime
	stopCh <-chan struct{}
}

func (h *runtimeHandler) Describe(context.Context, *nibexecutorv1.DescribeRuntimeRequest) (*nibexecutorv1.DescribeRuntimeResponse, error) {
	return &nibexecutorv1.DescribeRuntimeResponse{
		TaskId:       h.task.TaskID,
		LeaseId:      h.task.LeaseID,
		Capabilities: h.capabilities(),
	}, nil
}

func (h *runtimeHandler) capabilities() *nibexecutorv1.RuntimeCapabilities {
	caps := &nibexecutorv1.RuntimeCapabilities{
		Sandboxes: &nibexecutorv1.SandboxCapability{},
		LlmProxy:  &nibexecutorv1.LLMProxyCapability{},
		Sessions:  &nibexecutorv1.SessionCapability{},
	}
	if h.rt == nil {
		return caps
	}
	if sandbox := h.rt.Sandboxes(); sandbox != nil {
		caps.Sandboxes.Available = true
		caps.Sandboxes.Endpoint = capabilityEndpoint(sandbox)
	}
	if proxy := h.rt.LLMProxy(); proxy != nil {
		caps.LlmProxy = describeLLMProxy(proxy)
	}
	if sessions := h.rt.Sessions(); sessions != nil {
		caps.Sessions.Available = true
		caps.Sessions.Endpoint = capabilityEndpoint(sessions)
	}
	caps.Artifacts = h.rt.Artifacts() != nil
	caps.Checkpoints = h.rt.Checkpoints() != nil
	caps.Events = h.rt.Events() != nil
	caps.Decisions = h.rt.Decisions() != nil
	caps.Pause = h.rt.PauseRequested() != nil
	if _, ok := h.rt.(executor.HostHelperRuntime); ok {
		caps.HostHelper = true
	}
	return caps
}

func capabilityEndpoint(capability any) string {
	switch value := capability.(type) {
	case interface{ Endpoint() string }:
		return value.Endpoint()
	case interface{ SocketPath() string }:
		return value.SocketPath()
	default:
		return ""
	}
}

type llmProxyDescriptor interface {
	SocketPath() string
	ContainerSocketPath() string
	VirtualToken() string
	PrimaryUpstreamHost() string
	ContainerEnv() []string
}

func describeLLMProxy(proxy executor.LLMProxyManager) *nibexecutorv1.LLMProxyCapability {
	capability := &nibexecutorv1.LLMProxyCapability{Available: true}
	descriptor, ok := proxy.(llmProxyDescriptor)
	if !ok {
		return capability
	}
	capability.SocketPath = descriptor.SocketPath()
	capability.ContainerSocketPath = descriptor.ContainerSocketPath()
	capability.VirtualToken = descriptor.VirtualToken()
	capability.PrimaryUpstreamHost = descriptor.PrimaryUpstreamHost()
	capability.Env = append([]string(nil), descriptor.ContainerEnv()...)
	return capability
}

func (h *runtimeHandler) SaveCheckpoint(ctx context.Context, req *nibexecutorv1.SaveCheckpointRequest) (*nibexecutorv1.SaveCheckpointResponse, error) {
	if h.rt == nil || h.rt.Checkpoints() == nil {
		return nil, unavailable("checkpoint store")
	}
	checkpoint := executor.Checkpoint{
		Seq:           req.GetSeq(),
		OutcomeDigest: req.GetOutcomeDigest(),
		BlobKey:       req.GetBlobKey(),
		Data:          append([]byte(nil), req.GetData()...),
	}
	if req.GetSavedAtUnixNano() != 0 {
		checkpoint.SavedAt = time.Unix(0, req.GetSavedAtUnixNano()).UTC()
	}
	seq, err := h.rt.Checkpoints().Save(ctx, checkpoint)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "save checkpoint: %v", err)
	}
	return &nibexecutorv1.SaveCheckpointResponse{Seq: seq}, nil
}

func (h *runtimeHandler) EmitEvent(ctx context.Context, req *nibexecutorv1.EmitEventRequest) (*nibexecutorv1.EmitEventResponse, error) {
	if h.rt == nil || h.rt.Events() == nil {
		return nil, unavailable("event sink")
	}
	event := executor.Event{Type: req.GetType()}
	if len(req.GetPayload()) > 0 {
		event.Payload = append(json.RawMessage(nil), req.GetPayload()...)
	}
	if req.GetCreatedAtUnixNano() != 0 {
		event.CreatedAt = time.Unix(0, req.GetCreatedAtUnixNano()).UTC()
	}
	if err := h.rt.Events().Emit(ctx, event); err != nil {
		return nil, status.Errorf(codes.Internal, "emit event: %v", err)
	}
	return &nibexecutorv1.EmitEventResponse{}, nil
}

func (h *runtimeHandler) PutArtifact(stream nibexecutorv1.RuntimeService_PutArtifactServer) error {
	if h.rt == nil || h.rt.Artifacts() == nil {
		return unavailable("artifact store")
	}
	first, err := stream.Recv()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return status.Error(codes.InvalidArgument, "artifact upload closed before metadata")
		}
		return err
	}
	if strings.TrimSpace(first.GetKey()) == "" {
		return status.Error(codes.InvalidArgument, "artifact key is required")
	}
	if first.GetSizeBytes() < 0 {
		return status.Error(codes.InvalidArgument, "artifact size_bytes must not be negative")
	}
	reader := &artifactUploadReader{
		stream:   stream,
		key:      first.GetKey(),
		expected: first.GetExpectedSha256(),
		declared: first.GetSizeBytes(),
		buf:      first.GetChunk(),
	}
	meta, err := h.rt.Artifacts().Put(stream.Context(), first.GetKey(), reader, first.GetExpectedSha256())
	if err != nil {
		return status.Errorf(codes.Internal, "put artifact: %v", err)
	}
	return stream.SendAndClose(&nibexecutorv1.PutArtifactResponse{
		Key:       meta.Key,
		Sha256:    meta.SHA256,
		SizeBytes: meta.SizeBytes,
	})
}

type artifactUploadReader struct {
	stream   nibexecutorv1.RuntimeService_PutArtifactServer
	key      string
	expected string
	declared int64
	buf      []byte
	read     int64
	done     bool
}

func (r *artifactUploadReader) Read(p []byte) (int, error) {
	for len(r.buf) == 0 {
		if r.done {
			return 0, io.EOF
		}
		message, err := r.stream.Recv()
		if errors.Is(err, io.EOF) {
			r.done = true
			return 0, r.validateDeclaredSize()
		}
		if err != nil {
			return 0, err
		}
		if err := r.accept(message); err != nil {
			return 0, err
		}
	}
	n := copy(p, r.buf)
	r.buf = r.buf[n:]
	r.read += int64(n)
	if r.declared > 0 && r.read > r.declared {
		return 0, fmt.Errorf("artifact upload exceeds declared size %d", r.declared)
	}
	return n, nil
}

func (r *artifactUploadReader) accept(message *nibexecutorv1.PutArtifactRequest) error {
	if message == nil {
		return errors.New("artifact upload message is nil")
	}
	if message.GetKey() != "" && message.GetKey() != r.key {
		return fmt.Errorf("artifact upload key changed from %q to %q", r.key, message.GetKey())
	}
	if message.GetExpectedSha256() != "" && message.GetExpectedSha256() != r.expected {
		return errors.New("artifact upload expected_sha256 changed mid-stream")
	}
	if message.GetSizeBytes() != 0 && r.declared != 0 && message.GetSizeBytes() != r.declared {
		return errors.New("artifact upload size_bytes changed mid-stream")
	}
	r.buf = message.GetChunk()
	return nil
}

func (r *artifactUploadReader) validateDeclaredSize() error {
	if r.declared > 0 && r.read != r.declared {
		return fmt.Errorf("artifact upload size %d does not match declared %d", r.read, r.declared)
	}
	return nil
}

func (h *runtimeHandler) GetArtifact(req *nibexecutorv1.GetArtifactRequest, stream nibexecutorv1.RuntimeService_GetArtifactServer) error {
	if h.rt == nil || h.rt.Artifacts() == nil {
		return unavailable("artifact store")
	}
	reader, meta, err := h.rt.Artifacts().Get(stream.Context(), req.GetKey(), req.GetExpectedSha256())
	if err != nil {
		return status.Errorf(codes.Internal, "get artifact: %v", err)
	}
	defer func() { _ = reader.Close() }()
	if err := stream.Send(&nibexecutorv1.GetArtifactResponse{Kind: &nibexecutorv1.GetArtifactResponse_Meta{
		Meta: &nibexecutorv1.ArtifactMeta{Key: meta.Key, Sha256: meta.SHA256, SizeBytes: meta.SizeBytes},
	}}); err != nil {
		return err
	}
	return streamArtifactChunks(reader, stream)
}

func streamArtifactChunks(reader io.Reader, stream nibexecutorv1.RuntimeService_GetArtifactServer) error {
	buf := make([]byte, artifactDownloadChunkBytes)
	for {
		n, err := reader.Read(buf)
		if n > 0 {
			chunk := append([]byte(nil), buf[:n]...)
			if sendErr := stream.Send(&nibexecutorv1.GetArtifactResponse{Kind: &nibexecutorv1.GetArtifactResponse_Chunk{Chunk: chunk}}); sendErr != nil {
				return sendErr
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return status.Errorf(codes.Internal, "read artifact: %v", err)
		}
	}
}

func (h *runtimeHandler) AnswerDecision(ctx context.Context, req *nibexecutorv1.AnswerDecisionRequest) (*nibexecutorv1.AnswerDecisionResponse, error) {
	if h.rt == nil || h.rt.Decisions() == nil {
		return nil, unavailable("decision client")
	}
	decision := executor.Decision{
		ID:     req.GetId(),
		Prompt: strings.ToValidUTF8(req.GetPrompt(), "\uFFFD"),
	}
	if len(req.GetAnswerJson()) > 0 {
		decision.Answer = append(json.RawMessage(nil), req.GetAnswerJson()...)
	}
	if err := h.rt.Decisions().Answer(ctx, decision); err != nil {
		return nil, status.Errorf(codes.Internal, "answer decision: %v", err)
	}
	return &nibexecutorv1.AnswerDecisionResponse{}, nil
}

func (h *runtimeHandler) DrainDecisions(ctx context.Context, _ *nibexecutorv1.DrainDecisionsRequest) (*nibexecutorv1.DrainDecisionsResponse, error) {
	if h.rt == nil || h.rt.Decisions() == nil {
		return nil, unavailable("decision client")
	}
	drainer, ok := h.rt.Decisions().(executor.DecisionDrainer)
	if !ok {
		return &nibexecutorv1.DrainDecisionsResponse{}, nil
	}
	decisions, err := drainer.DrainDecisions(ctx)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "drain decisions: %v", err)
	}
	out := make([]*nibexecutorv1.Decision, 0, len(decisions))
	for _, decision := range decisions {
		out = append(out, &nibexecutorv1.Decision{
			Id:               decision.ID,
			Prompt:           strings.ToValidUTF8(decision.Prompt, "\uFFFD"),
			AnswerJson:       append([]byte(nil), decision.Answer...),
			Target:           decision.Target,
			SourceKind:       decision.SourceKind,
			SourceClientName: decision.SourceClientName,
		})
	}
	return &nibexecutorv1.DrainDecisionsResponse{Decisions: out}, nil
}

func (h *runtimeHandler) RegisterSession(ctx context.Context, req *nibexecutorv1.RegisterSessionRequest) (*nibexecutorv1.RegisterSessionResponse, error) {
	if h.rt == nil || h.rt.Sessions() == nil {
		return nil, unavailable("session manager")
	}
	registrar, ok := h.rt.Sessions().(executor.SessionRegistrar)
	if !ok {
		return &nibexecutorv1.RegisterSessionResponse{
			Accepted: false,
			Reason:   strings.ToValidUTF8("runtime session manager does not accept registrations", "\uFFFD"),
		}, nil
	}
	session := req.GetSession()
	registration := executor.SessionRegistration{
		Role:                session.GetRole(),
		SessionID:           session.GetSessionId(),
		SupportsSessionFork: session.GetSupportsSessionFork(),
		HarnessName:         session.GetHarnessName(),
		RecordJSON:          append([]byte(nil), session.GetRecordJson()...),
	}
	if err := registrar.RegisterSession(ctx, registration); err != nil {
		return nil, status.Errorf(codes.Internal, "register session: %v", err)
	}
	return &nibexecutorv1.RegisterSessionResponse{Accepted: true}, nil
}

func (h *runtimeHandler) PrepareHostHelper(
	ctx context.Context,
	req *nibexecutorv1.PrepareHostHelperRequest,
) (*nibexecutorv1.PrepareHostHelperResponse, error) {
	if h.rt == nil {
		return nil, unavailable("host helper runtime")
	}
	helperRuntime, ok := h.rt.(executor.HostHelperRuntime)
	if !ok {
		return nil, unavailable("host helper runtime")
	}
	result, err := helperRuntime.PrepareHostHelper(ctx, executor.HostHelperRequest{
		Helper:      req.GetHelper(),
		SecretName:  req.GetSecretName(),
		SecretScope: req.GetSecretScope(),
		Parameters:  cloneStringMap(req.GetParameters()),
	})
	if err != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "prepare host helper: %v", err)
	}
	return &nibexecutorv1.PrepareHostHelperResponse{Env: append([]string(nil), result.Env...)}, nil
}

func cloneStringMap(input map[string]string) map[string]string {
	if len(input) == 0 {
		return nil
	}
	out := make(map[string]string, len(input))
	for key, value := range input {
		out[key] = value
	}
	return out
}

func (h *runtimeHandler) WatchPause(_ *nibexecutorv1.WatchPauseRequest, stream nibexecutorv1.RuntimeService_WatchPauseServer) error {
	if h.rt == nil {
		return unavailable("pause signal")
	}
	pause := h.rt.PauseRequested()
	if pause == nil {
		return unavailable("pause signal")
	}
	select {
	case <-pause:
		return stream.Send(&nibexecutorv1.PauseEvent{
			Paused: true,
			Reason: strings.ToValidUTF8("cooperative pause requested", "\uFFFD"),
		})
	case <-stream.Context().Done():
		return nil
	case <-h.stopCh:
		return nil
	}
}

func unavailable(capability string) error {
	return status.Errorf(codes.Unavailable, "%s is not available for this execution", capability)
}
