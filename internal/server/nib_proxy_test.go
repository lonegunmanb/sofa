package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	internalsession "github.com/lonegunmanb/sofa/internal/session"
	"github.com/lonegunmanb/sofa/internal/spec"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/sched"
	nibserver "github.com/lonegunmanb/sofa/nib/server"
	nibsession "github.com/lonegunmanb/sofa/nib/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const nibTestToken = "nib-test-token"

type nibTestFailure struct {
	Status  int
	Code    string
	Message string
}

type nibTestAnswerCall struct {
	ID  string
	Req nibclient.AnswerDecisionRequest
}

type nibTestTaintCall struct {
	Method    string
	ProcessID string
	Req       nibclient.UpdateWorkerTaintsRequest
}

type nibTestTaskCall struct {
	TaskID     string
	Generation uint64
}

type nibTestHTTP struct {
	mu        sync.Mutex
	workers   []nibclient.WorkerView
	decisions []nibclient.Decision
	tasks     map[string]task.GetTaskResp
	failures  map[string]nibTestFailure

	workerQueries   []url.Values
	taintCalls      []nibTestTaintCall
	decisionQueries []url.Values
	answerCalls     []nibTestAnswerCall
	createCalls     []nibclient.CreateDecisionRequest
	taskCalls       []nibTestTaskCall
	authHeaders     []string
}

func newNibTestHTTP(workers []nibclient.WorkerView, decisions []nibclient.Decision, tasks map[string]task.GetTaskResp) *nibTestHTTP {
	return &nibTestHTTP{
		workers:   workers,
		decisions: decisions,
		tasks:     tasks,
		failures:  make(map[string]nibTestFailure),
	}
}

func (s *nibTestHTTP) token() string { return nibTestToken }

func (s *nibTestHTTP) fail(method, path string, status int, code, message string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failures[method+" "+path] = nibTestFailure{Status: status, Code: code, Message: message}
}

func (s *nibTestHTTP) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.authHeaders = append(s.authHeaders, r.Header.Get("Authorization"))
		if r.Header.Get("Authorization") != "Bearer "+nibTestToken {
			writeNibTestError(w, http.StatusUnauthorized, "UNAUTHORIZED", "missing bearer token")
			return
		}
		if failure, ok := s.failures[r.Method+" "+r.URL.Path]; ok {
			writeNibTestError(w, failure.Status, failure.Code, failure.Message)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/workers":
			s.handleWorkers(w, r)
		case strings.HasPrefix(r.URL.Path, "/api/v1/workers/") && strings.HasSuffix(r.URL.Path, "/taints"):
			s.handleTaints(w, r)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/decisions":
			s.handleDecisions(w, r)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/decisions":
			s.handleCreateDecision(w, r)
		case strings.HasPrefix(r.URL.Path, "/api/v1/decisions/") && strings.HasSuffix(r.URL.Path, "/answer"):
			s.handleAnswer(w, r)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/tasks/") && strings.HasSuffix(r.URL.Path, "/events"):
			writeNibTestError(w, http.StatusNotFound, "NOT_FOUND", "task events not supported by this fixture")
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/tasks/"):
			s.handleTask(w, r)
		default:
			writeNibTestError(w, http.StatusNotFound, "NOT_FOUND", "unknown nib test route")
		}
	})
}

func (s *nibTestHTTP) handleWorkers(w http.ResponseWriter, r *http.Request) {
	s.workerQueries = append(s.workerQueries, r.URL.Query())
	includeDead := r.URL.Query().Get("include_dead") == "true" || r.URL.Query().Get("include_dead") == "1"
	out := nibclient.WorkersResponse{Workers: []nibclient.WorkerView{}}
	for _, worker := range s.workers {
		if !includeDead && worker.Status == string(registry.StatusDead) {
			continue
		}
		out.Workers = append(out.Workers, worker)
	}
	out.PendingQueueDepth = len(out.Workers)
	writeNibTestJSON(w, http.StatusOK, out)
}

func (s *nibTestHTTP) handleTaints(w http.ResponseWriter, r *http.Request) {
	processID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/v1/workers/"), "/taints")
	var req nibclient.UpdateWorkerTaintsRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeNibTestError(w, http.StatusBadRequest, "INVALID_TAINT", err.Error())
		return
	}
	s.taintCalls = append(s.taintCalls, nibTestTaintCall{Method: r.Method, ProcessID: processID, Req: req})
	index := -1
	for i := range s.workers {
		if s.workers[i].ProcessID == processID {
			index = i
			break
		}
	}
	if index < 0 {
		writeNibTestError(w, http.StatusNotFound, "WORKER_NOT_FOUND", "worker not found")
		return
	}
	if s.workers[index].Status == string(registry.StatusDead) {
		writeNibTestError(w, http.StatusConflict, "WORKER_DEAD", "worker is DEAD")
		return
	}
	taints := nibTestApplyTaints(s.workers[index].Taints, req)
	s.workers[index].Taints = taints
	writeNibTestJSON(w, http.StatusOK, nibclient.WorkerTaintsResponse{
		ProcessID: processID,
		Taints:    taints,
		Tainted:   len(taints) > 0,
		Updated:   true,
	})
}

func (s *nibTestHTTP) handleDecisions(w http.ResponseWriter, r *http.Request) {
	s.decisionQueries = append(s.decisionQueries, r.URL.Query())
	out := nibclient.ListDecisionsResponse{Decisions: []nibclient.Decision{}}
	for _, decision := range s.decisions {
		if nibTestDecisionMatches(decision, r.URL.Query()) {
			out.Decisions = append(out.Decisions, decision)
		}
	}
	writeNibTestJSON(w, http.StatusOK, out)
}

func (s *nibTestHTTP) handleCreateDecision(w http.ResponseWriter, r *http.Request) {
	var req nibclient.CreateDecisionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeNibTestError(w, http.StatusBadRequest, "INVALID_DECISION", err.Error())
		return
	}
	s.createCalls = append(s.createCalls, req)
	created := nibclient.Decision{
		ID:        req.ID,
		OwnerRef:  req.OwnerRef,
		TaskID:    req.TaskID,
		Status:    "PENDING",
		Prompt:    req.Prompt,
		CreatedAt: time.Date(2026, 12, 17, 0, 30, 0, 0, time.UTC),
	}
	s.decisions = append(s.decisions, created)
	writeNibTestJSON(w, http.StatusOK, created)
}

func (s *nibTestHTTP) handleAnswer(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/v1/decisions/"), "/answer")
	var req nibclient.AnswerDecisionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeNibTestError(w, http.StatusBadRequest, "INVALID_ANSWER", err.Error())
		return
	}
	s.answerCalls = append(s.answerCalls, nibTestAnswerCall{ID: id, Req: req})
	for i := range s.decisions {
		if s.decisions[i].ID != id {
			continue
		}
		s.decisions[i].Status = "ANSWERED"
		s.decisions[i].Answer = append(json.RawMessage(nil), req.Answer...)
		s.decisions[i].AnsweredAt = time.Date(2026, 12, 17, 1, 2, 3, 0, time.UTC)
		writeNibTestJSON(w, http.StatusOK, nibclient.AnswerDecisionResponse{
			Accepted: true,
			Decision: s.decisions[i],
		})
		return
	}
	writeNibTestError(w, http.StatusNotFound, "DECISION_NOT_FOUND", "decision not found")
}

func (s *nibTestHTTP) handleTask(w http.ResponseWriter, r *http.Request) {
	taskID := strings.TrimPrefix(r.URL.Path, "/api/v1/tasks/")
	generation := uint64(0)
	if raw := r.URL.Query().Get("generation"); raw != "" {
		parsed, err := strconv.ParseUint(raw, 10, 64)
		if err != nil {
			writeNibTestError(w, http.StatusBadRequest, "INVALID_GENERATION", "generation must be an integer")
			return
		}
		generation = parsed
	}
	s.taskCalls = append(s.taskCalls, nibTestTaskCall{TaskID: taskID, Generation: generation})
	resp, ok := s.tasks[nibTestTaskKey(taskID, generation)]
	if !ok {
		writeNibTestError(w, http.StatusNotFound, "TASK_NOT_FOUND", "task not found")
		return
	}
	writeNibTestJSON(w, http.StatusOK, resp)
}

func (s *nibTestHTTP) workerQueryCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.workerQueries)
}

func (s *nibTestHTTP) taintCallCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.taintCalls)
}

func (s *nibTestHTTP) taskCallCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.taskCalls)
}

func nibTestTaskKey(taskID string, generation uint64) string {
	return taskID + "@" + strconv.FormatUint(generation, 10)
}

func nibTestApplyTaints(current []string, req nibclient.UpdateWorkerTaintsRequest) []string {
	mode := req.Mode
	if mode == "" {
		mode = registry.TaintUpdateModeSet
	}
	tokens := append([]string(nil), req.Taints...)
	if mode != registry.TaintUpdateModeSet {
		set := make(map[string]struct{}, len(current)+len(req.Add))
		for _, token := range current {
			set[token] = struct{}{}
		}
		for _, token := range req.Add {
			set[token] = struct{}{}
		}
		for _, token := range req.Remove {
			delete(set, token)
		}
		tokens = tokens[:0]
		for token := range set {
			tokens = append(tokens, token)
		}
	}
	normalized, err := spec.NormalizeTaintSet(tokens)
	if err != nil || normalized == nil {
		return []string{}
	}
	return normalized
}

func nibTestDecisionMatches(decision nibclient.Decision, q url.Values) bool {
	checks := []struct {
		key   string
		value string
	}{
		{"owner_namespace", decision.OwnerRef.Namespace},
		{"owner_kind", decision.OwnerRef.Kind},
		{"owner_id", decision.OwnerRef.ID},
		{"owner_sub_id", decision.OwnerRef.SubID},
		{"task_id", decision.TaskID},
	}
	for _, check := range checks {
		if want := q.Get(check.key); want != "" && check.value != want {
			return false
		}
	}
	if status := strings.TrimSpace(q.Get("status")); status != "" && !strings.EqualFold(decision.Status, status) {
		return false
	}
	return true
}

func writeNibTestJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeNibTestError(w http.ResponseWriter, status int, code, message string) {
	writeNibTestJSON(w, status, map[string]string{"code": code, "message": message})
}

func startNibTestHTTP(t *testing.T, state *nibTestHTTP) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(state.handler())
	t.Cleanup(ts.Close)
	return ts
}

func nibTestClient(ts *httptest.Server) NibClient {
	return nibclient.New(ts.URL, nibTestToken)
}

func newNibProxyServer(t *testing.T, client NibClient, workers WorkerLister) *Server {
	t.Helper()
	srv, err := New(Config{
		PublicAddr: "127.0.0.1:0",
		DevMode:    true,
		NibClient:  client,
		Workers:    workers,
	})
	require.NoError(t, err)
	return srv
}

func doNibProxyRequest(t *testing.T, srv *Server, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, reader)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	srv.PublicHandler().ServeHTTP(rec, req)
	return rec
}

type nibTestFailingLister struct{}

func (nibTestFailingLister) ListProcesses(context.Context, *registry.ListProcessesReq) (*registry.ListProcessesResp, error) {
	return nil, fmt.Errorf("legacy registry must not be called when NibClient is configured")
}

type nibTestRunBackend struct {
	Backend
	runs        []run.RunSummary
	listErr     error
	decisionErr error
	stateErr    error
}

func (b nibTestRunBackend) ListRuns(context.Context, *run.ListRunsReq) (*run.ListRunsResp, error) {
	if b.listErr != nil {
		return nil, b.listErr
	}
	return &run.ListRunsResp{Runs: b.runs}, nil
}

func (b nibTestRunBackend) ListDecisions(context.Context, string, *run.ListDecisionsReq) (*run.ListDecisionsResp, error) {
	if b.decisionErr != nil {
		return nil, b.decisionErr
	}
	return &run.ListDecisionsResp{}, nil
}

func (b nibTestRunBackend) GetRunState(context.Context, string) (*run.GetRunStateResp, error) {
	if b.stateErr != nil {
		return nil, b.stateErr
	}
	return &run.GetRunStateResp{Status: run.RunStatusRunning}, nil
}

// nibTestStateBackend records every legacy backend decision/run call so tests can prove that a
// configured NibClient owns decision membership and writes while the backend is only consulted for
// run topology and node presentation enrichment.
type nibTestStateBackend struct {
	Backend

	mu              sync.Mutex
	runStates       map[string]*run.GetRunStateResp
	nodeStates      map[string]*run.GetNodeStateResp
	legacyDecisions map[string][]run.DecisionCard
	nibTrapMetadata map[string][]run.DecisionCard
	decisionErr     error
	listRunsCalls   int
	listDecCalls    int
	submitCalls     int
	trapSubmitCalls int
	trapListCalls   int
	getStateCalls   int
	getNodeCalls    int

	admissionResp    *run.BeginSchedulingAdmissionResp
	admissionErr     error
	admissionRunIDs  []string
	admissionEnded   int
	admissionEndedID []string
}

func (b *nibTestStateBackend) BeginSchedulingAdmission(_ context.Context, req *run.BeginSchedulingAdmissionReq) (*run.BeginSchedulingAdmissionResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if req != nil {
		b.admissionRunIDs = append(b.admissionRunIDs, req.RunID)
	}
	if b.admissionErr != nil {
		return nil, b.admissionErr
	}
	if b.admissionResp != nil {
		cp := *b.admissionResp
		return &cp, nil
	}
	return &run.BeginSchedulingAdmissionResp{Granted: true, LeaseID: "test-admission-lease"}, nil
}

func (b *nibTestStateBackend) EndSchedulingAdmission(_ context.Context, req *run.EndSchedulingAdmissionReq) (*run.EndSchedulingAdmissionResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.admissionEnded++
	if req != nil {
		b.admissionEndedID = append(b.admissionEndedID, req.LeaseID)
	}
	return &run.EndSchedulingAdmissionResp{OK: true}, nil
}

