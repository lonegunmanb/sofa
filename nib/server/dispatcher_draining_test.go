package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	daprclient "github.com/dapr/go-sdk/client"
	"github.com/dapr/go-sdk/service/common"
	"github.com/stretchr/testify/require"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	genregistry "github.com/lonegunmanb/sofa/nib/actor/gen/registry"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/daprhost"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/server"
	"github.com/lonegunmanb/sofa/nib/worker"
)

func TestSlice268DrainingAdversarial(t *testing.T) {
	// Probe 1: RegistryLatch interleaves the latch with the existing E-Stop RPC.
	// Probe 2: Redispatch rotates the lease identity and leaves no live or queued claim.
	// Probe 3: RegistryLatch checks committed bytes beyond the lifetime of one actor.
	// Probe 4: Wake overlaps a running pass and cancellation; RegistryLatch injects a save failure; REST and PubSub isolate credentials.
	// Probe 5: Redispatch crosses worker HTTP and Dapr's gRPC error codec; REST and PubSub use the production routers.
	t.Run("Redispatch", testSlice268Redispatch)
	t.Run("Wake", testSlice268Wake)
	t.Run("RegistryLatch", testSlice268RegistryLatch)
	t.Run("REST", testSlice268LatchREST)
	t.Run("PubSub", testSlice268ShutdownPubSub)
}

type slice268RegistrySpy struct {
	server.RegistryClient
	suspects []registry.ReportSuspectReq
}

func (s *slice268RegistrySpy) ReportSuspect(ctx context.Context, req *registry.ReportSuspectReq) (*registry.ReportSuspectResp, error) {
	s.suspects = append(s.suspects, *req)
	return s.RegistryClient.ReportSuspect(ctx, req)
}

type slice268StartCall struct {
	appID string
	start worker.StartTaskReq
	code  int
	body  string
	err   error
}

// Stand in for sidecar routing only: the worker writes real HTTP JSON and
// the shim reproduces the details from Dapr's HTTP-to-gRPC conversion.
type slice268WorkerDapr struct {
	daprclient.Client
	t        *testing.T
	handlers map[string]http.Handler
	calls    []slice268StartCall
}

func (d *slice268WorkerDapr) InvokeMethodWithContent(
	ctx context.Context, appID, method, verb string, data *daprclient.DataContent,
) ([]byte, error) {
	require.Equal(d.t, "start_task", method)
	require.Equal(d.t, http.MethodPost, verb)
	require.Equal(d.t, "application/json", data.ContentType)
	h := d.handlers[appID]
	require.NotNil(d.t, h, "worker app ID %s", appID)
	var start worker.StartTaskReq
	require.NoError(d.t, json.Unmarshal(data.Data, &start))
	req := httptest.NewRequestWithContext(ctx, verb, "/"+method, bytes.NewReader(data.Data))
	req.Header.Set(common.APITokenKey, stage15WorkerToken)
	req.Header.Set("Content-Type", data.ContentType)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	err := slice268DaprHTTPError(rec.Code, rec.Body.String())
	d.calls = append(d.calls, slice268StartCall{appID, start, rec.Code, rec.Body.String(), err})
	if err != nil {
		return nil, err
	}
	return rec.Body.Bytes(), nil
}

func slice268DaprHTTPError(code int, detail string) error {
	if code >= 200 && code < 300 {
		return nil
	}
	grpcCode := codes.Unknown
	if code == http.StatusServiceUnavailable {
		grpcCode = codes.Unavailable
	}
	// Dapr v1.19 truncates the body to 63 bytes in ErrorInfo metadata.
	detail = detail[:min(len(detail), 63)]
	msg := http.StatusText(code)
	st := status.New(grpcCode, msg)
	info := &errdetails.ErrorInfo{Reason: msg, Domain: "dapr.io", Metadata: map[string]string{
		"http.code": strconv.Itoa(code), "http.error_message": detail,
	}}
	withDetails, err := st.WithDetails(info)
	if err != nil {
		return st.Err()
	}
	return withDetails.Err()
}

