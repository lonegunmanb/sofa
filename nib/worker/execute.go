package worker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sync"
	"time"

	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/protocol"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
)

func (w *TaskWorker) runTask(act *activeTask) {
	defer w.removeActive(act)
	rt := newTaskRuntime(w, act)
	outcome, execErr := w.executors.Execute(act.ctx, act.assign, rt)
	if w.skipCompletion(act) {
		return
	}
	outcome = normalizeOutcome(outcome, execErr, w.opts.Clock())
	if !isTerminal(outcome.Status) {
		return
	}
	w.settleTask(act, outcome)
}

func normalizeOutcome(outcome executor.Outcome, execErr error, now time.Time) executor.Outcome {
	if isTerminal(outcome.Status) {
		if outcome.FinishedAt.IsZero() {
			outcome.FinishedAt = now.UTC()
		}
		return outcome
	}
	if execErr == nil {
		return outcome
	}
	sum := sha256.Sum256([]byte(execErr.Error()))
	digest := hex.EncodeToString(sum[:])
	return executor.Outcome{Status: model.TaskStatusFailed, OutcomeDigest: digest, FinishedAt: now.UTC()}
}

func isTerminal(status model.TaskStatus) bool {
	return status == model.TaskStatusSucceeded || status == model.TaskStatusFailed || status == model.TaskStatusCanceled
}

func (w *TaskWorker) skipCompletion(act *activeTask) bool {
	w.mu.Lock()
	skip := act.paused || act.aborted || act.fenced
	w.mu.Unlock()
	if skip {
		return true
	}
	return act.ctx.Err() != nil
}

func (w *TaskWorker) settleTask(act *activeTask, outcome executor.Outcome) {
	ctx, cancel := protocol.NewStepContext(context.Background(), protocol.DefaultStepRPCTimeout)
	defer cancel()
	_, _ = w.opts.Tasks.CompleteTask(ctx, &task.CompleteTaskReq{
		TaskID:        act.assign.TaskID,
		Generation:    act.assign.Generation,
		Attempt:       act.assign.Attempt,
		LeaseID:       act.assign.LeaseID,
		Status:        outcome.Status,
		OutcomeDigest: outcome.OutcomeDigest,
		ArtifactRefs:  append([]model.ArtifactRef(nil), outcome.ArtifactRefs...),
		FinishedAt:    outcome.FinishedAt,
	})
}

func (w *TaskWorker) removeActive(act *activeTask) {
	w.mu.Lock()
	removed := false
	for key, candidate := range w.active {
		if candidate == act {
			delete(w.active, key)
			removed = true
			break
		}
	}
	if removed && !act.fenced {
		w.completed.record(w.processID, act.assign)
	}
	w.mu.Unlock()
	act.cancel()
}

type taskRuntime struct {
	worker  *TaskWorker
	assign  executor.AssignedTask
	pauseCh <-chan struct{}
	cp      *taskCheckpointStore
}

func newTaskRuntime(w *TaskWorker, act *activeTask) *taskRuntime {
	rt := &taskRuntime{worker: w, assign: act.assign, pauseCh: act.pauseCh}
	rt.cp = &taskCheckpointStore{worker: w, assign: act.assign, lastSeq: act.assign.CheckpointSeq}
	return rt
}

func (r *taskRuntime) Sandboxes() executor.SandboxManager    { return nil }
func (r *taskRuntime) LLMProxy() executor.LLMProxyManager    { return nil }
func (r *taskRuntime) Sessions() executor.SessionManager     { return nil }
func (r *taskRuntime) Events() executor.EventSink            { return nil }
func (r *taskRuntime) Decisions() executor.DecisionClient    { return nil }
func (r *taskRuntime) PauseRequested() <-chan struct{}       { return r.pauseCh }
func (r *taskRuntime) Checkpoints() executor.CheckpointStore { return r.cp }

func (r *taskRuntime) Artifacts() executor.ArtifactStore {
	if r.worker.opts.BlobStore == nil {
		return nil
	}
	return blobArtifactStore{Store: r.worker.opts.BlobStore}
}

type blobArtifactStore struct {
	blob.Store
}

type taskCheckpointStore struct {
	worker  *TaskWorker
	assign  executor.AssignedTask
	mu      sync.Mutex
	lastSeq uint64
}

func (s *taskCheckpointStore) Save(ctx context.Context, cp executor.Checkpoint) (uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	nextSeq := s.lastSeq + 1
	if cp.Seq != 0 && cp.Seq != nextSeq {
		return 0, fmt.Errorf("%w: got %d, want %d", ErrCheckpointSequence, cp.Seq, nextSeq)
	}
	key, digest, err := s.persistBlob(ctx, cp, nextSeq)
	if err != nil {
		return 0, err
	}
	savedAt := cp.SavedAt
	if savedAt.IsZero() {
		savedAt = s.worker.opts.Clock()
	}
	resp, err := s.worker.opts.Tasks.Checkpoint(ctx, &task.CheckpointReq{
		TaskID:        s.assign.TaskID,
		Generation:    s.assign.Generation,
		Attempt:       s.assign.Attempt,
		LeaseID:       s.assign.LeaseID,
		CheckpointSeq: nextSeq,
		OutcomeDigest: digest,
		BlobKey:       key,
		SavedAt:       savedAt.UTC(),
	})
	if err != nil {
		return 0, err
	}
	if resp == nil || !resp.Accepted {
		reason := "task actor rejected checkpoint"
		if resp != nil && resp.Reason != "" {
			reason = resp.Reason
		}
		return 0, fmt.Errorf("%w: %s", ErrCheckpointRejected, reason)
	}
	s.lastSeq = nextSeq
	return nextSeq, nil
}

func (s *taskCheckpointStore) persistBlob(ctx context.Context, cp executor.Checkpoint, seq uint64) (string, string, error) {
	key, digest := cp.BlobKey, cp.OutcomeDigest
	if len(cp.Data) == 0 {
		return key, digest, nil
	}
	if digest == "" {
		sum := sha256.Sum256(cp.Data)
		digest = hex.EncodeToString(sum[:])
	}
	if s.worker.opts.BlobStore == nil {
		return "", "", ErrNoBlobStore
	}
	if key == "" {
		key = fmt.Sprintf("%s/g%d-a%d/checkpoints/%d.json", s.assign.TaskID, s.assign.Generation, s.assign.Attempt, seq)
	}
	meta, err := s.worker.opts.BlobStore.Put(ctx, key, bytes.NewReader(cp.Data), digest)
	if err != nil {
		return "", "", err
	}
	return meta.Key, meta.SHA256, nil
}
