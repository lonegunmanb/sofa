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
	versionedLaunchFile    = "303c-launch-observer"
	versionedStartedFile   = "303c-child-started"
	versionedFixtureSource = "github.com/example/executor"
	versionedFixtureBinary = "nib-303c-fixture.exe"
	versionedWatchdog      = 12 * time.Second
)

// The resolver launches a verified binary directly, without test-only arguments.
// Use the installed fixture basename to keep this entry separate from TestMain.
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
	pluginpb.RegisterExecutorPluginServer(server, versionedPIDFixture{observer: observer})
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
	in := bufio.NewReader(os.Stdin)
	var req hostHelperFixtureRequest
	line, err := in.ReadBytes(byte(10))
	if err != nil || json.Unmarshal(line, &req) != nil ||
		!slices.Equal(os.Args[1:], []string{"host-helper", helperTestName}) ||
		req.Helper != helperTestName || req.SecretName != "fixture-secret" ||
		req.SecretScope != model.SecretScopeHostHelper || req.Secret != helperTestSecret {
		_, _ = fmt.Fprintln(os.Stderr, "fixture: incorrect argv or host helper request")
		return 2
	}
	return serveHostHelperFixtureReply(in, req.Parameters)
}

type versionedPIDFixture struct {
	pluginpb.UnimplementedExecutorPluginServer
	observer net.Conn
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
		return status.Error(codes.FailedPrecondition, "fixture rejected handshake")
	}
	return nil
}

func (versionedPIDFixture) Execute(req *pluginpb.ExecuteRequest, stream pluginpb.ExecutorPlugin_ExecuteServer) error {
	var spec model.TaskSpec
	if err := json.Unmarshal(req.GetTask().GetSpecJson(), &spec); err != nil {
		return err
	}
	if len(spec.Payload) != 0 && string(spec.Payload) != "null" {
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
	resolver := NewVersionedExecutorResolver(VersionedExecutorOptions{Cache: cache, MaxPooledExecutors: max, IdleTTL: ttl, Clock: clock})
	t.Cleanup(resolver.CloseAll)
	return resolver
}

func versionedPending(t *testing.T, err error) {
	t.Helper()
	if errors.Is(err, errVersionedResolversPending) {
		// PENDING_IMPL: exercise the implemented resolver and assert its behavior.
		t.Skip("pending implementation in next worker")
	}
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
		if errors.Is(admissionErr, errVersionedResolversPending) {
			require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
			require.Zero(t, w.ActiveTasks())
			require.Zero(t, calls.Load())
			versionedPending(t, admissionErr)
		}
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
			if errors.Is(admissionErr, errVersionedResolversPending) {
				require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
				require.Empty(t, tasks.startSnapshot())
				versionedPending(t, admissionErr)
			}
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
			if len(sources) > 0 && len(got.AllowedExecutorSources) == 0 && errors.Is(pool.CanAdmit(nil), errVersionedResolversPending) {
				// PENDING_IMPL: the registry request carries the operator's executor allowlist.
				t.Skip("pending implementation in next worker")
			}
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
	stubProbe := versionedPool(t, versionedCache(t, nil), 1, time.Hour, nil)
	if rec.Code == http.StatusOK && errors.Is(stubProbe.CanAdmit(&ref), errVersionedResolversPending) {
		// PENDING_IMPL: a pinned request without policy must fail even when the static name exists.
		t.Skip("pending implementation in next worker")
	}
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
	if errors.Is(admission, errVersionedResolversPending) {
		got := awaitVersioned(t, first, "pending acquisition")
		require.NoFileExists(t, aStarted)
		versionedPending(t, got.err)
		t.Fatal("admission is still pending")
	}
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
	if admission := pool.CanAdmit(&ref); errors.Is(admission, errVersionedResolversPending) {
		require.ErrorIs(t, err, ErrUnsupportedExecutor)
		requireVersionedDispatchSettled(t, w, tasks)
		versionedPending(t, admission)
	}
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
	if errors.Is(admissionErr, errVersionedResolversPending) {
		rec := awaitVersioned(t, response, "baseline pinned dispatch")
		require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
		require.Zero(t, w.ActiveTasks())
		assertNoVersionedLaunch(t, marker)
		versionedPending(t, admissionErr)
	}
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
		if !errors.Is(pool.CanAdmit(&valid), errVersionedResolversPending) {
			requireVersionedDispatchSettled(t, w, &tasks.fakeTasks)
			require.Zero(t, fetches.Load())
			require.Zero(t, secretCalls.Load())
			require.Zero(t, builtinCalls.Load())
		}
	}
	if admissionErr := pool.CanAdmit(&valid); errors.Is(admissionErr, errVersionedResolversPending) {
		require.Equal(t, http.StatusOK, replies[0].Code, replies[0].Body.String())
		require.Positive(t, secretCalls.Load(), "the pre-feature worker enters builtin admission")
		versionedPending(t, admissionErr)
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
