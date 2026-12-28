package session

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/provider"
)

func TestIssue121QCRound2Consolidated_Adversarial(t *testing.T) {
	cases := []struct {
		name string
		run  func(t *testing.T)
	}{
		{name: "successful_bounded_reopen_stays_live", run: testIssue121QC007BoundedReopenStaysLive},
		{name: "stale_phase_reopen_keeps_replacement", run: testIssue121QC008StalePhaseReopenKeepsReplacement},
		{name: "cancel_while_old_plugin_shutdown_blocked", run: testIssue121QC009CancelDuringOldShutdown},
		{name: "root_loopback_binary_absent", run: testIssue121QC010RootBinaryAbsent},
	}
	for _, tc := range cases {
		t.Run(tc.name, tc.run)
	}
}

func issue121QCKillPlugin(t *testing.T, opener *runtime.GRPCClientOpener) string {
	t.Helper()
	pidText := opener.ContainerID()
	pid, err := strconv.Atoi(pidText)
	require.NoError(t, err)
	proc, err := os.FindProcess(pid)
	require.NoError(t, err)
	require.NoError(t, proc.Kill())
	require.Eventually(t, opener.Exited, 5*time.Second, 10*time.Millisecond)
	return pidText
}

func testIssue121QC007BoundedReopenStaysLive(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("Unix socket cleanup applies to Unix hosts")
	}
	pluginBin := buildIssue121LoopbackPlugin(t)
	tmpDir := t.TempDir()
	t.Setenv("TMPDIR", tmpDir) //nolint:tmgocheck // POSIX UDS socket watchdog test redirects os.TempDir via TMPDIR
	opener, err := runtime.NewHostSubprocessOpener(pluginBin, t.TempDir(), os.Environ(), runtime.OpenerOptions{StartTimeout: 15 * time.Second})
	require.NoError(t, err)
	t.Cleanup(func() { _ = opener.Close() })

	sess, err := opener.Open(context.Background(), runtime.SessionConfig{SessionID: "resume-after-attempt"})
	require.NoError(t, err)
	oldSocket := openerSocketPath(t, opener)
	oldPID := issue121QCKillPlugin(t, opener)

	exec, err := NewRetryExecutor(provider.RetryPolicy{LifecycleRetries: 2, Interval: time.Millisecond})
	require.NoError(t, err)
	base := runtime.SessionConfig{ToolHandlers: map[string]runtime.ToolHandler{
		"echo_host": func(_ context.Context, call runtime.ToolInvocation) (runtime.ToolOutput, error) {
			return runtime.ToolOutput{ResultType: runtime.HostToolResultSuccess, TextResultForLLM: "echo:" + string(call.ArgumentsJSON)}, nil
		},
	}}
	reopen := newSessionReopenerWithSummary(exec, opener, base, func() string { return "" }, nil, nil)
	attempts := 0
	fresh, err := exec.reopenDeadSession(
		context.Background(),
		WatchdogTurnOptions{Reopen: reopen},
		sess,
		status.Error(codes.Unavailable, "connection refused"),
		&attempts,
	)
	require.NoError(t, err)
	require.NotNil(t, fresh)
	require.Equal(t, "resume-after-attempt", fresh.ID())
	require.Equal(t, 1, attempts)
	require.NotEqual(t, oldPID, opener.ContainerID())
	require.False(t, opener.Exited(), "replacement must stay alive after bounded reopen returns")
	_, statErr := os.Lstat(oldSocket)
	require.ErrorIs(t, statErr, os.ErrNotExist)

	runCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	summary, err := fresh.RunTurn(runCtx, "hello", func(runtime.Event) {})
	require.NoError(t, err)
	require.NotEmpty(t, summary.FinalContent)
}

func testIssue121QC008StalePhaseReopenKeepsReplacement(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("Unix socket restart applies to Unix hosts")
	}
	pluginBin := buildIssue121LoopbackPlugin(t)
	t.Setenv("TMPDIR", t.TempDir()) //nolint:tmgocheck // POSIX UDS socket watchdog test redirects os.TempDir via TMPDIR
	opener, err := runtime.NewHostSubprocessOpener(pluginBin, t.TempDir(), os.Environ(), runtime.OpenerOptions{StartTimeout: 15 * time.Second})
	require.NoError(t, err)
	t.Cleanup(func() { _ = opener.Close() })

	sessA, err := opener.Open(context.Background(), runtime.SessionConfig{SessionID: "stale-phase-a"})
	require.NoError(t, err)
	sessB, err := opener.Open(context.Background(), runtime.SessionConfig{SessionID: "stale-phase-b"})
	require.NoError(t, err)
	_ = issue121QCKillPlugin(t, opener)

	errCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	errA := sessA.Resume(errCtx)
	errB := sessB.Resume(errCtx)
	require.Error(t, errA)
	require.Error(t, errB)

	exec, err := NewRetryExecutor(provider.RetryPolicy{LifecycleRetries: 2, Interval: time.Millisecond})
	require.NoError(t, err)
	reopen := newSessionReopenerWithSummary(exec, opener, runtime.SessionConfig{}, func() string { return "" }, nil, nil)

	ctx := context.Background()
	first, err := reopen(ctx, sessA.ID())
	require.NoError(t, err)
	require.Equal(t, "stale-phase-a", first.ID())
	replacementPID := opener.ContainerID()
	require.NoError(t, first.Resume(ctx))

	second, err := reopen(ctx, sessB.ID())
	require.NoError(t, err)
	require.Equal(t, "stale-phase-b", second.ID())
	require.Equal(t, replacementPID, opener.ContainerID(), "stale error from old process must reuse healthy replacement")
	require.NoError(t, second.Resume(ctx))
	require.NoError(t, first.Resume(ctx))
}

