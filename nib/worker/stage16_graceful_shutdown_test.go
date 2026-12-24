package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dapr/go-sdk/service/common"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
)

const stage16FixtureToken = "shutdown-app-token"

type stage16ShutdownPublication struct {
	event registry.WorkerShutdownEvent
	wire  []byte
}

type stage16ShutdownPublisher struct {
	calls       chan stage16ShutdownPublication
	failFirst   atomic.Bool
	releaseErr  <-chan struct{}
	firstResult chan error
}

func (p *stage16ShutdownPublisher) PublishShutdownEvent(ctx context.Context, event registry.WorkerShutdownEvent) error {
	wire, err := json.Marshal(event)
	if err != nil {
		return err
	}
	select {
	case p.calls <- stage16ShutdownPublication{event: event, wire: wire}:
	default:
		return errors.New("too many shutdown publications")
	}
	if p.failFirst.Swap(false) {
		select {
		case <-p.releaseErr:
			err = errors.New("fixture PubSub failure")
		case <-ctx.Done():
			err = ctx.Err()
		}
		if p.firstResult != nil {
			p.firstResult <- err
		}
		return err
	}
	return nil
}

func (p *stage16ShutdownPublisher) holdFirstAttempt(t *testing.T) func() {
	t.Helper()
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	t.Cleanup(release)
	p.releaseErr = gate
	p.firstResult = make(chan error, 1)
	p.failFirst.Store(true)
	return release
}

type stage16ShutdownFixture struct {
	w     *TaskWorker
	h     http.Handler
	reg   *fakeRegistry
	tasks *fakeTasks
	pub   *stage16ShutdownPublisher
}

func newStage16ShutdownFixture(t *testing.T, exec executor.TaskExecutor, configure func(*Options)) stage16ShutdownFixture {
	t.Helper()
	reg, tasks := &fakeRegistry{}, &fakeTasks{}
	pub := &stage16ShutdownPublisher{calls: make(chan stage16ShutdownPublication, 32)}
	w := newTestWorkerWithOptions(t, reg, tasks, exec, func(opts *Options) {
		opts.Capacity.MaxConcurrency = 4 // A full worker could hide an admission bug.
		opts.ShutdownPublisher = pub
		if configure != nil {
			configure(opts)
		}
	})
	resp, err := w.RegisterOnce(t.Context())
	require.NoError(t, err)
	require.True(t, resp.Registered)
	return stage16ShutdownFixture{w: w, h: w.MuxWithAppToken(stage16FixtureToken), reg: reg, tasks: tasks, pub: pub}
}

func stage16Receive[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		var zero T
		return zero
	}
}

// The interface assertion keeps the test buildable while the next worker adds
// the public method. Callers exercise existing production paths before skipping.
func (f stage16ShutdownFixture) beginDrain(t *testing.T) (context.CancelFunc, <-chan error) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	shutdown, ok := any(f.w).(interface{ BeginGracefulShutdown(context.Context) error })
	if !ok {
		return cancel, nil
	}
	done := make(chan error, 1)
	go func() { done <- shutdown.BeginGracefulShutdown(ctx) }()
	return cancel, done
}

func (f stage16ShutdownFixture) post(t *testing.T, ctx context.Context, token, path string, payload any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(payload)
	require.NoError(t, err)
	return f.postJSON(ctx, token, path, raw)
}

func (f stage16ShutdownFixture) postJSON(ctx context.Context, token, path string, raw []byte) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, path, bytes.NewReader(raw))
	req.Header.Set(common.APITokenKey, token)
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, req)
	return rec
}

func stage16Control(start StartTaskReq) ControlTaskReq {
	return ControlTaskReq{ProcessID: start.ProcessID, TaskID: start.TaskID, LeaseID: start.LeaseID,
		Generation: start.Generation, Attempt: start.Attempt}
}

func (f stage16ShutdownFixture) requireRequested(t *testing.T) stage16ShutdownPublication {
	t.Helper()
	got := stage16Receive(t, f.pub.calls, "shutdown_requested")
	require.Equal(t, "shutdown_requested", got.event.Kind)
	return got
}

func (f stage16ShutdownFixture) requireNoPublication(t *testing.T) {
	t.Helper()
	select {
	case got := <-f.pub.calls:
		t.Fatalf("unexpected shutdown publication: %s", got.wire)
	default:
	}
}

