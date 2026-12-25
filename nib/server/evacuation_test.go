package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	daprclient "github.com/dapr/go-sdk/client"
	"github.com/dapr/go-sdk/service/common"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	genregistry "github.com/lonegunmanb/sofa/nib/actor/gen/registry"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/daprhost"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/worker"
)

const (
	// Remove this opt-in together with the pending markers when the coordinator is wired.
	evac269RunPending = "SOFA_TEST_SLICE269_EVACUATION"

	evac269Process = "draining-process"
	evac269Sibling = "replacement-process"
	evac269App     = "shared-worker-app"
	evac269Task    = "tâche/雪"
	evac269Gen     = 17
	evac269Attempt = 2
	evac269Token   = "evacuation-test-app-token"
	evac269Route   = "/pubsub/nib-worker-shutdown"
)

type evac269RPC struct {
	daprclient.Client
	worker    func(context.Context, string, string, string, *daprclient.DataContent) ([]byte, error)
	mu        sync.Mutex
	states    map[string]json.RawMessage
	mutations []daprclient.InvokeActorRequest
}

func (r *evac269RPC) InvokeMethodWithContent(ctx context.Context, app, method, verb string, data *daprclient.DataContent) ([]byte, error) {
	if r.worker == nil {
		return nil, fmt.Errorf("unexpected worker invocation: %s %s %s", verb, app, method)
	}
	return r.worker(ctx, app, method, verb, data)
}

func (r *evac269RPC) InvokeActor(_ context.Context, req *daprclient.InvokeActorRequest) (*daprclient.InvokeActorResponse, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if req.ActorType != task.ActorType {
		return nil, fmt.Errorf("unexpected actor type %q", req.ActorType)
	}
	switch req.Method {
	case "GetTask":
		raw := r.states[req.ActorID]
		if raw == nil {
			raw = json.RawMessage(`{"found":false}`)
		}
		return &daprclient.InvokeActorResponse{Data: raw}, nil
	case "PauseTask":
		r.mutations = append(r.mutations, *req)
		return &daprclient.InvokeActorResponse{Data: []byte(`{"accepted":true,"status":"PAUSED"}`)}, nil
	case "ResumeTask":
		r.mutations = append(r.mutations, *req)
		// Redelivery must recheck current state after the accepted resume.
		r.states[req.ActorID] = json.RawMessage(`{"found":true,"status":"QUEUED","generation":17,"attempt":3}`)
		return &daprclient.InvokeActorResponse{Data: []byte(`{"accepted":true,"status":"QUEUED"}`)}, nil
	default:
		return nil, fmt.Errorf("unexpected task RPC %q", req.Method)
	}
}

func (r *evac269RPC) writes() []daprclient.InvokeActorRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.mutations)
}

func newEvac269Server(t *testing.T, reg *genregistry.ProcessRegistryActor, rpc *evac269RPC) (*Server, *Dispatcher) {
	t.Helper()
	provider := func() daprclient.Client { return rpc }
	d := &Dispatcher{}
	srv, err := New(Config{
		DevMode: true, InternalAddr: "127.0.0.1:19001", AppAPIToken: evac269Token,
		Registry: reg, Tasks: DaprTaskClient{ClientProvider: provider},
		Workers: DaprWorkerInvoker{ClientProvider: provider}, Dispatcher: d,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, srv.Stop(context.Background())) })
	return srv, d
}

func newEvac269Registry(t *testing.T) *genregistry.ProcessRegistryActor {
	t.Helper()
	clock := func() time.Time { return time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC) }
	r := genregistry.NewProcessRegistryActor(genregistry.Options{Clock: clock, Now: clock})
	r.SetID(registry.GlobalActorID)
	r.SetStateManager(actorrt.NewMemStateManager())
	for _, p := range []struct{ id, arch string }{{evac269Process, "arm64"}, {evac269Sibling, "amd64"}} {
		_, err := r.RegisterProcess(t.Context(), &registry.RegisterProcessReq{
			ProcessID: p.id, AppID: evac269App, Arch: p.arch, MaxConcurrency: 1,
			TotalMilliCPU: 1000, AllocatableMilliCPU: 1000, TotalMemoryBytes: 1 << 30, AllocatableMemoryBytes: 1 << 30,
		})
		require.NoError(t, err)
	}
	return r
}

