package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dapr/go-sdk/actor"
	"github.com/dapr/go-sdk/actor/config"
	daprclient "github.com/dapr/go-sdk/client"
	"github.com/dapr/go-sdk/service/common"
	actorcfg "github.com/lonegunmanb/sofa/internal/actor/config"
	runactor "github.com/lonegunmanb/sofa/internal/actor/run"
	sofaserver "github.com/lonegunmanb/sofa/internal/server"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	nibserver "github.com/lonegunmanb/sofa/nib/server"
	nibworker "github.com/lonegunmanb/sofa/nib/worker"
	nibexecutor "github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

func TestServerHelpExposesTempDirFlag(t *testing.T) {
	t.Parallel()

	var outBuf, errBuf bytes.Buffer
	code := Run(t.Context(), []string{"server", "--help"}, strings.NewReader(""), &outBuf, &errBuf, Options{
		WorkingDir: t.TempDir(),
		LookupEnv:  mapLookupEnv(map[string]string{}),
	})
	require.Equal(t, ExitSuccess, code, errBuf.String())
	assert.Contains(t, outBuf.String(), "--temp-dir")
}

func TestDevWorkerTempDir(t *testing.T) {
	t.Parallel()

	absStateDir := filepath.Join(string(filepath.Separator), "var", "lib", "sofa")

	cases := []struct {
		name     string
		explicit string
		want     string
	}{
		{
			name:     "defaults under state dir",
			explicit: "",
			want:     filepath.Join(absStateDir, "worker-tmp"),
		},
		{
			name:     "blank explicit falls back to default",
			explicit: "   ",
			want:     filepath.Join(absStateDir, "worker-tmp"),
		},
		{
			name:     "explicit overrides default",
			explicit: filepath.Join(string(filepath.Separator), "scratch", "sofa-worker"),
			want:     filepath.Join(string(filepath.Separator), "scratch", "sofa-worker"),
		},
		{
			name:     "explicit value is trimmed",
			explicit: "  /scratch/padded  ",
			want:     filepath.Join(string(filepath.Separator), "scratch", "padded"),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, DevWorkerTempDir(absStateDir, tc.explicit))
		})
	}
}

func TestResolveStallTimeoutDefaultsToTenMinutes(t *testing.T) {
	t.Parallel()

	got, err := ResolveStallTimeout(0, false, mapLookupEnv(map[string]string{}))
	require.NoError(t, err)
	assert.Equal(t, 10*time.Minute, got)
}

func TestResolveStallTimeoutFromEnv(t *testing.T) {
	t.Parallel()

	got, err := ResolveStallTimeout(0, false, mapLookupEnv(map[string]string{"SOFA_STALL_TIMEOUT": "3m"}))
	require.NoError(t, err)
	assert.Equal(t, 3*time.Minute, got)
}

func TestResolveStallTimeoutEnvValueIsTrimmed(t *testing.T) {
	t.Parallel()

	got, err := ResolveStallTimeout(0, false, mapLookupEnv(map[string]string{"SOFA_STALL_TIMEOUT": "  90s  "}))
	require.NoError(t, err)
	assert.Equal(t, 90*time.Second, got)
}

func TestResolveStallTimeoutExplicitZeroDisables(t *testing.T) {
	t.Parallel()

	got, err := ResolveStallTimeout(0, true, mapLookupEnv(map[string]string{"SOFA_STALL_TIMEOUT": "3m"}))
	require.NoError(t, err)
	assert.Equal(t, time.Duration(0), got, "an explicit --stall-timeout=0 must disable the watchdog")
}

func TestResolveStallTimeoutEnvZeroDisables(t *testing.T) {
	t.Parallel()

	got, err := ResolveStallTimeout(0, false, mapLookupEnv(map[string]string{"SOFA_STALL_TIMEOUT": "0"}))
	require.NoError(t, err)
	assert.Equal(t, time.Duration(0), got, "SOFA_STALL_TIMEOUT=0 must disable the watchdog")
}

func TestResolveStallTimeoutFlagOverridesEnv(t *testing.T) {
	t.Parallel()

	got, err := ResolveStallTimeout(45*time.Second, true, mapLookupEnv(map[string]string{"SOFA_STALL_TIMEOUT": "3m"}))
	require.NoError(t, err)
	assert.Equal(t, 45*time.Second, got)
}