func testIssue121QC009CancelDuringOldShutdown(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("go-plugin controller shutdown test applies to Unix hosts")
	}
	pluginBin := buildIssue121LoopbackPlugin(t)
	t.Setenv("TMPDIR", t.TempDir()) //nolint:tmgocheck // POSIX UDS socket watchdog test redirects os.TempDir via TMPDIR
	shutdownEntered := make(chan struct{}, 1)
	shutdownFinished := make(chan struct{}, 1)
	releaseShutdown := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseShutdown) }) }
	interceptor := func(ctx context.Context, method string, req, reply interface{}, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		if !strings.HasSuffix(method, "/Shutdown") {
			return invoker(ctx, method, req, reply, cc, opts...)
		}
		select {
		case shutdownEntered <- struct{}{}:
		default:
		}
		<-releaseShutdown
		err := invoker(ctx, method, req, reply, cc, opts...)
		select {
		case shutdownFinished <- struct{}{}:
		default:
		}
		return err
	}
	cfg := runtime.NewClientConfig(runtime.OpenerOptions{StartTimeout: 15 * time.Second})
	cfg.Cmd = exec.CommandContext(context.Background(), pluginBin)
	cfg.Cmd.Env = runtime.SanitizeHostBaseEnv(os.Environ())
	cfg.GRPCDialOptions = append(cfg.GRPCDialOptions, grpc.WithChainUnaryInterceptor(interceptor))
	opener, err := runtime.NewOpenerFromClientConfig(cfg)
	require.NoError(t, err)
	t.Cleanup(func() {
		release()
		_ = opener.Close()
	})

	oldPID := opener.ContainerID()
	attemptCtx, cancelAttempt := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- opener.Relaunch(attemptCtx) }()

	select {
	case <-shutdownEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("old plugin controller Shutdown was never entered")
	}
	cancelAttempt()
	start := time.Now()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
		require.Less(t, time.Since(start), 500*time.Millisecond, "Relaunch must honor cancellation while old shutdown is blocked")
	case <-time.After(500 * time.Millisecond):
		t.Fatal("Relaunch stayed blocked on old plugin shutdown after cancellation")
	}

	launchCtx, cancelLaunch := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancelLaunch()
	require.NoError(t, opener.Relaunch(launchCtx), "later launch must proceed while old shutdown is still blocked")
	newPID := opener.ContainerID()
	require.NotEqual(t, oldPID, newPID)
	fresh, err := opener.Open(launchCtx, runtime.SessionConfig{SessionID: "qc009-after"})
	require.NoError(t, err)
	require.NoError(t, fresh.Resume(launchCtx))

	release()
	select {
	case <-shutdownFinished:
	case <-time.After(5 * time.Second):
		t.Fatal("old shutdown did not finish after release")
	}
	require.Equal(t, newPID, opener.ContainerID(), "old cleanup must not affect replacement process")
	caps, err := opener.Capabilities(launchCtx)
	require.NoError(t, err)
	require.Equal(t, "loopback", caps.HarnessName)
	require.NoError(t, fresh.Resume(launchCtx))
}

func testIssue121QC010RootBinaryAbsent(t *testing.T) {
	_, file, _, ok := goruntime.Caller(0)
	require.True(t, ok)
	repoRoot := filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
	_, err := os.Stat(filepath.Join(repoRoot, "loopbackplugin"))
	require.True(t, os.IsNotExist(err), "tracked root loopbackplugin binary must be absent, stat err=%v", err)
}

func openerSocketPath(t *testing.T, opener *runtime.GRPCClientOpener) string {
	t.Helper()
	addr := opener.Addr()
	require.NotNil(t, addr)
	unixAddr, ok := addr.(*net.UnixAddr)
	require.True(t, ok)
	return unixAddr.Name
}
