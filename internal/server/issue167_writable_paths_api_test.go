package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	issue167Token    = "issue-167-operator-token"
	issue167Run      = "run-167"
	issue167Node     = `dynamic_worker.docs["日本語/#%"]`
	issue167Card     = "decision-167"
	issue167Task     = "task-167"
	issue167Epoch    = uint64(4)
	issue167NodeURL  = "/api/v1/runs/" + issue167Run + "/nodes/"
	issue167Decision = "/api/v1/decisions/" + issue167Card + "/respond"
)

// Use a real RunActor with a persisted dispatch snapshot, as in the UI parity tests. The backend
// adapter only substitutes for the actor transport; it does not calculate or persist the grants.
type issue167APIBackend struct {
	Backend
	actor       *run.RunActor
	grantCalls  []run.GrantNodeWritablePathsReq
	grantErr    error
	trapCards   []run.DecisionCard
	trapAnswers int
}

func (b *issue167APIBackend) GetRunState(ctx context.Context, id string) (*run.GetRunStateResp, error) {
	if id != issue167Run {
		return nil, run.ErrRunNotFound
	}
	return b.actor.GetRunState(ctx, &run.GetRunStateReq{})
}

func (b *issue167APIBackend) GetSystemPauseStatus(context.Context) (*run.SystemPauseResp, error) {
	return &run.SystemPauseResp{}, nil
}

func (b *issue167APIBackend) GetNodeState(context.Context, string, string) (*run.GetNodeStateResp, error) {
	return nil, run.ErrNodeNotFound // modern workers are nib backed
}

func (b *issue167APIBackend) ListDecisions(context.Context, string, *run.ListDecisionsReq) (*run.ListDecisionsResp, error) {
	return &run.ListDecisionsResp{Decisions: b.trapCards}, nil
}

func (b *issue167APIBackend) ListNodeTrapDecisions(ctx context.Context, id, addr string) (*run.ListDecisionsResp, error) {
	return b.ListDecisions(ctx, id, &run.ListDecisionsReq{NodeAddr: addr})
}

func (b *issue167APIBackend) SubmitTrapDecision(context.Context, string, *run.SubmitTrapDecisionReq) (*run.SubmitTrapDecisionResp, error) {
	b.trapAnswers++
	return &run.SubmitTrapDecisionResp{Accepted: true}, nil
}

func (b *issue167APIBackend) GrantNodeWritablePaths(ctx context.Context, id string, req *run.GrantNodeWritablePathsReq) (*run.GrantNodeWritablePathsResp, error) {
	if id != issue167Run {
		return nil, run.ErrRunNotFound
	}
	cp := *req
	cp.Paths = slices.Clone(req.Paths)
	b.grantCalls = append(b.grantCalls, cp)
	if b.grantErr != nil {
		return nil, b.grantErr
	}
	return b.actor.GrantNodeWritablePaths(ctx, req)
}

func newIssue167APIBackend(t *testing.T, status run.NodeStatus, initial, prior []string, afterSteps ...run.AfterStepRecord) *issue167APIBackend {
	t.Helper()
	sm := actorrt.NewMemStateManager()
	record := map[string]any{
		"address": issue167Node, "canonical_address": issue167Node, "kind": "dynamic_worker",
		"status": status, "current_epoch": issue167Epoch, "generation": issue167Epoch,
		"initial_writable_paths": initial, "initial_writable_paths_resolved": true,
		"initial_writable_paths_restricted": initial != nil,
		"granted_writable_paths":            prior, "granted_writable_paths_epoch": issue167Epoch,
	}
	if len(afterSteps) > 0 {
		record["after_steps"] = afterSteps
	}
	require.NoError(t, sm.Set(t.Context(), "run_actor_v1", map[string]any{
		"run_id": issue167Run, "namespace": "default", "status": run.RunStatusRunning,
		"nodes": map[string]any{issue167Node: record},
	}))
	require.NoError(t, sm.Save(t.Context()))
	actor := run.NewRunActor(run.RunOptions{})
	actor.SetID(issue167Run)
	actor.SetStateManager(sm)
	return &issue167APIBackend{actor: actor}
}

type issue167DecisionClient struct {
	issue117FakeNibClient
	card       nibclient.Decision
	answers    []nibclient.AnswerDecisionRequest
	beforeSave func()
}

