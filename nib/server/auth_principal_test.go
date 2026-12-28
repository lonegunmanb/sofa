package server_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/actor/depgate"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/server"
	"github.com/lonegunmanb/sofa/nib/worker"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

const (
	principalToken        = "fixture-principal-291a"
	principalSecondToken  = "fixture-other-principal-291a"
	principalHome         = "team-a"
	principalOther        = "team-b"
	principalTaskPath     = "/api/v1/tasks/fixture-task"
	principalDecisionPath = "/api/v1/decisions"
)

func principalFixture(role server.AuthRole, namespaces ...string) server.AuthPrincipal {
	return server.AuthPrincipal{ID: "fixture-principal", Token: principalToken, Role: role, Namespaces: namespaces}
}

func TestAuthPrincipalStartupValidation(t *testing.T) {
	tests := []struct {
		name       string
		legacy     string
		principals []server.AuthPrincipal
		wantErr    bool
	}{
		{"distinct principals", "", []server.AuthPrincipal{principalFixture(server.RoleController, principalHome),
			{ID: "second", Token: principalSecondToken, Role: server.RoleReadOnly, Namespaces: []string{principalOther, principalOther}}}, false},
		{"duplicate token", "", []server.AuthPrincipal{principalFixture(server.RoleAdmin, "*"),
			{ID: "second", Token: principalToken, Role: server.RoleReadOnly, Namespaces: []string{principalHome}}}, true},
		{"duplicate ID", "", []server.AuthPrincipal{principalFixture(server.RoleAdmin, "*"),
			{ID: "fixture-principal", Token: principalSecondToken, Role: server.RoleReadOnly, Namespaces: []string{principalHome}}}, true},
		{"legacy token collision", principalToken, []server.AuthPrincipal{principalFixture(server.RoleAdmin, "*")}, true},
		{"legacy ID collision", testAPIToken, []server.AuthPrincipal{
			{ID: "legacy-api-token", Token: principalToken, Role: server.RoleAdmin, Namespaces: []string{"*"}}}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assertPrincipalStartup(t, tc.legacy, tc.principals, tc.wantErr)
		})
	}
}

func TestAuthPrincipalRejectsInvalidFields(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*server.AuthPrincipal)
	}{
		{"invalid role", func(p *server.AuthPrincipal) { p.Role = "operator" }},
		{"empty ID", func(p *server.AuthPrincipal) { p.ID = "" }},
		{"leading ID whitespace", func(p *server.AuthPrincipal) { p.ID = " " + p.ID }},
		{"trailing ID whitespace", func(p *server.AuthPrincipal) { p.ID += "\t" }},
		{"empty token", func(p *server.AuthPrincipal) { p.Token = "" }},
		{"leading token whitespace", func(p *server.AuthPrincipal) { p.Token = " " + p.Token }},
		{"trailing token whitespace", func(p *server.AuthPrincipal) { p.Token += "\t" }},
		{"nil namespaces", func(p *server.AuthPrincipal) { p.Namespaces = nil }},
		{"empty namespaces", func(p *server.AuthPrincipal) { p.Namespaces = []string{} }},
		{"empty namespace beside wildcard", func(p *server.AuthPrincipal) { p.Namespaces = []string{"*", ""} }},
		{"leading namespace whitespace", func(p *server.AuthPrincipal) { p.Namespaces = []string{" team-a"} }},
		{"trailing namespace whitespace", func(p *server.AuthPrincipal) { p.Namespaces = []string{"team-a\t"} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := principalFixture(server.RoleController, principalHome)
			tc.mutate(&p)
			assertPrincipalStartup(t, "", []server.AuthPrincipal{p}, true)
		})
	}
}

func assertPrincipalStartup(t *testing.T, legacy string, principals []server.AuthPrincipal, wantErr bool) {
	t.Helper()
	srv, err := server.New(server.Config{DevMode: true, APIToken: legacy, AuthPrincipals: principals})
	require.Equal(t, err == nil, srv != nil, "constructor must return either a server or an error")
	if wantErr {
		require.Error(t, err)
		require.Nil(t, srv)
		for _, token := range []string{principalToken, principalSecondToken, testAPIToken} {
			require.False(t, strings.Contains(err.Error(), token), "startup error exposed a token")
		}
		return
	}
	require.NoError(t, err)
	require.NotNil(t, srv)
}

