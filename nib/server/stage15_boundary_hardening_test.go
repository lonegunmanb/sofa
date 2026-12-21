package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	taskdomain "github.com/lonegunmanb/sofa/nib/actor/task/domain"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/server"
)

func TestStage15Server_GracefulPauseRejectsStaleVersionDuringNonManualPausing(t *testing.T) {
	now := time.Date(2026, 6, 20, 1, 2, 3, 0, time.UTC)
	spec, state := submittedBoundTask(t, "run-stage15-nonmanual-pausing", "sofa.worker.v1", now)
	state.Task.Status = model.TaskStatusPausing
	state.Task.AppliedControlVersion = 2
	state.Task.RequeueAfterRelease = true
	state.Task.ManualPaused = false
	tasks := &fakeTaskClient{}
	tasks.getFn = func(context.Context, *task.GetTaskReq) (*task.GetTaskResp, error) {
		return snapshotFromState(state), nil
	}
	tasks.pauseFn = func(_ context.Context, req *task.PauseTaskReq) (*task.PauseTaskResp, error) {
		_, resp := taskdomain.Pause(state, req, now)
		return resp, nil
	}
	workers := &fakeWorkerInvoker{}
	srv := newTestServer(t, server.Config{
		Tasks: tasks, Registry: activeLeaseRegistry(), Workers: workers, Clock: fixedClock(now),
	})
	rec := doJSONRequest(t, srv.PublicHandler(), http.MethodPost,
		"/api/v1/tasks/"+spec.TaskID+"/pause", testAPIToken,
		task.PauseTaskReq{Generation: 1, ControlVersion: 2}, nil)
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	assert.Equal(t, "CONTROL_VERSION_STALE", decodeResponse[map[string]string](t, rec)["code"])
	assert.Empty(t, workers.pauses, "a stale pause must not contact the worker")
	assert.Empty(t, tasks.pauses, "a stale pause must not reach the task actor")
	assert.True(t, state.Task.RequeueAfterRelease)
	assert.False(t, state.Task.ManualPaused)
	assert.Equal(t, uint64(2), state.Task.AppliedControlVersion)
}

func TestStage15Server_HandlePauseTaskShortCircuitsTerminalBeforeWorkerRPC(t *testing.T) {
	now := time.Date(2026, 6, 20, 2, 3, 4, 0, time.UTC)
	statuses := []model.TaskStatus{model.TaskStatusSucceeded, model.TaskStatusCanceled}
	for _, status := range statuses {
		t.Run(string(status), func(t *testing.T) {
			spec, state := submittedBoundTask(t, "run-stage15-terminal-"+string(status), "sofa.worker.v1", now)
			state.Task.Status = status
			tasks := &fakeTaskClient{}
			tasks.getFn = func(context.Context, *task.GetTaskReq) (*task.GetTaskResp, error) {
				return snapshotFromState(state), nil
			}
			workers := &fakeWorkerInvoker{}
			srv := newTestServer(t, server.Config{
				Tasks: tasks, Registry: activeLeaseRegistry(), Workers: workers, Clock: fixedClock(now),
			})
			rec := doJSONRequest(t, srv.PublicHandler(), http.MethodPost,
				"/api/v1/tasks/"+spec.TaskID+"/pause", testAPIToken,
				task.PauseTaskReq{Generation: 1, ControlVersion: 2}, nil)
			require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
			assert.Equal(t, "CONTROL_REJECTED", decodeResponse[map[string]string](t, rec)["code"])
			assert.Empty(t, workers.pauses, "a terminal task must short-circuit before worker RPC")
			assert.Empty(t, tasks.pauses, "a terminal task must short-circuit before task actor RPC")
			assert.Equal(t, status, state.Task.Status)
		})
	}
}

