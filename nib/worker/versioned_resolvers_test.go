package worker

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
	pluginpb "github.com/lonegunmanb/sofa/nib/pkg/nibexecutor/v1"
	"github.com/lonegunmanb/sofa/nib/plugin/installer"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/executor/process"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
)

const (
	versionedLaunchFile       = "303c-launch-observer"
	versionedStartedFile      = "303c-child-started"
	versionedInteractModeFile = "303c-interact-mode"
	versionedInteractGateFile = "303c-interact-gate"
	versionedHelperInvoked    = "303c-helper-invoked"
	versionedFixtureSource    = "github.com/example/executor"
	versionedFixtureBinary    = "nib-303c-fixture.exe"
	versionedWatchdog         = 12 * time.Second
)

func init() {
	endpoint := os.Getenv("NIB_EXECUTOR_ENDPOINT")
	if filepath.Base(os.Args[0]) != versionedFixtureBinary {
		return
	}
	if endpoint == "" {
		if len(os.Args) > 1 && os.Args[1] == "host-helper" {
			os.Exit(serveVersionedHostHelperFixture())
		}
		return
	}
	if err := serveVersionedPIDFixture(endpoint); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	os.Exit(0)
}

// The resolver launches a verified binary directly, without test-only arguments.
// Use the installed fixture basename to keep this entry separate from TestMain.
func versionedTestLauncher(ctx context.Context, binary string) (executor.TaskExecutor, error) {
	proc, err := process.New(process.Config{Plugins: []process.PluginConfig{{
		Name:    filepath.Base(binary),
		Command: binary,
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

func serveVersionedPIDFixture(endpoint string) error {
	network, address, _ := strings.Cut(endpoint, "://")
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	var lc net.ListenConfig
	listener, err := lc.Listen(ctx, network, address)
	if err != nil {
		return err
	}
	server := grpc.NewServer()
	observer, err := dialVersionedLaunchObserver()
	if err != nil {
		return err
	}
	if observer != nil {
		defer func() { _ = observer.Close() }()
	}
	interactMode, interactGate := readVersionedInteractConfig()
	pluginpb.RegisterExecutorPluginServer(server, versionedPIDFixture{
		observer:     observer,
		interactMode: interactMode,
		interactGate: interactGate,
	})
	cancel := context.AfterFunc(ctx, server.Stop)
	defer cancel()
	return server.Serve(listener)
}

// A marker beside the disposable cached executable configures its launch observer.
func dialVersionedLaunchObserver() (net.Conn, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	dir := filepath.Dir(self)
	address, err := os.ReadFile(filepath.Join(dir, versionedLaunchFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, versionedStartedFile), []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
		return nil, err
	}
	if len(address) == 0 {
		return nil, nil
	}
	return connectHostHelperFixture(string(address), "")
}

func serveVersionedHostHelperFixture() int {
	self, err := os.Executable()
	if err == nil {
		_ = os.WriteFile(filepath.Join(filepath.Dir(self), versionedHelperInvoked), []byte("invoked"), 0o600)
	}
	in := bufio.NewReader(os.Stdin)
	var req hostHelperFixtureRequest
	line, err := in.ReadBytes(byte(10))
	unmarshalErr := json.Unmarshal(line, &req)
	scopeOK := req.SecretScope == model.SecretScopeHostHelper || req.SecretScope == model.SecretScopeGitCredHelper
	if err != nil || unmarshalErr != nil ||
		!slices.Equal(os.Args[1:], []string{"host-helper", helperTestName}) ||
		req.Helper != helperTestName || req.SecretName != "fixture-secret" ||
		!scopeOK || req.Secret != helperTestSecret {
		_, _ = fmt.Fprintln(os.Stderr, "fixture: incorrect argv or host helper request")
		return 2
	}
	return serveHostHelperFixtureReply(in, req.Parameters)
}

func readVersionedInteractConfig() (string, string) {
	self, err := os.Executable()
	if err != nil {
		return "", ""
	}
	dir := filepath.Dir(self)
	mode, _ := os.ReadFile(filepath.Join(dir, versionedInteractModeFile))
	gate, _ := os.ReadFile(filepath.Join(dir, versionedInteractGateFile))
	return string(mode), string(gate)
}

type versionedPIDFixture struct {
	pluginpb.UnimplementedExecutorPluginServer
	observer     net.Conn
	interactMode string
	interactGate string
}

func (f versionedPIDFixture) Handshake(_ context.Context, req *pluginpb.HandshakeRequest) (*pluginpb.HandshakeResponse, error) {
	if f.observer != nil {
		if err := versionedHandshakeBarrier(f.observer); err != nil {
			return nil, err
		}
	}
	return &pluginpb.HandshakeResponse{PluginName: "303c-fixture", PluginVersion: "1.0.0", ProtocolVersion: req.GetProtocolVersion(), SupportedExecutors: []string{"test.exec"}}, nil
}

func versionedHandshakeBarrier(observer net.Conn) error {
	if err := observer.SetDeadline(time.Now().Add(versionedWatchdog)); err != nil {
		return err
	}
	if _, err := observer.Write([]byte{'H'}); err != nil {
		return err
	}
	var instruction [1]byte
	if _, err := io.ReadFull(observer, instruction[:]); err != nil {
		return err
	}
	if instruction[0] != 'A' {
		return status.Error(codes.PermissionDenied, "fixture rejected handshake")
	}
	return nil
}

func (f versionedPIDFixture) Execute(req *pluginpb.ExecuteRequest, stream pluginpb.ExecutorPlugin_ExecuteServer) error {
	var spec model.TaskSpec
	if err := json.Unmarshal(req.GetTask().GetSpecJson(), &spec); err != nil {
		return err
	}
	if f.interactGate != "" {
		conn, err := connectHostHelperFixture(f.interactGate, "")
		if err != nil {
			return err
		}
		if _, err := conn.Write([]byte{'S'}); err != nil {
			_ = conn.Close()
			return err
		}
		done := make(chan struct{})
		go func() {
			_, _ = io.Copy(io.Discard, conn)
			_ = conn.Close()
			close(done)
		}()
		select {
		case <-done:
		case <-stream.Context().Done():
			_ = conn.Close()
			return stream.Context().Err()
		}
	} else if len(spec.Payload) != 0 && string(spec.Payload) != "null" {
		var address string
		if err := json.Unmarshal(spec.Payload, &address); err != nil {
			return err
		}
		conn, err := connectHostHelperFixture(address, "")
		if err != nil {
			return err
		}
		// A dedicated connection outlives the Execute RPC. EOF at the test end
		// observes process exit even if the pool drops its handle without killing it.
		go func() {
			_, _ = io.Copy(io.Discard, conn)
			_ = conn.Close()
			os.Exit(0) // test cleanup also reaps a fixture leaked by a failed assertion
		}()
	}
	return stream.Send(&pluginpb.ExecuteEvent{Kind: &pluginpb.ExecuteEvent_Outcome{Outcome: &pluginpb.Outcome{
		Status: string(model.TaskStatusSucceeded), OutcomeDigest: strconv.Itoa(os.Getpid()),
	}}})
}

func (f versionedPIDFixture) Interact(req *pluginpb.InteractRequest, stream pluginpb.ExecutorPlugin_InteractServer) error {
	if f.interactMode != "stream" {
		return status.Error(codes.Unimplemented, "fixture does not support interact")
	}
	if err := stream.Send(&pluginpb.InteractEvent{
		InteractionId: req.GetInteractionId(),
		EventType:     "delta",
		PayloadJson:   []byte(`{"text":"pinned-v2-interact"}`),
	}); err != nil {
		return err
	}
	return stream.Send(&pluginpb.InteractEvent{
		InteractionId: req.GetInteractionId(),
		EventType:     "completed",
		PayloadJson:   []byte(`{"ok":true}`),
		Terminal:      true,
	})
}

type versionedFetcher func(context.Context, model.PluginRef, model.PluginAsset) (io.ReadCloser, error)

func (f versionedFetcher) Fetch(ctx context.Context, ref model.PluginRef, asset model.PluginAsset) (io.ReadCloser, error) {
	return f(ctx, ref, asset)
}

func versionedRef(t *testing.T, version string, body []byte) model.PluginRef {
	t.Helper()
	ref := model.PluginRef{Source: versionedFixtureSource, Version: version, Assets: map[string]model.PluginAsset{
		runtime.GOOS + "_" + runtime.GOARCH: {SHA256: fmt.Sprintf("%x", sha256.Sum256(body)), BinaryName: versionedFixtureBinary},
	}}
	require.NoError(t, ref.Validate())
	return ref
}

func versionedFixtureBytes(t *testing.T) []byte {
	t.Helper()
	path, err := os.Executable()
	require.NoError(t, err)
	body, err := os.ReadFile(path)
	require.NoError(t, err)
	return body
}

func versionedCache(t *testing.T, fetcher versionedFetcher) *installer.CacheStore {
	t.Helper()
	cache := &installer.CacheStore{CacheDir: t.TempDir(), Policy: installer.TrustPolicy{AllowedSources: []string{"github.com/example"}, DownloadTimeout: versionedWatchdog}}
	if fetcher != nil {
		cache.Fetcher = fetcher
	}
	return cache
}

func versionedPool(t *testing.T, cache *installer.CacheStore, max int, ttl time.Duration, clock func() time.Time) *VersionedExecutorResolver {
	t.Helper()
	resolver := NewVersionedExecutorResolver(VersionedExecutorOptions{
		Cache: cache, MaxPooledExecutors: max, IdleTTL: ttl, Clock: clock, Launcher: versionedTestLauncher,
	})
	t.Cleanup(resolver.CloseAll)
	return resolver
}

func versionedPending(t *testing.T, err error) {
	t.Helper()
	require.False(t, errors.Is(err, errVersionedResolversPending), "versioned resolver must be implemented")
}

func observeVersionedProcess(t *testing.T, exec executor.TaskExecutor, namespace string) (int, net.Conn) {
	t.Helper()
	listener := listenHostHelperFixture(t)
	require.NoError(t, listener.SetDeadline(time.Now().Add(versionedWatchdog)))
	address, err := json.Marshal(listener.Addr().String())
	require.NoError(t, err)
	req := startTaskRequest("proc-1", "shared-task", "shared-lease")
	req.Spec.Owner = model.OwnerRef{Namespace: namespace, Kind: "run", ID: "shared-owner"}
	req.Spec.Payload = address
	ctx, cancel := context.WithTimeout(t.Context(), versionedWatchdog)
	defer cancel()
	outcome, err := exec.Execute(ctx, assignedTaskFromReq(req, req.ProcessID, "worker-app"), nil)
	require.NoError(t, err)
	require.Equal(t, model.TaskStatusSucceeded, outcome.Status)
	pid, err := strconv.Atoi(outcome.OutcomeDigest)
	require.NoError(t, err)
	require.Positive(t, pid)
	require.NotEqual(t, os.Getpid(), pid)
	conn, err := listener.Accept()
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return pid, conn
}

func requireVersionedProcessExit(t *testing.T, conn net.Conn) {
	t.Helper()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(versionedWatchdog)))
	var data [1]byte
	n, err := conn.Read(data[:])
	require.Zero(t, n)
	require.ErrorIs(t, err, io.EOF, "child process kept its observer connection open")
}

func acquireVersioned(t *testing.T, resolver *VersionedExecutorResolver, namespace string, ref *model.PluginRef) (executor.TaskExecutor, func()) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), versionedWatchdog)
	defer cancel()
	exec, release, err := resolver.Acquire(ctx, namespace, ref)
	versionedPending(t, err)
	require.NoError(t, err)
	require.NotNil(t, exec)
	require.NotNil(t, release)
	release = sync.OnceFunc(release)
	t.Cleanup(release)
	return exec, release
}

func versionedBinaryFetcher(body []byte) versionedFetcher {
	return func(context.Context, model.PluginRef, model.PluginAsset) (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(body)), nil
	}
}

func TestVersionedResolverProcessFixture(t *testing.T) {
	body := versionedFixtureBytes(t)
	ref := versionedRef(t, "1.0.0", body)
	cache := versionedCache(t, versionedBinaryFetcher(body))
	binary, err := cache.Ensure(t.Context(), ref, runtime.GOOS, runtime.GOARCH)
	require.NoError(t, err)
	exec, err := process.New(process.Config{Plugins: []process.PluginConfig{{Command: binary}}})
	require.NoError(t, err)
	t.Cleanup(func() { _ = exec.Close(context.Background()) })
	require.NoError(t, exec.Start(t.Context()))
	_, conn := observeVersionedProcess(t, exec, "tenant-a")
	require.NoError(t, exec.Close(t.Context()))
	requireVersionedProcessExit(t, conn)
}

