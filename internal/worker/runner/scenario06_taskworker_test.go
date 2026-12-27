package runner_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sync"
	"testing"
	"time"

	runner "github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/blob"
	harnessruntime "github.com/lonegunmanb/sofa/nib/harness/runtime"
	"github.com/lonegunmanb/sofa/nib/model"
	nibworker "github.com/lonegunmanb/sofa/nib/worker"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
	"github.com/stretchr/testify/require"
)

const (
	matrixScenario6RedactionSecret = "log-redaction-sentinel-0123456789ABCDEF"
	matrixScenario6ProcessID       = "proc-matrix-log"
)

type matrixLogRegistry struct{}

func (*matrixLogRegistry) RegisterProcess(context.Context, *registry.RegisterProcessReq) (*registry.RegisterProcessResp, error) {
	return &registry.RegisterProcessResp{Registered: true, Status: registry.StatusHealthy, HeartbeatIntervalMs: 1000}, nil
}

func (*matrixLogRegistry) Heartbeat(context.Context, *registry.HeartbeatReq) (*registry.HeartbeatResp, error) {
	return &registry.HeartbeatResp{Status: registry.StatusHealthy}, nil
}

func (*matrixLogRegistry) ReportSuspect(context.Context, *registry.ReportSuspectReq) (*registry.ReportSuspectResp, error) {
	return &registry.ReportSuspectResp{Status: registry.StatusSuspect}, nil
}

type matrixLogTasks struct {
	mu        sync.Mutex
	completed *task.CompleteTaskReq
	done      chan struct{}
	once      sync.Once
}

func newMatrixLogTasks() *matrixLogTasks {
	return &matrixLogTasks{done: make(chan struct{})}
}

func (*matrixLogTasks) BindLease(_ context.Context, req *task.BindLeaseReq) (*task.BindLeaseResp, error) {
	return &task.BindLeaseResp{Accepted: true, Attempt: req.Attempt}, nil
}

func (*matrixLogTasks) StartExecution(context.Context, *task.StartExecutionReq) (*task.StartExecutionResp, error) {
	return &task.StartExecutionResp{Accepted: true, Status: model.TaskStatusRunning}, nil
}

func (*matrixLogTasks) Checkpoint(context.Context, *task.CheckpointReq) (*task.CheckpointResp, error) {
	return &task.CheckpointResp{Accepted: true}, nil
}

func (t *matrixLogTasks) CompleteTask(_ context.Context, req *task.CompleteTaskReq) (*task.CompleteTaskResp, error) {
	t.mu.Lock()
	t.completed = req
	t.mu.Unlock()
	t.once.Do(func() { close(t.done) })
	return &task.CompleteTaskResp{Accepted: true, Terminal: true}, nil
}

func (*matrixLogTasks) WaitForHuman(context.Context, *task.WaitForHumanReq) (*task.WaitForHumanResp, error) {
	return &task.WaitForHumanResp{Accepted: false, Status: model.TaskStatusRunning}, nil
}

func (*matrixLogTasks) SubmitDecision(context.Context, *task.SubmitDecisionReq) (*task.SubmitDecisionResp, error) {
	return &task.SubmitDecisionResp{Accepted: false}, nil
}

func (*matrixLogTasks) GetTask(context.Context, *task.GetTaskReq) (*task.GetTaskResp, error) {
	return &task.GetTaskResp{Found: true, Status: model.TaskStatusRunning}, nil
}