func TestValidateListenSecurityWithPrincipals(t *testing.T) {
	for _, tc := range []struct {
		name, public, internal, legacy string
		count                          int
		dev, allowed                   bool
	}{
		{"principal only on public bind", "0.0.0.0:8080", "127.0.0.1:9000", "", 1, false, true},
		{"principal only with default non-dev mode", "127.0.0.1:8080", "127.0.0.1:9000", "", 1, false, true},
		{"internal still loopback only", "0.0.0.0:8080", "0.0.0.0:9000", "", 1, false, false},
		{"tokenless dev loopback", "127.0.0.1:8080", "127.0.0.1:9000", "", 0, true, true},
		{"tokenless public dev", "0.0.0.0:8080", "127.0.0.1:9000", "", 0, true, false},
		{"blank legacy token in non-dev mode", "127.0.0.1:8080", "127.0.0.1:9000", " ", 0, false, false},
		{"legacy authenticated public bind", "0.0.0.0:8080", "127.0.0.1:9000", testAPIToken, 0, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := server.ValidateListenSecurityWithPrincipals(tc.public, tc.internal, tc.legacy, tc.count, tc.dev)
			if tc.count == 0 {
				require.Equal(t, tc.allowed, err == nil, "principal-aware validator must preserve legacy behavior")
				return
			}
			if tc.allowed {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestServerNewAcceptsPrincipalOnlyOutsideDevMode(t *testing.T) {
	srv, err := server.New(server.Config{
		PublicAddr: "0.0.0.0:8080", InternalAddr: "127.0.0.1:9000",
		AuthPrincipals: []server.AuthPrincipal{principalFixture(server.RoleController, principalHome)},
	})
	require.Equal(t, err == nil, srv != nil, "constructor must return either a server or an error")
	require.NoError(t, err)
	require.NotNil(t, srv)
}

func TestAuthPrincipalFormattingRedactsToken(t *testing.T) {
	p := principalFixture(server.RoleController, principalHome)
	for _, tc := range []struct {
		name  string
		value any
	}{{"value", p}, {"pointer", &p}} {
		for _, verb := range []string{"%v", "%+v", "%#v"} {
			t.Run(tc.name+"/"+verb, func(t *testing.T) {
				formatted := fmt.Sprintf(verb, tc.value)
				require.False(t, strings.Contains(formatted, principalToken), "principal formatting exposed token")
			})
		}
	}
}

func TestAuthPrincipalHelpers(t *testing.T) {
	admin := principalFixture(server.RoleAdmin, principalHome, "*")
	controller := principalFixture(server.RoleController, principalHome, principalOther)
	reader := principalFixture(server.RoleReadOnly, principalHome)
	for _, tc := range []struct {
		name                             string
		p                                *server.AuthPrincipal
		ns                               string
		allows, wildcard, mutates, admin bool
	}{
		{"nil", nil, principalHome, false, false, false, false},
		{"wildcard matches arbitrary namespace", &admin, "team-c", true, true, true, true},
		{"wildcard matches empty namespace", &admin, "", true, true, true, true},
		{"wildcard matches whitespace-only namespace", &admin, " \t", true, true, true, true},
		{"controller second allowed namespace", &controller, principalOther, true, false, true, false},
		{"controller cannot trim namespace", &controller, principalHome + " ", false, false, true, false},
		{"controller denies empty namespace", &controller, "", false, false, true, false},
		{"controller denies whitespace-only namespace", &controller, " \t", false, false, true, false},
		{"reader can access own namespace", &reader, principalHome, true, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := [4]bool{tc.p.AllowsNamespace(tc.ns), tc.p.IsWildcard(), tc.p.CanMutate(), tc.p.IsAdmin()}
			want := [4]bool{tc.allows, tc.wildcard, tc.mutates, tc.admin}
			require.Equal(t, want, got)
		})
	}
}

func TestAuthPrincipalDevModeStillRequiresBearer(t *testing.T) {
	for _, tc := range []struct {
		name, legacy     string
		principals       []server.AuthPrincipal
		token, namespace string
	}{
		{"configured principals", "", []server.AuthPrincipal{principalFixture(server.RoleController, principalHome)}, principalToken, principalHome},
		{"legacy token retains wildcard access", testAPIToken, nil, testAPIToken, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tasks := &fakeTaskClient{}
			srv := newTestServer(t, server.Config{DevMode: true, APIToken: tc.legacy, AuthPrincipals: tc.principals, Tasks: tasks})
			req := task.SubmitTaskReq{Spec: batchSpec(tc.namespace, "dev-task")}
			missing := doJSONRequest(t, srv.PublicHandler(), http.MethodPost, singlePath, "", req, nil)
			invalid := doJSONRequest(t, srv.PublicHandler(), http.MethodPost, singlePath, "unregistered-fixture", req, nil)
			beforeValid := len(tasks.submits)
			valid := doJSONRequest(t, srv.PublicHandler(), http.MethodPost, singlePath, tc.token, req, nil)
			requirePrincipalError(t, missing, http.StatusUnauthorized, "UNAUTHORIZED")
			requirePrincipalError(t, invalid, http.StatusUnauthorized, "UNAUTHORIZED")
			require.Zero(t, beforeValid)
			require.Equal(t, http.StatusOK, valid.Code)
			require.Len(t, tasks.submits, 1)
			require.Equal(t, tc.namespace, tasks.submits[0].Spec.Owner.Namespace)
		})
	}
}

func requirePrincipalError(t *testing.T, rec *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	require.False(t, strings.Contains(rec.Body.String(), principalToken), "HTTP response exposed a token")
	require.Equal(t, status, rec.Code)
	require.Equal(t, code, decodeResponse[map[string]string](t, rec)["code"])
}

// The server is never started: writes here are synchronous calls through the
// public test handler into these fixture dependencies.
type principalTaskSpy struct {
	fakeTaskClient
	dependencyWrites int
}

func (s *principalTaskSpy) DependenciesSatisfied(context.Context, *task.DependenciesSatisfiedReq) (*task.DependenciesSatisfiedResp, error) {
	s.dependencyWrites++
	return nil, errors.New("unexpected dependency transition")
}

func (s *principalTaskSpy) DependencyFailed(context.Context, *task.DependencyFailedReq) (*task.DependencyFailedResp, error) {
	s.dependencyWrites++
	return nil, errors.New("unexpected dependency transition")
}

func (s *principalTaskSpy) writes() int {
	return len(s.submits) + len(s.pauses) + len(s.resumes) + len(s.cancels) + len(s.acks) + len(s.decisions) +
		len(s.waits) + len(s.binds) + len(s.pendingClaims) + len(s.clears) + len(s.deads) + s.dependencyWrites
}

type principalWorkerSpy struct {
	interactWorkerSpy
	decisionWrites int
}

func (s *principalWorkerSpy) EnqueueDecision(context.Context, string, *worker.EnqueueDecisionReq) (*worker.EnqueueDecisionResp, error) {
	s.decisionWrites++
	return &worker.EnqueueDecisionResp{Accepted: true, Found: true}, nil
}

type principalDecisionSpy struct {
	*server.MemoryDecisionStore
	gets, lists, saves int
}

func (s *principalDecisionSpy) Get(ctx context.Context, id string) (client.Decision, bool, error) {
	s.gets++
	return s.MemoryDecisionStore.Get(ctx, id)
}

func (s *principalDecisionSpy) List(ctx context.Context) ([]client.Decision, error) {
	s.lists++
	return s.MemoryDecisionStore.List(ctx)
}

func (s *principalDecisionSpy) Save(ctx context.Context, d client.Decision) error {
	s.saves++
	return s.MemoryDecisionStore.Save(ctx, d)
}

type principalHTTPFixture struct {
	tasks     *principalTaskSpy
	workers   *principalWorkerSpy
	registry  *fakeRegistryClient
	decisions *principalDecisionSpy
	trace     *batchTrace
	cfg       server.Config
}

func newPrincipalHTTPFixture(role server.AuthRole, namespaces ...string) *principalHTTPFixture {
	f := &principalHTTPFixture{
		tasks: &principalTaskSpy{}, workers: &principalWorkerSpy{}, trace: &batchTrace{},
		registry: &fakeRegistryClient{listFn: func(context.Context, *registry.ListProcessesReq) (*registry.ListProcessesResp, error) {
			return &registry.ListProcessesResp{Leases: []registry.SlotLease{{
				LeaseID: "fixture-lease", AppID: "fixture-app", ProcessID: "fixture-worker",
				OwnerActorID: "fixture-task", OwnerActorType: task.ActorType,
			}}}, nil
		}},
		decisions: &principalDecisionSpy{MemoryDecisionStore: server.NewMemoryDecisionStore(batchClock)},
	}
	f.cfg = server.Config{
		DevMode: true, AuthPrincipals: []server.AuthPrincipal{principalFixture(role, namespaces...)},
		Tasks: f.tasks, Registry: f.registry, Workers: f.workers, Decisions: f.decisions, Clock: batchClock,
		DepGate: &batchGate{trace: f.trace,
			registerHook: func(context.Context, *depgate.RegisterBatchReq) (*depgate.RegisterBatchResp, error) {
				return nil, errors.New("unexpected dependency registration")
			},
			evalHook: func(context.Context, *depgate.EvaluateUpstreamReq) (*depgate.EvaluateUpstreamResp, error) {
				return nil, errors.New("unexpected dependency evaluation")
			},
		},
	}
	return f
}

func (f *principalHTTPFixture) snapshot(ns string, status model.TaskStatus) *task.GetTaskResp {
	snap := &task.GetTaskResp{Found: true, Generation: 1, ControlVersion: 4, Attempt: 1, Status: status,
		Spec: batchSpec(ns, "fixture-owner"), AppID: "fixture-app", ProcessID: "fixture-worker", LeaseID: "fixture-lease"}
	snap.Spec.TaskID = "fixture-task"
	f.tasks.getFn = func(context.Context, *task.GetTaskReq) (*task.GetTaskResp, error) { return snap, nil }
	return snap
}

func (f *principalHTTPFixture) requireNoWrites(t *testing.T) {
	t.Helper()
	require.Zero(t, f.tasks.writes(), "task actor writes")
	require.Zero(t, len(f.workers.starts)+len(f.workers.pauses)+len(f.workers.aborts)+f.workers.calls+f.workers.decisionWrites, "worker calls")
	require.Zero(t, len(f.registry.claims)+len(f.registry.releases)+len(f.registry.suspects)+len(f.registry.taints), "registry writes")
	require.Zero(t, f.decisions.saves, "decision store writes")
	require.Empty(t, f.trace.ids("register"), "dependency gate registrations")
	require.Empty(t, f.trace.ids("evaluate"), "dependency gate evaluations")
}

func TestAuthPrincipalReadOnlyRejectsMutations(t *testing.T) {
	submit := batchSpec(principalHome, "submit")
	for _, tc := range []struct {
		name, path string
		body       any
	}{
		{"task submit", singlePath, task.SubmitTaskReq{Spec: submit}},
		{"batch submit", batchPath, client.SubmitTasksRequest{Tasks: []model.TaskSpec{submit}}},
		{"pause", principalTaskPath + "/pause", task.PauseTaskReq{}},
		{"resume", principalTaskPath + "/resume", task.ResumeTaskReq{}},
		{"cancel", principalTaskPath + "/cancel", task.CancelTaskReq{}},
		{"ack", principalTaskPath + "/ack", task.AckTaskTerminalReq{}},
		{"task decision", principalTaskPath + "/decisions", worker.EnqueueDecisionReq{}},
		{"interact", principalTaskPath + "/interact", client.InteractTaskRequest{Method: "query"}},
		{"create decision", principalDecisionPath, client.CreateDecisionRequest{ID: "new", OwnerRef: submit.Owner}},
		{"answer decision", principalDecisionPath + "/new/answer", client.AnswerDecisionRequest{OwnerRef: &submit.Owner, Answer: json.RawMessage(`true`)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPrincipalHTTPFixture(server.RoleReadOnly, "*")
			f.snapshot(principalHome, model.TaskStatusRunning)
			srv := newTestServer(t, f.cfg)
			rec := doJSONRequest(t, srv.PublicHandler(), http.MethodPost, tc.path, principalToken, tc.body, nil)
			requirePrincipalResponseRedacted(t, rec)
			requirePrincipalError(t, rec, http.StatusForbidden, "FORBIDDEN_ROLE")
			require.Empty(t, f.tasks.gets, "role check must precede task lookups")
			require.Zero(t, f.decisions.gets, "role check must precede decision lookups")
			f.requireNoWrites(t)
		})
	}
}

func TestAuthPrincipalReadOnlyPresignNormalizesBeforeAuthz(t *testing.T) {
	for _, tc := range []struct {
		method, code string
		status       int
	}{
		{"put", "FORBIDDEN_ROLE", http.StatusForbidden},
		{" put ", "FORBIDDEN_ROLE", http.StatusForbidden},
		{http.MethodPut, "FORBIDDEN_ROLE", http.StatusForbidden},
		{"", "", http.StatusOK},
		{http.MethodDelete, "INVALID_BLOB_REQUEST", http.StatusBadRequest},
	} {
		t.Run(fmt.Sprintf("method=%q", tc.method), func(t *testing.T) {
			store := &fakePresigningStore{expires: batchClock()}
			f := newPrincipalHTTPFixture(server.RoleReadOnly, principalHome)
			f.cfg.BlobStore = store
			srv := newTestServer(t, f.cfg)
			req := client.PresignBlobRequest{Key: fmt.Sprintf("ns/%s/fixture/data", principalHome), Method: tc.method, SHA256: sha256Hex([]byte("data")), SizeBytes: 4}
			rec := doJSONRequest(t, srv.PublicHandler(), http.MethodPost, "/api/v1/blobs/presign", principalToken, req, nil)
			requirePrincipalResponseRedacted(t, rec)
			require.Empty(t, store.putCalls)
			if tc.status == http.StatusOK {
				require.Equal(t, http.StatusOK, rec.Code)
				require.Equal(t, http.MethodGet, decodeResponse[client.PresignBlobResponse](t, rec).Method)
				require.Len(t, store.getCalls, 1)
			} else {
				requirePrincipalError(t, rec, tc.status, tc.code)
				require.Empty(t, store.getCalls)
			}
		})
	}
}

func TestAuthPrincipalAdversarialTaskIsolation(t *testing.T) {
	// Probe 1 (sibling entrypoints): controls, ack, interact and batch subtests.
	// Probe 2 (shared keys): covered by startup identity and token collision tests; no quotas here.
	// Probe 3 (independent oracles): dispatcher step, dependency trace and backend call counts.
	// Probe 4 (principal isolation): permitted read after denied read on the same server.
	// Probe 5 (external seam): real server constructor and public router with wire JSON.
	t.Run("submit and batch authorization", testPrincipalSubmitNamespace)
	t.Run("get authorization before side effects", testPrincipalGetNamespace)
	t.Run("control and interact authorization", testPrincipalControlNamespace)
	t.Run("missing task snapshots", testPrincipalMissingSnapshot)
	t.Run("resume replay still checks namespace", testPrincipalResumeReplayNamespace)
	t.Run("ack lookup error", testPrincipalAckLookupError)
	t.Run("scoped batch succeeds", testPrincipalBatchSuccess)
	t.Run("scoped interact succeeds", testPrincipalInteractSuccess)
	t.Run("scoped ack succeeds", testPrincipalAckSuccess)
}

func testPrincipalSubmitNamespace(t *testing.T) {
	foreign := batchSpec(principalOther, "foreign-child")
	withBadSecret := foreign
	withBadSecret.SecretRefs = []model.SecretRef{{Name: "fixture", Source: "FIXTURE_SOURCE", Scope: "unsupported"}}
	empty := foreign
	empty.Owner.Namespace = ""
	dependent := foreign
	dependent.DependsOn = []model.TaskDependency{batchDep(batchSpec(principalOther, "external-upstream"), model.DepOnSucceeded)}
	for _, tc := range []struct {
		name, path string
		body       any
	}{
		{"foreign submit", singlePath, task.SubmitTaskReq{Spec: foreign}},
		{"owner namespace omitted", singlePath, task.SubmitTaskReq{Spec: empty}},
		{"before invalid secret refs", singlePath, task.SubmitTaskReq{Spec: withBadSecret}},
		{"dependent submit before upstream lookup", singlePath, batchSubmitReq(dependent)},
		{"batch before upstream lookup", batchPath, client.SubmitTasksRequest{Tasks: []model.TaskSpec{dependent}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPrincipalHTTPFixture(server.RoleController, principalHome)
			f.snapshot(principalOther, model.TaskStatusSucceeded)
			srv := newTestServer(t, f.cfg)
			rec := doJSONRequest(t, srv.PublicHandler(), http.MethodPost, tc.path, principalToken, tc.body, nil)
			requirePrincipalResponseRedacted(t, rec)
			requirePrincipalError(t, rec, http.StatusForbidden, "FORBIDDEN_NAMESPACE")
			require.Empty(t, f.tasks.gets, "upstream GetTask must not run")
			f.requireNoWrites(t)
		})
	}
}

func testPrincipalGetNamespace(t *testing.T) {
	for _, invalidSecret := range []bool{false, true} {
		name := "queued task not tracked"
		if invalidSecret {
			name = "malformed task state not exposed"
		}
		t.Run(name, func(t *testing.T) {
			f := newPrincipalHTTPFixture(server.RoleController, principalHome)
			f.cfg.AuthPrincipals = append(f.cfg.AuthPrincipals, server.AuthPrincipal{ID: "reader-b", Token: principalSecondToken,
				Role: server.RoleReadOnly, Namespaces: []string{principalOther}})
			snap := f.snapshot(principalOther, model.TaskStatusQueued)
			if invalidSecret {
				snap.Spec.SecretRefs = []model.SecretRef{{Name: "fixture", Source: "FIXTURE_SOURCE", Scope: "unsupported"}}
			}
			f.cfg.Dispatcher = &server.Dispatcher{}
			srv := newTestServer(t, f.cfg)
			rec := doJSONRequest(t, srv.PublicHandler(), http.MethodGet, principalTaskPath, principalToken, nil, nil)
			// A dispatcher step must not refetch the denied queued task. Make any
			// unexpected fetch harmless while still letting the task spy record it.
			f.tasks.getFn = func(context.Context, *task.GetTaskReq) (*task.GetTaskResp, error) { return nil, nil }
			stepErr := f.cfg.Dispatcher.Step(t.Context())
			readsAfterStep := len(f.tasks.gets)
			f.tasks.getFn = func(context.Context, *task.GetTaskReq) (*task.GetTaskResp, error) { return snap, nil }
			allowed := doJSONRequest(t, srv.PublicHandler(), http.MethodGet, principalTaskPath, principalSecondToken, nil, nil)
			require.NoError(t, stepErr)
			require.NotZero(t, readsAfterStep, "the task fixture must serve at least the HTTP lookup")
			requirePrincipalResponseRedacted(t, rec)
			requirePrincipalResponseRedacted(t, allowed)
			requirePrincipalError(t, rec, http.StatusForbidden, "FORBIDDEN_NAMESPACE")
			require.Equal(t, 1, readsAfterStep, "only the HTTP lookup may reach GetTask")
			if invalidSecret {
				requirePrincipalError(t, allowed, http.StatusBadGateway, "TASK_STATE_INVALID")
			} else {
				require.Equal(t, http.StatusOK, allowed.Code)
				require.Equal(t, principalOther, decodeResponse[task.GetTaskResp](t, allowed).Spec.Owner.Namespace)
				before := len(f.tasks.gets)
				f.tasks.getFn = func(context.Context, *task.GetTaskReq) (*task.GetTaskResp, error) { return nil, nil }
				require.NoError(t, f.cfg.Dispatcher.Step(t.Context()))
				require.Greater(t, len(f.tasks.gets), before, "positive control: authorized GET tracks the queued task")
			}
			f.requireNoWrites(t)
		})
	}
}

func testPrincipalControlNamespace(t *testing.T) {
	for _, tc := range []struct {
		name, suffix string
		status       model.TaskStatus
		body         any
	}{
		{"pause before terminal oracle", "pause", model.TaskStatusSucceeded, task.PauseTaskReq{}},
		{"pause before stale version oracle", "pause", model.TaskStatusRunning, task.PauseTaskReq{ControlVersion: 1}},
		{"pause before forwarding", "pause", model.TaskStatusRunning, task.PauseTaskReq{}},
		{"resume before decision ID oracle", "resume", model.TaskStatusDecisionAnswered, task.ResumeTaskReq{DecisionID: "wrong"}},
		{"resume before actor write", "resume", model.TaskStatusPaused, task.ResumeTaskReq{}},
		{"cancel", "cancel", model.TaskStatusRunning, task.CancelTaskReq{}},
		{"enqueue decision", "decisions", model.TaskStatusRunning, worker.EnqueueDecisionReq{}},
		{"ack", "ack", model.TaskStatusSucceeded, task.AckTaskTerminalReq{Generation: 1}},
		{"interact before running oracle", "interact", model.TaskStatusQueued, client.InteractTaskRequest{Method: "query"}},
		{"interact before forwarding", "interact", model.TaskStatusRunning, client.InteractTaskRequest{Method: "query"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPrincipalHTTPFixture(server.RoleController, principalHome)
			f.snapshot(principalOther, tc.status).PendingDecisionID = "fixture-decision"
			srv := newTestServer(t, f.cfg)
			rec := doJSONRequest(t, srv.PublicHandler(), http.MethodPost, principalTaskPath+"/"+tc.suffix, principalToken, tc.body, nil)
			requirePrincipalResponseRedacted(t, rec)
			requirePrincipalError(t, rec, http.StatusForbidden, "FORBIDDEN_NAMESPACE")
			require.Len(t, f.tasks.gets, 1)
			require.Equal(t, "fixture-task", f.tasks.gets[0].TaskID)
			require.Empty(t, f.registry.lists, "worker lookup must not run")
			f.requireNoWrites(t)
		})
	}
}

func testPrincipalMissingSnapshot(t *testing.T) {
	for _, tc := range []struct {
		suffix                         string
		wildcardStatus, wildcardWrites int
	}{
		{"pause", http.StatusOK, 1},
		{"resume", http.StatusNotFound, 0},
		{"cancel", http.StatusOK, 1},
		{"decisions", http.StatusNotFound, 0},
		{"ack", http.StatusOK, 1},
	} {
		t.Run(tc.suffix, func(t *testing.T) {
			f := newPrincipalHTTPFixture(server.RoleController, principalHome)
			f.cfg.APIToken = testAPIToken
			srv := newTestServer(t, f.cfg)
			path := principalTaskPath + "/" + tc.suffix
			wildcard := doJSONRequest(t, srv.PublicHandler(), http.MethodPost, path, testAPIToken, nil, nil)
			require.Equal(t, tc.wildcardStatus, wildcard.Code, "legacy wildcard keeps existing behavior")
			require.Equal(t, tc.wildcardWrites, f.tasks.writes())
			if tc.wildcardStatus == http.StatusNotFound {
				requirePrincipalError(t, wildcard, http.StatusNotFound, "TASK_NOT_FOUND")
			}
			reads := len(f.tasks.gets)
			scoped := doJSONRequest(t, srv.PublicHandler(), http.MethodPost, path, principalToken, nil, nil)
			requirePrincipalResponseRedacted(t, scoped)
			t.Logf("task lookups before scoped request: %d", reads)
			requirePrincipalError(t, scoped, http.StatusNotFound, "TASK_NOT_FOUND")
			require.Len(t, f.tasks.gets, reads+1)
			require.Equal(t, tc.wildcardWrites, f.tasks.writes(), "scoped request must not write")
			require.Zero(t, f.workers.decisionWrites)
			require.Empty(t, f.workers.pauses)
			require.Empty(t, f.workers.aborts)
		})
	}
}

func TestAuthPrincipalDecisionListFiltersByNamespace(t *testing.T) {
	f := newPrincipalHTTPFixture(server.RoleController, principalHome)
	home := batchSpec(principalHome, "shared-owner").Owner
	other := batchSpec(principalOther, "shared-owner").Owner
	f.decisions.Put(client.Decision{ID: "visible", OwnerRef: home})
	f.decisions.Put(client.Decision{ID: "hidden", OwnerRef: other, Prompt: "foreign private fixture prompt"})
	f.decisions.Put(client.Decision{ID: "unscoped"})
	srv := newTestServer(t, f.cfg)
	for _, tc := range []struct {
		name, query string
		forbidden   bool
	}{
		{"implicit filter", "", false},
		{"explicit permitted filter", "?owner_namespace=" + principalHome, false},
		{"explicit forbidden filter", "?owner_namespace=" + principalOther, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := f.decisions.lists
			rec := doJSONRequest(t, srv.PublicHandler(), http.MethodGet, principalDecisionPath+tc.query, principalToken, nil, nil)
			requirePrincipalResponseRedacted(t, rec)
			require.LessOrEqual(t, f.decisions.lists-before, 1, "one request must not duplicate decision store reads")
			if tc.forbidden {
				requirePrincipalError(t, rec, http.StatusForbidden, "FORBIDDEN_NAMESPACE")
			} else {
				require.Equal(t, http.StatusOK, rec.Code)
				require.Equal(t, before+1, f.decisions.lists)
				out := decodeResponse[client.ListDecisionsResponse](t, rec)
				require.Len(t, out.Decisions, 1)
				require.Equal(t, "visible", out.Decisions[0].ID)
				require.Equal(t, home, out.Decisions[0].OwnerRef)
			}
			require.NotContains(t, rec.Body.String(), "foreign private fixture prompt")
			f.requireNoWrites(t)
		})
	}
}

func TestAuthPrincipalDecisionCreateNamespace(t *testing.T) {
	home := batchSpec(principalHome, "fixture-owner").Owner
	other := batchSpec(principalOther, "fixture-owner").Owner
	for _, tc := range []struct {
		name, taskNS, code string
		owner              model.OwnerRef
		existing, both     bool
		status             int
	}{
		{"unlinked foreign before duplicate check", "", "FORBIDDEN_NAMESPACE", other, true, false, http.StatusForbidden},
		{"unlinked empty before owner validation", "", "FORBIDDEN_NAMESPACE", model.OwnerRef{}, false, false, http.StatusForbidden},
		{"linked foreign before duplicate check despite complete metadata", principalOther, "FORBIDDEN_NAMESPACE", home, true, false, http.StatusForbidden},
		{"linked request claims forbidden namespace", principalHome, "FORBIDDEN_NAMESPACE", other, false, false, http.StatusForbidden},
		{"linked namespaces disagree but both are allowed", principalOther, "DECISION_CONFLICT", home, false, true, http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			namespaces := []string{principalHome}
			if tc.both {
				namespaces = append(namespaces, principalOther)
			}
			f := newPrincipalHTTPFixture(server.RoleController, namespaces...)
			req := client.CreateDecisionRequest{ID: "fixture-decision", OwnerRef: tc.owner, Prompt: "test decision"}
			if tc.taskNS != "" {
				req.TaskID, req.Generation = "fixture-task", 1
				f.snapshot(tc.taskNS, model.TaskStatusRunning)
			}
			if tc.existing {
				f.decisions.Put(client.Decision{ID: req.ID, OwnerRef: other})
			}
			srv := newTestServer(t, f.cfg)
			rec := doJSONRequest(t, srv.PublicHandler(), http.MethodPost, principalDecisionPath, principalToken, req, nil)
			requirePrincipalResponseRedacted(t, rec)
			requirePrincipalError(t, rec, tc.status, tc.code)
			require.Zero(t, f.decisions.gets, "denied request must not probe decision IDs")
			if tc.taskNS == "" {
				require.Empty(t, f.tasks.gets)
			} else {
				require.Equal(t, []task.GetTaskReq{{TaskID: req.TaskID, Generation: req.Generation}}, f.tasks.gets)
			}
			f.requireNoWrites(t)
		})
	}
}

