package server

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/checkpoint"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/blob"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/sched"
	nibserver "github.com/lonegunmanb/sofa/nib/server"
	nibworker "github.com/lonegunmanb/sofa/nib/worker"
)

const uiParityToken = "ui-contract-parity-token"

const (
	uiRunID    = "run-1"
	uiNodeAddr = "worker.a"
	uiTaskID   = "task-1"
)

// uiTaskClient is a stateful nib/server.TaskClient fixture that validates the same decision and
// resume fences as nib/actor/task/domain/control.go.
type uiTaskClient struct {
	mu          sync.Mutex
	tasks       map[string]task.GetTaskResp
	resumeCalls []task.ResumeTaskReq
	decisionReq []task.SubmitDecisionReq
}

func newUITaskClient() *uiTaskClient {
	return &uiTaskClient{tasks: map[string]task.GetTaskResp{}}
}

func (c *uiTaskClient) set(snapshot task.GetTaskResp) {
	c.setForTask(uiTaskID, snapshot)
}

func (c *uiTaskClient) setForTask(taskID string, snapshot task.GetTaskResp) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.tasks[nibTestTaskKey(taskID, snapshot.Generation)] = snapshot
}

func (c *uiTaskClient) removeForTask(taskID string, generation uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.tasks, nibTestTaskKey(taskID, generation))
}

func (c *uiTaskClient) update(taskID string, generation uint64, fn func(*task.GetTaskResp)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	resp, ok := c.tasks[nibTestTaskKey(taskID, generation)]
	if !ok {
		return
	}
	fn(&resp)
	c.tasks[nibTestTaskKey(taskID, generation)] = resp
}

func (c *uiTaskClient) SubmitTask(context.Context, *task.SubmitTaskReq) (*task.SubmitTaskResp, error) {
	return &task.SubmitTaskResp{Accepted: true}, nil
}

func (c *uiTaskClient) GetTask(_ context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	resp, ok := c.tasks[nibTestTaskKey(req.TaskID, req.Generation)]
	if !ok && req.Generation == 0 {
		for _, candidate := range c.tasks {
			if candidate.Generation > resp.Generation {
				resp, ok = candidate, true
			}
		}
	}
	if !ok {
		return &task.GetTaskResp{Found: false}, nil
	}
	resp.Found = true
	return &resp, nil
}

func (c *uiTaskClient) PauseTask(context.Context, *task.PauseTaskReq) (*task.PauseTaskResp, error) {
	return &task.PauseTaskResp{Accepted: true, Status: model.TaskStatusPaused}, nil
}

func (c *uiTaskClient) ResumeTask(_ context.Context, req *task.ResumeTaskReq) (*task.ResumeTaskResp, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.resumeCalls = append(c.resumeCalls, *req)
	key := nibTestTaskKey(req.TaskID, req.Generation)
	resp, ok := c.tasks[key]
	if !ok {
		return &task.ResumeTaskResp{Accepted: false, Reason: "not found"}, nil
	}
	if req.ControlVersion <= resp.ControlVersion {
		return &task.ResumeTaskResp{Accepted: false, Status: resp.Status, Reason: "control version"}, nil
	}
	if req.DecisionID != "" && resp.PendingDecisionID != "" && req.DecisionID != resp.PendingDecisionID {
		return &task.ResumeTaskResp{Accepted: false, Status: resp.Status, Reason: "decision mismatch"}, nil
	}
	resp.Status = model.TaskStatusRunning
	resp.ControlVersion = req.ControlVersion
	resp.PendingDecisionID = ""
	c.tasks[key] = resp
	return &task.ResumeTaskResp{Accepted: true, Status: resp.Status}, nil
}

func (c *uiTaskClient) CancelTask(context.Context, *task.CancelTaskReq) (*task.CancelTaskResp, error) {
	return &task.CancelTaskResp{Accepted: true}, nil
}

func (c *uiTaskClient) AckTaskTerminal(context.Context, *task.AckTaskTerminalReq) (*task.AckTaskTerminalResp, error) {
	return &task.AckTaskTerminalResp{Accepted: true}, nil
}

func (c *uiTaskClient) SubmitDecision(_ context.Context, req *task.SubmitDecisionReq) (*task.SubmitDecisionResp, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.decisionReq = append(c.decisionReq, *req)
	key := nibTestTaskKey(req.TaskID, req.Generation)
	resp, ok := c.tasks[key]
	if !ok {
		return &task.SubmitDecisionResp{Accepted: false, Reason: "not found"}, nil
	}
	if resp.Status != model.TaskStatusWaitingHuman {
		return &task.SubmitDecisionResp{Accepted: false, Reason: "task is not waiting for human"}, nil
	}
	if resp.PendingDecisionID != "" && resp.PendingDecisionID != req.DecisionID {
		return &task.SubmitDecisionResp{Accepted: false, Reason: "decision mismatch"}, nil
	}
	resp.Status = model.TaskStatusDecisionAnswered
	resp.PendingDecisionID = req.DecisionID
	resp.DecisionAnswer = req.Answer
	c.tasks[key] = resp
	return &task.SubmitDecisionResp{Accepted: true}, nil
}