func TestVersionedResolversAdversarial(t *testing.T) {
	// Probe 1: shutdown with idle and leased processes; /ping during Acquire.
	// Probe 2: tenant, source and digest keys; in-flight capacity and idle LRU.
	// Probe 3: real PID and connection EOF; fake clock for TTL.
	// Probe 4: fetch and handshake failures, pre-commit rollback, E-Stop, and replay.
	// Probe 5: verified disk cache, executor gRPC, and worker HTTP JSON.
	t.Run("tenant PID isolation", testVersionedTenantIsolation)
	t.Run("source and digest isolation", testVersionedSourceDigestIsolation)
	t.Run("capacity while starting", testVersionedConcurrentStartCapacity)
	t.Run("failed handshake rollback", testVersionedHandshakeRollback)
	t.Run("rollback with acquired lease", testVersionedPrecommitRollback)
	t.Run("E-Stop during handshake", testVersionedEmergencyDuringHandshake)
	t.Run("LRU and active holds", testVersionedLRU)
	t.Run("idle TTL", testVersionedIdleTTL)
	t.Run("acquire rollback", testVersionedAcquireRollback)
	t.Run("shutdown", testVersionedShutdown)
}

func testVersionedTenantIsolation(t *testing.T) {
	body := versionedFixtureBytes(t)
	ref := versionedRef(t, "1.0.0", body)
	var fetches atomic.Int32
	cache := versionedCache(t, func(ctx context.Context, ref model.PluginRef, asset model.PluginAsset) (io.ReadCloser, error) {
		fetches.Add(1)
		return versionedBinaryFetcher(body)(ctx, ref, asset)
	})
	pool := versionedPool(t, cache, 4, time.Hour, nil)
	a, _ := acquireVersioned(t, pool, "tenant-a", &ref)
	b, _ := acquireVersioned(t, pool, "tenant-b", &ref)
	again, _ := acquireVersioned(t, pool, "tenant-a", &ref)
	aPID, _ := observeVersionedProcess(t, a, "tenant-a")
	bPID, _ := observeVersionedProcess(t, b, "tenant-b")
	againPID, _ := observeVersionedProcess(t, again, "tenant-a")
	require.NotEqual(t, aPID, bPID, "identical releases must not share a process across namespaces")
	require.Equal(t, aPID, againPID, "a tenant should reuse its own live process")
	require.EqualValues(t, 1, fetches.Load(), "process isolation must still share verified binary bytes")
}

func testVersionedLRU(t *testing.T) {
	body := versionedFixtureBytes(t)
	refA := versionedRef(t, "1.0.0", body)
	refB := versionedRef(t, "2.0.0", body)
	refC := versionedRef(t, "3.0.0", body)
	clock, advance := versionedClock()
	pool := versionedPool(t, versionedCache(t, versionedBinaryFetcher(body)), 2, time.Hour, clock)
	a, releaseA := acquireVersioned(t, pool, "tenant-a", &refA)
	_, releaseA2 := acquireVersioned(t, pool, "tenant-a", &refA)
	advance(time.Second)
	b, releaseB := acquireVersioned(t, pool, "tenant-a", &refB)
	aPID, _ := observeVersionedProcess(t, a, "tenant-a")
	_, bConn := observeVersionedProcess(t, b, "tenant-a")
	releaseA() // The second lease on A must still protect A from eviction.
	requireVersionedPoolFull(t, pool, &refC)
	advance(time.Second)
	releaseB()
	advance(time.Second)
	releaseA2()
	_, releaseTouched := acquireVersioned(t, pool, "tenant-a", &refA)
	releaseTouched()
	c, _ := acquireVersioned(t, pool, "tenant-a", &refC)
	cPID, _ := observeVersionedProcess(t, c, "tenant-a")
	require.NotEqual(t, aPID, cPID)
	requireVersionedProcessExit(t, bConn)
	a, _ = acquireVersioned(t, pool, "tenant-a", &refA)
	stillA, _ := observeVersionedProcess(t, a, "tenant-a")
	require.Equal(t, aPID, stillA, "the older acquisition was the more recently idle process")
}

func requireVersionedPoolFull(t *testing.T, pool *VersionedExecutorResolver, ref *model.PluginRef) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), versionedWatchdog)
	defer cancel()
	exec, release, err := pool.Acquire(ctx, "tenant-a", ref)
	if release != nil {
		defer release()
	}
	require.Error(t, err, "a full pool must not evict a live lease or launch above its hard limit")
	require.Nil(t, exec)
}

func testVersionedIdleTTL(t *testing.T) {
	body := versionedFixtureBytes(t)
	ref := versionedRef(t, "1.0.0", body)
	const ttl = time.Minute
	clock, advance := versionedClock()
	pool := versionedPool(t, versionedCache(t, versionedBinaryFetcher(body)), 2, ttl, clock)
	a, releaseA := acquireVersioned(t, pool, "tenant-a", &ref)
	pid, conn := observeVersionedProcess(t, a, "tenant-a")
	advance(2 * ttl)
	a, releaseAgain := acquireVersioned(t, pool, "tenant-a", &ref)
	livePID, _ := observeVersionedProcess(t, a, "tenant-a")
	require.Equal(t, pid, livePID, "TTL only applies to idle processes")
	releaseA()
	releaseAgain()
	advance(ttl - time.Second)
	a, releaseBeforeExpiry := acquireVersioned(t, pool, "tenant-a", &ref)
	beforeExpiry, _ := observeVersionedProcess(t, a, "tenant-a")
	require.Equal(t, pid, beforeExpiry)
	releaseBeforeExpiry()
	advance(ttl + time.Second)
	a, _ = acquireVersioned(t, pool, "tenant-a", &ref)
	afterExpiry, _ := observeVersionedProcess(t, a, "tenant-a")
	require.NotEqual(t, pid, afterExpiry)
	requireVersionedProcessExit(t, conn)
}

func versionedClock() (func() time.Time, func(time.Duration)) {
	var elapsed atomic.Int64
	start := time.Unix(1770000000, 0)
	return func() time.Time { return start.Add(time.Duration(elapsed.Load())) }, func(d time.Duration) { elapsed.Add(int64(d)) }
}

func testVersionedShutdown(t *testing.T) {
	body := versionedFixtureBytes(t)
	ref := versionedRef(t, "1.0.0", body)
	for _, tc := range []struct {
		name string
		stop func(*testing.T, *TaskWorker, *VersionedExecutorResolver)
	}{
		{"CloseAll", func(_ *testing.T, _ *TaskWorker, p *VersionedExecutorResolver) { p.CloseAll(); p.CloseAll() }},
		{"EmergencyTerminate", func(_ *testing.T, _ *TaskWorker, p *VersionedExecutorResolver) {
			p.EmergencyTerminate()
			p.EmergencyTerminate()
		}},
		{"worker Stop", func(_ *testing.T, w *TaskWorker, _ *VersionedExecutorResolver) { w.Stop() }},
		{"worker E-Stop", func(t *testing.T, w *TaskWorker, _ *VersionedExecutorResolver) {
			require.True(t, w.EmergencyStop(t.Context(), EmergencyStopReq{Generation: 1}).Accepted)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := versionedPool(t, versionedCache(t, versionedBinaryFetcher(body)), 2, time.Hour, nil)
			w := newTestWorkerWithOptions(t, &fakeRegistry{}, &fakeTasks{}, nil, func(o *Options) {
				o.VersionedExecutors = pool
				o.EmergencyHarnessKiller = func(context.Context) int { return 0 }
			})
			idle, releaseIdle := acquireVersioned(t, pool, "tenant-idle", &ref)
			busy, releaseBusy := acquireVersioned(t, pool, "tenant-active", &ref)
			idlePID, idleConn := observeVersionedProcess(t, idle, "tenant-idle")
			busyPID, busyConn := observeVersionedProcess(t, busy, "tenant-active")
			require.NotEqual(t, idlePID, busyPID)
			releaseIdle()
			tc.stop(t, w, pool)
			requireVersionedProcessExit(t, idleConn)
			requireVersionedProcessExit(t, busyConn)
			releaseBusy() // A late release must be safe after a forced shutdown.
		})
	}
}

func testVersionedAcquireRollback(t *testing.T) {
	body := versionedFixtureBytes(t)
	ref := versionedRef(t, "1.0.0", body)
	started, finish := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(finish) })
	var calls atomic.Int32
	cache := versionedCache(t, func(ctx context.Context, ref model.PluginRef, asset model.PluginAsset) (io.ReadCloser, error) {
		if calls.Add(1) == 1 {
			close(started)
			select {
			case <-finish:
				return nil, errors.New("injected download failure")
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return versionedBinaryFetcher(body)(ctx, ref, asset)
	})
	pool := versionedPool(t, cache, 1, time.Hour, nil)
	tasks := &fakeTasks{}
	w := newVersionedWorker(t, &fakeRegistry{}, tasks, pool, []string{versionedFixtureSource})
	defer unblock()
	req := versionedStartRequest(&ref)
	h := w.Handler()
	admissionErr := pool.CanAdmit(&ref)
	first := postVersionedAsync(t, h, "/start_task", req)
	select {
	case <-started:
	case rec := <-first:
		t.Fatalf("start returned before the injected download: %d %s", rec.Code, rec.Body.String())
	case <-time.After(versionedWatchdog):
		t.Fatal("start did not reach the download barrier")
	}
	require.NoError(t, admissionErr)
	ping := postVersionedAsync(t, h, "/ping", registry.PingRequest{ProcessID: req.ProcessID})
	rec := awaitVersioned(t, ping, "/ping while Acquire is blocked")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var report registry.PingResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &report))
	require.EqualValues(t, 1, report.ActiveTasks, "download must follow reservation, without holding w.mu")
	unblock()
	failed := awaitVersioned(t, first, "failed dispatch")
	require.GreaterOrEqual(t, failed.Code, 400, failed.Body.String())
	require.Empty(t, tasks.startSnapshot())
	require.Zero(t, tasks.completeCount())
	require.Zero(t, w.ActiveTasks())

	retry := postJSON(t, h, "/start_task", req)
	require.Equal(t, http.StatusOK, retry.Code, retry.Body.String())
	var accepted StartTaskResp
	require.NoError(t, json.Unmarshal(retry.Body.Bytes(), &accepted))
	require.True(t, accepted.Accepted)
	require.False(t, accepted.Duplicate, "a failed download must not leave a dedup record or a live lease")
	require.EqualValues(t, 2, calls.Load())
}

func newVersionedWorker(t *testing.T, reg RegistryClient, tasks TaskClient, pool *VersionedExecutorResolver, sources []string) *TaskWorker {
	t.Helper()
	return newTestWorkerWithOptions(t, reg, tasks, nil, func(o *Options) {
		o.VersionedExecutors = pool
		o.AllowedExecutorSources = sources
	})
}

func versionedStartRequest(ref *model.PluginRef) StartTaskReq {
	req := startTaskRequest("proc-1", "shared-task", "shared-lease")
	req.Spec.Owner = model.OwnerRef{Namespace: "tenant-a", Kind: "run", ID: "shared-owner"}
	req.Spec.ExecutorRef = ref
	return req
}

func postVersionedAsync(t *testing.T, h http.Handler, path string, payload any) <-chan *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(payload)
	require.NoError(t, err)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, bytes.NewReader(raw))
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		done <- rec
	}()
	return done
}

func awaitVersioned[T any](t *testing.T, ch <-chan T, operation string) T {
	t.Helper()
	select {
	case result := <-ch:
		return result
	case <-time.After(versionedWatchdog):
		t.Fatalf("timed out waiting for %s", operation)
	}
	var zero T
	return zero
}

func TestVersionedWorkerReleasesPoolLeaseWhenRunTaskExits(t *testing.T) {
	body := versionedFixtureBytes(t)
	ref := versionedRef(t, "1.0.0", body)
	other := versionedRef(t, "2.0.0", body)
	for _, acceptExecution := range []bool{true, false} {
		t.Run(fmt.Sprintf("execution accepted=%t", acceptExecution), func(t *testing.T) {
			pool := versionedPool(t, versionedCache(t, versionedBinaryFetcher(body)), 1, time.Hour, nil)
			entered, proceed := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(proceed) })
			tasks := &fakeTasks{startFn: func(ctx context.Context, _ *task.StartExecutionReq) (*task.StartExecutionResp, error) {
				close(entered)
				select {
				case <-proceed:
					return &task.StartExecutionResp{Accepted: acceptExecution, Reason: "fixture fence decision"}, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}}
			w := newVersionedWorker(t, &fakeRegistry{}, tasks, pool, []string{versionedFixtureSource})
			defer unblock()
			h := w.Handler()
			admissionErr := pool.CanAdmit(&ref)
			rec := awaitVersioned(t, postVersionedAsync(t, h, "/start_task", versionedStartRequest(&ref)), "versioned dispatch")
			require.NoError(t, admissionErr)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			awaitVersioned(t, entered, "execution start fence")
			act := onlyVersionedActive(t, w)
			running, releaseProbe := acquireVersioned(t, pool, "tenant-a", &ref)
			pid, _ := observeVersionedProcess(t, running, "tenant-a")
			releaseProbe()
			requireVersionedPoolFull(t, pool, &other)
			unblock()
			awaitVersioned(t, act.done, "runTask cleanup")
			require.Zero(t, w.ActiveTasks())
			if acceptExecution {
				tasks.mu.Lock()
				completions := append([]*task.CompleteTaskReq(nil), tasks.completes...)
				tasks.mu.Unlock()
				require.Len(t, completions, 1)
				require.Equal(t, model.TaskStatusSucceeded, completions[0].Status)
				require.Equal(t, strconv.Itoa(pid), completions[0].OutcomeDigest)
			} else {
				require.Zero(t, tasks.completeCount())
			}
			next, _ := acquireVersioned(t, pool, "tenant-a", &other)
			_, _ = observeVersionedProcess(t, next, "tenant-a")
		})
	}
}

