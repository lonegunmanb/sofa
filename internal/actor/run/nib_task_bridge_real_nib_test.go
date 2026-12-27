package run_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	taskdomain "github.com/lonegunmanb/sofa/nib/actor/task/domain"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	nibserver "github.com/lonegunmanb/sofa/nib/server"
	"github.com/lonegunmanb/sofa/nib/worker"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const realNibSimplePlan = `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "Do the work"
}

output "branch" {
  value = worker.w1.work_branch
}
`

const realNibModulePlan = `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

worker "w1" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "Do the work"
}

module "sub" {
  source = "./modules/sub"
}

output "branch" {
  value = worker.w1.work_branch
}
`

const realNibModuleWorkerSource = `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

worker "child" {
  upstream      = source.project
  model         = "gpt-5"
  system_prompt = "Do the module work"
}

output "branch" {
  value = worker.child.work_branch
}
`

const realNibTwoProviderPlan = `
source "project" {
  url    = "https://github.com/example/sofa.git"
  branch = "main"
}

sandbox "go_env" {
  runtime = "podman"
  image   = "ghcr.io/example/go:1.27"
}

harness "copilot" {}

model_provider "selected" {
  type        = "openai"
  endpoint    = "https://api.openai.com/v1"
  api_key_ref = "SELECTED_KEY"
}

model_provider "unrelated" {
  type        = "anthropic"
  endpoint    = "https://api.anthropic.com"
  api_key_ref = "UNRELATED_KEY"
}

worker "w1" {
  upstream       = source.project
  model_provider = model_provider.selected
  model          = "gpt-5"
  system_prompt  = "Do the work"
}

output "branch" {
  value = worker.w1.work_branch
}
`

type domainTaskStore struct {
	mu          sync.Mutex
	states      map[string]taskdomain.State
	submits     []task.SubmitTaskReq
	submitResps []task.SubmitTaskResp
	pauses      []task.PauseTaskReq
	resumes     []task.ResumeTaskReq
	cancels     []task.CancelTaskReq
	now         func() time.Time
	ackHook     func()
}

var realNibNow = func() time.Time {
	return time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
}

func newDomainTaskStore() *domainTaskStore {
	return &domainTaskStore{states: make(map[string]taskdomain.State), now: realNibNow}
}

func (s *domainTaskStore) SubmitTask(_ context.Context, req *task.SubmitTaskReq) (*task.SubmitTaskResp, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.states[req.Spec.TaskID]
	_, resp := taskdomain.Submit(&state, req, s.now())
	s.states[req.Spec.TaskID] = state
	s.submits = append(s.submits, *req)
	s.submitResps = append(s.submitResps, *resp)
	return resp, nil
}

func (s *domainTaskStore) GetTask(_ context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.states[req.TaskID]
	return taskdomain.Project(state, *req), nil
}

func (s *domainTaskStore) PauseTask(_ context.Context, req *task.PauseTaskReq) (*task.PauseTaskResp, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.states[req.TaskID]
	_, resp := taskdomain.Pause(&state, req, s.now())
	s.states[req.TaskID] = state
	s.pauses = append(s.pauses, *req)
	return resp, nil
}

func (s *domainTaskStore) ResumeTask(_ context.Context, req *task.ResumeTaskReq) (*task.ResumeTaskResp, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.states[req.TaskID]
	_, resp := taskdomain.Resume(&state, req, s.now())
	s.states[req.TaskID] = state
	s.resumes = append(s.resumes, *req)
	return resp, nil
}

func (s *domainTaskStore) CancelTask(_ context.Context, req *task.CancelTaskReq) (*task.CancelTaskResp, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.states[req.TaskID]
	_, resp, err := taskdomain.Cancel(&state, req, s.now())
	s.states[req.TaskID] = state
	s.cancels = append(s.cancels, *req)
	return resp, err
}

func (s *domainTaskStore) setAckHook(hook func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ackHook = hook
}

func (s *domainTaskStore) AckTaskTerminal(context.Context, *task.AckTaskTerminalReq) (*task.AckTaskTerminalResp, error) {
	s.mu.Lock()
	hook := s.ackHook
	s.mu.Unlock()
	if hook != nil {
		hook()
	}
	return &task.AckTaskTerminalResp{Accepted: true}, nil
}

func (s *domainTaskStore) SubmitDecision(context.Context, *task.SubmitDecisionReq) (*task.SubmitDecisionResp, error) {
	return &task.SubmitDecisionResp{Accepted: true}, nil
}