func TestStage15Server_DispatcherRejectedClearRotatesKeyOnClaimAndBindPaths(t *testing.T) {
	t.Run("handle_claim_rejected_clear", func(t *testing.T) {
		now := time.Date(2026, 6, 21, 0, 0, 0, 0, time.UTC)
		tasks := &fakeTaskClient{}
		tasks.getFn = func(_ context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
			return queuedTaskResponse(req.Generation), nil
		}
		clearCalls := 0
		tasks.clearFn = func(context.Context, *task.ClearPendingClaimReq) (*task.ClearPendingClaimResp, error) {
			clearCalls++
			if clearCalls == 1 {
				return &task.ClearPendingClaimResp{Accepted: false, Reason: "claim superseded"}, nil
			}
			return &task.ClearPendingClaimResp{Accepted: true}, nil
		}
		registryClient := &fakeRegistryClient{}
		registryClient.claimFn = func(context.Context, *registry.ClaimSlotReq) (*registry.ClaimSlotResp, error) {
			return &registry.ClaimSlotResp{}, nil
		}
		dispatcher := newPendingClaimDispatcher(t, &now, registryClient, tasks)

		err := dispatcher.Step(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "ClearPendingClaim")
		require.Len(t, registryClient.claims, 1)
		assert.Equal(t, "t1|g1|a0|c1", registryClient.claims[0].LeaseKey)

		now = now.Add(time.Second)
		require.NoError(t, dispatcher.Step(context.Background()))
		require.Len(t, registryClient.claims, 2)
		assert.Equal(t, "t1|g1|a0|c2", registryClient.claims[1].LeaseKey,
			"an authoritative ClearPendingClaim rejection must rotate the dead key")
	})

	t.Run("dispatch_granted_rejected_clear", func(t *testing.T) {
		now := time.Date(2026, 6, 21, 1, 0, 0, 0, time.UTC)
		tasks := &fakeTaskClient{}
		tasks.getFn = func(_ context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
			return queuedTaskResponse(req.Generation), nil
		}
		tasks.bindFn = func(context.Context, *task.BindLeaseReq) (*task.BindLeaseResp, error) {
			return &task.BindLeaseResp{Accepted: false, Reason: "stale attempt"}, nil
		}
		clearCalls := 0
		tasks.clearFn = func(context.Context, *task.ClearPendingClaimReq) (*task.ClearPendingClaimResp, error) {
			clearCalls++
			if clearCalls == 1 {
				return &task.ClearPendingClaimResp{Accepted: false, Reason: "lease superseded"}, nil
			}
			return &task.ClearPendingClaimResp{Accepted: true}, nil
		}
		registryClient := &fakeRegistryClient{}
		dispatcher := newPendingClaimDispatcher(t, &now, registryClient, tasks)

		err := dispatcher.Step(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "stale attempt")
		require.Len(t, registryClient.claims, 1)
		assert.Equal(t, "t1|g1|a0|c1", registryClient.claims[0].LeaseKey)
		require.Len(t, registryClient.releases, 1)

		now = now.Add(time.Second)
		err = dispatcher.Step(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "stale attempt")
		require.Len(t, registryClient.claims, 2)
		assert.Equal(t, "t1|g1|a0|c2", registryClient.claims[1].LeaseKey,
			"a rejected bind-clear must rotate the dead key after release succeeds")
	})
}

