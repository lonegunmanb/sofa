package mcpserver_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/mcpserver"
	"github.com/lonegunmanb/sofa/internal/server"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	issue167GrantTool = "sofa_grant_node_writable_paths"
	issue167MCPToken  = "issue-167-mcp-operator-token"
)

type issue167MCPBackend struct {
	server.Backend
	mu     sync.Mutex
	calls  []run.GrantNodeWritablePathsReq
	ids    []string
	status run.NodeStatus
}

func (b *issue167MCPBackend) GetRunState(_ context.Context, runID string) (*run.GetRunStateResp, error) {
	if runID != "run-167" {
		return nil, run.ErrRunNotFound
	}
	status := b.status
	if status == "" {
		status = run.StatusQueuedSlot
	}
	return &run.GetRunStateResp{RunID: runID, Status: run.RunStatusRunning, Nodes: []run.NodeRunSummary{{
		Address: "worker.docs", CanonicalAddress: "worker.docs", Kind: "worker", Status: status,
		InitialWritablePaths: []string{"src/"}, GrantedWritablePaths: []string{"testdata/"},
	}}}, nil
}

func (b *issue167MCPBackend) GetNodeState(context.Context, string, string) (*run.GetNodeStateResp, error) {
	return nil, run.ErrNodeNotFound // nib-backed node
}

func (b *issue167MCPBackend) GetSystemPauseStatus(context.Context) (*run.SystemPauseResp, error) {
	return &run.SystemPauseResp{}, nil
}

func (b *issue167MCPBackend) GrantNodeWritablePaths(_ context.Context, runID string, req *run.GrantNodeWritablePathsReq) (*run.GrantNodeWritablePathsResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	cp := *req
	cp.Paths = slices.Clone(req.Paths)
	b.calls = append(b.calls, cp)
	b.ids = append(b.ids, runID)
	return &run.GrantNodeWritablePathsResp{
		InitialWritablePaths:   []string{"src/"},
		GrantedWritablePaths:   []string{"testdata/", "docs/**", "文書/"},
		EffectiveWritablePaths: []string{"src/", "testdata/", "docs/**", "文書/"},
	}, nil
}

func (b *issue167MCPBackend) recorded() ([]string, []run.GrantNodeWritablePathsReq) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.ids), slices.Clone(b.calls)
}

func newIssue167MCPPublicServer(t *testing.T, backend *issue167MCPBackend, nib server.NibClient) *server.Server {
	t.Helper()
	s, err := server.New(server.Config{Backend: backend, APIToken: issue167MCPToken, NibClient: nib})
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, s.Stop(context.Background())) })
	return s
}

func newIssue167MCPSession(t *testing.T, handler http.Handler, token string) *mcp.ClientSession {
	t.Helper()
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	client := mcp.NewClient(&mcp.Implementation{Name: "operator", Version: "1.0.0"}, nil)
	httpClient := ts.Client()
	if token != "" {
		httpClient.Transport = &bearerTransport{base: httpClient.Transport, token: token}
	}
	session, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: ts.URL + "/mcp", HTTPClient: httpClient}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func issue167MCPGrantArgs(paths any) map[string]any {
	return map[string]any{"run_id": "run-167", "node_addr": "worker.docs", "paths": paths, "reason": "Edit guides"}
}

func issue167MCPAssertInvalid(t *testing.T, session *mcp.ClientSession, name string, args map[string]any) {
	t.Helper()
	_, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
	var rpcErr *jsonrpc.Error
	require.ErrorAs(t, err, &rpcErr)
	assert.EqualValues(t, jsonrpc.CodeInvalidParams, rpcErr.Code)
}

type issue167MCPDecisionClient struct {
	server.NibClient
	card    nibclient.Decision
	answers chan nibclient.AnswerDecisionRequest
}

func (c *issue167MCPDecisionClient) ListDecisions(context.Context, ...nibclient.DecisionFilter) (*nibclient.ListDecisionsResponse, error) {
	return &nibclient.ListDecisionsResponse{Decisions: []nibclient.Decision{c.card}}, nil
}