// With the last active entry still gated, wait for the successful publisher
// call to return and for shutdown to block. Wait does not advance fake time.
func (f stage16ShutdownFixture) requireWaitingDrain(t *testing.T, done <-chan error, active int) stage16ShutdownPublication {
	t.Helper()
	requested := f.requireRequested(t)
	synctest.Wait()
	require.Equal(t, active, f.w.ActiveTasks())
	f.requireNoPublication(t)
	stage16RequireShutdownPending(t, done)
	return requested
}

func stage16RequireShutdownPending(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		t.Fatalf("shutdown returned early: %v", err)
	default:
	}
}

func stage16RequireQuiescentReturn(t *testing.T, done <-chan error) error {
	t.Helper()
	synctest.Wait()
	select {
	case err := <-done:
		return err
	default:
		t.Fatal("shutdown did not return after the transition")
		return nil
	}
}

func TestStage16GracefulShutdown_Idle(t *testing.T) {
	t.Parallel()
	f := newStage16ShutdownFixture(t, noopExec(), nil)
	ping := f.post(t, t.Context(), stage16FixtureToken, "/ping", registry.PingRequest{ProcessID: f.w.ProcessID()})
	require.Equal(t, http.StatusOK, ping.Code, ping.Body.String())
	require.Zero(t, f.w.ActiveTasks())
	_, done := f.beginDrain(t)
	if done == nil {
		t.Skip("pending implementation in next worker")
	}
	requested := f.requireRequested(t)
	require.Equal(t, f.w.ProcessID(), requested.event.ProcessID)
	require.NoError(t, stage16Receive(t, done, "graceful shutdown return"))
	requireCompleteStage16Drain(t, f, requested, nil)
}

func requireCompleteStage16Drain(t *testing.T, f stage16ShutdownFixture, requested stage16ShutdownPublication, refs []registry.ShutdownTaskRef) {
	t.Helper()
	completed := stage16Receive(t, f.pub.calls, "shutdown_completed")
	require.Equal(t, "shutdown_completed", completed.event.Kind)
	for _, got := range []stage16ShutdownPublication{requested, completed} {
		require.NotEmpty(t, got.event.EventID)
		require.Equal(t, requested.event.ProcessID, got.event.ProcessID)
		require.Equal(t, f.w.AppID(), got.event.AppID)
		require.False(t, got.event.Timestamp.IsZero())
		require.ElementsMatch(t, refs, got.event.ActiveTasks)
		var wire map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(got.wire, &wire))
		if len(refs) == 0 {
			require.NotContains(t, wire, "active_tasks")
		} else {
			var rows []map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(wire["active_tasks"], &rows))
			require.Len(t, rows, len(refs))
			for _, row := range rows {
				require.Len(t, row, 5)
				for _, key := range []string{"task_id", "generation", "attempt", "lease_id", "lease_key"} {
					require.Contains(t, row, key)
				}
			}
			var decoded []registry.ShutdownTaskRef
			require.NoError(t, json.Unmarshal(wire["active_tasks"], &decoded))
			require.ElementsMatch(t, refs, decoded)
		}
	}
	require.Zero(t, f.w.ActiveTasks())
	f.requireNoPublication(t)
}

func stage16PauseExecutor(started, paused chan<- struct{}, save <-chan struct{}) executor.TaskExecutor {
	return testExec(func(ctx context.Context, _ executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		close(started)
		select {
		case <-ctx.Done():
			return executor.Outcome{}, ctx.Err()
		case <-rt.PauseRequested():
			close(paused)
		}
		select {
		case <-ctx.Done():
			return executor.Outcome{}, ctx.Err()
		case <-save:
		}
		_, err := rt.Checkpoints().Save(ctx, executor.Checkpoint{Data: []byte(`{"pause":true}`)})
		return executor.Outcome{Status: model.TaskStatusCanceled}, err
	})
}

func TestStage16GracefulShutdown_CooperativePauseSnapshot(t *testing.T) {
	t.Parallel()
	synctest.Test(t, testStage16CooperativePauseSnapshot)
}