func (s *domainTaskStore) WaitHuman(_ context.Context, req *task.WaitHumanReq) (*task.WaitHumanResp, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.states[req.TaskID]
	_, resp := taskdomain.WaitHuman(&state, req, s.now())
	s.states[req.TaskID] = state
	return resp, nil
}

func (s *domainTaskStore) BindLease(_ context.Context, req *task.BindLeaseReq) (*task.BindLeaseResp, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.states[req.TaskID]
	_, resp := taskdomain.BindLease(&state, req, s.now())
	s.states[req.TaskID] = state
	return resp, nil
}

func (s *domainTaskStore) RecordPendingClaim(_ context.Context, req *task.RecordPendingClaimReq) (*task.RecordPendingClaimResp, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.states[req.TaskID]
	_, resp := taskdomain.RecordPendingClaim(&state, req, s.now())
	s.states[req.TaskID] = state
	return resp, nil
}

func (s *domainTaskStore) ClearPendingClaim(_ context.Context, req *task.ClearPendingClaimReq) (*task.ClearPendingClaimResp, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.states[req.TaskID]
	_, resp := taskdomain.ClearPendingClaim(&state, req, s.now())
	s.states[req.TaskID] = state
	return resp, nil
}

func (s *domainTaskStore) WorkerDead(_ context.Context, taskID string, req *task.WorkerDeadReq) (*task.WorkerDeadResp, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.states[taskID]
	_, resp, _ := taskdomain.WorkerDead(&state, req, s.now())
	s.states[taskID] = state
	return resp, nil
}

func (s *domainTaskStore) StartExecution(_ context.Context, req *task.StartExecutionReq) (*task.StartExecutionResp, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.states[req.TaskID]
	_, resp := taskdomain.StartExecution(&state, req, s.now())
	s.states[req.TaskID] = state
	return resp, nil
}

func (s *domainTaskStore) snapshot(taskID string) task.GetTaskResp {
	s.mu.Lock()
	defer s.mu.Unlock()
	return *taskdomain.Project(s.states[taskID], task.GetTaskReq{TaskID: taskID})
}

func (s *domainTaskStore) submitsCopy() ([]task.SubmitTaskReq, []task.SubmitTaskResp) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]task.SubmitTaskReq(nil), s.submits...), append([]task.SubmitTaskResp(nil), s.submitResps...)
}

func (s *domainTaskStore) resumesCopy() []task.ResumeTaskReq {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]task.ResumeTaskReq(nil), s.resumes...)
}

func (s *domainTaskStore) pausesCopy() []task.PauseTaskReq {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]task.PauseTaskReq(nil), s.pauses...)
}

func (s *domainTaskStore) activeLeases() []registry.SlotLease {
	s.mu.Lock()
	defer s.mu.Unlock()
	leases := make([]registry.SlotLease, 0, len(s.states))
	for _, state := range s.states {
		if state.Task == nil || (state.Task.LeaseID == "" && state.Task.LeaseKey == "") {
			continue
		}
		leases = append(leases, registry.SlotLease{
			LeaseID:        state.Task.LeaseID,
			LeaseKey:       state.Task.LeaseKey,
			ProcessID:      "proc-" + state.Task.TaskID,
			AppID:          "worker-" + state.Task.TaskID,
			OwnerActorType: "task",
			OwnerActorID:   state.Task.TaskID,
		})
	}
	return leases
}

type testNibRegistry struct {
	store *domainTaskStore
}

func (r *testNibRegistry) ClaimSlot(context.Context, *registry.ClaimSlotReq) (*registry.ClaimSlotResp, error) {
	return &registry.ClaimSlotResp{}, nil
}

func (r *testNibRegistry) ReleaseSlot(context.Context, *registry.ReleaseSlotReq) (*registry.ReleaseSlotResp, error) {
	return &registry.ReleaseSlotResp{}, nil
}

func (r *testNibRegistry) ReportSuspect(context.Context, *registry.ReportSuspectReq) (*registry.ReportSuspectResp, error) {
	return &registry.ReportSuspectResp{}, nil
}

func (r *testNibRegistry) ListProcesses(context.Context, *registry.ListProcessesReq) (*registry.ListProcessesResp, error) {
	return &registry.ListProcessesResp{Leases: r.store.activeLeases()}, nil
}

func (r *testNibRegistry) UpdateTaints(context.Context, *registry.UpdateTaintsReq) (*registry.UpdateTaintsResp, error) {
	return &registry.UpdateTaintsResp{}, nil
}

