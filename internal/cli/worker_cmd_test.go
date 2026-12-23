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
	wontonsched "github.com/lonegunmanb/sofa/nib/sched"
	"github.com/lonegunmanb/sofa/nib/sysinfo"
	nibworker "github.com/lonegunmanb/sofa/nib/worker"
	"github.com/spf13/cobra"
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
	origDialTimeout := externalDaprDialTimeout
	externalDaprDialTimeout = 100 * time.Millisecond
	t.Cleanup(func() { externalDaprDialTimeout = origDialTimeout })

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
		"--disable-gpu",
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
		cmd.SetArgs([]string{"worker", "--disable-gpu", "--listen", listenAddr})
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
		cmd.SetArgs([]string{"worker", "--disable-gpu", "--listen", listenAddr})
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
	origDialTimeout := externalDaprDialTimeout
	externalDaprDialTimeout = 100 * time.Millisecond
	t.Cleanup(func() { externalDaprDialTimeout = origDialTimeout })

	snapshotWorkerDaprEnv(t, "DAPR_GRPC_PORT", "DAPR_API_TOKEN")

	cmd := NewCommand(Options{LookupEnv: workerLookupEnv(map[string]string{
		"DAPR_GRPC_PORT": closedLoopbackPort(t),
		"DAPR_API_TOKEN": "worker-error-token",
	})})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"worker", "--disable-gpu", "--listen", closedLoopbackAddr(t)})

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
		DisableGPU:    true,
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
func captureDaemonOptions(t *testing.T) *workerRuntimeOptions {
	t.Helper()
	var captured workerRuntimeOptions
	original := workerDaemonNew
	workerDaemonNew = func(opts workerRuntimeOptions) (*nibworker.TaskWorker, error) {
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
		"--disable-gpu",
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

func stubHostGPUProbe(t *testing.T, probe func(context.Context, sysinfo.GPUProbeOptions) ([]wontonsched.NodeDeviceGroup, error)) {
	t.Helper()
	original := hostGPUProbe
	hostGPUProbe = probe
	t.Cleanup(func() { hostGPUProbe = original })
}

func cliSampleDeviceGroups() []wontonsched.NodeDeviceGroup {
	return []wontonsched.NodeDeviceGroup{
		{
			Vendor:     "nvidia",
			Type:       "gpu",
			Model:      "NVIDIA GeForce RTX 4090",
			Attributes: map[string]string{"memory": "25757220864", "is_mig": "false"},
			Instances:  []wontonsched.DeviceInstance{{ID: "GPU-11111111", Healthy: true}},
		},
		{
			Vendor:     "nvidia",
			Type:       "gpu",
			Model:      "NVIDIA A100-SXM4-80GB",
			Attributes: map[string]string{"memory": "10737418240", "is_mig": "true"},
			Instances: []wontonsched.DeviceInstance{
				{ID: "MIG-aaaaaaaa", Healthy: true},
				{ID: "MIG-bbbbbbbb", Healthy: false, HealthDesc: "Unknown Error"},
			},
		},
	}
}

func TestWorkerAcceptsIgnoredGPUIDsFlag(t *testing.T) {
	port := startWorkerLoopbackGRPC(t)
	captured := captureDaemonOptions(t)
	var gotOpts sysinfo.GPUProbeOptions
	calls := 0
	stubHostGPUProbe(t, func(_ context.Context, opts sysinfo.GPUProbeOptions) ([]wontonsched.NodeDeviceGroup, error) {
		calls++
		gotOpts = opts
		return cliSampleDeviceGroups(), nil
	})

	_, err := runCLIForTest(t, Options{
		LookupEnv:  func(string) (string, bool) { return "", false },
		HostReader: &cliFakeReader{numCPU: 4, totalMem: 8 << 30},
	},
		"worker",
		"--dapr-grpc-port", port,
		"--state-dir", t.TempDir(),
		"--ignored-gpu-ids", "gpu-aaaa,GPU-BBBB",
		"--ignored-gpu-ids", "gpu-cccc",
	)
	require.ErrorIs(t, err, errDaemonCaptureStop)
	require.Equal(t, 1, calls, "the worker must probe GPUs exactly once at startup")
	assert.Equal(t, []string{"gpu-aaaa", "GPU-BBBB", "gpu-cccc"}, gotOpts.IgnoredGPUIDs)
	assert.False(t, gotOpts.AllowHostSandbox, "a worker without --allow-host-sandbox must not advertise the host capability")

	require.Len(t, captured.Devices, 2)
	assert.Equal(t, "nvidia", captured.Devices[0].Vendor)
	assert.Equal(t, "NVIDIA GeForce RTX 4090", captured.Devices[0].Model)
	assert.Equal(t, "25757220864", captured.Devices[0].Attributes["memory"])
	require.Len(t, captured.Devices[1].Instances, 2)
	assert.False(t, captured.Devices[1].Instances[1].Healthy)
	assert.Equal(t, "Unknown Error", captured.Devices[1].Instances[1].HealthDesc)

	// Capacity attributes stay intact next to the device list.
	assert.Equal(t, int64(4000), captured.TotalMilliCPU)
	assert.Equal(t, uint64(8<<30), captured.TotalMemoryBytes)
}

func TestWorkerDegradesWhenGPUProbeFails(t *testing.T) {
	port := startWorkerLoopbackGRPC(t)
	captured := captureDaemonOptions(t)
	stubHostGPUProbe(t, func(context.Context, sysinfo.GPUProbeOptions) ([]wontonsched.NodeDeviceGroup, error) {
		return []wontonsched.NodeDeviceGroup{
			{
				Vendor:     "nvidia",
				Type:       "gpu",
				Model:      "NVIDIA L4",
				Attributes: map[string]string{"memory": "25757220864", "is_mig": "false"},
				Instances:  []wontonsched.DeviceInstance{{ID: "GPU-99999999", Healthy: true}},
			},
		}, errors.New("nvidia-smi: unexpected MIG listing")
	})

	stderr, err := runCLIForTest(t, Options{
		LookupEnv:  func(string) (string, bool) { return "", false },
		HostReader: &cliFakeReader{numCPU: 8, totalMem: 16 << 30, hostname: "gpu-node"},
	},
		"worker",
		"--dapr-grpc-port", port,
		"--state-dir", t.TempDir(),
		"--meta", "pool=gpu-ci",
	)
	require.ErrorIs(t, err, errDaemonCaptureStop, "a GPU probe failure must never block startup")
	assert.Contains(t, stderr.String(), "warning")
	assert.Contains(t, stderr.String(), "unexpected MIG listing")

	// Partially parsed devices are still registered, capacity and labels survive.
	require.Len(t, captured.Devices, 1)
	assert.Equal(t, "NVIDIA L4", captured.Devices[0].Model)
	assert.Equal(t, int64(8000), captured.TotalMilliCPU)
	assert.Equal(t, uint64(16<<30), captured.TotalMemoryBytes)
	assert.Equal(t, "gpu-ci", captured.Attributes["meta.pool"])
	assert.Equal(t, "gpu-node", captured.Attributes["hostname"])
}

func TestWorkerSilentWhenNoGPUProbeError(t *testing.T) {
	port := startWorkerLoopbackGRPC(t)
	captured := captureDaemonOptions(t)
	stubHostGPUProbe(t, func(context.Context, sysinfo.GPUProbeOptions) ([]wontonsched.NodeDeviceGroup, error) {
		return nil, nil
	})

	stderr, err := runCLIForTest(t, Options{
		LookupEnv:  func(string) (string, bool) { return "", false },
		HostReader: &cliFakeReader{numCPU: 4, totalMem: 8 << 30},
	},
		"worker",
		"--dapr-grpc-port", port,
		"--state-dir", t.TempDir(),
	)
	require.ErrorIs(t, err, errDaemonCaptureStop)
	assert.NotContains(t, stderr.String(), "warning")
	assert.Empty(t, captured.Devices)
}

func TestServerDevRegistrationCarriesDeviceGroups(t *testing.T) {
	captured := captureDaemonOptions(t)
	var seen []sysinfo.GPUProbeOptions
	stubHostGPUProbe(t, func(_ context.Context, opts sysinfo.GPUProbeOptions) ([]wontonsched.NodeDeviceGroup, error) {
		seen = append(seen, opts)
		return cliSampleDeviceGroups(), nil
	})

	_, err := runCLIForTest(t, Options{
		LookupEnv:  func(string) (string, bool) { return "", false },
		HostReader: &cliFakeReader{numCPU: 8, totalMem: 32 << 30, hostname: "dev-node"},
	},
		"server", "--dev",
		"--listen", "127.0.0.1:0",
		"--internal-listen", "127.0.0.1:0",
		"--api-token", "test-token",
		"--state-dir", t.TempDir(),
		"--blob-dir", t.TempDir(),
		"--ignored-gpu-ids", "GPU-GPU-1,GPU-GPU-2",
		"--ignored-gpu-ids", "GPU-GPU-3",
	)
	require.ErrorIs(t, err, errDaemonCaptureStop)

	// The dev-server probe must receive the flattened mixed repeated/comma-separated list.
	require.Len(t, seen, 1, "server --dev must probe the host exactly once")
	assert.Equal(t, []string{"GPU-GPU-1", "GPU-GPU-2", "GPU-GPU-3"}, seen[0].IgnoredGPUIDs)
	assert.True(t, seen[0].AllowHostSandbox, "sofa server --dev forces the host-sandbox capability on unconditionally")
	assert.True(t, captured.AllowHostSandbox, "the co-located dev worker must allow host sandboxes exactly like before slice 061")

	require.Len(t, captured.Devices, 2)
	assert.Equal(t, "nvidia", captured.Devices[0].Vendor)
	assert.Equal(t, "NVIDIA GeForce RTX 4090", captured.Devices[0].Model)
	assert.Equal(t, "25757220864", captured.Devices[0].Attributes["memory"])
	assert.Equal(t, "false", captured.Devices[0].Attributes["is_mig"])
	assert.Equal(t, "true", captured.Devices[1].Attributes["is_mig"])
	require.Len(t, captured.Devices[1].Instances, 2)
	assert.Equal(t, "MIG-aaaaaaaa", captured.Devices[1].Instances[0].ID)
	assert.False(t, captured.Devices[1].Instances[1].Healthy)
}

// TestServerDevArmsDeviceHealthProbe covers the success-path wiring: a dev server that detects
// GPUs must hand the embedded daemon a periodic probe, otherwise health silently stops refreshing
// even though registration still carries the startup snapshot. Mutating the `DeviceProbe`
// forwarding in server_cmd.go must fail this test.
func TestServerDevArmsDeviceHealthProbe(t *testing.T) {
	captured := captureDaemonOptions(t)
	calls := 0
	stubHostGPUProbe(t, func(_ context.Context, _ sysinfo.GPUProbeOptions) ([]wontonsched.NodeDeviceGroup, error) {
		calls++
		devices := cliSampleDeviceGroups()
		if calls > 1 {
			devices[0].Instances[0].Healthy = false
			devices[0].Instances[0].HealthDesc = "Unknown Error"
		}
		return devices, nil
	})

	_, err := runCLIForTest(t, Options{
		LookupEnv:  func(string) (string, bool) { return "", false },
		HostReader: &cliFakeReader{numCPU: 8, totalMem: 32 << 30, hostname: "dev-node"},
	},
		"server", "--dev",
		"--listen", "127.0.0.1:0",
		"--internal-listen", "127.0.0.1:0",
		"--api-token", "test-token",
		"--state-dir", t.TempDir(),
		"--blob-dir", t.TempDir(),
	)
	require.ErrorIs(t, err, errDaemonCaptureStop)
	require.Equal(t, 1, calls, "server --dev must probe the host once at startup")
	require.NotEmpty(t, captured.Devices, "the armed probe must have inventory to refresh")

	require.NotNil(t, captured.DeviceProbe, "an enabled GPU on server --dev must arm the daemon health probe")
	// The CLI leaves the interval unset so the daemon applies DefaultDeviceHealthInterval.
	assert.Zero(t, captured.DeviceHealthInterval,
		"server --dev must not override the daemon's 30s default health interval")

	reprobed, probeErr := captured.DeviceProbe(context.Background())
	require.NoError(t, probeErr)
	assert.Equal(t, 2, calls, "the armed daemon probe must re-invoke the host GPU probe")
	require.Len(t, reprobed, len(cliSampleDeviceGroups()))
	assert.False(t, reprobed[0].Instances[0].Healthy, "the probe must return the refreshed health reading")
	assert.Equal(t, "Unknown Error", reprobed[0].Instances[0].HealthDesc)
}

func TestGPUFlagsRegisteredOnWorkerAndServer(t *testing.T) {
	t.Parallel()

	cmd := NewCommand(Options{LookupEnv: func(string) (string, bool) { return "", false }})
	find := func(name string) *cobra.Command {
		for _, sub := range cmd.Commands() {
			if sub.Name() == name {
				return sub
			}
		}
		return nil
	}

	for _, name := range []string{"worker", "server"} {
		sub := find(name)
		require.NotNil(t, sub, "command %q must exist", name)
		flag := sub.Flags().Lookup("ignored-gpu-ids")
		require.NotNil(t, flag, "command %q must expose --ignored-gpu-ids", name)
		assert.Equal(t, "stringSlice", flag.Value.Type(),
			"command %q --ignored-gpu-ids must accept comma-separated and repeatable values", name)
		assert.Equal(t, "[]", flag.DefValue, "command %q --ignored-gpu-ids defaults to no ignored IDs", name)
	}
}

// A wedged nvidia-smi must never block startup: the probe is bounded and degrades to a warning.
func TestWorkerDegradesWhenGPUProbeHangs(t *testing.T) {
	port := startWorkerLoopbackGRPC(t)
	captured := captureDaemonOptions(t)
	originalTimeout := gpuProbeTimeout
	gpuProbeTimeout = 100 * time.Millisecond
	t.Cleanup(func() { gpuProbeTimeout = originalTimeout })

	returned := make(chan struct{})
	stubHostGPUProbe(t, func(ctx context.Context, _ sysinfo.GPUProbeOptions) ([]wontonsched.NodeDeviceGroup, error) {
		defer close(returned)
		<-ctx.Done()
		return []wontonsched.NodeDeviceGroup{
			{
				Vendor:     "nvidia",
				Type:       "gpu",
				Model:      "NVIDIA L4",
				Attributes: map[string]string{"memory": "25757220864", "is_mig": "false"},
				Instances:  []wontonsched.DeviceInstance{{ID: "GPU-99999999", Healthy: true}},
			},
		}, ctx.Err()
	})

	stderr, err := runCLIForTest(t, Options{
		LookupEnv:  func(string) (string, bool) { return "", false },
		HostReader: &cliFakeReader{numCPU: 8, totalMem: 16 << 30},
	},
		"worker",
		"--dapr-grpc-port", port,
		"--state-dir", t.TempDir(),
	)
	require.ErrorIs(t, err, errDaemonCaptureStop, "a hung GPU probe must never block startup")
	select {
	case <-returned:
	default:
		t.Fatal("the GPU probe must be cancelled by the startup deadline")
	}
	assert.Contains(t, stderr.String(), "warning")
	assert.Contains(t, stderr.String(), "deadline exceeded")

	// The groups parsed before the deadline still reach the daemon.
	require.Len(t, captured.Devices, 1)
	assert.Equal(t, "NVIDIA L4", captured.Devices[0].Model)
	assert.Equal(t, int64(8000), captured.TotalMilliCPU, "capacity must survive a hung GPU probe")
}

// The same bound applies to the co-located dev worker.
func TestDevServerDegradesWhenGPUProbeHangs(t *testing.T) {
	captured := captureDaemonOptions(t)
	originalTimeout := gpuProbeTimeout
	gpuProbeTimeout = 100 * time.Millisecond
	t.Cleanup(func() { gpuProbeTimeout = originalTimeout })

	stubHostGPUProbe(t, func(ctx context.Context, _ sysinfo.GPUProbeOptions) ([]wontonsched.NodeDeviceGroup, error) {
		<-ctx.Done()
		return []wontonsched.NodeDeviceGroup{
			{
				Vendor:     "nvidia",
				Type:       "gpu",
				Model:      "NVIDIA L4",
				Attributes: map[string]string{"memory": "25757220864", "is_mig": "false"},
				Instances:  []wontonsched.DeviceInstance{{ID: "GPU-99999999", Healthy: true}},
			},
		}, ctx.Err()
	})

	stderr, err := runCLIForTest(t, Options{
		LookupEnv:  func(string) (string, bool) { return "", false },
		HostReader: &cliFakeReader{numCPU: 8, totalMem: 32 << 30},
	},
		"server", "--dev",
		"--listen", "127.0.0.1:0",
		"--internal-listen", "127.0.0.1:0",
		"--api-token", "test-token",
		"--state-dir", t.TempDir(),
		"--blob-dir", t.TempDir(),
	)
	require.ErrorIs(t, err, errDaemonCaptureStop)
	assert.Contains(t, stderr.String(), "warning")
	assert.Contains(t, stderr.String(), "deadline exceeded")
	require.Len(t, captured.Devices, 1)
	assert.Equal(t, "NVIDIA L4", captured.Devices[0].Model)
}

// A concurrently failing memory probe and GPU probe must both surface as warnings, and the
// partially parsed devices must still reach the daemon.
func TestWorkerDegradesWhenGPUAndMemoryProbesBothFail(t *testing.T) {
	port := startWorkerLoopbackGRPC(t)
	captured := captureDaemonOptions(t)
	stubHostGPUProbe(t, func(context.Context, sysinfo.GPUProbeOptions) ([]wontonsched.NodeDeviceGroup, error) {
		return []wontonsched.NodeDeviceGroup{
			{
				Vendor:     "nvidia",
				Type:       "gpu",
				Model:      "NVIDIA L4",
				Attributes: map[string]string{"memory": "25757220864", "is_mig": "false"},
				Instances:  []wontonsched.DeviceInstance{{ID: "GPU-99999999", Healthy: true}},
			},
		}, errors.New("nvidia-smi: device query failed")
	})

	stderr, err := runCLIForTest(t, Options{
		LookupEnv: func(string) (string, bool) { return "", false },
		HostReader: &cliFakeReader{
			numCPU:   8,
			cpuModel: "AMD EPYC 7B13",
			memErr:   errors.New("virtual memory unavailable"),
		},
	},
		"worker",
		"--dapr-grpc-port", port,
		"--state-dir", t.TempDir(),
		"--meta", "pool=gpu-ci",
	)
	require.ErrorIs(t, err, errDaemonCaptureStop, "concurrent probe failures must never block startup")

	// Neither warning may overwrite the other.
	assert.Contains(t, stderr.String(), "warning")
	assert.Contains(t, stderr.String(), "nvidia-smi: device query failed")
	assert.Contains(t, stderr.String(), "virtual memory unavailable")

	// Memory is unknown, so capacity stays unset, but identity attributes and the partially
	// parsed devices still register.
	assert.Zero(t, captured.TotalMilliCPU)
	assert.Zero(t, captured.TotalMemoryBytes)
	assert.Equal(t, "AMD EPYC 7B13", captured.Attributes["cpu.model"])
	assert.Equal(t, "8", captured.Attributes["cpu.cores"])
	assert.Equal(t, "gpu-ci", captured.Attributes["meta.pool"])
	require.Len(t, captured.Devices, 1)
	assert.Equal(t, "NVIDIA L4", captured.Devices[0].Model)
	assert.Equal(t, "25757220864", captured.Devices[0].Attributes["memory"])
}

// A control-plane-only server launches no co-located worker, so it must never probe GPUs.
func TestServerWithoutDevNeverProbesGPUs(t *testing.T) {
	probes := 0
	stubHostGPUProbe(t, func(context.Context, sysinfo.GPUProbeOptions) ([]wontonsched.NodeDeviceGroup, error) {
		probes++
		return cliSampleDeviceGroups(), nil
	})

	// An unparsable sidecar address fails after the dev branch, so reaching it proves the
	// non-dev path never probed hardware on the way.
	_, err := runCLIForTest(t, Options{
		LookupEnv:  func(string) (string, bool) { return "", false },
		HostReader: &cliFakeReader{numCPU: 8, totalMem: 32 << 30},
	},
		"server",
		"--listen", "127.0.0.1:0",
		"--api-token", "test-token",
		"--dapr-grpc-port", "not-a-port",
		"--state-dir", t.TempDir(),
		"--blob-dir", t.TempDir(),
		"--ignored-gpu-ids", "GPU-GPU-1",
	)
	require.Error(t, err)
	assert.Equal(t, 0, probes, "a non-dev server must never probe the host GPU")
}

func stubHostCDISearchDirs(t *testing.T, dirs []string) {
	t.Helper()
	original := hostCDISearchDirs
	hostCDISearchDirs = dirs
	t.Cleanup(func() { hostCDISearchDirs = original })
}

func TestDisableGPUFlagRegisteredOnWorkerAndServer(t *testing.T) {
	root := NewCommand(Options{LookupEnv: func(string) (string, bool) { return "", false }})
	for _, path := range [][]string{{"worker"}, {"server"}} {
		cmd, _, err := root.Find(path)
		require.NoError(t, err)
		flag := cmd.Flags().Lookup("disable-gpu")
		require.NotNil(t, flag, "%v must register --disable-gpu", path)
		assert.Equal(t, "bool", flag.Value.Type())
		assert.Equal(t, "false", flag.DefValue)
		assert.Contains(t, flag.Usage, "CDI")
	}
}

func TestWorkerDisableGPUSkipsProbeAndCDI(t *testing.T) {
	port := startWorkerLoopbackGRPC(t)
	captured := captureDaemonOptions(t)
	calls := 0
	stubHostGPUProbe(t, func(context.Context, sysinfo.GPUProbeOptions) ([]wontonsched.NodeDeviceGroup, error) {
		calls++
		return cliSampleDeviceGroups(), nil
	})
	stubHostCDISearchDirs(t, []string{filepath.Join(t.TempDir(), "missing")})

	stderr, err := runCLIForTest(t, Options{
		LookupEnv: func(string) (string, bool) { return "", false },
		HostReader: &cliFakeReader{
			numCPU:   4,
			totalMem: 8 << 30,
			lookPath: map[string]bool{"podman": true},
		},
	},
		"worker",
		"--dapr-grpc-port", port,
		"--state-dir", t.TempDir(),
		"--disable-gpu",
	)
	require.ErrorIs(t, err, errDaemonCaptureStop)
	assert.Zero(t, calls, "--disable-gpu must skip the GPU probe entirely")
	assert.Empty(t, captured.Devices)
	assert.Nil(t, captured.DeviceProbe, "--disable-gpu must not schedule the 30s GPU re-probe")
	assert.NotContains(t, stderr.String(), "nvidia-ctk")
}

func TestWorkerFailsWhenNVIDIACDIUnavailable(t *testing.T) {
	port := startWorkerLoopbackGRPC(t)
	stubHostGPUProbe(t, func(context.Context, sysinfo.GPUProbeOptions) ([]wontonsched.NodeDeviceGroup, error) {
		return cliSampleDeviceGroups(), nil
	})
	stubHostCDISearchDirs(t, []string{filepath.Join(t.TempDir(), "missing")})

	_, err := runCLIForTest(t, Options{
		LookupEnv: func(string) (string, bool) { return "", false },
		HostReader: &cliFakeReader{
			numCPU:   8,
			totalMem: 16 << 30,
			lookPath: map[string]bool{"podman": true},
		},
	},
		"worker",
		"--dapr-grpc-port", port,
		"--state-dir", t.TempDir(),
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `container CDI specification for "nvidia.com/gpu" was not found in /etc/cdi or /var/run/cdi`)
	assert.Contains(t, err.Error(), `sudo nvidia-ctk cdi generate --output=/etc/cdi/nvidia.yaml`)
	assert.Contains(t, err.Error(), `pass --disable-gpu to start as a CPU-only worker`)
}

func TestWorkerSkipsCDIWithoutContainerRuntime(t *testing.T) {
	port := startWorkerLoopbackGRPC(t)
	captured := captureDaemonOptions(t)
	stubHostGPUProbe(t, func(context.Context, sysinfo.GPUProbeOptions) ([]wontonsched.NodeDeviceGroup, error) {
		return cliSampleDeviceGroups(), nil
	})
	stubHostCDISearchDirs(t, []string{filepath.Join(t.TempDir(), "missing")})

	_, err := runCLIForTest(t, Options{
		LookupEnv:  func(string) (string, bool) { return "", false },
		HostReader: &cliFakeReader{numCPU: 8, totalMem: 16 << 30},
	},
		"worker",
		"--dapr-grpc-port", port,
		"--state-dir", t.TempDir(),
	)
	require.ErrorIs(t, err, errDaemonCaptureStop, "a pure host-mode node has no CDI requirement")

	require.Len(t, captured.Devices, 2)
	require.NotNil(t, captured.DeviceProbe, "an enabled GPU schedules the 30s health re-probe")
}

func TestWorkerValidatesCDIWhenSpecPresent(t *testing.T) {
	port := startWorkerLoopbackGRPC(t)
	captured := captureDaemonOptions(t)
	stubHostGPUProbe(t, func(context.Context, sysinfo.GPUProbeOptions) ([]wontonsched.NodeDeviceGroup, error) {
		return cliSampleDeviceGroups(), nil
	})
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "nvidia.yaml"),
		[]byte("cdiVersion: 0.5.0\nkind: nvidia.com/gpu\ndevices:\n  - name: \"0\"\n"), 0o644))
	stubHostCDISearchDirs(t, []string{dir})

	stderr, err := runCLIForTest(t, Options{
		LookupEnv: func(string) (string, bool) { return "", false },
		HostReader: &cliFakeReader{
			numCPU:   8,
			totalMem: 16 << 30,
			lookPath: map[string]bool{"podman": true},
		},
	},
		"worker",
		"--dapr-grpc-port", port,
		"--state-dir", t.TempDir(),
	)
	require.ErrorIs(t, err, errDaemonCaptureStop)
	assert.NotContains(t, stderr.String(), "warning")
	require.Len(t, captured.Devices, 2)
}

