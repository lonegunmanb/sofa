package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/checkpoint"
	gentask "github.com/lonegunmanb/sofa/nib/actor/gen/task"
	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/actorrt"
	"github.com/lonegunmanb/sofa/nib/blob"
	nibcheckpoint "github.com/lonegunmanb/sofa/nib/checkpoint"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/session"
	"github.com/lonegunmanb/sofa/nib/worker"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/stretchr/testify/require"
)

const (
	issue171Run  = "run-171"
	issue171Node = "worker.w1"
	issue171SHA  = "1111111111111111111111111111111111111111"
)

func TestIssue171CheckpointSequence_Adversarial(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		resume, stale        bool
		generation           uint64
		localSeqs, actorSeqs []uint64
	}{
		{name: "fresh_attempt", generation: 1, localSeqs: []uint64{1, 2}, actorSeqs: []uint64{1, 2}},
		{name: "pause_restart_resume", resume: true, generation: 1, localSeqs: []uint64{8, 9}, actorSeqs: []uint64{7, 8, 9, 10}},
		{name: "pause_restart_resume_with_stale_assignment", resume: true, stale: true, generation: 1, localSeqs: []uint64{8, 9}, actorSeqs: []uint64{7, 8, 9, 10}},
		{name: "cross_generation_resume", resume: true, generation: 2, localSeqs: []uint64{8, 9}, actorSeqs: []uint64{1, 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newIssue171Fixture(t)
			var actor, prior *gentask.TaskActor
			var req worker.StartTaskReq
			var restored uint64
			if tc.resume {
				var snapshot task.CheckpointRef
				prior, snapshot = f.pauseAndRestart(t)
				restored = snapshot.Seq
				if tc.generation == 1 {
					actor, req = prior, f.resume(t, prior)
					require.Equal(t, uint64(8), req.CheckpointSeq)
					if tc.stale {
						// Replay the old checkpoint tuple with the current attempt and lease.
						req.CheckpointSeq = snapshot.Seq
						req.CheckpointBlobKey = snapshot.BlobKey
						req.CheckpointDigest = snapshot.OutcomeDigest
					}
				} else {
					actor, req = f.submit(t, 2, NodeExecutionRequest{
						ResumeCheckpointSeq: restored, ResumeCheckpointDigest: snapshot.OutcomeDigest,
						ResumeCheckpointBlobKey: snapshot.BlobKey,
					})
				}
			} else {
				actor, req = f.submit(t, 1, NodeExecutionRequest{})
			}
			if !tc.resume || tc.generation > 1 {
				require.Zero(t, req.CheckpointSeq)
			}
			result := f.run(t, actor, req, nil)
			require.Equal(t, restored, result.restoredSeq)
			require.NoError(t, result.err)
			require.Equal(t, tc.localSeqs, result.localSeqs)
			f.assertHistory(t, actor, req, tc.actorSeqs, tc.localSeqs)
			if tc.generation > 1 {
				require.Equal(t, uint64(8), f.get(t, prior).CheckpointSeq)
			}
		})
	}
}

func TestIssue171CheckpointSequence_RejectsBrokenCaller(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		watermark uint64
	}{
		{name: "duplicate", watermark: 1},
		{name: "out_of_order", watermark: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newIssue171Fixture(t)
			actor, req := f.submit(t, 1, NodeExecutionRequest{})
			result := f.run(t, actor, req, func(ctx context.Context, assigned executor.AssignedTask) error {
				// A writer uses the active lease to move the actor forward after dispatch.
				resp, err := actor.Checkpoint(ctx, &task.CheckpointReq{
					TaskID: assigned.TaskID, Generation: assigned.Generation, Attempt: assigned.Attempt, LeaseID: assigned.LeaseID,
					CheckpointSeq: tc.watermark, SavedAt: f.now,
				})
				if err != nil {
					return fmt.Errorf("seed competing checkpoint: %w", err)
				}
				if resp == nil || !resp.Accepted {
					return fmt.Errorf("seed competing checkpoint rejected: %+v", resp)
				}
				return nil
			})
			require.ErrorIs(t, result.err, worker.ErrCheckpointRejected)
			require.ErrorContains(t, result.err, "mirror checkpoint 1")
			require.ErrorContains(t, result.err, "checkpoint sequence is not monotonic")
			state := f.get(t, actor)
			require.Equal(t, tc.watermark, state.CheckpointSeq)
			require.Len(t, state.CheckpointHistory, 1)
			require.Equal(t, tc.watermark, state.CheckpointHistory[0].Seq)
			require.Empty(t, state.CheckpointBlobKey, "the rejected mirror must not replace the accepted reference")
		})
	}
}