func TestResolveStallTimeoutRejectsNegativeFlag(t *testing.T) {
	t.Parallel()

	_, err := ResolveStallTimeout(-time.Second, true, mapLookupEnv(map[string]string{}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--stall-timeout")
}

func TestResolveStallTimeoutRejectsNegativeEnv(t *testing.T) {
	t.Parallel()

	_, err := ResolveStallTimeout(0, false, mapLookupEnv(map[string]string{"SOFA_STALL_TIMEOUT": "-5m"}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "SOFA_STALL_TIMEOUT")
}

func TestResolveStallTimeoutRejectsMalformedEnv(t *testing.T) {
	t.Parallel()

	_, err := ResolveStallTimeout(0, false, mapLookupEnv(map[string]string{"SOFA_STALL_TIMEOUT": "garbage"}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "SOFA_STALL_TIMEOUT")
}

func TestServerHelpExposesStallTimeoutFlag(t *testing.T) {
	t.Parallel()

	var outBuf, errBuf bytes.Buffer
	code := Run(t.Context(), []string{"server", "--help"}, strings.NewReader(""), &outBuf, &errBuf, Options{
		WorkingDir: t.TempDir(),
		LookupEnv:  mapLookupEnv(map[string]string{}),
	})
	require.Equal(t, ExitSuccess, code, errBuf.String())
	assert.Contains(t, outBuf.String(), "--stall-timeout")
}

func TestServerRejectsNegativeStallTimeoutBeforeStart(t *testing.T) {
	t.Parallel()

	workDir := t.TempDir()
	var outBuf, errBuf bytes.Buffer
	code := Run(t.Context(), []string{"server", "--dev", "--stall-timeout=-1s"}, strings.NewReader(""), &outBuf, &errBuf, Options{
		WorkingDir: workDir,
		LookupEnv:  mapLookupEnv(map[string]string{}),
	})
	assert.NotEqual(t, ExitSuccess, code, "negative --stall-timeout must fail")
	assert.Equal(t, ExitFailure, code)
	assert.Contains(t, errBuf.String(), "--stall-timeout")
	assert.Contains(t, errBuf.String(), ">= 0")

	entries, err := os.ReadDir(workDir)
	require.NoError(t, err)
	assert.Empty(t, entries, "validation must fail before any daemon/state directory work")
}

// lockedBuffer is a goroutine-safe io.Writer so tests can read server output while the
// in-process daemon is still running.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// startLoopbackGRPCServer satisfies dapr/go-sdk's blocking dial so the distributed startup
// path reaches the environment override window. The empty server answers actor RPCs with
// Unimplemented, which the CLI treats as a recoverable startup warning.
func startLoopbackGRPCServer(t *testing.T) string {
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

func snapshotProcessEnv(t *testing.T, keys ...string) {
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

// awaitProcessEnv polls until key holds want, failing fast when the daemon exits or the
// deadline elapses.
func awaitProcessEnv(t *testing.T, key, want string, done <-chan int, stderr *lockedBuffer) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if os.Getenv(key) == want {
			return
		}
		select {
		case code := <-done:
			t.Fatalf("distributed server exited before %s=%q (code=%d): %s", key, want, code, stderr.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("distributed server did not export %s=%q (got %q): %s", key, want, os.Getenv(key), stderr.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func awaitServerReady(t *testing.T, stdout *lockedBuffer, done <-chan int, stderr *lockedBuffer) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if strings.Contains(stdout.String(), "sofa server listening on http://") {
			return
		}
		select {
		case code := <-done:
			t.Fatalf("distributed server exited before reporting readiness (code=%d): %s", code, stderr.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("distributed server did not report readiness: stdout=%q stderr=%q", stdout.String(), stderr.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func runDistributedServerForTest(t *testing.T, args []string, env map[string]string) (cancel context.CancelFunc, done <-chan int, stdout, stderr *lockedBuffer) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	stdout = &lockedBuffer{}
	stderr = &lockedBuffer{}
	result := make(chan int, 1)
	go func() {
		result <- Run(ctx, args, strings.NewReader(""), stdout, stderr, Options{
			WorkingDir: t.TempDir(),
			LookupEnv:  mapLookupEnv(env),
		})
	}()
	return cancel, result, stdout, stderr
}

func TestDistributedServerExportsDaprGRPCPortWhileRunning(t *testing.T) {
	snapshotProcessEnv(t, "DAPR_GRPC_PORT")
	port := startLoopbackGRPCServer(t)

	cancel, done, stdout, stderr := runDistributedServerForTest(t, []string{
		"server",
		"--dapr-grpc-port", port,
		"--listen", "127.0.0.1:0",
		"--internal-listen", "127.0.0.1:0",
		"--api-token", "test-api-token",
		"--blob-dir", t.TempDir(),
	}, map[string]string{})
	defer cancel()

	awaitProcessEnv(t, "DAPR_GRPC_PORT", port, done, stderr)
	awaitServerReady(t, stdout, done, stderr)
	assert.Equal(t, port, os.Getenv("DAPR_GRPC_PORT"))

	cancel()
	select {
	case code := <-done:
		require.Equal(t, ExitSuccess, code, stderr.String())
	case <-time.After(20 * time.Second):
		t.Fatal("distributed server did not shut down after cancellation")
	}

	_, ok := os.LookupEnv("DAPR_GRPC_PORT")
	assert.False(t, ok, "originally absent DAPR_GRPC_PORT must be unset after shutdown")
}

func TestDistributedServerExportsDaprAPITokenFromLookupEnv(t *testing.T) {
	snapshotProcessEnv(t, "DAPR_GRPC_PORT", "DAPR_API_TOKEN")
	port := startLoopbackGRPCServer(t)

	cancel, done, stdout, stderr := runDistributedServerForTest(t, []string{
		"server",
		"--dapr-grpc-port", port,
		"--listen", "127.0.0.1:0",
		"--internal-listen", "127.0.0.1:0",
		"--api-token", "test-api-token",
		"--blob-dir", t.TempDir(),
	}, map[string]string{"DAPR_API_TOKEN": "token-from-lookup"})
	defer cancel()

	awaitProcessEnv(t, "DAPR_GRPC_PORT", port, done, stderr)
	awaitProcessEnv(t, "DAPR_API_TOKEN", "token-from-lookup", done, stderr)
	awaitServerReady(t, stdout, done, stderr)

	cancel()
	select {
	case code := <-done:
		require.Equal(t, ExitSuccess, code, stderr.String())
	case <-time.After(20 * time.Second):
		t.Fatal("distributed server did not shut down after cancellation")
	}

	_, ok := os.LookupEnv("DAPR_API_TOKEN")
	assert.False(t, ok, "originally absent DAPR_API_TOKEN must be unset after shutdown")
}

func TestDistributedServerRestoresPreexistingDaprEnv(t *testing.T) {
	snapshotProcessEnv(t, "DAPR_GRPC_PORT", "DAPR_API_TOKEN")
	require.NoError(t, os.Setenv("DAPR_GRPC_PORT", "original-port"))
	require.NoError(t, os.Setenv("DAPR_API_TOKEN", "original-token"))
	t.Cleanup(func() {
		_ = os.Unsetenv("DAPR_GRPC_PORT")
		_ = os.Unsetenv("DAPR_API_TOKEN")
	})
	port := startLoopbackGRPCServer(t)

	cancel, done, stdout, stderr := runDistributedServerForTest(t, []string{
		"server",
		"--dapr-grpc-port", port,
		"--listen", "127.0.0.1:0",
		"--internal-listen", "127.0.0.1:0",
		"--api-token", "test-api-token",
		"--blob-dir", t.TempDir(),
	}, map[string]string{})
	defer cancel()

	awaitProcessEnv(t, "DAPR_GRPC_PORT", port, done, stderr)
	awaitServerReady(t, stdout, done, stderr)
	assert.Equal(t, "original-token", os.Getenv("DAPR_API_TOKEN"),
		"a blank resolved token must not clobber an ambient DAPR_API_TOKEN")

	cancel()
	select {
	case code := <-done:
		require.Equal(t, ExitSuccess, code, stderr.String())
	case <-time.After(20 * time.Second):
		t.Fatal("distributed server did not shut down after cancellation")
	}

	assert.Equal(t, "original-port", os.Getenv("DAPR_GRPC_PORT"))
	assert.Equal(t, "original-token", os.Getenv("DAPR_API_TOKEN"))
}

// Slice 061: the control-plane host-sandbox policy resolves flag > env > false, then --dev
// forces it on so single-node behaviour stays 100% backward compatible.
func TestResolveAllowHostSandbox(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		dev     bool
		flag    bool
		env     map[string]string
		want    bool
		wantErr bool
	}{
		{name: "distributed default is off", want: false},
		{name: "flag enables", flag: true, want: true},
		{name: "env enables", env: map[string]string{"SOFA_ALLOW_HOST_SANDBOX": "true"}, want: true},
		{name: "env accepts 1", env: map[string]string{"SOFA_ALLOW_HOST_SANDBOX": "1"}, want: true},
		{name: "env false keeps it off", env: map[string]string{"SOFA_ALLOW_HOST_SANDBOX": "false"}, want: false},
		{name: "flag wins over env false", flag: true, env: map[string]string{"SOFA_ALLOW_HOST_SANDBOX": "false"}, want: true},
		{name: "dev forces on", dev: true, want: true},
		{name: "dev forces on despite env false", dev: true, env: map[string]string{"SOFA_ALLOW_HOST_SANDBOX": "false"}, want: true},
		{name: "invalid env is rejected", env: map[string]string{"SOFA_ALLOW_HOST_SANDBOX": "yes-please"}, wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := ResolveAllowHostSandbox(tc.flag, tc.dev, mapLookupEnv(tc.env))
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

// Slice 061: `sofa server --dev` help must expose the new flag so operators can discover it.
func TestServerHelpExposesAllowHostSandboxFlag(t *testing.T) {
	t.Parallel()

	var outBuf, errBuf bytes.Buffer
	code := Run(t.Context(), []string{"server", "--help"}, strings.NewReader(""), &outBuf, &errBuf, Options{
		WorkingDir: t.TempDir(),
		LookupEnv:  mapLookupEnv(map[string]string{}),
	})
	require.Equal(t, ExitSuccess, code, errBuf.String())
	assert.Contains(t, outBuf.String(), "--allow-host-sandbox")
}

// Slice 115b: both opt-in MCP fuses must be discoverable from help output and default to 0.
func TestServerHelpExposesMCPFuseFlags(t *testing.T) {
	t.Parallel()

	var outBuf, errBuf bytes.Buffer
	code := Run(t.Context(), []string{"server", "--help"}, strings.NewReader(""), &outBuf, &errBuf, Options{
		WorkingDir: t.TempDir(),
		LookupEnv:  mapLookupEnv(map[string]string{}),
	})
	require.Equal(t, ExitSuccess, code, errBuf.String())
	assert.Contains(t, outBuf.String(), "--mcp-max-lineage-depth")
	assert.Contains(t, outBuf.String(), "--mcp-max-active-runs")

	cmd := NewCommand(Options{WorkingDir: t.TempDir(), LookupEnv: func(string) (string, bool) { return "", false }})
	serverCmd, _, err := cmd.Find([]string{"server"})
	require.NoError(t, err)
	lineage := serverCmd.Flags().Lookup("mcp-max-lineage-depth")
	require.NotNil(t, lineage)
	assert.Equal(t, "0", lineage.DefValue, "the lineage-depth fuse must stay opt-in")
	active := serverCmd.Flags().Lookup("mcp-max-active-runs")
	require.NotNil(t, active)
	assert.Equal(t, "0", active.DefValue, "the active-run fuse must stay opt-in")
}

// Slice 066: the multi-dimensional scheduler strategy must be discoverable from help output.
func TestServerHelpExposesSchedulerAlgFlag(t *testing.T) {
	t.Parallel()

	var outBuf, errBuf bytes.Buffer
	code := Run(t.Context(), []string{"server", "--help"}, strings.NewReader(""), &outBuf, &errBuf, Options{
		WorkingDir: t.TempDir(),
		LookupEnv:  mapLookupEnv(map[string]string{}),
	})
	require.Equal(t, ExitSuccess, code, errBuf.String())
	assert.Contains(t, outBuf.String(), "--scheduler-alg")
}

// Slice 066: only binpack/spread are valid; anything else fails validation before any daemon work.
func TestServerRejectsUnknownSchedulerAlg(t *testing.T) {
	t.Parallel()

	workDir := t.TempDir()
	var outBuf, errBuf bytes.Buffer
	code := Run(t.Context(), []string{"server", "--dev", "--scheduler-alg=bogus"}, strings.NewReader(""), &outBuf, &errBuf, Options{
		WorkingDir: workDir,
		LookupEnv:  mapLookupEnv(map[string]string{}),
	})
	assert.Equal(t, ExitFailure, code, "unknown --scheduler-alg must fail")
	assert.Contains(t, errBuf.String(), "--scheduler-alg")
	assert.Contains(t, errBuf.String(), "binpack")
	assert.Contains(t, errBuf.String(), "spread")

	entries, err := os.ReadDir(workDir)
	require.NoError(t, err)
	assert.Empty(t, entries, "validation must fail before any daemon/state directory work")
}

func TestServerHelpExposesTaintFlag(t *testing.T) {
	t.Parallel()

	var outBuf, errBuf bytes.Buffer
	code := Run(t.Context(), []string{"server", "--help"}, strings.NewReader(""), &outBuf, &errBuf, Options{
		WorkingDir: t.TempDir(),
		LookupEnv:  mapLookupEnv(map[string]string{}),
	})
	require.Equal(t, ExitSuccess, code, errBuf.String())
	assert.Contains(t, outBuf.String(), "--taint")
	assert.Contains(t, outBuf.String(), "SOFA_WORKER_TAINTS")
}

// Slice 147: taints belong to a WorkerDaemon, so the control-plane-only server rejects an
// explicit --taint as flag misuse instead of silently dropping the maintenance declaration.
func TestServerWithoutDevRejectsStartupTaints(t *testing.T) {
	t.Parallel()

	workDir := t.TempDir()
	var outBuf, errBuf bytes.Buffer
	code := Run(t.Context(), []string{"server", "--taint", "upgrading"}, strings.NewReader(""), &outBuf, &errBuf, Options{
		WorkingDir: workDir,
		LookupEnv:  mapLookupEnv(map[string]string{}),
	})
	assert.Equal(t, ExitUsage, code, "--taint without --dev must be flag misuse")
	assert.Contains(t, errBuf.String(), "--dev")

	entries, err := os.ReadDir(workDir)
	require.NoError(t, err)
	assert.Empty(t, entries, "--taint rejection must happen before any state directory work")
}

// Slice 147: the embedded --dev worker validates its taint set before any daemon work.
func TestDevServerRejectsInvalidStartupTaintsBeforeStart(t *testing.T) {
	t.Parallel()

	for _, taint := range []string{"", "a,,b", "a,", "bad taint"} {
		taint := taint
		t.Run(taint, func(t *testing.T) {
			t.Parallel()

			workDir := t.TempDir()
			var outBuf, errBuf bytes.Buffer
			code := Run(t.Context(), []string{"server", "--dev", "--taint", taint}, strings.NewReader(""), &outBuf, &errBuf, Options{
				WorkingDir: workDir,
				LookupEnv:  mapLookupEnv(map[string]string{}),
			})
			assert.Equal(t, ExitUsage, code, "a Fail-Closed taint declaration must be flag misuse")
			assert.Contains(t, errBuf.String(), "taint")
		})
	}
}

// Slice 214b: the external nib work-plane endpoint must be discoverable from help output.
func TestServerHelpExposesNibEndpointFlag(t *testing.T) {
	t.Parallel()

	var outBuf, errBuf bytes.Buffer
	code := Run(t.Context(), []string{"server", "--help"}, strings.NewReader(""), &outBuf, &errBuf, Options{
		WorkingDir: t.TempDir(),
		LookupEnv:  mapLookupEnv(map[string]string{}),
	})
	require.Equal(t, ExitSuccess, code, errBuf.String())
	assert.Contains(t, outBuf.String(), "--nib-endpoint")
}

// Slice 214b: only absolute http(s) URLs with a host are valid external nib endpoints.
func TestResolveNibEndpointValidation(t *testing.T) {
	t.Parallel()

	got, err := ResolveNibEndpoint("   ")
	require.NoError(t, err)
	assert.Empty(t, got, "blank keeps the embedded --dev work plane")

	got, err = ResolveNibEndpoint(" http://127.0.0.1:18080/ ")
	require.NoError(t, err)
	assert.Equal(t, "http://127.0.0.1:18080", got)

	for _, raw := range []string{
		"127.0.0.1:8080",
		"ftp://nib.example",
		"http://",
		"://missing-scheme",
	} {
		_, err := ResolveNibEndpoint(raw)
		require.Error(t, err, "endpoint %q must be rejected", raw)
		assert.Contains(t, err.Error(), "--nib-endpoint")
	}
}

// Slice 214b: external mode launches no local worker, so --taint is flag misuse.
func TestServerNibEndpointRejectsStartupTaints(t *testing.T) {
	t.Parallel()

	workDir := t.TempDir()
	var outBuf, errBuf bytes.Buffer
	code := Run(t.Context(), []string{"server", "--dev", "--nib-endpoint", "http://127.0.0.1:18080", "--taint", "upgrading"}, strings.NewReader(""), &outBuf, &errBuf, Options{
		WorkingDir: workDir,
		LookupEnv:  mapLookupEnv(map[string]string{}),
	})
	assert.Equal(t, ExitUsage, code, "--taint with --nib-endpoint must be flag misuse")
	assert.Contains(t, errBuf.String(), "--nib-endpoint")

	entries, err := os.ReadDir(workDir)
	require.NoError(t, err)
	assert.Empty(t, entries, "rejection must happen before any state directory work")
}

// Slice 214b: malformed endpoints must fail before any daemon or state-directory work.
func TestServerRejectsMalformedNibEndpointBeforeStart(t *testing.T) {
	t.Parallel()

	workDir := t.TempDir()
	var outBuf, errBuf bytes.Buffer
	code := Run(t.Context(), []string{"server", "--dev", "--nib-endpoint", "not-a-url"}, strings.NewReader(""), &outBuf, &errBuf, Options{
		WorkingDir: workDir,
		LookupEnv:  mapLookupEnv(map[string]string{}),
	})
	assert.Equal(t, ExitUsage, code)
	assert.Contains(t, errBuf.String(), "--nib-endpoint")

	entries, err := os.ReadDir(workDir)
	require.NoError(t, err)
	assert.Empty(t, entries)
}

type recordingActorService struct {
	types []string
}

func (s *recordingActorService) AddHealthCheckHandler(string, common.HealthCheckHandler) error {
	return nil
}

func (s *recordingActorService) AddServiceInvocationHandler(string, common.ServiceInvocationHandler) error {
	return nil
}

func (s *recordingActorService) AddTopicEventHandler(*common.Subscription, common.TopicEventHandler) error {
	return nil
}

func (s *recordingActorService) AddTopicEventSubscriber(*common.Subscription, common.TopicEventSubscriber) error {
	return nil
}

func (s *recordingActorService) AddBindingInvocationHandler(string, common.BindingInvocationHandler) error {
	return nil
}

func (s *recordingActorService) RegisterActorImplFactory(actor.Factory, ...config.Option) {}

func (s *recordingActorService) RegisterActorImplFactoryContext(f actor.FactoryContext, _ ...config.Option) {
	if f != nil {
		s.types = append(s.types, f().Type())
	}
}

func (s *recordingActorService) AddJobEventHandler(string, common.JobEventHandler) error {
	return nil
}

func (s *recordingActorService) Start() error        { return nil }
func (s *recordingActorService) Stop() error         { return nil }
func (s *recordingActorService) GracefulStop() error { return nil }

// Slice 214b: --nib-endpoint is a pure control plane; it must never register the embedded nib
// work-plane actors or launch a local worker.
func TestRegisterControlPlaneActorsExternalNibRegistersNoLocalWorkPlane(t *testing.T) {
	t.Parallel()

	svc := &recordingActorService{}
	registerControlPlaneActors(svc, controlPlaneActorOptions{
		nibClient:   nibclient.New("http://127.0.0.1:18080", "nib-token"),
		embeddedNib: false,
	})

	assert.NotContains(t, svc.types, "TaskActor")
	assert.NotContains(t, svc.types, "ProcessRegistryActor")
	assert.Contains(t, svc.types, "RunActor")
	assert.Contains(t, svc.types, "MergeActor")
}

// Slice 214b: embedded --dev mode co-locates the nib work-plane actors in the same process.
func TestRegisterControlPlaneActorsEmbeddedNibRegistersLocalWorkPlane(t *testing.T) {
	t.Parallel()

	svc := &recordingActorService{}
	registerControlPlaneActors(svc, controlPlaneActorOptions{
		nibClient:   nibclient.New("http://127.0.0.1:18080", "dev-token"),
		embeddedNib: true,
	})

	assert.Contains(t, svc.types, "TaskActor")
	assert.Contains(t, svc.types, "ProcessRegistryActor")
	assert.Contains(t, svc.types, "RunActor")
	assert.Contains(t, svc.types, "MergeActor")
}

// Slice 214b: an external nib endpoint only builds the shared nib/client; no local nib server,
// dispatcher or worker is constructed.
func TestNewDevNibWorkPlaneExternalEndpointBuildsClientOnly(t *testing.T) {
	t.Parallel()

	plane, err := newDevNibWorkPlane(context.Background(), devServerConfig{
		NibEndpoint: "http://127.0.0.1:18080",
		NibToken:    "nib-token",
	}, nil, nil)
	require.NoError(t, err)
	require.NotNil(t, plane)
	assert.NotNil(t, plane.client)
	assert.Nil(t, plane.server)
	assert.Nil(t, plane.dispatcher)
	assert.Nil(t, plane.worker)
}

// Slice 214b QC-001: MCP worker capacity must read through the shared nib/client lister.
func TestNibWorkerListerBacksMCPCapacity(t *testing.T) {
	t.Parallel()

	payload := nibclient.WorkersResponse{Workers: []nibclient.WorkerView{{
		ProcessID:              "worker-1",
		AppID:                  "nib-worker",
		Status:                 "ALIVE",
		ActiveSlots:            1,
		MaxConcurrency:         4,
		TotalMilliCPU:          4000,
		AllocatableMilliCPU:    3000,
		TotalMemoryBytes:       1024,
		AllocatableMemoryBytes: 512,
	}}}
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(payload)
	}))
	t.Cleanup(httpServer.Close)

	lister := configuredWorkerLister(nibclient.New(httpServer.URL, "token"), nil)
	require.NotNil(t, lister)
	srv, err := sofaserver.New(sofaserver.Config{DevMode: true, Workers: lister})
	require.NoError(t, err)
	raw, err := srv.MCPWorkerCapacity(context.Background())
	require.NoError(t, err)
	assert.Contains(t, string(raw), "worker-1")
	assert.NotContains(t, string(raw), `"unavailable":true`)
}

func TestConfiguredWorkerListerPrefersNibClient(t *testing.T) {
	t.Parallel()

	fallback := &countingWorkerLister{}
	nibClient := nibclient.New("http://127.0.0.1:18080", "token")
	assert.IsType(t, &nibWorkerLister{}, configuredWorkerLister(nibClient, fallback))
	assert.Same(t, fallback, configuredWorkerLister(nil, fallback))
}

type countingWorkerLister struct {
	mu    sync.Mutex
	calls int
}

func (l *countingWorkerLister) ListProcesses(context.Context, *registry.ListProcessesReq) (*registry.ListProcessesResp, error) {
	l.mu.Lock()
	l.calls++
	l.mu.Unlock()
	return &registry.ListProcessesResp{}, nil
}

type capturingTempRootExecutor struct {
	tempRoot string
}

func (e *capturingTempRootExecutor) Execute(ctx context.Context, task nibexecutor.AssignedTask, rt nibexecutor.Runtime) (nibexecutor.Outcome, error) {
	payload, err := runner.DecodeSofaWorkerTaskPayload(task.Spec.Payload)
	if err != nil {
		return nibexecutor.Outcome{}, err
	}
	e.tempRoot = payload.TempRoot
	return nibexecutor.Outcome{Status: model.TaskStatusSucceeded}, nil
}

// Slice 214b QC-002: the active embedded worker must receive the resolved engine and scratch root.
func TestEmbeddedExecutorRetainsRuntimeAndTempDirSettings(t *testing.T) {
	t.Parallel()

	containerEngine := sandboxruntime.NewPodmanEngine(sandboxruntime.PodmanEngineOptions{
		RuntimeBin:  "/custom/bin/podman",
		TLSTempRoot: "/custom/sofa/worker-scratch",
	})
	assert.Equal(t, "/custom/bin/podman", containerEngine.RuntimeBin)
	engine := devSandboxEngine(containerEngine)
	env := &devEnvironment{runtimeBin: "/custom/bin/podman", tempDir: "/custom/sofa/worker-scratch", eng: engine}
	executors, err := newEmbeddedSofaExecutors(devServerConfig{PluginDir: "/custom/plugins"}, env)
	require.NoError(t, err)

	active, ok := executors.Lookup(runner.SofaWorkerExecutorName)
	require.True(t, ok)
	wrapped, ok := active.(*embeddedTempRootExecutor)
	require.True(t, ok, "embedded worker must use the temp-root wrapper")
	assert.Equal(t, env.tempDir, wrapped.tempRoot)
	sofaExecutor, ok := wrapped.inner.(*runner.SofaWorkerExecutor)
	require.True(t, ok)
	assert.Same(t, engine, sofaExecutor.SandboxEngine, "host/container dispatch engine must reach the active executor")

	capture := &capturingTempRootExecutor{}
	payload, err := runner.EncodeSofaWorkerTaskPayload(runner.SofaWorkerTaskPayload{})
	require.NoError(t, err)
	wrapped.inner = capture
	_, err = wrapped.Execute(context.Background(), nibexecutor.AssignedTask{Spec: model.TaskSpec{Payload: payload}}, nil)
	require.NoError(t, err)
	assert.Equal(t, env.tempDir, capture.tempRoot)
}

type secretStubDaprClient struct {
	daprclient.Client
	runNamespaces  map[string]string
	configValues   map[string]map[string]string
	runCalls       []string
	configRequests []actorcfg.ResolveForNodeReq
}

func (c *secretStubDaprClient) ImplActorClientStub(stub actor.Client, _ ...config.Option) {
	switch s := stub.(type) {
	case *runactor.RunClientStub:
		s.GetRunState = func(context.Context, *runactor.GetRunStateReq) (*runactor.GetRunStateResp, error) {
			c.runCalls = append(c.runCalls, s.ActorID)
			return &runactor.GetRunStateResp{RunID: s.ActorID, Namespace: c.runNamespaces[s.ActorID]}, nil
		}
	case *actorcfg.ClientStub:
		s.ResolveForNode = func(_ context.Context, req *actorcfg.ResolveForNodeReq) (*actorcfg.ResolveForNodeResp, error) {
			c.configRequests = append(c.configRequests, *req)
			values := make(map[string]string)
			namespaceValues := c.configValues[req.Namespace]
			for _, key := range req.Keys {
				if value, ok := namespaceValues[key]; ok {
					values[key] = value
				}
			}
			return &actorcfg.ResolveForNodeResp{Values: values}, nil
		}
	}
}

func TestConfigBackedSecretResolverUsesTrustedRunNamespace(t *testing.T) {
	t.Parallel()

	stub := &secretStubDaprClient{
		runNamespaces: map[string]string{"run-a": "tenant-a", "run-b": "tenant-b"},
		configValues: map[string]map[string]string{
			"tenant-a": {"GITHUB_TOKEN": "tenant-a-github-token"},
			"tenant-b": {"GITHUB_TOKEN": "tenant-b-github-token"},
		},
	}
	envCalls := 0
	resolver := configBackedSecretResolver{
		clientProvider: func() daprclient.Client { return stub },
		lookupEnv: func(string) (string, bool) {
			envCalls++
			return "host-must-not-win", true
		},
	}
	owner := model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-a", SubID: "node-1"}
	refs := []model.SecretRef{{Name: "github", Source: "GITHUB_TOKEN", Scope: model.SecretScopeGitCredHelper}}
	resolved, err := resolver.Resolve(context.Background(), owner, refs)
	require.NoError(t, err)
	require.Len(t, stub.configRequests, 1)
	assert.Equal(t, []string{"run-a"}, stub.runCalls)
	assert.Equal(t, "run-a", stub.configRequests[0].RunID)
	assert.Equal(t, "tenant-a", stub.configRequests[0].Namespace)
	assert.Equal(t, []string{"GITHUB_TOKEN"}, stub.configRequests[0].Keys)
	assert.Equal(t, map[string]string{"github": "tenant-a-github-token"}, resolved.ValuesForScope(secrets.ScopeGitCredHelper))
	assert.NotContains(t, resolved.Scrub("prefix tenant-a-github-token suffix"), "tenant-a-github-token")
	assert.Zero(t, envCalls, "configured keys must not consult the host environment")

	owner.ID = "run-b"
	resolvedB, err := resolver.Resolve(context.Background(), owner, refs)
	require.NoError(t, err)
	require.Len(t, stub.configRequests, 2)
	assert.Equal(t, []string{"run-a", "run-b"}, stub.runCalls, "each run must resolve its namespace from trusted metadata")
	assert.Equal(t, "tenant-b", stub.configRequests[1].Namespace)
	assert.Equal(t, map[string]string{"github": "tenant-b-github-token"}, resolvedB.ValuesForScope(secrets.ScopeGitCredHelper))
	assert.NotContains(t, resolvedB.Scrub("prefix tenant-b-github-token suffix"), "tenant-b-github-token")
	assert.Equal(t, "tenant-a-github-token", resolvedB.Scrub("tenant-a-github-token"),
		"another namespace's secret must not be substituted into this run")
	assert.Zero(t, envCalls, "configured keys must not consult the host environment")
}

func TestConfigBackedSecretResolverUsesAuthorizedEnvFallback(t *testing.T) {
	t.Parallel()

	stub := &secretStubDaprClient{runNamespaces: map[string]string{"run-a": "tenant-a"}}
	resolver := configBackedSecretResolver{
		clientProvider: func() daprclient.Client { return stub },
		lookupEnv:      mapLookupEnv(map[string]string{"SOFA_ENV_TOKEN": "env-fallback-secret"}),
	}
	owner := model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-a"}
	resolved, err := resolver.Resolve(context.Background(), owner, []model.SecretRef{{
		Name: "env-token", Source: "SOFA_ENV_TOKEN", Scope: model.SecretScopeRedactOnly,
	}})
	require.NoError(t, err)
	assert.NotContains(t, resolved.Scrub("prefix env-fallback-secret suffix"), "env-fallback-secret")
	require.Len(t, stub.configRequests, 1)
	assert.Equal(t, "tenant-a", stub.configRequests[0].Namespace)
	assert.Equal(t, []string{"SOFA_ENV_TOKEN"}, stub.configRequests[0].Keys)
}

func TestConfigBackedSecretResolverRejectsUnconfiguredUnprefixedKeyBeforeHostLookup(t *testing.T) {
	t.Parallel()

	stub := &secretStubDaprClient{runNamespaces: map[string]string{"run-a": "tenant-a"}}
	envCalls := 0
	resolver := configBackedSecretResolver{
		clientProvider: func() daprclient.Client { return stub },
		lookupEnv: func(string) (string, bool) {
			envCalls++
			return "must-not-fall-back", true
		},
	}
	owner := model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-a"}
	_, err := resolver.Resolve(context.Background(), owner, []model.SecretRef{{
		Name: "github", Source: "GITHUB_TOKEN", Scope: model.SecretScopeGitCredHelper,
	}})
	require.ErrorIs(t, err, secrets.ErrOwnerUnauthorized)
	assert.Equal(t, []string{"run-a"}, stub.runCalls, "trusted run metadata must be read before host fallback")
	require.Len(t, stub.configRequests, 1)
	assert.Equal(t, "tenant-a", stub.configRequests[0].Namespace)
	assert.Equal(t, []string{"GITHUB_TOKEN"}, stub.configRequests[0].Keys)
	assert.Zero(t, envCalls, "unconfigured unprefixed keys must never reach host environment lookup")
}

func TestConfigBackedSecretResolverRejectsInvalidOwnerAndScopeBeforeLookup(t *testing.T) {
	t.Parallel()

	validOwner := model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-a"}
	validRef := model.SecretRef{Name: "github", Source: "GITHUB_TOKEN", Scope: model.SecretScopeGitCredHelper}
	cases := []struct {
		name     string
		owner    model.OwnerRef
		refs     []model.SecretRef
		wantCode secrets.ErrorCode
		wantErr  error
	}{
		{
			name:     "unauthorized owner namespace",
			owner:    model.OwnerRef{Namespace: "other", Kind: "sofa.node", ID: "run-a"},
			refs:     []model.SecretRef{validRef},
			wantCode: secrets.CodeOwnerUnauthorized,
			wantErr:  secrets.ErrOwnerUnauthorized,
		},
		{
			name:     "invalid owner",
			owner:    model.OwnerRef{Namespace: "sofa", ID: "run-a"},
			refs:     []model.SecretRef{validRef},
			wantCode: secrets.CodeInvalidOwner,
			wantErr:  secrets.ErrInvalidOwner,
		},
		{
			name:     "unauthorized scope",
			owner:    validOwner,
			refs:     []model.SecretRef{{Name: "github", Source: "GITHUB_TOKEN", Scope: "admin"}},
			wantCode: secrets.CodeScopeUnauthorized,
			wantErr:  secrets.ErrScopeUnauthorized,
		},
		{
			name:     "missing scope",
			owner:    validOwner,
			refs:     []model.SecretRef{{Name: "github", Source: "GITHUB_TOKEN"}},
			wantCode: secrets.CodeInvalidRef,
			wantErr:  secrets.ErrInvalidRef,
		},
		{
			name:  "duplicate ref names",
			owner: validOwner,
			refs: []model.SecretRef{
				validRef,
				{Name: "github", Source: "SOFA_OTHER_TOKEN", Scope: model.SecretScopeGitCredHelper},
			},
			wantCode: secrets.CodeInvalidRef,
			wantErr:  secrets.ErrInvalidRef,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stub := &secretStubDaprClient{
				runNamespaces: map[string]string{"run-a": "tenant-a"},
				configValues:  map[string]map[string]string{"tenant-a": {"GITHUB_TOKEN": "must-not-be-read"}},
			}
			envCalls := 0
			resolver := configBackedSecretResolver{
				clientProvider: func() daprclient.Client { return stub },
				lookupEnv: func(string) (string, bool) {
					envCalls++
					return "must-not-be-read", true
				},
			}
			_, err := resolver.Resolve(context.Background(), tc.owner, tc.refs)
			require.Error(t, err)
			assert.ErrorIs(t, err, tc.wantErr)
			var resolveErr *secrets.ResolveError
			require.True(t, errors.As(err, &resolveErr))
			assert.Equal(t, tc.wantCode, resolveErr.Code)
			assert.Empty(t, stub.runCalls)
			assert.Empty(t, stub.configRequests)
			assert.Zero(t, envCalls)
		})
	}
}

type recordingWorkerRegistry struct {
	mu            sync.Mutex
	registerCalls int
	failAt        int
}

func (r *recordingWorkerRegistry) RegisterProcess(context.Context, *registry.RegisterProcessReq) (*registry.RegisterProcessResp, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.registerCalls++
	if r.failAt > 0 && r.registerCalls == r.failAt {
		return nil, errors.New("transient registration failure")
	}
	return &registry.RegisterProcessResp{}, nil
}

func (r *recordingWorkerRegistry) Heartbeat(context.Context, *registry.HeartbeatReq) (*registry.HeartbeatResp, error) {
	return &registry.HeartbeatResp{}, nil
}

func (r *recordingWorkerRegistry) ReportSuspect(context.Context, *registry.ReportSuspectReq) (*registry.ReportSuspectResp, error) {
	return &registry.ReportSuspectResp{}, nil
}

func (r *recordingWorkerRegistry) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.registerCalls
}

type nopWorkerTaskClient struct{ nibworker.TaskClient }

func newTestNibWorkPlane(t *testing.T, registryClient nibworker.RegistryClient) (*nibWorkPlane, *workerStartupSignal) {
	t.Helper()
	signal := newWorkerStartupSignal()
	worker, err := nibworker.NewTaskWorker(nibworker.Options{
		ProcessID: "proc-1",
		AppID:     "sofa-dev",
		Executors: nibexecutor.NewBuiltinExecutor(),
		Registry:  &observedWorkerRegistry{inner: registryClient, signal: signal},
		Tasks:     &nopWorkerTaskClient{},
	})
	require.NoError(t, err)
	return &nibWorkPlane{worker: worker, dispatcher: &nibserver.Dispatcher{}, registration: signal}, signal
}

// Slice 214b QC-004: startup must register the embedded worker exactly once and supervise its exit.
func TestNibWorkPlaneStartRegistersOnceAndPropagatesRegistrationFailure(t *testing.T) {
	t.Parallel()

	okRegistry := &recordingWorkerRegistry{}
	plane, _ := newTestNibWorkPlane(t, okRegistry)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, plane.start(ctx))
	require.Eventually(t, func() bool { return okRegistry.count() == 1 }, time.Second, 5*time.Millisecond)
	plane.worker.Stop()
	require.Error(t, waitDevServer(ctx, nil, plane))
	assert.Equal(t, 1, okRegistry.count(), "embedded worker must register exactly once")

	failingRegistry := &recordingWorkerRegistry{failAt: 1}
	failingPlane, _ := newTestNibWorkPlane(t, failingRegistry)
	failCtx, failCancel := context.WithCancel(context.Background())
	defer failCancel()
	err := failingPlane.start(failCtx)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "transient registration failure")
	assert.Equal(t, 1, failingRegistry.count())
}

func mapLookupEnv(env map[string]string) func(string) (string, bool) {
	return func(key string) (string, bool) {
		value, ok := env[key]
		return value, ok
	}
}