func TestServerDevDegradesToCPUOnlyWhenCDIUnavailable(t *testing.T) {
	captured := captureDaemonOptions(t)
	stubHostGPUProbe(t, func(context.Context, sysinfo.GPUProbeOptions) ([]wontonsched.NodeDeviceGroup, error) {
		return cliSampleDeviceGroups(), nil
	})
	stubHostCDISearchDirs(t, []string{filepath.Join(t.TempDir(), "missing")})

	stderr, err := runCLIForTest(t, Options{
		LookupEnv: func(string) (string, bool) { return "", false },
		HostReader: &cliFakeReader{
			numCPU:   8,
			totalMem: 32 << 30,
			lookPath: map[string]bool{"podman": true},
		},
	},
		"server", "--dev",
		"--listen", "127.0.0.1:0",
		"--internal-listen", "127.0.0.1:0",
		"--api-token", "test-token",
		"--state-dir", t.TempDir(),
		"--blob-dir", t.TempDir(),
	)
	require.ErrorIs(t, err, errDaemonCaptureStop, "sofa server --dev must degrade instead of refusing to start")
	assert.Contains(t, stderr.String(), "warning")
	assert.Contains(t, stderr.String(), "nvidia-ctk")
	assert.Contains(t, stderr.String(), "--disable-gpu")
	assert.Empty(t, captured.Devices, "the degraded dev worker must register as CPU-only")
	assert.Nil(t, captured.DeviceProbe, "a degraded CPU-only dev worker schedules no GPU re-probe")
}