// TestIssue171CheckpointSequence_StaleAssignmentUsesDurableWatermark locks in QC-001:
// a resumed attempt with a stale seq-7 assignment must observe the durable actor
// watermark (9) and emit strictly increasing sequences above it.
func TestIssue171CheckpointSequence_StaleAssignmentUsesDurableWatermark(t *testing.T) {
	t.Parallel()
	f := newIssue171Fixture(t)
	actor, snapshot := f.pauseAndRestartAt(t, 9)
	require.Equal(t, uint64(7), snapshot.Seq)

	req := f.resume(t, actor)
	// Replay the original seq-7 tuple with the current attempt and lease.
	req.CheckpointSeq = snapshot.Seq
	req.CheckpointBlobKey = snapshot.BlobKey
	req.CheckpointDigest = snapshot.OutcomeDigest

	result := f.run(t, actor, req, nil)
	require.NoError(t, result.err)
	require.Equal(t, uint64(7), result.restoredSeq, "restored diary stays at seq 7")
	require.Equal(t, []uint64{8, 9}, result.localSeqs, "new diaries keep local numbering 8 and 9")
	f.assertHistory(t, actor, req, []uint64{7, 8, 9, 10, 11}, []uint64{8, 9})

	state := f.get(t, actor)
	require.Equal(t, uint64(10), state.CheckpointHistory[3].Seq)
	require.Equal(t, uint64(11), state.CheckpointHistory[4].Seq)
	require.Greater(t, state.CheckpointHistory[3].Seq, uint64(9))
	require.Greater(t, state.CheckpointHistory[4].Seq, state.CheckpointHistory[3].Seq)
	require.Equal(t, uint64(8), f.readRecord(t, state.CheckpointHistory[3]).Seq)
	require.Equal(t, uint64(9), f.readRecord(t, state.CheckpointHistory[4]).Seq)
}

