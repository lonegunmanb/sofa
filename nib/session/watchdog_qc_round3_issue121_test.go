package session

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/provider"
)

func TestIssue121QCRound3Consolidated_Adversarial(t *testing.T) {
	cases := []struct {
		name string
		run  func(t *testing.T)
	}{
		{name: "shared_epoch_unix_crash_reopen_cleans_only_old_socket", run: testIssue121QC011SharedEpochUnixCrashReopen},
		{name: "shared_epoch_tcp_cancel_blocked_shutdown_allows_replacement", run: testIssue121QC012SharedEpochTCPBlockedShutdown},
		{name: "blocked_trigger_warning_cannot_pin_parent_cancellation", run: func(t *testing.T) {
			testIssue121QC013WarningCancellation(t, "stall watchdog triggered")
		}},
		{name: "blocked_recovery_warning_cannot_pin_parent_cancellation", run: func(t *testing.T) {
			testIssue121QC013WarningCancellation(t, "recovering stalled turn")
		}},
		{name: "close_does_not_implicitly_restart_owned_process", run: testIssue121QC014CloseRejectsLateOpen},
	}
	for _, tc := range cases {
		t.Run(tc.name, tc.run)
	}
}

const (
	issue121QC3LoopbackMountDir   = "/.sofa/harness"
	issue121QC3LoopbackMountPath  = issue121QC3LoopbackMountDir + "/loopback"
	issue121QC3PluginSocketMount  = "/.sofa/plugin"
	issue121QC3ContainerStartWait = 20 * time.Second
)

func issue121QC3PodmanBin(t *testing.T) string {
	t.Helper()
	if goruntime.GOOS == "windows" {
		t.Skip("Linux shared-epoch launcher tests require Unix hosts")
	}
	bin, err := exec.LookPath("podman")
	if err != nil {
		t.Skipf("podman executable unavailable: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if out, infoErr := exec.CommandContext(ctx, bin, "info").CombinedOutput(); infoErr != nil {
		t.Skipf("podman engine unavailable: %v (%s)", infoErr, strings.TrimSpace(string(out)))
	}
	return bin
}

func issue121QC3ContainerImage(t *testing.T, podmanBin string) string {
	t.Helper()
	candidates := make([]string, 0, 4)
	if configured := strings.TrimSpace(os.Getenv("SOFA_TEST_IMAGE")); configured != "" {
		candidates = append(candidates, configured)
	}
	candidates = append(candidates, "alpine:latest", "docker.io/library/alpine:latest", "quay.io/podman/stable:v5.4")
	for _, image := range candidates {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := exec.CommandContext(ctx, podmanBin, "image", "exists", image).Run()
		cancel()
		if err == nil {
			return image
		}
	}
	t.Skip("no container base image available for shared-epoch tests")
	return ""
}

func issue121QC3StartEpochContainer(t *testing.T, podmanBin, image, name string, extraRunArgs ...string) {
	t.Helper()
	args := []string{"run", "-d", "--name", name}
	args = append(args, extraRunArgs...)
	args = append(args, "--entrypoint", "/bin/sh", image, "-c", "sleep 3600")
	out, err := exec.Command(podmanBin, args...).CombinedOutput()
	require.NoError(t, err, "start epoch container: %s", strings.TrimSpace(string(out)))
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = exec.CommandContext(cleanupCtx, podmanBin, "rm", "-f", name).Run()
	})
}

func issue121QC3ContainerName() string {
	return fmt.Sprintf("sofa-qc3-%d", time.Now().UnixNano())
}

func issue121QC3FindPluginPID(t *testing.T, podmanBin, containerName string) string {
	t.Helper()
	script := `for p in /proc/[0-9]*; do pid=${p#/proc/}; [ "$pid" = "$$" ] && continue; ` +
		`c=$(cat "$p/cmdline" 2>/dev/null) || continue; ` +
		`case "$c" in *` + issue121QC3LoopbackMountPath + `*) echo "$pid"; exit 0;; esac; done; exit 0`
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, podmanBin, "exec", containerName, "/bin/sh", "-c", script).CombinedOutput()
	require.NoError(t, err, "find plugin pid: %s", strings.TrimSpace(string(out)))
	pid := strings.TrimSpace(string(out))
	require.NotEmpty(t, pid, "plugin process not found inside container")
	return pid
}

func issue121QC3KillProcessInContainer(t *testing.T, podmanBin, containerName, pid string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, podmanBin, "exec", containerName, "/bin/sh", "-c", "kill -9 "+pid).CombinedOutput()
	require.NoError(t, err, "kill plugin process %s: %s", pid, strings.TrimSpace(string(out)))
}

