package run_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stage16BlockingRunController struct {
	pauseStarted chan struct{}
	releasePause chan struct{}
	startOnce    sync.Once
}

func newStage16BlockingRunController() *stage16BlockingRunController {
	return &stage16BlockingRunController{
		pauseStarted: make(chan struct{}),
		releasePause: make(chan struct{}),
	}
}

func (c *stage16BlockingRunController) PauseRun(ctx context.Context, runID string, req *run.PauseRunReq) (*run.PauseRunResp, error) {
	c.startOnce.Do(func() { close(c.pauseStarted) })
	select {
	case <-c.releasePause:
		return &run.PauseRunResp{Paused: true, RunID: runID, Status: run.RunStatusPaused, PauseSource: run.PauseSourceEstop}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *stage16BlockingRunController) ResumeRun(ctx context.Context, runID string, req *run.ResumeRunReq) (*run.ResumeRunResp, error) {
	return &run.ResumeRunResp{Resumed: true, RunID: runID, Status: run.RunStatusRunning}, nil
}

func stage16NewOperatorWithEndpoint(t *testing.T, endpointURL, token string, opts run.OperatorOptions) (*run.OperatorActor, func() *run.OperatorActor) {
	t.Helper()
	opts.NibClient = nibclient.New(endpointURL, token)
	if opts.Clock == nil {
		opts.Clock = realNibNow
	}
	if opts.ReminderScheduler == nil {
		opts.ReminderScheduler = newFakeReminderScheduler()
	}
	state := newMemoryStateManager()
	mk := func() *run.OperatorActor {
		op := run.NewOperatorActor(opts)
		op.SetID(run.GlobalOperatorActorID)
		op.SetStateManager(state)
		return op
	}
	return mk(), mk
}

func TestStage16RegressionPauseLatchCommitOrder(t *testing.T) {
	t.Run("delayed_latch_put", func(t *testing.T) {
		f := newStage16EvacuationRig(t, false)
		putEntered := make(chan struct{})
		releasePut := make(chan struct{})
		releaseOnce := sync.OnceFunc(func() { close(releasePut) })
		t.Cleanup(releaseOnce)
		var once sync.Once
		endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPut {
				once.Do(func() {
					close(putEntered)
					<-releasePut
				})
			}
			f.server.PublicHandler().ServeHTTP(w, r)
		}))
		t.Cleanup(endpoint.Close)
		op, _ := stage16NewOperatorWithEndpoint(t, endpoint.URL, f.client.Token, run.OperatorOptions{})
		f.begin(t)
		type pauseResult struct {
			resp *run.SystemPauseResp
			err  error
		}
		pauseDone := make(chan pauseResult, 1)
		go func() {
			resp, err := op.SystemPause(t.Context(), &run.SystemPauseReq{Reason: "pause all while latch PUT is slow"})
			pauseDone <- pauseResult{resp: resp, err: err}
		}()
		<-putEntered
		f.finishPause(t)
		observed := make(chan *run.SystemPauseResp, 1)
		go func() {
			for {
				status, err := op.GetSystemPause(t.Context(), &run.GetSystemPauseReq{})
				if err == nil && status.Paused {
					observed <- status
					return
				}
				time.Sleep(time.Millisecond)
			}
		}()
		select {
		case <-observed:
			t.Fatal("Paused became observable before the work-plane latch PUT completed")
		case <-time.After(30 * time.Millisecond):
		}
		releaseOnce()
		result := <-pauseDone
		require.NoError(t, result.err)
		require.True(t, result.resp.Paused)
		<-observed
		f.deliver(t, registry.WorkerShutdownEventCompleted)
		assert.Empty(t, f.store.resumesCopy())
		assert.Equal(t, model.TaskStatusPaused, f.store.snapshot(f.ref.TaskID).Status)
		latch, err := f.registry.GetAutoResumeBlocked(t.Context(), &registry.GetAutoResumeBlockedReq{})
		require.NoError(t, err)
		assert.True(t, latch.Blocked)
	})

	t.Run("transient_503_recovers_without_second_pause", func(t *testing.T) {
		f := newStage16EvacuationRig(t, false)
		var reject atomic.Bool
		reject.Store(true)
		endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPut && reject.Swap(false) {
				http.Error(w, "temporary registry outage", http.StatusServiceUnavailable)
				return
			}
			f.server.PublicHandler().ServeHTTP(w, r)
		}))
		t.Cleanup(endpoint.Close)
		op, restart := stage16NewOperatorWithEndpoint(t, endpoint.URL, f.client.Token, run.OperatorOptions{})
		f.begin(t)
		resp, err := op.SystemPause(t.Context(), &run.SystemPauseReq{Reason: "pause all during rollout"})
		require.NoError(t, err)
		require.NotEmpty(t, resp.RegistryLatchError)
		if resp.Paused {
			latch, latchErr := f.registry.GetAutoResumeBlocked(t.Context(), &registry.GetAutoResumeBlockedReq{})
			require.NoError(t, latchErr)
			require.True(t, latch.Blocked)
		}
		restarted := restart()
		status, err := restarted.GetSystemPause(t.Context(), &run.GetSystemPauseReq{})
		require.NoError(t, err)
		require.True(t, status.Paused, "recovery must finalize the deferred pause after the registry recovers")
		latch, err := f.registry.GetAutoResumeBlocked(t.Context(), &registry.GetAutoResumeBlockedReq{})
		require.NoError(t, err)
		require.True(t, latch.Blocked, "durable Paused status and registry latch must agree")
		f.finishPause(t)
		f.deliver(t, registry.WorkerShutdownEventCompleted)
		assert.Empty(t, f.store.resumesCopy())
		assert.Equal(t, model.TaskStatusPaused, f.store.snapshot(f.ref.TaskID).Status)
	})
}

