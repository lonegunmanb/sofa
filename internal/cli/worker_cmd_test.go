package cli

import (
	"bytes"
	"context"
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
