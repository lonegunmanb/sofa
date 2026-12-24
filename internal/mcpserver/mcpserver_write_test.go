package mcpserver_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/config"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/mcpserver"
)

// writeFakeService is a scripted implementation of the whole consumer-owned port. It records every
// write call and lets a test decide which protocol error (if any) a call must surface, so the
// mcpserver package can be exercised without importing internal/server (which would be a cycle).
type writeFakeService struct {
	writeFakeReadService

	mu      sync.Mutex
	queries []any

	forbidden        *mcpserver.ProtocolError
	fuse             *mcpserver.ProtocolError
	boardErr         error
	decideErr        error
	lastBoard        mcpserver.BoardMessageQuery
	lastRespond      mcpserver.RespondDecisionQuery
	lastFork         mcpserver.ForkRunQuery
	lastDiverge      mcpserver.DivergeNodeQuery
	lastResumeFailed mcpserver.ResumeFailedNodeQuery
	lastForceSucceed mcpserver.ForceSucceedNodeQuery
	lastUpsert       mcpserver.UpsertVarsQuery
	lastDelete       mcpserver.DeleteVarQuery
	lastRunDelete    mcpserver.RunLifecycleQuery
	lastTaints       mcpserver.UpdateWorkerTaintsQuery
	workerTaints     map[string][]string
}

// writeFakeReadService satisfies the ten read methods slice 116 needs. The write tests never read.
type writeFakeReadService struct{}

func (writeFakeReadService) MCPListRuns(context.Context, mcpserver.RunListQuery) ([]run.RunSummary, error) {
	return nil, nil
}

func (writeFakeReadService) MCPRunDetail(context.Context, mcpserver.RunDetailQuery) (*mcpserver.RunProjection, error) {
	return nil, nil
}

func (writeFakeReadService) MCPNodeDetail(context.Context, mcpserver.NodeDetailQuery) (*mcpserver.NodeProjection, error) {
	return nil, nil
}

func (writeFakeReadService) MCPNodeLogs(context.Context, mcpserver.NodeLogsQuery) (*mcpserver.NodeLogsPage, error) {
	return nil, nil
}

func (writeFakeReadService) MCPDecisions(context.Context, mcpserver.DecisionsQuery) ([]mcpserver.DecisionView, error) {
	return nil, nil
}

func (writeFakeReadService) MCPDecisionBrief(context.Context, mcpserver.DecisionBriefQuery) (*mcpserver.DecisionView, error) {
	return nil, nil
}

func (writeFakeReadService) MCPListVars(context.Context, mcpserver.ScopeVarsQuery) ([]config.VarEntryView, error) {
	return nil, nil
}

func (writeFakeReadService) MCPFindArtifact(context.Context, mcpserver.ArtifactQuery) (*mcpserver.ArtifactProjection, error) {
	return nil, nil
}

func (writeFakeReadService) MCPSensitiveValues(context.Context, string) ([]string, error) {
	return nil, nil
}

func (writeFakeReadService) MCPWorkerCapacity(context.Context) (json.RawMessage, error) {
	return nil, nil
}

func (writeFakeReadService) MCPSidecarAsk(context.Context, mcpserver.SidecarAskQuery) (*mcpserver.SidecarAskResult, error) {
	return nil, nil
}

func (writeFakeReadService) MCPSidecarGet(context.Context, mcpserver.SidecarGetQuery) (*mcpserver.SidecarStatusView, error) {
	return nil, nil
}

func (writeFakeReadService) MCPSidecarReset(context.Context, mcpserver.SidecarResetQuery) (*mcpserver.SidecarResetResult, error) {
	return nil, nil
}

func (f *writeFakeService) MCPSystemPauseStatus(context.Context) (*run.SystemPauseResp, error) {
	return &run.SystemPauseResp{ManualPausedCount: 2}, nil
}

func (f *writeFakeService) MCPSystemPause(_ context.Context, q mcpserver.SystemPauseQuery) (*run.SystemPauseResp, error) {
	f.record(q)
	return &run.SystemPauseResp{
		Paused:            true,
		Reason:            q.Reason,
		GraceSeconds:      q.GraceSeconds,
		Immediate:         q.Immediate,
		GlobalPausedCount: 1,
		AffectedRunIDs:    []string{"run-b"},
	}, nil
}

func (f *writeFakeService) MCPSystemEmergencyStop(_ context.Context, q mcpserver.SystemEmergencyStopQuery) (*run.SystemPauseResp, error) {
	f.record(q)
	return &run.SystemPauseResp{
		Paused:             true,
		EStop:              true,
		PauseSource:        run.PauseSourceEstop,
		Reason:             q.Reason,
		KilledLeases:       2,
		AffectedRunIDs:     []string{"run-b"},
		WorkerAcks:         []run.WorkerEstopAck{{WorkerAppID: "worker-1", KilledLeases: 2}},
		UnreachableWorkers: []string{},
	}, nil
}