func TestStage16RegressionDeferredPauseLatchFinalization(t *testing.T) {
	t.Run("lease_release_finalizes_with_latch", func(t *testing.T) {
		f := newStage16EvacuationRig(t, false)
		var reject atomic.Bool
		reject.Store(true)
		endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPut && reject.Swap(false) {
				http.Error(w, "temporary registry outage", http.StatusServiceUnavailable)
				return
			}
			f.server.PublicHandler().ServeHTTP(w, r)
		}))
		t.Cleanup(endpoint.Close)
		op, _ := stage16NewOperatorWithEndpoint(t, endpoint.URL, f.client.Token, run.OperatorOptions{})
		f.begin(t)
		lease, err := op.BeginSchedulingAdmission(t.Context(), &run.BeginSchedulingAdmissionReq{RunID: "admitting-run"})
		require.NoError(t, err)
		require.True(t, lease.Granted)
		resp, err := op.SystemPause(t.Context(), &run.SystemPauseReq{Reason: "pause deferred by admission lease"})
		require.NoError(t, err)
		require.NotEmpty(t, resp.RegistryLatchError)
		require.False(t, resp.Paused, "a pause must not be committed before the work-plane latch succeeds")
		end, err := op.EndSchedulingAdmission(t.Context(), &run.EndSchedulingAdmissionReq{LeaseID: lease.LeaseID})
		require.NoError(t, err)
		require.True(t, end.Finalized)
		status, err := op.GetSystemPause(t.Context(), &run.GetSystemPauseReq{})
		require.NoError(t, err)
		require.True(t, status.Paused)
		latch, err := f.registry.GetAutoResumeBlocked(t.Context(), &registry.GetAutoResumeBlockedReq{})
		require.NoError(t, err)
		require.True(t, latch.Blocked)
		f.finishPause(t)
		f.deliver(t, registry.WorkerShutdownEventCompleted)
		assert.Empty(t, f.store.resumesCopy())
		assert.Equal(t, model.TaskStatusPaused, f.store.snapshot(f.ref.TaskID).Status)
	})

	t.Run("lease_expiry_recovery_finalizes_with_latch", func(t *testing.T) {
		f := newStage16EvacuationRig(t, false)
		var reject atomic.Bool
		reject.Store(true)
		endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPut && reject.Swap(false) {
				http.Error(w, "temporary registry outage", http.StatusServiceUnavailable)
				return
			}
			f.server.PublicHandler().ServeHTTP(w, r)
		}))
		t.Cleanup(endpoint.Close)
		clk := newTestClock()
		op, restart := stage16NewOperatorWithEndpoint(t, endpoint.URL, f.client.Token, run.OperatorOptions{Clock: clk.Now})
		f.begin(t)
		lease, err := op.BeginSchedulingAdmission(t.Context(), &run.BeginSchedulingAdmissionReq{RunID: "admitting-run"})
		require.NoError(t, err)
		require.True(t, lease.Granted)
		resp, err := op.SystemPause(t.Context(), &run.SystemPauseReq{Reason: "pause deferred by admission lease"})
		require.NoError(t, err)
		require.NotEmpty(t, resp.RegistryLatchError)
		clk.Advance(3 * time.Minute)
		restarted := restart()
		_, err = restarted.RecoverActiveRuns(t.Context(), &run.RecoverActiveRunsReq{Reason: "restart recovery"})
		require.NoError(t, err)
		status, err := restarted.GetSystemPause(t.Context(), &run.GetSystemPauseReq{})
		require.NoError(t, err)
		require.True(t, status.Paused, "lease expiry must finalize the pending pause without another Pause All")
		latch, err := f.registry.GetAutoResumeBlocked(t.Context(), &registry.GetAutoResumeBlockedReq{})
		require.NoError(t, err)
		require.True(t, latch.Blocked)
		f.finishPause(t)
		f.deliver(t, registry.WorkerShutdownEventCompleted)
		assert.Empty(t, f.store.resumesCopy())
		assert.Equal(t, model.TaskStatusPaused, f.store.snapshot(f.ref.TaskID).Status)
	})
}

