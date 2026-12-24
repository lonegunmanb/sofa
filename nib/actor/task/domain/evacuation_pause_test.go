package domain_test

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gentask "github.com/lonegunmanb/sofa/nib/actor/gen/task"
	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	taskdomain "github.com/lonegunmanb/sofa/nib/actor/task/domain"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/model"
)

func testNow() time.Time { return time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC) }

func testSpec(generation uint64) model.TaskSpec {
	owner := model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: "run-1", SubID: "node.a"}
	return model.TaskSpec{TaskID: model.TaskID(owner, generation), Owner: owner, Executor: "sofa.worker.v1", Generation: generation, Payload: []byte(`{"step":"one"}`)}
}

func submitReqs(generation uint64) *tasktypes.SubmitTaskReq {
	return &tasktypes.SubmitTaskReq{Spec: testSpec(generation), IssuedAt: testNow().Add(-time.Minute), SubmitDeadline: testNow().Add(10 * time.Minute)}
}

func evacuationTask(status model.TaskStatus) taskdomain.State {
	return taskdomain.State{Task: &taskdomain.TaskRecord{
		TaskID: testSpec(1).TaskID, Generation: 1, Attempt: 4,
		Status: status, ProcessID: "process-a", AppliedControlVersion: 11,
	}}
}

func evacuationPauseReq() *tasktypes.PauseTaskReq {
	return &tasktypes.PauseTaskReq{
		TaskID: testSpec(1).TaskID, Generation: 1, ControlVersion: 12,
		Source: tasktypes.PauseSourceEvacuation, ExpectedProcessID: "process-a",
	}
}

func evacuationResumeReq() *tasktypes.ResumeTaskReq {
	return &tasktypes.ResumeTaskReq{
		TaskID: testSpec(1).TaskID, Generation: 1, ControlVersion: 12,
		Source: tasktypes.PauseSourceEvacuation, EvacuationProcessID: "process-a",
	}
}

func pendingEvacuationAssertions(t *testing.T) {
	t.Helper()
}

// Only the persisted provenance fields are absent in the test-author checkpoint.
func setFixturePauseSource(rec *taskdomain.TaskRecord, source tasktypes.PauseSource) {
	field := reflect.ValueOf(rec).Elem().FieldByName("PauseSource")
	if field.IsValid() {
		field.SetString(string(source))
	}
}

func assertProvenance(t *testing.T, rec *taskdomain.TaskRecord, source tasktypes.PauseSource, process string) {
	t.Helper()
	assertTaskStringField(t, rec, "PauseSource", string(source))
	assertTaskStringField(t, rec, "EvacuationProcessID", process)
}

func assertTaskStringField(t *testing.T, rec *taskdomain.TaskRecord, name, want string) {
	t.Helper()
	field := reflect.ValueOf(rec).Elem().FieldByName(name)
	if assert.True(t, field.IsValid(), "TaskRecord.%s must be persisted", name) {
		assert.Equal(t, want, field.String(), name)
	}
}

func persistedTaskSnapshot(t *testing.T, st taskdomain.State) string {
	t.Helper()
	data, err := json.Marshal(st)
	require.NoError(t, err)
	return string(data)
}

func assertPauseRejected(t *testing.T, verdict taskdomain.PauseVerdict, resp *tasktypes.PauseTaskResp) {
	t.Helper()
	assert.Equal(t, taskdomain.PauseRejected, verdict)
	assert.False(t, resp.Accepted)
}

func assertResumeRejected(t *testing.T, verdict taskdomain.ResumeVerdict, resp *tasktypes.ResumeTaskResp) {
	t.Helper()
	assert.Equal(t, taskdomain.ResumeRejected, verdict)
	assert.False(t, resp.Accepted)
}

func protectedEvacuationTask(status model.TaskStatus, source tasktypes.PauseSource, estop uint64) taskdomain.State {
	st := evacuationTask(status)
	st.Task.ManualPaused = status == model.TaskStatusPaused
	st.Task.EstopGeneration = estop
	setFixturePauseSource(st.Task, source)
	if status == model.TaskStatusWaitingHuman || status == model.TaskStatusDecisionAnswered {
		st.Task.PendingDecisionID = "decision-a"
	}
	if status == model.TaskStatusDecisionAnswered {
		st.Task.DecisionAnswer = json.RawMessage(`{"approved":true}`)
	}
	return st
}

