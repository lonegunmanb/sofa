package run_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/legacy/node"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	taskdomain "github.com/lonegunmanb/sofa/nib/actor/task/domain"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/redact"
	"github.com/lonegunmanb/sofa/nib/worker"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
)

func (s *domainTaskStore) Checkpoint(_ context.Context, req *task.CheckpointReq) (*task.CheckpointResp, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.states[req.TaskID]
	_, resp := taskdomain.Checkpoint(&state, req, s.now())
	s.states[req.TaskID] = state
	return resp, nil
}

func (s *domainTaskStore) CompleteTask(_ context.Context, req *task.CompleteTaskReq) (*task.CompleteTaskResp, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.states[req.TaskID]
	_, resp, err := taskdomain.Complete(&state, req, s.now())
	s.states[req.TaskID] = state
	return resp, err
}

type recordingWorkerTaskClient struct {
	store     *domainTaskStore
	mu        sync.Mutex
	completes []*task.CompleteTaskReq
}

func (c *recordingWorkerTaskClient) BindLease(ctx context.Context, req *task.BindLeaseReq) (*task.BindLeaseResp, error) {
	return c.store.BindLease(ctx, req)
}

func (c *recordingWorkerTaskClient) StartExecution(ctx context.Context, req *task.StartExecutionReq) (*task.StartExecutionResp, error) {
	return c.store.StartExecution(ctx, req)
}

func (c *recordingWorkerTaskClient) Checkpoint(ctx context.Context, req *task.CheckpointReq) (*task.CheckpointResp, error) {
	return c.store.Checkpoint(ctx, req)
}

func (c *recordingWorkerTaskClient) CompleteTask(ctx context.Context, req *task.CompleteTaskReq) (*task.CompleteTaskResp, error) {
	stored := *req
	c.mu.Lock()
	c.completes = append(c.completes, &stored)
	c.mu.Unlock()
	return c.store.CompleteTask(ctx, req)
}

func (c *recordingWorkerTaskClient) WaitForHuman(context.Context, *task.WaitForHumanReq) (*task.WaitForHumanResp, error) {
	return &task.WaitForHumanResp{Accepted: true}, nil
}

func (c *recordingWorkerTaskClient) SubmitDecision(ctx context.Context, req *task.SubmitDecisionReq) (*task.SubmitDecisionResp, error) {
	return c.store.SubmitDecision(ctx, req)
}

func (c *recordingWorkerTaskClient) GetTask(ctx context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
	return c.store.GetTask(ctx, req)
}

func (c *recordingWorkerTaskClient) completeSnapshot() []*task.CompleteTaskReq {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]*task.CompleteTaskReq(nil), c.completes...)
}

type noopWorkerRegistry struct{}

func (noopWorkerRegistry) RegisterProcess(context.Context, *registry.RegisterProcessReq) (*registry.RegisterProcessResp, error) {
	return &registry.RegisterProcessResp{Registered: true, Status: registry.StatusHealthy}, nil
}

func (noopWorkerRegistry) Heartbeat(context.Context, *registry.HeartbeatReq) (*registry.HeartbeatResp, error) {
	return &registry.HeartbeatResp{Status: registry.StatusHealthy}, nil
}

func (noopWorkerRegistry) ReportSuspect(context.Context, *registry.ReportSuspectReq) (*registry.ReportSuspectResp, error) {
	return &registry.ReportSuspectResp{Status: registry.StatusSuspect}, nil
}

type failingWorkerExecutor struct {
	rawSecret string
}

func (f failingWorkerExecutor) Execute(context.Context, executor.AssignedTask, executor.Runtime) (executor.Outcome, error) {
	message := "provider gateway failure: " + f.rawSecret + " at stage 3"
	return executor.Outcome{
		Status:        model.TaskStatusFailed,
		OutcomeDigest: "digest-" + f.rawSecret,
		ErrorMessage:  message,
		FinishedAt:    time.Now().UTC(),
	}, errors.New("wrapped worker failure: " + f.rawSecret)
}

