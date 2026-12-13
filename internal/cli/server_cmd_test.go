package cli_test

import (
	"bytes"
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/cli"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

func TestServerHelpExposesTempDirFlag(t *testing.T) {
	t.Parallel()

	var outBuf, errBuf bytes.Buffer
	code := cli.Run(t.Context(), []string{"server", "--help"}, strings.NewReader(""), &outBuf, &errBuf, cli.Options{
		WorkingDir: t.TempDir(),
		LookupEnv:  mapLookupEnv(map[string]string{}),
	})
	require.Equal(t, cli.ExitSuccess, code, errBuf.String())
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
			assert.Equal(t, tc.want, cli.DevWorkerTempDir(absStateDir, tc.explicit))
		})
	}
}

func TestResolveStallTimeoutDefaultsToTenMinutes(t *testing.T) {
	t.Parallel()

	got, err := cli.ResolveStallTimeout(0, false, mapLookupEnv(map[string]string{}))
	require.NoError(t, err)
	assert.Equal(t, 10*time.Minute, got)
}

func TestResolveStallTimeoutFromEnv(t *testing.T) {
	t.Parallel()

	got, err := cli.ResolveStallTimeout(0, false, mapLookupEnv(map[string]string{"SOFA_STALL_TIMEOUT": "3m"}))
	require.NoError(t, err)
	assert.Equal(t, 3*time.Minute, got)
}

func TestResolveStallTimeoutEnvValueIsTrimmed(t *testing.T) {
	t.Parallel()

	got, err := cli.ResolveStallTimeout(0, false, mapLookupEnv(map[string]string{"SOFA_STALL_TIMEOUT": "  90s  "}))
	require.NoError(t, err)
	assert.Equal(t, 90*time.Second, got)
}

func TestResolveStallTimeoutExplicitZeroDisables(t *testing.T) {
	t.Parallel()

	got, err := cli.ResolveStallTimeout(0, true, mapLookupEnv(map[string]string{"SOFA_STALL_TIMEOUT": "3m"}))
	require.NoError(t, err)
	assert.Equal(t, time.Duration(0), got, "an explicit --stall-timeout=0 must disable the watchdog")
}

func TestResolveStallTimeoutEnvZeroDisables(t *testing.T) {
	t.Parallel()

	got, err := cli.ResolveStallTimeout(0, false, mapLookupEnv(map[string]string{"SOFA_STALL_TIMEOUT": "0"}))
	require.NoError(t, err)
	assert.Equal(t, time.Duration(0), got, "SOFA_STALL_TIMEOUT=0 must disable the watchdog")
}

func TestResolveStallTimeoutFlagOverridesEnv(t *testing.T) {
	t.Parallel()

	got, err := cli.ResolveStallTimeout(45*time.Second, true, mapLookupEnv(map[string]string{"SOFA_STALL_TIMEOUT": "3m"}))
	require.NoError(t, err)
	assert.Equal(t, 45*time.Second, got)
}

