package run_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stage16RecordingRunController struct {
	mu        sync.Mutex
	pauses    map[string][]run.PauseRunReq
	pausedCh  chan string
	blockID   string
	startedCh chan struct{}
	releaseCh chan struct{}
	startOnce sync.Once
	release   sync.Once
}

func newStage16RecordingRunController(blockID string) *stage16RecordingRunController {
	c := &stage16RecordingRunController{
		pauses:   make(map[string][]run.PauseRunReq),
		pausedCh: make(chan string, 16),
		blockID:  blockID,
	}
	if blockID != "" {
		c.startedCh = make(chan struct{})
		c.releaseCh = make(chan struct{})
	}
	return c
}

func (c *stage16RecordingRunController) PauseRun(ctx context.Context, runID string, req *run.PauseRunReq) (*run.PauseRunResp, error) {
	if c.blockID != "" && runID == c.blockID {
		c.startOnce.Do(func() { close(c.startedCh) })
		select {
		case <-c.releaseCh:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if req == nil {
		req = &run.PauseRunReq{}
	}
	recorded := *req
	if req.GraceSeconds != nil {
		grace := *req.GraceSeconds
		recorded.GraceSeconds = &grace
	}
	c.mu.Lock()
	c.pauses[runID] = append(c.pauses[runID], recorded)
	c.mu.Unlock()
	select {
	case c.pausedCh <- runID:
	default:
	}
	return &run.PauseRunResp{
		Paused:      true,
		RunID:       runID,
		Status:      run.RunStatusPaused,
		PauseSource: req.PauseSource,
	}, nil
}

func (c *stage16RecordingRunController) ResumeRun(_ context.Context, runID string, _ *run.ResumeRunReq) (*run.ResumeRunResp, error) {
	return &run.ResumeRunResp{Resumed: true, RunID: runID, Status: run.RunStatusRunning}, nil
}

func (c *stage16RecordingRunController) unblock() {
	if c.releaseCh != nil {
		c.release.Do(func() { close(c.releaseCh) })
	}
}

func (c *stage16RecordingRunController) lastPause(runID string) (run.PauseRunReq, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	calls := c.pauses[runID]
	if len(calls) == 0 {
		return run.PauseRunReq{}, false
	}
	return calls[len(calls)-1], true
}

func (c *stage16RecordingRunController) waitForPause(t *testing.T, runID string) run.PauseRunReq {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case id := <-c.pausedCh:
			if id != runID {
				continue
			}
			req, ok := c.lastPause(runID)
			require.True(t, ok, "pause request for %s was signalled but not recorded", runID)
			return req
		case <-timeout:
			t.Fatalf("timed out waiting for E-Stop PauseRun of %s", runID)
		}
	}
}

func stage16ContainsRunID(ids []string, runID string) bool {
	for _, id := range ids {
		if id == runID {
			return true
		}
	}
	return false
}