func (b *nibTestStateBackend) GetSystemPauseStatus(context.Context) (*run.SystemPauseResp, error) {
	return &run.SystemPauseResp{Paused: false}, nil
}

func (b *nibTestStateBackend) GetRunState(_ context.Context, runID string) (*run.GetRunStateResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.getStateCalls++
	st, ok := b.runStates[runID]
	if !ok {
		return nil, run.ErrRunNotFound
	}
	cp := *st
	cp.Nodes = append([]run.NodeRunSummary(nil), st.Nodes...)
	return &cp, nil
}

func (b *nibTestStateBackend) GetNodeState(_ context.Context, runID, nodeAddr string) (*run.GetNodeStateResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.getNodeCalls++
	if ns, ok := b.nodeStates[runID+"|"+nodeAddr]; ok {
		cp := *ns
		cp.DecisionCards = append([]run.DecisionCard(nil), ns.DecisionCards...)
		return &cp, nil
	}
	return &run.GetNodeStateResp{RunID: runID, NodeAddr: nodeAddr}, nil
}

func (b *nibTestStateBackend) ListRuns(context.Context, *run.ListRunsReq) (*run.ListRunsResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.listRunsCalls++
	return &run.ListRunsResp{}, nil
}

func (b *nibTestStateBackend) ListDecisions(_ context.Context, runID string, req *run.ListDecisionsReq) (*run.ListDecisionsResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.listDecCalls++
	if b.decisionErr != nil {
		return nil, b.decisionErr
	}
	decisions := append([]run.DecisionCard(nil), b.legacyDecisions[runID]...)
	decisions = append(decisions, b.nibTrapMetadata[runID]...)
	if req != nil && strings.TrimSpace(req.NodeAddr) != "" {
		scoped := make([]run.DecisionCard, 0, len(decisions))
		for _, card := range decisions {
			if card.NodeAddr == req.NodeAddr {
				scoped = append(scoped, card)
			}
		}
		decisions = scoped
	}
	return &run.ListDecisionsResp{Decisions: decisions}, nil
}

func (b *nibTestStateBackend) SubmitDecision(context.Context, string, string, *run.SubmitDecisionReq) (*run.SubmitDecisionResp, error) {
	b.mu.Lock()
	b.submitCalls++
	b.mu.Unlock()
	return nil, errors.New("legacy SubmitDecision must not be called when NibClient is configured")
}

func (b *nibTestStateBackend) SubmitTrapDecision(context.Context, string, *run.SubmitTrapDecisionReq) (*run.SubmitTrapDecisionResp, error) {
	b.mu.Lock()
	b.trapSubmitCalls++
	b.mu.Unlock()
	return nil, errors.New("legacy SubmitTrapDecision must not be called when NibClient is configured")
}

func (b *nibTestStateBackend) ListNodeTrapDecisions(_ context.Context, runID, nodeAddr string) (*run.ListDecisionsResp, error) {
	b.mu.Lock()
	b.trapListCalls++
	b.mu.Unlock()
	return &run.ListDecisionsResp{Decisions: []run.DecisionCard{{
		CardID:   "legacy-trap",
		RunID:    runID,
		NodeAddr: nodeAddr,
		Kind:     run.DecisionKindTrapHuman,
		Status:   run.DecisionStatusPending,
	}}}, nil
}

func (b *nibTestStateBackend) trapListCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.trapListCalls
}

func (b *nibTestStateBackend) calls() (listRuns, listDecisions, submit, trapSubmit, getState, getNode int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.listRunsCalls, b.listDecCalls, b.submitCalls, b.trapSubmitCalls, b.getStateCalls, b.getNodeCalls
}

func nibTestWorkersFixture() []nibclient.WorkerView {
	return []nibclient.WorkerView{
		{
			ProcessID:              "gpu-1",
			AppID:                  "sofa-worker",
			Status:                 string(registry.StatusHealthy),
			ActiveSlots:            1,
			MaxConcurrency:         2,
			TotalMilliCPU:          8000,
			AllocatableMilliCPU:    8000,
			TotalMemoryBytes:       32 << 30,
			AllocatableMemoryBytes: 32 << 30,
			AllowHostSandbox:       true,
			Attributes: map[string]string{
				"runtime":         "docker,podman",
				"cpu.nested_virt": "true",
				"env.SECRET":      "must-not-leak",
			},
			Devices: []sched.NodeDeviceGroup{{
				Vendor:     "nvidia",
				Type:       "gpu",
				Model:      "A100",
				Attributes: map[string]string{"memory": "42949672960", "is_mig": "false"},
				Instances:  []sched.DeviceInstance{{ID: "GPU-aaaa", Healthy: true}},
			}},
			Taints: []string{"upgrading", "canary"},
		},
		{
			ProcessID:  "dead-1",
			AppID:      "sofa-worker",
			Status:     string(registry.StatusDead),
			Attributes: map[string]string{"runtime": "docker"},
			Taints:     []string{},
		},
	}
}

