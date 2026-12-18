package daprhost

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

// TestMain doubles as a real child-process fixture so Manager supervision tests exercise
// actual OS processes, real log files, and real gRPC/HTTP listeners without mocks.
func TestMain(m *testing.M) {
	if os.Getenv("SOFA_DAPRHOST_FAKE_CHILD") == "1" {
		os.Exit(runFakeChildProcess(os.Args[1:]))
	}
	os.Exit(m.Run())
}

func TestManager_PersistsChildLogsAndClosesHandlesOnStop(t *testing.T) {
	stateDir := t.TempDir()
	exe := testExecutable(t)
	t.Setenv("SOFA_DAPRHOST_FAKE_CHILD", "1")
	t.Setenv("SOFA_DAPRHOST_FAKE_DAPRD_OUTPUT", "daprd-stdout-marker\n")
	t.Setenv("SOFA_DAPRHOST_FAKE_DAPRD_ERR", "daprd-stderr-marker\n")
	t.Setenv("SOFA_DAPRHOST_FAKE_SCHED_OUTPUT", "scheduler-stdout-marker\n")
	t.Setenv("SOFA_DAPRHOST_FAKE_SCHED_ERR", "scheduler-stderr-marker\n")

	mgr := newFakeManager(t, stateDir, exe)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	client, err := mgr.Start(ctx)
	require.NoError(t, err)
	require.NotNil(t, client)

	daprdLog := filepath.Join(stateDir, "daprd.log")
	schedulerLog := filepath.Join(stateDir, "scheduler.log")
	require.Eventually(t, func() bool {
		daprdBytes, daprdErr := os.ReadFile(daprdLog)
		schedBytes, schedErr := os.ReadFile(schedulerLog)
		return daprdErr == nil && schedErr == nil &&
			strings.Contains(string(daprdBytes), "daprd-stdout-marker") &&
			strings.Contains(string(daprdBytes), "daprd-stderr-marker") &&
			strings.Contains(string(schedBytes), "scheduler-stdout-marker") &&
			strings.Contains(string(schedBytes), "scheduler-stderr-marker")
	}, 5*time.Second, 20*time.Millisecond)
	assertRestrictedKeyPermissions(t, daprdLog)
	assertRestrictedKeyPermissions(t, schedulerLog)

	daprdHandle := mgr.daprdProc.logFile
	schedHandle := mgr.schedProc.logFile
	require.NotNil(t, daprdHandle)
	require.NotNil(t, schedHandle)

	shutCtx, shutCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutCancel()
	require.NoError(t, mgr.Stop(shutCtx))
	require.NoError(t, mgr.Stop(shutCtx), "Stop must be idempotent")

	_, err = daprdHandle.Write([]byte("after-stop"))
	require.ErrorIs(t, err, os.ErrClosed, "daprd log handle must be closed on Stop")
	_, err = schedHandle.Write([]byte("after-stop"))
	require.ErrorIs(t, err, os.ErrClosed, "scheduler log handle must be closed on Stop")

	select {
	case watchErr := <-mgr.Watch():
		t.Fatalf("intentional Stop must not emit on Watch: %v", watchErr)
	case <-time.After(150 * time.Millisecond):
	}
}

