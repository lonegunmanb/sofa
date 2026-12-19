package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dapr/go-sdk/service/common"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	wontonsched "github.com/lonegunmanb/sofa/nib/sched"
	nibworker "github.com/lonegunmanb/sofa/nib/worker"
)

type qcMatrixRegistry struct {
	mu         sync.Mutex
	regs       []*registry.RegisterProcessReq
	beats      []*registry.HeartbeatReq
	beatCh     chan *registry.HeartbeatReq
	intervalMs int64
	regErr     error
}

func (r *qcMatrixRegistry) RegisterProcess(_ context.Context, req *registry.RegisterProcessReq) (*registry.RegisterProcessResp, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.regs = append(r.regs, req)
	if r.regErr != nil {
		return nil, r.regErr
	}
	return &registry.RegisterProcessResp{
		Registered:          true,
		Status:              registry.StatusHealthy,
		HeartbeatIntervalMs: r.intervalMs,
	}, nil
}

func (r *qcMatrixRegistry) Heartbeat(_ context.Context, req *registry.HeartbeatReq) (*registry.HeartbeatResp, error) {
	r.mu.Lock()
	r.beats = append(r.beats, req)
	ch := r.beatCh
	r.mu.Unlock()
	if ch != nil {
		select {
		case ch <- req:
		default:
		}
	}
	return &registry.HeartbeatResp{Status: registry.StatusHealthy, TaintsKnown: true}, nil
}

func (r *qcMatrixRegistry) ReportSuspect(context.Context, *registry.ReportSuspectReq) (*registry.ReportSuspectResp, error) {
	return &registry.ReportSuspectResp{Status: registry.StatusSuspect}, nil
}

func (r *qcMatrixRegistry) registration() *registry.RegisterProcessReq {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.regs) == 0 {
		return nil
	}
	return r.regs[0]
}

func newQCCommandWorker(t *testing.T, reg nibworker.RegistryClient, tasks nibworker.TaskClient) *nibworker.TaskWorker {
	t.Helper()
	wd, err := newTaskWorkerFromRuntimeOptions(workerRuntimeOptions{
		ProcessID:      "qc-worker",
		AppID:          "qc-explicit-app",
		MaxConcurrency: 3,
		Arch:           "linux/amd64",
		InitialTaints:  []string{"qc.fixture"},
		Registry:       reg,
		Tasks:          tasks,
	})
	require.NoError(t, err)
	return wd
}

func TestSlice215cQCWorkerRegistrationDefaultAndExplicitAppID(t *testing.T) {
	t.Parallel()

	t.Run("default app id prefixes process id", func(t *testing.T) {
		t.Parallel()
		reg := &qcMatrixRegistry{}
		wd, err := newTaskWorkerFromRuntimeOptions(workerRuntimeOptions{
			ProcessID:      "qc-worker",
			MaxConcurrency: 3,
			Arch:           "linux/amd64",
			InitialTaints:  []string{"qc.fixture"},
			Registry:       reg,
			Tasks:          &nopWorkerTaskClient{},
		})
		require.NoError(t, err)
		_, err = wd.RegisterOnce(context.Background())
		require.NoError(t, err)
		got := reg.registration()
		require.NotNil(t, got)
		assert.Equal(t, "sofa-worker-qc-worker", got.AppID)
		assert.Equal(t, "qc-worker", got.ProcessID)
		assert.Equal(t, 3, got.MaxConcurrency)
		assert.Equal(t, []string{"qc.fixture"}, got.Taints)
		assert.NotEmpty(t, got.SupportedExecutors)
	})

	t.Run("explicit app id is preserved", func(t *testing.T) {
		t.Parallel()
		reg := &qcMatrixRegistry{}
		wd := newQCCommandWorker(t, reg, &nopWorkerTaskClient{})
		_, err := wd.RegisterOnce(context.Background())
		require.NoError(t, err)
		got := reg.registration()
		require.NotNil(t, got)
		assert.Equal(t, "qc-explicit-app", got.AppID)
	})
}

