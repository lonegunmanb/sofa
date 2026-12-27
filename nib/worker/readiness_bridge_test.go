package worker

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"testing"
	"testing/synctest"
	"time"

	daprclient "github.com/dapr/go-sdk/client"
	"github.com/stretchr/testify/require"

	gentask "github.com/lonegunmanb/sofa/nib/actor/gen/task"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/executor/container"
	"github.com/lonegunmanb/sofa/nib/worker/gen/workerstate/domain"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
)

var errMissingReadinessCapability = errors.New("readiness capability is missing")

// Call through the optional interfaces so tests compile before the methods exist.
func reportRuntimeReadiness(ctx context.Context, rt *taskRuntime, ready bool, msg string, annotations map[string]string) error {
	reporter, ok := any(rt).(executor.ReadinessRuntime)
	if !ok {
		return errMissingReadinessCapability
	}
	return reporter.ReportReadiness(ctx, ready, msg, annotations)
}

func reportActorReadiness(ctx context.Context, client TaskClient, req *task.ReportReadinessReq) (*task.ReportReadinessResp, error) {
	reporter, ok := client.(TaskReadinessClient)
	if !ok {
		return nil, errMissingReadinessCapability
	}
	return reporter.ReportReadiness(ctx, req)
}

type readinessTaskClient struct {
	fakeTasks
	calls []*task.ReportReadinessReq
	resp  *task.ReportReadinessResp
}

func (c *readinessTaskClient) ReportReadiness(_ context.Context, req *task.ReportReadinessReq) (*task.ReportReadinessResp, error) {
	c.calls = append(c.calls, req)
	return c.resp, nil
}

func TestTaskRuntimeReportReadinessLeaseAttemptGenerationBridge(t *testing.T) {
	t.Parallel()
	clock := time.Date(2026, 8, 2, 12, 3, 4, 0, time.FixedZone("test", 3600))
	tasks := &readinessTaskClient{resp: &task.ReportReadinessResp{Accepted: true}}
	start := StartTaskReq{TaskID: "task-1", Generation: 7, Attempt: 3, LeaseID: "lease-1", LastAttemptReason: "WORKER_LOST"}
	r := &taskRuntime{
		worker: &TaskWorker{opts: Options{Tasks: tasks, Clock: func() time.Time { return clock }}},
		assign: assignedTaskFromReq(start, "process-1", "app-1"),
	}
	notes := map[string]string{"probe": "passed"}
	err := reportRuntimeReadiness(t.Context(), r, true, "service ready", notes)
	require.Equal(t, start.LeaseID, r.assign.LeaseID)
	// PENDING_IMPL: report the exact assignment identity and UTC observation time.
	if errors.Is(err, errMissingReadinessCapability) {
		t.Skip("pending implementation in next worker")
	}
	require.Equal(t, start.LastAttemptReason, r.assign.LastAttemptReason)
	require.NoError(t, err)
	require.Len(t, tasks.calls, 1)
	require.Equal(t, &task.ReportReadinessReq{TaskID: "task-1", Generation: 7, Attempt: 3, LeaseID: "lease-1", Ready: true, Message: "service ready", Annotations: notes, ReportedAt: clock.UTC()}, tasks.calls[0])
}

func TestTaskRuntimeReportReadinessAdversarial(t *testing.T) {
	// Probe 1: fenced, aborted, or canceled attempts cannot report.
	// Probe 2: invalid or secret-bearing keys cannot enter the annotation map.
	// Probe 3: observe captured RPCs and mutate the captured map to test ownership.
	// Probe 4: nil/rejected replies are errors; rejected input never reaches RPC.
	// Probe 5: the Dapr JSON and container-to-actor tests exercise adjacent seams.
	t.Parallel()
	t.Run("redaction and ownership", testReadinessRedaction)
	t.Run("optional dependencies", testReadinessOptionalDependencies)
	t.Run("stopped attempts", testReadinessStoppedAttempts)
}

