package run_test

import (
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// realGateOperatorAdapter exposes the durable global pause lock from the harness's real
// OperatorActor so RunActor admission and dispatch fences are exercised end to end.
type realGateOperatorAdapter struct {
	inner run.OperatorIndex
}

func (r *realGateOperatorAdapter) UpsertRun(ctx context.Context, req *run.UpsertRunReq) (*run.UpsertRunResp, error) {
	return r.inner.UpsertRun(ctx, req)
}

func (r *realGateOperatorAdapter) RemoveRun(ctx context.Context, req *run.RemoveRunReq) (*run.RemoveRunResp, error) {
	return r.inner.RemoveRun(ctx, req)
}

func (r *realGateOperatorAdapter) GetSystemPauseStatus(ctx context.Context) (*run.SystemPauseResp, error) {
	if oa, ok := r.inner.(*operatorAdapter); ok {
		return oa.op.GetSystemPause(ctx, &run.GetSystemPauseReq{})
	}
	return &run.SystemPauseResp{}, nil
}

func (r *realGateOperatorAdapter) BeginSchedulingAdmission(ctx context.Context, req *run.BeginSchedulingAdmissionReq) (*run.BeginSchedulingAdmissionResp, error) {
	if oa, ok := r.inner.(*operatorAdapter); ok {
		return oa.op.BeginSchedulingAdmission(ctx, req)
	}
	return &run.BeginSchedulingAdmissionResp{Granted: false, Paused: true}, nil
}

func (r *realGateOperatorAdapter) EndSchedulingAdmission(ctx context.Context, req *run.EndSchedulingAdmissionReq) (*run.EndSchedulingAdmissionResp, error) {
	if oa, ok := r.inner.(*operatorAdapter); ok {
		return oa.op.EndSchedulingAdmission(ctx, req)
	}
	return &run.EndSchedulingAdmissionResp{OK: true}, nil
}

type blockingGetStore struct {
	blob.Store
	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

func (s *blockingGetStore) Get(ctx context.Context, key, expectedSHA256 string) (io.ReadCloser, blob.ObjectMeta, error) {
	s.once.Do(func() {
		close(s.entered)
		<-s.release
	})
	return s.Store.Get(ctx, key, expectedSHA256)
}

// QC-001: a Pause All committing while StartRun is still downloading its plan archive must reject
// the overlapping admission and never dispatch a worker task.
func TestRunActor_StartRun_PauseAllDuringArchiveDownloadRejectsAdmission(t *testing.T) {
	var blocking *blockingGetStore
	h := newRunHarnessTunedWithDeps(t, "run-qc001-overlap", nil, func(o *run.RunOptions) {
		blocking = &blockingGetStore{
			Store:   o.BlobStore,
			entered: make(chan struct{}),
			release: make(chan struct{}),
		}
		o.BlobStore = blocking
		o.OperatorIndex = &realGateOperatorAdapter{inner: o.OperatorIndex}
	})
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": pauseSingleWorkerHCL,
	})

	type startResult struct {
		resp *run.StartRunResp
		err  error
	}
	done := make(chan startResult, 1)
	go func() {
		resp, err := h.runActor.StartRun(h.ctx, &run.StartRunReq{
			RunID:       h.runID,
			PlanBlobKey: meta.Key,
			PlanSHA256:  meta.SHA256,
		})
		done <- startResult{resp: resp, err: err}
	}()

	awaitSignal(t, blocking.entered)
	pauseResp, err := h.opActor.SystemPause(h.ctx, &run.SystemPauseReq{
		Reason:    "maintenance window",
		Immediate: true,
	})
	require.NoError(t, err)
	require.True(t, pauseResp.Paused)
	close(blocking.release)

	result := <-done
	require.NoError(t, result.err)
	require.NotNil(t, result.resp)
	assert.False(t, result.resp.Accepted)
	assert.Equal(t, run.ErrCodeSystemPaused, result.resp.ErrorCode)
	assert.Contains(t, result.resp.ErrorMessage, "maintenance window")

	state, err := h.runActor.GetRunState(h.ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	assert.Equal(t, run.ErrCodeNotFound, state.ErrorCode, "rejected admission must not persist Run state")
	assert.Equal(t, 0, h.nodeCtrl.snapshot(h.runID, "worker.w1").startCalls, "no worker dispatch while globally paused")
}

// QC-001: when the pre-check cannot see the lock (legacy operator adapter without the gate
// capability), OperatorActor's atomic UpsertRun admission guard still refuses a fresh run.
func TestRunActor_StartRun_OperatorAdmissionRejectedWhileGloballyPaused(t *testing.T) {
	ctx := context.Background()
	h := newRunHarness(t, "run-qc001-admission")
	meta, _ := buildAndStoreSofaPlan(t, h.ctx, h.blobStore, h.runID, map[string]string{
		"main.sofa.hcl": pauseSingleWorkerHCL,
	})
	pauseResp, err := h.opActor.SystemPause(ctx, &run.SystemPauseReq{Reason: "maintenance", Immediate: true})
	require.NoError(t, err)
	require.True(t, pauseResp.Paused)

	resp, err := h.runActor.StartRun(ctx, &run.StartRunReq{
		RunID:       h.runID,
		PlanBlobKey: meta.Key,
		PlanSHA256:  meta.SHA256,
	})
	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.False(t, resp.Accepted)
	assert.Equal(t, run.ErrCodeSystemPaused, resp.ErrorCode)
	assert.Contains(t, resp.ErrorMessage, "maintenance")

	state, err := h.runActor.GetRunState(ctx, &run.GetRunStateReq{})
	require.NoError(t, err)
	assert.Equal(t, run.ErrCodeNotFound, state.ErrorCode)
	assert.Equal(t, 0, h.nodeCtrl.snapshot(h.runID, "worker.w1").startCalls)
}

// QC-002: the per-node rerun must be fenced by the durable global pause lock and must clear pause
// provenance when a permitted rerun actually reopens the run.
func TestRunActor_RerunNode_FencedByGlobalPauseAndClearsPauseProvenance(t *testing.T) {
	ctx := context.Background()
	h, gate := newGatedRunHarness(t, "run-qc002-rerun", false)
	startGatedRun(t, h)

	gate.setPaused(true, 1)
	startsBefore := h.nodeCtrl.snapshot(h.runID, "worker.w1").startCalls
	refused, err := h.runActor.RerunNode(ctx, &run.RerunNodeReq{NodeAddr: "worker.w1", Reason: "retry"})
	require.NoError(t, err)
	require.NotNil(t, refused)
	assert.False(t, refused.Accepted)
	assert.Equal(t, run.ErrCodeSystemPaused, refused.ErrorCode)
	assert.NotEmpty(t, refused.ErrorMessage)
	assert.Equal(t, run.RunStatusRunning, pauseSingleState(t, h).Status, "refused rerun must not reopen the run")
	assert.Equal(t, startsBefore, h.nodeCtrl.snapshot(h.runID, "worker.w1").startCalls)

	gate.setPaused(false, 0)
	_, err = h.runActor.PauseRun(ctx, &run.PauseRunReq{
		PauseSource:  run.PauseSourceGlobal,
		Generation:   2,
		GraceSeconds: intPtr(30),
	})
	require.NoError(t, err)
	before := pauseResumeQueueStateOf(t, h)
	require.Equal(t, run.RunStatusPausing, before.Status)
	require.NotZero(t, before.PauseGraceDeadline)

	allowed, err := h.runActor.RerunNode(ctx, &run.RerunNodeReq{NodeAddr: "worker.w1", Reason: "retry"})
	require.NoError(t, err)
	require.NotNil(t, allowed)
	require.True(t, allowed.Accepted, "unpaused rerun must be accepted: %+v", allowed)
	assert.Equal(t, run.RunStatusRunning, allowed.RunStatus)

	doc := pauseSingleStateDoc(t, h)
	for _, field := range []string{
		"pause_source", "resume_queued_source", "resume_queued_generation", "force_pause",
	} {
		val, present := doc[field]
		assert.True(t, !present || val == nil || val == "" || val == float64(0),
			"pause provenance field %s must be cleared, got %#v", field, val)
	}
	for _, field := range []string{"manual_paused", "resume_queued"} {
		val, present := doc[field]
		assert.True(t, !present || val == nil || val == false,
			"pause flag %s must be cleared, got %#v", field, val)
	}
	after := pauseResumeQueueStateOf(t, h)
	assert.True(t, after.PauseGraceDeadline.IsZero())
	assert.True(t, after.PausedAt.IsZero())
	assert.Equal(t, run.RunStatusRunning, after.Status)
}

// QC-004: restart recovery replaying the same global pause generation must preserve the persisted
// grace deadline instead of restarting the timer.
func TestRunActor_PauseReplay_SameGenerationPreservesGraceDeadline(t *testing.T) {
	ctx := context.Background()
	h := startPauseSingleRun(t, "run-qc004-replay", pauseSingleWorkerHCL)

	first, err := h.runActor.PauseRun(ctx, &run.PauseRunReq{
		PauseSource:  run.PauseSourceGlobal,
		Generation:   1,
		GraceSeconds: intPtr(30),
	})
	require.NoError(t, err)
	require.Equal(t, run.RunStatusPausing, first.Status)
	original := pauseResumeQueueStateOf(t, h).PauseGraceDeadline
	require.NotZero(t, original)

	h.clock.Advance(10 * time.Second)
	replay, err := h.runActor.PauseRun(ctx, &run.PauseRunReq{
		PauseSource:  run.PauseSourceGlobal,
		Generation:   1,
		GraceSeconds: intPtr(30),
	})
	require.NoError(t, err)
	assert.False(t, replay.Skipped, "same-generation recovery replay must retry pause side effects")
	assert.Equal(t, original, pauseResumeQueueStateOf(t, h).PauseGraceDeadline,
		"same-generation replay must not reset the durable grace deadline")

	h.clock.Advance(40 * time.Second)
	lateReplay, err := h.runActor.PauseRun(ctx, &run.PauseRunReq{
		PauseSource:  run.PauseSourceGlobal,
		Generation:   1,
		GraceSeconds: intPtr(30),
	})
	require.NoError(t, err)
	assert.False(t, lateReplay.Skipped)
	assert.Equal(t, original, pauseResumeQueueStateOf(t, h).PauseGraceDeadline,
		"an already-expired deadline must stay expired after replay, not move into the future")

	fresh, err := h.runActor.PauseRun(ctx, &run.PauseRunReq{
		PauseSource:  run.PauseSourceGlobal,
		Generation:   2,
		GraceSeconds: intPtr(30),
	})
	require.NoError(t, err)
	assert.False(t, fresh.Skipped)
	advanced := pauseResumeQueueStateOf(t, h).PauseGraceDeadline
	assert.Equal(t, h.clock.Now().Add(30*time.Second), advanced,
		"a fresh generation computes a new deadline")
}

// QC-006: a manual resume queued while PAUSING must not reopen or dispatch the run after a global
// pause commits; the manual provenance stays frozen until SystemResume clears the lock.
func TestRunActor_QueuedManualResume_FencedByGlobalPause(t *testing.T) {
	ctx := context.Background()
	h, gate := newGatedRunHarness(t, "run-qc006-queued-manual", false)
	startGatedRun(t, h)

	_, err := h.runActor.PauseRun(ctx, &run.PauseRunReq{})
	require.NoError(t, err)
	require.Equal(t, run.RunStatusPausing, pauseResumeQueueStateOf(t, h).Status)

	queued, err := h.runActor.ResumeRun(ctx, &run.ResumeRunReq{})
	require.NoError(t, err)
	assert.True(t, queued.Queued)
	beforeSettle := pauseResumeQueueStateOf(t, h)
	require.True(t, beforeSettle.ResumeQueued)
	require.True(t, beforeSettle.ManualPaused)

	gate.setPaused(true, 1)
	startsBefore := h.nodeCtrl.snapshot(h.runID, "worker.w1").startCalls
	sendPausedNodeEvent(t, h, "worker.w1")

	require.Eventually(t, func() bool {
		st := pauseResumeQueueStateOf(t, h)
		return st.Status == run.RunStatusPaused && st.ResumeQueued
	}, 2*time.Second, 5*time.Millisecond)
	frozen := pauseResumeQueueStateOf(t, h)
	assert.True(t, frozen.ManualPaused, "manual provenance must be preserved while frozen")
	assert.True(t, frozen.ResumeQueued, "the deferred manual resume must remain queued while paused")
	assert.Equal(t, startsBefore, h.nodeCtrl.snapshot(h.runID, "worker.w1").startCalls,
		"no worker dispatch may happen while globally paused")

	// Another reconcile turn while still paused must remain fenced.
	_, err = h.runActor.Reconcile(ctx, &run.ReconcileReq{Reason: "while-paused"})
	require.NoError(t, err)
	stillFrozen := pauseResumeQueueStateOf(t, h)
	assert.Equal(t, run.RunStatusPaused, stillFrozen.Status)
	assert.True(t, stillFrozen.ResumeQueued)
	assert.Equal(t, startsBefore, h.nodeCtrl.snapshot(h.runID, "worker.w1").startCalls)

	// Once the global lock clears, the queued manual resume applies.
	gate.setPaused(false, 1)
	_, err = h.runActor.Reconcile(ctx, &run.ReconcileReq{Reason: "after-resume"})
	require.NoError(t, err)
	resumed := pauseResumeQueueStateOf(t, h)
	assert.Equal(t, run.RunStatusRunning, resumed.Status)
	assert.False(t, resumed.ResumeQueued)
	assert.False(t, resumed.ManualPaused)
}

type recordedSystemPublish struct {
	pubsub string
	topic  string
	data   any
}

type recordingSystemPublisher struct {
	mu     sync.Mutex
	events []recordedSystemPublish
}

func (r *recordingSystemPublisher) PublishEvent(_ context.Context, pubsub, topic string, data any) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, recordedSystemPublish{pubsub: pubsub, topic: topic, data: data})
	return nil
}