func (f *writeFakeService) MCPSystemResume(context.Context) (*run.SystemPauseResp, error) {
	return &run.SystemPauseResp{ResumedRunIDs: []string{"run-b"}, AffectedRunIDs: []string{"run-b"}}, nil
}

func (f *writeFakeService) MCPMintPlanUpload(_ context.Context, q mcpserver.MintUploadQuery) (*mcpserver.MintUploadResult, error) {
	f.record(q)
	if f.fuse != nil {
		return nil, f.fuse
	}
	return &mcpserver.MintUploadResult{
		UploadURL: "http://127.0.0.1:8080/api/v1/runs/upload-tickets/ticket-1",
		RunID:     "run-upload",
		ExpiresAt: time.Unix(1_800_000_000, 0).UTC(),
	}, nil
}

func (f *writeFakeService) MCPForkRun(_ context.Context, q mcpserver.ForkRunQuery) (*mcpserver.ForkRunResult, error) {
	f.record(q)
	f.mu.Lock()
	f.lastFork = q
	f.mu.Unlock()
	if f.forbidden != nil {
		return nil, f.forbidden
	}
	if f.fuse != nil {
		return nil, f.fuse
	}
	return &mcpserver.ForkRunResult{RunID: "run-fork", Namespace: "default", Status: run.RunStatusPending, PlanSHA256: "sha"}, nil
}

func (f *writeFakeService) MCPPauseRun(_ context.Context, q mcpserver.RunLifecycleQuery) (*mcpserver.RunLifecycleResult, error) {
	f.record(q)
	return &mcpserver.RunLifecycleResult{RunID: q.RunID, Status: run.RunStatusPausing}, nil
}

func (f *writeFakeService) MCPResumeRun(_ context.Context, q mcpserver.RunLifecycleQuery) (*mcpserver.RunLifecycleResult, error) {
	f.record(q)
	return &mcpserver.RunLifecycleResult{RunID: q.RunID, Status: run.RunStatusRunning}, nil
}

func (f *writeFakeService) MCPDeleteRun(_ context.Context, q mcpserver.RunLifecycleQuery) (*mcpserver.RunLifecycleResult, error) {
	f.record(q)
	f.mu.Lock()
	f.lastRunDelete = q
	f.mu.Unlock()
	status := run.RunStatusDeleted
	if q.NoWait {
		status = run.RunStatusDeleting
	}
	return &mcpserver.RunLifecycleResult{RunID: q.RunID, Status: status}, nil
}

func (f *writeFakeService) MCPRerunNode(_ context.Context, q mcpserver.RerunNodeQuery) (*mcpserver.RerunNodeResult, error) {
	f.record(q)
	return &mcpserver.RerunNodeResult{RunID: q.RunID, NodeAddr: q.NodeAddr, Status: "PENDING"}, nil
}

func (f *writeFakeService) MCPResumeFailedNode(_ context.Context, q mcpserver.ResumeFailedNodeQuery) (*mcpserver.ResumeFailedNodeResult, error) {
	f.record(q)
	f.mu.Lock()
	f.lastResumeFailed = q
	f.mu.Unlock()
	return &mcpserver.ResumeFailedNodeResult{
		Resumed: true, RunID: q.RunID, NodeAddr: q.NodeAddr, Status: string(run.StatusQueuedSlot),
		Generation: 2, QCRoundBudget: 6,
		CheckpointRef: "runs/" + q.RunID + "/checkpoints/" + q.NodeAddr + "/seq-000006.json",
	}, nil
}

func (f *writeFakeService) MCPForceSucceedNode(_ context.Context, q mcpserver.ForceSucceedNodeQuery) (*mcpserver.ForceSucceedNodeResult, error) {
	f.record(q)
	f.mu.Lock()
	f.lastForceSucceed = q
	f.mu.Unlock()
	return &mcpserver.ForceSucceedNodeResult{
		Succeeded:          true,
		ForceAccepted:      true,
		RunID:              q.RunID,
		NodeAddr:           q.NodeAddr,
		Status:             string(run.StatusSucceeded),
		WorkBranch:         "sofa/work/" + q.RunID + "/" + q.NodeAddr,
		CommitSHA:          "abc123",
		AwakenedDownstream: []string{"worker.w2"},
		RunStatus:          string(run.RunStatusRunning),
		CheckpointSeq:      2,
		CheckpointSHA:      "abc123",
		GatekeeperVerified: !q.AllowUnverifiedGatekeeper,
	}, nil
}

