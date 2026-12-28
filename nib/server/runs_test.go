package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	gateruntime "github.com/lonegunmanb/sofa/nib/actor/depgate/runtime"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/server"
	"github.com/stretchr/testify/require"
)

const (
	runsPath    = "/api/v1/runs"
	runsHome    = batchNamespace
	runsForeign = "private-team"
	runsWriter  = "runs-writer-fixture"
	runsReader  = "runs-reader-fixture"
)

type runsStoreSpy struct {
	server.RunStore
	reads, writes                         []string
	closes                                int
	getErr, listErr, upsertErr, attachErr error
}

func (s *runsStoreSpy) Get(ctx context.Context, id string) (client.RunRecord, bool, error) {
	s.reads = append(s.reads, id)
	if s.getErr != nil {
		return client.RunRecord{}, false, s.getErr
	}
	return s.RunStore.Get(ctx, id)
}
func (s *runsStoreSpy) List(ctx context.Context) ([]client.RunRecord, error) {
	s.reads = append(s.reads, "list")
	if s.listErr != nil {
		return nil, s.listErr
	}
	return s.RunStore.List(ctx)
}
func (s *runsStoreSpy) Upsert(ctx context.Context, req client.UpsertRunRequest, replace bool) (client.RunRecord, error) {
	s.writes = append(s.writes, "upsert:"+req.RunID)
	if s.upsertErr != nil {
		return client.RunRecord{}, s.upsertErr
	}
	return s.RunStore.Upsert(ctx, req, replace)
}
func (s *runsStoreSpy) AttachTasks(ctx context.Context, ref model.RunRef, ns string, ids []string) (client.RunRecord, error) {
	s.writes = append(s.writes, "attach:"+ref.RunID)
	if s.attachErr != nil {
		return client.RunRecord{}, s.attachErr
	}
	return s.RunStore.AttachTasks(ctx, ref, ns, ids)
}
func (s *runsStoreSpy) Close() error { s.closes++; return s.RunStore.Close() }

func newRunsStore(t *testing.T) *runsStoreSpy {
	t.Helper()
	store := server.NewMemoryRunStore(server.RunStoreConfig{Clock: batchClock})
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	return &runsStoreSpy{RunStore: store}
}

func newRunsServer(t *testing.T, cfg server.Config) *server.Server {
	t.Helper()
	cfg.Clock = batchClock
	cfg.AuthPrincipals = []server.AuthPrincipal{
		{ID: "runs-writer", Token: runsWriter, Role: server.RoleController, Namespaces: []string{runsHome}},
		{ID: "runs-reader", Token: runsReader, Role: server.RoleReadOnly, Namespaces: []string{runsHome}},
	}
	srv := newTestServer(t, cfg)
	t.Cleanup(func() { require.NoError(t, srv.Stop(context.Background())) })
	return srv
}

func newRunsWildcardServer(t *testing.T, cfg server.Config) *server.Server {
	t.Helper()
	cfg.Clock = batchClock
	srv := newTestServer(t, cfg)
	t.Cleanup(func() { require.NoError(t, srv.Stop(context.Background())) })
	return srv
}

func newBatchActorsForRunNamespace(namespace string) (*batchTasks, *batchGate) {
	trace := &batchTrace{}
	tasks := &batchTasks{stage15TaskRouter: newStage15TaskRouter(batchClock), trace: trace}
	gate := gateruntime.NewDependencyGateActor(gateruntime.Options{Clock: batchClock})
	gate.SetID(namespace)
	gate.SetStateManager(actorrt.NewMemStateManager())
	return tasks, &batchGate{DepGateClient: gate, trace: trace}
}

func seedHTTPRun(t *testing.T, store server.RunStore, req client.UpsertRunRequest, ids ...string) {
	t.Helper()
	_, err := store.Upsert(t.Context(), req, true)
	require.NoError(t, err)
	if len(ids) > 0 {
		_, err = store.AttachTasks(t.Context(), model.RunRef{RunID: req.RunID}, req.Namespace, ids)
		require.NoError(t, err)
	}
}

func runsRequest(t *testing.T, srv *server.Server, method, path, token string, body any) *httptest.ResponseRecorder {
	t.Helper()
	return doJSONRequest(t, srv.PublicHandler(), method, path, token, body, nil)
}

func rawRunPost(srv *server.Server, token, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, runsPath, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.PublicHandler().ServeHTTP(rec, req)
	return rec
}

func TestRunsHTTPAdversarialAuthorization(t *testing.T) {
	// Probe 1: POST, list, detail, and topology share the same store.
	// Probe 2: the same run ID is submitted across namespaces.
	// Probe 3: store and task spies witness denied requests doing no fan-out.
	// Probe 4: the conflict oracle changes with the active principal.
	// Probe 5: requests cross the production router and raw JSON/auth headers.
	t.Run("before store access", testRunEarlyDenials)
	t.Run("foreign detail and topology", testRunForeignReads)
	t.Run("conflict response", testRunConflictResponses)
}

func testRunEarlyDenials(t *testing.T) {
	for _, tc := range []struct {
		method, path, token, code string
		status                    int
	}{
		{http.MethodPost, runsPath, "", "UNAUTHORIZED", 401},
		{http.MethodGet, runsPath, "", "UNAUTHORIZED", 401},
		{http.MethodGet, runsPath + "/hidden", "", "UNAUTHORIZED", 401},
		{http.MethodGet, runsPath + "/hidden/topology", "", "UNAUTHORIZED", 401},
		{http.MethodPost, runsPath, runsReader, "FORBIDDEN_ROLE", 403},
		{http.MethodPost, runsPath, runsWriter, "FORBIDDEN_NAMESPACE", 403},
		{http.MethodGet, runsPath + "?namespace=private-team", runsReader, "FORBIDDEN_NAMESPACE", 403},
	} {
		t.Run(tc.method+tc.path+tc.code, func(t *testing.T) {
			store := newRunsStore(t)
			tasks := &fakeTaskClient{}
			srv := newRunsServer(t, server.Config{Runs: store, Tasks: tasks})
			var resp *httptest.ResponseRecorder
			if tc.token == runsReader && tc.method == http.MethodPost {
				resp = rawRunPost(srv, tc.token, "{")
			} else {
				resp = runsRequest(t, srv, tc.method, tc.path, tc.token, client.UpsertRunRequest{RunID: "hidden", Namespace: runsForeign})
			}
			requireBatchError(t, resp, tc.status, tc.code)
			require.Empty(t, store.reads)
			require.Empty(t, store.writes)
			require.Empty(t, tasks.gets)
		})
	}
}