func (r *recordingSystemPublisher) snapshot() []recordedSystemPublish {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]recordedSystemPublish(nil), r.events...)
}

// QC-003: background target outcomes must be published authoritatively with a bumped revision, and
// the same-generation status after resume must keep nonzero UpdatedAt/Revision for the WebUI guard.
func TestOperatorActor_SystemPauseProgress_PublishesAuthoritativeFailureAndResumeRevision(t *testing.T) {
	now := time.Date(2026, time.March, 1, 12, 0, 0, 0, time.UTC)
	ctrl := &fakeSystemRunController{
		runs:     map[string]*fakeSystemRun{"run-fail": {status: run.RunStatusRunning}},
		pauseErr: errors.New("sidecar unavailable"),
	}
	pub := &recordingSystemPublisher{}
	op := run.NewOperatorActor(run.OperatorOptions{
		SystemRunController: ctrl,
		Clock:               func() time.Time { return now },
		StatusPublisher:     pub,
	})
	op.SetID(run.GlobalOperatorActorID)
	op.SetStateManager(newMemoryStateManager())
	upsertSystemSummary(t, op, run.RunSummary{RunID: "run-fail", Status: run.RunStatusRunning})

	ctx := context.Background()
	initial, err := op.SystemPause(ctx, &run.SystemPauseReq{Reason: "maintenance", Immediate: true})
	require.NoError(t, err)
	require.True(t, initial.Paused)
	initialRevision := initial.Revision

	var settled *run.SystemPauseResp
	require.Eventually(t, func() bool {
		resp, gErr := op.GetSystemPause(ctx, &run.GetSystemPauseReq{})
		if gErr != nil {
			return false
		}
		settled = resp
		return len(resp.PendingRunIDs) == 0 && len(resp.FailedRuns) > 0
	}, 2*time.Second, 5*time.Millisecond)
	require.NotNil(t, settled)
	assert.Equal(t, 0, settled.PendingCount)
	assert.Contains(t, settled.FailedRuns, "run-fail")
	assert.Greater(t, settled.Revision, initialRevision, "revision must advance on background target outcome")
	assert.NotZero(t, settled.UpdatedAt)

	var authoritative *run.SystemPauseResp
	for _, ev := range pub.snapshot() {
		if ev.topic != run.DefaultSystemEventsTopic {
			continue
		}
		if resp, ok := ev.data.(*run.SystemPauseResp); ok && len(resp.FailedRuns) > 0 {
			authoritative = resp
		}
	}
	require.NotNil(t, authoritative, "authoritative failure snapshot must be published for WebSocket delivery")
	assert.Equal(t, 0, authoritative.PendingCount)
	assert.Contains(t, authoritative.FailedRuns, "run-fail")
	assert.GreaterOrEqual(t, authoritative.Revision, settled.Revision)

	// Resume with no global targets: the GET after resume must still carry the last status
	// revision/updated_at so a same-generation snapshot is not mistaken for stale.
	_, err = op.SystemPause(ctx, &run.SystemPauseReq{Immediate: true})
	require.NoError(t, err)
	resumed, err := op.SystemResume(ctx, &run.SystemResumeReq{})
	require.NoError(t, err)
	assert.False(t, resumed.Paused)
	assert.Greater(t, resumed.Revision, settled.Revision)
	afterResume, err := op.GetSystemPause(ctx, &run.GetSystemPauseReq{})
	require.NoError(t, err)
	assert.False(t, afterResume.Paused)
	assert.GreaterOrEqual(t, afterResume.Revision, resumed.Revision)
	assert.NotZero(t, afterResume.UpdatedAt, "same-generation GET after resume must keep a nonzero updated_at")
}

