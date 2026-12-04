package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	runtimepb "github.com/dapr/dapr/pkg/proto/runtime/v1"
	"github.com/lonegunmanb/sofa/internal/worker/daemon"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

func TestResolveWorkerBlobFlags(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		flags      blobStoreFlags
		stateDir   string
		wantExpl   bool
		wantDefDir string
	}{
		{
			name:     "no flags keeps zero-credential mode",
			stateDir: "",
		},
		{
			name:     "state-dir alone never implies state/blobs",
			stateDir: "/var/lib/sofa/worker",
		},
		{
			name:       "explicit blob dir",
			flags:      blobStoreFlags{BlobDir: "/tmp/sofa-blobs"},
			stateDir:   "/var/lib/sofa/worker",
			wantExpl:   true,
			wantDefDir: "/tmp/sofa-blobs",
		},
		{
			name:     "explicit s3 bucket",
			flags:    blobStoreFlags{S3Bucket: "sofa-artifacts"},
			wantExpl: true,
		},
		{
			name:     "blank values are not explicit",
			flags:    blobStoreFlags{BlobDir: "   ", S3Bucket: "  "},
			stateDir: "/var/lib/sofa/worker",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			explicit, defDir := resolveWorkerBlobFlags(tc.flags, tc.stateDir)
			assert.Equal(t, tc.wantExpl, explicit)
			assert.Equal(t, tc.wantDefDir, defDir)
		})
	}
}

func TestWorkerCommandStateDirOnlySkipsBlobStore(t *testing.T) {
	// No AWS_* variables are set: any S3 client construction would fail loudly, so a
	// Dapr connection error proves the worker never touched blob-store configuration.
	t.Setenv("AWS_ACCESS_KEY_ID", "")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "")
	t.Setenv("AWS_REGION", "")
	t.Setenv("AWS_ENDPOINT_URL", "")

	stateDir := filepath.Join(t.TempDir(), "state")
	port := closedLoopbackPort(t)

	cmd := NewCommand(Options{LookupEnv: func(key string) (string, bool) { return "", false }})
	out := &bytes.Buffer{}
	cmd.SetOut(out)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{
		"worker",
		"--state-dir", stateDir,
		"--dapr-grpc-port", port,
		"--listen", closedLoopbackAddr(t),
	})

	err := cmd.ExecuteContext(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Dapr", "worker must fail on the Dapr connection, not on blob configuration")
	assert.NotContains(t, err.Error(), "BlobStore")
	assert.NotContains(t, err.Error(), "blob-dir")
	assert.NotContains(t, err.Error(), "s3")

	assert.Contains(t, out.String(), "zero-credential mode")

	_, statErr := os.Stat(filepath.Join(stateDir, "blobs"))
	assert.ErrorIs(t, statErr, os.ErrNotExist, "--state-dir must not create <state-dir>/blobs")
}

func closedLoopbackPort(t *testing.T) string {
	t.Helper()
	addr := closedLoopbackAddr(t)
	_, port, err := net.SplitHostPort(addr)
	require.NoError(t, err)
	return port
}

func closedLoopbackAddr(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := listener.Addr().String()
	require.NoError(t, listener.Close())
	_, port, err := net.SplitHostPort(addr)
	require.NoError(t, err)
	_, err = strconv.Atoi(port)
	require.NoError(t, err)
	return addr
}

// workerDaprStub is a minimal dapr.proto.runtime.v1.Dapr server that acknowledges actor
// invocations with an empty response, which is enough for WorkerDaemon.Start's
// RegisterProcess call to succeed against a real blocking dapr/go-sdk dial.
type workerDaprStub struct {
	runtimepb.UnimplementedDaprServer
}

func (s *workerDaprStub) InvokeActor(context.Context, *runtimepb.InvokeActorRequest) (*runtimepb.InvokeActorResponse, error) {
	// The go-sdk actor stub JSON-unmarshals the response payload into its reply struct,
	// so an empty JSON object keeps RegisterProcess/Heartbeat successful.
	return &runtimepb.InvokeActorResponse{Data: []byte("{}")}, nil
}

