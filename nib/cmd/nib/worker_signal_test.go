//go:build unix

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	pb "github.com/dapr/dapr/pkg/proto/runtime/v1"
	"github.com/dapr/go-sdk/service/common"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/stats"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/daprhost"
	checkpointfailover "github.com/lonegunmanb/sofa/nib/examples/checkpoint_failover"
	"github.com/lonegunmanb/sofa/nib/model"
	nibexecutorv1 "github.com/lonegunmanb/sofa/nib/pkg/nibexecutor/v1"
	"github.com/lonegunmanb/sofa/nib/worker"
	processexecutor "github.com/lonegunmanb/sofa/nib/worker/executor/process"
)

const (
	signalTestRole    = "NIB_TEST_267_ROLE"
	signalTestRPC     = "NIB_TEST_267_RPC"
	signalTestPID     = "NIB_TEST_267_PID"
	signalTestProcess = "slice-267-worker"
	signalTestApp     = "nib-worker-" + signalTestProcess
	signalTestToken   = "fixture-only-app-token"
	signalTestTimeout = 8 * time.Second
)

var signalTestTask = registry.ShutdownTaskRef{
	TaskID: "in-flight-task", Generation: 7, Attempt: 3, LeaseID: "lease-267", LeaseKey: "lease-key-267",
}

// The worker subprocess uses the same runMain as the nib executable. The managed
// sidecar subprocess provides readiness and relays Dapr RPCs to the test.
func TestMain(m *testing.M) {
	switch {
	case len(os.Args) > 1 && os.Args[1] == "--mode=standalone" && os.Getenv(signalTestRole) == "worker":
		if err := runSignalTestSidecar(os.Args[1:]); err != nil {
			_, _ = fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		os.Exit(0)
	case os.Getenv(signalTestRole) == "worker":
		os.Exit(runMain(os.Args[1:], os.Stdout, os.Stderr))
	case os.Getenv(signalTestRole) == "external-worker":
		code := runMain(os.Args[1:], os.Stdout, os.Stderr)
		// Keep the process alive after runMain returns so process exit cannot
		// be the reason the external Dapr connection closes.
		_, _ = io.Copy(io.Discard, os.Stdin)
		os.Exit(code)
	case filepath.Base(os.Args[0]) == signalTestPausePlugin && os.Getenv("NIB_EXECUTOR_ENDPOINT") != "":
		if err := runSignalTestPausePlugin(); err != nil {
			_, _ = fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		os.Exit(0)
	default:
		os.Exit(m.Run())
	}
}

func TestWorkerSignal_Adversarial(t *testing.T) {
	for _, tc := range []struct {
		name          string
		first, second os.Signal
		crash         bool
	}{
		{name: "SIGINT_drains_and_stops_in_order", first: os.Interrupt},
		{name: "SIGTERM_drains_and_stops_in_order", first: syscall.SIGTERM},
		{name: "SIGINT_then_SIGTERM_forces_exit", first: os.Interrupt, second: syscall.SIGTERM},
		{name: "SIGTERM_then_SIGINT_forces_exit", first: syscall.SIGTERM, second: os.Interrupt},
		{name: "second_SIGINT_forces_exit", first: os.Interrupt, second: os.Interrupt},
		{name: "second_SIGTERM_forces_exit", first: syscall.SIGTERM, second: syscall.SIGTERM},
		{name: "daprd_crash_interrupts_drain", first: os.Interrupt, crash: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := startSignalWorker(t)
			f.startTask(t)
			require.NoError(t, f.cmd.Process.Signal(tc.first))
			first := f.waitForFirstSignal(t)
			require.NotNil(t, first, "first signal must publish shutdown_requested")
			f.assertDraining(t, first)
			switch {
			case tc.second != nil:
				require.NoError(t, f.cmd.Process.Signal(tc.second))
				f.assertAborted(t, false)
			case tc.crash:
				require.NoError(t, f.sidecar.Kill())
				f.assertAborted(t, true)
			default:
				f.finishCleanly(t, first.event.EventID)
			}
		})
	}
}

// Keep the fixture's success path executable on the pre-slice baseline.
func TestWorkerSignal_ProductionFixtureCompletesTask(t *testing.T) {
	f := startSignalWorker(t)
	f.startTask(t)
	close(f.rpc.releaseCheckpoint)
	f.assertTaskCompleted(t)
	close(f.rpc.releaseCompleted)
	require.NoError(t, f.cmd.Process.Signal(os.Interrupt))
	require.NoError(t, f.waitForExit(t))
}

func TestWorkerSignal_CooperativePauseDuringDrain(t *testing.T) {
	f := startSignalWorkerWith(t, signalWorkerOptions{pausePlugin: true})
	f.startPauseTask(t)
	require.NoError(t, f.cmd.Process.Signal(os.Interrupt))
	first := f.waitForFirstSignal(t)
	require.NotNil(t, first, "first signal must publish shutdown_requested")
	f.assertDraining(t, first)
	f.pauseActiveTask(t)
	completed := takeSignalTestValue(t, f.rpc.completed, "shutdown_completed after cooperative pause")
	assertSignalTestPublication(t, completed, registry.WorkerEventShutdownCompleted)
	require.NotEqual(t, first.event.EventID, completed.event.EventID)
	close(f.rpc.releaseCompleted)
	require.True(t, takeSignalTestValue(t, f.rpc.shutdown, "daprd Shutdown RPC after cooperative pause"))
	require.NoError(t, f.waitForExit(t))
	require.Zero(t, f.rpc.taskCompletions.Load(), "paused task must not send CompleteTask")
	require.Empty(t, f.rpc.completed, "handoff must publish exactly one shutdown_completed")
}

func TestWorkerSignal_PauseFixtureHandsOff(t *testing.T) {
	f := startSignalWorkerWith(t, signalWorkerOptions{pausePlugin: true})
	f.startPauseTask(t)
	f.pauseActiveTask(t)
	require.Zero(t, f.rpc.taskCompletions.Load())
	close(f.rpc.releaseCompleted)
	require.NoError(t, f.cmd.Process.Signal(os.Interrupt))
	require.NoError(t, f.waitForExit(t))
}

func (f *signalWorkerFixture) startPauseTask(t *testing.T) {
	t.Helper()
	req := signalTestStartRequest()
	req.Spec.Executor = signalTestPausePlugin
	req.Spec.Payload = nil
	f.startTaskWith(t, req)
}

func (f *signalWorkerFixture) pauseActiveTask(t *testing.T) {
	t.Helper()
	ref := signalTestTask
	raw, err := json.Marshal(worker.ControlTaskReq{ProcessID: signalTestProcess, TaskID: ref.TaskID,
		Generation: ref.Generation, Attempt: ref.Attempt, LeaseID: ref.LeaseID})
	require.NoError(t, err)
	conn, reader := f.holdCallbackRequest(t, "/pause_task", len(raw))
	_, err = conn.Write(raw)
	require.NoError(t, err)
	close(f.rpc.releaseCheckpoint)
	cp := takeSignalTestValue(t, f.rpc.checkpoint, "checkpoint saved after executor observes pause")
	require.Equal(t, ref.TaskID, cp.TaskID)
	require.Equal(t, ref.Generation, cp.Generation)
	require.Equal(t, ref.Attempt, cp.Attempt)
	require.Equal(t, ref.LeaseID, cp.LeaseID)
	require.EqualValues(t, 2, cp.CheckpointSeq)
	require.NotEmpty(t, cp.BlobKey)
	require.Empty(t, f.rpc.completed, "drain completed before the pause checkpoint was acknowledged")
	require.Zero(t, f.rpc.taskCompletions.Load())
	close(f.rpc.releasePauseCheckpoint)
	code, body, err := readSignalTestCallback(reader)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, code, string(body))
	var reply worker.ControlTaskResp
	require.NoError(t, json.Unmarshal(body, &reply))
	require.Equal(t, worker.ControlTaskResp{Accepted: true, Found: true, ProcessID: signalTestProcess}, reply)
}