func onlyVersionedActive(t *testing.T, w *TaskWorker) *activeTask {
	t.Helper()
	w.mu.Lock()
	defer w.mu.Unlock()
	require.Len(t, w.active, 1)
	for _, act := range w.active {
		return act
	}
	return nil
}

func TestVersionedWorkerAdvertisesOnlyConfiguredExecutorSources(t *testing.T) {
	for _, sources := range [][]string{nil, {"github.com/example", "github.com/elsewhere/executor"}} {
		t.Run(fmt.Sprintf("configured=%t", len(sources) != 0), func(t *testing.T) {
			reg := &fakeRegistry{regCh: make(chan *registry.RegisterProcessReq, 1)}
			pool := versionedPool(t, versionedCache(t, nil), 2, time.Hour, nil)
			w := newVersionedWorker(t, reg, &fakeTasks{}, pool, sources)
			_, err := w.RegisterOnce(t.Context())
			require.NoError(t, err)
			got := awaitVersioned(t, reg.regCh, "worker registration")
			require.Equal(t, "proc-1", got.ProcessID)
			require.ElementsMatch(t, sources, got.AllowedExecutorSources)
		})
	}
}

func TestVersionedExecutorCanAdmitChecksPolicyAndPlatformWithoutInstalling(t *testing.T) {
	ref := versionedRef(t, "1.0.0", []byte("fixture"))
	sibling := ref
	sibling.Source = "github.com/example-other/executor"
	foreign := ref
	foreign.Assets = map[string]model.PluginAsset{"fixture_other": ref.Assets[runtime.GOOS+"_"+runtime.GOARCH]}
	require.NoError(t, foreign.Validate())
	floating := ref
	floating.Version = "~> 1.0"
	for _, tc := range []struct {
		name    string
		ref     *model.PluginRef
		sources []string
		allowed bool
	}{
		{"allowed parent path", &ref, []string{"github.com/example"}, true},
		{"empty policy", &ref, nil, false},
		{"sibling path boundary", &sibling, []string{"github.com/example"}, false},
		{"missing host asset", &foreign, []string{"github.com/example"}, false},
		{"floating version", &floating, []string{"github.com/example"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			cache := versionedCache(t, func(context.Context, model.PluginRef, model.PluginAsset) (io.ReadCloser, error) {
				calls.Add(1)
				return nil, errors.New("CanAdmit unexpectedly fetched a binary")
			})
			cache.Policy.AllowedSources = tc.sources
			// A file in place of the cache directory must not affect pure admission.
			cache.CacheDir = filepath.Join(cache.CacheDir, "not-a-directory")
			require.NoError(t, os.WriteFile(cache.CacheDir, []byte("fixture"), 0o600))
			pool := versionedPool(t, cache, 1, time.Hour, nil)
			err := pool.CanAdmit(tc.ref)
			require.Zero(t, calls.Load())
			versionedPending(t, err)
			if tc.allowed {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestVersionedExecutorAcquireRevalidatesCachedBinary(t *testing.T) {
	body := versionedFixtureBytes(t)
	ref := versionedRef(t, "1.0.0", body)
	cache := versionedCache(t, versionedBinaryFetcher(body))
	binary, err := cache.Ensure(t.Context(), ref, runtime.GOOS, runtime.GOARCH)
	require.NoError(t, err)
	require.NoError(t, os.Chmod(binary, 0o755))
	require.NoError(t, os.WriteFile(binary, []byte("changed fixture bytes"), 0o755))
	pool := versionedPool(t, cache, 1, time.Hour, nil)
	exec, release, err := pool.Acquire(t.Context(), "tenant-a", &ref)
	if release != nil {
		defer release()
	}
	versionedPending(t, err)
	require.ErrorContains(t, err, "sha256 mismatch")
	require.Nil(t, exec)
}

func TestVersionedHostHelperTrustUsesHelperAndSource(t *testing.T) {
	body := versionedFixtureBytes(t)
	ref := versionedRef(t, "1.0.0", body)
	other := ref
	other.Source = "github.com/example/other-executor"
	for _, tc := range []struct {
		name, helper string
		ref          model.PluginRef
		allowed      map[string][]string
	}{
		{"executor policy alone", helperTestName, ref, nil},
		{"same source different helper", "another-helper", ref, map[string][]string{helperTestName: {ref.Source}}},
		{"same helper different source", helperTestName, other, map[string][]string{helperTestName: {ref.Source}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var downloads atomic.Int32
			cache := versionedCache(t, func(ctx context.Context, ref model.PluginRef, asset model.PluginAsset) (io.ReadCloser, error) {
				downloads.Add(1)
				return versionedBinaryFetcher(body)(ctx, ref, asset)
			})
			allowed, err := cache.Policy.Allows(tc.ref.Source)
			require.NoError(t, err)
			require.True(t, allowed, "fixture source must be allowed for executors")
			resolver := NewVersionedHostHelperResolver(VersionedHostHelperOptions{Cache: cache, AllowedSources: tc.allowed})
			w := newTestWorkerWithOptions(t, &fakeRegistry{}, &fakeTasks{}, nil, func(o *Options) {
				o.AllowedExecutorSources = cache.Policy.AllowedSources
				o.HostHelperResolver = resolver
				o.SecretResolver = hostHelperResolver(helperTestSecret)
			})
			req := versionedStartRequest(nil)
			req.Spec.Owner.Namespace = "sofa"
			req.Spec.HostHelperRefs = map[string]model.PluginRef{tc.helper: tc.ref}
			req.Spec.SecretRefs = []model.SecretRef{{Name: "fixture-secret", Source: "SOFA_GIT_TOKEN", Scope: model.SecretScopeHostHelper}}
			resolved, err := w.resolveSecrets(t.Context(), req)
			require.NoError(t, err)
			t.Cleanup(resolved.Clear)
			require.Contains(t, resolved.ValuesForScope(model.SecretScopeHostHelper), "fixture-secret")
			rt := newTaskRuntime(w, &activeTask{ctx: t.Context(), assign: assignedTaskFromReq(req, req.ProcessID, w.AppID()), secrets: resolved})
			t.Cleanup(rt.closeHostHelper)
			result, err := rt.PrepareHostHelper(t.Context(), executor.HostHelperRequest{
				Helper: tc.helper, SecretName: "fixture-secret", SecretScope: model.SecretScopeHostHelper,
			})
			require.Zero(t, downloads.Load(), "an unauthorized pair must be rejected before fetching")
			versionedPending(t, err)
			require.Error(t, err)
			require.Empty(t, result.Env)
		})
	}
}

func TestVersionedHostHelperUsesFixedSubcommand(t *testing.T) {
	body := versionedFixtureBytes(t)
	ref := versionedRef(t, "1.0.0", body)
	var downloads atomic.Int32
	cache := versionedCache(t, func(ctx context.Context, ref model.PluginRef, asset model.PluginAsset) (io.ReadCloser, error) {
		downloads.Add(1)
		return versionedBinaryFetcher(body)(ctx, ref, asset)
	})
	cache.Policy.AllowedSources = nil
	resolver := NewVersionedHostHelperResolver(VersionedHostHelperOptions{Cache: cache, AllowedSources: map[string][]string{helperTestName: {ref.Source}}})
	w := newTestWorkerWithOptions(t, &fakeRegistry{}, &fakeTasks{}, nil, func(o *Options) {
		o.HostHelperResolver = resolver
		o.SecretResolver = hostHelperResolver(helperTestSecret)
	})
	req := versionedStartRequest(nil)
	req.Spec.Owner.Namespace = "sofa"
	req.Spec.HostHelperRefs = map[string]model.PluginRef{helperTestName: ref}
	req.Spec.SecretRefs = []model.SecretRef{{Name: "fixture-secret", Source: "SOFA_GIT_TOKEN", Scope: model.SecretScopeHostHelper}}
	resolved, err := w.resolveSecrets(t.Context(), req)
	require.NoError(t, err)
	t.Cleanup(resolved.Clear)
	require.Contains(t, resolved.ValuesForScope(model.SecretScopeHostHelper), "fixture-secret")
	rt := newTaskRuntime(w, &activeTask{ctx: t.Context(), assign: assignedTaskFromReq(req, req.ProcessID, w.AppID()), secrets: resolved})
	t.Cleanup(rt.closeHostHelper)
	result, err := rt.PrepareHostHelper(t.Context(), executor.HostHelperRequest{
		Helper: helperTestName, SecretName: "fixture-secret", SecretScope: model.SecretScopeHostHelper,
		Parameters: map[string]string{"args": "opaque data; not argv"},
	})
	versionedPending(t, err)
	require.NoError(t, err)
	require.Equal(t, []string{"SOFA_FIXTURE_READY=left=right"}, result.Env)
	require.EqualValues(t, 1, downloads.Load())
}

func TestVersionedWorkerDefaultDoesNotFallBackToBuiltinForPinnedExecutor(t *testing.T) {
	ref := versionedRef(t, "1.0.0", []byte("fixture"))
	w := newTestWorker(t, &fakeRegistry{}, &fakeTasks{}, noopExec())
	rec := postJSON(t, w.Handler(), "/start_task", versionedStartRequest(&ref))
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	require.Zero(t, w.ActiveTasks())
}

func testVersionedSourceDigestIsolation(t *testing.T) {
	body := versionedFixtureBytes(t)
	otherBody := append(bytes.Clone(body), []byte("303c second executable digest")...)
	original := versionedRef(t, "1.0.0", body)
	secondSource := original
	secondSource.Source = "github.com/example/another-executor"
	secondDigest := versionedRef(t, original.Version, otherBody)
	asset, err := secondDigest.AssetForPlatform(runtime.GOOS, runtime.GOARCH)
	require.NoError(t, err)
	cache := versionedCache(t, func(_ context.Context, _ model.PluginRef, requested model.PluginAsset) (io.ReadCloser, error) {
		if requested.SHA256 == asset.SHA256 {
			return io.NopCloser(bytes.NewReader(otherBody)), nil
		}
		return io.NopCloser(bytes.NewReader(body)), nil
	})
	pool := versionedPool(t, cache, 3, time.Hour, nil)
	pins := []*model.PluginRef{&original, &secondSource, &secondDigest}
	pids := make([]int, 0, len(pins))
	for _, pin := range pins {
		exec, _ := acquireVersioned(t, pool, "tenant-a", pin)
		pid, _ := observeVersionedProcess(t, exec, "tenant-a")
		require.NotContains(t, pids, pid, "distinct verified keys must keep distinct live children")
		pids = append(pids, pid)
	}
	for i, pin := range pins {
		exec, _ := acquireVersioned(t, pool, "tenant-a", pin)
		pid, _ := observeVersionedProcess(t, exec, "tenant-a")
		require.Equal(t, pids[i], pid, "an exact pin must reuse its own child")
	}
}

func TestVersionedExecutorAcquireRevalidatesWarmCache(t *testing.T) {
	body := versionedFixtureBytes(t)
	ref := versionedRef(t, "1.0.0", body)
	cache := versionedCache(t, versionedBinaryFetcher(body))
	binary, err := cache.Ensure(t.Context(), ref, runtime.GOOS, runtime.GOARCH)
	require.NoError(t, err)
	pool := versionedPool(t, cache, 1, time.Hour, nil)
	exec, _ := acquireVersioned(t, pool, "tenant-a", &ref)
	_, _ = observeVersionedProcess(t, exec, "tenant-a")
	// Replace the path atomically: in-place writes to the running executable can fail with ETXTBSY.
	replacement := filepath.Join(filepath.Dir(binary), "replacement")
	require.NoError(t, os.WriteFile(replacement, []byte("changed cached fixture"), 0o755))
	require.NoError(t, os.Rename(replacement, binary))
	got, release, err := pool.Acquire(t.Context(), "tenant-a", &ref)
	if release != nil {
		defer release()
	}
	require.ErrorContains(t, err, "sha256 mismatch")
	require.Nil(t, got)
	require.Nil(t, release)
}

func versionedLaunchProbe(t *testing.T, cache *installer.CacheStore, ref model.PluginRef, address string) string {
	t.Helper()
	binary, err := cache.Ensure(t.Context(), ref, runtime.GOOS, runtime.GOARCH)
	require.NoError(t, err)
	dir := filepath.Dir(binary)
	require.NoError(t, os.WriteFile(filepath.Join(dir, versionedLaunchFile), []byte(address), 0o600))
	return filepath.Join(dir, versionedStartedFile)
}

func observeVersionedHandshake(t *testing.T, listener *net.TCPListener) net.Conn {
	t.Helper()
	require.NoError(t, listener.SetDeadline(time.Now().Add(versionedWatchdog)))
	conn, err := listener.Accept()
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	require.NoError(t, conn.SetDeadline(time.Now().Add(versionedWatchdog)))
	var marker [1]byte
	_, err = io.ReadFull(conn, marker[:])
	require.NoError(t, err)
	require.Equal(t, byte('H'), marker[0])
	return conn
}

func replyVersionedHandshake(t *testing.T, conn net.Conn, verdict byte) {
	t.Helper()
	_, err := conn.Write([]byte{verdict})
	require.NoError(t, err)
}

func testVersionedConcurrentStartCapacity(t *testing.T) {
	body := versionedFixtureBytes(t)
	a, b := versionedRef(t, "1.0.0", body), versionedRef(t, "2.0.0", body)
	cache := versionedCache(t, versionedBinaryFetcher(body))
	pool := versionedPool(t, cache, 1, time.Hour, nil)
	listener := listenHostHelperFixture(t)
	aStarted := versionedLaunchProbe(t, cache, a, listener.Addr().String())
	bStarted := versionedLaunchProbe(t, cache, b, "")
	type acquisition struct {
		exec    executor.TaskExecutor
		release func()
		err     error
	}
	ctx, cancel := context.WithTimeout(t.Context(), versionedWatchdog)
	defer cancel()
	first := make(chan acquisition, 1)
	admission := pool.CanAdmit(&a)
	go func() {
		exec, release, err := pool.Acquire(ctx, "tenant-a", &a)
		first <- acquisition{exec, release, err}
	}()
	require.NoError(t, admission)
	handshake := observeVersionedHandshake(t, listener)
	assertNoVersionedLaunch(t, bStarted)
	requireVersionedPoolFull(t, pool, &b)
	assertNoVersionedLaunch(t, bStarted)
	replyVersionedHandshake(t, handshake, 'A')
	got := awaitVersioned(t, first, "first acquisition")
	require.NotNil(t, got.release)
	release := sync.OnceFunc(got.release)
	defer release()
	require.NoError(t, got.err)
	require.NotNil(t, got.exec)
	require.FileExists(t, aStarted)
	requireVersionedPoolFull(t, pool, &b)
	assertNoVersionedLaunch(t, bStarted)
	release()
	exec, _ := acquireVersioned(t, pool, "tenant-a", &b)
	pid, _ := observeVersionedProcess(t, exec, "tenant-a")
	marker, err := os.ReadFile(bStarted)
	require.NoError(t, err)
	require.Equal(t, strconv.Itoa(pid), string(marker))
	requireVersionedProcessExit(t, handshake)
}

func assertNoVersionedLaunch(t *testing.T, marker string) {
	t.Helper()
	_, err := os.Stat(marker)
	require.ErrorIs(t, err, os.ErrNotExist, "a second process launched above capacity")
}

func testVersionedHandshakeRollback(t *testing.T) {
	body := versionedFixtureBytes(t)
	ref := versionedRef(t, "1.0.0", body)
	cache := versionedCache(t, versionedBinaryFetcher(body))
	pool := versionedPool(t, cache, 1, time.Hour, nil)
	listener := listenHostHelperFixture(t)
	marker := versionedLaunchProbe(t, cache, ref, listener.Addr().String())
	tasks := newVersionedCompletingTasks()
	w := newVersionedWorker(t, &fakeRegistry{}, tasks, pool, []string{ref.Source})
	req := versionedStartRequest(&ref)
	response := beginVersionedHandshakeDispatch(t, w, pool, req, marker)
	failed := observeVersionedHandshake(t, listener)
	replyVersionedHandshake(t, failed, 'R')
	rejected := awaitVersioned(t, response, "failed handshake dispatch")
	require.GreaterOrEqual(t, rejected.Code, 400, rejected.Body.String())
	requireVersionedProcessExit(t, failed)
	requireVersionedDispatchSettled(t, w, &tasks.fakeTasks)

	retry := postVersionedAsync(t, w.Handler(), "/start_task", req)
	healthy := observeVersionedHandshake(t, listener)
	replyVersionedHandshake(t, healthy, 'A')
	requireVersionedDispatchSucceeded(t, retry, tasks, req)
}

func testVersionedPrecommitRollback(t *testing.T) {
	body := versionedFixtureBytes(t)
	ref, other := versionedRef(t, "1.0.0", body), versionedRef(t, "2.0.0", body)
	pool := versionedPool(t, versionedCache(t, versionedBinaryFetcher(body)), 1, time.Hour, nil)
	registryClient, tasks := &fakeRegistry{}, &fakeTasks{}
	w := newVersionedWorker(t, registryClient, tasks, pool, []string{ref.Source})
	req := versionedStartRequest(&ref)
	handle, duplicate, err := w.beginStartReserve(req)
	require.NoError(t, err)
	require.Nil(t, duplicate)
	require.NotNil(t, handle)
	require.Equal(t, 1, w.ActiveTasks())
	exec, release := acquireVersioned(t, pool, req.Spec.Owner.Namespace, &ref)
	_, child := observeVersionedProcess(t, exec, req.Spec.Owner.Namespace)
	handle.exec, handle.execRelease = exec, release
	requireVersionedPoolFull(t, pool, &other)
	w.rollbackStartReserve(req.ProcessID, handle.key, handle, nil, nil, nil)
	awaitVersioned(t, handle.done, "pre-commit rollback cleanup")
	requireVersionedDispatchSettled(t, w, tasks)
	next, _ := acquireVersioned(t, pool, req.Spec.Owner.Namespace, &other)
	_, _ = observeVersionedProcess(t, next, req.Spec.Owner.Namespace)
	requireVersionedProcessExit(t, child)
}

type versionedCompletingTasks struct {
	fakeTasks
	completed chan task.CompleteTaskReq
}

func newVersionedCompletingTasks() *versionedCompletingTasks {
	return &versionedCompletingTasks{completed: make(chan task.CompleteTaskReq, 2)}
}

func (f *versionedCompletingTasks) CompleteTask(ctx context.Context, req *task.CompleteTaskReq) (*task.CompleteTaskResp, error) {
	resp, err := f.fakeTasks.CompleteTask(ctx, req)
	select {
	case f.completed <- *req:
	default:
	}
	return resp, err
}

func requireVersionedDispatchSettled(t *testing.T, w *TaskWorker, tasks *fakeTasks) {
	t.Helper()
	require.Zero(t, w.ActiveTasks())
	require.Empty(t, tasks.startSnapshot())
	require.Zero(t, tasks.completeCount())
}

func requireVersionedDispatchSucceeded(t *testing.T, response <-chan *httptest.ResponseRecorder, tasks *versionedCompletingTasks, req StartTaskReq) {
	t.Helper()
	rec := awaitVersioned(t, response, "healthy dispatch")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var ack StartTaskResp
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &ack))
	require.True(t, ack.Accepted)
	require.False(t, ack.Duplicate)
	done := awaitVersioned(t, tasks.completed, "healthy task completion")
	require.Equal(t, req.TaskID, done.TaskID)
	require.Equal(t, req.LeaseID, done.LeaseID)
	require.Equal(t, model.TaskStatusSucceeded, done.Status)
	pid, err := strconv.Atoi(done.OutcomeDigest)
	require.NoError(t, err)
	require.Positive(t, pid)
	require.Len(t, tasks.startSnapshot(), 1)
}

func beginVersionedHandshakeDispatch(t *testing.T, w *TaskWorker, pool *VersionedExecutorResolver, req StartTaskReq, marker string) <-chan *httptest.ResponseRecorder {
	t.Helper()
	admissionErr := pool.CanAdmit(req.Spec.ExecutorRef)
	response := postVersionedAsync(t, w.Handler(), "/start_task", req)
	require.NoError(t, admissionErr)
	return response
}

func testVersionedEmergencyDuringHandshake(t *testing.T) {
	body := versionedFixtureBytes(t)
	ref := versionedRef(t, "1.0.0", body)
	cache := versionedCache(t, versionedBinaryFetcher(body))
	pool := versionedPool(t, cache, 1, time.Hour, nil)
	listener := listenHostHelperFixture(t)
	marker := versionedLaunchProbe(t, cache, ref, listener.Addr().String())
	tasks := newVersionedCompletingTasks()
	w := newTestWorkerWithOptions(t, &fakeRegistry{}, tasks, nil, func(o *Options) {
		o.VersionedExecutors = pool
		o.AllowedExecutorSources = []string{ref.Source}
		o.EmergencyHarnessKiller = func(context.Context) int { return 0 }
	})
	req := versionedStartRequest(&ref)
	stale := beginVersionedHandshakeDispatch(t, w, pool, req, marker)
	child := observeVersionedHandshake(t, listener)
	require.Equal(t, 1, w.ActiveTasks())
	const stopGeneration = 7
	stop := postVersionedAsync(t, w.Handler(), "/emergency_stop", EmergencyStopReq{Generation: stopGeneration})
	rec := awaitVersioned(t, stop, "E-Stop while handshake is blocked")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var stopped EmergencyStopResp
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &stopped))
	require.True(t, stopped.Accepted)
	require.Equal(t, []string{req.TaskID}, stopped.KilledTaskIDs)
	// Allow a valid handshake reply if the child has not already been killed by E-Stop.
	_, _ = child.Write([]byte{'A'})
	staleResponse := awaitVersioned(t, stale, "fenced dispatch")
	require.GreaterOrEqual(t, staleResponse.Code, 400, staleResponse.Body.String())
	requireVersionedProcessExit(t, child)
	requireVersionedDispatchSettled(t, w, &tasks.fakeTasks)

	require.NoError(t, w.applyHeartbeatResponse(t.Context(), &registry.HeartbeatResp{EmergencyStopGeneration: stopGeneration}))
	fresh := versionedStartRequest(&ref)
	fresh.LeaseID, fresh.LeaseKey = "fresh-lease", "fresh-lease-key"
	response := postVersionedAsync(t, w.Handler(), "/start_task", fresh)
	next := observeVersionedHandshake(t, listener)
	replyVersionedHandshake(t, next, 'A')
	requireVersionedDispatchSucceeded(t, response, tasks, fresh)
}

func TestVersionedWorkerConfiguredPinDenialHasNoStartupSideEffects(t *testing.T) {
	body := versionedFixtureBytes(t)
	valid := versionedRef(t, "1.0.0", body)
	missing, forbidden := valid, valid
	asset, err := valid.AssetForPlatform(runtime.GOOS, runtime.GOARCH)
	require.NoError(t, err)
	missing.Assets = map[string]model.PluginAsset{"other_other": asset}
	forbidden.Source = "github.com/denied/executor"
	var fetches, secretCalls, builtinCalls atomic.Int32
	cache := versionedCache(t, func(ctx context.Context, ref model.PluginRef, asset model.PluginAsset) (io.ReadCloser, error) {
		fetches.Add(1)
		return versionedBinaryFetcher(body)(ctx, ref, asset)
	})
	pool := versionedPool(t, cache, 1, time.Hour, nil)
	tasks := newVersionedCompletingTasks()
	builtin := testExec(func(context.Context, executor.AssignedTask, executor.Runtime) (executor.Outcome, error) {
		builtinCalls.Add(1)
		return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
	})
	w := newTestWorkerWithOptions(t, &fakeRegistry{}, tasks, builtin, func(o *Options) {
		o.VersionedExecutors = pool
		o.AllowedExecutorSources = []string{valid.Source}
		o.SecretResolver = interactResolverFunc(func(context.Context, model.OwnerRef, []model.SecretRef) (*secrets.ResolvedSecrets, error) {
			secretCalls.Add(1)
			return secrets.NewEmpty(), nil
		})
	})
	var replies []*httptest.ResponseRecorder
	for _, denied := range []*model.PluginRef{&missing, &forbidden} {
		require.NoError(t, denied.Validate())
		req := versionedStartRequest(denied)
		req.TaskID, req.Spec.TaskID = denied.Source+"/denied", denied.Source+"/denied"
		req.LeaseID, req.LeaseKey = req.TaskID, req.TaskID
		rec := postJSON(t, w.Handler(), "/start_task", req)
		replies = append(replies, rec)
		requireVersionedDispatchSettled(t, w, &tasks.fakeTasks)
		require.Zero(t, fetches.Load())
		require.Zero(t, secretCalls.Load())
		require.Zero(t, builtinCalls.Load())
	}
	for _, rec := range replies {
		require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), "UNSUPPORTED_EXECUTOR")
	}
	req := versionedStartRequest(&valid)
	requireVersionedDispatchSucceeded(t, postVersionedAsync(t, w.Handler(), "/start_task", req), tasks, req)
	require.EqualValues(t, 1, fetches.Load())
	require.EqualValues(t, 1, secretCalls.Load())
	require.Zero(t, builtinCalls.Load())
}