func startWorkerDaprStub(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := grpc.NewServer()
	runtimepb.RegisterDaprServer(srv, &workerDaprStub{})
	go func() { _ = srv.Serve(listener) }()
	t.Cleanup(srv.Stop)
	_, port, err := net.SplitHostPort(listener.Addr().String())
	require.NoError(t, err)
	return port
}

type workerSyncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *workerSyncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *workerSyncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// snapshotWorkerDaprEnv records and clears the Dapr keys so each case starts from a known
// absent state, restoring the original process environment when the test ends.
func snapshotWorkerDaprEnv(t *testing.T, keys ...string) {
	t.Helper()
	type snapshot struct {
		value string
		ok    bool
	}
	prev := make(map[string]snapshot, len(keys))
	for _, key := range keys {
		value, ok := os.LookupEnv(key)
		prev[key] = snapshot{value: value, ok: ok}
		require.NoError(t, os.Unsetenv(key))
	}
	t.Cleanup(func() {
		for key, snap := range prev {
			if snap.ok {
				_ = os.Setenv(key, snap.value)
				continue
			}
			_ = os.Unsetenv(key)
		}
	})
}

func workerLookupEnv(env map[string]string) func(string) (string, bool) {
	return func(key string) (string, bool) {
		value, ok := env[key]
		return value, ok
	}
}

