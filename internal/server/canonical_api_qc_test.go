package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/server"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSlice215cCanonicalAPIEndToEndPreflightWSRunPreviewAndDelete retains the public-API
// assertions from the retired real-Dapr server integration test on the canonical server seam:
// preflight keeps write-only secret values out of run reads and blocks missing-key submissions,
// live run/log PubSub fan-out reaches a run-filtered WebSocket subscriber, artifact preview is
// served with the CSP sandbox, and delete flows through the backend.
func TestSlice215cCanonicalAPIEndToEndPreflightWSRunPreviewAndDelete(t *testing.T) {
	srv, backend, store := newTestServer(t, nil)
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

	reqMissing, err := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/runs?run_id=run-qc-api", bytes.NewReader(planBytes))
	require.NoError(t, err)
	reqMissing.Header.Set("Authorization", testAuthHeader())
	reqMissing.Header.Set("Content-Type", "application/octet-stream")
	respMissing, err := http.DefaultClient.Do(reqMissing)
	require.NoError(t, err)
	_ = respMissing.Body.Close()
	assert.Equal(t, http.StatusUnprocessableEntity, respMissing.StatusCode)
	assert.Empty(t, backend.startCalls)
	assert.Empty(t, backend.secrets, "a rejected preflight must not persist write-only secrets")

	var mp bytes.Buffer
	mw := multipart.NewWriter(&mp)
	require.NoError(t, mw.WriteField("run_id", "run-qc-api"))
	require.NoError(t, mw.WriteField("secrets", `{"GEMINI_API_KEY":"write-only-secret-value"}`))
	fw, err := mw.CreateFormFile("plan", "plan.sofaplan")
	require.NoError(t, err)
	_, err = fw.Write(planBytes)
	require.NoError(t, err)
	require.NoError(t, mw.Close())

	reqSubmit, err := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/runs", &mp)
	require.NoError(t, err)
	reqSubmit.Header.Set("Authorization", testAuthHeader())
	reqSubmit.Header.Set("Content-Type", mw.FormDataContentType())
	respSubmit, err := http.DefaultClient.Do(reqSubmit)
	require.NoError(t, err)
	submitBody, err := io.ReadAll(respSubmit.Body)
	_ = respSubmit.Body.Close()
	require.NoError(t, err)
	assert.Equal(t, http.StatusCreated, respSubmit.StatusCode)
	assert.NotContains(t, string(submitBody), "write-only-secret-value")
	require.Len(t, backend.startCalls, 1)

	// Run read must expose only redacted metadata, never the write-only plaintext.
	reqRun, err := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/runs/run-qc-api", nil)
	require.NoError(t, err)
	reqRun.Header.Set("Authorization", testAuthHeader())
	respRun, err := http.DefaultClient.Do(reqRun)
	require.NoError(t, err)
	runBody, err := io.ReadAll(respRun.Body)
	_ = respRun.Body.Close()
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, respRun.StatusCode)
	assert.NotContains(t, string(runBody), "write-only-secret-value")

	// Artifact preview from the configured blob store carries the strict CSP envelope.
	ctx := context.Background()
	blobKey := "runs/run-qc-api/artifacts/art-qc.html"
	_, err = store.Put(ctx, blobKey, strings.NewReader("<html><body>qc-preview</body></html>"), "")
	require.NoError(t, err)
	backend.runs["run-qc-api"] = &run.GetRunStateResp{
		RunID: "run-qc-api",
		Nodes: []run.NodeRunSummary{{
			CanonicalAddress: "worker.step1",
			Artifacts: []artifact.PublishedArtifact{{
				ID:      "art-qc",
				Name:    "preview",
				Type:    "file",
				RelPath: "preview.html",
				BlobKey: blobKey,
			}},
		}},
	}
	reqArt, err := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/runs/run-qc-api/artifacts/art-qc/content", nil)
	require.NoError(t, err)
	reqArt.Header.Set("Authorization", testAuthHeader())
	respArt, err := http.DefaultClient.Do(reqArt)
	require.NoError(t, err)
	artBody, err := io.ReadAll(respArt.Body)
	_ = respArt.Body.Close()
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, respArt.StatusCode)
	assert.Contains(t, string(artBody), "qc-preview")
	assert.Equal(t, expectedCSPHeader, respArt.Header.Get("Content-Security-Policy"))

	// Live log fan-out reaches a run-filtered WebSocket subscriber.
	wsCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/v1/ws?run_id=run-qc-api"
	hdr := http.Header{"Authorization": []string{testAuthHeader()}}
	conn, _, err := websocket.Dial(wsCtx, wsURL, &websocket.DialOptions{HTTPHeader: hdr})
	require.NoError(t, err)
	defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()
	events := make(chan server.WSEvent, 64)
	go func() {
		for {
			_, data, readErr := conn.Read(wsCtx)
			if readErr != nil {
				close(events)
				return
			}
			var ev server.WSEvent
			if json.Unmarshal(data, &ev) != nil {
				close(events)
				return
			}
			events <- ev
		}
	}()
	require.NoError(t, conn.Ping(wsCtx))
	require.NoError(t, srv.HandlePubSubEvent(ctx, runner.EventsTopic,
		[]byte(`{"run_id":"run-qc-api","node_addr":"worker.step1","kind":"assistant_message","text":"live-log"}`)))
	select {
	case ev, ok := <-events:
		require.True(t, ok)
		assert.Equal(t, "run-qc-api", ev.RunID)
		assert.Equal(t, "worker.step1", ev.NodeAddr)
		assert.Contains(t, string(ev.Payload), "live-log")
	case <-time.After(10 * time.Second):
		require.FailNow(t, "timed out waiting for run-filtered log fan-out")
	}

	// Concurrent public reads stay responsive while live streaming logs flow.
	const (
		streamRounds = 4
		readers      = 2
		readsPerGor  = 4
	)
	start := make(chan struct{})
	streamDone := make(chan struct{})
	go func() {
		defer close(streamDone)
		<-start
		for i := 0; i < streamRounds; i++ {
			_ = srv.HandlePubSubEvent(ctx, runner.EventsTopic,
				[]byte(`{"run_id":"run-qc-api","node_addr":"worker.step1","kind":"assistant_message_delta","text":"chunk"}`))
		}
	}()
	readErrs := make(chan error, readers*readsPerGor)
	var readWG sync.WaitGroup
	for i := 0; i < readers; i++ {
		readWG.Add(1)
		go func() {
			defer readWG.Done()
			<-start
			for round := 0; round < readsPerGor; round++ {
				req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/v1/runs/run-qc-api", nil)
				if reqErr != nil {
					readErrs <- reqErr
					return
				}
				req.Header.Set("Authorization", testAuthHeader())
				resp, doErr := http.DefaultClient.Do(req)
				if doErr != nil {
					readErrs <- doErr
					return
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					readErrs <- fmt.Errorf("concurrent run read status %d", resp.StatusCode)
					return
				}
				readErrs <- nil
			}
		}()
	}
	close(start)
	readWG.Wait()
	close(readErrs)
	select {
	case <-streamDone:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "streaming log publish timed out")
	}
	for readErr := range readErrs {
		require.NoError(t, readErr)
	}

	// Delete must reach the production backend.
	reqDel, err := http.NewRequest(http.MethodDelete, ts.URL+"/api/v1/runs/run-qc-api", nil)
	require.NoError(t, err)
	reqDel.Header.Set("Authorization", testAuthHeader())
	respDel, err := http.DefaultClient.Do(reqDel)
	require.NoError(t, err)
	_ = respDel.Body.Close()
	assert.Contains(t, []int{http.StatusOK, http.StatusAccepted}, respDel.StatusCode)
	assert.Contains(t, backend.deleteCalls, "run-qc-api")
}
