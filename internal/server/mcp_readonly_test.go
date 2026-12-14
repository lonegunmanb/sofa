package server_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/legacy/node"
	"github.com/lonegunmanb/sofa/internal/server"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- 116 QC-006 / QC-007: required projections and one shared HCL export -------------------

// connectReadOnlyMCP dials the Streamable HTTP endpoint exactly the way an external MCP client does.
func connectReadOnlyMCP(t *testing.T, ts *httptest.Server, token string) *mcp.ClientSession {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "sofa-readonly-test", Version: "1.0.0"}, nil)
	transport := &mcp.StreamableClientTransport{
		Endpoint:   ts.URL + "/mcp",
		HTTPClient: &http.Client{Transport: &mcpBearerTransport{token: token, base: ts.Client().Transport}},
	}
	session, err := client.Connect(context.Background(), transport, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() })
	return session
}

type mcpBearerTransport struct {
	token string
	base  http.RoundTripper
}

func (b *mcpBearerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	out := req.Clone(req.Context())
	out.Header.Set("Authorization", "Bearer "+b.token)
	base := b.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(out)
}

// newMCPTestServer starts the production public handler for the lifetime of the test. The
// connection teardown is a cleanup (not a defer) so the streaming client closes first: a still-open
// SSE stream would otherwise block httptest.Server.Close forever.
func newMCPTestServer(t *testing.T, srv *server.Server) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(srv.PublicHandler())
	t.Cleanup(func() {
		ts.CloseClientConnections()
		ts.Close()
	})
	return ts
}

// callReadTool returns the structured payload of one read-only tool call.
func callReadTool(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) map[string]any {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	require.NoError(t, err)
	require.NotNil(t, res)
	require.Falsef(t, res.IsError, "%s failed: %v", name, res.Content)
	raw, err := json.Marshal(res.StructuredContent)
	require.NoError(t, err)
	var out map[string]any
	require.NoError(t, json.Unmarshal(raw, &out))
	return out
}

// seedReadOnlyProjectionRun registers one run with a dispatched worker (authoritative DispatchSpec
// config), an undispatched worker (compiled-plan fallback) and one decision card.
func seedReadOnlyProjectionRun(t *testing.T, store *countingBlobStore, backend *memBackend) {
	t.Helper()
	archive := buildTestSofaplanBytes(t, divergeServerPlan)
	seedDivergeSourceRun(t, store, backend, archive)

	backend.mu.Lock()
	defer backend.mu.Unlock()
	st := backend.runs[divergeSourceRunID]
	st.Nodes = append(st.Nodes, run.NodeRunSummary{
		Address:          "source.project",
		CanonicalAddress: "source.project",
		Kind:             "source",
		Status:           node.StatusSucceeded,
	})
	backend.nodes[divergeSourceRunID+"\x00worker.impl"].WorkerConfig = &node.WorkerConfigSummary{
		Source:     "dispatch",
		Model:      "gpt-5",
		Harness:    &node.ResolvedHarnessSummary{Name: "copilot"},
		Permission: "workspace-write",
		ToolIDs:    []string{"repo.edit"},
	}
	backend.nodes[divergeSourceRunID+"\x00worker.impl"].DecisionCards = []node.DecisionCard{{
		CardID:     "card-impl",
		RunID:      divergeSourceRunID,
		NodeAddr:   "worker.impl",
		Kind:       node.DecisionKindPauseForHuman,
		Status:     node.DecisionStatusPending,
		Question:   "retry the failing step?",
		Context:    "the worker failed on the last checkpoint",
		Options:    []string{"retry", "abort"},
		WidgetHTML: "<div>agent html</div>",
		Snapshot: &node.DecisionContextSnapshot{
			NodeKind:          "worker",
			WorkBranch:        "sofa/run-1/worker-impl",
			CommitSHA:         divergeImplSHA,
			LastCheckpointSeq: 3,
			Completed:         []string{"wrote the parser"},
			TestEvidence:      []string{"go test ./internal/parser"},
		},
	}}
}