func (c *issue167MCPDecisionClient) GetTask(context.Context, string, uint64) (*task.GetTaskResp, error) {
	return &task.GetTaskResp{Found: true, Status: model.TaskStatusWaitingHuman, Generation: 3}, nil
}

func (c *issue167MCPDecisionClient) AnswerDecision(_ context.Context, _ string, req nibclient.AnswerDecisionRequest) (*nibclient.AnswerDecisionResponse, error) {
	c.answers <- req
	answered := c.card
	answered.Answer = req.Answer
	answered.Status = "ANSWERED"
	return &nibclient.AnswerDecisionResponse{Accepted: true, Decision: answered}, nil
}

func TestIssue167MCPRespondDecision_GrantArrayAndCompatibility(t *testing.T) {
	t.Parallel()
	for _, withGrant := range []bool{false, true} {
		name := "legacy answer"
		if withGrant {
			name = "grant and answer"
		}
		t.Run(name, func(t *testing.T) {
			if withGrant {
				t.Skip("pending implementation in next worker")
			}
			backend := &issue167MCPBackend{status: run.StatusWaitingHuman}
			nib := &issue167MCPDecisionClient{
				card: nibclient.Decision{
					ID: "card-167", TaskID: "task-167", Generation: 3, Status: "PENDING", Prompt: "Can I edit the guides?",
					OwnerRef: model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-167", SubID: "worker.docs", CorrelationID: "worker-epoch:3"},
				},
				answers: make(chan nibclient.AnswerDecisionRequest, 2),
			}
			s := newIssue167MCPPublicServer(t, backend, nib)
			session := newIssue167MCPSession(t, s.PublicHandler(), issue167MCPToken)
			args := map[string]any{"run_id": "run-167", "card_id": "card-167", "answer_text": "Edit the guides."}
			if withGrant {
				args["grant_writable_paths"] = []string{"docs/**", "文書/"}
			}
			out := callTool(t, session, "sofa_respond_decision", args)
			assert.Equal(t, "node", out["target"])
			assert.Equal(t, "worker.docs", out["node_addr"], "resolve the owner from the card")
			require.Len(t, nib.answers, 1)
			answer := <-nib.answers
			var fields map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(answer.Answer, &fields))
			assert.JSONEq(t, `"Edit the guides."`, string(fields["answer_text"]))
			_, calls := backend.recorded()
			if withGrant {
				require.Len(t, calls, 1)
				assert.Equal(t, []string{"docs/**", "文書/"}, calls[0].Paths)
				assert.JSONEq(t, `["testdata/","docs/**","文書/"]`, string(fields["granted_writable_paths"]))
			} else {
				assert.Empty(t, calls)
				assert.NotContains(t, fields, "granted_writable_paths")
			}
		})
	}
}

func TestIssue167MCPGrant_OperatorTool(t *testing.T) {
	t.Parallel()
	t.Skip("pending implementation in next worker")
	backend := &issue167MCPBackend{}
	s := newIssue167MCPPublicServer(t, backend, nil)
	session := newIssue167MCPSession(t, s.PublicHandler(), issue167MCPToken)
	list, err := session.ListTools(t.Context(), nil)
	require.NoError(t, err)
	idx := slices.IndexFunc(list.Tools, func(tool *mcp.Tool) bool { return tool.Name == issue167GrantTool })
	require.NotEqual(t, -1, idx, "the operator grant must be discoverable")
	require.NotNil(t, list.Tools[idx].Annotations)
	assert.False(t, list.Tools[idx].Annotations.ReadOnlyHint)
	out := callTool(t, session, issue167GrantTool, issue167MCPGrantArgs([]string{"docs/**", "文書/"}))
	assert.Equal(t, []any{"src/"}, out["initial_writable_paths"])
	assert.Equal(t, []any{"testdata/", "docs/**", "文書/"}, out["granted_writable_paths"])
	assert.Equal(t, []any{"src/", "testdata/", "docs/**", "文書/"}, out["effective_writable_paths"])
	ids, calls := backend.recorded()
	require.Equal(t, []string{"run-167"}, ids)
	require.Len(t, calls, 1)
	assert.Equal(t, "worker.docs", calls[0].NodeAddr)
	assert.Equal(t, []string{"docs/**", "文書/"}, calls[0].Paths)
	assert.Equal(t, "Edit guides", calls[0].Reason)
}