func evac269Claim(t *testing.T, r *genregistry.ProcessRegistryActor, id, arch, process string) registry.ShutdownTaskRef {
	t.Helper()
	claim, err := r.ClaimSlot(t.Context(), &registry.ClaimSlotReq{
		LeaseKey: "claim/" + id, RequiredArch: arch, OwnerActorType: task.ActorType, OwnerActorID: id,
	})
	require.NoError(t, err)
	require.True(t, claim.Granted, "%+v", claim)
	require.Equal(t, process, claim.ProcessID)
	return registry.ShutdownTaskRef{TaskID: id, Generation: evac269Gen, Attempt: evac269Attempt, LeaseID: claim.LeaseID, LeaseKey: claim.LeaseKey}
}

func evac269MarkShuttingDown(t *testing.T, reg *genregistry.ProcessRegistryActor) {
	t.Helper()
	resp, err := reg.UpdateTaints(t.Context(), &registry.UpdateTaintsReq{
		ProcessID: evac269Process, Mode: registry.TaintUpdateModeAdd,
		Add: []string{registry.TaintShuttingDown}, AllowSystemTaintMutation: true,
	})
	require.NoError(t, err)
	require.Contains(t, resp.Taints, registry.TaintShuttingDown)
}

func evac269Processes(t *testing.T, reg *genregistry.ProcessRegistryActor) *registry.ListProcessesResp {
	t.Helper()
	resp, err := reg.ListProcesses(t.Context(), &registry.ListProcessesReq{})
	require.NoError(t, err)
	return resp
}

func evac269Payload(t *testing.T, kind string, refs ...registry.ShutdownTaskRef) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(registry.WorkerShutdownEvent{
		EventID: "evac-" + kind, Kind: kind, ProcessID: evac269Process, AppID: evac269App, ActiveTasks: refs,
		Timestamp: time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC),
	})
	require.NoError(t, err)
	return raw
}

func evac269Callback(srv *Server, ctx context.Context, raw json.RawMessage) *httptest.ResponseRecorder {
	body := fmt.Sprintf(`{"specversion":"1.0","id":"delivery-269","source":"nib-worker","type":"com.dapr.event.sent","topic":%q,"pubsubname":%q,"datacontenttype":"application/json","data":%s}`, registry.TopicWorkerShutdown, daprhost.PubSubComponentName, raw)
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, evac269Route, bytes.NewBufferString(body))
	req.Header.Set(common.APITokenKey, evac269Token)
	req.Header.Set("Content-Type", "application/cloudevents+json")
	w := httptest.NewRecorder()
	srv.internalMux.ServeHTTP(w, req)
	return w
}

func requireEvac269Ack(t *testing.T, resp *httptest.ResponseRecorder, want common.SubscriptionResponseStatus) {
	t.Helper()
	require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
	var ack common.SubscriptionResponse
	require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &ack))
	require.Equal(t, want, ack.Status)
}

func requireEvac269Archived(t *testing.T, reg *genregistry.ProcessRegistryActor) {
	t.Helper()
	view := evac269Processes(t, reg)
	require.Len(t, view.Processes, 1, "drained worker must be removed, not retained as DEAD")
	require.Equal(t, evac269Sibling, view.Processes[0].ProcessID)
	require.Equal(t, registry.StatusHealthy, view.Processes[0].Status)
	require.NotContains(t, view.Processes[0].Taints, registry.TaintShuttingDown)
}

