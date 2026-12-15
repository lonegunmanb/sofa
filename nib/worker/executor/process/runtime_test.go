package process

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	nibexecutorv1 "github.com/lonegunmanb/sofa/pkg/nibexecutor/v1"
)

type fakeSandboxCapability struct {
	endpoint string
}

func (f fakeSandboxCapability) Endpoint() string { return f.endpoint }

type fakeLLMProxyCapability struct {
	socket          string
	containerSocket string
	virtualToken    string
	upstream        string
	env             []string
}

func (f fakeLLMProxyCapability) SocketPath() string          { return f.socket }
func (f fakeLLMProxyCapability) ContainerSocketPath() string { return f.containerSocket }
func (f fakeLLMProxyCapability) VirtualToken() string        { return f.virtualToken }
func (f fakeLLMProxyCapability) PrimaryUpstreamHost() string { return f.upstream }
func (f fakeLLMProxyCapability) ContainerEnv() []string      { return append([]string(nil), f.env...) }

type fakeSecretAccess struct {
	raw string
}

func (f fakeSecretAccess) ValuesForScope(string) map[string]string {
	return map[string]string{"secret": f.raw}
}
func (f fakeSecretAccess) Scrub(value string) string { return value }
func (f fakeSecretAccess) ScrubStreamChunk(raw []byte) (string, []byte) {
	return string(raw), nil
}

type fakeRuntime struct {
	sandboxes   executor.SandboxManager
	proxy       executor.LLMProxyManager
	sessions    executor.SessionManager
	artifacts   executor.ArtifactStore
	checkpoints executor.CheckpointStore
	events      executor.EventSink
	decisions   executor.DecisionClient
	pause       <-chan struct{}
	rawSecret   string
}

func (f *fakeRuntime) Sandboxes() executor.SandboxManager    { return f.sandboxes }
func (f *fakeRuntime) LLMProxy() executor.LLMProxyManager    { return f.proxy }
func (f *fakeRuntime) Sessions() executor.SessionManager     { return f.sessions }
func (f *fakeRuntime) Artifacts() executor.ArtifactStore     { return f.artifacts }
func (f *fakeRuntime) Checkpoints() executor.CheckpointStore { return f.checkpoints }
func (f *fakeRuntime) Events() executor.EventSink            { return f.events }
func (f *fakeRuntime) Decisions() executor.DecisionClient    { return f.decisions }
func (f *fakeRuntime) PauseRequested() <-chan struct{}       { return f.pause }
func (f *fakeRuntime) Secrets() executor.SecretAccess        { return fakeSecretAccess{raw: f.rawSecret} }

type fakeCheckpointStore struct {
	mu      sync.Mutex
	saved   []executor.Checkpoint
	nextSeq uint64
}

func (s *fakeCheckpointStore) Save(_ context.Context, checkpoint executor.Checkpoint) (uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextSeq++
	s.saved = append(s.saved, checkpoint)
	return s.nextSeq, nil
}

func (s *fakeCheckpointStore) snapshots() []executor.Checkpoint {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]executor.Checkpoint(nil), s.saved...)
}

type fakeEventSink struct {
	mu     sync.Mutex
	events []executor.Event
	notify chan string
}

func (s *fakeEventSink) Emit(_ context.Context, event executor.Event) error {
	copied := event
	copied.Payload = append(json.RawMessage(nil), event.Payload...)
	s.mu.Lock()
	s.events = append(s.events, copied)
	notify := s.notify
	s.mu.Unlock()
	if notify != nil {
		select {
		case notify <- event.Type:
		default:
		}
	}
	return nil
}

func (s *fakeEventSink) snapshots() []executor.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]executor.Event(nil), s.events...)
}

type fakeDecisionClient struct {
	mu        sync.Mutex
	decisions []executor.Decision
}

func (c *fakeDecisionClient) Answer(_ context.Context, decision executor.Decision) error {
	copied := decision
	copied.Answer = append(json.RawMessage(nil), decision.Answer...)
	c.mu.Lock()
	c.decisions = append(c.decisions, copied)
	c.mu.Unlock()
	return nil
}

func (c *fakeDecisionClient) snapshots() []executor.Decision {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]executor.Decision(nil), c.decisions...)
}