func TestSlice215cQCWorkerLiveDeviceHealthOverlay(t *testing.T) {
	t.Parallel()

	reg := &qcMatrixRegistry{intervalMs: 10, beatCh: make(chan *registry.HeartbeatReq, 64)}
	initial := []wontonsched.NodeDeviceGroup{{
		Vendor: "nvidia", Type: "gpu", Model: "fixture",
		Instances: []wontonsched.DeviceInstance{
			{ID: "GPU-a", Healthy: true},
			{ID: "GPU-b", Healthy: true},
		},
	}}
	degraded := []wontonsched.NodeDeviceGroup{{
		Vendor: "nvidia", Type: "gpu", Model: "fixture",
		Instances: []wontonsched.DeviceInstance{
			{ID: "GPU-a", Healthy: false, HealthDesc: "degraded"},
		},
	}}
	var probeCalls int
	var probeMu sync.Mutex
	wd, err := newTaskWorkerFromRuntimeOptions(workerRuntimeOptions{
		ProcessID:            "qc-worker",
		AppID:                "qc-explicit-app",
		MaxConcurrency:       3,
		Arch:                 "linux/amd64",
		Devices:              initial,
		DeviceHealthInterval: 5 * time.Millisecond,
		DeviceProbe: func(context.Context) ([]wontonsched.NodeDeviceGroup, error) {
			probeMu.Lock()
			probeCalls++
			probeMu.Unlock()
			return degraded, errors.New("partial observation")
		},
		Warnf:    func(string, ...any) {},
		Registry: reg,
		Tasks:    &nopWorkerTaskClient{},
	})
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	startErr := make(chan error, 1)
	go func() { startErr <- wd.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		wd.Stop()
		select {
		case err := <-startErr:
			_ = err
		case <-time.After(2 * time.Second):
		}
	})

	require.Eventually(t, func() bool { return reg.registration() != nil }, time.Second, 5*time.Millisecond)
	regReq := reg.registration()
	require.Equal(t, 1, len(regReq.Devices))
	require.Equal(t, 2, len(regReq.Devices[0].Instances))

	var beat *registry.HeartbeatReq
	deadline := time.After(500 * time.Millisecond)
	for beat == nil {
		select {
		case candidate := <-reg.beatCh:
			if len(candidate.Devices) == 1 && len(candidate.Devices[0].Instances) == 2 {
				if candidate.Devices[0].Instances[0].ID == "GPU-a" && !candidate.Devices[0].Instances[0].Healthy {
					beat = candidate
				}
			}
		case <-deadline:
			t.Fatal("timed out waiting for heartbeat with degraded GPU-a health overlay")
		}
	}
	assert.False(t, beat.Devices[0].Instances[0].Healthy)
	assert.Equal(t, "degraded", beat.Devices[0].Instances[0].HealthDesc)
	assert.True(t, beat.Devices[0].Instances[1].Healthy)
	probeMu.Lock()
	calls := probeCalls
	probeMu.Unlock()
	assert.Greater(t, calls, 0)
}

func TestSlice215cQCServeStandaloneRegistrationFailureNoBanner(t *testing.T) {
	t.Parallel()

	sentinel := errors.New("synthetic registration failure")
	reg := &qcMatrixRegistry{regErr: sentinel}
	wd, err := newTaskWorkerFromRuntimeOptions(workerRuntimeOptions{
		ProcessID:      "qc-worker",
		AppID:          "",
		MaxConcurrency: 3,
		Arch:           "linux/amd64",
		InitialTaints:  []string{"qc.fixture"},
		Registry:       reg,
		Tasks:          &nopWorkerTaskClient{},
	})
	require.NoError(t, err)

	cmd := &cobra.Command{}
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	done := make(chan error, 1)
	go func() {
		done <- serveStandaloneWorker(context.Background(), cmd, wd, "127.0.0.1:0", "", 3)
	}()

	select {
	case runErr := <-done:
		require.Error(t, runErr)
		assert.True(t, errors.Is(runErr, sentinel), "serveStandaloneWorker must preserve registration failure: %v", runErr)
		assert.NotContains(t, strings.ToLower(out.String()), "listening")
	case <-time.After(1500 * time.Millisecond):
		t.Fatal("serveStandaloneWorker waited on already-consumed registration failure")
	}
}

