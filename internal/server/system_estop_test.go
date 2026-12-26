package server_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/mcpserver"
	"github.com/lonegunmanb/sofa/internal/server"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	nibworker "github.com/lonegunmanb/sofa/nib/worker"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newEmergencyStopFixture(t *testing.T, processes ...registry.ProcessRecord) (*server.Server, *memBackend, *fakeWorkerLister) {
	t.Helper()
	if len(processes) == 0 {
		processes = []registry.ProcessRecord{
			{ProcessID: "p-a", AppID: "worker-a"},
			{ProcessID: "p-b", AppID: "worker-b"},
			{ProcessID: "p-hang", AppID: "worker-hang"},
		}
	}
	lister := &fakeWorkerLister{resp: &registry.ListProcessesResp{Processes: processes}}
	srv, backend, _ := newTestServer(t, func(cfg *server.Config) {
		cfg.Workers = lister
	})
	backend.estopWorkerAcks = map[string]*nibworker.EmergencyStopResp{
		"worker-a": {
			Accepted:      true,
			ProcessID:     "p-a",
			KilledLeases:  2,
			KilledTaskIDs: []string{"task-1", "task-2"},
		},
	}
	backend.estopWorkerErrs = map[string]error{"worker-b": errors.New("dial timeout")}
	backend.estopWorkerHook = func(ctx context.Context, appID string) {
		if appID == "worker-hang" {
			<-ctx.Done()
		}
	}
	return srv, backend, lister
}

func seedEmergencyStopRuns(backend *memBackend) {
	backend.runs["run-a"] = &run.GetRunStateResp{RunID: "run-a", Status: run.RunStatusRunning}
	backend.runSummaries["run-a"] = run.RunSummary{RunID: "run-a", Status: run.RunStatusRunning}
	backend.runs["run-manual"] = &run.GetRunStateResp{
		RunID: "run-manual", Status: run.RunStatusPaused, ManualPaused: true, PauseSource: run.PauseSourceManual,
	}
	backend.runs["run-failed"] = &run.GetRunStateResp{RunID: "run-failed", Status: run.RunStatusFailed}
	backend.runs["run-succeeded"] = &run.GetRunStateResp{RunID: "run-succeeded", Status: run.RunStatusSucceeded}
	backend.runs["run-deleted"] = &run.GetRunStateResp{RunID: "run-deleted", Status: run.RunStatusDeleted}
}