type testNibWorkerInvoker struct{}

func (testNibWorkerInvoker) StartTask(context.Context, string, *worker.StartTaskReq) (*worker.StartTaskResp, error) {
	return &worker.StartTaskResp{Accepted: true}, nil
}

func (testNibWorkerInvoker) PauseTask(context.Context, string, *worker.ControlTaskReq) (*worker.ControlTaskResp, error) {
	return &worker.ControlTaskResp{Accepted: true, Found: true}, nil
}

func (testNibWorkerInvoker) AbortTask(context.Context, string, *worker.ControlTaskReq) (*worker.ControlTaskResp, error) {
	return &worker.ControlTaskResp{Accepted: true, Found: true}, nil
}

func (testNibWorkerInvoker) EnqueueDecision(context.Context, string, *worker.EnqueueDecisionReq) (*worker.EnqueueDecisionResp, error) {
	return &worker.EnqueueDecisionResp{Accepted: true, Found: true}, nil
}

func (s *domainTaskStore) confirmAllReleases(taskID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.states[taskID]
	if state.Task == nil {
		return
	}
	pending := append([]task.PendingRelease(nil), state.PendingReleases...)
	for _, release := range pending {
		_, _ = taskdomain.ConfirmRelease(&state, &task.ConfirmReleaseReq{
			TaskID:      state.Task.TaskID,
			Generation:  state.Task.Generation,
			LeaseID:     release.LeaseID,
			LeaseKey:    release.LeaseKey,
			Closed:      true,
			ConfirmedAt: s.now(),
		}, s.now())
	}
	s.states[taskID] = state
}

type nibIntercept struct {
	match   func(*http.Request) bool
	phase   string
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (i *nibIntercept) signal() {
	i.once.Do(func() { close(i.entered) })
}

type nibGate struct {
	next http.Handler
	mu   sync.Mutex
	ic   *nibIntercept
}

func (g *nibGate) hold(phase string, match func(*http.Request) bool) *nibIntercept {
	ic := &nibIntercept{match: match, phase: phase, entered: make(chan struct{}), release: make(chan struct{})}
	g.mu.Lock()
	g.ic = ic
	g.mu.Unlock()
	return ic
}

func (g *nibGate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	ic := g.ic
	if ic == nil || !ic.match(r) {
		g.mu.Unlock()
		g.next.ServeHTTP(w, r)
		return
	}
	g.ic = nil
	g.mu.Unlock()
	if ic.phase == "before-lose" {
		ic.signal()
		<-ic.release
		g.next.ServeHTTP(httptest.NewRecorder(), r)
		writeLostReply(w)
		return
	}
	if ic.phase == "before" {
		ic.signal()
		<-ic.release
		g.next.ServeHTTP(w, r)
		return
	}
	if ic.phase == "fail" {
		ic.signal()
		writeLostReply(w)
		return
	}
	if ic.phase == "lose-before" {
		ic.signal()
		writeLostReply(w)
		return
	}
	rec := httptest.NewRecorder()
	g.next.ServeHTTP(rec, r)
	ic.signal()
	if ic.phase == "lose" {
		writeLostReply(w)
		return
	}
	<-ic.release
	copyRecordedResponse(w, rec)
}

func writeLostReply(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadGateway)
	_, _ = w.Write([]byte(`{"code":"TASK_SERVICE_ERROR","message":"injected lost submit reply"}`))
}

func copyRecordedResponse(w http.ResponseWriter, rec *httptest.ResponseRecorder) {
	for key, values := range rec.Header() {
		for _, value := range values {
			w.Header().Add(key, value)
		}
	}
	if rec.Code == 0 {
		rec.Code = http.StatusOK
	}
	w.WriteHeader(rec.Code)
	_, _ = w.Write(rec.Body.Bytes())
}

type realNibTestServer struct {
	store *domainTaskStore
	gate  *nibGate
	ts    *httptest.Server
}

func newRealNibTestServer(t *testing.T) *realNibTestServer {
	t.Helper()
	store := newDomainTaskStore()
	srv, err := nibserver.New(nibserver.Config{
		PublicAddr:     "127.0.0.1:0",
		InternalAddr:   "127.0.0.1:0",
		DevMode:        true,
		Tasks:          store,
		Registry:       &testNibRegistry{store: store},
		Workers:        testNibWorkerInvoker{},
		BlobSigningKey: []byte("0123456789abcdef0123456789abcdef"),
		Clock:          realNibNow,
	})
	require.NoError(t, err)
	gate := &nibGate{next: srv.PublicHandler()}
	ts := httptest.NewServer(gate)
	t.Cleanup(ts.Close)
	return &realNibTestServer{store: store, gate: gate, ts: ts}
}

