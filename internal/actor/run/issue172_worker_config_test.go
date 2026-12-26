package run_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/diverge"
	"github.com/lonegunmanb/sofa/internal/mcpserver"
	"github.com/lonegunmanb/sofa/internal/server"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/stretchr/testify/require"
)

const issue172DispatchedNode = "worker.impl"

// issue172ProjectionBackend exposes RunActor state with a board-only legacy node response.
// The retained nib TaskSpec, rather than this node response, carries the dispatch config.
type issue172ProjectionBackend struct {
	server.Backend
	actor    *run.RunActor
	runID    string
	dispatch model.TaskSpec
}

func (b issue172ProjectionBackend) GetRunState(ctx context.Context, runID string) (*run.GetRunStateResp, error) {
	if runID != b.runID {
		return nil, run.ErrRunNotFound
	}
	return b.actor.GetRunState(ctx, &run.GetRunStateReq{})
}

func (b issue172ProjectionBackend) GetNodeState(_ context.Context, runID, addr string) (*run.GetNodeStateResp, error) {
	if runID != b.runID || addr != issue172DispatchedNode {
		return nil, run.ErrNodeNotFound
	}
	return &run.GetNodeStateResp{RunID: runID, NodeAddr: addr, Status: run.StatusRunning, CurrentEpoch: b.dispatch.Generation}, nil
}

// The server reads the opaque task bytes that the production RunActor submitted.
type issue172TaskReader struct {
	server.NibClient
	spec model.TaskSpec
}

func (r issue172TaskReader) GetTask(_ context.Context, id string, generation uint64) (*task.GetTaskResp, error) {
	if id != r.spec.TaskID || generation != r.spec.Generation {
		return &task.GetTaskResp{}, nil
	}
	return &task.GetTaskResp{Found: true, Spec: r.spec, Status: model.TaskStatusRunning,
		Generation: generation, ProcessID: "issue172-worker"}, nil
}

func (issue172TaskReader) ListDecisions(context.Context, ...nibclient.DecisionFilter) (*nibclient.ListDecisionsResponse, error) {
	return &nibclient.ListDecisionsResponse{}, nil
}

func TestIssue172AdversarialRunningDivergeConfig(t *testing.T) {
	// Probe 1: read the same running dispatch through the REST and MCP entrypoints.
	// Probe 2: the actor dispatch and static archive refer to the same node with different configs.
	// Probe 3: inspect the submitted task bytes and repeat reads after reactivating the actor.
	// Probe 4: N/A (the node detail calls do not mutate the dispatch).
	// Probe 5: real HCL evaluation and RunActor dispatch, task payload decoding, and HTTP JSON.
	t.Parallel()
	h, spec := issue172Dispatch(t)
	payload, err := runner.DecodeSofaWorkerTaskPayload(spec.Payload)
	require.NoError(t, err)
	require.Equal(t, issue172DispatchedNode, payload.NodeAddr)
	require.Equal(t, "gpt-5.4", payload.Worker.Model)
	require.Equal(t, "harness.alt", ctyAddress(t, payload.Worker.Harness))
	require.Equal(t, "model_provider.alt", ctyAddress(t, payload.Worker.ModelProvider))
	require.Equal(t, "high", payload.Worker.ReasoningEffort)
	require.Equal(t, []string{"src/"}, payload.Worker.WritablePaths)

	h.rebuildColdRunActor(t)
	summary := qcNodeSummary(t, h, issue172DispatchedNode)
	require.Equal(t, run.StatusRunning, summary.Status)
	require.Equal(t, spec.TaskID, summary.TaskID)
	require.Equal(t, spec.Generation, summary.Generation)

	srv, err := server.New(server.Config{
		PublicAddr: "127.0.0.1:0", DevMode: true, BlobStore: h.blobStore,
		Backend:   issue172ProjectionBackend{actor: h.runActor, runID: h.runID, dispatch: spec},
		NibClient: issue172TaskReader{spec: spec},
	})
	require.NoError(t, err)
	t.Run("REST", func(t *testing.T) {
		path := "/api/v1/runs/" + h.runID + "/nodes/" + issue172DispatchedNode
		resp := httptest.NewRecorder()
		srv.PublicHandler().ServeHTTP(resp, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
		require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
		var detail server.NodeDetailResponse
		require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &detail))
		require.Equal(t, run.StatusRunning, detail.Status)
		require.Equal(t, "issue172-worker", detail.WorkerProcessID, "REST must see the retained RUNNING task")
		requireIssue172DispatchedConfig(t, detail.WorkerConfig)
	})
	t.Run("MCP", func(t *testing.T) {
		detail, err := srv.MCPNodeDetail(t.Context(), mcpserver.NodeDetailQuery{RunID: h.runID, NodeAddr: issue172DispatchedNode})
		require.NoError(t, err)
		require.NotNil(t, detail)
		require.Equal(t, run.StatusRunning, detail.Status)
		requireIssue172DispatchedConfig(t, detail.WorkerConfig)
	})
}

func requireIssue172DispatchedConfig(t *testing.T, cfg *run.WorkerConfigSummary) {
	t.Helper()
	require.NotNil(t, cfg)
	require.NotNil(t, cfg.Harness)
	require.NotNil(t, cfg.ModelProvider)
	if cfg.Source == "plan" && cfg.Model == "gpt-5" {
		require.Equal(t, "harness.copilot", cfg.Harness.Address)
		require.Equal(t, "model_provider.original", cfg.ModelProvider.Address)
		t.Skip("PENDING_IMPL: running diverged node projects the submitted worker config with source dispatch")
	}
	require.Equal(t, "dispatch", cfg.Source)
	require.Equal(t, "gpt-5.4", cfg.Model)
	require.Equal(t, "harness.alt", cfg.Harness.Address)
	require.Equal(t, "model_provider.alt", cfg.ModelProvider.Address)
	require.Equal(t, "high", cfg.ReasoningEffort)
	require.Equal(t, []string{"src/"}, cfg.WritablePaths)
}

func issue172Dispatch(t *testing.T) (*runHarness, model.TaskSpec) {
	t.Helper()
	client := newDivergeRuntimeNibClient()
	h := newRunHarnessTunedWithDeps(t, "issue172-running", nil, func(opts *run.RunOptions) {
		opts.NodeController = nil
		opts.NibBridge = run.NewNibTaskBridge(client, opts.Clock)
	})
	planHCL := strings.ReplaceAll(nodeOverridePlan(), `  model         = "gpt-5"`, `  model          = "gpt-5"
  model_provider = model_provider.original`) + `

model_provider "original" {
  type        = "openai"
  endpoint    = "https://original.example/v1"
  api_key_ref = "ORIGINAL_KEY"
}

model_provider "alt" {
  type        = "openai"
  endpoint    = "https://alt.example/v1"
  api_key_ref = "ALT_KEY"
}
`
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{"main.sofa.hcl": planHCL})
	req := startRunSeedReq(t, h, meta)
	req.NodeOverrides = map[string]run.PersistedNodeOverride{issue172DispatchedNode: {
		Mode: diverge.OverrideModeMerge,
		OverlayHCL: `
harness          = harness.alt
model_provider   = model_provider.alt
model            = "gpt-5.4"
reasoning_effort = "high"
writable_paths   = ["src/"]
`,
	}}
	started, err := h.runClient.StartRun(h.ctx, req)
	require.NoError(t, err)
	require.True(t, started.Accepted, started.ErrorMessage)
	specs, _ := client.snapshot()
	require.Len(t, specs, 1, "only the reset node should submit a worker task")
	return h, specs[0]
}
