package e2e

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	common "github.com/dapr/go-sdk/service/common"
	genregistry "github.com/lonegunmanb/sofa/nib/actor/gen/registry"
	gentask "github.com/lonegunmanb/sofa/nib/actor/gen/task"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/grpcutf8"
	"github.com/lonegunmanb/sofa/nib/model"
	nibexecutorv1 "github.com/lonegunmanb/sofa/nib/pkg/nibexecutor/v1"
	"github.com/lonegunmanb/sofa/nib/plugin/installer"
	"github.com/lonegunmanb/sofa/nib/server"
	"github.com/lonegunmanb/sofa/nib/worker"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/executor/grpccontrol"
	processexecutor "github.com/lonegunmanb/sofa/nib/worker/executor/process"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

const (
	stage18SofaSource   = "github.com/lonegunmanb/sofa-executor"
	stage18R42Source    = "github.com/lonegunmanb/r42-executor"
	stage18SofaExecutor = "sofa.worker.v1"
	stage18R42Executor  = "r42.exec.v1"
	stage18SofaBinary   = "sofa-executor"
	stage18R42Binary    = "r42-executor"
	stage18AppToken     = "stage18-app-token"
	stage18WorkerAppID  = "stage18-worker-app"
	stage18WorkerPID    = "stage18-worker"
	stage18HelperName   = "git-credential"
	stage18HelperEnv    = "STAGE18_HELPER_SOCKET=socket-ok"
	stage18SofaSecret   = "stage18-sofa-git-token"
	stage18R42Secret    = "stage18-r42-git-token"

	stage18MarkerPrefix       = "STAGE18_RELEASE_MARKER="
	stage18MarkerTailBytes    = 4096
	stage18BarrierEnv         = "STAGE18_BARRIER_ADDR"
	stage18BarrierReleaseLine = "release\n"
)

// The Stage 18 shared-cluster cluster and worker are the production nib server,
// registry, task actors, dispatcher, and TaskWorker. The executor plugin
// binaries served by the local mock release repository are copies of this test
// binary; init intercepts only the two installed plugin basenames so no Go
// toolchain or network fetch is needed at test time.
func init() {
	base := strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe")
	if base != stage18SofaBinary && base != stage18R42Binary {
		return
	}
	if len(os.Args) >= 3 && os.Args[1] == "host-helper" {
		os.Exit(stage18ServeHostHelper(os.Args[2:]))
	}
	if endpoint := os.Getenv("NIB_EXECUTOR_ENDPOINT"); endpoint != "" {
		if err := stage18ServePlugin(endpoint, base); err != nil {
			_, _ = fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		os.Exit(0)
	}
}

func stage18Now() time.Time { return time.Now().UTC() }

func stage18Platform() string { return runtime.GOOS + "_" + runtime.GOARCH }

func stage18BinaryName(base string) string {
	if runtime.GOOS == "windows" {
		return base + ".exe"
	}
	return base
}

func stage18ForeignPlatform() string {
	if stage18Platform() == "windows_arm64" {
		return "linux_amd64"
	}
	return "windows_arm64"
}

func stage18SHA256(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func stage18RepoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	require.NoError(t, err)
	return root
}

func stage18TaskID(ns, name string) string {
	return model.TaskID(model.OwnerRef{Namespace: ns, Kind: "stage18.workload", ID: name}, 1)
}

type stage18Evidence struct {
	Kind           string    `json:"kind"`
	Role           string    `json:"role"`
	PID            int       `json:"pid"`
	Binary         string    `json:"binary"`
	Source         string    `json:"source,omitempty"`
	Version        string    `json:"version,omitempty"`
	Namespace      string    `json:"namespace,omitempty"`
	TaskID         string    `json:"task_id,omitempty"`
	Executor       string    `json:"executor,omitempty"`
	HelperEnv      []string  `json:"helper_env,omitempty"`
	Helper         string    `json:"helper,omitempty"`
	Args           []string  `json:"args,omitempty"`
	SecretSHA256   string    `json:"secret_sha256,omitempty"`
	ReleaseRole    string    `json:"release_role,omitempty"`
	ReleaseSource  string    `json:"release_source,omitempty"`
	ReleaseVersion string    `json:"release_version,omitempty"`
	BuildMarker    string    `json:"build_marker,omitempty"`
	ArtifactSHA256 string    `json:"artifact_sha256,omitempty"`
	Error          string    `json:"error,omitempty"`
	WrittenAt      time.Time `json:"written_at"`
}

type stage18ReleaseMarker struct {
	Role    string `json:"role"`
	Source  string `json:"source"`
	Version string `json:"version"`
	Build   string `json:"build"`
}

func stage18MarkerFor(role, source, version string) stage18ReleaseMarker {
	build := stage18SHA256([]byte(role + "|" + source + "|" + version))[:16]
	return stage18ReleaseMarker{Role: role, Source: source, Version: version, Build: build}
}

// stage18InspectSelf derives the release identity and digest from the running
// executable itself. The parent appends a deterministic marker to each release
// fixture, so a mislabeled or substituted release cannot satisfy these checks
// by echoing the requested version.
func stage18InspectSelf() (stage18ReleaseMarker, string, error) {
	self, err := os.Executable()
	if err != nil {
		return stage18ReleaseMarker{}, "", fmt.Errorf("resolve plugin executable: %w", err)
	}
	file, err := os.Open(self)
	if err != nil {
		return stage18ReleaseMarker{}, "", fmt.Errorf("open plugin executable %q: %w", self, err)
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return stage18ReleaseMarker{}, "", fmt.Errorf("inspect plugin executable %q: %w", self, err)
	}
	hasher := sha256.New()
	if _, err := io.Copy(hasher, file); err != nil {
		return stage18ReleaseMarker{}, "", fmt.Errorf("hash plugin executable %q: %w", self, err)
	}
	tailSize := int64(stage18MarkerTailBytes)
	if info.Size() < tailSize {
		tailSize = info.Size()
	}
	if _, err := file.Seek(info.Size()-tailSize, io.SeekStart); err != nil {
		return stage18ReleaseMarker{}, "", fmt.Errorf("seek plugin executable %q: %w", self, err)
	}
	tail, err := io.ReadAll(io.LimitReader(file, tailSize))
	if err != nil {
		return stage18ReleaseMarker{}, "", fmt.Errorf("read plugin executable tail %q: %w", self, err)
	}
	lines := strings.Split(strings.TrimRight(string(tail), "\r\n"), "\n")
	for index := len(lines) - 1; index >= 0; index-- {
		line := strings.TrimSpace(lines[index])
		if !strings.HasPrefix(line, stage18MarkerPrefix) {
			continue
		}
		var marker stage18ReleaseMarker
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, stage18MarkerPrefix)), &marker); err != nil {
			return stage18ReleaseMarker{}, "", fmt.Errorf("decode plugin release marker: %w", err)
		}
		if marker.Role == "" || marker.Source == "" || marker.Version == "" || marker.Build == "" {
			return stage18ReleaseMarker{}, "", errors.New("plugin release marker is incomplete")
		}
		return marker, hex.EncodeToString(hasher.Sum(nil)), nil
	}
	return stage18ReleaseMarker{}, "", fmt.Errorf("plugin executable %q has no stage18 release marker", self)
}

type stage18BarrierEntry struct {
	TaskID         string               `json:"task_id"`
	PID            int                  `json:"pid"`
	Role           string               `json:"role"`
	Marker         stage18ReleaseMarker `json:"marker"`
	ArtifactSHA256 string               `json:"artifact_sha256"`
}

type stage18Barrier struct {
	ln          net.Listener
	entries     chan stage18BarrierEntry
	releaseCh   chan struct{}
	closedCh    chan struct{}
	releaseOnce sync.Once
	closeOnce   sync.Once
	mu          sync.Mutex
	conns       map[net.Conn]struct{}
	released    bool
}

func newStage18Barrier(t *testing.T) *stage18Barrier {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	b := &stage18Barrier{
		ln:        ln,
		entries:   make(chan stage18BarrierEntry, 16),
		releaseCh: make(chan struct{}),
		closedCh:  make(chan struct{}),
		conns:     make(map[net.Conn]struct{}),
	}
	go b.acceptLoop()
	t.Cleanup(b.Close)
	return b
}

func (b *stage18Barrier) Addr() string { return b.ln.Addr().String() }

func (b *stage18Barrier) Released() <-chan struct{} { return b.releaseCh }

func (b *stage18Barrier) Release() {
	b.releaseOnce.Do(func() {
		b.mu.Lock()
		b.released = true
		b.mu.Unlock()
		close(b.releaseCh)
	})
}

func (b *stage18Barrier) Close() {
	b.closeOnce.Do(func() {
		close(b.closedCh)
		_ = b.ln.Close()
		b.mu.Lock()
		conns := b.conns
		b.conns = nil
		b.mu.Unlock()
		for conn := range conns {
			_ = conn.Close()
		}
	})
}

func (b *stage18Barrier) acceptLoop() {
	for {
		conn, err := b.ln.Accept()
		if err != nil {
			return
		}
		b.mu.Lock()
		if b.conns != nil {
			b.conns[conn] = struct{}{}
		}
		b.mu.Unlock()
		go b.handleConn(conn)
	}
}

func (b *stage18Barrier) handleConn(conn net.Conn) {
	defer func() {
		_ = conn.Close()
		b.mu.Lock()
		delete(b.conns, conn)
		b.mu.Unlock()
	}()
	reader := bufio.NewReader(conn)
	line, err := reader.ReadBytes('\n')
	if err != nil {
		return
	}
	var entry stage18BarrierEntry
	if err := json.Unmarshal(bytes.TrimSpace(line), &entry); err != nil {
		return
	}
	select {
	case b.entries <- entry:
	default:
	}
	b.mu.Lock()
	alreadyReleased := b.released
	b.mu.Unlock()
	if !alreadyReleased {
		select {
		case <-b.releaseCh:
		case <-b.closedCh:
		}
	}
	_, _ = conn.Write([]byte(stage18BarrierReleaseLine))
}

func stage18AwaitExecuteBarrier(
	ctx context.Context,
	taskID, role string,
	marker stage18ReleaseMarker,
	selfSHA string,
) error {
	addr := strings.TrimSpace(os.Getenv(stage18BarrierEnv))
	if addr == "" {
		return nil
	}
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("dial execute barrier: %w", err)
	}
	defer func() { _ = conn.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	_ = conn.SetDeadline(time.Now().Add(8 * time.Second))
	entry := stage18BarrierEntry{
		TaskID:         taskID,
		PID:            os.Getpid(),
		Role:           role,
		Marker:         marker,
		ArtifactSHA256: selfSHA,
	}
	raw, err := json.Marshal(entry)
	if err != nil {
		return fmt.Errorf("encode execute barrier entry: %w", err)
	}
	if _, err := conn.Write(append(raw, '\n')); err != nil {
		return fmt.Errorf("report execute barrier entry: %w", err)
	}
	line, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil {
		return fmt.Errorf("await execute barrier release: %w", err)
	}
	if strings.TrimSpace(string(line)) != strings.TrimSpace(stage18BarrierReleaseLine) {
		return fmt.Errorf("unexpected execute barrier reply %q", strings.TrimSpace(string(line)))
	}
	return nil
}