func newRealNibRunHarness(t *testing.T, runID string, srv *realNibTestServer) *runHarness {
	t.Helper()
	return newRunHarnessTunedWithDeps(t, runID, nil, func(opts *run.RunOptions) {
		opts.NodeController = nil
		opts.NibClient = nibclient.New(srv.ts.URL, "")
	})
}

func storeRealNibPlan(t *testing.T, h *runHarness, source string) (string, string) {
	t.Helper()
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{"main.sofa.hcl": source})
	return meta.Key, meta.SHA256
}

func startRealNibPlan(t *testing.T, h *runHarness, source string) {
	t.Helper()
	key, sha := storeRealNibPlan(t, h, source)
	_, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{RunID: h.runID, Namespace: "dev", PlanBlobKey: key, PlanSHA256: sha})
	require.NoError(t, err)
}

func startRealNibPlanAsync(t *testing.T, h *runHarness, source string) <-chan error {
	t.Helper()
	key, sha := storeRealNibPlan(t, h, source)
	done := make(chan error, 1)
	go func() {
		_, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{RunID: h.runID, Namespace: "dev", PlanBlobKey: key, PlanSHA256: sha})
		done <- err
	}()
	return done
}

func waitNibSignal(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func waitNibDone(t *testing.T, ch <-chan error, what string) {
	t.Helper()
	select {
	case err := <-ch:
		require.NoError(t, err, what)
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func waitNibCondition(t *testing.T, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func isNibSubmit(r *http.Request) bool {
	return r.Method == http.MethodPost && r.URL.Path == "/api/v1/tasks"
}

func isNibResume(r *http.Request) bool {
	return r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/resume")
}

func isNibCancel(r *http.Request) bool {
	return r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/cancel")
}

func TestRound2ResumeDeliveryAfterNewerPause(t *testing.T) {
	srv := newRealNibTestServer(t)
	h := newRealNibRunHarness(t, "run-round2-qc017", srv)
	startRealNibPlan(t, h, realNibSimplePlan)
	first := qcNodeSummary(t, h, "worker.w1")
	require.Equal(t, run.StatusQueuedSlot, first.Status)

	_, err := h.runActor.PauseRun(h.ctx, &run.PauseRunReq{Reason: "initial"})
	require.NoError(t, err)
	require.Equal(t, model.TaskStatusPaused, srv.store.snapshot(first.TaskID).Status)

	ic := srv.gate.hold("before", isNibResume)
	resumeDone := make(chan error, 1)
	go func() {
		_, resumeErr := h.runActor.ResumeRun(h.ctx, &run.ResumeRunReq{})
		resumeDone <- resumeErr
	}()
	waitNibSignal(t, ic.entered, "resume request hold")

	_, err = h.runActor.PauseRun(h.ctx, &run.PauseRunReq{Reason: "newer"})
	require.NoError(t, err)
	close(ic.release)
	waitNibDone(t, resumeDone, "ResumeRun after delayed delivery")
	assert.Equal(t, run.RunStatusPaused, qcRunStatus(t, h))
	assert.Equal(t, run.StatusPaused, qcNodeSummary(t, h, "worker.w1").Status)
	assert.Equal(t, model.TaskStatusPaused, srv.store.snapshot(first.TaskID).Status,
		"a delayed resume must not leave nib queued behind a completed pause")
}

func TestRound2ResumeLostReplyAfterNewerPause(t *testing.T) {
	srv := newRealNibTestServer(t)
	h := newRealNibRunHarness(t, "run-round2-qc017-lost", srv)
	startRealNibPlan(t, h, realNibSimplePlan)
	first := qcNodeSummary(t, h, "worker.w1")
	require.Equal(t, run.StatusQueuedSlot, first.Status)

	_, err := h.runActor.PauseRun(h.ctx, &run.PauseRunReq{Reason: "initial"})
	require.NoError(t, err)
	require.Equal(t, model.TaskStatusPaused, srv.store.snapshot(first.TaskID).Status)

	ic := srv.gate.hold("before-lose", isNibResume)
	resumeDone := make(chan error, 1)
	go func() {
		_, resumeErr := h.runActor.ResumeRun(h.ctx, &run.ResumeRunReq{})
		resumeDone <- resumeErr
	}()
	waitNibSignal(t, ic.entered, "resume request hold")

	_, err = h.runActor.PauseRun(h.ctx, &run.PauseRunReq{Reason: "newer"})
	require.NoError(t, err)
	close(ic.release)
	select {
	case resumeErr := <-resumeDone:
		require.Error(t, resumeErr, "the injected lost reply must surface")
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for ResumeRun after lost reply")
	}
	assert.Equal(t, run.RunStatusPaused, qcRunStatus(t, h))
	assert.Equal(t, run.StatusPaused, qcNodeSummary(t, h, "worker.w1").Status)
	assert.Equal(t, model.TaskStatusPaused, srv.store.snapshot(first.TaskID).Status,
		"a lost resume reply must not leave nib queued behind a completed pause")
}

func TestRound2UnconfirmedLeasePauseKeepsActive(t *testing.T) {
	srv := newRealNibTestServer(t)
	h := newRealNibRunHarness(t, "run-round2-qc018", srv)
	srv.gate.hold("lose", isNibSubmit)
	done := startRealNibPlanAsync(t, h, realNibSimplePlan)
	waitNibDone(t, done, "StartRun with lost submit reply")

	nodeState := qcNodeSummary(t, h, "worker.w1")
	require.NotEmpty(t, nodeState.TaskID)
	bindResp, err := srv.store.BindLease(h.ctx, &task.BindLeaseReq{
		TaskID:     nodeState.TaskID,
		Generation: nodeState.Generation,
		LeaseID:    "lease-qc018",
		LeaseKey:   "lease-key-qc018",
	})
	require.NoError(t, err)
	require.True(t, bindResp.Accepted, bindResp.Reason)

	_, err = h.runActor.PauseRun(h.ctx, &run.PauseRunReq{Reason: "operator"})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusPausing, qcRunStatus(t, h))
	assert.Equal(t, run.StatusRunning, qcNodeSummary(t, h, "worker.w1").Status,
		"an accepted PAUSING response must keep the node active")
	assert.Equal(t, model.TaskStatusPausing, srv.store.snapshot(nodeState.TaskID).Status)

	srv.store.confirmAllReleases(nodeState.TaskID)
	_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "confirm_release"})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusPaused, qcRunStatus(t, h))
	assert.Equal(t, run.StatusPaused, qcNodeSummary(t, h, "worker.w1").Status)
	assert.Equal(t, model.TaskStatusPaused, srv.store.snapshot(nodeState.TaskID).Status)
}