func TestStage16RegressionResumeLatchRecovery(t *testing.T) {
	t.Run("recovery_clears_and_task_requeues", func(t *testing.T) {
		f := newStage16EvacuationRig(t, false)
		var puts atomic.Int32
		endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPut && puts.Add(1) == 2 {
				http.Error(w, "temporary registry outage", http.StatusServiceUnavailable)
				return
			}
			f.server.PublicHandler().ServeHTTP(w, r)
		}))
		t.Cleanup(endpoint.Close)
		op, restart := stage16NewOperatorWithEndpoint(t, endpoint.URL, f.client.Token, run.OperatorOptions{})
		paused, err := op.SystemPause(t.Context(), &run.SystemPauseReq{})
		require.NoError(t, err)
		require.True(t, paused.Paused)
		resumed, err := op.SystemResume(t.Context(), &run.SystemResumeReq{})
		require.NoError(t, err)
		require.False(t, resumed.Paused)
		require.NotEmpty(t, resumed.RegistryLatchError)
		restarted := restart()
		_, err = restarted.RecoverActiveRuns(t.Context(), &run.RecoverActiveRunsReq{Reason: "restart recovery"})
		require.NoError(t, err)
		status, err := restarted.GetSystemPause(t.Context(), &run.GetSystemPauseReq{})
		require.NoError(t, err)
		require.False(t, status.Paused)
		latch, err := f.registry.GetAutoResumeBlocked(t.Context(), &registry.GetAutoResumeBlockedReq{})
		require.NoError(t, err)
		require.False(t, latch.Blocked, "recovery must clear the evacuation latch for the authoritative resume generation")
		f.begin(t)
		f.finishPause(t)
		f.deliver(t, registry.WorkerShutdownEventCompleted)
		require.Len(t, f.store.resumesCopy(), 1, "a recovered resume must requeue the next evacuated task")
	})

	t.Run("newer_pause_supersedes_pending_clear", func(t *testing.T) {
		f := newStage16EvacuationRig(t, false)
		var puts atomic.Int32
		endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPut && puts.Add(1) == 2 {
				http.Error(w, "temporary registry outage", http.StatusServiceUnavailable)
				return
			}
			f.server.PublicHandler().ServeHTTP(w, r)
		}))
		t.Cleanup(endpoint.Close)
		op, restart := stage16NewOperatorWithEndpoint(t, endpoint.URL, f.client.Token, run.OperatorOptions{})
		paused, err := op.SystemPause(t.Context(), &run.SystemPauseReq{})
		require.NoError(t, err)
		require.True(t, paused.Paused)
		resumed, err := op.SystemResume(t.Context(), &run.SystemResumeReq{})
		require.NoError(t, err)
		require.False(t, resumed.Paused)
		require.NotEmpty(t, resumed.RegistryLatchError)
		newer, err := op.SystemPause(t.Context(), &run.SystemPauseReq{Reason: "newer pause before recovery"})
		require.NoError(t, err)
		require.True(t, newer.Paused)
		restarted := restart()
		_, err = restarted.RecoverActiveRuns(t.Context(), &run.RecoverActiveRunsReq{Reason: "restart recovery"})
		require.NoError(t, err)
		status, err := restarted.GetSystemPause(t.Context(), &run.GetSystemPauseReq{})
		require.NoError(t, err)
		require.True(t, status.Paused)
		latch, err := f.registry.GetAutoResumeBlocked(t.Context(), &registry.GetAutoResumeBlockedReq{})
		require.NoError(t, err)
		require.False(t, latch.EmergencyStop)
		require.True(t, latch.Blocked, "a stale pending clear must never override a newer pause generation")
		f.begin(t)
		f.finishPause(t)
		f.deliver(t, registry.WorkerShutdownEventCompleted)
		assert.Empty(t, f.store.resumesCopy())
		assert.Equal(t, model.TaskStatusPaused, f.store.snapshot(f.ref.TaskID).Status)
	})
}