func stage18WriteEvidence(dir, name string, ev stage18Evidence) error {
	raw, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".stage18-evidence-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, filepath.Join(dir, name)); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

func stage18ServePlugin(endpoint, role string) error {
	network, address, ok := strings.Cut(endpoint, "://")
	if !ok || network == "" || address == "" {
		return fmt.Errorf("stage18 plugin: invalid endpoint %q", endpoint)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	var lc net.ListenConfig
	listener, err := lc.Listen(ctx, network, address)
	if err != nil {
		return err
	}
	grpcServer := grpc.NewServer()
	nibexecutorv1.RegisterExecutorPluginServer(grpcServer, &stage18Plugin{role: role})
	cancel := context.AfterFunc(ctx, grpcServer.Stop)
	defer cancel()
	return grpcServer.Serve(listener)
}

type stage18Plugin struct {
	nibexecutorv1.UnimplementedExecutorPluginServer
	role string
}

func (p *stage18Plugin) supportedExecutor() string {
	if p.role == stage18R42Binary {
		return stage18R42Executor
	}
	return stage18SofaExecutor
}

func (p *stage18Plugin) expectedSource() string {
	if p.role == stage18R42Binary {
		return stage18R42Source
	}
	return stage18SofaSource
}

func (p *stage18Plugin) Handshake(
	_ context.Context,
	req *nibexecutorv1.HandshakeRequest,
) (*nibexecutorv1.HandshakeResponse, error) {
	if v := req.GetProtocolVersion(); v != 1 && v != 2 {
		return nil, status.Errorf(codes.FailedPrecondition, "unsupported protocol version %d", v)
	}
	marker, _, err := stage18InspectSelf()
	if err != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "inspect plugin release: %v", err)
	}
	if marker.Role != p.role || marker.Source != p.expectedSource() {
		return nil, status.Errorf(codes.FailedPrecondition, "plugin release %+v does not match role %q", marker, p.role)
	}
	return &nibexecutorv1.HandshakeResponse{
		PluginName:         p.role,
		PluginVersion:      marker.Version,
		ProtocolVersion:    req.GetProtocolVersion(),
		SupportedExecutors: []string{p.supportedExecutor()},
	}, nil
}

type stage18HelperPayload struct {
	Name        string `json:"name"`
	SecretName  string `json:"secret_name"`
	SecretScope string `json:"secret_scope"`
}

type stage18TaskPayload struct {
	HostHelper *stage18HelperPayload `json:"host_helper,omitempty"`
}

func (p *stage18Plugin) Execute(
	req *nibexecutorv1.ExecuteRequest,
	stream nibexecutorv1.ExecutorPlugin_ExecuteServer,
) error {
	assigned := req.GetTask()
	if assigned == nil {
		return status.Error(codes.InvalidArgument, "execute request is missing task")
	}
	var spec model.TaskSpec
	if err := json.Unmarshal(assigned.GetSpecJson(), &spec); err != nil {
		return status.Errorf(codes.InvalidArgument, "decode task spec: %v", err)
	}
	if spec.ExecutorRef == nil || spec.ExecutorRef.Source != p.expectedSource() {
		return status.Errorf(codes.PermissionDenied, "plugin %s refuses source %+v", p.role, spec.ExecutorRef)
	}
	if spec.Executor != p.supportedExecutor() {
		return status.Errorf(codes.InvalidArgument, "plugin %s does not serve executor %q", p.role, spec.Executor)
	}
	var payload stage18TaskPayload
	if len(spec.Payload) > 0 {
		if err := json.Unmarshal(spec.Payload, &payload); err != nil {
			return status.Errorf(codes.InvalidArgument, "decode payload: %v", err)
		}
	}
	self, err := os.Executable()
	if err != nil {
		return status.Errorf(codes.Internal, "resolve plugin executable: %v", err)
	}
	marker, selfSHA, err := stage18InspectSelf()
	if err != nil {
		return status.Errorf(codes.Internal, "inspect plugin release: %v", err)
	}
	ev := stage18Evidence{
		Kind:           "execute",
		Role:           p.role,
		PID:            os.Getpid(),
		Binary:         self,
		Source:         spec.ExecutorRef.Source,
		Version:        spec.ExecutorRef.Version,
		Namespace:      spec.Owner.Namespace,
		TaskID:         spec.TaskID,
		Executor:       spec.Executor,
		ReleaseRole:    marker.Role,
		ReleaseSource:  marker.Source,
		ReleaseVersion: marker.Version,
		BuildMarker:    marker.Build,
		ArtifactSHA256: selfSHA,
		WrittenAt:      stage18Now(),
	}
	name := fmt.Sprintf("stage18-evidence-%s.json", strings.NewReplacer("/", "_", "\\", "_", ":", "_").Replace(spec.TaskID))
	dir := filepath.Dir(self)
	if marker.Role != p.role || marker.Source != spec.ExecutorRef.Source || marker.Version != spec.ExecutorRef.Version {
		ev.Error = fmt.Sprintf("release identity mismatch: marker=%+v ref=%+v", marker, spec.ExecutorRef)
		_ = stage18WriteEvidence(dir, name, ev)
		return status.Errorf(codes.FailedPrecondition, "release identity mismatch: %s", ev.Error)
	}
	if err := stage18AwaitExecuteBarrier(stream.Context(), spec.TaskID, p.role, marker, selfSHA); err != nil {
		ev.Error = err.Error()
		_ = stage18WriteEvidence(dir, name, ev)
		return status.Errorf(codes.FailedPrecondition, "execute barrier: %v", err)
	}
	if payload.HostHelper != nil {
		env, helperErr := stage18PrepareHostHelper(stream.Context(), req.GetRuntimeEndpoint(), assigned, payload.HostHelper)
		if helperErr != nil {
			ev.Error = helperErr.Error()
			_ = stage18WriteEvidence(dir, name, ev)
			return status.Errorf(codes.FailedPrecondition, "prepare host helper: %v", helperErr)
		}
		ev.HelperEnv = env
	}
	if err := stage18WriteEvidence(dir, name, ev); err != nil {
		return status.Errorf(codes.Internal, "write plugin evidence: %v", err)
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		return status.Errorf(codes.Internal, "encode plugin evidence: %v", err)
	}
	return stream.Send(&nibexecutorv1.ExecuteEvent{
		Kind: &nibexecutorv1.ExecuteEvent_Outcome{Outcome: &nibexecutorv1.Outcome{
			Status:             string(model.TaskStatusSucceeded),
			OutcomeDigest:      stage18SHA256(raw),
			FinishedAtUnixNano: stage18Now().UnixNano(),
		}},
	})
}

func stage18PrepareHostHelper(
	ctx context.Context,
	rawEndpoint string,
	assigned *nibexecutorv1.AssignedTask,
	helper *stage18HelperPayload,
) ([]string, error) {
	endpoint := strings.TrimSpace(rawEndpoint)
	network, address, ok := strings.Cut(endpoint, "://")
	if !ok || network == "" || address == "" {
		return nil, fmt.Errorf("invalid runtime endpoint %q", endpoint)
	}
	dialer := func(dialCtx context.Context, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(dialCtx, network, address)
	}
	conn, err := grpc.NewClient(
		"passthrough:///stage18-runtime",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(dialer),
		grpc.WithChainUnaryInterceptor(
			grpccontrol.UnaryClientInterceptor(),
			grpcutf8.UnaryClientInterceptor(),
		),
		grpc.WithChainStreamInterceptor(
			grpccontrol.StreamClientInterceptor(),
			grpcutf8.StreamClientInterceptor(),
		),
	)
	if err != nil {
		return nil, fmt.Errorf("create runtime client: %w", err)
	}
	defer func() { _ = conn.Close() }()
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	client := nibexecutorv1.NewRuntimeServiceClient(conn)
	desc, err := client.Describe(callCtx, &nibexecutorv1.DescribeRuntimeRequest{})
	if err != nil {
		return nil, fmt.Errorf("describe runtime: %w", err)
	}
	if desc.GetTaskId() != assigned.GetTaskId() || desc.GetLeaseId() != assigned.GetLeaseId() {
		return nil, fmt.Errorf("runtime identity mismatch: task=%q lease=%q", desc.GetTaskId(), desc.GetLeaseId())
	}
	if !desc.GetCapabilities().GetHostHelper() {
		return nil, errors.New("host helper runtime is unavailable")
	}
	resp, err := client.PrepareHostHelper(callCtx, &nibexecutorv1.PrepareHostHelperRequest{
		Helper:      helper.Name,
		SecretName:  helper.SecretName,
		SecretScope: helper.SecretScope,
	})
	if err != nil {
		return nil, err
	}
	return append([]string(nil), resp.GetEnv()...), nil
}

func stage18ServeHostHelper(args []string) int {
	if len(args) != 1 || args[0] != stage18HelperName {
		return 2
	}
	reader := bufio.NewReader(os.Stdin)
	line, err := reader.ReadBytes('\n')
	if err != nil {
		return 3
	}
	var req struct {
		Helper      string            `json:"helper"`
		SecretName  string            `json:"secret_name"`
		SecretScope string            `json:"secret_scope"`
		Secret      string            `json:"secret"`
		Parameters  map[string]string `json:"parameters"`
	}
	if err := json.Unmarshal(line, &req); err != nil {
		return 4
	}
	scopeOK := req.SecretScope == model.SecretScopeHostHelper || req.SecretScope == model.SecretScopeGitCredHelper
	if req.Helper != stage18HelperName || req.SecretName == "" || !scopeOK || req.Secret == "" {
		return 5
	}
	self, err := os.Executable()
	if err != nil {
		return 6
	}
	marker, selfSHA, err := stage18InspectSelf()
	if err != nil || marker.Role != stage18SofaBinary || marker.Source != stage18SofaSource {
		return 6
	}
	ev := stage18Evidence{
		Kind:           "host-helper",
		Role:           marker.Role,
		PID:            os.Getpid(),
		Binary:         self,
		Helper:         req.Helper,
		Args:           append([]string(nil), os.Args[1:]...),
		SecretSHA256:   stage18SHA256([]byte(req.Secret)),
		ReleaseRole:    marker.Role,
		ReleaseSource:  marker.Source,
		ReleaseVersion: marker.Version,
		BuildMarker:    marker.Build,
		ArtifactSHA256: selfSHA,
		WrittenAt:      stage18Now(),
	}
	if err := stage18WriteEvidence(
		filepath.Dir(self),
		fmt.Sprintf("stage18-helper-%d-%d.json", os.Getpid(), time.Now().UnixNano()),
		ev,
	); err != nil {
		return 7
	}
	reply, err := json.Marshal(map[string]any{"env": []string{stage18HelperEnv}, "error": ""})
	if err != nil {
		return 8
	}
	if _, err := os.Stdout.Write(append(reply, '\n')); err != nil {
		return 9
	}
	_, _ = io.Copy(io.Discard, reader)
	return 0
}

type stage18Release struct {
	file string
	data []byte
}

type stage18RequestRecord struct {
	Method   string
	Path     string
	RawQuery string
}