func testRunForeignReads(t *testing.T) {
	for _, suffix := range []string{"", "/topology"} {
		t.Run("detail"+suffix, func(t *testing.T) {
			store := newRunsStore(t)
			seedHTTPRun(t, store.RunStore, client.UpsertRunRequest{RunID: "hidden", Namespace: runsForeign}, "never-read")
			tasks := &fakeTaskClient{}
			srv := newRunsServer(t, server.Config{Runs: store, Tasks: tasks})
			denied := runsRequest(t, srv, http.MethodGet, runsPath+"/hidden"+suffix, runsReader, nil)
			missing := runsRequest(t, srv, http.MethodGet, runsPath+"/missing"+suffix, runsReader, nil)
			requireBatchError(t, denied, 403, "FORBIDDEN_NAMESPACE")
			require.NotContains(t, denied.Body.String(), runsForeign)
			requireBatchError(t, missing, 404, "RUN_NOT_FOUND")
			require.Equal(t, []string{"hidden", "missing"}, store.reads)
			require.Empty(t, tasks.gets)
		})
	}
}

func testRunConflictResponses(t *testing.T) {
	store := newRunsStore(t)
	for i, ns := range []string{runsForeign, "another-private-team"} {
		seedHTTPRun(t, store.RunStore, client.UpsertRunRequest{RunID: fmt.Sprintf("collision-%d", i), Namespace: ns})
	}
	srv := newRunsServer(t, server.Config{Runs: store})
	post := func(id, namespace, token string) *httptest.ResponseRecorder {
		return runsRequest(t, srv, http.MethodPost, runsPath, token, client.UpsertRunRequest{RunID: id, Namespace: namespace})
	}
	direct := post("unused", runsForeign, runsWriter)
	first := post("collision-0", runsHome, runsWriter)
	second := post("collision-1", runsHome, runsWriter)
	wildcard := post("collision-0", runsHome, testAPIToken)
	requireBatchError(t, direct, 403, "FORBIDDEN_NAMESPACE")
	err := requireBatchError(t, first, 403, "FORBIDDEN_NAMESPACE")
	require.NotEmpty(t, err.Message)
	requireBatchError(t, second, 403, "FORBIDDEN_NAMESPACE")
	require.JSONEq(t, first.Body.String(), second.Body.String())
	requireBatchError(t, wildcard, 409, "RUN_NAMESPACE_CONFLICT")
	for _, secret := range []string{runsForeign, "another-private-team", "collision-0", "collision-1"} {
		require.NotContains(t, first.Body.String(), secret)
	}
}

func TestRunsHTTPUpsertAndRead(t *testing.T) {
	store := newRunsStore(t)
	seedHTTPRun(t, store.RunStore, client.UpsertRunRequest{RunID: "run", Namespace: runsHome, PlannedNodes: []client.PlannedNode{{TaskID: "obsolete"}}}, "real-task")
	srv := newRunsServer(t, server.Config{Runs: store})
	req := client.UpsertRunRequest{RunID: "run", Namespace: runsHome, Service: "build", RunKind: "release", DisplayName: "Release café", Labels: map[string]string{"channel": "stable"}, PlannedNodes: []client.PlannedNode{{TaskID: "later", Executor: "demo.exec"}}}
	first := runsRequest(t, srv, http.MethodPost, runsPath, runsWriter, req)
	replay := runsRequest(t, srv, http.MethodPost, runsPath, runsWriter, req)
	detail := runsRequest(t, srv, http.MethodGet, runsPath+"/run", runsReader, nil)
	require.Equal(t, http.StatusOK, first.Code, first.Body.String())
	require.Equal(t, http.StatusOK, replay.Code, replay.Body.String())
	require.Equal(t, http.StatusOK, detail.Code, detail.Body.String())
	want := client.RunRecord{RunID: req.RunID, Namespace: req.Namespace, Service: req.Service, RunKind: req.RunKind, DisplayName: req.DisplayName, Labels: req.Labels, PlannedNodes: req.PlannedNodes, TaskIDs: []string{"real-task"}, CreatedAt: batchClock(), UpdatedAt: batchClock()}
	require.Equal(t, want, decodeResponse[client.RunRecord](t, first))
	require.JSONEq(t, first.Body.String(), replay.Body.String())
	summary := decodeResponse[client.RunSummary](t, detail)
	require.Equal(t, want, summary.RunRecord)
	require.Equal(t, "PLANNED", summary.Status)
	require.Equal(t, map[string]int{"PLANNED": 1}, summary.TaskCounts)
}

func TestRunsHTTPCreatePreserveAndClearPlan(t *testing.T) {
	store := newRunsStore(t)
	srv := newRunsServer(t, server.Config{Runs: store})
	initial, err := store.RunStore.List(t.Context())
	require.NoError(t, err)
	require.Empty(t, initial)
	read := func() client.RunRecord {
		record, _, err := store.RunStore.Get(t.Context(), "new-run")
		require.NoError(t, err)
		return record
	}

	base := fmt.Sprintf(`{"run_id":"new-run","namespace":%q`, runsHome)
	create := rawRunPost(srv, runsWriter, base+`,"planned_nodes":[{"task_id":"later"}]}`)
	created := read()
	_, err = store.RunStore.AttachTasks(t.Context(), model.RunRef{RunID: "new-run"}, runsHome, []string{"real-task"})
	require.NoError(t, err)
	preserve := rawRunPost(srv, runsWriter, base+`}`)
	preserved := read()
	clear := rawRunPost(srv, runsWriter, base+`,"planned_nodes":[]}`)
	cleared := read()
	want := client.RunRecord{RunID: "new-run", Namespace: runsHome, PlannedNodes: []client.PlannedNode{{TaskID: "later"}}, CreatedAt: batchClock(), UpdatedAt: batchClock()}
	require.Equal(t, http.StatusOK, create.Code, create.Body.String())
	require.Equal(t, want, created)
	require.Equal(t, want, decodeResponse[client.RunRecord](t, create))
	want.TaskIDs = []string{"real-task"}
	require.Equal(t, http.StatusOK, preserve.Code, preserve.Body.String())
	require.Equal(t, want, preserved)
	require.Equal(t, want, decodeResponse[client.RunRecord](t, preserve))
	require.Equal(t, http.StatusOK, clear.Code, clear.Body.String())
	clearedReply := decodeResponse[client.RunRecord](t, clear)
	require.Empty(t, cleared.PlannedNodes)
	require.Empty(t, clearedReply.PlannedNodes)
	require.Equal(t, want.TaskIDs, cleared.TaskIDs)
	require.Equal(t, want.TaskIDs, clearedReply.TaskIDs)
}

func TestRunsHTTPRejectsMalformedInputs(t *testing.T) {
	for name, body := range map[string]string{
		"malformed":       `{"run_id":`,
		"unknown field":   `{"run_id":"run","namespace":"batch-team","task_ids":[]}`,
		"trailing object": `{"run_id":"run","namespace":"batch-team"} {}`,
		"oversized":       `{"run_id":"run","namespace":"batch-team"}` + strings.Repeat(" ", 5<<20),
	} {
		t.Run(name, func(t *testing.T) {
			store := newRunsStore(t)
			srv := newRunsServer(t, server.Config{Runs: store})
			resp := rawRunPost(srv, runsWriter, body)
			requireBatchError(t, resp, 400, "INVALID_INPUT")
			require.Empty(t, store.reads)
			require.Empty(t, store.writes)
		})
	}
	for _, query := range []string{"limit=-1", "limit=501", "limit=x", "namespace=%ZZ"} {
		t.Run(query, func(t *testing.T) {
			store := newRunsStore(t)
			srv := newRunsServer(t, server.Config{Runs: store})
			resp := runsRequest(t, srv, http.MethodGet, runsPath+"?"+query, runsReader, nil)
			requireBatchError(t, resp, 400, "INVALID_INPUT")
			require.Empty(t, store.reads)
		})
	}
}