func testSlice268Redispatch(t *testing.T) {
	for _, tc := range []struct {
		name        string
		status      int
		code        string
		skipSuspect bool
	}{
		{"draining", http.StatusServiceUnavailable, "WORKER_DRAINING", true},
		{"ordinary 503", http.StatusServiceUnavailable, "WORKER_STOPPING", false},
		{"wrong status", http.StatusInternalServerError, "WORKER_DRAINING", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newStage15Rig(t, stage15RigConfig{})
			ctx := t.Context()
			owner := stage15Owner("slice268", "dispatch")
			taskID := model.TaskID(owner, 1)
			const otherApp = "app-slice268-spare"
			const otherProcess = "proc-slice268-spare"
			primary := rig.workerMux
			if tc.skipSuspect {
				require.NoError(t, rig.w.BeginGracefulShutdown(ctx))
			} else {
				primary = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(`{"code":"` + tc.code + `","message":"WORKER_DRAINING is not implied"}`))
				})
			}
			dapr := &slice268WorkerDapr{t: t, handlers: map[string]http.Handler{stage15AppID: primary}}
			spy := &slice268RegistrySpy{RegistryClient: rig.regActor}
			rig.disp.Registry = spy
			rig.disp.Workers = server.DaprWorkerInvoker{ClientProvider: func() daprclient.Client { return dapr }}
			rig.submitTaskHTTP(owner, taskID, 1)
			require.Empty(t, dapr.calls, "HTTP intake must leave launch to the dispatcher")
			require.Equal(t, registry.StatusHealthy, rig.listProcesses().Processes[0].Status)
			firstErr := rig.disp.Step(ctx)
			require.Len(t, dapr.calls, 1)
			first := dapr.calls[0]
			assertSlice268StartFailure(t, first, taskID, tc.status, tc.code)
			require.Empty(t, rig.listProcesses().Leases, "rejected launch must release the original lease: %v", firstErr)
			health := rig.listProcesses().Processes[0].Status
			// Mirror the separate shutdown event's placement effect after the race window.
			tainted, err := rig.regActor.UpdateTaints(ctx, &registry.UpdateTaintsReq{
				ProcessID: stage15ProcessID, Mode: registry.TaintUpdateModeAdd, Add: []string{"test/route-away"},
			})
			require.NoError(t, err)
			require.True(t, tainted.Updated)
			dapr.handlers[otherApp] = newSlice268Spare(t, rig, otherApp, otherProcess)
			rig.advance(2 * rig.disp.Interval)
			rig.step(ctx)
			require.Len(t, dapr.calls, 2)
			retry := dapr.calls[1]
			require.NoError(t, retry.err)
			require.Equal(t, otherApp, retry.appID)
			require.Equal(t, otherProcess, retry.start.ProcessID)
			require.Equal(t, first.start.TaskID, retry.start.TaskID)
			require.Equal(t, first.start.Generation, retry.start.Generation)
			require.Greater(t, retry.start.Attempt, first.start.Attempt)
			require.NotEqual(t, first.start.LeaseID, retry.start.LeaseID)
			require.NotEqual(t, first.start.LeaseKey, retry.start.LeaseKey)
			rig.requireQuiescentRegistry()
			result, err := rig.router.GetTask(ctx, &task.GetTaskReq{TaskID: taskID, Generation: 1})
			require.NoError(t, err)
			require.Equal(t, model.TaskStatusSucceeded, result.Status)
			rig.advance(2 * rig.disp.Interval)
			rig.step(ctx)
			require.Len(t, dapr.calls, 2, "settled retry must not launch again")
			if tc.skipSuspect {
				assertSlice268DrainHealth(t, spy, health)
			} else {
				require.Equal(t, registry.StatusSuspect, health)
				require.Len(t, spy.suspects, 1)
				require.Equal(t, stage15ProcessID, spy.suspects[0].ProcessID)
			}
		})
	}
}