func testStage16CooperativePauseSnapshot(t *testing.T) {
	started, paused, save := make(chan struct{}), make(chan struct{}), make(chan struct{})
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	otherStarted, otherPaused, otherSave := make(chan struct{}), make(chan struct{}), make(chan struct{})
	firstExec := stage16PauseExecutor(started, paused, save)
	otherExec := stage16PauseExecutor(otherStarted, otherPaused, otherSave)
	exec := testExec(func(ctx context.Context, assignment executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		if assignment.TaskID == "task/other" {
			return otherExec.Execute(ctx, assignment, rt)
		}
		return firstExec.Execute(ctx, assignment, rt)
	})
	f := newStage16ShutdownFixture(t, exec, func(opts *Options) { opts.BlobStore = store })
	start := startTaskRequest(f.w.ProcessID(), "task/safe", `lease/雪?#"`)
	start.Generation, start.Spec.Generation, start.Attempt = 7, 7, 3
	other := startTaskRequest(f.w.ProcessID(), "task/other", "lease-other")
	for _, req := range []StartTaskReq{start, other} {
		rec := f.post(t, t.Context(), stage16FixtureToken, "/start_task", req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	}
	stage16Receive(t, started, "running executor")
	stage16Receive(t, otherStarted, "second running executor")
	_, done := f.beginDrain(t)
	var requested stage16ShutdownPublication
	if done != nil {
		requested = f.requireWaitingDrain(t, done, 2)
	}

	control := stage16Control(start)
	canceled, cancel := context.WithCancel(t.Context())
	defer cancel()
	// A canceled HTTP response must not cancel the task's checkpoint.
	raw, err := json.Marshal(control)
	require.NoError(t, err)
	first := make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- f.postJSON(canceled, stage16FixtureToken, "/pause_task", raw) }()
	stage16Receive(t, paused, "cooperative pause signal")
	cancel()
	rec := stage16Receive(t, first, "canceled pause response")
	require.Equal(t, http.StatusGatewayTimeout, rec.Code, rec.Body.String())
	require.Equal(t, 2, f.w.ActiveTasks())
	f.requireNoPublication(t)

	close(save)
	for range 2 {
		f.requirePauseHandoff(t, control)
	}
	require.Equal(t, 1, f.w.ActiveTasks())
	f.requireNoPublication(t)
	close(otherSave)
	f.requirePauseHandoff(t, stage16Control(other))
	stage16Receive(t, otherPaused, "second cooperative pause signal")
	require.Zero(t, f.w.ActiveTasks())
	require.Zero(t, f.tasks.completeCount())
	f.tasks.mu.Lock()
	checkpoints := slices.Clone(f.tasks.checkpoints)
	f.tasks.mu.Unlock()
	require.Len(t, checkpoints, 2)
	require.Equal(t, start.LeaseID, checkpoints[0].LeaseID)
	require.Equal(t, other.LeaseID, checkpoints[1].LeaseID)
	if done == nil {
		t.Skip("pending implementation in next worker")
	}
	require.Equal(t, start.ProcessID, requested.event.ProcessID)
	require.NoError(t, stage16RequireQuiescentReturn(t, done))
	requireCompleteStage16Drain(t, f, requested, []registry.ShutdownTaskRef{stage16TaskRef(start), stage16TaskRef(other)})
}

func stage16TaskRef(start StartTaskReq) registry.ShutdownTaskRef {
	return registry.ShutdownTaskRef{TaskID: start.TaskID, Generation: start.Generation, Attempt: start.Attempt,
		LeaseID: start.LeaseID, LeaseKey: start.LeaseKey}
}

func (f stage16ShutdownFixture) requirePauseHandoff(t *testing.T, control ControlTaskReq) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	rec := f.post(t, ctx, stage16FixtureToken, "/pause_task", control)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var reply ControlTaskResp
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &reply))
	require.Equal(t, ControlTaskResp{Accepted: true, Found: true, ProcessID: control.ProcessID}, reply)
}

func TestStage16GracefulShutdown_ReservationExitWakesDrain(t *testing.T) {
	t.Parallel()
	for _, abort := range []bool{false, true} {
		name := "rollback_after_request_cancel"
		if abort {
			name = "abort_before_commit_launch"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { testStage16ReservationExit(t, abort) })
		})
	}
}