func TestRunsHTTPStoreErrors(t *testing.T) {
	fault := errors.New("store fault")
	for _, tc := range []struct {
		name, method, suffix, code string
		status                     int
		err                        error
	}{
		{"invalid", http.MethodPost, "", "INVALID_RUN", 400, server.ErrInvalidRunRecord},
		{"payload", http.MethodPost, "", "RUN_PAYLOAD_TOO_LARGE", 413, server.ErrRunPayloadTooLarge},
		{"upsert", http.MethodPost, "", "RUN_STORE_ERROR", 502, fault},
		{"list", http.MethodGet, "", "RUN_STORE_ERROR", 502, fault},
		{"detail", http.MethodGet, "/run", "RUN_STORE_ERROR", 502, fault},
		{"topology", http.MethodGet, "/run/topology", "RUN_STORE_ERROR", 502, fault},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newRunsStore(t)
			store.getErr, store.listErr, store.upsertErr = tc.err, tc.err, tc.err
			tasks := &fakeTaskClient{}
			srv := newRunsServer(t, server.Config{Runs: store, Tasks: tasks})
			resp := runsRequest(t, srv, tc.method, runsPath+tc.suffix, runsWriter, client.UpsertRunRequest{RunID: "run", Namespace: runsHome})
			requireBatchError(t, resp, tc.status, tc.code)
			require.Empty(t, tasks.gets)
		})
	}
}

func seedRunsList(t *testing.T, store server.RunStore) {
	t.Helper()
	for _, row := range []struct{ id, ns, service, kind string }{
		{"a-foreign", runsForeign, "build", "release"}, {"b-service", runsHome, "lint", "release"},
		{"c-kind", runsHome, "build", "preview"}, {"d-failed", runsHome, "build", "release"},
		{"e-success", runsHome, "build", "release"}, {"f-unneeded", runsHome, "build", "release"},
	} {
		seedHTTPRun(t, store, client.UpsertRunRequest{RunID: row.id, Namespace: row.ns, Service: row.service, RunKind: row.kind}, row.id)
	}
}

func TestRunsHTTPListFilterLimitsFanout(t *testing.T) {
	prefix := runsPath + "?service=build&run_kind=release"
	for _, tc := range []struct {
		query        string
		want, probes []string
	}{
		{"&limit=1", []string{"d-failed"}, []string{"d-failed"}},
		{"&status=SUCCEEDED&limit=1", []string{"e-success"}, []string{"d-failed", "e-success"}},
		{"&namespace=batch-team&limit=0", []string{"d-failed", "e-success", "f-unneeded"}, []string{"d-failed", "e-success", "f-unneeded"}},
		{"&status=PAUSED&limit=500", []string{}, []string{"d-failed", "e-success", "f-unneeded"}},
	} {
		t.Run(tc.query, func(t *testing.T) {
			store := newRunsStore(t)
			seedRunsList(t, store.RunStore)
			tasks := &fakeTaskClient{getFn: func(_ context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
				status := model.TaskStatusSucceeded
				if req.TaskID == "d-failed" {
					status = model.TaskStatusFailed
				}
				return &task.GetTaskResp{Found: true, Spec: model.TaskSpec{TaskID: req.TaskID, Owner: model.OwnerRef{Namespace: runsHome}}, Status: status}, nil
			}}
			srv := newRunsServer(t, server.Config{Runs: store, Tasks: tasks})
			resp := runsRequest(t, srv, http.MethodGet, prefix+tc.query, runsReader, nil)
			require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
			got := decodeResponse[client.ListRunsResponse](t, resp)
			require.NotNil(t, got.Runs)
			ids := make([]string, 0, len(got.Runs))
			for _, record := range got.Runs {
				ids = append(ids, record.RunID)
			}
			require.Equal(t, tc.want, ids)
			probes := make([]string, 0, len(tasks.gets))
			for _, req := range tasks.gets {
				probes = append(probes, req.TaskID)
			}
			require.Equal(t, tc.probes, probes)
		})
	}
}

func TestRunsHTTPListDefaultLimitBoundsHydration(t *testing.T) {
	for _, tc := range []struct{ name, query string }{{"omitted", ""}, {"zero", "?limit=0"}} {
		t.Run(tc.name, func(t *testing.T) {
			store := newRunsStore(t)
			for i := range 101 {
				id := fmt.Sprintf("run-%03d", i)
				seedHTTPRun(t, store.RunStore, client.UpsertRunRequest{RunID: id, Namespace: runsHome}, "task-"+id)
			}
			tasks := &fakeTaskClient{getFn: func(_ context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
				return runTaskSnapshot(req.TaskID, runsHome, model.TaskStatusSucceeded), nil
			}}
			srv := newRunsServer(t, server.Config{Runs: store, Tasks: tasks})
			resp := runsRequest(t, srv, http.MethodGet, runsPath+tc.query, runsReader, nil)
			require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
			got := decodeResponse[client.ListRunsResponse](t, resp)
			require.Len(t, got.Runs, 100)
			require.Len(t, tasks.gets, 100)
			for i, run := range got.Runs {
				id := fmt.Sprintf("run-%03d", i)
				require.Equal(t, id, run.RunID)
				require.Equal(t, "task-"+id, tasks.gets[i].TaskID)
			}
		})
	}
}

func TestRunsHTTPListExplicitNamespaceFiltersWildcard(t *testing.T) {
	store := newRunsStore(t)
	seedHTTPRun(t, store.RunStore, client.UpsertRunRequest{RunID: "a-foreign", Namespace: runsForeign, Service: "build", RunKind: "release"}, "foreign-task")
	seedHTTPRun(t, store.RunStore, client.UpsertRunRequest{RunID: "z-home", Namespace: runsHome, Service: "build", RunKind: "release"}, "home-task")
	tasks := &fakeTaskClient{getFn: func(_ context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
		ns := runsHome
		if req.TaskID == "foreign-task" {
			ns = runsForeign
		}
		return runTaskSnapshot(req.TaskID, ns, model.TaskStatusSucceeded), nil
	}}
	srv := newRunsServer(t, server.Config{Runs: store, Tasks: tasks})
	resp := runsRequest(t, srv, http.MethodGet, runsPath+"?service=build&run_kind=release&namespace="+runsHome, testAPIToken, nil)
	require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
	got := decodeResponse[client.ListRunsResponse](t, resp)
	require.Len(t, got.Runs, 1)
	require.Equal(t, "z-home", got.Runs[0].RunID)
	require.Equal(t, runsHome, got.Runs[0].Namespace)
	require.Len(t, tasks.gets, 1)
	require.Equal(t, "home-task", tasks.gets[0].TaskID)
}

