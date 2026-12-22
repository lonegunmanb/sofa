package server_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/lonegunmanb/sofa/internal/actor/config"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/mcpserver"
	"github.com/lonegunmanb/sofa/internal/server"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testServerToken = "test-secret-token-123"

func newAuthedRequest(t *testing.T, method, url, body string) *http.Request {
	t.Helper()
	var reader *strings.Reader
	if body == "" {
		reader = strings.NewReader("")
	} else {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, url, reader)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+testServerToken)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	return req
}

func doAuthJSON(t *testing.T, method, url, body string) (*http.Response, []byte) {
	t.Helper()
	resp, err := http.DefaultClient.Do(newAuthedRequest(t, method, url, body))
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	var buf bytes.Buffer
	_, err = buf.ReadFrom(resp.Body)
	require.NoError(t, err)
	return resp, buf.Bytes()
}

func TestSystemPause_REST_ManualIsolationAndGuards(t *testing.T) {
	srv, backend, _ := newTestServer(t, nil)
	backend.runs["run-a"] = &run.GetRunStateResp{RunID: "run-a", Status: run.RunStatusPaused, ManualPaused: true, PauseSource: run.PauseSourceManual}
	backend.runs["run-b"] = &run.GetRunStateResp{RunID: "run-b", Status: run.RunStatusRunning}
	backend.runs["run-c"] = &run.GetRunStateResp{RunID: "run-c", Status: run.RunStatusFailed}
	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	// GET initial status: not paused.
	resp, raw := doAuthJSON(t, http.MethodGet, ts.URL+"/api/v1/system/pause", "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var status run.SystemPauseResp
	require.NoError(t, json.Unmarshal(raw, &status))
	assert.False(t, status.Paused)

	// Invalid grace input and mode rejection.
	resp, _ = doAuthJSON(t, http.MethodPost, ts.URL+"/api/v1/system/pause", `{"immediate":true,"grace_seconds":5}`)
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	resp, _ = doAuthJSON(t, http.MethodPost, ts.URL+"/api/v1/system/pause", `{"grace_seconds":0}`)
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	resp, _ = doAuthJSON(t, http.MethodPost, ts.URL+"/api/v1/system/pause", `{"mode":"immediate"}`)
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	require.Empty(t, backend.systemPauses, "invalid requests must not reach the backend")

	// Global pause: only run-b is affected; run-a stays manual, run-c failed.
	resp, raw = doAuthJSON(t, http.MethodPost, ts.URL+"/api/v1/system/pause", `{"reason":"maintenance","immediate":true}`)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var pauseResp run.SystemPauseResp
	require.NoError(t, json.Unmarshal(raw, &pauseResp))
	assert.True(t, pauseResp.Paused)
	assert.Equal(t, "maintenance", pauseResp.Reason)
	assert.Equal(t, []string{"run-b"}, pauseResp.AffectedRunIDs)
	assert.Equal(t, 1, pauseResp.GlobalPausedCount)
	assert.Equal(t, 1, pauseResp.ManualPausedCount)
	assert.True(t, backend.runs["run-a"].ManualPaused)
	assert.Equal(t, run.PauseSourceManual, backend.runs["run-a"].PauseSource)
	assert.Equal(t, run.RunStatusPaused, backend.runs["run-a"].Status)
	assert.Equal(t, run.PauseSourceGlobal, backend.runs["run-b"].PauseSource)
	assert.Equal(t, run.RunStatusPaused, backend.runs["run-b"].Status)
	assert.Equal(t, run.RunStatusFailed, backend.runs["run-c"].Status)

	// Idempotent second pause keeps the lock and reports the same counts.
	resp, raw = doAuthJSON(t, http.MethodPost, ts.URL+"/api/v1/system/pause", `{"immediate":true}`)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var second run.SystemPauseResp
	require.NoError(t, json.Unmarshal(raw, &second))
	assert.True(t, second.Paused)
	assert.Empty(t, second.AffectedRunIDs)
	assert.Equal(t, 1, second.GlobalPausedCount)
	assert.Equal(t, 1, second.ManualPausedCount)

	// Single-run resume is blocked with 409 SYSTEM_PAUSED while globally paused.
	resp, raw = doAuthJSON(t, http.MethodPost, ts.URL+"/api/v1/runs/run-b/resume", "")
	assert.Equal(t, http.StatusConflict, resp.StatusCode)
	var guard struct {
		Error     string `json:"error"`
		ErrorCode string `json:"error_code"`
	}
	require.NoError(t, json.Unmarshal(raw, &guard))
	assert.Equal(t, run.ErrCodeSystemPaused, guard.ErrorCode)
	assert.NotEmpty(t, guard.Error)
	assert.Empty(t, backend.resumeCalls)

	// New run submissions are rejected with 409 SYSTEM_PAUSED before preflight/StartRun.
	submitReq, err := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/runs?run_id=run-new", bytes.NewReader([]byte("not-a-valid-archive")))
	require.NoError(t, err)
	submitReq.Header.Set("Authorization", "Bearer "+testServerToken)
	submitReq.Header.Set("Content-Type", "application/octet-stream")
	submitResp, err := http.DefaultClient.Do(submitReq)
	require.NoError(t, err)
	submitRaw, err := readAll(submitResp)
	require.NoError(t, err)
	assert.Equal(t, http.StatusConflict, submitResp.StatusCode)
	require.NoError(t, json.Unmarshal(submitRaw, &guard))
	assert.Equal(t, run.ErrCodeSystemPaused, guard.ErrorCode)
	assert.Empty(t, backend.startCalls)

	// Global resume: only run-b resumes; run-a stays manual PAUSED, run-c stays FAILED.
	resp, raw = doAuthJSON(t, http.MethodPost, ts.URL+"/api/v1/system/resume", "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var resumeResp run.SystemPauseResp
	require.NoError(t, json.Unmarshal(raw, &resumeResp))
	assert.False(t, resumeResp.Paused)
	assert.Equal(t, []string{"run-b"}, resumeResp.ResumedRunIDs)
	assert.Equal(t, run.RunStatusRunning, backend.runs["run-b"].Status)
	assert.Empty(t, backend.runs["run-b"].PauseSource)
	assert.True(t, backend.runs["run-a"].ManualPaused)
	assert.Equal(t, run.PauseSourceManual, backend.runs["run-a"].PauseSource)
	assert.Equal(t, run.RunStatusPaused, backend.runs["run-a"].Status)
	assert.Equal(t, run.RunStatusFailed, backend.runs["run-c"].Status)
	assert.Equal(t, 1, backend.systemResumes)
}

func TestSystemPause_REST_WSBroadcast(t *testing.T) {
	srv, _, _ := newTestServer(t, nil)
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
	// The hub registers the subscriber after the handshake; a successful Ping is answered only
	// after subscription and the server read loop are live, so the pause event cannot be missed.
	require.NoError(t, conn.Ping(ctx), "websocket must be subscribed before publishing")

	resp, _ := doAuthJSON(t, http.MethodPost, ts.URL+"/api/v1/system/pause", `{"immediate":true}`)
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
				assert.True(t, ev.Payload.Paused)
				return
			}
		case <-time.After(10 * time.Second):
			require.FailNow(t, "timed out waiting for system_pause_changed event")
		}
	}
}