func TestSlice269EvacuationAdversarial(t *testing.T) {
	// Probe 1: Stop cancels an in-flight pause; idle and out-of-order use registry lifecycle RPCs.
	// Probe 2: Ordering excludes a second process with the same app ID; provenance excludes foreign pauses.
	// Probe 3: Inspect the registry, actor RPCs, and dispatcher after completion on a fresh server.
	// Probe 4: Ordering replays in-flight delivery; timeout checks delayed retries; Stop checks cancellation.
	// Probe 5: Authenticated CloudEvent callback and production Dapr adapters cross the JSON boundaries.
	t.Run("ordering_and_duplicate", func(t *testing.T) { synctest.Test(t, testEvac269Ordering) })
	t.Run("timeout_backoff", func(t *testing.T) { synctest.Test(t, testEvac269Timeout) })
	t.Run("stop_in_flight", func(t *testing.T) { synctest.Test(t, testEvac269Stop) })
	t.Run("idle", testEvac269Idle)
	t.Run("out_of_order", testEvac269OutOfOrder)
	t.Run("fresh_server_provenance", testEvac269Recovery)
	t.Run("recovery_latches", testEvac269Latches)
}

type evac269WorkerCall struct {
	App, Method, Verb, ContentType string
	Body                           []byte
	At                             time.Time
}

type evac269PauseRig struct {
	srv *Server
	reg *genregistry.ProcessRegistryActor
	rpc *evac269RPC
	ref registry.ShutdownTaskRef
	raw json.RawMessage
}

func newEvac269PauseRig(t *testing.T, invoke func(context.Context, evac269WorkerCall) ([]byte, error)) evac269PauseRig {
	t.Helper()
	reg := newEvac269Registry(t)
	ref := evac269Claim(t, reg, evac269Task, "arm64", evac269Process)
	sibling := evac269Claim(t, reg, "sibling-task", "amd64", evac269Sibling)
	rpc := &evac269RPC{
		states: map[string]json.RawMessage{
			ref.TaskID:     evac269RunningState(ref, evac269Process),
			sibling.TaskID: evac269RunningState(sibling, evac269Sibling),
		},
		worker: func(ctx context.Context, app, method, verb string, data *daprclient.DataContent) ([]byte, error) {
			return invoke(ctx, evac269WorkerCall{app, method, verb, data.ContentType, slices.Clone(data.Data), time.Now()})
		},
	}
	srv, _ := newEvac269Server(t, reg, rpc)
	require.Len(t, evac269Processes(t, reg).Leases, 2)
	return evac269PauseRig{srv, reg, rpc, ref, evac269Payload(t, registry.WorkerEventShutdownRequested, ref, sibling)}
}

func beginEvac269Callback(ctx context.Context, f evac269PauseRig) <-chan *httptest.ResponseRecorder {
	ack := make(chan *httptest.ResponseRecorder, 1)
	go func() { ack <- evac269Callback(f.srv, ctx, f.raw) }()
	return ack
}

