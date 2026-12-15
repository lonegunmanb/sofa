package client_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/server"
)

func TestSubmitTaskDefaultsWindowWithoutExtendingDeadline(t *testing.T) {
	var got task.SubmitTaskReq
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/api/v1/tasks", r.URL.Path)
		require.Equal(t, "Bearer tok", r.Header.Get("Authorization"))
		require.NoError(t, json.NewDecoder(r.Body).Decode(&got))
		_ = json.NewEncoder(w).Encode(task.SubmitTaskResp{Accepted: true, TaskID: "t1", Generation: 1, Status: model.TaskStatusQueued})
	}))
	defer srv.Close()

	c := client.New(srv.URL, "tok")
	before := time.Now().UTC()
	resp, err := c.SubmitTask(context.Background(), model.TaskSpec{TaskID: "t1", Executor: "x"}, client.SubmitTaskOptions{})
	require.NoError(t, err)
	require.True(t, resp.Accepted)
	assert.False(t, got.IssuedAt.Before(before.Add(-time.Second)))
	assert.Equal(t, task.MaxSubmitLifetime, got.SubmitDeadline.Sub(got.IssuedAt))

	deadline := time.Now().UTC().Add(2 * time.Minute).Truncate(time.Second)
	_, err = c.SubmitTask(context.Background(), model.TaskSpec{TaskID: "t1", Executor: "x"}, client.SubmitTaskOptions{SubmitDeadline: deadline})
	require.NoError(t, err)
	assert.Equal(t, deadline, got.SubmitDeadline)
}

