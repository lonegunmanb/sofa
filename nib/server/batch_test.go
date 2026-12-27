package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime/pprof"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/dapr/go-sdk/actor"
	actorconfig "github.com/dapr/go-sdk/actor/config"
	daprstate "github.com/dapr/go-sdk/actor/state"
	daprclient "github.com/dapr/go-sdk/client"
	"github.com/stretchr/testify/require"
	"slices"

	"github.com/lonegunmanb/sofa/nib/actor/depgate"
	gateruntime "github.com/lonegunmanb/sofa/nib/actor/depgate/runtime"
	gentask "github.com/lonegunmanb/sofa/nib/actor/gen/task"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/actorrt/testspy"
	"github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/server"
)

const batchNamespace = "batch-team"
const batchPath = "/api/v1/tasks:batch"
const singlePath = "/api/v1/tasks"

func batchClock() time.Time { return time.Date(2026, 9, 2, 3, 4, 5, 0, time.UTC) }

func batchSpec(ns, id string) model.TaskSpec {
	owner := model.OwnerRef{Namespace: ns, Kind: "test", ID: id}
	return model.TaskSpec{TaskID: model.TaskID(owner, 1), Owner: owner, Generation: 1, Executor: "demo.exec"}
}

func batchChild(id string, deps ...model.TaskDependency) model.TaskSpec {
	child := batchSpec(batchNamespace, id)
	child.DependsOn = deps
	return child
}

func batchDep(up model.TaskSpec, condition model.TaskDependencyCondition) model.TaskDependency {
	return model.TaskDependency{TaskID: up.TaskID, Condition: condition}
}

func batchSubmitReq(spec model.TaskSpec) task.SubmitTaskReq {
	return task.SubmitTaskReq{Spec: spec, IssuedAt: batchClock(), SubmitDeadline: batchClock().Add(time.Minute)}
}

// Bind only the public hooks from the blueprint. Their production files are
// outside the test author's writable scope. Absent hooks stay unset so the
// current public route and actor can still execute before the pending marker.
func setBatchHook(dst any, field string, hook any) bool {
	f := reflect.ValueOf(dst).Elem().FieldByName(field)
	if !f.IsValid() {
		return false
	}
	f.Set(reflect.ValueOf(hook).Convert(f.Type()))
	return true
}

func batchServer(t *testing.T, tasks server.TaskClient, gate server.DepGateClient, dispatcher *server.Dispatcher) *server.Server {
	t.Helper()
	cfg := server.Config{Tasks: tasks, Dispatcher: dispatcher, Clock: batchClock}
	if gate != nil {
		setBatchHook(&cfg, "DepGate", gate)
	}
	s := newTestServer(t, cfg)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		require.NoError(t, s.Stop(ctx))
	})
	return s
}

func postBatch(t *testing.T, s *server.Server, specs ...model.TaskSpec) *httptest.ResponseRecorder {
	t.Helper()
	return postBatchBody(t, s, client.SubmitTasksRequest{Tasks: specs, IssuedAt: batchClock(), SubmitDeadline: batchClock().Add(time.Minute)})
}

func postBatchBody(t *testing.T, s *server.Server, body client.SubmitTasksRequest) *httptest.ResponseRecorder {
	t.Helper()
	return doJSONRequest(t, s.PublicHandler(), http.MethodPost, batchPath, testAPIToken, body, nil)
}

func postBatchSingle(t *testing.T, s *server.Server, spec model.TaskSpec) *httptest.ResponseRecorder {
	t.Helper()
	return doJSONRequest(t, s.PublicHandler(), http.MethodPost, singlePath, testAPIToken, batchSubmitReq(spec), nil)
}

func requireBatchError(t *testing.T, rec *httptest.ResponseRecorder, status int, code string) client.APIError {
	t.Helper()
	require.Equal(t, status, rec.Code, rec.Body.String())
	got := decodeResponse[client.APIError](t, rec)
	require.Equal(t, code, got.Code)
	return got
}

type batchCall struct{ op, id string }

type batchTrace struct {
	mu    sync.Mutex
	calls []batchCall
}

func (tr *batchTrace) add(op, id string) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.calls = append(tr.calls, batchCall{op, id})
}

func (tr *batchTrace) ids(op string) []string {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	var ids []string
	for _, call := range tr.calls {
		if call.op == op {
			ids = append(ids, call.id)
		}
	}
	return ids
}

type batchTasks struct {
	*stage15TaskRouter
	trace   *batchTrace
	getHook func(context.Context, *task.GetTaskReq) (*task.GetTaskResp, error)
}

var _ server.TaskDepsClient = (*batchTasks)(nil)

func (c *batchTasks) SubmitTask(ctx context.Context, req *task.SubmitTaskReq) (*task.SubmitTaskResp, error) {
	c.trace.add("submit", req.Spec.TaskID)
	return c.stage15TaskRouter.SubmitTask(ctx, req)
}

func (c *batchTasks) GetTask(ctx context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
	c.trace.add("get", req.TaskID)
	if c.getHook != nil {
		return c.getHook(ctx, req)
	}
	return c.stage15TaskRouter.GetTask(ctx, req)
}

func (c *batchTasks) DependenciesSatisfied(ctx context.Context, req *task.DependenciesSatisfiedReq) (*task.DependenciesSatisfiedResp, error) {
	c.trace.add("release", req.TaskID)
	return c.ensureActor(req.TaskID).DependenciesSatisfied(ctx, req)
}

func (c *batchTasks) DependencyFailed(ctx context.Context, req *task.DependencyFailedReq) (*task.DependencyFailedResp, error) {
	c.trace.add("fail", req.TaskID)
	return c.ensureActor(req.TaskID).DependencyFailed(ctx, req)
}

func (c *batchTasks) snapshot(t *testing.T, spec model.TaskSpec) *task.GetTaskResp {
	t.Helper()
	got, err := c.stage15TaskRouter.GetTask(t.Context(), &task.GetTaskReq{TaskID: spec.TaskID, Generation: spec.Generation})
	require.NoError(t, err)
	return got
}

type batchGate struct {
	server.DepGateClient
	trace        *batchTrace
	registerHook func(context.Context, *depgate.RegisterBatchReq) (*depgate.RegisterBatchResp, error)
	evalHook     func(context.Context, *depgate.EvaluateUpstreamReq) (*depgate.EvaluateUpstreamResp, error)
}

func (g *batchGate) RegisterBatch(ctx context.Context, req *depgate.RegisterBatchReq) (*depgate.RegisterBatchResp, error) {
	g.trace.add("register", req.Namespace)
	if g.registerHook != nil {
		return g.registerHook(ctx, req)
	}
	return g.DepGateClient.RegisterBatch(ctx, req)
}

func (g *batchGate) EvaluateUpstream(ctx context.Context, req *depgate.EvaluateUpstreamReq) (*depgate.EvaluateUpstreamResp, error) {
	for _, snap := range req.Snapshots {
		g.trace.add("evaluate", snap.TaskID)
	}
	if g.evalHook != nil {
		return g.evalHook(ctx, req)
	}
	return g.DepGateClient.EvaluateUpstream(ctx, req)
}

func batchActors() (*batchTasks, *batchGate) {
	tr := &batchTrace{}
	tasks := &batchTasks{stage15TaskRouter: newStage15TaskRouter(batchClock), trace: tr}
	gate := gateruntime.NewDependencyGateActor(gateruntime.Options{Clock: batchClock})
	gate.SetID(batchNamespace)
	gate.SetStateManager(actorrt.NewMemStateManager())
	return tasks, &batchGate{DepGateClient: gate, trace: tr}
}

func TestBatchSubmitAdversarialPrevalidation(t *testing.T) {
	// Probe 1: sibling single-submit/stop paths are exercised by separate cases below.
	// Probe 2: batch limit, duplicate task key, shared owner ID in separate namespaces.
	// Probe 3: actor RPC trace observes no pre-validation side effects independently of HTTP.
	// Probe 4: transport rejection and the readiness save fault are exercised below.
	// Probe 5: real router, authenticated requests, bytes through the HTTP decoder.
	root := batchSpec(batchNamespace, "root")
	other := batchSpec("other-team", "root")
	badID := batchSpec(batchNamespace, "bad-id")
	badID.TaskID = "non-deterministic"
	duplicateSecret := batchSpec(batchNamespace, "duplicate-secret")
	ref := model.SecretRef{Name: "GIT_AUTH", Source: "GIT_AUTH", Scope: model.SecretScopeGitCredHelper}
	duplicateSecret.SecretRefs = []model.SecretRef{ref, ref}
	require.NoError(t, duplicateSecret.Validate(), "fixture should fail the HTTP secret-ref check only")
	oversized := make([]model.TaskSpec, 257)
	for i := range oversized {
		oversized[i] = batchSpec(batchNamespace, strconv.Itoa(i))
	}
	for _, tc := range []struct {
		name        string
		specs       []model.TaskSpec
		status      int
		code        string
		omitGate    bool
		legacyTasks bool
	}{
		{"empty", nil, 400, "INVALID_ARGUMENT", false, false},
		{"over 256", oversized, 400, "INVALID_ARGUMENT", false, false},
		{"mixed namespace", []model.TaskSpec{root, other}, 400, "MIXED_NAMESPACE", false, false},
		{"non-deterministic ID", []model.TaskSpec{root, badID}, 400, "INVALID_ARGUMENT", false, false},
		{"duplicate task ID", []model.TaskSpec{root, root}, 400, "INVALID_ARGUMENT", false, false},
		{"invalid secret ref", []model.TaskSpec{root, duplicateSecret}, 422, "INVALID_SECRET_REF", false, false},
		{"missing gate", []model.TaskSpec{root}, 503, "DEPGATE_SERVICE_UNAVAILABLE", true, false},
		{"missing task extension", []model.TaskSpec{root}, 503, "DEPGATE_SERVICE_UNAVAILABLE", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tasks, gate := batchActors()
			var tcGate server.DepGateClient = gate
			if tc.omitGate {
				tcGate = nil
			}
			var tcTasks server.TaskClient = tasks
			if tc.legacyTasks {
				tcTasks = struct{ server.TaskClient }{tasks}
			}
			s := batchServer(t, tcTasks, tcGate, nil)
			require.False(t, tasks.snapshot(t, root).Found)
			rec := postBatch(t, s, tc.specs...)
			requireBatchError(t, rec, tc.status, tc.code)
			require.Empty(t, tasks.trace.calls)
			require.False(t, tasks.snapshot(t, root).Found)
		})
	}
}

func TestBatchExternalDependencyErrors(t *testing.T) {
	for _, tc := range []struct {
		name         string
		ns           string
		transportErr bool
		status       int
		code         string
	}{
		{"missing", batchNamespace, false, 400, "UNKNOWN_DEPENDENCY"},
		{"cross namespace", "another-team", false, 400, "UNKNOWN_DEPENDENCY"},
		{"transport error", batchNamespace, true, 502, "TASK_SERVICE_ERROR"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tasks, gate := batchActors()
			up := batchSpec(tc.ns, "external")
			child := batchChild("child", batchDep(up, model.DepOnSucceeded))
			if tc.ns != batchNamespace {
				seedBatchActor(t, tasks, up)
			}
			if tc.transportErr {
				tasks.getHook = func(context.Context, *task.GetTaskReq) (*task.GetTaskResp, error) {
					return nil, errors.New("lookup unavailable")
				}
			}
			require.False(t, tasks.snapshot(t, child).Found)
			rec := postBatch(t, batchServer(t, tasks, gate, nil), child)
			requireBatchError(t, rec, tc.status, tc.code)
			require.Equal(t, []string{up.TaskID}, tasks.trace.ids("get"))
			require.Empty(t, tasks.trace.ids("register"))
			require.Empty(t, tasks.trace.ids("submit"))
			require.False(t, tasks.snapshot(t, child).Found)
		})
	}
}

func seedBatchActor(t *testing.T, tasks *batchTasks, spec model.TaskSpec) {
	t.Helper()
	req := batchSubmitReq(spec)
	resp, err := tasks.stage15TaskRouter.SubmitTask(t.Context(), &req)
	require.NoError(t, err)
	require.True(t, resp.Accepted, resp.Reason)
}