func testStage16ReservationExit(t *testing.T, abort bool) {
	t.Helper()
	resolving, release := make(chan struct{}), make(chan struct{})
	resolver := &stage15SecretResolver{fn: func(ctx context.Context, _ model.OwnerRef, _ []model.SecretRef) (*secrets.ResolvedSecrets, error) {
		close(resolving)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-release:
			return secrets.NewEmpty(), nil
		}
	}}
	f := newStage16ShutdownFixture(t, noopExec(), func(opts *Options) { opts.SecretResolver = resolver })
	start := startTaskRequest(f.w.ProcessID(), "reserving", "lease-reserving")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	raw, err := json.Marshal(start)
	require.NoError(t, err)
	started := make(chan *httptest.ResponseRecorder, 1)
	go func() { started <- f.postJSON(ctx, stage16FixtureToken, "/start_task", raw) }()
	stage16Receive(t, resolving, "reservation in secret resolution")
	require.Equal(t, 1, f.w.ActiveTasks())
	require.Empty(t, f.tasks.startSnapshot())
	_, done := f.beginDrain(t)
	if done != nil {
		f.requireWaitingDrain(t, done, 1)
	}

	if abort {
		rec := f.post(t, t.Context(), stage16FixtureToken, "/abort_task", stage16Control(start))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var reply ControlTaskResp
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &reply))
		require.Equal(t, ControlTaskResp{Accepted: true, Found: true, ProcessID: start.ProcessID}, reply)
		require.Equal(t, 1, f.w.ActiveTasks(), "abort must leave the reservation for commit")
		close(release)
	} else {
		cancel()
	}
	rec := stage16Receive(t, started, "reserving HTTP request exit")
	if abort {
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var reply StartTaskResp
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &reply))
		require.Equal(t, StartTaskResp{Accepted: true, ProcessID: start.ProcessID}, reply)
	} else {
		require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
	}
	synctest.Wait()
	require.Zero(t, f.w.ActiveTasks())
	require.Empty(t, f.tasks.startSnapshot())
	if done == nil {
		t.Skip("pending implementation in next worker")
	}
	require.NoError(t, stage16RequireQuiescentReturn(t, done))
	completed := stage16Receive(t, f.pub.calls, "shutdown_completed")
	require.Equal(t, "shutdown_completed", completed.event.Kind)
	f.requireNoPublication(t)
}

func newStage16BusyWorker(t *testing.T, finishAfterCancel <-chan struct{}) (stage16ShutdownFixture, StartTaskReq) {
	t.Helper()
	started := make(chan struct{}, 1)
	f := newStage16ShutdownFixture(t, testExec(func(ctx context.Context, _ executor.AssignedTask, _ executor.Runtime) (executor.Outcome, error) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-ctx.Done()
		if finishAfterCancel != nil {
			<-finishAfterCancel
		}
		return executor.Outcome{Status: model.TaskStatusCanceled}, nil
	}), nil)
	start := startTaskRequest(f.w.ProcessID(), "running", "lease-running")
	rec := f.post(t, t.Context(), stage16FixtureToken, "/start_task", start)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	stage16Receive(t, started, "running executor")
	return f, start
}

func TestStage16GracefulShutdown_HeartbeatSelfFence(t *testing.T) {
	t.Parallel()
	synctest.Test(t, testStage16HeartbeatSelfFence)
}

func testStage16HeartbeatSelfFence(t *testing.T) {
	// Keep executor settlement from supplying the wake due to the fence.
	finish := make(chan struct{})
	defer close(finish)
	f, start := newStage16BusyWorker(t, finish)
	f.reg.heartbeat = func(_ int, req *registry.HeartbeatReq) (*registry.HeartbeatResp, error) {
		if req.ProcessID != start.ProcessID || req.ActiveTasks != 1 {
			return nil, errors.New("heartbeat did not identify the running worker")
		}
		return &registry.HeartbeatResp{FenceRequired: true}, nil
	}
	_, done := f.beginDrain(t)
	if done != nil {
		f.requireWaitingDrain(t, done, 1)
	}
	require.NoError(t, f.w.heartbeatOnce(t.Context()))
	require.Zero(t, f.w.ActiveTasks())
	f.reg.mu.Lock()
	registered := len(f.reg.regs)
	f.reg.mu.Unlock()
	if done == nil {
		require.Equal(t, 2, registered, "fixture must reach the pre-slice re-registration path")
		t.Skip("pending implementation in next worker")
	}
	require.Equal(t, 1, registered, "draining self-fence must not register a new identity")
	require.NoError(t, stage16RequireQuiescentReturn(t, done))
	completed := stage16Receive(t, f.pub.calls, "shutdown_completed")
	require.Equal(t, "shutdown_completed", completed.event.Kind)
	require.Equal(t, start.ProcessID, completed.event.ProcessID)
}

func TestStage16GracefulShutdown_ForceAbort(t *testing.T) {
	t.Parallel()
	synctest.Test(t, testStage16ForceAbort)
}