func TestRunsHTTPStoreLifecycle(t *testing.T) {
	t.Run("default", func(t *testing.T) {
		srv := newRunsServer(t, server.Config{})
		resp := runsRequest(t, srv, http.MethodGet, runsPath, runsReader, nil)
		require.IsType(t, (*server.MemoryRunStore)(nil), srv.Runs())
		require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
		require.JSONEq(t, `{"runs":[]}`, resp.Body.String())
	})
	t.Run("close even without start", func(t *testing.T) {
		store := newRunsStore(t)
		srv := newRunsServer(t, server.Config{Runs: store})
		first := srv.Stop(t.Context())
		second := srv.Stop(t.Context())
		require.NoError(t, first)
		require.NoError(t, second)
		require.Same(t, store, srv.Runs())
		require.Positive(t, store.closes)
		_, err := store.RunStore.List(t.Context())
		require.ErrorContains(t, err, "closed")
	})
}

func runTaskSnapshot(id, ns string, status model.TaskStatus) *task.GetTaskResp {
	return &task.GetTaskResp{Found: true, Spec: model.TaskSpec{TaskID: id, Owner: model.OwnerRef{Namespace: ns}}, Status: status, Generation: 3, Attempt: 2}
}

func hybridRunFixtures() (client.UpsertRunRequest, map[string]*task.GetTaskResp) {
	req := client.UpsertRunRequest{RunID: "hybrid", Namespace: runsHome, Service: "build", PlannedNodes: []client.PlannedNode{
		{TaskID: "z-planned", Executor: "demo.next", DependsOn: []string{"b-real"}, ParentTaskIDs: []string{"a-root"}},
		{TaskID: "b-real", Executor: "demo.fallback", TaskKind: "planned-kind", DisplayName: "planned label", DependsOn: []string{"a-root"}},
	}}
	root := runTaskSnapshot("a-root", runsHome, model.TaskStatusSucceeded)
	root.Spec.Executor = "demo.root"
	real := runTaskSnapshot("b-real", runsHome, model.TaskStatusFailed)
	real.Spec.Run = &model.RunRef{RunID: req.RunID, Service: " task-service "}
	real.Spec.TaskKind = "actual-kind"
	real.Spec.ParentTaskIDs = []string{"a-root", "b-real", ""}
	real.Spec.DependsOn = []model.TaskDependency{{TaskID: "a-root", Condition: model.DepOnSucceeded}}
	real.Ready, real.ReadinessMessage = true, "ready for inspection"
	real.Terminal = &task.TerminalReceipt{TerminationReason: "STOPPED"}
	real.LastAttemptReason = "previous attempt"
	real.StatusAnnotations = map[string]string{"phase": "cleanup"}
	real.IssuedAt, real.UpdatedAt = batchClock(), batchClock().Add(time.Minute)
	blank := runTaskSnapshot("c-blank", runsHome, model.TaskStatusCanceled)
	blank.Spec.Executor = " "
	blank.Spec.ParentTaskIDs = []string{"a-root"}
	foreign := runTaskSnapshot("d-foreign", runsForeign, model.TaskStatusWaitingHuman)
	foreign.Spec.DependsOn = []model.TaskDependency{{TaskID: "a-root", Condition: model.DepOnReady}}
	foreign.Spec.ParentTaskIDs = []string{"b-real"}
	return req, map[string]*task.GetTaskResp{"a-root": root, "b-real": real, "c-blank": blank, "d-foreign": foreign, "e-not-found": {Found: false}, "f-nil": nil}
}

func TestRunTopologyHTTPHybridUnion(t *testing.T) {
	store := newRunsStore(t)
	req, snaps := hybridRunFixtures()
	seedHTTPRun(t, store.RunStore, req, "f-nil", "a-root", "b-real", "e-not-found", "d-foreign", "c-blank")
	tasks := &fakeTaskClient{getFn: func(_ context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
		return snaps[req.TaskID], nil
	}}
	var providerCalls []string
	raw := json.RawMessage(` {"stage":"cleanup"} `)
	srv := newRunsServer(t, server.Config{Runs: store, Tasks: tasks, StageSnapshotProvider: func(id string, gen uint64) json.RawMessage {
		providerCalls = append(providerCalls, fmt.Sprintf("%s:%d", id, gen))
		switch id {
		case "a-root":
			return json.RawMessage(`{"malformed":`)
		case "b-real":
			return raw
		case "c-blank":
			return json.RawMessage(" \n\t")
		default:
			return json.RawMessage(`{"unexpected":true}`)
		}
	}})
	list := runsRequest(t, srv, http.MethodGet, runsPath, runsReader, nil)
	detail := runsRequest(t, srv, http.MethodGet, runsPath+"/hybrid", runsReader, nil)
	readsCalledProvider := len(providerCalls)
	resp := runsRequest(t, srv, http.MethodGet, runsPath+"/hybrid/topology", runsReader, nil)
	require.Equal(t, http.StatusOK, list.Code, list.Body.String())
	require.Equal(t, http.StatusOK, detail.Code, detail.Body.String())
	require.Zero(t, readsCalledProvider)
	require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
	got := decodeResponse[client.RunTopologyResponse](t, resp)
	require.Equal(t, decodeResponse[client.RunSummary](t, detail), got.Run)
	require.Equal(t, []client.RunSummary{got.Run}, decodeResponse[client.ListRunsResponse](t, list).Runs)
	require.ElementsMatch(t, []string{"a-root:3", "b-real:3", "c-blank:3"}, providerCalls)
	requireHybridRunGraph(t, got, snaps["b-real"])
}

func requireHybridRunGraph(t *testing.T, got client.RunTopologyResponse, real *task.GetTaskResp) {
	t.Helper()
	require.Len(t, got.Nodes, 4)
	root, observed, blank, planned := got.Nodes[0], got.Nodes[1], got.Nodes[2], got.Nodes[3]
	require.Equal(t, "a-root", root.TaskID)
	require.Equal(t, "build/demo.root", root.SchemaRef)
	require.Nil(t, root.StageSnapshot)
	require.JSONEq(t, `{"stage":"cleanup"}`, string(observed.StageSnapshot))
	observed.StageSnapshot = nil
	require.Equal(t, client.TopologyNode{TaskID: "b-real", Generation: 3, Attempt: 2, Executor: "demo.fallback", TaskKind: "actual-kind", DisplayName: "planned label", Status: "FAILED", Ready: true, ReadinessMessage: "ready for inspection", TerminationReason: "STOPPED", LastAttemptReason: "previous attempt", StatusAnnotations: map[string]string{"phase": "cleanup"}, SchemaRef: "task-service/demo.fallback", CreatedAt: real.IssuedAt, UpdatedAt: real.UpdatedAt}, observed)
	require.Equal(t, "c-blank", blank.TaskID)
	require.Empty(t, blank.SchemaRef)
	require.Nil(t, blank.StageSnapshot)
	require.Equal(t, client.TopologyNode{TaskID: "z-planned", Executor: "demo.next", SchemaRef: "build/demo.next", Status: "PLANNED", Planned: true}, planned)
	require.Equal(t, []client.TopologyEdge{
		{From: "a-root", To: "b-real", EdgeKind: "scheduling", Condition: string(model.DepOnSucceeded)},
		{From: "a-root", To: "c-blank", EdgeKind: "logical"},
		{From: "a-root", To: "z-planned", EdgeKind: "logical"},
		{From: "b-real", To: "z-planned", EdgeKind: "logical"},
	}, got.Edges)
	require.Equal(t, "FAILED", got.Run.Status)
	require.Equal(t, map[string]int{"SUCCEEDED": 1, "FAILED": 1, "CANCELED": 1, "PLANNED": 1}, got.Run.TaskCounts)
}

