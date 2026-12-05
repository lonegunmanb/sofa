package server_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"

	"github.com/lonegunmanb/sofa/internal/actor/config"
	"github.com/lonegunmanb/sofa/internal/actor/node"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/artifact"
	"github.com/lonegunmanb/sofa/internal/blob"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/server"
	"github.com/lonegunmanb/sofa/internal/worker/daemon"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// divergeServerPlan declares two workers where worker.impl consumes worker.plan. sandbox.host_env
// is never referenced, so a `sandbox = sandbox.host_env` override is the only way to reach the
// host runtime and the 403 guard stays observable.
const divergeServerPlan = `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

sandbox "host_env" {
  runtime = "host"
}

model_provider "gemini" {
  type        = "openai"
  endpoint    = "https://generativelanguage.googleapis.com"
  api_key_ref = "GEMINI_API_KEY"
}

harness "copilot" {
  env_refs = {
    COPILOT_TOKEN = "COPILOT_TOKEN"
  }
}

worker "plan" {
  upstream       = source.project
  sandbox        = sandbox.go_env
  model_provider = model_provider.gemini
  harness        = harness.copilot
  model          = "gpt-5"
  system_prompt  = "plan the change"
}

worker "impl" {
  upstream       = worker.plan
  sandbox        = sandbox.go_env
  model_provider = model_provider.gemini
  harness        = harness.copilot
  model          = "gpt-5"
  system_prompt  = "implement the plan"
}
`

const (
	divergeSourceRunID = "run-1"
	divergePlanSHA     = "1111111111111111111111111111111111111111111111111111111111111111"
	divergeImplSHA     = "2222222222222222222222222222222222222222222222222222222222222222"
	divergeRepoURL     = "https://github.com/example/sofa.git"
	divergeSourceSec   = "scope-run-only-secret-value"
)

// countingBlobStore counts Get calls per key so a test can prove a cache prevented a re-download.
type countingBlobStore struct {
	blob.Store

	mu   sync.Mutex
	gets map[string]int
	puts int
}

func newCountingBlobStore(inner blob.Store) *countingBlobStore {
	return &countingBlobStore{Store: inner, gets: make(map[string]int)}
}

func (c *countingBlobStore) Get(ctx context.Context, key, expectedSHA256 string) (io.ReadCloser, blob.ObjectMeta, error) {
	c.mu.Lock()
	c.gets[key]++
	c.mu.Unlock()
	return c.Store.Get(ctx, key, expectedSHA256)
}

func (c *countingBlobStore) getCount(key string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.gets[key]
}

// Put records every write so a test can prove a rejected request performed no side effect.
func (c *countingBlobStore) Put(ctx context.Context, key string, r io.Reader, expectedSHA256 string) (blob.ObjectMeta, error) {
	c.mu.Lock()
	c.puts++
	c.mu.Unlock()
	return c.Store.Put(ctx, key, r, expectedSHA256)
}

func (c *countingBlobStore) putCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.puts
}

// anchorCall captures one AnchorBranchesAtCommits invocation.
type anchorCall struct {
	RepoURL string
	Specs   []git.BranchAnchorSpec
}

// fakeBranchAnchorer records anchoring requests so a test can prove the handler pushes exactly
// once per repository instead of once per node.
type fakeBranchAnchorer struct {
	mu    sync.Mutex
	calls []anchorCall
	err   error
}

func (f *fakeBranchAnchorer) AnchorBranchesAtCommits(_ context.Context, repoURL string, specs []git.BranchAnchorSpec, _ git.AuthConfig) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, anchorCall{RepoURL: repoURL, Specs: append([]git.BranchAnchorSpec(nil), specs...)})
	return f.err
}

func (f *fakeBranchAnchorer) snapshot() []anchorCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]anchorCall(nil), f.calls...)
}

func (f *fakeBranchAnchorer) setErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