func TestRound2ForceCancelRetryAfterFailure(t *testing.T) {
	t.Run("immediate", func(t *testing.T) {
		srv := newRealNibTestServer(t)
		h := newRealNibRunHarness(t, "run-round2-qc019-immediate", srv)
		startRealNibPlan(t, h, realNibSimplePlan)
		first := qcNodeSummary(t, h, "worker.w1")
		require.NotEmpty(t, first.TaskID)
		require.Equal(t, model.TaskStatusQueued, srv.store.snapshot(first.TaskID).Status)

		srv.gate.hold("fail", isNibCancel)
		_, err := h.runActor.PauseRun(h.ctx, &run.PauseRunReq{Immediate: true, Reason: "force"})
		require.Error(t, err)
		assert.Equal(t, run.RunStatusPausing, qcRunStatus(t, h))
		assert.Equal(t, model.TaskStatusQueued, srv.store.snapshot(first.TaskID).Status)

		_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "retry_force"})
		require.NoError(t, err)
		assert.Equal(t, run.RunStatusPaused, qcRunStatus(t, h))
		assert.Equal(t, run.StatusPaused, qcNodeSummary(t, h, "worker.w1").Status)
		assert.Equal(t, model.TaskStatusCanceled, srv.store.snapshot(first.TaskID).Status)
	})

	t.Run("grace_expired", func(t *testing.T) {
		srv := newRealNibTestServer(t)
		h := newRealNibRunHarness(t, "run-round2-qc019-grace", srv)
		startRealNibPlan(t, h, realNibSimplePlan)
		first := qcNodeSummary(t, h, "worker.w1")
		require.NotEmpty(t, first.TaskID)
		bindResp, err := srv.store.BindLease(h.ctx, &task.BindLeaseReq{
			TaskID:     first.TaskID,
			Generation: first.Generation,
			LeaseID:    "lease-qc019",
			LeaseKey:   "lease-key-qc019",
		})
		require.NoError(t, err)
		require.True(t, bindResp.Accepted, bindResp.Reason)

		_, err = h.runActor.PauseRun(h.ctx, &run.PauseRunReq{GraceSeconds: intPtr(30)})
		require.NoError(t, err)
		h.clock.Advance(30 * time.Second)
		srv.gate.hold("fail", isNibCancel)
		_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "grace_expiry"})
		require.Error(t, err)
		assert.Equal(t, run.RunStatusPausing, qcRunStatus(t, h))
		assert.Equal(t, model.TaskStatusPausing, srv.store.snapshot(first.TaskID).Status)

		_, err = h.runActor.Reconcile(h.ctx, &run.ReconcileReq{Reason: "retry_grace_force"})
		require.NoError(t, err)
		assert.Equal(t, run.RunStatusPaused, qcRunStatus(t, h))
		assert.Equal(t, run.StatusPaused, qcNodeSummary(t, h, "worker.w1").Status)
		assert.Equal(t, model.TaskStatusCanceled, srv.store.snapshot(first.TaskID).Status)
	})
}