// awaitWorkerDaprEnv polls the process environment until both keys hold their expected
// values, failing fast if the worker exits first.
func awaitWorkerDaprEnv(t *testing.T, want map[string]string, errCh <-chan error, output fmt.Stringer) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		matched := true
		for key, value := range want {
			if os.Getenv(key) != value {
				matched = false
				break
			}
		}
		if matched && strings.Contains(output.String(), "listening") {
			return
		}
		select {
		case err := <-errCh:
			t.Fatalf("worker exited before exporting %v (err=%v): %s", want, err, output.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("worker did not export %v: %s", want, output.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestWorkerExportsResolvedDaprEnvWhileRunning(t *testing.T) {
	snapshotWorkerDaprEnv(t, "DAPR_GRPC_PORT", "DAPR_API_TOKEN")
	port := startWorkerDaprStub(t)
	listenAddr := closedLoopbackAddr(t)

	ctx, cancel := context.WithCancel(context.Background())
	out := &workerSyncBuffer{}
	errBuf := &workerSyncBuffer{}
	errCh := make(chan error, 1)
	go func() {
		cmd := NewCommand(Options{LookupEnv: workerLookupEnv(map[string]string{
			"DAPR_GRPC_PORT": port,
			"DAPR_API_TOKEN": "worker-lookup-token",
		})})
		cmd.SetOut(out)
		cmd.SetErr(errBuf)
		cmd.SetArgs([]string{"worker", "--listen", listenAddr})
		errCh <- cmd.ExecuteContext(ctx)
	}()
	defer cancel()

	// Both values come from Options.LookupEnv, which is not the process environment, so
	// seeing them here proves the worker exported the resolved values.
	awaitWorkerDaprEnv(t, map[string]string{
		"DAPR_GRPC_PORT": port,
		"DAPR_API_TOKEN": "worker-lookup-token",
	}, errCh, out)

	cancel()
	select {
	case err := <-errCh:
		require.NoError(t, err, errBuf.String())
	case <-time.After(20 * time.Second):
		t.Fatal("worker did not shut down after cancellation")
	}

	_, portOK := os.LookupEnv("DAPR_GRPC_PORT")
	assert.False(t, portOK, "originally absent DAPR_GRPC_PORT must be unset after shutdown")
	_, tokenOK := os.LookupEnv("DAPR_API_TOKEN")
	assert.False(t, tokenOK, "originally absent DAPR_API_TOKEN must be unset after shutdown")
}

func TestWorkerBlankTokenPreservesAmbientDaprEnv(t *testing.T) {
	snapshotWorkerDaprEnv(t, "DAPR_GRPC_PORT", "DAPR_API_TOKEN")
	require.NoError(t, os.Setenv("DAPR_API_TOKEN", "ambient-token"))
	t.Cleanup(func() { _ = os.Unsetenv("DAPR_API_TOKEN") })

	port := startWorkerDaprStub(t)
	listenAddr := closedLoopbackAddr(t)

	ctx, cancel := context.WithCancel(context.Background())
	out := &workerSyncBuffer{}
	errBuf := &workerSyncBuffer{}
	errCh := make(chan error, 1)
	go func() {
		cmd := NewCommand(Options{LookupEnv: workerLookupEnv(map[string]string{
			"DAPR_GRPC_PORT": port,
			"DAPR_API_TOKEN": "   ",
		})})
		cmd.SetOut(out)
		cmd.SetErr(errBuf)
		cmd.SetArgs([]string{"worker", "--listen", listenAddr})
		errCh <- cmd.ExecuteContext(ctx)
	}()
	defer cancel()

	awaitWorkerDaprEnv(t, map[string]string{
		"DAPR_GRPC_PORT": port,
		"DAPR_API_TOKEN": "ambient-token",
	}, errCh, out)

	cancel()
	select {
	case err := <-errCh:
		require.NoError(t, err, errBuf.String())
	case <-time.After(20 * time.Second):
		t.Fatal("worker did not shut down after cancellation")
	}

	assert.Equal(t, "ambient-token", os.Getenv("DAPR_API_TOKEN"))
	_, portOK := os.LookupEnv("DAPR_GRPC_PORT")
	assert.False(t, portOK, "originally absent DAPR_GRPC_PORT must be unset after shutdown")
}

func TestWorkerRestoresDaprEnvAfterConnectionError(t *testing.T) {
	snapshotWorkerDaprEnv(t, "DAPR_GRPC_PORT", "DAPR_API_TOKEN")

	cmd := NewCommand(Options{LookupEnv: workerLookupEnv(map[string]string{
		"DAPR_GRPC_PORT": closedLoopbackPort(t),
		"DAPR_API_TOKEN": "worker-error-token",
	})})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"worker", "--listen", closedLoopbackAddr(t)})

	err := cmd.ExecuteContext(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Dapr")

	_, portOK := os.LookupEnv("DAPR_GRPC_PORT")
	assert.False(t, portOK, "DAPR_GRPC_PORT must be restored even when the external dial fails")
	_, tokenOK := os.LookupEnv("DAPR_API_TOKEN")
	assert.False(t, tokenOK, "DAPR_API_TOKEN must be restored even when the external dial fails")
}

type cliFakeReader struct {
	numCPU   int
	hostname string
	totalMem uint64
	memErr   error
	cpuModel string
	lookPath map[string]bool
}

func (f *cliFakeReader) NumCPU() int { return f.numCPU }

func (f *cliFakeReader) Hostname() (string, error) { return f.hostname, nil }

func (f *cliFakeReader) VirtualMemory(context.Context) (uint64, error) {
	return f.totalMem, f.memErr
}

func (f *cliFakeReader) CPUModel(context.Context) (string, error) { return f.cpuModel, nil }

func (f *cliFakeReader) LookPath(file string) (string, bool) {
	if f.lookPath[file] {
		return "/usr/bin/" + file, true
	}
	return "", false
}

// recordingReader wraps a reader and counts every host read so a test can prove that a
// code path does (or does not) touch host hardware at all.
type recordingReader struct {
	inner *cliFakeReader
	mu    sync.Mutex
	calls int
}

func (r *recordingReader) note() {
	r.mu.Lock()
	r.calls++
	r.mu.Unlock()
}

func (r *recordingReader) Count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

func (r *recordingReader) NumCPU() int {
	r.note()
	return r.inner.NumCPU()
}

func (r *recordingReader) Hostname() (string, error) {
	r.note()
	return r.inner.Hostname()
}

func (r *recordingReader) VirtualMemory(ctx context.Context) (uint64, error) {
	r.note()
	return r.inner.VirtualMemory(ctx)
}

func (r *recordingReader) CPUModel(ctx context.Context) (string, error) {
	r.note()
	return r.inner.CPUModel(ctx)
}

func (r *recordingReader) LookPath(file string) (string, bool) {
	r.note()
	return r.inner.LookPath(file)
}

func runWorkerArgs(t *testing.T, args ...string) error {
	t.Helper()
	cmd := NewCommand(Options{LookupEnv: func(string) (string, bool) { return "", false }})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs(append([]string{"worker"}, args...))
	return cmd.ExecuteContext(context.Background())
}

func TestWorkerRejectsInvalidMetaFlag(t *testing.T) {
	t.Parallel()
	for _, arg := range []string{"--meta=bogus", "--meta==v", "--meta=bad key=v"} {
		arg := arg
		t.Run(arg, func(t *testing.T) {
			t.Parallel()
			err := runWorkerArgs(t, arg)
			require.Error(t, err)
			assert.Contains(t, strings.ToLower(err.Error()), "meta")
		})
	}
}

func TestWorkerRejectsInvalidReserveFlags(t *testing.T) {
	t.Parallel()
	for _, arg := range []string{"--memory-reserve=abc", "--memory-reserve=9999999t", "--cpu-reserve=-1"} {
		arg := arg
		t.Run(arg, func(t *testing.T) {
			t.Parallel()
			err := runWorkerArgs(t, arg)
			require.Error(t, err)
			assert.NotContains(t, strings.ToLower(err.Error()), "dapr")
		})
	}
}

func TestWorkerAcceptsCapacityAndMetaFlags(t *testing.T) {
	t.Parallel()
	const total = uint64(16 << 30)
	resolved, err := resolveHostCapacity(context.Background(), hostCapacityFlags{
		MemoryReserve: "0",
		CPUReserve:    "0",
		Meta:          []string{"pool=gpu-ci"},
		Reader: &cliFakeReader{
			numCPU:   8,
			hostname: "node-x",
			totalMem: total,
			cpuModel: "Fake CPU",
			lookPath: map[string]bool{"podman": true},
		},
	})
	require.NoError(t, err)
	assert.True(t, resolved.CapacityKnown)
	assert.Equal(t, uint64(total), resolved.Capacity.TotalMemoryBytes)
	assert.Equal(t, uint64(0), resolved.Capacity.ReserveMemoryBytes)
	assert.Equal(t, uint64(total), resolved.Capacity.AllocatableMemoryBytes)
	assert.Equal(t, int64(8000), resolved.Capacity.TotalMilliCPU)
	assert.Equal(t, "gpu-ci", resolved.Attributes["meta.pool"])
	assert.Equal(t, "podman", resolved.Attributes["runtime"])
}

var errDaemonCaptureStop = errors.New("daemon capture stop")

// captureDaemonOptions replaces daemon construction so startup wiring can be asserted
// without a live Dapr sidecar or worker runtime.
func captureDaemonOptions(t *testing.T) *daemon.Options {
	t.Helper()
	var captured daemon.Options
	original := workerDaemonNew
	workerDaemonNew = func(opts daemon.Options) (*daemon.WorkerDaemon, error) {
		captured = opts
		return nil, errDaemonCaptureStop
	}
	t.Cleanup(func() { workerDaemonNew = original })
	return &captured
}

func runCLIForTest(t *testing.T, opts Options, args ...string) (*bytes.Buffer, error) {
	t.Helper()
	var stderr bytes.Buffer
	cmd := NewCommand(opts)
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&stderr)
	cmd.SetArgs(args)
	return &stderr, cmd.ExecuteContext(context.Background())
}

func startWorkerLoopbackGRPC(t *testing.T) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := grpc.NewServer()
	go func() { _ = server.Serve(lis) }()
	t.Cleanup(server.Stop)
	_, port, err := net.SplitHostPort(lis.Addr().String())
	require.NoError(t, err)
	return port
}

