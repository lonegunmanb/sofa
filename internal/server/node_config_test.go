package server_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/node"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/blob"
	"github.com/lonegunmanb/sofa/internal/server"
)

const planConfigHCL = `
variable "api_secret" {
  type      = string
  sensitive = true
}

source "repo" {
  url    = "https://example.com/repo.git"
  branch = "main"
}

sandbox "work" {
  runtime = "podman"
  image   = "ubuntu:24.04"
  network = "none"
}

model_provider "openai" {
  type        = "openai"
  endpoint    = "https://api.example/v1"
  api_key_ref = "secret.openai"
  headers = {
    "X-Tenant" = "acme"
  }
}

harness "copilot" {
  version = "v1.2.0"
  env_refs = {
    GITHUB_TOKEN = "secret.github"
  }
}

worker "a" {
  upstream       = source.repo
  sandbox        = sandbox.work
  harness        = harness.copilot
  model_provider = model_provider.openai
  model          = "gpt-5"
  system_prompt  = "static system prompt"
  prompt         = "never reveal ${var.api_secret}"
  qc {
    max_qc_rounds = 2
    criteria = {
      correctness = "tests pass"
    }
  }
}
`

func seedPendingPlanNode(t *testing.T, backend *memBackend, store blob.Store, runID, nodeAddr string) {
	t.Helper()
	archive := buildPlanArchiveWithVars(t, map[string]string{"main.sofa.hcl": planConfigHCL}, map[string]any{
		"api_secret": "super-secret-var-value",
	})
	seedRun(t, store, backend, runID, "default", archive, true)
	backend.mu.Lock()
	defer backend.mu.Unlock()
	backend.runs[runID].Nodes = append(backend.runs[runID].Nodes, run.NodeRunSummary{
		Address:          nodeAddr,
		CanonicalAddress: nodeAddr,
		Kind:             "worker",
		Status:           node.StatusPending,
	})
	backend.nodes[runID+"\x00"+nodeAddr] = &node.GetNodeStateResp{
		RunID:    runID,
		NodeAddr: nodeAddr,
		Status:   node.StatusPending,
	}
}

func TestGetNode_ReturnsWorkerConfigFromDispatch(t *testing.T) {
	srv, backend, _ := newTestServer(t, nil)
	const runID, nodeAddr = "run-113-dispatch", "worker.a"
	seedSessionNodeDetail(t, backend, runID, nodeAddr, &node.GetNodeStateResp{
		WorkerSession: &node.SessionConfigSummary{Model: "gpt-5", Harness: "harness.copilot"},
		QCSession:     &node.SessionConfigSummary{Model: "gpt-5", MaxQCRounds: 2},
		WorkerConfig: &node.WorkerConfigSummary{
			Source: "dispatch",
			Model:  "gpt-5",
			Harness: &node.ResolvedHarnessSummary{
				Address: "harness.copilot",
				Name:    "copilot",
			},
		},
	})

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	status, body := getNodeDetail(t, ts, runID, nodeAddr)
	require.Equal(t, http.StatusOK, status, string(body))

	var detail server.NodeDetailResponse
	require.NoError(t, json.Unmarshal(body, &detail))
	require.NotNil(t, detail.WorkerConfig)
	assert.Equal(t, "dispatch", detail.WorkerConfig.Source)
	assert.Equal(t, "gpt-5", detail.WorkerConfig.Model)
	require.NotNil(t, detail.WorkerConfig.Harness)
	assert.Equal(t, "harness.copilot", detail.WorkerConfig.Harness.Address)
	require.NotNil(t, detail.WorkerSession)
	assert.True(t, detail.WorkerSession.Configured)
	require.NotNil(t, detail.QCSession)
}