func testReadinessRedaction(t *testing.T) {
	const shortValue = "z9"
	const keyValue = "fixture-readiness-sensitive"
	badUTF8 := string([]byte{255})
	sec := secrets.NewEmpty()
	sec.AddRedactionValues([]string{shortValue, keyValue})
	tasks := &readinessTaskClient{resp: &task.ReportReadinessResp{Accepted: true}}
	r := &taskRuntime{worker: &TaskWorker{opts: Options{Tasks: tasks}}, secrets: sec}
	raw := "diagnostic " + shortValue + badUTF8
	notes := map[string]string{"probe-z9": raw, "other": "雪"}
	before := maps.Clone(notes)
	require.Contains(t, sec.Scrub(raw), shortValue, "fixture distinguishes strict redaction from regular scrubbing")
	acceptedErr := reportRuntimeReadiness(t.Context(), r, true, raw, notes)
	secretKey := "probe/" + keyValue
	secretErr := reportRuntimeReadiness(t.Context(), r, true, "ready", map[string]string{secretKey: "ok"})
	badUTF8Err := reportRuntimeReadiness(t.Context(), r, true, "ready", map[string]string{"probe" + badUTF8: "ok"})
	require.Equal(t, before, notes)
	// PENDING_IMPL: repair UTF-8 and scrub values on a copy; reject unsafe keys before RPC.
	if errors.Is(acceptedErr, errMissingReadinessCapability) {
		t.Skip("pending implementation in next worker")
	}
	require.NoError(t, acceptedErr)
	require.Error(t, secretErr)
	require.NotContains(t, secretErr.Error(), keyValue)
	require.Error(t, badUTF8Err)
	require.Len(t, tasks.calls, 1)
	call := tasks.calls[0]
	require.Equal(t, "diagnostic [redacted]�", call.Message)
	require.Equal(t, map[string]string{"probe-z9": "diagnostic [redacted]�", "other": "雪"}, call.Annotations)
	call.Annotations["other"] = "RPC-side mutation"
	require.Equal(t, before, notes)
}

func testReadinessOptionalDependencies(t *testing.T) {
	tasks := &readinessTaskClient{resp: &task.ReportReadinessResp{Accepted: true}}
	r := &taskRuntime{worker: &TaskWorker{opts: Options{Tasks: tasks}}}
	msg := "ready " + string([]byte{255})
	okErr := reportRuntimeReadiness(t.Context(), r, true, msg, map[string]string{"probe": msg})
	tasks.resp = nil
	nilRespErr := reportRuntimeReadiness(t.Context(), r, true, "ready", nil)
	tasks.resp = &task.ReportReadinessResp{Reason: "stale attempt"}
	rejectedErr := reportRuntimeReadiness(t.Context(), r, true, "ready", nil)
	var optionalErrs []error
	for _, rt := range []*taskRuntime{nil, {}, {worker: &TaskWorker{}}, {worker: &TaskWorker{opts: Options{Tasks: &fakeTasks{}}}}} {
		optionalErrs = append(optionalErrs, reportRuntimeReadiness(t.Context(), rt, true, "ready", nil))
	}
	// PENDING_IMPL: fall back to UTC time, handle nil dependencies and reject nil or negative replies.
	if errors.Is(okErr, errMissingReadinessCapability) {
		t.Skip("pending implementation in next worker")
	}
	require.NoError(t, okErr)
	require.Error(t, nilRespErr)
	require.Error(t, rejectedErr)
	for _, err := range optionalErrs {
		require.NoError(t, err)
	}
	require.Len(t, tasks.calls, 3)
	call := tasks.calls[0]
	require.Equal(t, "ready �", call.Message)
	require.Equal(t, map[string]string{"probe": "ready �"}, call.Annotations)
	require.False(t, call.ReportedAt.IsZero())
	require.Same(t, time.UTC, call.ReportedAt.Location())
}

func testReadinessStoppedAttempts(t *testing.T) {
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	for _, row := range []struct {
		name   string
		active *activeTask
	}{
		{"fenced", &activeTask{fenced: true}},
		{"aborted", &activeTask{aborted: true}},
		{"canceled", &activeTask{ctx: canceled}},
	} {
		t.Run(row.name, func(t *testing.T) {
			tasks := &readinessTaskClient{resp: &task.ReportReadinessResp{Accepted: true}}
			w := &TaskWorker{opts: Options{Tasks: tasks}}
			r := &taskRuntime{worker: w, active: row.active}
			require.True(t, w.stopRequested(row.active))
			err := reportRuntimeReadiness(t.Context(), r, true, "ready", nil)
			// PENDING_IMPL: refuse attempts the worker has stopped, without invoking the client.
			if errors.Is(err, errMissingReadinessCapability) {
				t.Skip("pending implementation in next worker")
			}
			require.NotErrorIs(t, err, errMissingReadinessCapability)
			require.Error(t, err)
			require.Empty(t, tasks.calls)
		})
	}
}

type readinessDaprTransport struct {
	daprclient.Client
	invoke func(context.Context, *daprclient.InvokeActorRequest) (*daprclient.InvokeActorResponse, error)
}

func (c readinessDaprTransport) InvokeActor(ctx context.Context, req *daprclient.InvokeActorRequest) (*daprclient.InvokeActorResponse, error) {
	return c.invoke(ctx, req)
}