func TestBatchSubmitCyclicBatchWithPreviouslyRegisteredUpstream(t *testing.T) {
	tasks, gate := batchActors()
	root := batchSpec(batchNamespace, "registered-first")
	left, right := batchSpec(batchNamespace, "left"), batchSpec(batchNamespace, "right")
	left.DependsOn = []model.TaskDependency{batchDep(root, model.DepOnSucceeded), batchDep(right, model.DepOnSucceeded)}
	right.DependsOn = []model.TaskDependency{batchDep(left, model.DepOnSucceeded)}
	s := batchServer(t, tasks, gate, nil)
	first := postBatch(t, s, root)
	require.False(t, tasks.snapshot(t, left).Found)
	rec := postBatch(t, s, left, right)
	require.Equal(t, http.StatusOK, first.Code, first.Body.String())
	got := requireBatchError(t, rec, 400, "DEPENDENCY_CYCLE")
	require.Len(t, got.CyclePath, 3)
	require.Equal(t, got.CyclePath[0], got.CyclePath[2])
	require.ElementsMatch(t, []string{left.TaskID, right.TaskID}, got.CyclePath[:2])
	require.Equal(t, []string{root.TaskID}, tasks.trace.ids("submit"))
	require.False(t, tasks.snapshot(t, left).Found)
	require.False(t, tasks.snapshot(t, right).Found)
	require.Equal(t, model.TaskStatusQueued, tasks.snapshot(t, root).Status)
}

func TestBatchConcurrentCrossBatchCycleRejection(t *testing.T) {
	tasks, gate := batchActors()
	left, right := batchSpec(batchNamespace, "concurrent-left"), batchSpec(batchNamespace, "concurrent-right")
	left.DependsOn = []model.TaskDependency{batchDep(right, model.DepOnSucceeded)}
	right.DependsOn = []model.TaskDependency{batchDep(left, model.DepOnSucceeded)}
	// Model both requests resolving committed external snapshots. The gate RPC is
	// the arbitration seam: the earlier actor can classify immutable replays as
	// INVALID_ARGUMENT, so inject its documented structured cycle verdict here.
	tasks.getHook = func(ctx context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
		for _, spec := range []model.TaskSpec{left, right} {
			if spec.TaskID == req.TaskID {
				return &task.GetTaskResp{Found: true, Spec: spec, Generation: spec.Generation, Status: model.TaskStatusQueued}, nil
			}
		}
		return tasks.stage15TaskRouter.GetTask(ctx, req)
	}
	cycle := []string{left.TaskID, right.TaskID, left.TaskID}
	var mu sync.Mutex
	var registered string
	gate.registerHook = func(_ context.Context, req *depgate.RegisterBatchReq) (*depgate.RegisterBatchResp, error) {
		mu.Lock()
		defer mu.Unlock()
		if len(req.Tasks) != 1 || len(req.KnownUpstreams) != 1 || req.KnownUpstreams[0].TaskID != req.Tasks[0].DependsOn[0].TaskID {
			return nil, errors.New("incorrect cross-batch registration")
		}
		if registered != "" {
			return &depgate.RegisterBatchResp{ErrorCode: depgate.ErrorCodeCycle, CyclePath: cycle}, nil
		}
		registered = req.Tasks[0].TaskID
		return &depgate.RegisterBatchResp{Accepted: true}, nil
	}
	s := batchServer(t, tasks, gate, nil)
	require.False(t, tasks.snapshot(t, left).Found)
	require.False(t, tasks.snapshot(t, right).Found)
	var replies [2]*httptest.ResponseRecorder
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, spec := range []model.TaskSpec{left, right} {
		// Build bytes on the test goroutine; handlers only touch their recorder.
		rec := httptest.NewRecorder()
		req := batchHTTPInput(t, spec)
		wg.Go(func() { <-start; s.PublicHandler().ServeHTTP(rec, req); replies[i] = rec })
	}
	close(start)
	wg.Wait()
	for i, spec := range []model.TaskSpec{left, right} {
		if spec.TaskID == registered {
			require.Equal(t, 200, replies[i].Code, replies[i].Body.String())
			require.Equal(t, model.TaskStatusWaitingDeps, tasks.snapshot(t, spec).Status)
		} else {
			got := requireBatchError(t, replies[i], 400, "DEPENDENCY_CYCLE")
			require.Equal(t, cycle, got.CyclePath)
			require.False(t, tasks.snapshot(t, spec).Found)
		}
	}
	require.NotEmpty(t, registered)
	require.Equal(t, []string{registered}, tasks.trace.ids("submit"))
}

func batchHTTPInput(t *testing.T, spec model.TaskSpec) *http.Request {
	t.Helper()
	req := batchSubmitReq(spec)
	raw, err := json.Marshal(client.SubmitTasksRequest{Tasks: []model.TaskSpec{spec}, IssuedAt: req.IssuedAt, SubmitDeadline: req.SubmitDeadline})
	require.NoError(t, err)
	r := httptest.NewRequest(http.MethodPost, batchPath, bytes.NewReader(raw))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer "+testAPIToken)
	return r
}

func TestBatchSubmitDownstreamFirstAndInputOrder(t *testing.T) {
	tasks, gate := batchActors()
	root := batchSpec(batchNamespace, "root")
	spare := batchSpec(batchNamespace, "spare")
	child := batchChild("child", batchDep(root, model.DepOnSucceeded))
	s := batchServer(t, tasks, gate, nil)
	require.False(t, tasks.snapshot(t, child).Found)
	rec := postBatch(t, s, root, child, spare)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	submissions := tasks.trace.ids("submit")
	require.Len(t, submissions, 3)
	require.Equal(t, child.TaskID, submissions[0])
	require.ElementsMatch(t, []string{root.TaskID, spare.TaskID}, submissions[1:])
	require.Equal(t, batchCall{"register", batchNamespace}, tasks.trace.calls[0])
	got := decodeResponse[client.SubmitTasksResponse](t, rec)
	require.Equal(t, []task.SubmitTaskResp{
		{Accepted: true, TaskID: root.TaskID, Generation: 1, Status: model.TaskStatusQueued},
		{Accepted: true, TaskID: child.TaskID, Generation: 1, Status: model.TaskStatusWaitingDeps},
		{Accepted: true, TaskID: spare.TaskID, Generation: 1, Status: model.TaskStatusQueued},
	}, got.Tasks)
	require.Equal(t, model.TaskStatusWaitingDeps, tasks.snapshot(t, child).Status)
}

func TestBatchSubmitSubscribeBeforeSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name            string
		condition       model.TaskDependencyCondition
		initial, latest model.TaskStatus
		ready           bool
	}{
		{"already succeeded", model.DepOnSucceeded, model.TaskStatusSucceeded, model.TaskStatusSucceeded, false},
		{"already ready", model.DepOnReady, model.TaskStatusRunning, model.TaskStatusRunning, true},
		{"completes during registration", model.DepOnSucceeded, model.TaskStatusRunning, model.TaskStatusSucceeded, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tasks, gate := batchActors()
			up := batchSpec(batchNamespace, "external")
			child := batchChild("child", batchDep(up, tc.condition))
			status := tc.initial
			tasks.getHook = batchExternalSnapshot(tasks, up, func() task.GetTaskResp {
				return task.GetTaskResp{Status: status, Ready: tc.ready}
			})
			var registration *depgate.RegisterBatchReq
			gate.registerHook = func(ctx context.Context, req *depgate.RegisterBatchReq) (*depgate.RegisterBatchResp, error) {
				registration = req
				out, err := gate.DepGateClient.RegisterBatch(ctx, req)
				status = tc.latest // deliberately no live event; a post-registration read must find this.
				return out, err
			}
			s := batchServer(t, tasks, gate, nil)
			require.False(t, tasks.snapshot(t, child).Found)
			rec := postBatch(t, s, child)
			require.Equal(t, 200, rec.Code, rec.Body.String())
			require.NotNil(t, registration)
			require.Equal(t, batchNamespace, registration.Namespace)
			require.Equal(t, []depgate.UpstreamSnapshot{{TaskID: up.TaskID, Generation: 1, Status: tc.initial, Ready: tc.ready}}, registration.KnownUpstreams)
			requireBatchTracePrefix(t, tasks.trace, []batchCall{
				{"get", up.TaskID}, {"register", batchNamespace}, {"submit", child.TaskID},
				{"get", up.TaskID}, {"evaluate", up.TaskID}, {"release", child.TaskID},
			})
			got := decodeResponse[client.SubmitTasksResponse](t, rec)
			require.Len(t, got.Tasks, 1)
			require.Equal(t, model.TaskStatusQueued, got.Tasks[0].Status)
			require.Equal(t, model.TaskStatusQueued, tasks.snapshot(t, child).Status)
		})
	}
}

func batchExternalSnapshot(tasks *batchTasks, spec model.TaskSpec, snapshot func() task.GetTaskResp) func(context.Context, *task.GetTaskReq) (*task.GetTaskResp, error) {
	return func(ctx context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
		if req.TaskID == spec.TaskID {
			out := snapshot()
			out.Found, out.Spec, out.Generation = true, spec, spec.Generation
			return &out, nil
		}
		return tasks.stage15TaskRouter.GetTask(ctx, req)
	}
}

func requireBatchTracePrefix(t *testing.T, tr *batchTrace, want []batchCall) {
	t.Helper()
	tr.mu.Lock()
	defer tr.mu.Unlock()
	require.GreaterOrEqual(t, len(tr.calls), len(want))
	require.Equal(t, want, tr.calls[:len(want)])
}

func TestBatchSubmitCascadesFailureAndReleasesOnCompleted(t *testing.T) {
	tasks, gate := batchActors()
	up := batchSpec(batchNamespace, "failed-upstream")
	failDep := batchDep(up, model.DepOnSucceeded)
	failDep.OnUpstreamFail = model.UpstreamFailFail
	failed := batchChild("fails", failDep)
	canceled := batchChild("cancels", batchDep(failed, model.DepOnSucceeded))
	released := batchChild("completed", batchDep(failed, model.DepOnCompleted))
	const reason = "upstream executor failed"
	tasks.getHook = batchExternalSnapshot(tasks, up, func() task.GetTaskResp {
		return task.GetTaskResp{Status: model.TaskStatusFailed, Reason: "snapshot fallback", Terminal: &task.TerminalReceipt{ErrorMessage: reason, TerminationReason: "receipt fallback"}}
	})
	var known []depgate.UpstreamSnapshot
	gate.registerHook = func(ctx context.Context, req *depgate.RegisterBatchReq) (*depgate.RegisterBatchResp, error) {
		known = req.KnownUpstreams
		return gate.DepGateClient.RegisterBatch(ctx, req)
	}
	require.False(t, tasks.snapshot(t, failed).Found)
	rec := postBatch(t, batchServer(t, tasks, gate, nil), released, canceled, failed)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	require.Equal(t, []depgate.UpstreamSnapshot{{TaskID: up.TaskID, Generation: 1, Status: model.TaskStatusFailed, Reason: reason}}, known)
	got := decodeResponse[client.SubmitTasksResponse](t, rec)
	require.Len(t, got.Tasks, 3)
	require.Equal(t, model.TaskStatusQueued, got.Tasks[0].Status)
	require.Equal(t, model.TaskStatusCanceled, got.Tasks[1].Status)
	require.Equal(t, model.TaskStatusFailed, got.Tasks[2].Status)
	require.ElementsMatch(t, []string{canceled.TaskID, failed.TaskID}, tasks.trace.ids("fail"))
	require.Equal(t, []string{released.TaskID}, tasks.trace.ids("release"))
	for _, spec := range []model.TaskSpec{failed, canceled} {
		snap := tasks.snapshot(t, spec)
		require.NotNil(t, snap.Terminal)
		require.Equal(t, model.TerminationReasonDependencyFailed, snap.Terminal.TerminationReason)
	}
	require.Equal(t, model.TaskStatusQueued, tasks.snapshot(t, released).Status)
}