func (c *uiTaskClient) WaitHuman(_ context.Context, req *task.WaitHumanReq) (*task.WaitHumanResp, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	key := nibTestTaskKey(req.TaskID, req.Generation)
	resp, ok := c.tasks[key]
	if !ok {
		return &task.WaitHumanResp{Accepted: false, Reason: "not found"}, nil
	}
	resp.Status = model.TaskStatusWaitingHuman
	resp.PendingDecisionID = req.DecisionID
	c.tasks[key] = resp
	return &task.WaitHumanResp{Accepted: true, Status: resp.Status}, nil
}

func (c *uiTaskClient) WaitForHuman(_ context.Context, req *task.WaitForHumanReq) (*task.WaitForHumanResp, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	key := nibTestTaskKey(req.TaskID, req.Generation)
	resp, ok := c.tasks[key]
	if !ok {
		return &task.WaitForHumanResp{Accepted: false, Reason: "not found"}, nil
	}
	resp.Status = model.TaskStatusWaitingHuman
	c.tasks[key] = resp
	return &task.WaitForHumanResp{Accepted: true, Status: resp.Status}, nil
}

func (c *uiTaskClient) BindLease(context.Context, *task.BindLeaseReq) (*task.BindLeaseResp, error) {
	return &task.BindLeaseResp{}, nil
}

func (c *uiTaskClient) StartExecution(_ context.Context, req *task.StartExecutionReq) (*task.StartExecutionResp, error) {
	c.update(req.TaskID, req.Generation, func(resp *task.GetTaskResp) {
		resp.Status = model.TaskStatusRunning
		resp.Attempt = req.Attempt
		resp.LeaseID = req.LeaseID
	})
	return &task.StartExecutionResp{Accepted: true, Status: model.TaskStatusRunning}, nil
}

func (c *uiTaskClient) Checkpoint(context.Context, *task.CheckpointReq) (*task.CheckpointResp, error) {
	return &task.CheckpointResp{Accepted: true}, nil
}

func (c *uiTaskClient) CompleteTask(_ context.Context, req *task.CompleteTaskReq) (*task.CompleteTaskResp, error) {
	c.update(req.TaskID, req.Generation, func(resp *task.GetTaskResp) {
		resp.Status = model.TaskStatusSucceeded
	})
	return &task.CompleteTaskResp{Accepted: true, Terminal: true}, nil
}

func (c *uiTaskClient) RecordPendingClaim(context.Context, *task.RecordPendingClaimReq) (*task.RecordPendingClaimResp, error) {
	return &task.RecordPendingClaimResp{Accepted: true}, nil
}

func (c *uiTaskClient) ClearPendingClaim(context.Context, *task.ClearPendingClaimReq) (*task.ClearPendingClaimResp, error) {
	return &task.ClearPendingClaimResp{Accepted: true}, nil
}

func (c *uiTaskClient) WorkerDead(context.Context, string, *task.WorkerDeadReq) (*task.WorkerDeadResp, error) {
	return &task.WorkerDeadResp{}, nil
}

func (c *uiTaskClient) snapshot(taskID string, generation uint64) (task.GetTaskResp, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	resp, ok := c.tasks[nibTestTaskKey(taskID, generation)]
	return resp, ok
}

func (c *uiTaskClient) resumeRecords() []task.ResumeTaskReq {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]task.ResumeTaskReq(nil), c.resumeCalls...)
}

func (c *uiTaskClient) decisionRecords() []task.SubmitDecisionReq {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]task.SubmitDecisionReq(nil), c.decisionReq...)
}

// uiRegistryClient is a stateful nib/server.RegistryClient fixture.
type uiRegistryClient struct {
	mu       sync.Mutex
	snapshot *registry.ListProcessesResp
}

func (c *uiRegistryClient) ListProcesses(context.Context, *registry.ListProcessesReq) (*registry.ListProcessesResp, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.snapshot, nil
}

func (c *uiRegistryClient) setSnapshot(snapshot *registry.ListProcessesResp) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.snapshot = snapshot
}

func (c *uiRegistryClient) ClaimSlot(context.Context, *registry.ClaimSlotReq) (*registry.ClaimSlotResp, error) {
	return &registry.ClaimSlotResp{}, nil
}