func TestRealNibWorkerFailureSurfacesScrubbedRootCauseAcrossActorBoundary(t *testing.T) {
	const (
		runID     = "run-real-nib-failure"
		rawSecret = "redact-only-e2e-secret-0123456789"
	)
	srv := newRealNibTestServer(t)
	h := newRealNibRunHarness(t, runID, srv)
	startRealNibPlan(t, h, realNibSimplePlan)

	submits, _ := srv.store.submitsCopy()
	require.Len(t, submits, 1)
	submit := submits[0]
	payload, err := runner.DecodeSofaWorkerTaskPayload(submit.Spec.Payload)
	require.NoError(t, err)
	require.Equal(t, "worker.w1", payload.NodeAddr)
	assert.NotContains(t, string(submit.Spec.Payload), rawSecret)

	const (
		leaseID  = "lease-real-nib-failure"
		leaseKey = "lease-key-real-nib-failure"
	)
	bindResp, err := srv.store.BindLease(context.Background(), &task.BindLeaseReq{
		TaskID: submit.Spec.TaskID, Generation: submit.Spec.Generation,
		LeaseID: leaseID, LeaseKey: leaseKey,
	})
	require.NoError(t, err)
	require.True(t, bindResp.Accepted, bindResp.Reason)
	require.Equal(t, uint64(1), bindResp.Attempt)

	resolver := secrets.NewHostResolver(secrets.HostResolverOptions{
		LookupEnv: func(key string) (string, bool) {
			if key == "SOFA_REDACT_KEY" {
				return rawSecret, true
			}
			return "", false
		},
	})
	taskClient := &recordingWorkerTaskClient{store: srv.store}
	builtin := executor.NewBuiltinExecutor()
	require.NoError(t, builtin.Register(submit.Spec.Executor, failingWorkerExecutor{rawSecret: rawSecret}))
	taskWorker, err := worker.NewTaskWorker(worker.Options{
		ProcessID:      "proc-real-nib-failure",
		AppID:          "worker-real-nib-failure",
		Executors:      builtin,
		Capacity:       worker.Capacity{MaxConcurrency: 1},
		Registry:       noopWorkerRegistry{},
		Tasks:          taskClient,
		SecretResolver: resolver,
	})
	require.NoError(t, err)

	spec := submit.Spec
	spec.SecretRefs = []model.SecretRef{{
		Name: "audit", Scope: model.SecretScopeRedactOnly, Source: "SOFA_REDACT_KEY",
	}}
	startReq := worker.StartTaskReq{
		TaskID: spec.TaskID, Spec: spec, Generation: spec.Generation,
		Attempt: bindResp.Attempt, LeaseID: leaseID, LeaseKey: leaseKey,
		ProcessID: "proc-real-nib-failure",
	}
	rawStartReq, err := json.Marshal(startReq)
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/start_task", bytes.NewReader(rawStartReq))
	rec := httptest.NewRecorder()
	taskWorker.Handler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var snapshot task.GetTaskResp
	require.Eventually(t, func() bool {
		snapshot = srv.store.snapshot(spec.TaskID)
		return snapshot.Status == model.TaskStatusFailed && snapshot.Terminal != nil
	}, 2*time.Second, 10*time.Millisecond)

	completes := taskClient.completeSnapshot()
	require.Len(t, completes, 1)
	assert.Equal(t, model.TaskStatusFailed, completes[0].Status)
	assert.True(t, utf8.ValidString(completes[0].ErrorMessage))
	assert.LessOrEqual(t, len(completes[0].ErrorMessage), task.MaxErrorMessageBytes)
	assert.Contains(t, completes[0].ErrorMessage, "provider gateway failure:")
	assert.Contains(t, completes[0].ErrorMessage, redact.Placeholder)
	assert.NotContains(t, completes[0].ErrorMessage, rawSecret)
	assert.NotContains(t, completes[0].OutcomeDigest, rawSecret)

	receipt := snapshot.Terminal
	require.NotNil(t, receipt)
	assert.True(t, utf8.ValidString(receipt.ErrorMessage))
	assert.LessOrEqual(t, len(receipt.ErrorMessage), task.MaxErrorMessageBytes)
	assert.Contains(t, receipt.ErrorMessage, "provider gateway failure:")
	assert.Contains(t, receipt.ErrorMessage, redact.Placeholder)
	assert.NotContains(t, receipt.ErrorMessage, rawSecret)
	assert.NotEqual(t, "nib task failed", receipt.ErrorMessage)

	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "adopt_worker_failure"})
	require.NoError(t, err)

	nodeState := qcNodeSummary(t, h, "worker.w1")
	assert.Equal(t, node.StatusFailed, nodeState.Status)
	assert.Contains(t, nodeState.ErrorMessage, "provider gateway failure:")
	assert.Contains(t, nodeState.ErrorMessage, redact.Placeholder)
	assert.True(t, utf8.ValidString(nodeState.ErrorMessage))
	assert.NotContains(t, nodeState.ErrorMessage, rawSecret)
	assert.NotContains(t, nodeState.ErrorMessage, "nib task failed")

	runState, err := h.runClient.GetRunState(h.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusFailed, runState.Status)
	assert.Contains(t, runState.ErrorMessage, "provider gateway failure:")
	assert.Contains(t, runState.ErrorMessage, redact.Placeholder)
	assert.NotContains(t, runState.ErrorMessage, rawSecret)
	assert.NotEqual(t, "nib task failed", runState.ErrorMessage)
}