func TestMCPReadOnly_NodeWorkerConfigSnapshotAndSharedHCL(t *testing.T) {
	srv, backend, store, _ := newDivergeTestServer(t, nil)
	seedReadOnlyProjectionRun(t, store, backend)

	ts := newMCPTestServer(t, srv)
	cs := connectReadOnlyMCP(t, ts, testToken)

	// QC-006: a dispatched node carries the sanitized DispatchSpec projection.
	var restHCL run.NodeHCLResponse
	t.Run("dispatched node exposes worker_config and exports HCL", func(t *testing.T) {
		out := callReadTool(t, cs, "sofa_get_node", map[string]any{
			"run_id":      divergeSourceRunID,
			"node_addr":   "worker.impl",
			"include_hcl": true,
		})
		config, ok := out["worker_config"].(map[string]any)
		require.True(t, ok, "worker_config is mandatory: %#v", out)
		assert.Equal(t, "dispatch", config["source"])
		assert.Equal(t, "gpt-5", config["model"])
		assert.Equal(t, "workspace-write", config["permission"])
		harness, ok := config["harness"].(map[string]any)
		require.True(t, ok)
		assert.Equal(t, "copilot", harness["name"])

		assert.NotContains(t, out, "hcl_error", "a plan-backed node must export cleanly")
		hcl, ok := out["hcl"].(map[string]any)
		require.True(t, ok, "hcl payload missing: %#v", out["hcl_error"])
		require.NoError(t, json.Unmarshal([]byte(mustJSON(t, hcl)), &restHCL))
		assert.Contains(t, restHCL.HCL, `worker "impl"`)
		assert.Equal(t, "worker", hcl["kind"])
		assert.Equal(t, true, hcl["has_work_head"])
	})

	// QC-006: an undispatched node falls back to the compiled plan configuration.
	t.Run("undispatched node falls back to the compiled plan", func(t *testing.T) {
		out := callReadTool(t, cs, "sofa_get_node", map[string]any{
			"run_id":    divergeSourceRunID,
			"node_addr": "worker.plan",
		})
		config, ok := out["worker_config"].(map[string]any)
		require.True(t, ok, "the static plan projection must fill worker_config: %#v", out)
		assert.Equal(t, "plan", config["source"], "an undispatched node has no DispatchSpec yet")
		assert.Equal(t, "gpt-5", config["model"])
	})

	// QC-006: the distinct DecisionContextSnapshot must ride the MCP brief, without widget HTML.
	t.Run("decision brief carries the context snapshot", func(t *testing.T) {
		out := callReadTool(t, cs, "sofa_get_decision_brief", map[string]any{
			"run_id":    divergeSourceRunID,
			"card_id":   "card-impl",
			"node_addr": "worker.impl",
		})
		snapshot, ok := out["snapshot"].(map[string]any)
		require.True(t, ok, "snapshot is mandatory: %#v", out)
		assert.Equal(t, "worker", snapshot["node_kind"])
		assert.Equal(t, "sofa/run-1/worker-impl", snapshot["work_branch"])
		assert.Equal(t, divergeImplSHA, snapshot["commit_sha"])
		assert.Equal(t, float64(3), snapshot["last_checkpoint_seq"])
		assert.Equal(t, []any{"wrote the parser"}, snapshot["completed"])
		assert.NotContains(t, out, "widget_html")
		assert.NotContains(t, out, "widget_blob_key")
	})

	// QC-007: the REST editor and the MCP tool must render the very same export.
	t.Run("REST and MCP share one HCL projection", func(t *testing.T) {
		resp, body := doJSON(t, http.MethodGet,
			ts.URL+"/api/v1/runs/"+divergeSourceRunID+"/nodes/worker.impl/hcl", "")
		require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
		var rest run.NodeHCLResponse
		require.NoError(t, json.Unmarshal(body, &rest))
		assert.Equal(t, restHCL.HCL, rest.HCL, "both adapters must export identical source")
		assert.Equal(t, restHCL.Kind, rest.Kind)
		assert.Equal(t, restHCL.WorkHeadSHA, rest.WorkHeadSHA)
		assert.NotEmpty(t, rest.AvailableSymbols.Sandboxes,
			"the REST editor still ships the reference symbols")
	})

	// QC-007: the failure classification is shared as well, so the two messages cannot drift.
	t.Run("non-editable node keeps the REST status and the same MCP diagnostic", func(t *testing.T) {
		resp, body := doJSON(t, http.MethodGet,
			ts.URL+"/api/v1/runs/"+divergeSourceRunID+"/nodes/source.project/hcl", "")
		require.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode, string(body))
		var restErr struct {
			Error string `json:"error"`
		}
		require.NoError(t, json.Unmarshal(body, &restErr))
		require.NotEmpty(t, restErr.Error)

		out := callReadTool(t, cs, "sofa_get_node", map[string]any{
			"run_id":      divergeSourceRunID,
			"node_addr":   "source.project",
			"include_hcl": true,
		})
		assert.NotContains(t, out, "hcl")
		assert.Equal(t, restErr.Error, fmt.Sprint(out["hcl_error"]),
			"the MCP diagnostic must be the shared projection's message")
	})

	// The frozen REST status codes are untouched by the extraction.
	t.Run("REST status contract is unchanged", func(t *testing.T) {
		resp, _ := doJSON(t, http.MethodGet,
			ts.URL+"/api/v1/runs/"+divergeSourceRunID+"/nodes/worker.nope/hcl", "")
		assert.Equal(t, http.StatusNotFound, resp.StatusCode)

		resp, _ = doJSON(t, http.MethodGet,
			ts.URL+"/api/v1/runs/run-absent/nodes/worker.impl/hcl", "")
		assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	})
}

// TestMCPPortIsMountedOnPublicHandler proves the transport really is the production handler.
func TestMCPPortIsMountedOnPublicHandler(t *testing.T) {
	srv, _, _, _ := newDivergeTestServer(t, nil)
	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	req, err := http.NewRequest(http.MethodPost, ts.URL+"/mcp", nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode, "an unauthenticated MCP call must never reach the SPA")
}