func (c *uiRegistryClient) ReleaseSlot(context.Context, *registry.ReleaseSlotReq) (*registry.ReleaseSlotResp, error) {
	return &registry.ReleaseSlotResp{}, nil
}

func (c *uiRegistryClient) ReportSuspect(context.Context, *registry.ReportSuspectReq) (*registry.ReportSuspectResp, error) {
	return &registry.ReportSuspectResp{}, nil
}

func (c *uiRegistryClient) UpdateTaints(context.Context, *registry.UpdateTaintsReq) (*registry.UpdateTaintsResp, error) {
	return &registry.UpdateTaintsResp{}, nil
}

// uiParityBackend owns the control-plane RunActor projection and the worker sidecar state.
type uiParityBackend struct {
	issueBackend
	mu          sync.Mutex
	runActor    *run.RunActor
	runState    *run.GetRunStateResp
	sidecar     runner.SidecarGetResponse
	askRoutes   []uiSidecarRoute
	getRoutes   []uiSidecarRoute
	resetRoutes []uiSidecarRoute
	askWorkers  []string
	getWorkers  []string
	resetWorker []string
}

type uiSidecarRoute struct {
	RunID    string
	NodeAddr string
	Epoch    int64
}

func (b *uiParityBackend) GetRunState(ctx context.Context, runID string) (*run.GetRunStateResp, error) {
	var actor *run.RunActor
	func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		actor = b.runActor
	}()
	if actor != nil {
		return actor.GetRunState(ctx, &run.GetRunStateReq{})
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if runID != uiRunID || b.runState == nil {
		return nil, run.ErrRunNotFound
	}
	out := *b.runState
	out.Nodes = append([]run.NodeRunSummary(nil), b.runState.Nodes...)
	for i := range out.Nodes {
		out.Nodes[i].Artifacts = append([]artifact.PublishedArtifact(nil), out.Nodes[i].Artifacts...)
	}
	if b.runState.PublishedArtifacts != nil {
		out.PublishedArtifacts = make(map[string]artifact.PublishedArtifact, len(b.runState.PublishedArtifacts))
		for k, v := range b.runState.PublishedArtifacts {
			out.PublishedArtifacts[k] = v
		}
	}
	if b.runState.Outputs != nil {
		out.Outputs = make(map[string]run.EvaluatedOutput, len(b.runState.Outputs))
		for k, v := range b.runState.Outputs {
			out.Outputs[k] = v
		}
	}
	return &out, nil
}

func (b *uiParityBackend) GetNodeState(context.Context, string, string) (*run.GetNodeStateResp, error) {
	return nil, run.ErrNodeNotFound
}

func (b *uiParityBackend) ListDecisions(_ context.Context, runID string, _ *run.ListDecisionsReq) (*run.ListDecisionsResp, error) {
	return &run.ListDecisionsResp{RunID: runID}, nil
}

func (b *uiParityBackend) SidecarAsk(_ context.Context, workerAppID string, req runner.SidecarAskRequest) (runner.SidecarAskResponse, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.askWorkers = append(b.askWorkers, workerAppID)
	b.askRoutes = append(b.askRoutes, uiSidecarRoute{RunID: req.RunID, NodeAddr: req.NodeAddr, Epoch: req.Epoch})
	role := req.SessionRole
	if role == "" {
		role = "work"
	}
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	completed := now.Add(time.Second)
	b.sidecar = runner.SidecarGetResponse{
		Running: true, Supported: true, SessionID: "side-1", ActiveRole: role,
		Roles: []runner.SidecarSessionStatus{
			{SessionID: "sess-work", Role: "work", SupportsSessionFork: true, Active: role == "work"},
			{SessionID: "sess-qc", Role: "qc", SupportsSessionFork: true, Active: role == "qc"},
		},
		Turns: []runner.SidecarTurnRecord{{
			TurnID: "turn-1", SidecarSessionID: "side-1", SourceRole: role,
			SourceSessionID: "sess-" + role, Question: req.Question, Answer: "scripted sidecar answer",
			Status: "completed", StartedAt: now, CompletedAt: &completed,
		}},
	}
	return runner.SidecarAskResponse{TurnID: "turn-1", SidecarSessionID: "side-1", SourceRole: role, SourceSessionID: "sess-" + role}, nil
}

func (b *uiParityBackend) SidecarGet(_ context.Context, workerAppID string, req runner.SidecarGetRequest) (runner.SidecarGetResponse, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.getWorkers = append(b.getWorkers, workerAppID)
	b.getRoutes = append(b.getRoutes, uiSidecarRoute{RunID: req.RunID, NodeAddr: req.NodeAddr, Epoch: req.Epoch})
	out := b.sidecar
	if out.Roles == nil {
		out.Roles = []runner.SidecarSessionStatus{}
	}
	return out, nil
}