func testIssue121QC011SharedEpochUnixCrashReopen(t *testing.T) {
	podmanBin := issue121QC3PodmanBin(t)
	image := issue121QC3ContainerImage(t, podmanBin)
	pluginBin := buildIssue121LoopbackPlugin(t)
	pluginDir := filepath.Dir(pluginBin)
	sockDir := t.TempDir()
	siblingPath := filepath.Join(sockDir, "sibling.sock")
	siblingListener, err := net.Listen("unix", siblingPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = siblingListener.Close() })
	go func() {
		for {
			conn, acceptErr := siblingListener.Accept()
			if acceptErr != nil {
				return
			}
			_ = conn.Close()
		}
	}()

	containerName := issue121QC3ContainerName()
	issue121QC3StartEpochContainer(t, podmanBin, image, containerName,
		"-v", sockDir+":"+issue121QC3PluginSocketMount,
		"-v", pluginDir+":"+issue121QC3LoopbackMountDir+":ro",
	)

	opener, err := runtime.NewExecContainerOpener(runtime.ExecRunnerSpec{
		RuntimeBin:      podmanBin,
		HostOS:          "linux",
		ContainerName:   containerName,
		Entrypoint:      issue121QC3LoopbackMountPath,
		PluginSocketDir: sockDir,
	}, runtime.OpenerOptions{StartTimeout: issue121QC3ContainerStartWait})
	require.NoError(t, err)
	t.Cleanup(func() { _ = opener.Close() })

	openCtx, cancelOpen := context.WithTimeout(context.Background(), issue121QC3ContainerStartWait)
	defer cancelOpen()
	sess, err := opener.Open(openCtx, runtime.SessionConfig{SessionID: "epoch-a"})
	require.NoError(t, err)
	oldAddr := openerSocketPath(t, opener)
	require.True(t, strings.HasPrefix(oldAddr, sockDir+string(os.PathSeparator)), "socket must live in shared host dir: %s", oldAddr)
	_, statErr := os.Lstat(oldAddr)
	require.NoError(t, statErr, "old socket must exist before crash")

	pluginPID := issue121QC3FindPluginPID(t, podmanBin, containerName)
	issue121QC3KillProcessInContainer(t, podmanBin, containerName, pluginPID)
	require.Eventually(t, opener.Exited, 5*time.Second, 10*time.Millisecond)

	executor, err := NewRetryExecutor(provider.RetryPolicy{LifecycleRetries: 2, Interval: time.Millisecond})
	require.NoError(t, err)
	reopen := newSessionReopenerWithSummary(executor, opener, runtime.SessionConfig{}, func() string { return "" }, nil, nil)
	attempts := 0
	fresh, err := executor.reopenDeadSession(
		context.Background(),
		WatchdogTurnOptions{Reopen: reopen},
		sess,
		status.Error(codes.Unavailable, "connection refused"),
		&attempts,
	)
	require.NoError(t, err)
	require.NotNil(t, fresh)
	require.Equal(t, "epoch-a", fresh.ID())
	require.Equal(t, 1, attempts)
	newAddr := openerSocketPath(t, opener)
	require.NotEqual(t, oldAddr, newAddr)
	require.NotEqual(t, pluginPID, issue121QC3FindPluginPID(t, podmanBin, containerName))

	resumeCtx, cancelResume := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelResume()
	require.NoError(t, fresh.Resume(resumeCtx))

	_, statErr = os.Lstat(oldAddr)
	require.ErrorIs(t, statErr, os.ErrNotExist, "crashed shared-epoch plugin socket must be removed")
	_, statErr = os.Lstat(siblingPath)
	require.NoError(t, statErr, "sibling socket in shared mount must be preserved")
	conn, err := net.DialTimeout("unix", siblingPath, 2*time.Second)
	require.NoError(t, err, "sibling socket must remain dialable")
	_ = conn.Close()
}

