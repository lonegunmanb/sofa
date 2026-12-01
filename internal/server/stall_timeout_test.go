package server_test

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestStartRunForwardsStallTimeoutDefaults proves that the watchdog defaults configured on
// server.RunStartDefaults survive the POST /api/v1/runs path and reach run.StartRunReq
// unchanged, so the session StallWatchdog is actually armed in production.
func TestStartRunForwardsStallTimeoutDefaults(t *testing.T) {
	t.Parallel()

	srv, backend, _ := newTestServer(t, func(cfg *server.Config) {
		cfg.RunDefaults = server.RunStartDefaults{
			StallTimeout:          server.DefaultStallTimeout,
			WatchdogCheckInterval: server.DefaultWatchdogCheckInterval,
		}
	})
	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	planBytes := buildTestSofaplanBytes(t, `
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
`)

	var mpBuf bytes.Buffer
	mw := multipart.NewWriter(&mpBuf)
	require.NoError(t, mw.WriteField("namespace", "team-stall"))
	require.NoError(t, mw.WriteField("run_id", "run-stall-1"))
	require.NoError(t, mw.WriteField("secrets", `{"GEMINI_API_KEY":"secret-val"}`))
	fw, err := mw.CreateFormFile("plan", "plan.sofaplan")
	require.NoError(t, err)
	_, err = fw.Write(planBytes)
	require.NoError(t, err)
	require.NoError(t, mw.Close())

	req, err := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/runs", &mpBuf)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer test-secret-token-123")
	req.Header.Set("Content-Type", mw.FormDataContentType())

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()

	var body map[string]any
	if resp.StatusCode != http.StatusCreated {
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
	}
	require.Equal(t, http.StatusCreated, resp.StatusCode, "unexpected response: %v", body)

	require.Len(t, backend.startCalls, 1)
	captured := backend.startCalls[0]
	assert.Equal(t, "run-stall-1", captured.RunID)
	assert.Equal(t, 10*time.Minute, captured.StallTimeout, "watchdog must be armed for 10m by default")
	assert.Equal(t, time.Second, captured.WatchdogCheckInterval, "watchdog must poll once per second by default")
}