func (f *writeFakeService) MCPDivergeNode(_ context.Context, q mcpserver.DivergeNodeQuery) (*mcpserver.DivergeNodeResult, error) {
	f.record(q)
	f.mu.Lock()
	f.lastDiverge = q
	f.mu.Unlock()
	if f.fuse != nil {
		return nil, f.fuse
	}
	base := q.BaseMode
	if strings.TrimSpace(base) == "" {
		base = run.DivergeBaseModeBase
	}
	return &mcpserver.DivergeNodeResult{
		RunID:            "run-diverge",
		ParentRunID:      q.RunID,
		DivergedFromNode: q.NodeAddr,
		BaseMode:         base,
		Namespace:        "default",
		Status:           run.RunStatusPending,
	}, nil
}

func (f *writeFakeService) MCPPostBoardMessage(_ context.Context, q mcpserver.BoardMessageQuery) (*mcpserver.BoardMessageResult, error) {
	f.record(q)
	f.mu.Lock()
	f.lastBoard = q
	f.mu.Unlock()
	if f.boardErr != nil {
		return nil, f.boardErr
	}
	return &mcpserver.BoardMessageResult{ID: "msg-1", Status: "PENDING", Epoch: 3}, nil
}

func (f *writeFakeService) MCPRespondDecision(_ context.Context, q mcpserver.RespondDecisionQuery) (*mcpserver.DecisionResolutionView, error) {
	f.record(q)
	f.mu.Lock()
	f.lastRespond = q
	f.mu.Unlock()
	if f.decideErr != nil {
		return nil, f.decideErr
	}
	return &mcpserver.DecisionResolutionView{RunID: q.RunID, NodeAddr: q.NodeAddr, Target: "node"}, nil
}

func (f *writeFakeService) MCPGrantNodeWritablePaths(_ context.Context, q mcpserver.GrantNodeWritablePathsQuery) (*mcpserver.GrantNodeWritablePathsResult, error) {
	f.record(q)
	return &mcpserver.GrantNodeWritablePathsResult{
		InitialWritablePaths:   []string{"src/"},
		GrantedWritablePaths:   q.Paths,
		EffectiveWritablePaths: append([]string{"src/"}, q.Paths...),
	}, nil
}

func (f *writeFakeService) MCPUpsertVars(_ context.Context, q mcpserver.UpsertVarsQuery) (*mcpserver.VarsWriteResult, error) {
	f.record(q)
	f.mu.Lock()
	f.lastUpsert = q
	f.mu.Unlock()
	if f.forbidden != nil {
		return nil, f.forbidden
	}
	return &mcpserver.VarsWriteResult{Scope: q.Scope, Namespace: q.Namespace}, nil
}

func (f *writeFakeService) MCPDeleteVar(_ context.Context, q mcpserver.DeleteVarQuery) (*mcpserver.VarsWriteResult, error) {
	f.record(q)
	f.mu.Lock()
	f.lastDelete = q
	f.mu.Unlock()
	if f.forbidden != nil {
		return nil, f.forbidden
	}
	return &mcpserver.VarsWriteResult{Scope: q.Scope, Namespace: q.Namespace, Names: []string{q.Name}}, nil
}

func (f *writeFakeService) MCPUpdateWorkerTaints(_ context.Context, q mcpserver.UpdateWorkerTaintsQuery) (*mcpserver.WorkerTaintsResult, error) {
	f.record(q)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastTaints = q
	if f.workerTaints == nil {
		f.workerTaints = map[string][]string{"gpu-1": {"upgrading"}}
	}
	previous := append([]string{}, f.workerTaints[q.ProcessID]...)
	next := append([]string{}, q.Taints...)
	switch q.Mode {
	case "add":
		next = slices.Concat(previous, q.Taints)
	case "remove":
		keep := make([]string, 0, len(previous))
		for _, token := range previous {
			if !containsToken(q.Taints, token) {
				keep = append(keep, token)
			}
		}
		next = keep
	}
	sort.Strings(next)
	next = dedupeTokens(next)
	f.workerTaints[q.ProcessID] = next
	taints := append([]string{}, next...)
	if taints == nil {
		taints = []string{}
	}
	previousTaints := append([]string{}, previous...)
	if previousTaints == nil {
		previousTaints = []string{}
	}
	return &mcpserver.WorkerTaintsResult{
		ProcessID:      q.ProcessID,
		Status:         "IDLE",
		Taints:         taints,
		PreviousTaints: previousTaints,
		ActiveSlots:    0,
		MaxConcurrency: 2,
		Drained:        len(taints) > 0,
	}, nil
}

// MCPWorkerCapacity mirrors the production projection so the update tool and the resource stay
// consistent inside the protocol-level tests.
func (f *writeFakeService) MCPWorkerCapacity(context.Context) (json.RawMessage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.workerTaints == nil {
		f.workerTaints = map[string][]string{"gpu-1": {"upgrading"}}
	}
	ids := make([]string, 0, len(f.workerTaints))
	for id := range f.workerTaints {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	workers := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		taints := append([]string{}, f.workerTaints[id]...)
		if taints == nil {
			taints = []string{}
		}
		workers = append(workers, map[string]any{
			"process_id":  id,
			"taints":      taints,
			"tainted":     len(taints) > 0,
			"status":      "IDLE",
			"empty_slots": 2,
		})
	}
	return json.Marshal(map[string]any{"workers": workers, "pending_claims": []any{}})
}