// TestServerDevDisableGPUCutsProbeAndReProbe exercises the flag behaviourally on the dev server:
// the embedded worker must never probe the GPU, never run the CDI check and never arm the 30s
// health re-probe. A registration-only assertion would pass even if the flag were dropped.
func TestServerDevDisableGPUCutsProbeAndReProbe(t *testing.T) {
	captured := captureDaemonOptions(t)
	calls := 0
	stubHostGPUProbe(t, func(context.Context, sysinfo.GPUProbeOptions) ([]wontonsched.NodeDeviceGroup, error) {
		calls++
		return cliSampleDeviceGroups(), nil
	})
	// A missing CDI dir would degrade with a warning if validation ran at all.
	stubHostCDISearchDirs(t, []string{filepath.Join(t.TempDir(), "missing")})

	stderr, err := runCLIForTest(t, Options{
		LookupEnv: func(string) (string, bool) { return "", false },
		HostReader: &cliFakeReader{
			numCPU:   8,
			totalMem: 32 << 30,
			lookPath: map[string]bool{"podman": true},
		},
	},
		"server", "--dev",
		"--disable-gpu",
		"--listen", "127.0.0.1:0",
		"--internal-listen", "127.0.0.1:0",
		"--api-token", "test-token",
		"--state-dir", t.TempDir(),
		"--blob-dir", t.TempDir(),
	)
	require.ErrorIs(t, err, errDaemonCaptureStop, "sofa server --dev --disable-gpu must start as a CPU-only stack")
	assert.Zero(t, calls, "--disable-gpu must skip the GPU probe entirely")
	assert.Empty(t, captured.Devices, "the embedded dev worker must register no GPU devices")
	assert.Nil(t, captured.DeviceProbe, "a CPU-only dev worker must not schedule the 30s GPU re-probe")
	assert.NotContains(t, stderr.String(), "nvidia-ctk", "no CDI validation may run when GPUs are disabled")
	assert.NotContains(t, stderr.String(), "warning", "a disabled GPU is not a degradation and must not warn")
}