func TestRound2BundleTaskSpecInputs(t *testing.T) {
	srv := newRealNibTestServer(t)
	h := newRealNibRunHarness(t, "run-round2-qc020", srv)
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl":             realNibModulePlan,
		"modules/sub/main.sofa.hcl": realNibModuleWorkerSource,
	})
	_, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{
		RunID: h.runID, Namespace: "dev", PlanBlobKey: meta.Key, PlanSHA256: meta.SHA256,
	})
	require.NoError(t, err)
	submits, _ := srv.store.submitsCopy()
	require.Len(t, submits, 2)
	byAddr := make(map[string]task.SubmitTaskReq, len(submits))
	for _, submit := range submits {
		payload, pErr := runner.DecodeSofaWorkerTaskPayload(submit.Spec.Payload)
		require.NoError(t, pErr)
		byAddr[payload.NodeAddr] = submit
	}
	for addr, wantBundle := range map[string]string{
		"worker.w1":               "config",
		"module.sub.worker.child": "modules/sub",
	} {
		submit, ok := byAddr[addr]
		require.True(t, ok, "missing submit for %s", addr)
		require.Len(t, submit.Spec.Inputs, 1)
		assert.Equal(t, "plan", submit.Spec.Inputs[0].Name)
		assert.Equal(t, meta.Key, submit.Spec.Inputs[0].BlobKey)
		assert.Equal(t, meta.SHA256, submit.Spec.Inputs[0].Digest)
		payload, pErr := runner.DecodeSofaWorkerTaskPayload(submit.Spec.Payload)
		require.NoError(t, pErr)
		assert.Equal(t, wantBundle, payload.BundleDir)
	}
}

func TestAuditControlsDelayedSubmitAfterForceCancel(t *testing.T) {
	srv := newRealNibTestServer(t)
	h := newRealNibRunHarness(t, "run-qc-011", srv)
	ic := srv.gate.hold("after", isNibSubmit)
	done := startRealNibPlanAsync(t, h, realNibSimplePlan)
	waitNibSignal(t, ic.entered, "submit reply hold")

	first := qcNodeSummary(t, h, "worker.w1")
	require.Equal(t, run.StatusQueuedSlot, first.Status)
	require.Equal(t, uint64(1), first.Generation)
	require.NotEmpty(t, first.TaskID)

	_, err := h.runActor.PauseRun(h.ctx, &run.PauseRunReq{Immediate: true, Reason: "force"})
	require.NoError(t, err)
	paused := qcNodeSummary(t, h, "worker.w1")
	assert.Equal(t, run.StatusPaused, paused.Status)
	assert.Equal(t, uint64(2), paused.Generation)
	assert.Empty(t, paused.TaskID)
	assert.Equal(t, model.TaskStatusCanceled, srv.store.snapshot(first.TaskID).Status)

	close(ic.release)
	waitNibDone(t, done, "StartRun after delayed submit")
	after := qcNodeSummary(t, h, "worker.w1")
	assert.Equal(t, run.StatusPaused, after.Status)
	assert.Equal(t, uint64(2), after.Generation)
	assert.Empty(t, after.TaskID, "the delayed generation-1 reply must not restore the canceled identity")

	_, err = h.runActor.ResumeRun(h.ctx, &run.ResumeRunReq{})
	require.NoError(t, err)
	waitNibCondition(t, func() bool {
		submits, _ := srv.store.submitsCopy()
		return len(submits) == 2
	}, "fresh generation-2 submission")
	submits, _ := srv.store.submitsCopy()
	require.Len(t, submits, 2)
	assert.Equal(t, uint64(2), submits[1].Spec.Generation)
	assert.NotEqual(t, first.TaskID, submits[1].Spec.TaskID)
	assert.Equal(t, model.TaskStatusQueued, srv.store.snapshot(submits[1].Spec.TaskID).Status)
	assert.Empty(t, srv.store.resumesCopy(), "a terminal CANCELED generation must not be resumed")
}