func TestEvacuation_AdversarialProtectedStates(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		status                  model.TaskStatus
		source                  tasktypes.PauseSource
		estop                   uint64
		pauseReady, resumeReady bool
	}{
		{name: "modern_manual", status: model.TaskStatusPaused, source: tasktypes.PauseSourceManual},
		{name: "legacy_manual", status: model.TaskStatusPaused},
		{name: "estop", status: model.TaskStatusPaused, source: tasktypes.PauseSourceEstop, estop: 4},
		{name: "waiting_human", status: model.TaskStatusWaitingHuman, resumeReady: true},
		{name: "decision_answered", status: model.TaskStatusDecisionAnswered, pauseReady: true},
		{name: "succeeded", status: model.TaskStatusSucceeded, pauseReady: true, resumeReady: true},
		{name: "failed", status: model.TaskStatusFailed, pauseReady: true, resumeReady: true},
		{name: "canceled", status: model.TaskStatusCanceled, pauseReady: true, resumeReady: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := protectedEvacuationTask(tc.status, tc.source, tc.estop)
			t.Run("pause", func(t *testing.T) { checkProtectedEvacuationPause(t, st.Clone(), tc.pauseReady) })
			t.Run("resume", func(t *testing.T) { checkProtectedEvacuationResume(t, st.Clone(), tc.resumeReady) })
		})
	}
}

func checkProtectedEvacuationPause(t *testing.T, st taskdomain.State, ready bool) {
	t.Helper()
	before := persistedTaskSnapshot(t, st)
	verdict, resp := taskdomain.Pause(&st, evacuationPauseReq(), testNow())
	require.NotNil(t, resp)
	if !ready {
		pendingEvacuationAssertions(t)
	}
	assertPauseRejected(t, verdict, resp)
	assert.Equal(t, before, persistedTaskSnapshot(t, st))
}

func checkProtectedEvacuationResume(t *testing.T, st taskdomain.State, ready bool) {
	t.Helper()
	req := evacuationResumeReq()
	if st.Task.Status == model.TaskStatusDecisionAnswered {
		req.DecisionID = "decision-a"
		manual := st.Clone()
		manualReq := *req
		manualReq.Source = ""
		verdict, resp := taskdomain.Resume(&manual, &manualReq, testNow())
		require.Equal(t, taskdomain.ResumeAccepted, verdict, "a matching answer must allow manual resume")
		require.True(t, resp.Accepted)
		require.Equal(t, model.TaskStatusQueued, manual.Task.Status)
	}
	before := persistedTaskSnapshot(t, st)
	verdict, resp := taskdomain.Resume(&st, req, testNow())
	require.NotNil(t, resp)
	if !ready {
		pendingEvacuationAssertions(t)
	}
	assertResumeRejected(t, verdict, resp)
	assert.Equal(t, before, persistedTaskSnapshot(t, st))
}

func evacuationBinding() *tasktypes.BindLeaseReq {
	return &tasktypes.BindLeaseReq{TaskID: testSpec(1).TaskID, Generation: 1, Attempt: 1,
		LeaseID: "lease-evac", LeaseKey: "key-evac", ProcessID: "process-a", AppID: "worker-a"}
}

func boundEvacuationTask(t *testing.T) taskdomain.State {
	t.Helper()
	st := evacuationTask(model.TaskStatusQueued)
	bind := evacuationBinding()
	bind.Attempt = st.Task.Attempt
	_, bound := taskdomain.BindLease(&st, bind, testNow())
	require.True(t, bound.Accepted, "%+v", bound)
	_, started := taskdomain.StartExecution(&st, &tasktypes.StartExecutionReq{
		TaskID: bind.TaskID, Generation: bind.Generation, Attempt: bind.Attempt, LeaseID: bind.LeaseID,
	}, testNow())
	require.True(t, started.Accepted, "%+v", started)
	require.Equal(t, model.TaskStatusRunning, st.Task.Status)
	require.Equal(t, uint64(11), st.Task.AppliedControlVersion)
	return st
}

func confirmEvacuationRelease(st *taskdomain.State) (taskdomain.ReleaseVerdict, *tasktypes.ConfirmReleaseResp) {
	bind := evacuationBinding()
	now := testNow().Add(time.Second)
	return taskdomain.ConfirmRelease(st, &tasktypes.ConfirmReleaseReq{
		TaskID: bind.TaskID, Generation: bind.Generation, LeaseID: bind.LeaseID, LeaseKey: bind.LeaseKey,
		Closed: true, ConfirmedAt: now,
	}, now)
}

func TestEvacuationPause_RejectsProcessMismatchWithoutMutation(t *testing.T) {
	st := boundEvacuationTask(t)
	before := persistedTaskSnapshot(t, st)
	req := evacuationPauseReq()
	req.ExpectedProcessID = "process-b"
	verdict, resp := taskdomain.Pause(&st, req, testNow().Add(time.Second))
	require.NotNil(t, resp)
	pendingEvacuationAssertions(t)
	assertPauseRejected(t, verdict, resp)
	assert.Equal(t, before, persistedTaskSnapshot(t, st))
}