// Slice 061: `sofa worker --allow-host-sandbox` must both advertise the `host` runtime in the
// registered attributes and reach the daemon so the execution gates open.
func TestWorkerAllowHostSandboxFlagWiresDaemonAndCapability(t *testing.T) {
	port := startWorkerLoopbackGRPC(t)
	captured := captureDaemonOptions(t)
	var gotOpts sysinfo.GPUProbeOptions
	stubHostGPUProbe(t, func(_ context.Context, opts sysinfo.GPUProbeOptions) ([]wontonsched.NodeDeviceGroup, error) {
		gotOpts = opts
		return nil, nil
	})

	_, err := runCLIForTest(t, Options{
		LookupEnv:  func(string) (string, bool) { return "", false },
		HostReader: &cliFakeReader{numCPU: 4, totalMem: 8 << 30, lookPath: map[string]bool{"podman": true}},
	},
		"worker",
		"--dapr-grpc-port", port,
		"--state-dir", t.TempDir(),
		"--allow-host-sandbox",
	)
	require.ErrorIs(t, err, errDaemonCaptureStop)

	assert.True(t, captured.AllowHostSandbox, "the flag must reach workerRuntimeOptions so every host gate opens")
	assert.True(t, gotOpts.AllowHostSandbox, "the flag must reach the host probe options")
	assert.Contains(t, runtimeSet(captured.Attributes["runtime"]), "host",
		"a host-capable worker must advertise the host runtime capability, got %q", captured.Attributes["runtime"])
}

