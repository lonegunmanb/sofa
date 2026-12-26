package worker

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/gen/workerstate"
	"github.com/lonegunmanb/sofa/nib/worker/gen/workerstate/domain"
)

// TestStage16GracefulShutdown_DrainModelPreservesReservation locks in that the
// runtime state machine accepts entering drain while a slot is RESERVING, keeps
// that reservation intact, and rejects any distinct new lease afterward even
// when spare capacity remains.
func TestStage16GracefulShutdown_DrainModelPreservesReservation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		settle func(*testing.T, *workerstate.TaskWorkerActor, string)
		phase  int
	}{
		{
			name: "commit_after_drain",
			settle: func(t *testing.T, m *workerstate.TaskWorkerActor, key string) {
				t.Helper()
				resp, err := m.OnCommitLaunch(t.Context(), &domain.CommitLaunchReq{ProcessID: "p1", Key: key})
				require.NoError(t, err)
				require.Equal(t, domain.CommitAccepted, resp.Outcome)
			},
			phase: 2,
		},
		{
			name: "rollback_after_drain",
			settle: func(t *testing.T, m *workerstate.TaskWorkerActor, key string) {
				t.Helper()
				resp, err := m.OnRollbackReserve(t.Context(), &domain.RollbackReserveReq{ProcessID: "p1", Key: key})
				require.NoError(t, err)
				require.Equal(t, domain.RollbackReleased, resp.Outcome)
			},
			phase: 0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, err := workerstate.NewMachine("p1", 2, 4)
			require.NoError(t, err)
			t.Cleanup(m.Close)
			ctx := t.Context()
			reserved, err := m.OnBeginReserve(ctx, &domain.BeginReserveReq{
				ProcessID: "p1", TaskID: "task", LeaseID: "l1", Key: "lease:l1", ExecutorSupported: true,
			})
			require.NoError(t, err)
			require.Equal(t, domain.ReserveAccepted, reserved.Outcome)

			shutdown, err := m.OnBeginShutdown(ctx, &domain.BeginShutdownReq{})
			require.NoError(t, err)
			require.Equal(t, domain.ShutdownApplied, shutdown.Outcome)

			ctrl, d := m.Snapshot()
			require.True(t, d.Draining, "worker state must flip Draining")
			require.True(t, ctrl.Draining, "control model must flip Draining")
			require.Equal(t, 1, ctrl.SlotPhase[reserved.Key], "pre-existing reservation must survive drain entry")
			require.NoError(t, workerstate.CheckInvariants(ctrl), "declared invariants must accept drain with a live reservation")

			rejected, err := m.OnBeginReserve(ctx, &domain.BeginReserveReq{
				ProcessID: "p1", TaskID: "task-2", LeaseID: "l2", Key: "lease:l2", ExecutorSupported: true,
			})
			require.NoError(t, err)
			require.Equal(t, domain.ReserveDraining, rejected.Outcome, "drain must reject a distinct new lease at spare capacity")

			tc.settle(t, m, reserved.Key)
			ctrl, _ = m.Snapshot()
			require.Equal(t, tc.phase, ctrl.SlotPhase[reserved.Key])
			require.NoError(t, workerstate.CheckInvariants(ctrl))
		})
	}
}

// TestStage16GracefulShutdown_AbortDuringDrain locks in that an explicit abort
// for a running exact lease is still accepted while the worker drains, and that
// it cancels the running executor.
func TestStage16GracefulShutdown_AbortDuringDrain(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		started, canceled := make(chan struct{}), make(chan struct{})
		f := newStage16ShutdownFixture(t, testExec(func(ctx context.Context, _ executor.AssignedTask, _ executor.Runtime) (executor.Outcome, error) {
			close(started)
			<-ctx.Done()
			close(canceled)
			return executor.Outcome{Status: model.TaskStatusCanceled}, nil
		}), nil)
		start := startTaskRequest(f.w.ProcessID(), "running", "lease-running")
		require.Equal(t, http.StatusOK, f.post(t, t.Context(), stage16FixtureToken, "/start_task", start).Code)
		stage16Receive(t, started, "running executor")
		_, done := f.beginDrain(t)
		f.requireWaitingDrain(t, done, 1)

		rec := f.post(t, t.Context(), stage16FixtureToken, "/abort_task", stage16Control(start))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var reply ControlTaskResp
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &reply))
		require.Equal(t, ControlTaskResp{Accepted: true, Found: true, ProcessID: start.ProcessID}, reply)
		stage16Receive(t, canceled, "executor cancellation")
		require.NoError(t, stage16RequireQuiescentReturn(t, done))
		require.Zero(t, f.w.ActiveTasks())
	})
}

