package server

import (
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestIssue167WritablePathsE2E_DecisionGrantThenAdHocGrant drives the full operator flow over the
// public REST surface against a real RunActor and CachingBackend: a pending sofa_request_decision
// card exposes requested_writable_paths, the operator grants a subset while answering, the node
// detail reflects Initial vs Temporary Granted vs Effective, an ad-hoc grant widens the node, and
// invalid paths are rejected without mutating state.
func TestIssue167WritablePathsE2E_DecisionGrantThenAdHocGrant(t *testing.T) {
	t.Parallel()
	backend := newIssue167APIBackend(t, run.StatusWaitingHuman, []string{}, nil)
	client := newIssue167DecisionClient()
	request, ok := buildWorkerDecisionCreateRequest(task.TaskEvent{
		TaskID: issue167Task, RunID: issue167Run, NodeAddr: issue167Node, Generation: issue167Epoch, Epoch: issue167Epoch, Attempt: 1,
	}, nibWorkerOutcomePayload{DecisionRequest: &session.DecisionRequest{
		Question:               "Allow temporary writes under docs?",
		Context:                "The docs page must be updated before QC can inspect it.",
		Category:               session.DecisionCategoryArchitecture,
		RequestedWritablePaths: []string{"docs/**", "private/**"},
	}})
	require.True(t, ok)
	created, err := client.CreateDecision(t.Context(), request)
	require.NoError(t, err)
	client.card = *created

	var grantedAtAnswer []string
	client.beforeSave = func() {
		state, err := backend.GetRunState(t.Context(), issue167Run)
		require.NoError(t, err)
		require.Len(t, state.Nodes, 1)
		grantedAtAnswer = slices.Clone(state.Nodes[0].GrantedWritablePaths)
	}
	now := time.Date(2026, time.December, 24, 0, 0, 0, 0, time.UTC)
	cache := NewCachingBackend(backend, StateCacheOptions{Clock: func() time.Time { return now }})
	h := newIssue167PublicServer(t, cache, client).PublicHandler()
	nodePath := issue167NodePath("")
	decisionPath := "/api/v1/decisions/" + url.PathEscape(created.ID) + "/respond"

	// 1. Read-only node: the card requests scope, nothing is granted yet.
	findCard := func() map[string]json.RawMessage {
		payload := issue167JSON(t, issue167Request(t, h, http.MethodGet, "/api/v1/decisions?run_id="+issue167Run, issue167Token, nil), http.StatusOK)
		var cards []map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(payload["decisions"], &cards))
		require.Len(t, cards, 1)
		assert.JSONEq(t, `"`+created.ID+`"`, string(cards[0]["card_id"]))
		return cards[0]
	}
	pending := findCard()
	issue167AssertPaths(t, pending, "requested_writable_paths", []string{"docs/**", "private/**"})
	assert.NotContains(t, pending, "granted_writable_paths")
	before := issue167JSON(t, issue167Request(t, h, http.MethodGet, nodePath, issue167Token, nil), http.StatusOK)
	issue167AssertPaths(t, before, "initial_writable_paths", []string{})
	issue167AssertPaths(t, before, "granted_writable_paths", nil)
	issue167AssertPaths(t, before, "effective_writable_paths", []string{})

	// 2. Operator approves docs/** while answering the card. The grant lands before the answer is
	// delivered so the resumed worker sees the widened scope in the same answer payload.
	body := issue167AnswerBody()
	body["grant_writable_paths"] = []string{"docs/**"}
	issue167JSON(t, issue167Request(t, h, http.MethodPost, decisionPath, issue167Token, body), http.StatusOK)
	assert.Equal(t, []string{"docs/**"}, grantedAtAnswer, "the grant must be persisted before the card answer")
	require.Len(t, client.answers, 1)
	var answer map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(client.answers[0].Answer, &answer))
	issue167AssertPaths(t, answer, "granted_writable_paths", []string{"docs/**"})
	answered := findCard()
	assert.JSONEq(t, `"ANSWERED"`, string(answered["status"]))
	issue167AssertPaths(t, answered, "requested_writable_paths", []string{"docs/**", "private/**"})
	issue167AssertPaths(t, answered, "granted_writable_paths", []string{"docs/**"})
	afterDecision := issue167JSON(t, issue167Request(t, h, http.MethodGet, nodePath, issue167Token, nil), http.StatusOK)
	issue167AssertPaths(t, afterDecision, "initial_writable_paths", []string{})
	issue167AssertPaths(t, afterDecision, "granted_writable_paths", []string{"docs/**"})
	issue167AssertPaths(t, afterDecision, "effective_writable_paths", []string{"docs/**"})

	// 3. Ad-hoc grant from the Node Drawer on a non-terminal node widens scope cumulatively and
	// invalidates the cached node projection.
	adHoc := issue167JSON(t, issue167Request(t, h, http.MethodPost, nodePath+"/writable-paths", issue167Token, map[string]any{
		"paths": []string{"./private//report.txt"}, "reason": "Operator adds an ad-hoc scope",
	}), http.StatusOK)
	issue167AssertPaths(t, adHoc, "initial_writable_paths", []string{})
	issue167AssertPaths(t, adHoc, "granted_writable_paths", []string{"docs/**", "private/report.txt"})
	issue167AssertPaths(t, adHoc, "effective_writable_paths", []string{"docs/**", "private/report.txt"})
	afterAdHoc := issue167JSON(t, issue167Request(t, h, http.MethodGet, nodePath, issue167Token, nil), http.StatusOK)
	issue167AssertPaths(t, afterAdHoc, "granted_writable_paths", []string{"docs/**", "private/report.txt"})
	issue167AssertPaths(t, afterAdHoc, "effective_writable_paths", []string{"docs/**", "private/report.txt"})

	// 4. Invalid paths are rejected atomically and leave the node untouched.
	for _, bad := range [][]string{
		{"docs/../outside"},
		{".git/**"},
		{".sofa/**"},
		{"/var/tmp/docs"},
		{"C:/docs"},
		{" "},
	} {
		issue167JSON(t, issue167Request(t, h, http.MethodPost, nodePath+"/writable-paths", issue167Token, map[string]any{"paths": bad}), http.StatusBadRequest)
	}
	unchanged := issue167JSON(t, issue167Request(t, h, http.MethodGet, nodePath, issue167Token, nil), http.StatusOK)
	issue167AssertPaths(t, unchanged, "initial_writable_paths", []string{})
	issue167AssertPaths(t, unchanged, "granted_writable_paths", []string{"docs/**", "private/report.txt"})
	issue167AssertPaths(t, unchanged, "effective_writable_paths", []string{"docs/**", "private/report.txt"})
}