func TestRunTopologyHTTPStatusPrecedence(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		statuses   []string
	}{
		{"no nodes", "PLANNED", nil},
		{"all planned", "PLANNED", []string{"PLANNED", "PLANNED"}},
		{"waiting human", "WAITING_HUMAN", []string{"RUNNING", "WAITING_HUMAN", "PAUSED"}},
		{"running", "RUNNING", []string{"PAUSED", "RUNNING", "FAILED"}},
		{"launching", "RUNNING", []string{"PAUSED", "LAUNCHING"}},
		{"claiming", "RUNNING", []string{"PAUSED", "CLAIMING"}},
		{"queued", "RUNNING", []string{"PAUSED", "QUEUED"}},
		{"decision answered", "RUNNING", []string{"PAUSED", "DECISION_ANSWERED"}},
		{"waiting deps", "RUNNING", []string{"PAUSED", "WAITING_DEPS"}},
		{"pausing", "RUNNING", []string{"PAUSED", "PAUSING"}},
		{"paused", "PAUSED", []string{"FAILED", "PAUSED", "CANCELED"}},
		{"failed", "FAILED", []string{"CANCELED", "FAILED", "PLANNED"}},
		{"canceled", "CANCELED", []string{"SUCCEEDED", "PLANNED", "CANCELED"}},
		{"remaining plan", "RUNNING", []string{"SUCCEEDED", "PLANNED"}},
		{"succeeded", "SUCCEEDED", []string{"SUCCEEDED", "SUCCEEDED"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, counts := statusRunServer(t, tc.statuses)
			resp := runsRequest(t, srv, http.MethodGet, runsPath+"/status/topology", runsReader, nil)
			require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
			got := decodeResponse[client.RunTopologyResponse](t, resp)
			require.Equal(t, tc.want, got.Run.Status)
			require.Len(t, got.Run.TaskCounts, len(counts))
			for status, count := range counts {
				require.Equal(t, count, got.Run.TaskCounts[status], status)
			}
			require.NotNil(t, got.Nodes)
			require.Len(t, got.Nodes, len(tc.statuses))
			require.Equal(t, []client.TopologyEdge{}, got.Edges)
		})
	}
}

func statusRunServer(t *testing.T, statuses []string) (*server.Server, map[string]int) {
	t.Helper()
	store := newRunsStore(t)
	req := client.UpsertRunRequest{RunID: "status", Namespace: runsHome}
	snaps := make(map[string]*task.GetTaskResp)
	counts := make(map[string]int)
	var ids []string
	for i, status := range statuses {
		id := fmt.Sprintf("task-%d", i)
		counts[status]++
		if status == "PLANNED" {
			req.PlannedNodes = append(req.PlannedNodes, client.PlannedNode{TaskID: id})
		} else {
			ids = append(ids, id)
			snaps[id] = runTaskSnapshot(id, runsHome, model.TaskStatus(status))
		}
	}
	seedHTTPRun(t, store.RunStore, req, ids...)
	tasks := &fakeTaskClient{getFn: func(_ context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
		return snaps[req.TaskID], nil
	}}
	return newRunsServer(t, server.Config{Runs: store, Tasks: tasks}), counts
}

func TestRunTopologyHTTPWithoutTaskClient(t *testing.T) {
	store := newRunsStore(t)
	req := client.UpsertRunRequest{RunID: "no-tasks", Namespace: runsHome, PlannedNodes: []client.PlannedNode{{TaskID: "plan", Executor: "demo.exec"}}}
	seedHTTPRun(t, store.RunStore, req, "submitted")
	srv := newRunsServer(t, server.Config{Runs: store, StageSnapshotProvider: func(string, uint64) json.RawMessage {
		t.Error("snapshot provider reached without a real task")
		return nil
	}})
	resp := runsRequest(t, srv, http.MethodGet, runsPath+"/no-tasks/topology", runsReader, nil)
	require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
	got := decodeResponse[client.RunTopologyResponse](t, resp)
	require.Equal(t, []client.TopologyNode{{TaskID: "plan", Executor: "demo.exec", Planned: true, Status: "PLANNED"}}, got.Nodes)
	require.Equal(t, []client.TopologyEdge{}, got.Edges)
	require.Equal(t, "PLANNED", got.Run.Status)
	require.Equal(t, []string{"submitted"}, got.Run.TaskIDs)
}

func TestRunReadsHTTPTaskRPCFailure(t *testing.T) {
	for _, path := range []string{runsPath, runsPath + "/run", runsPath + "/run/topology"} {
		t.Run(path, func(t *testing.T) {
			store := newRunsStore(t)
			seedHTTPRun(t, store.RunStore, client.UpsertRunRequest{RunID: "run", Namespace: runsHome}, "offline")
			tasks := &fakeTaskClient{getFn: func(context.Context, *task.GetTaskReq) (*task.GetTaskResp, error) {
				return nil, errors.New("actor unavailable")
			}}
			srv := newRunsServer(t, server.Config{Runs: store, Tasks: tasks})
			resp := runsRequest(t, srv, http.MethodGet, path, runsReader, nil)
			requireBatchError(t, resp, 502, "TASK_SERVICE_ERROR")
			require.Len(t, tasks.gets, 1)
			require.Equal(t, "offline", tasks.gets[0].TaskID)
		})
	}
}

func runBatchPayload(specs []model.TaskSpec, run *client.UpsertRunRequest) client.SubmitTasksRequest {
	return client.SubmitTasksRequest{Tasks: specs, Run: run, IssuedAt: batchClock(), SubmitDeadline: batchClock().Add(time.Minute)}
}

