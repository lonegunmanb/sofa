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
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/sched"
	"github.com/lonegunmanb/sofa/nib/server"
)

func TestListWorkersIncludeDead(t *testing.T) {
	now := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	registryClient := &fakeRegistryClient{
		listFn: func(context.Context, *registry.ListProcessesReq) (*registry.ListProcessesResp, error) {
			return &registry.ListProcessesResp{
				Leases: []registry.SlotLease{
					{
						LeaseKey:    "lease-late",
						ProcessID:   "w1",
						RunID:       "run-late",
						NodeAddr:    "worker.late",
						MilliCPU:    500,
						MemoryBytes: 1 << 30,
						DeviceIDs:   []string{"GPU-aaaa"},
						AcquiredAt:  now.Add(-time.Minute),
					},
					{
						LeaseKey:    "lease-early",
						ProcessID:   "w1",
						RunID:       "run-early",
						NodeAddr:    "worker.early",
						MilliCPU:    100,
						MemoryBytes: 512 << 20,
						AcquiredAt:  now.Add(-2 * time.Minute),
					},
				},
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
				PendingQueue: []registry.PendingClaim{
					{
						LeaseKey:           "claim-1",
						RunID:              "run-claim",
						NodeAddr:           "worker.claim",
						MilliCPU:           250,
						MemoryBytes:        256 << 20,
						RequestedDevices:   []sched.RequestedDevice{{Name: "gpu", Count: 2}},
						RequiredArch:       "amd64",
						RequireHostSandbox: true,
						RequestedAt:        now,
						Attempts:           3,
						LastRejections: registry.PlacementRejections{
							HostDisabled: 1,
							Constraint:   2,
							Device:       1,
							ActiveDrain:  1,
							Tainted:      4,
						},
					},
					{},
				},
				ActiveDrain: &registry.DrainReservation{
					LeaseKey:         "drain-1",
					RunID:            "run-drain",
					NodeAddr:         "worker.drain",
					TargetProcessID:  "w1",
					MilliCPU:         1000,
					MemoryBytes:      2 << 30,
					RequestedDevices: []sched.RequestedDevice{{Name: "gpu", Count: 2}},
					ReservedAt:       now,
				},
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
	assert.Equal(t, int64(600), worker.UsedMilliCPU)
	assert.Equal(t, uint64(1536<<20), worker.UsedMemoryBytes)
	require.Len(t, worker.ActiveLeases, 2)
	assert.Equal(t, "lease-early", worker.ActiveLeases[0].LeaseKey)
	assert.Equal(t, "lease-late", worker.ActiveLeases[1].LeaseKey)
	require.NotNil(t, worker.ReservedForDrain)
	assert.Equal(t, "drain-1", worker.ReservedForDrain.LeaseKey)
	assert.Equal(t, 2, worker.ReservedForDrain.RequestedGPUCount)
	require.Len(t, got.PendingClaims, 2)
	claim := got.PendingClaims[0]
	assert.Equal(t, "claim-1", claim.LeaseKey)
	assert.Equal(t, "run-claim", claim.RunID)
	assert.Equal(t, "worker.claim", claim.NodeAddr)
	assert.Equal(t, 2, claim.RequestedGPUCount)
	assert.Equal(t, "amd64", claim.RequiredArch)
	assert.True(t, claim.RequireHostSandbox)
	assert.Equal(t, 3, claim.Attempts)
	assert.Equal(t, client.WorkerPlacementRejections{HostDisabled: 1, Constraint: 2, Device: 1, ActiveDrain: 1, Tainted: 4}, claim.LastRejections)
	require.NotNil(t, got.ActiveDrain)
	assert.Equal(t, "w1", got.ActiveDrain.TargetProcessID)
	assert.Equal(t, "drain-1", got.ActiveDrain.LeaseKey)
	assert.Equal(t, 2, got.ActiveDrain.RequestedGPUCount)
	assert.Equal(t, now, got.ActiveDrain.ReservedAt)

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

func TestDecisionCreateTasklessHumanTrapAndFilter(t *testing.T) {
	now := time.Date(2026, 4, 3, 8, 0, 0, 0, time.UTC)
	store := server.NewMemoryDecisionStore(fixedClock(now))
	tasks := &fakeTaskClient{}
	srv := newTestServer(t, server.Config{Decisions: store, Tasks: tasks, Clock: fixedClock(now)})
	h := srv.PublicHandler()
	owner := model.OwnerRef{Namespace: "sofa", Kind: "sofa.run", ID: "run-1", SubID: "node-1"}

	rec := doJSONRequest(t, h, http.MethodPost, "/api/v1/decisions", testAPIToken,
		client.CreateDecisionRequest{OwnerRef: owner, Prompt: "approve?"}, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	created := decodeResponse[client.Decision](t, rec) //nolint:tmgocheck // imported frozen client DTO field omitted when empty by wire contract
	assert.NotEmpty(t, created.ID)
	assert.Equal(t, owner, created.OwnerRef)
	assert.Equal(t, server.DecisionStatusPending, created.Status)
	assert.Equal(t, "approve?", created.Prompt)
	assert.Empty(t, created.TaskID)
	assert.Equal(t, now, created.CreatedAt)
	assert.Empty(t, tasks.waits)
	assert.Empty(t, tasks.gets)
	assert.Empty(t, tasks.decisions)
	assert.Empty(t, tasks.resumes)
	assert.Empty(t, tasks.submits)

	otherOwner := model.OwnerRef{Namespace: "sofa", Kind: "sofa.merge", ID: "run-2"}
	rec = doJSONRequest(t, h, http.MethodPost, "/api/v1/decisions", testAPIToken,
		client.CreateDecisionRequest{ID: "dec-fixed", OwnerRef: otherOwner}, nil)
	require.Equal(t, http.StatusOK, rec.Code)

	rec = doJSONRequest(t, h, http.MethodGet,
		"/api/v1/decisions?owner_namespace=sofa&owner_kind=sofa.run&owner_id=run-1&owner_sub_id=node-1&status=pending",
		testAPIToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	filtered := decodeResponse[client.ListDecisionsResponse](t, rec)
	require.Len(t, filtered.Decisions, 1)
	assert.Equal(t, created.ID, filtered.Decisions[0].ID)

	rec = doJSONRequest(t, h, http.MethodGet, "/api/v1/decisions?task_id=missing", testAPIToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	empty := decodeResponse[client.ListDecisionsResponse](t, rec)
	require.NotNil(t, empty.Decisions)
	assert.Empty(t, empty.Decisions)

	answer := json.RawMessage(`{"approved":true}`)
	rec = doJSONRequest(t, h, http.MethodPost, "/api/v1/decisions/"+created.ID+"/answer", testAPIToken,
		client.AnswerDecisionRequest{Answer: answer, OwnerRef: &owner}, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	answered := decodeResponse[client.AnswerDecisionResponse](t, rec)
	assert.True(t, answered.Accepted)
	assert.Equal(t, server.DecisionStatusAnswered, answered.Decision.Status)
	assert.Equal(t, owner, answered.Decision.OwnerRef)
	assert.Empty(t, tasks.decisions, "a taskless Human Trap must never call TaskActor")
	assert.Empty(t, tasks.resumes)

	rec = doJSONRequest(t, h, http.MethodPost, "/api/v1/decisions/"+created.ID+"/answer", testAPIToken,
		client.AnswerDecisionRequest{Answer: answer, OwnerRef: &owner}, nil)
	require.Equal(t, http.StatusOK, rec.Code)

	rec = doJSONRequest(t, h, http.MethodGet, "/api/v1/decisions?status=ANSWERED", testAPIToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	answeredList := decodeResponse[client.ListDecisionsResponse](t, rec)
	require.Len(t, answeredList.Decisions, 1)
	assert.Equal(t, created.ID, answeredList.Decisions[0].ID)
}

func TestDecisionCreateLinkedTaskParksViaWaitHumanOnly(t *testing.T) {
	now := time.Date(2026, 4, 4, 8, 0, 0, 0, time.UTC)
	store := server.NewMemoryDecisionStore(fixedClock(now))
	tasks := &fakeTaskClient{}
	srv := newTestServer(t, server.Config{Decisions: store, Tasks: tasks, Clock: fixedClock(now)})
	h := srv.PublicHandler()
	owner := model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-1", SubID: "node-1"}

	rec := doJSONRequest(t, h, http.MethodPost, "/api/v1/decisions", testAPIToken,
		client.CreateDecisionRequest{
			OwnerRef: owner, TaskID: "task-1", Generation: 3, Prompt: "choose",
		}, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	created := decodeResponse[client.Decision](t, rec) //nolint:tmgocheck // imported frozen client DTO field omitted when empty by wire contract
	require.Len(t, tasks.waits, 1)
	assert.Equal(t, "task-1", tasks.waits[0].TaskID)
	assert.Equal(t, uint64(3), tasks.waits[0].Generation)
	assert.Equal(t, created.ID, tasks.waits[0].DecisionID)
	assert.Empty(t, tasks.gets, "complete identity skips the metadata snapshot")
	assert.Empty(t, tasks.decisions)
	assert.Empty(t, tasks.resumes)
	assert.Empty(t, tasks.submits)

	rec = doJSONRequest(t, h, http.MethodPost, "/api/v1/decisions/"+created.ID+"/answer", testAPIToken,
		client.AnswerDecisionRequest{Answer: json.RawMessage(`"plan-a"`)}, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Len(t, tasks.decisions, 1)
	assert.Equal(t, "task-1", tasks.decisions[0].TaskID)
	assert.Equal(t, uint64(3), tasks.decisions[0].Generation)
	assert.Equal(t, created.ID, tasks.decisions[0].DecisionID)
	assert.Empty(t, tasks.resumes, "answering must never resume or requeue a task")
	assert.Empty(t, tasks.submits)

	tasks.waitFn = func(context.Context, *task.WaitHumanReq) (*task.WaitHumanResp, error) {
		return &task.WaitHumanResp{Accepted: false, Reason: "already waiting"}, nil
	}
	rec = doJSONRequest(t, h, http.MethodPost, "/api/v1/decisions", testAPIToken,
		client.CreateDecisionRequest{OwnerRef: owner, TaskID: "task-1", Generation: 3}, nil)
	require.Equal(t, http.StatusConflict, rec.Code)
	assert.Equal(t, "DECISION_REJECTED", decodeResponse[map[string]string](t, rec)["code"])
}

func TestDecisionCreateLinkedTaskDerivesOwnerAndGeneration(t *testing.T) {
	owner := model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-9", SubID: "node-9"}
	tasks := &fakeTaskClient{}
	tasks.getFn = func(context.Context, *task.GetTaskReq) (*task.GetTaskResp, error) {
		return &task.GetTaskResp{Found: true, Generation: 5, Spec: model.TaskSpec{Owner: owner}}, nil
	}
	srv := newTestServer(t, server.Config{Tasks: tasks})
	rec := doJSONRequest(t, srv.PublicHandler(), http.MethodPost, "/api/v1/decisions", testAPIToken,
		client.CreateDecisionRequest{TaskID: "task-9"}, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	created := decodeResponse[client.Decision](t, rec) //nolint:tmgocheck // imported frozen client DTO field omitted when empty by wire contract
	assert.Equal(t, owner, created.OwnerRef)
	assert.Equal(t, uint64(5), created.Generation)
	require.Len(t, tasks.gets, 1)
	require.Len(t, tasks.waits, 1)
	assert.Equal(t, uint64(5), tasks.waits[0].Generation)
}

func TestDecisionCreateAndAnswerConflicts(t *testing.T) {
	now := time.Date(2026, 4, 5, 8, 0, 0, 0, time.UTC)
	owner := model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-1", SubID: "node-1"}
	otherOwner := model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-2"}
	store := server.NewMemoryDecisionStore(fixedClock(now))
	store.Put(client.Decision{
		ID: "dec-dup", OwnerRef: owner, Status: server.DecisionStatusPending,
	})
	store.Put(client.Decision{
		ID: "dec-linked", OwnerRef: owner, TaskID: "task-1", Generation: 2,
		Status: server.DecisionStatusPending,
	})
	tasks := &fakeTaskClient{}
	srv := newTestServer(t, server.Config{Decisions: store, Tasks: tasks})
	h := srv.PublicHandler()

	rec := doJSONRequest(t, h, http.MethodPost, "/api/v1/decisions", testAPIToken,
		client.CreateDecisionRequest{Prompt: "missing owner"}, nil)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Equal(t, "INVALID_OWNER", decodeResponse[map[string]string](t, rec)["code"])

	rec = doJSONRequest(t, h, http.MethodPost, "/api/v1/decisions", testAPIToken,
		client.CreateDecisionRequest{ID: "dec-dup", OwnerRef: owner}, nil)
	require.Equal(t, http.StatusConflict, rec.Code)
	assert.Equal(t, "DECISION_ALREADY_EXISTS", decodeResponse[map[string]string](t, rec)["code"])

	conflicts := []client.AnswerDecisionRequest{
		{Answer: json.RawMessage(`true`), OwnerRef: &otherOwner},
		{Answer: json.RawMessage(`true`), TaskID: "task-2"},
		{Answer: json.RawMessage(`true`), Generation: 3},
	}
	for _, req := range conflicts {
		rec = doJSONRequest(t, h, http.MethodPost, "/api/v1/decisions/dec-linked/answer", testAPIToken, req, nil)
		require.Equal(t, http.StatusConflict, rec.Code)
		assert.Equal(t, "DECISION_CONFLICT", decodeResponse[map[string]string](t, rec)["code"])
	}
	assert.Empty(t, tasks.decisions)

	rec = doJSONRequest(t, h, http.MethodPost, "/api/v1/decisions/dec-linked/answer", testAPIToken,
		client.AnswerDecisionRequest{Answer: json.RawMessage(`true`), OwnerRef: &owner, TaskID: "task-1", Generation: 2}, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Len(t, tasks.decisions, 1)
	assert.Empty(t, tasks.resumes)
}