func TestSingleSubmitDependsOnRejectsBeforeTaskCreation(t *testing.T) {
	for _, kind := range []string{"cycle", "missing lookup", "unknown at gate"} {
		t.Run(kind, func(t *testing.T) {
			tasks, gate := batchActors()
			up := batchSpec(batchNamespace, "single-upstream")
			child := batchChild("single-child", batchDep(up, model.DepOnSucceeded))
			cycle := []string{up.TaskID, child.TaskID, up.TaskID}
			if kind != "missing lookup" {
				seedBatchActor(t, tasks, up)
			}
			gate.registerHook = func(context.Context, *depgate.RegisterBatchReq) (*depgate.RegisterBatchResp, error) {
				if kind == "cycle" {
					return &depgate.RegisterBatchResp{ErrorCode: depgate.ErrorCodeCycle, CyclePath: cycle}, nil
				}
				return &depgate.RegisterBatchResp{ErrorCode: depgate.ErrorCodeUnknownDep, UnknownTaskID: up.TaskID}, nil
			}
			require.False(t, tasks.snapshot(t, child).Found)
			rec := postBatchSingle(t, batchServer(t, tasks, gate, nil), child)
			if kind == "cycle" {
				got := requireBatchError(t, rec, 400, "DEPENDENCY_CYCLE")
				require.Equal(t, cycle, got.CyclePath)
			} else {
				got := requireBatchError(t, rec, 400, "UNKNOWN_DEPENDENCY")
				if kind == "unknown at gate" {
					require.Equal(t, up.TaskID, got.UnknownTaskID)
				}
			}
			if kind == "missing lookup" {
				require.Empty(t, tasks.trace.ids("register"))
			} else {
				require.Equal(t, []string{batchNamespace}, tasks.trace.ids("register"))
			}
			require.Equal(t, []string{up.TaskID}, tasks.trace.ids("get"))
			require.Empty(t, tasks.trace.ids("submit"))
			require.False(t, tasks.snapshot(t, child).Found)
		})
	}
}

func TestSingleSubmitDependsOnDefersDurableQueueUntilReleased(t *testing.T) {
	for _, ready := range []bool{false, true} {
		t.Run(fmt.Sprintf("upstream ready=%t", ready), func(t *testing.T) {
			tasks, gate := batchActors()
			up := batchSpec(batchNamespace, "single-upstream")
			child := batchChild("single-waiter", batchDep(up, model.DepOnReady))
			tasks.getHook = batchExternalSnapshot(tasks, up, func() task.GetTaskResp {
				return task.GetTaskResp{Status: model.TaskStatusRunning, Ready: ready}
			})
			// A separate TaskClient observes dispatcher lookups even if EnsureQueuedDurable
			// returns without claiming because the task is WAITING_DEPS.
			dispatchReads := &batchTrace{}
			dispatcherTasks := &batchTasks{stage15TaskRouter: tasks.stage15TaskRouter, trace: dispatchReads}
			registry := &fakeRegistryClient{}
			dispatcher := &server.Dispatcher{Tasks: dispatcherTasks, Registry: registry}
			require.False(t, tasks.snapshot(t, child).Found)
			rec := postBatchSingle(t, batchServer(t, tasks, gate, dispatcher), child)
			require.Equal(t, 200, rec.Code, rec.Body.String())
			requireBatchTracePrefix(t, tasks.trace, []batchCall{
				{"get", up.TaskID}, {"register", batchNamespace}, {"submit", child.TaskID},
				{"get", up.TaskID}, {"evaluate", up.TaskID},
			})
			want := model.TaskStatusWaitingDeps
			if ready {
				want = model.TaskStatusQueued
				require.Equal(t, []string{child.TaskID}, dispatchReads.ids("get"))
				require.Len(t, registry.claims, 1)
			} else {
				require.Empty(t, dispatchReads.ids("get"))
				require.Empty(t, registry.claims)
			}
			got := decodeResponse[task.SubmitTaskResp](t, rec)
			require.Equal(t, want, got.Status)
			require.Equal(t, want, tasks.snapshot(t, child).Status)
		})
	}
}

type readinessObservation struct {
	payload   task.ReadinessChangedPayload
	persisted bool
	reentered bool
}

func TestBatchTaskReadinessNotifierAfterCommitOutsideTurn(t *testing.T) {
	spec := batchSpec(batchNamespace, "notifier")
	sm := actorrt.NewMemStateManager()
	store := testspy.WrapStateManagerWithSpyAndFaults(sm)
	opt := gentask.Options{Clock: batchClock, ReminderScheduler: stage15ReminderScheduler{}, SuppressNonDaprOutbox: true}
	var a *gentask.TaskActor
	var observations []readinessObservation
	wired := setBatchHook(&opt, "ReadinessNotifier", func(payload task.ReadinessChangedPayload) {
		observations = append(observations, observeReadinessCommit(t.Context(), a, sm, payload))
	})
	a = gentask.NewTaskActor(opt)
	a.SetID(spec.TaskID)
	a.SetStateManager(store)
	query := &task.GetTaskReq{TaskID: spec.TaskID, Generation: spec.Generation}
	report := startBatchTask(t, a, spec)
	injected := errors.New("write failed")
	store.FailNextSave(injected)
	_, err := a.ReportReadiness(t.Context(), &report)
	require.ErrorIs(t, err, injected)
	rolledBackCount := len(observations)
	snap, err := a.GetTask(t.Context(), query)
	require.NoError(t, err)
	require.False(t, snap.Ready)
	applied, err := a.ReportReadiness(t.Context(), &report)
	require.NoError(t, err)
	require.True(t, applied.Accepted && applied.Changed)
	committedCount := len(observations)
	replay, err := a.ReportReadiness(t.Context(), &report)
	require.NoError(t, err)
	require.True(t, replay.Accepted && !replay.Changed)
	req := &task.CheckpointReq{TaskID: spec.TaskID, Generation: spec.Generation, Attempt: report.Attempt, LeaseID: report.LeaseID, CheckpointSeq: 1, OutcomeDigest: "checkpoint", SavedAt: batchClock()}
	check, err := a.Checkpoint(t.Context(), req)
	require.NoError(t, err)
	require.True(t, check.Accepted, check.Reason)
	a = gentask.NewTaskActor(opt)
	a.SetID(spec.TaskID)
	a.SetStateManager(sm.SimulateDeactivate())
	snap, err = a.GetTask(t.Context(), query)
	require.NoError(t, err)
	require.True(t, snap.Ready, "committed state survives reactivation")
	report.Ready = false
	applied, err = a.ReportReadiness(t.Context(), &report)
	require.NoError(t, err)
	require.True(t, applied.Accepted && applied.Changed)
	require.True(t, wired)
	require.Zero(t, rolledBackCount)
	require.Equal(t, 1, committedCount)
	require.Len(t, observations, 2)
	for i, got := range observations {
		require.True(t, got.persisted, "notification %d observed committed ownership/readiness", i)
		require.True(t, got.reentered, "notification %d can reenter a turn on the same actor", i)
		require.Equal(t, spec.TaskID, got.payload.TaskID)
		require.Equal(t, spec.Owner, got.payload.Owner)
		require.Equal(t, spec.Generation, got.payload.Generation)
		require.Equal(t, report.Attempt, got.payload.Attempt)
		require.Equal(t, i == 0, got.payload.Ready)
	}
}

func observeReadinessCommit(ctx context.Context, a *gentask.TaskActor, sm *actorrt.MemStateManager, payload task.ReadinessChangedPayload) readinessObservation {
	query := &task.GetTaskReq{TaskID: payload.TaskID, Generation: payload.Generation}
	// Read the committed bytes separately from the actor, then exercise an RPC
	// that actually acquires turnMu. The deadline is only a deadlock guard.
	out := readinessObservation{payload: payload}
	env, err := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm.SimulateDeactivate())
	out.persisted = err == nil && env.Domain.Task != nil && env.Domain.Task.Ready == payload.Ready
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	done := make(chan bool, 1)
	go func() {
		snap, err := a.GetTask(ctx, query)
		done <- err == nil && snap.Found && snap.Ready == payload.Ready
	}()
	select {
	case out.reentered = <-done:
	case <-ctx.Done():
	}
	return out
}

func startBatchTask(t *testing.T, a *gentask.TaskActor, spec model.TaskSpec) task.ReportReadinessReq {
	t.Helper()
	const lease = "readiness-test-lease"
	req := batchSubmitReq(spec)
	submit, err := a.SubmitTask(t.Context(), &req)
	require.NoError(t, err)
	require.True(t, submit.Accepted, submit.Reason)
	bind, err := a.BindLease(t.Context(), &task.BindLeaseReq{TaskID: spec.TaskID, Generation: spec.Generation, LeaseID: lease, LeaseKey: "readiness-claim", ProcessID: "readiness-process"})
	require.NoError(t, err)
	require.True(t, bind.Accepted, bind.Reason)
	started, err := a.StartExecution(t.Context(), &task.StartExecutionReq{TaskID: spec.TaskID, Generation: spec.Generation, Attempt: bind.Attempt, LeaseID: lease})
	require.NoError(t, err)
	require.True(t, started.Accepted, started.Reason)
	return task.ReportReadinessReq{TaskID: spec.TaskID, Generation: spec.Generation, Attempt: bind.Attempt, LeaseID: lease, Ready: true, ReportedAt: batchClock()}
}

func TestBatchForwarderLazyStartAndStopWithoutStart(t *testing.T) {
	tasks, gate := batchActors()
	tag := pprof.Labels("nib-batch-test", t.Name())
	var s *server.Server
	pprof.Do(t.Context(), tag, func(context.Context) { s = batchServer(t, tasks, gate, nil) })
	before := batchLabeledGoroutines(t.Name())
	up := batchSpec(batchNamespace, "lifecycle-upstream")
	child := batchChild("lifecycle-child", batchDep(up, model.DepOnReady))
	tasks.getHook = batchExternalSnapshot(tasks, up, func() task.GetTaskResp { return task.GetTaskResp{Status: model.TaskStatusRunning} })
	rec := postBatch(t, s, child)
	readiness := batchReadinessHook(s)
	require.Zero(t, before, "New must not start a background worker")
	require.Equal(t, 200, rec.Code, rec.Body.String())
	require.NotNil(t, readiness)
	require.Equal(t, model.TaskStatusWaitingDeps, tasks.snapshot(t, child).Status)
	verifyBatchForwarderDrain(t, s, gate, readiness, up)
	require.Equal(t, []string{child.TaskID}, tasks.trace.ids("release"))
	require.Empty(t, tasks.trace.ids("fail"))
	require.Equal(t, model.TaskStatusQueued, tasks.snapshot(t, child).Status, "NotReady must not retract a released dependent")
}

func batchReadinessHook(s *server.Server) func(task.ReadinessChangedPayload) {
	method := reflect.ValueOf(s).MethodByName("TaskReadinessNotifier")
	if !method.IsValid() {
		return nil
	}
	out := method.Call(nil)[0]
	return out.Convert(reflect.TypeFor[func(task.ReadinessChangedPayload)]()).Interface().(func(task.ReadinessChangedPayload))
}

func batchLabeledGoroutines(name string) int {
	var dumps bytes.Buffer
	_ = pprof.Lookup("goroutine").WriteTo(&dumps, 1) // bytes.Buffer.Write cannot fail
	return bytes.Count(dumps.Bytes(), []byte(strconv.Quote(name)))
}