func TestAuthPrincipalDecisionAnswerNamespace(t *testing.T) {
	home := batchSpec(principalHome, "fixture-owner").Owner
	other := batchSpec(principalOther, "fixture-owner").Owner
	pending := client.Decision{ID: "fixture-decision", OwnerRef: home, Generation: 1}
	foreign := client.Decision{ID: pending.ID, OwnerRef: other, Status: server.DecisionStatusAnswered, Answer: json.RawMessage(`true`)}
	for _, tc := range []struct {
		name, code, taskNS string
		existing           *client.Decision
		requestedOwner     *model.OwnerRef
		both               bool
		status             int
	}{
		{"foreign answered decision before idempotent replay", "FORBIDDEN_NAMESPACE", "", &foreign, nil, false, http.StatusForbidden},
		{"foreign answered decision before owner conflict", "FORBIDDEN_NAMESPACE", "", &foreign, &home, false, http.StatusForbidden},
		{"in-scope decision with forbidden requested owner", "FORBIDDEN_NAMESPACE", "", &pending, &other, false, http.StatusForbidden},
		{"in-scope unlinked decision with forbidden task", "FORBIDDEN_NAMESPACE", principalOther, &pending, nil, false, http.StatusForbidden},
		{"in-scope unlinked decision with task in a different allowed namespace", "DECISION_CONFLICT", principalOther, &pending, nil, true, http.StatusConflict},
		{"new decision and task owner disagree", "DECISION_CONFLICT", principalOther, nil, &home, true, http.StatusConflict},
		{"new unlinked decision missing owner", "FORBIDDEN_NAMESPACE", "", nil, nil, false, http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			namespaces := []string{principalHome}
			if tc.both {
				namespaces = append(namespaces, principalOther)
			}
			f := newPrincipalHTTPFixture(server.RoleController, namespaces...)
			if tc.existing != nil {
				f.decisions.Put(*tc.existing)
			}
			req := client.AnswerDecisionRequest{OwnerRef: tc.requestedOwner, Answer: json.RawMessage(`true`)}
			if tc.taskNS != "" {
				req.TaskID = " fixture-task "
				if tc.existing == nil {
					req.Generation = 1
				}
				f.snapshot(tc.taskNS, model.TaskStatusWaitingHuman)
			}
			srv := newTestServer(t, f.cfg)
			rec := doJSONRequest(t, srv.PublicHandler(), http.MethodPost, principalDecisionPath+"/"+pending.ID+"/answer", principalToken, req, nil)
			requirePrincipalResponseRedacted(t, rec)
			requirePrincipalError(t, rec, tc.status, tc.code)
			require.Equal(t, 1, f.decisions.gets)
			if tc.taskNS == "" {
				require.Empty(t, f.tasks.gets)
			} else {
				require.Equal(t, []task.GetTaskReq{{TaskID: "fixture-task", Generation: 1}}, f.tasks.gets)
			}
			f.requireNoWrites(t)
		})
	}
}