func TestSystemPause_MCPGuards(t *testing.T) {
	srv, backend, _ := newTestServer(t, nil)
	backend.systemPause = &run.SystemPauseState{Paused: true, Reason: "maintenance"}
	backend.runs["run-b"] = &run.GetRunStateResp{RunID: "run-b", Status: run.RunStatusPaused, ManualPaused: true, PauseSource: run.PauseSourceGlobal}

	ctx := context.Background()
	_, err := srv.MCPResumeRun(ctx, mcpserver.RunLifecycleQuery{RunID: "run-b"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "globally paused")
	assert.Empty(t, backend.resumeCalls)

	_, err = srv.MCPForkRun(ctx, mcpserver.ForkRunQuery{RunID: "run-b"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "globally paused")

	status, err := srv.MCPSystemPauseStatus(ctx)
	require.NoError(t, err)
	require.True(t, status.Paused)
	assert.Equal(t, 1, status.GlobalPausedCount)

	resumed, err := srv.MCPSystemResume(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{"run-b"}, resumed.ResumedRunIDs)
}

func readAll(resp *http.Response) ([]byte, error) {
	defer func() { _ = resp.Body.Close() }()
	var buf bytes.Buffer
	_, err := buf.ReadFrom(resp.Body)
	return buf.Bytes(), err
}

const lateRacePausePlanHCL = `
source "repo" {
  url    = "https://example.com/repo.git"
  branch = "main"
}
sandbox "sb" {
  runtime = "podman"
  image   = "alpine:latest"
}
model_provider "gemini" {
  type        = "openai"
  endpoint    = "https://generativelanguage.googleapis.com"
  api_key_ref = "GEMINI_API_KEY"
}
harness "copilot" {}
worker "step1" {
  upstream      = source.repo
  model         = "gemini-2.5-pro"
  system_prompt = "hi"
}
`

type trackingBlobStore struct {
	blob.Store
	mu      sync.Mutex
	putKeys []string
	deleted []string
}

func (s *trackingBlobStore) Put(ctx context.Context, key string, r io.Reader, expectedSHA256 string) (blob.ObjectMeta, error) {
	meta, err := s.Store.Put(ctx, key, r, expectedSHA256)
	if err == nil {
		s.mu.Lock()
		s.putKeys = append(s.putKeys, key)
		s.mu.Unlock()
	}
	return meta, err
}

func (s *trackingBlobStore) Delete(ctx context.Context, key string) error {
	err := s.Store.Delete(ctx, key)
	s.mu.Lock()
	s.deleted = append(s.deleted, key)
	s.mu.Unlock()
	return err
}

func (s *trackingBlobStore) snapshot() (puts, deleted []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.putKeys), slices.Clone(s.deleted)
}

func buildLateRaceRunMultipart(t *testing.T, runID string, planBytes []byte) (*bytes.Buffer, string) {
	t.Helper()
	var mpBuf bytes.Buffer
	mw := multipart.NewWriter(&mpBuf)
	require.NoError(t, mw.WriteField("namespace", "default"))
	require.NoError(t, mw.WriteField("run_id", runID))
	require.NoError(t, mw.WriteField("envs", `{"LOG_LEVEL":"debug"}`))
	require.NoError(t, mw.WriteField("secrets", `{"GEMINI_API_KEY":"secret-val"}`))
	fw, err := mw.CreateFormFile("plan", "plan.sofaplan")
	require.NoError(t, err)
	_, err = fw.Write(planBytes)
	require.NoError(t, err)
	require.NoError(t, mw.Close())
	return &mpBuf, mw.FormDataContentType()
}

func postRunMultipart(t *testing.T, url string, body io.Reader, contentType string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url+"/api/v1/runs", body)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+testServerToken)
	req.Header.Set("Content-Type", contentType)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	raw, err := readAll(resp)
	require.NoError(t, err)
	return resp, raw
}