func containsToken(tokens []string, token string) bool {
	for _, candidate := range tokens {
		if candidate == token {
			return true
		}
	}
	return false
}

func dedupeTokens(tokens []string) []string {
	out := make([]string, 0, len(tokens))
	for _, token := range tokens {
		if len(out) == 0 || out[len(out)-1] != token {
			out = append(out, token)
		}
	}
	return out
}

func (f *writeFakeService) record(q any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queries = append(f.queries, q)
}

func (f *writeFakeService) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.queries)
}

// newWriteMCPFixture mounts the MCP handler over a Service fake and connects an official client.
func newWriteMCPFixture(t *testing.T, svc *writeFakeService) *mcp.ClientSession {
	t.Helper()
	handler, err := mcpserver.New(mcpserver.Config{Service: svc})
	require.NoError(t, err)
	t.Cleanup(func() { _ = handler.Close() })

	httpSrv := httptest.NewServer(handler)
	t.Cleanup(httpSrv.Close)

	client := mcp.NewClient(&mcp.Implementation{Name: "sofa-write-test", Version: "1.0.0"}, nil)
	transport := &mcp.StreamableClientTransport{Endpoint: httpSrv.URL}
	session, err := client.Connect(context.Background(), transport, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() })
	return session
}

// callTool invokes one tool and returns the decoded structured output.
func callTool(t *testing.T, session *mcp.ClientSession, name string, args map[string]any) map[string]any {
	t.Helper()
	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	require.NoError(t, err)
	require.False(t, res.IsError, "unexpected tool error: %v", res.Content)
	require.NotNil(t, res.StructuredContent)
	raw, err := json.Marshal(res.StructuredContent)
	require.NoError(t, err)
	var out map[string]any
	require.NoError(t, json.Unmarshal(raw, &out))
	return out
}

// callToolExpectJSONRPC invokes one tool and asserts the call failed with a top-level JSON-RPC error.
func callToolExpectJSONRPC(t *testing.T, session *mcp.ClientSession, name string, args map[string]any, code int64) *jsonrpc.Error {
	t.Helper()
	_, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	require.Error(t, err)
	var rpcErr *jsonrpc.Error
	require.True(t, errors.As(err, &rpcErr), "expected a *jsonrpc.Error, got %T: %v", err, err)
	assert.Equal(t, code, rpcErr.Code)
	require.NotEmpty(t, rpcErr.Data, "structured error data must be present")
	return rpcErr
}

// TestMCPWriteTools_ProtocolSurface pins the exact eleven-tool catalog and the annotation contract.
func TestMCPWriteTools_ProtocolSurface(t *testing.T) {
	svc := &writeFakeService{}
	session := newWriteMCPFixture(t, svc)

	res, err := session.ListTools(context.Background(), nil)
	require.NoError(t, err)

	byName := make(map[string]*mcp.Tool, len(res.Tools))
	for _, tool := range res.Tools {
		byName[tool.Name] = tool
	}

	wantWrite := []string{
		"sofa_mint_plan_upload",
		"sofa_fork_run",
		"sofa_pause_run",
		"sofa_resume_run",
		"sofa_delete_run",
		"sofa_rerun_node",
		"sofa_diverge_node",
		"sofa_post_board_message",
		"sofa_respond_decision",
		"sofa_resume_failed_node",
		"sofa_force_succeed_node",
		"sofa_upsert_vars",
		"sofa_delete_var",
		"sofa_update_worker_taints",
		"sofa_system_emergency_stop",
	}
	for _, name := range wantWrite {
		tool, ok := byName[name]
		require.True(t, ok, "missing write tool %s", name)
		require.NotNil(t, tool.Annotations, "tool %s must declare annotations", name)
		require.False(t, tool.Annotations.ReadOnlyHint, "tool %s must not be read-only", name)
	}

	// The seven 116 read tools must remain, and only they may be read-only.
	readTools := []string{
		"sofa_list_runs",
		"sofa_get_run",
		"sofa_get_node",
		"sofa_query_node_logs",
		"sofa_list_decisions",
		"sofa_get_decision_brief",
		"sofa_list_vars",
	}
	for _, name := range readTools {
		tool, ok := byName[name]
		require.True(t, ok, "missing read tool %s", name)
		require.True(t, tool.Annotations.ReadOnlyHint)
	}

	for _, name := range []string{"sofa_delete_run", "sofa_delete_var"} {
		require.True(t, byName[name].Annotations.DestructiveHint != nil && *byName[name].Annotations.DestructiveHint,
			"tool %s must be destructive", name)
	}

	// Taint updates are idempotent (set/add/remove converge) and never destructive.
	taintsTool := byName["sofa_update_worker_taints"]
	assert.True(t, taintsTool.Annotations.IdempotentHint)
	assert.Nil(t, taintsTool.Annotations.DestructiveHint)

	// The diverge base_mode enum must never contain a value that does not exist in the domain.
	schema, err := json.Marshal(byName["sofa_diverge_node"].InputSchema)
	require.NoError(t, err)
	assert.NotContains(t, string(schema), "original_base")
	assert.Contains(t, string(schema), run.DivergeBaseModeBase)
	assert.Contains(t, string(schema), run.DivergeBaseModeWorkHead)
}