func (t *matrixLogTasks) await(tb *testing.T) *task.CompleteTaskReq {
	tb.Helper()
	select {
	case <-t.done:
	case <-time.After(60 * time.Second):
		tb.Fatal("task worker did not complete the scenario-6 assignment")
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	require.NotNil(tb, t.completed)
	return t.completed
}

func matrixScenario06TaskWorkerRequest(t *testing.T, req runner.NodeExecutionRequest) nibworker.StartTaskReq {
	t.Helper()
	const taskID = "task-matrix-log"
	const ownerID = "run-matrix-log"
	base := executor.AssignedTask{
		TaskID:     taskID,
		Generation: 1,
		Attempt:    1,
		LeaseID:    "lease-matrix-log",
		Spec: model.TaskSpec{
			TaskID:     taskID,
			Executor:   runner.SofaWorkerExecutorName,
			Generation: 1,
		},
	}
	payload := runner.NewSofaWorkerTaskPayload(base, req)
	raw, err := runner.EncodeSofaWorkerTaskPayload(payload)
	require.NoError(t, err)
	base.Spec.Owner = model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: ownerID}
	base.Spec.Payload = raw
	base.Spec.SecretRefs = []model.SecretRef{{
		Name: "log-redact", Source: "SOFA_LOG_REDACT", Scope: model.SecretScopeRedactOnly,
	}}
	return nibworker.StartTaskReq{
		TaskID:     taskID,
		Spec:       base.Spec,
		Generation: 1,
		Attempt:    1,
		LeaseID:    "lease-matrix-log",
		LeaseKey:   "claim-lease-matrix-log",
		ProcessID:  matrixScenario6ProcessID,
	}
}

func matrixExecuteScenario06ThroughTaskWorker(
	t *testing.T,
	ctx context.Context,
	store blob.Store,
	template, baseSHA string,
	opener *matrixOpener,
	req runner.NodeExecutionRequest,
) {
	t.Helper()
	cp, err := runner.NewLocalNodeControlPlane(runner.LocalNodeControlPlaneOptions{InitialEpoch: 1})
	require.NoError(t, err)
	fakeGit := newFakeGitAdapter(baseSHA)
	fakeGit.nextCommitSHAs = []string{shaCkpt1}
	fakeGit.onPrepare = func(destDir string) { matrixPrepareRepoAt(t, destDir, template) }
	launcher := &scriptedSessionLauncher{openers: []func(string, runner.SessionLaunchRequest) harnessruntime.Opener{
		func(string, runner.SessionLaunchRequest) harnessruntime.Opener { return opener },
	}}
	exec := &runner.SofaWorkerExecutor{
		BlobStore:       store,
		ControlPlane:    cp,
		GitAdapter:      &hostFakeGitAdapter{fakeGitAdapter: fakeGit},
		SandboxEngine:   &mockSandboxEngine{},
		SessionLauncher: launcher,
	}
	registryExec := executor.NewBuiltinExecutor()
	require.NoError(t, registryExec.Register(runner.SofaWorkerExecutorName, exec))
	tasks := newMatrixLogTasks()
	resolver := secrets.NewHostResolver(secrets.HostResolverOptions{
		LookupEnv: func(key string) (string, bool) {
			if key == "SOFA_LOG_REDACT" {
				return matrixScenario6RedactionSecret, true
			}
			return "", false
		},
	})
	workerOpts := nibworker.Options{
		ProcessID:      matrixScenario6ProcessID,
		AppID:          "sofa-worker-" + matrixScenario6ProcessID,
		Executors:      registryExec,
		Capacity:       nibworker.Capacity{MaxConcurrency: 1, Arch: runtime.GOOS + "/" + runtime.GOARCH},
		Registry:       &matrixLogRegistry{},
		Tasks:          tasks,
		BlobStore:      store,
		SecretResolver: resolver,
	}
	runner.ApplySofaWorkerOptions(&workerOpts, nil)
	worker, err := nibworker.NewTaskWorker(workerOpts)
	require.NoError(t, err)
	t.Cleanup(worker.Stop)

	startReq := matrixScenario06TaskWorkerRequest(t, req)
	body, err := json.Marshal(startReq)
	require.NoError(t, err)
	httpReq := httptest.NewRequest(http.MethodPost, "/start_task", bytes.NewReader(body))
	httpReq.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	worker.Handler().ServeHTTP(rec, httpReq)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	completed := tasks.await(t)
	require.Equal(t, model.TaskStatusSucceeded, completed.Status, completed.ErrorMessage)
}