func TestWorkerSignal_SecondSignalCancelsFirstPublication(t *testing.T) {
	f := startSignalWorkerWith(t, signalWorkerOptions{gateRequested: true})
	f.startTask(t)
	require.NoError(t, f.cmd.Process.Signal(os.Interrupt))
	first := f.waitForFirstSignal(t)
	require.NotNil(t, first, "first signal must publish shutdown_requested")
	assertSignalTestPublication(t, *first, registry.WorkerEventShutdownRequested)
	require.Empty(t, f.rpc.requestedCanceled)
	// Both the task checkpoint and the first publication are still in flight.
	require.NoError(t, f.cmd.Process.Signal(syscall.SIGTERM))
	f.assertAborted(t, false)
	takeSignalTestValue(t, f.rpc.requestedCanceled, "first shutdown_requested RPC cancellation")
	require.EqualValues(t, 1, f.rpc.requestAttempts.Load())
}

func TestWorkerSignal_ExternalTeardownEndsCallbackBeforeClient(t *testing.T) {
	f := startSignalWorkerWith(t, signalWorkerOptions{external: true})
	f.startTask(t)
	require.EqualValues(t, 1, f.rpc.connections.started.Load())
	require.NoError(t, f.cmd.Process.Signal(syscall.SIGTERM))
	first := f.waitForFirstSignal(t)
	require.NotNil(t, first, "first signal must publish shutdown_requested")
	f.assertDraining(t, first)
	close(f.rpc.releaseCheckpoint)
	f.assertTaskCompleted(t)
	completed := takeSignalTestValue(t, f.rpc.completed, "external worker shutdown_completed")
	assertSignalTestPublication(t, completed, registry.WorkerEventShutdownCompleted)
	conn, reader := f.holdCallbackRequest(t, "/ping", len(`{}`))
	close(f.rpc.releaseCompleted)
	require.Eventually(t, func() bool { return !signalTestListening(f.addr) }, 3*time.Second, 10*time.Millisecond,
		"external callback listener must close after the completion event is acknowledged")
	// Allow for delivery of the asynchronous server-side ConnEnd notification
	// while the held HTTP handler still prevents callback shutdown.
	select {
	case <-f.rpc.connections.ended:
		t.Fatal("external Dapr client closed with an in-flight callback")
	case <-time.After(150 * time.Millisecond):
	}
	assertSignalTestCallbackStopping(t, conn, reader)
	takeSignalTestValue(t, f.rpc.connections.ended, "external Dapr client connection close")
	require.NoError(t, f.stopExitHold.Close())
	require.NoError(t, f.waitForExit(t))
	require.Empty(t, f.rpc.shutdown, "an external sidecar must not receive Shutdown")
	require.Empty(t, f.rpc.completed, "external worker must publish exactly one completion")
}