// --- QC round 1 regression tests ---

func awaitClosed(t *testing.T, ch <-chan struct{}, operation string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(versionedWatchdog):
		t.Fatalf("timed out waiting for %s", operation)
	}
}

func requireChannelOpen(t *testing.T, ch <-chan struct{}, operation string) {
	t.Helper()
	select {
	case <-ch:
		t.Fatalf("%s unexpectedly completed", operation)
	default:
	}
}

type qcBlockingExecutor struct {
	id      string
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (e *qcBlockingExecutor) Execute(ctx context.Context, _ executor.AssignedTask, _ executor.Runtime) (executor.Outcome, error) {
	if e.started != nil {
		e.once.Do(func() { close(e.started) })
	}
	if e.release != nil {
		select {
		case <-e.release:
		case <-ctx.Done():
			return executor.Outcome{}, ctx.Err()
		}
	}
	return executor.Outcome{Status: model.TaskStatusSucceeded, OutcomeDigest: e.id}, nil
}

func (e *qcBlockingExecutor) SupportedExecutors() []string { return []string{"test.exec"} }

func (e *qcBlockingExecutor) Close(context.Context) error { return nil }

type qcShutdownExecutor struct {
	id             string
	closeStarted   chan struct{}
	closeOnce      sync.Once
	closeCalls     atomic.Int32
	forced         atomic.Bool
	gracefulDone   chan struct{}
	gracefulOnce   sync.Once
	gracefulDelay  time.Duration
	blockUntilStop chan struct{}
}

func (e *qcShutdownExecutor) Execute(context.Context, executor.AssignedTask, executor.Runtime) (executor.Outcome, error) {
	return executor.Outcome{Status: model.TaskStatusSucceeded, OutcomeDigest: e.id}, nil
}

func (e *qcShutdownExecutor) SupportedExecutors() []string { return []string{"test.exec"} }

func (e *qcShutdownExecutor) Close(ctx context.Context) error {
	e.closeCalls.Add(1)
	e.closeOnce.Do(func() {
		if e.closeStarted != nil {
			close(e.closeStarted)
		}
	})
	if e.blockUntilStop != nil {
		select {
		case <-e.blockUntilStop:
			return nil
		case <-ctx.Done():
			e.forced.Store(true)
			return ctx.Err()
		}
	}
	if e.gracefulDelay > 0 {
		timer := time.NewTimer(e.gracefulDelay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			e.forced.Store(true)
			return ctx.Err()
		case <-timer.C:
		}
	}
	e.gracefulOnce.Do(func() {
		if e.gracefulDone != nil {
			close(e.gracefulDone)
		}
	})
	return nil
}

type qcNamespaceExecutor struct {
	id     string
	record func(string)
}

func (e *qcNamespaceExecutor) Execute(_ context.Context, task executor.AssignedTask, _ executor.Runtime) (executor.Outcome, error) {
	if e.record != nil {
		e.record(task.Spec.Owner.Namespace)
	}
	return executor.Outcome{Status: model.TaskStatusSucceeded, OutcomeDigest: e.id}, nil
}

func (e *qcNamespaceExecutor) SupportedExecutors() []string { return []string{"test.exec"} }

func (e *qcNamespaceExecutor) Close(context.Context) error { return nil }

func prepareVersionedHostHelper(
	t *testing.T,
	w *TaskWorker,
	req StartTaskReq,
	helperName, secretName, scope string,
) (executor.HostHelperResult, error) {
	t.Helper()
	resolved, err := w.resolveSecrets(t.Context(), req)
	require.NoError(t, err)
	t.Cleanup(resolved.Clear)
	rt := newTaskRuntime(w, &activeTask{
		ctx:     t.Context(),
		assign:  assignedTaskFromReq(req, req.ProcessID, w.AppID()),
		secrets: resolved,
	})
	t.Cleanup(rt.closeHostHelper)
	return rt.PrepareHostHelper(t.Context(), executor.HostHelperRequest{
		Helper: helperName, SecretName: secretName, SecretScope: scope,
	})
}

func TestVersionedExecutorIdleTTLReapsWithoutTrafficAndReacquireIsSafe(t *testing.T) {
	t.Run("released child exits without further acquire", func(t *testing.T) {
		body := versionedFixtureBytes(t)
		ref := versionedRef(t, "1.0.0", body)
		const ttl = 250 * time.Millisecond
		p := versionedPool(t, versionedCache(t, versionedBinaryFetcher(body)), 1, ttl, nil)
		e, release := acquireVersioned(t, p, "team", &ref)
		pid, child := observeVersionedProcess(t, e, "team")
		proc := e.(*process.ProcessExecutor)
		require.Never(t, func() bool { return len(proc.SupportedExecutors()) == 0 },
			3*ttl, 10*time.Millisecond, "held lease must keep the child alive across TTL")
		second, releaseSecond := acquireVersioned(t, p, "team", &ref)
		samePID, _ := observeVersionedProcess(t, second, "team")
		require.Equal(t, pid, samePID, "held lease must keep the child alive across TTL")
		releaseSecond()
		release()
		requireVersionedProcessExit(t, child)
	})

	t.Run("reacquire before expiry survives old deadline", func(t *testing.T) {
		body := versionedFixtureBytes(t)
		ref := versionedRef(t, "1.0.0", body)
		const ttl = 250 * time.Millisecond
		p := versionedPool(t, versionedCache(t, versionedBinaryFetcher(body)), 1, ttl, nil)
		e, release := acquireVersioned(t, p, "team", &ref)
		pid, child := observeVersionedProcess(t, e, "team")
		release()
		time.Sleep(ttl / 2)
		reacquired, releaseReacquired := acquireVersioned(t, p, "team", &ref)
		samePID, _ := observeVersionedProcess(t, reacquired, "team")
		require.Equal(t, pid, samePID)
		reacquiredProc := reacquired.(*process.ProcessExecutor)
		require.Never(t, func() bool { return len(reacquiredProc.SupportedExecutors()) == 0 },
			3*ttl, 10*time.Millisecond, "old idle deadline must not kill a reacquired active child")
		stillPID, _ := observeVersionedProcess(t, reacquired, "team")
		require.Equal(t, pid, stillPID, "old idle deadline must not kill a reacquired active child")
		releaseReacquired()
		requireVersionedProcessExit(t, child)
	})
}

func TestVersionedExecutorRetiringChildCountsTowardCapacityAndTeardown(t *testing.T) {
	body := []byte("retiring pool accounting fixture")
	ref := versionedRef(t, "1.0.0", body)

	t.Run("retiring child counts toward max pooled capacity", func(t *testing.T) {
		clock, advance := versionedClock()
		stop := make(chan struct{})
		unblock := sync.OnceFunc(func() { close(stop) })
		defer unblock()
		t.Cleanup(unblock)
		closing := make(chan struct{})
		var calls atomic.Int32
		p := NewVersionedExecutorResolver(VersionedExecutorOptions{
			Cache: versionedCache(t, versionedBinaryFetcher(body)), MaxPooledExecutors: 1,
			IdleTTL: time.Minute, Clock: clock,
			Launcher: func(context.Context, string) (executor.TaskExecutor, error) {
				if calls.Add(1) == 1 {
					return &qcShutdownExecutor{id: "7001", closeStarted: closing, blockUntilStop: stop}, nil
				}
				return &qcShutdownExecutor{id: "7002"}, nil
			},
		})
		t.Cleanup(p.CloseAll)
		_, release := acquireVersioned(t, p, "tenant-a", &ref)
		release()
		advance(time.Minute)
		firstDone := make(chan error, 1)
		var firstRelease func()
		go func() {
			_, rel, err := p.Acquire(t.Context(), "tenant-b", &ref)
			firstRelease = rel
			firstDone <- err
		}()
		awaitClosed(t, closing, "retiring child close entry")
		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()
		_, nextRelease, err := p.Acquire(ctx, "tenant-c", &ref)
		if nextRelease != nil {
			nextRelease()
		}
		require.Error(t, err, "retiring child must occupy the sole pool slot")
		require.EqualValues(t, 1, calls.Load(), "no replacement may launch while the sole child is retiring")
		select {
		case err := <-firstDone:
			t.Fatalf("first acquire returned before retirement completed: %v", err)
		default:
		}
		unblock()
		require.NoError(t, awaitVersioned(t, firstDone, "first acquisition after retirement"))
		if firstRelease != nil {
			firstRelease()
		}
		require.EqualValues(t, 2, calls.Load())
	})

	t.Run("CloseAll waits for retiring child and closes it once", func(t *testing.T) {
		clock, advance := versionedClock()
		stop := make(chan struct{})
		unblock := sync.OnceFunc(func() { close(stop) })
		defer unblock()
		t.Cleanup(unblock)
		closing := make(chan struct{})
		var first *qcShutdownExecutor
		var calls atomic.Int32
		p := NewVersionedExecutorResolver(VersionedExecutorOptions{
			Cache: versionedCache(t, versionedBinaryFetcher(body)), MaxPooledExecutors: 1,
			IdleTTL: time.Minute, Clock: clock,
			Launcher: func(context.Context, string) (executor.TaskExecutor, error) {
				if calls.Add(1) == 1 {
					first = &qcShutdownExecutor{id: "7101", closeStarted: closing, blockUntilStop: stop}
					return first, nil
				}
				return &qcShutdownExecutor{id: "7102"}, nil
			},
		})
		t.Cleanup(p.CloseAll)
		_, release := acquireVersioned(t, p, "tenant-a", &ref)
		release()
		advance(time.Minute)
		acquiring := make(chan error, 1)
		go func() {
			_, rel, err := p.Acquire(t.Context(), "tenant-b", &ref)
			if rel != nil {
				rel()
			}
			acquiring <- err
		}()
		awaitClosed(t, closing, "retiring child close entry")
		closed := make(chan struct{})
		go func() {
			p.CloseAll()
			close(closed)
		}()
		select {
		case <-closed:
			t.Fatal("CloseAll returned while the retiring child was still closing")
		case <-time.After(150 * time.Millisecond):
		}
		unblock()
		awaitClosed(t, closed, "CloseAll completion")
		require.EqualValues(t, 1, first.closeCalls.Load(), "retiring child must be closed exactly once")
		require.Error(t, <-acquiring)
	})

	t.Run("EmergencyTerminate force-cancels retiring child and keeps resolver usable", func(t *testing.T) {
		clock, advance := versionedClock()
		neverStop := make(chan struct{})
		closing := make(chan struct{})
		var first *qcShutdownExecutor
		var calls atomic.Int32
		p := NewVersionedExecutorResolver(VersionedExecutorOptions{
			Cache: versionedCache(t, versionedBinaryFetcher(body)), MaxPooledExecutors: 1,
			IdleTTL: time.Minute, Clock: clock,
			Launcher: func(context.Context, string) (executor.TaskExecutor, error) {
				if calls.Add(1) == 1 {
					first = &qcShutdownExecutor{id: "7201", closeStarted: closing, blockUntilStop: neverStop}
					return first, nil
				}
				return &qcShutdownExecutor{id: "7202"}, nil
			},
		})
		t.Cleanup(p.CloseAll)
		_, release := acquireVersioned(t, p, "tenant-a", &ref)
		release()
		advance(time.Minute)
		acquiring := make(chan error, 1)
		go func() {
			_, rel, err := p.Acquire(t.Context(), "tenant-b", &ref)
			if rel != nil {
				rel()
			}
			acquiring <- err
		}()
		awaitClosed(t, closing, "retiring child close entry")
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		p.EmergencyTerminateContext(ctx)
		require.True(t, first.forced.Load(), "EmergencyTerminate must force-cancel the retiring child close")
		require.Error(t, awaitVersioned(t, acquiring, "canceled in-flight acquisition"))
		_, releaseFresh := acquireVersioned(t, p, "tenant-b", &ref)
		releaseFresh()
		require.GreaterOrEqual(t, calls.Load(), int32(2), "resolver must remain usable after EmergencyTerminate")
	})
}

func TestVersionedExecutorReplacesDeadChildWithoutAffectingReplacement(t *testing.T) {
	body := versionedFixtureBytes(t)
	ref := versionedRef(t, "1.0.0", body)
	p := versionedPool(t, versionedCache(t, versionedBinaryFetcher(body)), 1, time.Hour, nil)
	e, releaseOne := acquireVersioned(t, p, "team", &ref)
	_, releaseTwo := acquireVersioned(t, p, "team", &ref)
	pid, child := observeVersionedProcess(t, e, "team")
	require.NoError(t, child.Close())
	proc := e.(*process.ProcessExecutor)
	require.Eventually(t, func() bool { return len(proc.SupportedExecutors()) == 0 }, 3*time.Second, 5*time.Millisecond)
	replacement, releaseReplacement := acquireVersioned(t, p, "team", &ref)
	nextPID, _ := observeVersionedProcess(t, replacement, "team")
	require.NotEqual(t, pid, nextPID, "dead pooled executor must be replaced before TTL")
	releaseOne()
	releaseTwo()
	stillPID, _ := observeVersionedProcess(t, replacement, "team")
	require.Equal(t, nextPID, stillPID, "releasing old leases must not retire the replacement")
	require.NotEmpty(t, replacement.(*process.ProcessExecutor).SupportedExecutors())
	releaseReplacement()
}

func TestVersionedWorkerAbortCancelsColdAcquireWithoutStaleLaunch(t *testing.T) {
	body := []byte("benign cold download fixture")
	ref := versionedRef(t, "1.0.0", body)
	started, finish := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(finish) })
	defer unblock()
	var startOnce sync.Once
	var fetchCalls, launchCalls atomic.Int32
	cache := versionedCache(t, func(ctx context.Context, p model.PluginRef, a model.PluginAsset) (io.ReadCloser, error) {
		fetchCalls.Add(1)
		startOnce.Do(func() { close(started) })
		<-finish
		return versionedBinaryFetcher(body)(ctx, p, a)
	})
	pool := NewVersionedExecutorResolver(VersionedExecutorOptions{
		Cache: cache, MaxPooledExecutors: 1, IdleTTL: time.Hour,
		Launcher: func(context.Context, string) (executor.TaskExecutor, error) {
			n := launchCalls.Add(1)
			return &qcBlockingExecutor{id: strconv.Itoa(1000 + int(n))}, nil
		},
	})
	t.Cleanup(pool.CloseAll)
	tasks := newVersionedCompletingTasks()
	w := newVersionedWorker(t, &fakeRegistry{}, tasks, pool, []string{ref.Source})
	req1 := versionedStartRequest(&ref)
	req1.TaskID, req1.Spec.TaskID = "cold-1", "cold-1"
	req1.LeaseID, req1.LeaseKey = "cold-1", "cold-1-key"
	h := w.Handler()
	start := postVersionedAsync(t, h, "/start_task", req1)
	awaitVersioned(t, started, "cold fetch")
	abort := postJSON(t, h, "/abort_task", ControlTaskReq{
		TaskID: req1.TaskID, ProcessID: req1.ProcessID, LeaseID: req1.LeaseID,
		Attempt: req1.Attempt, Generation: req1.Generation,
	})
	require.Equal(t, http.StatusOK, abort.Code, abort.Body.String())
	require.Contains(t, abort.Body.String(), "\"found\":true")
	select {
	case rec := <-start:
		require.GreaterOrEqual(t, rec.Code, 400, rec.Body.String())
	case <-time.After(time.Second):
		t.Fatalf("aborted start is still waiting for cold download; active=%d", w.ActiveTasks())
	}
	require.Zero(t, w.ActiveTasks())
	require.Empty(t, tasks.startSnapshot())
	require.Zero(t, launchCalls.Load())
	unblock()
	ensureCtx, cancelEnsure := context.WithTimeout(t.Context(), versionedWatchdog)
	defer cancelEnsure()
	_, err := cache.Ensure(ensureCtx, ref, runtime.GOOS, runtime.GOARCH)
	require.NoError(t, err)
	require.EqualValues(t, 1, fetchCalls.Load())
	require.Zero(t, launchCalls.Load(), "aborted acquire must not publish a stale launch")
	require.Empty(t, tasks.startSnapshot())
	require.Zero(t, w.ActiveTasks())
	req2 := req1
	req2.TaskID, req2.Spec.TaskID = "cold-2", "cold-2"
	req2.LeaseID, req2.LeaseKey = "cold-2", "cold-2-key"
	requireVersionedDispatchSucceeded(t, postVersionedAsync(t, h, "/start_task", req2), tasks, req2)
	require.EqualValues(t, 1, launchCalls.Load())
	require.Zero(t, w.ActiveTasks())
}