func TestAuthPrincipalWebSocketHandshakeFailsClosed(t *testing.T) {
	srv := newTestServer(t, server.Config{DevMode: true, AuthPrincipals: []server.AuthPrincipal{principalFixture(server.RoleController, principalHome)}})
	for _, tc := range []struct {
		name, bearer, protocol, code string
		status                       int
	}{
		{"missing token", "", server.WebSocketSubprotocol, "UNAUTHORIZED", http.StatusUnauthorized},
		{"invalid token", "unregistered-fixture", server.WebSocketSubprotocol, "UNAUTHORIZED", http.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			headers := map[string]string{
				"Connection": "Upgrade", "Upgrade": "websocket", "Sec-WebSocket-Version": "13",
				"Sec-WebSocket-Key":      base64.StdEncoding.EncodeToString([]byte("fixture-ws-key00")),
				"Sec-WebSocket-Protocol": tc.protocol,
			}
			rec := doJSONRequest(t, srv.PublicHandler(), http.MethodGet, "/api/v1/ws", tc.bearer, nil, headers)
			requirePrincipalResponseRedacted(t, rec)
			requirePrincipalError(t, rec, tc.status, tc.code)
			require.Empty(t, rec.Header().Get("Sec-WebSocket-Protocol"))
		})
	}
}