func (c *issue167DecisionClient) ListDecisions(context.Context, ...nibclient.DecisionFilter) (*nibclient.ListDecisionsResponse, error) {
	return &nibclient.ListDecisionsResponse{Decisions: []nibclient.Decision{c.card}}, nil
}

func (c *issue167DecisionClient) AnswerDecision(_ context.Context, id string, req nibclient.AnswerDecisionRequest) (*nibclient.AnswerDecisionResponse, error) {
	if c.beforeSave != nil {
		c.beforeSave()
	}
	c.answers = append(c.answers, req)
	if id != c.card.ID {
		return nil, fmt.Errorf("unexpected decision ID %q", id)
	}
	c.card.Status = "ANSWERED"
	c.card.Answer = slices.Clone(req.Answer)
	return &nibclient.AnswerDecisionResponse{Accepted: true, Decision: c.card}, nil
}

func (c *issue167DecisionClient) GetTask(context.Context, string, uint64) (*task.GetTaskResp, error) {
	return &task.GetTaskResp{Found: true, Status: model.TaskStatusWaitingHuman, Generation: issue167Epoch}, nil
}

func newIssue167DecisionClient() *issue167DecisionClient {
	return &issue167DecisionClient{card: nibclient.Decision{
		ID: issue167Card, TaskID: issue167Task, Generation: issue167Epoch, Status: "PENDING",
		OwnerRef: model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: issue167Run, SubID: issue167Node, CorrelationID: "worker-epoch:4"},
		Prompt:   "Allow changes to the docs?",
		Metadata: json.RawMessage(`{"kind":"request_decision","requested_writable_paths":["docs/**","private/**"]}`),
	}}
}

func newIssue167PublicServer(t *testing.T, backend Backend, nib NibClient) *Server {
	t.Helper()
	s, err := New(Config{APIToken: issue167Token, Backend: backend, NibClient: nib})
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, s.Stop(context.Background())) })
	return s
}

func issue167Request(t *testing.T, h http.Handler, method, endpoint, token string, body any) *httptest.ResponseRecorder {
	t.Helper()
	raw := ""
	if body != nil {
		encoded, err := json.Marshal(body)
		require.NoError(t, err)
		raw = string(encoded)
	}
	request := httptest.NewRequestWithContext(t.Context(), method, endpoint, strings.NewReader(raw))
	request.Header.Set("Content-Type", "application/json")
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, request)
	return rec
}

func issue167JSON(t *testing.T, rec *httptest.ResponseRecorder, status int) map[string]json.RawMessage {
	t.Helper()
	require.Equal(t, status, rec.Code, rec.Body.String())
	var payload map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &payload))
	return payload
}

func issue167AssertPaths(t *testing.T, payload map[string]json.RawMessage, key string, paths []string) {
	t.Helper()
	require.Contains(t, payload, key)
	want, err := json.Marshal(paths)
	require.NoError(t, err)
	assert.JSONEq(t, string(want), string(payload[key]), key)
}

func issue167NodePath(suffix string) string {
	return issue167NodeURL + url.PathEscape(issue167Node) + suffix
}

func issue167AnswerBody() map[string]any {
	return map[string]any{"run_id": issue167Run, "node_addr": issue167Node, "answer_text": "Edit the docs only."}
}

func TestIssue167RESTDecision_GrantBeforeAnswer(t *testing.T) {
	t.Parallel()
	backend := newIssue167APIBackend(t, run.StatusWaitingHuman, []string{"src/"}, []string{"testdata/"})
	client := newIssue167DecisionClient()
	client.beforeSave = func() {
		state, err := backend.GetRunState(t.Context(), issue167Run)
		require.NoError(t, err)
		require.Len(t, state.Nodes, 1)
		require.Equal(t, []string{"testdata/", "docs/**"}, state.Nodes[0].GrantedWritablePaths)
	}
	s := newIssue167PublicServer(t, backend, client)
	body := issue167AnswerBody()
	body["grant_writable_paths"] = []string{"docs/**"}
	issue167JSON(t, issue167Request(t, s.PublicHandler(), http.MethodPost, issue167Decision, issue167Token, body), http.StatusOK)
	require.Len(t, backend.grantCalls, 1)
	assert.Equal(t, issue167Node, backend.grantCalls[0].NodeAddr)
	assert.Equal(t, issue167Card, backend.grantCalls[0].DecisionID)
	require.Len(t, client.answers, 1)
	assert.Equal(t, issue167Epoch, client.answers[0].Generation)
	require.NotNil(t, client.answers[0].OwnerRef)
	assert.Equal(t, issue167Node, client.answers[0].OwnerRef.SubID)
	var answer map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(client.answers[0].Answer, &answer))
	issue167AssertPaths(t, answer, "granted_writable_paths", []string{"testdata/", "docs/**"})
	assert.JSONEq(t, `"Edit the docs only."`, string(answer["answer_text"]))
}

