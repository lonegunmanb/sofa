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
	"github.com/lonegunmanb/sofa/nib/llmproxy"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/protocol"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
)

func (w *TaskWorker) runTask(act *activeTask) {
	defer w.removeActive(act)
	defer act.clearSecrets()
	defer act.closeProxy()
	rt := newTaskRuntime(w, act)
	defer rt.finalizeEvents()
	outcome, execErr := w.executors.Execute(act.ctx, act.assign, rt)
	rt.finalizeEvents()
	if w.skipCompletion(act) {
		return
	}
	outcome = normalizeOutcome(outcome, execErr, w.opts.Clock(), act.secrets)
	if !isTerminal(outcome.Status) {
		return
	}
	w.settleTask(act, outcome)
}

func normalizeOutcome(outcome executor.Outcome, execErr error, now time.Time, sec *secrets.ResolvedSecrets) executor.Outcome {
	if isTerminal(outcome.Status) {
		if outcome.FinishedAt.IsZero() {
			outcome.FinishedAt = now.UTC()
		}
		return outcome
	}
	if execErr == nil {
		return outcome
	}
	message := execErr.Error()
	if sec != nil {
		message = sec.Scrub(message)
	}
	sum := sha256.Sum256([]byte(message))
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
	outcome = scrubOutcome(outcome, act.secrets)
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

func scrubOutcome(outcome executor.Outcome, sec *secrets.ResolvedSecrets) executor.Outcome {
	if sec == nil {
		return outcome
	}
	outcome.OutcomeDigest = sec.Scrub(outcome.OutcomeDigest)
	if len(outcome.ArtifactRefs) == 0 {
		return outcome
	}
	refs := make([]model.ArtifactRef, len(outcome.ArtifactRefs))
	for index, ref := range outcome.ArtifactRefs {
		ref.Name = sec.Scrub(ref.Name)
		ref.BlobKey = sec.Scrub(ref.BlobKey)
		ref.Digest = sec.Scrub(ref.Digest)
		refs[index] = ref
	}
	outcome.ArtifactRefs = refs
	return outcome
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
	secrets *secrets.ResolvedSecrets
	events  *scrubbingEventSink
	proxy   *llmproxy.Attempt
}

func newTaskRuntime(w *TaskWorker, act *activeTask) *taskRuntime {
	rt := &taskRuntime{
		worker:  w,
		assign:  act.assign,
		pauseCh: act.pauseCh,
		secrets: act.secrets,
		events:  newScrubbingEventSink(w.opts.EventSink, act.secrets),
		proxy:   act.proxy,
	}
	rt.cp = &taskCheckpointStore{
		worker:  w,
		assign:  act.assign,
		lastSeq: act.assign.CheckpointSeq,
		secrets: act.secrets,
	}
	return rt
}

func (r *taskRuntime) Sandboxes() executor.SandboxManager { return nil }

func (r *taskRuntime) LLMProxy() executor.LLMProxyManager {
	if r.proxy == nil {
		return nil
	}
	return r.proxy
}

func (r *taskRuntime) Sessions() executor.SessionManager     { return nil }
func (r *taskRuntime) Decisions() executor.DecisionClient    { return nil }
func (r *taskRuntime) PauseRequested() <-chan struct{}       { return r.pauseCh }
func (r *taskRuntime) Checkpoints() executor.CheckpointStore { return r.cp }

func (r *taskRuntime) Events() executor.EventSink {
	if r.events == nil {
		return nil
	}
	return r.events
}

func (r *taskRuntime) finalizeEvents() {
	if r.events == nil {
		return
	}
	ctx, cancel := protocol.NewStepContext(context.Background(), protocol.DefaultStepRPCTimeout)
	defer cancel()
	_ = r.events.Finalize(ctx)
}

func (r *taskRuntime) Secrets() executor.SecretAccess {
	if r.secrets == nil {
		return nil
	}
	return r.secrets
}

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
	secrets *secrets.ResolvedSecrets
}

func (s *taskCheckpointStore) Save(ctx context.Context, cp executor.Checkpoint) (uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	nextSeq := s.lastSeq + 1
	if cp.Seq != 0 && cp.Seq != nextSeq {
		return 0, fmt.Errorf("%w: got %d, want %d", ErrCheckpointSequence, cp.Seq, nextSeq)
	}
	cp = s.scrubCheckpoint(cp)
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

func (s *taskCheckpointStore) scrubCheckpoint(cp executor.Checkpoint) executor.Checkpoint {
	if s == nil || s.secrets == nil {
		return cp
	}
	cp.OutcomeDigest = s.secrets.Scrub(cp.OutcomeDigest)
	cp.BlobKey = s.secrets.Scrub(cp.BlobKey)
	if len(cp.Data) > 0 {
		cp.Data = s.secrets.ScrubJSON(cp.Data)
	}
	return cp
}

func (s *taskCheckpointStore) persistBlob(ctx context.Context, cp executor.Checkpoint, seq uint64) (string, string, error) {
	key := cp.BlobKey
	if len(cp.Data) == 0 {
		return key, cp.OutcomeDigest, nil
	}
	if s.worker.opts.BlobStore == nil {
		return "", "", ErrNoBlobStore
	}
	if key == "" {
		key = fmt.Sprintf("%s/g%d-a%d/checkpoints/%d.json", s.assign.TaskID, s.assign.Generation, s.assign.Attempt, seq)
	}
	sum := sha256.Sum256(cp.Data)
	digest := hex.EncodeToString(sum[:])
	meta, err := s.worker.opts.BlobStore.Put(ctx, key, bytes.NewReader(cp.Data), digest)
	if err != nil {
		return "", "", err
	}
	return meta.Key, meta.SHA256, nil
}