type stage18ReleaseServer struct {
	ts        *httptest.Server
	mu        sync.Mutex
	releases  map[string]stage18Release
	requests  []stage18RequestRecord
	perPath   map[string]int
	served    map[string]int
	statuses  map[string]int
	total     atomic.Int64
	transport *stage18LoopbackTransport
}

func newStage18ReleaseServer(t *testing.T) *stage18ReleaseServer {
	t.Helper()
	rs := &stage18ReleaseServer{
		releases: make(map[string]stage18Release),
		perPath:  make(map[string]int),
		served:   make(map[string]int),
		statuses: make(map[string]int),
	}
	rs.ts = httptest.NewServer(http.HandlerFunc(rs.serveHTTP))
	t.Cleanup(rs.ts.Close)
	return rs
}

func stage18WriteFixtureBinary(t *testing.T, sourcePath string, marker stage18ReleaseMarker) (string, string) {
	t.Helper()
	markerJSON, err := json.Marshal(marker)
	require.NoError(t, err)
	markerLine := []byte("\n" + stage18MarkerPrefix + string(markerJSON) + "\n")

	src, err := os.Open(sourcePath)
	require.NoError(t, err)
	defer func() { _ = src.Close() }()
	dstPath := filepath.Join(t.TempDir(), stage18BinaryName("stage18-fixture-"+marker.Role+"-"+marker.Version))
	dst, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	require.NoError(t, err)
	hasher := sha256.New()
	_, err = io.Copy(io.MultiWriter(dst, hasher), src)
	require.NoError(t, err)
	_, err = dst.Write(markerLine)
	require.NoError(t, err)
	_, err = hasher.Write(markerLine)
	require.NoError(t, err)
	require.NoError(t, dst.Close())
	if runtime.GOOS != "windows" {
		require.NoError(t, os.Chmod(dstPath, 0o755))
	}
	return dstPath, hex.EncodeToString(hasher.Sum(nil))
}

func (rs *stage18ReleaseServer) publishFile(path, file string) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.releases[path] = stage18Release{file: file}
}

func (rs *stage18ReleaseServer) publishData(path string, data []byte) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.releases[path] = stage18Release{data: append([]byte(nil), data...)}
}

func (rs *stage18ReleaseServer) pathRequests(path string) int {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.perPath[path]
}

func (rs *stage18ReleaseServer) pathServed(path string) int {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.served[path]
}

func (rs *stage18ReleaseServer) totalRequests() int64 {
	return rs.total.Load()
}

func (rs *stage18ReleaseServer) requestLog() []stage18RequestRecord {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return append([]stage18RequestRecord(nil), rs.requests...)
}

func (rs *stage18ReleaseServer) requestPaths() []string {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	paths := make([]string, 0, len(rs.requests))
	for _, record := range rs.requests {
		paths = append(paths, record.Path)
	}
	return paths
}

func (rs *stage18ReleaseServer) serveHTTP(w http.ResponseWriter, r *http.Request) {
	rs.total.Add(1)
	rs.mu.Lock()
	rs.requests = append(rs.requests, stage18RequestRecord{Method: r.Method, Path: r.URL.Path, RawQuery: r.URL.RawQuery})
	rs.perPath[r.URL.Path]++
	release, ok := rs.releases[r.URL.Path]
	if !ok || r.Method != http.MethodGet {
		status := http.StatusNotFound
		if ok {
			status = http.StatusMethodNotAllowed
		}
		rs.statuses[r.URL.Path] = status
		rs.mu.Unlock()
		if status == http.StatusMethodNotAllowed {
			http.Error(w, "method not allowed", status)
		} else {
			http.NotFound(w, r)
		}
		return
	}
	rs.served[r.URL.Path]++
	rs.statuses[r.URL.Path] = http.StatusOK
	rs.mu.Unlock()
	if release.data != nil {
		_, _ = w.Write(release.data)
		return
	}
	file, err := os.Open(release.file)
	if err != nil {
		http.Error(w, "release unavailable", http.StatusInternalServerError)
		return
	}
	defer func() { _ = file.Close() }()
	_, _ = io.Copy(w, file)
}

type stage18LoopbackTransport struct {
	target   *url.URL
	inner    http.RoundTripper
	mu       sync.Mutex
	dialed   []string
	rejected []string
}

func (t *stage18LoopbackTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil || req.URL == nil {
		return nil, errors.New("stage18 loopback: nil request")
	}
	if req.URL.Scheme != "https" || req.URL.Host != "github.com" {
		t.mu.Lock()
		t.rejected = append(t.rejected, req.URL.String())
		t.mu.Unlock()
		return nil, fmt.Errorf("stage18 loopback: refused external dial %q", req.URL.String())
	}
	local := req.Clone(req.Context())
	local.Host = req.URL.Host
	local.URL.Scheme = t.target.Scheme
	local.URL.Host = t.target.Host
	t.mu.Lock()
	t.dialed = append(t.dialed, req.URL.String())
	t.mu.Unlock()
	resp, err := t.inner.RoundTrip(local)
	if resp != nil {
		resp.Request = req
	}
	return resp, err
}

func (t *stage18LoopbackTransport) dialedURLs() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]string(nil), t.dialed...)
}

func (t *stage18LoopbackTransport) rejectedURLs() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]string(nil), t.rejected...)
}

func (rs *stage18ReleaseServer) ensureTransport(t *testing.T) *stage18LoopbackTransport {
	t.Helper()
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.transport != nil {
		return rs.transport
	}
	target, err := url.Parse(rs.ts.URL)
	require.NoError(t, err)
	host := target.Hostname()
	require.True(t, host == "127.0.0.1" || host == "::1" || host == "localhost", "release server must be loopback, got %q", host)
	rs.transport = &stage18LoopbackTransport{target: target, inner: rs.ts.Client().Transport}
	return rs.transport
}

func (rs *stage18ReleaseServer) client(t *testing.T) *http.Client {
	t.Helper()
	return &http.Client{Timeout: 5 * time.Second, Transport: rs.ensureTransport(t)}
}

func (rs *stage18ReleaseServer) fetcher(t *testing.T) installer.PluginFetcher {
	t.Helper()
	return installer.HTTPFileFetcher{Client: rs.client(t)}
}

func stage18ImplicitReleasePath(source, version, binaryName string) string {
	_, repoPath, ok := strings.Cut(source, "/")
	if !ok {
		panic(fmt.Sprintf("stage18: invalid plugin source %q", source))
	}
	if !strings.HasPrefix(version, "v") {
		version = "v" + version
	}
	return "/" + repoPath + "/releases/download/" + version + "/" + binaryName + "_" + runtime.GOOS + "_" + runtime.GOARCH
}

func stage18ImplicitReleaseURL(source, version, binaryName string) string {
	host, _, ok := strings.Cut(source, "/")
	if !ok || host == "" {
		panic(fmt.Sprintf("stage18: invalid plugin source %q", source))
	}
	return "https://" + host + stage18ImplicitReleasePath(source, version, binaryName)
}

func stage18ExplicitAssetURL(source, version, assetName string) string {
	if !strings.HasPrefix(version, "v") {
		version = "v" + version
	}
	return "https://" + source + "/releases/download/" + version + "/" + assetName
}

func stage18URLPath(t *testing.T, rawURL string) string {
	t.Helper()
	parsed, err := url.Parse(rawURL)
	require.NoError(t, err)
	return parsed.Path
}

func stage18PluginRef(source, version, binaryName, platform, sha string) model.PluginRef {
	return model.PluginRef{
		Source:  source,
		Version: version,
		Assets: map[string]model.PluginAsset{
			platform: {SHA256: sha, BinaryName: binaryName},
		},
	}
}

func stage18PluginRefExplicit(source, version, binaryName, platform, sha, assetURL string) model.PluginRef {
	ref := stage18PluginRef(source, version, binaryName, platform, sha)
	asset := ref.Assets[platform]
	asset.URL = assetURL
	ref.Assets[platform] = asset
	return ref
}

func stage18LaunchPlugin(ctx context.Context, binary string, env map[string]string) (executor.TaskExecutor, error) {
	proc, err := processexecutor.New(processexecutor.Config{Plugins: []processexecutor.PluginConfig{{
		Name:    filepath.Base(binary),
		Command: binary,
		Env:     env,
	}}})
	if err != nil {
		return nil, err
	}
	if err := proc.Start(ctx); err != nil {
		_ = proc.Close(context.Background())
		return nil, err
	}
	return proc, nil
}

func stage18Launcher(ctx context.Context, binary string) (executor.TaskExecutor, error) {
	return stage18LaunchPlugin(ctx, binary, nil)
}

type stage18Principals struct{}

func stage18AuthPrincipals() []server.AuthPrincipal {
	return []server.AuthPrincipal{
		{ID: "admin", Token: "stage18-admin-token", Role: server.RoleAdmin, Namespaces: []string{"*"}},
		{ID: "sofa", Token: "stage18-sofa-token", Role: server.RoleController, Namespaces: []string{"sofa"}},
		{ID: "sofa-b", Token: "stage18-sofa-b-token", Role: server.RoleController, Namespaces: []string{"sofa-b"}},
		{ID: "sofa-c", Token: "stage18-sofa-c-token", Role: server.RoleController, Namespaces: []string{"sofa-c"}},
		{ID: "r42", Token: "stage18-r42-token", Role: server.RoleController, Namespaces: []string{"r42"}},
	}
}

func stage18TokenFor(ns string) string {
	switch ns {
	case "sofa":
		return "stage18-sofa-token"
	case "sofa-b":
		return "stage18-sofa-b-token"
	case "sofa-c":
		return "stage18-sofa-c-token"
	case "r42":
		return "stage18-r42-token"
	default:
		return "stage18-admin-token"
	}
}

type stage18Reminders struct{}

func (stage18Reminders) RegisterReminder(context.Context, string, string, string, time.Duration, time.Duration) error {
	return nil
}
func (stage18Reminders) UnregisterReminder(context.Context, string, string, string) error { return nil }
func (stage18Reminders) EnsureProbeReminder(context.Context, string, string, string, time.Duration, time.Duration) error {
	return nil
}

type stage18Prober struct{}

func (stage18Prober) Ping(context.Context, string, string) error { return nil }

type stage18Tasks struct {
	mu       sync.Mutex
	actors   map[string]*gentask.TaskActor
	registry *genregistry.ProcessRegistryActor
	srv      *server.Server
	base     context.Context
}

func newStage18Tasks(base context.Context) *stage18Tasks {
	return &stage18Tasks{actors: make(map[string]*gentask.TaskActor), base: base}
}

func (r *stage18Tasks) actor(id string) *gentask.TaskActor {
	r.mu.Lock()
	defer r.mu.Unlock()
	if actor, ok := r.actors[id]; ok {
		return actor
	}
	actor := gentask.NewTaskActor(gentask.Options{
		Clock:             stage18Now,
		ReminderScheduler: stage18Reminders{},
		Releaser:          r,
		TerminalNotifier:  r.srv.TaskTerminalNotifier(),
		ReadinessNotifier: r.srv.TaskReadinessNotifier(),
		JournalNotifier:   r.srv.TaskJournalNotifier(),
		BaseContext:       func() context.Context { return r.base },
	})
	actor.SetID(id)
	actor.SetStateManager(actorrt.NewMemStateManager())
	r.actors[id] = actor
	return actor
}

