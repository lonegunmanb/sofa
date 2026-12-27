package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type decisionRespondTestBackend struct {
	Backend
	submitCalls []run.SubmitDecisionReq
	trapCalls   []run.SubmitTrapDecisionReq
	otherCalls  int
}

func (b *decisionRespondTestBackend) GetRunState(_ context.Context, runID string) (*run.GetRunStateResp, error) {
	b.otherCalls++
	return &run.GetRunStateResp{RunID: runID, Status: run.RunStatusWaitingHuman}, nil
}

func (b *decisionRespondTestBackend) ListNodeTrapDecisions(context.Context, string, string) (*run.ListDecisionsResp, error) {
	b.otherCalls++
	return &run.ListDecisionsResp{}, nil
}

func (b *decisionRespondTestBackend) SubmitDecision(_ context.Context, _ string, _ string, req *run.SubmitDecisionReq) (*run.SubmitDecisionResp, error) {
	b.submitCalls = append(b.submitCalls, *req)
	return &run.SubmitDecisionResp{Accepted: true}, nil
}

func (b *decisionRespondTestBackend) SubmitTrapDecision(_ context.Context, _ string, req *run.SubmitTrapDecisionReq) (*run.SubmitTrapDecisionResp, error) {
	b.trapCalls = append(b.trapCalls, *req)
	return &run.SubmitTrapDecisionResp{Accepted: true}, nil
}

func (b *decisionRespondTestBackend) callCount() int {
	return b.otherCalls + len(b.submitCalls) + len(b.trapCalls)
}

func newDecisionRespondTestServer(t *testing.T) (*Server, *decisionRespondTestBackend) {
	t.Helper()
	backend := &decisionRespondTestBackend{}
	srv, err := New(Config{
		PublicAddr: "127.0.0.1:0",
		DevMode:    true,
		Backend:    backend,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, srv.Stop(context.Background())) })
	return srv, backend
}

func postDecisionRespond(t *testing.T, srv *Server, cardID, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/decisions/"+cardID+"/respond", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.PublicHandler().ServeHTTP(rec, req)
	return rec
}

func TestRespondDecisionRejectsUnknownField(t *testing.T) {
	t.Parallel()
	srv, backend := newDecisionRespondTestServer(t)
	before := backend.callCount()

	rec := postDecisionRespond(t, srv, "card-1",
		`{"run_id":"r1","node_addr":"worker.a","selected_option":"approve","granted_writable_paths":["a/b.go"]}`)

	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "granted_writable_paths")
	assert.Equal(t, before, backend.callCount(), "strict JSON rejection must not reach the backend")
}

func TestRespondDecisionRejectsTrailingGarbage(t *testing.T) {
	t.Parallel()
	for _, body := range []string{
		`{"run_id":"r1","node_addr":"worker.a","selected_option":"approve"} trailing`,
		`{"run_id":"r1","node_addr":"worker.a","selected_option":"approve"}{"run_id":"r2"}`,
	} {
		srv, backend := newDecisionRespondTestServer(t)
		before := backend.callCount()

		rec := postDecisionRespond(t, srv, "card-1", body)

		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.Equal(t, before, backend.callCount(), "trailing tokens must not reach the backend")
	}
}

func TestRespondDecisionForwardsGrantWritablePaths(t *testing.T) {
	t.Parallel()
	srv, backend := newDecisionRespondTestServer(t)

	rec := postDecisionRespond(t, srv, "card-1",
		`{"run_id":"r1","node_addr":"worker.a","selected_option":"approve","answer_text":"ship it",`+
			`"answers":{"q1":{"selected_options":["yes"],"text":"ok"}},"grant_writable_paths":["docs/**"]}`)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Len(t, backend.submitCalls, 1)
	got := backend.submitCalls[0]
	assert.Equal(t, "card-1", got.CardID)
	assert.Equal(t, "approve", got.SelectedOption)
	assert.Equal(t, "ship it", got.AnswerText)
	require.Equal(t, []string{"yes"}, got.Answers["q1"].SelectedOptions)
	assert.Equal(t, "ok", got.Answers["q1"].Text)
	assert.Equal(t, []string{"docs/**"}, got.GrantWritablePaths)
}

func TestRespondDecisionWithoutGrantWritablePaths(t *testing.T) {
	t.Parallel()
	srv, backend := newDecisionRespondTestServer(t)

	rec := postDecisionRespond(t, srv, "card-1",
		`{"run_id":"r1","node_addr":"worker.a","selected_option":"approve"}`)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Len(t, backend.submitCalls, 1)
	got := backend.submitCalls[0]
	assert.Equal(t, "card-1", got.CardID)
	assert.Equal(t, "approve", got.SelectedOption)
	assert.Empty(t, got.AnswerText)
	assert.Empty(t, got.Answers)
	assert.Empty(t, got.GrantWritablePaths)
}