func TestNibProxyWorkersAndTaintsUseNibClient(t *testing.T) {
	state := newNibTestHTTP(nibTestWorkersFixture(), nil, nil)
	ts := startNibTestHTTP(t, state)
	srv := newNibProxyServer(t, nibTestClient(ts), nibTestFailingLister{})

	rec := doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/workers?include_dead=true", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var fleet WorkersResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &fleet))
	require.Len(t, fleet.Workers, 2)
	assert.Equal(t, 2, fleet.PendingQueueDepth)
	assert.Equal(t, []string{"dead-1", "gpu-1"}, []string{fleet.Workers[0].ProcessID, fleet.Workers[1].ProcessID})

	gpu := fleet.Workers[1]
	assert.Equal(t, "gpu-1", gpu.ProcessID)
	assert.Equal(t, "sofa-worker", gpu.AppID)
	assert.Equal(t, "HEALTHY", gpu.Status)
	assert.True(t, gpu.AllowHostSandbox)
	assert.Equal(t, []string{"docker", "host", "podman"}, gpu.SupportedRuntimes)
	assert.True(t, gpu.NestedVirt)
	assert.Equal(t, int64(8000), gpu.Resources.AllocatableMilliCPU)
	assert.Equal(t, 1, gpu.Resources.ActiveSlots)
	assert.Equal(t, []string{"canary", "upgrading"}, gpu.Taints)
	require.Len(t, gpu.Devices, 1)
	assert.Equal(t, "GPU-aaaa", gpu.Devices[0].ID)
	assert.Equal(t, uint64(42949672960), gpu.Devices[0].MemoryBytes)
	assert.NotContains(t, gpu.Attributes, "env.SECRET")
	assert.NotNil(t, gpu.ActiveLeases)
	require.NotEmpty(t, state.workerQueries)
	assert.Equal(t, 1, state.workerQueryCount())
	assert.Equal(t, "true", state.workerQueries[0].Get("include_dead"))
	assert.Equal(t, "Bearer "+state.token(), state.authHeaders[0])

	rec = doNibProxyRequest(t, srv, http.MethodPut, "/api/v1/workers/gpu-1/taints", `{"taints":["upgrading","canary"]}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var putResp WorkerTaintsResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &putResp))
	assert.Equal(t, "gpu-1", putResp.ProcessID)
	assert.Equal(t, "HEALTHY", putResp.Status)
	assert.Equal(t, []string{"canary", "upgrading"}, putResp.Taints)
	assert.Equal(t, []string{"canary", "upgrading"}, putResp.PreviousTaints)
	assert.Equal(t, 1, putResp.ActiveSlots)
	assert.Equal(t, 2, putResp.MaxConcurrency)
	assert.False(t, putResp.Drained)
	require.Len(t, state.taintCalls, 1)
	assert.Equal(t, http.MethodPut, state.taintCalls[0].Method)
	assert.Equal(t, registry.TaintUpdateModeSet, state.taintCalls[0].Req.Mode)
	assert.Equal(t, []string{"upgrading", "canary"}, state.taintCalls[0].Req.Taints)

	rec = doNibProxyRequest(t, srv, http.MethodPatch, "/api/v1/workers/gpu-1/taints",
		`{"add":["gpu"],"remove":["canary"]}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var patchResp WorkerTaintsResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &patchResp))
	assert.Equal(t, []string{"gpu", "upgrading"}, patchResp.Taints)
	assert.Equal(t, []string{"canary", "upgrading"}, patchResp.PreviousTaints)
	require.Len(t, state.taintCalls, 2)
	assert.Equal(t, registry.TaintUpdateModeAdd, state.taintCalls[1].Req.Mode)
	assert.Equal(t, []string{"gpu"}, state.taintCalls[1].Req.Add)
	assert.Equal(t, []string{"canary"}, state.taintCalls[1].Req.Remove)

	updatesBeforeNoop := state.taintCallCount()
	rec = doNibProxyRequest(t, srv, http.MethodPatch, "/api/v1/workers/gpu-1/taints", `{}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var noopResp WorkerTaintsResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &noopResp))
	assert.Equal(t, []string{"gpu", "upgrading"}, noopResp.Taints)
	assert.Equal(t, updatesBeforeNoop, state.taintCallCount(), "empty PATCH must not call UpdateWorkerTaints")

	assert.Equal(t, http.StatusConflict,
		doNibProxyRequest(t, srv, http.MethodPut, "/api/v1/workers/dead-1/taints", `{"taints":["x"]}`).Code)
	assert.Equal(t, http.StatusNotFound,
		doNibProxyRequest(t, srv, http.MethodPut, "/api/v1/workers/ghost/taints", `{"taints":["x"]}`).Code)
}

func nibTestDecisionsFixture() []nibclient.Decision {
	created := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
	answered := created.Add(time.Minute)
	return []nibclient.Decision{
		{
			ID: "dec-1",
			OwnerRef: model.OwnerRef{
				Namespace:     "sofa",
				Kind:          "sofa.node",
				ID:            "run-1",
				SubID:         "worker.trap",
				CorrelationID: "trap-human:0:2",
			},
			Status:    "PENDING",
			Prompt:    "Approve release?",
			CreatedAt: created,
		},
		{
			ID: "dec-2",
			OwnerRef: model.OwnerRef{
				Namespace:     "sofa",
				Kind:          "sofa.node",
				ID:            "run-2",
				SubID:         "worker.other",
				CorrelationID: "trap-human:0:1",
			},
			Status:     "ANSWERED",
			Prompt:     "Ship build?",
			Answer:     json.RawMessage(`{"selected_option":"approve","answer_text":"looks good"}`),
			CreatedAt:  created,
			AnsweredAt: answered,
		},
	}
}

func TestNibProxyDecisionsUseNibClientWithoutBackend(t *testing.T) {
	state := newNibTestHTTP(nil, nibTestDecisionsFixture(), nil)
	ts := startNibTestHTTP(t, state)
	srv := newNibProxyServer(t, nibTestClient(ts), nil)

	rec := doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/decisions?status=PENDING", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var listed struct {
		Decisions []decisionCardView `json:"decisions"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &listed))
	require.Len(t, listed.Decisions, 1)
	card := listed.Decisions[0]
	assert.Equal(t, "dec-1", card.CardID)
	assert.Equal(t, "run-1", card.RunID)
	assert.Equal(t, "worker.trap", card.NodeAddr)
	assert.Equal(t, "Approve release?", card.Question)
	assert.Equal(t, "PENDING", string(card.Status))
	assert.Equal(t, "release-gate", string(card.Category))
	assert.Equal(t, "P0", card.Priority)
	assert.Equal(t, "default", card.Namespace)
	assert.Equal(t, uint64(2), card.Epoch)

	rec = doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/decisions/dec-1?run=run-1", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var detail decisionCardView
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &detail))
	assert.Equal(t, "dec-1", detail.CardID)
	assert.Equal(t, "P0", detail.Priority)

	rec = doNibProxyRequest(t, srv, http.MethodPost, "/api/v1/decisions/dec-1/respond",
		`{"run_id":"run-1","node_addr":"worker.trap","selected_option":"approve","answer_text":"ship it"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resolved run.SubmitTrapDecisionResp
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resolved))
	assert.True(t, resolved.Accepted)
	assert.Equal(t, "dec-1", resolved.Card.CardID)
	assert.Equal(t, "ANSWERED", string(resolved.Card.Status))
	assert.Equal(t, "approve", resolved.Card.SelectedOption)
	assert.Equal(t, "ship it", resolved.Card.AnswerText)
	require.Len(t, state.answerCalls, 1)
	assert.Equal(t, "dec-1", state.answerCalls[0].ID)
	var answerPayload map[string]any
	require.NoError(t, json.Unmarshal(state.answerCalls[0].Req.Answer, &answerPayload))
	assert.Equal(t, "approve", answerPayload["selected_option"])
	assert.Equal(t, "ship it", answerPayload["answer_text"])

	assert.Equal(t, http.StatusNotFound,
		doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/decisions/missing", "").Code)
}

func TestNibProxyDecisionsSurfaceNibErrorsWithLegacyBackend(t *testing.T) {
	state := newNibTestHTTP(nil, nibTestDecisionsFixture(), nil)
	ts := startNibTestHTTP(t, state)
	srv, err := New(Config{
		PublicAddr: "127.0.0.1:0",
		DevMode:    true,
		NibClient:  nibTestClient(ts),
		Backend: nibTestRunBackend{runs: []run.RunSummary{{
			RunID:  "run-1",
			Status: run.RunStatusRunning,
		}}},
	})
	require.NoError(t, err)
	state.fail(http.MethodGet, "/api/v1/decisions", http.StatusServiceUnavailable,
		"DECISION_STORE_UNAVAILABLE", "decision center unavailable")

	for _, path := range []string{"/api/v1/decisions", "/api/v1/decisions?run=run-1"} {
		rec := doNibProxyRequest(t, srv, http.MethodGet, path, "")
		assert.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "decision center unavailable")
	}
}

func TestNibProxyRunScopedDecisionLookupStaysWithinRun(t *testing.T) {
	state := newNibTestHTTP(nil, nibTestDecisionsFixture(), nil)
	ts := startNibTestHTTP(t, state)
	srv := newNibProxyServer(t, nibTestClient(ts), nil)

	rec := doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/decisions/dec-1?run=run-2", "")
	assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
}

func TestNibProxyCreateDecisionForwardsToNibClient(t *testing.T) {
	state := newNibTestHTTP(nil, nil, nil)
	ts := startNibTestHTTP(t, state)
	proxy := newNibProxy(nibTestClient(ts), nil)
	req := nibclient.CreateDecisionRequest{
		ID: "dec-new",
		OwnerRef: model.OwnerRef{
			Namespace: "sofa",
			Kind:      "sofa.node",
			ID:        "run-1",
			SubID:     "worker.trap",
		},
		Prompt: "Approve deployment?",
	}

	created, apiErr := proxy.createDecision(context.Background(), req)
	require.Nil(t, apiErr)
	require.NotNil(t, created)
	assert.Equal(t, "dec-new", created.ID)
	assert.Equal(t, "PENDING", created.Status)
	assert.Equal(t, "Approve deployment?", created.Prompt)
	require.Len(t, state.createCalls, 1)
	assert.Equal(t, req.ID, state.createCalls[0].ID)
	assert.Equal(t, req.OwnerRef, state.createCalls[0].OwnerRef)
	assert.Equal(t, req.Prompt, state.createCalls[0].Prompt)
}

func TestNibProxyTaskStatusCacheForwardingAndInvalidation(t *testing.T) {
	tasks := map[string]task.GetTaskResp{
		nibTestTaskKey("task-1", 2): {Found: true, Generation: 2, Status: model.TaskStatusRunning},
		nibTestTaskKey("task-1", 3): {Found: true, Generation: 3, Status: model.TaskStatusSucceeded},
	}
	state := newNibTestHTTP(nil, nil, tasks)
	ts := startNibTestHTTP(t, state)
	proxy := newNibProxy(nibTestClient(ts), nil)
	ctx := context.Background()

	first, apiErr := proxy.getTask(ctx, "task-1", 2)
	require.Nil(t, apiErr)
	require.NotNil(t, first)
	assert.True(t, first.Found)
	assert.Equal(t, model.TaskStatusRunning, first.Status)
	assert.Equal(t, 1, state.taskCallCount())
	require.Len(t, state.taskCalls, 1)
	assert.Equal(t, uint64(2), state.taskCalls[0].Generation)

	first.Status = model.TaskStatusFailed
	second, apiErr := proxy.getTask(ctx, "task-1", 2)
	require.Nil(t, apiErr)
	assert.Equal(t, model.TaskStatusRunning, second.Status, "cached response must be cloned")
	assert.Equal(t, 1, state.taskCallCount(), "second read must be a cache hit")

	third, apiErr := proxy.getTask(ctx, "task-1", 3)
	require.Nil(t, apiErr)
	assert.Equal(t, model.TaskStatusSucceeded, third.Status)
	assert.Equal(t, 2, state.taskCallCount(), "a different generation must bypass the cache")

	proxy.invalidateTask("task-1")
	_, apiErr = proxy.getTask(ctx, "task-1", 2)
	require.Nil(t, apiErr)
	assert.Equal(t, 3, state.taskCallCount(), "invalidation must force a fresh nib read")

	state.fail(http.MethodGet, "/api/v1/tasks/missing", http.StatusNotFound, "TASK_NOT_FOUND", "task missing")
	missing, apiErr := proxy.getTask(ctx, "missing", 1)
	assert.Nil(t, missing)
	require.NotNil(t, apiErr)
	assert.Equal(t, http.StatusNotFound, apiErr.Status)
	assert.Contains(t, fmt.Sprint(apiErr.Payload), "task missing")

	unavailable := newNibProxy(nil, nil)
	_, apiErr = unavailable.getTask(ctx, "task-1", 1)
	require.NotNil(t, apiErr)
	assert.Equal(t, http.StatusServiceUnavailable, apiErr.Status)
}

type nibTestClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *nibTestClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *nibTestClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

type nibTestTaskReader struct {
	mu       sync.Mutex
	calls    int
	statuses map[uint64]model.TaskStatus
}

func (r *nibTestTaskReader) GetTask(_ context.Context, _ string, generation uint64) (*task.GetTaskResp, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	return &task.GetTaskResp{Found: true, Generation: generation, Status: r.statuses[generation]}, nil
}

func (r *nibTestTaskReader) callCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

func TestNibTaskStateCacheUsesActiveAndTerminalTTLs(t *testing.T) {
	clock := &nibTestClock{now: time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)}
	reader := &nibTestTaskReader{statuses: map[uint64]model.TaskStatus{
		1: model.TaskStatusRunning,
		2: model.TaskStatusSucceeded,
	}}
	cache := NewTaskStateCache(reader, StateCacheOptions{
		ActiveTTL:   time.Second,
		TerminalTTL: time.Minute,
		Clock:       clock.Now,
	})
	ctx := context.Background()

	_, err := cache.GetTask(ctx, "task-1", 1)
	require.NoError(t, err)
	_, err = cache.GetTask(ctx, "task-1", 1)
	require.NoError(t, err)
	assert.Equal(t, 1, reader.callCount())

	clock.Advance(2 * time.Second)
	_, err = cache.GetTask(ctx, "task-1", 1)
	require.NoError(t, err)
	assert.Equal(t, 2, reader.callCount(), "active snapshots refresh after ActiveTTL")

	_, err = cache.GetTask(ctx, "task-1", 2)
	require.NoError(t, err)
	_, err = cache.GetTask(ctx, "task-1", 2)
	require.NoError(t, err)
	assert.Equal(t, 3, reader.callCount())

	clock.Advance(10 * time.Second)
	_, err = cache.GetTask(ctx, "task-1", 2)
	require.NoError(t, err)
	assert.Equal(t, 3, reader.callCount(), "terminal snapshots stay cached within TerminalTTL")

	cache.InvalidateTask("task-1")
	_, err = cache.GetTask(ctx, "task-1", 2)
	require.NoError(t, err)
	assert.Equal(t, 4, reader.callCount(), "invalidation fences both active and terminal entries")
}

func TestNibProxyErrorMappingPreservesRESTStatusSemantics(t *testing.T) {
	state := newNibTestHTTP(nibTestWorkersFixture(), nil, nil)
	ts := startNibTestHTTP(t, state)
	srv := newNibProxyServer(t, nibTestClient(ts), nil)

	cases := []struct {
		status int
		code   string
		msg    string
	}{
		{http.StatusNotFound, "WORKER_NOT_FOUND", "worker missing"},
		{http.StatusConflict, "WORKER_DEAD", "worker is dead"},
		{http.StatusServiceUnavailable, "REGISTRY_DOWN", "registry unavailable"},
		{http.StatusInternalServerError, "REGISTRY_ERROR", "boom"},
	}
	for _, tc := range cases {
		state.fail(http.MethodGet, "/api/v1/workers", tc.status, tc.code, tc.msg)
		rec := doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/workers", "")
		assert.Equal(t, tc.status, rec.Code, rec.Body.String())
		var payload map[string]any
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &payload))
		assert.Equal(t, tc.msg, payload["error"])
		assert.Equal(t, tc.code, payload["code"])
	}

	state.mu.Lock()
	delete(state.failures, http.MethodGet+" /api/v1/workers")
	state.mu.Unlock()

	closed := httptest.NewServer(state.handler())
	closedURL := closed.URL
	closed.Close()
	transportSrv := newNibProxyServer(t, nibclient.New(closedURL, nibTestToken), nil)
	start := time.Now()
	rec := doNibProxyRequest(t, transportSrv, http.MethodGet, "/api/v1/workers", "")
	assert.Equal(t, http.StatusBadGateway, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "nib client error")
	assert.Less(t, time.Since(start), 5*time.Second)
}

func TestNibProxyRunStateAggregatesTaskStatusFromNibClient(t *testing.T) {
	const (
		runID    = "run-task-state"
		nodeAddr = "worker.one"
		taskID   = "task-one"
	)
	state := newNibTestHTTP(nil, []nibclient.Decision{{
		ID: "dec-task",
		OwnerRef: model.OwnerRef{
			Namespace: "sofa",
			Kind:      "sofa.node",
			ID:        runID,
			SubID:     nodeAddr,
		},
		TaskID:     taskID,
		Generation: 2,
		Status:     "PENDING",
		Prompt:     "Approve?",
	}}, map[string]task.GetTaskResp{
		nibTestTaskKey(taskID, 2): {
			Found:          true,
			Generation:     2,
			Status:         model.TaskStatusRunning,
			ControlVersion: 7,
		},
	})
	ts := startNibTestHTTP(t, state)
	backend := &nibTestStateBackend{
		runStates: map[string]*run.GetRunStateResp{
			runID: {
				RunID:     runID,
				Namespace: "team-a",
				Status:    run.RunStatusRunning,
				Nodes: []run.NodeRunSummary{{
					Address:          nodeAddr,
					CanonicalAddress: nodeAddr,
					Kind:             "worker",
					Status:           run.StatusPending,
					TaskID:           taskID,
					Generation:       2,
				}},
			},
		},
		nodeStates: map[string]*run.GetNodeStateResp{
			runID + "|" + nodeAddr: {
				RunID:        runID,
				NodeAddr:     nodeAddr,
				Status:       run.StatusPending,
				CurrentEpoch: 3,
			},
		},
	}
	srv, err := New(Config{
		PublicAddr: "127.0.0.1:0",
		DevMode:    true,
		NibClient:  nibTestClient(ts),
		Backend:    backend,
	})
	require.NoError(t, err)

	rec := doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/runs/"+runID, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var detail RunDetailResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &detail))
	require.Len(t, detail.Nodes, 1)
	assert.Equal(t, run.StatusRunning, detail.Nodes[0].Status)
	assert.Equal(t, uint64(7), detail.Nodes[0].ControlVersion)
	assert.Equal(t, 1, state.taskCallCount())
	state.mu.Lock()
	require.Len(t, state.taskCalls, 1)
	assert.Equal(t, taskID, state.taskCalls[0].TaskID)
	assert.Equal(t, uint64(2), state.taskCalls[0].Generation)
	state.mu.Unlock()

	rec = doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/runs/"+runID, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, 1, state.taskCallCount(), "task status must be cached between reads")

	state.mu.Lock()
	state.tasks[nibTestTaskKey(taskID, 2)] = task.GetTaskResp{
		Found:          true,
		Generation:     2,
		Status:         model.TaskStatusWaitingHuman,
		ControlVersion: 8,
		Reason:         "approval required",
	}
	state.mu.Unlock()
	rec = doNibProxyRequest(t, srv, http.MethodPost, "/api/v1/decisions/dec-task/respond",
		`{"run_id":"`+runID+`","node_addr":"`+nodeAddr+`","selected_option":"approve"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	rec = doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/runs/"+runID, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	detail = RunDetailResponse{}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &detail))
	require.Len(t, detail.Nodes, 1)
	assert.Equal(t, run.StatusWaitingHuman, detail.Nodes[0].Status)
	assert.Equal(t, "approval required", detail.Nodes[0].ErrorMessage)
	assert.Equal(t, uint64(8), detail.Nodes[0].ControlVersion)
	assert.Equal(t, 3, state.taskCallCount(),
		"decision answer must invalidate stale task cache and re-verify task state")

	rec = doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/runs/"+runID+"/nodes/"+nodeAddr, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var nodeDetail NodeDetailResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &nodeDetail))
	assert.Equal(t, run.StatusWaitingHuman, nodeDetail.Status)
	assert.Equal(t, "approval required", nodeDetail.LastError)
	require.NotNil(t, nodeDetail.Summary)
	assert.Equal(t, run.StatusWaitingHuman, nodeDetail.Summary.Status)
	assert.Equal(t, 3, state.taskCallCount(), "node read must reuse the fresh cached task snapshot")
}

func TestNibProxyRunStateSurfacesTaskErrorsAndToleratesMissingTasks(t *testing.T) {
	state := newNibTestHTTP(nil, nil, nil)
	state.fail(http.MethodGet, "/api/v1/tasks/task-bad", http.StatusServiceUnavailable,
		"TASK_UNAVAILABLE", "task actor unavailable")
	ts := startNibTestHTTP(t, state)
	backend := &nibTestStateBackend{
		runStates: map[string]*run.GetRunStateResp{
			"run-bad": {
				RunID: "run-bad",
				Nodes: []run.NodeRunSummary{{
					Address:          "worker.bad",
					CanonicalAddress: "worker.bad",
					Kind:             "worker",
					Status:           run.StatusRunning,
					TaskID:           "task-bad",
					Generation:       1,
				}},
			},
			"run-missing": {
				RunID: "run-missing",
				Nodes: []run.NodeRunSummary{{
					Address:          "worker.gone",
					CanonicalAddress: "worker.gone",
					Kind:             "worker",
					Status:           run.StatusSucceeded,
					TaskID:           "task-missing",
					Generation:       1,
				}},
			},
		},
	}
	srv, err := New(Config{
		PublicAddr: "127.0.0.1:0",
		DevMode:    true,
		NibClient:  nibTestClient(ts),
		Backend:    backend,
	})
	require.NoError(t, err)

	for _, path := range []string{"/api/v1/runs/run-bad", "/api/v1/runs/run-bad/nodes/worker.bad"} {
		rec := doNibProxyRequest(t, srv, http.MethodGet, path, "")
		assert.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "task actor unavailable")
	}

	rec := doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/runs/run-missing", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var detail RunDetailResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &detail))
	require.Len(t, detail.Nodes, 1)
	assert.Equal(t, run.StatusSucceeded, detail.Nodes[0].Status,
		"a reaped nib task must preserve the RunActor projection")
}