type signalWorkerFixture struct {
	cmd          *exec.Cmd
	sidecar      *os.Process
	exit         chan struct{}
	waitErr      error
	logPath      string
	addr         string
	rpc          *signalTestDapr
	stopExitHold io.WriteCloser
}

type signalWorkerOptions struct {
	external, gateRequested, pausePlugin bool
}

func startSignalWorker(t *testing.T) *signalWorkerFixture {
	t.Helper()
	return startSignalWorkerWith(t, signalWorkerOptions{})
}

func startSignalWorkerWith(t *testing.T, opts signalWorkerOptions) *signalWorkerFixture {
	t.Helper()
	dir := t.TempDir()
	pidPath := filepath.Join(dir, "sidecar.pid")
	addr, err := ensureConcreteAddr("127.0.0.1:0")
	require.NoError(t, err)
	rpc, rpcAddr := startSignalTestDapr(t, addr, opts.gateRequested)
	exe, err := os.Executable()
	require.NoError(t, err)
	log, err := os.Create(filepath.Join(dir, "worker.log"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = log.Close() })
	cmd := signalTestWorkerCommand(t, opts, exe, addr, dir, rpcAddr, pidPath)
	cmd.Stdout, cmd.Stderr = log, log
	f := &signalWorkerFixture{cmd: cmd, exit: make(chan struct{}), logPath: log.Name(), addr: addr, rpc: rpc}
	if opts.external {
		f.stopExitHold, err = cmd.StdinPipe()
		require.NoError(t, err)
		t.Cleanup(func() { _ = f.stopExitHold.Close() })
	}
	require.NoError(t, cmd.Start())
	go func() { f.waitErr = cmd.Wait(); close(f.exit) }()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		select {
		case <-f.exit:
		case <-time.After(signalTestTimeout):
			t.Error("worker subprocess did not exit after cleanup")
		}
		sidecar := f.sidecar
		if sidecar == nil && !opts.external {
			sidecar, _ = signalTestProcessFromFile(pidPath)
		}
		if sidecar != nil {
			_ = sidecar.Kill()
			_ = sidecar.Release()
		}
		if opts.pausePlugin {
			if plugin, err := signalTestProcessFromFile(filepath.Join(dir, signalTestPausePlugin+".pid")); err == nil {
				_ = plugin.Kill()
				_ = plugin.Release()
			}
		}
	})
	require.Eventually(t, func() bool { return rpc.heartbeats.Load() > 0 }, signalTestTimeout, 10*time.Millisecond,
		"worker never registered and sent a heartbeat")
	if !opts.external {
		f.sidecar, err = signalTestProcessFromFile(pidPath)
		require.NoError(t, err)
	}
	return f
}

func signalTestWorkerCommand(t *testing.T, opts signalWorkerOptions, exe, addr, dir, rpcAddr, pidPath string) *exec.Cmd {
	t.Helper()
	role, port := "worker", ""
	if opts.external {
		role = "external-worker"
		var err error
		_, port, err = net.SplitHostPort(rpcAddr)
		require.NoError(t, err)
	}
	args := []string{"worker", "--id=" + signalTestProcess, "--listen=" + addr, "--state-dir=" + dir,
		"--external-scheduler=127.0.0.1:1", "--daprd-bin=" + exe, "--dapr-grpc-port=" + port,
		"--heartbeat-interval=20ms", "--max-concurrency=2", "--app-api-token=" + signalTestToken}
	if opts.pausePlugin {
		pluginPath := filepath.Join(dir, signalTestPausePlugin)
		require.NoError(t, os.Symlink(exe, pluginPath))
		args = append(args, "--executor-plugin="+pluginPath)
	}
	cmd := exec.Command(exe, args...)
	cmd.Env = append(cmd.Environ(), signalTestRole+"="+role, signalTestRPC+"="+rpcAddr, signalTestPID+"="+pidPath,
		envWorkerExecutorPlugins+"=", envWorkerExecutorPluginsCompat+"=",
		envWorkerTaints+"=", envWorkerTaintsCompat+"=",
		envWorkerHostHelperPlugins+"=", "DAPR_API_TOKEN=", "NIB_REDIS_HOST=")
	return cmd
}

func signalTestProcessFromFile(path string) (*os.Process, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	pid, err := strconv.Atoi(string(raw))
	if err != nil || pid <= 0 {
		return nil, fmt.Errorf("invalid sidecar PID %q", raw)
	}
	return os.FindProcess(pid)
}

func (f *signalWorkerFixture) startTask(t *testing.T) {
	t.Helper()
	f.startTaskWith(t, signalTestStartRequest())
}