// TestMCPWriteTools_LifecycleToolsDelegateAllEleven drives every tool once and proves each call lands
// on its own port method with the documented arguments.
func TestMCPWriteTools_LifecycleToolsDelegateAllEleven(t *testing.T) {
	svc := &writeFakeService{}
	session := newWriteMCPFixture(t, svc)

	mint := callTool(t, session, "sofa_mint_plan_upload", map[string]any{"namespace": "team-a"})
	assert.Equal(t, "run-upload", mint["run_id"])
	assert.Contains(t, mint["upload_url"], "/api/v1/runs/upload-tickets/")

	fork := callTool(t, session, "sofa_fork_run", map[string]any{
		"run_id": "run-parent",
		"vars":   map[string]any{"log_level": "debug"},
	})
	assert.Equal(t, "run-fork", fork["run_id"])
	assert.JSONEq(t, `"debug"`, string(svc.lastFork.Vars["log_level"]))
	assert.Equal(t, "sofa-write-test", svc.lastFork.Caller.ClientName)

	paused := callTool(t, session, "sofa_pause_run", map[string]any{"run_id": "run-1", "immediate": true})
	assert.Equal(t, "PAUSING", paused["status"])

	resumed := callTool(t, session, "sofa_resume_run", map[string]any{"run_id": "run-1"})
	assert.Equal(t, "RUNNING", resumed["status"])

	deleted := callTool(t, session, "sofa_delete_run", map[string]any{"run_id": "run-1"})
	assert.Equal(t, "DELETED", deleted["status"])
	assert.False(t, svc.lastRunDelete.NoWait)

	asyncDeleted := callTool(t, session, "sofa_delete_run", map[string]any{"run_id": "run-1", "no_wait": true})
	assert.Equal(t, "DELETING", asyncDeleted["status"])
	assert.True(t, svc.lastRunDelete.NoWait)

	rerun := callTool(t, session, "sofa_rerun_node", map[string]any{"run_id": "run-1", "node_addr": "worker.impl"})
	assert.Equal(t, "worker.impl", rerun["node_addr"])

	diverged := callTool(t, session, "sofa_diverge_node", map[string]any{
		"run_id":    "run-1",
		"node_addr": "worker.impl",
		"base_mode": "work_head",
	})
	assert.Equal(t, "work_head", diverged["base_mode"])
	assert.Equal(t, "work_head", svc.lastDiverge.BaseMode)
	assert.Equal(t, "merge", svc.lastDiverge.OverrideMode)

	board := callTool(t, session, "sofa_post_board_message", map[string]any{
		"run_id":    "run-1",
		"node_addr": "worker.impl",
		"message":   "please re-run the failing test",
	})
	assert.Equal(t, "msg-1", board["id"])
	assert.Equal(t, "please re-run the failing test", svc.lastBoard.Message)
	assert.Equal(t, "mcp", string(svc.lastBoard.Caller.Kind))
	assert.Equal(t, "sofa-write-test", svc.lastBoard.Caller.ClientName)

	decided := callTool(t, session, "sofa_respond_decision", map[string]any{
		"run_id":  "run-1",
		"card_id": "card-1",
		"answers": map[string]any{"db": map[string]any{"selected_options": []string{"postgres"}}},
	})
	assert.Equal(t, "node", decided["target"])
	assert.Equal(t, "card-1", svc.lastRespond.CardID)
	assert.Equal(t, "mcp", string(svc.lastRespond.Caller.Kind))

	upsert := callTool(t, session, "sofa_upsert_vars", map[string]any{
		"scope":     "namespace",
		"namespace": "team-a",
		"entries":   []any{map[string]any{"name": "log_level", "value": "debug"}},
	})
	assert.Equal(t, "namespace", upsert["scope"])
	require.Len(t, svc.lastUpsert.Entries, 1)
	assert.Equal(t, "log_level", svc.lastUpsert.Entries[0].Name)

	deletedVar := callTool(t, session, "sofa_delete_var", map[string]any{
		"scope": "global",
		"name":  "log_level",
	})
	assert.Equal(t, "log_level", svc.lastDelete.Name)
	assert.Equal(t, []any{"log_level"}, deletedVar["names"])

	// Every tool reached its port method; sofa_delete_run is called twice to cover no_wait.
	assert.Equal(t, 12, svc.callCount())
}