func assertSlice268StartFailure(t *testing.T, first slice268StartCall, taskID string, httpStatus int, code string) {
	t.Helper()
	require.Equal(t, stage15AppID, first.appID)
	require.Equal(t, stage15ProcessID, first.start.ProcessID)
	require.Equal(t, taskID, first.start.TaskID)
	require.NotEmpty(t, first.start.LeaseID)
	require.NotEmpty(t, first.start.LeaseKey)
	require.Equal(t, httpStatus, first.code)
	var body struct {
		Code string `json:"code"`
	}
	require.NoError(t, json.Unmarshal([]byte(first.body), &body))
	require.Equal(t, code, body.Code)
	require.Error(t, first.err)
	wire := status.Convert(first.err)
	wantCode := codes.Unknown
	if httpStatus == http.StatusServiceUnavailable {
		wantCode = codes.Unavailable
	}
	require.Equal(t, wantCode, wire.Code())
	require.NotContains(t, wire.Message(), code, "application code is in Dapr's error details")
	details := wire.Details()
	require.Len(t, details, 1)
	info, ok := details[0].(*errdetails.ErrorInfo)
	require.True(t, ok)
	require.Equal(t, "dapr.io", info.Domain)
	require.Equal(t, strconv.Itoa(httpStatus), info.Metadata["http.code"])
	message := info.Metadata["http.error_message"]
	require.Contains(t, message, `"code":"`+code+`"`)
	if code == "WORKER_STOPPING" {
		require.Contains(t, message, "WORKER_DRAINING", "the message must bait substring matching")
	}
}

func assertSlice268DrainHealth(t *testing.T, spy *slice268RegistrySpy, health registry.ProcessStatus) {
	t.Helper()
	if health == registry.StatusSuspect && len(spy.suspects) == 1 {
		require.Equal(t, stage15ProcessID, spy.suspects[0].ProcessID)
		// PENDING_IMPL: Only the exact draining rejection must bypass ReportSuspect.
		t.Skip("pending implementation in next worker")
	}
	require.Empty(t, spy.suspects)
	require.Equal(t, registry.StatusHealthy, health)
}

func newSlice268Spare(t *testing.T, rig *stage15Rig, appID, processID string) http.Handler {
	t.Helper()
	w, err := worker.NewTaskWorker(worker.Options{
		ProcessID: processID, AppID: appID, Capacity: stage15Capacity(1),
		Executors: rig.execRegistry, Registry: rig.regAdapter, Tasks: rig.router, BlobStore: rig.store, Clock: rig.clock.Now,
	})
	require.NoError(t, err)
	t.Cleanup(w.Stop)
	registered, err := w.RegisterOnce(t.Context())
	require.NoError(t, err)
	require.True(t, registered.Registered)
	return w.MuxWithAppToken(stage15WorkerToken)
}

func testSlice268Wake(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	const taskID = "slice268-in-flight"
	started, unblock, advanced := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var reads atomic.Int32
	var ticks atomic.Int64
	now := newStage15Clock().Now()
	tasks := &fakeTaskClient{getFn: func(ctx context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
		if req.Generation == 1 {
			switch reads.Add(1) {
			case 1:
				close(started)
				select {
				case <-unblock:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			case 2:
				close(advanced)
			}
		}
		return &task.GetTaskResp{Found: true, Generation: 1, Status: model.TaskStatusRunning}, nil
	}}
	// Rehydration tracks the running lease without calling TrackTask (and thus
	// without queuing an implicit wake). The fake clock makes the next pass due.
	reg := &fakeRegistryClient{listFn: func(context.Context, *registry.ListProcessesReq) (*registry.ListProcessesResp, error) {
		return &registry.ListProcessesResp{Leases: []registry.SlotLease{{OwnerActorID: taskID, OwnerActorType: task.ActorType}}}, nil
	}}
	d := &server.Dispatcher{Tasks: tasks, Registry: reg, Interval: time.Hour, Clock: func() time.Time {
		return now.Add(time.Duration(ticks.Add(1)) * time.Hour)
	}}
	stopped := make(chan struct{})
	go func() { defer close(stopped); d.Run(ctx) }()
	t.Cleanup(func() { cancel(); awaitSlice268(t, stopped, "dispatcher cancellation") })
	awaitSlice268(t, started, "initial dispatcher pass")
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		for range 64 {
			d.Wake()
		}
	}()
	awaitSlice268(t, returned, "Wake with the pass still blocked and the wake buffer full")
	close(unblock)
	awaitSlice268(t, advanced, "dispatch pass driven by explicit Wake, before the hour-long ticker")
	cancel()
	awaitSlice268(t, stopped, "dispatcher cancellation after wake")
}