func (f *signalWorkerFixture) startTaskWith(t *testing.T, req worker.StartTaskReq) {
	t.Helper()
	statusCode, body := f.post(t, "/start_task", req)
	require.Equal(t, http.StatusOK, statusCode, string(body))
	var reply worker.StartTaskResp
	require.NoError(t, json.Unmarshal(body, &reply))
	require.True(t, reply.Accepted)
	require.Equal(t, signalTestProcess, reply.ProcessID)
	select {
	case cp := <-f.rpc.checkpoint:
		require.Equal(t, signalTestTask.TaskID, cp.TaskID)
		require.Equal(t, signalTestTask.LeaseID, cp.LeaseID)
		require.Equal(t, signalTestTask.Generation, cp.Generation)
		require.Equal(t, signalTestTask.Attempt, cp.Attempt)
		require.EqualValues(t, 1, cp.CheckpointSeq)
		require.NotEmpty(t, cp.BlobKey)
	case <-f.exit:
		t.Fatalf("worker exited before checkpoint: %v\n%s", f.waitErr, f.logs())
	case <-time.After(signalTestTimeout):
		t.Fatalf("task never reached its checkpoint gate\n%s", f.logs())
	}
	statusCode, body = f.post(t, "/start_task", req)
	require.Equal(t, http.StatusOK, statusCode, string(body))
	require.NoError(t, json.Unmarshal(body, &reply))
	require.True(t, reply.Duplicate)
}

func signalTestStartRequest() worker.StartTaskReq {
	ref := signalTestTask
	return worker.StartTaskReq{TaskID: ref.TaskID, Generation: ref.Generation, Attempt: ref.Attempt,
		LeaseID: ref.LeaseID, LeaseKey: ref.LeaseKey, ProcessID: signalTestProcess,
		Spec: model.TaskSpec{TaskID: ref.TaskID, Generation: ref.Generation, Executor: checkpointfailover.DemoExecutorName,
			Payload: json.RawMessage(`{"total_steps":1}`)}}
}

func (f *signalWorkerFixture) post(t *testing.T, path string, payload any) (int, []byte) {
	t.Helper()
	raw, err := json.Marshal(payload)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), signalTestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+f.addr+path, bytes.NewReader(raw))
	require.NoError(t, err)
	req.Header.Set(common.APITokenKey, signalTestToken)
	req.Header.Set("Content-Type", "application/json")
	req.Close = true
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err, "callback %s", path)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, body
}

func (f *signalWorkerFixture) logs() string {
	cli, _ := os.ReadFile(f.logPath)
	sidecar, _ := os.ReadFile(filepath.Join(filepath.Dir(f.logPath), "dapr", "daprd.stderr.log"))
	return string(cli) + string(sidecar)
}

type signalTestPublication struct {
	event                         registry.WorkerShutdownEvent
	component, topic, contentType string
	deadline                      bool
}

func (f *signalWorkerFixture) waitForFirstSignal(t *testing.T) *signalTestPublication {
	t.Helper()
	select {
	case event := <-f.rpc.requested:
		return &event
	case <-f.exit:
		t.Logf("worker exited without publishing shutdown_requested: %v", f.waitErr)
		return nil
	case <-time.After(signalTestTimeout):
		t.Fatalf("first signal neither started drain nor exited\n%s", f.logs())
		return nil
	}
}

func (f *signalWorkerFixture) assertDraining(t *testing.T, got *signalTestPublication) {
	t.Helper()
	require.NotNil(t, got, "first signal must start drain: %s", f.logs())
	assertSignalTestPublication(t, *got, registry.WorkerEventShutdownRequested)
	retry := takeSignalTestValue(t, f.rpc.retried, "retried shutdown_requested")
	require.Equal(t, got.event, retry.event, "retry must reuse event ID and lease snapshot")
	require.False(t, retry.deadline, "shutdown retries must not add a default drain deadline")

	before := f.rpc.activeHeartbeats.Load()
	require.Eventually(t, func() bool { return f.rpc.activeHeartbeats.Load() >= before+2 }, signalTestTimeout,
		10*time.Millisecond, "registered worker must continue heartbeating with its active task")
	code, body := f.post(t, "/ping", registry.PingRequest{ProcessID: signalTestProcess})
	require.Equal(t, http.StatusOK, code, string(body))
	var ping registry.PingResponse
	require.NoError(t, json.Unmarshal(body, &ping))
	require.Equal(t, registry.PingResponse{OK: true, ProcessID: signalTestProcess, AppID: signalTestApp, ActiveTasks: 1}, ping)
	code, body = f.post(t, "/pause_task", worker.ControlTaskReq{ProcessID: "sibling-worker", TaskID: signalTestTask.TaskID,
		Generation: signalTestTask.Generation, Attempt: signalTestTask.Attempt, LeaseID: signalTestTask.LeaseID})
	require.Equal(t, http.StatusConflict, code, string(body))
	require.JSONEq(t, `{"code":"STALE_PROCESS","message":"process_id does not match"}`, string(body))

	fresh := signalTestStartRequest()
	fresh.TaskID, fresh.Spec.TaskID, fresh.LeaseID, fresh.LeaseKey = "new-task", "new-task", "new-lease", "new-key"
	code, body = f.post(t, "/start_task", fresh)
	require.Equal(t, http.StatusServiceUnavailable, code, string(body))
	var verdict map[string]string
	require.NoError(t, json.Unmarshal(body, &verdict))
	require.Equal(t, "WORKER_DRAINING", verdict["code"])
	select {
	case <-f.exit:
		t.Fatalf("worker exited while task was still in flight: %v\n%s", f.waitErr, f.logs())
	case <-f.rpc.completed:
		t.Fatal("worker published shutdown_completed while task was still in flight")
	case <-f.rpc.checkpointCanceled:
		t.Fatal("first signal canceled the in-flight task")
	default:
	}
}