func TestVersionedPoolPreservesExactNamespaceIdentityAndRejectsBlank(t *testing.T) {
	body := versionedFixtureBytes(t)
	ref := versionedRef(t, "1.0.0", body)
	p := versionedPool(t, versionedCache(t, versionedBinaryFetcher(body)), 2, time.Hour, nil)
	owners := []model.OwnerRef{{Namespace: "team", Kind: "run", ID: "a"}, {Namespace: "team ", Kind: "run", ID: "b"}}
	var pids []int
	for _, owner := range owners {
		require.NoError(t, owner.Validate())
		e, _ := acquireVersioned(t, p, owner.Namespace, &ref)
		pid, _ := observeVersionedProcess(t, e, owner.Namespace)
		pids = append(pids, pid)
	}
	require.NotEqual(t, pids[0], pids[1], "distinct accepted tenant identities must never share a process")
	firstAgain, _ := acquireVersioned(t, p, "team", &ref)
	firstPID, _ := observeVersionedProcess(t, firstAgain, "team")
	require.Equal(t, pids[0], firstPID)
	secondAgain, _ := acquireVersioned(t, p, "team ", &ref)
	secondPID, _ := observeVersionedProcess(t, secondAgain, "team ")
	require.Equal(t, pids[1], secondPID)

	var fetches atomic.Int32
	emptyCache := versionedCache(t, func(ctx context.Context, p model.PluginRef, a model.PluginAsset) (io.ReadCloser, error) {
		fetches.Add(1)
		return versionedBinaryFetcher(body)(ctx, p, a)
	})
	emptyPool := versionedPool(t, emptyCache, 1, time.Hour, nil)
	for _, namespace := range []string{"", "   ", "\t\n"} {
		_, release, err := emptyPool.Acquire(t.Context(), namespace, &ref)
		if release != nil {
			release()
		}
		require.Error(t, err)
	}
	require.Zero(t, fetches.Load())

	t.Run("worker does not normalize accepted namespaces", func(t *testing.T) {
		body := []byte("namespace fixture")
		ref := versionedRef(t, "1.0.0", body)
		var mu sync.Mutex
		var recorded []string
		var launches atomic.Int32
		pool := NewVersionedExecutorResolver(VersionedExecutorOptions{
			Cache: versionedCache(t, versionedBinaryFetcher(body)), MaxPooledExecutors: 2, IdleTTL: time.Hour,
			Launcher: func(context.Context, string) (executor.TaskExecutor, error) {
				n := launches.Add(1)
				return &qcNamespaceExecutor{
					id: strconv.Itoa(2000 + int(n)),
					record: func(namespace string) {
						mu.Lock()
						recorded = append(recorded, namespace)
						mu.Unlock()
					},
				}, nil
			},
		})
		t.Cleanup(pool.CloseAll)
		tasks := newVersionedCompletingTasks()
		w := newVersionedWorker(t, &fakeRegistry{}, tasks, pool, []string{ref.Source})
		for index, namespace := range []string{"team", "team "} {
			req := versionedStartRequest(&ref)
			req.TaskID, req.Spec.TaskID = fmt.Sprintf("ns-%d", index), fmt.Sprintf("ns-%d", index)
			req.LeaseID, req.LeaseKey = req.TaskID, req.TaskID+"-key"
			req.Spec.Owner = model.OwnerRef{Namespace: namespace, Kind: "run", ID: req.TaskID}
			require.NoError(t, req.Spec.Owner.Validate())
			rec := awaitVersioned(t, postVersionedAsync(t, w.Handler(), "/start_task", req), "namespace start")
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			done := awaitVersioned(t, tasks.completed, "namespace completion")
			require.Equal(t, req.TaskID, done.TaskID)
			require.Equal(t, model.TaskStatusSucceeded, done.Status)
		}
		require.EqualValues(t, 2, launches.Load())
		mu.Lock()
		got := append([]string(nil), recorded...)
		mu.Unlock()
		require.ElementsMatch(t, []string{"team", "team "}, got)
	})
}