func TestManager_RerunAppendsLogsAndClearsStaleWatch(t *testing.T) {
	stateDir := t.TempDir()
	exe := testExecutable(t)
	t.Setenv("SOFA_DAPRHOST_FAKE_CHILD", "1")
	t.Setenv("SOFA_DAPRHOST_FAKE_DAPRD_OUTPUT", "run-one-marker\n")
	t.Setenv("SOFA_DAPRHOST_FAKE_SCHED_OUTPUT", "sched-run-marker\n")

	mgr := newFakeManager(t, stateDir, exe)
	ctx1, cancel1 := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel1()

	_, err := mgr.Start(ctx1)
	require.NoError(t, err)

	// Kill run one's daprd to generate an unexpected-exit Watch error and verify its shape.
	require.NoError(t, mgr.daprdProc.cmd.Process.Kill())
	select {
	case watchErr := <-mgr.Watch():
		require.Error(t, watchErr)
		assert.Contains(t, watchErr.Error(), "daprd")
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for run-one unexpected exit")
	}

	shutCtx, shutCancel := context.WithTimeout(context.Background(), 10*time.Second)
	require.NoError(t, mgr.Stop(shutCtx))
	shutCancel()

	// Leave run two's unexpected-exit Watch error unconsumed, then Stop and start run three.
	// Start's fresh epoch must clear the stale buffered error.
	t.Setenv("SOFA_DAPRHOST_FAKE_DAPRD_OUTPUT", "run-two-marker\n")
	ctx2, cancel2 := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel2()
	_, err = mgr.Start(ctx2)
	require.NoError(t, err)
	require.NoError(t, mgr.daprdProc.cmd.Process.Kill())
	<-mgr.daprdProc.done
	time.Sleep(100 * time.Millisecond)
	require.NoError(t, mgr.Stop(shutCtx))

	t.Setenv("SOFA_DAPRHOST_FAKE_DAPRD_OUTPUT", "run-three-marker\n")
	ctx3, cancel3 := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel3()
	_, err = mgr.Start(ctx3)
	require.NoError(t, err)

	select {
	case staleErr := <-mgr.Watch():
		t.Fatalf("fresh Start replayed a stale Watch error: %v", staleErr)
	case <-time.After(150 * time.Millisecond):
	}

	logBytes, err := os.ReadFile(filepath.Join(stateDir, "daprd.log"))
	require.NoError(t, err)
	logText := string(logBytes)
	assert.Contains(t, logText, "run-one-marker")
	assert.Contains(t, logText, "run-two-marker")
	assert.Contains(t, logText, "run-three-marker")
	schedulerLog, readErr := os.ReadFile(filepath.Join(stateDir, "scheduler.log"))
	require.NoError(t, readErr)
	assert.GreaterOrEqual(t, strings.Count(string(schedulerLog), "sched-run-marker"), 3, "scheduler log must append across reruns")

	require.NoError(t, mgr.Stop(shutCtx))
	select {
	case watchErr := <-mgr.Watch():
		t.Fatalf("intentional Stop on rerun must not emit: %v", watchErr)
	case <-time.After(150 * time.Millisecond):
	}
}

func TestManager_UnexpectedDaprdExitReportsExitCodeAndBoundedTail(t *testing.T) {
	stateDir := t.TempDir()
	exe := testExecutable(t)
	trigger := filepath.Join(t.TempDir(), "daprd-exit")
	t.Setenv("SOFA_DAPRHOST_FAKE_CHILD", "1")
	t.Setenv("SOFA_DAPRHOST_FAKE_DAPRD_OUTPUT_BYTES", strconv.Itoa(maxOutputBufferBytes))
	t.Setenv("SOFA_DAPRHOST_FAKE_DAPRD_EXIT_TRIGGER", trigger)
	t.Setenv("SOFA_DAPRHOST_FAKE_DAPRD_EXIT_TEXT", "daprd-terminal-failure-detail")

	mgr := newFakeManager(t, stateDir, exe)
	watch := mgr.Watch()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_, err := mgr.Start(ctx)
	require.NoError(t, err)
	defer func() {
		shutCtx, shutCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer shutCancel()
		_ = mgr.Stop(shutCtx)
	}()

	select {
	case watchErr := <-watch:
		t.Fatalf("Watch fired before child exit: %v", watchErr)
	case <-time.After(150 * time.Millisecond):
	}

	require.NoError(t, os.WriteFile(trigger, []byte("exit"), 0o600))

	var watchErr error
	select {
	case watchErr = <-watch:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for unexpected daprd exit")
	}
	require.Error(t, watchErr)
	msg := watchErr.Error()
	assert.Contains(t, msg, "daprd exited unexpectedly")
	assert.Contains(t, msg, "exit code 42")
	assert.Contains(t, msg, "daprd-terminal-failure-detail")
	assert.Contains(t, msg, filepath.Join(stateDir, "daprd.log"))
	assert.Contains(t, msg, "-TAIL-MARKER")
	assert.NotContains(t, msg, "HEAD-MARKER-", "tail must be bounded to maxOutputBufferBytes")
	assert.Nil(t, mgr.daprdProc.logFile, "unexpected exit must close the child log handle")

	fullLog, readErr := os.ReadFile(filepath.Join(stateDir, "daprd.log"))
	require.NoError(t, readErr)
	assert.Greater(t, len(fullLog), maxOutputBufferBytes, "all child output must persist to disk beyond the bounded tail")
	assert.Contains(t, string(fullLog), "HEAD-MARKER-")
	assert.Contains(t, string(fullLog), "-TAIL-MARKER")

	select {
	case extra := <-watch:
		t.Fatalf("Watch emitted more than once for one unexpected exit: %v", extra)
	case <-time.After(150 * time.Millisecond):
	}
}