func verifyBatchForwarderDrain(t *testing.T, s *server.Server, gate *batchGate, notify func(task.ReadinessChangedPayload), up model.TaskSpec) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	first, release := make(chan struct{}), make(chan struct{})
	var unblock sync.Once
	defer unblock.Do(func() { close(release) })
	processed := make(chan bool, 3)
	gate.evalHook = func(callCtx context.Context, req *depgate.EvaluateUpstreamReq) (*depgate.EvaluateUpstreamResp, error) {
		if len(req.Snapshots) != 1 || req.Namespace != up.Owner.Namespace || req.Snapshots[0].TaskID != up.TaskID || req.Snapshots[0].Status != model.TaskStatusRunning || req.Snapshots[0].Generation != up.Generation {
			return nil, errors.New("invalid readiness forwarder snapshot")
		}
		snap := req.Snapshots[0]
		if snap.Ready {
			close(first)
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		if err := callCtx.Err(); err != nil {
			return nil, err
		}
		out, err := gate.DepGateClient.EvaluateUpstream(callCtx, req)
		processed <- snap.Ready
		return out, err
	}
	tag := pprof.Labels("nib-batch-test", t.Name())
	event := task.ReadinessChangedPayload{TaskID: up.TaskID, Owner: up.Owner, Generation: up.Generation, Ready: true}
	pprof.Do(ctx, tag, func(context.Context) { notify(event) })
	select {
	case <-first:
	case <-ctx.Done():
		t.Fatal("first event did not reach the gate")
	}
	require.NoError(t, s.StopPublic(ctx))
	event.Ready = false
	notify(event) // This enqueue occurs after StopPublic, while the first RPC is in flight.
	unblock.Do(func() { close(release) })
	require.NoError(t, s.Stop(ctx))
	require.Len(t, processed, 2, "Stop must finish in-flight and queued events")
	require.True(t, <-processed)
	require.False(t, <-processed)
	// The drain signal and goroutine exit are distinct points. Poll for exit
	// only after the deterministic assertions that Stop drained both RPCs.
	require.Eventually(t, func() bool { return batchLabeledGoroutines(t.Name()) == 0 }, time.Second, 10*time.Millisecond, "forwarder goroutine survives Stop")
}

// batchSubmitFaultTasks injects failures at the TaskActor submission seam while
// preserving the real server route and actor state used by these regressions.
type batchSubmitFaultTasks struct {
	*batchTasks
	submit func(context.Context, *task.SubmitTaskReq) (*task.SubmitTaskResp, error)
}

func (c *batchSubmitFaultTasks) SubmitTask(ctx context.Context, req *task.SubmitTaskReq) (*task.SubmitTaskResp, error) {
	c.trace.add("submit", req.Spec.TaskID)
	if c.submit != nil {
		return c.submit(ctx, req)
	}
	return c.stage15TaskRouter.SubmitTask(ctx, req)
}

type batchDispatchTasks struct {
	*batchTasks
	mu          sync.Mutex
	failTaskID  string
	failOnce    bool
	observedIDs []string
}

func (c *batchDispatchTasks) GetTask(ctx context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
	c.mu.Lock()
	c.observedIDs = append(c.observedIDs, req.TaskID)
	fail := c.failOnce && req.TaskID == c.failTaskID
	if fail {
		c.failOnce = false
	}
	c.mu.Unlock()
	if fail {
		return nil, errors.New("injected durable queue lookup failure")
	}
	return c.batchTasks.GetTask(ctx, req)
}

func TestBatchPartialSubmissionFailures(t *testing.T) {
	for _, tc := range []struct {
		name          string
		failure       string
		wantStatus    int
		wantCode      string
		wantPersisted []bool
	}{
		{name: "rejected second task", failure: "reject", wantStatus: http.StatusConflict, wantCode: "TASK_REJECTED", wantPersisted: []bool{true, false}},
		{name: "transport error on second task", failure: "transport", wantStatus: http.StatusServiceUnavailable, wantCode: "BATCH_PARTIAL_RETRYABLE", wantPersisted: []bool{true, false}},
		{name: "durable queue error on second task", failure: "durable", wantStatus: http.StatusServiceUnavailable, wantCode: "BATCH_PARTIAL_RETRYABLE", wantPersisted: []bool{true, true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tasks, gate := batchActors()
			first, second := batchSpec(batchNamespace, "partial-first"), batchSpec(batchNamespace, "partial-second")
			faultTasks := &batchSubmitFaultTasks{batchTasks: tasks}
			if tc.failure == "reject" {
				faultTasks.submit = func(ctx context.Context, req *task.SubmitTaskReq) (*task.SubmitTaskResp, error) {
					if req.Spec.TaskID == second.TaskID {
						return &task.SubmitTaskResp{TaskID: second.TaskID, Generation: second.Generation, Reason: "immutable replay conflict"}, nil
					}
					return tasks.stage15TaskRouter.SubmitTask(ctx, req)
				}
			}
			if tc.failure == "transport" {
				faultTasks.submit = func(ctx context.Context, req *task.SubmitTaskReq) (*task.SubmitTaskResp, error) {
					if req.Spec.TaskID == second.TaskID {
						return nil, errors.New("injected later SubmitTask transport error")
					}
					return tasks.stage15TaskRouter.SubmitTask(ctx, req)
				}
			}
			var dispatcher *server.Dispatcher
			var dispatchTasks *batchDispatchTasks
			if tc.failure == "durable" {
				dispatchTasks = &batchDispatchTasks{batchTasks: tasks, failTaskID: second.TaskID, failOnce: true}
				dispatcher = &server.Dispatcher{Tasks: dispatchTasks, Registry: &fakeRegistryClient{}}
			}
			s := batchServer(t, faultTasks, gate, dispatcher)
			rec := postBatch(t, s, first, second)
			requireBatchError(t, rec, tc.wantStatus, tc.wantCode)
			for i, spec := range []model.TaskSpec{first, second} {
				require.Equal(t, tc.wantPersisted[i], tasks.snapshot(t, spec).Found, "persisted actor state for %s", spec.TaskID)
			}
			if tc.failure == "durable" {
				require.Equal(t, []string{first.TaskID, second.TaskID}, dispatchTasks.observedIDs)
			}
		})
	}
}

func TestBatchReleaseFallsBackWhenDurableQueueFails(t *testing.T) {
	for _, failDurableQueue := range []bool{true, false} {
		name := "successful durable queue publishes release"
		if failDurableQueue {
			name = "durable queue error tracks and wakes retry"
		}
		t.Run(name, func(t *testing.T) {
			tasks, gate := batchActors()
			up := batchSpec(batchNamespace, "release-upstream")
			child := batchChild("release-dependent", batchDep(up, model.DepOnReady))
			tasks.getHook = batchExternalSnapshot(tasks, up, func() task.GetTaskResp {
				return task.GetTaskResp{Status: model.TaskStatusRunning, Ready: true}
			})
			dispatchTasks := &batchDispatchTasks{batchTasks: tasks, failTaskID: child.TaskID, failOnce: failDurableQueue}
			registry := &fakeRegistryClient{}
			dispatcher := &server.Dispatcher{Tasks: dispatchTasks, Registry: registry}
			s := batchServer(t, tasks, gate, dispatcher)
			wsConn, wsCtx := subscribeBatchTaskEvents(t, s)
			t.Cleanup(func() { require.NoError(t, wsConn.Close(websocket.StatusNormalClosure, "test complete")) })
			rec := postBatch(t, s, child)
			_ = wsCtx // consumed by the pending WebSocket assertion below.
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.Equal(t, model.TaskStatusQueued, tasks.snapshot(t, child).Status)
			require.Equal(t, []string{child.TaskID}, tasks.trace.ids("release"))
			if failDurableQueue {
				tracked, generation, wakeCount := batchDispatcherSignals(dispatcher, child.TaskID)
				require.True(t, tracked, "TrackTask must receive the released task")
				require.Equal(t, child.Generation, generation)
				require.Greater(t, wakeCount, 0, "Wake must nudge retry after durable queue failure")
				require.Equal(t, []string{child.TaskID}, dispatchTasks.observedIDs)
			} else {
				// Durable admission normally buffers a wake, even without a dispatcher loop.
				require.Len(t, registry.claims, 1)
				require.Equal(t, child.TaskID, registry.claims[0].OwnerActorID)
			}
			requireBatchReleaseEvent(t, wsCtx, wsConn, child.TaskID)
		})
	}
}

func requireBatchReleaseEvent(t *testing.T, ctx context.Context, conn *websocket.Conn, taskID string) {
	t.Helper()
	for {
		_, raw, err := conn.Read(ctx)
		require.NoError(t, err, "waiting for task_released for %s", taskID)
		var event client.WSEvent
		require.NoError(t, json.Unmarshal(raw, &event))
		if event.Type != "task_released" {
			continue
		}
		var payload struct {
			TaskID string `json:"task_id"`
		}
		require.NoError(t, json.Unmarshal(event.Payload, &payload))
		if payload.TaskID == taskID {
			return
		}
	}
}

func batchDispatcherSignals(dispatcher *server.Dispatcher, taskID string) (bool, uint64, int) {
	value := reflect.ValueOf(dispatcher).Elem()
	tracked := value.FieldByName("tracked")
	entry := tracked.MapIndex(reflect.ValueOf(taskID))
	if !entry.IsValid() {
		return false, 0, 0
	}
	generation := entry.Elem().FieldByName("generation").Uint()
	wake := value.FieldByName("wake")
	wakeCount := 0
	if wake.IsValid() && !wake.IsNil() {
		wakeCount = wake.Len()
	}
	return true, generation, wakeCount
}

func subscribeBatchTaskEvents(t *testing.T, s *server.Server) (*websocket.Conn, context.Context) {
	t.Helper()
	httpServer := httptest.NewServer(s.PublicHandler())
	t.Cleanup(httpServer.Close)
	wsURL := "ws" + strings.TrimPrefix(httpServer.URL, "http") + "/api/v1/ws?topics=" + server.TopicTaskEvents
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	t.Cleanup(cancel)
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + testAPIToken}}})
	require.NoError(t, err)
	return conn, ctx
}

type s290cEarlyActionTasks struct {
	*batchTasks
	attempted chan *task.DependenciesSatisfiedResp
	released  atomic.Int32
}

func (c *s290cEarlyActionTasks) DependenciesSatisfied(ctx context.Context, req *task.DependenciesSatisfiedReq) (*task.DependenciesSatisfiedResp, error) {
	resp, err := c.batchTasks.DependenciesSatisfied(ctx, req)
	if err == nil && resp != nil && resp.Accepted {
		c.released.Add(1)
	}
	c.attempted <- resp
	return resp, err
}

func TestSlice290cQCGateActionBeforeSubmit(t *testing.T) {
	tasks, gate := batchActors()
	wrap := &s290cEarlyActionTasks{batchTasks: tasks, attempted: make(chan *task.DependenciesSatisfiedResp, 4)}
	s := batchServer(t, wrap, gate, nil)
	up := batchSpec(batchNamespace, "s290c-early-parent")
	child := batchChild("s290c-early-child", batchDep(up, model.DepOnCompleted))
	require.Equal(t, 200, postBatchSingle(t, s, up).Code)
	gate.registerHook = func(ctx context.Context, req *depgate.RegisterBatchReq) (*depgate.RegisterBatchResp, error) {
		resp, err := gate.DepGateClient.RegisterBatch(ctx, req)
		require.NoError(t, err)
		canceled, err := tasks.CancelTask(ctx, &task.CancelTaskReq{TaskID: up.TaskID, Generation: 1, ControlVersion: 1})
		require.NoError(t, err)
		require.True(t, canceled.Accepted)
		snap := tasks.snapshot(t, up)
		require.NotNil(t, snap.Terminal)
		s.TaskTerminalNotifier()(*snap.Terminal, up.Owner)
		select {
		case early := <-wrap.attempted:
			require.False(t, early.Accepted)
			require.Equal(t, "task does not exist", early.Reason)
		case <-time.After(2 * time.Second):
			t.Fatal("live event did not reach pre-submit boundary")
		}
		return resp, nil
	}
	rec := postBatch(t, s, child)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	require.Equal(t, model.TaskStatusQueued, tasks.snapshot(t, child).Status)
	require.Equal(t, int32(1), wrap.released.Load(), "release must be accepted exactly once")
}

type s290cHeldFailTasks struct {
	*batchTasks
	heldTaskID string
	entered    chan struct{}
	proceed    chan struct{}
	failures   atomic.Int32
}

func (c *s290cHeldFailTasks) DependencyFailed(ctx context.Context, req *task.DependencyFailedReq) (*task.DependencyFailedResp, error) {
	if req.TaskID == c.heldTaskID {
		select {
		case c.entered <- struct{}{}:
		default:
		}
		<-c.proceed
	}
	resp, err := c.batchTasks.DependencyFailed(ctx, req)
	if err == nil && resp != nil && resp.Accepted {
		c.failures.Add(1)
	}
	return resp, err
}

