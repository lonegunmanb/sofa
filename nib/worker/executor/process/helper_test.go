package process

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"

	"github.com/lonegunmanb/sofa/nib/model"
	nibexecutorv1 "github.com/lonegunmanb/sofa/nib/pkg/nibexecutor/v1"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

const (
	helperEnv            = "GO_WANT_NIB_EXECUTOR_HELPER"
	helperExecutorsEnv   = "NIB_HELPER_EXECUTORS"
	helperHandshakeEnv   = "NIB_HELPER_HANDSHAKE"
	helperCrashDelayEnv  = "NIB_HELPER_CRASH_DELAY"
	helperStartDelayEnv  = "NIB_HELPER_START_DELAY"
	helperRPCLogEnv      = "NIB_HELPER_RPC_LOG"
	helperInteractEnv    = "NIB_HELPER_INTERACT"
	helperPIDFileEnv     = "NIB_HELPER_PIDFILE"
	helperWorkerExecutor = "sofa.worker.v1"
)

type helperPayload struct {
	Mode            string              `json:"mode"`
	RegisterDelayMs int                 `json:"register_delay_ms,omitempty"`
	OutcomeDigest   string              `json:"outcome_digest"`
	CheckpointData  string              `json:"checkpoint_data"`
	CheckpointKey   string              `json:"checkpoint_key"`
	EventType       string              `json:"event_type"`
	ArtifactKey     string              `json:"artifact_key"`
	ArtifactData    string              `json:"artifact_data"`
	DecisionID      string              `json:"decision_id"`
	DecisionAnswer  string              `json:"decision_answer"`
	ArtifactRefs    []model.ArtifactRef `json:"artifact_refs"`
	StatusReport    *helperStatusReport `json:"status_report,omitempty"`
}

func TestExecutorHelperProcess(t *testing.T) {
	if os.Getenv(helperEnv) != "1" {
		return
	}
	os.Exit(runHelperProcess())
}

func runHelperProcess() int {
	if pidFile := os.Getenv(helperPIDFileEnv); pidFile != "" {
		_ = os.WriteFile(pidFile, []byte(strconv.Itoa(os.Getpid())), 0o600)
	}
	if delay := parseHelperDuration(helperStartDelayEnv); delay > 0 {
		time.Sleep(delay)
	}
	listener, cleanup, err := listenHelperEndpoint(os.Getenv("NIB_EXECUTOR_ENDPOINT"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "helper listen: %v\n", err)
		return 1
	}
	defer cleanup()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	server := grpc.NewServer()
	executors := []string{helperWorkerExecutor}
	if raw, ok := os.LookupEnv(helperExecutorsEnv); ok {
		executors = splitHelperCSV(raw)
	}
	registerHelperPlugin(server, &helperPluginServer{
		executors:     executors,
		handshakeMode: os.Getenv(helperHandshakeEnv),
		rpcLog:        os.Getenv(helperRPCLogEnv),
		interactMode:  os.Getenv(helperInteractEnv),
		crashDelay:    parseHelperDuration(helperCrashDelayEnv),
	})
	serveErr := make(chan error, 1)
	go func() { serveErr <- server.Serve(listener) }()
	select {
	case <-ctx.Done():
		shutdownHelperServer(server)
		return 0
	case err := <-serveErr:
		if err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			fmt.Fprintf(os.Stderr, "helper serve: %v\n", err)
			return 1
		}
		return 0
	}
}

func parseHelperDuration(envKey string) time.Duration {
	raw := strings.TrimSpace(os.Getenv(envKey))
	if raw == "" {
		return 0
	}
	parsed, err := time.ParseDuration(raw)
	if err != nil {
		return 0
	}
	return parsed
}

func splitHelperCSV(raw string) []string {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		trimmed := strings.TrimSpace(part)
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func listenHelperEndpoint(endpoint string) (net.Listener, func(), error) {
	network, address, err := parseTestEndpoint(endpoint)
	if err != nil {
		return nil, nil, err
	}
	var lc net.ListenConfig
	listener, err := lc.Listen(context.Background(), network, address)
	if err != nil {
		return nil, nil, err
	}
	if network == "unix" {
		if err := os.Chmod(address, 0o600); err != nil {
			_ = listener.Close()
			return nil, nil, err
		}
		return listener, func() { _ = listener.Close(); _ = os.Remove(address) }, nil
	}
	return listener, func() { _ = listener.Close() }, nil
}

func shutdownHelperServer(server *grpc.Server) {
	done := make(chan struct{})
	go func() {
		server.GracefulStop()
		close(done)
	}()
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		server.Stop()
	}
}