// Slice 061: without the flag a worker must stay container-only (fail closed) and never
// advertise the host capability.
func TestWorkerDefaultDoesNotAllowHostSandbox(t *testing.T) {
	port := startWorkerLoopbackGRPC(t)
	captured := captureDaemonOptions(t)
	var gotOpts sysinfo.GPUProbeOptions
	stubHostGPUProbe(t, func(_ context.Context, opts sysinfo.GPUProbeOptions) ([]wontonsched.NodeDeviceGroup, error) {
		gotOpts = opts
		return nil, nil
	})

	_, err := runCLIForTest(t, Options{
		LookupEnv:  func(string) (string, bool) { return "", false },
		HostReader: &cliFakeReader{numCPU: 4, totalMem: 8 << 30, lookPath: map[string]bool{"podman": true}},
	},
		"worker",
		"--dapr-grpc-port", port,
		"--state-dir", t.TempDir(),
	)
	require.ErrorIs(t, err, errDaemonCaptureStop)

	assert.False(t, captured.AllowHostSandbox)
	assert.False(t, gotOpts.AllowHostSandbox)
	assert.NotContains(t, runtimeSet(captured.Attributes["runtime"]), "host",
		"a default worker must not advertise the host capability, got %q", captured.Attributes["runtime"])
}

// runtimeSet splits the comma-joined `runtime` attribute into a lookup set.
func runtimeSet(value string) map[string]bool {
	out := make(map[string]bool)
	for _, part := range strings.Split(value, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out[trimmed] = true
		}
	}
	return out
}

func TestWorkerHelpExposesAllowHostSandboxFlag(t *testing.T) {
	t.Parallel()

	cmd := NewCommand(Options{
		WorkingDir: t.TempDir(),
		LookupEnv:  func(string) (string, bool) { return "", false },
	})
	workerCmd, _, err := cmd.Find([]string{"worker"})
	require.NoError(t, err)
	require.NotNil(t, workerCmd.Flags().Lookup("allow-host-sandbox"), "sofa worker must expose --allow-host-sandbox")
	assert.Equal(t, "false", workerCmd.Flags().Lookup("allow-host-sandbox").DefValue)
}