func assertSignalTestPublication(t *testing.T, got signalTestPublication, kind string) {
	t.Helper()
	require.Equal(t, daprhost.PubSubComponentName, got.component)
	require.Equal(t, registry.TopicWorkerShutdown, got.topic)
	require.Equal(t, "application/json", got.contentType)
	require.False(t, got.deadline, "drain context must not carry a default deadline")
	require.Equal(t, kind, got.event.Kind)
	require.Equal(t, signalTestProcess, got.event.ProcessID)
	require.Equal(t, signalTestApp, got.event.AppID)
	require.Equal(t, []registry.ShutdownTaskRef{signalTestTask}, got.event.ActiveTasks)
	require.NotEmpty(t, got.event.EventID)
	require.False(t, got.event.Timestamp.IsZero())
}

func (f *signalWorkerFixture) assertTaskCompleted(t *testing.T) {
	t.Helper()
	outcome := takeSignalTestValue(t, f.rpc.taskResult, "task settlement RPC")
	require.Equal(t, signalTestTask.TaskID, outcome.TaskID)
	require.Equal(t, signalTestTask.Generation, outcome.Generation)
	require.Equal(t, signalTestTask.Attempt, outcome.Attempt)
	require.Equal(t, signalTestTask.LeaseID, outcome.LeaseID)
	require.Equal(t, model.TaskStatusSucceeded, outcome.Status, outcome.ErrorMessage)
	require.Len(t, outcome.ArtifactRefs, 1)
}

func (f *signalWorkerFixture) finishCleanly(t *testing.T, requestedID string) {
	t.Helper()
	close(f.rpc.releaseCheckpoint)
	completed := takeSignalTestValue(t, f.rpc.completed, "shutdown_completed after task settles")
	assertSignalTestPublication(t, completed, registry.WorkerEventShutdownCompleted)
	require.NotEqual(t, requestedID, completed.event.EventID, "each lifecycle event needs its own ID")
	require.EqualValues(t, 1, f.rpc.taskCompletions.Load(), "task must settle exactly once before drain completes")
	f.assertTaskCompleted(t)
	// Keep a request inside the callback server as shutdown starts. Once the
	// listener closes, finishing the request must observe an already-stopped worker.
	conn, reader := f.holdCallbackRequest(t, "/ping", len(`{}`))
	close(f.rpc.releaseCompleted)
	require.Eventually(t, func() bool { return !signalTestListening(f.addr) }, 3*time.Second, 10*time.Millisecond,
		"callback listener must close after the completion event is acknowledged")
	select {
	case <-f.rpc.shutdown:
		t.Fatal("manager started teardown before the callback service finished")
	default:
	}
	assertSignalTestCallbackStopping(t, conn, reader)
	require.True(t, takeSignalTestValue(t, f.rpc.shutdown, "daprd Shutdown RPC"), "callback must already be closed")
	require.NoError(t, f.waitForExit(t))
	require.Empty(t, f.rpc.completed, "clean drain must publish exactly one completion")
}

func readSignalTestCallback(reader *bufio.Reader) (int, []byte, error) {
	resp, err := http.ReadResponse(reader, &http.Request{Method: http.MethodPost})
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	return resp.StatusCode, body, err
}

func assertSignalTestCallbackStopping(t *testing.T, conn net.Conn, reader *bufio.Reader) {
	t.Helper()
	_, err := io.WriteString(conn, `{}`)
	require.NoError(t, err)
	code, body, err := readSignalTestCallback(reader)
	require.NoError(t, err)
	require.Equal(t, http.StatusServiceUnavailable, code, string(body))
	require.Contains(t, string(body), `"code":"WORKER_STOPPING"`)
}

func (f *signalWorkerFixture) holdCallbackRequest(t *testing.T, path string, size int) (net.Conn, *bufio.Reader) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", f.addr, time.Second)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	require.NoError(t, conn.SetDeadline(time.Now().Add(signalTestTimeout)))
	_, err = fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: %s\r\n%s: %s\r\nContent-Type: application/json\r\nExpect: 100-continue\r\nConnection: close\r\nContent-Length: %d\r\n\r\n",
		path, f.addr, common.APITokenKey, signalTestToken, size)
	require.NoError(t, err)
	reader := bufio.NewReader(conn)
	response, err := http.ReadResponse(reader, &http.Request{Method: http.MethodPost})
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	require.Equal(t, http.StatusContinue, response.StatusCode)
	return conn, reader
}