func TestSystemEmergencyStop_RESTPreservesManualAndTerminalRunsAndReportsUnreachable(t *testing.T) {
	srv, backend, _ := newEmergencyStopFixture(t)
	seedEmergencyStopRuns(backend)
	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	resp, body := doAuthJSON(t, http.MethodPost, ts.URL+"/api/v1/system/emergency-stop", `{"reason":"runaway tokens"}`)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	var out run.SystemPauseResp
	require.NoError(t, json.Unmarshal(body, &out))
	assert.True(t, out.EStop)
	assert.True(t, out.Paused)
	assert.Equal(t, run.PauseSourceEstop, out.PauseSource)
	assert.Equal(t, "runaway tokens", out.Reason)
	assert.Equal(t, []string{"run-a"}, out.AffectedRunIDs)
	assert.Equal(t, 2, out.KilledLeases)
	require.Len(t, out.WorkerAcks, 1)
	assert.Equal(t, "worker-a", out.WorkerAcks[0].WorkerAppID)
	assert.Equal(t, 2, out.WorkerAcks[0].KilledLeases)
	assert.Equal(t, []string{"task-1", "task-2"}, out.WorkerAcks[0].KilledTaskIDs)
	assert.Equal(t, []string{"worker-b", "worker-hang"}, out.UnreachableWorkers)

	backend.mu.Lock()
	assert.ElementsMatch(t, []string{"worker-a", "worker-b", "worker-hang"}, backend.estopWorkerCalls)
	assert.Equal(t, []bool{true}, backend.registryEstopCalls)
	assert.Equal(t, "runaway tokens", backend.registryEstopReason)
	backend.mu.Unlock()

	assert.Equal(t, run.WorkerEstopStatusUnreachable, out.WorkerEstopStatus)
	backend.mu.Lock()
	recorded := append([]run.RecordWorkerEstopOutcomesReq(nil), backend.recordedEstopOutcomes...)
	backend.mu.Unlock()
	require.Len(t, recorded, 1, "worker fan-out outcomes must be recorded on the authoritative Operator status")
	assert.Equal(t, out.Generation, recorded[0].Generation)
	assert.Equal(t, 2, recorded[0].KilledLeases)
	assert.Equal(t, []string{"worker-b", "worker-hang"}, recorded[0].UnreachableWorkers)

	assert.Equal(t, run.RunStatusPaused, backend.runs["run-a"].Status)
	assert.True(t, backend.runs["run-a"].ManualPaused)
	assert.Equal(t, run.PauseSourceEstop, backend.runs["run-a"].PauseSource)
	assert.True(t, backend.runs["run-manual"].ManualPaused)
	assert.Equal(t, run.PauseSourceManual, backend.runs["run-manual"].PauseSource)
	assert.Equal(t, run.RunStatusPaused, backend.runs["run-manual"].Status)
	assert.Equal(t, run.RunStatusFailed, backend.runs["run-failed"].Status)
	assert.Equal(t, run.RunStatusSucceeded, backend.runs["run-succeeded"].Status)
	assert.Equal(t, run.RunStatusDeleted, backend.runs["run-deleted"].Status)

	pauseResp, pauseBody := doAuthJSON(t, http.MethodGet, ts.URL+"/api/v1/system/pause", "")
	require.Equal(t, http.StatusOK, pauseResp.StatusCode, string(pauseBody))
	var pause run.SystemPauseResp
	require.NoError(t, json.Unmarshal(pauseBody, &pause))
	assert.True(t, pause.EStop)
	assert.Equal(t, run.PauseSourceEstop, pause.PauseSource)
	assert.Equal(t, 1, pause.ManualPausedCount)
	assert.Equal(t, run.WorkerEstopStatusUnreachable, pause.WorkerEstopStatus, "reload must retain generation-scoped worker outcomes")
	assert.Equal(t, 2, pause.KilledLeases)
	assert.Equal(t, []string{"worker-b", "worker-hang"}, pause.UnreachableWorkers)
	require.Len(t, pause.WorkerAcks, 1)
	assert.Equal(t, "worker-a", pause.WorkerAcks[0].WorkerAppID)

	badResp, _ := doAuthJSON(t, http.MethodPost, ts.URL+"/api/v1/system/emergency-stop", `{"bogus":true}`)
	assert.Equal(t, http.StatusBadRequest, badResp.StatusCode)

	resumeResp, resumeBody := doAuthJSON(t, http.MethodPost, ts.URL+"/api/v1/system/resume", "")
	require.Equal(t, http.StatusOK, resumeResp.StatusCode, string(resumeBody))
	assert.Equal(t, run.RunStatusRunning, backend.runs["run-a"].Status)
	assert.Equal(t, run.RunStatusPaused, backend.runs["run-manual"].Status)
	assert.Equal(t, run.PauseSourceManual, backend.runs["run-manual"].PauseSource)
	assert.Equal(t, run.RunStatusFailed, backend.runs["run-failed"].Status)
	backend.mu.Lock()
	require.NotEmpty(t, backend.registryEstopCalls)
	assert.False(t, backend.registryEstopCalls[len(backend.registryEstopCalls)-1])
	backend.mu.Unlock()

	afterResp, afterBody := doAuthJSON(t, http.MethodGet, ts.URL+"/api/v1/system/pause", "")
	require.Equal(t, http.StatusOK, afterResp.StatusCode, string(afterBody))
	var after run.SystemPauseResp
	require.NoError(t, json.Unmarshal(afterBody, &after))
	assert.False(t, after.EStop)
	assert.False(t, after.Paused)
}

