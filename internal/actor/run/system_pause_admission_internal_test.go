package run

import (
	"context"
	"sync"
	"testing"
	"time"

	mergeapi "github.com/lonegunmanb/sofa/internal/actor/mergeapi"
	"github.com/lonegunmanb/sofa/internal/worker/runner"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// admissionGateStub models the durable OperatorActor admission gate. It records the lease
// lifecycle so callers can assert that a refused side effect never holds or releases a lease.
type admissionGateStub struct {
	mu             sync.Mutex
	granted        bool
	beginCalls     int
	endCalls       int
	lastRunID      string
	lastLeaseID    string
	lastEndLeaseID string
}

func (g *admissionGateStub) UpsertRun(context.Context, *UpsertRunReq) (*UpsertRunResp, error) {
	return &UpsertRunResp{}, nil
}

func (g *admissionGateStub) RemoveRun(context.Context, *RemoveRunReq) (*RemoveRunResp, error) {
	return &RemoveRunResp{}, nil
}

func (g *admissionGateStub) GetSystemPauseStatus(context.Context) (*SystemPauseResp, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return &SystemPauseResp{Paused: !g.granted}, nil
}

func (g *admissionGateStub) BeginSchedulingAdmission(_ context.Context, req *BeginSchedulingAdmissionReq) (*BeginSchedulingAdmissionResp, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.beginCalls++
	g.lastRunID = req.RunID
	if !g.granted {
		return &BeginSchedulingAdmissionResp{
			Granted:      false,
			Paused:       true,
			ErrorCode:    ErrCodeSystemPaused,
			ErrorMessage: "system is globally paused",
		}, nil
	}
	g.lastLeaseID = "lease-1"
	return &BeginSchedulingAdmissionResp{Granted: true, LeaseID: "lease-1"}, nil
}

func (g *admissionGateStub) EndSchedulingAdmission(_ context.Context, req *EndSchedulingAdmissionReq) (*EndSchedulingAdmissionResp, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.endCalls++
	g.lastEndLeaseID = req.LeaseID
	return &EndSchedulingAdmissionResp{OK: true}, nil
}

func (g *admissionGateStub) counts() (begin, end int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.beginCalls, g.endCalls
}

func (g *admissionGateStub) admitCalls() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.beginCalls
}

type admissionRecordingDispatcher struct {
	mu          sync.Mutex
	afterCalls  int
	pollCalls   int
	releaseFunc func(context.Context)
}

func (d *admissionRecordingDispatcher) DispatchGitOp(context.Context, GitTaskRequest) {}

func (d *admissionRecordingDispatcher) DispatchAfterStep(ctx context.Context, _ AfterStepTaskRequest) {
	d.mu.Lock()
	d.afterCalls++
	d.mu.Unlock()
}

func (d *admissionRecordingDispatcher) DispatchTrapPoll(ctx context.Context, _ TrapPollTaskRequest) {
	d.mu.Lock()
	d.pollCalls++
	d.mu.Unlock()
}

func (d *admissionRecordingDispatcher) DispatchAfterStepAdmitted(ctx context.Context, _ AfterStepTaskRequest, release func(context.Context)) {
	d.mu.Lock()
	d.afterCalls++
	d.releaseFunc = release
	d.mu.Unlock()
}

func (d *admissionRecordingDispatcher) DispatchTrapPollAdmitted(ctx context.Context, _ TrapPollTaskRequest, release func(context.Context)) {
	d.mu.Lock()
	d.pollCalls++
	d.releaseFunc = release
	d.mu.Unlock()
}

func (d *admissionRecordingDispatcher) calls() (after, poll int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.afterCalls, d.pollCalls
}

func (d *admissionRecordingDispatcher) release() {
	d.mu.Lock()
	fn := d.releaseFunc
	d.mu.Unlock()
	if fn != nil {
		fn(context.Background())
	}
}

type admissionRecordingMergeController struct {
	mu           sync.Mutex
	enqueueCalls int
}