func TestIssue167MCPGrant_OperatorScopeAndBearerAuth(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		token string
	}{
		{name: "missing token"}, {name: "wrong token", token: "not-the-operator-token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := &issue167MCPBackend{}
			s := newIssue167MCPPublicServer(t, backend, nil)
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/mcp", strings.NewReader(`{
				"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"sofa_grant_node_writable_paths",
				"arguments":{"run_id":"run-167","node_addr":"worker.docs","paths":["docs/**"]}}}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			if tc.token != "" {
				req.Header.Set("Authorization", "Bearer "+tc.token)
			}
			rec := httptest.NewRecorder()
			s.PublicHandler().ServeHTTP(rec, req)
			assert.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
			_, calls := backend.recorded()
			assert.Empty(t, calls)
		})
	}
	t.Run("SDK client name grants no operator scope", func(t *testing.T) {
		t.Skip("pending implementation in next worker")
		backend := &issue167MCPBackend{}
		s := newIssue167MCPPublicServer(t, backend, nil)
		// A session on the embeddable MCP handler has no principal middleware. A client
		// calling itself "operator" cannot mint its own operator scope.
		handler, err := mcpserver.New(mcpserver.Config{Service: s})
		require.NoError(t, err)
		t.Cleanup(func() { _ = handler.Close() })
		session := newIssue167MCPSession(t, handler, "")
		_, err = session.CallTool(t.Context(), &mcp.CallToolParams{
			Name: issue167GrantTool, Arguments: issue167MCPGrantArgs([]string{"docs/**"}),
		})
		var rpcErr *jsonrpc.Error
		require.ErrorAs(t, err, &rpcErr)
		assert.EqualValues(t, mcpserver.CodeForbidden, rpcErr.Code)
		_, calls := backend.recorded()
		assert.Empty(t, calls)
	})
}

func TestIssue167MCPWritablePaths_InvalidArguments(t *testing.T) {
	t.Parallel()
	t.Run("direct grant", func(t *testing.T) {
		t.Skip("pending implementation in next worker")
		backend := &issue167MCPBackend{}
		session := newIssue167MCPSession(t, newIssue167MCPPublicServer(t, backend, nil).PublicHandler(), issue167MCPToken)
		for _, tc := range []struct {
			name  string
			paths any
		}{
			{"empty array", []string{}}, {"not a list", "docs/**"},
			{"mixed valid and traversal", []string{"docs/**", "../etc"}},
			{"reserved control path", []string{".git/**"}}, {"absolute path", []string{"/tmp/docs"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				issue167MCPAssertInvalid(t, session, issue167GrantTool, issue167MCPGrantArgs(tc.paths))
			})
		}
		_, calls := backend.recorded()
		assert.Empty(t, calls)
	})
	t.Run("decision grant", func(t *testing.T) {
		t.Skip("pending implementation in next worker")
		svc := &writeFakeService{}
		session := newWriteMCPFixture(t, svc)
		for _, paths := range []any{"docs/**", []string{"docs/**", "../etc"}, []string{".sofa/**"}} {
			issue167MCPAssertInvalid(t, session, "sofa_respond_decision", map[string]any{
				"run_id": "run-167", "card_id": "card-167", "answer_text": "Continue", "grant_writable_paths": paths,
			})
		}
		assert.Zero(t, svc.callCount(), "invalid grant must not reach decision consumption")
	})
}