func TestClientDecodesStructuredAPIError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"code":"TASK_NOT_FOUND","message":"missing"}`))
	}))
	defer srv.Close()

	_, err := client.New(srv.URL, "").GetTask(context.Background(), "missing", 1)
	require.Error(t, err)
	var apiErr *client.APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusNotFound, apiErr.StatusCode)
	assert.Equal(t, "TASK_NOT_FOUND", apiErr.Code)
	assert.Equal(t, "missing", apiErr.Message)
}

func TestClientTypedCallsAndWebSocketAuth(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/workers":
			_ = json.NewEncoder(w).Encode(client.WorkersResponse{Workers: []client.WorkerView{{ProcessID: "w1"}}})
		case "/api/v1/decisions":
			_ = json.NewEncoder(w).Encode(client.ListDecisionsResponse{Decisions: []client.Decision{{ID: "d1"}}})
		case "/api/v1/blobs/presign":
			_ = json.NewEncoder(w).Encode(client.PresignBlobResponse{URL: "http://x", Method: "PUT"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := client.New(srv.URL, "tok")
	workers, err := c.ListWorkers(context.Background(), false)
	require.NoError(t, err)
	require.Len(t, workers.Workers, 1)
	decisions, err := c.ListDecisions(context.Background())
	require.NoError(t, err)
	require.Len(t, decisions.Decisions, 1)
	presign, err := c.PresignBlob(context.Background(), client.PresignBlobRequest{Key: "a", Method: "PUT"})
	require.NoError(t, err)
	assert.Equal(t, "PUT", presign.Method)
}

type recordedRequest struct {
	method string
	path   string
	query  string
	auth   string
	body   []byte
}

func decodeJSONBody[T any](t *testing.T, raw []byte) T {
	t.Helper()
	var out T
	require.NoError(t, json.Unmarshal(raw, &out))
	return out
}

func TestTypedTaskWorkerAndDecisionCalls(t *testing.T) {
	var mu sync.Mutex
	var calls []recordedRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		calls = append(calls, recordedRequest{
			method: r.Method,
			path:   r.URL.Path,
			query:  r.URL.RawQuery,
			auth:   r.Header.Get("Authorization"),
			body:   raw,
		})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	c := client.New(srv.URL, "tok")
	ctx := context.Background()
	_, err := c.GetTask(ctx, "task-1", 7)
	require.NoError(t, err)
	_, err = c.PauseTask(ctx, task.PauseTaskReq{TaskID: "task-1", Generation: 2, ControlVersion: 3, Reason: "hold"})
	require.NoError(t, err)
	_, err = c.ResumeTask(ctx, task.ResumeTaskReq{TaskID: "task-1", Generation: 2, ControlVersion: 4, DecisionID: "d1"})
	require.NoError(t, err)
	_, err = c.CancelTask(ctx, task.CancelTaskReq{TaskID: "task-1", Generation: 2, ControlVersion: 5, Reason: "stop"})
	require.NoError(t, err)
	_, err = c.AckTaskTerminal(ctx, task.AckTaskTerminalReq{TaskID: "task-1", Generation: 2})
	require.NoError(t, err)
	_, err = c.UpdateWorkerTaints(ctx, "worker-1", client.UpdateWorkerTaintsRequest{
		Mode: registry.TaintUpdateModeAdd, Add: []string{"gpu:a100"},
	})
	require.NoError(t, err)
	_, err = c.AnswerDecision(ctx, "d-1", client.AnswerDecisionRequest{
		TaskID: "task-1", Generation: 2, Answer: json.RawMessage(`{"approved":true}`),
	})
	require.NoError(t, err)
	_, err = c.ListWorkers(ctx, true)
	require.NoError(t, err)
	_, err = c.ListWorkers(ctx, false)
	require.NoError(t, err)

	mu.Lock()
	got := append([]recordedRequest(nil), calls...)
	mu.Unlock()
	require.Len(t, got, 9)
	for _, call := range got {
		assert.Equal(t, "Bearer tok", call.auth)
	}

	assert.Equal(t, http.MethodGet, got[0].method)
	assert.Equal(t, "/api/v1/tasks/task-1", got[0].path)
	assert.Equal(t, "generation=7", got[0].query)
	assert.Empty(t, got[0].body)

	assert.Equal(t, http.MethodPost, got[1].method)
	assert.Equal(t, "/api/v1/tasks/task-1/pause", got[1].path)
	pause := decodeJSONBody[task.PauseTaskReq](t, got[1].body)
	assert.Equal(t, "task-1", pause.TaskID)
	assert.Equal(t, uint64(2), pause.Generation)
	assert.Equal(t, uint64(3), pause.ControlVersion)
	assert.Equal(t, "hold", pause.Reason)

	assert.Equal(t, http.MethodPost, got[2].method)
	assert.Equal(t, "/api/v1/tasks/task-1/resume", got[2].path)
	resume := decodeJSONBody[task.ResumeTaskReq](t, got[2].body)
	assert.Equal(t, uint64(4), resume.ControlVersion)
	assert.Equal(t, "d1", resume.DecisionID)

	assert.Equal(t, http.MethodPost, got[3].method)
	assert.Equal(t, "/api/v1/tasks/task-1/cancel", got[3].path)
	cancel := decodeJSONBody[task.CancelTaskReq](t, got[3].body)
	assert.Equal(t, uint64(5), cancel.ControlVersion)
	assert.Equal(t, "stop", cancel.Reason)

	assert.Equal(t, http.MethodPost, got[4].method)
	assert.Equal(t, "/api/v1/tasks/task-1/ack", got[4].path)
	ack := decodeJSONBody[task.AckTaskTerminalReq](t, got[4].body)
	assert.Equal(t, "task-1", ack.TaskID)
	assert.Equal(t, uint64(2), ack.Generation)

	assert.Equal(t, http.MethodPut, got[5].method)
	assert.Equal(t, "/api/v1/workers/worker-1/taints", got[5].path)
	taints := decodeJSONBody[client.UpdateWorkerTaintsRequest](t, got[5].body)
	assert.Equal(t, registry.TaintUpdateModeAdd, taints.Mode)
	assert.Equal(t, []string{"gpu:a100"}, taints.Add)

	assert.Equal(t, http.MethodPost, got[6].method)
	assert.Equal(t, "/api/v1/decisions/d-1/answer", got[6].path)
	answer := decodeJSONBody[client.AnswerDecisionRequest](t, got[6].body)
	assert.Equal(t, "task-1", answer.TaskID)
	assert.JSONEq(t, `{"approved":true}`, string(answer.Answer))

	assert.Equal(t, http.MethodGet, got[7].method)
	assert.Equal(t, "/api/v1/workers", got[7].path)
	assert.Equal(t, "include_dead=true", got[7].query)
	assert.Equal(t, http.MethodGet, got[8].method)
	assert.Equal(t, "/api/v1/workers", got[8].path)
	assert.Empty(t, got[8].query)
}

func TestWatchEventsStreamsFromServerWithBearerToken(t *testing.T) {
	srv, err := server.New(server.Config{
		PublicAddr:     "127.0.0.1:0",
		InternalAddr:   "127.0.0.1:0",
		APIToken:       "ws-token",
		BlobSigningKey: []byte("nib-client-test-signing-key"),
	})
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, srv.StartPublic(ctx))
	t.Cleanup(func() { require.NoError(t, srv.StopPublic(context.Background())) })

	baseURL := "http://" + srv.PublicAddr()
	_, err = client.New(baseURL, "wrong-token").WatchEvents(ctx, []string{server.TopicTaskEvents})
	require.Error(t, err)

	stream, err := client.New(baseURL, "ws-token").WatchEvents(ctx, []string{server.TopicTaskEvents})
	require.NoError(t, err)
	t.Cleanup(stream.CloseNow)

	pubCtx, pubCancel := context.WithCancel(context.Background())
	t.Cleanup(pubCancel)
	go publishTaskEventsUntil(pubCtx, srv)

	readCtx, stopRead := context.WithTimeout(ctx, 3*time.Second)
	defer stopRead()
	event, err := stream.Next(readCtx)
	require.NoError(t, err)
	assert.Equal(t, server.TopicTaskEvents, event.Topic)
	assert.Equal(t, "task_submitted", event.Type)
	assert.JSONEq(t, `{"task_id":"t1"}`, string(event.Payload))
	require.NoError(t, stream.Close())
}

func publishTaskEventsUntil(ctx context.Context, srv *server.Server) {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		srv.Hub().Publish(client.WSEvent{
			Topic:   server.TopicTaskEvents,
			Type:    "task_submitted",
			Payload: json.RawMessage(`{"task_id":"t1"}`),
		})
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func TestCreateDecisionAndListDecisionsFilters(t *testing.T) {
	var mu sync.Mutex
	var calls []recordedRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		calls = append(calls, recordedRequest{method: r.Method, path: r.URL.Path, query: r.URL.RawQuery, body: raw})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			_, _ = w.Write([]byte(`{"id":"dec-1","status":"PENDING","owner_ref":{"namespace":"sofa","kind":"sofa.node","id":"run-1","sub_id":"node-a"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"decisions":[{"id":"dec-1","status":"PENDING"}]}`))
	}))
	defer srv.Close()

	c := client.New(srv.URL, "tok")
	ctx := context.Background()
	owner := model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-1", SubID: "node-a"}
	created, err := c.CreateDecision(ctx, client.CreateDecisionRequest{
		OwnerRef: owner, TaskID: "task-1", Generation: 2, Prompt: "pick",
	})
	require.NoError(t, err)
	assert.Equal(t, "dec-1", created.ID)
	assert.Equal(t, owner, created.OwnerRef)

	list, err := c.ListDecisions(ctx, client.DecisionFilter{
		OwnerNamespace: "sofa", OwnerKind: "sofa.node", OwnerID: "run-1",
		OwnerSubID: "node-a", TaskID: "task-1", Status: "PENDING",
	})
	require.NoError(t, err)
	require.Len(t, list.Decisions, 1)

	mu.Lock()
	got := append([]recordedRequest(nil), calls...)
	mu.Unlock()
	require.Len(t, got, 2)
	assert.Equal(t, http.MethodPost, got[0].method)
	assert.Equal(t, "/api/v1/decisions", got[0].path)
	createReq := decodeJSONBody[client.CreateDecisionRequest](t, got[0].body)
	assert.Equal(t, "task-1", createReq.TaskID)
	assert.Equal(t, uint64(2), createReq.Generation)
	assert.Equal(t, owner, createReq.OwnerRef)

	assert.Equal(t, http.MethodGet, got[1].method)
	assert.Equal(t, "/api/v1/decisions", got[1].path)
	assert.Equal(t,
		"owner_id=run-1&owner_kind=sofa.node&owner_namespace=sofa&owner_sub_id=node-a&status=PENDING&task_id=task-1",
		got[1].query)
}
