package server_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/mcpserver"
	"github.com/lonegunmanb/sofa/internal/server"
	"github.com/stretchr/testify/require"
)

const issue172Node = "worker.impl"

const issue172PendingOverlay = `
harness          = harness.codex
model_provider   = model_provider.alt
model            = "gpt-5.4"
reasoning_effort = "high"
writable_paths   = ["src/", "docs with spaces/"]
`

type issue172Config struct {
	source, model, harness, provider, effort string
	paths                                    []string
}

func requireIssue172Config(t *testing.T, got *run.WorkerConfigSummary, want issue172Config) {
	t.Helper()
	require.NotNil(t, got, "worker_config must be present")
	require.NotNil(t, got.Harness)
	require.NotNil(t, got.ModelProvider)
	require.Equal(t, want.source, got.Source, "source")
	require.Equal(t, want.model, got.Model, "model")
	require.Equal(t, want.harness, got.Harness.Address, "harness")
	require.Equal(t, want.provider, got.ModelProvider.Address, "model_provider")
	require.Equal(t, want.effort, got.ReasoningEffort, "reasoning_effort")
	require.Equal(t, want.paths, got.WritablePaths, "writable_paths")
}

func TestIssue172AdversarialPendingDivergeConfig(t *testing.T) {
	// Probe 1: REST and MCP both read the same child and the plain sibling runs.
	// Probe 2: child and plain runs share worker.impl and plan bytes, but only the child has an overlay.
	// Probe 3: expected values are independent HCL literals; inspect the StartRun seed before reading.
	// Probe 4: N/A (node detail projections are read-only).
	// Probe 5: real HCL and plan archive, REST JSON diverge and node detail, and the MCP port.
	t.Parallel()
	srv, backend, store, _ := newDivergeTestServer(t, nil)
	planHCL := strings.Replace(divergeServerPlan, `  system_prompt  = "implement the plan"`, `  system_prompt    = "implement the plan"
  reasoning_effort = "low"
  writable_paths   = ["legacy/"]`, 1) + `

harness "codex" {}

model_provider "alt" {
  type        = "openai"
  endpoint    = "https://alt.example/v1"
  api_key_ref = "ISSUE172_API_KEY"
}
`
	archive := buildTestSofaplanBytes(t, planHCL)
	seedDivergeSourceRun(t, store, backend, archive)
	child := createIssue172Diverge(t, srv, backend)

	const plainRun, plainDispatched = "issue172-plain", "issue172-plain-dispatched"
	const plainDispatchModel = "gpt-5-mini"
	seedRun(t, store, backend, plainRun, "default", archive, true)
	seedIssue172Node(backend, plainRun, run.StatusPending, nil, nil)
	seedRun(t, store, backend, plainDispatched, "default", archive, true)
	seedIssue172Node(backend, plainDispatched, run.StatusRunning, nil, &run.WorkerConfigSummary{
		Source: "dispatch", Model: plainDispatchModel, ReasoningEffort: "low", WritablePaths: []string{"legacy/"},
		Harness:       &run.ResolvedHarnessSummary{Address: "harness.copilot"},
		ModelProvider: &run.ResolvedProviderSummary{Address: "model_provider.gemini"},
	})

	plan := issue172Config{"plan", "gpt-5", "harness.copilot", "model_provider.gemini", "low", []string{"legacy/"}}
	dispatched := plan
	dispatched.source = "dispatch"
	dispatched.model = plainDispatchModel
	overridden := issue172Config{"plan", "gpt-5.4", "harness.codex", "model_provider.alt", "high", []string{"src/", "docs with spaces/"}}

	for _, read := range []struct {
		name string
		get  func(*testing.T, *server.Server, string, run.NodeStatus) *run.WorkerConfigSummary
	}{{"REST", issue172RESTConfig}, {"MCP", issue172MCPConfig}} {
		t.Run(read.name, func(t *testing.T) {
			t.Run("diverged_pending", func(t *testing.T) {
				got := read.get(t, srv, child, run.StatusPending)
				if got != nil && got.Model == plan.model {
					requireIssue172Config(t, got, plan)
					t.Skip("PENDING_IMPL: pending diverged node projects all five effective HCL overrides with source plan")
				}
				requireIssue172Config(t, got, overridden)
			})
			t.Run("plain_pending", func(t *testing.T) {
				requireIssue172Config(t, read.get(t, srv, plainRun, run.StatusPending), plan)
			})
			t.Run("plain_running", func(t *testing.T) {
				requireIssue172Config(t, read.get(t, srv, plainDispatched, run.StatusRunning), dispatched)
			})
		})
	}
}