func TestVersionedHostHelperRoutingSeparatesPinnedAndStatic(t *testing.T) {
	body := versionedFixtureBytes(t)
	ref := versionedRef(t, "1.0.0", body)
	staticHelper := &recordingHostHelper{}
	var downloads atomic.Int32
	cache := versionedCache(t, func(ctx context.Context, p model.PluginRef, a model.PluginAsset) (io.ReadCloser, error) {
		downloads.Add(1)
		return versionedBinaryFetcher(body)(ctx, p, a)
	})
	unrelated := NewVersionedHostHelperResolver(VersionedHostHelperOptions{
		Cache: cache, AllowedSources: map[string][]string{"unrelated-helper": {ref.Source}},
	})
	w := newTestWorkerWithOptions(t, &fakeRegistry{}, &fakeTasks{}, nil, func(o *Options) {
		o.HostHelpers = map[string]HostHelperRegistration{
			helperTestName: {Scopes: []string{model.SecretScopeHostHelper}, Helper: staticHelper},
		}
		o.VersionedHostHelpers = unrelated
		o.SecretResolver = hostHelperResolver(helperTestSecret)
	})
	unpinnedReq := versionedStartRequest(nil)
	unpinnedReq.Spec.Owner.Namespace = "sofa"
	unpinnedReq.Spec.SecretRefs = []model.SecretRef{{Name: "fixture-secret", Source: "SOFA_GIT_TOKEN", Scope: model.SecretScopeHostHelper}}
	result, err := prepareVersionedHostHelper(t, w, unpinnedReq, helperTestName, "fixture-secret", model.SecretScopeHostHelper)
	require.NoError(t, err)
	require.Equal(t, []string{"HELPER_READY=1"}, result.Env)
	require.Equal(t, 1, staticHelper.callCount())
	require.Zero(t, downloads.Load())

	pinnedReq := unpinnedReq
	pinnedReq.Spec.HostHelperRefs = map[string]model.PluginRef{helperTestName: ref}
	_, err = prepareVersionedHostHelper(t, w, pinnedReq, helperTestName, "fixture-secret", model.SecretScopeHostHelper)
	require.Error(t, err)
	require.Contains(t, err.Error(), "is not allowed")
	require.Equal(t, 1, staticHelper.callCount(), "denied pin must not fall back to static helper")
	require.Zero(t, downloads.Load())

	var emptyDownloads atomic.Int32
	emptyStatic := &recordingHostHelper{}
	emptyWorker := newTestWorkerWithOptions(t, &fakeRegistry{}, &fakeTasks{}, nil, func(o *Options) {
		o.HostHelpers = map[string]HostHelperRegistration{
			helperTestName: {Scopes: []string{model.SecretScopeHostHelper}, Helper: emptyStatic},
		}
		o.VersionedHostHelpers = NewVersionedHostHelperResolver(VersionedHostHelperOptions{
			Cache: versionedCache(t, func(ctx context.Context, p model.PluginRef, a model.PluginAsset) (io.ReadCloser, error) {
				emptyDownloads.Add(1)
				return versionedBinaryFetcher(body)(ctx, p, a)
			}),
		})
		o.SecretResolver = hostHelperResolver(helperTestSecret)
	})
	_, err = prepareVersionedHostHelper(t, emptyWorker, pinnedReq, helperTestName, "fixture-secret", model.SecretScopeHostHelper)
	require.Error(t, err)
	require.Zero(t, emptyStatic.callCount())
	require.Zero(t, emptyDownloads.Load())

	allowedStatic := &recordingHostHelper{}
	allowedCache := versionedCache(t, func(ctx context.Context, p model.PluginRef, a model.PluginAsset) (io.ReadCloser, error) {
		downloads.Add(1)
		return versionedBinaryFetcher(body)(ctx, p, a)
	})
	allowed := NewVersionedHostHelperResolver(VersionedHostHelperOptions{
		Cache: allowedCache, AllowedSources: map[string][]string{helperTestName: {ref.Source}},
	})
	allowedWorker := newTestWorkerWithOptions(t, &fakeRegistry{}, &fakeTasks{}, nil, func(o *Options) {
		o.HostHelpers = map[string]HostHelperRegistration{
			helperTestName: {Scopes: []string{model.SecretScopeHostHelper}, Helper: allowedStatic},
		}
		o.VersionedHostHelpers = allowed
		o.SecretResolver = hostHelperResolver(helperTestSecret)
	})
	result, err = prepareVersionedHostHelper(t, allowedWorker, pinnedReq, helperTestName, "fixture-secret", model.SecretScopeHostHelper)
	require.NoError(t, err)
	require.Equal(t, []string{"SOFA_FIXTURE_READY=left=right"}, result.Env)
	require.Zero(t, allowedStatic.callCount())
	require.EqualValues(t, 1, downloads.Load())
}