func TestIssue167RESTDecision_AdHocGrantBeforeOrdinaryAnswer(t *testing.T) {
	t.Parallel()
	backend := newIssue167APIBackend(t, run.StatusWaitingHuman, []string{"src/"}, nil)
	client := newIssue167DecisionClient()
	h := newIssue167PublicServer(t, backend, client).PublicHandler()
	nodePath := issue167NodePath("")
	post := issue167JSON(t, issue167Request(t, h, http.MethodPost, nodePath+"/writable-paths", issue167Token,
		map[string]any{"paths": []string{"docs/**"}}), http.StatusOK)
	issue167AssertPaths(t, post, "granted_writable_paths", []string{"docs/**"})

	issue167JSON(t, issue167Request(t, h, http.MethodPost, issue167Decision, issue167Token, issue167AnswerBody()), http.StatusOK)
	require.Len(t, backend.grantCalls, 1, "an ordinary answer must not create another grant")
	require.Len(t, client.answers, 1)
	var answer map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(client.answers[0].Answer, &answer))
	issue167AssertPaths(t, answer, "granted_writable_paths", []string{"docs/**"})
	assert.JSONEq(t, `"Edit the docs only."`, string(answer["answer_text"]))
}

func TestIssue167RESTDecision_OrdinaryAnswerIgnoresStaleEpochAdHocGrant(t *testing.T) {
	t.Parallel()
	backend := newIssue167APIBackend(t, run.StatusWaitingHuman, []string{"src/"}, []string{"docs/**"})
	client := newIssue167DecisionClient()
	client.card.OwnerRef.CorrelationID = fmt.Sprintf("worker-epoch:%d", issue167Epoch-1)
	h := newIssue167PublicServer(t, backend, client).PublicHandler()
	issue167JSON(t, issue167Request(t, h, http.MethodPost, issue167Decision, issue167Token, issue167AnswerBody()), http.StatusOK)
	require.Len(t, client.answers, 1)
	assert.NotContains(t, string(client.answers[0].Answer), "granted_writable_paths",
		"a decision from an earlier epoch must not receive the current epoch's grants")
}

func TestIssue167RESTDecision_CompatibilityAndAuth(t *testing.T) {
	t.Parallel()
	backend := newIssue167APIBackend(t, run.StatusWaitingHuman, nil, nil)
	client := newIssue167DecisionClient()
	h := newIssue167PublicServer(t, backend, client).PublicHandler()
	body := issue167AnswerBody()
	body["grant_writable_paths"] = []string{"docs/**"}
	issue167JSON(t, issue167Request(t, h, http.MethodPost, issue167Decision, "wrong-token", body), http.StatusUnauthorized)
	assert.Empty(t, client.answers)
	issue167JSON(t, issue167Request(t, h, http.MethodPost, issue167Decision, issue167Token, issue167AnswerBody()), http.StatusOK)
	require.Len(t, client.answers, 1)
	assert.NotContains(t, string(client.answers[0].Answer), "granted_writable_paths")
	assert.Empty(t, backend.grantCalls)
}

func TestIssue167RESTWritablePaths_Adversarial(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		paths any
	}{
		{"parent traversal after valid entry", []string{"docs/**", "src/../outside"}},
		{"git control files", []string{".git/**"}},
		{"sofa control files", []string{".sofa/**"}},
		{"POSIX absolute path", []string{"/var/tmp/docs"}},
		{"Windows absolute path", []string{"C:/docs"}},
		{"blank entry", []string{" "}},
		{"wrong JSON type", "docs/**"},
		{"one over the batch limit", issue167NumberedPaths(session.MaxWritablePathGrants + 1)},
	} {
		for _, decision := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/decision=%t", tc.name, decision), func(t *testing.T) {
				backend := newIssue167APIBackend(t, run.StatusWaitingHuman, []string{"src/"}, nil)
				client := newIssue167DecisionClient()
				h := newIssue167PublicServer(t, backend, client).PublicHandler()
				target, body := issue167NodePath("/writable-paths"), map[string]any{"paths": tc.paths}
				if decision {
					target, body = issue167Decision, issue167AnswerBody()
					body["grant_writable_paths"] = tc.paths
				}
				issue167JSON(t, issue167Request(t, h, http.MethodPost, target, issue167Token, body), http.StatusBadRequest)
				assert.Empty(t, backend.grantCalls, "reject the entire batch at the public boundary")
				assert.Empty(t, client.answers, "invalid grants must not consume the card")
			})
		}
	}
}