func TestWorkerRegistrationCarriesCapacityAndLabels(t *testing.T) {
	port := startWorkerLoopbackGRPC(t)
	captured := captureDaemonOptions(t)
	reader := &cliFakeReader{
		numCPU:   16,
		hostname: "node-a",
		totalMem: 64 << 30,
		cpuModel: "Fake Xeon",
		lookPath: map[string]bool{"docker": true},
	}

	_, err := runCLIForTest(t, Options{
		LookupEnv:  func(string) (string, bool) { return "", false },
		HostReader: reader,
	},
		"worker",
		"--dapr-grpc-port", port,
		"--state-dir", t.TempDir(),
		"--memory-reserve", "2g",
		"--cpu-reserve", "0.5",
		"--meta", "pool=gpu-ci",
		"--meta", "rack=a1",
	)
	require.ErrorIs(t, err, errDaemonCaptureStop)

	assert.Equal(t, int64(16000), captured.TotalMilliCPU)
	assert.Equal(t, int64(15500), captured.AllocatableMilliCPU)
	assert.Equal(t, uint64(64<<30), captured.TotalMemoryBytes)
	assert.Equal(t, uint64(62<<30), captured.AllocatableMemoryBytes)
	assert.Equal(t, "gpu-ci", captured.Attributes["meta.pool"])
	assert.Equal(t, "a1", captured.Attributes["meta.rack"])
	assert.Equal(t, "node-a", captured.Attributes["hostname"])
	assert.Equal(t, "docker", captured.Attributes["runtime"])
}