func memBackendRunScopeEntryCount(b *memBackend, runID string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	count := 0
	for _, e := range b.envs {
		if e.Scope == config.ScopeRun && e.RunID == runID {
			count++
		}
	}
	for _, s := range b.secrets {
		if s.meta.Scope == config.ScopeRun && s.meta.RunID == runID {
			count++
		}
	}
	return count
}

func assertLateRaceRunRejectedAndCleaned(
	t *testing.T,
	backend *memBackend,
	tracked *trackingBlobStore,
	runID string,
) {
	t.Helper()
	assert.NotContains(t, backend.runs, runID, "rejected submission must not create run state")
	assert.Zero(t, memBackendRunScopeEntryCount(backend, runID), "staged run-scope config must be cleaned up")
	puts, deleted := tracked.snapshot()
	require.Len(t, puts, 1, "submission stages exactly one plan archive before the late gate")
	assert.Contains(t, deleted, puts[0], "late rejection must delete the staged blob")
	_, statErr := tracked.Stat(context.Background(), puts[0])
	assert.ErrorIs(t, statErr, blob.ErrNotFound)
}

func TestSystemPause_RunSubmitLateRaceRejectsAndCleansUp(t *testing.T) {
	var tracked *trackingBlobStore
	srv, backend, _ := newTestServer(t, func(c *server.Config) {
		tracked = &trackingBlobStore{Store: c.BlobStore}
		c.BlobStore = tracked
	})
	planBytes := buildTestSofaplanBytes(t, lateRacePausePlanHCL)
	hookErr := make(chan error, 1)
	backend.systemPauseStatusHook = func(call int) {
		if call == 1 {
			_, err := backend.SystemPause(context.Background(), &run.SystemPauseReq{Reason: "maintenance", Immediate: true})
			hookErr <- err
		}
	}
	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	body, contentType := buildLateRaceRunMultipart(t, "run-late-pause", planBytes)
	resp, raw := postRunMultipart(t, ts.URL, body, contentType)
	require.NoError(t, <-hookErr)

	assert.Equal(t, http.StatusConflict, resp.StatusCode, string(raw))
	var guard struct {
		Error     string `json:"error"`
		ErrorCode string `json:"error_code"`
	}
	require.NoError(t, json.Unmarshal(raw, &guard))
	assert.Equal(t, run.ErrCodeSystemPaused, guard.ErrorCode)
	assert.NotEmpty(t, guard.Error)
	assert.Empty(t, backend.startCalls, "StartRun must not be called after the pause commits in flight")
	assertLateRaceRunRejectedAndCleaned(t, backend, tracked, "run-late-pause")
}