func TestNibProxyDecisionRestNeverFallsBackToLegacyBackend(t *testing.T) {
	created := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
	state := newNibTestHTTP(nil, []nibclient.Decision{{
		ID: "dec-nib",
		OwnerRef: model.OwnerRef{
			Namespace: "sofa",
			Kind:      "sofa.node",
			ID:        "run-1",
			SubID:     "worker.one",
		},
		Status:    "PENDING",
		Prompt:    "Approve?",
		CreatedAt: created,
	}}, nil)
	ts := startNibTestHTTP(t, state)
	backend := &nibTestStateBackend{
		runStates: map[string]*run.GetRunStateResp{
			"run-1": {
				RunID:     "run-1",
				Namespace: "team-a",
				Status:    run.RunStatusWaitingHuman,
				Nodes: []run.NodeRunSummary{{
					Address:          "worker.one",
					CanonicalAddress: "worker.one",
					Kind:             "worker",
					Status:           run.StatusWaitingHuman,
				}},
			},
		},
		nodeStates: map[string]*run.GetNodeStateResp{
			"run-1|worker.one": {
				RunID:    "run-1",
				NodeAddr: "worker.one",
				Status:   run.StatusWaitingHuman,
				DecisionCards: []run.DecisionCard{{
					CardID:   "dec-nib",
					RunID:    "run-1",
					NodeAddr: "worker.one",
					Context:  "presentation context",
					Options:  []string{"approve", "reject"},
					Category: run.DecisionCategory("architecture"),
				}},
			},
		},
		legacyDecisions: map[string][]run.DecisionCard{
			"run-1": {{
				CardID:   "dec-legacy",
				RunID:    "run-1",
				NodeAddr: "worker.one",
				Status:   run.DecisionStatusPending,
				Question: "legacy only",
			}},
		},
	}
	srv, err := New(Config{
		PublicAddr: "127.0.0.1:0",
		DevMode:    true,
		NibClient:  nibTestClient(ts),
		Backend:    backend,
	})
	require.NoError(t, err)

	rec := doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/decisions", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var listed struct {
		Decisions []decisionCardView `json:"decisions"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &listed))
	require.Len(t, listed.Decisions, 1)
	assert.Equal(t, "dec-nib", listed.Decisions[0].CardID)
	assert.Equal(t, "team-a", listed.Decisions[0].Namespace)
	assert.Equal(t, "presentation context", listed.Decisions[0].Context)
	assert.Equal(t, []string{"approve", "reject"}, listed.Decisions[0].Options)
	assert.Equal(t, run.DecisionCategory("architecture"), listed.Decisions[0].Category)

	rec = doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/decisions/dec-legacy", "")
	assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	rec = doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/decisions/dec-legacy?run=run-1", "")
	assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())

	listRuns, listDec, submit, trapSubmit, getState, getNode := backend.calls()
	assert.Zero(t, listRuns, "decision list must not enumerate legacy runs")
	assert.Zero(t, listDec, "nib decisions must never merge legacy ListDecisions")
	assert.Zero(t, submit)
	assert.Zero(t, trapSubmit)
	assert.GreaterOrEqual(t, getState, 1, "run topology enrichment remains allowed")
	assert.GreaterOrEqual(t, getNode, 1, "presentation enrichment remains allowed")

	rec = doNibProxyRequest(t, srv, http.MethodPost, "/api/v1/decisions/missing/respond",
		`{"run_id":"run-1","node_addr":"worker.one","selected_option":"approve"}`)
	assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "decision not found")
	listRuns, listDec, submit, trapSubmit, _, _ = backend.calls()
	assert.Zero(t, listRuns)
	assert.Zero(t, listDec)
	assert.Zero(t, submit, "nib 404 must not fall back to legacy SubmitDecision")
	assert.Zero(t, trapSubmit, "nib 404 must not fall back to legacy SubmitTrapDecision")

	rec = doNibProxyRequest(t, srv, http.MethodPost, "/api/v1/decisions/missing/respond",
		`{"selected_option":"approve"}`)
	assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	listRuns, listDec, submit, trapSubmit, _, _ = backend.calls()
	assert.Zero(t, listRuns, "owner lookup misses must not scan legacy runs")
	assert.Zero(t, listDec, "owner lookup misses must not scan legacy decisions")
	assert.Zero(t, submit)
	assert.Zero(t, trapSubmit)

	rec = doNibProxyRequest(t, srv, http.MethodPost, "/api/v1/decisions/dec-nib/respond",
		`{"run_id":"run-1","node_addr":"worker.one","selected_option":"approve"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Len(t, state.answerCalls, 1, "missing decisions must never reach the nib answer endpoint")
	assert.Equal(t, "dec-nib", state.answerCalls[0].ID)
	listRuns, listDec, submit, trapSubmit, _, _ = backend.calls()
	assert.Zero(t, listRuns)
	assert.Zero(t, listDec)
	assert.Zero(t, submit)
	assert.Zero(t, trapSubmit)
}

// --- QC rework regressions against the real nib HTTP handler -----------------

type recordingNibClient struct {
	NibClient
	mu          sync.Mutex
	listFilters []nibclient.DecisionFilter
	answerIDs   []string
	answerReqs  []nibclient.AnswerDecisionRequest
}

func (c *recordingNibClient) ListDecisions(ctx context.Context, filters ...nibclient.DecisionFilter) (*nibclient.ListDecisionsResponse, error) {
	c.mu.Lock()
	if len(filters) > 0 {
		c.listFilters = append(c.listFilters, filters[0])
	} else {
		c.listFilters = append(c.listFilters, nibclient.DecisionFilter{})
	}
	c.mu.Unlock()
	return c.NibClient.ListDecisions(ctx, filters...)
}

func (c *recordingNibClient) AnswerDecision(ctx context.Context, decisionID string, req nibclient.AnswerDecisionRequest) (*nibclient.AnswerDecisionResponse, error) {
	c.mu.Lock()
	c.answerIDs = append(c.answerIDs, decisionID)
	c.answerReqs = append(c.answerReqs, req)
	c.mu.Unlock()
	return c.NibClient.AnswerDecision(ctx, decisionID, req)
}

func (c *recordingNibClient) decisionFilters() []nibclient.DecisionFilter {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]nibclient.DecisionFilter(nil), c.listFilters...)
}

func (c *recordingNibClient) lastAnswer() (string, nibclient.AnswerDecisionRequest) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.answerReqs) == 0 {
		return "", nibclient.AnswerDecisionRequest{}
	}
	return c.answerIDs[len(c.answerIDs)-1], c.answerReqs[len(c.answerReqs)-1]
}

type nibTestServerTaskClient struct {
	mu            sync.Mutex
	tasks         map[string]task.GetTaskResp
	decisionCalls []task.SubmitDecisionReq
	resumeCalls   int
	resumeStatus  model.TaskStatus
	resumeReject  bool
}

func (c *nibTestServerTaskClient) SubmitTask(context.Context, *task.SubmitTaskReq) (*task.SubmitTaskResp, error) {
	return &task.SubmitTaskResp{Accepted: true}, nil
}

func (c *nibTestServerTaskClient) GetTask(_ context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	resp, ok := c.tasks[nibTestTaskKey(req.TaskID, req.Generation)]
	if !ok {
		return &task.GetTaskResp{Found: false}, nil
	}
	return &resp, nil
}

func (c *nibTestServerTaskClient) PauseTask(context.Context, *task.PauseTaskReq) (*task.PauseTaskResp, error) {
	return &task.PauseTaskResp{Accepted: true}, nil
}

func (c *nibTestServerTaskClient) ResumeTask(context.Context, *task.ResumeTaskReq) (*task.ResumeTaskResp, error) {
	c.mu.Lock()
	c.resumeCalls++
	status := c.resumeStatus
	reject := c.resumeReject
	c.mu.Unlock()
	if reject {
		return &task.ResumeTaskResp{Accepted: false}, nil
	}
	return &task.ResumeTaskResp{Accepted: true, Status: status}, nil
}

func (c *nibTestServerTaskClient) CancelTask(context.Context, *task.CancelTaskReq) (*task.CancelTaskResp, error) {
	return &task.CancelTaskResp{Accepted: true}, nil
}

func (c *nibTestServerTaskClient) AckTaskTerminal(context.Context, *task.AckTaskTerminalReq) (*task.AckTaskTerminalResp, error) {
	return &task.AckTaskTerminalResp{Accepted: true}, nil
}

func (c *nibTestServerTaskClient) SubmitDecision(_ context.Context, req *task.SubmitDecisionReq) (*task.SubmitDecisionResp, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.decisionCalls = append(c.decisionCalls, *req)
	key := nibTestTaskKey(req.TaskID, req.Generation)
	if resp, ok := c.tasks[key]; ok {
		resp.Status = model.TaskStatusDecisionAnswered
		c.tasks[key] = resp
	}
	return &task.SubmitDecisionResp{Accepted: true}, nil
}

func (c *nibTestServerTaskClient) WaitHuman(context.Context, *task.WaitHumanReq) (*task.WaitHumanResp, error) {
	return &task.WaitHumanResp{Accepted: true}, nil
}

func (c *nibTestServerTaskClient) BindLease(context.Context, *task.BindLeaseReq) (*task.BindLeaseResp, error) {
	return &task.BindLeaseResp{}, nil
}

func (c *nibTestServerTaskClient) RecordPendingClaim(context.Context, *task.RecordPendingClaimReq) (*task.RecordPendingClaimResp, error) {
	return &task.RecordPendingClaimResp{Accepted: true}, nil
}

func (c *nibTestServerTaskClient) ClearPendingClaim(context.Context, *task.ClearPendingClaimReq) (*task.ClearPendingClaimResp, error) {
	return &task.ClearPendingClaimResp{Accepted: true}, nil
}

func (c *nibTestServerTaskClient) WorkerDead(context.Context, string, *task.WorkerDeadReq) (*task.WorkerDeadResp, error) {
	return &task.WorkerDeadResp{}, nil
}

type nibTestRealServer struct {
	store *nibserver.MemoryDecisionStore
	tasks *nibTestServerTaskClient
	ts    *httptest.Server
}

func startRealNibTestServer(t *testing.T, seed []nibclient.Decision) *nibTestRealServer {
	t.Helper()
	now := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
	store := nibserver.NewMemoryDecisionStore(func() time.Time { return now })
	for _, decision := range seed {
		store.Put(decision)
	}
	tasks := &nibTestServerTaskClient{tasks: make(map[string]task.GetTaskResp)}
	nibSrv, err := nibserver.New(nibserver.Config{
		PublicAddr:     "127.0.0.1:0",
		InternalAddr:   "127.0.0.1:0",
		APIToken:       nibTestToken,
		BlobSigningKey: []byte("nib-real-server-test-signing-key"),
		Decisions:      store,
		Tasks:          tasks,
		Clock:          func() time.Time { return now },
	})
	require.NoError(t, err)
	ts := httptest.NewServer(nibSrv.PublicHandler())
	t.Cleanup(ts.Close)
	return &nibTestRealServer{store: store, tasks: tasks, ts: ts}
}

func nibTestOwner(runID, nodeAddr string) model.OwnerRef {
	return model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: runID, SubID: nodeAddr}
}

func TestNibProxyDecisionAnswerRejectsMissingAndMismatchedDecision(t *testing.T) {
	owner := nibTestOwner("run-1", "worker.one")
	real := startRealNibTestServer(t, []nibclient.Decision{{
		ID: "dec-real", OwnerRef: owner, Status: "PENDING", Prompt: "Approve?",
	}})
	client := &recordingNibClient{NibClient: nibclient.New(real.ts.URL, nibTestToken)}
	backend := &nibTestStateBackend{
		runStates: map[string]*run.GetRunStateResp{
			"run-1": {
				RunID: "run-1", Namespace: "default", Status: run.RunStatusWaitingHuman,
				Nodes: []run.NodeRunSummary{{
					Address: "worker.one", CanonicalAddress: "worker.one", Kind: "worker", Status: run.StatusWaitingHuman,
				}},
			},
		},
	}
	srv, err := New(Config{PublicAddr: "127.0.0.1:0", DevMode: true, NibClient: client, Backend: backend})
	require.NoError(t, err)

	requests := []struct {
		path string
		body string
	}{
		{"/api/v1/decisions/dec-missing/respond", `{"run_id":"run-1","node_addr":"worker.one","selected_option":"approve"}`},
		{"/api/v1/decisions/dec-real/respond", `{"run_id":"run-2","node_addr":"worker.one","selected_option":"approve"}`},
		{"/api/v1/decisions/dec-real/respond", `{"run_id":"run-1","node_addr":"worker.two","selected_option":"approve"}`},
		{"/api/v1/decisions/dec-real/respond", `{"run_id":"run-2","selected_option":"approve"}`},
	}
	for _, request := range requests {
		rec := doNibProxyRequest(t, srv, http.MethodPost, request.path, request.body)
		assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	}
	_, exists, err := real.store.Get(context.Background(), "dec-missing")
	require.NoError(t, err)
	assert.False(t, exists, "a missing decision must never be created by an answer")
	stored, exists, err := real.store.Get(context.Background(), "dec-real")
	require.NoError(t, err)
	require.True(t, exists)
	assert.Equal(t, "PENDING", stored.Status)
	assert.Empty(t, stored.Answer)
	assert.Empty(t, client.answerIDs, "absent or mismatched targets must never reach the answer endpoint")

	rec := doNibProxyRequest(t, srv, http.MethodPost, "/api/v1/decisions/dec-real/respond",
		`{"run_id":"run-1","node_addr":"worker.one","selected_option":"approve"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	stored, _, err = real.store.Get(context.Background(), "dec-real")
	require.NoError(t, err)
	assert.Equal(t, "ANSWERED", stored.Status)
	require.Len(t, client.answerIDs, 1)
	answeredID, answerReq := client.lastAnswer()
	assert.Equal(t, "dec-real", answeredID)
	require.NotNil(t, answerReq.OwnerRef)
	assert.Equal(t, owner, *answerReq.OwnerRef)
}

func TestNibProxyDecisionsExcludeOtherOwnersAndKinds(t *testing.T) {
	real := startRealNibTestServer(t, []nibclient.Decision{
		{ID: "dec-sofa", OwnerRef: nibTestOwner("run-1", "worker.one"), Status: "PENDING", Prompt: "Sofa"},
		{ID: "dec-other-ns", OwnerRef: model.OwnerRef{Namespace: "other", Kind: "sofa.node", ID: "run-1", SubID: "worker.one"}, Status: "PENDING", Prompt: "Other"},
		{ID: "dec-other-kind", OwnerRef: model.OwnerRef{Namespace: "sofa", Kind: "other.job", ID: "run-1", SubID: "worker.one"}, Status: "PENDING", Prompt: "Other kind"},
	})
	client := &recordingNibClient{NibClient: nibclient.New(real.ts.URL, nibTestToken)}
	backend := &nibTestStateBackend{
		runStates: map[string]*run.GetRunStateResp{
			"run-1": {
				RunID: "run-1", Status: run.RunStatusRunning,
				Nodes: []run.NodeRunSummary{{Address: "worker.one", CanonicalAddress: "worker.one", Kind: "worker", Status: run.StatusRunning}},
			},
		},
	}
	srv, err := New(Config{PublicAddr: "127.0.0.1:0", DevMode: true, NibClient: client, Backend: backend})
	require.NoError(t, err)

	rec := doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/decisions?run=run-1", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var listed struct {
		Decisions []decisionCardView `json:"decisions"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &listed))
	require.Len(t, listed.Decisions, 1)
	assert.Equal(t, "dec-sofa", listed.Decisions[0].CardID)
	filters := client.decisionFilters()
	require.NotEmpty(t, filters)
	for _, filter := range filters {
		assert.Equal(t, "sofa", filter.OwnerNamespace)
		assert.Equal(t, "sofa.node", filter.OwnerKind)
	}

	for _, path := range []string{"/api/v1/decisions/dec-other-ns?run=run-1", "/api/v1/decisions/dec-other-kind?run=run-1"} {
		rec = doNibProxyRequest(t, srv, http.MethodGet, path, "")
		assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	}
	rec = doNibProxyRequest(t, srv, http.MethodPost, "/api/v1/decisions/dec-other-ns/respond",
		`{"run_id":"run-1","node_addr":"worker.one","selected_option":"approve"}`)
	assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	stored, exists, err := real.store.Get(context.Background(), "dec-other-ns")
	require.NoError(t, err)
	require.True(t, exists)
	assert.Equal(t, "PENDING", stored.Status)
	assert.Empty(t, stored.Answer)
	assert.Empty(t, client.answerIDs)
}