func TestDevServerRegistrationCarriesCapacityAndLabels(t *testing.T) {
	captured := captureDaemonOptions(t)
	reader := &cliFakeReader{
		numCPU:   8,
		hostname: "dev-node",
		totalMem: 32 << 30,
		cpuModel: "Dev CPU",
	}

	_, err := runCLIForTest(t, Options{
		LookupEnv:  func(string) (string, bool) { return "", false },
		HostReader: reader,
	},
		"server", "--dev",
		"--listen", "127.0.0.1:0",
		"--internal-listen", "127.0.0.1:0",
		"--api-token", "test-token",
		"--state-dir", t.TempDir(),
		"--blob-dir", t.TempDir(),
		"--memory-reserve", "1g",
		"--cpu-reserve", "1",
		"--meta", "pool=gpu-ci",
	)
	require.ErrorIs(t, err, errDaemonCaptureStop)

	assert.Equal(t, int64(8000), captured.TotalMilliCPU)
	assert.Equal(t, int64(7000), captured.AllocatableMilliCPU)
	assert.Equal(t, uint64(32<<30), captured.TotalMemoryBytes)
	assert.Equal(t, uint64(31<<30), captured.AllocatableMemoryBytes)
	assert.Equal(t, "gpu-ci", captured.Attributes["meta.pool"])
	assert.Equal(t, "dev-node", captured.Attributes["hostname"])
}