func TestSystemEmergencyStop_REST_WSBroadcast(t *testing.T) {
	srv, _, _ := newEmergencyStopFixture(t, registry.ProcessRecord{ProcessID: "p-a", AppID: "worker-a"})
	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	b64Token := base64.RawURLEncoding.EncodeToString([]byte(testServerToken))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/v1/ws?topics=sofa.system.events"
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		Subprotocols: []string{"sofa.v1", "sofa.bearer." + b64Token},
	})
	require.NoError(t, err)
	defer func() { _ = conn.Close(websocket.StatusNormalClosure, "done") }()

	type frame struct {
		data []byte
		err  error
	}
	frames := make(chan frame, 8)
	go func() {
		defer close(frames)
		for {
			_, data, readErr := conn.Read(ctx)
			if readErr != nil {
				frames <- frame{err: readErr}
				return
			}
			frames <- frame{data: data}
		}
	}()
	require.NoError(t, conn.Ping(ctx), "websocket must be subscribed before publishing")

	resp, _ := doAuthJSON(t, http.MethodPost, ts.URL+"/api/v1/system/emergency-stop", `{"reason":"ws estop"}`)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	for {
		select {
		case f, ok := <-frames:
			require.True(t, ok, "websocket stream closed before system_pause_changed")
			require.NoError(t, f.err)
			var ev struct {
				Topic   string              `json:"topic"`
				Type    string              `json:"type"`
				Payload run.SystemPauseResp `json:"payload"`
			}
			if err := json.Unmarshal(f.data, &ev); err != nil {
				continue
			}
			if ev.Type == "system_pause_changed" {
				assert.Equal(t, "sofa.system.events", ev.Topic)
				assert.True(t, ev.Payload.EStop)
				assert.True(t, ev.Payload.Paused)
				assert.Equal(t, run.PauseSourceEstop, ev.Payload.PauseSource)
				return
			}
		case <-time.After(10 * time.Second):
			require.FailNow(t, "timed out waiting for system_pause_changed event")
		}
	}
}

func TestSystemEmergencyStop_MCPToolAndResumeLatch(t *testing.T) {
	srv, backend, _ := newEmergencyStopFixture(t, registry.ProcessRecord{ProcessID: "p-a", AppID: "worker-a"})
	seedEmergencyStopRuns(backend)
	ctx := context.Background()

	resp, err := srv.MCPSystemEmergencyStop(ctx, mcpserver.SystemEmergencyStopQuery{Reason: "mcp estop"})
	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.True(t, resp.EStop)
	assert.Equal(t, run.PauseSourceEstop, resp.PauseSource)
	assert.Equal(t, 2, resp.KilledLeases)
	require.Len(t, resp.WorkerAcks, 1)
	assert.Equal(t, run.RunStatusPaused, backend.runs["run-a"].Status)
	assert.Equal(t, run.RunStatusFailed, backend.runs["run-failed"].Status)
	backend.mu.Lock()
	assert.Equal(t, []bool{true}, backend.registryEstopCalls)
	backend.mu.Unlock()

	_, err = srv.MCPSystemResume(ctx)
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusRunning, backend.runs["run-a"].Status)
	backend.mu.Lock()
	require.Len(t, backend.registryEstopCalls, 2)
	assert.True(t, backend.registryEstopCalls[0])
	assert.False(t, backend.registryEstopCalls[1])
	backend.mu.Unlock()
}

func TestCachingBackend_EmergencyStopExtensionForwards(t *testing.T) {
	backend := newMemBackend()
	cached := server.NewCachingBackend(backend, server.StateCacheOptions{})
	ext, ok := any(cached).(server.EmergencyStopExtension)
	require.True(t, ok, "CachingBackend must forward EmergencyStopExtension")
	require.NoError(t, ext.SetRegistryEmergencyStop(context.Background(), true, "cached", 1))
	backend.mu.Lock()
	assert.Equal(t, []uint64{1}, backend.registryEstopGenerations)
	backend.mu.Unlock()
	backend.mu.Lock()
	assert.Equal(t, []bool{true}, backend.registryEstopCalls)
	assert.Equal(t, "cached", backend.registryEstopReason)
	backend.mu.Unlock()
}