func (r *stage18Tasks) ReleaseClaim(ctx context.Context, req task.ReleaseClaimReq) (task.ReleaseClaimResp, error) {
	_, err := r.registry.ReleaseSlot(ctx, &registry.ReleaseSlotReq{LeaseID: req.LeaseID, LeaseKey: req.LeaseKey})
	return task.ReleaseClaimResp{Closed: err == nil}, err
}

func (r *stage18Tasks) SubmitTask(ctx context.Context, req *task.SubmitTaskReq) (*task.SubmitTaskResp, error) {
	return r.actor(req.Spec.TaskID).SubmitTask(ctx, req)
}
func (r *stage18Tasks) GetTask(ctx context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
	return r.actor(req.TaskID).GetTask(ctx, req)
}
func (r *stage18Tasks) PauseTask(ctx context.Context, req *task.PauseTaskReq) (*task.PauseTaskResp, error) {
	return r.actor(req.TaskID).PauseTask(ctx, req)
}
func (r *stage18Tasks) ResumeTask(ctx context.Context, req *task.ResumeTaskReq) (*task.ResumeTaskResp, error) {
	return r.actor(req.TaskID).ResumeTask(ctx, req)
}
func (r *stage18Tasks) CancelTask(ctx context.Context, req *task.CancelTaskReq) (*task.CancelTaskResp, error) {
	return r.actor(req.TaskID).CancelTask(ctx, req)
}
func (r *stage18Tasks) AckTaskTerminal(ctx context.Context, req *task.AckTaskTerminalReq) (*task.AckTaskTerminalResp, error) {
	return r.actor(req.TaskID).AckTaskTerminal(ctx, req)
}
func (r *stage18Tasks) SubmitDecision(ctx context.Context, req *task.SubmitDecisionReq) (*task.SubmitDecisionResp, error) {
	return r.actor(req.TaskID).SubmitDecision(ctx, req)
}
func (r *stage18Tasks) WaitHuman(ctx context.Context, req *task.WaitHumanReq) (*task.WaitHumanResp, error) {
	return r.actor(req.TaskID).WaitHuman(ctx, req)
}
func (r *stage18Tasks) BindLease(ctx context.Context, req *task.BindLeaseReq) (*task.BindLeaseResp, error) {
	return r.actor(req.TaskID).BindLease(ctx, req)
}
func (r *stage18Tasks) RecordPendingClaim(ctx context.Context, req *task.RecordPendingClaimReq) (*task.RecordPendingClaimResp, error) {
	return r.actor(req.TaskID).RecordPendingClaim(ctx, req)
}
func (r *stage18Tasks) ClearPendingClaim(ctx context.Context, req *task.ClearPendingClaimReq) (*task.ClearPendingClaimResp, error) {
	return r.actor(req.TaskID).ClearPendingClaim(ctx, req)
}
func (r *stage18Tasks) StartExecution(ctx context.Context, req *task.StartExecutionReq) (*task.StartExecutionResp, error) {
	return r.actor(req.TaskID).StartExecution(ctx, req)
}
func (r *stage18Tasks) Checkpoint(ctx context.Context, req *task.CheckpointReq) (*task.CheckpointResp, error) {
	return r.actor(req.TaskID).Checkpoint(ctx, req)
}
func (r *stage18Tasks) CompleteTask(ctx context.Context, req *task.CompleteTaskReq) (*task.CompleteTaskResp, error) {
	return r.actor(req.TaskID).CompleteTask(ctx, req)
}
func (r *stage18Tasks) WaitForHuman(ctx context.Context, req *task.WaitForHumanReq) (*task.WaitForHumanResp, error) {
	return r.actor(req.TaskID).WaitForHuman(ctx, req)
}
func (r *stage18Tasks) ReportReadiness(ctx context.Context, req *task.ReportReadinessReq) (*task.ReportReadinessResp, error) {
	return r.actor(req.TaskID).ReportReadiness(ctx, req)
}
func (r *stage18Tasks) DependenciesSatisfied(ctx context.Context, req *task.DependenciesSatisfiedReq) (*task.DependenciesSatisfiedResp, error) {
	return r.actor(req.TaskID).DependenciesSatisfied(ctx, req)
}
func (r *stage18Tasks) DependencyFailed(ctx context.Context, req *task.DependencyFailedReq) (*task.DependencyFailedResp, error) {
	return r.actor(req.TaskID).DependencyFailed(ctx, req)
}
func (r *stage18Tasks) WorkerDead(ctx context.Context, taskID string, req *task.WorkerDeadReq) (*task.WorkerDeadResp, error) {
	return r.actor(taskID).OnWorkerDead(ctx, req)
}
func (r *stage18Tasks) NotifyWorkerDead(ctx context.Context, actorType, id string, notice registry.WorkerDeadNotification) error {
	if actorType != task.ActorType {
		return fmt.Errorf("unexpected death notification target %q", actorType)
	}
	resp, err := r.WorkerDead(ctx, id, &task.WorkerDeadReq{
		LeaseID: notice.LeaseID, LeaseKey: notice.LeaseKey, ProcessID: notice.ProcessID,
		AppID: notice.AppID, Reason: notice.Reason,
	})
	if err == nil && (resp == nil || !resp.Accepted) {
		return fmt.Errorf("death notification rejected for %s", id)
	}
	return err
}

type stage18Invoker struct {
	mu        sync.RWMutex
	handlers  map[string]http.Handler
	starts    atomic.Int64
	errMu     sync.Mutex
	startErrs []string
}

func newStage18Invoker() *stage18Invoker {
	return &stage18Invoker{handlers: make(map[string]http.Handler)}
}

func (i *stage18Invoker) setHandler(app string, h http.Handler) {
	i.mu.Lock()
	i.handlers[app] = h
	i.mu.Unlock()
}

func (i *stage18Invoker) call(ctx context.Context, app, path string, body any) (*httptest.ResponseRecorder, error) {
	i.mu.RLock()
	handler, ok := i.handlers[app]
	i.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("stage18: unexpected worker app %q", app)
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, path, bytes.NewReader(raw))
	req.Header.Set(common.APITokenKey, stage18AppToken)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code >= 400 {
		return rec, fmt.Errorf("worker %s: %d %s", path, rec.Code, strings.TrimSpace(rec.Body.String()))
	}
	return rec, nil
}

func (i *stage18Invoker) StartTask(ctx context.Context, app string, req *worker.StartTaskReq) (*worker.StartTaskResp, error) {
	i.starts.Add(1)
	rec, err := i.call(ctx, app, "/start_task", req)
	if err != nil {
		i.errMu.Lock()
		i.startErrs = append(i.startErrs, err.Error())
		i.errMu.Unlock()
		return nil, err
	}
	var resp worker.StartTaskResp
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (i *stage18Invoker) startErrorCount() int {
	i.errMu.Lock()
	defer i.errMu.Unlock()
	return len(i.startErrs)
}

func (i *stage18Invoker) newStartErrors(after int) []string {
	i.errMu.Lock()
	defer i.errMu.Unlock()
	if after >= len(i.startErrs) {
		return nil
	}
	return append([]string(nil), i.startErrs[after:]...)
}

func (i *stage18Invoker) PauseTask(ctx context.Context, app string, req *worker.ControlTaskReq) (*worker.ControlTaskResp, error) {
	rec, err := i.call(ctx, app, "/pause_task", req)
	if err != nil {
		return nil, err
	}
	var resp worker.ControlTaskResp
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (i *stage18Invoker) AbortTask(ctx context.Context, app string, req *worker.ControlTaskReq) (*worker.ControlTaskResp, error) {
	rec, err := i.call(ctx, app, "/abort_task", req)
	if err != nil {
		return nil, err
	}
	var resp worker.ControlTaskResp
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (i *stage18Invoker) EnqueueDecision(ctx context.Context, app string, req *worker.EnqueueDecisionReq) (*worker.EnqueueDecisionResp, error) {
	rec, err := i.call(ctx, app, "/enqueue_decision", req)
	if err != nil {
		return nil, err
	}
	var resp worker.EnqueueDecisionResp
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

type stage18RigOptions struct {
	cacheDir       string
	releaseServer  *stage18ReleaseServer
	allowedSources []string
	helperSources  map[string][]string
	offline        bool
	barrierAddr    string
}

type stage18Rig struct {
	t           *testing.T
	ctx         context.Context
	srv         *server.Server
	reg         *genregistry.ProcessRegistryActor
	tasks       *stage18Tasks
	disp        *server.Dispatcher
	worker      *worker.TaskWorker
	resolver    *worker.VersionedExecutorResolver
	handler     http.Handler
	invoker     *stage18Invoker
	cacheDir    string
	releaseSrv  *stage18ReleaseServer
	barrierAddr string
	launches    atomic.Int64
	blobStore   *blob.LocalStore
}

func newStage18Rig(t *testing.T, opts stage18RigOptions) *stage18Rig {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	rig := &stage18Rig{t: t, ctx: ctx, cacheDir: opts.cacheDir, releaseSrv: opts.releaseServer, barrierAddr: opts.barrierAddr}
	tasks := newStage18Tasks(ctx)
	rig.tasks = tasks
	reg := genregistry.NewProcessRegistryActor(genregistry.Options{
		Clock: stage18Now, Now: stage18Now, ReminderScheduler: stage18Reminders{},
		SuspectTimeout: time.Minute, DeadThreshold: 1, Prober: stage18Prober{},
		DeadNotifier: tasks, BaseContext: func() context.Context { return ctx },
	})
	reg.SetID(registry.GlobalActorID)
	reg.SetStateManager(actorrt.NewMemStateManager())
	tasks.registry = reg
	invoker := newStage18Invoker()
	disp := &server.Dispatcher{Tasks: tasks, Registry: reg, Workers: invoker, Clock: stage18Now}
	dir := t.TempDir()
	journal, err := server.NewFileEventJournalStore(filepath.Join(dir, "events.jsonl"), server.EventJournalConfig{MaxEvents: 8, Clock: stage18Now})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, journal.Close()) })
	runs, err := server.NewFileRunStore(filepath.Join(dir, "runs.json"), server.RunStoreConfig{Clock: stage18Now})
	require.NoError(t, err)
	schemas, err := server.NewFileSchemaStore(filepath.Join(dir, "schemas.json"), server.SchemaStoreConfig{Clock: stage18Now})
	require.NoError(t, err)
	blobStore, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	rig.blobStore = blobStore
	srv, err := server.New(server.Config{
		AuthPrincipals: stage18AuthPrincipals(), AppAPIToken: stage18AppToken, Clock: stage18Now,
		BlobSigningKey: bytes.Repeat([]byte{7}, 32), DisableWebUI: true,
		Tasks: tasks, Registry: reg, Workers: invoker, Dispatcher: disp, BlobStore: blobStore,
		Decisions: server.NewMemoryDecisionStore(stage18Now), EventJournal: journal, Runs: runs, Schemas: schemas,
	})
	require.NoError(t, err)
	tasks.srv = srv
	t.Cleanup(func() { require.NoError(t, srv.Stop(context.Background())) })
	rig.srv, rig.reg, rig.tasks, rig.disp, rig.invoker = srv, reg, tasks, disp, invoker

	allowed := opts.allowedSources
	if len(allowed) == 0 {
		allowed = []string{stage18SofaSource, stage18R42Source}
	}
	cache := &installer.CacheStore{
		CacheDir: opts.cacheDir,
		Policy: installer.TrustPolicy{
			AllowedSources: allowed,
			Offline:        opts.offline,
		},
		Fetcher: opts.releaseServer.fetcher(t),
	}
	resolver := worker.NewVersionedExecutorResolver(worker.VersionedExecutorOptions{
		Cache:              cache,
		MaxPooledExecutors: 8,
		IdleTTL:            time.Minute,
		Launcher:           rig.launcher,
	})
	helperResolver := worker.NewVersionedHostHelperResolver(worker.VersionedHostHelperOptions{
		Cache:          cache,
		AllowedSources: opts.helperSources,
	})
	w, err := worker.NewTaskWorker(worker.Options{
		ProcessID:              stage18WorkerPID,
		AppID:                  stage18WorkerAppID,
		Executors:              executor.NewBuiltinExecutor(),
		Registry:               reg,
		Tasks:                  tasks,
		Capacity:               stage18Capacity(),
		BlobStore:              blobStore,
		SecretResolver:         secrets.NewHostResolver(secrets.HostResolverOptions{}),
		VersionedExecutors:     resolver,
		VersionedHostHelpers:   helperResolver,
		AllowedExecutorSources: append([]string(nil), allowed...),
		SandboxPolicy:          worker.WorkerSandboxPolicy{ScratchRoot: t.TempDir()},
	})
	require.NoError(t, err)
	t.Cleanup(w.Stop)
	_, err = w.RegisterOnce(ctx)
	require.NoError(t, err)
	rig.worker = w
	rig.resolver = resolver
	rig.handler = w.MuxWithAppToken(stage18AppToken)
	invoker.setHandler(stage18WorkerAppID, rig.handler)
	return rig
}

func (r *stage18Rig) launcher(ctx context.Context, binary string) (executor.TaskExecutor, error) {
	r.launches.Add(1)
	if r.barrierAddr == "" {
		return stage18Launcher(ctx, binary)
	}
	return stage18LaunchPlugin(ctx, binary, map[string]string{stage18BarrierEnv: r.barrierAddr})
}

func stage18Capacity() worker.Capacity {
	return worker.Capacity{
		MaxConcurrency:         8,
		TotalMilliCPU:          8000,
		AllocatableMilliCPU:    8000,
		TotalMemoryBytes:       1 << 30,
		AllocatableMemoryBytes: 1 << 30,
		Attributes:             map[string]string{"runtime": "host"},
	}
}

func stage18Request(ctx context.Context, handler http.Handler, ns, method, path string, body any) (*httptest.ResponseRecorder, error) {
	var input []byte
	if body != nil {
		var err error
		input, err = json.Marshal(body)
		if err != nil {
			return nil, err
		}
	}
	req := httptest.NewRequestWithContext(ctx, method, path, bytes.NewReader(input))
	req.Header.Set("Authorization", "Bearer "+stage18TokenFor(ns))
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec, nil
}

func (r *stage18Rig) submit(spec model.TaskSpec) {
	r.t.Helper()
	require.NoError(r.t, r.submitErr(spec))
}

func (r *stage18Rig) submitErr(spec model.TaskSpec) error {
	req := task.SubmitTaskReq{Spec: spec, IssuedAt: stage18Now(), SubmitDeadline: stage18Now().Add(time.Minute)}
	rec, err := stage18Request(r.ctx, r.srv.PublicHandler(), spec.Owner.Namespace, http.MethodPost, "/api/v1/tasks", req)
	if err != nil {
		return err
	}
	if rec.Code != http.StatusOK {
		return fmt.Errorf("submit %s: status %d: %s", spec.TaskID, rec.Code, strings.TrimSpace(rec.Body.String()))
	}
	var resp task.SubmitTaskResp
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		return fmt.Errorf("decode submit %s: %w", spec.TaskID, err)
	}
	if !resp.Accepted {
		return fmt.Errorf("submit %s rejected: %s", spec.TaskID, resp.Reason)
	}
	if resp.TaskID != spec.TaskID {
		return fmt.Errorf("submit %s returned task id %q", spec.TaskID, resp.TaskID)
	}
	return nil
}