// TestStage16RegressionDeferredEstopFencesLateAdmittedRun locks in QC-007: a Run admitted after a
// deferred E-Stop intent was persisted (while the work-plane latch endpoint returned 503) must be
// fenced when the latch recovers and the E-Stop becomes active, without repeating E-Stop.
func TestStage16RegressionDeferredEstopFencesLateAdmittedRun(t *testing.T) {
	t.Run("late_run_reopens_completed_transition", func(t *testing.T) {
		f := newStage16EvacuationRig(t, false)
		var reject atomic.Bool
		reject.Store(true)
		endpoint := stage16EstopLatchOutageEndpoint(t, f, &reject)
		ctrl := newStage16RecordingRunController("")
		op, _ := stage16NewOperatorWithEndpoint(t, endpoint.URL, f.client.Token, run.OperatorOptions{SystemRunController: ctrl})

		pending, err := op.SystemEmergencyStop(t.Context(), &run.SystemEmergencyStopReq{Reason: "latch outage with no runs"})
		require.NoError(t, err)
		require.NotEmpty(t, pending.RegistryLatchError)
		require.False(t, pending.EStop, "E-Stop must stay pending until the work-plane latch acknowledges")

		const runID = "late-run-after-latch-outage"
		admitted, err := op.UpsertRun(t.Context(), &run.UpsertRunReq{
			RequireNotPaused: true,
			Summary:          run.RunSummary{RunID: runID, Status: run.RunStatusRunning},
		})
		require.NoError(t, err)
		require.True(t, admitted.OK, "ordinary admission is expected while the deferred E-Stop is not yet effective")

		reject.Store(false)
		_, err = op.RecoverActiveRuns(t.Context(), &run.RecoverActiveRunsReq{})
		require.NoError(t, err)

		active, err := op.GetSystemPause(t.Context(), &run.GetSystemPauseReq{})
		require.NoError(t, err)
		require.True(t, active.Paused, "recovered E-Stop must publish the durable pause lock")
		require.True(t, active.EStop)
		managed := append(append([]string{}, active.PendingRunIDs...), active.AppliedRunIDs...)
		require.Contains(t, managed, runID, "recovered E-Stop must include a Run admitted during the latch outage")

		pauseReq := ctrl.waitForPause(t, runID)
		assert.Equal(t, run.PauseSourceEstop, pauseReq.PauseSource, "late Run must receive the generation-fenced E-Stop pause")
		assert.Equal(t, active.Generation, pauseReq.Generation)

		require.Eventually(t, func() bool {
			st, getErr := op.GetSystemPause(t.Context(), &run.GetSystemPauseReq{})
			if getErr != nil {
				return false
			}
			return stage16ContainsRunID(st.AppliedRunIDs, runID)
		}, 5*time.Second, 10*time.Millisecond, "reopened completed transition must apply the late Run's E-Stop pause")

		latch, err := f.registry.GetAutoResumeBlocked(t.Context(), &registry.GetAutoResumeBlockedReq{})
		require.NoError(t, err)
		assert.True(t, latch.Blocked, "durable E-Stop status and registry latch must converge active")

		resumed, err := op.SystemResume(t.Context(), &run.SystemResumeReq{})
		require.NoError(t, err)
		assert.False(t, resumed.Paused)
		assert.False(t, resumed.EStop)
		afterLatch, err := f.registry.GetAutoResumeBlocked(t.Context(), &registry.GetAutoResumeBlockedReq{})
		require.NoError(t, err)
		assert.False(t, afterLatch.Blocked, "explicit SystemResume must clear the work-plane latch")
	})

	t.Run("late_run_merged_into_inflight_transition", func(t *testing.T) {
		f := newStage16EvacuationRig(t, false)
		var reject atomic.Bool
		reject.Store(true)
		endpoint := stage16EstopLatchOutageEndpoint(t, f, &reject)
		const earlyRunID = "estop-inflight-run"
		const lateRunID = "estop-late-run-during-outage"
		ctrl := newStage16RecordingRunController(earlyRunID)
		t.Cleanup(ctrl.unblock)
		op, _ := stage16NewOperatorWithEndpoint(t, endpoint.URL, f.client.Token, run.OperatorOptions{SystemRunController: ctrl})

		_, err := op.UpsertRun(t.Context(), &run.UpsertRunReq{
			Summary: run.RunSummary{RunID: earlyRunID, Status: run.RunStatusRunning},
		})
		require.NoError(t, err)

		pending, err := op.SystemEmergencyStop(t.Context(), &run.SystemEmergencyStopReq{Reason: "latch outage with active run"})
		require.NoError(t, err)
		require.NotEmpty(t, pending.RegistryLatchError)
		require.False(t, pending.EStop)

		select {
		case <-ctrl.startedCh:
		case <-time.After(5 * time.Second):
			t.Fatal("in-flight deferred E-Stop transition never started")
		}

		admitted, err := op.UpsertRun(t.Context(), &run.UpsertRunReq{
			RequireNotPaused: true,
			Summary:          run.RunSummary{RunID: lateRunID, Status: run.RunStatusRunning},
		})
		require.NoError(t, err)
		require.True(t, admitted.OK, "late Run is admitted while the deferred E-Stop intent is pending")

		reject.Store(false)
		_, err = op.RecoverActiveRuns(t.Context(), &run.RecoverActiveRunsReq{})
		require.NoError(t, err)
		active, err := op.GetSystemPause(t.Context(), &run.GetSystemPauseReq{})
		require.NoError(t, err)
		require.True(t, active.Paused)
		require.True(t, active.EStop)
		managed := append(append([]string{}, active.PendingRunIDs...), active.AppliedRunIDs...)
		require.Contains(t, managed, lateRunID, "reconciliation must merge the late Run while the transition is in flight")

		ctrl.unblock()
		pauseReq := ctrl.waitForPause(t, lateRunID)
		assert.Equal(t, run.PauseSourceEstop, pauseReq.PauseSource, "merged late Run must receive the generation-fenced E-Stop pause")
		assert.Equal(t, active.Generation, pauseReq.Generation)

		require.Eventually(t, func() bool {
			st, getErr := op.GetSystemPause(t.Context(), &run.GetSystemPauseReq{})
			if getErr != nil {
				return false
			}
			return stage16ContainsRunID(st.AppliedRunIDs, earlyRunID) && stage16ContainsRunID(st.AppliedRunIDs, lateRunID)
		}, 5*time.Second, 10*time.Millisecond, "in-flight transition must re-sweep and apply the merged late Run")
	})
}