func TestSlice290cQCGrandchildWaitsForChildFailure(t *testing.T) {
	tasks, gate := batchActors()
	wrap := &s290cHeldFailTasks{batchTasks: tasks, entered: make(chan struct{}, 1), proceed: make(chan struct{})}
	var once sync.Once
	unblock := func() { once.Do(func() { close(wrap.proceed) }) }
	defer unblock()
	s := batchServer(t, wrap, gate, nil)
	root := batchSpec(batchNamespace, "s290c-cascade-root")
	child := batchChild("s290c-cascade-child", batchDep(root, model.DepOnSucceeded))
	grand := batchChild("s290c-cascade-grand", batchDep(child, model.DepOnCompleted))
	require.Equal(t, 200, postBatch(t, s, root, child, grand).Code)
	wrap.heldTaskID = child.TaskID
	canceled, err := tasks.CancelTask(t.Context(), &task.CancelTaskReq{TaskID: root.TaskID, Generation: 1, ControlVersion: 1})
	require.NoError(t, err)
	require.True(t, canceled.Accepted)
	snap := tasks.snapshot(t, root)
	require.NotNil(t, snap.Terminal)
	s.TaskTerminalNotifier()(*snap.Terminal, root.Owner)
	select {
	case <-wrap.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("child failure did not reach actor boundary")
	}
	require.Equal(t, model.TaskStatusWaitingDeps, tasks.snapshot(t, grand).Status, "grandchild must not queue before child failure commits")
	unblock()
	require.Eventually(t, func() bool {
		return tasks.snapshot(t, grand).Status == model.TaskStatusQueued
	}, 2*time.Second, 10*time.Millisecond)
	require.Equal(t, model.TaskStatusCanceled, tasks.snapshot(t, child).Status)
	require.Equal(t, int32(1), wrap.failures.Load(), "child failure must commit exactly once")
}

func TestSlice290cQCInternalUpstreamReplay(t *testing.T) {
	tasks, gate := batchActors()
	s := batchServer(t, tasks, gate, nil)
	root := batchSpec(batchNamespace, "s290c-replay-root")
	child := batchChild("s290c-replay-child", batchDep(root, model.DepOnCompleted))
	require.Equal(t, 200, postBatchSingle(t, s, root).Code)
	canceled, err := tasks.CancelTask(t.Context(), &task.CancelTaskReq{TaskID: root.TaskID, Generation: 1, ControlVersion: 1})
	require.NoError(t, err)
	require.True(t, canceled.Accepted)
	rec := postBatch(t, s, root, child)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	got := decodeResponse[client.SubmitTasksResponse](t, rec)
	require.Len(t, got.Tasks, 2)
	require.Equal(t, root.TaskID, got.Tasks[0].TaskID)
	require.Equal(t, child.TaskID, got.Tasks[1].TaskID)
	require.Equal(t, model.TaskStatusQueued, got.Tasks[1].Status)
	require.Equal(t, model.TaskStatusQueued, tasks.snapshot(t, child).Status)
	replay := postBatch(t, s, root, child)
	require.Equal(t, 200, replay.Code, replay.Body.String())
	gotReplay := decodeResponse[client.SubmitTasksResponse](t, replay)
	require.Len(t, gotReplay.Tasks, 2)
	require.Equal(t, root.TaskID, gotReplay.Tasks[0].TaskID)
	require.Equal(t, child.TaskID, gotReplay.Tasks[1].TaskID)
	require.Equal(t, model.TaskStatusQueued, gotReplay.Tasks[1].Status)
	require.Len(t, tasks.trace.ids("release"), 1, "replay must not emit another release")
}

func seedS290cActor(t *testing.T, tasks *batchTasks, spec model.TaskSpec) {
	t.Helper()
	a := gentask.NewTaskActor(gentask.Options{Clock: batchClock, ReminderScheduler: stage15ReminderScheduler{}})
	a.SetID(spec.TaskID)
	a.SetStateManager(actorrt.NewMemStateManager())
	tasks.actors[spec.TaskID] = a
	req := batchSubmitReq(spec)
	resp, err := a.SubmitTask(t.Context(), &req)
	require.NoError(t, err)
	require.True(t, resp.Accepted, resp.Reason)
}

func TestSlice290cQCUpstreamNamespaceExactMatch(t *testing.T) {
	for _, tc := range []struct {
		name   string
		stored string
		ok     bool
	}{
		{name: "exact", stored: batchNamespace, ok: true},
		{name: "leading whitespace", stored: " " + batchNamespace},
		{name: "trailing whitespace", stored: batchNamespace + " "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tasks, gate := batchActors()
			s := batchServer(t, tasks, gate, nil)
			parent := batchSpec(tc.stored, "s290c-ns-parent")
			seedS290cActor(t, tasks, parent)
			child := batchChild("s290c-ns-child", batchDep(parent, model.DepOnCompleted))
			rec := postBatchSingle(t, s, child)
			if tc.ok {
				require.Equal(t, 200, rec.Code, rec.Body.String())
				require.Equal(t, model.TaskStatusWaitingDeps, tasks.snapshot(t, child).Status)
				require.NotEmpty(t, tasks.trace.ids("register"))
				return
			}
			errBody := requireBatchError(t, rec, 400, depgate.ErrorCodeUnknownDep)
			require.Equal(t, parent.TaskID, errBody.UnknownTaskID)
			require.Empty(t, tasks.trace.ids("submit"))
			require.Empty(t, tasks.trace.ids("register"))
		})
	}
}

func TestSlice290cQCInvalidSecretRefStatus(t *testing.T) {
	ref := model.SecretRef{Name: "API_TOKEN", Source: "API_TOKEN", Scope: "typo"}
	duplicate := model.SecretRef{Name: "GIT_AUTH", Source: "GIT_AUTH", Scope: model.SecretScopeGitCredHelper}
	for _, tc := range []struct {
		name string
		refs []model.SecretRef
	}{
		{name: "unsupported scope", refs: []model.SecretRef{ref}},
		{name: "duplicate name", refs: []model.SecretRef{duplicate, duplicate}},
	} {
		for _, single := range []bool{false, true} {
			t.Run(tc.name+map[bool]string{true: "/single", false: "/batch"}[single], func(t *testing.T) {
				tasks, gate := batchActors()
				s := batchServer(t, tasks, gate, nil)
				up := batchSpec(batchNamespace, "s290c-secret-upstream")
				child := batchChild("s290c-secret-child", batchDep(up, model.DepOnCompleted))
				child.SecretRefs = tc.refs
				if single {
					requireBatchError(t, postBatchSingle(t, s, child), 422, "INVALID_SECRET_REF")
				} else {
					requireBatchError(t, postBatch(t, s, up, child), 422, "INVALID_SECRET_REF")
				}
				require.Empty(t, tasks.trace.calls)
			})
		}
	}
}

type s290cFirstReleaseError struct {
	*batchTasks
	failed atomic.Bool
}

func (c *s290cFirstReleaseError) DependenciesSatisfied(ctx context.Context, req *task.DependenciesSatisfiedReq) (*task.DependenciesSatisfiedResp, error) {
	if c.failed.CompareAndSwap(false, true) {
		return nil, errors.New("transient release RPC failure")
	}
	return c.batchTasks.DependenciesSatisfied(ctx, req)
}

func TestSlice290cQCPartialReplayRetriesGateAction(t *testing.T) {
	tasks, gate := batchActors()
	wrap := &s290cFirstReleaseError{batchTasks: tasks}
	s := batchServer(t, wrap, gate, nil)
	up := batchSpec(batchNamespace, "s290c-partial-parent")
	child := batchChild("s290c-partial-child", batchDep(up, model.DepOnCompleted))
	require.Equal(t, 200, postBatchSingle(t, s, up).Code)
	canceled, err := tasks.CancelTask(t.Context(), &task.CancelTaskReq{TaskID: up.TaskID, Generation: 1, ControlVersion: 1})
	require.NoError(t, err)
	require.True(t, canceled.Accepted)
	first := postBatch(t, s, child)
	requireBatchError(t, first, 503, "BATCH_PARTIAL_RETRYABLE")
	replay := postBatch(t, s, child)
	require.Equal(t, 200, replay.Code, replay.Body.String())
	got := decodeResponse[client.SubmitTasksResponse](t, replay)
	require.Len(t, got.Tasks, 1)
	require.Equal(t, model.TaskStatusQueued, got.Tasks[0].Status)
	require.Equal(t, model.TaskStatusQueued, tasks.snapshot(t, child).Status)
}

type s290cLostReleaseReply struct {
	*batchTasks
	lost atomic.Bool
}

func (c *s290cLostReleaseReply) DependenciesSatisfied(ctx context.Context, req *task.DependenciesSatisfiedReq) (*task.DependenciesSatisfiedResp, error) {
	resp, err := c.batchTasks.DependenciesSatisfied(ctx, req)
	if err != nil {
		return nil, err
	}
	if c.lost.CompareAndSwap(false, true) {
		return nil, errors.New("reply lost after actor commit")
	}
	return resp, nil
}

func TestSlice290cQCReplyLossTracksDispatcherOnce(t *testing.T) {
	tasks, gate := batchActors()
	wrap := &s290cLostReleaseReply{batchTasks: tasks}
	registry := &fakeRegistryClient{}
	dispatcher := &server.Dispatcher{Tasks: wrap, Registry: registry}
	s := batchServer(t, wrap, gate, dispatcher)
	up := batchSpec(batchNamespace, "s290c-reply-parent")
	child := batchChild("s290c-reply-child", batchDep(up, model.DepOnCompleted))
	require.Equal(t, 200, postBatchSingle(t, s, up).Code)
	canceled, err := tasks.CancelTask(t.Context(), &task.CancelTaskReq{TaskID: up.TaskID, Generation: 1, ControlVersion: 1})
	require.NoError(t, err)
	require.True(t, canceled.Accepted)
	first := postBatch(t, s, child)
	requireBatchError(t, first, 503, "BATCH_PARTIAL_RETRYABLE")
	require.Equal(t, model.TaskStatusQueued, tasks.snapshot(t, child).Status)
	replay := postBatch(t, s, child)
	require.Equal(t, 200, replay.Code, replay.Body.String())
	childClaims := 0
	for _, claim := range registry.claims {
		if claim.OwnerActorID == child.TaskID {
			childClaims++
		}
	}
	require.Equal(t, 1, childClaims, "lost reply must be recovered without duplicate execution")
}

type s290cGateFactoryCapture struct {
	fakeDaprService
	gate actor.FactoryContext
}

func (s *s290cGateFactoryCapture) RegisterActorImplFactoryContext(f actor.FactoryContext, _ ...actorconfig.Option) {
	if f().Type() == depgate.ActorType {
		s.gate = f
	}
}

type s290cGateStateDapr struct {
	daprclient.Client
	data []byte
	fail bool
}

func (c *s290cGateStateDapr) GetActorState(_ context.Context, _ *daprclient.GetActorStateRequest) (*daprclient.GetActorStateResponse, error) {
	return &daprclient.GetActorStateResponse{Data: slices.Clone(c.data)}, nil
}

func (c *s290cGateStateDapr) SaveStateTransactionally(_ context.Context, _, _ string, ops []*daprclient.ActorStateOperation) error {
	if c.fail {
		c.fail = false
		return errors.New("state transaction unavailable")
	}
	c.data = slices.Clone(ops[0].Value)
	return nil
}

func assertS290cGateRollbackSafe(t *testing.T, factory actor.FactoryContext, remote *s290cGateStateDapr) {
	t.Helper()
	require.NotNil(t, factory)
	impl := factory()
	impl.SetID(batchNamespace)
	impl.SetStateManager(daprstate.NewActorStateManagerContext(depgate.ActorType, batchNamespace, daprstate.NewDaprStateAsyncProvider(remote)))
	gate := impl.(server.DepGateClient)
	at := batchClock()
	_, err := gate.RegisterBatch(t.Context(), &depgate.RegisterBatchReq{Namespace: batchNamespace, RegisteredAt: at, Tasks: []depgate.BatchTaskNode{
		{TaskID: "parent", Generation: 1},
		{TaskID: "child", Generation: 1, DependsOn: []model.TaskDependency{{TaskID: "parent", Condition: model.DepOnSucceeded}}},
	}})
	require.ErrorContains(t, err, "state transaction unavailable")
	require.Empty(t, remote.data)
	evaluated, err := gate.EvaluateUpstream(t.Context(), &depgate.EvaluateUpstreamReq{Namespace: batchNamespace, ObservedAt: at,
		Snapshots: []depgate.UpstreamSnapshot{{TaskID: "parent", Generation: 1, Status: model.TaskStatusSucceeded}},
	})
	require.NoError(t, err)
	require.Empty(t, evaluated.Actions, "uncommitted registration edges must not leak into the next turn")
}