// TestIssue167WritablePathsE2E_TerminalNodeRejectsAdHocGrant proves the Node Drawer's inline grant
// form is gated on non-terminal nodes at the API boundary as well.
func TestIssue167WritablePathsE2E_TerminalNodeRejectsAdHocGrant(t *testing.T) {
	t.Parallel()
	for _, status := range []run.NodeStatus{run.StatusSucceeded, run.StatusFailed} {
		t.Run(string(status), func(t *testing.T) {
			t.Parallel()
			backend := newIssue167APIBackend(t, status, []string{"src/"}, nil)
			h := newIssue167PublicServer(t, backend, nil).PublicHandler()
			rec := issue167Request(t, h, http.MethodPost, issue167NodePath("/writable-paths"), issue167Token, map[string]any{
				"paths": []string{"docs/**"},
			})
			issue167JSON(t, rec, http.StatusConflict)
			state, err := backend.GetRunState(t.Context(), issue167Run)
			require.NoError(t, err)
			require.Len(t, state.Nodes, 1)
			assert.Empty(t, state.Nodes[0].GrantedWritablePaths)
		})
	}
}

// TestIssue167WritablePathsE2E_RequestedPathsProjectionFromMetadata covers the wire shape the
// WebUI reads when a decision card was created before the grant was answered.
func TestIssue167WritablePathsE2E_RequestedPathsProjectionFromMetadata(t *testing.T) {
	t.Parallel()
	backend := newIssue167APIBackend(t, run.StatusWaitingHuman, []string{"src/"}, []string{"testdata/"})
	client := newIssue167DecisionClient()
	client.card.Metadata = json.RawMessage(`{"kind":"request_decision","requested_writable_paths":["docs/**"]}`)
	h := newIssue167PublicServer(t, backend, client).PublicHandler()
	payload := issue167JSON(t, issue167Request(t, h, http.MethodGet, "/api/v1/decisions?run_id="+issue167Run, issue167Token, nil), http.StatusOK)
	var cards []map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(payload["decisions"], &cards))
	require.Len(t, cards, 1)
	issue167AssertPaths(t, cards[0], "requested_writable_paths", []string{"docs/**"})
	assert.NotContains(t, cards[0], "granted_writable_paths")
	node := issue167JSON(t, issue167Request(t, h, http.MethodGet, issue167NodePath(""), issue167Token, nil), http.StatusOK)
	issue167AssertPaths(t, node, "initial_writable_paths", []string{"src/"})
	issue167AssertPaths(t, node, "granted_writable_paths", []string{"testdata/"})
	issue167AssertPaths(t, node, "effective_writable_paths", []string{"src/", "testdata/"})
}