func TestAuditControlsPreSubmitPauseTombstoneRecoversOnResume(t *testing.T) {
	srv := newRealNibTestServer(t)
	h := newRealNibRunHarness(t, "run-qc-012", srv)
	ic := srv.gate.hold("before", isNibSubmit)
	done := startRealNibPlanAsync(t, h, realNibSimplePlan)
	waitNibSignal(t, ic.entered, "pre-submit hold")

	_, err := h.runActor.PauseRun(h.ctx, &run.PauseRunReq{Reason: "operator"})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusPaused, qcRunStatus(t, h))
	assert.Equal(t, run.StatusPaused, qcNodeSummary(t, h, "worker.w1").Status)

	close(ic.release)
	waitNibDone(t, done, "StartRun after tombstoned submit")
	rejected := qcNodeSummary(t, h, "worker.w1")
	assert.Equal(t, run.StatusPaused, rejected.Status)
	assert.Equal(t, uint64(2), rejected.Generation)
	assert.Empty(t, rejected.TaskID, "a confirmed pre-submit tombstone must abandon generation 1")
	submits, resps := srv.store.submitsCopy()
	require.Len(t, submits, 1)
	require.Len(t, resps, 1)
	assert.False(t, resps[0].Accepted)
	assert.Empty(t, srv.store.resumesCopy())

	_, err = h.runActor.ResumeRun(h.ctx, &run.ResumeRunReq{})
	require.NoError(t, err)
	waitNibCondition(t, func() bool {
		current, _ := srv.store.submitsCopy()
		return len(current) == 2
	}, "fresh generation-2 submission after tombstone")
	submits, resps = srv.store.submitsCopy()
	require.Len(t, submits, 2)
	require.Len(t, resps, 2)
	assert.True(t, resps[1].Accepted)
	assert.Equal(t, uint64(2), submits[1].Spec.Generation)
	assert.Equal(t, model.TaskStatusQueued, srv.store.snapshot(submits[1].Spec.TaskID).Status)
	assert.Empty(t, srv.store.resumesCopy(), "resume must not call ResumeTask against the tombstoned generation")
}

func TestAuditControlsPauseFencesInFlightResumeReply(t *testing.T) {
	srv := newRealNibTestServer(t)
	h := newRealNibRunHarness(t, "run-qc-013", srv)
	startRealNibPlan(t, h, realNibSimplePlan)
	first := qcNodeSummary(t, h, "worker.w1")
	require.Equal(t, run.StatusQueuedSlot, first.Status)

	_, err := h.runActor.PauseRun(h.ctx, &run.PauseRunReq{Reason: "initial"})
	require.NoError(t, err)
	require.Equal(t, model.TaskStatusPaused, srv.store.snapshot(first.TaskID).Status)

	ic := srv.gate.hold("after", isNibResume)
	resumeDone := make(chan error, 1)
	go func() {
		_, resumeErr := h.runActor.ResumeRun(h.ctx, &run.ResumeRunReq{})
		resumeDone <- resumeErr
	}()
	waitNibSignal(t, ic.entered, "resume reply hold")
	require.Equal(t, model.TaskStatusQueued, srv.store.snapshot(first.TaskID).Status)
	assert.Equal(t, run.StatusPending, qcNodeSummary(t, h, "worker.w1").Status)

	_, err = h.runActor.PauseRun(h.ctx, &run.PauseRunReq{Reason: "race"})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusPaused, qcRunStatus(t, h))
	assert.Equal(t, model.TaskStatusPaused, srv.store.snapshot(first.TaskID).Status)

	close(ic.release)
	waitNibDone(t, resumeDone, "ResumeRun after raced pause")
	assert.Equal(t, run.RunStatusPaused, qcRunStatus(t, h))
	paused := qcNodeSummary(t, h, "worker.w1")
	assert.Equal(t, run.StatusPaused, paused.Status)
	assert.Equal(t, first.TaskID, paused.TaskID)
	assert.Equal(t, model.TaskStatusPaused, srv.store.snapshot(first.TaskID).Status)
	assert.Len(t, srv.store.resumesCopy(), 1)
	assert.Len(t, srv.store.pausesCopy(), 2, "the newer pause must target the in-flight resume with a higher version")
}