type helperExecution struct {
	taskID    string
	leaseID   string
	cancel    context.CancelFunc
	pauseCh   chan struct{}
	pauseOnce sync.Once
	rtConn    *grpc.ClientConn
	rtClient  nibexecutorv1.RuntimeServiceClient
	rtMu      sync.Mutex
	rtClosed  bool
}

func (e *helperExecution) emit(eventType string, payload []byte) error {
	e.rtMu.Lock()
	defer e.rtMu.Unlock()
	if e.rtClosed || e.rtClient == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := e.rtClient.EmitEvent(ctx, &nibexecutorv1.EmitEventRequest{
		Type:              eventType,
		Payload:           payload,
		CreatedAtUnixNano: time.Now().UnixNano(),
	})
	return err
}

func (e *helperExecution) closeRuntime() {
	e.rtMu.Lock()
	e.rtClosed = true
	conn := e.rtConn
	e.rtMu.Unlock()
	if conn != nil {
		_ = conn.Close()
	}
}

type helperStatusReport struct {
	TaskID      string            `json:"task_id,omitempty"`
	Generation  uint64            `json:"generation,omitempty"`
	Attempt     uint64            `json:"attempt,omitempty"`
	Ready       bool              `json:"ready"`
	Message     string            `json:"message,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

type helperPluginServer struct {
	nibexecutorv1.UnimplementedExecutorPluginServer
	executors     []string
	handshakeMode string
	rpcLog        string
	interactMode  string
	crashDelay    time.Duration
	mu            sync.Mutex
	active        []*helperExecution
}

func (s *helperPluginServer) Handshake(ctx context.Context, req *nibexecutorv1.HandshakeRequest) (*nibexecutorv1.HandshakeResponse, error) {
	if err := s.recordRPC(helperRPC{Version: req.GetProtocolVersion()}); err != nil {
		return nil, err
	}
	switch s.handshakeMode {
	case "non-retryable":
		return nil, status.Error(codes.PermissionDenied, "handshake denied")
	case "zero", "version", "mirror":
		version := map[string]uint32{"zero": 0, "version": 3, "mirror": req.GetProtocolVersion()}[s.handshakeMode]
		return &nibexecutorv1.HandshakeResponse{PluginName: "helper-plugin", PluginVersion: "test", ProtocolVersion: version, SupportedExecutors: s.executors}, nil
	case "error":
		return nil, status.Error(codes.FailedPrecondition, "simulated handshake failure")
	case "v1-only":
		if req.GetProtocolVersion() != 1 {
			return nil, status.Error(codes.FailedPrecondition, "protocol v1 only")
		}
		return &nibexecutorv1.HandshakeResponse{PluginName: "helper-plugin", PluginVersion: "test", ProtocolVersion: 1, SupportedExecutors: append([]string(nil), s.executors...)}, nil
	case "crash":
		os.Exit(3)
		return nil, nil
	case "hang":
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if s.crashDelay > 0 {
		go func() {
			time.Sleep(s.crashDelay)
			os.Exit(2)
		}()
	}
	return &nibexecutorv1.HandshakeResponse{
		PluginName:         "helper-plugin",
		PluginVersion:      "test",
		ProtocolVersion:    ProtocolVersion,
		SupportedExecutors: append([]string(nil), s.executors...),
	}, nil
}

func (s *helperPluginServer) supports(name string) bool {
	for _, candidate := range s.executors {
		if candidate == name {
			return true
		}
	}
	return false
}

func (s *helperPluginServer) register(execution *helperExecution) {
	s.mu.Lock()
	s.active = append(s.active, execution)
	s.mu.Unlock()
}

func (s *helperPluginServer) unregister(target *helperExecution) {
	s.mu.Lock()
	for index, execution := range s.active {
		if execution == target {
			s.active = append(s.active[:index], s.active[index+1:]...)
			break
		}
	}
	s.mu.Unlock()
}

func (s *helperPluginServer) findActive(taskID, leaseID string) *helperExecution {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, execution := range s.active {
		if taskID != "" && execution.taskID != taskID {
			continue
		}
		if leaseID != "" && execution.leaseID != leaseID {
			continue
		}
		return execution
	}
	return nil
}

func (s *helperPluginServer) Cancel(_ context.Context, req *nibexecutorv1.CancelRequest) (*nibexecutorv1.CancelResponse, error) {
	execution := s.findActive(req.GetTaskId(), req.GetLeaseId())
	if execution == nil {
		return &nibexecutorv1.CancelResponse{Accepted: false, Reason: "no active execution"}, nil
	}
	_ = execution.emit("canceled", []byte(`{"reason":"cancel"}`))
	execution.cancel()
	return &nibexecutorv1.CancelResponse{Accepted: true}, nil
}

func (s *helperPluginServer) Pause(_ context.Context, req *nibexecutorv1.PauseRequest) (*nibexecutorv1.PauseResponse, error) {
	execution := s.findActive(req.GetTaskId(), req.GetLeaseId())
	if execution == nil {
		return &nibexecutorv1.PauseResponse{Accepted: false, Reason: "no active execution"}, nil
	}
	_ = execution.emit("paused", []byte(`{"reason":"pause"}`))
	execution.pauseOnce.Do(func() { close(execution.pauseCh) })
	return &nibexecutorv1.PauseResponse{Accepted: true}, nil
}

func (s *helperPluginServer) Execute(req *nibexecutorv1.ExecuteRequest, stream nibexecutorv1.ExecutorPlugin_ExecuteServer) error {
	spec, payload, err := decodeHelperExecute(req)
	if err != nil {
		return err
	}
	if !s.supports(spec.Executor) {
		return status.Errorf(codes.InvalidArgument, "unsupported executor %q", spec.Executor)
	}
	ctx, cancel := context.WithCancel(stream.Context())
	defer cancel()
	if payload.RegisterDelayMs > 0 {
		timer := time.NewTimer(time.Duration(payload.RegisterDelayMs) * time.Millisecond)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return status.Error(codes.Canceled, "execution canceled before registration")
		}
	}
	conn, err := dialProtoEndpoint(req.GetRuntimeEndpoint())
	if err != nil {
		return status.Errorf(codes.Unavailable, "dial runtime: %v", err)
	}
	execution := &helperExecution{
		taskID:   req.GetTask().GetTaskId(),
		leaseID:  req.GetTask().GetLeaseId(),
		cancel:   cancel,
		pauseCh:  make(chan struct{}),
		rtConn:   conn,
		rtClient: nibexecutorv1.NewRuntimeServiceClient(conn),
	}
	s.register(execution)
	defer func() {
		s.unregister(execution)
		execution.closeRuntime()
	}()
	return s.runMode(ctx, execution, req.GetTask(), payload, stream)
}

func (s *helperPluginServer) runMode(
	ctx context.Context,
	execution *helperExecution,
	task *nibexecutorv1.AssignedTask,
	payload helperPayload,
	stream nibexecutorv1.ExecutorPlugin_ExecuteServer,
) error {
	switch payload.Mode {
	case "", "ok":
		return sendHelperOutcome(stream, task, payload, model.TaskStatusSucceeded)
	case "failed":
		return sendHelperOutcome(stream, task, payload, model.TaskStatusFailed)
	case "reverse":
		return runHelperReverse(ctx, execution, task, payload, stream)
	case "status_report":
		return runHelperStatusReport(task, payload, stream)
	case "block":
		return runHelperBlock(ctx, execution, task, payload, stream)
	case "pause_then_succeed":
		return runHelperPauseThenSucceed(ctx, execution, task, payload, stream)
	case "no_outcome":
		return nil
	case "fail_rpc":
		return status.Error(codes.Internal, "simulated plugin failure")
	case "crash":
		os.Exit(3)
		return nil
	default:
		return status.Errorf(codes.InvalidArgument, "unknown helper mode %q", payload.Mode)
	}
}

func runHelperBlock(
	ctx context.Context,
	execution *helperExecution,
	task *nibexecutorv1.AssignedTask,
	payload helperPayload,
	stream nibexecutorv1.ExecutorPlugin_ExecuteServer,
) error {
	if err := execution.emit("started", []byte(`{"mode":"block"}`)); err != nil {
		return status.Errorf(codes.Internal, "emit started: %v", err)
	}
	<-ctx.Done()
	_ = sendHelperOutcome(stream, task, payload, model.TaskStatusCanceled)
	return nil
}

func runHelperPauseThenSucceed(
	ctx context.Context,
	execution *helperExecution,
	task *nibexecutorv1.AssignedTask,
	payload helperPayload,
	stream nibexecutorv1.ExecutorPlugin_ExecuteServer,
) error {
	if err := execution.emit("started", []byte(`{"mode":"pause_then_succeed"}`)); err != nil {
		return status.Errorf(codes.Internal, "emit started: %v", err)
	}
	select {
	case <-execution.pauseCh:
		return sendHelperOutcome(stream, task, payload, model.TaskStatusSucceeded)
	case <-ctx.Done():
		return sendHelperOutcome(stream, task, payload, model.TaskStatusCanceled)
	}
}

func runHelperReverse(
	ctx context.Context,
	execution *helperExecution,
	task *nibexecutorv1.AssignedTask,
	payload helperPayload,
	stream nibexecutorv1.ExecutorPlugin_ExecuteServer,
) error {
	describe, err := execution.rtClient.Describe(ctx, &nibexecutorv1.DescribeRuntimeRequest{})
	if err != nil {
		return status.Errorf(codes.Internal, "describe runtime: %v", err)
	}
	capabilities := describe.GetCapabilities()
	if capabilities.GetCheckpoints() {
		if _, err := execution.rtClient.SaveCheckpoint(ctx, &nibexecutorv1.SaveCheckpointRequest{
			Seq:             0,
			OutcomeDigest:   "checkpoint-digest",
			BlobKey:         payload.CheckpointKey,
			Data:            []byte(payload.CheckpointData),
			SavedAtUnixNano: time.Now().UnixNano(),
		}); err != nil {
			return status.Errorf(codes.Internal, "save checkpoint: %v", err)
		}
	}
	if capabilities.GetEvents() {
		eventType := payload.EventType
		if eventType == "" {
			eventType = "helper.reverse"
		}
		if err := execution.emit(eventType, []byte(`{"stage":"reverse"}`)); err != nil {
			return status.Errorf(codes.Internal, "emit reverse event: %v", err)
		}
		if err := execution.emit("helper.spec", task.GetSpecJson()); err != nil {
			return status.Errorf(codes.Internal, "emit spec event: %v", err)
		}
		envPayload, err := json.Marshal(map[string]string{"secret": os.Getenv("SOFA_RAW_SECRET_TEST")})
		if err != nil {
			return status.Errorf(codes.Internal, "encode env event: %v", err)
		}
		if err := execution.emit("helper.env", envPayload); err != nil {
			return status.Errorf(codes.Internal, "emit env event: %v", err)
		}
	}
	if capabilities.GetArtifacts() {
		if err := helperArtifactRoundTrip(ctx, execution.rtClient, payload); err != nil {
			return status.Errorf(codes.Internal, "artifact roundtrip: %v", err)
		}
	}
	if capabilities.GetDecisions() && payload.DecisionID != "" {
		if _, err := execution.rtClient.AnswerDecision(ctx, &nibexecutorv1.AnswerDecisionRequest{
			Id:         payload.DecisionID,
			Prompt:     "helper decision",
			AnswerJson: []byte(payload.DecisionAnswer),
		}); err != nil {
			return status.Errorf(codes.Internal, "answer decision: %v", err)
		}
	}
	return sendHelperOutcome(stream, task, payload, model.TaskStatusSucceeded)
}

func helperArtifactRoundTrip(ctx context.Context, client nibexecutorv1.RuntimeServiceClient, payload helperPayload) error {
	key := payload.ArtifactKey
	if key == "" {
		key = "helper/artifact.bin"
	}
	data := []byte(payload.ArtifactData)
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	upload, err := client.PutArtifact(ctx)
	if err != nil {
		return err
	}
	if err := upload.Send(&nibexecutorv1.PutArtifactRequest{
		Key:            key,
		ExpectedSha256: digest,
		SizeBytes:      int64(len(data)),
	}); err != nil {
		return err
	}
	for offset := 0; offset < len(data); offset += 4 {
		end := offset + 4
		if end > len(data) {
			end = len(data)
		}
		if err := upload.Send(&nibexecutorv1.PutArtifactRequest{Chunk: append([]byte(nil), data[offset:end]...)}); err != nil {
			return err
		}
	}
	putResp, err := upload.CloseAndRecv()
	if err != nil {
		return err
	}
	if putResp.GetKey() != key || putResp.GetSha256() != digest || putResp.GetSizeBytes() != int64(len(data)) {
		return fmt.Errorf("put artifact response mismatch: %+v", putResp)
	}
	download, err := client.GetArtifact(ctx, &nibexecutorv1.GetArtifactRequest{Key: key, ExpectedSha256: digest})
	if err != nil {
		return err
	}
	var downloaded []byte
	metaSeen := false
	for {
		message, recvErr := download.Recv()
		if errors.Is(recvErr, io.EOF) {
			break
		}
		if recvErr != nil {
			return recvErr
		}
		switch kind := message.GetKind().(type) {
		case *nibexecutorv1.GetArtifactResponse_Meta:
			metaSeen = true
			if kind.Meta.GetKey() != key || kind.Meta.GetSha256() != digest || kind.Meta.GetSizeBytes() != int64(len(data)) {
				return fmt.Errorf("get artifact meta mismatch: %+v", kind.Meta)
			}
		case *nibexecutorv1.GetArtifactResponse_Chunk:
			downloaded = append(downloaded, kind.Chunk...)
		}
	}
	if !metaSeen || string(downloaded) != string(data) {
		return fmt.Errorf("get artifact mismatch: meta=%v got %q want %q", metaSeen, downloaded, data)
	}
	return nil
}

func runHelperStatusReport(task *nibexecutorv1.AssignedTask, payload helperPayload, stream nibexecutorv1.ExecutorPlugin_ExecuteServer) error {
	if sr := payload.StatusReport; sr != nil {
		if err := sendHelperStatus(stream, sr); err != nil {
			return err
		}
	}
	// The identity fields are optional. Send a valid follow-up to prove the
	// stream continues after an ignored frame or a callback failure.
	if err := sendHelperStatus(stream, &helperStatusReport{Message: "follow-up"}); err != nil {
		return err
	}
	payload.OutcomeDigest = "reason:" + task.GetLastAttemptReason()
	return sendHelperOutcome(stream, task, payload, model.TaskStatusSucceeded)
}

func sendHelperStatus(stream nibexecutorv1.ExecutorPlugin_ExecuteServer, sr *helperStatusReport) error {
	return stream.Send(&nibexecutorv1.ExecuteEvent{Kind: &nibexecutorv1.ExecuteEvent_StatusReport{
		StatusReport: &nibexecutorv1.StatusReport{
			TaskId: sr.TaskID, Generation: sr.Generation, Attempt: sr.Attempt,
			Ready: sr.Ready, Message: sr.Message, Annotations: sr.Annotations,
		},
	}})
}

func sendHelperOutcome(
	stream nibexecutorv1.ExecutorPlugin_ExecuteServer,
	task *nibexecutorv1.AssignedTask,
	payload helperPayload,
	taskStatus model.TaskStatus,
) error {
	_ = stream.Send(&nibexecutorv1.ExecuteEvent{Kind: &nibexecutorv1.ExecuteEvent_Heartbeat{Heartbeat: &nibexecutorv1.Heartbeat{
		TaskId: task.GetTaskId(), Generation: task.GetGeneration(), Attempt: task.GetAttempt(), Message: "running",
	}}})
	_ = stream.Send(&nibexecutorv1.ExecuteEvent{Kind: &nibexecutorv1.ExecuteEvent_Progress{Progress: &nibexecutorv1.Progress{
		TaskId: task.GetTaskId(), Message: "progress",
	}}})
	digest := payload.OutcomeDigest
	if digest == "" {
		digest = string(taskStatus)
	}
	outcome := &nibexecutorv1.Outcome{
		Status:             string(taskStatus),
		OutcomeDigest:      digest,
		FinishedAtUnixNano: time.Now().UnixNano(),
	}
	for _, ref := range payload.ArtifactRefs {
		outcome.ArtifactRefs = append(outcome.ArtifactRefs, &nibexecutorv1.ArtifactRef{
			Name: ref.Name, BlobKey: ref.BlobKey, Digest: ref.Digest, SizeBytes: ref.SizeBytes,
		})
	}
	return stream.Send(&nibexecutorv1.ExecuteEvent{Kind: &nibexecutorv1.ExecuteEvent_Outcome{Outcome: outcome}})
}

func decodeHelperExecute(req *nibexecutorv1.ExecuteRequest) (model.TaskSpec, helperPayload, error) {
	if req == nil || req.GetTask() == nil {
		return model.TaskSpec{}, helperPayload{}, status.Error(codes.InvalidArgument, "missing task")
	}
	var spec model.TaskSpec
	if err := json.Unmarshal(req.GetTask().GetSpecJson(), &spec); err != nil {
		return model.TaskSpec{}, helperPayload{}, status.Errorf(codes.InvalidArgument, "decode task spec: %v", err)
	}
	payload := helperPayload{Mode: "ok"}
	if len(spec.Payload) > 0 {
		if err := json.Unmarshal(spec.Payload, &payload); err != nil {
			return model.TaskSpec{}, helperPayload{}, status.Errorf(codes.InvalidArgument, "decode helper payload: %v", err)
		}
	}
	return spec, payload, nil
}

func helperPluginConfig(t *testing.T, name string, env map[string]string) PluginConfig {
	t.Helper()
	merged := map[string]string{helperEnv: "1"}
	for key, value := range env {
		merged[key] = value
	}
	return PluginConfig{
		Name:             name,
		Command:          os.Args[0],
		Args:             []string{"-test.run=^TestExecutorHelperProcess$"},
		Env:              merged,
		HandshakeTimeout: 2 * time.Second,
	}
}

func parseTestEndpoint(endpoint string) (string, string, error) {
	switch {
	case strings.HasPrefix(endpoint, "unix://"):
		return "unix", strings.TrimPrefix(endpoint, "unix://"), nil
	case strings.HasPrefix(endpoint, "tcp://"):
		return "tcp", strings.TrimPrefix(endpoint, "tcp://"), nil
	default:
		return "", "", fmt.Errorf("unsupported endpoint %q", endpoint)
	}
}

func dialProtoEndpoint(endpoint string) (*grpc.ClientConn, error) {
	network, address, err := parseTestEndpoint(endpoint)
	if err != nil {
		return nil, err
	}
	dialer := func(ctx context.Context, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, address)
	}
	conn, err := grpc.NewClient(
		"passthrough:///test-endpoint",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(dialer),
	)
	if err != nil {
		return nil, err
	}
	return conn, nil
}

func helperTask(payload helperPayload, executorName string) executor.AssignedTask {
	rawPayload, _ := json.Marshal(payload)
	return executor.AssignedTask{
		TaskID:     "task-1",
		Generation: 2,
		Attempt:    1,
		LeaseID:    "lease-1",
		LeaseKey:   "claim-1",
		ProcessID:  "process-1",
		AppID:      "app-1",
		Spec: model.TaskSpec{
			TaskID:     "task-1",
			Owner:      model.OwnerRef{Namespace: "default", Kind: "Run", ID: "run-1"},
			Executor:   executorName,
			Generation: 2,
			Payload:    rawPayload,
		},
	}
}

func readPIDFile(t *testing.T, path string) int {
	t.Helper()
	var pid int
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(path)
		if err == nil {
			pid, err = strconv.Atoi(strings.TrimSpace(string(raw)))
			if err == nil && pid > 0 {
				return pid
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("pid file %s was not populated", path)
	return 0
}

const helperInteractMethod = "/nib.executor.v1.ExecutorPlugin/Interact"

type helperInteractRequest struct {
	TaskID, LeaseID, InteractionID, Channel, Method string
	PayloadJSON                                     []byte
}

type helperInteractEvent struct {
	InteractionID, EventType string
	PayloadJSON              []byte
	Terminal                 bool
}

type helperRPC struct {
	Version  uint32
	Interact *helperInteractRequest
}

func (s *helperPluginServer) recordRPC(entry helperRPC) error {
	if s.rpcLog == "" {
		return nil
	}
	f, err := os.OpenFile(s.rpcLog, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return status.Error(codes.Internal, err.Error())
	}
	return errors.Join(json.NewEncoder(f).Encode(entry), f.Close())
}

func registerHelperPlugin(server *grpc.Server, helper *helperPluginServer) {
	desc := nibexecutorv1.ExecutorPlugin_ServiceDesc
	streams := []grpc.StreamDesc{{StreamName: "Interact", ServerStreams: true, Handler: helper.serveInteract}}
	for _, stream := range desc.Streams {
		if stream.StreamName != "Interact" {
			streams = append(streams, stream)
		}
	}
	desc.Streams = streams
	server.RegisterService(&desc, helper)
}

// The fixture speaks the blueprint's wire schema before the generated types exist.
func helperInteractMessage(event bool) *dynamicpb.Message {
	name := "InteractRequest"
	fields := []string{"task_id", "lease_id", "interaction_id", "channel", "method", "payload_json"}
	if event {
		name = "InteractEvent"
		fields = []string{"interaction_id", "event_type", "payload_json", "terminal", "error_code", "error_message"}
	}
	msg := &descriptorpb.DescriptorProto{Name: proto.String(name)}
	for i, field := range fields {
		typ := descriptorpb.FieldDescriptorProto_TYPE_STRING
		switch field {
		case "payload_json":
			typ = descriptorpb.FieldDescriptorProto_TYPE_BYTES
		case "terminal":
			typ = descriptorpb.FieldDescriptorProto_TYPE_BOOL
		}
		msg.Field = append(msg.Field, &descriptorpb.FieldDescriptorProto{Name: proto.String(field), Number: proto.Int32(int32(i + 1)), Type: typ.Enum()})
	}
	file, err := protodesc.NewFile(&descriptorpb.FileDescriptorProto{
		Name: proto.String("helper_interact.proto"), Package: proto.String("nib.executor.v1"), Syntax: proto.String("proto3"),
		MessageType: []*descriptorpb.DescriptorProto{msg},
	}, nil)
	if err != nil {
		panic(err)
	}
	return dynamicpb.NewMessage(file.Messages().Get(0))
}

func helperField(m *dynamicpb.Message, n protoreflect.FieldNumber) protoreflect.FieldDescriptor {
	return m.Descriptor().Fields().ByNumber(n)
}

func (s *helperPluginServer) serveInteract(_ any, stream grpc.ServerStream) error {
	msg := helperInteractMessage(false)
	if err := stream.RecvMsg(msg); err != nil {
		return err
	}
	req := helperInteractRequest{
		TaskID: msg.Get(helperField(msg, 1)).String(), LeaseID: msg.Get(helperField(msg, 2)).String(),
		InteractionID: msg.Get(helperField(msg, 3)).String(), Channel: msg.Get(helperField(msg, 4)).String(),
		Method: msg.Get(helperField(msg, 5)).String(), PayloadJSON: msg.Get(helperField(msg, 6)).Bytes(),
	}
	if err := s.recordRPC(helperRPC{Interact: &req}); err != nil {
		return err
	}
	if s.interactMode != "stream" {
		return status.Error(codes.Unimplemented, "helper does not implement Interact")
	}
	for _, event := range []helperInteractEvent{
		{EventType: "delta", PayloadJSON: []byte(`{"text":"chunk α"}`)},
		{EventType: "completed", PayloadJSON: []byte(`{"count":1}`), Terminal: true},
	} {
		frame := helperInteractMessage(true)
		frame.Set(helperField(frame, 1), protoreflect.ValueOfString(req.InteractionID))
		frame.Set(helperField(frame, 2), protoreflect.ValueOfString(event.EventType))
		frame.Set(helperField(frame, 3), protoreflect.ValueOfBytes(event.PayloadJSON))
		frame.Set(helperField(frame, 4), protoreflect.ValueOfBool(event.Terminal))
		if err := stream.SendMsg(frame); err != nil {
			return err
		}
	}
	return nil
}