func TestNibProxyDecisionAnswerValidationAndStructuredRoundTrip(t *testing.T) {
	owner := nibTestOwner("run-1", "worker.one")
	real := startRealNibTestServer(t, []nibclient.Decision{
		{ID: "dec-simple", OwnerRef: owner, Status: "PENDING", Prompt: "Simple?"},
		{ID: "dec-structured", OwnerRef: owner, Status: "PENDING", Prompt: "Structured?"},
	})
	questions := []nibsession.DecisionQuestion{
		{ID: "db", Question: "Which database?", Options: []string{"postgres", "sqlite"}},
		{ID: "auth", Question: "Which auth?", MultiSelect: true, Options: []string{"oauth2", "saml"}},
	}
	backend := &nibTestStateBackend{
		runStates: map[string]*run.GetRunStateResp{
			"run-1": {
				RunID: "run-1", Status: run.RunStatusWaitingHuman,
				Nodes: []run.NodeRunSummary{{Address: "worker.one", CanonicalAddress: "worker.one", Kind: "worker", Status: run.StatusWaitingHuman}},
			},
		},
		nodeStates: map[string]*run.GetNodeStateResp{
			"run-1|worker.one": {
				RunID: "run-1", NodeAddr: "worker.one", Status: run.StatusWaitingHuman,
				DecisionCards: []run.DecisionCard{{
					CardID: "dec-structured", RunID: "run-1", NodeAddr: "worker.one",
					Kind: run.DecisionKindRequestDecision, Status: run.DecisionStatusPending,
					Context: "choose carefully", Questions: questions,
				}},
			},
		},
	}
	srv, err := New(Config{
		PublicAddr: "127.0.0.1:0", DevMode: true, Backend: backend,
		NibClient: nibclient.New(real.ts.URL, nibTestToken),
	})
	require.NoError(t, err)

	invalid := []struct {
		id   string
		body string
	}{
		{"dec-simple", `{"run_id":"run-1","node_addr":"worker.one"}`},
		{"dec-structured", `{"run_id":"run-1","node_addr":"worker.one","answers":{"bogus":{"text":"x"}}}`},
		{"dec-structured", `{"run_id":"run-1","node_addr":"worker.one","answers":{"db":{"selected_options":["mysql"]}}}`},
		{"dec-structured", `{"run_id":"run-1","node_addr":"worker.one","answers":{"db":{"selected_options":["postgres","sqlite"]}}}`},
		{"dec-structured", `{"run_id":"run-1","node_addr":"worker.one","answers":{}}`},
	}
	for _, tc := range invalid {
		rec := doNibProxyRequest(t, srv, http.MethodPost, "/api/v1/decisions/"+tc.id+"/respond", tc.body)
		assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	}
	for _, id := range []string{"dec-simple", "dec-structured"} {
		stored, exists, getErr := real.store.Get(context.Background(), id)
		require.NoError(t, getErr)
		require.True(t, exists)
		assert.Equal(t, "PENDING", stored.Status, "invalid input must not consume %s", id)
		assert.Empty(t, stored.Answer)
	}

	validBody := `{"run_id":"run-1","node_addr":"worker.one","answers":{` +
		`"db":{"selected_options":["postgres"],"text":"16"},` +
		`"auth":{"selected_options":["oauth2","saml"],"text":"both tiers"}}}`
	rec := doNibProxyRequest(t, srv, http.MethodPost, "/api/v1/decisions/dec-structured/respond", validBody)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resolved run.SubmitTrapDecisionResp
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resolved))
	require.Len(t, resolved.Card.Answers, 2)
	assert.Equal(t, []string{"postgres"}, resolved.Card.Answers["db"].SelectedOptions)
	assert.Equal(t, "16", resolved.Card.Answers["db"].Text)
	assert.Equal(t, []string{"oauth2", "saml"}, resolved.Card.Answers["auth"].SelectedOptions)

	rec = doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/decisions/dec-structured?run=run-1", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var card run.DecisionCard
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &card))
	assert.Equal(t, resolved.Card.Answers, card.Answers)
	assert.NotEmpty(t, card.ResultJSON)
	assert.Equal(t, "choose carefully", card.Context)

	rec = doNibProxyRequest(t, srv, http.MethodPost, "/api/v1/decisions/dec-simple/respond",
		`{"run_id":"run-1","node_addr":"worker.one","answer_text":"free text"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}

func TestNibProxyTaskLinkedDecisionAnswerUsesNodeContract(t *testing.T) {
	owner := nibTestOwner("run-1", "worker.one")
	real := startRealNibTestServer(t, []nibclient.Decision{{
		ID: "dec-task", OwnerRef: owner, TaskID: "task-1", Generation: 1, Status: "PENDING", Prompt: "Approve?",
	}})
	real.tasks.tasks[nibTestTaskKey("task-1", 1)] = task.GetTaskResp{
		Found: true, Status: model.TaskStatusWaitingHuman, Generation: 1,
	}
	questions := []nibsession.DecisionQuestion{{ID: "q1", Question: "Approve?", Options: []string{"yes", "no"}}}
	backend := &nibTestStateBackend{
		runStates: map[string]*run.GetRunStateResp{
			"run-1": {
				RunID: "run-1", Status: run.RunStatusWaitingHuman,
				Nodes: []run.NodeRunSummary{{
					Address: "worker.one", CanonicalAddress: "worker.one", Kind: "worker",
					Status: run.StatusWaitingHuman, CurrentEpoch: 7,
				}},
			},
		},
		nodeStates: map[string]*run.GetNodeStateResp{
			"run-1|worker.one": {
				RunID: "run-1", NodeAddr: "worker.one", Status: run.StatusWaitingHuman,
				DecisionCards: []run.DecisionCard{{
					CardID: "dec-task", RunID: "run-1", NodeAddr: "worker.one",
					Kind: run.DecisionKindArbitration, Status: run.DecisionStatusPending,
					Epoch: 7, Questions: questions,
				}},
			},
		},
	}
	client := &recordingNibClient{NibClient: nibclient.New(real.ts.URL, nibTestToken)}
	srv, err := New(Config{PublicAddr: "127.0.0.1:0", DevMode: true, NibClient: client, Backend: backend})
	require.NoError(t, err)

	rec := doNibProxyRequest(t, srv, http.MethodPost, "/api/v1/decisions/dec-task/respond",
		`{"run_id":"run-1","node_addr":"worker.one","answers":{"q1":{"selected_options":["yes"]}}}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var raw map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &raw))
	assert.Contains(t, raw, "accepted")
	assert.Contains(t, raw, "card")
	assert.Contains(t, raw, "epoch")
	assert.Contains(t, raw, "status")
	assert.Contains(t, raw, "auto_resumed")
	var resolved run.SubmitDecisionResp
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resolved))
	assert.True(t, resolved.Accepted)
	require.NotNil(t, resolved.Card)
	assert.Equal(t, "dec-task", resolved.Card.CardID)
	assert.Equal(t, run.DecisionKindArbitration, resolved.Card.Kind)
	require.Len(t, resolved.Card.Answers, 1)
	assert.Equal(t, []string{"yes"}, resolved.Card.Answers["q1"].SelectedOptions)
	assert.Equal(t, uint64(7), resolved.Epoch)
	assert.Equal(t, run.StatusWaitingHuman, resolved.Status)
	assert.False(t, resolved.AutoResumed)

	require.Len(t, client.answerIDs, 1)
	_, answerReq := client.lastAnswer()
	require.NotNil(t, answerReq.OwnerRef)
	assert.Equal(t, owner, *answerReq.OwnerRef)
	assert.Equal(t, "task-1", answerReq.TaskID)
	assert.Equal(t, uint64(1), answerReq.Generation)

	real.tasks.mu.Lock()
	require.Len(t, real.tasks.decisionCalls, 1)
	assert.Equal(t, "dec-task", real.tasks.decisionCalls[0].DecisionID)
	assert.Zero(t, real.tasks.resumeCalls)
	real.tasks.mu.Unlock()

	rec = doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/decisions/dec-task?run=run-1", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var card run.DecisionCard
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &card))
	require.Len(t, card.Answers, 1)
	assert.Equal(t, []string{"yes"}, card.Answers["q1"].SelectedOptions)
	assert.Equal(t, run.DecisionKindArbitration, card.Kind)
	assert.Equal(t, "ANSWERED", string(card.Status))
}

