package run_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	nibclient "github.com/lonegunmanb/sofa/nib/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stage16FencingRunController mirrors RunActor.PauseRun with PauseSource=estop: it escalates the
// parked evacuation task through the real nib HTTP PauseTask endpoint so the task's durable
// pause provenance becomes estop.
type stage16FencingRunController struct {
	client *nibclient.Client
	ref    registry.ShutdownTaskRef
	fenced chan struct{}
	once   sync.Once
}

func newStage16FencingRunController(client *nibclient.Client, ref registry.ShutdownTaskRef) *stage16FencingRunController {
	return &stage16FencingRunController{client: client, ref: ref, fenced: make(chan struct{})}
}

func (c *stage16FencingRunController) PauseRun(ctx context.Context, runID string, req *run.PauseRunReq) (*run.PauseRunResp, error) {
	if req.PauseSource != run.PauseSourceEstop {
		return &run.PauseRunResp{Paused: true, RunID: runID, Status: run.RunStatusPaused, PauseSource: req.PauseSource}, nil
	}
	snap, err := c.client.GetTask(ctx, c.ref.TaskID, c.ref.Generation)
	if err != nil {
		return nil, err
	}
	resp, err := c.client.PauseTask(ctx, task.PauseTaskReq{
		TaskID:          c.ref.TaskID,
		Generation:      c.ref.Generation,
		ControlVersion:  snap.ControlVersion + 1,
		Reason:          req.Reason,
		Source:          task.PauseSourceEstop,
		EstopGeneration: req.Generation,
	})
	if err != nil {
		return nil, err
	}
	if !resp.Accepted {
		return nil, fmt.Errorf("estop pause rejected: %s", resp.Reason)
	}
	c.once.Do(func() { close(c.fenced) })
	return &run.PauseRunResp{Paused: true, RunID: runID, Status: run.RunStatusPaused, PauseSource: run.PauseSourceEstop}, nil
}

func (c *stage16FencingRunController) ResumeRun(_ context.Context, runID string, _ *run.ResumeRunReq) (*run.ResumeRunResp, error) {
	return &run.ResumeRunResp{Resumed: true, RunID: runID, Status: run.RunStatusRunning}, nil
}

func stage16EstopLatchOutageEndpoint(t *testing.T, f *stage16EvacuationRig, reject *atomic.Bool) *httptest.Server {
	t.Helper()
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && strings.Contains(r.URL.Path, "auto-resume-blocked") && reject.Load() {
			http.Error(w, "temporary registry outage", http.StatusServiceUnavailable)
			return
		}
		f.server.PublicHandler().ServeHTTP(w, r)
	}))
	t.Cleanup(endpoint.Close)
	return endpoint
}