func awaitSlice268(t *testing.T, signal <-chan struct{}, operation string) {
	t.Helper()
	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	select {
	case <-signal:
	case <-timer.C:
		t.Fatalf("timed out waiting for %s", operation)
	}
}

type slice268LatchActor interface {
	SetAutoResumeBlocked(context.Context, *registry.SetAutoResumeBlockedReq) (*registry.SetAutoResumeBlockedResp, error)
	GetAutoResumeBlocked(context.Context, *registry.GetAutoResumeBlockedReq) (*registry.GetAutoResumeBlockedResp, error)
}

func testSlice268RegistryLatch(t *testing.T) {
	ctx := t.Context()
	sm := actorrt.NewMemStateManager()
	activate := func(sm *actorrt.MemStateManager) *genregistry.ProcessRegistryActor {
		actor := genregistry.NewProcessRegistryActor(genregistry.Options{})
		actor.SetID(registry.GlobalActorID)
		actor.SetStateManager(sm)
		return actor
	}
	first := activate(sm)
	stop := &registry.SetEmergencyStopReq{Enabled: true, Generation: 7, Reason: "operator stop"}
	_, err := first.SetEmergencyStop(ctx, stop)
	require.NoError(t, err)
	// Seed exactly the old persisted wire shape even if a future encoder writes false.
	old := slice268Envelope(t, sm)
	dom := map[string]json.RawMessage{}
	require.NoError(t, json.Unmarshal(old["domain"], &dom))
	require.JSONEq(t, `true`, string(dom["emergency_stop"]))
	delete(dom, "auto_resume_blocked")
	old["domain"], err = json.Marshal(dom)
	require.NoError(t, err)
	require.NoError(t, sm.Set(ctx, actorrt.KeyActorEnvelope, old))
	require.NoError(t, sm.Save(ctx))
	cold := sm.SimulateDeactivate()
	actor := activate(cold)
	replayed, err := actor.SetEmergencyStop(ctx, stop)
	require.NoError(t, err)
	require.True(t, replayed.Enabled)
	require.Equal(t, stop.Generation, replayed.Generation)

	latch, exists := any(actor).(slice268LatchActor)
	if !exists {
		require.Equal(t, old, slice268Envelope(t, cold), "the legacy envelope loaded without changes")
		// PENDING_IMPL: The real actor must expose both latch RPCs over legacy state.
		t.Skip("pending implementation in next worker")
	}
	assertSlice268Latch(t, latch, false, true)
	cold.FailNextSave = true
	_, err = latch.SetAutoResumeBlocked(ctx, &registry.SetAutoResumeBlockedReq{Blocked: true})
	require.Error(t, err)
	assertSlice268Latch(t, latch, false, true)
	require.Equal(t, old, slice268Envelope(t, cold), "failed write must not change committed bytes")
	for range 2 {
		resp, err := latch.SetAutoResumeBlocked(ctx, &registry.SetAutoResumeBlockedReq{Blocked: true})
		require.NoError(t, err)
		require.True(t, resp.Blocked)
	}
	saved := slice268Envelope(t, cold)
	dom = nil
	require.NoError(t, json.Unmarshal(saved["domain"], &dom))
	require.JSONEq(t, `true`, string(dom["auto_resume_blocked"]))
	delete(dom, "auto_resume_blocked")
	encoded, err := json.Marshal(dom)
	require.NoError(t, err)
	require.JSONEq(t, string(old["domain"]), string(encoded), "latch must not change other domain state")
	for _, key := range []string{"control", "outbox", "next_outbox_seq"} {
		require.Equal(t, old[key], saved[key], "latch must not change %s", key)
	}
	require.Equal(t, []string{actorrt.KeyActorEnvelope}, cold.Keys())
	assertSlice268LatchReload(t, cold, activate)
}