func TestManager_UnexpectedSchedulerExitReportsScheduler(t *testing.T) {
	stateDir := t.TempDir()
	exe := testExecutable(t)
	trigger := filepath.Join(t.TempDir(), "scheduler-exit")
	t.Setenv("SOFA_DAPRHOST_FAKE_CHILD", "1")
	t.Setenv("SOFA_DAPRHOST_FAKE_SCHED_OUTPUT", "scheduler-boot-marker\n")
	t.Setenv("SOFA_DAPRHOST_FAKE_SCHED_EXIT_TRIGGER", trigger)
	t.Setenv("SOFA_DAPRHOST_FAKE_SCHED_EXIT_TEXT", "scheduler-terminal-tail")

	mgr := newFakeManager(t, stateDir, exe)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_, err := mgr.Start(ctx)
	require.NoError(t, err)
	defer func() {
		shutCtx, shutCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer shutCancel()
		_ = mgr.Stop(shutCtx)
	}()

	require.NoError(t, os.WriteFile(trigger, []byte("exit"), 0o600))
	var watchErr error
	select {
	case watchErr = <-mgr.Watch():
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for unexpected scheduler exit")
	}
	require.Error(t, watchErr)
	assert.Contains(t, watchErr.Error(), "scheduler exited unexpectedly")
	assert.Contains(t, watchErr.Error(), "exit code 23")
	assert.Contains(t, watchErr.Error(), "scheduler-terminal-tail")
	assert.Contains(t, watchErr.Error(), filepath.Join(stateDir, "scheduler.log"))
}

func TestManager_StartFailureCapturesOutputAndDoesNotEmitWatch(t *testing.T) {
	for _, tc := range []struct {
		name       string
		env        map[string]string
		wantMarker string
	}{
		{
			name: "daprd exits during startup",
			env: map[string]string{
				"SOFA_DAPRHOST_FAKE_DAPRD_FAIL":      "1",
				"SOFA_DAPRHOST_FAKE_DAPRD_FAIL_TEXT": "daprd-boot-failure-marker",
			},
			wantMarker: "daprd-boot-failure-marker",
		},
		{
			name: "scheduler exits during startup",
			env: map[string]string{
				"SOFA_DAPRHOST_FAKE_SCHED_FAIL":      "1",
				"SOFA_DAPRHOST_FAKE_SCHED_FAIL_TEXT": "scheduler-boot-failure-marker",
			},
			wantMarker: "scheduler-boot-failure-marker",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stateDir := t.TempDir()
			exe := testExecutable(t)
			t.Setenv("SOFA_DAPRHOST_FAKE_CHILD", "1")
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			mgr := newFakeManager(t, stateDir, exe)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			_, err := mgr.Start(ctx)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "output:")
			assert.Contains(t, err.Error(), tc.wantMarker)
			assert.Nil(t, mgr.Client())

			select {
			case watchErr := <-mgr.Watch():
				t.Fatalf("failed Start must not emit on Watch: %v", watchErr)
			case <-time.After(150 * time.Millisecond):
			}
			require.NoError(t, mgr.Stop(context.Background()))
		})
	}
}

func TestManager_StartFailsWhenLogPathIsDirectory(t *testing.T) {
	stateDir := t.TempDir()
	exe := testExecutable(t)
	t.Setenv("SOFA_DAPRHOST_FAKE_CHILD", "1")
	require.NoError(t, os.MkdirAll(filepath.Join(stateDir, "daprd.log"), 0o700))

	mgr := newFakeManager(t, stateDir, exe)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := mgr.Start(ctx)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "daprd log")
	assert.Nil(t, mgr.schedProc, "rollback must stop the already-started scheduler")
	assert.False(t, mgr.started)
	require.NoError(t, mgr.Stop(context.Background()))
}

func TestTailLogFile_BoundedAndFallsBackWhenCurrentRunIsEmpty(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "child.log")

	assert.Empty(t, tailLogFile(filepath.Join(dir, "missing.log"), 0, 32))

	require.NoError(t, os.WriteFile(path, []byte("0123456789"), 0o600))
	assert.Equal(t, "0123456789", tailLogFile(path, 0, 32))
	assert.Equal(t, "56789", tailLogFile(path, 5, 32))
	// When the current run wrote nothing (startOffset == size), fall back to the whole-file tail
	// so post-mortem startup failures still show the previous run's tail.
	assert.Equal(t, "0123456789", tailLogFile(path, 10, 32))
	assert.Equal(t, "89", tailLogFile(path, 10, 2))
	// If the file shrank (truncated externally), offset beyond EOF falls back to whole-file tail.
	assert.Equal(t, "6789", tailLogFile(path, 50, 4))
	// Large current-run output is capped to the last maxBytes.
	require.NoError(t, os.WriteFile(path, []byte("head-"+strings.Repeat("x", 100)+"-tail"), 0o600))
	tail := tailLogFile(path, 0, 32)
	assert.Len(t, tail, 32)
	assert.True(t, strings.HasSuffix(tail, "-tail"))
}