func TestResolveWorkerAdvertiseIP(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		flag    string
		env     map[string]string
		want    string
		wantErr string
	}{
		{name: "flag wins over env", flag: "10.0.0.2", env: map[string]string{EnvWorkerAdvertiseIP: "10.0.0.3"}, want: "10.0.0.2"},
		{name: "env only", env: map[string]string{EnvWorkerAdvertiseIP: "10.0.0.3"}, want: "10.0.0.3"},
		{name: "both empty", want: ""},
		{name: "blank flag falls back to env", flag: "   ", env: map[string]string{EnvWorkerAdvertiseIP: "10.0.0.3"}, want: "10.0.0.3"},
		{name: "whitespace is trimmed", flag: "  10.0.0.9  ", want: "10.0.0.9"},
		{name: "ipv6 canonicalised", flag: "::ffff:10.0.0.7", want: "10.0.0.7"},
		{name: "invalid flag", flag: "not-an-ip", wantErr: "--advertise-ip"},
		{name: "invalid env", env: map[string]string{EnvWorkerAdvertiseIP: "not-an-ip"}, wantErr: EnvWorkerAdvertiseIP},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			lookup := func(key string) (string, bool) {
				value, ok := tc.env[key]
				return value, ok
			}
			got, err := ResolveWorkerAdvertiseIP(tc.flag, lookup)
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				assert.Empty(t, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}

	t.Run("nil lookup is safe", func(t *testing.T) {
		t.Parallel()
		got, err := ResolveWorkerAdvertiseIP("", nil)
		require.NoError(t, err)
		assert.Empty(t, got)

		got, err = ResolveWorkerAdvertiseIP("10.0.0.5", nil)
		require.NoError(t, err)
		assert.Equal(t, "10.0.0.5", got)
	})
}

func runCLIExitCodeForTest(t *testing.T, opts Options, args ...string) (int, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), args, nil, &stdout, &stderr, opts)
	return code, stderr.String()
}

func TestWorkerRejectsInvalidAdvertiseIP(t *testing.T) {
	code, stderr := runCLIExitCodeForTest(t, Options{
		LookupEnv: func(string) (string, bool) { return "", false },
	}, "worker", "--advertise-ip=not-an-ip")

	assert.Equal(t, ExitUsage, code)
	assert.Contains(t, stderr, "advertise-ip")
	// The invalid value must fail before any Dapr / connection work is attempted.
	assert.NotContains(t, strings.ToLower(stderr), "dapr")
	assert.NotContains(t, stderr, "connect")
}

func TestWorkerRejectsInvalidAdvertiseIPEnv(t *testing.T) {
	code, stderr := runCLIExitCodeForTest(t, Options{
		LookupEnv: func(key string) (string, bool) {
			if key == EnvWorkerAdvertiseIP {
				return "not-an-ip", true
			}
			return "", false
		},
	}, "worker")

	assert.Equal(t, ExitUsage, code)
	assert.Contains(t, stderr, EnvWorkerAdvertiseIP)
	assert.NotContains(t, strings.ToLower(stderr), "dapr")
}

func TestWorkerAdvertiseIPFeedsRegistration(t *testing.T) {
	port := startWorkerLoopbackGRPC(t)
	captured := captureDaemonOptions(t)
	reader := &cliFakeReader{
		numCPU:   8,
		hostname: "ip-node",
		totalMem: 16 << 30,
		cpuModel: "Fake CPU",
	}

	_, err := runCLIForTest(t, Options{
		LookupEnv:  func(string) (string, bool) { return "", false },
		HostReader: reader,
	},
		"worker",
		"--disable-gpu",
		"--dapr-grpc-port", port,
		"--state-dir", t.TempDir(),
		"--advertise-ip", "10.20.30.40",
	)
	require.ErrorIs(t, err, errDaemonCaptureStop)
	assert.Equal(t, "10.20.30.40", captured.Attributes["ip"])
}

func TestWorkerAdvertiseIPEnvFeedsRegistration(t *testing.T) {
	port := startWorkerLoopbackGRPC(t)
	captured := captureDaemonOptions(t)
	reader := &cliFakeReader{
		numCPU:   8,
		hostname: "ip-node",
		totalMem: 16 << 30,
		cpuModel: "Fake CPU",
	}

	_, err := runCLIForTest(t, Options{
		LookupEnv: func(key string) (string, bool) {
			if key == EnvWorkerAdvertiseIP {
				return "10.20.30.41", true
			}
			return "", false
		},
		HostReader: reader,
	},
		"worker",
		"--disable-gpu",
		"--dapr-grpc-port", port,
		"--state-dir", t.TempDir(),
	)
	require.ErrorIs(t, err, errDaemonCaptureStop)
	assert.Equal(t, "10.20.30.41", captured.Attributes["ip"])
}

func TestDevServerAdvertiseIPFeedsRegistration(t *testing.T) {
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
		"--advertise-ip", "10.20.30.42",
	)
	require.ErrorIs(t, err, errDaemonCaptureStop)
	assert.Equal(t, "10.20.30.42", captured.Attributes["ip"])
}

func TestDevServerRejectsInvalidAdvertiseIP(t *testing.T) {
	// An invalid advertised IP must be the first usage error, even when another
	// startup validation (here the non-loopback internal Dapr listener) would also fail.
	code, stderr := runCLIExitCodeForTest(t, Options{
		LookupEnv: func(string) (string, bool) { return "", false },
	}, "server", "--dev",
		"--internal-listen", "0.0.0.0:50051",
		"--advertise-ip=not-an-ip",
	)

	assert.Equal(t, ExitUsage, code)
	assert.Contains(t, stderr, "advertise-ip")
	assert.NotContains(t, stderr, "internal dapr callback")
	assert.NotContains(t, strings.ToLower(stderr), "dapr")
}

func TestDevServerRejectsInvalidAdvertiseIPEnv(t *testing.T) {
	code, stderr := runCLIExitCodeForTest(t, Options{
		LookupEnv: func(key string) (string, bool) {
			if key == EnvWorkerAdvertiseIP {
				return "not-an-ip", true
			}
			return "", false
		},
	}, "server", "--dev",
		"--internal-listen", "0.0.0.0:50051",
	)

	assert.Equal(t, ExitUsage, code)
	assert.Contains(t, stderr, EnvWorkerAdvertiseIP)
	assert.NotContains(t, stderr, "internal dapr callback")
}

func TestDevServerAdvertiseIPEnvFeedsRegistration(t *testing.T) {
	captured := captureDaemonOptions(t)

	_, err := runCLIForTest(t, Options{
		LookupEnv: func(key string) (string, bool) {
			if key == EnvWorkerAdvertiseIP {
				return "10.20.30.43", true
			}
			return "", false
		},
		HostReader: &cliFakeReader{numCPU: 8, hostname: "dev-node", totalMem: 32 << 30, cpuModel: "Dev CPU"},
	},
		"server", "--dev",
		"--listen", "127.0.0.1:0",
		"--internal-listen", "127.0.0.1:0",
		"--api-token", "test-token",
		"--state-dir", t.TempDir(),
		"--blob-dir", t.TempDir(),
	)
	require.ErrorIs(t, err, errDaemonCaptureStop)
	assert.Equal(t, "10.20.30.43", captured.Attributes["ip"])
}