// TestIssue171CheckpointSequence_GatekeeperMarkerMatchesMirroredActorRef locks in QC-002:
// the gatekeeper marker must bind to the accepted actor sequence and blob key while
// the diary record keeps its local sequence.
func TestIssue171CheckpointSequence_GatekeeperMarkerMatchesMirroredActorRef(t *testing.T) {
	t.Parallel()
	f := newIssue171Fixture(t)
	actor, snapshot := f.pauseAndRestartAt(t, 7)
	require.Equal(t, uint64(7), snapshot.Seq)

	req := f.resume(t, actor)
	require.Equal(t, uint64(7), req.CheckpointSeq)

	const treeSHA = "2222222222222222222222222222222222222222"
	result := f.runScenario(t, actor, req, func(ctx context.Context, assigned executor.AssignedTask, rt executor.Runtime) issue171Result {
		payload, err := DecodeSofaWorkerTaskPayload(assigned.Spec.Payload)
		if err != nil {
			return issue171Result{err: err}
		}
		if err := validateTaskFence(assigned, payload.Fence); err != nil {
			return issue171Result{err: err}
		}
		scope := newAttemptScope(assigned.Generation, assigned.Attempt).withOwnership(payload.RunID, payload.NodeAddr)
		bundle, err := (&SofaWorkerExecutor{}).prepareRun(ctx, assigned, payload, rt, scope)
		if err != nil {
			return issue171Result{err: err}
		}
		if bundle.cleanup != nil {
			defer bundle.cleanup()
		}
		defer bundle.flushEventStream()
		out := issue171Result{restoredSeq: bundle.request.RequiredCheckpointSeq}
		cp := bundle.controlPlane
		branch := fmt.Sprintf("sofa/ckpt/%s/%s/e%d/gatekeeper", payload.RunID, payload.NodeAddr, payload.Epoch)
		seq, err := cp.BeginCheckpoint(ctx, payload.Epoch, branch, issue171SHA, session.DiaryInput{Completed: []string{"gatekeeper checkpoint"}})
		if err != nil {
			out.err = err
			return out
		}
		out.localSeqs = append(out.localSeqs, seq)
		if out.err = cp.CompleteCheckpoint(ctx, payload.Epoch, seq, issue171SHA, nil); out.err != nil {
			return out
		}
		out.err = cp.MarkCheckpointGatekeeperVerified(ctx, payload.Epoch, seq, issue171SHA, treeSHA)
		return out
	})
	require.NoError(t, result.err)
	require.Equal(t, uint64(7), result.restoredSeq)
	require.Equal(t, []uint64{8}, result.localSeqs)

	state := f.get(t, actor)
	require.Len(t, state.CheckpointHistory, 2)
	ref := state.CheckpointHistory[1]
	require.Equal(t, uint64(9), ref.Seq, "mirror floor maps local 8 to actor 9")

	rec := f.readRecord(t, ref)
	require.Equal(t, uint64(8), rec.Seq, "diary keeps its local sequence")
	require.Equal(t, []string{"gatekeeper checkpoint"}, rec.Diary.Completed)

	reader, _, err := f.store.Get(t.Context(), nibcheckpoint.GatekeeperMarkerKey(ref.BlobKey), "")
	require.NoError(t, err)
	marker, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	require.True(t, nibcheckpoint.GatekeeperVerificationMatches(marker, ref.Seq, issue171SHA),
		"marker must match the accepted actor ref sequence and checkpoint SHA")
	require.False(t, nibcheckpoint.GatekeeperVerificationMatches(marker, rec.Seq, issue171SHA),
		"marker must not carry the local diary sequence")
}

type issue171Fixture struct {
	now   time.Time
	store *blob.LocalStore
}

func newIssue171Fixture(t *testing.T) issue171Fixture {
	t.Helper()
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	return issue171Fixture{now: time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC), store: store}
}

func (f issue171Fixture) newActor(id string, state *actorrt.MemStateManager) *gentask.TaskActor {
	actor := gentask.NewTaskActor(gentask.Options{
		ReminderScheduler: estopTestReminderScheduler{},
		Releaser:          estopTestReleaser{},
		Clock:             func() time.Time { return f.now },
	})
	actor.SetID(id)
	actor.SetStateManager(state)
	return actor
}

func (f issue171Fixture) submit(t *testing.T, generation uint64, req NodeExecutionRequest) (*gentask.TaskActor, worker.StartTaskReq) {
	t.Helper()
	actor := f.submitTo(t, generation, req, actorrt.NewMemStateManager())
	return actor, f.bind(t, actor, f.get(t, actor), 1)
}

func (f issue171Fixture) submitTo(t *testing.T, generation uint64, req NodeExecutionRequest, state *actorrt.MemStateManager) *gentask.TaskActor {
	t.Helper()
	owner := model.OwnerRef{Namespace: "sofa", Kind: "sofa.node", ID: issue171Run, SubID: issue171Node}
	id := model.TaskID(owner, generation)
	req.RunID, req.NodeAddr, req.Epoch = issue171Run, issue171Node, generation
	payload, err := EncodeSofaWorkerTaskPayload(NewSofaWorkerTaskPayload(executor.AssignedTask{TaskID: id, Generation: generation}, req))
	require.NoError(t, err)
	actor := f.newActor(id, state)
	resp, err := actor.SubmitTask(t.Context(), &task.SubmitTaskReq{
		Spec:     model.TaskSpec{TaskID: id, Owner: owner, Executor: SofaWorkerExecutorName, Generation: generation, Payload: payload},
		IssuedAt: f.now, SubmitDeadline: f.now.Add(10 * time.Minute),
	})
	require.NoError(t, err)
	require.True(t, resp.Accepted, resp.Reason)
	return actor
}