func TestRunGroupingHTTPPreflight(t *testing.T) {
	for _, path := range []string{singlePath, batchPath} {
		for _, tc := range []struct {
			token, code string
			status      int
			reads       []string
		}{
			{runsReader, "FORBIDDEN_ROLE", 403, nil},
			{runsWriter, "FORBIDDEN_NAMESPACE", 403, []string{"occupied"}},
			{testAPIToken, "RUN_NAMESPACE_CONFLICT", 409, []string{"occupied"}},
		} {
			t.Run(path+"/"+tc.code, func(t *testing.T) {
				store := newRunsStore(t)
				seedHTTPRun(t, store.RunStore, client.UpsertRunRequest{RunID: "occupied", Namespace: runsForeign}, "foreign-task")
				tasks, gate := batchActors()
				upstream := batchSpec(runsHome, "upstream")
				upstreamReq := batchSubmitReq(upstream)
				accepted, err := tasks.stage15TaskRouter.SubmitTask(t.Context(), &upstreamReq)
				require.NoError(t, err)
				require.True(t, accepted.Accepted)
				spec := batchChild("dependent", batchDep(upstream, model.DepOnSucceeded))
				spec.Run = &model.RunRef{RunID: "occupied"}
				var body any = batchSubmitReq(spec)
				if path == batchPath {
					spec.Run = nil
					body = runBatchPayload([]model.TaskSpec{spec}, &client.UpsertRunRequest{RunID: "occupied"})
				}
				srv := newRunsServer(t, server.Config{Runs: store, Tasks: tasks, DepGate: gate})
				resp := runsRequest(t, srv, http.MethodPost, path, tc.token, body)
				requireBatchError(t, resp, tc.status, tc.code)
				if tc.token != testAPIToken {
					require.NotContains(t, resp.Body.String(), runsForeign)
				}
				if tc.token == runsWriter {
					require.NotContains(t, resp.Body.String(), "occupied")
				}
				require.Equal(t, tc.reads, store.reads)
				require.Empty(t, store.writes)
				for _, op := range []string{"get", "submit", "register"} {
					require.Empty(t, tasks.trace.ids(op), op)
				}
			})
		}
	}
}

func TestRunGroupingHTTPRejectsUnauthorizedTaskNamespace(t *testing.T) {
	spec := batchSpec(runsForeign, "foreign-owner")
	spec.Run = &model.RunRef{RunID: "valid-run"}
	for _, tc := range []struct {
		path string
		body any
	}{
		{singlePath, batchSubmitReq(spec)},
		{batchPath, runBatchPayload([]model.TaskSpec{spec}, nil)},
	} {
		t.Run(tc.path, func(t *testing.T) {
			store := newRunsStore(t)
			tasks, gate := batchActors()
			srv := newRunsServer(t, server.Config{Runs: store, Tasks: tasks, DepGate: gate})
			resp := runsRequest(t, srv, http.MethodPost, tc.path, runsWriter, tc.body)
			requireBatchError(t, resp, http.StatusForbidden, "FORBIDDEN_NAMESPACE")
			require.Empty(t, store.reads)
			require.Empty(t, store.writes)
			require.Empty(t, tasks.trace.calls, "task and gate calls")
		})
	}
}

func TestRunGroupingHTTPBatchPreflightsPerTaskRunRefs(t *testing.T) {
	store := newRunsStore(t)
	seedHTTPRun(t, store.RunStore, client.UpsertRunRequest{RunID: "z-occupied", Namespace: runsForeign}, "foreign-task")
	tasks, gate := batchActors()
	upstream := batchSubmitReq(batchSpec(runsHome, "existing-upstream"))
	accepted, err := tasks.stage15TaskRouter.SubmitTask(t.Context(), &upstream)
	require.NoError(t, err)
	require.True(t, accepted.Accepted)
	z := batchChild("occupied-group", batchDep(upstream.Spec, model.DepOnSucceeded))
	z.Run = &model.RunRef{RunID: "z-occupied"}
	a := batchSpec(runsHome, "fresh-group")
	a.Run = &model.RunRef{RunID: "a-new"}
	srv := newRunsServer(t, server.Config{Runs: store, Tasks: tasks, DepGate: gate})
	resp := runsRequest(t, srv, http.MethodPost, batchPath, runsWriter, runBatchPayload([]model.TaskSpec{z, a}, nil))
	apiErr := requireBatchError(t, resp, http.StatusForbidden, "FORBIDDEN_NAMESPACE")
	require.NotEmpty(t, apiErr.Message)
	for _, detail := range []string{runsForeign, "z-occupied", "a-new", "foreign-task"} {
		require.NotContains(t, resp.Body.String(), detail)
	}
	require.Equal(t, []string{"a-new", "z-occupied"}, store.reads)
	require.Empty(t, store.writes)
	require.Empty(t, tasks.trace.calls, "task and gate calls")
}

func TestRunGroupingHTTPSingleAttach(t *testing.T) {
	spec := batchSpec(runsHome, "single")
	spec.Run = &model.RunRef{RunID: "implicit", Service: "build", RunKind: "release", DisplayName: "Single group"}
	store := newRunsStore(t)
	tasks, gate := batchActors()
	srv := newRunsServer(t, server.Config{Runs: store, Tasks: tasks, DepGate: gate})
	first := runsRequest(t, srv, http.MethodPost, singlePath, runsWriter, batchSubmitReq(spec))
	replay := runsRequest(t, srv, http.MethodPost, singlePath, runsWriter, batchSubmitReq(spec))
	stored, found, err := store.RunStore.Get(t.Context(), "implicit")
	for _, resp := range []*httptest.ResponseRecorder{first, replay} {
		require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
		require.Equal(t, spec.TaskID, decodeResponse[task.SubmitTaskResp](t, resp).TaskID)
	}
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, client.RunRecord{RunID: "implicit", Namespace: runsHome, Service: "build", RunKind: "release", DisplayName: "Single group", TaskIDs: []string{spec.TaskID}, CreatedAt: batchClock(), UpdatedAt: batchClock()}, stored)
	require.Equal(t, spec.Run, tasks.snapshot(t, spec).Spec.Run)
}

func TestRunGroupingHTTPBatchBackfill(t *testing.T) {
	store := newRunsStore(t)
	tasks, gate := batchActors()
	srv := newRunsServer(t, server.Config{Runs: store, Tasks: tasks, DepGate: gate})
	root := batchSpec(runsHome, "root")
	child := batchChild("child", batchDep(root, model.DepOnSucceeded))
	child.Run = &model.RunRef{RunID: "batch-run", DisplayName: "Task specific name"}
	req := &client.UpsertRunRequest{RunID: "batch-run", Service: "build", RunKind: "release", DisplayName: "Batch group", Labels: map[string]string{"channel": "ci"}, PlannedNodes: []client.PlannedNode{{TaskID: "later"}}}
	resp := runsRequest(t, srv, http.MethodPost, batchPath, runsWriter, runBatchPayload([]model.TaskSpec{root, child}, req))
	stored, found, err := store.RunStore.Get(t.Context(), req.RunID)
	require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
	results := decodeResponse[client.SubmitTasksResponse](t, resp).Tasks
	require.Len(t, results, 2)
	require.Equal(t, root.TaskID, results[0].TaskID)
	require.Equal(t, child.TaskID, results[1].TaskID)
	require.Equal(t, &model.RunRef{RunID: req.RunID, Service: req.Service, RunKind: req.RunKind, DisplayName: req.DisplayName}, tasks.snapshot(t, root).Spec.Run)
	require.Equal(t, child.Run, tasks.snapshot(t, child).Spec.Run)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, runsHome, stored.Namespace)
	require.Equal(t, req.PlannedNodes, stored.PlannedNodes)
	require.Equal(t, req.Labels, stored.Labels)
	require.ElementsMatch(t, []string{root.TaskID, child.TaskID}, stored.TaskIDs)
	require.Equal(t, []string{req.RunID}, store.reads)
	require.Equal(t, []string{"upsert:batch-run", "attach:batch-run"}, store.writes)
}