func (r *stage18Rig) listProcesses() *registry.ListProcessesResp {
	r.t.Helper()
	listed, err := r.reg.ListProcesses(r.ctx, &registry.ListProcessesReq{})
	require.NoError(r.t, err)
	return listed
}

func (r *stage18Rig) awaitPendingRejection(taskID, source string) registry.PendingClaim {
	r.t.Helper()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for {
		r.step()
		listed := r.listProcesses()
		for _, claim := range listed.PendingQueue {
			if claim.OwnerActorID == taskID && claim.ExecutorSource == source &&
				claim.Attempts > 0 && claim.LastRejections.UnsupportedExecutor > 0 {
				return claim
			}
		}
		select {
		case <-r.ctx.Done():
			r.t.Fatalf("registry rejection for %s did not appear", taskID)
			return registry.PendingClaim{}
		case <-deadline.C:
			r.t.Fatalf("registry rejection for %s did not appear", taskID)
			return registry.PendingClaim{}
		case <-tick.C:
		}
	}
}

func (r *stage18Rig) getTask(ns, id string) task.GetTaskResp {
	r.t.Helper()
	rec, err := stage18Request(r.ctx, r.srv.PublicHandler(), ns, http.MethodGet, "/api/v1/tasks/"+url.PathEscape(id), nil)
	require.NoError(r.t, err)
	require.Equal(r.t, http.StatusOK, rec.Code, rec.Body.String())
	var resp task.GetTaskResp
	require.NoError(r.t, json.Unmarshal(rec.Body.Bytes(), &resp), rec.Body.String())
	return resp
}

func (r *stage18Rig) step() {
	r.t.Helper()
	_ = r.disp.Step(r.ctx)
}

func (r *stage18Rig) awaitTask(ns, id string, match func(task.GetTaskResp) bool) task.GetTaskResp {
	r.t.Helper()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	var last task.GetTaskResp
	for {
		r.step()
		last = r.getTask(ns, id)
		if match(last) {
			return last
		}
		select {
		case <-r.ctx.Done():
			r.t.Fatalf("%s did not converge: status=%s ready=%t last=%q terminal=%+v", id, last.Status, last.Ready, last.LastAttemptReason, last.Terminal)
			return last
		case <-tick.C:
		}
	}
}

func (r *stage18Rig) awaitSucceeded(ns, id string) task.GetTaskResp {
	r.t.Helper()
	return r.awaitTask(ns, id, func(v task.GetTaskResp) bool {
		return v.Status == model.TaskStatusSucceeded
	})
}

func (r *stage18Rig) awaitLastAttemptReason(ns, id, contains string) task.GetTaskResp {
	r.t.Helper()
	return r.awaitTask(ns, id, func(v task.GetTaskResp) bool {
		return strings.Contains(v.LastAttemptReason, contains) || strings.Contains(stage18TerminalError(v), contains)
	})
}

func (r *stage18Rig) awaitStartError(after int, contains string) string {
	r.t.Helper()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		r.step()
		for _, errText := range r.invoker.newStartErrors(after) {
			if strings.Contains(errText, contains) {
				return errText
			}
		}
		select {
		case <-r.ctx.Done():
			r.t.Fatalf("no worker start error containing %q after %d attempts", contains, r.invoker.startErrorCount())
			return ""
		case <-tick.C:
		}
	}
}

func stage18TerminalError(v task.GetTaskResp) string {
	if v.Terminal != nil && v.Terminal.ErrorMessage != "" {
		return v.Terminal.ErrorMessage
	}
	return v.LastAttemptReason
}

func stage18ReadEvidence(t *testing.T, root string) []stage18Evidence {
	t.Helper()
	var out []stage18Evidence
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		name := entry.Name()
		if !strings.HasPrefix(name, "stage18-evidence-") && !strings.HasPrefix(name, "stage18-helper-") {
			return nil
		}
		if !strings.HasSuffix(name, ".json") {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		var ev stage18Evidence
		if err := json.Unmarshal(raw, &ev); err != nil {
			return fmt.Errorf("decode evidence %s: %w", path, err)
		}
		out = append(out, ev)
		return nil
	})
	require.NoError(t, err)
	sort.Slice(out, func(i, j int) bool {
		if out[i].WrittenAt.Equal(out[j].WrittenAt) {
			return out[i].TaskID+out[i].Kind < out[j].TaskID+out[j].Kind
		}
		return out[i].WrittenAt.Before(out[j].WrittenAt)
	})
	return out
}

func stage18ExecuteEvidence(records []stage18Evidence) map[string]stage18Evidence {
	out := make(map[string]stage18Evidence)
	for _, ev := range records {
		if ev.Kind == "execute" {
			out[ev.TaskID] = ev
		}
	}
	return out
}

func stage18HelperEvidence(records []stage18Evidence) []stage18Evidence {
	var out []stage18Evidence
	for _, ev := range records {
		if ev.Kind == "host-helper" {
			out = append(out, ev)
		}
	}
	return out
}

func stage18FindCachedBinary(t *testing.T, cacheDir, version, binaryName string) string {
	t.Helper()
	var found string
	err := filepath.WalkDir(cacheDir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || entry.Name() != binaryName {
			return nil
		}
		sep := string(filepath.Separator)
		if strings.Contains(path, sep+version+sep) {
			found = path
		}
		return nil
	})
	require.NoError(t, err)
	require.NotEmpty(t, found, "cached binary %s@%s not found under %s", binaryName, version, cacheDir)
	return found
}

func stage18TaskSpec(ns, name string, ref model.PluginRef, executorName string, payload any) model.TaskSpec {
	raw := json.RawMessage(`{}`)
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			panic(err)
		}
		raw = encoded
	}
	return model.TaskSpec{
		TaskID:      stage18TaskID(ns, name),
		Owner:       model.OwnerRef{Namespace: ns, Kind: "stage18.workload", ID: name},
		Executor:    executorName,
		ExecutorRef: &ref,
		Generation:  1,
		Payload:     raw,
		Resources:   model.ResourceRequest{MilliCPU: 100},
	}
}

func stage18AssertEvidenceIdentity(t *testing.T, ev stage18Evidence, marker stage18ReleaseMarker, sha string) {
	t.Helper()
	require.Equal(t, marker.Role, ev.ReleaseRole)
	require.Equal(t, marker.Source, ev.ReleaseSource)
	require.Equal(t, marker.Version, ev.ReleaseVersion)
	require.Equal(t, marker.Build, ev.BuildMarker)
	require.Equal(t, sha, ev.ArtifactSHA256)
}

func stage18RegularFiles(t *testing.T, root string) []string {
	t.Helper()
	var files []string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !entry.IsDir() {
			files = append(files, path)
		}
		return nil
	})
	require.NoError(t, err)
	return files
}