func (b *uiParityBackend) SidecarReset(_ context.Context, workerAppID string, req runner.SidecarResetRequest) (runner.SidecarResetResponse, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.resetWorker = append(b.resetWorker, workerAppID)
	b.resetRoutes = append(b.resetRoutes, uiSidecarRoute{RunID: req.RunID, NodeAddr: req.NodeAddr, Epoch: req.Epoch})
	closed := b.sidecar.Running || b.sidecar.SessionID != "" || len(b.sidecar.Turns) > 0 || len(b.sidecar.Roles) > 0
	b.sidecar = runner.SidecarGetResponse{Supported: true, Roles: []runner.SidecarSessionStatus{}}
	return runner.SidecarResetResponse{Closed: closed}, nil
}

// uiMarkNodeWaitingHuman models the owning worker parked on an unanswered decision card.
func uiMarkNodeWaitingHuman(h *uiContractHarness) {
	h.backend.mu.Lock()
	defer h.backend.mu.Unlock()
	if len(h.backend.runState.Nodes) > 0 {
		h.backend.runState.Nodes[0].Status = run.StatusWaitingHuman
	}
}

func (b *uiParityBackend) setRunNode(gen, attempt uint64, summaryStatus run.NodeStatus, runStatus run.RunStatus, errMsg string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.runState.Status = runStatus
	b.runState.Nodes[0].Status = summaryStatus
	b.runState.Nodes[0].Generation = gen
	b.runState.Nodes[0].CurrentEpoch = gen
	b.runState.Nodes[0].TaskID = uiTaskID
	b.runState.Nodes[0].ErrorMessage = errMsg
	b.runState.Nodes[0].CommitSHA = uiCommitSHA()
	b.runState.Nodes[0].WorkBranch = "run-1/worker.a"
}

func (b *uiParityBackend) setRunActor(actor *run.RunActor) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.runActor = actor
}

func (b *uiParityBackend) appendDependents(base string, addrs ...string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, addr := range addrs {
		b.runState.Nodes = append(b.runState.Nodes, run.NodeRunSummary{
			Address: addr, CanonicalAddress: addr, Kind: "worker", Status: run.StatusRunning,
			CurrentEpoch: 5, Generation: 5, TaskID: "task-" + strings.ReplaceAll(addr, ".", "-"),
			DependsOn: []string{base},
		})
	}
}

func (b *uiParityBackend) sidecarSnapshot() (runner.SidecarGetResponse, []uiSidecarRoute, []uiSidecarRoute, []uiSidecarRoute, []string, []string, []string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := b.sidecar
	return out, append([]uiSidecarRoute(nil), b.askRoutes...), append([]uiSidecarRoute(nil), b.getRoutes...),
		append([]uiSidecarRoute(nil), b.resetRoutes...), append([]string(nil), b.askWorkers...),
		append([]string(nil), b.getWorkers...), append([]string(nil), b.resetWorker...)
}

func uiCommitSHA() string { return strings.Repeat("a", 40) }

type uiWorkerHandlerInvoker struct {
	mu               sync.RWMutex
	handler          http.Handler
	failEnqueue      int
	enqueueAttempts  int
	enqueueFailures  int
	enqueueAccepted  int
	onEnqueueFailure func()
}

func (i *uiWorkerHandlerInvoker) setHandler(handler http.Handler) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.handler = handler
}

func (i *uiWorkerHandlerInvoker) setEnqueueFailure(n int) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.failEnqueue = n
}

func (i *uiWorkerHandlerInvoker) setEnqueueFailureHook(hook func()) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.onEnqueueFailure = hook
}

func (i *uiWorkerHandlerInvoker) beginEnqueue() (bool, func()) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.enqueueAttempts++
	if i.failEnqueue <= 0 {
		return false, nil
	}
	i.failEnqueue--
	i.enqueueFailures++
	return true, i.onEnqueueFailure
}

func (i *uiWorkerHandlerInvoker) recordEnqueueAccepted() {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.enqueueAccepted++
}

func (i *uiWorkerHandlerInvoker) enqueueStats() (attempts, failures, accepted int) {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.enqueueAttempts, i.enqueueFailures, i.enqueueAccepted
}

func (i *uiWorkerHandlerInvoker) invoke(ctx context.Context, path string, req, resp any) error {
	i.mu.RLock()
	handler := i.handler
	i.mu.RUnlock()
	if handler == nil {
		return fmt.Errorf("no worker handler registered for %s", path)
	}
	raw, err := json.Marshal(req)
	if err != nil {
		return err
	}
	innerCtx := context.WithValue(ctx, chi.RouteCtxKey, nil)
	httpReq := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw)).WithContext(innerCtx)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httpReq)
	if rec.Code < http.StatusOK || rec.Code >= http.StatusMultipleChoices {
		return fmt.Errorf("worker %s returned %d: %s", path, rec.Code, strings.TrimSpace(rec.Body.String()))
	}
	if resp == nil || rec.Body.Len() == 0 {
		return nil
	}
	return json.Unmarshal(rec.Body.Bytes(), resp)
}