func TestEvacuationLegacyJSON_ManualPauseCannotBeResumed(t *testing.T) {
	raw := []byte(`{"task":{"task_id":"legacy-task","generation":1,"attempt":2,"status":"PAUSED","manual_paused":true,"applied_control_version":7}}`)
	var st taskdomain.State
	require.NoError(t, json.Unmarshal(raw, &st))
	require.NotNil(t, st.Task)
	require.True(t, st.Task.ManualPaused)
	require.Equal(t, model.TaskStatusPaused, st.Task.Status)
	source, present := reflect.TypeFor[taskdomain.TaskRecord]().FieldByName("PauseSource")
	if present {
		require.Empty(t, reflect.ValueOf(*st.Task).FieldByIndex(source.Index).String())
	}
	before := persistedTaskSnapshot(t, st)
	req := evacuationResumeReq()
	req.TaskID, req.ControlVersion = st.Task.TaskID, 8
	verdict, resp := taskdomain.Resume(&st, req, testNow())
	require.NotNil(t, resp)
	pendingEvacuationAssertions(t)
	assertResumeRejected(t, verdict, resp)
	assert.Equal(t, before, persistedTaskSnapshot(t, st))
}

func TestEvacuationResume_RejectsDuringReleaseAndFencesOwner(t *testing.T) {
	st := boundEvacuationTask(t)
	_, pause := taskdomain.Pause(&st, evacuationPauseReq(), testNow())
	require.NotNil(t, pause)
	checkPendingEvacuationResume(t, st.Clone())
	released, confirmation := confirmEvacuationRelease(&st)
	require.NotNil(t, confirmation)
	t.Run("wrong_process_vs_owner", func(t *testing.T) {
		before := persistedTaskSnapshot(t, st)
		wrong := st.Clone()
		wrongReq := evacuationResumeReq()
		wrongReq.EvacuationProcessID = "process-b"
		wrongVerdict, wrongResp := taskdomain.Resume(&wrong, wrongReq, testNow().Add(2*time.Second))
		owner := st.Clone()
		ownerVerdict, ownerResp := taskdomain.Resume(&owner, evacuationResumeReq(), testNow().Add(2*time.Second))
		require.NotNil(t, wrongResp)
		require.NotNil(t, ownerResp)
		pendingEvacuationAssertions(t)
		require.True(t, pause.Accepted)
		require.Equal(t, taskdomain.ReleasePaused, released)
		require.True(t, confirmation.Released)
		require.Equal(t, model.TaskStatusPaused, st.Task.Status)
		assertProvenance(t, st.Task, tasktypes.PauseSourceEvacuation, "process-a")
		assertResumeRejected(t, wrongVerdict, wrongResp)
		assert.Equal(t, before, persistedTaskSnapshot(t, wrong))
		assert.Equal(t, taskdomain.ResumeAccepted, ownerVerdict)
		assert.True(t, ownerResp.Accepted)
		assert.Equal(t, model.TaskStatusQueued, owner.Task.Status)
	})
}

func checkPendingEvacuationResume(t *testing.T, st taskdomain.State) {
	t.Helper()
	t.Run("release_pending", func(t *testing.T) {
		before := persistedTaskSnapshot(t, st)
		req := evacuationResumeReq()
		req.ControlVersion = 13
		verdict, resp := taskdomain.Resume(&st, req, testNow().Add(time.Second))
		require.NotNil(t, resp)
		pendingEvacuationAssertions(t)
		require.Equal(t, model.TaskStatusPausing, st.Task.Status)
		require.Len(t, st.PendingReleases, 1)
		assertProvenance(t, st.Task, tasktypes.PauseSourceEvacuation, "process-a")
		assertResumeRejected(t, verdict, resp)
		assert.Equal(t, before, persistedTaskSnapshot(t, st))
	})
}

