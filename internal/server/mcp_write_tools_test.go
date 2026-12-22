package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sort"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/config"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/git"
	"github.com/lonegunmanb/sofa/internal/mcpserver"
	"github.com/lonegunmanb/sofa/internal/server"
	"github.com/lonegunmanb/sofa/internal/session"
)

// --- slice 117: the eleven control-plane write tools ------------------------
//
// These tests drive the production public handler through an official MCP client, so they exercise
// the real `*server.Server` port implementation rather than a fake. They are the server-side half of
// the slice: internal/mcpserver proves the protocol surface, these prove the orchestration.

// callWriteTool returns the structured payload of one write tool call.
func callWriteTool(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) map[string]any {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	require.NoError(t, err)
	require.NotNil(t, res)
	require.Falsef(t, res.IsError, "%s failed: %s", name, contentText(res))
	raw, err := json.Marshal(res.StructuredContent)
	require.NoError(t, err)
	var out map[string]any
	require.NoError(t, json.Unmarshal(raw, &out))
	return out
}

// contentText flattens a tool result into readable text so a failure names the real reason.
func contentText(res *mcp.CallToolResult) string {
	if res == nil {
		return "<nil result>"
	}
	var parts []string
	for _, content := range res.Content {
		if text, ok := content.(*mcp.TextContent); ok {
			parts = append(parts, text.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// callWriteToolJSONRPC asserts the call failed with a top-level JSON-RPC error and returns it.
func callWriteToolJSONRPC(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) (*jsonrpc.Error, map[string]any) {
	t.Helper()
	_, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	require.Error(t, err)
	var rpcErr *jsonrpc.Error
	require.True(t, errors.As(err, &rpcErr), "expected a *jsonrpc.Error, got %T: %v", err, err)
	data := map[string]any{}
	if len(rpcErr.Data) > 0 {
		require.NoError(t, json.Unmarshal(rpcErr.Data, &data))
	}
	return rpcErr, data
}

// callWriteToolIsError asserts a business refusal surfaced as an `IsError` tool result.
func callWriteToolIsError(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) string {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	require.NoError(t, err, "a business refusal must not become a JSON-RPC error")
	require.NotNil(t, res)
	require.Truef(t, res.IsError, "%s should have been refused", name)
	return contentText(res)
}

// postRawUpload redeems a minted `.sofaplan` ticket exactly like an external client: a bare body with
// no authentication other than the ticket itself.
func postRawUpload(t *testing.T, baseURL, path string, archive []byte) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, baseURL+path, bytes.NewReader(archive))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, body
}

// ticketPath strips the absolute prefix from a minted upload URL so the test can reach the local
// httptest listener instead of whatever public address the server advertises.
func ticketPath(t *testing.T, uploadURL string) string {
	t.Helper()
	idx := strings.Index(uploadURL, "/api/v1/runs/upload-tickets/")
	require.GreaterOrEqual(t, idx, 0, "upload_url must point at the ticket endpoint")
	return uploadURL[idx:]
}

// seedHarnessCredentials satisfies the fixture plan's preflight so derived runs can be admitted.
func seedHarnessCredentials(t *testing.T, backend *memBackend) {
	t.Helper()
	_, err := backend.UpsertConfig(context.Background(), &config.UpsertEntriesReq{
		Scope: config.ScopeGlobal,
		Entries: []config.EntryInput{
			{Name: "COPILOT_TOKEN", Value: "copilot-token"},
			{Name: "GEMINI_API_KEY", Value: "gemini-key"},
		},
	})
	require.NoError(t, err)
}

// seedLifecycleNodes registers the node summaries and NodeActor projections the write tools read.
func seedLifecycleNodes(backend *memBackend, runID string) {
	backend.mu.Lock()
	defer backend.mu.Unlock()
	st, ok := backend.runs[runID]
	if !ok || st == nil {
		st = &run.GetRunStateResp{RunID: runID}
		backend.runs[runID] = st
	}
	st.Nodes = []run.NodeRunSummary{
		{
			Address:          "worker.plan",
			CanonicalAddress: "worker.plan",
			Kind:             "worker",
			Status:           run.StatusSucceeded,
			CurrentEpoch:     1,
			WorkBranch:       git.WorkBranchName(runID, "worker.plan"),
			CommitSHA:        divergePlanSHA,
			BaseSHA:          divergePlanSHA,
			RepoURL:          divergeRepoURL,
		},
		{
			Address:          "worker.impl",
			CanonicalAddress: "worker.impl",
			Kind:             "worker",
			Status:           run.StatusFailed,
			CurrentEpoch:     2,
			WorkBranch:       git.WorkBranchName(runID, "worker.impl"),
			CommitSHA:        divergeImplSHA,
			BaseSHA:          divergePlanSHA,
			RepoURL:          divergeRepoURL,
		},
	}
	if backend.nodes == nil {
		backend.nodes = map[string]*run.GetNodeStateResp{}
	}
	// worker.impl is FAILED (it is the node under repair), which is a status NodeActor accepts board
	// messages for; worker.plan is done and is only read through the run projection.
	for addr, status := range map[string]run.NodeStatus{
		"worker.plan": run.StatusSucceeded,
		"worker.impl": run.StatusFailed,
	} {
		key := runID + "\x00" + addr
		if backend.nodes[key] == nil {
			backend.nodes[key] = &run.GetNodeStateResp{RunID: runID, NodeAddr: addr, Status: status}
		}
	}
}

// TestMCPWriteTools_FullLifecycleDivergeAndAllFourDecisionKinds is the slice 117 end-to-end case:
// mint -> upload -> board message -> every decision kind -> diverge(work_head) -> pause/resume/rerun/
// delete, all through the official MCP client.
func TestMCPWriteTools_FullLifecycleDivergeAndAllFourDecisionKinds(t *testing.T) {
	srv, backend, store, _ := newDivergeTestServer(t, func(c *server.Config) {
		c.AllowHostSandbox = true
	})
	archive := buildTestSofaplanBytes(t, divergeServerPlan)
	seedDivergeSourceRun(t, store, backend, archive)
	// The upload redemption route preflights the plan, so the harness credentials the fixture plan
	// declares must resolve.
	seedHarnessCredentials(t, backend)

	ts := newMCPTestServer(t, srv)
	cs := connectReadOnlyMCP(t, ts, testToken)

	var mintedRunID string
	t.Run("mint upload ticket and redeem the plan", func(t *testing.T) {
		minted := callWriteTool(t, cs, "sofa_mint_plan_upload", map[string]any{"namespace": "default"})
		mintedRunID, _ = minted["run_id"].(string)
		require.NotEmpty(t, mintedRunID)
		uploadURL, _ := minted["upload_url"].(string)
		require.Contains(t, uploadURL, "/api/v1/runs/upload-tickets/")
		require.NotEmpty(t, minted["expires_at"])

		status, body := postRawUpload(t, ts.URL, ticketPath(t, uploadURL), archive)
		require.Equalf(t, http.StatusCreated, status, "ticket redemption failed: %s", body)

		// The redeemed Run was created by the MCP client, so its lineage starts at depth one.
		backend.mu.Lock()
		defer backend.mu.Unlock()
		var req *run.StartRunReq
		for i := range backend.startCalls {
			if backend.startCalls[i].RunID == mintedRunID {
				req = &backend.startCalls[i]
			}
		}
		require.NotNil(t, req, "the redeemed ticket must reach StartRun")
		assert.Equal(t, session.CallerKindMCP, req.CreatedBy.EffectiveKind())
		assert.Equal(t, uint32(1), req.MCPLineageDepth)
		assert.True(t, req.SingleUse, "an upload ticket is single-use")
	})

	t.Run("board message records MCP provenance", func(t *testing.T) {
		seedLifecycleNodes(backend, mintedRunID)
		posted := callWriteTool(t, cs, "sofa_post_board_message", map[string]any{
			"run_id":    mintedRunID,
			"node_addr": "worker.impl",
			"message":   "please retry with debug logging",
		})
		assert.NotEmpty(t, posted["id"])

		backend.mu.Lock()
		defer backend.mu.Unlock()
		require.NotEmpty(t, backend.interjectCalls)
		last := backend.interjectCalls[len(backend.interjectCalls)-1]
		assert.Equal(t, "please retry with debug logging", last.Message)
		assert.Equal(t, session.CallerKindMCP, last.Source.EffectiveKind())
		assert.Equal(t, "sofa-readonly-test", last.Source.ClientName,
			"the handshake client name must travel with the message")
	})

	t.Run("board message is refused while a card is unanswered", func(t *testing.T) {
		seedLifecycleNodes(backend, mintedRunID)
		backend.mu.Lock()
		for i := range backend.runs[mintedRunID].Nodes {
			if backend.runs[mintedRunID].Nodes[i].CanonicalAddress == "worker.impl" {
				backend.runs[mintedRunID].Nodes[i].Status = run.StatusWaitingHuman
				backend.runs[mintedRunID].Nodes[i].PendingDecisionID = "card-gate"
			}
		}
		backend.nodes[mintedRunID+"\x00worker.impl"].Status = run.StatusWaitingHuman
		backend.nodes[mintedRunID+"\x00worker.impl"].DecisionCards = []run.DecisionCard{{
			CardID:   "card-gate",
			RunID:    mintedRunID,
			NodeAddr: "worker.impl",
			Kind:     run.DecisionKindRequestDecision,
			Status:   run.DecisionStatusPending,
			Question: "which database?",
		}}
		backend.mu.Unlock()

		text := callWriteToolIsError(t, cs, "sofa_post_board_message", map[string]any{
			"run_id":    mintedRunID,
			"node_addr": "worker.impl",
			"message":   "just do it",
		})
		assert.Contains(t, text, "sofa_respond_decision",
			"the refusal must name the tool that can unblock the node")

		// Answering the card is what unblocks the board.
		callWriteTool(t, cs, "sofa_respond_decision", map[string]any{
			"run_id":          mintedRunID,
			"card_id":         "card-gate",
			"node_addr":       "worker.impl",
			"selected_option": "postgres",
		})
	})

	t.Run("all four decision kinds route to the owning actor", func(t *testing.T) {
		seedLifecycleNodes(backend, mintedRunID)
		backend.mu.Lock()
		baseSubmit, baseTrap := len(backend.submitCalls), len(backend.submitTrapCalls)
		backend.mu.Unlock()
		backend.mu.Lock()
		backend.nodes[mintedRunID+"\x00worker.impl"].DecisionCards = []run.DecisionCard{
			{
				CardID:    "card-request",
				RunID:     mintedRunID,
				NodeAddr:  "worker.impl",
				Kind:      run.DecisionKindRequestDecision,
				Status:    run.DecisionStatusPending,
				Question:  "pick a lane",
				Questions: []session.DecisionQuestion{{ID: "q1", Question: "why?"}},
			},
			{
				CardID:   "card-pause",
				RunID:    mintedRunID,
				NodeAddr: "worker.impl",
				Kind:     run.DecisionKindPauseForHuman,
				Status:   run.DecisionStatusPending,
				Question: "resume?",
				Options:  []string{"resume", "abort"},
			},
			{
				CardID:      "card-trap-human",
				RunID:       mintedRunID,
				NodeAddr:    "worker.impl",
				Kind:        run.DecisionKindTrapHuman,
				Status:      run.DecisionStatusPending,
				Question:    "approve the change?",
				TrapOptions: []run.TrapOption{{ID: "approve", Label: "Approve"}, {ID: "reject", Label: "Reject", RequireFeedback: true}},
			},
		}
		mergeTrap := run.DecisionCard{
			CardID:      "card-merge-trap",
			RunID:       mintedRunID,
			NodeAddr:    "worker.merge",
			Kind:        run.DecisionKindTrapHuman,
			Status:      run.DecisionStatusPending,
			Question:    "merge the PR?",
			TrapOptions: []run.TrapOption{{ID: "merge", Label: "Merge"}},
		}
		prClosed := run.DecisionCard{
			CardID:   "card-pr-closed",
			RunID:    mintedRunID,
			NodeAddr: "worker.merge",
			Kind:     run.DecisionKindTrapPRClosed,
			Status:   run.DecisionStatusPending,
			Question: "the PR was closed upstream",
		}
		backend.runTrapCards["worker.merge"] = []run.DecisionCard{mergeTrap, prClosed}
		backend.runs[mintedRunID].TrapDecisions = []run.DecisionCard{mergeTrap, prClosed}
		backend.mu.Unlock()

		// 1. request_decision with a multi-question answers payload.
		answered := callWriteTool(t, cs, "sofa_respond_decision", map[string]any{
			"run_id":  mintedRunID,
			"card_id": "card-request",
			"answers": map[string]any{
				"q1": map[string]any{"selected_options": []string{"a"}, "text": "because"},
			},
		})
		assert.Equal(t, "node", answered["target"])
		assert.Equal(t, "worker.impl", answered["node_addr"])

		backend.mu.Lock()
		require.Len(t, backend.submitCalls, baseSubmit+1)
		first := backend.submitCalls[len(backend.submitCalls)-1]
		backend.mu.Unlock()
		require.Contains(t, first.Answers, "q1")
		assert.Equal(t, []string{"a"}, first.Answers["q1"].SelectedOptions)
		assert.Equal(t, "because", first.Answers["q1"].Text)
		assert.Equal(t, session.CallerKindMCP, first.Source.EffectiveKind())

		// 2. pause_for_human.
		callWriteTool(t, cs, "sofa_respond_decision", map[string]any{
			"run_id":          mintedRunID,
			"card_id":         "card-pause",
			"node_addr":       "worker.impl",
			"selected_option": "resume",
		})

		// 3. a worker-owned trap_human card.
		callWriteTool(t, cs, "sofa_respond_decision", map[string]any{
			"run_id":          mintedRunID,
			"card_id":         "card-trap-human",
			"node_addr":       "worker.impl",
			"selected_option": "approve",
		})

		// 4. a merge-host trap_human card, with the owning node resolved from the card id.
		mergeAnswer := callWriteTool(t, cs, "sofa_respond_decision", map[string]any{
			"run_id":          mintedRunID,
			"card_id":         "card-merge-trap",
			"selected_option": "merge",
		})
		assert.Equal(t, "run_trap", mergeAnswer["target"],
			"a merge gate has no NodeActor, so it must route to the RunActor trap path")
		assert.Equal(t, "worker.merge", mergeAnswer["node_addr"])

		// 5. the closed-PR trap, addressed explicitly.
		closedAnswer := callWriteTool(t, cs, "sofa_respond_decision", map[string]any{
			"run_id":      mintedRunID,
			"card_id":     "card-pr-closed",
			"node_addr":   "worker.merge",
			"answer_text": "reopened upstream",
		})
		assert.Equal(t, "run_trap", closedAnswer["target"])

		backend.mu.Lock()
		assert.Len(t, backend.submitCalls, baseSubmit+3, "the three node cards travel the node path")
		assert.Len(t, backend.submitTrapCalls, baseTrap+2, "the two trap cards travel the run trap path")
		backend.mu.Unlock()

		// Re-submitting an already answered card is a business conflict, never a silent success.
		text := callWriteToolIsError(t, cs, "sofa_respond_decision", map[string]any{
			"run_id":          mintedRunID,
			"card_id":         "card-request",
			"node_addr":       "worker.impl",
			"selected_option": "a",
		})
		assert.NotEmpty(t, text)
	})

	t.Run("diverge from work_head", func(t *testing.T) {
		diverged := callWriteTool(t, cs, "sofa_diverge_node", map[string]any{
			"run_id":    divergeSourceRunID,
			"node_addr": "worker.impl",
			"base_mode": "work_head",
		})
		assert.Equal(t, "work_head", diverged["base_mode"])
		assert.Equal(t, divergeSourceRunID, diverged["parent_run_id"])
		assert.Equal(t, "worker.impl", diverged["diverged_from_node"])
		newRunID, _ := diverged["run_id"].(string)
		require.NotEmpty(t, newRunID)

		backend.mu.Lock()
		defer backend.mu.Unlock()
		var req *run.StartRunReq
		for i := range backend.startCalls {
			if backend.startCalls[i].RunID == newRunID {
				req = &backend.startCalls[i]
			}
		}
		require.NotNil(t, req)
		assert.Equal(t, session.CallerKindMCP, req.CreatedBy.EffectiveKind())
		assert.Equal(t, uint32(1), req.MCPLineageDepth)
	})

	t.Run("pause resume rerun delete", func(t *testing.T) {
		seedLifecycleNodes(backend, mintedRunID)

		paused := callWriteTool(t, cs, "sofa_pause_run", map[string]any{
			"run_id":    mintedRunID,
			"immediate": true,
		})
		assert.Equal(t, string(run.RunStatusPaused), paused["status"])

		resumed := callWriteTool(t, cs, "sofa_resume_run", map[string]any{"run_id": mintedRunID})
		assert.Equal(t, string(run.RunStatusRunning), resumed["status"])

		rerun := callWriteTool(t, cs, "sofa_rerun_node", map[string]any{
			"run_id":    mintedRunID,
			"node_addr": "worker.impl",
		})
		assert.Equal(t, "worker.impl", rerun["node_addr"])

		deleted := callWriteTool(t, cs, "sofa_delete_run", map[string]any{"run_id": mintedRunID})
		assert.Equal(t, string(run.RunStatusDeleted), deleted["status"])

		backend.mu.Lock()
		assert.Len(t, backend.pauseCalls, 1)
		assert.Len(t, backend.resumeCalls, 1)
		assert.Len(t, backend.rerunCalls, 1)
		assert.Len(t, backend.deleteCalls, 1)
		backend.mu.Unlock()
	})
}

// TestMCPWriteTools_CrossScopeSensitiveVarsRejectedWithJSONRPC32024 proves the capability ceiling
// cannot be side-stepped by writing a sensitive variable in the other scope.
func TestMCPWriteTools_CrossScopeSensitiveVarsRejectedWithJSONRPC32024(t *testing.T) {
	srv, backend, store, _ := newDivergeTestServer(t, nil)
	seedDivergeSourceRun(t, store, backend, buildTestSofaplanBytes(t, divergeServerPlan))

	// `db_pass` is sensitive in the global tier; `log_level` is ordinary.
	require.NoError(t, backend.UpsertVars2(context.Background(), config.ScopeGlobal, "", "", []config.VarInput{
		{Name: "db_pass", Value: json.RawMessage(`"s3cret"`), Sensitive: true},
		{Name: "log_level", Value: json.RawMessage(`"info"`)},
	}))

	ts := newMCPTestServer(t, srv)
	cs := connectReadOnlyMCP(t, ts, testToken)

	t.Run("fork cannot override a sensitive variable", func(t *testing.T) {
		rpcErr, data := callWriteToolJSONRPC(t, cs, "sofa_fork_run", map[string]any{
			"run_id": divergeSourceRunID,
			"vars":   map[string]any{"db_pass": "plaintext"},
		})
		assert.EqualValues(t, mcpserver.CodeForbidden, rpcErr.Code)
		assert.Equal(t, "db_pass", data["name"])

		backend.mu.Lock()
		assert.Empty(t, backend.startCalls, "a refused fork must never start a run")
		backend.mu.Unlock()
	})

	t.Run("namespace write cannot shadow a global secret", func(t *testing.T) {
		rpcErr, data := callWriteToolJSONRPC(t, cs, "sofa_upsert_vars", map[string]any{
			"scope":     "namespace",
			"namespace": "default",
			"entries": []any{
				map[string]any{"name": "db_pass", "value": "plaintext", "sensitive": false},
			},
		})
		assert.EqualValues(t, mcpserver.CodeForbidden, rpcErr.Code)
		assert.Equal(t, "global", data["sensitive_scope"])
		assert.Equal(t, "namespace", data["target_scope"])
	})

	t.Run("global delete of a sensitive variable is refused", func(t *testing.T) {
		rpcErr, data := callWriteToolJSONRPC(t, cs, "sofa_delete_var", map[string]any{
			"scope": "global",
			"name":  "db_pass",
		})
		assert.EqualValues(t, mcpserver.CodeForbidden, rpcErr.Code)
		assert.Equal(t, "db_pass", data["name"])

		backend.mu.Lock()
		_, stillThere := backend.vars[cfgKey(config.ScopeGlobal, "", "", "db_pass")]
		backend.mu.Unlock()
		assert.True(t, stillThere, "the secret must survive a refused delete")
	})

	t.Run("ordinary variables still succeed", func(t *testing.T) {
		upserted := callWriteTool(t, cs, "sofa_upsert_vars", map[string]any{
			"scope": "global",
			"entries": []any{
				map[string]any{"name": "log_level", "value": "debug"},
			},
		})
		assert.Equal(t, "global", upserted["scope"])
		assert.Equal(t, []any{"log_level"}, upserted["names"])

		backend.mu.Lock()
		assert.JSONEq(t, `"debug"`, string(backend.vars[cfgKey(config.ScopeGlobal, "", "", "log_level")].value))
		backend.mu.Unlock()

		deleted := callWriteTool(t, cs, "sofa_delete_var", map[string]any{
			"scope": "global",
			"name":  "log_level",
		})
		assert.Equal(t, []any{"log_level"}, deleted["names"])
	})

	t.Run("marking a variable sensitive over MCP is refused", func(t *testing.T) {
		rpcErr, data := callWriteToolJSONRPC(t, cs, "sofa_upsert_vars", map[string]any{
			"scope":     "namespace",
			"namespace": "default",
			"entries": []any{
				map[string]any{"name": "api_token", "value": "abc", "sensitive": true},
			},
		})
		assert.EqualValues(t, mcpserver.CodeForbidden, rpcErr.Code)
		assert.Equal(t, "api_token", data["name"])
	})
}

// TestMCPWriteTools_LineageAndActiveRunFuseReturnsJSONRPC32025 proves the opt-in fuse is enforced on
// the derived-run depth and that a human REST fork is never fenced by it.
func TestMCPWriteTools_LineageAndActiveRunFuseReturnsJSONRPC32025(t *testing.T) {
	srv, backend, store, _ := newDivergeTestServer(t, func(c *server.Config) {
		c.MCPMaxLineageDepth = 2
		c.AllowHostSandbox = true
	})
	seedDivergeSourceRun(t, store, backend, buildTestSofaplanBytes(t, divergeServerPlan))
	seedHarnessCredentials(t, backend)

	ts := newMCPTestServer(t, srv)
	cs := connectReadOnlyMCP(t, ts, testToken)

	diverge := func(t *testing.T, runID string) map[string]any {
		t.Helper()
		return callWriteTool(t, cs, "sofa_diverge_node", map[string]any{
			"run_id":    runID,
			"node_addr": "worker.impl",
			"base_mode": "base",
		})
	}

	// Depth 1.
	first := diverge(t, divergeSourceRunID)
	firstRunID, _ := first["run_id"].(string)
	require.NotEmpty(t, firstRunID)
	seedLifecycleNodes(backend, firstRunID)

	// Depth 2 still fits under MCPMaxLineageDepth = 2.
	second := diverge(t, firstRunID)
	secondRunID, _ := second["run_id"].(string)
	require.NotEmpty(t, secondRunID)
	assert.NotEqual(t, firstRunID, secondRunID)

	// Depth 3 trips the fuse before any overlay work is attempted.
	rpcErr, data := callWriteToolJSONRPC(t, cs, "sofa_diverge_node", map[string]any{
		"run_id":    secondRunID,
		"node_addr": "worker.impl",
		"base_mode": "base",
	})
	assert.EqualValues(t, mcpserver.CodeResourceExhausted, rpcErr.Code)
	assert.Equal(t, "mcp_lineage_depth", data["limit"])
	assert.EqualValues(t, 2, data["max"])
	assert.EqualValues(t, 3, data["current"])

	t.Run("a human REST fork is never fenced and resets the lineage depth", func(t *testing.T) {
		resp, body := doJSON(t, http.MethodPost,
			ts.URL+"/api/v1/runs/"+divergeSourceRunID+"/fork", `{"vars":{}}`)
		require.Equalf(t, http.StatusCreated, resp.StatusCode, "human fork failed: %s", body)

		var forked struct {
			RunID string `json:"run_id"`
		}
		require.NoError(t, json.Unmarshal(body, &forked))
		require.NotEmpty(t, forked.RunID)

		backend.mu.Lock()
		defer backend.mu.Unlock()
		var req *run.StartRunReq
		for i := range backend.startCalls {
			if backend.startCalls[i].RunID == forked.RunID {
				req = &backend.startCalls[i]
			}
		}
		require.NotNil(t, req)
		assert.Equal(t, session.CallerKindHuman, req.CreatedBy.EffectiveKind())
		assert.Zero(t, req.MCPLineageDepth, "a human fork always restarts at depth 0")
	})
}

// TestMCPWriteTools_VarsScopeIsLimitedToPersistentTiers proves the run tier is unreachable and the
// namespace qualifier is mandatory for the namespace scope.
func TestMCPWriteTools_VarsScopeIsLimitedToPersistentTiers(t *testing.T) {
	srv, _, _, _ := newDivergeTestServer(t, nil)
	ts := newMCPTestServer(t, srv)
	cs := connectReadOnlyMCP(t, ts, testToken)

	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{name: "run scope", args: map[string]any{"scope": "run", "name": "x"}},
		{name: "missing namespace", args: map[string]any{"scope": "namespace", "name": "x"}},
		{name: "unknown scope", args: map[string]any{"scope": "team", "name": "x"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rpcErr, _ := callWriteToolJSONRPC(t, cs, "sofa_delete_var", tc.args)
			assert.EqualValues(t, jsonrpc.CodeInvalidParams, rpcErr.Code)
		})
	}
}

// TestMCPWriteTools_VarsWriteNamesAreSorted keeps the projection deterministic for clients that diff
// successive responses.
func TestMCPWriteTools_VarsWriteNamesAreSorted(t *testing.T) {
	srv, _, _, _ := newDivergeTestServer(t, nil)
	ts := newMCPTestServer(t, srv)
	cs := connectReadOnlyMCP(t, ts, testToken)

	upserted := callWriteTool(t, cs, "sofa_upsert_vars", map[string]any{
		"scope": "global",
		"entries": []any{
			map[string]any{"name": "zeta", "value": 1},
			map[string]any{"name": "alpha", "value": 2},
		},
	})
	names := make([]string, 0, 2)
	for _, raw := range upserted["names"].([]any) {
		names = append(names, raw.(string))
	}
	assert.True(t, sort.StringsAreSorted(names), "names must be sorted, got %v", names)
}

// TestMCPWriteTools_UpdateWorkerTaints drives the twelfth write tool against the production port and
// proves the worker capacity resource observes the same mutation through the shared response builder.
func TestMCPWriteTools_UpdateWorkerTaints(t *testing.T) {
	registryFake := newMutableWorkerRegistry(workerTaintFixture()...)
	srv, _, _ := newTestServer(t, func(c *server.Config) {
		c.Workers = registryFake
	})
	ts := newMCPTestServer(t, srv)
	cs := connectReadOnlyMCP(t, ts, testToken)

	added := callWriteTool(t, cs, "sofa_update_worker_taints", map[string]any{
		"process_id": "idle-1",
		"mode":       "add",
		"taints":     []any{"b", "a"},
	})
	assert.Equal(t, "idle-1", added["process_id"])
	assert.Equal(t, "HEALTHY", added["status"])
	assert.Equal(t, []any{"a", "b", "upgrading"}, added["taints"])
	assert.Equal(t, []any{"upgrading"}, added["previous_taints"])
	assert.Equal(t, float64(0), added["active_slots"])
	assert.Equal(t, float64(8), added["max_concurrency"])
	assert.Equal(t, true, added["drained"])

	res, err := cs.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: "sofa://workers/capacity"})
	require.NoError(t, err)
	require.Len(t, res.Contents, 1)
	var capacity struct {
		Workers []map[string]any `json:"workers"`
	}
	require.NoError(t, json.Unmarshal([]byte(res.Contents[0].Text), &capacity))
	var idle map[string]any
	for _, worker := range capacity.Workers {
		if worker["process_id"] == "idle-1" {
			idle = worker
		}
	}
	require.NotNil(t, idle, "worker capacity resource must include idle-1")
	assert.Equal(t, []any{"a", "b", "upgrading"}, idle["taints"])

	removed := callWriteTool(t, cs, "sofa_update_worker_taints", map[string]any{
		"process_id": "idle-1",
		"mode":       "remove",
		"taints":     []any{"upgrading"},
	})
	assert.Equal(t, []any{"a", "b"}, removed["taints"])
	assert.Equal(t, []any{"a", "b", "upgrading"}, removed["previous_taints"])

	cleared := callWriteTool(t, cs, "sofa_update_worker_taints", map[string]any{
		"process_id": "idle-1",
		"mode":       "set",
		"taints":     []any{},
	})
	assert.Equal(t, []any{}, cleared["taints"])
	assert.Equal(t, false, cleared["drained"])

	// Business outcomes are readable IsError results, never transport failures.
	notFound := callWriteToolIsError(t, cs, "sofa_update_worker_taints", map[string]any{
		"process_id": "ghost",
		"mode":       "set",
		"taints":     []any{"x"},
	})
	assert.Contains(t, strings.ToLower(notFound), "not found")
	dead := callWriteToolIsError(t, cs, "sofa_update_worker_taints", map[string]any{
		"process_id": "dead-1",
		"mode":       "set",
		"taints":     []any{"x"},
	})
	assert.Contains(t, strings.ToLower(dead), "dead")

	rpcErr, _ := callWriteToolJSONRPC(t, cs, "sofa_update_worker_taints", map[string]any{
		"process_id": "idle-1",
		"mode":       "toggle",
	})
	assert.Equal(t, int64(jsonrpc.CodeInvalidParams), rpcErr.Code)
}