func (f issue171Fixture) get(t *testing.T, actor *gentask.TaskActor) *task.GetTaskResp {
	t.Helper()
	resp, err := actor.GetTask(t.Context(), &task.GetTaskReq{TaskID: actor.ID()})
	require.NoError(t, err)
	require.True(t, resp.Found, resp.Reason)
	return resp
}

func (f issue171Fixture) bind(t *testing.T, actor *gentask.TaskActor, state *task.GetTaskResp, attempt uint64) worker.StartTaskReq {
	t.Helper()
	lease := fmt.Sprintf("lease-g%d-a%d", state.Generation, attempt)
	process := fmt.Sprintf("worker-a%d", attempt)
	resp, err := actor.BindLease(t.Context(), &task.BindLeaseReq{
		TaskID: actor.ID(), Generation: state.Generation, Attempt: attempt,
		LeaseID: lease, LeaseKey: "claim-" + lease, ProcessID: process, AppID: "issue171-worker",
	})
	require.NoError(t, err)
	require.True(t, resp.Accepted, resp.Reason)
	require.Equal(t, attempt, resp.Attempt)
	return worker.StartTaskReq{
		TaskID: actor.ID(), Spec: state.Spec, Generation: state.Generation, Attempt: resp.Attempt,
		LeaseID: lease, LeaseKey: "claim-" + lease, ProcessID: process,
		CheckpointSeq: state.CheckpointSeq, CheckpointDigest: state.CheckpointDigest, CheckpointBlobKey: state.CheckpointBlobKey,
	}
}

func (f issue171Fixture) pauseAndRestart(t *testing.T) (*gentask.TaskActor, task.CheckpointRef) {
	t.Helper()
	return f.pauseAndRestartAt(t, 8)
}

// pauseAndRestartAt persists real actor mirrors from sequence 7 through lastActorSeq,
// all pointing at diary record 7, then pauses and restarts the actor from the same state.
func (f issue171Fixture) pauseAndRestartAt(t *testing.T, lastActorSeq uint64) (*gentask.TaskActor, task.CheckpointRef) {
	t.Helper()
	ctx := t.Context()
	state := actorrt.NewMemStateManager()
	actor := f.submitTo(t, 1, NodeExecutionRequest{}, state)
	req := f.bind(t, actor, f.get(t, actor), 1)
	started, err := actor.StartExecution(ctx, &task.StartExecutionReq{
		TaskID: req.TaskID, Generation: req.Generation, Attempt: req.Attempt, LeaseID: req.LeaseID,
	})
	require.NoError(t, err)
	require.True(t, started.Accepted, started.Reason)

	// The pause hand-in has a newer actor watermark but still points to diary record 7.
	record, err := json.Marshal(checkpoint.CheckpointRecord{
		Seq: 7, Epoch: 1, Branch: "sofa/ckpt/run-171/worker.w1/e1/g1-a1/0007",
		InitialSHA: issue171SHA, FinalSHA: issue171SHA, Status: checkpoint.StatusComplete,
		Diary: session.DiaryInput{Completed: []string{"before pause"}},
	})
	require.NoError(t, err)
	meta, err := f.store.Put(ctx, "runs/run-171/checkpoints/worker.w1/g1-a1/seq-000007.json", bytes.NewReader(record), "")
	require.NoError(t, err)
	for seq := uint64(7); seq <= lastActorSeq; seq++ {
		resp, err := actor.Checkpoint(ctx, &task.CheckpointReq{
			TaskID: req.TaskID, Generation: req.Generation, Attempt: req.Attempt, LeaseID: req.LeaseID,
			CheckpointSeq: seq, OutcomeDigest: meta.SHA256, BlobKey: meta.Key, SavedAt: f.now,
		})
		require.NoError(t, err)
		require.True(t, resp.Accepted, resp.Reason)
	}
	paused, err := actor.PauseTask(ctx, &task.PauseTaskReq{TaskID: req.TaskID, Generation: 1, ControlVersion: 1, Reason: "operator pause"})
	require.NoError(t, err)
	require.True(t, paused.Accepted, paused.Reason)
	require.Eventually(t, func() bool {
		resp, err := actor.GetTask(ctx, &task.GetTaskReq{TaskID: req.TaskID, Generation: 1})
		return err == nil && resp.Found && resp.Status == model.TaskStatusPaused
	}, 3*time.Second, 10*time.Millisecond)

	restarted := f.newActor(req.TaskID, state)
	durable := f.get(t, restarted)
	require.Equal(t, model.TaskStatusPaused, durable.Status)
	require.Equal(t, lastActorSeq, durable.CheckpointSeq)
	require.Len(t, durable.CheckpointHistory, int(lastActorSeq-6))
	prior := durable.CheckpointHistory[0]
	require.Equal(t, uint64(7), prior.Seq)
	for _, ref := range durable.CheckpointHistory {
		require.Equal(t, uint64(7), f.readRecord(t, ref).Seq)
	}
	return restarted, prior
}