// TestMCPWriteTools_ResumeFailedNode drives the checkpoint resume tool through full and default
// options and proves negative extra rounds are rejected as JSON-RPC invalid params.
func TestMCPWriteTools_ForceSucceedNode(t *testing.T) {
	svc := &writeFakeService{}
	session := newWriteMCPFixture(t, svc)

	out := callTool(t, session, "sofa_force_succeed_node", map[string]any{
		"run_id":                      "run-1",
		"node_addr":                   "worker.impl",
		"reason":                      "hand off validated checkpoint",
		"allow_unverified_gatekeeper": true,
	})
	assert.Equal(t, true, out["succeeded"])
	assert.Equal(t, true, out["force_accepted"])
	assert.Equal(t, "run-1", out["run_id"])
	assert.Equal(t, "worker.impl", out["node_addr"])
	assert.Equal(t, string(run.StatusSucceeded), out["status"])
	assert.Equal(t, "sofa/work/run-1/worker.impl", out["work_branch"])
	assert.Equal(t, "abc123", out["commit_sha"])
	assert.Equal(t, []any{"worker.w2"}, out["awakened_downstream"])
	assert.Equal(t, string(run.RunStatusRunning), out["run_status"])
	assert.EqualValues(t, 2, out["checkpoint_seq"])
	assert.Equal(t, "abc123", out["checkpoint_sha"])
	assert.Equal(t, false, out["gatekeeper_verified"])

	q := svc.lastForceSucceed
	assert.Equal(t, "run-1", q.RunID)
	assert.Equal(t, "worker.impl", q.NodeAddr)
	assert.Equal(t, "hand off validated checkpoint", q.Reason)
	assert.True(t, q.AllowUnverifiedGatekeeper)
	assert.Equal(t, "sofa-write-test", q.Caller.ClientName)

	_, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "sofa_force_succeed_node",
		Arguments: map[string]any{
			"run_id":    "run-1",
			"node_addr": "worker.impl",
			"reason":    "   ",
		},
	})
	require.Error(t, err)
	var rpcErr *jsonrpc.Error
	require.True(t, errors.As(err, &rpcErr), "expected a *jsonrpc.Error, got %T: %v", err, err)
	assert.EqualValues(t, jsonrpc.CodeInvalidParams, rpcErr.Code)
}

func TestMCPWriteTools_ResumeFailedNode(t *testing.T) {
	svc := &writeFakeService{}
	session := newWriteMCPFixture(t, svc)

	resumed := callTool(t, session, "sofa_resume_failed_node", map[string]any{
		"run_id":          "run-1",
		"node_addr":       "worker.impl",
		"reset_qc_rounds": false,
		"extra_qc_rounds": 2,
		"message":         "continue from checkpoint",
	})
	assert.Equal(t, true, resumed["resumed"])
	assert.Equal(t, "run-1", resumed["run_id"])
	assert.Equal(t, "worker.impl", resumed["node_addr"])
	assert.Equal(t, string(run.StatusQueuedSlot), resumed["status"])
	assert.EqualValues(t, 2, resumed["generation"])
	assert.EqualValues(t, 6, resumed["qc_round_budget"])
	assert.Equal(t, "runs/run-1/checkpoints/worker.impl/seq-000006.json", resumed["checkpoint_ref"])

	q := svc.lastResumeFailed
	assert.Equal(t, "run-1", q.RunID)
	assert.Equal(t, "worker.impl", q.NodeAddr)
	require.NotNil(t, q.ResetQCRounds)
	assert.False(t, *q.ResetQCRounds)
	assert.Equal(t, 2, q.ExtraQCRounds)
	assert.Equal(t, "continue from checkpoint", q.Message)
	assert.Equal(t, "sofa-write-test", q.Caller.ClientName)

	svc.mu.Lock()
	svc.lastResumeFailed = mcpserver.ResumeFailedNodeQuery{}
	svc.mu.Unlock()
	callTool(t, session, "sofa_resume_failed_node", map[string]any{
		"run_id":    "run-1",
		"node_addr": "worker.impl",
	})
	q = svc.lastResumeFailed
	assert.Nil(t, q.ResetQCRounds, "omitted reset_qc_rounds must stay nil for backend default true")
	assert.Equal(t, 0, q.ExtraQCRounds)
	assert.Empty(t, q.Message)

	_, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "sofa_resume_failed_node",
		Arguments: map[string]any{
			"run_id":          "run-1",
			"node_addr":       "worker.impl",
			"extra_qc_rounds": -1,
		},
	})
	require.Error(t, err)
	var rpcErr *jsonrpc.Error
	require.True(t, errors.As(err, &rpcErr), "expected a *jsonrpc.Error, got %T: %v", err, err)
	assert.EqualValues(t, jsonrpc.CodeInvalidParams, rpcErr.Code)
	assert.Contains(t, strings.ToLower(rpcErr.Message), "extra_qc_rounds")
}