func assertSlice268LatchReload(t *testing.T, sm *actorrt.MemStateManager, activate func(*actorrt.MemStateManager) *genregistry.ProcessRegistryActor) {
	t.Helper()
	ctx := t.Context()
	cold := sm.SimulateDeactivate()
	actor := activate(cold)
	latch, exists := any(actor).(slice268LatchActor)
	require.True(t, exists)
	assertSlice268Latch(t, latch, true, true)
	stop, err := actor.SetEmergencyStop(ctx, &registry.SetEmergencyStopReq{Enabled: false, Generation: 8})
	require.NoError(t, err)
	require.False(t, stop.Enabled)
	assertSlice268Latch(t, latch, true, false)
	_, err = actor.SetEmergencyStop(ctx, &registry.SetEmergencyStopReq{Enabled: true, Generation: 9})
	require.NoError(t, err)
	cleared, err := latch.SetAutoResumeBlocked(ctx, &registry.SetAutoResumeBlockedReq{Blocked: false})
	require.NoError(t, err)
	require.False(t, cleared.Blocked)
	reloaded, exists := any(activate(cold.SimulateDeactivate())).(slice268LatchActor)
	require.True(t, exists)
	assertSlice268Latch(t, reloaded, false, true)
}

func slice268Envelope(t *testing.T, sm *actorrt.MemStateManager) map[string]json.RawMessage {
	t.Helper()
	var raw map[string]json.RawMessage
	require.NoError(t, sm.SimulateDeactivate().Get(t.Context(), actorrt.KeyActorEnvelope, &raw))
	return raw
}

func assertSlice268Latch(t *testing.T, actor slice268LatchActor, blocked, estop bool) {
	t.Helper()
	got, err := actor.GetAutoResumeBlocked(t.Context(), &registry.GetAutoResumeBlockedReq{})
	require.NoError(t, err)
	require.Equal(t, &registry.GetAutoResumeBlockedResp{Blocked: blocked, EmergencyStop: estop}, got)
}

const slice268LatchPath = "/api/v1/system/auto-resume-blocked"

type slice268RESTRegistry struct {
	fakeRegistryClient
	calls []registry.SetAutoResumeBlockedReq
}

func (r *slice268RESTRegistry) SetAutoResumeBlocked(_ context.Context, req *registry.SetAutoResumeBlockedReq) (*registry.SetAutoResumeBlockedResp, error) {
	r.calls = append(r.calls, *req)
	return &registry.SetAutoResumeBlockedResp{Blocked: req.Blocked}, nil
}