func (f issue171Fixture) resume(t *testing.T, actor *gentask.TaskActor) worker.StartTaskReq {
	t.Helper()
	req := &task.ResumeTaskReq{TaskID: actor.ID(), Generation: 1, ControlVersion: 2, ResumedAt: f.now}
	resumed, err := actor.ResumeTask(t.Context(), req)
	require.NoError(t, err)
	require.True(t, resumed.Accepted, resumed.Reason)
	require.Equal(t, model.TaskStatusQueued, resumed.Status)
	state := f.get(t, actor)
	require.Equal(t, uint64(2), state.Attempt)
	return f.bind(t, actor, state, state.Attempt)
}

type issue171Result struct {
	restoredSeq uint64
	localSeqs   []uint64
	err         error
}

type issue171Executor func(context.Context, executor.AssignedTask, executor.Runtime) (executor.Outcome, error)

func (e issue171Executor) Execute(ctx context.Context, assigned executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
	return e(ctx, assigned, rt)
}

// The registry is unused because the test drives the worker's dispatch endpoint directly.
type issue171Registry struct{ worker.RegistryClient }

func (f issue171Fixture) run(t *testing.T, actor *gentask.TaskActor, req worker.StartTaskReq, beforeMirror func(context.Context, executor.AssignedTask) error) issue171Result {
	t.Helper()
	return f.runScenario(t, actor, req, func(ctx context.Context, assigned executor.AssignedTask, rt executor.Runtime) issue171Result {
		return issue171MirrorTwice(ctx, assigned, rt, beforeMirror)
	})
}

func (f issue171Fixture) runScenario(t *testing.T, actor *gentask.TaskActor, req worker.StartTaskReq, scenario func(context.Context, executor.AssignedTask, executor.Runtime) issue171Result) issue171Result {
	t.Helper()
	results := make(chan issue171Result, 1)
	executors := executor.NewBuiltinExecutor()
	require.NoError(t, executors.Register(SofaWorkerExecutorName, issue171Executor(func(ctx context.Context, assigned executor.AssignedTask, rt executor.Runtime) (executor.Outcome, error) {
		result := scenario(ctx, assigned, rt)
		results <- result
		if result.err != nil {
			return executor.Outcome{}, result.err
		}
		return executor.Outcome{Status: model.TaskStatusSucceeded}, nil
	})))
	taskWorker, err := worker.NewTaskWorker(worker.Options{
		ProcessID: req.ProcessID, AppID: "issue171-worker", Executors: executors,
		Registry: issue171Registry{}, Tasks: actor, BlobStore: f.store, SofaTaskAdapter: true,
		Clock: func() time.Time { return f.now },
	})
	require.NoError(t, err)
	t.Cleanup(taskWorker.Stop)
	body, err := json.Marshal(req)
	require.NoError(t, err)
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/start_task", bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	taskWorker.Handler().ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var ack worker.StartTaskResp
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &ack))
	require.True(t, ack.Accepted, ack.Reason)
	require.False(t, ack.Duplicate)
	select {
	case result := <-results:
		require.Eventually(t, func() bool { return taskWorker.ActiveTasks() == 0 }, 3*time.Second, 5*time.Millisecond)
		return result
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not run checkpoint scenario")
		return issue171Result{}
	}
}