func evac269RunningState(ref registry.ShutdownTaskRef, process string) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"found":true,"status":"RUNNING","generation":%d,"attempt":%d,"process_id":%q,"app_id":%q,"lease_id":%q,"lease_key":%q}`,
		ref.Generation, ref.Attempt, process, evac269App, ref.LeaseID, ref.LeaseKey))
}

func awaitEvac269[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(time.Minute):
		t.Fatal("timed out waiting for evacuation")
		var zero T
		return zero
	}
}

func requireEvac269WorkerPause(t *testing.T, call evac269WorkerCall, ref registry.ShutdownTaskRef) {
	t.Helper()
	require.Equal(t, evac269App, call.App)
	require.Equal(t, "pause_task", call.Method)
	require.Equal(t, http.MethodPost, call.Verb)
	require.Equal(t, "application/json", call.ContentType)
	var req worker.ControlTaskReq
	require.NoError(t, json.Unmarshal(call.Body, &req))
	require.Equal(t, ref.TaskID, req.TaskID)
	require.Equal(t, ref.Generation, req.Generation)
	require.Equal(t, ref.Attempt, req.Attempt)
	require.Equal(t, ref.LeaseID, req.LeaseID)
	require.Equal(t, evac269Process, req.ProcessID, "the app ID is shared by both processes")
}

func (f evac269PauseRig) requireActorPause(t *testing.T) {
	t.Helper()
	writes := f.rpc.writes()
	require.Len(t, writes, 1)
	require.Equal(t, evac269Task, writes[0].ActorID)
	require.Equal(t, "PauseTask", writes[0].Method)
	var req task.PauseTaskReq
	require.NoError(t, json.Unmarshal(writes[0].Data, &req))
	require.Equal(t, evac269Task, req.TaskID)
	require.EqualValues(t, evac269Gen, req.Generation)
	require.Equal(t, task.PauseSourceEvacuation, req.Source)
	require.Equal(t, evac269Process, req.ExpectedProcessID)
}

func evac269Handoff(ctx context.Context, gate <-chan struct{}) ([]byte, error) {
	select {
	case <-gate:
		return []byte(`{"accepted":true,"found":true,"process_id":"draining-process"}`), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func testEvac269Ordering(t *testing.T) {
	calls := make(chan evac269WorkerCall, 8)
	release := make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	defer finish()
	f := newEvac269PauseRig(t, func(ctx context.Context, call evac269WorkerCall) ([]byte, error) {
		calls <- call
		return evac269Handoff(ctx, release)
	})
	ack := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel() // The request context ends at ACK; evacuation must survive it.
		ack <- evac269Callback(f.srv, ctx, f.raw)
	}()
	synctest.Wait()
	// PENDING_IMPL: ACK while /pause_task is blocked, then exactly one actor pause after handoff.
	if os.Getenv(evac269RunPending) != "1" {
		t.Skip("pending implementation in next worker")
	}
	select {
	case resp := <-ack:
		requireEvac269Ack(t, resp, common.SubscriptionResponseStatusSuccess)
	default:
		t.Fatal("PubSub callback waited for the blocked worker handoff")
	}
	requireEvac269WorkerPause(t, awaitEvac269(t, calls), f.ref)
	for _, proc := range evac269Processes(t, f.reg).Processes {
		require.Equal(t, proc.ProcessID == evac269Process, slices.Contains(proc.Taints, registry.TaintShuttingDown))
	}
	dup := make(chan *httptest.ResponseRecorder, 1)
	go func() { dup <- evac269Callback(f.srv, t.Context(), f.raw) }()
	synctest.Wait()
	select {
	case resp := <-dup:
		requireEvac269Ack(t, resp, common.SubscriptionResponseStatusSuccess)
	default:
		t.Fatal("duplicate delivery waited for the blocked worker handoff")
	}
	require.Empty(t, f.rpc.writes(), "TaskActor cannot release the lease while the worker is checkpointing")
	require.Empty(t, calls, "duplicate delivery or foreign lease started another worker RPC")
	finish()
	synctest.Wait()
	f.requireActorPause(t)
	require.Empty(t, calls)
}

func testEvac269Timeout(t *testing.T) {
	failures := make(chan time.Time, 2)
	calls := make(chan evac269WorkerCall, 8)
	release := make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	defer finish()
	var mu sync.Mutex
	n := 0
	f := newEvac269PauseRig(t, func(ctx context.Context, call evac269WorkerCall) ([]byte, error) {
		mu.Lock()
		n++
		attempt := n
		mu.Unlock()
		calls <- call
		if attempt > 2 {
			return evac269Handoff(ctx, release)
		}
		// A long worker turn outlasts two service-invocation deadlines.
		timer := time.NewTimer(10 * time.Second)
		defer timer.Stop()
		select {
		case <-ctx.Done():
		case <-timer.C:
		}
		failures <- time.Now()
		return nil, status.Error(codes.DeadlineExceeded, "worker has not finished checkpointing")
	})
	ack := beginEvac269Callback(t.Context(), f)
	synctest.Wait()
	// PENDING_IMPL: wrapped Dapr deadline errors retry with backoff until worker handoff.
	if os.Getenv(evac269RunPending) != "1" {
		t.Skip("pending implementation in next worker")
	}
	requireEvac269Ack(t, awaitEvac269(t, ack), common.SubscriptionResponseStatusSuccess)
	requireEvac269WorkerPause(t, awaitEvac269(t, calls), f.ref)
	for range 2 {
		failedAt := awaitEvac269(t, failures)
		next := awaitEvac269(t, calls)
		requireEvac269WorkerPause(t, next, f.ref)
		require.True(t, next.At.After(failedAt), "retry must wait after the failed invocation")
		require.Empty(t, f.rpc.writes(), "timeout must not release the task lease")
	}
	require.Len(t, evac269Processes(t, f.reg).Leases, 2)
	finish()
	synctest.Wait()
	f.requireActorPause(t)
	require.Empty(t, calls)
}

func testEvac269Stop(t *testing.T) {
	entered := make(chan struct{}, 1)
	canceled := make(chan struct{}, 1)
	release := make(chan struct{})
	defer close(release)
	f := newEvac269PauseRig(t, func(ctx context.Context, _ evac269WorkerCall) ([]byte, error) {
		entered <- struct{}{}
		body, err := evac269Handoff(ctx, release)
		if err != nil {
			canceled <- struct{}{}
		}
		return body, err
	})
	ack := beginEvac269Callback(t.Context(), f)
	synctest.Wait()
	// PENDING_IMPL: stopping the server cancels in-flight worker RPCs without pausing the actor.
	if os.Getenv(evac269RunPending) != "1" {
		t.Skip("pending implementation in next worker")
	}
	requireEvac269Ack(t, awaitEvac269(t, ack), common.SubscriptionResponseStatusSuccess)
	awaitEvac269(t, entered)
	stopCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	require.NoError(t, f.srv.Stop(stopCtx))
	awaitEvac269(t, canceled)
	synctest.Wait()
	require.Empty(t, f.rpc.writes())
	require.Empty(t, entered, "Stop must not leave a retry loop running")
}

func testEvac269Idle(t *testing.T) {
	reg := newEvac269Registry(t)
	rpc := &evac269RPC{}
	srv, _ := newEvac269Server(t, reg, rpc)
	sibling := evac269Claim(t, reg, "sibling-task", "amd64", evac269Sibling)
	before := evac269Processes(t, reg)
	require.Len(t, before.Processes, 2)
	require.Len(t, before.Leases, 1)
	requested := evac269Payload(t, registry.WorkerEventShutdownRequested)
	require.NotContains(t, string(requested), `"active_tasks"`)
	requireEvac269Ack(t, evac269Callback(srv, t.Context(), requested), common.SubscriptionResponseStatusSuccess)
	done := evac269Callback(srv, t.Context(), evac269Payload(t, registry.WorkerEventShutdownCompleted))
	requireEvac269Ack(t, done, common.SubscriptionResponseStatusSuccess)
	// PENDING_IMPL: idle shutdown removes the process without touching the sibling lease.
	if os.Getenv(evac269RunPending) != "1" {
		t.Skip("pending implementation in next worker")
	}
	requireEvac269Archived(t, reg)
	after := evac269Processes(t, reg)
	require.Len(t, after.Leases, 1)
	require.Equal(t, sibling.LeaseID, after.Leases[0].LeaseID)
	require.Empty(t, rpc.writes())
}

func testEvac269OutOfOrder(t *testing.T) {
	for _, reason := range []string{registry.ArchiveRejectedNotShuttingDown, registry.ArchiveRejectedActiveSlots} {
		t.Run(reason, func(t *testing.T) {
			reg := newEvac269Registry(t)
			var held registry.ShutdownTaskRef
			if reason == registry.ArchiveRejectedActiveSlots {
				held = evac269Claim(t, reg, evac269Task, "arm64", evac269Process)
				evac269MarkShuttingDown(t, reg)
			}
			rejected, err := reg.ArchiveShutdownWorker(t.Context(), &registry.ArchiveShutdownWorkerReq{ProcessID: evac269Process})
			require.NoError(t, err)
			require.False(t, rejected.Archived)
			require.Equal(t, reason, rejected.Reason)
			rpc := &evac269RPC{states: evac269RecoveryStates()}
			srv, d := newEvac269Server(t, reg, rpc)
			done := evac269Payload(t, registry.WorkerEventShutdownCompleted, evac269RecoveryRef(evac269Task))
			retry, err := srv.HandleWorkerShutdownEvent(t.Context(), done)
			// PENDING_IMPL: both archive rejections are PubSub RETRY; neither may resume a task.
			if os.Getenv(evac269RunPending) != "1" {
				t.Skip("pending implementation in next worker")
			}
			require.True(t, retry, "archive verdict %q: %v", reason, err)
			requireEvac269Ack(t, evac269Callback(srv, t.Context(), done), common.SubscriptionResponseStatusRetry)
			require.Len(t, evac269Processes(t, reg).Processes, 2)
			require.Empty(t, rpc.writes())
			require.Empty(t, d.wakeChannel())
			if held.LeaseID != "" {
				released, err := reg.ReleaseSlot(t.Context(), &registry.ReleaseSlotReq{LeaseID: held.LeaseID, LeaseKey: held.LeaseKey})
				require.NoError(t, err)
				require.True(t, released.Released)
			} else {
				requested := evac269Payload(t, registry.WorkerEventShutdownRequested)
				requireEvac269Ack(t, evac269Callback(srv, t.Context(), requested), common.SubscriptionResponseStatusSuccess)
			}
			requireEvac269Ack(t, evac269Callback(srv, t.Context(), done), common.SubscriptionResponseStatusSuccess)
			requireEvac269Archived(t, reg)
			requireEvac269Resume(t, rpc, d)
		})
	}
}

func evac269RecoveryRef(id string) registry.ShutdownTaskRef {
	return registry.ShutdownTaskRef{TaskID: id, Generation: evac269Gen, Attempt: evac269Attempt, LeaseID: "old-lease/" + id, LeaseKey: "old-claim/" + id}
}

func evac269RecoveryStates() map[string]json.RawMessage {
	return map[string]json.RawMessage{
		evac269Task:     json.RawMessage(`{"found":true,"status":"PAUSED","generation":17,"attempt":2,"pause_source":"evacuation","evacuation_process_id":"draining-process"}`),
		"manual":        json.RawMessage(`{"found":true,"status":"PAUSED","generation":17,"manual_paused":true,"pause_source":"manual"}`),
		"legacy-manual": json.RawMessage(`{"found":true,"status":"PAUSED","generation":17,"manual_paused":true}`),
		"foreign":       json.RawMessage(`{"found":true,"status":"PAUSED","generation":17,"pause_source":"evacuation","evacuation_process_id":"replacement-process"}`),
		"waiting":       json.RawMessage(`{"found":true,"status":"WAITING_HUMAN","generation":17,"pending_decision_id":"decision-1"}`),
		"estop":         json.RawMessage(`{"found":true,"status":"PAUSED","generation":17,"pause_source":"estop","manual_paused":true,"estop_generation":4}`),
	}
}

func requireEvac269Resume(t *testing.T, rpc *evac269RPC, d *Dispatcher) {
	t.Helper()
	writes := rpc.writes()
	require.Len(t, writes, 1, "only the matching evacuation pause may receive ResumeTask")
	call := writes[0]
	require.Equal(t, evac269Task, call.ActorID)
	require.Equal(t, "ResumeTask", call.Method)
	var req task.ResumeTaskReq
	require.NoError(t, json.Unmarshal(call.Data, &req))
	require.Equal(t, evac269Task, req.TaskID)
	require.EqualValues(t, evac269Gen, req.Generation)
	require.Equal(t, task.PauseSourceEvacuation, req.Source)
	require.Equal(t, evac269Process, req.EvacuationProcessID)
	d.mu.Lock()
	tracked, ok := d.tracked[evac269Task]
	var generation uint64
	if ok {
		generation = tracked.generation
	}
	count := len(d.tracked)
	d.mu.Unlock()
	require.Equal(t, 1, count)
	require.True(t, ok, "every successful ResumeTask must track the task for placement")
	require.EqualValues(t, evac269Gen, generation)
	select {
	case <-d.wakeChannel():
	default:
		t.Fatal("successful evacuation resume must wake placement without waiting for the periodic tick")
	}
}

func testEvac269Recovery(t *testing.T) {
	reg := newEvac269Registry(t)
	evac269MarkShuttingDown(t, reg)
	rpc := &evac269RPC{states: evac269RecoveryStates()}
	srv, d := newEvac269Server(t, reg, rpc) // This instance has never received shutdown_requested.
	require.Empty(t, d.tracked)
	require.Empty(t, d.wakeChannel())
	paused, err := srv.cfg.Tasks.GetTask(t.Context(), &task.GetTaskReq{TaskID: evac269Task, Generation: evac269Gen})
	require.NoError(t, err)
	require.True(t, paused.Found)
	require.Equal(t, model.TaskStatusPaused, paused.Status)
	require.Equal(t, task.PauseSourceEvacuation, paused.PauseSource)
	refs := []registry.ShutdownTaskRef{evac269RecoveryRef(evac269Task)}
	for _, id := range []string{"manual", "legacy-manual", "foreign", "waiting", "estop", "missing", evac269Task} {
		refs = append(refs, evac269RecoveryRef(id))
	}
	done := evac269Payload(t, registry.WorkerEventShutdownCompleted, refs...)
	resp := evac269Callback(srv, t.Context(), done)
	// PENDING_IMPL: recover from ActiveTasks alone, with provenance, dispatch registration and wake.
	if os.Getenv(evac269RunPending) != "1" {
		t.Skip("pending implementation in next worker")
	}
	requireEvac269Ack(t, resp, common.SubscriptionResponseStatusSuccess)
	requireEvac269Archived(t, reg)
	requireEvac269Resume(t, rpc, d)
	requireEvac269Ack(t, evac269Callback(srv, t.Context(), done), common.SubscriptionResponseStatusSuccess)
	require.Len(t, rpc.writes(), 1, "redelivery must not resume an already queued task")
	require.Empty(t, d.wakeChannel(), "redelivery must not nudge dispatch a second time")
}

func testEvac269Latches(t *testing.T) {
	for _, emergency := range []bool{false, true} {
		name := "AutoResumeBlocked"
		if emergency {
			name = "EmergencyStop"
		}
		t.Run(name, func(t *testing.T) {
			reg := newEvac269Registry(t)
			evac269MarkShuttingDown(t, reg)
			if emergency {
				_, err := reg.SetEmergencyStop(t.Context(), &registry.SetEmergencyStopReq{Enabled: true, Generation: 1})
				require.NoError(t, err)
			} else {
				_, err := reg.SetAutoResumeBlocked(t.Context(), &registry.SetAutoResumeBlockedReq{Blocked: true})
				require.NoError(t, err)
			}
			latches, err := reg.GetAutoResumeBlocked(t.Context(), &registry.GetAutoResumeBlockedReq{})
			require.NoError(t, err)
			require.Equal(t, !emergency, latches.Blocked)
			require.Equal(t, emergency, latches.EmergencyStop)
			rpc := &evac269RPC{states: evac269RecoveryStates()}
			srv, d := newEvac269Server(t, reg, rpc)
			resp := evac269Callback(srv, t.Context(), evac269Payload(t, registry.WorkerEventShutdownCompleted, evac269RecoveryRef(evac269Task)))
			// PENDING_IMPL: either persisted latch independently blocks resume and dispatch, not archive.
			if os.Getenv(evac269RunPending) != "1" {
				t.Skip("pending implementation in next worker")
			}
			requireEvac269Ack(t, resp, common.SubscriptionResponseStatusSuccess)
			requireEvac269Archived(t, reg)
			require.Empty(t, rpc.writes())
			require.Empty(t, d.tracked)
			require.Empty(t, d.wakeChannel())
		})
	}
}