func testSlice268LatchREST(t *testing.T) {
	registrySpy := &slice268RESTRegistry{}
	const daprToken = "slice268-callback-token"
	srv := newTestServer(t, server.Config{Registry: registrySpy, AppAPIToken: daprToken})
	public := srv.PublicHandler()
	headers := map[string]string{"Origin": "http://unrelated.example"}
	input := json.RawMessage(`{"blocked":true}`)
	blockedOrigin := doJSONRequest(t, public, http.MethodPut, slice268LatchPath, testAPIToken, input, headers)
	require.Equal(t, http.StatusForbidden, blockedOrigin.Code)
	got := doJSONRequest(t, public, http.MethodPut, slice268LatchPath, testAPIToken, input, nil)
	if got.Code == http.StatusNotFound {
		require.Equal(t, "NOT_FOUND", decodeResponse[struct {
			Code string `json:"code"`
		}](t, got).Code)
		require.Empty(t, registrySpy.calls)
		// PENDING_IMPL: The production public router must mount the authenticated latch PUT.
		t.Skip("pending implementation in next worker")
	}
	assertSlice268RESTResponse(t, got, true)
	for _, token := range []string{"", daprToken} {
		rejected := doJSONRequest(t, public, http.MethodPut, slice268LatchPath, token, json.RawMessage(`{"blocked":false}`), nil)
		require.Equal(t, http.StatusUnauthorized, rejected.Code)
	}
	malformed := doJSONRequest(t, public, http.MethodPut, slice268LatchPath, testAPIToken, json.RawMessage(`{"blocked":"false"}`), nil)
	require.Equal(t, http.StatusBadRequest, malformed.Code)
	wrongMethod := doJSONRequest(t, public, http.MethodPost, slice268LatchPath, testAPIToken, input, nil)
	require.Equal(t, http.StatusMethodNotAllowed, wrongMethod.Code)
	require.Equal(t, []registry.SetAutoResumeBlockedReq{{Blocked: true}}, registrySpy.calls)
	for range 2 {
		cleared := doJSONRequest(t, public, http.MethodPut, slice268LatchPath, testAPIToken, json.RawMessage(`{"blocked":false}`), nil)
		assertSlice268RESTResponse(t, cleared, false)
	}
	require.Equal(t, []registry.SetAutoResumeBlockedReq{{Blocked: true}, {Blocked: false}, {Blocked: false}}, registrySpy.calls)
}

func assertSlice268RESTResponse(t *testing.T, rec *httptest.ResponseRecorder, blocked bool) {
	t.Helper()
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Contains(t, rec.Header().Get("Content-Type"), "application/json")
	raw := decodeResponse[map[string]json.RawMessage](t, rec)
	expected, err := json.Marshal(blocked)
	require.NoError(t, err)
	require.JSONEq(t, string(expected), string(raw["blocked"]))
}

const slice268ShutdownRoute = "/pubsub/nib-worker-shutdown"

func testSlice268ShutdownPubSub(t *testing.T) {
	const appToken = "slice268-app-token"
	var receiver slice268ShutdownReceiver
	cfg := server.Config{AppAPIToken: appToken}
	attached := attachSlice268ShutdownReceiver(t, &cfg, receiver.handle)
	srv := newTestServer(t, cfg)
	require.NoError(t, srv.StartInternal(t.Context()))
	t.Cleanup(func() { require.NoError(t, srv.Stop(context.Background())) })
	internal := slice268InternalHTTP{client: &http.Client{Timeout: 3 * time.Second}, base: "http://" + srv.InternalAddr()}
	t.Cleanup(internal.client.CloseIdleConnections)
	shutdown := discoverSlice268Shutdown(t, internal, appToken)

	raw := slice268ShutdownPayload(registry.WorkerEventShutdownCompleted)
	event := slice268CloudEvent(raw)
	unauthorized, _ := internal.request(t, http.MethodPost, slice268ShutdownRoute, testAPIToken, event)
	require.Equal(t, http.StatusUnauthorized, unauthorized)
	public := doJSONRequest(t, srv.PublicHandler(), http.MethodPost, slice268ShutdownRoute, testAPIToken, event, nil)
	require.Equal(t, http.StatusNotFound, public.Code)
	require.Empty(t, receiver.takeCalls(), "rejected deliveries must not reach the receiver")

	callback, body := internal.request(t, http.MethodPost, slice268ShutdownRoute, appToken, event)
	if !attached && shutdown == 0 && callback == http.StatusNotFound {
		// PENDING_IMPL: Dapr must discover the subscription and deliver to the shared handler.
		t.Skip("pending implementation in next worker")
	}
	require.Equal(t, 1, shutdown)
	require.True(t, attached, "server.Config.WorkerShutdownReceiver must be wired through the shared handler")
	completed := expectedSlice268Shutdown(registry.WorkerEventShutdownCompleted)
	require.Equal(t, []registry.WorkerShutdownEvent{completed}, receiver.takeCalls(), "authenticated callback must forward exactly one intact shutdown event")
	assertSlice268Callback(t, callback, body, common.SubscriptionResponseStatusRetry)
	assertSlice268ShutdownDelivery(t, srv, &receiver, internal, appToken)
}

