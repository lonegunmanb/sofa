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

	genregistry "github.com/lonegunmanb/sofa/nib/actor/gen/registry"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	taskdomain "github.com/lonegunmanb/sofa/nib/actor/task/domain"
	"github.com/lonegunmanb/sofa/nib/actorrt"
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

	t.Run("handle_claim_superseded_retires_after_durable_clear", func(t *testing.T) {
		now := time.Date(2026, 6, 21, 0, 30, 0, 0, time.UTC)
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
		registryClient.claimFn = func(_ context.Context, req *registry.ClaimSlotReq) (*registry.ClaimSlotResp, error) {
			return &registry.ClaimSlotResp{
				Granted:        false,
				LeaseKey:       req.LeaseKey,
				OwnerNamespace: req.OwnerNamespace,
				OwnerKind:      req.OwnerKind,
				RunID:          req.RunID,
				NodeAddr:       req.NodeAddr,
				Superseded:     true,
				Reason:         "stale claim superseded by a newer claim for the same owner",
			}, nil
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
			"a transport error must retain the same pending key until durable cleanup succeeds")
		require.Len(t, tasks.clears, 2)

		now = now.Add(time.Second)
		require.NoError(t, dispatcher.Step(context.Background()))
		assert.Len(t, registryClient.claims, 2, "a superseded generation must be retired from tracking")
		assert.Len(t, tasks.gets, 2, "a retired superseded generation must stop polling GetTask")
	})

	t.Run("handle_claim_superseded_drops_after_authoritative_clear_rejection", func(t *testing.T) {
		now := time.Date(2026, 6, 21, 0, 45, 0, 0, time.UTC)
		tasks := &fakeTaskClient{}
		tasks.getFn = func(_ context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
			return queuedTaskResponse(req.Generation), nil
		}
		tasks.clearFn = func(context.Context, *task.ClearPendingClaimReq) (*task.ClearPendingClaimResp, error) {
			return &task.ClearPendingClaimResp{Accepted: false, Reason: "claim key already owned elsewhere"}, nil
		}
		registryClient := &fakeRegistryClient{}
		registryClient.claimFn = func(_ context.Context, req *registry.ClaimSlotReq) (*registry.ClaimSlotResp, error) {
			return &registry.ClaimSlotResp{
				Granted: false, LeaseKey: req.LeaseKey,
				OwnerNamespace: req.OwnerNamespace, OwnerKind: req.OwnerKind,
				RunID: req.RunID, NodeAddr: req.NodeAddr, Superseded: true,
			}, nil
		}
		dispatcher := newPendingClaimDispatcher(t, &now, registryClient, tasks)

		err := dispatcher.Step(context.Background())
		require.Error(t, err)
		require.Len(t, tasks.clears, 1)

		now = now.Add(time.Second)
		require.NoError(t, dispatcher.Step(context.Background()))
		assert.Len(t, registryClient.claims, 1, "an authoritative clear rejection still retires the superseded task")
		assert.Len(t, tasks.gets, 1)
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

	t.Run("proxy_mismatch_concurrent_retracking_preserves_launch_recovery_state", func(t *testing.T) {
		now := time.Date(2026, 6, 22, 1, 30, 0, 0, time.UTC)
		var dispatcher *server.Dispatcher
		retracked := false
		tasks := &fakeTaskClient{}
		tasks.getFn = func(_ context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
			if req.Generation == 3 && !retracked {
				retracked = true
				dispatcher.TrackTask("t1", 6)
			}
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
		dispatcher = &server.Dispatcher{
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
		assert.Empty(t, tasks.deads, "a stale-generation mismatch must not recover the newly tracked generation")

		now = now.Add(time.Second)
		require.NoError(t, dispatcher.Step(context.Background()))
		require.Len(t, tasks.gets, 2)
		assert.Equal(t, uint64(6), tasks.gets[1].Generation)
		assert.Empty(t, tasks.deads,
			"the newly tracked generation must start its own launch timeout window on first observation")
		assert.Empty(t, registryClient.releases)

		now = now.Add(time.Second)
		require.NoError(t, dispatcher.Step(context.Background()))
		assert.Len(t, tasks.deads, 1, "the newly tracked generation must recover only after its own full timeout")
	})

	t.Run("production_generation_specific_task_ids_retire_superseded_claim", func(t *testing.T) {
		now := time.Date(2026, 6, 22, 2, 0, 0, 0, time.UTC)
		owner := model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-stage15-routing", SubID: "node.a"}
		g3ID := model.TaskID(owner, 3)
		g6ID := model.TaskID(owner, 6)
		require.NotEqual(t, g3ID, g6ID)

		g3State := taskdomain.NewState()
		v3, r3 := taskdomain.Submit(&g3State, &task.SubmitTaskReq{
			Spec:           model.TaskSpec{TaskID: g3ID, Owner: owner, Executor: "demo.exec", Generation: 3},
			IssuedAt:       now.Add(-time.Minute),
			SubmitDeadline: now.Add(10 * time.Minute),
		}, now)
		require.Equal(t, taskdomain.SubmitAccepted, v3, "%+v", r3)

		g6State := taskdomain.NewState()
		v6, r6 := taskdomain.Submit(&g6State, &task.SubmitTaskReq{
			Spec:           model.TaskSpec{TaskID: g6ID, Owner: owner, Executor: "demo.exec", Generation: 6},
			IssuedAt:       now.Add(-time.Minute),
			SubmitDeadline: now.Add(10 * time.Minute),
		}, now)
		require.Equal(t, taskdomain.SubmitAccepted, v6, "%+v", r6)

		actors := map[string]*taskdomain.State{g3ID: &g3State, g6ID: &g6State}
		tasks := &fakeTaskClient{}
		tasks.getFn = func(_ context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
			state, ok := actors[req.TaskID]
			if !ok {
				return &task.GetTaskResp{Found: false}, nil
			}
			return taskdomain.Project(*state, *req), nil
		}
		registryClient := &fakeRegistryClient{}
		g6LeaseActive := true
		registryClient.claimFn = func(_ context.Context, req *registry.ClaimSlotReq) (*registry.ClaimSlotResp, error) {
			switch req.OwnerActorID {
			case g6ID:
				if g6LeaseActive {
					return &registry.ClaimSlotResp{
						Granted:   true,
						LeaseID:   "lease-g6",
						LeaseKey:  req.LeaseKey,
						ProcessID: "proc-g6",
						AppID:     "app-g6",
					}, nil
				}
			case g3ID:
				return &registry.ClaimSlotResp{
					Granted:        false,
					LeaseKey:       req.LeaseKey,
					OwnerNamespace: req.OwnerNamespace,
					OwnerKind:      req.OwnerKind,
					RunID:          req.RunID,
					NodeAddr:       req.NodeAddr,
					Superseded:     true,
					Reason:         "stale claim superseded by a newer claim for the same owner",
				}, nil
			}
			return &registry.ClaimSlotResp{}, nil
		}
		dispatcher := &server.Dispatcher{
			Tasks:    tasks,
			Registry: registryClient,
			Workers:  &fakeWorkerInvoker{},
			Clock:    func() time.Time { return now },
			Interval: 5 * time.Millisecond,
		}
		dispatcher.TrackTask(g3ID, 3)
		dispatcher.TrackTask(g6ID, 6)

		require.NoError(t, dispatcher.Step(context.Background()))
		require.Len(t, registryClient.claims, 2)
		claimed := map[string]bool{}
		for _, claim := range registryClient.claims {
			claimed[claim.OwnerActorID] = true
		}
		assert.True(t, claimed[g3ID], "the stale generation must be attempted once before retirement")
		assert.True(t, claimed[g6ID], "the newer generation must claim its slot")
		require.Len(t, tasks.clears, 1, "retiring the superseded generation must durably clear its pending key")
		assert.Equal(t, g3ID, tasks.clears[0].TaskID)

		g6LeaseActive = false
		now = now.Add(time.Second)
		require.NoError(t, dispatcher.Step(context.Background()))
		require.Len(t, tasks.gets, 3)
		for _, get := range tasks.gets[2:] {
			assert.Equal(t, g6ID, get.TaskID, "the retired generation must never poll again even after the newer lease ends")
		}
		for _, claim := range registryClient.claims[2:] {
			assert.Equal(t, g6ID, claim.OwnerActorID,
				"the retired generation must not compete for capacity after the newer lease ends")
		}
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

type failFirstClaimRegistryClient struct {
	*genregistry.ProcessRegistryActor
	failOwnerID string
	failOnce    bool
	attempts    int
	delegated   int
	lastResp    *registry.ClaimSlotResp
}

func (c *failFirstClaimRegistryClient) ClaimSlot(
	ctx context.Context, req *registry.ClaimSlotReq,
) (*registry.ClaimSlotResp, error) {
	c.attempts++
	if c.failOnce && req.OwnerActorID == c.failOwnerID {
		c.failOnce = false
		return nil, context.DeadlineExceeded
	}
	c.delegated++
	resp, err := c.ProcessRegistryActor.ClaimSlot(ctx, req)
	c.lastResp = resp
	return resp, err
}

func TestStage15Server_DispatcherRealRegistryRejectsDelayedFirstClaimAfterSuccessorRelease(t *testing.T) {
	now := time.Date(2026, 6, 23, 4, 0, 0, 0, time.UTC)
	ctx := context.Background()
	clock := func() time.Time { return now }
	sm := actorrt.NewMemStateManager()
	reg := genregistry.NewProcessRegistryActor(genregistry.Options{
		Clock: clock,
		Now:   clock,
	})
	reg.SetID(registry.GlobalActorID)
	reg.SetStateManager(sm)
	_, err := reg.RegisterProcess(ctx, &registry.RegisterProcessReq{
		ProcessID:              "w1",
		AppID:                  "app-w1",
		MaxConcurrency:         1,
		Arch:                   "linux/amd64",
		AllocatableMilliCPU:    8000,
		AllocatableMemoryBytes: 16 << 30,
		SupportedExecutors:     []string{"demo.exec"},
	})
	require.NoError(t, err)

	owner := model.OwnerRef{
		Namespace: "sofa",
		Kind:      "sofa.node",
		ID:        "run-stage15-first-admission",
		SubID:     "node.a",
	}
	g3ID := model.TaskID(owner, 3)
	g6ID := model.TaskID(owner, 6)
	require.NotEqual(t, g3ID, g6ID)

	submitQueued := func(taskID string, generation uint64) *taskdomain.State {
		t.Helper()
		state := taskdomain.NewState()
		verdict, resp := taskdomain.Submit(&state, &task.SubmitTaskReq{
			Spec: model.TaskSpec{
				TaskID:     taskID,
				Owner:      owner,
				Executor:   "demo.exec",
				Generation: generation,
			},
			IssuedAt:       now.Add(-time.Minute),
			SubmitDeadline: now.Add(10 * time.Minute),
		}, now)
		require.Equal(t, taskdomain.SubmitAccepted, verdict, "%+v", resp)
		return &state
	}
	g6State := submitQueued(g6ID, 6)
	g3State := submitQueued(g3ID, 3)

	g6Actors := map[string]*taskdomain.State{g6ID: g6State}
	g6Tasks := &fakeTaskClient{}
	g6Tasks.getFn = func(_ context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
		state, ok := g6Actors[req.TaskID]
		if !ok {
			return &task.GetTaskResp{Found: false}, nil
		}
		return taskdomain.Project(*state, *req), nil
	}
	g6Workers := &fakeWorkerInvoker{}
	g6Dispatcher := &server.Dispatcher{
		Tasks:    g6Tasks,
		Registry: reg,
		Workers:  g6Workers,
		Clock:    clock,
		Interval: 5 * time.Millisecond,
	}
	g6Dispatcher.TrackTask(g6ID, 6)
	require.NoError(t, g6Dispatcher.Step(ctx))
	require.Len(t, g6Workers.starts, 1, "the generation-6 task must launch through the real registry")

	list, err := reg.ListProcesses(ctx, &registry.ListProcessesReq{})
	require.NoError(t, err)
	require.Len(t, list.Leases, 1)
	g6LeaseID := list.Leases[0].LeaseID
	require.NotEmpty(t, g6LeaseID)
	_, err = reg.ReleaseSlot(ctx, &registry.ReleaseSlotReq{LeaseID: g6LeaseID})
	require.NoError(t, err)

	list, err = reg.ListProcesses(ctx, &registry.ListProcessesReq{})
	require.NoError(t, err)
	require.Empty(t, list.Leases, "generation-6 must finish and release before generation-3 first reaches the registry")
	require.Equal(t, 0, list.Processes[0].ActiveSlots)

	registryClient := &failFirstClaimRegistryClient{
		ProcessRegistryActor: reg,
		failOwnerID:          g3ID,
		failOnce:             true,
	}
	g3Actors := map[string]*taskdomain.State{g3ID: g3State}
	g3Tasks := &fakeTaskClient{}
	g3Tasks.getFn = func(_ context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
		state, ok := g3Actors[req.TaskID]
		if !ok {
			return &task.GetTaskResp{Found: false}, nil
		}
		return taskdomain.Project(*state, *req), nil
	}
	g3Workers := &fakeWorkerInvoker{}
	g3Dispatcher := &server.Dispatcher{
		Tasks:    g3Tasks,
		Registry: registryClient,
		Workers:  g3Workers,
		Clock:    clock,
		Interval: 5 * time.Millisecond,
	}
	g3Dispatcher.TrackTask(g3ID, 3)

	require.ErrorIs(t, g3Dispatcher.Step(ctx), context.DeadlineExceeded)
	assert.Equal(t, 1, registryClient.attempts)
	assert.Equal(t, 0, registryClient.delegated, "the first generation-3 claim must not reach the registry")
	assert.Empty(t, g3Tasks.clears)
	assert.Empty(t, g3Workers.starts)

	now = now.Add(time.Second)
	require.NoError(t, g3Dispatcher.Step(ctx))
	assert.Equal(t, 2, registryClient.attempts)
	assert.Equal(t, 1, registryClient.delegated, "the delayed retry reaches the real registry after generation-6 released")
	require.NotNil(t, registryClient.lastResp)
	assert.False(t, registryClient.lastResp.Granted)
	assert.False(t, registryClient.lastResp.Pending)
	assert.True(t, registryClient.lastResp.Superseded,
		"the real registry must reject the delayed generation-3 first admission using the retained generation-6 fence")
	require.Len(t, g3Tasks.clears, 1, "retiring generation-3 must durably clear its pending key")
	assert.Equal(t, g3ID, g3Tasks.clears[0].TaskID)
	assert.Equal(t, g3ID+"|g3|a0|c1", g3Tasks.clears[0].LeaseKey)
	assert.Empty(t, g3Workers.starts, "the superseded generation must never launch")

	g3Key := g3ID + "|g3|a0|c1"
	g6Key := g6ID + "|g6|a0|c1"
	var env actorrt.PersistedEnvelope[genregistry.RegistryCtrl, genregistry.RegistryDomain]
	require.NoError(t, sm.Get(ctx, actorrt.KeyActorEnvelope, &env))
	assert.Contains(t, env.Domain.ClosedClaims, g3Key)
	assert.Contains(t, env.Domain.ClaimIssuances, g6Key, "the released generation-6 issuance fence must remain authoritative")
	assert.NotContains(t, env.Domain.LeaseKeys, g3Key)
	assert.Empty(t, env.Domain.Leases)
	assert.Empty(t, env.Domain.PendingQueue)
	assert.Nil(t, env.Domain.ActiveDrain)
	assert.Empty(t, g3Tasks.deads)

	getsBefore := len(g3Tasks.gets)
	now = now.Add(time.Second)
	require.NoError(t, g3Dispatcher.Step(ctx))
	assert.Equal(t, getsBefore, len(g3Tasks.gets),
		"the retired generation must never poll again even with the worker free")
	assert.Equal(t, 2, registryClient.attempts,
		"the retired generation must never compete for capacity again")
	assert.Empty(t, g3Workers.starts)
}

func TestStage15Server_DispatcherMismatchedSupersededVerdictDoesNotRetireTask(t *testing.T) {
	now := time.Date(2026, 6, 23, 4, 0, 0, 0, time.UTC)
	tasks := &fakeTaskClient{}
	tasks.getFn = func(_ context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
		resp := queuedTaskResponse(req.Generation)
		resp.Spec.Owner = model.OwnerRef{
			Namespace: "team-a", Kind: "sofa.node", ID: "run-shared", SubID: "node.shared",
		}
		return resp, nil
	}
	registryClient := &fakeRegistryClient{}
	registryClient.claimFn = func(_ context.Context, req *registry.ClaimSlotReq) (*registry.ClaimSlotResp, error) {
		return &registry.ClaimSlotResp{
			Granted:        false,
			LeaseKey:       req.LeaseKey,
			OwnerNamespace: "team-b",
			OwnerKind:      req.OwnerKind,
			RunID:          req.RunID,
			NodeAddr:       req.NodeAddr,
			Superseded:     true,
			Reason:         "sibling owner superseded verdict",
		}, nil
	}
	dispatcher := newPendingClaimDispatcher(t, &now, registryClient, tasks)

	require.NoError(t, dispatcher.Step(context.Background()))
	require.Len(t, registryClient.claims, 1)
	require.Len(t, tasks.clears, 1)
	require.Equal(t, "t1|g1|a0|c1", tasks.clears[0].LeaseKey)

	now = now.Add(time.Second)
	require.NoError(t, dispatcher.Step(context.Background()))
	assert.Len(t, registryClient.claims, 2,
		"a Superseded verdict from a sibling owner must not retire this tracked task")
	assert.Equal(t, "t1|g1|a0|c2", registryClient.claims[1].LeaseKey)
	assert.Len(t, tasks.gets, 2, "the tracked task must keep polling after a mismatched verdict")
}