func testIssue121QC012SharedEpochTCPBlockedShutdown(t *testing.T) {
	podmanBin := issue121QC3PodmanBin(t)
	image := issue121QC3ContainerImage(t, podmanBin)
	pluginBin := buildIssue121LoopbackPlugin(t)
	pluginDir := filepath.Dir(pluginBin)

	portListener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	rolePort := portListener.Addr().(*net.TCPAddr).Port
	require.NoError(t, portListener.Close())

	containerName := issue121QC3ContainerName()
	issue121QC3StartEpochContainer(t, podmanBin, image, containerName,
		"--network", "host",
		"-v", pluginDir+":"+issue121QC3LoopbackMountDir+":ro",
	)

	shutdownEntered := make(chan struct{})
	var shutdownOnce sync.Once
	releaseShutdown := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseShutdown) }) }
	var shutdownHits atomic.Int32
	interceptor := func(
		ctx context.Context,
		method string,
		req, reply interface{},
		cc *grpc.ClientConn,
		invoker grpc.UnaryInvoker,
		opts ...grpc.CallOption,
	) error {
		if strings.HasSuffix(method, "/Shutdown") && shutdownHits.Add(1) == 1 {
			shutdownOnce.Do(func() { close(shutdownEntered) })
			<-releaseShutdown
		}
		return invoker(ctx, method, req, reply, cc, opts...)
	}
	spec := runtime.ExecRunnerSpec{
		RuntimeBin:          podmanBin,
		HostOS:              "linux",
		ContainerName:       containerName,
		Entrypoint:          issue121QC3LoopbackMountPath,
		HostPluginPort:      rolePort,
		ContainerPluginPort: rolePort,
		UseTCPPlugin:        true,
	}
	cfg := runtime.ExecClientConfig(spec, runtime.OpenerOptions{StartTimeout: issue121QC3ContainerStartWait})
	cfg.GRPCDialOptions = append(cfg.GRPCDialOptions, grpc.WithChainUnaryInterceptor(interceptor))
	opener, err := runtime.NewOpenerFromClientConfig(cfg)
	require.NoError(t, err)
	t.Cleanup(func() {
		release()
		_ = opener.Close()
	})

	openCtx, cancelOpen := context.WithTimeout(context.Background(), issue121QC3ContainerStartWait)
	defer cancelOpen()
	oldSess, err := opener.Open(openCtx, runtime.SessionConfig{SessionID: "epoch-tcp"})
	require.NoError(t, err)
	oldPluginPID := issue121QC3FindPluginPID(t, podmanBin, containerName)

	attemptCtx, cancelAttempt := context.WithCancel(context.Background())
	attemptDone := make(chan error, 1)
	go func() { attemptDone <- opener.Relaunch(attemptCtx) }()
	select {
	case <-shutdownEntered:
	case <-time.After(10 * time.Second):
		t.Fatal("old plugin controller Shutdown was never entered")
	}
	cancelAttempt()
	start := time.Now()
	select {
	case cancelErr := <-attemptDone:
		require.ErrorIs(t, cancelErr, context.Canceled)
		require.Less(t, time.Since(start), time.Second, "Relaunch must honor cancellation while shared-epoch shutdown is blocked")
	case <-time.After(time.Second):
		t.Fatal("Relaunch stayed blocked on old shared-epoch plugin shutdown after cancellation")
	}

	launchCtx, cancelLaunch := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelLaunch()
	require.NoError(t, opener.Relaunch(launchCtx), "replacement must bind the fixed role port while old shutdown is still blocked")

	newPluginPID := issue121QC3FindPluginPID(t, podmanBin, containerName)
	require.NotEqual(t, oldPluginPID, newPluginPID, "replacement must own the fixed role port")
	fresh, err := opener.Open(launchCtx, runtime.SessionConfig{SessionID: "epoch-tcp-after"})
	require.NoError(t, err)
	require.NoError(t, fresh.Resume(launchCtx))
	runCtx, cancelRun := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelRun()
	summary, err := fresh.RunTurn(runCtx, "hello", func(runtime.Event) {})
	require.NoError(t, err)
	require.NotEmpty(t, summary.FinalContent)

	oldResumeCtx, cancelOldResume := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelOldResume()
	require.Error(t, oldSess.Resume(oldResumeCtx), "old shared-epoch listener must not remain live after forced replacement")

	release()
	require.NotEmpty(t, opener.ContainerID(), "shared epoch container name stays available after replacement")
}

type issue121QC3CancelSession struct {
	id            string
	turns         atomic.Int32
	abortObserved chan struct{}
	abortOnce     sync.Once
	turnExited    chan struct{}
	turnExitOnce  sync.Once
}

func newIssue121QC3CancelSession(id string) *issue121QC3CancelSession {
	return &issue121QC3CancelSession{
		id:            id,
		abortObserved: make(chan struct{}),
		turnExited:    make(chan struct{}),
	}
}

func (s *issue121QC3CancelSession) ID() string { return s.id }

func (s *issue121QC3CancelSession) RunTurn(ctx context.Context, _ string, _ func(runtime.Event)) (runtime.TurnSummary, error) {
	if s.turns.Add(1) == 1 {
		<-ctx.Done()
		s.turnExitOnce.Do(func() { close(s.turnExited) })
		return runtime.TurnSummary{}, ctx.Err()
	}
	return runtime.TurnSummary{FinalContent: "resumed"}, nil
}