func TestSlice215cQCWorkerToolCacheReachesHostAndContainerLaunchers(t *testing.T) {
	stateDir := t.TempDir()
	captured := captureDaemonOptions(t)
	reader := &cliFakeReader{
		numCPU:   8,
		hostname: "qc-node",
		totalMem: 8 << 30,
		cpuModel: "QC CPU",
	}
	port := startWorkerLoopbackGRPC(t)
	_, err := runCLIForTest(t, Options{
		LookupEnv:  func(string) (string, bool) { return "", false },
		HostReader: reader,
	}, "worker", "--disable-gpu", "--dapr-grpc-port", port, "--state-dir", stateDir)
	require.ErrorIs(t, err, errDaemonCaptureStop)
	wantCache := stateDir + "/tool-cache"
	assert.Equal(t, wantCache, captured.ToolCacheDir)

	executors, err := buildSofaRuntimeExecutors(nil, "", "", captured.ToolCacheDir)
	require.NoError(t, err)
	exec, ok := executors.Lookup(runner.SofaWorkerExecutorName)
	require.True(t, ok)
	workerExec, ok := exec.(*runner.SofaWorkerExecutor)
	require.True(t, ok)
	dispatch, ok := workerExec.SessionLauncher.(*runner.DispatchSessionLauncher)
	require.True(t, ok)
	host, ok := dispatch.Host.(*runner.HostSessionLauncher)
	require.True(t, ok)
	container, ok := dispatch.Container.(*runner.ContainerSessionLauncher)
	require.True(t, ok)
	assert.Equal(t, wantCache, host.ToolCacheDir)
	assert.Equal(t, wantCache, container.ToolCacheDir)
}

func TestSlice215cQCCLISidecarIdleCallbacksAndTokenFence(t *testing.T) {
	t.Parallel()

	reg := &qcMatrixRegistry{}
	wd := newQCCommandWorker(t, reg, &nopWorkerTaskClient{})
	mux := wd.MuxWithAppToken("local-fixture-token")

	doPost := func(path, token string, body any) *httptest.ResponseRecorder {
		t.Helper()
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set(common.APITokenKey, token)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	identity := map[string]any{"run_id": "r", "node_addr": "worker.a", "epoch": 1}
	askBody := map[string]any{"run_id": "r", "node_addr": "worker.a", "epoch": 1, "question": "status?"}
	ask := doPost("/sidecar_ask", "local-fixture-token", askBody)
	require.Equal(t, http.StatusOK, ask.Code, ask.Body.String())
	var askPayload map[string]any
	require.NoError(t, json.Unmarshal(ask.Body.Bytes(), &askPayload))
	assert.NotEmpty(t, askPayload["error_code"])

	getRec := doPost("/sidecar_get", "local-fixture-token", identity)
	require.Equal(t, http.StatusOK, getRec.Code, getRec.Body.String())
	var getRaw map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(getRec.Body.Bytes(), &getRaw))
	assert.Equal(t, "false", string(getRaw["running"]))
	assert.Equal(t, "[]", string(getRaw["roles"]))

	resetRec := doPost("/sidecar_reset", "local-fixture-token", identity)
	require.Equal(t, http.StatusOK, resetRec.Code, resetRec.Body.String())
	var resetPayload map[string]any
	require.NoError(t, json.Unmarshal(resetRec.Body.Bytes(), &resetPayload))
	assert.Equal(t, false, resetPayload["closed"])

	noToken := doPost("/sidecar_get", "", identity)
	assert.Equal(t, http.StatusUnauthorized, noToken.Code)
	wrongToken := doPost("/sidecar_ask", "wrong-token", askBody)
	assert.Equal(t, http.StatusUnauthorized, wrongToken.Code)

	pingOK := doPost("/ping", "local-fixture-token", map[string]any{"process_id": "qc-worker"})
	assert.Equal(t, http.StatusOK, pingOK.Code)
	pingStale := doPost("/ping", "local-fixture-token", map[string]any{"process_id": "older-worker"})
	assert.Equal(t, http.StatusConflict, pingStale.Code)
}