func TestAuthPrincipalWebSocketScopedUpgrades(t *testing.T) {
	srv := newTestServer(t, server.Config{DevMode: true, AuthPrincipals: []server.AuthPrincipal{principalFixture(server.RoleController, principalHome)}})
	loopback := httptest.NewServer(srv.PublicHandler())
	defer loopback.Close()
	bearerProtocol := server.WebSocketBearerPrefix + base64.RawURLEncoding.EncodeToString([]byte(principalToken))
	for _, tc := range []struct {
		name string
		opts websocket.DialOptions
	}{
		{"authorization header", websocket.DialOptions{
			HTTPHeader:   http.Header{"Authorization": {"Bearer " + principalToken}},
			Subprotocols: []string{server.WebSocketSubprotocol},
		}},
		{"bearer subprotocol", websocket.DialOptions{Subprotocols: []string{bearerProtocol, server.WebSocketSubprotocol}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			conn, resp, err := websocket.Dial(ctx, wsEndpoint(loopback), &tc.opts)
			if conn != nil {
				defer func() { _ = conn.CloseNow() }()
			}
			if err != nil {
				require.False(t, strings.Contains(err.Error(), bearerProtocol) || strings.Contains(err.Error(), principalToken), "upgrade error exposed a token")
			} else {
				require.NotNil(t, resp)
			}
			require.NoError(t, err)
			require.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)
			require.Equal(t, []string{server.WebSocketSubprotocol}, resp.Header.Values("Sec-WebSocket-Protocol"))
			require.Equal(t, server.WebSocketSubprotocol, conn.Subprotocol())
		})
	}
}

func requirePrincipalResponseRedacted(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	for _, token := range []string{principalToken, principalSecondToken, testAPIToken} {
		require.False(t, strings.Contains(rec.Body.String(), token), "HTTP response exposed a token")
	}
}

func TestAuthPrincipalPresignRequiresBearer(t *testing.T) {
	f := newPrincipalHTTPFixture(server.RoleReadOnly, principalHome)
	store := &fakePresigningStore{expires: batchClock()}
	f.cfg.BlobStore = store
	srv := newTestServer(t, f.cfg)
	req := client.PresignBlobRequest{Key: fmt.Sprintf("ns/%s/fixture/data", principalHome), Method: http.MethodGet, SHA256: sha256Hex([]byte("data")), SizeBytes: 4}
	for _, tc := range []struct {
		name, bearer string
		valid        bool
	}{
		{"missing", "", false},
		{"unregistered", "unregistered-fixture", false},
		{"configured", principalToken, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store.getCalls, store.headCalls, store.putCalls = nil, nil, nil
			rec := doJSONRequest(t, srv.PublicHandler(), http.MethodPost, "/api/v1/blobs/presign", tc.bearer, req, nil)
			requirePrincipalResponseRedacted(t, rec)
			require.Empty(t, store.headCalls)
			require.Empty(t, store.putCalls)
			if !tc.valid {
				requirePrincipalError(t, rec, http.StatusUnauthorized, "UNAUTHORIZED")
				require.Empty(t, store.getCalls)
				return
			}
			require.Equal(t, http.StatusOK, rec.Code)
			require.Equal(t, http.MethodGet, decodeResponse[client.PresignBlobResponse](t, rec).Method)
			require.Len(t, store.getCalls, 1)
			require.Equal(t, req.Key, store.getCalls[0].key)
		})
	}
}

func TestAuthPrincipalWebSocketWildcardUpgrades(t *testing.T) {
	srv := newTestServer(t, server.Config{DevMode: true, AuthPrincipals: []server.AuthPrincipal{principalFixture(server.RoleAdmin, "*")}})
	loopback := httptest.NewServer(srv.PublicHandler())
	defer loopback.Close()
	bearerProtocol := server.WebSocketBearerPrefix + base64.RawURLEncoding.EncodeToString([]byte(principalToken))
	for _, tc := range []struct {
		name string
		opts websocket.DialOptions
	}{
		{"authorization header", websocket.DialOptions{
			HTTPHeader:   http.Header{"Authorization": {"Bearer " + principalToken}},
			Subprotocols: []string{server.WebSocketSubprotocol},
		}},
		{"bearer subprotocol", websocket.DialOptions{Subprotocols: []string{bearerProtocol, server.WebSocketSubprotocol}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			conn, resp, err := websocket.Dial(ctx, wsEndpoint(loopback), &tc.opts)
			if conn != nil {
				defer func() { _ = conn.CloseNow() }()
			}
			if err != nil {
				require.False(t, strings.Contains(err.Error(), bearerProtocol) || strings.Contains(err.Error(), principalToken), "upgrade error exposed a token")
			} else {
				require.NotNil(t, resp)
			}
			require.NoError(t, err)
			require.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)
			require.Equal(t, []string{server.WebSocketSubprotocol}, resp.Header.Values("Sec-WebSocket-Protocol"))
			require.Equal(t, server.WebSocketSubprotocol, conn.Subprotocol())
		})
	}
}

func testPrincipalResumeReplayNamespace(t *testing.T) {
	f := newPrincipalHTTPFixture(server.RoleController, principalHome)
	f.cfg.APIToken = testAPIToken
	snap := f.snapshot(principalOther, model.TaskStatusQueued)
	snap.Generation, snap.Attempt = 7, 2
	req := task.ResumeTaskReq{Generation: 7, ControlVersion: snap.ControlVersion}
	srv := newTestServer(t, f.cfg)
	path := principalTaskPath + "/resume"
	legacy := doJSONRequest(t, srv.PublicHandler(), http.MethodPost, path, testAPIToken, req, nil)
	require.Equal(t, http.StatusOK, legacy.Code, "same request qualifies as a replay for a wildcard caller")
	require.True(t, decodeResponse[task.ResumeTaskResp](t, legacy).Accepted)
	f.requireNoWrites(t)
	f.tasks.gets = nil

	rec := doJSONRequest(t, srv.PublicHandler(), http.MethodPost, path, principalToken, req, nil)
	requirePrincipalResponseRedacted(t, rec)
	requirePrincipalError(t, rec, http.StatusForbidden, "FORBIDDEN_NAMESPACE")
	require.Equal(t, []task.GetTaskReq{{TaskID: snap.Spec.TaskID, Generation: 7}}, f.tasks.gets)
	f.requireNoWrites(t)
}

func testPrincipalAckLookupError(t *testing.T) {
	f := newPrincipalHTTPFixture(server.RoleController, principalHome)
	f.tasks.getFn = func(context.Context, *task.GetTaskReq) (*task.GetTaskResp, error) {
		return nil, errors.New("task lookup failed")
	}
	srv := newTestServer(t, f.cfg)
	req := task.AckTaskTerminalReq{Generation: 7}
	rec := doJSONRequest(t, srv.PublicHandler(), http.MethodPost, principalTaskPath+"/ack", principalToken, req, nil)
	requirePrincipalResponseRedacted(t, rec)
	requirePrincipalError(t, rec, http.StatusBadGateway, "TASK_SERVICE_ERROR")
	require.Equal(t, []task.GetTaskReq{{TaskID: "fixture-task", Generation: 7}}, f.tasks.gets)
	f.requireNoWrites(t)
}

func testPrincipalBatchSuccess(t *testing.T) {
	f := newPrincipalHTTPFixture(server.RoleController, principalHome)
	f.cfg.DepGate = &batchGate{trace: f.trace,
		registerHook: func(context.Context, *depgate.RegisterBatchReq) (*depgate.RegisterBatchResp, error) {
			return &depgate.RegisterBatchResp{Accepted: true}, nil
		},
	}
	specs := []model.TaskSpec{batchSpec(principalHome, "first-batch-task"), batchSpec(principalHome, "second-batch-task")}
	srv := newTestServer(t, f.cfg)
	rec := doJSONRequest(t, srv.PublicHandler(), http.MethodPost, batchPath, principalToken, client.SubmitTasksRequest{Tasks: specs}, nil)
	requirePrincipalResponseRedacted(t, rec)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, []string{principalHome}, f.trace.ids("register"))
	require.Len(t, f.tasks.submits, 2)
	results := decodeResponse[client.SubmitTasksResponse](t, rec).Tasks
	require.Len(t, results, 2)
	for i, spec := range specs {
		require.Equal(t, spec.TaskID, f.tasks.submits[i].Spec.TaskID)
		require.Equal(t, spec.Owner, f.tasks.submits[i].Spec.Owner)
		require.Equal(t, spec.TaskID, results[i].TaskID)
		require.True(t, results[i].Accepted)
	}
}

func testPrincipalInteractSuccess(t *testing.T) {
	f := newPrincipalHTTPFixture(server.RoleController, principalHome)
	snap := f.snapshot(principalHome, model.TaskStatusRunning)
	f.workers.invoke = func(context.Context, *worker.InteractTaskReq, func(executor.InteractEvent) error) (*worker.InteractTaskResp, error) {
		return &worker.InteractTaskResp{InteractionID: "fixture-interaction"}, nil
	}
	srv := newTestServer(t, f.cfg)
	req := client.InteractTaskRequest{Method: "query", Generation: snap.Generation}
	rec := doJSONRequest(t, srv.PublicHandler(), http.MethodPost, principalTaskPath+"/interact", principalToken, req, nil)
	requirePrincipalResponseRedacted(t, rec)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "fixture-interaction", decodeResponse[client.InteractTaskResponse](t, rec).InteractionID)
	require.Equal(t, 1, f.workers.calls)
	require.Equal(t, snap.AppID, f.workers.appID)
	require.Equal(t, snap.Spec.TaskID, f.workers.request.TaskID)
	require.Equal(t, snap.Generation, f.workers.request.Generation)
}