func TestControlPlaneServerIgnoresInvalidAdvertiseIP(t *testing.T) {
	notADir := filepath.Join(t.TempDir(), "state-file")
	require.NoError(t, os.WriteFile(notADir, []byte("x"), 0o600))

	_, err := runCLIForTest(t, Options{
		LookupEnv: func(key string) (string, bool) {
			if key == EnvWorkerAdvertiseIP {
				return "not-an-ip", true
			}
			return "", false
		},
		HostReader: &cliFakeReader{numCPU: 4, totalMem: 8 << 30},
	},
		"server",
		"--listen", "127.0.0.1:0",
		"--internal-listen", "127.0.0.1:0",
		"--api-token", "test-token",
		"--state-dir", notADir,
		"--advertise-ip", "not-an-ip",
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "state-dir")
	assert.NotContains(t, err.Error(), "advertise-ip")
	assert.NotContains(t, err.Error(), EnvWorkerAdvertiseIP)
}

func TestWorkerAdvertiseIPFlagRegistered(t *testing.T) {
	cmd := newWorkerCommand(Options{})
	flag := cmd.Flags().Lookup("advertise-ip")
	require.NotNil(t, flag, "worker must register --advertise-ip")
	assert.Contains(t, flag.Usage, "SOFA_WORKER_ADVERTISE_IP")
}

func TestResolveWorkerNestedVirt(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		flag    string
		env     map[string]string
		want    sysinfo.NestedVirtMode
		wantErr string
	}{
		{name: "flag true", flag: "true", want: sysinfo.NestedVirtTrue},
		{name: "flag wins over env", flag: "true", env: map[string]string{EnvWorkerNestedVirt: "false"}, want: sysinfo.NestedVirtTrue},
		{name: "env false", env: map[string]string{EnvWorkerNestedVirt: "false"}, want: sysinfo.NestedVirtFalse},
		{name: "env auto uppercase", env: map[string]string{EnvWorkerNestedVirt: "AUTO"}, want: sysinfo.NestedVirtAuto},
		{name: "both empty", want: sysinfo.NestedVirtAuto},
		{name: "blank flag falls back to env", flag: "   ", env: map[string]string{EnvWorkerNestedVirt: "false"}, want: sysinfo.NestedVirtFalse},
		{name: "invalid flag", flag: "invalid", wantErr: "--nested-virt"},
		{name: "invalid env", env: map[string]string{EnvWorkerNestedVirt: "bogus"}, wantErr: EnvWorkerNestedVirt},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			lookup := func(key string) (string, bool) {
				value, ok := tc.env[key]
				return value, ok
			}
			got, err := ResolveWorkerNestedVirt(tc.flag, lookup)
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				assert.Empty(t, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}

	t.Run("nil lookup is safe", func(t *testing.T) {
		t.Parallel()
		got, err := ResolveWorkerNestedVirt("", nil)
		require.NoError(t, err)
		assert.Equal(t, sysinfo.NestedVirtAuto, got)

		got, err = ResolveWorkerNestedVirt("false", nil)
		require.NoError(t, err)
		assert.Equal(t, sysinfo.NestedVirtFalse, got)
	})
}

func TestWorkerRejectsInvalidNestedVirt(t *testing.T) {
	code, stderr := runCLIExitCodeForTest(t, Options{
		LookupEnv: func(string) (string, bool) { return "", false },
	}, "worker", "--nested-virt=invalid")

	assert.Equal(t, ExitUsage, code)
	assert.Contains(t, stderr, "nested-virt")
	// The invalid value must fail before any Dapr / connection work is attempted.
	assert.NotContains(t, strings.ToLower(stderr), "dapr")
	assert.NotContains(t, stderr, "connect")
}

func TestWorkerRejectsInvalidNestedVirtEnv(t *testing.T) {
	code, stderr := runCLIExitCodeForTest(t, Options{
		LookupEnv: func(key string) (string, bool) {
			if key == EnvWorkerNestedVirt {
				return "yes", true
			}
			return "", false
		},
	}, "worker")

	assert.Equal(t, ExitUsage, code)
	assert.Contains(t, stderr, EnvWorkerNestedVirt)
	assert.NotContains(t, strings.ToLower(stderr), "dapr")
}

func TestWorkerNestedVirtFeedsRegistration(t *testing.T) {
	port := startWorkerLoopbackGRPC(t)
	captured := captureDaemonOptions(t)
	reader := &cliFakeReader{
		numCPU:   8,
		hostname: "nv-node",
		totalMem: 16 << 30,
		cpuModel: "Fake CPU",
	}

	_, err := runCLIForTest(t, Options{
		LookupEnv:  func(string) (string, bool) { return "", false },
		HostReader: reader,
	},
		"worker",
		"--disable-gpu",
		"--dapr-grpc-port", port,
		"--state-dir", t.TempDir(),
		"--nested-virt", "true",
	)
	require.ErrorIs(t, err, errDaemonCaptureStop)
	assert.Equal(t, "true", captured.Attributes["cpu.nested_virt"])
}

func TestWorkerNestedVirtEnvFeedsRegistration(t *testing.T) {
	port := startWorkerLoopbackGRPC(t)
	captured := captureDaemonOptions(t)
	reader := &cliFakeReader{
		numCPU:   8,
		hostname: "nv-node",
		totalMem: 16 << 30,
		cpuModel: "Fake CPU",
	}

	_, err := runCLIForTest(t, Options{
		LookupEnv: func(key string) (string, bool) {
			if key == EnvWorkerNestedVirt {
				return "false", true
			}
			return "", false
		},
		HostReader: reader,
	},
		"worker",
		"--disable-gpu",
		"--dapr-grpc-port", port,
		"--state-dir", t.TempDir(),
	)
	require.ErrorIs(t, err, errDaemonCaptureStop)
	assert.Equal(t, "false", captured.Attributes["cpu.nested_virt"])
}

func TestDevServerNestedVirtFeedsRegistration(t *testing.T) {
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
		"--nested-virt", "true",
	)
	require.ErrorIs(t, err, errDaemonCaptureStop)
	assert.Equal(t, "true", captured.Attributes["cpu.nested_virt"])
}

func TestDevServerRejectsInvalidNestedVirt(t *testing.T) {
	code, stderr := runCLIExitCodeForTest(t, Options{
		LookupEnv: func(string) (string, bool) { return "", false },
	}, "server", "--dev",
		"--listen", "127.0.0.1:0",
		"--internal-listen", "127.0.0.1:0",
		"--api-token", "test-token",
		"--state-dir", t.TempDir(),
		"--blob-dir", t.TempDir(),
		"--nested-virt=invalid",
	)

	assert.Equal(t, ExitUsage, code)
	assert.Contains(t, stderr, "nested-virt")
	assert.NotContains(t, strings.ToLower(stderr), "dapr")
}