func TestStage16RegressionExternalEstopEvacuationFence(t *testing.T) {
	f := newStage16EvacuationRig(t, false)
	ctrl := newStage16BlockingRunController()
	endpoint := httptest.NewServer(f.server.PublicHandler())
	t.Cleanup(endpoint.Close)
	op, _ := stage16NewOperatorWithEndpoint(t, endpoint.URL, f.client.Token, run.OperatorOptions{SystemRunController: ctrl})
	_, err := op.UpsertRun(t.Context(), &run.UpsertRunReq{Summary: run.RunSummary{RunID: "stage16-estop-run", Status: run.RunStatusRunning}})
	require.NoError(t, err)
	f.begin(t)
	f.finishPause(t)
	estopped, err := op.SystemEmergencyStop(t.Context(), &run.SystemEmergencyStopReq{Reason: "evacuate now"})
	require.NoError(t, err)
	require.True(t, estopped.EStop)
	require.Empty(t, estopped.RegistryLatchError)
	latch, err := f.registry.GetAutoResumeBlocked(t.Context(), &registry.GetAutoResumeBlockedReq{})
	require.NoError(t, err)
	require.True(t, latch.Blocked, "E-Stop must fence evacuation in the HTTP-only external topology")
	select {
	case <-ctrl.pauseStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("E-Stop per-run transition never started")
	}
	f.deliver(t, registry.WorkerShutdownEventCompleted)
	parked := f.store.snapshot(f.ref.TaskID)
	require.Equal(t, model.TaskStatusPaused, parked.Status)
	require.Equal(t, f.ref.Attempt, parked.Attempt)
	require.Empty(t, f.store.resumesCopy(), "evacuation completion must not resume while E-Stop fences the task")
	close(ctrl.releasePause)
	resumed, err := op.SystemResume(t.Context(), &run.SystemResumeReq{})
	require.NoError(t, err)
	require.False(t, resumed.Paused)
	after, err := f.registry.GetAutoResumeBlocked(t.Context(), &registry.GetAutoResumeBlockedReq{})
	require.NoError(t, err)
	assert.False(t, after.Blocked)
	assert.False(t, after.EmergencyStop)
}