func TestVersionedWorkerEmergencyStopForcesCapturedExecutorsPromptly(t *testing.T) {
	t.Run("two ready executors forced before graceful completion", func(t *testing.T) {
		body := []byte("e-stop fixture")
		ref := versionedRef(t, "1.0.0", body)
		var calls atomic.Int32
		execs := make([]*qcShutdownExecutor, 2)
		pool := NewVersionedExecutorResolver(VersionedExecutorOptions{
			Cache: versionedCache(t, versionedBinaryFetcher(body)), MaxPooledExecutors: 2, IdleTTL: time.Hour,
			Launcher: func(context.Context, string) (executor.TaskExecutor, error) {
				index := int(calls.Add(1)) - 1
				exec := &qcShutdownExecutor{
					id: strconv.Itoa(3000 + index), closeStarted: make(chan struct{}),
					gracefulDone: make(chan struct{}), gracefulDelay: 3 * time.Second,
				}
				if index < len(execs) {
					execs[index] = exec
				}
				return exec, nil
			},
		})
		t.Cleanup(pool.CloseAll)
		w := newTestWorkerWithOptions(t, &fakeRegistry{}, &fakeTasks{}, nil, func(o *Options) {
			o.VersionedExecutors = pool
			o.EmergencyHarnessKiller = func(context.Context) int { return 0 }
		})
		_, releaseA := acquireVersioned(t, pool, "tenant-a", &ref)
		_, releaseB := acquireVersioned(t, pool, "tenant-b", &ref)
		require.Len(t, execs, 2)
		start := time.Now()
		resp := w.EmergencyStop(t.Context(), EmergencyStopReq{Generation: 1})
		elapsed := time.Since(start)
		require.True(t, resp.Accepted)
		require.Less(t, elapsed, 1500*time.Millisecond, "E-Stop must not wait for graceful shutdown")
		for _, exec := range execs {
			awaitClosed(t, exec.closeStarted, "forced close request")
			require.True(t, exec.forced.Load(), "E-Stop must force-terminate captured executor")
			requireChannelOpen(t, exec.gracefulDone, "graceful shutdown completion")
		}
		releaseA()
		releaseB()
		fresh, releaseFresh := acquireVersioned(t, pool, "tenant-fresh", &ref)
		require.NotNil(t, fresh)
		require.EqualValues(t, 3, calls.Load())
		freshExec, ok := fresh.(*qcShutdownExecutor)
		require.True(t, ok)
		requireChannelOpen(t, freshExec.closeStarted, "fresh executor close")
		releaseFresh()
	})

	t.Run("in-flight launch is canceled and does not survive", func(t *testing.T) {
		body := []byte("in-flight launch fixture")
		ref := versionedRef(t, "1.0.0", body)
		launchEntered := make(chan struct{})
		launchCanceled := make(chan struct{})
		var calls atomic.Int32
		pool := NewVersionedExecutorResolver(VersionedExecutorOptions{
			Cache: versionedCache(t, versionedBinaryFetcher(body)), MaxPooledExecutors: 1, IdleTTL: time.Hour,
			Launcher: func(ctx context.Context, _ string) (executor.TaskExecutor, error) {
				if calls.Add(1) == 1 {
					close(launchEntered)
					<-ctx.Done()
					close(launchCanceled)
					return nil, ctx.Err()
				}
				return &qcShutdownExecutor{id: "4000", closeStarted: make(chan struct{})}, nil
			},
		})
		t.Cleanup(pool.CloseAll)
		type acquisition struct {
			exec    executor.TaskExecutor
			release func()
			err     error
		}
		acq := make(chan acquisition, 1)
		go func() {
			exec, release, err := pool.Acquire(context.Background(), "tenant-a", &ref)
			acq <- acquisition{exec, release, err}
		}()
		awaitClosed(t, launchEntered, "launch entry")
		stopCtx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		pool.EmergencyTerminateContext(stopCtx)
		awaitClosed(t, launchCanceled, "launch cancellation")
		got := awaitVersioned(t, acq, "canceled acquisition")
		if got.release != nil {
			got.release()
		}
		require.Error(t, got.err)
		require.Nil(t, got.exec)
		fresh, releaseFresh := acquireVersioned(t, pool, "tenant-fresh", &ref)
		require.NotNil(t, fresh)
		require.EqualValues(t, 2, calls.Load())
		releaseFresh()
	})
}

func startPinnedInteractTask(t *testing.T, mode string) (*TaskWorker, *versionedCompletingTasks, StartTaskReq, net.Conn) {
	t.Helper()
	body := versionedFixtureBytes(t)
	ref := versionedRef(t, "1.0.0", body)
	cache := versionedCache(t, versionedBinaryFetcher(body))
	binary, err := cache.Ensure(t.Context(), ref, runtime.GOOS, runtime.GOARCH)
	require.NoError(t, err)
	dir := filepath.Dir(binary)
	gate := listenHostHelperFixture(t)
	require.NoError(t, gate.SetDeadline(time.Now().Add(versionedWatchdog)))
	require.NoError(t, os.WriteFile(filepath.Join(dir, versionedInteractModeFile), []byte(mode), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, versionedInteractGateFile), []byte(gate.Addr().String()), 0o600))
	pool := versionedPool(t, cache, 1, time.Hour, nil)
	tasks := newVersionedCompletingTasks()
	w := newVersionedWorker(t, &fakeRegistry{}, tasks, pool, []string{ref.Source})
	req := versionedStartRequest(&ref)
	req.TaskID, req.Spec.TaskID = "interact-task", "interact-task"
	req.LeaseID, req.LeaseKey = "interact-lease", "interact-lease-key"
	rec := awaitVersioned(t, postVersionedAsync(t, w.Handler(), "/start_task", req), "pinned interact start")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	gateConn, err := gate.Accept()
	require.NoError(t, err)
	t.Cleanup(func() { _ = gateConn.Close() })
	require.NoError(t, gateConn.SetDeadline(time.Now().Add(versionedWatchdog)))
	var marker [1]byte
	_, err = io.ReadFull(gateConn, marker[:])
	require.NoError(t, err)
	require.Equal(t, byte('S'), marker[0])
	return w, tasks, req, gateConn
}

func TestVersionedWorkerPinnedProtocolV2RetainsInteract(t *testing.T) {
	t.Run("streams interact events", func(t *testing.T) {
		w, tasks, req, gateConn := startPinnedInteractTask(t, "stream")
		rec := postJSON(t, w.Handler(), "/interact_task", InteractTaskReq{
			TaskID: req.TaskID, ProcessID: req.ProcessID, LeaseID: req.LeaseID,
			Generation: req.Generation, Attempt: req.Attempt,
			InteractionID: "interact-1", Method: "get", Stream: false,
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var resp InteractTaskResp
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		require.NotNil(t, resp.Terminal)
		require.True(t, resp.Terminal.Terminal)
		require.Contains(t, rec.Body.String(), "pinned-v2-interact")
		require.Contains(t, rec.Body.String(), "completed")
		require.NoError(t, gateConn.Close())
		done := awaitVersioned(t, tasks.completed, "interact task completion")
		require.Equal(t, model.TaskStatusSucceeded, done.Status)
		require.Eventually(t, func() bool { return w.ActiveTasks() == 0 }, 3*time.Second, 5*time.Millisecond)
	})

	t.Run("non-interactive pinned fixture rejects cleanly", func(t *testing.T) {
		w, tasks, req, gateConn := startPinnedInteractTask(t, "none")
		rec := postJSON(t, w.Handler(), "/interact_task", InteractTaskReq{
			TaskID: req.TaskID, ProcessID: req.ProcessID, LeaseID: req.LeaseID,
			Generation: req.Generation, Attempt: req.Attempt,
			InteractionID: "interact-2", Method: "get", Stream: false,
		})
		require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), "UNSUPPORTED_CAPABILITY")
		require.NoError(t, gateConn.Close())
		done := awaitVersioned(t, tasks.completed, "non-interactive task completion")
		require.Equal(t, model.TaskStatusSucceeded, done.Status)
		require.Eventually(t, func() bool { return w.ActiveTasks() == 0 }, 3*time.Second, 5*time.Millisecond)
	})
}

func TestVersionedWorkerCapsConcurrencyByPoolBound(t *testing.T) {
	body := []byte("pool bound fixture")
	ref := versionedRef(t, "1.0.0", body)
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(releaseFirst) })
	defer unblock()
	var calls atomic.Int32
	pool := NewVersionedExecutorResolver(VersionedExecutorOptions{
		Cache: versionedCache(t, versionedBinaryFetcher(body)), MaxPooledExecutors: 1, IdleTTL: time.Hour,
		Launcher: func(context.Context, string) (executor.TaskExecutor, error) {
			n := calls.Add(1)
			exec := &qcBlockingExecutor{id: strconv.Itoa(5000 + int(n))}
			if n == 1 {
				exec.started = firstStarted
				exec.release = releaseFirst
			}
			return exec, nil
		},
	})
	t.Cleanup(pool.CloseAll)
	tasks := newVersionedCompletingTasks()
	w := newTestWorkerWithOptions(t, &fakeRegistry{}, tasks, nil, func(o *Options) {
		o.VersionedExecutors = pool
		o.AllowedExecutorSources = []string{ref.Source}
		o.Capacity.MaxConcurrency = 2
	})
	require.Equal(t, 1, w.opts.Capacity.MaxConcurrency, "pool bound must cap advertised/local concurrency")
	req1 := versionedStartRequest(&ref)
	req1.TaskID, req1.Spec.TaskID = "cap-1", "cap-1"
	req1.LeaseID, req1.LeaseKey = "cap-1", "cap-1-key"
	req1.Spec.Owner = model.OwnerRef{Namespace: "tenant-a", Kind: "run", ID: "cap-1"}
	rec1 := awaitVersioned(t, postVersionedAsync(t, w.Handler(), "/start_task", req1), "first capped task start")
	require.Equal(t, http.StatusOK, rec1.Code, rec1.Body.String())
	awaitClosed(t, firstStarted, "first capped task execution")
	req2 := versionedStartRequest(&ref)
	req2.TaskID, req2.Spec.TaskID = "cap-2", "cap-2"
	req2.LeaseID, req2.LeaseKey = "cap-2", "cap-2-key"
	req2.Spec.Owner = model.OwnerRef{Namespace: "tenant-b", Kind: "run", ID: "cap-2"}
	rec2 := postJSON(t, w.Handler(), "/start_task", req2)
	require.Equal(t, http.StatusConflict, rec2.Code, rec2.Body.String())
	require.Contains(t, rec2.Body.String(), "CAPACITY_EXHAUSTED")
	require.NotContains(t, rec2.Body.String(), "UNSUPPORTED_EXECUTOR")
	require.Equal(t, 1, w.ActiveTasks())
	require.EqualValues(t, 1, calls.Load(), "second task must not reach the pool while the slot is full")
	unblock()
	done1 := awaitVersioned(t, tasks.completed, "first capped task completion")
	require.Equal(t, req1.TaskID, done1.TaskID)
	require.Eventually(t, func() bool { return w.ActiveTasks() == 0 }, 3*time.Second, 5*time.Millisecond)
	rec3 := awaitVersioned(t, postVersionedAsync(t, w.Handler(), "/start_task", req2), "second task start after release")
	require.Equal(t, http.StatusOK, rec3.Code, rec3.Body.String())
	done2 := awaitVersioned(t, tasks.completed, "second task completion")
	require.Equal(t, req2.TaskID, done2.TaskID)
	require.Equal(t, model.TaskStatusSucceeded, done2.Status)
	require.EqualValues(t, 2, calls.Load())
	require.Eventually(t, func() bool { return w.ActiveTasks() == 0 }, 3*time.Second, 5*time.Millisecond)
}

