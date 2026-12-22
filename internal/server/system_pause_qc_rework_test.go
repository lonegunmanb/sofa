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
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSystemPause_REST_LateResumeAndRerunRefusalsMap409(t *testing.T) {
	cases := []struct {
		name       string
		method     string
		path       string
		body       string
		pauseResp  *run.ResumeRunResp
		resumeErr  error
		rerunResp  *run.RerunNodeResp
		rerunErr   error
		wantResume int
	}{
		{
			name:      "rerun response error code",
			method:    http.MethodPost,
			path:      "/api/v1/runs/run-late/nodes/worker.a/rerun",
			body:      `{"reason":"retry"}`,
			rerunResp: &run.RerunNodeResp{Accepted: false, ErrorCode: run.ErrCodeSystemPaused, ErrorMessage: "system is globally paused; retry after resume"},
		},
		{
			name:     "rerun backend sentinel error",
			method:   http.MethodPost,
			path:     "/api/v1/runs/run-late/nodes/worker.a/rerun",
			body:     `{"reason":"retry"}`,
			rerunErr: run.ErrSystemPaused,
		},
		{
			name:       "resume response error code",
			method:     http.MethodPost,
			path:       "/api/v1/runs/run-late/resume",
			pauseResp:  &run.ResumeRunResp{ErrorCode: run.ErrCodeSystemPaused, ErrorMessage: "system is globally paused; resume the system before resuming runs"},
			wantResume: 1,
		},
		{
			name:       "resume backend sentinel error",
			method:     http.MethodPost,
			path:       "/api/v1/runs/run-late/resume",
			resumeErr:  run.ErrSystemPaused,
			wantResume: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, backend, _ := newTestServer(t, nil)
			backend.runs["run-late"] = &run.GetRunStateResp{RunID: "run-late", Status: run.RunStatusPaused, ManualPaused: true, PauseSource: run.PauseSourceManual}
			backend.rerunResp = tc.rerunResp
			backend.rerunErr = tc.rerunErr
			backend.resumeResp = tc.pauseResp
			backend.resumeErr = tc.resumeErr
			ts := httptest.NewServer(srv.PublicHandler())
			defer ts.Close()

			resp, raw := doAuthJSON(t, tc.method, ts.URL+tc.path, tc.body)
			assert.Equal(t, http.StatusConflict, resp.StatusCode, string(raw))
			var payload struct {
				Error     string `json:"error"`
				ErrorCode string `json:"error_code"`
			}
			require.NoError(t, json.Unmarshal(raw, &payload))
			assert.Equal(t, run.ErrCodeSystemPaused, payload.ErrorCode)
			assert.NotEmpty(t, payload.Error)
			assert.Len(t, backend.resumeCalls, tc.wantResume)
		})
	}
}

func TestSystemPause_ParkedUploadReturns201AndRetainsPlanAndScopedInputs(t *testing.T) {
	var tracked *trackingBlobStore
	srv, backend, _ := newTestServer(t, func(c *server.Config) {
		tracked = &trackingBlobStore{Store: c.BlobStore}
		c.BlobStore = tracked
	})
	backend.startRunParked = true
	planBytes := buildTestSofaplanBytes(t, lateRacePausePlanHCL)
	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	body, contentType := buildLateRaceRunMultipart(t, "run-parked", planBytes)
	resp, raw := postRunMultipart(t, ts.URL, body, contentType)

	require.Equal(t, http.StatusCreated, resp.StatusCode, string(raw))
	var payload map[string]any
	require.NoError(t, json.Unmarshal(raw, &payload))
	assert.Equal(t, "run-parked", payload["run_id"])
	assert.Equal(t, true, payload["parked"], "a late Pause All after admission must report the parked run, not a 409")
	assert.Contains(t, backend.runs, "run-parked", "the admitted run must remain registered")
	assert.Equal(t, 2, memBackendRunScopeEntryCount(backend, "run-parked"),
		"the winning upload's scoped env and secret must be preserved for the admitted run")
	puts, deleted := tracked.snapshot()
	require.Len(t, puts, 1)
	assert.NotContains(t, deleted, puts[0], "an admitted parked run must retain its durable plan archive")
	_, statErr := tracked.Stat(context.Background(), puts[0])
	require.NoError(t, statErr)
}