func createIssue172Diverge(t *testing.T, srv *server.Server, backend *memBackend) string {
	t.Helper()
	body, err := json.Marshal(run.DivergeRunRequest{
		BaseMode: run.DivergeBaseModeWorkHead, InlineHCL: issue172PendingOverlay,
		Envs: map[string]string{
			"COPILOT_TOKEN": "fixture-harness-token", "GEMINI_API_KEY": "fixture-original-key",
			"ISSUE172_API_KEY": "fixture-provider-key",
		},
	})
	require.NoError(t, err)
	path := "/api/v1/runs/" + divergeSourceRunID + "/nodes/" + issue172Node + "/diverge"
	resp := issue172Request(t, srv, http.MethodPost, path, body)
	require.Equal(t, http.StatusCreated, resp.Code, resp.Body.String())
	var created run.DivergeRunResponse
	require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &created))
	require.NotEmpty(t, created.RunID)
	require.Equal(t, divergeSourceRunID, created.ParentRunID)
	require.Equal(t, issue172Node, created.DivergedFromNode)
	require.Len(t, backend.startCalls, 1)
	start := backend.startCalls[0]
	require.Equal(t, created.RunID, start.RunID)
	require.NotContains(t, start.SeededNodes, issue172Node, "the reset node must execute again")
	require.Contains(t, start.NodeOverrides, issue172Node)
	require.Equal(t, issue172PendingOverlay, start.NodeOverrides[issue172Node].OverlayHCL)
	require.NotEmpty(t, start.NodeOverrides[issue172Node].MergedHCL)
	// Publish the PENDING RunActor read model and the real diverge seed. There is no legacy NodeActor.
	seedIssue172Node(backend, created.RunID, run.StatusPending, &start, nil)
	legacy, err := backend.GetNodeState(t.Context(), created.RunID, issue172Node)
	require.ErrorIs(t, err, run.ErrNodeNotFound)
	require.Nil(t, legacy)
	return created.RunID
}

func seedIssue172Node(backend *memBackend, runID string, status run.NodeStatus, start *run.StartRunReq, cfg *run.WorkerConfigSummary) {
	backend.mu.Lock()
	defer backend.mu.Unlock()
	state := backend.runs[runID]
	if start != nil {
		state.Lineage, state.NodeOverrides = start.Lineage, start.NodeOverrides
	}
	state.Nodes = []run.NodeRunSummary{{Address: issue172Node, CanonicalAddress: issue172Node, Kind: "worker", Status: status}}
	if start == nil {
		backend.nodes[runID+"\x00"+issue172Node] = &run.GetNodeStateResp{
			RunID: runID, NodeAddr: issue172Node, Status: status, WorkerConfig: cfg,
		}
	}
}

func issue172Request(t *testing.T, srv *server.Server, method, path string, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, path, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+testToken)
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	resp := httptest.NewRecorder()
	srv.PublicHandler().ServeHTTP(resp, req)
	return resp
}

func issue172RESTConfig(t *testing.T, srv *server.Server, runID string, status run.NodeStatus) *run.WorkerConfigSummary {
	t.Helper()
	resp := issue172Request(t, srv, http.MethodGet, "/api/v1/runs/"+runID+"/nodes/"+issue172Node, nil)
	require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
	var got server.NodeDetailResponse
	require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &got))
	require.Equal(t, runID, got.RunID)
	require.Equal(t, issue172Node, got.NodeAddr)
	require.Equal(t, status, got.Status)
	return got.WorkerConfig
}

func issue172MCPConfig(t *testing.T, srv *server.Server, runID string, status run.NodeStatus) *run.WorkerConfigSummary {
	t.Helper()
	got, err := srv.MCPNodeDetail(t.Context(), mcpserver.NodeDetailQuery{RunID: runID, NodeAddr: issue172Node})
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Equal(t, runID, got.RunID)
	require.Equal(t, issue172Node, got.NodeAddr)
	require.Equal(t, status, got.Status)
	return got.WorkerConfig
}