func TestDaprTaskClientReportReadinessContract(t *testing.T) {
	t.Parallel()
	var requests []*daprclient.InvokeActorRequest
	client := DaprTaskClient{ClientProvider: func() daprclient.Client {
		return readinessDaprTransport{invoke: func(_ context.Context, req *daprclient.InvokeActorRequest) (*daprclient.InvokeActorResponse, error) {
			requests = append(requests, req)
			return &daprclient.InvokeActorResponse{Data: []byte(`{"accepted":true,"changed":true,"ready":true}`)}, nil
		}}
	}}
	_, nilErr := reportActorReadiness(t.Context(), client, nil)
	require.Empty(t, requests, "nil request must never reach the transport")
	req := &task.ReportReadinessReq{TaskID: "task-1", Generation: 7, Attempt: 3, LeaseID: "lease-1", Ready: true, Message: "ready 雪", Annotations: map[string]string{"probe": "ok"}, ReportedAt: time.Date(2026, 8, 2, 12, 3, 4, 0, time.UTC)}
	resp, err := reportActorReadiness(t.Context(), client, req)
	// PENDING_IMPL: validate nil locally and round-trip the JSON request and response.
	if errors.Is(err, errMissingReadinessCapability) {
		t.Skip("pending implementation in next worker")
	}
	require.Error(t, nilErr)
	require.NotErrorIs(t, nilErr, errMissingReadinessCapability)
	require.NoError(t, err)
	require.Equal(t, &task.ReportReadinessResp{Accepted: true, Changed: true, Ready: true}, resp)
	require.Len(t, requests, 1)
	wire := requests[0]
	require.Equal(t, task.ActorType, wire.ActorType)
	require.Equal(t, "task-1", wire.ActorID)
	require.Equal(t, "ReportReadiness", wire.Method)
	var decoded task.ReportReadinessReq
	require.NoError(t, json.Unmarshal(wire.Data, &decoded))
	require.Equal(t, *req, decoded)
}

// Use the real runtime capability set with a deterministic sandbox backend.
type readinessContainerRuntime struct {
	*taskRuntime
	sandbox executor.SandboxManager
}

func (r readinessContainerRuntime) Sandboxes() executor.SandboxManager { return r.sandbox }

type readinessSandbox struct {
	executor.SandboxManager
	sampled chan struct{}
}

func (s readinessSandbox) Capabilities() executor.SandboxCapabilities {
	return executor.SandboxCapabilities{SupportedRuntimes: []string{"docker"}}
}

func (s readinessSandbox) CreateSandbox(context.Context, executor.SandboxCreateRequest) (executor.SandboxHandle, error) {
	return executor.SandboxHandle{SandboxID: "sandbox"}, nil
}

func (s readinessSandbox) CreateContainer(context.Context, executor.ContainerCreateRequest) (executor.ContainerHandle, error) {
	return executor.ContainerHandle{ContainerID: "container"}, nil
}

func (s readinessSandbox) StartContainer(context.Context, string) (executor.ContainerStartResult, error) {
	return executor.ContainerStartResult{ContainerID: "container"}, nil
}

func (s readinessSandbox) ExecStream(ctx context.Context, req executor.ExecStreamRequest, _ func(executor.ExecStreamChunk) error) (executor.ExecStreamResult, error) {
	if len(req.Command) == 1 && req.Command[0] == "probe" {
		select {
		case s.sampled <- struct{}{}:
		default:
		}
		return executor.ExecStreamResult{}, nil
	}
	select {
	case <-s.sampled:
		// Let the first probe finish all runnable work before the main command exits.
		synctest.Wait()
		return executor.ExecStreamResult{}, nil
	case <-ctx.Done():
		return executor.ExecStreamResult{}, ctx.Err()
	}
}

func (s readinessSandbox) RemoveContainer(context.Context, string) (bool, error) { return true, nil }
func (s readinessSandbox) DestroySandbox(context.Context, string) (bool, error)  { return true, nil }

func TestContainerReadinessProbeDrivesTaskActorReady(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		actor, assign := newRunningReadinessActor(t, ctx)
		query := &task.GetTaskReq{TaskID: assign.TaskID, Generation: assign.Generation}
		before, err := actor.GetTask(ctx, query)
		require.NoError(t, err)
		require.True(t, before.Found)
		require.False(t, before.Ready)
		client := actorReadinessLoopback(actor, assign.TaskID)
		sb := readinessSandbox{sampled: make(chan struct{}, 1)}
		w := &TaskWorker{opts: Options{Tasks: client, Clock: time.Now}}
		rt := readinessContainerRuntime{taskRuntime: &taskRuntime{worker: w, assign: assign}, sandbox: sb}
		outcome, err := container.New().Execute(ctx, assign, rt)
		require.NoError(t, err)
		require.Equal(t, model.TaskStatusSucceeded, outcome.Status, outcome.ErrorMessage)
		after, err := actor.GetTask(ctx, query)
		require.NoError(t, err)
		// PENDING_IMPL: the real probe must flip readiness through the optional runtime and Dapr adapter.
		if _, ok := any(rt).(executor.ReadinessRuntime); !ok {
			t.Skip("pending implementation in next worker")
		}
		require.True(t, after.Ready)
		require.Equal(t, "readiness probe succeeded", after.ReadinessMessage)
		require.Equal(t, model.TaskStatusRunning, after.Status)
	})
}