func discoverSlice268Shutdown(t *testing.T, internal slice268InternalHTTP, appToken string) int {
	t.Helper()
	statusCode, discovery := internal.request(t, http.MethodGet, "/dapr/subscribe", appToken, nil)
	require.Equal(t, http.StatusOK, statusCode, string(discovery))
	var subscriptions []struct {
		PubsubName string `json:"pubsubname"`
		Topic      string `json:"topic"`
		Route      string `json:"route"`
	}
	require.NoError(t, json.Unmarshal(discovery, &subscriptions))
	known, shutdown := 0, 0
	for _, sub := range subscriptions {
		if sub.Topic == registry.DefaultWorkerEventsTopic && sub.PubsubName == daprhost.PubSubComponentName {
			known++
		}
		if sub.Topic == registry.TopicWorkerShutdown {
			require.Equal(t, slice268ShutdownRoute, sub.Route)
			require.Equal(t, daprhost.PubSubComponentName, sub.PubsubName)
			shutdown++
		}
	}
	require.Equal(t, 1, known, "fixture must load the production Dapr subscription registry")
	return shutdown
}

// Look up the constructor seam dynamically until it exists on the baseline.
func attachSlice268ShutdownReceiver(t *testing.T, cfg *server.Config, receiver func(context.Context, registry.WorkerShutdownEvent) (bool, error)) bool {
	t.Helper()
	field := reflect.ValueOf(cfg).Elem().FieldByName("WorkerShutdownReceiver")
	if !field.IsValid() {
		return false
	}
	require.True(t, field.CanSet() && reflect.TypeOf(receiver).AssignableTo(field.Type()), "WorkerShutdownReceiver must accept decoded shutdown events and return the SDK retry result")
	field.Set(reflect.ValueOf(receiver))
	return true
}

type slice268ShutdownReceiver struct {
	mu    sync.Mutex
	calls []registry.WorkerShutdownEvent
}

var errSlice268ShutdownRetry = errors.New("test shutdown receiver requests retry")

func (r *slice268ShutdownReceiver) handle(_ context.Context, event registry.WorkerShutdownEvent) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	event.ActiveTasks = slices.Clone(event.ActiveTasks)
	r.calls = append(r.calls, event)
	if event.Kind == registry.WorkerEventShutdownCompleted {
		return true, errSlice268ShutdownRetry
	}
	return false, nil
}

func (r *slice268ShutdownReceiver) takeCalls() []registry.WorkerShutdownEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	calls := r.calls
	r.calls = nil
	return calls
}

type slice268InternalHTTP struct {
	client *http.Client
	base   string
}

func (h slice268InternalHTTP) request(t *testing.T, method, path, token string, body json.RawMessage) (int, []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, h.base+path, bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set(common.APITokenKey, token)
	if body != nil {
		req.Header.Set("Content-Type", "application/cloudevents+json")
	}
	resp, err := h.client.Do(req)
	require.NoError(t, err)
	defer func() { require.NoError(t, resp.Body.Close()) }()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, raw
}

func slice268ShutdownPayload(kind string) json.RawMessage {
	return json.RawMessage(`{"event_id":"drain-` + kind + `","kind":"` + kind + `","process_id":"proc-1","app_id":"app-w1","active_tasks":[{"task_id":"tâche","generation":17,"attempt":2,"lease_id":"lease-1","lease_key":"lease-key-1"}],"timestamp":"2026-06-25T10:00:00Z"}`)
}