func newIssue167TrapFixture(t *testing.T, kind run.DecisionCardKind, useNib bool) (http.Handler, *issue167APIBackend, *issue167DecisionClient, map[string]any) {
	t.Helper()
	var steps []run.AfterStepRecord
	if kind == run.DecisionKindTrapPRClosed {
		steps = append(steps, run.AfterStepRecord{
			Address: issue167Node + ".trap_pr", Kind: run.AfterKindTrap, TrapType: run.TrapTypeGitHubPR,
			Status: run.StatusWaitingHuman, TrapCardID: issue167Card,
		})
	}
	backend := newIssue167APIBackend(t, run.StatusWaitingHuman, []string{}, nil, steps...)
	backend.trapCards = []run.DecisionCard{{
		CardID: issue167Card, RunID: issue167Run, NodeAddr: issue167Node,
		Kind: kind, Status: run.DecisionStatusPending, Options: []string{"continue", "continue_rework"},
	}}
	client := newIssue167DecisionClient()
	client.card.TaskID = ""
	client.card.OwnerRef.CorrelationID = "trap-human:4"
	if kind == run.DecisionKindTrapPRClosed {
		client.card.OwnerRef.CorrelationID = "trap-pr-closed:4"
	}
	client.card.Metadata = nil
	var nib NibClient
	if useNib {
		nib = client
	}
	h := newIssue167PublicServer(t, backend, nib).PublicHandler()
	body := issue167AnswerBody()
	body["selected_option"] = "continue"
	if kind == run.DecisionKindTrapPRClosed {
		body["selected_option"] = "continue_rework"
	}
	return h, backend, client, body
}

func TestIssue167RESTDecision_LiveClosedPRTrapWithoutGrant(t *testing.T) {
	t.Parallel()
	h, backend, client, body := newIssue167TrapFixture(t, run.DecisionKindTrapPRClosed, true)
	issue167JSON(t, issue167Request(t, h, http.MethodPost, issue167Decision, issue167Token, body), http.StatusOK)
	require.Len(t, client.answers, 1)
	assert.Empty(t, backend.grantCalls)
	assert.Zero(t, backend.trapAnswers)
}

func TestIssue167RESTDecision_RejectsTrapGrants(t *testing.T) {
	t.Parallel()
	for _, kind := range []run.DecisionCardKind{run.DecisionKindTrapHuman, run.DecisionKindTrapPRClosed} {
		for _, useNib := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/nib=%t", kind, useNib), func(t *testing.T) {
				h, backend, client, body := newIssue167TrapFixture(t, kind, useNib)
				body["grant_writable_paths"] = []string{"docs/**"}
				issue167JSON(t, issue167Request(t, h, http.MethodPost, issue167Decision, issue167Token, body), http.StatusBadRequest)
				assert.Empty(t, backend.grantCalls)
				assert.Empty(t, client.answers)
				assert.Equal(t, "PENDING", client.card.Status)
				assert.Zero(t, backend.trapAnswers)
				delete(body, "grant_writable_paths")
				issue167JSON(t, issue167Request(t, h, http.MethodPost, issue167Decision, issue167Token, body), http.StatusOK)
				if useNib {
					require.Len(t, client.answers, 1, "the same trap answer is valid without the grant")
				} else {
					assert.Equal(t, 1, backend.trapAnswers)
				}
			})
		}
	}
}