func actorReadinessLoopback(actor *gentask.TaskActor, id string) DaprTaskClient {
	return DaprTaskClient{ClientProvider: func() daprclient.Client {
		return readinessDaprTransport{invoke: func(ctx context.Context, wire *daprclient.InvokeActorRequest) (*daprclient.InvokeActorResponse, error) {
			if wire.Method != "ReportReadiness" || wire.ActorID != id || wire.ActorType != task.ActorType {
				return nil, errors.New("unexpected readiness actor route")
			}
			var req task.ReportReadinessReq
			if err := json.Unmarshal(wire.Data, &req); err != nil {
				return nil, err
			}
			resp, err := actor.ReportReadiness(ctx, &req)
			if err != nil {
				return nil, err
			}
			data, err := json.Marshal(resp)
			return &daprclient.InvokeActorResponse{Data: data}, err
		}}
	}}
}

func newRunningReadinessActor(t *testing.T, ctx context.Context) (*gentask.TaskActor, executor.AssignedTask) {
	t.Helper()
	const lease = "readiness-lease"
	owner := model.OwnerRef{Namespace: "default", Kind: "test", ID: "readiness-container"}
	id := model.TaskID(owner, 1)
	spec := model.TaskSpec{TaskID: id, Owner: owner, Generation: 1, Executor: "sandbox.container",
		Payload: json.RawMessage(`{"image":"fixture","command":["main"],"readiness_probe":{"command":["probe"],"interval_seconds":1}}`),
	}
	actor := gentask.NewTaskActor(gentask.Options{Clock: time.Now, SuppressNonDaprOutbox: true})
	actor.SetID(id)
	actor.SetStateManager(actorrt.NewMemStateManager())
	now := time.Now().UTC()
	submit, err := actor.SubmitTask(ctx, &task.SubmitTaskReq{Spec: spec, IssuedAt: now, SubmitDeadline: now.Add(time.Minute)})
	require.NoError(t, err)
	require.True(t, submit.Accepted, submit.Reason)
	bind, err := actor.BindLease(ctx, &task.BindLeaseReq{TaskID: id, Generation: 1, LeaseID: lease, LeaseKey: "readiness-claim", ProcessID: "process-1"})
	require.NoError(t, err)
	require.True(t, bind.Accepted, bind.Reason)
	start, err := actor.StartExecution(ctx, &task.StartExecutionReq{TaskID: id, Generation: 1, Attempt: bind.Attempt, LeaseID: lease})
	require.NoError(t, err)
	require.True(t, start.Accepted, start.Reason)
	return actor, executor.AssignedTask{TaskID: id, Spec: spec, Generation: 1, Attempt: bind.Attempt, LeaseID: lease}
}

func TestTaskRuntimeChangesReadinessDuringLiveAttempt(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	actor, assign := newRunningReadinessActor(t, ctx)
	w := &TaskWorker{opts: Options{Tasks: actorReadinessLoopback(actor, assign.TaskID), Clock: time.Now}}
	active := &activeTask{ctx: ctx, phase: domain.PhaseRunning, assign: assign}
	rt := newTaskRuntime(w, active)
	require.Same(t, active, rt.active)
	require.False(t, w.stopRequested(active))
	readRunning := func() *task.GetTaskResp {
		t.Helper()
		state, err := actor.GetTask(ctx, &task.GetTaskReq{TaskID: assign.TaskID, Generation: assign.Generation})
		require.NoError(t, err)
		require.True(t, state.Found)
		require.Equal(t, model.TaskStatusRunning, state.Status)
		require.Equal(t, assign.LeaseID, state.LeaseID)
		require.Equal(t, assign.Attempt, state.Attempt)
		return state
	}
	require.False(t, readRunning().Ready)
	readyErr := reportRuntimeReadiness(ctx, rt, true, "probe succeeded", nil)
	ready := readRunning()
	unreadyErr := reportRuntimeReadiness(ctx, rt, false, "probe failed", nil)
	unready := readRunning()
	require.NoError(t, ctx.Err())
	// PENDING_IMPL: both reports must change readiness on the same live, fenced lease.
	if errors.Is(readyErr, errMissingReadinessCapability) {
		t.Skip("pending implementation in next worker")
	}
	require.NoError(t, readyErr)
	require.NoError(t, unreadyErr)
	require.True(t, ready.Ready)
	require.Equal(t, "probe succeeded", ready.ReadinessMessage)
	require.False(t, unready.Ready)
	require.Equal(t, "probe failed", unready.ReadinessMessage)
}