func TestSystemPause_WSHubForwardsProgressEvent(t *testing.T) {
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
	require.NoError(t, conn.Ping(ctx))

	updatedAt := time.Date(2026, 5, 6, 7, 8, 9, 0, time.UTC)
	progress := run.SystemPauseResp{
		Paused:         true,
		Reason:         "maintenance",
		Generation:     4,
		Revision:       9,
		UpdatedAt:      updatedAt,
		PendingRunIDs:  []string{"run-pending"},
		PendingCount:   1,
		FailedRuns:     map[string]string{"run-failed": "sidecar unavailable"},
		AffectedRunIDs: []string{"run-ok"},
	}
	raw, err := json.Marshal(progress)
	require.NoError(t, err)
	require.NoError(t, srv.HandlePubSubEvent(context.Background(), run.DefaultSystemEventsTopic, raw))

	for {
		select {
		case f, ok := <-frames:
			require.True(t, ok, "websocket stream closed before system_pause_changed")
			require.NoError(t, f.err)
			var ev struct {
				Topic     string              `json:"topic"`
				Type      string              `json:"type"`
				Timestamp time.Time           `json:"timestamp"`
				Payload   run.SystemPauseResp `json:"payload"`
			}
			if err := json.Unmarshal(f.data, &ev); err != nil {
				continue
			}
			if ev.Type != "system_pause_changed" {
				continue
			}
			assert.Equal(t, run.DefaultSystemEventsTopic, ev.Topic)
			assert.True(t, updatedAt.Equal(ev.Timestamp))
			assert.Equal(t, progress.Revision, ev.Payload.Revision)
			assert.Equal(t, []string{"run-pending"}, ev.Payload.PendingRunIDs)
			assert.Equal(t, 1, ev.Payload.PendingCount)
			assert.Equal(t, map[string]string{"run-failed": "sidecar unavailable"}, ev.Payload.FailedRuns)
			return
		case <-ctx.Done():
			require.FailNow(t, "timed out waiting for forwarded system_pause_changed event")
		}
	}
}

func requireSystemPausedProtocolError(t *testing.T, err error, wantMessage string) {
	t.Helper()
	require.Error(t, err)
	var protocolErr *mcpserver.ProtocolError
	require.True(t, errors.As(err, &protocolErr), "expected *mcpserver.ProtocolError, got %T: %v", err, err)
	assert.Equal(t, mcpserver.CodeForbidden, protocolErr.Code)
	assert.Equal(t, run.ErrCodeSystemPaused, protocolErr.Data["error_code"])
	if wantMessage != "" {
		assert.Equal(t, wantMessage, protocolErr.Message)
	} else {
		assert.Contains(t, protocolErr.Message, "globally paused")
	}
}

func TestSystemPause_MCPEarlyAndLateRefusalsPreserveProtocolError(t *testing.T) {
	srv, backend, _ := newTestServer(t, nil)
	backend.runs["run-b"] = &run.GetRunStateResp{RunID: "run-b", Status: run.RunStatusPaused, ManualPaused: true, PauseSource: run.PauseSourceGlobal}
	backend.systemPause = &run.SystemPauseState{Paused: true, Reason: "maintenance"}
	ctx := context.Background()

	_, err := srv.MCPResumeRun(ctx, mcpserver.RunLifecycleQuery{RunID: "run-b"})
	requireSystemPausedProtocolError(t, err, "")
	_, err = srv.MCPForkRun(ctx, mcpserver.ForkRunQuery{RunID: "run-b"})
	requireSystemPausedProtocolError(t, err, "")
	_, err = srv.MCPDivergeNode(ctx, mcpserver.DivergeNodeQuery{RunID: "run-b", NodeAddr: "worker.a"})
	requireSystemPausedProtocolError(t, err, "")
	_, err = srv.MCPRerunNode(ctx, mcpserver.RerunNodeQuery{RunID: "run-b", NodeAddr: "worker.a"})
	requireSystemPausedProtocolError(t, err, "")

	// Late refusals: the preflight saw no lock, but the authoritative operation refused.
	backend.systemPause = nil
	backend.resumeResp = &run.ResumeRunResp{ErrorCode: run.ErrCodeSystemPaused, ErrorMessage: "late resume refusal"}
	_, err = srv.MCPResumeRun(ctx, mcpserver.RunLifecycleQuery{RunID: "run-b"})
	requireSystemPausedProtocolError(t, err, "late resume refusal")

	backend.resumeResp = nil
	backend.resumeErr = run.ErrSystemPaused
	_, err = srv.MCPResumeRun(ctx, mcpserver.RunLifecycleQuery{RunID: "run-b"})
	requireSystemPausedProtocolError(t, err, "")

	backend.rerunResp = &run.RerunNodeResp{Accepted: false, ErrorCode: run.ErrCodeSystemPaused, ErrorMessage: "late rerun refusal"}
	_, err = srv.MCPRerunNode(ctx, mcpserver.RerunNodeQuery{RunID: "run-b", NodeAddr: "worker.a"})
	requireSystemPausedProtocolError(t, err, "late rerun refusal")

	backend.rerunResp = nil
	backend.rerunErr = run.ErrSystemPaused
	_, err = srv.MCPRerunNode(ctx, mcpserver.RerunNodeQuery{RunID: "run-b", NodeAddr: "worker.a"})
	requireSystemPausedProtocolError(t, err, "")

	// Fork and diverge return the shared-orchestration typed API error, which MCPWriteError maps
	// onto the same structured SYSTEM_PAUSED protocol refusal.
	requireSystemPausedProtocolError(t, server.MCPWriteError(server.RunBackendAPIError(run.ErrSystemPaused)), "")
	requireSystemPausedProtocolError(t, server.MCPWriteError(&server.APIError{Status: http.StatusConflict, Cause: run.ErrSystemPaused}), "")
}