func TestSystemEmergencyStop_RegistryLatchOutageReportsErrorAndRecovers(t *testing.T) {
	srv, backend, _ := newEmergencyStopFixture(t, registry.ProcessRecord{ProcessID: "p-a", AppID: "worker-a"})
	backend.registryEstopFailures = 1
	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	resp, body := doAuthJSON(t, http.MethodPost, ts.URL+"/api/v1/system/emergency-stop", `{"reason":"latch outage"}`)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	var out run.SystemPauseResp
	require.NoError(t, json.Unmarshal(body, &out))
	assert.NotEmpty(t, out.RegistryLatchError, "a failed durable registry latch write must be reported, not swallowed")
	assert.NotZero(t, out.Generation)

	require.Eventually(t, func() bool {
		backend.mu.Lock()
		defer backend.mu.Unlock()
		return len(backend.registryEstopCalls) >= 2
	}, 3*time.Second, 10*time.Millisecond, "the server must retry the durable registry latch write")

	getResp, getBody := doAuthJSON(t, http.MethodGet, ts.URL+"/api/v1/system/pause", "")
	require.Equal(t, http.StatusOK, getResp.StatusCode, string(getBody))
	var status run.SystemPauseResp
	require.NoError(t, json.Unmarshal(getBody, &status))
	assert.Empty(t, status.RegistryLatchError, "status reload reconciles and clears a stale latch error")
	assert.True(t, status.EStop)

	resumeResp, resumeBody := doAuthJSON(t, http.MethodPost, ts.URL+"/api/v1/system/resume", "")
	require.Equal(t, http.StatusOK, resumeResp.StatusCode, string(resumeBody))
	var resumed run.SystemPauseResp
	require.NoError(t, json.Unmarshal(resumeBody, &resumed))
	assert.Greater(t, resumed.Generation, out.Generation)
	backend.mu.Lock()
	assert.Equal(t, resumed.Generation, backend.registryEstopGenerations[len(backend.registryEstopGenerations)-1])
	assert.False(t, backend.registryEstopCalls[len(backend.registryEstopCalls)-1])
	backend.mu.Unlock()
}

func TestSystemEmergencyStop_DiscoveryFailureIsUnconfirmedAndPersistsAcrossReload(t *testing.T) {
	lister := &fakeWorkerLister{err: errors.New("registry unavailable")}
	srv, backend, _ := newTestServer(t, func(cfg *server.Config) {
		cfg.Workers = lister
	})
	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	resp, body := doAuthJSON(t, http.MethodPost, ts.URL+"/api/v1/system/emergency-stop", `{"reason":"discovery failure"}`)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	var out run.SystemPauseResp
	require.NoError(t, json.Unmarshal(body, &out))
	assert.Equal(t, run.WorkerEstopStatusDiscoveryFailed, out.WorkerEstopStatus)
	assert.Contains(t, out.WorkerDiscoveryError, "registry unavailable")
	assert.Equal(t, 0, out.KilledLeases)

	backend.mu.Lock()
	require.Len(t, backend.recordedEstopOutcomes, 1)
	assert.True(t, backend.recordedEstopOutcomes[0].DiscoveryFailed)
	assert.Equal(t, out.Generation, backend.recordedEstopOutcomes[0].Generation)
	backend.mu.Unlock()

	getResp, getBody := doAuthJSON(t, http.MethodGet, ts.URL+"/api/v1/system/pause", "")
	require.Equal(t, http.StatusOK, getResp.StatusCode, string(getBody))
	var reloaded run.SystemPauseResp
	require.NoError(t, json.Unmarshal(getBody, &reloaded))
	assert.Equal(t, run.WorkerEstopStatusDiscoveryFailed, reloaded.WorkerEstopStatus,
		"a dashboard reload must not report confirmed zero after failed worker discovery")
	assert.Contains(t, reloaded.WorkerDiscoveryError, "registry unavailable")
}

