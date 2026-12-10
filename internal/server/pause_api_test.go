package server_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newPauseAPIServer(t *testing.T) (string, *memBackend) {
	t.Helper()
	srv, backend, _ := newTestServer(t, nil)
	backend.runs["run-1"] = &run.GetRunStateResp{RunID: "run-1", Namespace: "default", Status: run.RunStatusRunning}
	ts := httptest.NewServer(srv.PublicHandler())
	t.Cleanup(ts.Close)
	return ts.URL, backend
}

func postPause(t *testing.T, baseURL, path string, body io.Reader) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, baseURL+path, body)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer test-secret-token-123")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, raw
}

func requirePauseError(t *testing.T, status int, raw []byte, want string) {
	t.Helper()
	require.Equal(t, http.StatusBadRequest, status, string(raw))
	var body struct {
		Error string `json:"error"`
	}
	require.NoError(t, json.Unmarshal(raw, &body))
	assert.Equal(t, want, body.Error)
}

func TestPauseRun_NoBodyNoGrace(t *testing.T) {
	baseURL, backend := newPauseAPIServer(t)
	status, raw := postPause(t, baseURL, "/api/v1/runs/run-1/pause", nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Equal(t, []string{"run-1:none"}, backend.pauseCalls)
}

func TestPauseRun_GraceSecondsFromBody(t *testing.T) {
	baseURL, backend := newPauseAPIServer(t)
	status, raw := postPause(t, baseURL, "/api/v1/runs/run-1/pause", strings.NewReader(`{"grace_seconds":30}`))
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Equal(t, []string{"run-1:30"}, backend.pauseCalls)
}

func TestPauseRun_GraceSecondsFromQueryWinsOverBody(t *testing.T) {
	baseURL, backend := newPauseAPIServer(t)
	status, raw := postPause(t, baseURL, "/api/v1/runs/run-1/pause?grace_seconds=5", strings.NewReader(`{"grace_seconds":30}`))
	require.Equal(t, http.StatusOK, status, string(raw))
	assert.Equal(t, []string{"run-1:5"}, backend.pauseCalls)
}

func TestPauseRun_ModeQueryRejected(t *testing.T) {
	baseURL, backend := newPauseAPIServer(t)
	status, raw := postPause(t, baseURL, "/api/v1/runs/run-1/pause?mode=planned", nil)
	requirePauseError(t, status, raw, "pause mode is no longer supported; use grace_seconds or immediate")
	assert.Empty(t, backend.pauseCalls)
}

func TestPauseRun_ModeBodyRejected(t *testing.T) {
	baseURL, backend := newPauseAPIServer(t)
	status, raw := postPause(t, baseURL, "/api/v1/runs/run-1/pause", strings.NewReader(`{"mode":"immediate"}`))
	requirePauseError(t, status, raw, "pause mode is no longer supported; use grace_seconds or immediate")
	assert.Empty(t, backend.pauseCalls)
}

func TestPauseRun_InvalidGraceRejected(t *testing.T) {
	for _, tc := range []struct {
		name  string
		query string
		want  string
	}{
		{name: "non-integer", query: "abc", want: `invalid grace_seconds "abc"`},
		{name: "zero", query: "0", want: "invalid grace_seconds 0 (must be > 0)"},
		{name: "negative", query: "-1", want: "invalid grace_seconds -1 (must be > 0)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			baseURL, backend := newPauseAPIServer(t)
			status, raw := postPause(t, baseURL, "/api/v1/runs/run-1/pause?grace_seconds="+tc.query, nil)
			requirePauseError(t, status, raw, tc.want)
			assert.Empty(t, backend.pauseCalls)
		})
	}
}

func TestPauseRun_ImmediateFromBodyAndQuery(t *testing.T) {
	t.Run("body", func(t *testing.T) {
		baseURL, backend := newPauseAPIServer(t)
		status, raw := postPause(t, baseURL, "/api/v1/runs/run-1/pause", strings.NewReader(`{"immediate":true}`))
		require.Equal(t, http.StatusOK, status, string(raw))
		assert.Equal(t, []string{"run-1:immediate"}, backend.pauseCalls)
	})
	t.Run("query", func(t *testing.T) {
		baseURL, backend := newPauseAPIServer(t)
		status, raw := postPause(t, baseURL, "/api/v1/runs/run-1/pause?immediate=true", nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		assert.Equal(t, []string{"run-1:immediate"}, backend.pauseCalls)
	})
}

func TestPauseRun_ImmediateAndGraceRejected(t *testing.T) {
	t.Run("query", func(t *testing.T) {
		baseURL, backend := newPauseAPIServer(t)
		status, raw := postPause(t, baseURL, "/api/v1/runs/run-1/pause?immediate=true&grace_seconds=5", nil)
		requirePauseError(t, status, raw, "immediate and grace_seconds are mutually exclusive")
		assert.Empty(t, backend.pauseCalls)
	})
	t.Run("body", func(t *testing.T) {
		baseURL, backend := newPauseAPIServer(t)
		status, raw := postPause(t, baseURL, "/api/v1/runs/run-1/pause", strings.NewReader(`{"immediate":true,"grace_seconds":5}`))
		requirePauseError(t, status, raw, "immediate and grace_seconds are mutually exclusive")
		assert.Empty(t, backend.pauseCalls)
	})
	t.Run("invalid immediate", func(t *testing.T) {
		baseURL, backend := newPauseAPIServer(t)
		status, raw := postPause(t, baseURL, "/api/v1/runs/run-1/pause?immediate=maybe", nil)
		requirePauseError(t, status, raw, `invalid immediate "maybe"`)
		assert.Empty(t, backend.pauseCalls)
	})
}

func TestPauseRun_UnknownBodyFieldRejected(t *testing.T) {
	baseURL, backend := newPauseAPIServer(t)
	status, raw := postPause(t, baseURL, "/api/v1/runs/run-1/pause", strings.NewReader(`{"unknown":true}`))
	require.Equal(t, http.StatusBadRequest, status, string(raw))
	assert.Contains(t, string(raw), "invalid json body:")
	assert.Empty(t, backend.pauseCalls)
}

func TestResumeRun_QueuedFlagPassedThrough(t *testing.T) {
	baseURL, backend := newPauseAPIServer(t)
	backend.resumeQueued = true
	status, raw := postPause(t, baseURL, "/api/v1/runs/run-1/resume", nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	var body map[string]any
	require.NoError(t, json.Unmarshal(raw, &body))
	assert.Equal(t, true, body["queued"])
}