func TestEvacuationDuplicateRetry_IsIdempotent(t *testing.T) {
	st := boundEvacuationTask(t)
	_, pause := taskdomain.Pause(&st, evacuationPauseReq(), testNow())
	require.NotNil(t, pause)
	released, confirmation := confirmEvacuationRelease(&st)
	require.NotNil(t, confirmation)
	paused := st.Clone()
	replayPause := st.Clone()
	pauseVerdict, pauseResp := taskdomain.Pause(&replayPause, evacuationPauseReq(), testNow().Add(2*time.Second))
	resumeVerdict, resumeResp := taskdomain.Resume(&st, evacuationResumeReq(), testNow().Add(2*time.Second))
	queued := st.Clone()
	replayVerdict, replayResp := taskdomain.Resume(&st, evacuationResumeReq(), testNow().Add(3*time.Second))
	require.NotNil(t, pauseResp)
	require.NotNil(t, resumeResp)
	require.NotNil(t, replayResp)
	pendingEvacuationAssertions(t)
	require.True(t, pause.Accepted)
	require.Equal(t, taskdomain.ReleasePaused, released)
	require.True(t, confirmation.Released)
	require.Equal(t, model.TaskStatusPaused, paused.Task.Status)
	assertProvenance(t, paused.Task, tasktypes.PauseSourceEvacuation, "process-a")
	assertPauseRejected(t, pauseVerdict, pauseResp)
	assert.Equal(t, persistedTaskSnapshot(t, paused), persistedTaskSnapshot(t, replayPause))
	require.Equal(t, taskdomain.ResumeAccepted, resumeVerdict)
	require.True(t, resumeResp.Accepted)
	assert.Equal(t, model.TaskStatusQueued, queued.Task.Status)
	assert.Equal(t, uint64(5), queued.Task.Attempt)
	assertProvenance(t, queued.Task, "", "")
	assertResumeRejected(t, replayVerdict, replayResp)
	assert.Equal(t, persistedTaskSnapshot(t, queued), persistedTaskSnapshot(t, st))
}

func TestEvacuationProvenance_MonotonicallyEscalatesOnManualAndEstop(t *testing.T) {
	for _, tc := range []struct {
		name   string
		source tasktypes.PauseSource
		estop  uint64
	}{
		{name: "manual", source: tasktypes.PauseSourceManual},
		{name: "estop", source: tasktypes.PauseSourceEstop, estop: 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Run("release_pending", func(t *testing.T) { checkEvacuationEscalation(t, tc.source, tc.estop, false) })
			t.Run("release_confirmed", func(t *testing.T) { checkEvacuationEscalation(t, tc.source, tc.estop, true) })
		})
	}
}

func checkEvacuationEscalation(t *testing.T, source tasktypes.PauseSource, estop uint64, alreadyClosed bool) {
	t.Helper()
	st := boundEvacuationTask(t)
	_, paused := taskdomain.Pause(&st, evacuationPauseReq(), testNow())
	require.NotNil(t, paused)
	if alreadyClosed {
		_, confirmation := confirmEvacuationRelease(&st)
		require.True(t, confirmation.Released)
	}
	before := st.Clone()
	now := testNow().Add(time.Second)
	// The production manual and E-Stop callers both omit Source.
	_, manual := taskdomain.Pause(&st, &tasktypes.PauseTaskReq{
		TaskID: st.Task.TaskID, Generation: 1, ControlVersion: 12, EstopGeneration: estop,
	}, now)
	require.NotNil(t, manual)
	escalated := st.Clone()
	if !alreadyClosed {
		_, confirmation := confirmEvacuationRelease(&st)
		require.True(t, confirmation.Released)
	}
	settled := persistedTaskSnapshot(t, st)
	pauseReq, resumeReq := evacuationPauseReq(), evacuationResumeReq()
	// Both versions would pass the ordinary manual fence.
	pauseReq.ControlVersion, resumeReq.ControlVersion = 13, 13
	pauseReplay := st.Clone()
	pauseVerdict, pauseResp := taskdomain.Pause(&pauseReplay, pauseReq, now.Add(time.Second))
	resumeVerdict, resumeResp := taskdomain.Resume(&st, resumeReq, now.Add(time.Second))
	require.NotNil(t, pauseResp)
	require.NotNil(t, resumeResp)
	pendingEvacuationAssertions(t)
	require.True(t, paused.Accepted)
	expected := model.TaskStatusPausing
	if alreadyClosed {
		expected = model.TaskStatusPaused
	}
	require.Equal(t, expected, before.Task.Status)
	assertProvenance(t, before.Task, tasktypes.PauseSourceEvacuation, "process-a")
	assert.Equal(t, uint64(11), before.Task.AppliedControlVersion)
	require.True(t, manual.Accepted)
	assert.Equal(t, expected, escalated.Task.Status)
	assert.Equal(t, before.PendingReleases, escalated.PendingReleases)
	assert.True(t, escalated.Task.ManualPaused)
	assert.Equal(t, estop, escalated.Task.EstopGeneration)
	assert.Equal(t, uint64(12), escalated.Task.AppliedControlVersion)
	assertProvenance(t, escalated.Task, source, "")
	assert.Equal(t, model.TaskStatusPaused, st.Task.Status)
	assert.Empty(t, st.PendingReleases)
	assertProvenance(t, st.Task, source, "")
	assertPauseRejected(t, pauseVerdict, pauseResp)
	assertResumeRejected(t, resumeVerdict, resumeResp)
	assert.Equal(t, settled, persistedTaskSnapshot(t, pauseReplay))
	assert.Equal(t, settled, persistedTaskSnapshot(t, st))
}