func TestControlPlaneServerIgnoresInvalidNestedVirt(t *testing.T) {
	notADir := filepath.Join(t.TempDir(), "state-file")
	require.NoError(t, os.WriteFile(notADir, []byte("x"), 0o600))

	_, err := runCLIForTest(t, Options{
		LookupEnv: func(key string) (string, bool) {
			if key == EnvWorkerNestedVirt {
				return "bogus", true
			}
			return "", false
		},
		HostReader: &cliFakeReader{numCPU: 4, totalMem: 8 << 30},
	},
		"server",
		"--listen", "127.0.0.1:0",
		"--internal-listen", "127.0.0.1:0",
		"--api-token", "test-token",
		"--state-dir", notADir,
		"--nested-virt", "invalid",
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "state-dir")
	assert.NotContains(t, err.Error(), "nested-virt")
	assert.NotContains(t, err.Error(), EnvWorkerNestedVirt)
}

func TestWorkerNestedVirtFlagRegistered(t *testing.T) {
	cmd := newWorkerCommand(Options{})
	flag := cmd.Flags().Lookup("nested-virt")
	require.NotNil(t, flag, "worker must register --nested-virt")
	assert.Contains(t, flag.Usage, "SOFA_WORKER_NESTED_VIRT")

	serverCmd := newServerCommand(Options{})
	require.NotNil(t, serverCmd.Flags().Lookup("nested-virt"), "server must register --nested-virt")
}

func TestResolveWorkerTaints(t *testing.T) {
	t.Parallel()

	envWith := func(value string) func(string) (string, bool) {
		return func(key string) (string, bool) {
			if key == EnvWorkerTaints {
				return value, true
			}
			return "", false
		}
	}
	unset := func(string) (string, bool) { return "", false }

	cases := []struct {
		name        string
		flagValues  []string
		flagChanged bool
		lookup      func(string) (string, bool)
		want        []string
		wantErr     bool
	}{
		{name: "nothing declared", lookup: unset},
		{name: "nil lookup", lookup: nil},
		{name: "env normalized and deduped", lookup: envWith("b,a,b"), want: []string{"a", "b"}},
		{name: "blank env is an empty set", lookup: envWith("   ")},
		{name: "flag beats env", flagValues: []string{"c", "d,c"}, flagChanged: true, lookup: envWith("a"), want: []string{"c", "d"}},
		{name: "comma separated flag", flagValues: []string{"b,a"}, flagChanged: true, lookup: unset, want: []string{"a", "b"}},
		{name: "explicit empty flag fails closed", flagValues: []string{""}, flagChanged: true, lookup: envWith("a"), wantErr: true},
		{name: "changed but empty list fails closed", flagValues: nil, flagChanged: true, lookup: unset, wantErr: true},
		{name: "empty middle segment fails closed", flagValues: []string{"a,,b"}, flagChanged: true, lookup: unset, wantErr: true},
		{name: "trailing comma fails closed", flagValues: []string{"a,"}, flagChanged: true, lookup: unset, wantErr: true},
		{name: "invalid token fails closed", flagValues: []string{"bad taint"}, flagChanged: true, lookup: unset, wantErr: true},
		{name: "env empty segment fails closed", lookup: envWith("a,,b"), wantErr: true},
		{name: "env invalid token fails closed", lookup: envWith("gpu/ok,bad taint"), wantErr: true},
		{name: "env tokens are trimmed", lookup: envWith(" gpu/ok , canary "), want: []string{"canary", "gpu/ok"}},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := ResolveWorkerTaints(tc.flagValues, tc.flagChanged, tc.lookup)
			if tc.wantErr {
				require.Error(t, err, "a bad taint declaration must fail closed")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestWorkerRegistrationCarriesStartupTaints(t *testing.T) {
	port := startWorkerLoopbackGRPC(t)
	captured := captureDaemonOptions(t)

	_, err := runCLIForTest(t, Options{
		LookupEnv: func(key string) (string, bool) {
			if key == EnvWorkerTaints {
				return "env-taint", true
			}
			return "", false
		},
	},
		"worker",
		"--disable-gpu",
		"--dapr-grpc-port", port,
		"--state-dir", t.TempDir(),
		"--taint", "b",
		"--taint", "a,b",
	)
	require.ErrorIs(t, err, errDaemonCaptureStop)
	assert.Equal(t, []string{"a", "b"}, captured.InitialTaints, "an explicit --taint must beat SOFA_WORKER_TAINTS and normalize")
}

func TestWorkerStartupTaintsFromEnv(t *testing.T) {
	port := startWorkerLoopbackGRPC(t)
	captured := captureDaemonOptions(t)

	_, err := runCLIForTest(t, Options{
		LookupEnv: func(key string) (string, bool) {
			if key == EnvWorkerTaints {
				return "canary,upgrading", true
			}
			return "", false
		},
	},
		"worker",
		"--disable-gpu",
		"--dapr-grpc-port", port,
		"--state-dir", t.TempDir(),
	)
	require.ErrorIs(t, err, errDaemonCaptureStop)
	assert.Equal(t, []string{"canary", "upgrading"}, captured.InitialTaints)
}

func TestWorkerRejectsInvalidStartupTaintsBeforeDapr(t *testing.T) {
	for _, args := range [][]string{
		{"--taint", ""},
		{"--taint", "a,,b"},
		{"--taint", "a,"},
		{"--taint", "bad taint"},
	} {
		args := append([]string{"--disable-gpu"}, args...)
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			err := runWorkerArgs(t, args...)
			require.Error(t, err)
			var usage *usageError
			require.ErrorAs(t, err, &usage)
			assert.NotContains(t, strings.ToLower(err.Error()), "dapr", "taint validation must fail before Dapr wiring")
		})
	}
}

// TestDevServerRegistrationCarriesStartupTaints lives here rather than in server_cmd_test.go
// because proving the resolved set reaches the embedded WorkerDaemon needs the in-package
// workerRuntimeOptions capture hook.
func TestDevServerRegistrationCarriesStartupTaints(t *testing.T) {
	captured := captureDaemonOptions(t)
	reader := &cliFakeReader{
		numCPU:   4,
		hostname: "dev-node",
		totalMem: 8 << 30,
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
		"--taint", "upgrading",
		"--taint", "canary,upgrading",
	)
	require.ErrorIs(t, err, errDaemonCaptureStop)
	assert.Equal(t, []string{"canary", "upgrading"}, captured.InitialTaints)
}

// TestDevServerStartupTaintsFromEnv pins the SOFA_WORKER_TAINTS fallback for the embedded worker.
func TestDevServerStartupTaintsFromEnv(t *testing.T) {
	captured := captureDaemonOptions(t)
	reader := &cliFakeReader{
		numCPU:   4,
		hostname: "dev-node",
		totalMem: 8 << 30,
		cpuModel: "Dev CPU",
	}

	_, err := runCLIForTest(t, Options{
		LookupEnv: func(key string) (string, bool) {
			if key == EnvWorkerTaints {
				return "gpu/draining,canary", true
			}
			return "", false
		},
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
	assert.Equal(t, []string{"canary", "gpu/draining"}, captured.InitialTaints)
}