// newDivergeTestServer builds a server whose BlobStore is wrapped by countingBlobStore and whose
// BranchAnchorer is a fake, so cache hits and push fan-out are both directly observable.
func newDivergeTestServer(t *testing.T, modify func(*server.Config)) (*server.Server, *memBackend, *countingBlobStore, *fakeBranchAnchorer) {
	t.Helper()
	backend := newMemBackend()
	inner, err := blob.NewLocalStore(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	store := newCountingBlobStore(inner)
	anchorer := &fakeBranchAnchorer{}
	cfg := server.Config{
		PublicAddr:     "127.0.0.1:0",
		APIToken:       testToken,
		Backend:        backend,
		BlobStore:      store,
		BranchAnchorer: anchorer,
	}
	if modify != nil {
		modify(&cfg)
	}
	srv, err := server.New(cfg)
	require.NoError(t, err)
	return srv, backend, store, anchorer
}

// putBlob writes raw bytes to the blob store and returns their sha256.
func putBlob(t *testing.T, store blob.Store, key string, data []byte) string {
	t.Helper()
	sum := sha256.Sum256(data)
	sha := hex.EncodeToString(sum[:])
	_, err := store.Put(context.Background(), key, bytes.NewReader(data), sha)
	require.NoError(t, err)
	return sha
}

// seedDivergeSourceRun registers run-1 as a Run whose upstream worker.plan succeeded (with an
// artifact and a log stream) and whose worker.impl failed after committing shaWork1.
func seedDivergeSourceRun(t *testing.T, store *countingBlobStore, backend *memBackend, archive []byte) string {
	t.Helper()
	planKey := seedRun(t, store, backend, divergeSourceRunID, "default", archive, true)

	artifactKey := fmt.Sprintf("runs/%s/artifacts/art-plan.zip", divergeSourceRunID)
	artifactSHA := putBlob(t, store, artifactKey, []byte("plan artifact body"))
	logKey := daemon.NodeLogBlobKey(divergeSourceRunID, "worker.plan", 1)
	putBlob(t, store, logKey, []byte(`{"kind":"log","data":"plan ok"}`+"\n"))

	backend.mu.Lock()
	defer backend.mu.Unlock()
	st := backend.runs[divergeSourceRunID]
	st.Nodes = []run.NodeRunSummary{
		{
			Address:          "worker.plan",
			CanonicalAddress: "worker.plan",
			Kind:             "worker",
			Status:           node.StatusSucceeded,
			CurrentEpoch:     1,
			WorkBranch:       git.WorkBranchName(divergeSourceRunID, "worker.plan"),
			CommitSHA:        divergeImplSHA,
			BaseSHA:          divergePlanSHA,
			RepoURL:          divergeRepoURL,
			Artifacts: []artifact.PublishedArtifact{{
				ID:        "art-plan",
				Name:      "plan.md",
				Type:      "text/markdown",
				RelPath:   "plan.md",
				BlobKey:   artifactKey,
				SHA256:    artifactSHA,
				SizeBytes: int64(len("plan artifact body")),
			}},
		},
		{
			Address:          "worker.impl",
			CanonicalAddress: "worker.impl",
			Kind:             "worker",
			Status:           node.StatusFailed,
			CurrentEpoch:     1,
			WorkBranch:       git.WorkBranchName(divergeSourceRunID, "worker.impl"),
			CommitSHA:        divergeImplSHA,
			BaseSHA:          divergePlanSHA,
			RepoURL:          divergeRepoURL,
		},
	}
	backend.nodes[divergeSourceRunID+"\x00worker.plan"] = &node.GetNodeStateResp{
		RunID:        divergeSourceRunID,
		NodeAddr:     "worker.plan",
		Status:       node.StatusSucceeded,
		CurrentEpoch: 1,
	}
	backend.nodes[divergeSourceRunID+"\x00worker.impl"] = &node.GetNodeStateResp{
		RunID:        divergeSourceRunID,
		NodeAddr:     "worker.impl",
		Status:       node.StatusFailed,
		CurrentEpoch: 1,
	}
	// A source-Run scoped secret must never be inherited by the diverged Run.
	backend.secrets[cfgKey(config.ScopeRun, "default", divergeSourceRunID, "SOURCE_ONLY")] = secretRecord{
		meta:  config.SecretMeta{Name: "SOURCE_ONLY", Scope: config.ScopeRun, Namespace: "default", RunID: divergeSourceRunID},
		value: divergeSourceSec,
	}
	backend.secrets[cfgKey(config.ScopeRun, "default", divergeSourceRunID, "COPILOT_TOKEN")] = secretRecord{
		meta:  config.SecretMeta{Name: "COPILOT_TOKEN", Scope: config.ScopeRun, Namespace: "default", RunID: divergeSourceRunID},
		value: divergeSourceSec,
	}
	return planKey
}

func TestDivergeEndpoint_ClonesUpstreamAppliesHCLOverrideAndSurvivesSourceDelete(t *testing.T) {
	srv, backend, store, anchorer := newDivergeTestServer(t, nil)
	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	archive := buildTestSofaplanBytes(t, divergeServerPlan)
	planKey := seedDivergeSourceRun(t, store, backend, archive)

	// The source Run resolves COPILOT_TOKEN and GEMINI_API_KEY from namespace scope only, so the
	// diverged Run must do the same: it may never inherit the source Run override/secret scope.
	backend.mu.Lock()
	backend.envs[cfgKey(config.ScopeNamespace, "default", "", "COPILOT_TOKEN")] = config.EnvEntry{
		Name: "COPILOT_TOKEN", Scope: config.ScopeNamespace, Namespace: "default", Value: "namespace-token",
	}
	backend.envs[cfgKey(config.ScopeNamespace, "default", "", "GEMINI_API_KEY")] = config.EnvEntry{
		Name: "GEMINI_API_KEY", Scope: config.ScopeNamespace, Namespace: "default", Value: "namespace-key",
	}
	backend.mu.Unlock()

	// --- GET node HCL -------------------------------------------------------------------------
	hclURL := ts.URL + "/api/v1/runs/" + divergeSourceRunID + "/nodes/worker.impl/hcl"
	resp, body := doJSON(t, http.MethodGet, hclURL, "")
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))

	var hclResp struct {
		run.NodeHCLResponse
	}
	require.NoError(t, json.Unmarshal(body, &hclResp))
	assert.Contains(t, hclResp.HCL, `worker "impl"`, "exported HCL must be the original worker block")
	assert.Contains(t, hclResp.HCL, `"gpt-5"`, "exported HCL must keep the node's model")
	assert.Contains(t, hclResp.HCL, "model", "exported HCL must keep the node's model attribute")
	assert.True(t, hclResp.HasWorkHead, "worker.impl committed before failing, so work_head must exist")
	assert.Equal(t, divergeImplSHA, hclResp.WorkHeadSHA)
	assert.Equal(t, "worker", hclResp.Kind)
	assert.NotEmpty(t, hclResp.AvailableSymbols.Sandboxes)

	// No secret plaintext may cross the wire, and the source scoped secret must stay absent.
	assert.NotContains(t, string(body), divergeSourceSec)
	assert.NotContains(t, string(body), "namespace-token")

	// A second editor open must serve the cached plan archive: no second archive download.
	require.Equal(t, 1, store.getCount(planKey), "first HCL read must download the archive exactly once")
	resp2, body2 := doJSON(t, http.MethodGet, hclURL, "")
	require.Equal(t, http.StatusOK, resp2.StatusCode, string(body2))
	assert.Equal(t, 1, store.getCount(planKey), "second HCL read must be served from the plan archive cache")

	// Unknown node and unknown run are 404.
	resp404, _ := doJSON(t, http.MethodGet, ts.URL+"/api/v1/runs/"+divergeSourceRunID+"/nodes/worker.nope/hcl", "")
	assert.Equal(t, http.StatusNotFound, resp404.StatusCode)
	resp404, _ = doJSON(t, http.MethodGet, ts.URL+"/api/v1/runs/run-absent/nodes/worker.impl/hcl", "")
	assert.Equal(t, http.StatusNotFound, resp404.StatusCode)

	// --- POST diverge -------------------------------------------------------------------------
	reqBody := `{
		"base_mode": "work_head",
		"inline_hcl": "model = \"gpt-4.1\"\nsystem_prompt = \"implement better\"\n"
	}`
	respDiverge, divergeBody := doJSON(t, http.MethodPost, ts.URL+"/api/v1/runs/"+divergeSourceRunID+"/nodes/worker.impl/diverge", reqBody)
	require.Equal(t, http.StatusCreated, respDiverge.StatusCode, string(divergeBody))

	var created struct {
		RunID            string `json:"run_id"`
		ParentRunID      string `json:"parent_run_id"`
		DivergedFromNode string `json:"diverged_from_node"`
		BaseMode         string `json:"base_mode"`
		Namespace        string `json:"namespace"`
		Status           string `json:"status"`
	}
	require.NoError(t, json.Unmarshal(divergeBody, &created))
	require.NotEmpty(t, created.RunID)
	assert.NotEqual(t, divergeSourceRunID, created.RunID)
	assert.Equal(t, divergeSourceRunID, created.ParentRunID)
	assert.Equal(t, "worker.impl", created.DivergedFromNode)
	assert.Equal(t, "work_head", created.BaseMode)
	assert.Equal(t, "default", created.Namespace)
	assert.NotContains(t, string(divergeBody), divergeSourceSec)

	// The new Run is started with a self-contained seed payload.
	require.Len(t, backend.startCalls, 1)
	startReq := backend.startCalls[0]
	assert.Equal(t, created.RunID, startReq.RunID)
	require.NotNil(t, startReq.Lineage)
	assert.Equal(t, divergeSourceRunID, startReq.Lineage.ParentRunID)
	assert.Equal(t, "worker.impl", startReq.Lineage.DivergedFromNode)
	// worker.plan is reused, worker.impl is reset: only the reset node carries an override.
	require.Contains(t, startReq.SeededNodes, "worker.plan")
	assert.NotContains(t, startReq.SeededNodes, "worker.impl")
	require.Contains(t, startReq.NodeOverrides, "worker.impl")
	assert.NotContains(t, startReq.NodeOverrides, "worker.plan")
	assert.Contains(t, startReq.NodeOverrides["worker.impl"].OverlayHCL, "gpt-4.1")
	assert.Contains(t, startReq.NodeOverrides["worker.impl"].MergedHCL, "gpt-4.1",
		"the audited merged source must reflect the override")
	// The target re-dispatches from the source Run's committed work head.
	require.Contains(t, startReq.PinnedNodeBases, "worker.impl")
	assert.Equal(t, divergeImplSHA, startReq.PinnedNodeBases["worker.impl"].BaseSHA)
	assert.Equal(t, divergeRepoURL, startReq.PinnedNodeBases["worker.impl"].RepoURL)
	// Reused upstream keeps its branch/commit facts so no node re-executes.
	seededPlan := startReq.SeededNodes["worker.plan"]
	assert.Equal(t, divergeImplSHA, seededPlan.CommitSHA)
	assert.NotEmpty(t, seededPlan.WorkBranch)
	// Request secrets land only in the NEW Run scope.
	assert.NotContains(t, startReq.RunOverrides, "SOURCE_ONLY")

	// Exactly one push per repository, even though two nodes are anchored plus the baseline.
	calls := anchorer.snapshot()
	require.Len(t, calls, 1, "the handler must anchor once per repository, not once per node")
	assert.Equal(t, divergeRepoURL, calls[0].RepoURL)
	targets := map[string]string{}
	for _, spec := range calls[0].Specs {
		targets[spec.TargetBranch] = spec.CommitSHA
	}
	assert.Equal(t, divergeImplSHA, targets[git.WorkBranchName(created.RunID, "worker.plan")])
	// A reused node is never re-dispatched, so only its work branch is anchored: its base branch
	// would be a ref nothing ever reads.
	assert.NotContains(t, targets, git.BaseBranchName(created.RunID, "worker.plan"))
	// The reset node's baseline is anchored too, so the new Run can re-dispatch after a GC.
	assert.Equal(t, divergeImplSHA, targets[git.WorkBranchName(created.RunID, "worker.impl")])
	assert.Equal(t, divergeImplSHA, targets[git.BaseBranchName(created.RunID, "worker.impl")])

	// --- delete the source Run and prove the clone is self contained --------------------------
	respDelete, _ := doJSON(t, http.MethodDelete, ts.URL+"/api/v1/runs/"+divergeSourceRunID, "")
	require.Equal(t, http.StatusOK, respDelete.StatusCode)

	// Blobs for the reused upstream were copied under the NEW run id.
	newArtifactKey := fmt.Sprintf("runs/%s/artifacts/art-plan.zip", created.RunID)
	rc, _, err := store.Store.Get(context.Background(), newArtifactKey, "")
	require.NoError(t, err, "the reused upstream artifact blob must exist under the new run id")
	_ = rc.Close()
	newLogKey := daemon.NodeLogBlobKey(created.RunID, "worker.plan", 1)
	rc, _, err = store.Store.Get(context.Background(), newLogKey, "")
	require.NoError(t, err, "the reused upstream log stream must exist under the new run id")
	_ = rc.Close()

	// The new run's own plan archive was copied rather than shared.
	newPlanKey := fmt.Sprintf("runs/%s/plan/plan.sofaplan", created.RunID)
	rc, _, err = store.Store.Get(context.Background(), newPlanKey, "")
	require.NoError(t, err, "the diverged run needs its own plan archive copy")
	_ = rc.Close()
}