func (i *uiWorkerHandlerInvoker) StartTask(ctx context.Context, _ string, req *nibworker.StartTaskReq) (*nibworker.StartTaskResp, error) {
	var resp nibworker.StartTaskResp
	if err := i.invoke(ctx, "/start_task", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (i *uiWorkerHandlerInvoker) PauseTask(ctx context.Context, _ string, req *nibworker.ControlTaskReq) (*nibworker.ControlTaskResp, error) {
	var resp nibworker.ControlTaskResp
	if err := i.invoke(ctx, "/pause_task", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (i *uiWorkerHandlerInvoker) AbortTask(ctx context.Context, _ string, req *nibworker.ControlTaskReq) (*nibworker.ControlTaskResp, error) {
	var resp nibworker.ControlTaskResp
	if err := i.invoke(ctx, "/abort_task", req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (i *uiWorkerHandlerInvoker) EnqueueDecision(ctx context.Context, _ string, req *nibworker.EnqueueDecisionReq) (*nibworker.EnqueueDecisionResp, error) {
	if fail, hook := i.beginEnqueue(); fail {
		if hook != nil {
			hook()
		}
		return nil, fmt.Errorf("injected transient enqueue_decision delivery failure")
	}
	var resp nibworker.EnqueueDecisionResp
	if err := i.invoke(ctx, "/enqueue_decision", req, &resp); err != nil {
		return nil, err
	}
	if resp.Accepted && resp.Found {
		i.recordEnqueueAccepted()
	}
	return &resp, nil
}

type uiContractHarness struct {
	nibSrv   *nibserver.Server
	nibURL   string
	client   *nibclient.Client
	srv      *Server
	baseURL  string
	backend  *uiParityBackend
	local    *uiBlobStore
	remote   *uiBlobStore
	store    *nibserver.MemoryDecisionStore
	tasks    *uiTaskClient
	registry *uiRegistryClient
	workers  *uiWorkerHandlerInvoker
	fixed    time.Time
}

func newUIParityHarness(t *testing.T) *uiContractHarness {
	t.Helper()
	fixed := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	local := newUIBlobStore()
	remote := newUIBlobStore()
	store := nibserver.NewMemoryDecisionStore(func() time.Time { return fixed })
	tasks := newUITaskClient()
	tasks.set(task.GetTaskResp{
		Found: true, Status: model.TaskStatusRunning, Generation: 5, Attempt: 1,
		LeaseID: "lease-1", ProcessID: "proc-1", AppID: "app-1", ControlVersion: 1,
	})
	reg := &uiRegistryClient{snapshot: uiRegistrySnapshot(fixed)}
	workers := &uiWorkerHandlerInvoker{}
	nibSrv, err := nibserver.New(nibserver.Config{
		PublicAddr: "127.0.0.1:0", InternalAddr: "127.0.0.1:0",
		APIToken: nibTestToken, BlobSigningKey: []byte("ui-contract-signing-key"),
		BlobStore: remote, Decisions: store, Tasks: tasks, Registry: reg,
		Workers: workers,
		Clock:   func() time.Time { return fixed },
	})
	require.NoError(t, err)
	nibTS := httptest.NewServer(nibSrv.PublicHandler())
	t.Cleanup(nibTS.Close)

	st := issueWorkerRunState(uiTaskID, 5, 5)
	st.CreatedAt, st.UpdatedAt = fixed, fixed
	st.Nodes[0].WorkBranch = "run-1/worker.a"
	st.Nodes[0].CommitSHA = uiCommitSHA()
	st.Outputs = map[string]run.EvaluatedOutput{
		"report": {Name: "report", ValueJSON: json.RawMessage(`"ui contract output"`), TypeJSON: json.RawMessage(`"string"`)},
	}
	backend := &uiParityBackend{runState: st, sidecar: runner.SidecarGetResponse{Supported: true, Roles: []runner.SidecarSessionStatus{}}}
	backend.issueBackend.runState = st
	backend.nodeStateErr = run.ErrNodeNotFound
	client := nibclient.New(nibTS.URL, nibTestToken)
	srv, err := New(Config{
		PublicAddr: "127.0.0.1:0", APIToken: uiParityToken,
		Backend: backend, BlobStore: local, NibClient: client,
		PreviewTicketTTL: 5 * time.Minute,
		Clock:            func() time.Time { return fixed },
	})
	require.NoError(t, err)
	require.NoError(t, srv.StartPublic(context.Background()))
	t.Cleanup(func() { _ = srv.Stop(context.Background()) })
	return &uiContractHarness{
		nibSrv: nibSrv, nibURL: nibTS.URL, client: client, srv: srv,
		baseURL: "http://" + srv.publicAddr,
		backend: backend, local: local, remote: remote, store: store,
		tasks: tasks, registry: reg, workers: workers, fixed: fixed,
	}
}

// newUIFreshControlPlaneHarness starts a second control plane that shares the nib backend and
// actor fixtures but owns a fresh blob store and a fresh live task-event bridge. It is used to
// prove retained history and terminal adoption flows that cannot be satisfied by a control plane's
// in-memory live buffer.
func newUIFreshControlPlaneHarness(t *testing.T, base *uiContractHarness) *uiContractHarness {
	t.Helper()
	local := newUIBlobStore()
	srv, err := New(Config{
		PublicAddr: "127.0.0.1:0", APIToken: uiParityToken,
		Backend: base.backend, BlobStore: local, NibClient: base.client,
		PreviewTicketTTL: 5 * time.Minute,
		Clock:            func() time.Time { return base.fixed },
	})
	require.NoError(t, err)
	require.NoError(t, srv.StartPublic(context.Background()))
	t.Cleanup(func() { _ = srv.Stop(context.Background()) })
	return &uiContractHarness{
		nibSrv: base.nibSrv, nibURL: base.nibURL, client: base.client, srv: srv,
		baseURL: "http://" + srv.publicAddr,
		backend: base.backend, local: local, remote: base.remote, store: base.store,
		tasks: base.tasks, registry: base.registry, workers: base.workers, fixed: base.fixed,
	}
}

func uiRegistrySnapshot(at time.Time) *registry.ListProcessesResp {
	return &registry.ListProcessesResp{
		Processes: []registry.ProcessRecord{
			{
				ProcessID: "worker-one", AppID: "sofa-worker", Status: registry.StatusHealthy,
				ActiveSlots: 2, MaxConcurrency: 8,
				TotalMilliCPU: 16000, AllocatableMilliCPU: 16000,
				TotalMemoryBytes: 16 << 30, AllocatableMemoryBytes: 16 << 30,
				Attributes: map[string]string{"runtime": "docker,nerdctl", "cpu.nested_virt": "true"},
				Devices: []sched.NodeDeviceGroup{{
					Vendor: "nvidia", Type: "gpu", Model: "A100",
					Attributes: map[string]string{"memory": "42949672960", "is_mig": "true"},
					Instances: []sched.DeviceInstance{
						{ID: "GPU-aaaa", Healthy: true},
						{ID: "GPU-bbbb", Healthy: false, HealthDesc: "Xid 79 fallen off the bus"},
					},
				}},
				Taints: []string{"gpu:a100"},
			},
			{
				ProcessID: "worker-dead", AppID: "sofa-worker-dead", Status: registry.StatusDead,
				MaxConcurrency: 4, TotalMilliCPU: 4000, AllocatableMilliCPU: 4000,
				TotalMemoryBytes: 4 << 30, AllocatableMemoryBytes: 4 << 30,
				Attributes:     map[string]string{"runtime": "docker"},
				LastProbeError: "heartbeat timeout",
			},
			{
				ProcessID: "worker-suspect", AppID: "sofa-worker-suspect", Status: registry.StatusSuspect,
				MaxConcurrency: 2, TotalMilliCPU: 2000, AllocatableMilliCPU: 2000,
				TotalMemoryBytes: 2 << 30, AllocatableMemoryBytes: 2 << 30,
				Attributes: map[string]string{"runtime": "docker"},
			},
		},
		Leases: []registry.SlotLease{
			{LeaseKey: "lease-late", ProcessID: "worker-one", RunID: "run-2", NodeAddr: "worker.two",
				MilliCPU: 300, MemoryBytes: 2 << 30, AcquiredAt: at.Add(-time.Minute)},
			{LeaseKey: "lease-early", ProcessID: "worker-one", RunID: uiRunID, NodeAddr: uiNodeAddr,
				MilliCPU: 200, MemoryBytes: 1 << 30, DeviceIDs: []string{"GPU-aaaa"},
				AcquiredAt: at.Add(-2 * time.Minute)},
		},
		PendingQueue: []registry.PendingClaim{{
			LeaseKey: "claim-1", RunID: "run-3", NodeAddr: "worker.three",
			MilliCPU: 250, MemoryBytes: 256 << 20,
			RequestedDevices:   []sched.RequestedDevice{{Name: "gpu", Count: 2}},
			RequiredArch:       "amd64",
			RequireHostSandbox: true, RequestedAt: at, LastAttemptAt: at, Attempts: 3,
			LastRejections: registry.PlacementRejections{
				HostDisabled: 1, Constraint: 2, Device: 1, ActiveDrain: 1, Tainted: 4,
			},
		}},
		ActiveDrain: &registry.DrainReservation{
			LeaseKey: "drain-1", RunID: "run-drain", NodeAddr: "worker.drain",
			TargetProcessID: "worker-one", MilliCPU: 1000, MemoryBytes: 2 << 30,
			RequestedDevices: []sched.RequestedDevice{{Name: "gpu", Count: 1}}, ReservedAt: at,
		},
	}
}

func uiRequestRaw(t *testing.T, h *uiContractHarness, method, path, body string, authed bool) (int, http.Header, []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, h.baseURL+path, strings.NewReader(body))
	require.NoError(t, err)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if authed {
		req.Header.Set("Authorization", "Bearer "+uiParityToken)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, resp.Header.Clone(), raw
}

func uiFetchJSONMap(h *uiContractHarness, path string) map[string]any {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.baseURL+path, nil)
	if err != nil {
		return nil
	}
	req.Header.Set("Authorization", "Bearer "+uiParityToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	var out map[string]any
	if json.NewDecoder(resp.Body).Decode(&out) != nil {
		return nil
	}
	return out
}

func uiRequest(t *testing.T, h *uiContractHarness, method, path, body string, authed bool) (int, []byte) {
	t.Helper()
	status, _, raw := uiRequestRaw(t, h, method, path, body, authed)
	return status, raw
}

func uiJSONMap(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var m map[string]any
	require.NoError(t, json.Unmarshal(raw, &m), "raw=%s", string(raw))
	return m
}

func uiMapField(t *testing.T, m map[string]any, key string) map[string]any {
	t.Helper()
	v, ok := m[key].(map[string]any)
	require.True(t, ok, "field %q is not an object: %#v", key, m[key])
	return v
}

func uiStringField(t *testing.T, m map[string]any, key string) string {
	t.Helper()
	v, ok := m[key].(string)
	require.True(t, ok, "field %q is not a string: %#v", key, m[key])
	return v
}

func uiSliceField(t *testing.T, m map[string]any, key string) []any {
	t.Helper()
	v, ok := m[key].([]any)
	require.True(t, ok, "field %q is not an array: %#v", key, m[key])
	return v
}

func uiBoolField(t *testing.T, m map[string]any, key string) bool {
	t.Helper()
	v, ok := m[key].(bool)
	require.True(t, ok, "field %q is not a bool: %#v", key, m[key])
	return v
}

func uiSliceMap(t *testing.T, list []any, idx int) map[string]any {
	t.Helper()
	require.Greater(t, len(list), idx, "slice has %d items, want index %d", len(list), idx)
	v, ok := list[idx].(map[string]any)
	require.True(t, ok, "item %d is not an object: %#v", idx, list[idx])
	return v
}

func uiFindMap(list []any, key, want string) map[string]any {
	for _, item := range list {
		if m, ok := item.(map[string]any); ok && m[key] == want {
			return m
		}
	}
	return nil
}

func uiSHA256(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func uiPutBlob(t *testing.T, store *uiBlobStore, key string, raw []byte) blob.ObjectMeta {
	t.Helper()
	_, err := store.Put(context.Background(), key, bytes.NewReader(raw), "")
	require.NoError(t, err)
	return blob.ObjectMeta{Key: key, SHA256: uiSHA256(raw), SizeBytes: int64(len(raw))}
}

// uiSaveWorkerCheckpoint mirrors the worker-side checkpoint save/reference publication boundary:
// it writes the serialized checkpoint blob and publishes the task checkpoint reference only after
// the save succeeds.
func uiSaveWorkerCheckpoint(t *testing.T, h *uiContractHarness, gen, attempt uint64, rec checkpoint.CheckpointRecord) string {
	t.Helper()
	raw, err := json.Marshal(rec)
	require.NoError(t, err)
	key := fmt.Sprintf("%s/g%d-a%d/checkpoints/%d.json", uiTaskID, gen, attempt, rec.Seq)
	uiPutBlob(t, h.local, key, raw)
	h.tasks.update(uiTaskID, gen, func(resp *task.GetTaskResp) {
		resp.CheckpointSeq = rec.Seq
		resp.CheckpointBlobKey = key
		resp.CheckpointDigest = uiSHA256(raw)
	})
	return key
}

func uiDecodeNDJSON(t *testing.T, raw []byte) []map[string]any {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	out := make([]map[string]any, 0, len(lines))
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		out = append(out, uiJSONMap(t, []byte(line)))
	}
	return out
}

func uiBrowserWSURL(h *uiContractHarness, extra string) string {
	base := strings.Replace(h.baseURL, "http://", "ws://", 1) + "/api/v1/ws?run_id=" + uiRunID
	if extra != "" {
		base += "&" + extra
	}
	return base
}

func uiBrowserWSProtocols(token string) []string {
	return []string{
		WebSocketSubprotocol,
		WebSocketBearerPrefix + base64.RawURLEncoding.EncodeToString([]byte(token)),
	}
}

func uiDialBrowserWS(t *testing.T, h *uiContractHarness, token, query string) *websocket.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	opts := &websocket.DialOptions{Subprotocols: uiBrowserWSProtocols(token)}
	conn, resp, err := websocket.Dial(ctx, uiBrowserWSURL(h, query), opts)
	require.NoError(t, err)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	require.Equal(t, WebSocketSubprotocol, conn.Subprotocol(), "browser handshake must negotiate sofa.v1")
	t.Cleanup(func() { _ = conn.CloseNow() })
	return conn
}

func uiWaitHubClients(t *testing.T, h *uiContractHarness, want int) {
	t.Helper()
	require.Eventually(t, func() bool {
		h.srv.hub.mu.RLock()
		defer h.srv.hub.mu.RUnlock()
		return len(h.srv.hub.clients) >= want
	}, 5*time.Second, 10*time.Millisecond)
}

func uiTaskEvent(t *testing.T, h *uiContractHarness, gen uint64, attempt uint64, lease, eventType string, payload map[string]any) task.TaskEvent {
	t.Helper()
	raw, err := json.Marshal(payload)
	require.NoError(t, err, "marshal task event payload")
	sum := sha256.Sum256(raw)
	return task.TaskEvent{
		EventID: fmt.Sprintf("evt-%d-%d-%s-%s", gen, attempt, eventType, hex.EncodeToString(sum[:4])),
		TaskID:  uiTaskID, Generation: gen, Attempt: attempt, LeaseID: lease,
		ProcessID: "proc-1", AppID: "app-1", RunID: uiRunID, NodeAddr: uiNodeAddr,
		Epoch: gen, Type: eventType, Payload: raw, CreatedAt: h.fixed,
	}
}

func uiOutcomePayload(status model.TaskStatus, outcome, reason string, gen, attempt uint64) map[string]any {
	return map[string]any{
		"status": status, "outcome_status": outcome, "task_id": uiTaskID,
		"generation": gen, "attempt": attempt, "pause_reason": reason,
	}
}

func uiBuildVerdictSummary(t *testing.T, round int, decision string) string {
	t.Helper()
	summary := runner.QCRoundVerdictSummary{
		Round: round, Decision: decision, Summary: "QC review findings", Timestamp: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
		Issues: []runner.QCRoundVerdictIssueSummary{{
			ID: "B1", Criterion: "behavior_and_tests", Code: "UI115_TEST", Severity: "blocker",
			Message: "Missing durability assertion", Path: "internal/server/ui_contract_parity_test.go:1",
		}},
	}
	if decision == "revise" {
		summary.BlockerCount = 1
		summary.NitCount = 2
	}
	raw, err := json.Marshal(summary)
	require.NoError(t, err, "marshal QC verdict summary")
	return string(raw)
}

func uiVerdictPayload(t *testing.T, round int, decision string, role string) map[string]any {
	t.Helper()
	return map[string]any{
		"kind": "qc_verdict_summary", "session_role": role, "round": round,
		"session_id": "sess-qc", "model": "qc-model",
		"text": uiBuildVerdictSummary(t, round, decision),
	}
}

func uiZip(t *testing.T, files [][2]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, file := range files {
		w, err := zw.Create(file[0])
		require.NoError(t, err)
		_, err = io.WriteString(w, file[1])
		require.NoError(t, err)
	}
	require.NoError(t, zw.Close())
	return buf.Bytes()
}

func uiSeedCheckpointTimeline(t *testing.T, h *uiContractHarness, timelineSeq uint64) string {
	t.Helper()
	return uiSaveWorkerCheckpoint(t, h, 5, 1, checkpoint.CheckpointRecord{
		Seq: 1, TimelineSeq: timelineSeq, Epoch: 5, Branch: "run-1/worker.a",
		InitialSHA: "1111111111111111111111111111111111111111",
		FinalSHA:   "2222222222222222222222222222222222222222",
		Status:     checkpoint.StatusComplete,
		Diary: checkpoint.DiaryInput{
			Completed: []string{"finished implementation"}, NextSteps: []string{"run tests"},
			TestEvidence: []string{"go test ./... passed"},
		},
	})
}