func (f *signalWorkerFixture) assertAborted(t *testing.T, crash bool) {
	t.Helper()
	err := f.waitForExit(t)
	if crash {
		require.Error(t, err)
		require.Contains(t, f.logs(), "daprd exited unexpectedly")
	} else {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			require.True(t, exit.Exited(), "second signal killed the OS process before managed teardown")
		}
		require.True(t, takeSignalTestValue(t, f.rpc.shutdown, "daprd Shutdown RPC on force"), "callback must already be closed")
	}
	takeSignalTestValue(t, f.rpc.checkpointCanceled, "in-flight checkpoint cancellation")
	require.Zero(t, f.rpc.taskCompletions.Load(), "task gate was never released")
	require.Empty(t, f.rpc.completed, "interrupted drain must not announce completion")
	require.False(t, signalTestListening(f.addr), "callback listener leaked after abort")
}

func (f *signalWorkerFixture) waitForExit(t *testing.T) error {
	t.Helper()
	select {
	case <-f.exit:
		return f.waitErr
	case <-time.After(signalTestTimeout):
		t.Fatalf("worker failed to exit\n%s", f.logs())
		return nil
	}
}

func takeSignalTestValue[T any](t *testing.T, ch <-chan T, description string) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(signalTestTimeout):
		t.Fatalf("timed out waiting for %s", description)
		var zero T
		return zero
	}
}

func signalTestListening(addr string) bool {
	conn, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

type signalTestDapr struct {
	pb.UnimplementedDaprServer
	callbackAddr                                                   string
	heartbeats, activeHeartbeats, taskCompletions, requestAttempts atomic.Int32
	checkpoint                                                     chan task.CheckpointReq
	taskResult                                                     chan task.CompleteTaskReq
	releaseCheckpoint, checkpointCanceled                          chan struct{}
	releasePauseCheckpoint                                         chan struct{}
	requested, retried, completed                                  chan signalTestPublication
	releaseRequested, requestedCanceled                            chan struct{}
	releaseCompleted                                               chan struct{}
	shutdown                                                       chan bool
	connections                                                    signalTestDaprConnections
}

type signalTestDaprConnections struct {
	started atomic.Int32
	ended   chan struct{}
}

func (*signalTestDaprConnections) TagRPC(ctx context.Context, _ *stats.RPCTagInfo) context.Context {
	return ctx
}
func (*signalTestDaprConnections) HandleRPC(context.Context, stats.RPCStats) {}
func (*signalTestDaprConnections) TagConn(ctx context.Context, _ *stats.ConnTagInfo) context.Context {
	return ctx
}
func (s *signalTestDaprConnections) HandleConn(_ context.Context, event stats.ConnStats) {
	switch event.(type) {
	case *stats.ConnBegin:
		s.started.Add(1)
	case *stats.ConnEnd:
		select {
		case s.ended <- struct{}{}:
		default:
		}
	}
}

func startSignalTestDapr(t *testing.T, callbackAddr string, gateRequested bool) (*signalTestDapr, string) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	f := &signalTestDapr{callbackAddr: callbackAddr, checkpoint: make(chan task.CheckpointReq, 2), taskResult: make(chan task.CompleteTaskReq, 2),
		releaseCheckpoint: make(chan struct{}), checkpointCanceled: make(chan struct{}, 2),
		releasePauseCheckpoint: make(chan struct{}), requestedCanceled: make(chan struct{}, 1),
		requested: make(chan signalTestPublication, 2), retried: make(chan signalTestPublication, 4),
		completed: make(chan signalTestPublication, 4), releaseCompleted: make(chan struct{}), shutdown: make(chan bool, 2),
		connections: signalTestDaprConnections{ended: make(chan struct{}, 2)}}
	if gateRequested {
		f.releaseRequested = make(chan struct{})
		t.Cleanup(func() { close(f.releaseRequested) })
	}
	server := grpc.NewServer(grpc.StatsHandler(&f.connections))
	pb.RegisterDaprServer(server, f)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	return f, listener.Addr().String()
}

func (f *signalTestDapr) InvokeActor(ctx context.Context, rpc *pb.InvokeActorRequest) (*pb.InvokeActorResponse, error) {
	if rpc.GetActorType() == registry.ActorType && rpc.GetActorId() == registry.GlobalActorID {
		return f.registryRPC(rpc)
	}
	if rpc.GetActorType() != task.ActorType || rpc.GetActorId() != signalTestTask.TaskID {
		return nil, status.Errorf(codes.NotFound, "unexpected actor: %s/%s", rpc.GetActorType(), rpc.GetActorId())
	}
	switch rpc.GetMethod() {
	case "StartExecution":
		return signalTestActorReply(task.StartExecutionResp{Accepted: true, Status: model.TaskStatusRunning})
	case "Checkpoint":
		return f.checkpointRPC(ctx, rpc.GetData())
	case "CompleteTask":
		var req task.CompleteTaskReq
		if err := json.Unmarshal(rpc.GetData(), &req); err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		f.taskCompletions.Add(1)
		select {
		case f.taskResult <- req:
		default:
		}
		return signalTestActorReply(task.CompleteTaskResp{Accepted: true, Terminal: true})
	default:
		return nil, status.Errorf(codes.Unimplemented, "unexpected task method: %s", rpc.GetMethod())
	}
}