func TestDivergeEndpoint_GuardsUnfinishedUpstreamInvalidHCLAndHostSandbox(t *testing.T) {
	srv, backend, store, anchorer := newDivergeTestServer(t, nil)
	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	archive := buildTestSofaplanBytes(t, divergeServerPlan)
	seedDivergeSourceRun(t, store, backend, archive)
	backend.mu.Lock()
	backend.envs[cfgKey(config.ScopeNamespace, "default", "", "COPILOT_TOKEN")] = config.EnvEntry{
		Name: "COPILOT_TOKEN", Scope: config.ScopeNamespace, Namespace: "default", Value: "namespace-token",
	}
	backend.envs[cfgKey(config.ScopeNamespace, "default", "", "GEMINI_API_KEY")] = config.EnvEntry{
		Name: "GEMINI_API_KEY", Scope: config.ScopeNamespace, Namespace: "default", Value: "namespace-key",
	}
	backend.mu.Unlock()

	// 1. An unfinished upstream must reject the diverge with 409 naming the node.
	backend.mu.Lock()
	backend.runs[divergeSourceRunID].Nodes[0].Status = node.StatusRunning
	backend.mu.Unlock()
	resp409, body409 := doJSON(t, http.MethodPost, ts.URL+"/api/v1/runs/"+divergeSourceRunID+"/nodes/worker.impl/diverge", `{"base_mode":"current"}`)
	require.Equal(t, http.StatusConflict, resp409.StatusCode, string(body409))
	assert.Contains(t, string(body409), "worker.plan")
	backend.mu.Lock()
	backend.runs[divergeSourceRunID].Nodes[0].Status = node.StatusSucceeded
	backend.mu.Unlock()

	// 2. A read-only contract attribute must be rejected with positional diagnostics.
	resp422, body422 := doJSON(t, http.MethodPost, ts.URL+"/api/v1/runs/"+divergeSourceRunID+"/nodes/worker.impl/diverge",
		`{"base_mode":"work_head","inline_hcl":"terminate_tool_id = \"frozen_tool\"\n"}`)
	require.Equal(t, http.StatusUnprocessableEntity, resp422.StatusCode, string(body422))
	var diagBody struct {
		Error       string `json:"error"`
		Diagnostics []struct {
			NodeAddr string `json:"node_addr"`
			Summary  string `json:"summary"`
			Line     int    `json:"line"`
			Column   int    `json:"column"`
		} `json:"diagnostics"`
	}
	require.NoError(t, json.Unmarshal(body422, &diagBody))
	require.NotEmpty(t, diagBody.Diagnostics, "a rejected override must carry diagnostics")
	assert.Positive(t, diagBody.Diagnostics[0].Line)
	assert.Positive(t, diagBody.Diagnostics[0].Column)

	// 3. An override may not move a node outside the reset subgraph.
	respOutside, bodyOutside := doJSON(t, http.MethodPost, ts.URL+"/api/v1/runs/"+divergeSourceRunID+"/nodes/worker.impl/diverge",
		`{"base_mode":"work_head","overrides":{"worker.plan":"model = \"gpt-4.1\"\n"}}`)
	assert.Equal(t, http.StatusUnprocessableEntity, respOutside.StatusCode, string(bodyOutside))

	// 4. Switching to a host sandbox must be forbidden while host execution is disabled.
	resp403, body403 := doJSON(t, http.MethodPost, ts.URL+"/api/v1/runs/"+divergeSourceRunID+"/nodes/worker.impl/diverge",
		`{"base_mode":"work_head","inline_hcl":"sandbox = sandbox.host_env\n"}`)
	require.Equal(t, http.StatusForbidden, resp403.StatusCode, string(body403))

	// 5. A missing required credential must be reported per key, before any run starts.
	respMissing, bodyMissing := doJSON(t, http.MethodPost, ts.URL+"/api/v1/runs/"+divergeSourceRunID+"/nodes/worker.impl/diverge",
		`{"base_mode":"work_head","namespace":"other"}`)
	require.Equal(t, http.StatusUnprocessableEntity, respMissing.StatusCode, string(bodyMissing))
	var missingBody struct {
		Error       string   `json:"error"`
		MissingKeys []string `json:"missing_keys"`
	}
	require.NoError(t, json.Unmarshal(bodyMissing, &missingBody))
	assert.NotEmpty(t, missingBody.MissingKeys)

	// None of the rejected requests may have started a run or pushed a branch.
	assert.Empty(t, backend.startCalls)
	assert.Empty(t, anchorer.snapshot())

	// 6. A successful diverge must never inherit the source Run's scoped secret.
	backend.mu.Lock()
	backend.envs[cfgKey(config.ScopeNamespace, "default", "", "COPILOT_TOKEN")] = config.EnvEntry{
		Name: "COPILOT_TOKEN", Scope: config.ScopeNamespace, Namespace: "default", Value: "namespace-token",
	}
	backend.mu.Unlock()
	respOK, bodyOK := doJSON(t, http.MethodPost, ts.URL+"/api/v1/runs/"+divergeSourceRunID+"/nodes/worker.impl/diverge", `{"base_mode":"work_head"}`)
	require.Equal(t, http.StatusCreated, respOK.StatusCode, string(bodyOK))
	assert.NotContains(t, string(bodyOK), divergeSourceSec)
	require.Len(t, backend.startCalls, 1)
	for _, value := range backend.startCalls[0].RunOverrides {
		assert.NotEqual(t, divergeSourceSec, value, "source Run secrets must never leak into the clone")
	}
}

