package run_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	daprclient "github.com/dapr/go-sdk/client"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	taskdomain "github.com/lonegunmanb/sofa/nib/actor/task/domain"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const qc009DynamicWorkerPlan = `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

dynamic_worker "checks" {
  workers = [
    for item_key in toset(["a"]) : {
      name          = item_key
      upstream      = source.project
      model         = "gpt-5"
      system_prompt = "Check ${item_key}"
      prompt        = "Run ${item_key}"
    }
  ]
}
`

const qc009SerializedWorkerPlan = `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

serialized_worker "impl" {
  upstream = source.project
  workers = [
    for slice in ["slice-0"] : {
      name          = slice
      model         = "gpt-5"
      system_prompt = "Do ${slice}"
    }
  ]
}
`

func (s *domainTaskStore) answerAndAutoResume(
	t *testing.T,
	taskID string,
	generation uint64,
	decisionID string,
	controlVersion uint64,
) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.states[taskID]
	_, submitResp := taskdomain.SubmitDecision(&state, &task.SubmitDecisionReq{
		TaskID:     taskID,
		Generation: generation,
		DecisionID: decisionID,
		Answer:     json.RawMessage(`{"decision":"approve"}`),
		AnsweredAt: s.now(),
	}, s.now())
	require.True(t, submitResp.Accepted, submitResp.Reason)
	_, resumeResp := taskdomain.Resume(&state, &task.ResumeTaskReq{
		TaskID:         taskID,
		Generation:     generation,
		ControlVersion: controlVersion,
		DecisionID:     decisionID,
		ResumedAt:      s.now(),
	}, s.now())
	require.True(t, resumeResp.Accepted, resumeResp.Reason)
	s.states[taskID] = state
}

func (s *domainTaskStore) cancelsCopy() []task.CancelTaskReq {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]task.CancelTaskReq(nil), s.cancels...)
}

func awaitRealNibSubmits(t *testing.T, h *runHarness, store *domainTaskStore, want int) ([]task.SubmitTaskReq, []task.SubmitTaskResp) {
	t.Helper()
	require.Eventually(t, func() bool {
		reqs, _ := store.submitsCopy()
		if len(reqs) >= want {
			return true
		}
		_, err := h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "qc009_progress"})
		require.NoError(t, err)
		reqs, _ = store.submitsCopy()
		return len(reqs) >= want
	}, 5*time.Second, 2*time.Millisecond)
	return store.submitsCopy()
}

// TestIssue166ParentRerunChildGenerationFloor covers QC-009: rerunning a dynamic or serialized
// parent cancels a parked child task and re-expands the unchanged key. The replacement child
// must advance past the canceled deterministic nib task ID instead of colliding with the
// terminal CANCELED task.
func TestIssue166ParentRerunChildGenerationFloor(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		plan   string
		parent string
	}{
		{name: "dynamic_worker", plan: qc009DynamicWorkerPlan, parent: "dynamic_worker.checks"},
		{name: "serialized_worker", plan: qc009SerializedWorkerPlan, parent: "serialized_worker.impl"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := newRealNibTestServer(t)
			h := newRealNibRunHarness(t, "run-qc009-"+tc.name, srv)
			startRealNibPlan(t, h, tc.plan)

			_, resps := awaitRealNibSubmits(t, h, srv.store, 1)
			firstResp := resps[0]
			require.True(t, firstResp.Accepted, firstResp.Reason)
			firstID := firstResp.TaskID
			require.NotEmpty(t, firstID)
			firstSnap := srv.store.snapshot(firstID)
			require.True(t, firstSnap.Found)
			firstGen := firstSnap.Generation
			require.NotZero(t, firstGen)

			waitResp, err := srv.store.WaitHuman(context.Background(), &task.WaitHumanReq{
				TaskID:     firstID,
				Generation: firstGen,
				DecisionID: "qc009-child-card-1",
			})
			require.NoError(t, err)
			require.True(t, waitResp.Accepted, waitResp.Reason)

			rerunResp, err := h.runActor.RerunNode(h.ctx, &run.RerunNodeReq{
				NodeAddr: tc.parent,
				Reason:   "qc009 unchanged-key parent rerun",
			})
			require.NoError(t, err)
			require.True(t, rerunResp.Accepted, rerunResp.ErrorMessage)

			reqs, resps := awaitRealNibSubmits(t, h, srv.store, 2)
			require.GreaterOrEqual(t, len(reqs), 2)
			secondResp := resps[1]
			require.NotEmpty(t, secondResp.TaskID)
			assert.NotEqual(t, firstID, secondResp.TaskID,
				"re-expanded child must not reuse the canceled deterministic task ID")
			secondSnap := srv.store.snapshot(secondResp.TaskID)
			require.True(t, secondSnap.Found)
			assert.Equal(t, firstGen+1, secondSnap.Generation,
				"re-expanded child must advance past the superseded generation")
			assert.Equal(t, model.TaskStatusQueued, secondSnap.Status,
				"replacement child must start fresh work, not return the canceled duplicate")

			oldSnap := srv.store.snapshot(firstID)
			assert.Equal(t, model.TaskStatusCanceled, oldSnap.Status,
				"superseded child task must be canceled")
		})
	}
}