func TestNibProxyNodeDetailUsesNibDecisionMembership(t *testing.T) {
	real := startRealNibTestServer(t, []nibclient.Decision{
		{ID: "dec-nib-1", OwnerRef: model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-1", SubID: "worker.one", CorrelationID: "trap-human:0:3"}, Status: "PENDING", Prompt: "Trap?"},
		{ID: "dec-nib-2", OwnerRef: nibTestOwner("run-1", "worker.one"), TaskID: "task-2", Generation: 1, Status: "ANSWERED", Answer: json.RawMessage(`{"selected_option":"yes"}`), Prompt: "Task?"},
		{ID: "dec-other-node", OwnerRef: nibTestOwner("run-1", "worker.two"), Status: "PENDING", Prompt: "Other node"},
		{ID: "dec-other-owner", OwnerRef: model.OwnerRef{Namespace: "other", Kind: "sofa.node", ID: "run-1", SubID: "worker.one"}, Status: "PENDING", Prompt: "Other owner"},
	})
	backend := &nibTestStateBackend{
		runStates: map[string]*run.GetRunStateResp{
			"run-1": {
				RunID: "run-1", Namespace: "team-a", Status: run.RunStatusWaitingHuman,
				Nodes: []run.NodeRunSummary{{
					Address: "worker.one", CanonicalAddress: "worker.one", Kind: "worker",
					Status: run.StatusWaitingHuman, CurrentEpoch: 3,
				}},
			},
		},
		nodeStates: map[string]*run.GetNodeStateResp{
			"run-1|worker.one": {
				RunID: "run-1", NodeAddr: "worker.one", Status: run.StatusWaitingHuman,
				DecisionCards: []run.DecisionCard{
					{CardID: "legacy-only", RunID: "run-1", NodeAddr: "worker.one", Status: run.DecisionStatusPending, Question: "legacy"},
					{CardID: "dec-nib-1", RunID: "run-1", NodeAddr: "worker.one", Kind: run.DecisionKindTrapHuman, Status: run.DecisionStatusAnswered, Context: "meta context"},
				},
			},
		},
	}
	srv, err := New(Config{
		PublicAddr: "127.0.0.1:0", DevMode: true, Backend: backend,
		NibClient: nibclient.New(real.ts.URL, nibTestToken),
	})
	require.NoError(t, err)

	rec := doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/runs/run-1/nodes/worker.one", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var detail NodeDetailResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &detail))
	ids := make([]string, 0, len(detail.DecisionCards))
	for _, card := range detail.DecisionCards {
		ids = append(ids, card.CardID)
	}
	assert.ElementsMatch(t, []string{"dec-nib-1", "dec-nib-2"}, ids)
	var card1 run.DecisionCard
	for _, card := range detail.DecisionCards {
		if card.CardID == "dec-nib-1" {
			card1 = card
		}
	}
	assert.Equal(t, run.DecisionStatusPending, card1.Status, "nib status must not be overwritten by legacy metadata")
	assert.Equal(t, "meta context", card1.Context)
	assert.Equal(t, run.DecisionKindTrapHuman, card1.Kind)
	assert.Equal(t, uint64(3), card1.Epoch)
	assert.Zero(t, backend.trapListCount(), "node detail must not read legacy trap cards on the nib path")
	listRuns, listDecisions, _, _, _, _ := backend.calls()
	assert.Zero(t, listRuns)
	assert.Zero(t, listDecisions)
}

func TestNibProxyUnscopedDecisionListAppliesRunStatusVisibility(t *testing.T) {
	created := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
	seed := make([]nibclient.Decision, 0, 4)
	for _, runID := range []string{"run-running", "run-succeeded", "run-deleted", "run-missing"} {
		seed = append(seed, nibclient.Decision{
			ID:        "dec-" + runID,
			OwnerRef:  nibTestOwner(runID, "worker.one"),
			Status:    "PENDING",
			Prompt:    "pending",
			CreatedAt: created,
		})
	}
	real := startRealNibTestServer(t, seed)
	nodes := []run.NodeRunSummary{{Address: "worker.one", CanonicalAddress: "worker.one", Kind: "worker", Status: run.StatusWaitingHuman}}
	backend := &nibTestStateBackend{
		runStates: map[string]*run.GetRunStateResp{
			"run-running":   {RunID: "run-running", Status: run.RunStatusRunning, Nodes: nodes},
			"run-succeeded": {RunID: "run-succeeded", Status: run.RunStatusSucceeded, Nodes: nodes},
			"run-deleted":   {RunID: "run-deleted", Status: run.RunStatusDeleted, Nodes: nodes},
		},
	}
	srv, err := New(Config{
		PublicAddr: "127.0.0.1:0", DevMode: true, Backend: backend,
		NibClient: nibclient.New(real.ts.URL, nibTestToken),
	})
	require.NoError(t, err)

	rec := doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/decisions?status=PENDING&count_only=true", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.JSONEq(t, `{"count":1}`, rec.Body.String())

	rec = doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/decisions?status=&count_only=true", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.JSONEq(t, `{"count":2}`, rec.Body.String())

	rec = doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/decisions?status=", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var listed struct {
		Decisions []decisionCardView `json:"decisions"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &listed))
	ids := make([]string, 0, len(listed.Decisions))
	for _, card := range listed.Decisions {
		ids = append(ids, card.CardID)
	}
	assert.ElementsMatch(t, []string{"dec-run-running", "dec-run-succeeded"}, ids)
	listRuns, listDecisions, _, _, _, _ := backend.calls()
	assert.Zero(t, listRuns, "nib decision listing must not enumerate legacy runs")
	assert.Zero(t, listDecisions, "nib decision listing must not read legacy decisions")
}

type nibTestRegistryClient struct {
	snapshot *registry.ListProcessesResp
}

func (c nibTestRegistryClient) ListProcesses(context.Context, *registry.ListProcessesReq) (*registry.ListProcessesResp, error) {
	return c.snapshot, nil
}

func (nibTestRegistryClient) ClaimSlot(context.Context, *registry.ClaimSlotReq) (*registry.ClaimSlotResp, error) {
	return &registry.ClaimSlotResp{}, nil
}

func (nibTestRegistryClient) ReleaseSlot(context.Context, *registry.ReleaseSlotReq) (*registry.ReleaseSlotResp, error) {
	return &registry.ReleaseSlotResp{}, nil
}

func (nibTestRegistryClient) ReportSuspect(context.Context, *registry.ReportSuspectReq) (*registry.ReportSuspectResp, error) {
	return &registry.ReportSuspectResp{}, nil
}

func (nibTestRegistryClient) UpdateTaints(context.Context, *registry.UpdateTaintsReq) (*registry.UpdateTaintsResp, error) {
	return &registry.UpdateTaintsResp{}, nil
}

func startRealNibWorkerTestServer(t *testing.T, reg nibserver.RegistryClient) *httptest.Server {
	t.Helper()
	now := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
	nibSrv, err := nibserver.New(nibserver.Config{
		PublicAddr:     "127.0.0.1:0",
		InternalAddr:   "127.0.0.1:0",
		APIToken:       nibTestToken,
		BlobSigningKey: []byte("nib-worker-projection-test-signing-key"),
		Registry:       reg,
		Clock:          func() time.Time { return now },
	})
	require.NoError(t, err)
	ts := httptest.NewServer(nibSrv.PublicHandler())
	t.Cleanup(ts.Close)
	return ts
}

func TestNibProxyWorkersPreserveLeaseQueueAndDrainProjection(t *testing.T) {
	now := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
	registryClient := nibTestRegistryClient{snapshot: &registry.ListProcessesResp{
		Processes: []registry.ProcessRecord{{
			ProcessID:              "worker-one",
			AppID:                  "sofa-worker",
			Status:                 registry.StatusHealthy,
			ActiveSlots:            2,
			MaxConcurrency:         8,
			TotalMilliCPU:          16000,
			AllocatableMilliCPU:    16000,
			TotalMemoryBytes:       16 << 30,
			AllocatableMemoryBytes: 16 << 30,
			Attributes:             map[string]string{"runtime": "docker,nerdctl", "cpu.nested_virt": "true"},
			Devices: []sched.NodeDeviceGroup{{
				Vendor:     "nvidia",
				Type:       "gpu",
				Model:      "A100",
				Attributes: map[string]string{"memory": "42949672960"},
				Instances:  []sched.DeviceInstance{{ID: "GPU-aaaa", Healthy: true}},
			}},
			Taints: []string{"gpu:a100"},
		}},
		Leases: []registry.SlotLease{
			{
				LeaseKey:    "lease-late",
				ProcessID:   "worker-one",
				RunID:       "run-2",
				NodeAddr:    "worker.two",
				MilliCPU:    300,
				MemoryBytes: 2 << 30,
				AcquiredAt:  now.Add(-time.Minute),
			},
			{
				LeaseKey:    "lease-early",
				ProcessID:   "worker-one",
				RunID:       "run-1",
				NodeAddr:    "worker.one",
				MilliCPU:    200,
				MemoryBytes: 1 << 30,
				DeviceIDs:   []string{"GPU-aaaa"},
				AcquiredAt:  now.Add(-2 * time.Minute),
			},
		},
		PendingQueue: []registry.PendingClaim{{
			LeaseKey:           "claim-1",
			RunID:              "run-3",
			NodeAddr:           "worker.three",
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
		}},
		ActiveDrain: &registry.DrainReservation{
			LeaseKey:         "drain-1",
			RunID:            "run-drain",
			NodeAddr:         "worker.drain",
			TargetProcessID:  "worker-one",
			MilliCPU:         100,
			MemoryBytes:      512 << 20,
			RequestedDevices: []sched.RequestedDevice{{Name: "gpu", Count: 2}},
			ReservedAt:       now,
		},
	}}
	ts := startRealNibWorkerTestServer(t, registryClient)
	srv := newNibProxyServer(t, nibclient.New(ts.URL, nibTestToken), nibTestFailingLister{})

	rec := doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/workers", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var fleet WorkersResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &fleet))
	require.Len(t, fleet.Workers, 1)
	worker := fleet.Workers[0]
	assert.Equal(t, int64(500), worker.Resources.UsedMilliCPU)
	assert.Equal(t, uint64(3<<30), worker.Resources.UsedMemoryBytes)
	require.Len(t, worker.ActiveLeases, 2)
	assert.Equal(t, "lease-early", worker.ActiveLeases[0].LeaseKey)
	assert.Equal(t, "run-1", worker.ActiveLeases[0].RunID)
	assert.Equal(t, "lease-late", worker.ActiveLeases[1].LeaseKey)
	require.Len(t, worker.Devices, 1)
	assert.Equal(t, "lease-early", worker.Devices[0].LeasedByKey)
	assert.Equal(t, "run-1", worker.Devices[0].RunID)
	assert.Equal(t, "worker.one", worker.Devices[0].NodeAddr)
	require.NotNil(t, worker.ReservedForDrain)
	assert.Equal(t, "drain-1", worker.ReservedForDrain.LeaseKey)
	assert.Equal(t, 2, worker.ReservedForDrain.RequestedGPUCount)

	assert.Equal(t, 1, fleet.PendingQueueDepth)
	require.Len(t, fleet.PendingClaims, 1)
	claim := fleet.PendingClaims[0]
	assert.Equal(t, "claim-1", claim.LeaseKey)
	assert.Equal(t, "run-3", claim.RunID)
	assert.Equal(t, "worker.three", claim.NodeAddr)
	assert.Equal(t, 2, claim.RequestedGPUCount)
	assert.Equal(t, "amd64", claim.RequiredArch)
	assert.True(t, claim.RequireHostSandbox)
	assert.Equal(t, now.Format(time.RFC3339), claim.RequestedAt)
	assert.Equal(t, 3, claim.Attempts)
	assert.Equal(t, PlacementRejectionsView{HostDisabled: 1, Constraint: 2, Device: 1, ActiveDrain: 1, Tainted: 4}, claim.LastRejections)
	require.NotNil(t, fleet.ActiveDrain)
	assert.Equal(t, "worker-one", fleet.ActiveDrain.TargetProcessID)
	assert.Equal(t, "drain-1", fleet.ActiveDrain.LeaseKey)
	assert.Equal(t, 2, fleet.ActiveDrain.RequestedGPUCount)
	assert.Equal(t, now.Format(time.RFC3339), fleet.ActiveDrain.ReservedAt)
}

// --- QC-010..QC-015 rework regressions ----------------------------------------

func nibTestHumanTrapOwner(runID, nodeAddr, correlationID string) model.OwnerRef {
	return model.OwnerRef{
		Namespace:     "sofa",
		Kind:          "sofa.node",
		ID:            runID,
		SubID:         nodeAddr,
		CorrelationID: correlationID,
	}
}

func TestNibProxyFreshRunReadsInvalidateTaskCache(t *testing.T) {
	const (
		runID    = "run-fresh"
		nodeAddr = "worker.one"
		taskID   = "task-fresh"
	)
	state := newNibTestHTTP(nil, nil, map[string]task.GetTaskResp{
		nibTestTaskKey(taskID, 2): {
			Found: true, Generation: 2, Status: model.TaskStatusRunning, ControlVersion: 1,
		},
	})
	ts := startNibTestHTTP(t, state)
	backend := &nibTestStateBackend{
		runStates: map[string]*run.GetRunStateResp{
			runID: {
				RunID: runID, Status: run.RunStatusRunning,
				Nodes: []run.NodeRunSummary{{
					Address: nodeAddr, CanonicalAddress: nodeAddr, Kind: "worker",
					Status: run.StatusPending, TaskID: taskID, Generation: 2,
				}},
			},
		},
		nodeStates: map[string]*run.GetNodeStateResp{
			runID + "|" + nodeAddr: {
				RunID: runID, NodeAddr: nodeAddr, Status: run.StatusPending, CurrentEpoch: 2,
			},
		},
	}
	srv, err := New(Config{
		PublicAddr: "127.0.0.1:0", DevMode: true,
		NibClient: nibTestClient(ts), Backend: backend,
	})
	require.NoError(t, err)

	readRunStatus := func(target string, noCache bool) run.NodeStatus {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		if noCache {
			req.Header.Set("Cache-Control", "no-cache")
		}
		rec := httptest.NewRecorder()
		srv.PublicHandler().ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var detail RunDetailResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &detail))
		require.Len(t, detail.Nodes, 1)
		return detail.Nodes[0].Status
	}

	assert.Equal(t, run.StatusRunning, readRunStatus("/api/v1/runs/"+runID, false))
	assert.Equal(t, 1, state.taskCallCount())

	state.mu.Lock()
	state.tasks[nibTestTaskKey(taskID, 2)] = task.GetTaskResp{
		Found: true, Generation: 2, Status: model.TaskStatusWaitingHuman, ControlVersion: 2,
	}
	state.mu.Unlock()
	assert.Equal(t, run.StatusWaitingHuman, readRunStatus("/api/v1/runs/"+runID+"?fresh=true", false))
	assert.Equal(t, 2, state.taskCallCount(), "fresh=true must invalidate the correlated task cache")

	state.mu.Lock()
	state.tasks[nibTestTaskKey(taskID, 2)] = task.GetTaskResp{
		Found: true, Generation: 2, Status: model.TaskStatusSucceeded, ControlVersion: 3,
	}
	state.mu.Unlock()
	assert.Equal(t, run.StatusSucceeded, readRunStatus("/api/v1/runs/"+runID, true))
	assert.Equal(t, 3, state.taskCallCount(), "Cache-Control: no-cache must invalidate the correlated task cache")

	state.mu.Lock()
	state.tasks[nibTestTaskKey(taskID, 2)] = task.GetTaskResp{
		Found: true, Generation: 2, Status: model.TaskStatusFailed, ControlVersion: 4, Reason: "boom",
	}
	state.mu.Unlock()
	rec := doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/runs/"+runID+"/nodes/"+nodeAddr+"?fresh=true", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var detail NodeDetailResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &detail))
	assert.Equal(t, run.StatusFailed, detail.Status)
	assert.Equal(t, 4, state.taskCallCount(), "fresh node reads must invalidate the correlated task cache")
}

func TestNibProxyHumanTrapMetadataSurvivesRunActorProjection(t *testing.T) {
	const (
		runID    = "run-trap-meta"
		nodeAddr = "worker.one"
		cardID   = "trap-human-meta"
	)
	real := startRealNibTestServer(t, []nibclient.Decision{{
		ID:       cardID,
		OwnerRef: nibTestHumanTrapOwner(runID, nodeAddr, "trap-human:0:3"),
		Status:   "PENDING",
		Prompt:   "Approve deployment?",
	}})
	metadata := run.DecisionCard{
		CardID:   cardID,
		RunID:    runID,
		NodeAddr: nodeAddr,
		Kind:     run.DecisionKindTrapHuman,
		Status:   run.DecisionStatusPending,
		Question: "Approve deployment?",
		Context:  "deploy context",
		TrapType: "human",
		TrapName: "deploy",
		TrapOptions: []run.TrapOption{
			{ID: "approve", Label: "Approve"},
			{ID: "reject", Label: "Reject", RequireFeedback: true},
		},
		Options:     []string{"approve", "reject"},
		CommitSHA:   "abc123",
		ArtifactIDs: []string{"art-1"},
		Epoch:       3,
	}
	backend := &nibTestStateBackend{
		runStates: map[string]*run.GetRunStateResp{
			runID: {
				RunID: runID, Status: run.RunStatusWaitingHuman,
				Nodes: []run.NodeRunSummary{{
					Address: nodeAddr, CanonicalAddress: nodeAddr, Kind: "worker",
					Status: run.StatusWaitingHuman, CurrentEpoch: 3,
				}},
			},
		},
		nibTrapMetadata: map[string][]run.DecisionCard{runID: {metadata}},
	}
	srv, err := New(Config{
		PublicAddr: "127.0.0.1:0", DevMode: true,
		NibClient: nibclient.New(real.ts.URL, nibTestToken), Backend: backend,
	})
	require.NoError(t, err)

	rec := doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/runs/"+runID+"/nodes/"+nodeAddr, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var detail NodeDetailResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &detail))
	require.Len(t, detail.DecisionCards, 1)
	assertNibTrapMetadataProjected(t, detail.DecisionCards[0], metadata)

	rec = doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/decisions?run="+runID, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var listed struct {
		Decisions []decisionCardView `json:"decisions"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &listed))
	require.Len(t, listed.Decisions, 1)
	assertNibTrapMetadataProjected(t, listed.Decisions[0].DecisionCard, metadata)
	listRuns, listDecisions, _, _, _, _ := backend.calls()
	assert.Zero(t, listRuns, "trap metadata enrichment must not enumerate legacy runs")
	assert.GreaterOrEqual(t, listDecisions, 1,
		"taskless trap metadata must come from the scoped RunActor decision projection")
}