func TestWorkerDegradesToAttributesWhenMemoryProbeFails(t *testing.T) {
	port := startWorkerLoopbackGRPC(t)
	captured := captureDaemonOptions(t)
	reader := &cliFakeReader{
		numCPU:   16,
		hostname: "degraded-node",
		memErr:   errors.New("virtual memory unavailable"),
		cpuModel: "Fake Xeon",
	}

	stderr, err := runCLIForTest(t, Options{
		LookupEnv:  func(string) (string, bool) { return "", false },
		HostReader: reader,
	},
		"worker",
		"--dapr-grpc-port", port,
		"--state-dir", t.TempDir(),
		"--cpu-reserve", "0.5",
		"--meta", "pool=gpu-ci",
	)
	require.ErrorIs(t, err, errDaemonCaptureStop)
	assert.Contains(t, stderr.String(), "warning")
	assert.Contains(t, stderr.String(), "virtual memory unavailable")

	// Degraded startup still registers every readable attribute, but no capacity.
	assert.Equal(t, "degraded-node", captured.Attributes["hostname"])
	assert.Equal(t, "gpu-ci", captured.Attributes["meta.pool"])
	assert.Equal(t, uint64(0), captured.TotalMemoryBytes)
	assert.Equal(t, uint64(0), captured.AllocatableMemoryBytes)
	assert.Equal(t, int64(0), captured.TotalMilliCPU)
	assert.Equal(t, int64(0), captured.AllocatableMilliCPU)
}

func TestDevServerDegradesToAttributesWhenMemoryProbeFails(t *testing.T) {
	captured := captureDaemonOptions(t)
	reader := &cliFakeReader{
		numCPU:   8,
		hostname: "dev-degraded",
		memErr:   errors.New("virtual memory unavailable"),
		cpuModel: "Dev CPU",
	}

	stderr, err := runCLIForTest(t, Options{
		LookupEnv:  func(string) (string, bool) { return "", false },
		HostReader: reader,
	},
		"server", "--dev",
		"--listen", "127.0.0.1:0",
		"--internal-listen", "127.0.0.1:0",
		"--api-token", "test-token",
		"--state-dir", t.TempDir(),
		"--blob-dir", t.TempDir(),
		"--meta", "pool=gpu-ci",
	)
	require.ErrorIs(t, err, errDaemonCaptureStop)
	assert.Contains(t, stderr.String(), "warning")
	assert.Contains(t, stderr.String(), "virtual memory unavailable")

	// Degraded dev-server startup still registers every readable attribute, no capacity.
	assert.Equal(t, "dev-degraded", captured.Attributes["hostname"])
	assert.Equal(t, "gpu-ci", captured.Attributes["meta.pool"])
	assert.NotEmpty(t, captured.Attributes["os"])
	assert.NotEmpty(t, captured.Attributes["arch"])
	assert.Equal(t, "Dev CPU", captured.Attributes["cpu.model"])
	_, hasMemoryTotal := captured.Attributes["memory.total"]
	assert.False(t, hasMemoryTotal, "memory.total must be omitted when the reader fails")
	assert.Equal(t, int64(0), captured.TotalMilliCPU)
	assert.Equal(t, int64(0), captured.AllocatableMilliCPU)
	assert.Equal(t, uint64(0), captured.TotalMemoryBytes)
	assert.Equal(t, uint64(0), captured.AllocatableMemoryBytes)
}

func TestWorkerRejectsInvalidFlagsBeforeDapr(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want string
	}{
		{name: "memory literal", args: []string{"--memory-reserve=abc"}, want: `invalid --memory-reserve "abc"`},
		{name: "memory overflow", args: []string{"--memory-reserve=9999999t"}, want: "--memory-reserve"},
		{name: "negative cpu", args: []string{"--cpu-reserve=-1"}, want: "--cpu-reserve"},
		{name: "meta without separator", args: []string{"--meta=bogus"}, want: "meta"},
		{name: "meta empty key", args: []string{"--meta==v"}, want: "meta"},
		{name: "meta space", args: []string{"--meta=bad key=v"}, want: "meta"},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			_, err := runCLIForTest(t, Options{
				LookupEnv:  func(string) (string, bool) { return "", false },
				HostReader: &cliFakeReader{numCPU: 4, totalMem: 8 << 30},
			}, append([]string{"worker"}, tc.args...)...)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
			assert.NotContains(t, strings.ToLower(err.Error()), "dapr")
		})
	}
}