func TestEvacuationControlVersion_IsNotConsumedByPauseOrResume(t *testing.T) {
	for name, version := range map[string]uint64{"omitted": 0, "higher": 12} {
		t.Run(name, func(t *testing.T) {
			st := boundEvacuationTask(t)
			pauseReq, resumeReq := evacuationPauseReq(), evacuationResumeReq()
			pauseReq.ControlVersion, resumeReq.ControlVersion = version, version
			_, pause := taskdomain.Pause(&st, pauseReq, testNow())
			require.NotNil(t, pause)
			versionAfterPause := st.Task.AppliedControlVersion
			released, confirmation := confirmEvacuationRelease(&st)
			require.NotNil(t, confirmation)
			verdict, resume := taskdomain.Resume(&st, resumeReq, testNow().Add(2*time.Second))
			require.NotNil(t, resume)
			pendingEvacuationAssertions(t)
			assert.True(t, pause.Accepted)
			assert.Equal(t, uint64(11), versionAfterPause, "after evacuation pause")
			assert.Equal(t, taskdomain.ReleasePaused, released)
			assert.True(t, confirmation.Released)
			assert.Equal(t, taskdomain.ResumeAccepted, verdict)
			assert.True(t, resume.Accepted)
			assert.Equal(t, uint64(11), st.Task.AppliedControlVersion, "after evacuation resume")
		})
	}
}

func TestEvacuationControlVersion_ManualControlsStillRequireFreshVersions(t *testing.T) {
	st := evacuationTask(model.TaskStatusQueued)
	st.Task.ProcessID = ""
	before := persistedTaskSnapshot(t, st)
	now := testNow().Add(time.Second)
	req := &tasktypes.PauseTaskReq{TaskID: st.Task.TaskID, Generation: 1, ControlVersion: 11}
	verdict, resp := taskdomain.Pause(&st, req, now)
	assertPauseRejected(t, verdict, resp)
	require.Equal(t, before, persistedTaskSnapshot(t, st))
	req.ControlVersion = 12
	_, resp = taskdomain.Pause(&st, req, now)
	require.True(t, resp.Accepted)
	require.Equal(t, model.TaskStatusPaused, st.Task.Status)
	require.Equal(t, uint64(12), st.Task.AppliedControlVersion)
	before = persistedTaskSnapshot(t, st)
	resume := &tasktypes.ResumeTaskReq{TaskID: st.Task.TaskID, Generation: 1, ControlVersion: 12}
	resumeVerdict, resumeResp := taskdomain.Resume(&st, resume, now)
	assert.Equal(t, taskdomain.ResumeStale, resumeVerdict)
	assert.False(t, resumeResp.Accepted)
	require.Equal(t, before, persistedTaskSnapshot(t, st))
	resume.ControlVersion = 13
	resumeVerdict, resumeResp = taskdomain.Resume(&st, resume, now)
	require.Equal(t, taskdomain.ResumeAccepted, resumeVerdict)
	require.True(t, resumeResp.Accepted)
	assert.Equal(t, model.TaskStatusQueued, st.Task.Status)
	assert.Equal(t, uint64(13), st.Task.AppliedControlVersion)
}

type evacuationControlledReleaser struct {
	target     tasktypes.ReleaseClaimReq
	allowClose bool
	attempted  []tasktypes.ReleaseClaimReq
	confirmed  []tasktypes.ReleaseClaimReq
}

func (r *evacuationControlledReleaser) ReleaseClaim(_ context.Context, req tasktypes.ReleaseClaimReq) (tasktypes.ReleaseClaimResp, error) {
	r.attempted = append(r.attempted, req)
	closed := r.allowClose && req == r.target
	if closed {
		r.confirmed = append(r.confirmed, req)
	}
	return tasktypes.ReleaseClaimResp{Closed: closed}, nil
}

func startEvacuationActor(t *testing.T, ctx context.Context, sm *actorrt.MemStateManager, releaser tasktypes.ClaimReleaser) *gentask.TaskActor {
	t.Helper()
	bind := evacuationBinding()
	a := gentask.NewTaskActor(gentask.Options{
		Clock: testNow, ReminderScheduler: actorrt.NewMemReminderScheduler(), Releaser: releaser,
	})
	a.SetID(bind.TaskID)
	a.SetStateManager(sm)
	submitted, err := a.SubmitTask(ctx, submitReqs(bind.Generation))
	require.NoError(t, err)
	require.True(t, submitted.Accepted, "%+v", submitted)
	bound, err := a.BindLease(ctx, bind)
	require.NoError(t, err)
	require.True(t, bound.Accepted, "%+v", bound)
	require.Equal(t, uint64(1), bound.Attempt)
	started, err := a.StartExecution(ctx, &tasktypes.StartExecutionReq{
		TaskID: bind.TaskID, Generation: bind.Generation, Attempt: bound.Attempt, LeaseID: bind.LeaseID,
	})
	require.NoError(t, err)
	require.True(t, started.Accepted, "%+v", started)
	return a
}