// TestMCPWriteTools_UpdateWorkerTaints drives the twelfth write tool through every mode and proves
// the worker capacity resource observes the same mutation.
func TestMCPWriteTools_UpdateWorkerTaints(t *testing.T) {
	svc := &writeFakeService{}
	session := newWriteMCPFixture(t, svc)

	added := callTool(t, session, "sofa_update_worker_taints", map[string]any{
		"process_id": "gpu-1",
		"mode":       "add",
		"taints":     []any{"b", "a"},
	})
	assert.Equal(t, "gpu-1", added["process_id"])
	assert.Equal(t, "IDLE", added["status"])
	assert.Equal(t, []any{"a", "b", "upgrading"}, added["taints"])
	assert.Equal(t, []any{"upgrading"}, added["previous_taints"])
	assert.Equal(t, float64(2), added["max_concurrency"])
	assert.Equal(t, true, added["drained"])
	assert.Equal(t, "add", svc.lastTaints.Mode)
	assert.Equal(t, "sofa-write-test", svc.lastTaints.Caller.ClientName)

	res, err := session.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: "sofa://workers/capacity"})
	require.NoError(t, err)
	require.Len(t, res.Contents, 1)
	var capacity map[string]any
	require.NoError(t, json.Unmarshal([]byte(res.Contents[0].Text), &capacity))
	workers, ok := capacity["workers"].([]any)
	require.True(t, ok)
	require.Len(t, workers, 1)
	assert.Equal(t, []any{"a", "b", "upgrading"}, workers[0].(map[string]any)["taints"])

	removed := callTool(t, session, "sofa_update_worker_taints", map[string]any{
		"process_id": "gpu-1",
		"mode":       "remove",
		"taints":     []any{"upgrading"},
	})
	assert.Equal(t, []any{"a", "b"}, removed["taints"])
	assert.Equal(t, []any{"a", "b", "upgrading"}, removed["previous_taints"])

	cleared := callTool(t, session, "sofa_update_worker_taints", map[string]any{
		"process_id": "gpu-1",
		"mode":       "set",
		"taints":     []any{},
	})
	assert.Equal(t, []any{}, cleared["taints"])
	assert.Equal(t, false, cleared["drained"])

	set := callTool(t, session, "sofa_update_worker_taints", map[string]any{
		"process_id": "gpu-1",
		"mode":       "set",
		"taints":     []any{"z", "y"},
	})
	assert.Equal(t, []any{"y", "z"}, set["taints"])

	for name, args := range map[string]map[string]any{
		"blank process id":    {"process_id": "  ", "mode": "set"},
		"unknown mode":        {"process_id": "gpu-1", "mode": "toggle"},
		"empty add taints":    {"process_id": "gpu-1", "mode": "add", "taints": []any{}},
		"invalid taint token": {"process_id": "gpu-1", "mode": "add", "taints": []any{"bad token"}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := session.CallTool(context.Background(), &mcp.CallToolParams{
				Name:      "sofa_update_worker_taints",
				Arguments: args,
			})
			require.Error(t, err)
			var rpcErr *jsonrpc.Error
			require.True(t, errors.As(err, &rpcErr), "expected a *jsonrpc.Error, got %T: %v", err, err)
			assert.EqualValues(t, jsonrpc.CodeInvalidParams, rpcErr.Code)
		})
	}
}

// TestMCPWriteTools_ForbiddenAndFuseAreTopLevelJSONRPCErrors pins the protocol-level error contract.
func TestMCPWriteTools_ForbiddenAndFuseAreTopLevelJSONRPCErrors(t *testing.T) {
	t.Run("forbidden fork override", func(t *testing.T) {
		svc := &writeFakeService{forbidden: mcpserver.NewForbiddenError("variable", "db_pass")}
		session := newWriteMCPFixture(t, svc)
		rpcErr := callToolExpectJSONRPC(t, session, "sofa_fork_run", map[string]any{
			"run_id": "run-1",
			"vars":   map[string]any{"db_pass": "plain"},
		}, mcpserver.CodeForbidden)
		var data map[string]any
		require.NoError(t, json.Unmarshal(rpcErr.Data, &data))
		assert.Equal(t, "variable", data["kind"])
		assert.Equal(t, "db_pass", data["name"])
	})

	t.Run("forbidden cross-scope var upsert", func(t *testing.T) {
		svc := &writeFakeService{forbidden: mcpserver.NewForbiddenError("variable", "db_pass")}
		session := newWriteMCPFixture(t, svc)
		rpcErr := callToolExpectJSONRPC(t, session, "sofa_upsert_vars", map[string]any{
			"scope":     "namespace",
			"namespace": "team-a",
			"entries":   []any{map[string]any{"name": "db_pass", "value": "plain", "sensitive": false}},
		}, mcpserver.CodeForbidden)
		assert.Contains(t, rpcErr.Message, "db_pass")
	})

	t.Run("forbidden delete var", func(t *testing.T) {
		svc := &writeFakeService{forbidden: mcpserver.NewForbiddenError("variable", "db_pass")}
		session := newWriteMCPFixture(t, svc)
		_ = callToolExpectJSONRPC(t, session, "sofa_delete_var", map[string]any{
			"scope": "global",
			"name":  "db_pass",
		}, mcpserver.CodeForbidden)
	})

	t.Run("lineage fuse", func(t *testing.T) {
		svc := &writeFakeService{fuse: mcpserver.NewFuseError("mcp_lineage_depth", 2, 3)}
		session := newWriteMCPFixture(t, svc)
		rpcErr := callToolExpectJSONRPC(t, session, "sofa_diverge_node", map[string]any{
			"run_id":    "run-1",
			"node_addr": "worker.impl",
		}, mcpserver.CodeResourceExhausted)
		var data map[string]any
		require.NoError(t, json.Unmarshal(rpcErr.Data, &data))
		assert.Equal(t, "mcp_lineage_depth", data["limit"])
		assert.EqualValues(t, 2, data["max"])
		assert.EqualValues(t, 3, data["current"])
	})
}

