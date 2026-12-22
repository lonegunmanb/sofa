package server_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/run"
)

func issue166Card(runID, cardID, nodeAddr string, kind run.DecisionCardKind) run.DecisionCard {
	return run.DecisionCard{
		CardID:   cardID,
		RunID:    runID,
		NodeAddr: nodeAddr,
		Kind:     kind,
		Status:   run.DecisionStatusPending,
	}
}

func fetchDecisionViews(t *testing.T, ts *httptest.Server, query string) map[string]string {
	t.Helper()
	resp, raw := doBoardRequest(t, ts, http.MethodGet, "/api/v1/decisions"+query, "")
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	var body struct {
		Decisions []struct {
			CardID string `json:"card_id"`
			Status string `json:"status"`
		} `json:"decisions"`
	}
	require.NoError(t, json.Unmarshal(raw, &body))
	out := make(map[string]string, len(body.Decisions))
	for _, c := range body.Decisions {
		out[c.CardID] = c.Status
	}
	return out
}

func fetchDecisionCount(t *testing.T, ts *httptest.Server, query string) int {
	t.Helper()
	resp, raw := doBoardRequest(t, ts, http.MethodGet, "/api/v1/decisions"+query+"&count_only=true", "")
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	var body struct {
		Count int `json:"count"`
	}
	require.NoError(t, json.Unmarshal(raw, &body))
	return body.Count
}

func TestIssue166ListDecisionsPrunesGhostPendingCards(t *testing.T) {
	srv, backend, _ := newTestServer(t, nil)

	// Already-persisted ghost PENDING card on a SUCCEEDED node.
	backend.runs["run-ghost-done"] = &run.GetRunStateResp{
		RunID: "run-ghost-done", Namespace: "default", Status: run.RunStatusSucceeded,
		Nodes: []run.NodeRunSummary{
			{Address: "worker.done", CanonicalAddress: "worker.done", Kind: "worker", Status: run.StatusSucceeded},
		},
	}
	backend.runSummaries["run-ghost-done"] = run.RunSummary{
		RunID: "run-ghost-done", Namespace: "default", Status: run.RunStatusSucceeded,
	}
	ghostDone := issue166Card("run-ghost-done", "card-ghost-done", "worker.done", run.DecisionKindRequestDecision)
	backend.decisionCards["run-ghost-done"] = []run.DecisionCard{ghostDone}
	backend.nodes["run-ghost-done\x00worker.done"] = &run.GetNodeStateResp{
		RunID: "run-ghost-done", NodeAddr: "worker.done", Status: run.StatusSucceeded,
		DecisionCards: []run.DecisionCard{ghostDone},
	}

	// Already-persisted ghost PENDING card on a RUNNING node.
	backend.runs["run-ghost-running"] = &run.GetRunStateResp{
		RunID: "run-ghost-running", Namespace: "default", Status: run.RunStatusRunning,
		Nodes: []run.NodeRunSummary{
			{Address: "worker.run", CanonicalAddress: "worker.run", Kind: "worker", Status: run.StatusRunning},
		},
	}
	backend.runSummaries["run-ghost-running"] = run.RunSummary{
		RunID: "run-ghost-running", Namespace: "default", Status: run.RunStatusRunning,
	}
	backend.decisionCards["run-ghost-running"] = []run.DecisionCard{
		issue166Card("run-ghost-running", "card-ghost-running", "worker.run", run.DecisionKindRequestDecision),
	}

	// Genuine active cards: a matching WAITING_HUMAN worker card and a trap "human" card.
	backend.runs["run-live"] = &run.GetRunStateResp{
		RunID: "run-live", Namespace: "default", Status: run.RunStatusWaitingHuman,
		Nodes: []run.NodeRunSummary{
			{
				Address: "worker.live", CanonicalAddress: "worker.live", Kind: "worker",
				Status: run.StatusWaitingHuman, PendingDecisionID: "card-live",
			},
		},
	}
	backend.runSummaries["run-live"] = run.RunSummary{
		RunID: "run-live", Namespace: "default", Status: run.RunStatusWaitingHuman,
	}
	backend.decisionCards["run-live"] = []run.DecisionCard{
		issue166Card("run-live", "card-live", "worker.live", run.DecisionKindRequestDecision),
		issue166Card("run-live", "card-mismatch", "worker.live", run.DecisionKindRequestDecision),
		issue166Card("run-live", "card-trap", "worker.live", run.DecisionKindTrapHuman),
	}

	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	pending := fetchDecisionViews(t, ts, "?status=PENDING")
	assert.NotContains(t, pending, "card-ghost-done", "ghost PENDING card on a SUCCEEDED node must not be listed")
	assert.NotContains(t, pending, "card-ghost-running", "ghost PENDING card on a RUNNING node must not be listed")
	assert.NotContains(t, pending, "card-mismatch", "card not matching PendingDecisionID must not be listed as PENDING")
	assert.Equal(t, string(run.DecisionStatusPending), pending["card-live"])
	assert.Equal(t, string(run.DecisionStatusPending), pending["card-trap"])
	assert.Equal(t, 2, fetchDecisionCount(t, ts, "?status=PENDING"),
		"only the active WAITING_HUMAN worker and trap \"human\" cards count toward the badge")

	all := fetchDecisionViews(t, ts, "")
	assert.Equal(t, string(run.DecisionStatusInvalidated), all["card-ghost-done"],
		"historical ghost card must be projected as INVALIDATED, never PENDING")
	assert.Equal(t, string(run.DecisionStatusInvalidated), all["card-ghost-running"])
	assert.Equal(t, string(run.DecisionStatusInvalidated), all["card-mismatch"])
	assert.Equal(t, string(run.DecisionStatusPending), all["card-live"])
	assert.Equal(t, string(run.DecisionStatusPending), all["card-trap"])

	resp, raw := doBoardRequest(t, ts, http.MethodGet,
		"/api/v1/decisions/card-ghost-done?run=run-ghost-done&node=worker.done", "")
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))
	var lookup struct {
		CardID string `json:"card_id"`
		Status string `json:"status"`
	}
	require.NoError(t, json.Unmarshal(raw, &lookup))
	assert.Equal(t, "card-ghost-done", lookup.CardID)
	assert.Equal(t, string(run.DecisionStatusInvalidated), lookup.Status,
		"deep-linked ghost card lookup must also project INVALIDATED")
}
