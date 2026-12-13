package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/legacy/node"
	"github.com/lonegunmanb/sofa/internal/legacy/worker/daemon"
	"github.com/lonegunmanb/sofa/internal/server"
	"github.com/lonegunmanb/sofa/nib/blob"
)

const sessionDetailLogJSONL = `{"kind":"assistant_usage","session_role":"worker","round":1,"session_id":"work-sess-1","usage":{"input_tokens":10,"output_tokens":2,"reasoning_tokens":1,"cache_read_tokens":0}}
{"kind":"assistant_usage","session_role":"qc","round":1,"session_id":"qc-sess-1","usage":{"input_tokens":5,"output_tokens":1,"reasoning_tokens":0,"cache_read_tokens":3}}
`

func seedSessionNodeDetail(t *testing.T, backend *memBackend, runID, nodeAddr string, state *node.GetNodeStateResp) {
	t.Helper()
	backend.runs[runID] = &run.GetRunStateResp{
		RunID:     runID,
		Namespace: "default",
		Status:    run.RunStatusRunning,
		Nodes: []run.NodeRunSummary{{
			Address:          nodeAddr,
			CanonicalAddress: nodeAddr,
			Kind:             "worker",
			Status:           node.StatusRunning,
			CurrentEpoch:     2,
		}},
	}
	backend.runSummaries[runID] = run.RunSummary{
		RunID:     runID,
		Namespace: "default",
		Status:    run.RunStatusRunning,
	}
	state.RunID = runID
	state.NodeAddr = nodeAddr
	state.CurrentEpoch = 2
	state.Status = node.StatusRunning
	backend.nodes[runID+"\x00"+nodeAddr] = state
}

func getNodeDetail(t *testing.T, ts *httptest.Server, runID, nodeAddr string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/runs/"+runID+"/nodes/"+url.PathEscape(nodeAddr), nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer test-secret-token-123")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, body
}

func TestGetNode_SessionDetailsWithRuntimeFromCurrentEpochLog(t *testing.T) {
	srv, backend, store := newTestServer(t, nil)
	ctx := context.Background()

	runID, nodeAddr := "run-sess", "worker.sess"
	_, err := store.Put(ctx, daemon.NodeLogBlobKey(runID, nodeAddr, 2), strings.NewReader(sessionDetailLogJSONL), "")
	require.NoError(t, err)

	seedSessionNodeDetail(t, backend, runID, nodeAddr, &node.GetNodeStateResp{
		WorkerSession: &node.SessionConfigSummary{
			Model:           "gpt-5",
			Profile:         "work-profile",
			ReasoningEffort: "high",
			ModelProvider:   "model_provider.openai",
			Harness:         "harness.copilot",
			Sandbox:         "sandbox.work",
		},
		QCSession: &node.SessionConfigSummary{
			Model:         "gemini-2.5-pro",
			ModelProvider: "model_provider.gemini",
			Harness:       "harness.antigravity",
			Sandbox:       "sandbox.qc",
			MaxQCRounds:   3,
		},
	})

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	status, body := getNodeDetail(t, ts, runID, nodeAddr)
	require.Equal(t, http.StatusOK, status, string(body))

	var detail server.NodeDetailResponse
	require.NoError(t, json.Unmarshal(body, &detail))
	assert.Equal(t, "qc", string(detail.ActivePhase))

	require.NotNil(t, detail.WorkerSession)
	assert.True(t, detail.WorkerSession.Configured)
	assert.Equal(t, "gpt-5", detail.WorkerSession.Model)
	assert.Equal(t, "work-profile", detail.WorkerSession.Profile)
	assert.Equal(t, "high", detail.WorkerSession.ReasoningEffort)
	assert.Equal(t, "model_provider.openai", detail.WorkerSession.ModelProvider)
	assert.Equal(t, "harness.copilot", detail.WorkerSession.Harness)
	assert.Equal(t, "sandbox.work", detail.WorkerSession.Sandbox)
	require.NotNil(t, detail.WorkerSession.Runtime)
	assert.Equal(t, server.SessionPhase("qc"), detail.WorkerSession.Runtime.ActivePhase,
		"each runtime mirrors the node-level active phase so a single card can render it standalone")
	assert.Equal(t, "work-sess-1", detail.WorkerSession.Runtime.SessionID)
	assert.Equal(t, 1, detail.WorkerSession.Runtime.Round)
	require.NotNil(t, detail.WorkerSession.Runtime.Usage)
	assert.EqualValues(t, 10, detail.WorkerSession.Runtime.Usage.InputTokens)
	assert.EqualValues(t, 2, detail.WorkerSession.Runtime.Usage.OutputTokens)

	require.NotNil(t, detail.QCSession)
	assert.Equal(t, "gemini-2.5-pro", detail.QCSession.Model)
	assert.Equal(t, "model_provider.gemini", detail.QCSession.ModelProvider)
	assert.Equal(t, "harness.antigravity", detail.QCSession.Harness)
	assert.Equal(t, "sandbox.qc", detail.QCSession.Sandbox)
	assert.Equal(t, 3, detail.QCSession.MaxQCRounds)
	require.NotNil(t, detail.QCSession.Runtime)
	assert.Equal(t, server.SessionPhase("qc"), detail.QCSession.Runtime.ActivePhase)
	assert.Equal(t, "qc-sess-1", detail.QCSession.Runtime.SessionID)
	require.NotNil(t, detail.QCSession.Runtime.Usage)
	assert.EqualValues(t, 3, detail.QCSession.Runtime.Usage.CacheReadTokens)

	// The raw wire shape must stay snake_case and carry the top-level phase.
	var raw map[string]any
	require.NoError(t, json.Unmarshal(body, &raw))
	assert.Contains(t, raw, "worker_session")
	assert.Contains(t, raw, "qc_session")
	assert.Contains(t, raw, "active_phase")
	workerRaw, ok := raw["worker_session"].(map[string]any)
	require.True(t, ok)
	assert.Contains(t, workerRaw, "reasoning_effort")
	qcRaw, ok := raw["qc_session"].(map[string]any)
	require.True(t, ok)
	assert.Contains(t, qcRaw, "max_qc_rounds")
	assert.Contains(t, qcRaw, "runtime")

	// The nested runtime object repeats the phase on the wire, not just in Go structs.
	workerRuntime, ok := workerRaw["runtime"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "qc", workerRuntime["active_phase"])
	qcRuntime, ok := qcRaw["runtime"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "qc", qcRuntime["active_phase"])
}