// TestStage18SharedCluster_MultiVersionAndTenantIsolation verifies that one
// shared nib cluster can run multiple control-plane executor versions and
// tenants from a single dynamic allowlist, with per-tenant process isolation
// and verified cache reuse across a second submission wave.
func TestStage18SharedCluster_MultiVersionAndTenantIsolation(t *testing.T) {
	t.Setenv("SOFA_GIT_TOKEN", stage18SofaSecret)

	// Stage 18 Track A gate: nib/ stays in the monorepo until extraction.
	require.DirExists(t, filepath.Join(stage18RepoRoot(t), "nib", "cmd", "nib"))

	self, err := os.Executable()
	require.NoError(t, err)
	require.FileExists(t, self)
	platform := stage18Platform()
	sofaBinary := stage18BinaryName(stage18SofaBinary)
	r42Binary := stage18BinaryName(stage18R42Binary)

	marker010 := stage18MarkerFor(stage18SofaBinary, stage18SofaSource, "0.1.0")
	marker020 := stage18MarkerFor(stage18SofaBinary, stage18SofaSource, "0.2.0")
	markerR42 := stage18MarkerFor(stage18R42Binary, stage18R42Source, "0.1.0")
	fixture010, sha010 := stage18WriteFixtureBinary(t, self, marker010)
	fixture020, sha020 := stage18WriteFixtureBinary(t, self, marker020)
	fixtureR42, shaR42 := stage18WriteFixtureBinary(t, self, markerR42)
	require.NotEqual(t, sha010, sha020, "sofa 0.1.0 and 0.2.0 fixtures must have distinct pinned digests")
	require.NotEqual(t, sha010, shaR42, "sofa and r42 fixtures must have distinct pinned digests")
	require.NotEqual(t, sha020, shaR42, "sofa 0.2.0 and r42 fixtures must have distinct pinned digests")

	path010 := stage18ImplicitReleasePath(stage18SofaSource, "0.1.0", sofaBinary)
	explicitURL020 := stage18ExplicitAssetURL(stage18SofaSource, "0.2.0", sofaBinary+"-0.2.0_"+platform)
	path020 := stage18URLPath(t, explicitURL020)
	pathR42 := stage18ImplicitReleasePath(stage18R42Source, "0.1.0", r42Binary)

	releases := newStage18ReleaseServer(t)
	releases.publishFile(path010, fixture010)
	releases.publishFile(path020, fixture020)
	releases.publishFile(pathR42, fixtureR42)

	sofa010 := stage18PluginRef(stage18SofaSource, "0.1.0", sofaBinary, platform, sha010)
	sofa020 := stage18PluginRefExplicit(stage18SofaSource, "0.2.0", sofaBinary, platform, sha020, explicitURL020)
	r42010 := stage18PluginRef(stage18R42Source, "0.1.0", r42Binary, platform, shaR42)

	barrier := newStage18Barrier(t)
	rig := newStage18Rig(t, stage18RigOptions{
		cacheDir:       t.TempDir(),
		releaseServer:  releases,
		allowedSources: []string{stage18SofaSource, stage18R42Source},
		helperSources:  map[string][]string{stage18HelperName: {stage18SofaSource}},
		barrierAddr:    barrier.Addr(),
	})

	helperTask := stage18TaskSpec("sofa", "sofa-010-helper", sofa010, stage18SofaExecutor, map[string]any{
		"host_helper": map[string]any{
			"name":         stage18HelperName,
			"secret_name":  "git_token",
			"secret_scope": model.SecretScopeHostHelper,
		},
	})
	helperTask.HostHelperRefs = map[string]model.PluginRef{stage18HelperName: sofa010}
	helperTask.SecretRefs = []model.SecretRef{{
		Name: "git_token", Source: "SOFA_GIT_TOKEN", Scope: model.SecretScopeHostHelper,
	}}
	sofa020Task := stage18TaskSpec("sofa", "sofa-020", sofa020, stage18SofaExecutor, nil)
	sofaBTask := stage18TaskSpec("sofa-b", "sofa-b-010", sofa010, stage18SofaExecutor, nil)
	r42Task := stage18TaskSpec("r42", "r42-010", r42010, stage18R42Executor, nil)

	// Submit all four routes concurrently and hold each Execute RPC at a
	// deterministic loopback barrier. Every route must enter Execute before
	// the barrier opens, proving genuine overlap across the four routes.
	firstWave := []model.TaskSpec{helperTask, sofa020Task, sofaBTask, r42Task}
	startSubmits := make(chan struct{})
	submitErrs := make(chan error, len(firstWave))
	var submitWG sync.WaitGroup
	for _, spec := range firstWave {
		submitWG.Add(1)
		go func(spec model.TaskSpec) {
			defer submitWG.Done()
			<-startSubmits
			submitErrs <- rig.submitErr(spec)
		}(spec)
	}
	close(startSubmits)
	submitWG.Wait()
	close(submitErrs)
	for err := range submitErrs {
		require.NoError(t, err)
	}

	stepDone := make(chan struct{})
	go func() {
		defer close(stepDone)
		tick := time.NewTicker(5 * time.Millisecond)
		defer tick.Stop()
		for {
			rig.step()
			select {
			case <-barrier.Released():
				return
			case <-rig.ctx.Done():
				return
			case <-tick.C:
			}
		}
	}()

	entered := make(map[string]stage18BarrierEntry, len(firstWave))
	barrierDeadline := time.NewTimer(5 * time.Second)
	defer barrierDeadline.Stop()
	for len(entered) < len(firstWave) {
		select {
		case entry := <-barrier.entries:
			entered[entry.TaskID] = entry
		case <-barrierDeadline.C:
			t.Fatalf("only %d/%d routes entered Execute before barrier timeout: %+v", len(entered), len(firstWave), entered)
		}
	}

	expectedIdentity := map[string]struct {
		marker stage18ReleaseMarker
		sha    string
	}{
		helperTask.TaskID:  {marker: marker010, sha: sha010},
		sofa020Task.TaskID: {marker: marker020, sha: sha020},
		sofaBTask.TaskID:   {marker: marker010, sha: sha010},
		r42Task.TaskID:     {marker: markerR42, sha: shaR42},
	}
	barrierPIDs := make(map[int]string, len(firstWave))
	for taskID, want := range expectedIdentity {
		entry, ok := entered[taskID]
		require.True(t, ok, "route %s did not enter Execute before the completion barrier opened", taskID)
		require.Equal(t, want.marker.Role, entry.Role)
		require.Equal(t, want.marker, entry.Marker)
		require.Equal(t, want.sha, entry.ArtifactSHA256)
		require.NotZero(t, entry.PID)
		if other, dup := barrierPIDs[entry.PID]; dup {
			t.Fatalf("concurrent routes %s and %s share PID %d", taskID, other, entry.PID)
		}
		barrierPIDs[entry.PID] = taskID
	}
	barrier.Release()
	<-stepDone
	for _, spec := range firstWave {
		rig.awaitSucceeded(spec.Owner.Namespace, spec.TaskID)
	}

	evidence := stage18ReadEvidence(t, rig.cacheDir)
	execByTask := stage18ExecuteEvidence(evidence)
	require.Len(t, execByTask, 4)
	helpers := stage18HelperEvidence(evidence)
	require.Len(t, helpers, 1, "sofa-executor@0.1.0 must invoke host-helper git-credential exactly once")

	// HostHelper call ran the versioned plugin binary with the fixed
	// `host-helper <name>` argv and carried only the non-secret env reply.
	helperExec := execByTask[helperTask.TaskID]
	stage18AssertEvidenceIdentity(t, helperExec, marker010, sha010)
	stage18AssertEvidenceIdentity(t, helpers[0], marker010, sha010)
	require.Equal(t, []string{"host-helper", stage18HelperName}, helpers[0].Args)
	require.Equal(t, stage18SHA256([]byte(stage18SofaSecret)), helpers[0].SecretSHA256)
	require.Equal(t, sofaBinary, filepath.Base(helpers[0].Binary))
	require.Equal(t, sofaBinary, filepath.Base(helperExec.Binary))
	require.Equal(t, []string{stage18HelperEnv}, helperExec.HelperEnv)
	require.Equal(t, "sofa", helperExec.Namespace)
	require.Equal(t, "0.1.0", helperExec.Version)
	require.Equal(t, stage18SofaSource, helperExec.Source)
	require.NotEqual(t, helperExec.PID, helpers[0].PID)

	exec020 := execByTask[sofa020Task.TaskID]
	stage18AssertEvidenceIdentity(t, exec020, marker020, sha020)
	require.Equal(t, "0.2.0", exec020.Version)
	require.Equal(t, sofaBinary, filepath.Base(exec020.Binary))
	require.NotEqual(t, marker010.Build, marker020.Build)

	execSofaB := execByTask[sofaBTask.TaskID]
	stage18AssertEvidenceIdentity(t, execSofaB, marker010, sha010)
	require.Equal(t, "sofa-b", execSofaB.Namespace)
	require.Equal(t, "0.1.0", execSofaB.Version)
	require.Equal(t, helperExec.BuildMarker, execSofaB.BuildMarker)

	execR42 := execByTask[r42Task.TaskID]
	stage18AssertEvidenceIdentity(t, execR42, markerR42, shaR42)
	require.Equal(t, "r42", execR42.Namespace)
	require.Equal(t, stage18R42Source, execR42.Source)
	require.Equal(t, r42Binary, filepath.Base(execR42.Binary))
	require.NotEqual(t, marker010.Build, markerR42.Build)

	// Four distinct (namespace, source, version, sha256) keys must map to four
	// distinct OS processes. In particular the same sofa-executor@0.1.0 binary
	// must not be shared across the sofa and sofa-b tenants.
	pids := map[string]int{
		"sofa-010":   helperExec.PID,
		"sofa-020":   exec020.PID,
		"sofa-b-010": execSofaB.PID,
		"r42-010":    execR42.PID,
	}
	for taskID, ev := range execByTask {
		require.Equal(t, entered[taskID].PID, ev.PID, "evidence PID for %s must match the Execute barrier PID", taskID)
	}
	require.NotZero(t, pids["sofa-010"])
	seenPIDs := make(map[int]string, len(pids))
	for label, pid := range pids {
		if other, dup := seenPIDs[pid]; dup {
			t.Fatalf("tenant processes %s and %s share PID %d", label, other, pid)
		}
		seenPIDs[pid] = label
	}

	// ProcessRegistryActor must record the worker's advertised allowlist.
	listed, err := rig.reg.ListProcesses(rig.ctx, &registry.ListProcessesReq{})
	require.NoError(t, err)
	require.Len(t, listed.Processes, 1)
	require.ElementsMatch(t, []string{stage18SofaSource, stage18R42Source}, listed.Processes[0].AllowedExecutorSources)

	firstWaveRequests := releases.totalRequests()
	require.EqualValues(t, 3, firstWaveRequests, "one verified download per unique release")
	require.ElementsMatch(t, []string{path010, path020, pathR42}, releases.requestPaths())
	for _, path := range []string{path010, path020, pathR42} {
		require.Equal(t, 1, releases.pathRequests(path), "exact release path %s must be fetched once", path)
	}
	transport := releases.ensureTransport(t)
	require.Empty(t, transport.rejectedURLs(), "production fetcher must not attempt external dials")
	require.ElementsMatch(t, []string{
		stage18ImplicitReleaseURL(stage18SofaSource, "0.1.0", sofaBinary),
		explicitURL020,
		stage18ImplicitReleaseURL(stage18R42Source, "0.1.0", r42Binary),
	}, transport.dialedURLs(), "the locked references must reach the release server at their exact version/platform URLs")

	// Prove the loopback transport refuses an external destination rather than
	// dialing it; the actual fetch path above must have recorded no rejections.
	probeClient := releases.client(t)
	_, probeErr := probeClient.Get("https://example.invalid/stage18-external-dial")
	require.ErrorContains(t, probeErr, "refused external dial")
	require.Equal(t, []string{"https://example.invalid/stage18-external-dial"}, transport.rejectedURLs())

	// Second wave: same versions must hit the local verified cache (zero new
	// downloads) and reuse the pooled per-tenant process.
	secondWave := []model.TaskSpec{
		stage18TaskSpec("sofa", "sofa-010-second", sofa010, stage18SofaExecutor, nil),
		stage18TaskSpec("sofa", "sofa-020-second", sofa020, stage18SofaExecutor, nil),
		stage18TaskSpec("sofa-b", "sofa-b-010-second", sofa010, stage18SofaExecutor, nil),
		stage18TaskSpec("r42", "r42-010-second", r42010, stage18R42Executor, nil),
	}
	for _, spec := range secondWave {
		rig.submit(spec)
	}
	for _, spec := range secondWave {
		rig.awaitSucceeded(spec.Owner.Namespace, spec.TaskID)
	}
	require.Equal(t, firstWaveRequests, releases.totalRequests(), "cache hits must not contact the release server")

	execAfter := stage18ExecuteEvidence(stage18ReadEvidence(t, rig.cacheDir))
	require.Equal(t, pids["sofa-010"], execAfter[secondWave[0].TaskID].PID)
	require.Equal(t, pids["sofa-020"], execAfter[secondWave[1].TaskID].PID)
	require.Equal(t, pids["sofa-b-010"], execAfter[secondWave[2].TaskID].PID)
	require.Equal(t, pids["r42-010"], execAfter[secondWave[3].TaskID].PID)
	stage18AssertEvidenceIdentity(t, execAfter[secondWave[0].TaskID], marker010, sha010)
	stage18AssertEvidenceIdentity(t, execAfter[secondWave[1].TaskID], marker020, sha020)
	stage18AssertEvidenceIdentity(t, execAfter[secondWave[2].TaskID], marker010, sha010)
	stage18AssertEvidenceIdentity(t, execAfter[secondWave[3].TaskID], markerR42, shaR42)

	// A fresh tenant process key must reuse the already-warm on-disk cache
	// without another release-server request while launching a new PID.
	warmSpec := stage18TaskSpec("sofa-c", "sofa-c-010-warm-cache", sofa010, stage18SofaExecutor, nil)
	rig.submit(warmSpec)
	rig.awaitSucceeded("sofa-c", warmSpec.TaskID)
	require.Equal(t, firstWaveRequests, releases.totalRequests(), "warm disk cache lookup must not contact the release server")
	warmExec := stage18ExecuteEvidence(stage18ReadEvidence(t, rig.cacheDir))[warmSpec.TaskID]
	stage18AssertEvidenceIdentity(t, warmExec, marker010, sha010)
	require.Equal(t, sofaBinary, filepath.Base(warmExec.Binary))
	require.NotContains(t, seenPIDs, warmExec.PID, "a fresh tenant process key must get a fresh live PID")
}