func TestRunGroupingHTTPBatchValidation(t *testing.T) {
	for _, tc := range []struct {
		name, code string
		mutate     func(*model.TaskSpec, *client.UpsertRunRequest)
	}{
		{"mixed namespace", "MIXED_NAMESPACE", func(_ *model.TaskSpec, run *client.UpsertRunRequest) { run.Namespace = runsForeign }},
		{"different run ID", "INVALID_RUN", func(s *model.TaskSpec, _ *client.UpsertRunRequest) { s.Run = &model.RunRef{RunID: "other"} }},
		{"invalid task ref", "INVALID_RUN", func(s *model.TaskSpec, _ *client.UpsertRunRequest) { s.Run = &model.RunRef{RunID: "bad run id"} }},
		{"invalid planned graph", "INVALID_RUN", func(_ *model.TaskSpec, run *client.UpsertRunRequest) {
			run.PlannedNodes = []client.PlannedNode{{TaskID: "duplicate"}, {TaskID: "duplicate"}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newRunsStore(t)
			tasks, gate := batchActors()
			srv := newRunsServer(t, server.Config{Runs: store, Tasks: tasks, DepGate: gate})
			spec := batchSpec(runsHome, "validate")
			run := client.UpsertRunRequest{RunID: "valid"}
			tc.mutate(&spec, &run)
			resp := runsRequest(t, srv, http.MethodPost, batchPath, runsWriter, runBatchPayload([]model.TaskSpec{spec}, &run))
			requireBatchError(t, resp, 400, tc.code)
			require.Empty(t, store.reads)
			require.Empty(t, store.writes)
			for _, op := range []string{"get", "submit", "register"} {
				require.Empty(t, tasks.trace.ids(op), op)
			}
		})
	}
}

func TestRunGroupingHTTPBatchRetryAndSortedGroups(t *testing.T) {
	store := newRunsStore(t)
	store.attachErr = errors.New("temporary run storage outage")
	tasks, gate := batchActors()
	srv := newRunsServer(t, server.Config{Runs: store, Tasks: tasks, DepGate: gate})
	z := batchSpec(runsHome, "group-z")
	z.Run = &model.RunRef{RunID: "z-run", DisplayName: "Z group"}
	a1 := batchSpec(runsHome, "group-a-first")
	a1.Run = &model.RunRef{RunID: "a-run", Service: "compile"}
	a2 := batchSpec(runsHome, "group-a-next")
	a2.Run = &model.RunRef{RunID: "a-run", Service: "alternative", RunKind: "build"}
	payload := runBatchPayload([]model.TaskSpec{z, a1, a2}, nil)
	failed := runsRequest(t, srv, http.MethodPost, batchPath, runsWriter, payload)
	firstWrites := append([]string(nil), store.writes...)
	firstSubmits := tasks.trace.ids("submit")
	absent, err := store.RunStore.List(t.Context())
	require.NoError(t, err)
	store.attachErr = nil
	replay := runsRequest(t, srv, http.MethodPost, batchPath, runsWriter, payload)
	requireBatchError(t, failed, 503, "BATCH_PARTIAL_RETRYABLE")
	require.ElementsMatch(t, []string{z.TaskID, a1.TaskID, a2.TaskID}, firstSubmits)
	require.Equal(t, []string{"attach:a-run"}, firstWrites)
	require.Empty(t, absent)
	require.Equal(t, http.StatusOK, replay.Code, replay.Body.String())
	require.Equal(t, []string{"a-run", "z-run", "a-run", "z-run"}, store.reads)
	require.Equal(t, []string{"attach:a-run", "attach:a-run", "attach:z-run"}, store.writes)
	records, err := store.RunStore.List(t.Context())
	require.NoError(t, err)
	require.Len(t, records, 2)
	require.Equal(t, "a-run", records[0].RunID)
	require.Equal(t, "compile", records[0].Service)
	require.Equal(t, "build", records[0].RunKind)
	require.ElementsMatch(t, []string{a1.TaskID, a2.TaskID}, records[0].TaskIDs)
	require.Equal(t, []string{z.TaskID}, records[1].TaskIDs)
}

func TestRunGroupingHTTPRunNamespaceBoundary(t *testing.T) {
	for _, path := range []string{singlePath, batchPath} {
		for _, tc := range []struct {
			name       string
			size       int
			status     int
			code       string
			wantAttach bool
		}{
			{"64 bytes", 64, http.StatusOK, "", true},
			{"65 bytes", 65, http.StatusBadRequest, "INVALID_RUN", false},
		} {
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				namespace := strings.Repeat("n", tc.size)
				store := newRunsStore(t)
				tasks, gate := newBatchActorsForRunNamespace(namespace)
				srv := newRunsWildcardServer(t, server.Config{Runs: store, Tasks: tasks, DepGate: gate})
				spec := batchSpec(namespace, "run-namespace-boundary")
				spec.Run = &model.RunRef{RunID: "namespace-boundary-run"}
				var body any = batchSubmitReq(spec)
				if path == batchPath {
					body = runBatchPayload([]model.TaskSpec{spec}, nil)
				}
				resp := runsRequest(t, srv, http.MethodPost, path, testAPIToken, body)
				if !tc.wantAttach {
					requireBatchError(t, resp, tc.status, tc.code)
					require.Empty(t, store.reads)
					require.Empty(t, store.writes)
					require.Empty(t, tasks.trace.calls)
					require.False(t, tasks.snapshot(t, spec).Found)
					return
				}
				require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
				stored, found, err := store.RunStore.Get(t.Context(), spec.Run.RunID)
				require.NoError(t, err)
				require.True(t, found)
				require.Equal(t, namespace, stored.Namespace)
				require.Equal(t, []string{spec.TaskID}, stored.TaskIDs)
				require.Equal(t, []string{spec.Run.RunID}, store.reads)
				require.Equal(t, []string{"attach:" + spec.Run.RunID}, store.writes)
				require.Equal(t, []string{spec.TaskID}, tasks.trace.ids("submit"))
			})
		}
	}
}

func TestRunGroupingHTTPNamespaceAuthorizationPrecedesRunValidation(t *testing.T) {
	const teamAToken = "team-a-controller-token"
	principals := []server.AuthPrincipal{{
		ID:         "team-a-controller",
		Token:      teamAToken,
		Role:       server.RoleController,
		Namespaces: []string{"team-a"},
	}}
	for _, path := range []string{singlePath, batchPath} {
		t.Run(path, func(t *testing.T) {
			store := newRunsStore(t)
			tasks, gate := batchActors()
			srv := newTestServer(t, server.Config{
				Runs:           store,
				Tasks:          tasks,
				DepGate:        gate,
				Clock:          batchClock,
				AuthPrincipals: principals,
			})
			t.Cleanup(func() { require.NoError(t, srv.Stop(context.Background())) })
			for _, tc := range []struct {
				name, namespace, code string
				status                int
			}{
				{"foreign namespace", "team-b", "FORBIDDEN_NAMESPACE", http.StatusForbidden},
				{"authorized namespace", "team-a", "INVALID_RUN", http.StatusBadRequest},
			} {
				t.Run(tc.name, func(t *testing.T) {
					spec := batchSpec(tc.namespace, "scope-before-run")
					spec.Run = &model.RunRef{}
					var body any = batchSubmitReq(spec)
					if path == batchPath {
						body = runBatchPayload([]model.TaskSpec{spec}, nil)
					}
					resp := runsRequest(t, srv, http.MethodPost, path, teamAToken, body)
					requireBatchError(t, resp, tc.status, tc.code)
					require.Empty(t, store.reads)
					require.Empty(t, store.writes)
					require.Empty(t, tasks.trace.calls)
					require.False(t, tasks.snapshot(t, spec).Found)
				})
			}
		})
	}
}