func TestGetNode_OmitsQCSessionWhenNotConfiguredAndToleratesMissingLog(t *testing.T) {
	srv, backend, _ := newTestServer(t, nil)

	runID, nodeAddr := "run-sess-none", "worker.noqc"
	seedSessionNodeDetail(t, backend, runID, nodeAddr, &node.GetNodeStateResp{
		WorkerSession: &node.SessionConfigSummary{Model: "gpt-5"},
	})

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	status, body := getNodeDetail(t, ts, runID, nodeAddr)
	require.Equal(t, http.StatusOK, status, string(body))

	var raw map[string]any
	require.NoError(t, json.Unmarshal(body, &raw))
	assert.Contains(t, raw, "worker_session")
	assert.NotContains(t, raw, "qc_session", "an unconfigured QC session must be omitted, never emitted as an empty object")
	assert.NotContains(t, raw, "active_phase", "no readable log means no phase evidence")

	workerRaw, ok := raw["worker_session"].(map[string]any)
	require.True(t, ok)
	assert.NotContains(t, workerRaw, "runtime")

	var detail server.NodeDetailResponse
	require.NoError(t, json.Unmarshal(body, &detail))
	require.NotNil(t, detail.WorkerSession)
	assert.Equal(t, "gpt-5", detail.WorkerSession.Model)
	assert.True(t, detail.WorkerSession.Configured)
	assert.Nil(t, detail.QCSession)
}

// erroringLogReader surfaces a stream error so the node-detail handler must degrade to
// configured-only session details instead of failing the request.
type erroringLogReader struct{}

func (erroringLogReader) Read([]byte) (int, error) { return 0, errors.New("log stream broke") }
func (erroringLogReader) Close() error             { return nil }

type unreadableLogStore struct{ blob.Store }

func (unreadableLogStore) Get(context.Context, string, string) (io.ReadCloser, blob.ObjectMeta, error) {
	return erroringLogReader{}, blob.ObjectMeta{}, nil
}

func TestGetNode_UnreadableLogStillReturnsConfiguredSessionDetails(t *testing.T) {
	srv, backend, _ := newTestServer(t, func(c *server.Config) {
		c.BlobStore = unreadableLogStore{Store: c.BlobStore}
	})

	runID, nodeAddr := "run-sess-unreadable", "worker.sess"
	seedSessionNodeDetail(t, backend, runID, nodeAddr, &node.GetNodeStateResp{
		WorkerSession: &node.SessionConfigSummary{Model: "gpt-5", Harness: "harness.copilot"},
		QCSession:     &node.SessionConfigSummary{Model: "gemini-2.5-pro", MaxQCRounds: 2},
	})

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	status, body := getNodeDetail(t, ts, runID, nodeAddr)
	require.Equal(t, http.StatusOK, status, "an unreadable log must never fail the node-detail request: %s", string(body))

	var raw map[string]any
	require.NoError(t, json.Unmarshal(body, &raw))
	assert.NotContains(t, raw, "active_phase", "no readable log means no phase evidence")
	assert.NotContains(t, raw, "runtime", "runtime status must stay absent when the log cannot be read")

	var detail server.NodeDetailResponse
	require.NoError(t, json.Unmarshal(body, &detail))
	require.NotNil(t, detail.WorkerSession)
	assert.Equal(t, "gpt-5", detail.WorkerSession.Model)
	assert.Equal(t, "harness.copilot", detail.WorkerSession.Harness)
	assert.Nil(t, detail.WorkerSession.Runtime)
	require.NotNil(t, detail.QCSession)
	assert.Equal(t, "gemini-2.5-pro", detail.QCSession.Model)
	assert.Equal(t, 2, detail.QCSession.MaxQCRounds)
	assert.Nil(t, detail.QCSession.Runtime)
}