func TestStage15Server_DispatcherDropsStaleGenerationOnBothRealProjectAndProxyResponses(t *testing.T) {
	t.Run("real_domain_project_found_false", func(t *testing.T) {
		now := time.Date(2026, 6, 22, 0, 0, 0, 0, time.UTC)
		owner := model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-stage15-g6", SubID: "node.a"}
		spec := model.TaskSpec{
			TaskID: model.TaskID(owner, 6), Owner: owner, Executor: "demo.exec", Generation: 6,
		}
		state := taskdomain.NewState()
		verdict, resp := taskdomain.Submit(&state, &task.SubmitTaskReq{
			Spec: spec, IssuedAt: now.Add(-time.Minute), SubmitDeadline: now.Add(10 * time.Minute),
		}, now)
		require.Equal(t, taskdomain.SubmitAccepted, verdict, "%+v", resp)
		projected := taskdomain.Project(state, task.GetTaskReq{TaskID: spec.TaskID, Generation: 3})
		require.False(t, projected.Found)
		require.Equal(t, uint64(6), projected.Generation)

		tasks := &fakeTaskClient{}
		tasks.getFn = func(_ context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
			return taskdomain.Project(state, *req), nil
		}
		registryClient := &fakeRegistryClient{}
		dispatcher := &server.Dispatcher{
			Tasks:    tasks,
			Registry: registryClient,
			Workers:  &fakeWorkerInvoker{},
			Clock:    func() time.Time { return now },
			Interval: 5 * time.Millisecond,
		}
		dispatcher.TrackTask(spec.TaskID, 3)

		require.NoError(t, dispatcher.Step(context.Background()))
		require.Len(t, tasks.gets, 1)
		assert.Empty(t, registryClient.claims)

		now = now.Add(time.Second)
		require.NoError(t, dispatcher.Step(context.Background()))
		assert.Len(t, tasks.gets, 1, "a dropped stale generation must stop polling")
		assert.Empty(t, registryClient.claims)
	})

	t.Run("proxy_found_true_generation_mismatch", func(t *testing.T) {
		now := time.Date(2026, 6, 22, 1, 0, 0, 0, time.UTC)
		tasks := &fakeTaskClient{}
		tasks.getFn = func(_ context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
			return &task.GetTaskResp{
				Found:      true,
				Generation: 6,
				Status:     model.TaskStatusLaunching,
				LeaseID:    "lease-1",
				LeaseKey:   "key-1",
				ProcessID:  "proc-1",
				AppID:      "app-1",
				Spec:       model.TaskSpec{TaskID: "t1", Generation: 6, Executor: "demo.exec"},
			}, nil
		}
		registryClient := &fakeRegistryClient{}
		dispatcher := &server.Dispatcher{
			Tasks:         tasks,
			Registry:      registryClient,
			Workers:       &fakeWorkerInvoker{},
			Clock:         func() time.Time { return now },
			Interval:      5 * time.Millisecond,
			LaunchTimeout: time.Nanosecond,
		}
		dispatcher.TrackTask("t1", 3)

		require.NoError(t, dispatcher.Step(context.Background()))
		require.Len(t, tasks.gets, 1)
		assert.Empty(t, tasks.deads, "a stale generation must skip maybeRecoverStuckLaunch")

		now = now.Add(time.Second)
		require.NoError(t, dispatcher.Step(context.Background()))
		assert.Len(t, tasks.gets, 1, "the stale generation must be dropped from tracking")
		assert.Empty(t, tasks.deads)
		assert.Empty(t, registryClient.releases)
		assert.Empty(t, registryClient.claims)
	})
}

func TestStage15Server_DispatcherClearPendingClaimTransportErrorStillRetainsKey(t *testing.T) {
	now := time.Date(2026, 6, 23, 0, 0, 0, 0, time.UTC)
	tasks := &fakeTaskClient{}
	tasks.getFn = func(_ context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
		return queuedTaskResponse(req.Generation), nil
	}
	clearCalls := 0
	tasks.clearFn = func(context.Context, *task.ClearPendingClaimReq) (*task.ClearPendingClaimResp, error) {
		clearCalls++
		if clearCalls == 1 {
			return nil, context.DeadlineExceeded
		}
		return &task.ClearPendingClaimResp{Accepted: true}, nil
	}
	registryClient := &fakeRegistryClient{}
	registryClient.claimFn = func(context.Context, *registry.ClaimSlotReq) (*registry.ClaimSlotResp, error) {
		return &registry.ClaimSlotResp{}, nil
	}
	dispatcher := newPendingClaimDispatcher(t, &now, registryClient, tasks)

	err := dispatcher.Step(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "ClearPendingClaim")
	require.Len(t, registryClient.claims, 1)
	assert.Equal(t, "t1|g1|a0|c1", registryClient.claims[0].LeaseKey)

	now = now.Add(time.Second)
	require.NoError(t, dispatcher.Step(context.Background()))
	require.Len(t, registryClient.claims, 2)
	assert.Equal(t, "t1|g1|a0|c1", registryClient.claims[1].LeaseKey,
		"a transport error must retain the existing pending key until clear succeeds")

	now = now.Add(time.Second)
	require.NoError(t, dispatcher.Step(context.Background()))
	require.Len(t, registryClient.claims, 3)
	assert.Equal(t, "t1|g1|a0|c2", registryClient.claims[2].LeaseKey)
}