func TestResolveStallTimeoutRejectsNegativeFlag(t *testing.T) {
	t.Parallel()

	_, err := cli.ResolveStallTimeout(-time.Second, true, mapLookupEnv(map[string]string{}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--stall-timeout")
}

func TestResolveStallTimeoutRejectsNegativeEnv(t *testing.T) {
	t.Parallel()

	_, err := cli.ResolveStallTimeout(0, false, mapLookupEnv(map[string]string{"SOFA_STALL_TIMEOUT": "-5m"}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "SOFA_STALL_TIMEOUT")
}

func TestResolveStallTimeoutRejectsMalformedEnv(t *testing.T) {
	t.Parallel()

	_, err := cli.ResolveStallTimeout(0, false, mapLookupEnv(map[string]string{"SOFA_STALL_TIMEOUT": "garbage"}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "SOFA_STALL_TIMEOUT")
}

func TestServerHelpExposesStallTimeoutFlag(t *testing.T) {
	t.Parallel()

	var outBuf, errBuf bytes.Buffer
	code := cli.Run(t.Context(), []string{"server", "--help"}, strings.NewReader(""), &outBuf, &errBuf, cli.Options{
		WorkingDir: t.TempDir(),
		LookupEnv:  mapLookupEnv(map[string]string{}),
	})
	require.Equal(t, cli.ExitSuccess, code, errBuf.String())
	assert.Contains(t, outBuf.String(), "--stall-timeout")
}

func TestServerRejectsNegativeStallTimeoutBeforeStart(t *testing.T) {
	t.Parallel()

	workDir := t.TempDir()
	var outBuf, errBuf bytes.Buffer
	code := cli.Run(t.Context(), []string{"server", "--dev", "--stall-timeout=-1s"}, strings.NewReader(""), &outBuf, &errBuf, cli.Options{
		WorkingDir: workDir,
		LookupEnv:  mapLookupEnv(map[string]string{}),
	})
	assert.NotEqual(t, cli.ExitSuccess, code, "negative --stall-timeout must fail")
	assert.Equal(t, cli.ExitFailure, code)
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
		result <- cli.Run(ctx, args, strings.NewReader(""), stdout, stderr, cli.Options{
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
		require.Equal(t, cli.ExitSuccess, code, stderr.String())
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
		require.Equal(t, cli.ExitSuccess, code, stderr.String())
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
		require.Equal(t, cli.ExitSuccess, code, stderr.String())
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
			got, err := cli.ResolveAllowHostSandbox(tc.flag, tc.dev, mapLookupEnv(tc.env))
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
	code := cli.Run(t.Context(), []string{"server", "--help"}, strings.NewReader(""), &outBuf, &errBuf, cli.Options{
		WorkingDir: t.TempDir(),
		LookupEnv:  mapLookupEnv(map[string]string{}),
	})
	require.Equal(t, cli.ExitSuccess, code, errBuf.String())
	assert.Contains(t, outBuf.String(), "--allow-host-sandbox")
}

// Slice 115b: both opt-in MCP fuses must be discoverable from help output and default to 0.
func TestServerHelpExposesMCPFuseFlags(t *testing.T) {
	t.Parallel()

	var outBuf, errBuf bytes.Buffer
	code := cli.Run(t.Context(), []string{"server", "--help"}, strings.NewReader(""), &outBuf, &errBuf, cli.Options{
		WorkingDir: t.TempDir(),
		LookupEnv:  mapLookupEnv(map[string]string{}),
	})
	require.Equal(t, cli.ExitSuccess, code, errBuf.String())
	assert.Contains(t, outBuf.String(), "--mcp-max-lineage-depth")
	assert.Contains(t, outBuf.String(), "--mcp-max-active-runs")

	cmd := cli.NewCommand(cli.Options{WorkingDir: t.TempDir(), LookupEnv: func(string) (string, bool) { return "", false }})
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
	code := cli.Run(t.Context(), []string{"server", "--help"}, strings.NewReader(""), &outBuf, &errBuf, cli.Options{
		WorkingDir: t.TempDir(),
		LookupEnv:  mapLookupEnv(map[string]string{}),
	})
	require.Equal(t, cli.ExitSuccess, code, errBuf.String())
	assert.Contains(t, outBuf.String(), "--scheduler-alg")
}

// Slice 066: only binpack/spread are valid; anything else fails validation before any daemon work.
func TestServerRejectsUnknownSchedulerAlg(t *testing.T) {
	t.Parallel()

	workDir := t.TempDir()
	var outBuf, errBuf bytes.Buffer
	code := cli.Run(t.Context(), []string{"server", "--dev", "--scheduler-alg=bogus"}, strings.NewReader(""), &outBuf, &errBuf, cli.Options{
		WorkingDir: workDir,
		LookupEnv:  mapLookupEnv(map[string]string{}),
	})
	assert.Equal(t, cli.ExitFailure, code, "unknown --scheduler-alg must fail")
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
	code := cli.Run(t.Context(), []string{"server", "--help"}, strings.NewReader(""), &outBuf, &errBuf, cli.Options{
		WorkingDir: t.TempDir(),
		LookupEnv:  mapLookupEnv(map[string]string{}),
	})
	require.Equal(t, cli.ExitSuccess, code, errBuf.String())
	assert.Contains(t, outBuf.String(), "--taint")
	assert.Contains(t, outBuf.String(), "SOFA_WORKER_TAINTS")
}

// Slice 147: taints belong to a WorkerDaemon, so the control-plane-only server rejects an
// explicit --taint as flag misuse instead of silently dropping the maintenance declaration.
func TestServerWithoutDevRejectsStartupTaints(t *testing.T) {
	t.Parallel()

	workDir := t.TempDir()
	var outBuf, errBuf bytes.Buffer
	code := cli.Run(t.Context(), []string{"server", "--taint", "upgrading"}, strings.NewReader(""), &outBuf, &errBuf, cli.Options{
		WorkingDir: workDir,
		LookupEnv:  mapLookupEnv(map[string]string{}),
	})
	assert.Equal(t, cli.ExitUsage, code, "--taint without --dev must be flag misuse")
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
			code := cli.Run(t.Context(), []string{"server", "--dev", "--taint", taint}, strings.NewReader(""), &outBuf, &errBuf, cli.Options{
				WorkingDir: workDir,
				LookupEnv:  mapLookupEnv(map[string]string{}),
			})
			assert.Equal(t, cli.ExitUsage, code, "a Fail-Closed taint declaration must be flag misuse")
			assert.Contains(t, errBuf.String(), "taint")
		})
	}
}