type fakeArtifactStore struct {
	mu      sync.Mutex
	objects map[string][]byte
	metas   map[string]blob.ObjectMeta
}

func newFakeArtifactStore() *fakeArtifactStore {
	return &fakeArtifactStore{
		objects: make(map[string][]byte),
		metas:   make(map[string]blob.ObjectMeta),
	}
}

func (s *fakeArtifactStore) Put(_ context.Context, key string, reader io.Reader, expectedSHA256 string) (blob.ObjectMeta, error) {
	data, err := io.ReadAll(reader)
	if err != nil {
		return blob.ObjectMeta{}, err
	}
	digest := sha256Hex(data)
	if expectedSHA256 != "" && expectedSHA256 != digest {
		return blob.ObjectMeta{}, blob.ErrDigestMismatch
	}
	meta := blob.ObjectMeta{Key: key, SHA256: digest, SizeBytes: int64(len(data))}
	s.mu.Lock()
	s.objects[key] = append([]byte(nil), data...)
	s.metas[key] = meta
	s.mu.Unlock()
	return meta, nil
}

func (s *fakeArtifactStore) Get(_ context.Context, key string, expectedSHA256 string) (io.ReadCloser, blob.ObjectMeta, error) {
	s.mu.Lock()
	data, ok := s.objects[key]
	meta := s.metas[key]
	s.mu.Unlock()
	if !ok {
		return nil, blob.ObjectMeta{}, blob.ErrNotFound
	}
	if expectedSHA256 != "" && expectedSHA256 != meta.SHA256 {
		return nil, blob.ObjectMeta{}, blob.ErrDigestMismatch
	}
	return io.NopCloser(bytes.NewReader(append([]byte(nil), data...))), meta, nil
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func runtimeTestTask() executor.AssignedTask {
	return executor.AssignedTask{
		TaskID:     "task-runtime",
		Generation: 3,
		Attempt:    2,
		LeaseID:    "lease-runtime",
		LeaseKey:   "claim-runtime",
		Spec: model.TaskSpec{
			TaskID:     "task-runtime",
			Owner:      model.OwnerRef{Namespace: "default", Kind: "Run", ID: "run-runtime"},
			Executor:   "sofa.worker.v1",
			Generation: 3,
			SecretRefs: []model.SecretRef{{
				Name: "api-key", Source: "OPENAI_API_KEY", Scope: model.SecretScopeLLMProxy,
			}},
		},
	}
}

func TestRuntimeServiceDescribeAndReverseOperations(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	pause := make(chan struct{})
	checkpoints := &fakeCheckpointStore{}
	events := &fakeEventSink{}
	decisions := &fakeDecisionClient{}
	artifacts := newFakeArtifactStore()
	rt := &fakeRuntime{
		sandboxes:   fakeSandboxCapability{endpoint: "unix:///tmp/sandbox.sock"},
		proxy:       fakeLLMProxyCapability{socket: "/tmp/llm-proxy.sock", containerSocket: "/.nib/llm-proxy.sock", virtualToken: "vir-ephemeral", upstream: "api.openai.com", env: []string{"LLM_PROXY=/.nib/llm-proxy.sock"}},
		sessions:    fakeSandboxCapability{endpoint: "unix:///tmp/session.sock"},
		artifacts:   artifacts,
		checkpoints: checkpoints,
		events:      events,
		decisions:   decisions,
		pause:       pause,
		rawSecret:   "raw-host-secret-value",
	}
	server, err := startRuntimeServer(ctx, runtimeTestTask(), rt, t.TempDir())
	require.NoError(t, err)
	defer server.stop()

	conn, err := dialProtoEndpoint(server.endpoint)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	client := nibexecutorv1.NewRuntimeServiceClient(conn)

	describe, err := client.Describe(ctx, &nibexecutorv1.DescribeRuntimeRequest{})
	require.NoError(t, err)
	assert.Equal(t, "task-runtime", describe.GetTaskId())
	assert.Equal(t, "lease-runtime", describe.GetLeaseId())
	capabilities := describe.GetCapabilities()
	require.NotNil(t, capabilities)
	assert.True(t, capabilities.GetSandboxes().GetAvailable())
	assert.Equal(t, "unix:///tmp/sandbox.sock", capabilities.GetSandboxes().GetEndpoint())
	assert.True(t, capabilities.GetLlmProxy().GetAvailable())
	assert.Equal(t, "/tmp/llm-proxy.sock", capabilities.GetLlmProxy().GetSocketPath())
	assert.Equal(t, "/.nib/llm-proxy.sock", capabilities.GetLlmProxy().GetContainerSocketPath())
	assert.Equal(t, "vir-ephemeral", capabilities.GetLlmProxy().GetVirtualToken())
	assert.Equal(t, "api.openai.com", capabilities.GetLlmProxy().GetPrimaryUpstreamHost())
	assert.Equal(t, []string{"LLM_PROXY=/.nib/llm-proxy.sock"}, capabilities.GetLlmProxy().GetEnv())
	assert.True(t, capabilities.GetSessions().GetAvailable())
	assert.True(t, capabilities.GetArtifacts())
	assert.True(t, capabilities.GetCheckpoints())
	assert.True(t, capabilities.GetEvents())
	assert.True(t, capabilities.GetDecisions())
	assert.True(t, capabilities.GetPause())
	assert.NotContains(t, describe.String(), "raw-host-secret-value")

	savedAt := time.Date(2026, 7, 1, 1, 2, 3, 0, time.UTC)
	checkpointResp, err := client.SaveCheckpoint(ctx, &nibexecutorv1.SaveCheckpointRequest{
		OutcomeDigest:   "checkpoint-digest",
		BlobKey:         "checkpoint-key",
		Data:            []byte("checkpoint-data"),
		SavedAtUnixNano: savedAt.UnixNano(),
	})
	require.NoError(t, err)
	assert.Equal(t, uint64(1), checkpointResp.GetSeq())
	saved := checkpoints.snapshots()
	require.Len(t, saved, 1)
	assert.Equal(t, "checkpoint-digest", saved[0].OutcomeDigest)
	assert.Equal(t, "checkpoint-key", saved[0].BlobKey)
	assert.Equal(t, []byte("checkpoint-data"), saved[0].Data)
	assert.Equal(t, savedAt, saved[0].SavedAt)

	_, err = client.EmitEvent(ctx, &nibexecutorv1.EmitEventRequest{
		Type:              "progress",
		Payload:           []byte(`{"step":1}`),
		CreatedAtUnixNano: savedAt.UnixNano(),
	})
	require.NoError(t, err)
	emitted := events.snapshots()
	require.Len(t, emitted, 1)
	assert.Equal(t, "progress", emitted[0].Type)
	assert.JSONEq(t, `{"step":1}`, string(emitted[0].Payload))
	assert.Equal(t, savedAt, emitted[0].CreatedAt)

	artifactData := []byte("hello-artifact-data")
	artifactDigest := sha256Hex(artifactData)
	upload, err := client.PutArtifact(ctx)
	require.NoError(t, err)
	require.NoError(t, upload.Send(&nibexecutorv1.PutArtifactRequest{
		Key: "artifacts/hello.txt", ExpectedSha256: artifactDigest, SizeBytes: int64(len(artifactData)),
	}))
	require.NoError(t, upload.Send(&nibexecutorv1.PutArtifactRequest{Chunk: artifactData[:6]}))
	require.NoError(t, upload.Send(&nibexecutorv1.PutArtifactRequest{Chunk: artifactData[6:]}))
	putResp, err := upload.CloseAndRecv()
	require.NoError(t, err)
	assert.Equal(t, "artifacts/hello.txt", putResp.GetKey())
	assert.Equal(t, artifactDigest, putResp.GetSha256())
	assert.Equal(t, int64(len(artifactData)), putResp.GetSizeBytes())

	download, err := client.GetArtifact(ctx, &nibexecutorv1.GetArtifactRequest{Key: "artifacts/hello.txt", ExpectedSha256: artifactDigest})
	require.NoError(t, err)
	var downloaded []byte
	var metaSeen bool
	for {
		message, recvErr := download.Recv()
		if errors.Is(recvErr, io.EOF) {
			break
		}
		require.NoError(t, recvErr)
		switch kind := message.GetKind().(type) {
		case *nibexecutorv1.GetArtifactResponse_Meta:
			metaSeen = true
			assert.Equal(t, artifactDigest, kind.Meta.GetSha256())
		case *nibexecutorv1.GetArtifactResponse_Chunk:
			downloaded = append(downloaded, kind.Chunk...)
		}
	}
	assert.True(t, metaSeen)
	assert.Equal(t, artifactData, downloaded)

	_, err = client.AnswerDecision(ctx, &nibexecutorv1.AnswerDecisionRequest{
		Id: "decision-1", Prompt: "approve?", AnswerJson: []byte(`{"choice":"yes"}`),
	})
	require.NoError(t, err)
	answered := decisions.snapshots()
	require.Len(t, answered, 1)
	assert.Equal(t, "decision-1", answered[0].ID)
	assert.JSONEq(t, `{"choice":"yes"}`, string(answered[0].Answer))

	watchStream, err := client.WatchPause(ctx, &nibexecutorv1.WatchPauseRequest{TaskId: "task-runtime", LeaseId: "lease-runtime"})
	require.NoError(t, err)
	close(pause)
	pauseEvent, err := watchStream.Recv()
	require.NoError(t, err)
	assert.True(t, pauseEvent.GetPaused())
}

func TestRuntimeServiceUnavailableWithoutRuntimeCapabilities(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	server, err := startRuntimeServer(ctx, runtimeTestTask(), nil, t.TempDir())
	require.NoError(t, err)
	defer server.stop()

	conn, err := dialProtoEndpoint(server.endpoint)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	client := nibexecutorv1.NewRuntimeServiceClient(conn)

	describe, err := client.Describe(ctx, &nibexecutorv1.DescribeRuntimeRequest{})
	require.NoError(t, err)
	assert.False(t, describe.GetCapabilities().GetArtifacts())
	assert.False(t, describe.GetCapabilities().GetPause())

	_, err = client.SaveCheckpoint(ctx, &nibexecutorv1.SaveCheckpointRequest{Seq: 0})
	assert.Equal(t, codes.Unavailable, status.Code(err))
	_, err = client.EmitEvent(ctx, &nibexecutorv1.EmitEventRequest{Type: "event"})
	assert.Equal(t, codes.Unavailable, status.Code(err))
	_, err = client.AnswerDecision(ctx, &nibexecutorv1.AnswerDecisionRequest{Id: "d1"})
	assert.Equal(t, codes.Unavailable, status.Code(err))

	upload, err := client.PutArtifact(ctx)
	require.NoError(t, err)
	require.NoError(t, upload.Send(&nibexecutorv1.PutArtifactRequest{Key: "artifact"}))
	_, err = upload.CloseAndRecv()
	assert.Equal(t, codes.Unavailable, status.Code(err))

	download, err := client.GetArtifact(ctx, &nibexecutorv1.GetArtifactRequest{Key: "artifact"})
	require.NoError(t, err)
	_, err = download.Recv()
	assert.Equal(t, codes.Unavailable, status.Code(err))

	watch, err := client.WatchPause(ctx, &nibexecutorv1.WatchPauseRequest{TaskId: "task-runtime"})
	require.NoError(t, err)
	_, err = watch.Recv()
	assert.Equal(t, codes.Unavailable, status.Code(err))
}

func TestRuntimeServiceRejectsArtifactSizeMismatch(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rt := &fakeRuntime{artifacts: newFakeArtifactStore()}
	server, err := startRuntimeServer(ctx, runtimeTestTask(), rt, t.TempDir())
	require.NoError(t, err)
	defer server.stop()

	conn, err := dialProtoEndpoint(server.endpoint)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	upload, err := nibexecutorv1.NewRuntimeServiceClient(conn).PutArtifact(ctx)
	require.NoError(t, err)
	require.NoError(t, upload.Send(&nibexecutorv1.PutArtifactRequest{Key: "artifacts/truncated.bin", SizeBytes: 10}))
	require.NoError(t, upload.Send(&nibexecutorv1.PutArtifactRequest{Chunk: []byte("short")}))
	_, err = upload.CloseAndRecv()
	require.Error(t, err)
	assert.Equal(t, codes.Internal, status.Code(err))
}