// QC-011: a standalone manual pause that changes displayed pause provenance after Pause All has
// no pending targets must bump the revision and publish an authoritative snapshot so connected
// dashboards refresh their manual/global counts.
func TestOperatorActor_UpsertRun_PublishesStatusWhenManualProvenanceChangesAfterPauseAll(t *testing.T) {
	now := time.Date(2026, time.March, 2, 9, 0, 0, 0, time.UTC)
	ctrl := &fakeSystemRunController{
		runs: map[string]*fakeSystemRun{"run-prov": {status: run.RunStatusRunning}},
	}
	pub := &recordingSystemPublisher{}
	op := run.NewOperatorActor(run.OperatorOptions{
		SystemRunController: ctrl,
		Clock:               func() time.Time { return now },
		StatusPublisher:     pub,
	})
	op.SetID(run.GlobalOperatorActorID)
	op.SetStateManager(newMemoryStateManager())
	upsertSystemSummary(t, op, run.RunSummary{RunID: "run-prov", Status: run.RunStatusRunning})

	ctx := context.Background()
	_, err := op.SystemPause(ctx, &run.SystemPauseReq{Reason: "maintenance", Immediate: true})
	require.NoError(t, err)
	settled := waitSystemPauseSettled(t, op)
	require.Zero(t, settled.PendingCount)
	require.Zero(t, settled.ManualPausedCount)
	require.Equal(t, 1, settled.GlobalPausedCount)
	revisionBefore := settled.Revision
	eventsBefore := len(pub.snapshot())

	now = now.Add(time.Minute)
	upsert, err := op.UpsertRun(ctx, &run.UpsertRunReq{Summary: run.RunSummary{
		RunID:        "run-prov",
		Status:       run.RunStatusPaused,
		ManualPaused: true,
		PauseSource:  run.PauseSourceManual,
	}})
	require.NoError(t, err)
	require.True(t, upsert.OK)

	after, err := op.GetSystemPause(ctx, &run.GetSystemPauseReq{})
	require.NoError(t, err)
	assert.Zero(t, after.GlobalPausedCount)
	assert.Equal(t, 1, after.ManualPausedCount)
	assert.Greater(t, after.Revision, revisionBefore, "provenance change must advance the status revision")

	var published *run.SystemPauseResp
	for _, ev := range pub.snapshot()[eventsBefore:] {
		if ev.topic != run.DefaultSystemEventsTopic {
			continue
		}
		if snap, ok := ev.data.(*run.SystemPauseResp); ok && snap.Revision == after.Revision {
			published = snap
		}
	}
	require.NotNil(t, published, "provenance change must publish a revisioned authoritative status snapshot")
	assert.Zero(t, published.GlobalPausedCount)
	assert.Equal(t, 1, published.ManualPausedCount)
}