// TestIssue166RerunCancelDerivesFreshControlVersion covers QC-010: a normal decision
// auto-resume advances nib's authoritative AppliedControlVersion without updating RunActor's
// persisted control version. A later durable rerun must derive its cancel version from the
// authoritative nib task state so reconcile does not stall forever on HTTP 409.
func TestIssue166RerunCancelDerivesFreshControlVersion(t *testing.T) {
	t.Parallel()
	srv := newRealNibTestServer(t)
	runID := "run-qc010-decision-auto-resume-rerun"
	pub := &relayAsyncPublisher{}
	disp := &captureTaskDispatcher{autoAnchor: true, holdWorkPromotions: true}
	h := newRunHarnessTunedWithDeps(t, runID, nil, func(opts *run.RunOptions) {
		opts.NodeController = nil
		opts.ClientProvider = func() daprclient.Client { return nil }
		opts.NibClient = nibclient.New(srv.ts.URL, "")
		opts.RelayPublisher = pub
		opts.TaskDispatcher = disp
	})
	disp.invoker = &run.LocalRunCallbackInvoker{Actor: h.runActor}
	key, sha := storeRealNibPlan(t, h, realNibSimplePlan)
	_, err := h.runClient.StartRun(h.ctx, &run.StartRunReq{
		RunID:       runID,
		Namespace:   "dev",
		PlanBlobKey: key,
		PlanSHA256:  sha,
	})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		h.pumpAsync(t, "qc010_start")
		reqs, _ := srv.store.submitsCopy()
		return len(reqs) > 0
	}, 10*time.Second, 2*time.Millisecond, "worker.w1 must be submitted through nib")

	_, resps := srv.store.submitsCopy()
	firstID := resps[0].TaskID
	require.NotEmpty(t, firstID)
	firstSnap := srv.store.snapshot(firstID)
	require.Equal(t, uint64(0), firstSnap.ControlVersion)
	gen := firstSnap.Generation

	waitResp, err := srv.store.WaitHuman(context.Background(), &task.WaitHumanReq{
		TaskID:     firstID,
		Generation: gen,
		DecisionID: "qc010-card-1",
	})
	require.NoError(t, err)
	require.True(t, waitResp.Accepted, waitResp.Reason)
	srv.store.answerAndAutoResume(t, firstID, gen, "qc010-card-1", 1)

	waitResp2, err := srv.store.WaitHuman(context.Background(), &task.WaitHumanReq{
		TaskID:     firstID,
		Generation: gen,
		DecisionID: "qc010-card-2",
	})
	require.NoError(t, err)
	require.True(t, waitResp2.Accepted, waitResp2.Reason)
	parked := srv.store.snapshot(firstID)
	require.Equal(t, uint64(1), parked.ControlVersion,
		"decision auto-resume advances the authoritative applied control version")
	require.Equal(t, model.TaskStatusWaitingHuman, parked.Status)

	rerunResp, err := h.runActor.RerunNode(h.ctx, &run.RerunNodeReq{
		NodeAddr: "worker.w1",
		Reason:   "qc010 rerun after decision auto-resume",
	})
	require.NoError(t, err)
	require.True(t, rerunResp.Accepted, rerunResp.ErrorMessage)

	require.Eventually(t, func() bool {
		h.pumpAsync(t, "qc010_rerun")
		reqs, _ := srv.store.submitsCopy()
		return len(reqs) >= 2
	}, 10*time.Second, 2*time.Millisecond,
		"reconcile must derive a fresh cancel control version and redispatch")

	cancels := srv.store.cancelsCopy()
	require.NotEmpty(t, cancels)
	assert.Equal(t, firstID, cancels[0].TaskID)
	assert.Equal(t, gen, cancels[0].Generation)
	assert.Equal(t, uint64(2), cancels[0].ControlVersion,
		"cancel must derive from the authoritative applied control version")
	assert.Equal(t, model.TaskStatusCanceled, srv.store.snapshot(firstID).Status)

	_, resps = srv.store.submitsCopy()
	secondID := resps[len(resps)-1].TaskID
	require.NotEmpty(t, secondID)
	assert.NotEqual(t, firstID, secondID, "rerun must dispatch a fresh task identity")
	secondSnap := srv.store.snapshot(secondID)
	require.True(t, secondSnap.Found)
	assert.Equal(t, model.TaskStatusQueued, secondSnap.Status)
	assert.Greater(t, secondSnap.Generation, gen)
}