func TestRealNibWorkerShortSecretFailureIsScrubbedAcrossActorBoundary(t *testing.T) {
	const (
		runID       = "run-real-nib-short-secret-failure"
		shortSecret = "q9z"
	)
	var logBuf bytes.Buffer
	previousLogs := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelError})))
	t.Cleanup(func() { slog.SetDefault(previousLogs) })

	srv := newRealNibTestServer(t)
	h := newRealNibRunHarness(t, runID, srv)
	startRealNibPlan(t, h, realNibSimplePlan)

	submits, _ := srv.store.submitsCopy()
	require.Len(t, submits, 1)
	submit := submits[0]
	assert.NotContains(t, string(submit.Spec.Payload), shortSecret,
		"secret values must stay out of the serialized task payload")

	const (
		leaseID  = "lease-real-nib-short-failure"
		leaseKey = "lease-key-real-nib-short-failure"
	)
	bindResp, err := srv.store.BindLease(context.Background(), &task.BindLeaseReq{
		TaskID: submit.Spec.TaskID, Generation: submit.Spec.Generation,
		LeaseID: leaseID, LeaseKey: leaseKey,
	})
	require.NoError(t, err)
	require.True(t, bindResp.Accepted, bindResp.Reason)

	resolver := secrets.NewHostResolver(secrets.HostResolverOptions{
		LookupEnv: func(key string) (string, bool) {
			if key == "SOFA_SHORT_HARNESS" {
				return shortSecret, true
			}
			return "", false
		},
	})
	taskClient := &recordingWorkerTaskClient{store: srv.store}
	builtin := executor.NewBuiltinExecutor()
	require.NoError(t, builtin.Register(submit.Spec.Executor, failingWorkerExecutor{rawSecret: shortSecret}))
	taskWorker, err := worker.NewTaskWorker(worker.Options{
		ProcessID:      "proc-real-nib-short-failure",
		AppID:          "worker-real-nib-short-failure",
		Executors:      builtin,
		Capacity:       worker.Capacity{MaxConcurrency: 1},
		Registry:       noopWorkerRegistry{},
		Tasks:          taskClient,
		SecretResolver: resolver,
	})
	require.NoError(t, err)

	spec := submit.Spec
	spec.SecretRefs = []model.SecretRef{{
		Name: "harness", Scope: model.SecretScopeHarnessEnv, Source: "SOFA_SHORT_HARNESS",
	}}
	startReq := worker.StartTaskReq{
		TaskID: spec.TaskID, Spec: spec, Generation: spec.Generation,
		Attempt: bindResp.Attempt, LeaseID: leaseID, LeaseKey: leaseKey,
		ProcessID: "proc-real-nib-short-failure",
	}
	rawStartReq, err := json.Marshal(startReq)
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/start_task", bytes.NewReader(rawStartReq))
	rec := httptest.NewRecorder()
	taskWorker.Handler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var snapshot task.GetTaskResp
	require.Eventually(t, func() bool {
		snapshot = srv.store.snapshot(spec.TaskID)
		return snapshot.Status == model.TaskStatusFailed && snapshot.Terminal != nil
	}, 2*time.Second, 10*time.Millisecond)

	completes := taskClient.completeSnapshot()
	require.Len(t, completes, 1)
	assert.Equal(t, model.TaskStatusFailed, completes[0].Status)
	assert.Contains(t, completes[0].ErrorMessage, "provider gateway failure:")
	assert.Contains(t, completes[0].ErrorMessage, redact.Placeholder)
	assert.NotContains(t, completes[0].ErrorMessage, shortSecret)
	assert.NotContains(t, completes[0].OutcomeDigest, shortSecret)

	receipt := snapshot.Terminal
	require.NotNil(t, receipt)
	assert.Contains(t, receipt.ErrorMessage, "provider gateway failure:")
	assert.Contains(t, receipt.ErrorMessage, redact.Placeholder)
	assert.NotContains(t, receipt.ErrorMessage, shortSecret)
	assert.NotContains(t, receipt.OutcomeDigest, shortSecret)

	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "adopt_short_worker_failure"})
	require.NoError(t, err)

	nodeState := qcNodeSummary(t, h, "worker.w1")
	assert.Equal(t, node.StatusFailed, nodeState.Status)
	assert.Contains(t, nodeState.ErrorMessage, "provider gateway failure:")
	assert.NotContains(t, nodeState.ErrorMessage, shortSecret)

	runState, err := h.runClient.GetRunState(h.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusFailed, runState.Status)
	assert.Contains(t, runState.ErrorMessage, "provider gateway failure:")
	assert.NotContains(t, runState.ErrorMessage, shortSecret)
	assert.NotContains(t, logBuf.String(), shortSecret,
		"the raw short secret must never reach the worker failure log")
}