func assertNibTrapMetadataProjected(t *testing.T, card run.DecisionCard, want run.DecisionCard) {
	t.Helper()
	assert.Equal(t, want.CardID, card.CardID)
	assert.Equal(t, run.DecisionStatusPending, card.Status, "nib owns the decision status")
	assert.Equal(t, want.Context, card.Context)
	assert.Equal(t, want.TrapType, card.TrapType)
	assert.Equal(t, want.TrapName, card.TrapName)
	assert.Equal(t, want.CommitSHA, card.CommitSHA)
	assert.Equal(t, want.ArtifactIDs, card.ArtifactIDs)
	assert.Equal(t, want.TrapOptions, card.TrapOptions)
	assert.Equal(t, want.Options, card.Options)
}

func TestNibProxyDecisionAnswerRejectsInvalidTrapArbitrationAndOversizedAnswers(t *testing.T) {
	const (
		runID    = "run-constraints"
		nodeAddr = "worker.one"
	)
	real := startRealNibTestServer(t, []nibclient.Decision{
		{ID: "dec-trap-feedback", OwnerRef: nibTestHumanTrapOwner(runID, nodeAddr, "trap-human:0:1"), Status: "PENDING", Prompt: "Approve?"},
		{ID: "dec-arb-clarify", OwnerRef: nibTestOwner(runID, nodeAddr), TaskID: "task-arb", Generation: 1, Status: "PENDING", Prompt: "Arbitrate?"},
		{ID: "dec-node-big", OwnerRef: nibTestOwner(runID, nodeAddr), TaskID: "task-node", Generation: 1, Status: "PENDING", Prompt: "Describe?"},
	})
	arbOptions := []string{"approve_e2", "adopt_expert1", "adopt_expert2", "clarify_and_rework", "fail"}
	backend := &nibTestStateBackend{
		runStates: map[string]*run.GetRunStateResp{
			runID: {
				RunID: runID, Status: run.RunStatusWaitingHuman,
				Nodes: []run.NodeRunSummary{{Address: nodeAddr, CanonicalAddress: nodeAddr, Kind: "worker", Status: run.StatusWaitingHuman}},
			},
		},
		nodeStates: map[string]*run.GetNodeStateResp{
			runID + "|" + nodeAddr: {
				RunID: runID, NodeAddr: nodeAddr, Status: run.StatusWaitingHuman,
				DecisionCards: []run.DecisionCard{
					{
						CardID: "dec-trap-feedback", RunID: runID, NodeAddr: nodeAddr,
						Kind: run.DecisionKindTrapHuman, Status: run.DecisionStatusPending,
						Options:     []string{"approve", "reject"},
						TrapOptions: []run.TrapOption{{ID: "approve", RequireFeedback: true}, {ID: "reject"}},
					},
					{
						CardID: "dec-arb-clarify", RunID: runID, NodeAddr: nodeAddr,
						Kind: run.DecisionKindArbitration, Status: run.DecisionStatusPending,
						Options:     arbOptions,
						Arbitration: &run.ArbitrationDecisionContext{TriggerRound: 2},
					},
					{
						CardID: "dec-node-big", RunID: runID, NodeAddr: nodeAddr,
						Kind: run.DecisionKindRequestDecision, Status: run.DecisionStatusPending,
					},
				},
			},
		},
	}
	client := &recordingNibClient{NibClient: nibclient.New(real.ts.URL, nibTestToken)}
	srv, err := New(Config{PublicAddr: "127.0.0.1:0", DevMode: true, NibClient: client, Backend: backend})
	require.NoError(t, err)

	oversized := `{"run_id":"run-constraints","node_addr":"worker.one","answer_text":"` +
		strings.Repeat("x", nibsession.MaxDecisionAnswerTextBytes+1) + `"}`
	invalid := []struct {
		id   string
		body string
	}{
		{"dec-trap-feedback", `{"run_id":"run-constraints","node_addr":"worker.one","selected_option":"approve"}`},
		{"dec-arb-clarify", `{"run_id":"run-constraints","node_addr":"worker.one","selected_option":"clarify_and_rework"}`},
		{"dec-arb-clarify", `{"run_id":"run-constraints","node_addr":"worker.one","selected_option":"not-a-choice","answer_text":"x"}`},
		{"dec-node-big", oversized},
	}
	for _, tc := range invalid {
		rec := doNibProxyRequest(t, srv, http.MethodPost, "/api/v1/decisions/"+tc.id+"/respond", tc.body)
		assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	}
	for _, id := range []string{"dec-trap-feedback", "dec-arb-clarify", "dec-node-big"} {
		stored, exists, getErr := real.store.Get(context.Background(), id)
		require.NoError(t, getErr)
		require.True(t, exists)
		assert.Equal(t, "PENDING", stored.Status, "invalid input must not consume %s", id)
	}
	assert.Empty(t, client.answerIDs, "validation failures must never reach the nib answer endpoint")

	rec := doNibProxyRequest(t, srv, http.MethodPost, "/api/v1/decisions/dec-trap-feedback/respond",
		`{"run_id":"run-constraints","node_addr":"worker.one","selected_option":"approve","answer_text":"approved with notes"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Len(t, client.answerIDs, 1)
}

func TestNibProxyRunOwnedTrapAnswerReturnsTrapAnswerAndRunStatus(t *testing.T) {
	const (
		runID    = "run-trap-resp"
		nodeAddr = "worker.one"
		cardID   = "trap-human-resp"
	)
	real := startRealNibTestServer(t, []nibclient.Decision{{
		ID:       cardID,
		OwnerRef: nibTestHumanTrapOwner(runID, nodeAddr, "trap-human:0:3"),
		Status:   "PENDING",
		Prompt:   "Approve release?",
	}})
	backend := &nibTestStateBackend{
		runStates: map[string]*run.GetRunStateResp{
			runID: {
				RunID: runID, Status: run.RunStatusWaitingHuman,
				Nodes: []run.NodeRunSummary{{
					Address: nodeAddr, CanonicalAddress: nodeAddr, Kind: "worker",
					Status: run.StatusWaitingHuman, CurrentEpoch: 3,
				}},
			},
		},
		nodeStates: map[string]*run.GetNodeStateResp{
			runID + "|" + nodeAddr: {
				RunID: runID, NodeAddr: nodeAddr, Status: run.StatusWaitingHuman,
				DecisionCards: []run.DecisionCard{{
					CardID: cardID, RunID: runID, NodeAddr: nodeAddr,
					Kind: run.DecisionKindTrapHuman, Status: run.DecisionStatusPending,
					TrapType: "human", TrapName: "release",
					TrapOptions: []run.TrapOption{{ID: "approve"}, {ID: "reject"}},
					Options:     []string{"approve", "reject"},
					CommitSHA:   "deadbeef", ArtifactIDs: []string{"artifact-1", "artifact-2"}, Epoch: 3,
				}},
			},
		},
	}
	srv, err := New(Config{
		PublicAddr: "127.0.0.1:0", DevMode: true,
		NibClient: nibclient.New(real.ts.URL, nibTestToken), Backend: backend,
	})
	require.NoError(t, err)

	rec := doNibProxyRequest(t, srv, http.MethodPost, "/api/v1/decisions/"+cardID+"/respond",
		`{"run_id":"run-trap-resp","node_addr":"worker.one","selected_option":"approve","answer_text":"ship it"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var raw map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &raw))
	assert.Contains(t, raw, "trap_answer")
	assert.Contains(t, raw, "run_status")
	var resp run.SubmitTrapDecisionResp
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.True(t, resp.Accepted)
	assert.Equal(t, cardID, resp.Card.CardID)
	require.NotNil(t, resp.TrapAnswer)
	assert.Equal(t, cardID, resp.TrapAnswer.CardID)
	assert.Equal(t, "human", resp.TrapAnswer.TrapType)
	assert.Equal(t, "release", resp.TrapAnswer.TrapName)
	assert.Equal(t, "approve", resp.TrapAnswer.SelectedOption)
	assert.Equal(t, "ship it", resp.TrapAnswer.AnswerText)
	assert.Equal(t, "approve", resp.TrapAnswer.Outcome)
	assert.Equal(t, "deadbeef", resp.TrapAnswer.CommitSHA)
	assert.Equal(t, []string{"artifact-1", "artifact-2"}, resp.TrapAnswer.ArtifactIDs)
	assert.Equal(t, uint64(3), resp.TrapAnswer.Epoch)
	assert.False(t, resp.TrapAnswer.AnsweredAt.IsZero(), "answered_at must be populated")
	assert.Equal(t, run.RunStatusWaitingHuman, resp.RunStatus)
	_, _, submit, trapSubmit, _, _ := backend.calls()
	assert.Zero(t, submit)
	assert.Zero(t, trapSubmit, "nib-backed trap answers must not call the legacy path")
}

func TestNibProxyScopedDecisionLookupEnforcesRunAndNodeScope(t *testing.T) {
	real := startRealNibTestServer(t, []nibclient.Decision{
		{ID: "dec-arb", OwnerRef: nibTestOwner("run-1", "worker.one"), TaskID: "task-1", Generation: 1, Status: "PENDING", Prompt: "Arb?"},
		{ID: "dec-gone", OwnerRef: nibTestOwner("gone", "worker.one"), TaskID: "task-gone", Generation: 1, Status: "PENDING", Prompt: "Gone?"},
	})
	backend := &nibTestStateBackend{
		runStates: map[string]*run.GetRunStateResp{
			"run-1": {
				RunID: "run-1", Status: run.RunStatusRunning,
				Nodes: []run.NodeRunSummary{{
					Address: "worker.alias", CanonicalAddress: "worker.one",
					Kind: "worker", Status: run.StatusRunning,
				}},
			},
		},
	}
	srv, err := New(Config{
		PublicAddr: "127.0.0.1:0", DevMode: true,
		NibClient: nibclient.New(real.ts.URL, nibTestToken), Backend: backend,
	})
	require.NoError(t, err)

	rec := doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/decisions/dec-arb?run=run-1&node=missing", "")
	assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())

	rec = doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/decisions/dec-arb?run=run-1&node=worker.alias", "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var card run.DecisionCard
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &card))
	assert.Equal(t, "dec-arb", card.CardID)

	rec = doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/decisions/dec-gone?run=gone", "")
	assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())

	view, found, err := srv.decisionWidgetCard(context.Background(), "dec-arb", "run-1", "missing")
	require.NoError(t, err)
	assert.False(t, found)
	assert.Nil(t, view)

	view, found, err = srv.decisionWidgetCard(context.Background(), "dec-arb", "run-1", "worker.one")
	require.NoError(t, err)
	assert.True(t, found)
	require.NotNil(t, view)
	assert.Equal(t, "dec-arb", view.CardID)

	listRuns, listDecisions, _, _, _, _ := backend.calls()
	assert.Zero(t, listRuns)
	assert.Zero(t, listDecisions)
}

func TestNibProxyTrapAnswerRejectsDeletingAndDeletedRuns(t *testing.T) {
	cases := []struct {
		runID  string
		status run.RunStatus
		want   int
	}{
		{runID: "run-deleting", status: run.RunStatusDeleting, want: http.StatusConflict},
		{runID: "run-deleted", status: run.RunStatusDeleted, want: http.StatusConflict},
		{runID: "run-missing", status: "", want: http.StatusNotFound},
	}
	seed := make([]nibclient.Decision, 0, len(cases))
	runStates := make(map[string]*run.GetRunStateResp, len(cases))
	for _, tc := range cases {
		seed = append(seed, nibclient.Decision{
			ID:       "trap-" + tc.runID,
			OwnerRef: nibTestHumanTrapOwner(tc.runID, "worker.one", "trap-human:0:1"),
			Status:   "PENDING",
			Prompt:   "Approve?",
		})
		if tc.status != "" {
			runStates[tc.runID] = &run.GetRunStateResp{
				RunID: tc.runID, Status: tc.status,
				Nodes: []run.NodeRunSummary{{
					Address: "worker.one", CanonicalAddress: "worker.one", Kind: "worker", Status: run.StatusRunning,
				}},
			}
		}
	}
	real := startRealNibTestServer(t, seed)
	client := &recordingNibClient{NibClient: nibclient.New(real.ts.URL, nibTestToken)}
	srv, err := New(Config{
		PublicAddr: "127.0.0.1:0", DevMode: true,
		NibClient: client, Backend: &nibTestStateBackend{runStates: runStates},
	})
	require.NoError(t, err)

	for _, tc := range cases {
		cardID := "trap-" + tc.runID
		body := fmt.Sprintf(`{"run_id":%q,"node_addr":"worker.one","selected_option":"approve"}`, tc.runID)
		rec := doNibProxyRequest(t, srv, http.MethodPost, "/api/v1/decisions/"+cardID+"/respond", body)
		assert.Equal(t, tc.want, rec.Code, rec.Body.String())
		stored, exists, getErr := real.store.Get(context.Background(), cardID)
		require.NoError(t, getErr)
		require.True(t, exists)
		assert.Equal(t, "PENDING", stored.Status, "run lifecycle rejection must leave %s pending", cardID)
	}
	assert.Empty(t, client.answerIDs, "run lifecycle rejections must not reach the nib answer endpoint")
}