func testStage16ForceAbort(t *testing.T) {
	f, _ := newStage16BusyWorker(t, nil)
	cancel, done := f.beginDrain(t)
	if done != nil {
		f.requireWaitingDrain(t, done, 1)
	}
	require.Equal(t, 1, f.w.ActiveTasks())
	cancel()
	if done == nil {
		t.Skip("pending implementation in next worker")
	}
	requireStage16ForceReturn(t, done)
	f.requireNoPublication(t)
}

func TestStage16GracefulShutdown_ForceDuringRequestedPublication(t *testing.T) {
	t.Parallel()
	t.Run("blocked_attempt", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) { testStage16ForceDuringPublish(t, false) })
	})
	t.Run("retry_backoff", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) { testStage16ForceDuringPublish(t, true) })
	})
}

func testStage16ForceDuringPublish(t *testing.T, duringBackoff bool) {
	t.Helper()
	f, _ := newStage16BusyWorker(t, nil)
	release := f.pub.holdFirstAttempt(t)
	cancel, done := f.beginDrain(t)
	if done == nil {
		cancel()
		require.Equal(t, 1, f.w.ActiveTasks())
		t.Skip("pending implementation in next worker")
	}
	f.requireRequested(t)
	if duringBackoff {
		release()
		err := stage16Receive(t, f.pub.firstResult, "failed requested attempt")
		require.EqualError(t, err, "fixture PubSub failure")
	}
	// The first call is either held in the publisher or has failed and the
	// retry is blocked in its backoff. Cancel before virtual time can advance.
	synctest.Wait()
	f.requireNoPublication(t)
	stage16RequireShutdownPending(t, done)
	cancel()
	requireStage16ForceReturnWithoutClockAdvance(t, done, release)
	if !duringBackoff {
		select {
		case err := <-f.pub.firstResult:
			require.ErrorIs(t, err, context.Canceled)
		default:
			t.Fatal("in-flight publisher did not return on force cancellation")
		}
	}
	require.Equal(t, 1, f.w.ActiveTasks())
	f.requireNoPublication(t)
}

func requireStage16ForceReturnWithoutClockAdvance(t *testing.T, done <-chan error, release func()) {
	t.Helper()
	synctest.Wait()
	select {
	case err := <-done:
		if err != nil {
			require.ErrorIs(t, err, context.Canceled)
		}
	default:
		t.Error("shutdown did not return after the transition")
		// After recording the failure, let a blocked publisher or timer exit
		// before leaving the bubble.
		release()
		requireStage16ForceReturn(t, done)
		t.FailNow()
	}
}

func requireStage16ForceReturn(t *testing.T, done <-chan error) {
	t.Helper()
	if err := stage16Receive(t, done, "shutdown return after force cancellation"); err != nil {
		require.ErrorIs(t, err, context.Canceled)
	}
}

func TestStage16GracefulShutdown_Adversarial(t *testing.T) {
	t.Parallel()
	f, running := newStage16BusyWorker(t, nil)
	release := f.pub.holdFirstAttempt(t)
	cancel, done := f.beginDrain(t)
	if done != nil {
		f.requireRequested(t)
	}
	// A blocked publisher must leave w.mu available for live callbacks.
	callbacks := stage16ConcurrentCallbacks(t, f, running)
	release()
	for _, cb := range callbacks[2:] {
		cb.check(t)
	}
	var registered, heartbeats int
	f.reg.mu.Lock()
	registered, heartbeats = len(f.reg.regs), f.reg.hbCalls
	f.reg.mu.Unlock()
	require.Equal(t, 1, registered)
	require.Equal(t, 1, heartbeats)
	if done == nil {
		for _, cb := range callbacks[:2] {
			require.Equal(t, http.StatusOK, cb.reply.Code, cb.reply.Body.String())
		}
		t.Skip("pending implementation in next worker")
	}
	for _, cb := range callbacks[:2] {
		cb.check(t)
	}
	require.Equal(t, 1, f.w.ActiveTasks())
	retry := f.requireRequested(t)
	require.Equal(t, running.ProcessID, retry.event.ProcessID)
	require.Len(t, retry.event.ActiveTasks, 1)
	require.Equal(t, running.LeaseID, retry.event.ActiveTasks[0].LeaseID)
	cancel()
	requireStage16ForceReturn(t, done)
	f.requireNoPublication(t)
}