// TestDivergeEndpoint_NilAnchorerPreservesExistenceAndUpstreamGuards pins the position of the
// `BranchAnchorer` precondition: it is a server-side configuration problem, so it must be reported
// only after every request guard. An unconfigured anchorer may never turn a 404/409 into a 503.
func TestDivergeEndpoint_NilAnchorerPreservesExistenceAndUpstreamGuards(t *testing.T) {
	srv, backend, store, anchorer := newDivergeTestServer(t, func(cfg *server.Config) {
		cfg.BranchAnchorer = nil
	})
	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	archive := buildTestSofaplanBytes(t, divergeServerPlan)
	seedDivergeSourceRun(t, store, backend, archive)

	// Satisfy guard 5 so a fully valid request actually reaches the configuration precondition.
	backend.mu.Lock()
	backend.envs[cfgKey(config.ScopeNamespace, "default", "", "COPILOT_TOKEN")] = config.EnvEntry{
		Name: "COPILOT_TOKEN", Scope: config.ScopeNamespace, Namespace: "default", Value: "namespace-token",
	}
	backend.envs[cfgKey(config.ScopeNamespace, "default", "", "GEMINI_API_KEY")] = config.EnvEntry{
		Name: "GEMINI_API_KEY", Scope: config.ScopeNamespace, Namespace: "default", Value: "namespace-key",
	}
	backend.mu.Unlock()

	divergeURL := func(runID, nodeAddr string) string {
		return ts.URL + "/api/v1/runs/" + runID + "/nodes/" + nodeAddr + "/diverge"
	}
	putsBefore := store.putCount()

	// 1. Unknown run must be a 404, not a 503.
	resp, body := doJSON(t, http.MethodPost, divergeURL("run-missing", "worker.impl"), `{"base_mode":"base"}`)
	assert.Equal(t, http.StatusNotFound, resp.StatusCode, body)

	// 2. Unknown node must be a 404, not a 503.
	resp, body = doJSON(t, http.MethodPost, divergeURL(divergeSourceRunID, "worker.nope"), `{"base_mode":"base"}`)
	assert.Equal(t, http.StatusNotFound, resp.StatusCode, body)

	// 3. An unfinished upstream must be a 409 naming the node, not a 503.
	backend.mu.Lock()
	for i := range backend.runs[divergeSourceRunID].Nodes {
		if backend.runs[divergeSourceRunID].Nodes[i].Address == "worker.plan" {
			backend.runs[divergeSourceRunID].Nodes[i].Status = node.StatusRunning
		}
	}
	backend.mu.Unlock()
	resp, body = doJSON(t, http.MethodPost, divergeURL(divergeSourceRunID, "worker.impl"), `{"base_mode":"base"}`)
	assert.Equal(t, http.StatusConflict, resp.StatusCode, body)
	assert.Contains(t, string(body), "worker.plan", "the 409 must name the unfinished upstream")

	// Restore the upstream and confirm a fully valid request reaches the 503.
	backend.mu.Lock()
	for i := range backend.runs[divergeSourceRunID].Nodes {
		if backend.runs[divergeSourceRunID].Nodes[i].Address == "worker.plan" {
			backend.runs[divergeSourceRunID].Nodes[i].Status = node.StatusSucceeded
		}
	}
	backend.mu.Unlock()
	resp, body = doJSON(t, http.MethodPost, divergeURL(divergeSourceRunID, "worker.impl"),
		`{"base_mode":"base","override_mode":"merge","namespace":"default"}`)
	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode, body)

	// No rejection may have started a Run, written a blob or pushed a branch.
	assert.Empty(t, backend.startCalls, "StartRun must never be called when the anchorer is unconfigured")
	assert.Empty(t, anchorer.snapshot())
	assert.Equal(t, putsBefore, store.putCount(), "no blob may be written before the anchorer precondition passes")
}