// TestStage16RegressionExternalEstopDeferredLatchFence verifies QC-005: a committed E-Stop must
// fence worker evacuation auto-resume even when the work-plane latch endpoint returns transient
// 503 errors in the HTTP-only external nib topology.
func TestStage16RegressionExternalEstopDeferredLatchFence(t *testing.T) {
	t.Run("503_latch_put_fences_parked_evacuation_then_recovers", func(t *testing.T) {
		f := newStage16EvacuationRig(t, false)
		var reject atomic.Bool
		reject.Store(true)
		endpoint := stage16EstopLatchOutageEndpoint(t, f, &reject)
		ctrl := newStage16FencingRunController(f.client, f.ref)
		op, _ := stage16NewOperatorWithEndpoint(t, endpoint.URL, f.client.Token, run.OperatorOptions{SystemRunController: ctrl})
		_, err := op.UpsertRun(t.Context(), &run.UpsertRunReq{Summary: run.RunSummary{RunID: "stage16-estop-parked", Status: run.RunStatusRunning}})
		require.NoError(t, err)
		f.begin(t)
		f.finishPause(t)

		estopped, err := op.SystemEmergencyStop(t.Context(), &run.SystemEmergencyStopReq{Reason: "estop during latch outage"})
		require.NoError(t, err)
		require.NotEmpty(t, estopped.RegistryLatchError, "latch failure must be reported while the E-Stop fence is pending")
		require.False(t, estopped.EStop, "E-Stop must not report effective before the work-plane latch acknowledges")

		select {
		case <-ctrl.fenced:
		case <-time.After(5 * time.Second):
			t.Fatal("deferred E-Stop never escalated the parked task through the run transition")
		}
		parked := f.store.snapshot(f.ref.TaskID)
		require.Equal(t, task.PauseSourceEstop, parked.PauseSource, "pending E-Stop fence must escalate task pause provenance")
		require.Equal(t, f.ref.Attempt, parked.Attempt)

		f.deliver(t, registry.WorkerShutdownEventCompleted)
		assert.Empty(t, f.store.resumesCopy(), "evacuation completion must not resume while E-Stop is committed")
		assert.Equal(t, f.ref.Attempt, f.store.snapshot(f.ref.TaskID).Attempt, "evacuation completion must not advance the attempt under E-Stop")

		reject.Store(false)
		_, err = op.RecoverActiveRuns(t.Context(), &run.RecoverActiveRunsReq{Reason: "recover after latch outage"})
		require.NoError(t, err)
		status, err := op.GetSystemPause(t.Context(), &run.GetSystemPauseReq{})
		require.NoError(t, err)
		require.True(t, status.Paused, "recovery must finalize the deferred E-Stop once the latch acknowledges")
		require.True(t, status.EStop)
		latch, err := f.registry.GetAutoResumeBlocked(t.Context(), &registry.GetAutoResumeBlockedReq{})
		require.NoError(t, err)
		require.True(t, latch.Blocked, "durable E-Stop status and registry latch must converge")

		resumed, err := op.SystemResume(t.Context(), &run.SystemResumeReq{})
		require.NoError(t, err)
		require.False(t, resumed.Paused)
		require.False(t, resumed.EStop)
		after, err := f.registry.GetAutoResumeBlocked(t.Context(), &registry.GetAutoResumeBlockedReq{})
		require.NoError(t, err)
		assert.False(t, after.Blocked, "explicit SystemResume must clear the work-plane latch")
		assert.False(t, after.EmergencyStop)
	})

	t.Run("newer_pause_supersedes_pending_estop", func(t *testing.T) {
		f := newStage16EvacuationRig(t, false)
		var reject atomic.Bool
		reject.Store(true)
		endpoint := stage16EstopLatchOutageEndpoint(t, f, &reject)
		ctrl := newStage16BlockingRunController()
		close(ctrl.releasePause)
		op, restart := stage16NewOperatorWithEndpoint(t, endpoint.URL, f.client.Token, run.OperatorOptions{SystemRunController: ctrl})
		_, err := op.UpsertRun(t.Context(), &run.UpsertRunReq{Summary: run.RunSummary{RunID: "stage16-estop-superseded", Status: run.RunStatusRunning}})
		require.NoError(t, err)

		estopped, err := op.SystemEmergencyStop(t.Context(), &run.SystemEmergencyStopReq{Reason: "estop before newer pause"})
		require.NoError(t, err)
		require.NotEmpty(t, estopped.RegistryLatchError)
		require.False(t, estopped.EStop)

		reject.Store(false)
		paused, err := op.SystemPause(t.Context(), &run.SystemPauseReq{Reason: "newer pause supersedes pending estop"})
		require.NoError(t, err)
		require.True(t, paused.Paused)
		require.False(t, paused.EStop, "a newer pause must supersede a pending E-Stop intent")

		restarted := restart()
		_, err = restarted.RecoverActiveRuns(t.Context(), &run.RecoverActiveRunsReq{Reason: "restart after newer pause"})
		require.NoError(t, err)
		status, err := restarted.GetSystemPause(t.Context(), &run.GetSystemPauseReq{})
		require.NoError(t, err)
		require.True(t, status.Paused)
		require.False(t, status.EStop, "stale pending E-Stop must never resurrect after a newer pause")
		latch, err := f.registry.GetAutoResumeBlocked(t.Context(), &registry.GetAutoResumeBlockedReq{})
		require.NoError(t, err)
		require.True(t, latch.Blocked)

		resumed, err := restarted.SystemResume(t.Context(), &run.SystemResumeReq{})
		require.NoError(t, err)
		require.False(t, resumed.Paused)
		after, err := f.registry.GetAutoResumeBlocked(t.Context(), &registry.GetAutoResumeBlockedReq{})
		require.NoError(t, err)
		assert.False(t, after.Blocked)
	})
}