func TestIssue167RESTDecision_GrantFailureAndWrongOwnerLeaveCardPending(t *testing.T) {
	t.Parallel()
	for _, wrongOwner := range []bool{false, true} {
		t.Run(fmt.Sprintf("wrong_owner=%t", wrongOwner), func(t *testing.T) {
			backend := newIssue167APIBackend(t, run.StatusWaitingHuman, []string{"src/"}, nil)
			backend.grantErr = errors.New("grant persistence unavailable")
			client := newIssue167DecisionClient()
			h := newIssue167PublicServer(t, backend, client).PublicHandler()
			body := issue167AnswerBody()
			body["grant_writable_paths"] = []string{"docs/**"}
			if wrongOwner {
				body["node_addr"] = "worker.sibling"
			}
			rec := issue167Request(t, h, http.MethodPost, issue167Decision, issue167Token, body)
			if wrongOwner {
				issue167JSON(t, rec, http.StatusNotFound)
				assert.Empty(t, backend.grantCalls)
			} else {
				require.GreaterOrEqual(t, rec.Code, 500, rec.Body.String())
				require.Less(t, rec.Code, 600, rec.Body.String())
				require.Len(t, backend.grantCalls, 1)
			}
			assert.Empty(t, client.answers)
			assert.Equal(t, "PENDING", client.card.Status)
		})
	}
}

func issue167NumberedPaths(count int) []string {
	paths := make([]string, count)
	for i := range paths {
		paths[i] = fmt.Sprintf("documentation/topic-%02d/**", i)
	}
	return paths
}

func TestIssue167RESTNode_GrantThenRead(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		initial   []string
		prior     []string
		before    []string
		paths     []string
		granted   []string
		effective []string
	}{
		{"restricted cumulative", []string{"src/"}, []string{"testdata/"}, []string{"src/", "testdata/"}, []string{"./docs/**", " testdata/ ", "docs/**"}, []string{"testdata/", "docs/**"}, []string{"src/", "testdata/", "docs/**"}},
		{"explicitly read only", []string{}, nil, []string{}, []string{"docs/**"}, []string{"docs/**"}, []string{"docs/**"}},
		{"unrestricted stays unrestricted", nil, nil, nil, []string{"docs/**"}, []string{"docs/**"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := newIssue167APIBackend(t, run.StatusQueuedSlot, tc.initial, tc.prior)
			// Match production cache wiring and warm the node detail before the write. No cache
			// bypass is sent after the grant. Hold the clock still so only invalidation can
			// discard the warmed projection during the round trip.
			now := time.Date(2026, time.December, 24, 0, 0, 0, 0, time.UTC)
			cache := NewCachingBackend(backend, StateCacheOptions{Clock: func() time.Time { return now }})
			h := newIssue167PublicServer(t, cache, nil).PublicHandler()
			nodePath := issue167NodePath("")
			before := issue167JSON(t, issue167Request(t, h, http.MethodGet, nodePath, issue167Token, nil), http.StatusOK)
			issue167AssertPaths(t, before, "initial_writable_paths", tc.initial)
			issue167AssertPaths(t, before, "effective_writable_paths", tc.before)
			body := map[string]any{"paths": tc.paths, "reason": "Update the documentation"}
			post := issue167JSON(t, issue167Request(t, h, http.MethodPost, nodePath+"/writable-paths", issue167Token, body), http.StatusOK)
			get := issue167JSON(t, issue167Request(t, h, http.MethodGet, nodePath, issue167Token, nil), http.StatusOK)
			for _, payload := range []map[string]json.RawMessage{post, get} {
				issue167AssertPaths(t, payload, "initial_writable_paths", tc.initial)
				issue167AssertPaths(t, payload, "granted_writable_paths", tc.granted)
				issue167AssertPaths(t, payload, "effective_writable_paths", tc.effective)
			}
			require.Len(t, backend.grantCalls, 1)
			assert.Equal(t, issue167Node, backend.grantCalls[0].NodeAddr)
			assert.Equal(t, body["reason"], backend.grantCalls[0].Reason)
			state, err := backend.GetRunState(t.Context(), issue167Run)
			require.NoError(t, err)
			require.Len(t, state.Nodes, 1)
			assert.Equal(t, tc.granted, state.Nodes[0].GrantedWritablePaths)
			assert.Equal(t, issue167Epoch, state.Nodes[0].Generation, "a queued worker has no mounted attempt to replace")
		})
	}
}