func TestRunGroupingHTTPSingleRootContinuesDispatchAfterRunWriteError(t *testing.T) {
	store := newRunsStore(t)
	store.attachErr = errors.New("transient run store attach error")
	tasks, gate := batchActors()
	dispatchTrace := &batchTrace{}
	dispatchTasks := &batchTasks{stage15TaskRouter: tasks.stage15TaskRouter, trace: dispatchTrace}
	registry := &fakeRegistryClient{}
	dispatcher := &server.Dispatcher{Tasks: dispatchTasks, Registry: registry}
	srv := newRunsServer(t, server.Config{Runs: store, Tasks: tasks, DepGate: gate, Dispatcher: dispatcher})
	spec := batchSpec(runsHome, "root-run-write-error")
	spec.Run = &model.RunRef{RunID: "root-run"}
	resp := runsRequest(t, srv, http.MethodPost, singlePath, runsWriter, batchSubmitReq(spec))
	requireBatchError(t, resp, http.StatusBadGateway, "RUN_STORE_ERROR")
	require.Equal(t, []string{spec.TaskID}, tasks.trace.ids("submit"))
	require.Equal(t, []string{"attach:root-run"}, store.writes)
	require.Equal(t, []string{spec.TaskID}, dispatchTrace.ids("get"))
	require.Len(t, registry.claims, 1)
	require.NotEmpty(t, tasks.snapshot(t, spec).PendingClaimKey)
	require.Equal(t, model.TaskStatusQueued, tasks.snapshot(t, spec).Status)
}

func TestRunGroupingHTTPSingleChildReleasesAfterRunWriteError(t *testing.T) {
	store := newRunsStore(t)
	store.attachErr = errors.New("transient run store attach error")
	tasks, gate := batchActors()
	upstream := batchSpec(runsHome, "single-succeeded-upstream")
	child := batchChild("single-child-run-write-error", batchDep(upstream, model.DepOnSucceeded))
	child.Run = &model.RunRef{RunID: "single-child-run"}
	tasks.getHook = batchExternalSnapshot(tasks, upstream, func() task.GetTaskResp {
		return task.GetTaskResp{Status: model.TaskStatusSucceeded}
	})
	srv := newRunsServer(t, server.Config{Runs: store, Tasks: tasks, DepGate: gate})
	resp := runsRequest(t, srv, http.MethodPost, singlePath, runsWriter, batchSubmitReq(child))
	requireBatchError(t, resp, http.StatusBadGateway, "RUN_STORE_ERROR")
	require.Equal(t, model.TaskStatusQueued, tasks.snapshot(t, child).Status)
	require.Equal(t, []string{child.TaskID}, tasks.trace.ids("submit"))
	require.Equal(t, []string{child.TaskID}, tasks.trace.ids("release"))
	require.Equal(t, []string{"attach:single-child-run"}, store.writes)
}

func TestRunGroupingHTTPBatchChildReleasesAfterRunWriteError(t *testing.T) {
	for _, mode := range []string{"per-task", "top-level"} {
		t.Run(mode, func(t *testing.T) {
			store := newRunsStore(t)
			store.attachErr = errors.New("transient run store attach error")
			tasks, gate := batchActors()
			upstream := batchSpec(runsHome, "batch-succeeded-upstream")
			child := batchChild("batch-child-run-write-error", batchDep(upstream, model.DepOnSucceeded))
			var topLevel *client.UpsertRunRequest
			if mode == "per-task" {
				child.Run = &model.RunRef{RunID: "batch-child-run"}
			} else {
				topLevel = &client.UpsertRunRequest{RunID: "batch-child-run"}
			}
			tasks.getHook = batchExternalSnapshot(tasks, upstream, func() task.GetTaskResp {
				return task.GetTaskResp{Status: model.TaskStatusSucceeded}
			})
			srv := newRunsServer(t, server.Config{Runs: store, Tasks: tasks, DepGate: gate})
			resp := runsRequest(t, srv, http.MethodPost, batchPath, runsWriter, runBatchPayload([]model.TaskSpec{child}, topLevel))
			requireBatchError(t, resp, http.StatusServiceUnavailable, "BATCH_PARTIAL_RETRYABLE")
			require.Equal(t, model.TaskStatusQueued, tasks.snapshot(t, child).Status)
			require.Equal(t, []string{child.TaskID}, tasks.trace.ids("submit"))
			require.Equal(t, []string{child.TaskID}, tasks.trace.ids("release"))
			if mode == "top-level" {
				require.Equal(t, []string{"upsert:batch-child-run", "attach:batch-child-run"}, store.writes)
			} else {
				require.Equal(t, []string{"attach:batch-child-run"}, store.writes)
			}
		})
	}
}

func TestRunTopologyHTTPStageSnapshotDefensiveCopy(t *testing.T) {
	store := newRunsStore(t)
	seedHTTPRun(t, store.RunStore, client.UpsertRunRequest{RunID: "snapshot-copy", Namespace: runsHome}, "first-task", "second-task")
	first := runTaskSnapshot("first-task", runsHome, model.TaskStatusRunning)
	second := runTaskSnapshot("second-task", runsHome, model.TaskStatusRunning)
	tasks := &fakeTaskClient{getFn: func(_ context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
		switch req.TaskID {
		case "first-task":
			return first, nil
		case "second-task":
			return second, nil
		default:
			return &task.GetTaskResp{Found: false}, nil
		}
	}}
	shared := []byte(`{"stage":"first"}`)
	providerCalls := 0
	srv := newRunsServer(t, server.Config{Runs: store, Tasks: tasks, StageSnapshotProvider: func(taskID string, _ uint64) json.RawMessage {
		providerCalls++
		if taskID == "second-task" {
			copy(shared, []byte(`{"stage":"other"}`))
		}
		return shared
	}})
	resp := runsRequest(t, srv, http.MethodGet, runsPath+"/snapshot-copy/topology", runsReader, nil)
	require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
	got := decodeResponse[client.RunTopologyResponse](t, resp)
	require.Equal(t, 2, providerCalls)
	require.Len(t, got.Nodes, 2)
	require.Equal(t, "first-task", got.Nodes[0].TaskID)
	require.JSONEq(t, `{"stage":"first"}`, string(got.Nodes[0].StageSnapshot))
	require.Equal(t, "second-task", got.Nodes[1].TaskID)
	require.JSONEq(t, `{"stage":"other"}`, string(got.Nodes[1].StageSnapshot))
}