func issue171MirrorTwice(ctx context.Context, assigned executor.AssignedTask, rt executor.Runtime, beforeMirror func(context.Context, executor.AssignedTask) error) issue171Result {
	payload, err := DecodeSofaWorkerTaskPayload(assigned.Spec.Payload)
	if err != nil {
		return issue171Result{err: err}
	}
	if err := validateTaskFence(assigned, payload.Fence); err != nil {
		return issue171Result{err: err}
	}
	scope := newAttemptScope(assigned.Generation, assigned.Attempt).withOwnership(payload.RunID, payload.NodeAddr)
	bundle, err := (&SofaWorkerExecutor{}).prepareRun(ctx, assigned, payload, rt, scope)
	if err != nil {
		return issue171Result{err: err}
	}
	if bundle.cleanup != nil {
		defer bundle.cleanup()
	}
	defer bundle.flushEventStream()
	result := issue171Result{restoredSeq: bundle.request.RequiredCheckpointSeq}
	if beforeMirror != nil {
		if result.err = beforeMirror(ctx, assigned); result.err != nil {
			return result
		}
	}
	cp := bundle.controlPlane
	for i := 1; i <= 2; i++ {
		branch := fmt.Sprintf("sofa/ckpt/%s/%s/e%d/test-%d", payload.RunID, payload.NodeAddr, payload.Epoch, i)
		diary := session.DiaryInput{Completed: []string{fmt.Sprintf("checkpoint %d", i)}}
		seq, err := cp.BeginCheckpoint(ctx, payload.Epoch, branch, issue171SHA, diary)
		if err != nil {
			result.err = err
			return result
		}
		result.localSeqs = append(result.localSeqs, seq)
		if result.err = cp.CompleteCheckpoint(ctx, payload.Epoch, seq, issue171SHA, nil); result.err != nil {
			return result
		}
	}
	return result
}

func (f issue171Fixture) assertHistory(t *testing.T, actor *gentask.TaskActor, req worker.StartTaskReq, actorSeqs, localSeqs []uint64) {
	t.Helper()
	state := f.get(t, actor)
	require.Len(t, state.CheckpointHistory, len(actorSeqs))
	offset := len(actorSeqs) - len(localSeqs)
	for i, ref := range state.CheckpointHistory {
		require.Equal(t, actorSeqs[i], ref.Seq)
		if i < offset {
			continue
		}
		require.Equal(t, req.Generation, ref.Generation)
		require.Equal(t, req.Attempt, ref.Attempt)
		rec := f.readRecord(t, ref)
		require.Equal(t, localSeqs[i-offset], rec.Seq)
		require.Equal(t, req.Generation, rec.Epoch)
		require.Equal(t, checkpoint.StatusComplete, rec.Status)
		require.Equal(t, issue171SHA, rec.FinalSHA)
		require.Equal(t, []string{fmt.Sprintf("checkpoint %d", i-offset+1)}, rec.Diary.Completed)
	}
	last := state.CheckpointHistory[len(state.CheckpointHistory)-1]
	require.Equal(t, last.Seq, state.CheckpointSeq)
	require.Equal(t, last.OutcomeDigest, state.CheckpointDigest)
	require.Equal(t, last.BlobKey, state.CheckpointBlobKey)
}

func (f issue171Fixture) readRecord(t *testing.T, ref task.CheckpointRef) checkpoint.CheckpointRecord {
	t.Helper()
	require.NotEmpty(t, ref.BlobKey)
	require.NotEmpty(t, ref.OutcomeDigest)
	reader, meta, err := f.store.Get(t.Context(), ref.BlobKey, ref.OutcomeDigest)
	require.NoError(t, err)
	defer func() { _ = reader.Close() }()
	require.Equal(t, ref.OutcomeDigest, meta.SHA256)
	var record checkpoint.CheckpointRecord
	require.NoError(t, json.NewDecoder(reader).Decode(&record))
	return record
}