func TestSystemEmergencyStop_ExtendedRegistryLatchOutageRecovery(t *testing.T) {
	lister := &fakeWorkerLister{resp: &registry.ListProcessesResp{Processes: []registry.ProcessRecord{
		{ProcessID: "p-a", AppID: "worker-a"},
	}}}
	srv, backend, _ := newTestServer(t, func(cfg *server.Config) {
		cfg.Workers = lister
		cfg.RegistryEstopRetryBase = 10 * time.Millisecond
		cfg.RegistryEstopRetryMax = 20 * time.Millisecond
	})
	t.Cleanup(func() { _ = srv.Stop(context.Background()) })
	backend.registryEstopFailures = 6
	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	resp, body := doAuthJSON(t, http.MethodPost, ts.URL+"/api/v1/system/emergency-stop", `{"reason":"extended latch outage"}`)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	var out run.SystemPauseResp
	require.NoError(t, json.Unmarshal(body, &out))
	assert.NotEmpty(t, out.RegistryLatchError)

	require.Eventually(t, func() bool {
		backend.mu.Lock()
		defer backend.mu.Unlock()
		return backend.registryEstopApplied && backend.registryEstopAppliedGen == out.Generation && backend.registryEstopAppliedOn
	}, 12*time.Second, 50*time.Millisecond, "the server must keep retrying beyond a bounded retry budget until the durable latch commits")

	backend.mu.Lock()
	assert.GreaterOrEqual(t, len(backend.registryEstopCalls), 7, "six failed writes plus the successful retry must all be attempted")
	assert.Equal(t, "extended latch outage", backend.registryEstopReason)
	backend.mu.Unlock()
}

func TestSystemEmergencyStop_OverlappingResumeFencesStaleLatchWrite(t *testing.T) {
	srv, backend, _ := newEmergencyStopFixture(t, registry.ProcessRecord{ProcessID: "p-a", AppID: "worker-a"})
	t.Cleanup(func() { _ = srv.Stop(context.Background()) })
	entered := make(chan struct{})
	release := make(chan struct{})
	backend.mu.Lock()
	backend.registryEstopHook = func(enabled bool, generation uint64) {
		if enabled && generation == 1 {
			close(entered)
			<-release
		}
	}
	backend.mu.Unlock()
	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	estopStatus := make(chan int, 1)
	estopErr := make(chan error, 1)
	go func() {
		req, err := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/system/emergency-stop", strings.NewReader(`{"reason":"raced estop"}`))
		if err != nil {
			estopErr <- err
			return
		}
		req.Header.Set("Authorization", "Bearer "+testServerToken)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			estopErr <- err
			return
		}
		_ = resp.Body.Close()
		estopStatus <- resp.StatusCode
	}()

	select {
	case <-entered:
	case err := <-estopErr:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		require.FailNow(t, "E-Stop latch write never started")
	}

	resumeResp, resumeBody := doAuthJSON(t, http.MethodPost, ts.URL+"/api/v1/system/resume", "")
	require.Equal(t, http.StatusOK, resumeResp.StatusCode, string(resumeBody))
	var resumed run.SystemPauseResp
	require.NoError(t, json.Unmarshal(resumeBody, &resumed))
	require.Greater(t, resumed.Generation, uint64(1))

	close(release)
	select {
	case status := <-estopStatus:
		require.Equal(t, http.StatusOK, status)
	case err := <-estopErr:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		require.FailNow(t, "raced E-Stop request never finished")
	}

	backend.mu.Lock()
	assert.True(t, backend.registryEstopApplied)
	assert.Equal(t, resumed.Generation, backend.registryEstopAppliedGen, "newer Resume generation must win over the stale E-Stop write")
	assert.False(t, backend.registryEstopAppliedOn)
	calls := len(backend.registryEstopCalls)
	backend.mu.Unlock()

	require.Never(t, func() bool {
		backend.mu.Lock()
		defer backend.mu.Unlock()
		return len(backend.registryEstopCalls) != calls ||
			backend.registryEstopAppliedGen != resumed.Generation ||
			backend.registryEstopAppliedOn
	}, 200*time.Millisecond, 20*time.Millisecond, "a stale latch write must not be retried forever after the registry fences it")
}