func (f *signalTestDapr) checkpointRPC(ctx context.Context, data []byte) (*pb.InvokeActorResponse, error) {
	var cp task.CheckpointReq
	if err := json.Unmarshal(data, &cp); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	select {
	case f.checkpoint <- cp:
	case <-ctx.Done():
		return nil, status.FromContextError(ctx.Err()).Err()
	}
	release := f.releaseCheckpoint
	if cp.CheckpointSeq == 2 {
		release = f.releasePauseCheckpoint
	}
	select {
	case <-ctx.Done():
		select {
		case f.checkpointCanceled <- struct{}{}:
		default:
		}
		return nil, status.FromContextError(ctx.Err()).Err()
	case <-release:
		return signalTestActorReply(task.CheckpointResp{Accepted: true})
	}
}

func (f *signalTestDapr) registryRPC(rpc *pb.InvokeActorRequest) (*pb.InvokeActorResponse, error) {
	switch rpc.GetMethod() {
	case "RegisterProcess":
		var req registry.RegisterProcessReq
		if json.Unmarshal(rpc.GetData(), &req) != nil || req.ProcessID != signalTestProcess || req.AppID != signalTestApp {
			return nil, status.Error(codes.InvalidArgument, "wrong registration payload")
		}
		return signalTestActorReply(registry.RegisterProcessResp{Registered: true, Status: registry.StatusHealthy})
	case "Heartbeat":
		var req registry.HeartbeatReq
		if json.Unmarshal(rpc.GetData(), &req) != nil || req.ProcessID != signalTestProcess {
			return nil, status.Error(codes.InvalidArgument, "wrong heartbeat payload")
		}
		f.heartbeats.Add(1)
		if req.ActiveTasks == 1 {
			f.activeHeartbeats.Add(1)
		}
		return signalTestActorReply(registry.HeartbeatResp{Status: registry.StatusHealthy, TaintsKnown: true})
	default:
		return nil, status.Errorf(codes.Unimplemented, "unexpected registry method: %s", rpc.GetMethod())
	}
}

func signalTestActorReply(value any) (*pb.InvokeActorResponse, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return &pb.InvokeActorResponse{Data: data}, nil
}

func (f *signalTestDapr) PublishEvent(ctx context.Context, req *pb.PublishEventRequest) (*emptypb.Empty, error) {
	if req.GetTopic() == task.TopicTaskLogs {
		return &emptypb.Empty{}, nil
	}
	_, deadline := ctx.Deadline()
	got := signalTestPublication{component: req.GetPubsubName(), topic: req.GetTopic(), contentType: req.GetDataContentType(), deadline: deadline}
	if err := json.Unmarshal(req.GetData(), &got.event); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	switch got.event.Kind {
	case registry.WorkerEventShutdownRequested:
		if f.requestAttempts.Add(1) == 1 {
			f.requested <- got
			return f.firstRequestedRPC(ctx)
		}
		select {
		case f.retried <- got:
		default:
		}
	case registry.WorkerEventShutdownCompleted:
		select {
		case f.completed <- got:
		default:
		}
		select {
		case <-ctx.Done():
			return nil, status.FromContextError(ctx.Err()).Err()
		case <-f.releaseCompleted:
		}
	default:
		return nil, status.Errorf(codes.InvalidArgument, "unexpected event: %s", got.event.Kind)
	}
	return &emptypb.Empty{}, nil
}

func (f *signalTestDapr) firstRequestedRPC(ctx context.Context) (*emptypb.Empty, error) {
	if f.releaseRequested == nil {
		return nil, status.Error(codes.Unavailable, "fixture rejects the first publish")
	}
	select {
	case <-ctx.Done():
		f.requestedCanceled <- struct{}{}
		return nil, status.FromContextError(ctx.Err()).Err()
	case <-f.releaseRequested:
		return &emptypb.Empty{}, nil
	}
}

func (f *signalTestDapr) Shutdown(context.Context, *pb.ShutdownRequest) (*emptypb.Empty, error) {
	select {
	case f.shutdown <- !signalTestListening(f.callbackAddr):
	default:
	}
	return &emptypb.Empty{}, nil
}

type signalTestSidecar struct {
	pb.UnimplementedDaprServer
	upstream pb.DaprClient
	stop     chan struct{}
}

func (s *signalTestSidecar) GetMetadata(context.Context, *pb.GetMetadataRequest) (*pb.GetMetadataResponse, error) {
	return &pb.GetMetadataResponse{ActorRuntime: &pb.ActorRuntime{RuntimeStatus: pb.ActorRuntime_RUNNING, HostReady: true, Placement: "connected"}}, nil
}

func (s *signalTestSidecar) InvokeActor(ctx context.Context, req *pb.InvokeActorRequest) (*pb.InvokeActorResponse, error) {
	return s.upstream.InvokeActor(ctx, req)
}