func TestEvacuationProductionSeam_TaskActorPauseResumeAndProjection(t *testing.T) {
	ctx := context.Background()
	sm := actorrt.NewMemStateManager()
	bind := evacuationBinding()
	target := tasktypes.ReleaseClaimReq{LeaseID: bind.LeaseID, LeaseKey: bind.LeaseKey}
	releaser := &evacuationControlledReleaser{target: target}
	a := startEvacuationActor(t, ctx, sm, releaser)
	get := &tasktypes.GetTaskReq{TaskID: bind.TaskID, Generation: bind.Generation}
	pause, err := a.PauseTask(ctx, evacuationPauseReq())
	require.NoError(t, err)
	require.NotNil(t, pause)
	require.True(t, pause.Accepted, "%+v", pause)
	require.Contains(t, releaser.attempted, target)
	require.Empty(t, releaser.confirmed)
	pending, err := a.GetTask(ctx, get)
	require.NoError(t, err)
	require.True(t, pending.Found)
	require.Equal(t, model.TaskStatusPausing, pending.Status)
	require.Equal(t, uint64(1), pending.Attempt)
	releaser.allowClose = true
	handled, err := a.DispatchReminder(ctx, tasktypes.RetryReminderName, []byte(`{}`))
	require.NoError(t, err)
	require.True(t, handled)
	require.Equal(t, []tasktypes.ReleaseClaimReq{target}, releaser.confirmed)
	saved, err := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
	require.NoError(t, err)
	require.Empty(t, saved.Domain.PendingReleases)
	paused, err := a.GetTask(ctx, get)
	require.NoError(t, err)
	require.NotNil(t, paused)
	require.True(t, paused.Found)
	require.Equal(t, model.TaskStatusPaused, paused.Status)
	require.Equal(t, uint64(1), paused.Attempt)
	resumeReq := evacuationResumeReq()
	resumeReq.ControlVersion = 0
	resume, err := a.ResumeTask(ctx, resumeReq)
	require.NoError(t, err)
	require.NotNil(t, resume)
	queued, err := a.GetTask(ctx, get)
	require.NoError(t, err)
	require.NotNil(t, queued)
	pendingEvacuationAssertions(t)
	assert.Equal(t, tasktypes.PauseSourceEvacuation, paused.PauseSource)
	assert.Equal(t, bind.ProcessID, paused.EvacuationProcessID)
	assert.Zero(t, paused.ControlVersion)
	pausedWire := evacuationWireObject(t, paused)
	assert.Equal(t, "evacuation", pausedWire["pause_source"])
	assert.Equal(t, bind.ProcessID, pausedWire["evacuation_process_id"])
	require.True(t, resume.Accepted, "%+v", resume)
	assert.True(t, queued.Found)
	assert.Equal(t, model.TaskStatusQueued, queued.Status)
	assert.Equal(t, uint64(2), queued.Attempt)
	assert.Empty(t, queued.PauseSource)
	assert.Empty(t, queued.EvacuationProcessID)
	assert.Zero(t, queued.ControlVersion)
}

func evacuationWireObject(t *testing.T, value any) map[string]any {
	t.Helper()
	data, err := json.Marshal(value)
	require.NoError(t, err)
	var fields map[string]any
	require.NoError(t, json.Unmarshal(data, &fields))
	return fields
}

func TestEvacuationWireShape_PreservesSourceAndProcessFence(t *testing.T) {
	pauseWire := evacuationWireObject(t, evacuationPauseReq())
	assert.Equal(t, "evacuation", pauseWire["source"])
	assert.Equal(t, "process-a", pauseWire["expected_process_id"])
	resumeWire := evacuationWireObject(t, evacuationResumeReq())
	assert.Equal(t, "evacuation", resumeWire["source"])
	assert.Equal(t, "process-a", resumeWire["evacuation_process_id"])
}