// TestMCPWriteTools_BoardMessageGuidanceAndInputValidation covers the non-protocol refusals.
func TestMCPWriteTools_BoardMessageGuidanceAndInputValidation(t *testing.T) {
	svc := &writeFakeService{boardErr: errors.New(
		"invalid decision: node worker.impl has a pending request_decision card that must be answered before posting a board message; use sofa_respond_decision")}
	session := newWriteMCPFixture(t, svc)

	// A gated node is a business refusal, not a protocol refusal: the client must see a readable
	// `IsError` result that names the answering tool, never a JSON-RPC error it cannot explain.
	res := callToolExpectIsError(t, session, "sofa_post_board_message", map[string]any{
		"run_id":    "run-1",
		"node_addr": "worker.impl",
		"message":   "hello",
	})
	assert.Contains(t, toolResultText(res), "sofa_respond_decision")

	// The removed `mode` field must be rejected by the typed tool schema, before any handler fallback.
	callToolExpectIsError(t, session, "sofa_pause_run", map[string]any{"run_id": "run-1", "mode": "sometime"})
}

// TestMCPWriteTools_NamespaceAndScopeAreForced proves the caller cannot smuggle a namespace into a
// fork and cannot address the run scope through the variable tools.
func TestMCPWriteTools_NamespaceAndScopeAreForced(t *testing.T) {
	svc := &writeFakeService{}
	session := newWriteMCPFixture(t, svc)

	// `namespace` is deliberately absent from the fork schema: the port inherits it from the parent
	// Run, so a caller cannot smuggle one in. The typed decoder silently ignores unknown arguments,
	// so the schema itself is what has to prove the field does not exist.
	tools, err := session.ListTools(context.Background(), nil)
	require.NoError(t, err)
	fork := toolByName(t, tools, "sofa_fork_run")
	properties, ok := fork.InputSchema.(map[string]any)["properties"].(map[string]any)
	require.True(t, ok, "fork tool must publish an object input schema")
	assert.NotContains(t, properties, "namespace")

	callTool(t, session, "sofa_fork_run", map[string]any{"run_id": "run-1"})
	assert.Equal(t, "run-1", svc.lastFork.RunID)

	_, err = session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "sofa_upsert_vars",
		Arguments: map[string]any{"scope": "run", "entries": []any{}},
	})
	require.Error(t, err)
	var rpcErr *jsonrpc.Error
	require.True(t, errors.As(err, &rpcErr))
	assert.EqualValues(t, jsonrpc.CodeInvalidParams, rpcErr.Code)
}

// toolByName returns the advertised tool with the given name.
func toolByName(t *testing.T, res *mcp.ListToolsResult, name string) *mcp.Tool {
	t.Helper()
	for _, tool := range res.Tools {
		if tool.Name == name {
			return tool
		}
	}
	t.Fatalf("tool %q is not advertised", name)
	return nil
}

// callToolExpectIsError invokes one tool and asserts the call reported a business failure through
// `CallToolResult{IsError:true}` instead of a JSON-RPC protocol error.
func callToolExpectIsError(t *testing.T, session *mcp.ClientSession, name string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	require.NoError(t, err, "a business refusal must not surface as a JSON-RPC error")
	require.NotNil(t, res)
	require.True(t, res.IsError, "expected an IsError tool result, got %v", res.Content)
	return res
}

// toolResultText flattens the text blocks of a tool result for assertion.
func toolResultText(res *mcp.CallToolResult) string {
	if res == nil {
		return ""
	}
	var b strings.Builder
	for _, content := range res.Content {
		if text, ok := content.(*mcp.TextContent); ok {
			b.WriteString(text.Text)
		}
	}
	return b.String()
}