func TestSlice290cQCHostedGateSaveFailureIsolated(t *testing.T) {
	t.Run("standalone registration", func(t *testing.T) {
		remote := &s290cGateStateDapr{fail: true}
		svc := &s290cGateFactoryCapture{}
		bus, err := server.RegisterActors(svc, server.ActorHostConfig{ClientProvider: func() daprclient.Client { return remote }})
		require.NoError(t, err)
		t.Cleanup(bus.Shutdown)
		assertS290cGateRollbackSafe(t, svc.gate, remote)
	})
	t.Run("shared embedded factory", func(t *testing.T) {
		remote := &s290cGateStateDapr{fail: true}
		factory := server.NewHostedDependencyGateActor(func() daprclient.Client { return remote })
		assertS290cGateRollbackSafe(t, func() actor.ServerContext { return factory }, remote)
	})
}

func TestSlice290cQCForwarderRetriesTerminalRPC(t *testing.T) {
	tasks, gate := batchActors()
	s := batchServer(t, tasks, gate, nil)
	up := batchSpec(batchNamespace, "s290c-rpc-parent")
	child := batchChild("s290c-rpc-child", batchDep(up, model.DepOnCompleted))
	require.Equal(t, 200, postBatchSingle(t, s, up).Code)
	require.Equal(t, 200, postBatch(t, s, child).Code)
	require.Equal(t, model.TaskStatusWaitingDeps, tasks.snapshot(t, child).Status)
	first := make(chan struct{})
	var attempts atomic.Int32
	gate.evalHook = func(ctx context.Context, req *depgate.EvaluateUpstreamReq) (*depgate.EvaluateUpstreamResp, error) {
		if attempts.Add(1) == 1 {
			close(first)
			return nil, errors.New("transient Dapr invocation failure")
		}
		return gate.DepGateClient.EvaluateUpstream(ctx, req)
	}
	canceled, err := tasks.CancelTask(t.Context(), &task.CancelTaskReq{TaskID: up.TaskID, Generation: 1, ControlVersion: 1})
	require.NoError(t, err)
	require.True(t, canceled.Accepted)
	snap := tasks.snapshot(t, up)
	require.NotNil(t, snap.Terminal)
	s.TaskTerminalNotifier()(*snap.Terminal, up.Owner)
	select {
	case <-first:
	case <-time.After(2 * time.Second):
		t.Fatal("no forwarding attempt")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	require.NoError(t, s.Stop(ctx))
	require.Equal(t, model.TaskStatusQueued, tasks.snapshot(t, child).Status)
}

func TestSlice290cQCForwarderRetainsBurstOverQueueCapacity(t *testing.T) {
	tasks, gate := batchActors()
	s := batchServer(t, tasks, gate, nil)
	up := batchSpec(batchNamespace, "s290c-burst-parent")
	child := batchChild("s290c-burst-child", batchDep(up, model.DepOnCompleted))
	require.Equal(t, 200, postBatchSingle(t, s, up).Code)
	require.Equal(t, 200, postBatch(t, s, child).Code)
	entered := make(chan struct{})
	proceed := make(chan struct{})
	var enteredOnce, unblock sync.Once
	defer unblock.Do(func() { close(proceed) })
	gate.evalHook = func(ctx context.Context, req *depgate.EvaluateUpstreamReq) (*depgate.EvaluateUpstreamResp, error) {
		block := false
		enteredOnce.Do(func() {
			close(entered)
			block = true
		})
		if block {
			select {
			case <-proceed:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return gate.DepGateClient.EvaluateUpstream(ctx, req)
	}
	notify := s.TaskTerminalNotifier()
	notify(task.TerminalReceipt{TaskID: "s290c-filler-0", Generation: 1, Status: model.TaskStatusSucceeded}, up.Owner)
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("forwarder did not block")
	}
	for i := 1; i <= depGateTestQueueCapacity; i++ {
		notify(task.TerminalReceipt{TaskID: fmt.Sprintf("s290c-filler-%d", i), Generation: 1, Status: model.TaskStatusSucceeded}, up.Owner)
	}
	canceled, err := tasks.CancelTask(t.Context(), &task.CancelTaskReq{TaskID: up.TaskID, Generation: 1, ControlVersion: 1})
	require.NoError(t, err)
	require.True(t, canceled.Accepted)
	snap := tasks.snapshot(t, up)
	require.NotNil(t, snap.Terminal)
	notify(*snap.Terminal, up.Owner)
	unblock.Do(func() { close(proceed) })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	require.NoError(t, s.Stop(ctx))
	require.Equal(t, model.TaskStatusQueued, tasks.snapshot(t, child).Status)
}

const depGateTestQueueCapacity = 1024

type s290cAfterSaveReadFault struct {
	actor.StateManagerContext
	arm, fail bool
}

var errS290cReadFault = errors.New("transient read after successful save")

func (s *s290cAfterSaveReadFault) Save(ctx context.Context) error {
	err := s.StateManagerContext.Save(ctx)
	if err == nil && s.arm {
		s.arm = false
		s.fail = true
	}
	return err
}

func (s *s290cAfterSaveReadFault) Get(ctx context.Context, key string, dst any) error {
	if s.fail {
		s.fail = false
		return errS290cReadFault
	}
	return s.StateManagerContext.Get(ctx, key, dst)
}

func TestSlice290cQCReadinessCommitNotificationSurvivesFaults(t *testing.T) {
	t.Run("post-commit read failure", func(t *testing.T) {
		spec := batchSpec(batchNamespace, "s290c-read-fault")
		var flips []task.ReadinessChangedPayload
		a := gentask.NewTaskActor(gentask.Options{Clock: batchClock, ReminderScheduler: stage15ReminderScheduler{}, SuppressNonDaprOutbox: true,
			ReadinessNotifier: func(p task.ReadinessChangedPayload) { flips = append(flips, p) },
		})
		sm := actorrt.NewMemStateManager()
		fault := &s290cAfterSaveReadFault{StateManagerContext: sm}
		a.SetID(spec.TaskID)
		a.SetStateManager(fault)
		req := startBatchTask(t, a, spec)
		fault.arm = true
		_, err := a.ReportReadiness(t.Context(), &req)
		require.ErrorIs(t, err, errS290cReadFault)
		persisted, err := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](t.Context(), sm.SimulateDeactivate())
		require.NoError(t, err)
		require.True(t, persisted.Domain.Task.Ready)
		replay, err := a.ReportReadiness(t.Context(), &req)
		require.NoError(t, err)
		require.True(t, replay.Accepted && !replay.Changed)
		check, err := a.Checkpoint(t.Context(), &task.CheckpointReq{TaskID: spec.TaskID, Generation: spec.Generation, Attempt: req.Attempt, LeaseID: req.LeaseID, CheckpointSeq: 1, OutcomeDigest: "checkpoint", SavedAt: batchClock()})
		require.NoError(t, err)
		require.True(t, check.Accepted, check.Reason)
		require.Len(t, flips, 1)
	})
	t.Run("failed save never notifies", func(t *testing.T) {
		spec := batchSpec(batchNamespace, "s290c-save-fault")
		var flips []task.ReadinessChangedPayload
		a := gentask.NewTaskActor(gentask.Options{Clock: batchClock, ReminderScheduler: stage15ReminderScheduler{}, SuppressNonDaprOutbox: true,
			ReadinessNotifier: func(p task.ReadinessChangedPayload) { flips = append(flips, p) },
		})
		sm := actorrt.NewMemStateManager()
		store := testspy.WrapStateManagerWithSpyAndFaults(sm)
		a.SetID(spec.TaskID)
		a.SetStateManager(store)
		req := startBatchTask(t, a, spec)
		saveErr := errors.New("readiness save failed")
		store.FailNextSave(saveErr)
		_, err := a.ReportReadiness(t.Context(), &req)
		require.ErrorIs(t, err, saveErr)
		require.Empty(t, flips)
		persisted, err := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](t.Context(), sm.SimulateDeactivate())
		require.NoError(t, err)
		require.False(t, persisted.Domain.Task.Ready)
	})
}

func seedS290cNotifiedActor(t *testing.T, tasks *batchTasks, spec model.TaskSpec, s *server.Server) *gentask.TaskActor {
	t.Helper()
	a := gentask.NewTaskActor(gentask.Options{Clock: batchClock, ReminderScheduler: stage15ReminderScheduler{},
		TerminalNotifier: s.TaskTerminalNotifier(), ReadinessNotifier: s.TaskReadinessNotifier()})
	a.SetID(spec.TaskID)
	a.SetStateManager(actorrt.NewMemStateManager())
	tasks.actors[spec.TaskID] = a
	return a
}

type s290cInFlightCancel struct {
	*batchTasks
	entered, proceed chan struct{}
}