func TestStage15Server_CrossGenerationAndStaleControlVersionCannotHijackActiveTask(t *testing.T) {
	now := time.Date(2026, 6, 24, 0, 0, 0, 0, time.UTC)
	spec, state := submittedBoundTask(t, "run-stage15-hijack", "sofa.worker.v1", now)
	state.Task.Status = model.TaskStatusRunning
	state.Task.Attempt = 2
	state.Task.AppliedControlVersion = 1

	var mu sync.Mutex
	tasks := &fakeTaskClient{}
	tasks.getFn = func(_ context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
		mu.Lock()
		defer mu.Unlock()
		return taskdomain.Project(*state, *req), nil
	}
	tasks.pauseFn = func(_ context.Context, req *task.PauseTaskReq) (*task.PauseTaskResp, error) {
		mu.Lock()
		defer mu.Unlock()
		_, resp := taskdomain.Pause(state, req, now)
		return resp, nil
	}
	tasks.resumeFn = func(_ context.Context, req *task.ResumeTaskReq) (*task.ResumeTaskResp, error) {
		mu.Lock()
		defer mu.Unlock()
		_, resp := taskdomain.Resume(state, req, now)
		return resp, nil
	}
	tasks.cancelFn = func(_ context.Context, req *task.CancelTaskReq) (*task.CancelTaskResp, error) {
		mu.Lock()
		defer mu.Unlock()
		_, resp, err := taskdomain.Cancel(state, req, now)
		return resp, err
	}
	workers := &fakeWorkerInvoker{}
	srv := newTestServer(t, server.Config{
		Tasks: tasks, Registry: activeLeaseRegistry(), Workers: workers, Clock: fixedClock(now),
	})
	handler := srv.PublicHandler()
	base := "/api/v1/tasks/" + spec.TaskID

	attacks := []struct {
		name     string
		endpoint string
		body     any
	}{
		{"pause_wrong_generation", "/pause", task.PauseTaskReq{Generation: 2, ControlVersion: 2}},
		{"pause_stale_version", "/pause", task.PauseTaskReq{Generation: 1, ControlVersion: 1}},
		{"resume_wrong_generation", "/resume", task.ResumeTaskReq{Generation: 2, ControlVersion: 5, ResumedAt: now}},
		{"resume_stale_version", "/resume", task.ResumeTaskReq{Generation: 1, ControlVersion: 1, ResumedAt: now}},
		{"cancel_wrong_generation", "/cancel", task.CancelTaskReq{Generation: 2, ControlVersion: 2}},
		{"cancel_stale_version", "/cancel", task.CancelTaskReq{Generation: 1, ControlVersion: 1}},
	}
	payloads := make([][]byte, len(attacks))
	for i, attack := range attacks {
		raw, err := json.Marshal(attack.body)
		require.NoError(t, err)
		payloads[i] = raw
	}
	codes := make([]int, len(attacks))
	var wg sync.WaitGroup
	for i, attack := range attacks {
		wg.Add(1)
		go func(i int, endpoint string, raw []byte) {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPost, base+endpoint, bytes.NewReader(raw))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+testAPIToken)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			codes[i] = rec.Code
		}(i, attack.endpoint, payloads[i])
	}
	wg.Wait()
	for i, attack := range attacks {
		t.Run(attack.name, func(t *testing.T) {
			assert.GreaterOrEqual(t, codes[i], http.StatusBadRequest)
			assert.Less(t, codes[i], http.StatusInternalServerError)
		})
	}

	mu.Lock()
	assert.Equal(t, model.TaskStatusRunning, state.Task.Status)
	assert.Equal(t, uint64(2), state.Task.Attempt)
	assert.Equal(t, uint64(1), state.Task.AppliedControlVersion)
	assert.False(t, state.Task.ManualPaused)
	assert.Nil(t, state.Terminal)
	mu.Unlock()

	legit := doJSONRequest(t, handler, http.MethodPost, base+"/pause", testAPIToken,
		task.PauseTaskReq{Generation: 1, ControlVersion: 2}, nil)
	require.Equal(t, http.StatusOK, legit.Code, legit.Body.String())
	mu.Lock()
	assert.Equal(t, uint64(2), state.Task.AppliedControlVersion)
	assert.True(t, state.Task.ManualPaused)
	assert.Equal(t, model.TaskStatusPausing, state.Task.Status)
	mu.Unlock()
}