func (s *signalTestSidecar) PublishEvent(ctx context.Context, req *pb.PublishEventRequest) (*emptypb.Empty, error) {
	return s.upstream.PublishEvent(ctx, req)
}

func (s *signalTestSidecar) Shutdown(ctx context.Context, req *pb.ShutdownRequest) (*emptypb.Empty, error) {
	resp, err := s.upstream.Shutdown(ctx, req)
	select {
	case s.stop <- struct{}{}:
	default:
	}
	return resp, err
}

func runSignalTestSidecar(args []string) error {
	addresses := make(map[string]string)
	for _, arg := range args {
		key, value, _ := strings.Cut(arg, "=")
		addresses[key] = value
	}
	grpcListener, err := net.Listen("tcp", "127.0.0.1:"+addresses["--dapr-grpc-port"])
	if err != nil {
		return err
	}
	defer func() { _ = grpcListener.Close() }()
	httpListener, err := net.Listen("tcp", "127.0.0.1:"+addresses["--dapr-http-port"])
	if err != nil {
		return err
	}
	health := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })}
	defer func() { _ = health.Close() }()
	go func() { _ = health.Serve(httpListener) }()
	upstream, err := grpc.NewClient(os.Getenv(signalTestRPC), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return err
	}
	defer func() { _ = upstream.Close() }()
	if err := os.WriteFile(os.Getenv(signalTestPID), []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
		return err
	}
	s := &signalTestSidecar{upstream: pb.NewDaprClient(upstream), stop: make(chan struct{}, 1)}
	server := grpc.NewServer()
	pb.RegisterDaprServer(server, s)
	go func() { _ = server.Serve(grpcListener) }()
	<-s.stop
	server.GracefulStop()
	return nil
}

const signalTestPausePlugin = "slice267-pause-executor"

type signalTestPauseExecutor struct {
	nibexecutorv1.UnimplementedExecutorPluginServer
}

func (*signalTestPauseExecutor) Handshake(context.Context, *nibexecutorv1.HandshakeRequest) (*nibexecutorv1.HandshakeResponse, error) {
	return &nibexecutorv1.HandshakeResponse{PluginName: signalTestPausePlugin, PluginVersion: "test",
		ProtocolVersion: processexecutor.ProtocolVersion, SupportedExecutors: []string{signalTestPausePlugin}}, nil
}

func (*signalTestPauseExecutor) Pause(_ context.Context, req *nibexecutorv1.PauseRequest) (*nibexecutorv1.PauseResponse, error) {
	return &nibexecutorv1.PauseResponse{Accepted: req.GetTaskId() == signalTestTask.TaskID && req.GetLeaseId() == signalTestTask.LeaseID}, nil
}

func (*signalTestPauseExecutor) Execute(req *nibexecutorv1.ExecuteRequest, stream nibexecutorv1.ExecutorPlugin_ExecuteServer) error {
	ctx := stream.Context()
	network, addr, err := signalTestExecutorEndpoint(req.GetRuntimeEndpoint())
	if err != nil {
		return err
	}
	conn, err := grpc.NewClient("passthrough:///slice267-runtime", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		}))
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	runtime := nibexecutorv1.NewRuntimeServiceClient(conn)
	if _, err := runtime.SaveCheckpoint(ctx, &nibexecutorv1.SaveCheckpointRequest{Data: []byte("step 1")}); err != nil {
		return err
	}
	paused, err := runtime.WatchPause(ctx, &nibexecutorv1.WatchPauseRequest{})
	if err != nil {
		return err
	}
	event, err := paused.Recv()
	if err != nil {
		return err
	}
	if !event.GetPaused() {
		return status.Error(codes.FailedPrecondition, "runtime did not request pause")
	}
	// This save starts in the pause epoch. The task must settle as a handoff
	// even though the executor returns a successful outcome after saving.
	if _, err := runtime.SaveCheckpoint(ctx, &nibexecutorv1.SaveCheckpointRequest{Data: []byte("step 2: handoff")}); err != nil {
		return err
	}
	return stream.Send(&nibexecutorv1.ExecuteEvent{Kind: &nibexecutorv1.ExecuteEvent_Outcome{
		Outcome: &nibexecutorv1.Outcome{Status: string(model.TaskStatusSucceeded)},
	}})
}

func runSignalTestPausePlugin() error {
	network, addr, err := signalTestExecutorEndpoint(os.Getenv("NIB_EXECUTOR_ENDPOINT"))
	if err != nil {
		return err
	}
	listener, err := (&net.ListenConfig{}).Listen(context.Background(), network, addr)
	if err != nil {
		return err
	}
	defer func() { _ = listener.Close() }()
	if err := os.WriteFile(os.Args[0]+".pid", []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
		return err
	}
	server := grpc.NewServer()
	nibexecutorv1.RegisterExecutorPluginServer(server, &signalTestPauseExecutor{})
	return server.Serve(listener)
}

func signalTestExecutorEndpoint(endpoint string) (string, string, error) {
	network, addr, ok := strings.Cut(endpoint, "://")
	if !ok || addr == "" || (network != "unix" && network != "tcp") {
		return "", "", fmt.Errorf("unexpected executor endpoint %q", endpoint)
	}
	return network, addr, nil
}