func TestIssue167RESTNode_ValidationAndBoundary(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		status run.NodeStatus
		body   map[string]any
		suffix string
		want   int
	}{
		{name: "missing paths", status: run.StatusQueuedSlot, body: map[string]any{}, want: http.StatusBadRequest},
		{name: "null paths", status: run.StatusQueuedSlot, body: map[string]any{"paths": nil}, want: http.StatusBadRequest},
		{name: "empty paths", status: run.StatusQueuedSlot, body: map[string]any{"paths": []string{}}, want: http.StatusBadRequest},
		{name: "succeeded node", status: run.StatusSucceeded, want: http.StatusConflict},
		{name: "failed node", status: run.StatusFailed, want: http.StatusConflict},
		{name: "unknown node", status: run.StatusQueuedSlot, suffix: "worker.missing/writable-paths", want: http.StatusNotFound},
		{name: "missing bearer credential", status: run.StatusQueuedSlot, want: http.StatusUnauthorized},
		{name: "maximum batch", status: run.StatusQueuedSlot, body: map[string]any{"paths": issue167NumberedPaths(session.MaxWritablePathGrants)}, want: http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := newIssue167APIBackend(t, tc.status, []string{"src/"}, nil)
			h := newIssue167PublicServer(t, backend, nil).PublicHandler()
			endpoint, token, body := issue167NodePath("/writable-paths"), issue167Token, tc.body
			if tc.want == http.StatusUnauthorized {
				token = ""
			}
			if tc.suffix != "" {
				endpoint = issue167NodeURL + tc.suffix
			}
			if body == nil {
				body = map[string]any{"paths": []string{"docs/**"}}
			}
			payload := issue167JSON(t, issue167Request(t, h, http.MethodPost, endpoint, token, body), tc.want)
			state, err := backend.GetRunState(t.Context(), issue167Run)
			require.NoError(t, err)
			require.Len(t, state.Nodes, 1)
			if tc.want == http.StatusOK {
				want := issue167NumberedPaths(session.MaxWritablePathGrants)
				issue167AssertPaths(t, payload, "granted_writable_paths", want)
				assert.Equal(t, want, state.Nodes[0].GrantedWritablePaths)
			} else {
				assert.Empty(t, state.Nodes[0].GrantedWritablePaths)
			}
			if tc.want == http.StatusUnauthorized || tc.want == http.StatusBadRequest {
				assert.Empty(t, backend.grantCalls)
			}
		})
	}
}

func TestIssue167RESTDecisions_ProjectRequestedAndGranted(t *testing.T) {
	t.Parallel()
	backend := newIssue167APIBackend(t, run.StatusWaitingHuman, []string{"src/"}, nil)
	client := newIssue167DecisionClient()
	request, ok := buildWorkerDecisionCreateRequest(task.TaskEvent{
		TaskID: issue167Task, RunID: issue167Run, NodeAddr: issue167Node, Generation: issue167Epoch, Epoch: issue167Epoch, Attempt: 1,
	}, nibWorkerOutcomePayload{DecisionRequest: &session.DecisionRequest{
		Question: "Allow changes to the docs?", RequestedWritablePaths: []string{"docs/**", "private/**"},
	}})
	require.True(t, ok)
	created, err := client.CreateDecision(t.Context(), request)
	require.NoError(t, err)
	client.card = *created
	h := newIssue167PublicServer(t, backend, client).PublicHandler()
	endpoint := "/api/v1/decisions?run_id=" + issue167Run
	findCard := func() map[string]json.RawMessage {
		payload := issue167JSON(t, issue167Request(t, h, http.MethodGet, endpoint, issue167Token, nil), http.StatusOK)
		var cards []map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(payload["decisions"], &cards))
		require.Len(t, cards, 1)
		assert.JSONEq(t, `"`+created.ID+`"`, string(cards[0]["card_id"]))
		return cards[0]
	}
	pending := findCard()
	issue167AssertPaths(t, pending, "requested_writable_paths", []string{"docs/**", "private/**"})
	assert.NotContains(t, pending, "granted_writable_paths")
	body := issue167AnswerBody()
	body["grant_writable_paths"] = []string{"docs/**"}
	issue167JSON(t, issue167Request(t, h, http.MethodPost, "/api/v1/decisions/"+url.PathEscape(created.ID)+"/respond", issue167Token, body), http.StatusOK)
	answered := findCard()
	assert.JSONEq(t, `"ANSWERED"`, string(answered["status"]))
	issue167AssertPaths(t, answered, "requested_writable_paths", []string{"docs/**", "private/**"})
	issue167AssertPaths(t, answered, "granted_writable_paths", []string{"docs/**"})
}