func TestEvacuationPause_AbsentTaskRejectsWithoutTombstone(t *testing.T) {
	ctx := context.Background()
	taskID := testSpec(1).TaskID
	t.Run("evacuation_rejects_without_tombstone", func(t *testing.T) {
		sm := actorrt.NewMemStateManager()
		a := gentask.NewTaskActor(gentask.Options{
			Clock: testNow, ReminderScheduler: actorrt.NewMemReminderScheduler(),
			Releaser: &evacuationControlledReleaser{},
		})
		a.SetID(taskID)
		a.SetStateManager(sm)
		resp, err := a.PauseTask(ctx, &tasktypes.PauseTaskReq{
			TaskID: taskID, Generation: 1,
			Source: tasktypes.PauseSourceEvacuation, ExpectedProcessID: "worker-a",
		})
		require.NoError(t, err)
		require.NotNil(t, resp)
		assert.False(t, resp.Accepted)
		env, err := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
		require.NoError(t, err)
		assert.Nil(t, env.Domain.Tombstone)
		submitted, err := a.SubmitTask(ctx, submitReqs(1))
		require.NoError(t, err)
		require.NotNil(t, submitted)
		assert.True(t, submitted.Accepted, "%+v", submitted)
	})
	t.Run("manual_pause_still_writes_legacy_tombstone", func(t *testing.T) {
		sm := actorrt.NewMemStateManager()
		a := gentask.NewTaskActor(gentask.Options{
			Clock: testNow, ReminderScheduler: actorrt.NewMemReminderScheduler(),
			Releaser: &evacuationControlledReleaser{},
		})
		a.SetID(taskID)
		a.SetStateManager(sm)
		resp, err := a.PauseTask(ctx, &tasktypes.PauseTaskReq{
			TaskID: taskID, Generation: 1, Reason: "operator pause",
		})
		require.NoError(t, err)
		require.NotNil(t, resp)
		assert.True(t, resp.Accepted)
		env, err := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
		require.NoError(t, err)
		require.NotNil(t, env.Domain.Tombstone)
		assert.Equal(t, "PAUSE", env.Domain.Tombstone.Action)
		submitted, err := a.SubmitTask(ctx, submitReqs(1))
		require.NoError(t, err)
		require.NotNil(t, submitted)
		assert.False(t, submitted.Accepted)
		assert.Contains(t, submitted.Reason, "intercepted")
	})
}

func TestEvacuationEstop_StaleControlVersionEscalatesProvenance(t *testing.T) {
	for _, alreadyClosed := range []bool{false, true} {
		name := "release_pending"
		if alreadyClosed {
			name = "release_confirmed"
		}
		t.Run(name, func(t *testing.T) {
			st := boundEvacuationTask(t)
			_, paused := taskdomain.Pause(&st, evacuationPauseReq(), testNow())
			require.NotNil(t, paused)
			require.True(t, paused.Accepted)
			if alreadyClosed {
				_, confirmation := confirmEvacuationRelease(&st)
				require.True(t, confirmation.Released)
			}
			before := st.Clone()
			now := testNow().Add(time.Second)
			verdict, resp := taskdomain.Pause(&st, &tasktypes.PauseTaskReq{
				TaskID: st.Task.TaskID, Generation: 1, ControlVersion: 11, EstopGeneration: 5,
			}, now)
			require.NotNil(t, resp)
			assertPauseRejected(t, verdict, resp)
			assert.Equal(t, uint64(11), st.Task.AppliedControlVersion)
			assert.ElementsMatch(t, before.PendingReleases, st.PendingReleases)
			assert.Equal(t, uint64(5), st.Task.EstopGeneration)
			assert.True(t, st.Task.ManualPaused)
			assertProvenance(t, st.Task, tasktypes.PauseSourceEstop, "")
			if !alreadyClosed {
				_, confirmation := confirmEvacuationRelease(&st)
				require.True(t, confirmation.Released)
			}
			require.Equal(t, model.TaskStatusPaused, st.Task.Status)
			resumeVerdict, resumeResp := taskdomain.Resume(&st, evacuationResumeReq(), now.Add(time.Second))
			require.NotNil(t, resumeResp)
			assertResumeRejected(t, resumeVerdict, resumeResp)
			assert.Equal(t, model.TaskStatusPaused, st.Task.Status)
			assertProvenance(t, st.Task, tasktypes.PauseSourceEstop, "")
		})
	}
}