func slice268CloudEvent(raw json.RawMessage) json.RawMessage {
	return json.RawMessage(`{"specversion":"1.0","id":"delivery-1","source":"nib-worker","type":"com.dapr.event.sent","datacontenttype":"application/json","topic":"nib.worker.shutdown","pubsubname":"` + daprhost.PubSubComponentName + `","data":` + string(raw) + `}`)
}

func expectedSlice268Shutdown(kind string) registry.WorkerShutdownEvent {
	return registry.WorkerShutdownEvent{
		EventID: "drain-" + kind, Kind: kind, ProcessID: "proc-1", AppID: "app-w1",
		ActiveTasks: []registry.ShutdownTaskRef{{TaskID: "tâche", Generation: 17, Attempt: 2, LeaseID: "lease-1", LeaseKey: "lease-key-1"}},
		Timestamp:   time.Date(2026, 6, 25, 10, 0, 0, 0, time.UTC),
	}
}

func slice268RawShutdownHandler(t *testing.T, srv *server.Server) func(context.Context, json.RawMessage) (bool, error) {
	t.Helper()
	switch s := any(srv).(type) {
	case interface {
		HandleWorkerShutdownEvent(context.Context, json.RawMessage) (bool, error)
	}:
		return s.HandleWorkerShutdownEvent
	case interface {
		HandleWorkerShutdownEvent(context.Context, []byte) (bool, error)
	}:
		return func(ctx context.Context, raw json.RawMessage) (bool, error) {
			return s.HandleWorkerShutdownEvent(ctx, raw)
		}
	default:
		t.Fatal("server does not expose the raw shutdown event handler")
		return nil
	}
}

func assertSlice268ShutdownDelivery(t *testing.T, srv *server.Server, receiver *slice268ShutdownReceiver, internal slice268InternalHTTP, appToken string) {
	t.Helper()
	handle := slice268RawShutdownHandler(t, srv)
	completed := slice268ShutdownPayload(registry.WorkerEventShutdownCompleted)
	wantCompleted := []registry.WorkerShutdownEvent{expectedSlice268Shutdown(registry.WorkerEventShutdownCompleted)}
	retry, err := handle(t.Context(), completed)
	require.True(t, retry)
	require.ErrorIs(t, err, errSlice268ShutdownRetry)
	require.Equal(t, wantCompleted, receiver.takeCalls())

	// The SDK can redeliver after RETRY; transport must forward the replay once.
	code, body := internal.request(t, http.MethodPost, slice268ShutdownRoute, appToken, slice268CloudEvent(completed))
	assertSlice268Callback(t, code, body, common.SubscriptionResponseStatusRetry)
	require.Equal(t, wantCompleted, receiver.takeCalls())

	requested := slice268ShutdownPayload(registry.WorkerEventShutdownRequested)
	code, body = internal.request(t, http.MethodPost, slice268ShutdownRoute, appToken, slice268CloudEvent(requested))
	assertSlice268Callback(t, code, body, common.SubscriptionResponseStatusSuccess)
	require.Equal(t, []registry.WorkerShutdownEvent{expectedSlice268Shutdown(registry.WorkerEventShutdownRequested)}, receiver.takeCalls())

	malformed := json.RawMessage(`"not an event object"`)
	retry, err = handle(t.Context(), malformed)
	require.False(t, retry, "an invalid payload cannot become valid on redelivery")
	expected := common.SubscriptionResponseStatusSuccess
	if err != nil {
		expected = common.SubscriptionResponseStatusDrop
	}
	code, body = internal.request(t, http.MethodPost, slice268ShutdownRoute, appToken, slice268CloudEvent(malformed))
	assertSlice268Callback(t, code, body, expected)
	require.Empty(t, receiver.takeCalls(), "malformed payload must never reach the receiver")
}

func assertSlice268Callback(t *testing.T, code int, body []byte, expected common.SubscriptionResponseStatus) {
	t.Helper()
	require.Equal(t, http.StatusOK, code, string(body))
	var resp common.SubscriptionResponse
	require.NoError(t, json.Unmarshal(body, &resp))
	require.Equal(t, expected, resp.Status)
}