func TestSystemPause_RunSubmitLateGateReadErrorReturns503(t *testing.T) {
	var tracked *trackingBlobStore
	srv, backend, _ := newTestServer(t, func(c *server.Config) {
		tracked = &trackingBlobStore{Store: c.BlobStore}
		c.BlobStore = tracked
	})
	planBytes := buildTestSofaplanBytes(t, lateRacePausePlanHCL)
	gateErr := errors.New("operator actor unavailable")
	backend.systemPauseStatusHook = func(call int) {
		if call == 1 {
			backend.setSystemPauseStatusErr(gateErr)
		}
	}
	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	body, contentType := buildLateRaceRunMultipart(t, "run-late-read-err", planBytes)
	resp, raw := postRunMultipart(t, ts.URL, body, contentType)

	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode, string(raw))
	assert.Contains(t, string(raw), "unable to read system pause state")
	assert.Empty(t, backend.startCalls)
	assertLateRaceRunRejectedAndCleaned(t, backend, tracked, "run-late-read-err")
}

func TestSystemPause_RunSubmitBackendSystemPausedMaps409(t *testing.T) {
	var tracked *trackingBlobStore
	srv, backend, _ := newTestServer(t, func(c *server.Config) {
		tracked = &trackingBlobStore{Store: c.BlobStore}
		c.BlobStore = tracked
	})
	planBytes := buildTestSofaplanBytes(t, lateRacePausePlanHCL)
	backend.startRunErr = run.ErrSystemPaused
	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	body, contentType := buildLateRaceRunMultipart(t, "run-backend-paused", planBytes)
	resp, raw := postRunMultipart(t, ts.URL, body, contentType)

	assert.Equal(t, http.StatusConflict, resp.StatusCode, string(raw))
	var guard struct {
		ErrorCode string `json:"error_code"`
	}
	require.NoError(t, json.Unmarshal(raw, &guard))
	assert.Equal(t, run.ErrCodeSystemPaused, guard.ErrorCode)
	require.Len(t, backend.startCalls, 1, "the backend gate was reached, so it must be the rejection source")
	assertLateRaceRunRejectedAndCleaned(t, backend, tracked, "run-backend-paused")
}