func (c *s290cInFlightCancel) CancelTask(ctx context.Context, req *task.CancelTaskReq) (*task.CancelTaskResp, error) {
	close(c.entered)
	select {
	case <-c.proceed:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return c.batchTasks.CancelTask(ctx, req)
}

func waitS290cPublicListenerClosed(t *testing.T, addr string, ctx context.Context) {
	t.Helper()
	for {
		conn, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if err != nil {
			return
		}
		_ = conn.Close()
		select {
		case <-ctx.Done():
			t.Fatal("public listener did not enter shutdown")
		case <-time.After(time.Millisecond):
		}
	}
}

func TestSlice290cQCForwarderSurvivesPublicDrain(t *testing.T) {
	tasks, gate := batchActors()
	wrap := &s290cInFlightCancel{batchTasks: tasks, entered: make(chan struct{}), proceed: make(chan struct{})}
	s := batchServer(t, wrap, gate, nil)
	up := batchSpec(batchNamespace, "s290c-drain-parent")
	child := batchChild("s290c-drain-child", batchDep(up, model.DepOnCompleted))
	seedS290cNotifiedActor(t, tasks, up, s)
	require.Equal(t, 200, postBatchSingle(t, s, up).Code)
	require.Equal(t, 200, postBatch(t, s, child).Code)
	require.NoError(t, s.StartPublic(t.Context()))
	addr := s.PublicAddr()
	sdk := client.New("http://"+addr, testAPIToken)
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	canceled := make(chan error, 1)
	go func() {
		_, err := sdk.CancelTask(ctx, task.CancelTaskReq{TaskID: up.TaskID, Generation: up.Generation, ControlVersion: 1, Reason: "operator cancel"})
		canceled <- err
	}()
	select {
	case <-wrap.entered:
	case <-ctx.Done():
		t.Fatal("cancel never reached task actor boundary")
	}
	stopped := make(chan error, 1)
	go func() { stopped <- s.Stop(ctx) }()
	waitS290cPublicListenerClosed(t, addr, ctx)
	close(wrap.proceed)
	require.NoError(t, <-canceled)
	require.NoError(t, <-stopped)
	require.Equal(t, model.TaskStatusCanceled, tasks.snapshot(t, up).Status)
	require.Equal(t, model.TaskStatusQueued, tasks.snapshot(t, child).Status)
}

type s290cLiveReleaseDuringSubmit struct {
	*batchTasks
	targetTaskID string
	attempted    chan *task.DependenciesSatisfiedResp
	afterSubmit  func(context.Context)
}

func (c *s290cLiveReleaseDuringSubmit) SubmitTask(ctx context.Context, req *task.SubmitTaskReq) (*task.SubmitTaskResp, error) {
	out, err := c.batchTasks.SubmitTask(ctx, req)
	if c.afterSubmit != nil && req.Spec.TaskID == c.targetTaskID {
		c.afterSubmit(ctx)
	}
	return out, err
}

func (c *s290cLiveReleaseDuringSubmit) DependenciesSatisfied(ctx context.Context, req *task.DependenciesSatisfiedReq) (*task.DependenciesSatisfiedResp, error) {
	out, err := c.batchTasks.DependenciesSatisfied(ctx, req)
	c.attempted <- out
	return out, err
}

func TestSlice290cQCLiveReleaseStatusReflectedInResponse(t *testing.T) {
	for _, single := range []bool{true, false} {
		t.Run(map[bool]string{true: "single", false: "batch"}[single], func(t *testing.T) {
			tasks, gate := batchActors()
			wrap := &s290cLiveReleaseDuringSubmit{batchTasks: tasks, attempted: make(chan *task.DependenciesSatisfiedResp, 4)}
			s := batchServer(t, wrap, gate, nil)
			up := batchSpec(batchNamespace, "s290c-live-parent")
			child := batchChild("s290c-live-child", batchDep(up, model.DepOnCompleted))
			seedS290cNotifiedActor(t, tasks, up, s)
			require.Equal(t, 200, postBatchSingle(t, s, up).Code)
			wrap.targetTaskID = child.TaskID
			wrap.afterSubmit = func(ctx context.Context) {
				canceled, err := tasks.CancelTask(ctx, &task.CancelTaskReq{TaskID: up.TaskID, Generation: 1, ControlVersion: 1})
				require.NoError(t, err)
				require.True(t, canceled.Accepted)
				snap := tasks.snapshot(t, up)
				require.NotNil(t, snap.Terminal)
				s.TaskTerminalNotifier()(*snap.Terminal, up.Owner)
				select {
				case resp := <-wrap.attempted:
					require.True(t, resp.Accepted)
				case <-time.After(2 * time.Second):
					t.Fatal("live release did not reach child")
				}
			}
			if single {
				rec := postBatchSingle(t, s, child)
				require.Equal(t, 200, rec.Code, rec.Body.String())
				got := decodeResponse[task.SubmitTaskResp](t, rec)
				require.Equal(t, model.TaskStatusQueued, got.Status)
			} else {
				root := batchSpec(batchNamespace, "s290c-live-order-root")
				rec := postBatch(t, s, root, child)
				require.Equal(t, 200, rec.Code, rec.Body.String())
				got := decodeResponse[client.SubmitTasksResponse](t, rec)
				require.Len(t, got.Tasks, 2)
				require.Equal(t, root.TaskID, got.Tasks[0].TaskID)
				require.Equal(t, child.TaskID, got.Tasks[1].TaskID)
				require.Equal(t, model.TaskStatusQueued, got.Tasks[1].Status)
			}
			require.Equal(t, model.TaskStatusQueued, tasks.snapshot(t, child).Status)
		})
	}
}

func TestSlice290cQCTerminalSnapshotDoesNotOvertakeReadiness(t *testing.T) {
	tasks, gate := batchActors()
	s := batchServer(t, tasks, gate, nil)
	up := batchSpec(batchNamespace, "s290c-ready-parent")
	child := batchChild("s290c-ready-child", batchDep(up, model.DepOnReady))
	a := seedS290cNotifiedActor(t, tasks, up, s)
	ready := startBatchTask(t, a, up)
	busy, proceed := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(proceed) }) }
	defer unblock()
	gate.evalHook = func(ctx context.Context, req *depgate.EvaluateUpstreamReq) (*depgate.EvaluateUpstreamResp, error) {
		if len(req.Snapshots) > 0 && req.Snapshots[0].TaskID == "prior-event" {
			close(busy)
			select {
			case <-proceed:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return gate.DepGateClient.EvaluateUpstream(ctx, req)
	}
	s.TaskReadinessNotifier()(task.ReadinessChangedPayload{TaskID: "prior-event", Generation: 1, Owner: up.Owner, Ready: true})
	select {
	case <-busy:
	case <-time.After(2 * time.Second):
		t.Fatal("prior event not taken by forwarder")
	}
	gate.registerHook = func(ctx context.Context, req *depgate.RegisterBatchReq) (*depgate.RegisterBatchResp, error) {
		reg, err := gate.DepGateClient.RegisterBatch(ctx, req)
		require.NoError(t, err)
		flip, err := a.ReportReadiness(ctx, &ready)
		require.NoError(t, err)
		require.True(t, flip.Accepted && flip.Changed)
		done, err := a.CompleteTask(ctx, &task.CompleteTaskReq{TaskID: up.TaskID, Generation: up.Generation, LeaseID: ready.LeaseID, Attempt: ready.Attempt, Status: model.TaskStatusSucceeded, OutcomeDigest: "done", FinishedAt: batchClock()})
		require.NoError(t, err)
		require.True(t, done.Accepted, done.Reason)
		return reg, nil
	}
	rec := postBatch(t, s, child)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	unblock()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	require.NoError(t, s.Stop(ctx))
	require.Equal(t, model.TaskStatusQueued, tasks.snapshot(t, child).Status)
	require.Len(t, tasks.trace.ids("release"), 1)
	require.Empty(t, tasks.trace.ids("fail"))
}

func TestSlice290cQCNeverReadyTerminalFailsDependent(t *testing.T) {
	tasks, gate := batchActors()
	s := batchServer(t, tasks, gate, nil)
	up := batchSpec(batchNamespace, "s290c-never-ready")
	child := batchChild("s290c-never-ready-child", batchDep(up, model.DepOnReady))
	seedS290cNotifiedActor(t, tasks, up, s)
	require.Equal(t, 200, postBatchSingle(t, s, up).Code)
	require.Equal(t, 200, postBatch(t, s, child).Code)
	require.Equal(t, model.TaskStatusWaitingDeps, tasks.snapshot(t, child).Status)
	canceled, err := tasks.CancelTask(t.Context(), &task.CancelTaskReq{TaskID: up.TaskID, Generation: 1, ControlVersion: 1})
	require.NoError(t, err)
	require.True(t, canceled.Accepted)
	snap := tasks.snapshot(t, up)
	require.NotNil(t, snap.Terminal)
	s.TaskTerminalNotifier()(*snap.Terminal, up.Owner)
	require.Eventually(t, func() bool {
		return tasks.snapshot(t, child).Status == model.TaskStatusCanceled
	}, 2*time.Second, 10*time.Millisecond)
}

func TestSlice290cQCRejectsPaddedNewDependencyNamespace(t *testing.T) {
	for _, single := range []bool{true, false} {
		t.Run(map[bool]string{true: "single", false: "batch"}[single], func(t *testing.T) {
			tasks, gate := batchActors()
			s := batchServer(t, tasks, gate, nil)
			parent := batchSpec(batchNamespace, "s290c-padded-parent")
			child := batchChild("s290c-padded-child", batchDep(parent, model.DepOnCompleted))
			child.Owner.Namespace = " " + batchNamespace
			child.TaskID = model.TaskID(child.Owner, child.Generation)
			if single {
				requireBatchError(t, postBatchSingle(t, s, child), 400, "INVALID_ARGUMENT")
			} else {
				requireBatchError(t, postBatch(t, s, child), 400, "INVALID_ARGUMENT")
			}
			require.Empty(t, tasks.trace.calls)
		})
	}
}

func TestSlice290cQCLateOnReadySubscriberSeesReadinessLatch(t *testing.T) {
	tasks, gate := batchActors()
	s := batchServer(t, tasks, gate, nil)
	up := batchSpec(batchNamespace, "s290c-late-ready-parent")
	a := seedS290cNotifiedActor(t, tasks, up, s)
	ready := startBatchTask(t, a, up)
	flip, err := a.ReportReadiness(t.Context(), &ready)
	require.NoError(t, err)
	require.True(t, flip.Accepted && flip.Changed)
	done, err := a.CompleteTask(t.Context(), &task.CompleteTaskReq{TaskID: up.TaskID, Generation: up.Generation, LeaseID: ready.LeaseID, Attempt: ready.Attempt, Status: model.TaskStatusSucceeded, OutcomeDigest: "done", FinishedAt: batchClock()})
	require.NoError(t, err)
	require.True(t, done.Accepted, done.Reason)
	child := batchChild("s290c-late-ready-child", batchDep(up, model.DepOnReady))
	rec := postBatch(t, s, child)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	require.Equal(t, model.TaskStatusQueued, tasks.snapshot(t, child).Status)
}

type s290cAbandonedSubmitTasks struct {
	*batchTasks
	failOnceFor string
	attempts    atomic.Int32
}

func (c *s290cAbandonedSubmitTasks) SubmitTask(ctx context.Context, req *task.SubmitTaskReq) (*task.SubmitTaskResp, error) {
	if req.Spec.TaskID == c.failOnceFor {
		c.attempts.Add(1)
		c.failOnceFor = ""
		return nil, errors.New("submit transport failed before delivery")
	}
	return c.batchTasks.SubmitTask(ctx, req)
}

func TestSlice290cQCAbandonedSubmitDoesNotBlockUnrelatedDAG(t *testing.T) {
	tasks, gate := batchActors()
	wrap := &s290cAbandonedSubmitTasks{batchTasks: tasks}
	s := batchServer(t, wrap, gate, nil)
	a := batchSpec(batchNamespace, "s290c-abandoned-root")
	b := batchSpec(batchNamespace, "s290c-independent-root")
	c := batchChild("s290c-abandoned-child", batchDep(a, model.DepOnSucceeded))
	grand := batchChild("s290c-abandoned-grand", batchDep(c, model.DepOnCompleted))
	d := batchChild("s290c-independent-child", batchDep(b, model.DepOnCompleted))
	for _, spec := range []model.TaskSpec{a, b} {
		require.Equal(t, 200, postBatchSingle(t, s, spec).Code)
	}
	wrap.failOnceFor = c.TaskID
	requireBatchError(t, postBatch(t, s, grand, c), 503, "BATCH_PARTIAL_RETRYABLE")
	require.False(t, tasks.snapshot(t, c).Found)
	require.Equal(t, model.TaskStatusWaitingDeps, tasks.snapshot(t, grand).Status)
	for _, spec := range []model.TaskSpec{a, b} {
		canceled, err := tasks.CancelTask(t.Context(), &task.CancelTaskReq{TaskID: spec.TaskID, Generation: 1, ControlVersion: 1})
		require.NoError(t, err)
		require.True(t, canceled.Accepted)
	}
	snap := tasks.snapshot(t, a)
	require.NotNil(t, snap.Terminal)
	s.TaskTerminalNotifier()(*snap.Terminal, a.Owner)
	require.Eventually(t, func() bool { return len(tasks.trace.ids("fail")) > 0 }, 2*time.Second, 5*time.Millisecond)
	require.Equal(t, model.TaskStatusWaitingDeps, tasks.snapshot(t, grand).Status,
		"grandchild must wait while the child failure is uncommitted")
	rec := postBatchSingle(t, s, d)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	require.Equal(t, model.TaskStatusQueued, tasks.snapshot(t, d).Status)
	require.False(t, tasks.snapshot(t, c).Found, "unrelated DAG must not create the abandoned child")
	require.Equal(t, int32(1), wrap.attempts.Load(), "unrelated DAG must not retry the abandoned submit")
	require.Equal(t, model.TaskStatusWaitingDeps, tasks.snapshot(t, grand).Status,
		"grandchild must still wait until the child failure commits")
	replay := postBatchSingle(t, s, c)
	require.Equal(t, 200, replay.Code, replay.Body.String())
	require.Equal(t, model.TaskStatusCanceled, tasks.snapshot(t, c).Status)
	require.Eventually(t, func() bool {
		return tasks.snapshot(t, grand).Status == model.TaskStatusQueued
	}, 2*time.Second, 10*time.Millisecond)
}

func TestSlice290cQCForwarderBoundedBacklogDrainsAll(t *testing.T) {
	tasks, gate := batchActors()
	s := batchServer(t, tasks, gate, nil)
	up := batchSpec(batchNamespace, "s290c-backlog-upstream")
	child := batchChild("s290c-backlog-child", batchDep(up, model.DepOnCompleted))
	require.Equal(t, 200, postBatch(t, s, up, child).Code)
	require.Equal(t, model.TaskStatusWaitingDeps, tasks.snapshot(t, child).Status)
	entered, proceed := make(chan struct{}), make(chan struct{})
	var first, unblock sync.Once
	defer unblock.Do(func() { close(proceed) })
	var evals atomic.Int32
	gate.evalHook = func(ctx context.Context, req *depgate.EvaluateUpstreamReq) (*depgate.EvaluateUpstreamResp, error) {
		evals.Add(1)
		first.Do(func() {
			close(entered)
			select {
			case <-proceed:
			case <-ctx.Done():
			}
		})
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return gate.DepGateClient.EvaluateUpstream(ctx, req)
	}
	notify := s.TaskTerminalNotifier()
	notify(task.TerminalReceipt{TaskID: "s290c-backlog-filler-0", Generation: 1, Status: model.TaskStatusSucceeded}, up.Owner)
	select {
	case <-entered:
	case <-time.After(15 * time.Second):
		t.Fatal("first evaluation did not block")
	}
	for i := 1; i <= 4095; i++ {
		notify(task.TerminalReceipt{TaskID: fmt.Sprintf("s290c-backlog-filler-%d", i), Generation: 1, Status: model.TaskStatusSucceeded}, up.Owner)
	}
	canceled, err := tasks.CancelTask(t.Context(), &task.CancelTaskReq{TaskID: up.TaskID, Generation: 1, ControlVersion: 1})
	require.NoError(t, err)
	require.True(t, canceled.Accepted)
	snap := tasks.snapshot(t, up)
	require.NotNil(t, snap.Terminal)
	notify(*snap.Terminal, up.Owner)
	backlog := reflect.ValueOf(s).Elem().FieldByName("gateEvents")
	require.True(t, backlog.IsValid())
	require.LessOrEqual(t, backlog.Len(), depGateTestQueueCapacity+1, "1024 queued receipts plus one in flight")
	spool := reflect.ValueOf(s).Elem().FieldByName("gateSpool")
	require.True(t, spool.IsValid() && !spool.IsNil(), "overflow must spill outside the resident queue")
	require.Greater(t, spool.Elem().FieldByName("pending").Int(), int64(0))
	unblock.Do(func() { close(proceed) })
	require.Eventually(t, func() bool {
		return tasks.snapshot(t, child).Status == model.TaskStatusQueued
	}, 30*time.Second, 10*time.Millisecond)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	require.NoError(t, s.Stop(ctx))
	require.GreaterOrEqual(t, evals.Load(), int32(4097))
	spool = reflect.ValueOf(s).Elem().FieldByName("gateSpool")
	require.True(t, spool.IsValid() && spool.IsNil(), "spool must close with the forwarder")
}

func countTraceID(ids []string, target string) int {
	count := 0
	for _, id := range ids {
		if id == target {
			count++
		}
	}
	return count
}

func runSpoolUnavailableBacklog(t *testing.T, blockFallback bool) {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "spool")
	t.Setenv("TMPDIR", dir)
	t.Setenv("TMP", dir)
	t.Setenv("TEMP", dir)
	if blockFallback {
		blocked := filepath.Join(root, "blocked")
		require.NoError(t, os.WriteFile(blocked, []byte("x"), 0o600))
		t.Setenv("HOME", filepath.Join(blocked, "home"))
		t.Setenv("XDG_CACHE_HOME", filepath.Join(blocked, "cache"))
	}
	tasks, gate := batchActors()
	up := batchSpec(batchNamespace, "s290c-r3-spool-upstream")
	child := batchChild("s290c-r3-spool-child", batchDep(up, model.DepOnCompleted))
	s := batchServer(t, tasks, gate, nil)
	require.Equal(t, 200, postBatch(t, s, up, child).Code)
	require.Equal(t, model.TaskStatusWaitingDeps, tasks.snapshot(t, child).Status)

	started, resume := make(chan struct{}), make(chan struct{})
	var first, release sync.Once
	defer release.Do(func() { close(resume) })
	var evals atomic.Int32
	gate.evalHook = func(ctx context.Context, req *depgate.EvaluateUpstreamReq) (*depgate.EvaluateUpstreamResp, error) {
		evals.Add(1)
		first.Do(func() {
			close(started)
			select {
			case <-resume:
			case <-ctx.Done():
			}
		})
		return gate.DepGateClient.EvaluateUpstream(ctx, req)
	}
	notify := s.TaskTerminalNotifier()
	emit := func(i int) {
		notify(task.TerminalReceipt{
			TaskID:     fmt.Sprintf("s290c-r3-spool-filler-%d", i),
			Generation: 1,
			Status:     model.TaskStatusSucceeded,
		}, up.Owner)
	}
	emit(0)
	select {
	case <-started:
	case <-time.After(15 * time.Second):
		t.Fatal("first evaluation did not start")
	}
	for i := 1; i < 2048; i++ {
		emit(i)
	}
	canceled, err := tasks.CancelTask(t.Context(), &task.CancelTaskReq{TaskID: up.TaskID, Generation: 1, ControlVersion: 1})
	require.NoError(t, err)
	require.True(t, canceled.Accepted)
	terminal := tasks.snapshot(t, up).Terminal
	require.NotNil(t, terminal)
	notify(*terminal, up.Owner)

	backlog := reflect.ValueOf(s).Elem().FieldByName("gateEvents")
	require.True(t, backlog.IsValid())
	require.LessOrEqual(t, backlog.Len(), depGateTestQueueCapacity+1, "temp-mount failure must not turn the resident queue unbounded")
	if blockFallback {
		require.Equal(t, depGateTestQueueCapacity+1, backlog.Len(), "resident queue must hold at most 1,024 queued plus one in flight")
	}
	evaluatedBefore := countTraceID(gate.trace.ids("evaluate"), up.TaskID)
	require.NoError(t, os.Mkdir(dir, 0o700))
	release.Do(func() { close(resume) })
	require.Eventually(t, func() bool {
		return tasks.snapshot(t, child).Status == model.TaskStatusQueued
	}, 30*time.Second, 10*time.Millisecond, "restoring storage must replay the terminal receipt without another submit or notification")
	require.Equal(t, 1, countTraceID(tasks.trace.ids("submit"), child.TaskID), "replay must not submit the child again")
	require.Greater(t, countTraceID(gate.trace.ids("evaluate"), up.TaskID), evaluatedBefore, "the newest prerequisite must survive bounded resident eviction")
	if blockFallback {
		require.GreaterOrEqual(t, evals.Load(), int32(depGateTestQueueCapacity+1), "bounded eviction must still drain the retained resident window")
	} else {
		require.GreaterOrEqual(t, evals.Load(), int32(2049), "all receipts must replay once a spill directory is available")
	}
}