func TestEvacuationEstop_StaleControlVersionRetryStaysRejected(t *testing.T) {
	for _, alreadyClosed := range []bool{false, true} {
		name := "release_pending"
		if alreadyClosed {
			name = "release_confirmed"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			sm := actorrt.NewMemStateManager()
			bind := evacuationBinding()
			target := tasktypes.ReleaseClaimReq{LeaseID: bind.LeaseID, LeaseKey: bind.LeaseKey}
			releaser := &evacuationControlledReleaser{target: target}
			a := gentask.NewTaskActor(gentask.Options{
				Clock: testNow, ReminderScheduler: actorrt.NewMemReminderScheduler(), Releaser: releaser,
			})
			a.SetID(bind.TaskID)
			a.SetStateManager(sm)
			submitted, err := a.SubmitTask(ctx, submitReqs(bind.Generation))
			require.NoError(t, err)
			require.True(t, submitted.Accepted, "%+v", submitted)
			paused, err := a.PauseTask(ctx, &tasktypes.PauseTaskReq{
				TaskID: bind.TaskID, Generation: bind.Generation, ControlVersion: 10,
			})
			require.NoError(t, err)
			require.NotNil(t, paused)
			require.True(t, paused.Accepted, "%+v", paused)
			resumed, err := a.ResumeTask(ctx, &tasktypes.ResumeTaskReq{
				TaskID: bind.TaskID, Generation: bind.Generation, ControlVersion: 11,
			})
			require.NoError(t, err)
			require.NotNil(t, resumed)
			require.True(t, resumed.Accepted, "%+v", resumed)
			bound, err := a.BindLease(ctx, bind)
			require.NoError(t, err)
			require.True(t, bound.Accepted, "%+v", bound)
			require.Equal(t, uint64(1), bound.Attempt)
			started, err := a.StartExecution(ctx, &tasktypes.StartExecutionReq{
				TaskID: bind.TaskID, Generation: bind.Generation, Attempt: bound.Attempt, LeaseID: bind.LeaseID,
			})
			require.NoError(t, err)
			require.True(t, started.Accepted, "%+v", started)
			evacPause, err := a.PauseTask(ctx, evacuationPauseReq())
			require.NoError(t, err)
			require.NotNil(t, evacPause)
			require.True(t, evacPause.Accepted, "%+v", evacPause)
			require.Contains(t, releaser.attempted, target)
			if alreadyClosed {
				releaser.allowClose = true
				handled, err := a.DispatchReminder(ctx, tasktypes.RetryReminderName, []byte(`{}`))
				require.NoError(t, err)
				require.True(t, handled)
			}
			before, err := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
			require.NoError(t, err)
			expectedStatus := model.TaskStatusPausing
			if alreadyClosed {
				expectedStatus = model.TaskStatusPaused
			}
			require.Equal(t, expectedStatus, before.Domain.Task.Status)
			require.Equal(t, uint64(11), before.Domain.Task.AppliedControlVersion)
			estopReq := &tasktypes.PauseTaskReq{
				TaskID: bind.TaskID, Generation: bind.Generation, ControlVersion: 11, EstopGeneration: 5,
			}
			for attempt := 0; attempt < 2; attempt++ {
				resp, err := a.PauseTask(ctx, estopReq)
				require.NoError(t, err)
				require.NotNil(t, resp)
				assert.False(t, resp.Accepted, "attempt %d: %+v", attempt, resp)
				env, err := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
				require.NoError(t, err)
				assert.Equal(t, uint64(11), env.Domain.Task.AppliedControlVersion)
				assert.ElementsMatch(t, before.Domain.PendingReleases, env.Domain.PendingReleases)
				assert.Equal(t, uint64(5), env.Domain.Task.EstopGeneration)
				assert.True(t, env.Domain.Task.ManualPaused)
				assertProvenance(t, env.Domain.Task, tasktypes.PauseSourceEstop, "")
			}
			if !alreadyClosed {
				releaser.allowClose = true
				handled, err := a.DispatchReminder(ctx, tasktypes.RetryReminderName, []byte(`{}`))
				require.NoError(t, err)
				require.True(t, handled)
			}
			closed, err := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
			require.NoError(t, err)
			require.Equal(t, model.TaskStatusPaused, closed.Domain.Task.Status)
			require.Empty(t, closed.Domain.PendingReleases)
			oldOwnerResume, err := a.ResumeTask(ctx, evacuationResumeReq())
			require.NoError(t, err)
			require.NotNil(t, oldOwnerResume)
			assert.False(t, oldOwnerResume.Accepted, "%+v", oldOwnerResume)
			estopV12 := &tasktypes.PauseTaskReq{
				TaskID: bind.TaskID, Generation: bind.Generation, ControlVersion: 12, EstopGeneration: 5,
			}
			for attempt := 0; attempt < 2; attempt++ {
				resp, err := a.PauseTask(ctx, estopV12)
				require.NoError(t, err)
				require.NotNil(t, resp)
				assert.True(t, resp.Accepted, "attempt %d: %+v", attempt, resp)
				env, err := actorrt.LoadEnvelope[gentask.TaskCtrl, gentask.TaskDomain](ctx, sm)
				require.NoError(t, err)
				assert.Equal(t, uint64(12), env.Domain.Task.AppliedControlVersion)
				assert.Equal(t, uint64(5), env.Domain.Task.EstopGeneration)
				assert.True(t, env.Domain.Task.ManualPaused)
				assertProvenance(t, env.Domain.Task, tasktypes.PauseSourceEstop, "")
			}
		})
	}
}