// TestStage18SharedCluster_SecurityFailClosed verifies the five Stage 18
// security boundaries: allowlist path-boundary matching, missing platform
// assets, download-time and cache-hit SHA-256 tampering, HostHelper policy
// isolation, and offline mode cache misses. Every denial must happen before
// any plugin execution or network fetch where applicable.
func TestStage18SharedCluster_SecurityFailClosed(t *testing.T) {
	t.Setenv("SOFA_GIT_TOKEN", stage18SofaSecret)
	t.Setenv("R42_GIT_TOKEN", stage18R42Secret)

	self, err := os.Executable()
	require.NoError(t, err)
	require.FileExists(t, self)
	platform := stage18Platform()
	sofaBinary := stage18BinaryName(stage18SofaBinary)
	r42Binary := stage18BinaryName(stage18R42Binary)

	marker010 := stage18MarkerFor(stage18SofaBinary, stage18SofaSource, "0.1.0")
	markerR42 := stage18MarkerFor(stage18R42Binary, stage18R42Source, "0.1.0")
	marker030 := stage18MarkerFor(stage18SofaBinary, stage18SofaSource, "0.3.0")
	marker090 := stage18MarkerFor(stage18SofaBinary, stage18SofaSource, "0.9.0")
	fixture010, sha010 := stage18WriteFixtureBinary(t, self, marker010)
	fixtureR42, shaR42 := stage18WriteFixtureBinary(t, self, markerR42)
	_, sha030 := stage18WriteFixtureBinary(t, self, marker030)
	fixture090, sha090 := stage18WriteFixtureBinary(t, self, marker090)
	require.NotEqual(t, sha010, shaR42)
	require.NotEqual(t, sha010, sha030)
	require.NotEqual(t, sha010, sha090)
	require.NotEqual(t, shaR42, sha030)
	require.NotEqual(t, shaR42, sha090)
	require.NotEqual(t, sha030, sha090)

	path010 := stage18ImplicitReleasePath(stage18SofaSource, "0.1.0", sofaBinary)
	pathR42 := stage18ImplicitReleasePath(stage18R42Source, "0.1.0", r42Binary)
	path030 := stage18ImplicitReleasePath(stage18SofaSource, "0.3.0", sofaBinary)
	path090 := stage18ImplicitReleasePath(stage18SofaSource, "0.9.0", sofaBinary)
	sofa010 := stage18PluginRef(stage18SofaSource, "0.1.0", sofaBinary, platform, sha010)
	r42010 := stage18PluginRef(stage18R42Source, "0.1.0", r42Binary, platform, shaR42)
	sofa030 := stage18PluginRef(stage18SofaSource, "0.3.0", sofaBinary, platform, sha030)
	sofa090 := stage18PluginRef(stage18SofaSource, "0.9.0", sofaBinary, platform, sha090)
	for _, ref := range []model.PluginRef{sofa010, r42010, sofa030, sofa090} {
		require.Empty(t, ref.Assets[platform].URL)
	}

	t.Run("AllowlistBoundaryAndPrefixForgery", func(t *testing.T) {
		ownerPrefix := "github.com/lonegunmanb"
		forgedSource := "github.com/lonegunmanb-evil/sofa-executor"
		evilSource := "github.com/evil/fake-executor"
		require.True(t, strings.HasPrefix(forgedSource, ownerPrefix))
		require.False(t, model.MatchAllowedSource(forgedSource, []string{ownerPrefix}))
		require.False(t, model.MatchAllowedSource(evilSource, []string{ownerPrefix}))
		require.True(t, model.MatchAllowedSource(stage18SofaSource, []string{ownerPrefix}))

		releases := newStage18ReleaseServer(t)
		releases.publishFile(path010, fixture010)
		rig := newStage18Rig(t, stage18RigOptions{
			cacheDir:       t.TempDir(),
			releaseServer:  releases,
			allowedSources: []string{ownerPrefix},
			helperSources:  map[string][]string{stage18HelperName: {ownerPrefix}},
		})
		evil := stage18PluginRef(evilSource, "0.1.0", stage18BinaryName("fake-executor"), platform, sha010)
		prefixForged := stage18PluginRef(forgedSource, "0.1.0", sofaBinary, platform, sha010)
		evilTask := stage18TaskSpec("sofa", "evil-source", evil, stage18SofaExecutor, nil)
		forgedTask := stage18TaskSpec("sofa", "forged-prefix", prefixForged, stage18SofaExecutor, nil)
		rig.submit(evilTask)
		rig.submit(forgedTask)
		for _, spec := range []model.TaskSpec{evilTask, forgedTask} {
			claim := rig.awaitPendingRejection(spec.TaskID, spec.ExecutorRef.Source)
			require.Greater(t, claim.Attempts, 0)
			require.Greater(t, claim.LastRejections.UnsupportedExecutor, 0)
			resp := rig.getTask(spec.Owner.Namespace, spec.TaskID)
			require.Equal(t, model.TaskStatusQueued, resp.Status)
			require.Empty(t, resp.LeaseID)
		}
		listed := rig.listProcesses()
		require.Empty(t, listed.Leases)
		require.Zero(t, rig.invoker.starts.Load())
		require.Zero(t, rig.launches.Load())
		require.Zero(t, releases.totalRequests())

		for index, ref := range []model.PluginRef{evil, prefixForged} {
			directSpec := stage18TaskSpec("sofa", fmt.Sprintf("direct-denied-%d", index), ref, stage18SofaExecutor, nil)
			direct := worker.StartTaskReq{
				TaskID: directSpec.TaskID, Generation: 1, Attempt: 1,
				LeaseID: fmt.Sprintf("lease-denied-%d", index), LeaseKey: fmt.Sprintf("key-denied-%d", index),
				ProcessID: stage18WorkerPID, Spec: directSpec,
			}
			rec, startErr := rig.invoker.callWithHandler(rig.ctx, rig.handler, "/start_task", direct)
			require.Error(t, startErr)
			require.Equal(t, http.StatusUnprocessableEntity, rec.Code)
			require.Contains(t, rec.Body.String(), "UNSUPPORTED_EXECUTOR")
		}
		require.Zero(t, rig.invoker.starts.Load())
		require.Zero(t, rig.launches.Load())
		require.Zero(t, releases.totalRequests())
		require.Empty(t, stage18ReadEvidence(t, rig.cacheDir))

		validTask := stage18TaskSpec("sofa", "allowed-owner-descendant", sofa010, stage18SofaExecutor, nil)
		rig.submit(validTask)
		rig.awaitSucceeded("sofa", validTask.TaskID)
		require.EqualValues(t, 1, rig.invoker.starts.Load())
		require.EqualValues(t, 1, rig.launches.Load())
		require.EqualValues(t, 1, releases.totalRequests())
		require.Equal(t, []string{path010}, releases.requestPaths())
		exec := stage18ExecuteEvidence(stage18ReadEvidence(t, rig.cacheDir))[validTask.TaskID]
		stage18AssertEvidenceIdentity(t, exec, marker010, sha010)
		require.Equal(t, sofaBinary, filepath.Base(exec.Binary))

		listed = rig.listProcesses()
		require.NotEmpty(t, listed.PendingQueue)
		for _, spec := range []model.TaskSpec{evilTask, forgedTask} {
			for _, lease := range listed.Leases {
				require.NotEqual(t, spec.TaskID, lease.OwnerActorID)
			}
			found := false
			for _, claim := range listed.PendingQueue {
				if claim.OwnerActorID == spec.TaskID {
					found = true
					require.Greater(t, claim.LastRejections.UnsupportedExecutor, 0)
				}
			}
			require.True(t, found, "registry must retain the rejected pending claim for %s", spec.TaskID)
		}
	})

	t.Run("MissingPlatformAsset", func(t *testing.T) {
		releases := newStage18ReleaseServer(t)
		rig := newStage18Rig(t, stage18RigOptions{
			cacheDir:       t.TempDir(),
			releaseServer:  releases,
			allowedSources: []string{stage18SofaSource},
			helperSources:  map[string][]string{stage18HelperName: {stage18SofaSource}},
		})
		missing := stage18PluginRef(stage18SofaSource, "0.1.0", sofaBinary, stage18ForeignPlatform(), sha010)
		require.ErrorContains(t, rig.resolver.CanAdmit(&missing), "has no asset for platform")
		spec := stage18TaskSpec("sofa", "missing-platform", missing, stage18SofaExecutor, nil)
		rig.submit(spec)
		startErr := rig.awaitStartError(0, "unsupported executor")
		require.Contains(t, startErr, "UNSUPPORTED_EXECUTOR")
		require.Greater(t, rig.invoker.starts.Load(), int64(0))
		resp := rig.getTask("sofa", spec.TaskID)
		require.NotEqual(t, model.TaskStatusSucceeded, resp.Status)
		require.Zero(t, releases.totalRequests(), "platform check must precede any download")
		require.Zero(t, rig.launches.Load())
		require.Empty(t, stage18ReadEvidence(t, rig.cacheDir))
	})

	t.Run("SHA256TamperedDownload", func(t *testing.T) {
		releases := newStage18ReleaseServer(t)
		releases.publishData(path030, []byte("stage18-tampered-download"))
		rig := newStage18Rig(t, stage18RigOptions{
			cacheDir:       t.TempDir(),
			releaseServer:  releases,
			allowedSources: []string{stage18SofaSource},
			helperSources:  map[string][]string{stage18HelperName: {stage18SofaSource}},
		})
		spec := stage18TaskSpec("sofa", "tampered-download", sofa030, stage18SofaExecutor, nil)
		rig.submit(spec)
		startErr := rig.awaitStartError(0, "sha256 mismatch")
		require.Contains(t, strings.ToLower(startErr), "sha256 mismatch")
		resp := rig.getTask("sofa", spec.TaskID)
		require.NotEqual(t, model.TaskStatusSucceeded, resp.Status)
		require.EqualValues(t, 1, releases.totalRequests())
		require.Equal(t, 1, releases.pathRequests(path030))
		require.Zero(t, rig.launches.Load())
		require.Empty(t, stage18ReadEvidence(t, rig.cacheDir), "tampered plugin must never execute")
	})

	t.Run("SHA256TamperedCacheHit", func(t *testing.T) {
		releases := newStage18ReleaseServer(t)
		releases.publishFile(path010, fixture010)
		cacheDir := t.TempDir()
		warmRig := newStage18Rig(t, stage18RigOptions{
			cacheDir:       cacheDir,
			releaseServer:  releases,
			allowedSources: []string{stage18SofaSource},
			helperSources:  map[string][]string{stage18HelperName: {stage18SofaSource}},
		})
		warm := stage18TaskSpec("sofa", "tamper-warm", sofa010, stage18SofaExecutor, nil)
		warmRig.submit(warm)
		warmRig.awaitSucceeded("sofa", warm.TaskID)
		require.EqualValues(t, 1, releases.totalRequests())
		warmExec := stage18ExecuteEvidence(stage18ReadEvidence(t, cacheDir))[warm.TaskID]
		stage18AssertEvidenceIdentity(t, warmExec, marker010, sha010)
		cached := stage18FindCachedBinary(t, cacheDir, "0.1.0", sofaBinary)
		before := stage18ReadEvidence(t, cacheDir)
		require.NotEmpty(t, before)
		downloadsBefore := releases.totalRequests()

		// Quiesce the pooled fixture process before replacing the cached file so
		// the Windows executable lock cannot mask the digest-mismatch check.
		warmRig.worker.Stop()
		tampered := filepath.Join(t.TempDir(), stage18BinaryName("tampered-cache"))
		require.NoError(t, os.WriteFile(tampered, []byte("stage18-tampered-cache"), 0o755))
		require.NoError(t, os.Remove(cached))
		require.NoError(t, os.Rename(tampered, cached))

		secondRig := newStage18Rig(t, stage18RigOptions{
			cacheDir:       cacheDir,
			releaseServer:  releases,
			allowedSources: []string{stage18SofaSource},
			helperSources:  map[string][]string{stage18HelperName: {stage18SofaSource}},
		})
		second := stage18TaskSpec("sofa", "tamper-cache-hit", sofa010, stage18SofaExecutor, nil)
		secondRig.submit(second)
		startErr := secondRig.awaitStartError(0, "cached plugin binary")
		require.Contains(t, strings.ToLower(startErr), "sha256 mismatch")
		resp := secondRig.getTask("sofa", second.TaskID)
		require.NotEqual(t, model.TaskStatusSucceeded, resp.Status)
		require.Equal(t, downloadsBefore, releases.totalRequests(), "corrupted cache must fail closed without re-downloading")
		require.Zero(t, secondRig.launches.Load())
		after := stage18ReadEvidence(t, cacheDir)
		require.Len(t, after, len(before), "tampered cached binary must never execute")
	})

	t.Run("UnauthorizedHostHelper", func(t *testing.T) {
		releases := newStage18ReleaseServer(t)
		releases.publishFile(pathR42, fixtureR42)
		rig := newStage18Rig(t, stage18RigOptions{
			cacheDir:       t.TempDir(),
			releaseServer:  releases,
			allowedSources: []string{stage18SofaSource, stage18R42Source},
			helperSources:  map[string][]string{stage18HelperName: {stage18SofaSource}},
		})
		spec := stage18TaskSpec("r42", "r42-host-helper", r42010, stage18R42Executor, map[string]any{
			"host_helper": map[string]any{
				"name":         stage18HelperName,
				"secret_name":  "git_token",
				"secret_scope": model.SecretScopeHostHelper,
			},
		})
		// r42-executor is allowed as an executor source but never as a
		// HostHelper source for git-credential.
		spec.HostHelperRefs = map[string]model.PluginRef{stage18HelperName: r42010}
		spec.SecretRefs = []model.SecretRef{{
			Name: "git_token", Source: "R42_GIT_TOKEN", Scope: model.SecretScopeHostHelper,
		}}
		rig.submit(spec)
		resp := rig.awaitTask("r42", spec.TaskID, func(v task.GetTaskResp) bool {
			return v.Status == model.TaskStatusFailed
		})
		message := stage18TerminalError(resp)
		require.Contains(t, message, "host helper")
		require.Contains(t, message, "is not allowed")
		require.EqualValues(t, 1, releases.totalRequests())
		require.Equal(t, []string{pathR42}, releases.requestPaths())
		require.EqualValues(t, 1, rig.launches.Load())
		helpers := stage18HelperEvidence(stage18ReadEvidence(t, rig.cacheDir))
		require.Empty(t, helpers, "rejected HostHelper must never launch the helper binary")
		exec := stage18ExecuteEvidence(stage18ReadEvidence(t, rig.cacheDir))[spec.TaskID]
		stage18AssertEvidenceIdentity(t, exec, markerR42, shaR42)
		require.Equal(t, r42Binary, filepath.Base(exec.Binary))
	})

	t.Run("OfflineMissingCache", func(t *testing.T) {
		releases := newStage18ReleaseServer(t)
		releases.publishFile(path010, fixture010)
		releases.publishFile(path090, fixture090)
		cacheDir := t.TempDir()
		rig := newStage18Rig(t, stage18RigOptions{
			cacheDir:       cacheDir,
			releaseServer:  releases,
			allowedSources: []string{stage18SofaSource},
			helperSources:  map[string][]string{stage18HelperName: {stage18SofaSource}},
			offline:        true,
		})
		require.Len(t, rig.listProcesses().Processes, 1)
		require.Empty(t, stage18RegularFiles(t, cacheDir))

		spec := stage18TaskSpec("sofa", "offline-missing", sofa090, stage18SofaExecutor, nil)
		req := worker.StartTaskReq{
			TaskID: spec.TaskID, Generation: 1, Attempt: 1, LeaseID: "lease-offline", LeaseKey: "key-offline",
			ProcessID: stage18WorkerPID, Spec: spec,
		}
		rec, callErr := rig.invoker.callWithHandler(rig.ctx, rig.handler, "/start_task", req)
		require.Error(t, callErr)
		require.Equal(t, http.StatusUnprocessableEntity, rec.Code)
		require.Contains(t, rec.Body.String(), "UNSUPPORTED_EXECUTOR")
		require.Contains(t, strings.ToLower(rec.Body.String()), "not cached")
		require.Contains(t, strings.ToLower(rec.Body.String()), "offline")
		require.Zero(t, releases.totalRequests(), "offline mode must reject before any HTTP attempt")
		require.Zero(t, rig.launches.Load())
		require.Empty(t, stage18ReadEvidence(t, cacheDir))
		require.Empty(t, stage18RegularFiles(t, cacheDir))

		resp, getErr := http.Get(releases.ts.URL + path010)
		require.NoError(t, getErr)
		defer func() { _ = resp.Body.Close() }()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.EqualValues(t, 1, releases.totalRequests(), "valid loopback release must be observable after the zero-attempt denial")
		require.Equal(t, 1, releases.pathRequests(path010))
	})

	t.Run("UnknownRelease404IsCounted", func(t *testing.T) {
		releases := newStage18ReleaseServer(t)
		releases.publishFile(path010, fixture010)
		rig := newStage18Rig(t, stage18RigOptions{
			cacheDir:       t.TempDir(),
			releaseServer:  releases,
			allowedSources: []string{stage18SofaSource},
			helperSources:  map[string][]string{stage18HelperName: {stage18SofaSource}},
		})
		spec := stage18TaskSpec("sofa", "online-missing-release", sofa090, stage18SofaExecutor, nil)
		req := worker.StartTaskReq{
			TaskID: spec.TaskID, Generation: 1, Attempt: 1, LeaseID: "lease-404", LeaseKey: "key-404",
			ProcessID: stage18WorkerPID, Spec: spec,
		}
		rec, callErr := rig.invoker.callWithHandler(rig.ctx, rig.handler, "/start_task", req)
		require.Error(t, callErr)
		require.Equal(t, http.StatusUnprocessableEntity, rec.Code)
		require.Contains(t, rec.Body.String(), "UNSUPPORTED_EXECUTOR")
		require.Contains(t, rec.Body.String(), "404")
		require.EqualValues(t, 1, releases.totalRequests(), "unknown release URL must still be counted")
		require.Equal(t, 1, releases.pathRequests(path090))
		require.Zero(t, releases.pathServed(path090))
		require.Zero(t, rig.launches.Load())
		require.Empty(t, stage18ReadEvidence(t, rig.cacheDir))
	})
}

func (i *stage18Invoker) callWithHandler(
	ctx context.Context,
	handler http.Handler,
	path string,
	body any,
) (*httptest.ResponseRecorder, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, path, bytes.NewReader(raw))
	req.Header.Set(common.APITokenKey, stage18AppToken)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code >= 400 {
		return rec, fmt.Errorf("worker %s: %d %s", path, rec.Code, strings.TrimSpace(rec.Body.String()))
	}
	return rec, nil
}