func (m *admissionRecordingMergeController) EnqueueCandidate(context.Context, string, string, *mergeapi.EnqueueCandidateReq) (*mergeapi.EnqueueCandidateResp, error) {
	m.mu.Lock()
	m.enqueueCalls++
	m.mu.Unlock()
	return &mergeapi.EnqueueCandidateResp{}, nil
}

func (m *admissionRecordingMergeController) CancelByRun(context.Context, string, string, *mergeapi.CancelByRunReq) (*mergeapi.CancelByRunResp, error) {
	return &mergeapi.CancelByRunResp{}, nil
}

func (m *admissionRecordingMergeController) GetMergeState(context.Context, string, string) (*mergeapi.GetMergeStateResp, error) {
	return &mergeapi.GetMergeStateResp{}, nil
}

func (m *admissionRecordingMergeController) Recover(context.Context, string, string, *mergeapi.RecoverReq) (*mergeapi.RecoverResp, error) {
	return &mergeapi.RecoverResp{}, nil
}

func (m *admissionRecordingMergeController) calls() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.enqueueCalls
}

type admissionReminderStub struct{}

func (admissionReminderStub) EnsureReconcileReminder(context.Context, string, string, string, time.Duration, time.Duration) error {
	return nil
}

func (admissionReminderStub) UnregisterReconcileReminder(context.Context, string, string, string) error {
	return nil
}

func (admissionReminderStub) EnsureStepReminder(context.Context, string, string, string, time.Duration) error {
	return nil
}

func (admissionReminderStub) UnregisterStepReminder(context.Context, string, string, string) error {
	return nil
}

func (admissionReminderStub) EnsurePeriodicStepReminder(context.Context, string, string, string, time.Duration, time.Duration) error {
	return nil
}

func (admissionReminderStub) EnsureDeleteReminder(context.Context, string, string, string, time.Duration, time.Duration) error {
	return nil
}

func (admissionReminderStub) UnregisterDeleteReminder(context.Context, string, string, string) error {
	return nil
}

func newAdmissionTestActor(gate *admissionGateStub, dispatcher *admissionRecordingDispatcher, merges *admissionRecordingMergeController) *RunActor {
	a := NewRunActor(RunOptions{
		OperatorIndex:     gate,
		TaskDispatcher:    dispatcher,
		MergeController:   merges,
		ReminderScheduler: admissionReminderStub{},
	})
	a.SetID("run-1")
	return a
}