func (s *issue121QC3CancelSession) Abort(context.Context) error {
	s.abortOnce.Do(func() { close(s.abortObserved) })
	return nil
}

func (s *issue121QC3CancelSession) Resume(context.Context) error { return nil }

func (s *issue121QC3CancelSession) ReadMCPResource(context.Context, string, string) ([]runtime.MCPResourceContent, error) {
	return nil, nil
}

func (s *issue121QC3CancelSession) Close(context.Context) error { return nil }

func testIssue121QC013WarningCancellation(t *testing.T, blockedWarningText string) {
	sess := newIssue121QC3CancelSession("qc3-warning-pin")
	executor, err := NewRetryExecutor(provider.RetryPolicy{LifecycleRetries: 2, Interval: time.Millisecond})
	require.NoError(t, err)

	warnEntered := make(chan struct{}, 1)
	releaseWarn := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseWarn) }) }
	t.Cleanup(release)
	onEvent := func(ev runtime.Event) {
		if ev.Kind == runtime.EventSessionWarning && strings.Contains(ev.Text, blockedWarningText) {
			select {
			case warnEntered <- struct{}{}:
			default:
			}
			<-releaseWarn
		}
	}

	parentCtx, cancelParent := context.WithCancel(context.Background())
	defer cancelParent()
	runDone := make(chan error, 1)
	go func() {
		_, runErr := executor.RunTurnWithRetryAndWatchdog(parentCtx, sess, "hello", WatchdogTurnOptions{
			StallTimeout:     25 * time.Millisecond,
			CheckInterval:    5 * time.Millisecond,
			AbortGracePeriod: 75 * time.Millisecond,
			OnEvent:          onEvent,
		})
		runDone <- runErr
	}()

	select {
	case <-warnEntered:
	case <-time.After(3 * time.Second):
		t.Fatalf("warning %q never entered sink", blockedWarningText)
	}
	select {
	case <-sess.abortObserved:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("stall watchdog Abort was not signaled while warning sink was blocked")
	}
	select {
	case <-sess.turnExited:
	case <-time.After(2 * time.Second):
		t.Fatal("stalled turn did not exit after abort grace period")
	}

	cancelStart := time.Now()
	cancelParent()
	select {
	case runErr := <-runDone:
		require.ErrorIs(t, runErr, context.Canceled)
		require.Less(t, time.Since(cancelStart), 300*time.Millisecond,
			"blocked warning sink must not pin parent cancellation")
	case <-time.After(300 * time.Millisecond):
		t.Fatal("RunTurnWithRetryAndWatchdog stayed blocked after parent cancellation with blocked warning sink")
	}
}

func testIssue121QC014CloseRejectsLateOpen(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("host plugin Unix socket lifecycle applies to Unix hosts")
	}
	pluginBin := buildIssue121LoopbackPlugin(t)
	t.Setenv("TMPDIR", t.TempDir()) //nolint:tmgocheck // POSIX UDS socket watchdog test redirects os.TempDir via TMPDIR
	opener, err := runtime.NewHostSubprocessOpener(
		pluginBin,
		t.TempDir(),
		os.Environ(),
		runtime.OpenerOptions{StartTimeout: 15 * time.Second},
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = opener.Close() })

	_, err = opener.Open(context.Background(), runtime.SessionConfig{SessionID: "before-close"})
	require.NoError(t, err)
	oldPID := opener.ContainerID()
	require.NotEmpty(t, oldPID)
	require.NoError(t, opener.Close())
	require.Empty(t, opener.ContainerID())

	lateCtx, cancelLate := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelLate()
	lateSess, err := opener.Open(lateCtx, runtime.SessionConfig{SessionID: "late-open"})
	require.Error(t, err, "late Open after explicit Close must not implicitly start a new child")
	require.Nil(t, lateSess)
	require.Empty(t, opener.ContainerID(), "late Open must not publish a child process")

	relaunchCtx, cancelRelaunch := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancelRelaunch()
	require.NoError(t, opener.Relaunch(relaunchCtx), "explicit Relaunch remains supported after Close")
	fresh, err := opener.Open(relaunchCtx, runtime.SessionConfig{SessionID: "after-explicit-relaunch"})
	require.NoError(t, err)
	require.Equal(t, "after-explicit-relaunch", fresh.ID())
	require.NotEmpty(t, opener.ContainerID())
	require.NotEqual(t, oldPID, opener.ContainerID())
	require.NoError(t, fresh.Resume(relaunchCtx))
}
