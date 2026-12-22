package server_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	taskdomain "github.com/lonegunmanb/sofa/nib/actor/task/domain"
	"github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/server"
	"github.com/lonegunmanb/sofa/nib/worker"
)

func TestSubmitGetTaskAndNotFound(t *testing.T) {
	tasks := &fakeTaskClient{}
	srv := newTestServer(t, server.Config{Tasks: tasks})
	h := srv.PublicHandler()

	submitReq := task.SubmitTaskReq{
		Spec: model.TaskSpec{TaskID: "t1", Executor: "demo.exec", Generation: 2},
	}
	rec := doJSONRequest(t, h, http.MethodPost, "/api/v1/tasks", testAPIToken, submitReq, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	resp := decodeResponse[task.SubmitTaskResp](t, rec)
	require.True(t, resp.Accepted)
	assert.Equal(t, "t1", resp.TaskID)
	assert.Equal(t, uint64(2), resp.Generation)
	assert.Equal(t, model.TaskStatusQueued, resp.Status)
	require.Len(t, tasks.submits, 1)
	assert.Equal(t, "t1", tasks.submits[0].Spec.TaskID)

	tasks.getFn = func(_ context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
		if req.TaskID == "t1" {
			return &task.GetTaskResp{Found: true, Generation: req.Generation, Status: model.TaskStatusQueued}, nil
		}
		return &task.GetTaskResp{Found: false}, nil
	}

	rec = doJSONRequest(t, h, http.MethodGet, "/api/v1/tasks/t1?generation=2", testAPIToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	got := decodeResponse[task.GetTaskResp](t, rec)
	assert.True(t, got.Found)
	assert.Equal(t, uint64(2), got.Generation)
	require.Len(t, tasks.gets, 1)
	assert.Equal(t, uint64(2), tasks.gets[0].Generation)

	rec = doJSONRequest(t, h, http.MethodGet, "/api/v1/tasks/missing", testAPIToken, nil, nil)
	require.Equal(t, http.StatusNotFound, rec.Code)
	assert.Equal(t, "TASK_NOT_FOUND", decodeResponse[map[string]string](t, rec)["code"])

	rec = doJSONRequest(t, h, http.MethodGet, "/api/v1/tasks/t1?generation=bad", testAPIToken, nil, nil)
	require.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestSubmitTaskRejectsInlinePlaintextAndInvalidSecretRefs(t *testing.T) {
	tasks := &fakeTaskClient{}
	srv := newTestServer(t, server.Config{Tasks: tasks})
	h := srv.PublicHandler()

	inlineBody := map[string]any{
		"spec": map[string]any{
			"task_id":    "t-inline",
			"executor":   "demo.exec",
			"generation": 1,
			"secret_refs": []map[string]any{{
				"name":    "llm",
				"source":  "SOFA_LLM_KEY",
				"scope":   "llm_proxy",
				"value":   "sk-live-inline-secret-123456",
				"payload": "secret inline field",
			}},
		},
	}
	rec := doJSONRequest(t, h, http.MethodPost, "/api/v1/tasks", testAPIToken, inlineBody, nil)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Equal(t, "INVALID_INPUT", decodeResponse[map[string]string](t, rec)["code"])
	assert.NotContains(t, rec.Body.String(), "sk-live-inline-secret-123456")
	assert.Empty(t, tasks.submits)

	cases := []struct {
		name string
		ref  model.SecretRef
	}{
		{name: "unsupported scope", ref: model.SecretRef{Name: "llm", Source: "SOFA_LLM_KEY", Scope: "admin"}},
		{name: "inline plaintext source", ref: model.SecretRef{Name: "llm", Source: "sk-live-plaintext-0123456789", Scope: "llm_proxy"}},
		{name: "inline plaintext name", ref: model.SecretRef{Name: "ghp_rawsecret123456", Source: "SOFA_LLM_KEY", Scope: "llm_proxy"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			submitReq := task.SubmitTaskReq{Spec: model.TaskSpec{
				TaskID: "t1", Executor: "demo.exec", Generation: 1, SecretRefs: []model.SecretRef{tc.ref},
			}}
			rec := doJSONRequest(t, h, http.MethodPost, "/api/v1/tasks", testAPIToken, submitReq, nil)
			require.Equal(t, http.StatusUnprocessableEntity, rec.Code)
			assert.Equal(t, "INVALID_SECRET_REF", decodeResponse[map[string]string](t, rec)["code"])
			assert.NotContains(t, rec.Body.String(), "sk-live-plaintext")
			assert.NotContains(t, rec.Body.String(), "ghp_rawsecret")
		})
	}
	assert.Empty(t, tasks.submits, "invalid secret refs must be rejected before the TaskActor")

	valid := task.SubmitTaskReq{Spec: model.TaskSpec{
		TaskID: "t-valid", Executor: "demo.exec", Generation: 1,
		SecretRefs: []model.SecretRef{{Name: "llm", Source: "SOFA_LLM_KEY", Scope: "llm_proxy"}},
	}}
	rec = doJSONRequest(t, h, http.MethodPost, "/api/v1/tasks", testAPIToken, valid, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Len(t, tasks.submits, 1)
	assert.Equal(t, valid.Spec.SecretRefs, tasks.submits[0].Spec.SecretRefs)
}

func TestGetTaskNeverEchoesPlaintextSecretRefs(t *testing.T) {
	tasks := &fakeTaskClient{}
	tasks.getFn = func(context.Context, *task.GetTaskReq) (*task.GetTaskResp, error) {
		return &task.GetTaskResp{
			Found: true, Generation: 1, Status: model.TaskStatusQueued,
			Spec: model.TaskSpec{
				TaskID: "t1", Executor: "demo.exec", Generation: 1,
				SecretRefs: []model.SecretRef{{Name: "llm", Source: "SOFA_LLM_KEY", Scope: "llm_proxy"}},
			},
		}, nil
	}
	srv := newTestServer(t, server.Config{Tasks: tasks})
	h := srv.PublicHandler()

	rec := doJSONRequest(t, h, http.MethodGet, "/api/v1/tasks/t1?generation=1", testAPIToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), "SOFA_LLM_KEY")
	assert.Contains(t, rec.Body.String(), "llm_proxy")
	assert.NotContains(t, rec.Body.String(), "sk-live-resolved-secret-123456")

	tasks.getFn = func(context.Context, *task.GetTaskReq) (*task.GetTaskResp, error) {
		return &task.GetTaskResp{
			Found: true, Generation: 1, Status: model.TaskStatusQueued,
			Spec: model.TaskSpec{
				TaskID: "t1", Executor: "demo.exec", Generation: 1,
				SecretRefs: []model.SecretRef{{
					Name: "llm", Source: "sk-live-corrupted-secret-123456", Scope: "llm_proxy",
				}},
			},
		}, nil
	}
	rec = doJSONRequest(t, h, http.MethodGet, "/api/v1/tasks/t1?generation=1", testAPIToken, nil, nil)
	require.Equal(t, http.StatusBadGateway, rec.Code)
	assert.Equal(t, "TASK_STATE_INVALID", decodeResponse[map[string]string](t, rec)["code"])
	assert.NotContains(t, rec.Body.String(), "sk-live-corrupted-secret-123456")
}

func TestTaskWebSocketEventsNeverExposeSecretRefs(t *testing.T) {
	tasks := &fakeTaskClient{}
	srv := newTestServer(t, server.Config{Tasks: tasks})
	ts := httptest.NewServer(srv.PublicHandler())
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, wsEndpoint(ts)+"?topics="+server.TopicTaskEvents, &websocket.DialOptions{
		HTTPHeader:   http.Header{"Authorization": {"Bearer " + testAPIToken}},
		Subprotocols: []string{server.WebSocketSubprotocol},
	})
	require.NoError(t, err)
	defer func() { _ = conn.Close(websocket.StatusNormalClosure, "done") }()

	submitReq := task.SubmitTaskReq{Spec: model.TaskSpec{
		TaskID: "t-ws", Executor: "demo.exec", Generation: 1,
		SecretRefs: []model.SecretRef{{Name: "llm", Source: "SOFA_LLM_KEY", Scope: "llm_proxy"}},
	}}
	rec := doJSONRequest(t, srv.PublicHandler(), http.MethodPost, "/api/v1/tasks", testAPIToken, submitReq, nil)
	require.Equal(t, http.StatusOK, rec.Code)

	_, raw, err := conn.Read(ctx)
	require.NoError(t, err)
	var event client.WSEvent
	require.NoError(t, json.Unmarshal(raw, &event))
	assert.Equal(t, "task_submitted", event.Type)
	assert.NotContains(t, string(raw), "secret_refs")
	assert.NotContains(t, string(raw), "SOFA_LLM_KEY")
}

func TestControlEndpointsAutoIncrementAndPreSubmit(t *testing.T) {
	now := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	registryClient := &fakeRegistryClient{
		listFn: func(context.Context, *registry.ListProcessesReq) (*registry.ListProcessesResp, error) {
			return &registry.ListProcessesResp{Leases: []registry.SlotLease{{
				LeaseID:        "lease-1",
				LeaseKey:       "key-1",
				ProcessID:      "proc-1",
				AppID:          "app-1",
				OwnerActorType: task.ActorType,
				OwnerActorID:   "t1",
			}}}, nil
		},
	}
	workers := &fakeWorkerInvoker{}
	tasks := &fakeTaskClient{}
	tasks.getFn = func(_ context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
		if req.TaskID == "t1" {
			return &task.GetTaskResp{
				Found:          true,
				Generation:     3,
				ControlVersion: 4,
				Status:         model.TaskStatusQueued,
				Attempt:        2,
				LeaseID:        "lease-1",
				LeaseKey:       "key-1",
			}, nil
		}
		return &task.GetTaskResp{Found: false}, nil
	}
	srv := newTestServer(t, server.Config{
		Tasks:    tasks,
		Registry: registryClient,
		Workers:  workers,
		Clock:    fixedClock(now),
	})
	h := srv.PublicHandler()

	rec := doJSONRequest(t, h, http.MethodPost, "/api/v1/tasks/t1/pause", testAPIToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Len(t, tasks.pauses, 1)
	assert.Equal(t, "t1", tasks.pauses[0].TaskID)
	assert.Equal(t, uint64(3), tasks.pauses[0].Generation)
	assert.Equal(t, uint64(5), tasks.pauses[0].ControlVersion)
	require.Len(t, workers.pauses, 1)
	assert.Equal(t, "app-1", workers.pauses[0].appID)
	assert.Equal(t, "lease-1", workers.pauses[0].req.LeaseID)
	assert.Equal(t, "proc-1", workers.pauses[0].req.ProcessID)
	assert.Equal(t, uint64(2), workers.pauses[0].req.Attempt)

	rec = doJSONRequest(t, h, http.MethodPost, "/api/v1/tasks/t1/pause", testAPIToken,
		map[string]uint64{"generation": 3, "control_version": 9}, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Len(t, tasks.pauses, 2)
	assert.Equal(t, uint64(9), tasks.pauses[1].ControlVersion)

	rec = doJSONRequest(t, h, http.MethodPost, "/api/v1/tasks/t1/cancel", testAPIToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Len(t, tasks.cancels, 1)
	assert.Equal(t, uint64(3), tasks.cancels[0].Generation)
	assert.Equal(t, uint64(5), tasks.cancels[0].ControlVersion)
	require.Len(t, workers.aborts, 1)
	assert.Equal(t, "app-1", workers.aborts[0].appID)

	rec = doJSONRequest(t, h, http.MethodPost, "/api/v1/tasks/pre/cancel", testAPIToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Len(t, tasks.cancels, 2)
	assert.Equal(t, "pre", tasks.cancels[1].TaskID)
	assert.Equal(t, uint64(1), tasks.cancels[1].ControlVersion)

	rec = doJSONRequest(t, h, http.MethodPost, "/api/v1/tasks/pre/pause", testAPIToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Len(t, tasks.pauses, 3)
	assert.Equal(t, "pre", tasks.pauses[2].TaskID)
	assert.Equal(t, uint64(1), tasks.pauses[2].ControlVersion)

	rec = doJSONRequest(t, h, http.MethodPost, "/api/v1/tasks/t1/ack", testAPIToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Len(t, tasks.acks, 1)
	assert.Equal(t, now, tasks.acks[0].AckedAt)
}

func TestPauseTaskForwardsWorkerCheckpointBeforeLeaseRelease(t *testing.T) {
	now := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	owner := model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-1", SubID: "node.a"}
	spec := model.TaskSpec{
		TaskID: model.TaskID(owner, 1), Owner: owner, Executor: "sofa.worker.v1", Generation: 1,
	}
	state := taskdomain.NewState()
	verdict, resp := taskdomain.Submit(&state, &task.SubmitTaskReq{
		Spec: spec, IssuedAt: now.Add(-time.Minute), SubmitDeadline: now.Add(10 * time.Minute),
	}, now)
	require.Equal(t, taskdomain.SubmitAccepted, verdict, "%+v", resp)
	bindVerdict, bindResp := taskdomain.BindLease(&state, &task.BindLeaseReq{
		TaskID: spec.TaskID, Generation: 1, LeaseID: "lease-1", LeaseKey: "key-1",
	}, now)
	require.Equal(t, taskdomain.BindAccepted, bindVerdict, "%+v", bindResp)

	var order []string
	checkpointVerdict := taskdomain.CheckpointStale
	tasks := &fakeTaskClient{}
	tasks.getFn = func(context.Context, *task.GetTaskReq) (*task.GetTaskResp, error) {
		return &task.GetTaskResp{
			Found: true, Generation: state.Task.Generation,
			ControlVersion: state.Task.AppliedControlVersion, Status: state.Task.Status,
			Attempt: state.Task.Attempt, LeaseID: state.Task.LeaseID, LeaseKey: state.Task.LeaseKey,
		}, nil
	}
	workers := &fakeWorkerInvoker{}
	workers.pauseFn = func(_ context.Context, _ string, req *worker.ControlTaskReq) (*worker.ControlTaskResp, error) {
		order = append(order, "worker-pause")
		checkpointVerdict, _ = taskdomain.Checkpoint(&state, &task.CheckpointReq{
			TaskID: spec.TaskID, Generation: 1, Attempt: state.Task.Attempt, LeaseID: "lease-1",
			CheckpointSeq: 1, OutcomeDigest: "sha-ckpt", BlobKey: "g1-a1/ckpt.json",
		}, now)
		return &worker.ControlTaskResp{Accepted: true, ProcessID: req.ProcessID}, nil
	}
	tasks.pauseFn = func(_ context.Context, req *task.PauseTaskReq) (*task.PauseTaskResp, error) {
		order = append(order, "task-pause")
		_, pauseResp := taskdomain.Pause(&state, req, now)
		return pauseResp, nil
	}
	registryClient := &fakeRegistryClient{
		listFn: func(context.Context, *registry.ListProcessesReq) (*registry.ListProcessesResp, error) {
			return &registry.ListProcessesResp{Leases: []registry.SlotLease{{
				LeaseID: "lease-1", LeaseKey: "key-1", ProcessID: "proc-1", AppID: "app-1",
			}}}, nil
		},
	}
	srv := newTestServer(t, server.Config{
		Tasks: tasks, Registry: registryClient, Workers: workers, Clock: fixedClock(now),
	})
	h := srv.PublicHandler()
	rec := doJSONRequest(t, h, http.MethodPost, "/api/v1/tasks/"+spec.TaskID+"/pause", testAPIToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, []string{"worker-pause", "task-pause"}, order)
	assert.Equal(t, taskdomain.CheckpointAccepted, checkpointVerdict,
		"checkpoint must be accepted under the active lease before release")
	assert.Equal(t, model.TaskStatusPausing, state.Task.Status)
	require.Len(t, state.PendingReleases, 1, "lease release must follow the accepted checkpoint")

	rv, releaseResp := taskdomain.ConfirmRelease(&state, &task.ConfirmReleaseReq{
		TaskID: spec.TaskID, Generation: 1, LeaseID: "lease-1", Closed: true,
	}, now)
	require.Equal(t, taskdomain.ReleasePaused, rv, "%+v", releaseResp)
	assert.Equal(t, model.TaskStatusPaused, state.Task.Status)
}

func TestPauseTaskKeepsLeaseWhenWorkerAckFailsOrTimesOut(t *testing.T) {
	now := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	owner := model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-1", SubID: "node.a"}
	spec := model.TaskSpec{
		TaskID: model.TaskID(owner, 1), Owner: owner, Executor: "sofa.worker.v1", Generation: 1,
	}
	cases := []struct {
		name       string
		workerErr  error
		wantStatus int
		wantCode   string
	}{
		{
			name:       "worker timeout",
			workerErr:  context.DeadlineExceeded,
			wantStatus: http.StatusGatewayTimeout,
			wantCode:   "WORKER_PAUSE_TIMEOUT",
		},
		{
			name:       "worker failure",
			workerErr:  assert.AnError,
			wantStatus: http.StatusBadGateway,
			wantCode:   "WORKER_PAUSE_FAILED",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			state := taskdomain.NewState()
			verdict, submitResp := taskdomain.Submit(&state, &task.SubmitTaskReq{
				Spec: spec, IssuedAt: now.Add(-time.Minute), SubmitDeadline: now.Add(10 * time.Minute),
			}, now)
			require.Equal(t, taskdomain.SubmitAccepted, verdict, "%+v", submitResp)
			bindVerdict, bindResp := taskdomain.BindLease(&state, &task.BindLeaseReq{
				TaskID: spec.TaskID, Generation: 1, LeaseID: "lease-1", LeaseKey: "key-1",
			}, now)
			require.Equal(t, taskdomain.BindAccepted, bindVerdict, "%+v", bindResp)

			tasks := &fakeTaskClient{}
			tasks.getFn = func(context.Context, *task.GetTaskReq) (*task.GetTaskResp, error) {
				return &task.GetTaskResp{
					Found: true, Generation: state.Task.Generation,
					ControlVersion: state.Task.AppliedControlVersion, Status: state.Task.Status,
					Attempt: state.Task.Attempt, LeaseID: state.Task.LeaseID, LeaseKey: state.Task.LeaseKey,
				}, nil
			}
			tasks.pauseFn = func(_ context.Context, req *task.PauseTaskReq) (*task.PauseTaskResp, error) {
				_, pauseResp := taskdomain.Pause(&state, req, now)
				return pauseResp, nil
			}
			workers := &fakeWorkerInvoker{}
			workers.pauseFn = func(context.Context, string, *worker.ControlTaskReq) (*worker.ControlTaskResp, error) {
				return nil, tc.workerErr
			}
			registryClient := &fakeRegistryClient{
				listFn: func(context.Context, *registry.ListProcessesReq) (*registry.ListProcessesResp, error) {
					return &registry.ListProcessesResp{Leases: []registry.SlotLease{{
						LeaseID: "lease-1", LeaseKey: "key-1", ProcessID: "proc-1", AppID: "app-1",
					}}}, nil
				},
			}
			srv := newTestServer(t, server.Config{
				Tasks: tasks, Registry: registryClient, Workers: workers, Clock: fixedClock(now),
			})
			h := srv.PublicHandler()

			rec := doJSONRequest(t, h, http.MethodPost, "/api/v1/tasks/"+spec.TaskID+"/pause", testAPIToken, nil, nil)
			require.Equal(t, tc.wantStatus, rec.Code, rec.Body.String())
			assert.Equal(t, tc.wantCode, decodeResponse[map[string]string](t, rec)["code"])
			assert.Empty(t, tasks.pauses, "task actor pause must wait for successful worker acknowledgment")
			assert.Equal(t, model.TaskStatusLaunching, state.Task.Status)
			assert.Equal(t, "lease-1", state.Task.LeaseID)
			assert.Equal(t, "key-1", state.Task.LeaseKey)

			ckVerdict, ckResp := taskdomain.Checkpoint(&state, &task.CheckpointReq{
				TaskID: spec.TaskID, Generation: 1, Attempt: 1, LeaseID: "lease-1",
				CheckpointSeq: 1, OutcomeDigest: "sha-ckpt", BlobKey: "g1-a1/ckpt.json",
			}, now)
			require.Equal(t, taskdomain.CheckpointAccepted, ckVerdict, "%+v", ckResp)
			assert.Equal(t, model.TaskStatusRunning, state.Task.Status)
		})
	}
}

func TestControlEndpointRejectionAndServiceErrors(t *testing.T) {
	tasks := &fakeTaskClient{}
	tasks.pauseFn = func(context.Context, *task.PauseTaskReq) (*task.PauseTaskResp, error) {
		return &task.PauseTaskResp{Accepted: false, Reason: "terminal task cannot pause"}, nil
	}
	tasks.cancelFn = func(context.Context, *task.CancelTaskReq) (*task.CancelTaskResp, error) {
		return nil, assert.AnError
	}
	tasks.ackFn = func(context.Context, *task.AckTaskTerminalReq) (*task.AckTaskTerminalResp, error) {
		return &task.AckTaskTerminalResp{Accepted: false, Reason: "not terminal"}, nil
	}
	srv := newTestServer(t, server.Config{Tasks: tasks})
	h := srv.PublicHandler()

	rec := doJSONRequest(t, h, http.MethodPost, "/api/v1/tasks/t1/pause", testAPIToken, nil, nil)
	require.Equal(t, http.StatusConflict, rec.Code)
	assert.Equal(t, "CONTROL_REJECTED", decodeResponse[map[string]string](t, rec)["code"])

	rec = doJSONRequest(t, h, http.MethodPost, "/api/v1/tasks/t1/cancel", testAPIToken, nil, nil)
	require.Equal(t, http.StatusBadGateway, rec.Code)
	assert.Equal(t, "TASK_SERVICE_ERROR", decodeResponse[map[string]string](t, rec)["code"])

	rec = doJSONRequest(t, h, http.MethodPost, "/api/v1/tasks/t1/ack", testAPIToken, nil, nil)
	require.Equal(t, http.StatusConflict, rec.Code)
	assert.Equal(t, "ACK_REJECTED", decodeResponse[map[string]string](t, rec)["code"])
}

func TestResumeDecisionAnsweredTwoKeyFence(t *testing.T) {
	tasks := &fakeTaskClient{}
	tasks.getFn = func(context.Context, *task.GetTaskReq) (*task.GetTaskResp, error) {
		return &task.GetTaskResp{
			Found:             true,
			Generation:        2,
			ControlVersion:    5,
			Status:            model.TaskStatusDecisionAnswered,
			PendingDecisionID: "dec-7",
		}, nil
	}
	srv := newTestServer(t, server.Config{Tasks: tasks})
	h := srv.PublicHandler()

	rec := doJSONRequest(t, h, http.MethodPost, "/api/v1/tasks/t1/resume", testAPIToken,
		map[string]any{"control_version": 6}, nil)
	require.Equal(t, http.StatusConflict, rec.Code)
	assert.Equal(t, "DECISION_ID_MISMATCH", decodeResponse[map[string]string](t, rec)["code"])
	require.Empty(t, tasks.resumes)

	rec = doJSONRequest(t, h, http.MethodPost, "/api/v1/tasks/t1/resume", testAPIToken,
		map[string]any{"decision_id": "wrong", "control_version": 6}, nil)
	require.Equal(t, http.StatusConflict, rec.Code)
	assert.Equal(t, "DECISION_ID_MISMATCH", decodeResponse[map[string]string](t, rec)["code"])
	require.Empty(t, tasks.resumes)

	rec = doJSONRequest(t, h, http.MethodPost, "/api/v1/tasks/t1/resume", testAPIToken,
		map[string]any{"decision_id": "dec-7", "control_version": 5}, nil)
	require.Equal(t, http.StatusConflict, rec.Code)
	assert.Equal(t, "CONTROL_VERSION_STALE", decodeResponse[map[string]string](t, rec)["code"])
	require.Empty(t, tasks.resumes)

	rec = doJSONRequest(t, h, http.MethodPost, "/api/v1/tasks/t1/resume", testAPIToken,
		map[string]any{"generation": 2, "decision_id": "dec-7", "control_version": 6}, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Len(t, tasks.resumes, 1)
	assert.Equal(t, uint64(2), tasks.resumes[0].Generation)
	assert.Equal(t, uint64(6), tasks.resumes[0].ControlVersion)
	assert.Equal(t, "dec-7", tasks.resumes[0].DecisionID)
	resp := decodeResponse[task.ResumeTaskResp](t, rec)
	assert.True(t, resp.Accepted)
	assert.Equal(t, model.TaskStatusQueued, resp.Status)

	rec = doJSONRequest(t, h, http.MethodPost, "/api/v1/tasks/t1/resume", testAPIToken,
		map[string]any{"decision_id": "dec-7"}, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Len(t, tasks.resumes, 2)
	assert.Equal(t, uint64(6), tasks.resumes[1].ControlVersion)
	assert.Equal(t, uint64(2), tasks.resumes[1].Generation)
}

func TestPauseAnsweredTaskRejectedAndPausedDecisionFenceEnforced(t *testing.T) {
	tasks := &fakeTaskClient{}
	tasks.getFn = func(context.Context, *task.GetTaskReq) (*task.GetTaskResp, error) {
		return &task.GetTaskResp{
			Found:             true,
			Generation:        2,
			ControlVersion:    5,
			Status:            model.TaskStatusDecisionAnswered,
			PendingDecisionID: "dec-7",
		}, nil
	}
	srv := newTestServer(t, server.Config{Tasks: tasks})
	h := srv.PublicHandler()

	rec := doJSONRequest(t, h, http.MethodPost, "/api/v1/tasks/t1/pause", testAPIToken,
		map[string]any{"control_version": 6}, nil)
	require.Equal(t, http.StatusConflict, rec.Code)
	assert.Equal(t, "CONTROL_REJECTED", decodeResponse[map[string]string](t, rec)["code"])
	require.Empty(t, tasks.pauses)

	rec = doJSONRequest(t, h, http.MethodPost, "/api/v1/tasks/t1/resume", testAPIToken,
		map[string]any{"control_version": 6}, nil)
	require.Equal(t, http.StatusConflict, rec.Code)
	assert.Equal(t, "DECISION_ID_MISMATCH", decodeResponse[map[string]string](t, rec)["code"])
	require.Empty(t, tasks.resumes)

	tasks.getFn = func(context.Context, *task.GetTaskReq) (*task.GetTaskResp, error) {
		return &task.GetTaskResp{
			Found:             true,
			Generation:        2,
			ControlVersion:    5,
			Status:            model.TaskStatusPaused,
			PendingDecisionID: "dec-7",
			DecisionAnswer:    json.RawMessage(`"approve"`),
		}, nil
	}
	rec = doJSONRequest(t, h, http.MethodPost, "/api/v1/tasks/t1/resume", testAPIToken,
		map[string]any{"decision_id": "wrong", "control_version": 6}, nil)
	require.Equal(t, http.StatusConflict, rec.Code)
	assert.Equal(t, "DECISION_ID_MISMATCH", decodeResponse[map[string]string](t, rec)["code"])
	require.Empty(t, tasks.resumes)

	rec = doJSONRequest(t, h, http.MethodPost, "/api/v1/tasks/t1/resume", testAPIToken,
		map[string]any{"decision_id": "dec-7", "control_version": 6}, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Len(t, tasks.resumes, 1)
	assert.Equal(t, "dec-7", tasks.resumes[0].DecisionID)
}

func TestIssue162ResumePausedTaskWithUnansweredPendingDecision(t *testing.T) {
	tasks := &fakeTaskClient{}
	tasks.getFn = func(context.Context, *task.GetTaskReq) (*task.GetTaskResp, error) {
		return &task.GetTaskResp{
			Found:             true,
			Generation:        2,
			ControlVersion:    5,
			Status:            model.TaskStatusPaused,
			PendingDecisionID: "dec-stale-unanswered",
		}, nil
	}
	srv := newTestServer(t, server.Config{Tasks: tasks})
	h := srv.PublicHandler()

	rec := doJSONRequest(t, h, http.MethodPost, "/api/v1/tasks/t1/resume", testAPIToken,
		map[string]any{"decision_id": "", "control_version": 6}, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Len(t, tasks.resumes, 1)
	assert.Equal(t, "", tasks.resumes[0].DecisionID)
	assert.Equal(t, uint64(6), tasks.resumes[0].ControlVersion)
}

func TestResumePausedTaskAndMissingTask(t *testing.T) {
	tasks := &fakeTaskClient{}
	tasks.getFn = func(_ context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
		if req.TaskID != "paused" {
			return &task.GetTaskResp{Found: false}, nil
		}
		return &task.GetTaskResp{
			Found:          true,
			Generation:     1,
			ControlVersion: 2,
			Status:         model.TaskStatusPaused,
		}, nil
	}
	srv := newTestServer(t, server.Config{Tasks: tasks})
	h := srv.PublicHandler()

	rec := doJSONRequest(t, h, http.MethodPost, "/api/v1/tasks/paused/resume", testAPIToken,
		map[string]any{"control_version": 3}, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Len(t, tasks.resumes, 1)
	assert.Equal(t, uint64(1), tasks.resumes[0].Generation)
	assert.Equal(t, uint64(3), tasks.resumes[0].ControlVersion)

	rec = doJSONRequest(t, h, http.MethodPost, "/api/v1/tasks/missing/resume", testAPIToken,
		map[string]any{"control_version": 3}, nil)
	require.Equal(t, http.StatusNotFound, rec.Code)
	assert.Equal(t, "TASK_NOT_FOUND", decodeResponse[map[string]string](t, rec)["code"])
}

func TestCancelTaskCommitsBeforeDelayedLegacyRegistryLookup(t *testing.T) {
	now := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	var order []string
	tasks := &fakeTaskClient{}
	tasks.getFn = func(_ context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
		return &task.GetTaskResp{
			Found: true, Generation: 1, ControlVersion: 1,
			Status: model.TaskStatusRunning, Attempt: 1,
			LeaseID: "lease-1", LeaseKey: "key-1",
		}, nil
	}
	tasks.cancelFn = func(ctx context.Context, req *task.CancelTaskReq) (*task.CancelTaskResp, error) {
		order = append(order, "cancel")
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return &task.CancelTaskResp{Accepted: true, Status: model.TaskStatusCanceled}, nil
	}
	registryClient := &fakeRegistryClient{
		listFn: func(ctx context.Context, req *registry.ListProcessesReq) (*registry.ListProcessesResp, error) {
			order = append(order, "list")
			timer := time.NewTimer(200 * time.Millisecond)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				order = append(order, "list-ctx-done")
				return nil, ctx.Err()
			case <-timer.C:
			}
			return &registry.ListProcessesResp{Leases: []registry.SlotLease{{
				LeaseID: "lease-1", LeaseKey: "key-1", ProcessID: "proc-1", AppID: "app-1",
			}}}, nil
		},
	}
	workers := &fakeWorkerInvoker{}
	srv := newTestServer(t, server.Config{
		Tasks: tasks, Registry: registryClient, Workers: workers, Clock: fixedClock(now),
	})
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/tasks/t1/cancel", nil).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer "+testAPIToken)
	rec := httptest.NewRecorder()
	srv.PublicHandler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, []string{"cancel", "list"}, order,
		"cancel must commit before the legacy fallback registry lookup")
	require.Len(t, workers.aborts, 1)
	assert.Equal(t, "app-1", workers.aborts[0].appID)
}