// TestStage16GracefulShutdown_ForcedStopInterruptsAcceptedCheckpoint locks in
// that a second termination signal (Stop) still interrupts an accepted pause
// handoff during drain and retains the interrupted 409 handoff without
// publishing shutdown_completed.
func TestStage16GracefulShutdown_ForcedStopInterruptsAcceptedCheckpoint(t *testing.T) {
	started, checkpointed, cleanup := make(chan struct{}), make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(cleanup) })
	defer release()
	f := newStage16ShutdownFixture(t, testExec(func(ctx context.Context, _ executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		close(started)
		<-rt.PauseRequested()
		if _, err := rt.Checkpoints().Save(ctx, executor.Checkpoint{OutcomeDigest: "qccheckpoint"}); err != nil {
			return executor.Outcome{}, err
		}
		close(checkpointed)
		<-cleanup
		return executor.Outcome{Status: model.TaskStatusCanceled}, nil
	}), nil)
	req := startTaskRequest(f.w.ProcessID(), "pause-then-force", "l1")
	require.Equal(t, http.StatusOK, f.post(t, t.Context(), stage16FixtureToken, "/start_task", req).Code)
	stage16Receive(t, started, "executor starts")
	cancel, drain := f.beginDrain(t)
	f.requireRequested(t)
	pause := make(chan *http.Response, 1)
	go func() {
		pause <- f.post(t, t.Context(), stage16FixtureToken, "/pause_task", stage16Control(req)).Result()
	}()
	stage16Receive(t, checkpointed, "checkpoint accepted before finite cleanup")
	require.Eventually(t, func() bool {
		_, d := f.w.stateMachine.Snapshot()
		return d.Active["lease:l1"].PauseAccepted
	}, time.Second, time.Millisecond)
	cancel()
	require.ErrorIs(t, stage16Receive(t, drain, "canceled drain"), context.Canceled)
	f.w.Stop()
	release()
	response := stage16Receive(t, pause, "interrupted pause response")
	defer func() { _ = response.Body.Close() }()
	require.Equal(t, http.StatusConflict, response.StatusCode, "Stop must retain the interrupted handoff even during drain")
	f.requireNoPublication(t)
}

// TestStage16GracefulShutdown_EmergencyStopWakesDrain locks in that E-stop
// removing the last active handle wakes a blocked BeginGracefulShutdown with
// the original snapshot instead of hanging until force cancellation.
func TestStage16GracefulShutdown_EmergencyStopWakesDrain(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		f, _ := newStage16BusyWorker(t, nil)
		_, done := f.beginDrain(t)
		requested := f.requireWaitingDrain(t, done, 1)
		f.w.EmergencyStop(t.Context(), EmergencyStopReq{Generation: 1, Reason: "operator stop"})
		require.Zero(t, f.w.ActiveTasks())
		require.NoError(t, stage16RequireQuiescentReturn(t, done))
		completed := stage16Receive(t, f.pub.calls, "shutdown_completed")
		require.Equal(t, registry.WorkerEventShutdownCompleted, completed.event.Kind)
		require.Equal(t, requested.event.ActiveTasks, completed.event.ActiveTasks)
	})
}

// TestStage16GracefulShutdown_SelfFenceSkipsRegistrationDuringDrain locks in
// that a drain starting while self-fence cleanup or the identity-change
// callback is still running suppresses registering the rotated identity.
func TestStage16GracefulShutdown_SelfFenceSkipsRegistrationDuringDrain(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		rotated, release := make(chan struct{}), make(chan struct{})
		defer func() {
			select {
			case <-release:
			default:
				close(release)
			}
		}()
		f := newStage16ShutdownFixture(t, noopExec(), func(opts *Options) {
			opts.OnProcessIDChanged = func(string, string) { close(rotated); <-release }
		})
		f.reg.heartbeat = func(int, *registry.HeartbeatReq) (*registry.HeartbeatResp, error) {
			return &registry.HeartbeatResp{FenceRequired: true}, nil
		}
		hb := make(chan error, 1)
		go func() { hb <- f.w.heartbeatOnce(t.Context()) }()
		stage16Receive(t, rotated, "heartbeat rotates identity")
		_, drain := f.beginDrain(t)
		f.requireRequested(t)
		require.NoError(t, stage16RequireQuiescentReturn(t, drain))
		close(release)
		require.NoError(t, stage16Receive(t, hb, "heartbeat return"))
		f.reg.mu.Lock()
		defer f.reg.mu.Unlock()
		require.Len(t, f.reg.regs, 1, "self-fence must not register the draining identity")
	})
}

// TestStage16GracefulShutdown_HeartbeatExecutorRefreshSuppressedDuringDrain
// locks in that a heartbeat which observes a changed executor set after drain
// admission does not start a registry refresh registration.
func TestStage16GracefulShutdown_HeartbeatExecutorRefreshSuppressedDuringDrain(t *testing.T) {
	t.Parallel()
	reg, tasks := &fakeRegistry{}, &fakeTasks{}
	dynamic := &dynamicExecutorRegistry{}
	dynamic.set([]string{"a.exec"})
	w := newTestWorkerWithOptions(t, reg, tasks, nil, func(opts *Options) {
		opts.Executors = dynamic
		opts.Capacity.MaxConcurrency = 2
	})
	_, err := w.RegisterOnce(t.Context())
	require.NoError(t, err)
	dynamic.set([]string{"a.exec", "b.exec"})

	reg.mu.Lock()
	reg.heartbeat = func(int, *registry.HeartbeatReq) (*registry.HeartbeatResp, error) {
		require.NoError(t, w.BeginGracefulShutdown(t.Context()))
		return &registry.HeartbeatResp{Status: registry.StatusHealthy}, nil
	}
	reg.mu.Unlock()

	require.NoError(t, w.heartbeatOnce(t.Context()))
	require.True(t, w.isDraining())
	reg.mu.Lock()
	regCount := len(reg.regs)
	reg.mu.Unlock()
	require.Equal(t, 1, regCount, "drain must suppress heartbeat executor refresh registration")
}