func testPrincipalAckSuccess(t *testing.T) {
	f := newPrincipalHTTPFixture(server.RoleController, principalHome)
	snap := f.snapshot(principalHome, model.TaskStatusSucceeded)
	snap.Generation = 7
	srv := newTestServer(t, f.cfg)
	req := task.AckTaskTerminalReq{Generation: 7}
	rec := doJSONRequest(t, srv.PublicHandler(), http.MethodPost, principalTaskPath+"/ack", principalToken, req, nil)
	requirePrincipalResponseRedacted(t, rec)
	require.Equal(t, http.StatusOK, rec.Code)
	require.True(t, decodeResponse[task.AckTaskTerminalResp](t, rec).Accepted)
	require.Equal(t, []task.GetTaskReq{{TaskID: snap.Spec.TaskID, Generation: 7}}, f.tasks.gets)
	require.Len(t, f.tasks.acks, 1)
	require.Equal(t, snap.Spec.TaskID, f.tasks.acks[0].TaskID)
	require.Equal(t, uint64(7), f.tasks.acks[0].Generation)
}

func TestAuthPrincipalDecisionAnswerStoredLinkReplay(t *testing.T) {
	f := newPrincipalHTTPFixture(server.RoleController, principalHome)
	snap := f.snapshot(principalHome, model.TaskStatusDecisionAnswered)
	snap.Generation = 7
	stored := client.Decision{ID: "fixture-decision", TaskID: snap.Spec.TaskID, Generation: 7, OwnerRef: snap.Spec.Owner,
		Status: server.DecisionStatusAnswered, Answer: json.RawMessage(`true`)}
	f.decisions.Put(stored)
	srv := newTestServer(t, f.cfg)
	rec := doJSONRequest(t, srv.PublicHandler(), http.MethodPost, principalDecisionPath+"/"+stored.ID+"/answer", principalToken,
		client.AnswerDecisionRequest{Answer: stored.Answer}, nil)
	requirePrincipalResponseRedacted(t, rec)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, []task.GetTaskReq{{TaskID: stored.TaskID, Generation: 7}}, f.tasks.gets)
	resp := decodeResponse[client.AnswerDecisionResponse](t, rec)
	require.True(t, resp.Accepted)
	require.Equal(t, stored.ID, resp.Decision.ID)
	require.JSONEq(t, string(stored.Answer), string(resp.Decision.Answer))
	f.requireNoWrites(t)
}

func TestAuthPrincipalDecisionAnswerPersistsTaskOwner(t *testing.T) {
	f := newPrincipalHTTPFixture(server.RoleController, principalHome)
	snap := f.snapshot(principalHome, model.TaskStatusWaitingHuman)
	snap.Generation, snap.PendingDecisionID = 7, "fixture-decision"
	snap.Spec.Owner.SubID = "fixture-subowner"
	srv := newTestServer(t, f.cfg)
	req := client.AnswerDecisionRequest{TaskID: snap.Spec.TaskID, Generation: 7, Answer: json.RawMessage(`true`)}
	path := principalDecisionPath + "/" + snap.PendingDecisionID + "/answer"
	rec := doJSONRequest(t, srv.PublicHandler(), http.MethodPost, path, principalToken, req, nil)
	list := doJSONRequest(t, srv.PublicHandler(), http.MethodGet, principalDecisionPath, principalToken, nil, nil)
	requirePrincipalResponseRedacted(t, rec)
	requirePrincipalResponseRedacted(t, list)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, []task.GetTaskReq{{TaskID: req.TaskID, Generation: 7}}, f.tasks.gets)
	require.Len(t, f.tasks.decisions, 1)
	require.Equal(t, snap.PendingDecisionID, f.tasks.decisions[0].DecisionID)
	require.Equal(t, req.TaskID, f.tasks.decisions[0].TaskID)
	require.Equal(t, req.Generation, f.tasks.decisions[0].Generation)
	require.JSONEq(t, string(req.Answer), string(f.tasks.decisions[0].Answer))
	require.Equal(t, 1, f.decisions.saves)
	saved, found, err := f.decisions.MemoryDecisionStore.Get(t.Context(), snap.PendingDecisionID)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, snap.Spec.Owner, saved.OwnerRef)
	require.Equal(t, server.DecisionStatusAnswered, saved.Status)
	require.Equal(t, http.StatusOK, list.Code)
	require.Equal(t, []client.Decision{saved}, decodeResponse[client.ListDecisionsResponse](t, list).Decisions)
}

func TestAuthPrincipalDecisionLinkedLookupFailures(t *testing.T) {
	const taskID, generation, decisionID = "fixture-task", 7, "fixture-decision"
	owner := batchSpec(principalHome, "fixture-owner").Owner
	for _, endpoint := range []struct {
		name, path string
		body       any
		storeGets  int
	}{
		{"create", principalDecisionPath, client.CreateDecisionRequest{ID: decisionID, TaskID: taskID, Generation: generation, OwnerRef: owner, Prompt: "fixture prompt"}, 0},
		{"answer", principalDecisionPath + "/" + decisionID + "/answer", client.AnswerDecisionRequest{TaskID: taskID, Generation: generation, OwnerRef: &owner, Answer: json.RawMessage(`true`)}, 1},
	} {
		for _, tc := range []struct {
			name, code string
			status     int
			get        func(context.Context, *task.GetTaskReq) (*task.GetTaskResp, error)
		}{
			{"no task service", "TASK_SERVICE_UNAVAILABLE", http.StatusServiceUnavailable, nil},
			{"RPC error", "TASK_SERVICE_ERROR", http.StatusBadGateway, func(context.Context, *task.GetTaskReq) (*task.GetTaskResp, error) {
				return nil, errors.New("task lookup failed")
			}},
			{"missing generation", "TASK_NOT_FOUND", http.StatusNotFound, func(context.Context, *task.GetTaskReq) (*task.GetTaskResp, error) {
				return &task.GetTaskResp{Found: false}, nil
			}},
		} {
			t.Run(endpoint.name+"/"+tc.name, func(t *testing.T) {
				f := newPrincipalHTTPFixture(server.RoleController, principalHome)
				if tc.get == nil {
					f.cfg.Tasks = nil
				} else {
					f.tasks.getFn = tc.get
				}
				srv := newTestServer(t, f.cfg)
				rec := doJSONRequest(t, srv.PublicHandler(), http.MethodPost, endpoint.path, principalToken, endpoint.body, nil)
				requirePrincipalResponseRedacted(t, rec)
				requirePrincipalError(t, rec, tc.status, tc.code)
				require.Equal(t, endpoint.storeGets, f.decisions.gets)
				if tc.get == nil {
					require.Empty(t, f.tasks.gets)
				} else {
					require.Equal(t, []task.GetTaskReq{{TaskID: taskID, Generation: generation}}, f.tasks.gets)
				}
				f.requireNoWrites(t)
			})
		}
	}
}

func TestAuthPrincipalDecisionCreateForeignDuplicate(t *testing.T) {
	home := batchSpec(principalHome, "fixture-owner").Owner
	other := batchSpec(principalOther, "fixture-owner").Owner
	for _, tc := range []struct {
		name, taskID string
		linked       bool
	}{
		{"unlinked foreign duplicate", "", false},
		{"linked foreign duplicate", "fixture-task", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPrincipalHTTPFixture(server.RoleController, principalHome)
			stored := f.decisions.Put(client.Decision{ID: "fixture-decision", OwnerRef: other, Prompt: "foreign private fixture prompt"})
			req := client.CreateDecisionRequest{ID: stored.ID, OwnerRef: home, Prompt: "tenant-a decision"}
			if tc.linked {
				req.TaskID, req.Generation = tc.taskID, 1
				f.snapshot(principalHome, model.TaskStatusRunning)
			}
			srv := newTestServer(t, f.cfg)
			rec := doJSONRequest(t, srv.PublicHandler(), http.MethodPost, principalDecisionPath, principalToken, req, nil)
			requirePrincipalResponseRedacted(t, rec)
			requirePrincipalError(t, rec, http.StatusForbidden, "FORBIDDEN_NAMESPACE")
			require.NotContains(t, rec.Body.String(), "foreign private fixture prompt")
			require.Equal(t, 1, f.decisions.gets)
			require.Empty(t, f.tasks.waits, "foreign duplicate must not park the task")
			require.Zero(t, f.decisions.saves, "foreign duplicate must not overwrite the stored record")
			current, found, err := f.decisions.MemoryDecisionStore.Get(t.Context(), stored.ID)
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, stored, current)
		})
	}
	t.Run("in-tenant duplicate still conflicts", func(t *testing.T) {
		f := newPrincipalHTTPFixture(server.RoleController, principalHome)
		stored := f.decisions.Put(client.Decision{ID: "fixture-decision", OwnerRef: home, Prompt: "home decision"})
		srv := newTestServer(t, f.cfg)
		req := client.CreateDecisionRequest{ID: stored.ID, OwnerRef: home, Prompt: "duplicate"}
		rec := doJSONRequest(t, srv.PublicHandler(), http.MethodPost, principalDecisionPath, principalToken, req, nil)
		requirePrincipalResponseRedacted(t, rec)
		requirePrincipalError(t, rec, http.StatusConflict, "DECISION_ALREADY_EXISTS")
		require.Empty(t, f.tasks.waits)
		require.Zero(t, f.decisions.saves)
		current, found, err := f.decisions.MemoryDecisionStore.Get(t.Context(), stored.ID)
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, stored, current)
	})
}