func TestVersionedWorkerReleasesPoolLeaseBeforeSettlingActiveSlot(t *testing.T) {
	body := []byte("pool quota ordering fixture")
	ref := versionedRef(t, "1.0.0", body)
	started, releaseExec := make(chan struct{}), make(chan struct{})
	unblockExec := sync.OnceFunc(func() { close(releaseExec) })
	defer unblockExec()
	pool := NewVersionedExecutorResolver(VersionedExecutorOptions{
		Cache: versionedCache(t, versionedBinaryFetcher(body)), MaxPooledExecutors: 1, IdleTTL: time.Hour,
		Launcher: func(context.Context, string) (executor.TaskExecutor, error) {
			return &qcBlockingExecutor{id: "5100", started: started, release: releaseExec}, nil
		},
	})
	t.Cleanup(pool.CloseAll)
	tasks := newVersionedCompletingTasks()
	w := newTestWorkerWithOptions(t, &fakeRegistry{}, tasks, nil, func(o *Options) {
		o.VersionedExecutors = pool
		o.AllowedExecutorSources = []string{ref.Source}
		o.Capacity.MaxConcurrency = 1
	})
	req := versionedStartRequest(&ref)
	req.TaskID, req.Spec.TaskID = "quota-1", "quota-1"
	req.LeaseID, req.LeaseKey = "quota-1", "quota-1-key"
	req.Spec.Owner = model.OwnerRef{Namespace: "tenant-a", Kind: "run", ID: "quota-1"}
	rec := awaitVersioned(t, postVersionedAsync(t, w.Handler(), "/start_task", req), "quota task start")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	awaitClosed(t, started, "quota task execution")

	interactCanceled, interactRelease := make(chan struct{}), make(chan struct{})
	unblockInteract := sync.OnceFunc(func() { close(interactRelease) })
	defer unblockInteract()
	var act *activeTask
	w.mu.Lock()
	for _, candidate := range w.active {
		if candidate != nil && candidate.assign.TaskID == req.TaskID {
			act = candidate
			break
		}
	}
	w.mu.Unlock()
	require.NotNil(t, act)
	var cancelOnce sync.Once
	act.interactMu.Lock()
	act.interactWG.Add(1)
	act.interacts = map[uint64]*interactEntry{1: {cancel: func() {
		cancelOnce.Do(func() {
			close(interactCanceled)
			<-interactRelease
			act.interactWG.Done()
		})
	}}}
	act.interactMu.Unlock()

	unblockExec()
	awaitClosed(t, interactCanceled, "interaction cancellation after settle")
	require.Zero(t, w.ActiveTasks(), "settleActive must remove the task before interaction drain")
	next, nextRelease, err := pool.Acquire(t.Context(), "tenant-b", &ref)
	require.NoError(t, err, "pool lease must be released before the worker slot opens")
	require.NotNil(t, next)
	if nextRelease != nil {
		nextRelease()
	}
	unblockInteract()
}

func TestVersionedHostHelperRespectsLegacyScopeOptIn(t *testing.T) {
	body := versionedFixtureBytes(t)
	ref := versionedRef(t, "1.0.0", body)
	for _, tc := range []struct {
		name       string
		scope      string
		legacy     bool
		wantOK     bool
		wantMarker bool
	}{
		{"host helper default", model.SecretScopeHostHelper, false, true, true},
		{"git cred helper rejected by default", model.SecretScopeGitCredHelper, false, false, false},
		{"git cred helper allowed with legacy opt-in", model.SecretScopeGitCredHelper, true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cache := versionedCache(t, versionedBinaryFetcher(body))
			binary, err := cache.Ensure(t.Context(), ref, runtime.GOOS, runtime.GOARCH)
			require.NoError(t, err)
			marker := filepath.Join(filepath.Dir(binary), versionedHelperInvoked)
			resolver := NewVersionedHostHelperResolver(VersionedHostHelperOptions{
				Cache: cache, AllowedSources: map[string][]string{helperTestName: {ref.Source}}, LegacyGitScope: tc.legacy,
			})
			w := newTestWorkerWithOptions(t, &fakeRegistry{}, &fakeTasks{}, nil, func(o *Options) {
				o.VersionedHostHelpers = resolver
				o.SecretResolver = hostHelperResolver(helperTestSecret)
			})
			req := versionedStartRequest(nil)
			req.Spec.Owner.Namespace = "sofa"
			req.Spec.HostHelperRefs = map[string]model.PluginRef{helperTestName: ref}
			req.Spec.SecretRefs = []model.SecretRef{{Name: "fixture-secret", Source: "SOFA_GIT_TOKEN", Scope: tc.scope}}
			result, err := prepareVersionedHostHelper(t, w, req, helperTestName, "fixture-secret", tc.scope)
			if tc.wantOK {
				require.NoError(t, err)
				require.Equal(t, []string{"SOFA_FIXTURE_READY=left=right"}, result.Env)
				require.FileExists(t, marker)
				return
			}
			require.Error(t, err)
			require.Contains(t, err.Error(), "not authorized for secret scope")
			_, statErr := os.Stat(marker)
			require.ErrorIs(t, statErr, os.ErrNotExist)
		})
	}
}

func TestVersionedExecutorCanAdmitBoundedAndInvalidPinRollsBack(t *testing.T) {
	body := []byte("bounded admission fixture")
	base := versionedRef(t, "1.0.0", body)
	localPlatform := runtime.GOOS + "_" + runtime.GOARCH
	assets := make(map[string]model.PluginAsset, 150)
	for osIndex := 0; osIndex < 12; osIndex++ {
		for archIndex := 0; archIndex < 12; archIndex++ {
			platform := fmt.Sprintf("os%d_arch%d", osIndex, archIndex)
			assets[platform] = model.PluginAsset{SHA256: strings.Repeat("a", 64), BinaryName: "fixture"}
		}
	}
	assets[localPlatform] = base.Assets[localPlatform]
	ref := base
	ref.Assets = assets
	require.NoError(t, ref.Validate())

	allowed := make([]string, 0, 121)
	allowed = append(allowed, "github.com/example")
	for i := 0; i < 120; i++ {
		allowed = append(allowed, fmt.Sprintf("github.com/example/grant%d", i))
	}
	var fetches, launches atomic.Int32
	cache := &installer.CacheStore{
		CacheDir: t.TempDir(),
		Policy:   installer.TrustPolicy{AllowedSources: allowed, DownloadTimeout: versionedWatchdog},
		Fetcher: versionedFetcher(func(ctx context.Context, p model.PluginRef, a model.PluginAsset) (io.ReadCloser, error) {
			fetches.Add(1)
			return versionedBinaryFetcher(body)(ctx, p, a)
		}),
	}
	pool := NewVersionedExecutorResolver(VersionedExecutorOptions{
		Cache: cache, MaxPooledExecutors: 1, IdleTTL: time.Hour,
		Launcher: func(context.Context, string) (executor.TaskExecutor, error) {
			launches.Add(1)
			return &qcBlockingExecutor{id: "6000"}, nil
		},
	})
	t.Cleanup(pool.CloseAll)
	require.NoError(t, pool.CanAdmit(&ref))
	require.Zero(t, fetches.Load(), "CanAdmit must not perform cache I/O")
	denied := ref
	denied.Source = "github.com/denied/executor"
	require.Error(t, pool.CanAdmit(&denied))

	invalid := ref
	invalidAssets := make(map[string]model.PluginAsset, len(ref.Assets)+1)
	for platform, asset := range ref.Assets {
		invalidAssets[platform] = asset
	}
	invalidAssets["broken_platform"] = model.PluginAsset{SHA256: "not-a-sha", BinaryName: "fixture"}
	invalid.Assets = invalidAssets
	require.NoError(t, pool.CanAdmit(&invalid), "CanAdmit checks only the local platform asset")
	require.Error(t, invalid.Validate())
	exec, release, err := pool.Acquire(t.Context(), "tenant-a", &invalid)
	if release != nil {
		release()
	}
	require.Error(t, err)
	require.Nil(t, exec)
	require.Zero(t, fetches.Load())
	require.Zero(t, launches.Load())

	tasks := &fakeTasks{}
	w := newVersionedWorker(t, &fakeRegistry{}, tasks, pool, []string{ref.Source})
	rec := postJSON(t, w.Handler(), "/start_task", versionedStartRequest(&invalid))
	require.GreaterOrEqual(t, rec.Code, 400, rec.Body.String())
	require.Zero(t, w.ActiveTasks())
	require.Empty(t, tasks.startSnapshot())
	require.Zero(t, launches.Load())
	require.Zero(t, fetches.Load())
}

func TestVersionedHostHelperSharesCacheFlightPerSource(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		body := versionedFixtureBytes(t)
		ref := versionedRef(t, "1.0.0", body)
		started, finish := make(chan struct{}), make(chan struct{})
		unblock := sync.OnceFunc(func() { close(finish) })
		var startOnce sync.Once
		var calls atomic.Int32
		cache := versionedCache(t, func(ctx context.Context, p model.PluginRef, a model.PluginAsset) (io.ReadCloser, error) {
			calls.Add(1)
			startOnce.Do(func() { close(started) })
			<-finish
			return versionedBinaryFetcher(body)(ctx, p, a)
		})
		resolver := NewVersionedHostHelperResolver(VersionedHostHelperOptions{
			Cache: cache, AllowedSources: map[string][]string{helperTestName: {ref.Source}},
		})
		task := executor.AssignedTask{TaskID: "shared-helper", Spec: model.TaskSpec{
			HostHelperRefs: map[string]model.PluginRef{helperTestName: ref},
		}}
		type result struct {
			reg HostHelperRegistration
			ok  bool
			err error
		}
		results := make(chan result, 2)
		start := make(chan struct{})
		ready := make(chan struct{}, 2)
		var wg sync.WaitGroup
		defer func() {
			unblock()
			wg.Wait()
		}()
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ready <- struct{}{}
				<-start
				reg, ok, err := resolver.Resolve(context.Background(), task, helperTestName)
				results <- result{reg, ok, err}
			}()
		}
		<-ready
		<-ready
		close(start)

		// synctest.Wait returns only when both goroutines are durably blocked:
		// the shared resolver waits on the single in-flight download, and a
		// regression that starts a second download would also be blocked here and
		// caught immediately by the fetch count instead of a timing sleep.
		synctest.Wait()
		require.EqualValues(t, 1, calls.Load(), "concurrent cold helper resolves must share one download flight")
		select {
		case <-started:
		default:
			t.Fatal("shared helper fetch was not entered")
		}
		unblock()
		wg.Wait()
		for i := 0; i < 2; i++ {
			got := <-results
			require.NoError(t, got.err)
			require.True(t, got.ok)
			require.NotEmpty(t, got.reg.ExternalBinary)
		}
		require.EqualValues(t, 1, calls.Load(), "concurrent cold helper resolves must share one download flight")
	})
}

// --- QC round 2 regression tests ---

func TestQCIdleRetirementAllowsValidDispatch(t *testing.T) {
	body := []byte("benign finite retirement fixture")
	ref := versionedRef(t, "1.0.0", body)
	child := &qcShutdownExecutor{id: "1", closeStarted: make(chan struct{}), gracefulDelay: 2 * time.Second}
	var launches atomic.Int32
	pool := NewVersionedExecutorResolver(VersionedExecutorOptions{
		Cache: versionedCache(t, versionedBinaryFetcher(body)), MaxPooledExecutors: 1, IdleTTL: 30 * time.Millisecond, Launcher: func(context.Context, string) (executor.TaskExecutor, error) {
			if launches.Add(1) == 1 {
				return child, nil
			}
			return &qcBlockingExecutor{id: "2"}, nil
		}})
	t.Cleanup(pool.CloseAll)
	tasks := newVersionedCompletingTasks()
	w := newVersionedWorker(t, &fakeRegistry{}, tasks, pool, []string{ref.Source})
	req := versionedStartRequest(&ref)
	first := postJSON(t, w.Handler(), "/start_task", req)
	require.Equal(t, http.StatusOK, first.Code, first.Body.String())
	require.Equal(t, model.TaskStatusSucceeded, awaitVersioned(t, tasks.completed, "first completion").Status)
	awaitVersioned(t, child.closeStarted, "background retirement enters graceful close")
	require.Zero(t, w.ActiveTasks())
	req.TaskID, req.Spec.TaskID = "next", "next"
	req.LeaseID, req.LeaseKey = "next-lease", "next-key"
	req.Spec.Owner.Namespace = "other-team"
	nextDone := postVersionedAsync(t, w.Handler(), "/start_task", req)
	require.Never(t, func() bool { return launches.Load() > 1 }, 200*time.Millisecond, 10*time.Millisecond,
		"no replacement may launch before the retiring child is reaped")
	select {
	case rec := <-nextDone:
		t.Fatalf("valid dispatch returned before retirement completed: %d %s", rec.Code, rec.Body.String())
	default:
	}
	next := awaitVersioned(t, nextDone, "valid dispatch after retirement")
	require.Equal(t, http.StatusOK, next.Code, next.Body.String())
	require.NotContains(t, next.Body.String(), "UNSUPPORTED_EXECUTOR")
	require.Equal(t, model.TaskStatusSucceeded, awaitVersioned(t, tasks.completed, "next completion").Status)
	require.EqualValues(t, 2, launches.Load())
}