func TestSlice290cQCSpoolUnavailableKeepsBacklogBounded(t *testing.T) {
	runSpoolUnavailableBacklog(t, false)
}

func TestSlice290cQCSpoolUnavailableStagingBufferReplays(t *testing.T) {
	runSpoolUnavailableBacklog(t, true)
}

func TestSlice290cQCSpoolWriteFailureKeepsBoundAndReplays(t *testing.T) {
	spoolDir := filepath.Join(t.TempDir(), "spool")
	require.NoError(t, os.Mkdir(spoolDir, 0o700))
	t.Setenv("TMPDIR", spoolDir)
	t.Setenv("TMP", spoolDir)
	t.Setenv("TEMP", spoolDir)
	tasks, gate := batchActors()
	upA := batchSpec(batchNamespace, "s290c-r3-write-a")
	childA := batchChild("s290c-r3-child-a", batchDep(upA, model.DepOnCompleted))
	upB := batchSpec(batchNamespace, "s290c-r3-write-b")
	childB := batchChild("s290c-r3-child-b", batchDep(upB, model.DepOnCompleted))
	s := batchServer(t, tasks, gate, nil)
	require.Equal(t, 200, postBatch(t, s, upA, childA, upB, childB).Code)
	require.Equal(t, model.TaskStatusWaitingDeps, tasks.snapshot(t, childA).Status)
	require.Equal(t, model.TaskStatusWaitingDeps, tasks.snapshot(t, childB).Status)

	firstStarted, firstResume := make(chan struct{}), make(chan struct{})
	headStarted, headResume := make(chan struct{}), make(chan struct{})
	var firstOnce, headOnce, releaseFirst, releaseHead sync.Once
	defer releaseFirst.Do(func() { close(firstResume) })
	defer releaseHead.Do(func() { close(headResume) })
	var evals atomic.Int32
	gate.evalHook = func(ctx context.Context, req *depgate.EvaluateUpstreamReq) (*depgate.EvaluateUpstreamResp, error) {
		evals.Add(1)
		if len(req.Snapshots) > 0 && req.Snapshots[0].TaskID == upA.TaskID {
			headOnce.Do(func() {
				close(headStarted)
				select {
				case <-headResume:
				case <-ctx.Done():
				}
			})
		} else {
			firstOnce.Do(func() {
				close(firstStarted)
				select {
				case <-firstResume:
				case <-ctx.Done():
				}
			})
		}
		return gate.DepGateClient.EvaluateUpstream(ctx, req)
	}
	notify := s.TaskTerminalNotifier()
	for i := 0; i < depGateTestQueueCapacity+1; i++ {
		notify(task.TerminalReceipt{
			TaskID:     fmt.Sprintf("s290c-r3-write-filler-%d", i),
			Generation: 1,
			Status:     model.TaskStatusSucceeded,
		}, upA.Owner)
	}
	select {
	case <-firstStarted:
	case <-time.After(15 * time.Second):
		t.Fatal("first evaluation did not start")
	}
	canceledA, err := tasks.CancelTask(t.Context(), &task.CancelTaskReq{TaskID: upA.TaskID, Generation: 1, ControlVersion: 1})
	require.NoError(t, err)
	require.True(t, canceledA.Accepted)
	terminalA := tasks.snapshot(t, upA).Terminal
	require.NotNil(t, terminalA)
	notify(*terminalA, upA.Owner)
	spool := reflect.ValueOf(s).Elem().FieldByName("gateSpool")
	require.True(t, spool.IsValid() && !spool.IsNil(), "overflow must spill to the spool")
	require.Equal(t, int64(1), spool.Elem().FieldByName("pending").Int(), "the real prerequisite must be the spool head")
	releaseFirst.Do(func() { close(firstResume) })
	select {
	case <-headStarted:
	case <-time.After(15 * time.Second):
		t.Fatal("spool head evaluation did not start")
	}

	// Inject a transient overflow write failure: close the spool fd and make
	// its directory unreachable until writes are restored.
	spoolFile := (*os.File)(spool.Elem().FieldByName("file").UnsafePointer())
	require.NoError(t, spoolFile.Close())
	require.NoError(t, os.Rename(spoolDir, spoolDir+".bak"))
	require.NoError(t, os.WriteFile(spoolDir, []byte("unavailable"), 0o600))
	canceledB, err := tasks.CancelTask(t.Context(), &task.CancelTaskReq{TaskID: upB.TaskID, Generation: 1, ControlVersion: 1})
	require.NoError(t, err)
	require.True(t, canceledB.Accepted)
	terminalB := tasks.snapshot(t, upB).Terminal
	require.NotNil(t, terminalB)
	notify(*terminalB, upB.Owner)

	backlog := reflect.ValueOf(s).Elem().FieldByName("gateEvents")
	require.LessOrEqual(t, backlog.Len(), depGateTestQueueCapacity+1)
	require.Equal(t, 1, backlog.Len(), "failed overflow write must retain the receipt for replay in the bounded resident queue")
	require.NoError(t, os.Remove(spoolDir))
	require.NoError(t, os.Rename(spoolDir+".bak", spoolDir))
	releaseHead.Do(func() { close(headResume) })
	require.Eventually(t, func() bool {
		return tasks.snapshot(t, childA).Status == model.TaskStatusQueued &&
			tasks.snapshot(t, childB).Status == model.TaskStatusQueued
	}, 30*time.Second, 10*time.Millisecond)
	releases := tasks.trace.ids("release")
	require.Equal(t, 1, countTraceID(releases, childA.TaskID), "child A must be released exactly once")
	require.Equal(t, 1, countTraceID(releases, childB.TaskID), "child B must be released exactly once")
	require.GreaterOrEqual(t, evals.Load(), int32(depGateTestQueueCapacity+3))
}