type principalDecisionRaceFixture struct {
	f       *principalHTTPFixture
	srv     *server.Server
	entered chan struct{}
	release chan struct{}
}

func newPrincipalDecisionRaceFixture(t *testing.T) *principalDecisionRaceFixture {
	t.Helper()
	f := newPrincipalHTTPFixture(server.RoleController, principalHome)
	f.cfg.AuthPrincipals = append(f.cfg.AuthPrincipals, server.AuthPrincipal{
		ID: "fixture-principal-b", Token: principalSecondToken, Role: server.RoleController, Namespaces: []string{principalOther},
	})
	f.snapshot(principalHome, model.TaskStatusRunning)
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	f.tasks.waitFn = func(context.Context, *task.WaitHumanReq) (*task.WaitHumanResp, error) {
		once.Do(func() { close(entered) })
		<-release
		return &task.WaitHumanResp{Accepted: true, Status: model.TaskStatusWaitingHuman}, nil
	}
	return &principalDecisionRaceFixture{f: f, srv: newTestServer(t, f.cfg), entered: entered, release: release}
}

func startPrincipalRequest(handler http.Handler, method, path, token string, body []byte) <-chan *httptest.ResponseRecorder {
	ch := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		var reader io.Reader
		if body != nil {
			reader = bytes.NewReader(body)
		}
		req := httptest.NewRequest(method, path, reader)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		ch <- rec
	}()
	return ch
}

func principalDecisionRaceWrites(f *principalTaskSpy) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.decisions)
}

func principalDecisionRaceWaits(f *principalTaskSpy) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.waits)
}

func TestAuthPrincipalDecisionOwnerWriteRace(t *testing.T) {
	home := batchSpec(principalHome, "fixture-owner").Owner
	other := batchSpec(principalOther, "fixture-owner").Owner
	t.Run("overlapping create/create", func(t *testing.T) {
		rf := newPrincipalDecisionRaceFixture(t)
		createA, err := json.Marshal(client.CreateDecisionRequest{
			ID: "fixture-decision", TaskID: "fixture-task", Generation: 1, OwnerRef: home, Prompt: "tenant-a winner",
		})
		require.NoError(t, err)
		createB, err := json.Marshal(client.CreateDecisionRequest{ID: "fixture-decision", OwnerRef: other, Prompt: "tenant-b loser"})
		require.NoError(t, err)
		resA := startPrincipalRequest(rf.srv.PublicHandler(), http.MethodPost, principalDecisionPath, principalToken, createA)
		<-rf.entered
		resB := startPrincipalRequest(rf.srv.PublicHandler(), http.MethodPost, principalDecisionPath, principalSecondToken, createB)
		time.Sleep(50 * time.Millisecond)
		require.Equal(t, 1, rf.f.decisions.gets, "losing create must wait for the owner check-and-write guard")
		require.Zero(t, rf.f.decisions.saves)
		require.Equal(t, 1, principalDecisionRaceWaits(rf.f.tasks))
		close(rf.release)
		recA, recB := <-resA, <-resB
		requirePrincipalResponseRedacted(t, recA)
		requirePrincipalResponseRedacted(t, recB)
		require.Equal(t, http.StatusOK, recA.Code)
		requirePrincipalError(t, recB, http.StatusForbidden, "FORBIDDEN_NAMESPACE")
		require.Equal(t, 1, principalDecisionRaceWaits(rf.f.tasks), "losing create must not park a task")
		require.Equal(t, 1, rf.f.decisions.saves, "only the winner may save")
		stored, found, err := rf.f.decisions.MemoryDecisionStore.Get(t.Context(), "fixture-decision")
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, home, stored.OwnerRef)
		require.Equal(t, "tenant-a winner", stored.Prompt)
		require.Equal(t, server.DecisionStatusPending, stored.Status)
	})
	t.Run("overlapping create/answer", func(t *testing.T) {
		rf := newPrincipalDecisionRaceFixture(t)
		createA, err := json.Marshal(client.CreateDecisionRequest{
			ID: "fixture-decision", TaskID: "fixture-task", Generation: 1, OwnerRef: home, Prompt: "tenant-a winner",
		})
		require.NoError(t, err)
		answerB, err := json.Marshal(client.AnswerDecisionRequest{OwnerRef: &other, Answer: json.RawMessage(`true`)})
		require.NoError(t, err)
		resA := startPrincipalRequest(rf.srv.PublicHandler(), http.MethodPost, principalDecisionPath, principalToken, createA)
		<-rf.entered
		resB := startPrincipalRequest(rf.srv.PublicHandler(), http.MethodPost, principalDecisionPath+"/fixture-decision/answer", principalSecondToken, answerB)
		time.Sleep(50 * time.Millisecond)
		require.Equal(t, 1, rf.f.decisions.gets, "losing answer must wait for the owner check-and-write guard")
		require.Zero(t, rf.f.decisions.saves)
		require.Zero(t, principalDecisionRaceWrites(rf.f.tasks))
		close(rf.release)
		recA, recB := <-resA, <-resB
		requirePrincipalResponseRedacted(t, recA)
		requirePrincipalResponseRedacted(t, recB)
		require.Equal(t, http.StatusOK, recA.Code)
		requirePrincipalError(t, recB, http.StatusForbidden, "FORBIDDEN_NAMESPACE")
		require.Zero(t, principalDecisionRaceWrites(rf.f.tasks), "losing answer must not submit a decision")
		require.Equal(t, 1, rf.f.decisions.saves, "only the winner may save")
		stored, found, err := rf.f.decisions.MemoryDecisionStore.Get(t.Context(), "fixture-decision")
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, home, stored.OwnerRef)
		require.Equal(t, server.DecisionStatusPending, stored.Status)
	})
	t.Run("answer wins then create loses", func(t *testing.T) {
		f := newPrincipalHTTPFixture(server.RoleController, principalHome)
		f.cfg.AuthPrincipals = append(f.cfg.AuthPrincipals, server.AuthPrincipal{
			ID: "fixture-principal-b", Token: principalSecondToken, Role: server.RoleController, Namespaces: []string{principalOther},
		})
		f.snapshot(principalHome, model.TaskStatusRunning)
		srv := newTestServer(t, f.cfg)
		recB := doJSONRequest(t, srv.PublicHandler(), http.MethodPost, principalDecisionPath+"/fixture-decision/answer",
			principalSecondToken, client.AnswerDecisionRequest{OwnerRef: &other, Answer: json.RawMessage(`true`)}, nil)
		requirePrincipalResponseRedacted(t, recB)
		require.Equal(t, http.StatusOK, recB.Code)
		storedB, found, err := f.decisions.MemoryDecisionStore.Get(t.Context(), "fixture-decision")
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, other, storedB.OwnerRef)
		require.Equal(t, server.DecisionStatusAnswered, storedB.Status)
		savesBefore := f.decisions.saves
		recA := doJSONRequest(t, srv.PublicHandler(), http.MethodPost, principalDecisionPath, principalToken,
			client.CreateDecisionRequest{ID: "fixture-decision", TaskID: "fixture-task", Generation: 1, OwnerRef: home, Prompt: "tenant-a loser"}, nil)
		requirePrincipalResponseRedacted(t, recA)
		requirePrincipalError(t, recA, http.StatusForbidden, "FORBIDDEN_NAMESPACE")
		require.Equal(t, savesBefore, f.decisions.saves, "losing create must not save")
		require.Empty(t, f.tasks.waits, "losing create must not park the task")
		storedAfter, found, err := f.decisions.MemoryDecisionStore.Get(t.Context(), "fixture-decision")
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, storedB, storedAfter)
	})
}

type decisionResponseBarrier struct {
	header      http.Header
	body        bytes.Buffer
	status      int
	entered     chan struct{}
	release     chan struct{}
	enteredOnce sync.Once
	releaseOnce sync.Once
}

func newDecisionResponseBarrier() *decisionResponseBarrier {
	return &decisionResponseBarrier{
		header:  make(http.Header),
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (w *decisionResponseBarrier) Header() http.Header {
	return w.header
}

func (w *decisionResponseBarrier) WriteHeader(status int) {
	w.status = status
}

func (w *decisionResponseBarrier) Write(p []byte) (int, error) {
	w.enteredOnce.Do(func() { close(w.entered) })
	<-w.release
	return w.body.Write(p)
}

func (w *decisionResponseBarrier) unblock() {
	w.releaseOnce.Do(func() { close(w.release) })
}

type decisionResponseBoundaryCase struct {
	path            string
	body            []byte
	wantStatus      string
	probePath       string
	probeBody       []byte
	wantProbeStatus int
}

func exerciseDecisionResponseBoundary(
	t *testing.T,
	handler http.Handler,
	store *server.MemoryDecisionStore,
	tc decisionResponseBoundaryCase,
) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, tc.path, bytes.NewReader(tc.body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+principalToken)
	writer := newDecisionResponseBarrier()
	done := make(chan struct{})
	go func() {
		defer close(done)
		handler.ServeHTTP(writer, req)
	}()
	defer func() {
		writer.unblock()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
	}()
	select {
	case <-writer.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("decision handler did not reach the response write boundary")
	}
	current, found, err := store.Get(t.Context(), "fixture-decision")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, tc.wantStatus, current.Status)
	probe := startPrincipalRequest(handler, http.MethodPost, tc.probePath, principalToken, tc.probeBody)
	select {
	case rec := <-probe:
		require.Equal(t, tc.wantProbeStatus, rec.Code)
	case <-time.After(2 * time.Second):
		writer.unblock()
		t.Fatal("decision ownership guard remained held at the response write boundary")
	}
	writer.unblock()
	<-done
	require.Equal(t, http.StatusOK, writer.status)
}

