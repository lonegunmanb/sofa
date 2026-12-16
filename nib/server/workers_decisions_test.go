package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/server"
)

func TestListWorkersIncludeDead(t *testing.T) {
	now := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	registryClient := &fakeRegistryClient{
		listFn: func(context.Context, *registry.ListProcessesReq) (*registry.ListProcessesResp, error) {
			return &registry.ListProcessesResp{
				Processes: []registry.ProcessRecord{
					{
						ProcessID:              "w1",
						AppID:                  "app-1",
						Status:                 registry.StatusHealthy,
						ActiveSlots:            1,
						MaxConcurrency:         4,
						Arch:                   "amd64",
						TotalMilliCPU:          4000,
						AllocatableMilliCPU:    3000,
						TotalMemoryBytes:       16 << 30,
						AllocatableMemoryBytes: 12 << 30,
						Attributes:             map[string]string{"zone": "a"},
						AllowHostSandbox:       true,
						SupportedExecutors:     []string{"demo.exec"},
						Taints:                 []string{"gpu:a100"},
						RegisteredAt:           now,
						LastHeartbeatAt:        now,
					},
					{ProcessID: "w2", AppID: "app-2", Status: registry.StatusDead},
				},
				PendingQueue: make([]registry.PendingClaim, 2),
			}, nil
		},
	}
	srv := newTestServer(t, server.Config{Registry: registryClient})
	h := srv.PublicHandler()

	rec := doJSONRequest(t, h, http.MethodGet, "/api/v1/workers", testAPIToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	got := decodeResponse[client.WorkersResponse](t, rec)
	require.Len(t, got.Workers, 1)
	assert.Equal(t, 2, got.PendingQueueDepth)
	worker := got.Workers[0]
	assert.Equal(t, "w1", worker.ProcessID)
	assert.Equal(t, "app-1", worker.AppID)
	assert.Equal(t, "HEALTHY", worker.Status)
	assert.Equal(t, 4, worker.MaxConcurrency)
	assert.Equal(t, int64(3000), worker.AllocatableMilliCPU)
	assert.Equal(t, map[string]string{"zone": "a"}, worker.Attributes)
	assert.Equal(t, []string{"demo.exec"}, worker.SupportedExecutors)
	assert.Equal(t, []string{"gpu:a100"}, worker.Taints)
	assert.True(t, worker.AllowHostSandbox)

	rec = doJSONRequest(t, h, http.MethodGet, "/api/v1/workers?include_dead=true", testAPIToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	got = decodeResponse[client.WorkersResponse](t, rec)
	require.Len(t, got.Workers, 2)

	rec = doJSONRequest(t, h, http.MethodGet, "/api/v1/workers?include_dead=not-a-bool", testAPIToken, nil, nil)
	require.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestWorkerTaintsPutPatchDefaultsAndResponses(t *testing.T) {
	registryClient := &fakeRegistryClient{
		taintFn: func(_ context.Context, req *registry.UpdateTaintsReq) (*registry.UpdateTaintsResp, error) {
			return &registry.UpdateTaintsResp{
				ProcessID: req.ProcessID,
				Taints:    []string{"gpu:a100", "zone:us"},
				Tainted:   true,
				Updated:   true,
			}, nil
		},
	}
	srv := newTestServer(t, server.Config{Registry: registryClient})
	h := srv.PublicHandler()

	rec := doJSONRequest(t, h, http.MethodPut, "/api/v1/workers/w1/taints", testAPIToken,
		client.UpdateWorkerTaintsRequest{Taints: []string{"gpu:a100"}}, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	resp := decodeResponse[client.WorkerTaintsResponse](t, rec)
	assert.Equal(t, "w1", resp.ProcessID)
	assert.Equal(t, []string{"gpu:a100", "zone:us"}, resp.Taints)
	assert.True(t, resp.Tainted)
	assert.True(t, resp.Updated)
	require.Len(t, registryClient.taints, 1)
	assert.Equal(t, registry.TaintUpdateModeSet, registryClient.taints[0].Mode)
	assert.Equal(t, []string{"gpu:a100"}, registryClient.taints[0].Taints)

	rec = doJSONRequest(t, h, http.MethodPatch, "/api/v1/workers/w1/taints", testAPIToken,
		client.UpdateWorkerTaintsRequest{Add: []string{"zone:us"}}, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Len(t, registryClient.taints, 2)
	assert.Equal(t, registry.TaintUpdateModeAdd, registryClient.taints[1].Mode)
	assert.Equal(t, []string{"zone:us"}, registryClient.taints[1].Add)

	rec = doJSONRequest(t, h, http.MethodPatch, "/api/v1/workers/w1/taints", testAPIToken,
		client.UpdateWorkerTaintsRequest{Mode: registry.TaintUpdateModeRemove, Remove: []string{"zone:us"}}, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Len(t, registryClient.taints, 3)
	assert.Equal(t, registry.TaintUpdateModeRemove, registryClient.taints[2].Mode)
	assert.Equal(t, []string{"zone:us"}, registryClient.taints[2].Remove)
}

func TestWorkerTaintsErrorMapping(t *testing.T) {
	cases := []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
	}{
		{name: "not found", err: registry.ErrWorkerNotFound, wantStatus: http.StatusNotFound, wantCode: "WORKER_NOT_FOUND"},
		{name: "dead", err: registry.ErrWorkerDead, wantStatus: http.StatusConflict, wantCode: "WORKER_DEAD"},
		{name: "invalid taint", err: errors.New("invalid taint token"), wantStatus: http.StatusBadRequest, wantCode: "INVALID_TAINT"},
		{name: "registry failure", err: errors.New("registry unavailable"), wantStatus: http.StatusBadGateway, wantCode: "REGISTRY_SERVICE_ERROR"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			registryClient := &fakeRegistryClient{
				taintFn: func(context.Context, *registry.UpdateTaintsReq) (*registry.UpdateTaintsResp, error) {
					return nil, tc.err
				},
			}
			srv := newTestServer(t, server.Config{Registry: registryClient})
			rec := doJSONRequest(t, srv.PublicHandler(), http.MethodPut, "/api/v1/workers/w1/taints", testAPIToken,
				client.UpdateWorkerTaintsRequest{Taints: []string{"gpu:a100"}}, nil)
			require.Equal(t, tc.wantStatus, rec.Code)
			assert.Equal(t, tc.wantCode, decodeResponse[map[string]string](t, rec)["code"])
		})
	}
}

func TestDecisionAnswerPersistsAndIsIdempotent(t *testing.T) {
	now := time.Date(2026, 4, 1, 8, 0, 0, 0, time.UTC)
	store := server.NewMemoryDecisionStore(fixedClock(now))
	store.Put(client.Decision{
		ID:         "d1",
		TaskID:     "t1",
		Generation: 2,
		Status:     server.DecisionStatusPending,
		Prompt:     "approve?",
		CreatedAt:  now,
	})
	store.Put(client.Decision{
		ID:        "d2",
		Status:    server.DecisionStatusPending,
		Prompt:    "free",
		CreatedAt: now.Add(time.Second),
	})

	answerTime := now.Add(2 * time.Second)
	tasks := &fakeTaskClient{}
	srv := newTestServer(t, server.Config{
		Decisions: store,
		Tasks:     tasks,
		Clock:     fixedClock(answerTime),
	})
	h := srv.PublicHandler()

	rec := doJSONRequest(t, h, http.MethodGet, "/api/v1/decisions", testAPIToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	list := decodeResponse[client.ListDecisionsResponse](t, rec)
	require.Len(t, list.Decisions, 2)
	assert.Equal(t, "d1", list.Decisions[0].ID)
	assert.Equal(t, "d2", list.Decisions[1].ID)

	answer := json.RawMessage(`{"choice":"yes"}`)
	rec = doJSONRequest(t, h, http.MethodPost, "/api/v1/decisions/d1/answer", testAPIToken,
		client.AnswerDecisionRequest{Answer: answer}, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	resp := decodeResponse[client.AnswerDecisionResponse](t, rec)
	assert.True(t, resp.Accepted)
	assert.Equal(t, server.DecisionStatusAnswered, resp.Decision.Status)
	assert.Equal(t, answer, resp.Decision.Answer)
	assert.Equal(t, answerTime, resp.Decision.AnsweredAt)

	require.Len(t, tasks.decisions, 1)
	submitted := tasks.decisions[0]
	assert.Equal(t, "t1", submitted.TaskID)
	assert.Equal(t, uint64(2), submitted.Generation)
	assert.Equal(t, "d1", submitted.DecisionID)
	assert.Equal(t, answer, submitted.Answer)
	assert.Equal(t, answerTime, submitted.AnsweredAt)
	assert.Empty(t, tasks.resumes)
	assert.Empty(t, tasks.submits)

	stored, ok, err := store.Get(context.Background(), "d1")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, server.DecisionStatusAnswered, stored.Status)

	rec = doJSONRequest(t, h, http.MethodPost, "/api/v1/decisions/d1/answer", testAPIToken,
		client.AnswerDecisionRequest{Answer: answer}, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Len(t, tasks.decisions, 1)

	rec = doJSONRequest(t, h, http.MethodPost, "/api/v1/decisions/d1/answer", testAPIToken,
		client.AnswerDecisionRequest{Answer: json.RawMessage(`"different"`)}, nil)
	require.Equal(t, http.StatusConflict, rec.Code)
	assert.Equal(t, "DECISION_ALREADY_ANSWERED", decodeResponse[map[string]string](t, rec)["code"])

	rec = doJSONRequest(t, h, http.MethodPost, "/api/v1/decisions/d2/answer", testAPIToken,
		client.AnswerDecisionRequest{Answer: json.RawMessage(`"ok"`)}, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Len(t, tasks.decisions, 1)
	stored, ok, err = store.Get(context.Background(), "d2")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, server.DecisionStatusAnswered, stored.Status)

	rec = doJSONRequest(t, h, http.MethodPost, "/api/v1/decisions/d3/answer", testAPIToken,
		map[string]any{}, nil)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Equal(t, "INVALID_ANSWER", decodeResponse[map[string]string](t, rec)["code"])
}

func TestDecisionAnswerLinkedTaskRejectionAndError(t *testing.T) {
	now := time.Date(2026, 4, 2, 8, 0, 0, 0, time.UTC)
	store := server.NewMemoryDecisionStore(fixedClock(now))
	store.Put(client.Decision{ID: "d1", TaskID: "t1", Generation: 1, Status: server.DecisionStatusPending})

	tasks := &fakeTaskClient{}
	tasks.decisionFn = func(context.Context, *task.SubmitDecisionReq) (*task.SubmitDecisionResp, error) {
		return &task.SubmitDecisionResp{Accepted: false, Reason: "task is not waiting"}, nil
	}
	srv := newTestServer(t, server.Config{Decisions: store, Tasks: tasks})
	rec := doJSONRequest(t, srv.PublicHandler(), http.MethodPost, "/api/v1/decisions/d1/answer", testAPIToken,
		client.AnswerDecisionRequest{Answer: json.RawMessage(`true`)}, nil)
	require.Equal(t, http.StatusConflict, rec.Code)
	assert.Equal(t, "DECISION_REJECTED", decodeResponse[map[string]string](t, rec)["code"])
	stored, ok, err := store.Get(context.Background(), "d1")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, server.DecisionStatusPending, stored.Status)

	tasks.decisionFn = func(context.Context, *task.SubmitDecisionReq) (*task.SubmitDecisionResp, error) {
		return nil, errors.New("task actor unavailable")
	}
	rec = doJSONRequest(t, srv.PublicHandler(), http.MethodPost, "/api/v1/decisions/d1/answer", testAPIToken,
		client.AnswerDecisionRequest{Answer: json.RawMessage(`true`)}, nil)
	require.Equal(t, http.StatusBadGateway, rec.Code)
	assert.Equal(t, "TASK_SERVICE_ERROR", decodeResponse[map[string]string](t, rec)["code"])
}