func TestGetNode_PendingNodeFallsBackToPlanStaticConfig(t *testing.T) {
	srv, backend, store := newTestServer(t, nil)
	const runID, nodeAddr = "run-113-plan", "worker.a"
	seedPendingPlanNode(t, backend, store, runID, nodeAddr)

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	status, body := getNodeDetail(t, ts, runID, nodeAddr)
	require.Equal(t, http.StatusOK, status, string(body))

	var detail server.NodeDetailResponse
	require.NoError(t, json.Unmarshal(body, &detail))
	require.NotNil(t, detail.WorkerConfig, "a PENDING worker must fall back to the compiled plan: %s", string(body))
	cfg := detail.WorkerConfig
	assert.Equal(t, "plan", cfg.Source)
	assert.Equal(t, "gpt-5", cfg.Model)
	assert.Equal(t, "static system prompt", cfg.SystemPrompt)
	assert.True(t, cfg.PromptMasked, "a prompt interpolating a sensitive variable must be masked")
	assert.Equal(t, "[REDACTED]", cfg.Prompt)

	require.NotNil(t, cfg.Sandbox)
	assert.Equal(t, "sandbox.work", cfg.Sandbox.Address)
	assert.Equal(t, "podman", cfg.Sandbox.Runtime)
	assert.Equal(t, "ubuntu:24.04", cfg.Sandbox.Image)
	assert.Equal(t, "none", cfg.Sandbox.Network)

	require.NotNil(t, cfg.Harness)
	assert.Equal(t, "harness.copilot", cfg.Harness.Address)
	assert.Equal(t, "v1.2.0", cfg.Harness.Version)
	assert.Equal(t, map[string]string{"GITHUB_TOKEN": "secret.github"}, cfg.Harness.EnvRefs)

	require.NotNil(t, cfg.ModelProvider)
	assert.Equal(t, "model_provider.openai", cfg.ModelProvider.Address)
	assert.Equal(t, "openai", cfg.ModelProvider.Type)
	assert.Equal(t, "https://api.example/v1", cfg.ModelProvider.Endpoint)
	assert.Equal(t, "secret.openai", cfg.ModelProvider.APIKeyRef)
	assert.False(t, cfg.ModelProvider.HasInlineAPIKey)
	assert.Equal(t, []string{"X-Tenant"}, cfg.ModelProvider.HeaderKeys)

	require.NotNil(t, cfg.QC)
	assert.Equal(t, 2, cfg.QC.MaxQCRounds)
	assert.Equal(t, "tests pass", cfg.QC.Criteria["correctness"])

	require.NotNil(t, detail.WorkerSession, "static resolution backfills the configured worker session")
	assert.True(t, detail.WorkerSession.Configured)
	assert.Equal(t, "gpt-5", detail.WorkerSession.Model)
	assert.Equal(t, "harness.copilot", detail.WorkerSession.Harness)
	assert.Nil(t, detail.WorkerSession.Runtime)
	require.NotNil(t, detail.QCSession)
	assert.True(t, detail.QCSession.Configured)
	assert.Equal(t, 2, detail.QCSession.MaxQCRounds)

	assert.NotContains(t, string(body), "super-secret-var-value")
}

type countingGetStore struct {
	blob.Store
	mu   sync.Mutex
	gets int
}

func (c *countingGetStore) Get(ctx context.Context, key, expectedSHA256 string) (io.ReadCloser, blob.ObjectMeta, error) {
	c.mu.Lock()
	c.gets++
	c.mu.Unlock()
	return c.Store.Get(ctx, key, expectedSHA256)
}

func (c *countingGetStore) Calls() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.gets
}

func TestGetNode_BoardProjectionSkipsPlanArchiveForPendingNode(t *testing.T) {
	counter := &countingGetStore{}
	srv, backend, _ := newTestServer(t, func(cfg *server.Config) {
		counter.Store = cfg.BlobStore
		cfg.BlobStore = counter
	})
	const runID, nodeAddr = "run-113-board", "worker.a"
	seedPendingPlanNode(t, backend, counter.Store, runID, nodeAddr)
	before := counter.Calls()

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	req, err := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/runs/"+runID+"/nodes/"+nodeAddr+"?projection=board", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", testAuthHeader())
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))

	var detail server.NodeDetailResponse
	require.NoError(t, json.Unmarshal(raw, &detail))
	assert.Nil(t, detail.WorkerConfig, "the board projection never opens the plan archive")
	assert.Equal(t, before, counter.Calls(), "board projection must not read any blob")
}

func TestGetNode_MissingPlanArchiveDegradesGracefully(t *testing.T) {
	srv, backend, _ := newTestServer(t, nil)
	const runID, nodeAddr = "run-113-missing", "worker.a"
	backend.runs[runID] = &run.GetRunStateResp{
		RunID:       runID,
		Namespace:   "default",
		Status:      run.RunStatusRunning,
		PlanBlobKey: "runs/run-113-missing/plan/missing.sofaplan",
	}
	backend.nodes[runID+"\x00"+nodeAddr] = &node.GetNodeStateResp{
		RunID:    runID,
		NodeAddr: nodeAddr,
		Status:   node.StatusPending,
	}
	backend.runs[runID].Nodes = []run.NodeRunSummary{{
		Address:          nodeAddr,
		CanonicalAddress: nodeAddr,
		Kind:             "worker",
		Status:           node.StatusPending,
	}}

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	status, body := getNodeDetail(t, ts, runID, nodeAddr)
	require.Equal(t, http.StatusOK, status, string(body))
	var detail server.NodeDetailResponse
	require.NoError(t, json.Unmarshal(body, &detail))
	assert.Nil(t, detail.WorkerConfig)
	assert.True(t, strings.Contains(string(body), `"node_addr"`))
}
