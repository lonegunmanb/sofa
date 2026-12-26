package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/actor/registry"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/server"
)

type stage16LostResumeReply struct {
	*stage15TaskRouter
}

func (b stage16LostResumeReply) ResumeTask(ctx context.Context, req *task.ResumeTaskReq) (*task.ResumeTaskResp, error) {
	reply, err := b.stage15TaskRouter.ResumeTask(ctx, req)
	if err != nil || reply == nil || !reply.Accepted {
		return reply, err
	}
	return nil, errors.New("transport lost response after actor commit")
}

type stage16BlockingGetTask struct {
	*stage15TaskRouter
	entered, release chan struct{}
}

func (b stage16BlockingGetTask) GetTask(ctx context.Context, req *task.GetTaskReq) (*task.GetTaskResp, error) {
	select {
	case b.entered <- struct{}{}:
	default:
	}
	select {
	case <-b.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return b.stage15TaskRouter.GetTask(ctx, req)
}

func TestStage16RegressionRestartDuringHandoff(t *testing.T) {
	f := newStage16MigrationRig(t, true)
	a := f.start(t, stage16Task, f.oldStarts)
	f.replacement(t)
	_, done := f.begin(t, a, false)
	require.NoError(t, f.srv.Stop(t.Context()))
	restarted, d := f.newServer(t)
	close(f.save)
	require.NoError(t, stage16Await(t, f.saved, "accepted checkpoint"))
	close(f.returnCheckpoint)
	completed := stage16Await(t, f.events, "shutdown completion")
	require.NoError(t, stage16Await(t, done, "worker drain"))

	payload, err := json.Marshal(completed)
	require.NoError(t, err)
	retry, err := restarted.HandleWorkerShutdownEvent(t.Context(), payload)
	require.NoError(t, err)
	require.False(t, retry)

	view := f.listProcesses()
	require.Len(t, view.Processes, 1, "acknowledged handoff must archive the old worker")
	require.Equal(t, stage16New, view.Processes[0].ProcessID)
	for _, lease := range view.Leases {
		require.NotEqual(t, a.LeaseID, lease.LeaseID, "acknowledged handoff must release the old lease")
	}
	resumed := f.get(t, a.TaskID)
	require.Equal(t, model.TaskStatusQueued, resumed.Status)
	require.Equal(t, a.Attempt+1, resumed.Attempt)
	require.Empty(t, resumed.LeaseID)
	require.NotEmpty(t, resumed.CheckpointBlobKey)

	require.NoError(t, d.Step(t.Context()))
	next := stage16Await(t, f.newStarts, "replacement execution")
	f.checkReplacement(t, a, next, resumed)
	require.Equal(t, model.TaskStatusRunning, f.get(t, a.TaskID).Status)
	require.NoError(t, d.Step(t.Context()))
	require.Empty(t, f.newStarts, "attempt 2 must start exactly once")
	require.Equal(t, next.Attempt, f.get(t, a.TaskID).Attempt)
}

func TestStage16RegressionResumeReplyLost(t *testing.T) {
	f := newStage16MigrationRig(t, true)
	a := f.start(t, stage16Task, f.oldStarts)
	f.replacement(t)
	req, done := f.begin(t, a, false)
	completed, _ := f.finish(t, a, req, done)
	raw, err := json.Marshal(completed)
	require.NoError(t, err)
	require.NoError(t, f.srv.Stop(t.Context()))

	lost := newTestServer(t, server.Config{Tasks: stage16LostResumeReply{f.router}, Registry: f.regActor, Workers: f.invoker, Dispatcher: &server.Dispatcher{Clock: f.clock.Now}})
	t.Cleanup(func() { require.NoError(t, lost.Stop(context.Background())) })
	retry, err := lost.HandleWorkerShutdownEvent(t.Context(), raw)
	require.True(t, retry)
	require.Error(t, err)
	require.Equal(t, model.TaskStatusQueued, f.get(t, a.TaskID).Status)
	require.NoError(t, lost.Stop(t.Context()))

	restarted, d := f.newServer(t)
	d.Rehydrate(t.Context())
	for range 2 {
		retry, err = restarted.HandleWorkerShutdownEvent(t.Context(), raw)
		require.NoError(t, err)
		require.False(t, retry)
	}
	require.Equal(t, model.TaskStatusQueued, f.get(t, a.TaskID).Status)
	require.NoError(t, d.Step(t.Context()))
	next := stage16Await(t, f.newStarts, "replacement execution")
	require.Equal(t, a.TaskID, next.TaskID)
	require.Equal(t, a.Generation, next.Generation)
	require.Equal(t, a.Attempt+1, next.Attempt)
	require.Equal(t, stage16New, next.ProcessID)
	require.Equal(t, model.TaskStatusRunning, f.get(t, a.TaskID).Status)
	require.Equal(t, next.Attempt, f.get(t, a.TaskID).Attempt)

	require.NoError(t, d.Step(t.Context()))
	retry, err = restarted.HandleWorkerShutdownEvent(t.Context(), raw)
	require.NoError(t, err)
	require.False(t, retry)
	require.NoError(t, d.Step(t.Context()))
	require.Empty(t, f.newStarts, "replay must not start a duplicate replacement execution")
	require.Equal(t, next.Attempt, f.get(t, a.TaskID).Attempt)
}

func TestStage16RegressionLatchFencesCompletion(t *testing.T) {
	f := newStage16MigrationRig(t, true)
	a := f.start(t, stage16Task, f.oldStarts)
	f.replacement(t)
	req, done := f.begin(t, a, false)
	completed, _ := f.finish(t, a, req, done)
	raw, err := json.Marshal(completed)
	require.NoError(t, err)
	require.NoError(t, f.srv.Stop(t.Context()))

	blocker := stage16BlockingGetTask{stage15TaskRouter: f.router, entered: make(chan struct{}, 1), release: make(chan struct{})}
	d := &server.Dispatcher{Clock: f.clock.Now}
	srv := newTestServer(t, server.Config{Tasks: blocker, Registry: f.regActor, Workers: f.invoker, Dispatcher: d})
	t.Cleanup(func() { require.NoError(t, srv.Stop(context.Background())) })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	delivery := make(chan error, 1)
	go func() {
		_, err := srv.HandleWorkerShutdownEvent(ctx, raw)
		delivery <- err
	}()
	stage16Await(t, blocker.entered, "completion held at task lookup")
	_, err = f.regActor.SetAutoResumeBlocked(ctx, &registry.SetAutoResumeBlockedReq{Blocked: true})
	require.NoError(t, err)
	close(blocker.release)
	require.NoError(t, stage16Await(t, delivery, "completion result"))

	require.NoError(t, d.Step(ctx))
	paused := f.get(t, a.TaskID)
	require.Equal(t, model.TaskStatusPaused, paused.Status)
	require.Equal(t, a.Attempt, paused.Attempt)
	require.Empty(t, paused.LeaseID)
	require.Empty(t, f.newStarts, "operator pause latch must fence replacement dispatch")
	require.NoError(t, d.Step(ctx))
	require.Equal(t, model.TaskStatusPaused, f.get(t, a.TaskID).Status)
	require.Equal(t, a.Attempt, f.get(t, a.TaskID).Attempt)
	require.Empty(t, f.newStarts)
}

func TestStage16RegressionLatchAllowsFreshNativeTask(t *testing.T) {
	f := newStage16MigrationRig(t, false)
	f.replacement(t)
	latch, err := f.regActor.SetAutoResumeBlocked(t.Context(), &registry.SetAutoResumeBlockedReq{Blocked: true})
	require.NoError(t, err)
	require.True(t, latch.Blocked)

	owner := stage15Owner("independent-nib-run", "first-attempt")
	id := model.TaskID(owner, 17)
	require.True(t, f.submitTaskHTTP(owner, id, 17).Accepted)
	require.Equal(t, model.TaskStatusQueued, f.get(t, id).Status)

	require.NoError(t, f.disp.Step(t.Context()))
	require.NotEqual(t, model.TaskStatusQueued, f.get(t, id).Status,
		"the evacuation auto-resume latch must not block fresh native nib dispatch")
	started := stage16Await(t, f.newStarts, "fresh execution")
	require.Equal(t, id, started.TaskID)
	require.EqualValues(t, 1, started.Attempt)
}

func TestStage16RegressionLatchFencesEvacuationReplacement(t *testing.T) {
	f := newStage16MigrationRig(t, true)
	a := f.start(t, stage16Task, f.oldStarts)
	f.replacement(t)
	req, done := f.begin(t, a, false)
	completed, _ := f.finish(t, a, req, done)
	raw, err := json.Marshal(completed)
	require.NoError(t, err)

	// Completion admits the replacement while the latch is clear, registering
	// the queued attempt as an evacuation-origin dispatch.
	retry, err := f.srv.HandleWorkerShutdownEvent(t.Context(), raw)
	require.NoError(t, err)
	require.False(t, retry)
	require.Equal(t, model.TaskStatusQueued, f.get(t, a.TaskID).Status)

	_, err = f.regActor.SetAutoResumeBlocked(t.Context(), &registry.SetAutoResumeBlockedReq{Blocked: true})
	require.NoError(t, err)
	require.NoError(t, f.disp.Step(t.Context()))
	require.Equal(t, model.TaskStatusQueued, f.get(t, a.TaskID).Status,
		"latch must fence evacuation replacement dispatch")
	require.Empty(t, f.newStarts)

	_, err = f.regActor.SetAutoResumeBlocked(t.Context(), &registry.SetAutoResumeBlockedReq{Blocked: false})
	require.NoError(t, err)
	f.advance(20 * time.Millisecond)
	require.NoError(t, f.disp.Step(t.Context()))
	next := stage16Await(t, f.newStarts, "replacement execution after latch cleared")
	require.Equal(t, a.TaskID, next.TaskID)
	require.Equal(t, a.Generation, next.Generation)
	require.Equal(t, a.Attempt+1, next.Attempt)
	require.NoError(t, f.disp.Step(t.Context()))
	require.Empty(t, f.newStarts, "replacement execution must start exactly once")
}

func TestStage16RegressionLatchAllowsCheckpointedManualResume(t *testing.T) {
	ctx := t.Context()
	f := newStage16MigrationRig(t, true)
	original := f.start(t, stage16Task, f.oldStarts)
	f.replacement(t)
	base := "/api/v1/tasks/" + original.TaskID
	handler := f.srv.PublicHandler()
	pauseDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		req := httptest.NewRequest(http.MethodPost, base+"/pause", nil).WithContext(ctx)
		req.Header.Set("Authorization", "Bearer "+testAPIToken)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		pauseDone <- rec
	}()
	stage16Await(t, f.pause, "manual worker pause")
	close(f.save)
	require.NoError(t, stage16Await(t, f.saved, "manual pause checkpoint"))
	close(f.returnCheckpoint)
	paused := stage16Await(t, pauseDone, "manual pause acknowledgement")
	require.Equal(t, http.StatusOK, paused.Code, paused.Body.String())
	stage15PollUntil(t, 5*time.Second, "manual pause did not settle", func() (bool, error) {
		return f.get(t, original.TaskID).Status == model.TaskStatusPaused, nil
	})
	snap := f.get(t, original.TaskID)
	require.Equal(t, task.PauseSourceManual, snap.PauseSource)
	require.NotEmpty(t, snap.CheckpointBlobKey)
	require.Empty(t, snap.EvacuationProcessID)

	latch, err := f.regActor.SetAutoResumeBlocked(ctx, &registry.SetAutoResumeBlockedReq{Blocked: true})
	require.NoError(t, err)
	require.True(t, latch.Blocked)
	rec := doJSONRequest(t, handler, http.MethodPost, base+"/resume", testAPIToken,
		task.ResumeTaskReq{Generation: original.Generation, ControlVersion: snap.ControlVersion + 1}, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	resumed := f.get(t, original.TaskID)
	require.Equal(t, model.TaskStatusQueued, resumed.Status)
	require.Equal(t, original.Attempt+1, resumed.Attempt)
	require.Equal(t, snap.CheckpointBlobKey, resumed.CheckpointBlobKey)

	// Rediscover the acknowledged explicit resume on a fresh server while the
	// unrelated automatic evacuation latch is still held.
	require.NoError(t, f.srv.Stop(ctx))
	restarted, dispatcher := f.newServer(t)
	dispatcher.Rehydrate(ctx)
	path := fmt.Sprintf("/api/v1/tasks/%s?generation=%d", original.TaskID, original.Generation)
	getRec := doJSONRequest(t, restarted.PublicHandler(), http.MethodGet, path, testAPIToken, nil, nil)
	require.Equal(t, http.StatusOK, getRec.Code, getRec.Body.String())

	require.NoError(t, dispatcher.Step(ctx))
	got := f.get(t, original.TaskID)
	require.NotEqual(t, model.TaskStatusQueued, got.Status,
		"checkpointed explicit resume must dispatch with E-Stop clear even when the evacuation latch is set")
	var startedAttempt uint64
	select {
	case next := <-f.oldStarts:
		startedAttempt = next.Attempt
	case next := <-f.newStarts:
		startedAttempt = next.Attempt
	case <-time.After(5 * time.Second):
		t.Fatal("no worker started the explicitly resumed attempt")
	}
	require.Equal(t, resumed.Attempt, startedAttempt)
	require.Equal(t, model.TaskStatusRunning, f.get(t, original.TaskID).Status)

	require.NoError(t, dispatcher.Step(ctx))
	require.Empty(t, f.oldStarts, "explicit resume attempt must start exactly once")
	require.Empty(t, f.newStarts, "explicit resume attempt must start exactly once")
	require.Equal(t, resumed.Attempt, f.get(t, original.TaskID).Attempt)
}

func TestStage16RegressionLatchSurvivesRestartOnRetrack(t *testing.T) {
	ctx := t.Context()
	f := newStage16MigrationRig(t, true)
	original := f.start(t, stage16Task, f.oldStarts)
	f.replacement(t)
	req, done := f.begin(t, original, false)
	completed, _ := f.finish(t, original, req, done)
	payload, err := json.Marshal(completed)
	require.NoError(t, err)
	retry, err := f.srv.HandleWorkerShutdownEvent(ctx, payload)
	require.NoError(t, err)
	require.False(t, retry)
	queued := f.get(t, original.TaskID)
	require.Equal(t, model.TaskStatusQueued, queued.Status)
	require.Equal(t, original.Attempt+1, queued.Attempt)
	require.Empty(t, f.newStarts)

	_, err = f.regActor.SetAutoResumeBlocked(ctx, &registry.SetAutoResumeBlockedReq{Blocked: true})
	require.NoError(t, err)
	require.NoError(t, f.srv.Stop(ctx))

	restarted, dispatcher := f.newServer(t)
	dispatcher.Rehydrate(ctx)
	path := fmt.Sprintf("/api/v1/tasks/%s?generation=%d", original.TaskID, original.Generation)
	rec := doJSONRequest(t, restarted.PublicHandler(), http.MethodGet, path, testAPIToken, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var snapshot task.GetTaskResp
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &snapshot))
	require.Equal(t, model.TaskStatusQueued, snapshot.Status)
	require.Equal(t, queued.Attempt, snapshot.Attempt)

	require.NoError(t, dispatcher.Step(ctx))
	require.Equal(t, model.TaskStatusQueued, f.get(t, original.TaskID).Status,
		"restart plus GET re-track must stay fenced by the latch")
	require.Empty(t, f.newStarts)

	_, err = f.regActor.SetAutoResumeBlocked(ctx, &registry.SetAutoResumeBlockedReq{Blocked: false})
	require.NoError(t, err)
	f.advance(20 * time.Millisecond)
	require.NoError(t, dispatcher.Step(ctx))
	next := stage16Await(t, f.newStarts, "replacement execution after latch clears")
	require.Equal(t, original.TaskID, next.TaskID)
	require.Equal(t, original.Generation, next.Generation)
	require.Equal(t, original.Attempt+1, next.Attempt)
	require.NoError(t, dispatcher.Step(ctx))
	require.Empty(t, f.newStarts, "replacement execution must start exactly once")
}