func TestRunActor_SchedulingAdmission_RefusesFreshSideEffectsWhilePausePending(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("task dispatch", func(t *testing.T) {
		gate := &admissionGateStub{granted: false}
		disp := &admissionRecordingDispatcher{}
		merges := &admissionRecordingMergeController{}
		a := newAdmissionTestActor(gate, disp, merges)
		st := persistedRunState{RunID: "run-1"}

		n, failed, err := a.applyReconcileDispatches(ctx, "run-1", &st, reconcilePlanResult{
			dispatches: []dispatchNodeAction{{canonAddr: "node.worker"}},
		})
		require.NoError(t, err)
		assert.False(t, failed)
		assert.Zero(t, n)
		assert.Equal(t, 1, gate.admitCalls())
		after, poll := disp.calls()
		assert.Zero(t, after)
		assert.Zero(t, poll)
		begin, end := gate.counts()
		assert.Equal(t, 1, begin)
		assert.Zero(t, end, "a paused admission must not retain or release a lease")
	})

	t.Run("merge enqueue", func(t *testing.T) {
		gate := &admissionGateStub{granted: false}
		disp := &admissionRecordingDispatcher{}
		merges := &admissionRecordingMergeController{}
		a := newAdmissionTestActor(gate, disp, merges)
		st := persistedRunState{RunID: "run-1"}
		plan := reconcilePlanResult{enqueues: []enqueueMergeAction{{
			repoURL: "https://example.test/repo.git",
			req:     &mergeapi.EnqueueCandidateReq{RunID: "run-1"},
		}}}

		n, _, err := a.applyReconcileEnqueues(ctx, &st, nil, &plan, false)
		require.NoError(t, err)
		assert.Zero(t, n)
		assert.Zero(t, merges.calls(), "merge enqueue must not run while Pause All is pending")
		begin, end := gate.counts()
		assert.Equal(t, 1, begin)
		assert.Zero(t, end, "a paused admission must not retain or release a lease")
	})

	t.Run("after step dispatch", func(t *testing.T) {
		gate := &admissionGateStub{granted: false}
		disp := &admissionRecordingDispatcher{}
		merges := &admissionRecordingMergeController{}
		a := newAdmissionTestActor(gate, disp, merges)
		plan := reconcilePlanResult{afterDispatches: []afterStepDispatch{{
			hostCanon: "node.worker",
			req:       runner.ExecuteActionRequest{RunID: "run-1"},
		}}}

		require.NoError(t, a.dispatchAfterChainSteps(ctx, plan))
		after, _ := disp.calls()
		assert.Zero(t, after, "after step must not execute while Pause All is pending")
		begin, end := gate.counts()
		assert.Equal(t, 1, begin)
		assert.Zero(t, end, "a paused admission must not retain or release a lease")
	})

	t.Run("trap poll dispatch", func(t *testing.T) {
		gate := &admissionGateStub{granted: false}
		disp := &admissionRecordingDispatcher{}
		merges := &admissionRecordingMergeController{}
		a := newAdmissionTestActor(gate, disp, merges)
		st := persistedRunState{RunID: "run-1"}
		plan := reconcilePlanResult{trapPolls: []trapPollAction{{
			hostCanon: "node.worker",
			req:       runner.PollTrapRequest{RunID: "run-1"},
		}}}

		a.applyTrapSuspensionActions(ctx, st, plan)
		_, poll := disp.calls()
		assert.Zero(t, poll, "trap poll must not execute while Pause All is pending")
		begin, end := gate.counts()
		assert.Equal(t, 1, begin)
		assert.Zero(t, end, "a paused admission must not retain or release a lease")
	})
}

func TestRunActor_SchedulingAdmission_ReleasesLeaseAfterAdmittedSideEffect(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("after step holds lease until dispatcher releases", func(t *testing.T) {
		gate := &admissionGateStub{granted: true}
		disp := &admissionRecordingDispatcher{}
		a := newAdmissionTestActor(gate, disp, &admissionRecordingMergeController{})
		plan := reconcilePlanResult{afterDispatches: []afterStepDispatch{{
			hostCanon: "node.worker",
			req:       runner.ExecuteActionRequest{RunID: "run-1"},
		}}}

		require.NoError(t, a.dispatchAfterChainSteps(ctx, plan))
		after, _ := disp.calls()
		assert.Equal(t, 1, after)
		begin, end := gate.counts()
		assert.Equal(t, 1, begin)
		assert.Zero(t, end, "lease must stay held while the after-step side effect runs")

		disp.release()
		_, end = gate.counts()
		assert.Equal(t, 1, end, "lease must be released after the after-step side effect")
	})

	t.Run("trap poll holds lease until dispatcher releases", func(t *testing.T) {
		gate := &admissionGateStub{granted: true}
		disp := &admissionRecordingDispatcher{}
		a := newAdmissionTestActor(gate, disp, &admissionRecordingMergeController{})
		st := persistedRunState{RunID: "run-1"}
		plan := reconcilePlanResult{trapPolls: []trapPollAction{{
			hostCanon: "node.worker",
			req:       runner.PollTrapRequest{RunID: "run-1"},
		}}}

		a.applyTrapSuspensionActions(ctx, st, plan)
		_, poll := disp.calls()
		assert.Equal(t, 1, poll)
		begin, end := gate.counts()
		assert.Equal(t, 1, begin)
		assert.Zero(t, end, "lease must stay held while the trap poll side effect runs")

		disp.release()
		_, end = gate.counts()
		assert.Equal(t, 1, end, "lease must be released after the trap poll side effect")
	})
}