func TestStage16GracefulShutdown_RetryKeepsInitialSnapshot(t *testing.T) {
	t.Parallel()
	started, paused, save := make(chan struct{}), make(chan struct{}), make(chan struct{})
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	f := newStage16ShutdownFixture(t, stage16PauseExecutor(started, paused, save), func(opts *Options) { opts.BlobStore = store })
	start := startTaskRequest(f.w.ProcessID(), "task/retry", `lease/retry?#"`)
	start.Generation, start.Spec.Generation, start.Attempt = 7, 7, 3
	rec := f.post(t, t.Context(), stage16FixtureToken, "/start_task", start)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	stage16Receive(t, started, "running executor")
	release := f.pub.holdFirstAttempt(t)
	_, done := f.beginDrain(t)
	var initial stage16ShutdownPublication
	if done != nil {
		initial = f.requireRequested(t)
	}

	close(save)
	f.requirePauseHandoff(t, stage16Control(start))
	stage16Receive(t, paused, "cooperative pause signal")
	require.Zero(t, f.w.ActiveTasks())
	f.requireNoPublication(t)
	release()
	if done == nil {
		t.Skip("pending implementation in next worker")
	}
	retry := f.requireRequested(t)
	refs := []registry.ShutdownTaskRef{stage16TaskRef(start)}
	require.Equal(t, start.ProcessID, initial.event.ProcessID)
	require.Equal(t, initial.event.ProcessID, retry.event.ProcessID)
	require.Equal(t, refs, initial.event.ActiveTasks)
	require.NoError(t, stage16Receive(t, done, "drain return after publication retry"))
	requireCompleteStage16Drain(t, f, retry, refs)
}

type stage16Callback struct {
	name, token, path, code string
	body                    any
	status                  int
	reply                   *httptest.ResponseRecorder
}

func stage16ConcurrentCallbacks(t *testing.T, f stage16ShutdownFixture, running StartTaskReq) []stage16Callback {
	t.Helper()
	stale := stage16Control(running)
	stale.ProcessID = "old-epoch"
	fresh := startTaskRequest(running.ProcessID, "fresh", "fresh-lease")
	cases := []stage16Callback{
		{name: "fresh start", token: stage16FixtureToken, path: "/start_task", body: fresh, status: http.StatusServiceUnavailable, code: "WORKER_DRAINING"},
		{name: "duplicate start", token: stage16FixtureToken, path: "/start_task", body: running, status: http.StatusServiceUnavailable, code: "WORKER_DRAINING"},
		{name: "invalid token", token: "other-app", path: "/start_task", body: fresh, status: http.StatusUnauthorized},
		{name: "stale pause", token: stage16FixtureToken, path: "/pause_task", body: stale, status: http.StatusConflict, code: "STALE_PROCESS"},
		{name: "ping", token: stage16FixtureToken, path: "/ping", body: registry.PingRequest{ProcessID: running.ProcessID}, status: http.StatusOK},
	}
	raws := make([][]byte, len(cases))
	for i, tc := range cases {
		var err error
		raws[i], err = json.Marshal(tc.body)
		require.NoError(t, err)
	}
	gate := make(chan struct{})
	results := make([]chan *httptest.ResponseRecorder, len(cases))
	for i, tc := range cases {
		results[i] = make(chan *httptest.ResponseRecorder, 1)
		go func(out chan<- *httptest.ResponseRecorder) {
			<-gate
			out <- f.postJSON(t.Context(), tc.token, tc.path, raws[i])
		}(results[i])
	}
	beat := make(chan error, 1)
	go func() { <-gate; beat <- f.w.heartbeatOnce(t.Context()) }()
	close(gate)
	for i := range cases {
		cases[i].reply = stage16Receive(t, results[i], cases[i].name)
	}
	require.NoError(t, stage16Receive(t, beat, "heartbeat during callbacks"))
	return cases
}

func (cb stage16Callback) check(t *testing.T) {
	t.Helper()
	require.Equal(t, cb.status, cb.reply.Code, "%s: %s", cb.name, cb.reply.Body)
	if cb.code != "" {
		var wire map[string]string
		require.Equal(t, "application/json", cb.reply.Header().Get("Content-Type"))
		require.NoError(t, json.Unmarshal(cb.reply.Body.Bytes(), &wire))
		require.Equal(t, cb.code, wire["code"])
		require.NotEmpty(t, wire["message"])
	}
}