func TestAuditControlsLostSubmitReplyThenPauseStopsQueuedTask(t *testing.T) {
	srv := newRealNibTestServer(t)
	h := newRealNibRunHarness(t, "run-qc-014", srv)
	srv.gate.hold("lose", isNibSubmit)
	done := startRealNibPlanAsync(t, h, realNibSimplePlan)
	waitNibDone(t, done, "StartRun with lost submit reply")
	submits, resps := srv.store.submitsCopy()
	require.Len(t, submits, 1)
	require.True(t, resps[0].Accepted, "submit rejected: %s", resps[0].Reason)

	nodeState := qcNodeSummary(t, h, "worker.w1")
	assert.Equal(t, run.StatusPending, nodeState.Status)
	assert.NotEmpty(t, nodeState.TaskID)
	require.Equal(t, model.TaskStatusQueued, srv.store.snapshot(nodeState.TaskID).Status)

	_, err := h.runActor.PauseRun(h.ctx, &run.PauseRunReq{Reason: "operator"})
	require.NoError(t, err)
	assert.Equal(t, run.RunStatusPaused, qcRunStatus(t, h))
	paused := qcNodeSummary(t, h, "worker.w1")
	assert.Equal(t, run.StatusPaused, paused.Status)
	assert.Equal(t, nodeState.TaskID, paused.TaskID)
	assert.Equal(t, model.TaskStatusPaused, srv.store.snapshot(nodeState.TaskID).Status,
		"an ambiguous accepted submission must remain eligible for stop")
	pauses := srv.store.pausesCopy()
	require.Len(t, pauses, 1)
	assert.Equal(t, nodeState.TaskID, pauses[0].TaskID)
}

func TestAuditControlsMissingParkedTaskResumeRebuildsFreshGeneration(t *testing.T) {
	srv := newRealNibTestServer(t)
	h := newRealNibRunHarness(t, "run-qc-012-missing", srv)
	ic := srv.gate.hold("lose-before", isNibSubmit)
	done := startRealNibPlanAsync(t, h, realNibSimplePlan)
	waitNibSignal(t, ic.entered, "lost pre-submit request")
	waitNibDone(t, done, "StartRun after lost pre-submit request")
	require.Len(t, srv.store.pausesCopy(), 0)

	_, err := h.runActor.PauseRun(h.ctx, &run.PauseRunReq{Reason: "operator"})
	require.NoError(t, err)
	paused := qcNodeSummary(t, h, "worker.w1")
	assert.Equal(t, run.StatusPaused, paused.Status)
	assert.NotEmpty(t, paused.TaskID)
	assert.False(t, srv.store.snapshot(paused.TaskID).Found, "the lost request never created a nib task")

	_, err = h.runActor.ResumeRun(h.ctx, &run.ResumeRunReq{})
	require.NoError(t, err)
	waitNibCondition(t, func() bool {
		submits, _ := srv.store.submitsCopy()
		return len(submits) == 1
	}, "rebuilt generation submission")
	submits, resps := srv.store.submitsCopy()
	require.Len(t, submits, 1)
	require.Len(t, resps, 1)
	assert.True(t, resps[0].Accepted, "resume must replace the 404 generation with a valid submission")
	assert.Equal(t, uint64(2), submits[0].Spec.Generation)
	assert.Equal(t, model.TaskStatusQueued, srv.store.snapshot(submits[0].Spec.TaskID).Status)
	assert.Equal(t, run.RunStatusRunning, qcRunStatus(t, h))
}

func TestAuditProviderRefsOnlyEffectiveSelection(t *testing.T) {
	srv := newRealNibTestServer(t)
	h := newRealNibRunHarness(t, "run-qc-015", srv)
	startRealNibPlan(t, h, realNibTwoProviderPlan)
	waitNibCondition(t, func() bool {
		submits, _ := srv.store.submitsCopy()
		return len(submits) == 1
	}, "worker submission")
	submits, _ := srv.store.submitsCopy()
	require.Len(t, submits, 1)

	scopes := make(map[string]string)
	for _, ref := range submits[0].Spec.SecretRefs {
		scopes[ref.Name] = ref.Scope
	}
	assert.Equal(t, model.SecretScopeLLMProxy, scopes["SELECTED_KEY"])
	_, unrelated := scopes["UNRELATED_KEY"]
	assert.False(t, unrelated, "an unselected plan provider must not be requested by the worker")
}