// --- QC-016..QC-020 rework regressions ----------------------------------------

func TestNibProxyArbitrationAnswerRequiresSelectedContext(t *testing.T) {
	const (
		runID    = "run-arb-context"
		nodeAddr = "worker.one"
	)
	options := []string{"approve_e2", "adopt_expert1", "adopt_expert2", "clarify_and_rework", "fail"}
	validSHA := strings.Repeat("a", 40)
	contexts := map[string]*run.ArbitrationDecisionContext{
		"dec-arb-no-expert1":    {TriggerRound: 2},
		"dec-arb-no-expert2":    {TriggerRound: 2},
		"dec-arb-no-fp":         {TriggerRound: 2},
		"dec-arb-bad-fp":        {TriggerRound: 2, CheckpointSeq: 4, FinalSHA: "not-a-sha"},
		"dec-arb-bad-artifacts": {TriggerRound: 2, CheckpointSeq: 4, FinalSHA: validSHA, HasArtifacts: true, ArtifactsSHA256: "bad"},
		"dec-arb-ok-expert1": {
			TriggerRound: 2,
			Expert1:      &internalsession.ArbitratorOpinion{ExpertRole: "expert1", Verdict: "overrule_qc", Summary: "fix", RemediationPlan: "plan 1"},
		},
		"dec-arb-ok-expert2": {
			TriggerRound: 2,
			Expert2:      &internalsession.ArbitratorOpinion{ExpertRole: "expert2", Verdict: "uphold_qc", Summary: "hold", RemediationPlan: "plan 2"},
		},
		"dec-arb-ok-approve": {TriggerRound: 2, CheckpointSeq: 4, FinalSHA: validSHA},
	}
	seeds := make([]nibclient.Decision, 0, len(contexts))
	cards := make([]run.DecisionCard, 0, len(contexts))
	for id, arb := range contexts {
		seeds = append(seeds, nibclient.Decision{
			ID: id, OwnerRef: nibTestOwner(runID, nodeAddr), TaskID: "task-" + id, Generation: 1,
			Status: "PENDING", Prompt: "Arbitrate?",
		})
		cards = append(cards, run.DecisionCard{
			CardID: id, RunID: runID, NodeAddr: nodeAddr, Kind: run.DecisionKindArbitration,
			Status: run.DecisionStatusPending, Options: options, Arbitration: arb,
		})
	}
	real := startRealNibTestServer(t, seeds)
	for _, decision := range seeds {
		real.tasks.tasks[nibTestTaskKey(decision.TaskID, decision.Generation)] = task.GetTaskResp{
			Found: true, Status: model.TaskStatusWaitingHuman, Generation: decision.Generation,
		}
	}
	backend := &nibTestStateBackend{
		runStates: map[string]*run.GetRunStateResp{
			runID: {
				RunID: runID, Status: run.RunStatusWaitingHuman,
				Nodes: []run.NodeRunSummary{{Address: nodeAddr, CanonicalAddress: nodeAddr, Kind: "worker", Status: run.StatusWaitingHuman}},
			},
		},
		nodeStates: map[string]*run.GetNodeStateResp{
			runID + "|" + nodeAddr: {RunID: runID, NodeAddr: nodeAddr, Status: run.StatusWaitingHuman, DecisionCards: cards},
		},
	}
	client := &recordingNibClient{NibClient: nibclient.New(real.ts.URL, nibTestToken)}
	srv, err := New(Config{PublicAddr: "127.0.0.1:0", DevMode: true, NibClient: client, Backend: backend})
	require.NoError(t, err)

	invalid := []struct{ id, option string }{
		{"dec-arb-no-expert1", "adopt_expert1"},
		{"dec-arb-no-expert2", "adopt_expert2"},
		{"dec-arb-no-fp", "approve_e2"},
		{"dec-arb-bad-fp", "approve_e2"},
		{"dec-arb-bad-artifacts", "approve_e2"},
	}
	for _, tc := range invalid {
		body := fmt.Sprintf(`{"run_id":%q,"node_addr":%q,"selected_option":%q}`, runID, nodeAddr, tc.option)
		rec := doNibProxyRequest(t, srv, http.MethodPost, "/api/v1/decisions/"+tc.id+"/respond", body)
		assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		stored, exists, getErr := real.store.Get(context.Background(), tc.id)
		require.NoError(t, getErr)
		require.True(t, exists)
		assert.Equal(t, "PENDING", stored.Status, "invalid arbitration context must not consume %s", tc.id)
	}
	assert.Empty(t, client.answerIDs, "arbitration context rejections must not reach nib")

	valid := []struct{ id, option string }{
		{"dec-arb-ok-expert1", "adopt_expert1"},
		{"dec-arb-ok-expert2", "adopt_expert2"},
		{"dec-arb-ok-approve", "approve_e2"},
	}
	for _, tc := range valid {
		body := fmt.Sprintf(`{"run_id":%q,"node_addr":%q,"selected_option":%q}`, runID, nodeAddr, tc.option)
		rec := doNibProxyRequest(t, srv, http.MethodPost, "/api/v1/decisions/"+tc.id+"/respond", body)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		stored, exists, getErr := real.store.Get(context.Background(), tc.id)
		require.NoError(t, getErr)
		require.True(t, exists)
		assert.Equal(t, "ANSWERED", stored.Status)
	}
	assert.Len(t, client.answerIDs, len(valid))
}

func TestNibProxyTrapAnswerPropagatesMetadataReadFailure(t *testing.T) {
	const (
		runID    = "run-trap-meta-fail"
		nodeAddr = "worker.one"
		cardID   = "trap-meta-fail"
	)
	real := startRealNibTestServer(t, []nibclient.Decision{{
		ID: cardID, OwnerRef: nibTestHumanTrapOwner(runID, nodeAddr, "trap-human:0:1"),
		Status: "PENDING", Prompt: "Approve?",
	}})
	backend := &nibTestStateBackend{
		runStates: map[string]*run.GetRunStateResp{
			runID: {
				RunID: runID, Status: run.RunStatusWaitingHuman,
				Nodes: []run.NodeRunSummary{{Address: nodeAddr, CanonicalAddress: nodeAddr, Kind: "worker"}},
			},
		},
		decisionErr: errors.New("scoped RunActor metadata unavailable"),
	}
	client := &recordingNibClient{NibClient: nibclient.New(real.ts.URL, nibTestToken)}
	srv, err := New(Config{PublicAddr: "127.0.0.1:0", DevMode: true, NibClient: client, Backend: backend})
	require.NoError(t, err)

	body := fmt.Sprintf(`{"run_id":%q,"node_addr":%q,"selected_option":"not-declared"}`, runID, nodeAddr)
	rec := doNibProxyRequest(t, srv, http.MethodPost, "/api/v1/decisions/"+cardID+"/respond", body)
	assert.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
	stored, exists, getErr := real.store.Get(context.Background(), cardID)
	require.NoError(t, getErr)
	require.True(t, exists)
	assert.Equal(t, "PENDING", stored.Status, "a metadata read failure must not consume the trap card")
	assert.Empty(t, client.answerIDs, "a metadata read failure must not reach the nib answer endpoint")
}

func TestNibProxyTaskLinkedDecisionAnswerRejectsMissingRun(t *testing.T) {
	const (
		runID    = "run-task-missing"
		nodeAddr = "worker.one"
		cardID   = "dec-task-missing"
	)
	real := startRealNibTestServer(t, []nibclient.Decision{{
		ID: cardID, OwnerRef: nibTestOwner(runID, nodeAddr), TaskID: "task-missing", Generation: 1,
		Status: "PENDING", Prompt: "Approve?",
	}})
	backend := &nibTestStateBackend{runStates: map[string]*run.GetRunStateResp{}}
	client := &recordingNibClient{NibClient: nibclient.New(real.ts.URL, nibTestToken)}
	srv, err := New(Config{PublicAddr: "127.0.0.1:0", DevMode: true, NibClient: client, Backend: backend})
	require.NoError(t, err)

	body := fmt.Sprintf(`{"run_id":%q,"node_addr":%q,"selected_option":"yes"}`, runID, nodeAddr)
	rec := doNibProxyRequest(t, srv, http.MethodPost, "/api/v1/decisions/"+cardID+"/respond", body)
	assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	stored, exists, getErr := real.store.Get(context.Background(), cardID)
	require.NoError(t, getErr)
	require.True(t, exists)
	assert.Equal(t, "PENDING", stored.Status, "a definitively missing run must not consume the task decision")
	assert.Empty(t, client.answerIDs, "a definitively missing run must not reach the nib answer endpoint")
}

func TestNibProxyTaskLinkedDecisionRejectsRepeatedAnswer(t *testing.T) {
	const (
		runID    = "run-task-replay"
		nodeAddr = "worker.one"
		cardID   = "dec-task-replay"
	)
	real := startRealNibTestServer(t, []nibclient.Decision{{
		ID: cardID, OwnerRef: nibTestOwner(runID, nodeAddr), TaskID: "task-replay", Generation: 1,
		Status: "PENDING", Prompt: "Approve?",
	}})
	real.tasks.tasks[nibTestTaskKey("task-replay", 1)] = task.GetTaskResp{
		Found: true, Status: model.TaskStatusWaitingHuman, Generation: 1,
	}
	backend := &nibTestStateBackend{
		runStates: map[string]*run.GetRunStateResp{
			runID: {
				RunID: runID, Status: run.RunStatusWaitingHuman,
				Nodes: []run.NodeRunSummary{{Address: nodeAddr, CanonicalAddress: nodeAddr, Kind: "worker", Status: run.StatusWaitingHuman}},
			},
		},
	}
	client := &recordingNibClient{NibClient: nibclient.New(real.ts.URL, nibTestToken)}
	srv, err := New(Config{PublicAddr: "127.0.0.1:0", DevMode: true, NibClient: client, Backend: backend})
	require.NoError(t, err)

	body := fmt.Sprintf(`{"run_id":%q,"node_addr":%q,"selected_option":"yes"}`, runID, nodeAddr)
	rec := doNibProxyRequest(t, srv, http.MethodPost, "/api/v1/decisions/"+cardID+"/respond", body)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	rec = doNibProxyRequest(t, srv, http.MethodPost, "/api/v1/decisions/"+cardID+"/respond", body)
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	stored, exists, getErr := real.store.Get(context.Background(), cardID)
	require.NoError(t, getErr)
	require.True(t, exists)
	assert.Equal(t, "ANSWERED", stored.Status)
	assert.Len(t, client.answerIDs, 1, "a repeated answer must not be forwarded to nib again")
}

func TestNibProxyPartialOwnerAliasAnswerUsesCanonicalNode(t *testing.T) {
	const (
		runID     = "run-alias-answer"
		canonical = "worker.one"
		alias     = "worker.alias"
	)
	real := startRealNibTestServer(t, []nibclient.Decision{
		{ID: "dec-alias-ok", OwnerRef: nibTestOwner(runID, canonical), TaskID: "task-alias-ok", Generation: 1, Status: "PENDING", Prompt: "Approve?"},
		{ID: "dec-alias-bad", OwnerRef: nibTestOwner(runID, canonical), TaskID: "task-alias-bad", Generation: 1, Status: "PENDING", Prompt: "Approve?"},
	})
	for _, taskID := range []string{"task-alias-ok", "task-alias-bad"} {
		real.tasks.tasks[nibTestTaskKey(taskID, 1)] = task.GetTaskResp{
			Found: true, Status: model.TaskStatusWaitingHuman, Generation: 1,
		}
	}
	backend := &nibTestStateBackend{
		runStates: map[string]*run.GetRunStateResp{
			runID: {
				RunID: runID, Status: run.RunStatusWaitingHuman,
				Nodes: []run.NodeRunSummary{{Address: alias, CanonicalAddress: canonical, Kind: "worker", Status: run.StatusWaitingHuman}},
			},
		},
	}
	client := &recordingNibClient{NibClient: nibclient.New(real.ts.URL, nibTestToken)}
	srv, err := New(Config{PublicAddr: "127.0.0.1:0", DevMode: true, NibClient: client, Backend: backend})
	require.NoError(t, err)

	rec := doNibProxyRequest(t, srv, http.MethodPost, "/api/v1/decisions/dec-alias-ok/respond",
		fmt.Sprintf(`{"node_addr":%q,"selected_option":"yes"}`, alias))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	stored, exists, getErr := real.store.Get(context.Background(), "dec-alias-ok")
	require.NoError(t, getErr)
	require.True(t, exists)
	assert.Equal(t, "ANSWERED", stored.Status)

	rec = doNibProxyRequest(t, srv, http.MethodPost, "/api/v1/decisions/dec-alias-bad/respond",
		`{"node_addr":"worker.other","selected_option":"yes"}`)
	assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	stored, exists, getErr = real.store.Get(context.Background(), "dec-alias-bad")
	require.NoError(t, getErr)
	require.True(t, exists)
	assert.Equal(t, "PENDING", stored.Status)
	assert.Len(t, client.answerIDs, 1)
}