func TestIssue167RESTNode_GrantErrorMapping_SentinelPrefixInjectionAndTransportFallback(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		grantErr error
		want     int
	}{
		{
			name:     "dynamic node key containing full node-not-found sentinel stays 500",
			grantErr: errors.New(`state store failure for node "dynamic_worker.docs[\"run: node not found\"]"`),
			want:     http.StatusInternalServerError,
		},
		{
			name:     "sentinel phrase after transport desc prefix stays 500",
			grantErr: errors.New("rpc error: code = Unknown desc = backend error: run: node not found"),
			want:     http.StatusInternalServerError,
		},
		{
			name:     "sentinel phrase not at message start stays 500",
			grantErr: errors.New("wrapped transport: run: state conflict"),
			want:     http.StatusInternalServerError,
		},
		{
			name:     "transport desc node not found maps to 404",
			grantErr: errors.New("rpc error: code = Unknown desc = run: node not found"),
			want:     http.StatusNotFound,
		},
		{
			name:     "transport desc run not found maps to 404",
			grantErr: errors.New("invoke actor failed: rpc error: code = Unknown desc = run: run not found"),
			want:     http.StatusNotFound,
		},
		{
			name:     "transport desc invalid input maps to 400",
			grantErr: errors.New("rpc error: code = Unknown desc = node: invalid input: paths is required"),
			want:     http.StatusBadRequest,
		},
		{
			name:     "transport desc state conflict maps to 409",
			grantErr: errors.New("rpc error: code = Unknown desc = run: state conflict"),
			want:     http.StatusConflict,
		},
		{
			name:     "transport desc unresolved scope maps to 409",
			grantErr: errors.New("rpc error: code = Unknown desc = run: writable_paths scope unresolved"),
			want:     http.StatusConflict,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := newIssue167APIBackend(t, run.StatusQueuedSlot, []string{"src/"}, nil)
			backend.grantErr = tc.grantErr
			h := newIssue167PublicServer(t, backend, nil).PublicHandler()
			rec := issue167Request(t, h, http.MethodPost, issue167NodePath("/writable-paths"), issue167Token, map[string]any{
				"paths": []string{"docs/**"},
			})
			issue167JSON(t, rec, tc.want)
		})
	}
}

func TestIssue167RESTNode_GrantErrorMappingDoesNotMisclassifyNotFoundSubstring(t *testing.T) {
	t.Parallel()
	const dynNotFoundNode = `dynamic_worker.docs["not found"]`
	for _, tc := range []struct {
		name     string
		grantErr error
		want     int
	}{
		{
			name:     "cumulative cap on node whose key contains not found",
			grantErr: fmt.Errorf("%w: grant writable paths: node %q exceeds max %d grants", run.ErrInvalidInput, dynNotFoundNode, session.MaxWritablePathGrants),
			want:     http.StatusBadRequest,
		},
		{
			name:     "settled conflict on node whose key contains not found",
			grantErr: fmt.Errorf("%w: grant writable paths: node %q is terminal or settled (SUCCEEDED)", run.ErrRunConflict, dynNotFoundNode),
			want:     http.StatusConflict,
		},
		{
			name:     "unresolved scope maps to conflict",
			grantErr: fmt.Errorf("%w: node %q has not resolved its static writable_paths scope yet", run.ErrWritablePathScopeUnresolved, dynNotFoundNode),
			want:     http.StatusConflict,
		},
		{
			name:     "generic backend error containing not found stays 500",
			grantErr: errors.New("state store backend key not found"),
			want:     http.StatusInternalServerError,
		},
		{
			name:     "typed node not found maps to 404",
			grantErr: fmt.Errorf("%w: grant writable paths: node %q not found", run.ErrNodeNotFound, dynNotFoundNode),
			want:     http.StatusNotFound,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := newIssue167APIBackend(t, run.StatusQueuedSlot, []string{"src/"}, nil)
			backend.grantErr = tc.grantErr
			h := newIssue167PublicServer(t, backend, nil).PublicHandler()
			rec := issue167Request(t, h, http.MethodPost, issue167NodePath("/writable-paths"), issue167Token, map[string]any{
				"paths": []string{"docs/**"},
			})
			issue167JSON(t, rec, tc.want)
		})
	}
}