func TestDevServerRejectsInvalidReserveFlags(t *testing.T) {
	_, err := runCLIForTest(t, Options{
		LookupEnv:  func(string) (string, bool) { return "", false },
		HostReader: &cliFakeReader{numCPU: 4, totalMem: 8 << 30},
	},
		"server", "--dev",
		"--listen", "127.0.0.1:0",
		"--internal-listen", "127.0.0.1:0",
		"--api-token", "test-token",
		"--state-dir", t.TempDir(),
		"--cpu-reserve", "-1",
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--cpu-reserve")
}

func TestControlPlaneServerIgnoresWorkerReserveFlags(t *testing.T) {
	notADir := filepath.Join(t.TempDir(), "state-file")
	require.NoError(t, os.WriteFile(notADir, []byte("x"), 0o600))

	reader := &recordingReader{inner: &cliFakeReader{numCPU: 4, totalMem: 8 << 30}}

	_, err := runCLIForTest(t, Options{
		LookupEnv:  func(string) (string, bool) { return "", false },
		HostReader: reader,
	},
		"server",
		"--listen", "127.0.0.1:0",
		"--internal-listen", "127.0.0.1:0",
		"--api-token", "test-token",
		"--state-dir", notADir,
		"--memory-reserve", "abc",
		"--cpu-reserve", "-1",
	)
	require.Error(t, err)
	// The control-plane-only server launches no worker, so worker knobs must not be
	// validated; startup fails later on the deliberately invalid state-dir.
	assert.Contains(t, err.Error(), "state-dir")
	assert.NotContains(t, err.Error(), "--cpu-reserve")
	assert.NotContains(t, err.Error(), "--memory-reserve")
	assert.NotContains(t, err.Error(), "sysinfo:")
	// A successful fake reader would satisfy every assertion above, so assert directly
	// that no host hardware was read at all.
	assert.Zero(t, reader.Count(), "control-plane-only server must never probe host hardware")
}

// TestDevServerDoesProbeHostHardware proves the recording reader used by the
// control-plane regression test is actually live, so a zero count means "not probed".
func TestDevServerDoesProbeHostHardware(t *testing.T) {
	captureDaemonOptions(t)
	reader := &recordingReader{inner: &cliFakeReader{
		numCPU:   8,
		hostname: "dev-node",
		totalMem: 32 << 30,
		cpuModel: "Dev CPU",
	}}

	_, err := runCLIForTest(t, Options{
		LookupEnv:  func(string) (string, bool) { return "", false },
		HostReader: reader,
	},
		"server", "--dev",
		"--listen", "127.0.0.1:0",
		"--internal-listen", "127.0.0.1:0",
		"--api-token", "test-token",
		"--state-dir", t.TempDir(),
		"--blob-dir", t.TempDir(),
	)
	require.ErrorIs(t, err, errDaemonCaptureStop)
	assert.NotZero(t, reader.Count(), "server --dev must probe the co-located worker's hardware")
}

func TestWorkerValidatesFlagsEvenWhenMemoryProbeFails(t *testing.T) {
	reader := &cliFakeReader{
		numCPU: 4,
		memErr: errors.New("virtual memory unavailable"),
	}
	cases := []struct {
		name string
		args []string
		want string
	}{
		{name: "invalid memory literal", args: []string{"--memory-reserve=abc"}, want: `invalid --memory-reserve "abc"`},
		{name: "negative cpu literal", args: []string{"--cpu-reserve=-1"}, want: "--cpu-reserve"},
		{name: "cpu reserve exhausts known total", args: []string{"--cpu-reserve=4"}, want: "cpu reserve"},
		{name: "invalid meta", args: []string{"--meta=bad key=v"}, want: "meta"},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			_, err := runCLIForTest(t, Options{
				LookupEnv:  func(string) (string, bool) { return "", false },
				HostReader: reader,
			}, append([]string{"worker"}, tc.args...)...)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}