func TestAuthPrincipalDecisionResponseReleasesOwnershipGuard(t *testing.T) {
	f := newPrincipalHTTPFixture(server.RoleController, principalHome)
	store := server.NewMemoryDecisionStore(batchClock)
	f.cfg.Decisions = store
	handler := newTestServer(t, f.cfg).PublicHandler()
	owner := batchSpec(principalHome, "fixture-owner").Owner
	createBody, err := json.Marshal(client.CreateDecisionRequest{
		ID: "fixture-decision", OwnerRef: owner, Prompt: "Pick a value",
	})
	require.NoError(t, err)
	answerBody, err := json.Marshal(client.AnswerDecisionRequest{Answer: json.RawMessage(`true`)})
	require.NoError(t, err)
	answerPath := principalDecisionPath + "/fixture-decision/answer"
	for _, tc := range []decisionResponseBoundaryCase{
		{
			path: principalDecisionPath, body: createBody, wantStatus: server.DecisionStatusPending,
			probePath: principalDecisionPath, probeBody: createBody, wantProbeStatus: http.StatusConflict,
		},
		{
			path: answerPath, body: answerBody, wantStatus: server.DecisionStatusAnswered,
			probePath: answerPath, probeBody: answerBody, wantProbeStatus: http.StatusOK,
		},
		{
			path: answerPath, body: answerBody, wantStatus: server.DecisionStatusAnswered,
			probePath: answerPath, probeBody: answerBody, wantProbeStatus: http.StatusOK,
		},
	} {
		exerciseDecisionResponseBoundary(t, handler, store, tc)
	}
}

type principalLatchRegistrySpy struct {
	*fakeRegistryClient
	mu    sync.Mutex
	calls []registry.SetAutoResumeBlockedReq
}

func (s *principalLatchRegistrySpy) SetAutoResumeBlocked(_ context.Context, req *registry.SetAutoResumeBlockedReq) (*registry.SetAutoResumeBlockedResp, error) {
	s.mu.Lock()
	s.calls = append(s.calls, *req)
	s.mu.Unlock()
	return &registry.SetAutoResumeBlockedResp{Blocked: req.Blocked}, nil
}

func (s *principalLatchRegistrySpy) writeCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.calls)
}

func TestAuthPrincipalGlobalControlRequiresWildcardAdmin(t *testing.T) {
	const (
		scopedAdminToken   = "fixture-scoped-admin-291a"
		wildcardAdminToken = "fixture-wildcard-admin-291a"
	)
	spy := &principalLatchRegistrySpy{fakeRegistryClient: &fakeRegistryClient{}}
	srv := newTestServer(t, server.Config{
		AuthPrincipals: []server.AuthPrincipal{
			{ID: "wildcard-reader", Token: principalToken, Role: server.RoleReadOnly, Namespaces: []string{"*"}},
			{ID: "scoped-controller", Token: principalSecondToken, Role: server.RoleController, Namespaces: []string{principalHome}},
			{ID: "scoped-admin", Token: scopedAdminToken, Role: server.RoleAdmin, Namespaces: []string{principalHome}},
			{ID: "wildcard-admin", Token: wildcardAdminToken, Role: server.RoleAdmin, Namespaces: []string{"*"}},
		},
		Registry: spy,
	})
	body := json.RawMessage(`{"blocked":true}`)
	for _, tc := range []struct {
		name, token, code string
		status            int
	}{
		{"wildcard reader", principalToken, "FORBIDDEN_ROLE", http.StatusForbidden},
		{"scoped controller", principalSecondToken, "FORBIDDEN_ROLE", http.StatusForbidden},
		{"scoped admin", scopedAdminToken, "FORBIDDEN_NAMESPACE", http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := doJSONRequest(t, srv.PublicHandler(), http.MethodPut, "/api/v1/system/auto-resume-blocked", tc.token, body, nil)
			requirePrincipalResponseRedacted(t, rec)
			requirePrincipalError(t, rec, tc.status, tc.code)
			require.Zero(t, spy.writeCount(), "denied caller must not write the global latch")
		})
	}
	allowed := doJSONRequest(t, srv.PublicHandler(), http.MethodPut, "/api/v1/system/auto-resume-blocked", wildcardAdminToken, body, nil)
	require.Equal(t, http.StatusOK, allowed.Code)
	require.Equal(t, 1, spy.writeCount(), "wildcard admin must write the global latch once")
}

func TestServerRetainedConfigDropsPublicCredentials(t *testing.T) {
	const legacyFixture = "fixture-legacy-server-291a"
	principals := []server.AuthPrincipal{
		{ID: "fixture-a", Token: principalToken, Role: server.RoleController, Namespaces: []string{principalHome}},
		{ID: "fixture-b", Token: principalSecondToken, Role: server.RoleReadOnly, Namespaces: []string{principalOther}},
	}
	original := append([]server.AuthPrincipal(nil), principals...)
	srv := newTestServer(t, server.Config{APIToken: legacyFixture, AuthPrincipals: principals})
	retained := reflect.ValueOf(srv).Elem().FieldByName("cfg")
	require.Empty(t, retained.FieldByName("APIToken").String(), "retained config must not keep the legacy token")
	require.Zero(t, retained.FieldByName("AuthPrincipals").Len(), "retained config must not keep principals")
	require.Equal(t, original, principals, "caller principals must not be mutated")
	for _, tc := range []struct{ name, token string }{
		{"legacy token", legacyFixture},
		{"first principal", principalToken},
		{"second principal", principalSecondToken},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := doJSONRequest(t, srv.PublicHandler(), http.MethodGet, principalDecisionPath, tc.token, nil, nil)
			requirePrincipalResponseRedacted(t, rec)
			require.Equal(t, http.StatusOK, rec.Code)
		})
	}
}

func TestAuthPrincipalReadOnlyBeforeTaskClientCheck(t *testing.T) {
	submit := batchSpec(principalHome, "submit")
	for _, tc := range []struct {
		name, path string
		body       any
	}{
		{"submit", singlePath, task.SubmitTaskReq{Spec: submit}},
		{"pause", principalTaskPath + "/pause", task.PauseTaskReq{}},
		{"resume", principalTaskPath + "/resume", task.ResumeTaskReq{}},
		{"cancel", principalTaskPath + "/cancel", task.CancelTaskReq{}},
		{"ack", principalTaskPath + "/ack", task.AckTaskTerminalReq{}},
		{"enqueue decision", principalTaskPath + "/decisions", worker.EnqueueDecisionReq{}},
		{"interact", principalTaskPath + "/interact", client.InteractTaskRequest{Method: "query"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPrincipalHTTPFixture(server.RoleReadOnly, principalHome)
			f.cfg.Tasks = nil
			srv := newTestServer(t, f.cfg)
			rec := doJSONRequest(t, srv.PublicHandler(), http.MethodPost, tc.path, principalToken, tc.body, nil)
			requirePrincipalResponseRedacted(t, rec)
			requirePrincipalError(t, rec, http.StatusForbidden, "FORBIDDEN_ROLE")
			require.Zero(t, len(f.workers.starts)+len(f.workers.pauses)+len(f.workers.aborts)+f.workers.calls+f.workers.decisionWrites)
		})
	}
}

func TestAuthPrincipalWebSocketAuthPrecedesQueryValidation(t *testing.T) {
	srv := newTestServer(t, server.Config{DevMode: true, AuthPrincipals: []server.AuthPrincipal{principalFixture(server.RoleAdmin, "*")}})
	headers := map[string]string{
		"Connection": "Upgrade", "Upgrade": "websocket", "Sec-WebSocket-Version": "13",
		"Sec-WebSocket-Key":      base64.StdEncoding.EncodeToString([]byte("fixture-ws-key00")),
		"Sec-WebSocket-Protocol": server.WebSocketSubprotocol,
	}
	malformed := "/api/v1/ws?topics=%zz"
	missing := doJSONRequest(t, srv.PublicHandler(), http.MethodGet, malformed, "", nil, headers)
	requirePrincipalResponseRedacted(t, missing)
	requirePrincipalError(t, missing, http.StatusUnauthorized, "UNAUTHORIZED")
	invalid := doJSONRequest(t, srv.PublicHandler(), http.MethodGet, malformed, "unregistered-fixture", nil, headers)
	requirePrincipalResponseRedacted(t, invalid)
	requirePrincipalError(t, invalid, http.StatusUnauthorized, "UNAUTHORIZED")
	valid := doJSONRequest(t, srv.PublicHandler(), http.MethodGet, malformed, principalToken, nil, headers)
	requirePrincipalResponseRedacted(t, valid)
	require.Equal(t, http.StatusBadRequest, valid.Code)
}