func newFakeManager(t *testing.T, stateDir, exe string) *Manager {
	t.Helper()
	mgr, err := NewManager(Options{
		StateDir:     stateDir,
		AppID:        "sofa-daprhost-test",
		AppPort:      0,
		DaprdBin:     exe,
		SchedulerBin: exe,
	})
	require.NoError(t, err)
	mgr.readinessTimeout = 5 * time.Second
	return mgr
}

func testExecutable(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	require.NoError(t, err)
	return exe
}

func runFakeChildProcess(args []string) int {
	isScheduler := false
	var healthzPort, daprHTTPPort, daprGRPCPort int
	for _, arg := range args {
		switch {
		case arg == "--etcd-embed=true":
			isScheduler = true
		case strings.HasPrefix(arg, "--healthz-port="):
			healthzPort, _ = strconv.Atoi(strings.TrimPrefix(arg, "--healthz-port="))
		case strings.HasPrefix(arg, "--dapr-http-port="):
			daprHTTPPort, _ = strconv.Atoi(strings.TrimPrefix(arg, "--dapr-http-port="))
		case strings.HasPrefix(arg, "--dapr-grpc-port="):
			daprGRPCPort, _ = strconv.Atoi(strings.TrimPrefix(arg, "--dapr-grpc-port="))
		}
	}
	if isScheduler {
		return runFakeScheduler(healthzPort)
	}
	return runFakeDaprd(daprHTTPPort, daprGRPCPort)
}

func runFakeScheduler(healthzPort int) int {
	writeFakeChildOutput("SCHED")
	if os.Getenv("SOFA_DAPRHOST_FAKE_SCHED_FAIL") == "1" {
		fmt.Fprint(os.Stderr, os.Getenv("SOFA_DAPRHOST_FAKE_SCHED_FAIL_TEXT"))
		return 11
	}
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", healthzPort))
	if err != nil {
		fmt.Fprintf(os.Stderr, "fake scheduler listen: %v\n", err)
		return 12
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})}
	go func() { _ = srv.Serve(ln) }()
	defer func() { _ = srv.Close() }()

	waitForTrigger(os.Getenv("SOFA_DAPRHOST_FAKE_SCHED_EXIT_TRIGGER"))
	if text := os.Getenv("SOFA_DAPRHOST_FAKE_SCHED_EXIT_TEXT"); text != "" {
		fmt.Fprint(os.Stderr, text)
	}
	return 23
}

func runFakeDaprd(httpPort, grpcPort int) int {
	writeFakeChildOutput("DAPRD")
	if os.Getenv("SOFA_DAPRHOST_FAKE_DAPRD_FAIL") == "1" {
		fmt.Fprint(os.Stderr, os.Getenv("SOFA_DAPRHOST_FAKE_DAPRD_FAIL_TEXT"))
		return 7
	}
	grpcLis, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", grpcPort))
	if err != nil {
		fmt.Fprintf(os.Stderr, "fake daprd grpc listen: %v\n", err)
		return 8
	}
	grpcSrv := grpc.NewServer()
	go func() { _ = grpcSrv.Serve(grpcLis) }()
	defer grpcSrv.Stop()

	httpLis, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", httpPort))
	if err != nil {
		fmt.Fprintf(os.Stderr, "fake daprd http listen: %v\n", err)
		return 9
	}
	httpSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})}
	go func() { _ = httpSrv.Serve(httpLis) }()
	defer func() { _ = httpSrv.Close() }()

	waitForTrigger(os.Getenv("SOFA_DAPRHOST_FAKE_DAPRD_EXIT_TRIGGER"))
	if text := os.Getenv("SOFA_DAPRHOST_FAKE_DAPRD_EXIT_TEXT"); text != "" {
		fmt.Fprint(os.Stderr, text)
	}
	return 42
}

func writeFakeChildOutput(role string) {
	if out := os.Getenv("SOFA_DAPRHOST_FAKE_" + role + "_OUTPUT"); out != "" {
		_, _ = fmt.Fprint(os.Stdout, out)
	}
	if rawBytes := os.Getenv("SOFA_DAPRHOST_FAKE_" + role + "_OUTPUT_BYTES"); rawBytes != "" {
		n, _ := strconv.Atoi(rawBytes)
		if n < 0 {
			n = 0
		}
		_, _ = fmt.Fprint(os.Stdout, "HEAD-MARKER-"+strings.Repeat("A", n)+"-TAIL-MARKER")
	}
	if errOut := os.Getenv("SOFA_DAPRHOST_FAKE_" + role + "_ERR"); errOut != "" {
		fmt.Fprint(os.Stderr, errOut)
	}
}

func waitForTrigger(trigger string) {
	for {
		if trigger != "" {
			if _, err := os.Stat(trigger); err == nil {
				return
			}
			time.Sleep(10 * time.Millisecond)
			continue
		}
		time.Sleep(time.Second)
	}
}
