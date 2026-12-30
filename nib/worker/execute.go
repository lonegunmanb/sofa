package worker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/llmproxy"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/protocol"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	domain "github.com/lonegunmanb/sofa/nib/worker/gen/workerstate/domain"
	"github.com/lonegunmanb/sofa/nib/worker/secrets"
)

const (
	executionStartRetryInitial = 10 * time.Millisecond
	executionStartRetryMax     = time.Second
	executionStartMaxAttempts  = 5
)

func (w *TaskWorker) runTask(act *activeTask) {
	defer act.closeDone()
	defer act.clearSecrets()
	defer act.closeSandbox()
	defer act.cancelAndWaitInteracts()
	defer w.settleActive(act)
	defer act.releaseExec()
	defer act.closeProxy()
	rt := newTaskRuntime(w, act)
	defer rt.closeHostHelper()
	defer rt.finalizeEvents()
	if !w.beginExecution(act) {
		return
	}
	w.emitTaskStarted(act)
	outcome, execErr := executeAssigned(w, act, rt)
	rt.finalizeEvents()
	outcome = normalizeOutcome(outcome, execErr, w.opts.Clock(), act.secrets)
	if execErr != nil || (outcome.Status == model.TaskStatusFailed && outcome.ErrorMessage != "") {
		w.logTaskFailure(act, outcome.ErrorMessage)
	}
	if w.skipCompletion(act) {
		return
	}
	if outcome.Status == model.TaskStatusWaitingHuman {
		if !w.waitForHuman(act) {
			w.suppressCompletion(act)
		}
		return
	}
	if !isTerminal(outcome.Status) {
		return
	}
	w.settleTask(act, outcome)
}

func executeAssigned(w *TaskWorker, act *activeTask, rt executor.Runtime) (executor.Outcome, error) {
	if act != nil && act.exec != nil {
		return act.exec.Execute(act.ctx, act.assign, rt)
	}
	return w.executors.Execute(act.ctx, act.assign, rt)
}

func (w *TaskWorker) beginExecution(act *activeTask) bool {
	if act == nil {
		return false
	}
	if w.opts.Tasks == nil {
		w.markExecutionFenced(act)
		return false
	}
	if w.stopRequested(act) {
		w.markExecutionFenced(act)
		return false
	}
	req := &task.StartExecutionReq{
		TaskID:     act.assign.TaskID,
		Generation: act.assign.Generation,
		Attempt:    act.assign.Attempt,
		LeaseID:    act.assign.LeaseID,
	}
	backoff := executionStartRetryInitial
	for attempt := 1; attempt <= executionStartMaxAttempts; attempt++ {
		if w.stopRequested(act) {
			w.markExecutionFenced(act)
			return false
		}
		ctx, cancel := context.WithTimeout(act.ctx, protocol.DefaultStepRPCTimeout)
		resp, err := w.opts.Tasks.StartExecution(ctx, req)
		cancel()
		if err == nil && resp != nil && resp.Accepted {
			return true
		}
		if err == nil {
			reason := "task actor returned no response"
			if resp != nil && strings.TrimSpace(resp.Reason) != "" {
				reason = resp.Reason
			}
			w.markExecutionFenced(act)
			slog.Warn("nib worker: execution start rejected",
				"task_id", req.TaskID,
				"generation", req.Generation,
				"attempt", req.Attempt,
				"lease_id", req.LeaseID,
				"reason", reason,
			)
			return false
		}
		if act.ctx.Err() != nil || attempt == executionStartMaxAttempts {
			w.markExecutionFenced(act)
			slog.Error("nib worker: execution start failed",
				"task_id", req.TaskID,
				"generation", req.Generation,
				"attempt", req.Attempt,
				"lease_id", req.LeaseID,
				"attempts", attempt,
				"error", err,
			)
			return false
		}
		timer := time.NewTimer(backoff)
		select {
		case <-act.ctx.Done():
			timer.Stop()
			w.markExecutionFenced(act)
			return false
		case <-timer.C:
		}
		if backoff < executionStartRetryMax {
			backoff *= 2
			if backoff > executionStartRetryMax {
				backoff = executionStartRetryMax
			}
		}
	}
	w.markExecutionFenced(act)
	return false
}

func (w *TaskWorker) markExecutionFenced(act *activeTask) {
	if act == nil {
		return
	}
	w.mu.Lock()
	act.fenced = true
	w.mu.Unlock()
}

func normalizeOutcome(outcome executor.Outcome, execErr error, now time.Time, sec *secrets.ResolvedSecrets) executor.Outcome {
	message := outcome.ErrorMessage
	if strings.TrimSpace(message) == "" && execErr != nil {
		message = execErr.Error()
	}
	message = strings.ToValidUTF8(message, "\uFFFD")
	scrubbed := message
	if sec != nil {
		scrubbed = sec.ScrubStrict(scrubbed)
	}
	outcome.ErrorMessage = task.NormalizeErrorMessage(scrubbed)
	if isTerminal(outcome.Status) {
		if outcome.FinishedAt.IsZero() {
			outcome.FinishedAt = now.UTC()
		}
		return outcome
	}
	if execErr == nil {
		return outcome
	}
	sum := sha256.Sum256([]byte(scrubbed))
	digest := hex.EncodeToString(sum[:])
	return executor.Outcome{
		Status:        model.TaskStatusFailed,
		OutcomeDigest: digest,
		ErrorMessage:  outcome.ErrorMessage,
		FinishedAt:    now.UTC(),
	}
}

func sanitizeOutcomeError(message string, sec *secrets.ResolvedSecrets) string {
	message = strings.ToValidUTF8(message, "\uFFFD")
	if sec != nil {
		message = sec.ScrubStrict(message)
	}
	return task.NormalizeErrorMessage(message)
}

func (w *TaskWorker) logTaskFailure(act *activeTask, message string) {
	if act == nil {
		return
	}
	message = sanitizeOutcomeError(message, act.secrets)
	if message == "" {
		return
	}
	slog.Error("nib worker: task execution failed",
		"task_id", act.assign.TaskID,
		"generation", act.assign.Generation,
		"attempt", act.assign.Attempt,
		"lease_id", act.assign.LeaseID,
		"error", message,
	)
}

func isTerminal(status model.TaskStatus) bool {
	return status == model.TaskStatusSucceeded || status == model.TaskStatusFailed || status == model.TaskStatusCanceled
}

func (w *TaskWorker) stopRequested(act *activeTask) bool {
	if act == nil {
		return true
	}
	w.mu.Lock()
	blocked := act.aborted || act.fenced
	w.mu.Unlock()
	return blocked || (act.ctx != nil && act.ctx.Err() != nil)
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
	if w.stopRequested(act) {
		return
	}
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
		ErrorMessage:  outcome.ErrorMessage,
		ArtifactRefs:  append([]model.ArtifactRef(nil), outcome.ArtifactRefs...),
		FinishedAt:    outcome.FinishedAt,
	})
}

const (
	humanHandoffRetryInitial = 10 * time.Millisecond
	humanHandoffRetryMax     = time.Second
)

func (w *TaskWorker) waitForHuman(act *activeTask) bool {
	if w.opts.Tasks == nil {
		return false
	}
	for attempt := 0; ; attempt++ {
		if w.handoffInterrupted(act) {
			return false
		}
		ctx, cancel := context.WithTimeout(act.ctx, protocol.DefaultStepRPCTimeout)
		resp, err := w.opts.Tasks.WaitForHuman(ctx, &task.WaitForHumanReq{
			TaskID:     act.assign.TaskID,
			Generation: act.assign.Generation,
			Attempt:    act.assign.Attempt,
			LeaseID:    act.assign.LeaseID,
			Reason:     "executor requested a human decision",
			ParkedAt:   w.opts.Clock().UTC(),
		})
		cancel()
		if err == nil && resp != nil {
			return resp.Accepted
		}
		delay := protocol.NextBackoff(attempt, humanHandoffRetryInitial, humanHandoffRetryMax)
		if !w.waitHumanHandoffRetry(act, delay) {
			return false
		}
	}
}

func (w *TaskWorker) handoffInterrupted(act *activeTask) bool {
	if act == nil || act.ctx == nil || act.ctx.Err() != nil {
		return true
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return act.paused || act.aborted || act.fenced
}

func (w *TaskWorker) waitHumanHandoffRetry(act *activeTask, delay time.Duration) bool {
	if w.handoffInterrupted(act) {
		return false
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-act.ctx.Done():
		return false
	case <-act.pauseCh:
		return false
	case <-timer.C:
		return !w.handoffInterrupted(act)
	}
}

func (w *TaskWorker) suppressCompletion(act *activeTask) {
	w.mu.Lock()
	act.suppressCompletion = true
	w.mu.Unlock()
}

// scrubOutcome applies strict diagnostic scrubbing to the human-readable
// failure message. Artifact metadata and digests always pass through the
// normal redactor first so long secrets cannot hide in executor-supplied hex
// text, while accepted one- to three-byte secrets cannot corrupt valid
// identifiers.
func scrubOutcome(outcome executor.Outcome, sec *secrets.ResolvedSecrets) executor.Outcome {
	outcome.ErrorMessage = sanitizeOutcomeError(outcome.ErrorMessage, sec)
	if sec == nil {
		return outcome
	}
	opaqueOutcomeDigest := isOpaqueDigest(outcome.OutcomeDigest)
	outcome.OutcomeDigest = sec.Scrub(outcome.OutcomeDigest)
	if outcome.Status != model.TaskStatusSucceeded && !opaqueOutcomeDigest {
		outcome.OutcomeDigest = sec.ScrubStrict(outcome.OutcomeDigest)
	}
	if len(outcome.ArtifactRefs) == 0 {
		return outcome
	}
	refs := make([]model.ArtifactRef, len(outcome.ArtifactRefs))
	for index, ref := range outcome.ArtifactRefs {
		ref.Name = sec.Scrub(ref.Name)
		ref.RelPath = sec.Scrub(ref.RelPath)
		ref.BlobKey = sec.Scrub(ref.BlobKey)
		ref.Digest = sec.Scrub(ref.Digest)
		refs[index] = ref
	}
	outcome.ArtifactRefs = refs
	return outcome
}

func isOpaqueDigest(value string) bool {
	value = strings.TrimSpace(value)
	if value == "" {
		return true
	}
	expectedLength := 0
	if prefix, rest, found := strings.Cut(value, ":"); found {
		switch strings.ToLower(prefix) {
		case "sha256":
			expectedLength = 64
		case "sha384":
			expectedLength = 96
		case "sha512":
			expectedLength = 128
		case "sha1":
			expectedLength = 40
		case "md5":
			expectedLength = 32
		default:
			return false
		}
		if expectedLength == 0 {
			return false
		}
		value = rest
	}
	if value == "" {
		return false
	}
	switch len(value) {
	case 32, 40, 64, 96, 128:
		if expectedLength != 0 && len(value) != expectedLength {
			return false
		}
	default:
		return false
	}
	for index := 0; index < len(value); index++ {
		character := value[index]
		if (character < '0' || character > '9') &&
			(character < 'a' || character > 'f') &&
			(character < 'A' || character > 'F') {
			return false
		}
	}
	return true
}

func (w *TaskWorker) settleActive(act *activeTask) {
	if act == nil {
		return
	}
	w.mu.Lock()
	if w.stateMachine != nil {
		_, _ = w.stateMachine.OnSettleActive(context.Background(), &domain.SettleActiveReq{ //nolint:tmgocheck // in-memory actor serialized atomically with w.active under w.mu
			ProcessID:          act.assign.ProcessID,
			Key:                act.key,
			MarkFenced:         act.fenced,
			SuppressCompletion: act.suppressCompletion,
		})
	}
	if w.active[act.key] == act {
		delete(w.active, act.key)
		w.notifyDrainedLocked()
	}
	w.mu.Unlock()
	if act.cancel != nil {
		act.cancel()
	}
}

func (w *TaskWorker) pauseEpochFor(act *activeTask) uint64 {
	if act == nil {
		return 0
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if act.fenced || act.aborted {
		return 0
	}
	return act.pauseEpoch
}

func (w *TaskWorker) recordPauseCheckpoint(act *activeTask, epoch uint64, err error) {
	if act == nil || epoch == 0 {
		return
	}
	accepted := err == nil
	timedOut := errors.Is(err, context.DeadlineExceeded)
	errReason := ""
	if err != nil {
		errReason = err.Error()
		if act.secrets != nil {
			errReason = act.secrets.ScrubStrict(errReason)
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stateMachine == nil {
		return
	}
	_, _ = w.stateMachine.OnRecordPauseCheckpoint(context.Background(), &domain.RecordPauseCheckpointReq{ //nolint:tmgocheck // in-memory actor serialized atomically with w.active under w.mu
		ProcessID:  act.assign.ProcessID,
		Key:        act.key,
		PauseEpoch: epoch,
		Accepted:   accepted,
		ErrReason:  errReason,
		TimedOut:   timedOut,
	})
}

type taskRuntime struct {
	worker     *TaskWorker
	active     *activeTask
	assign     executor.AssignedTask
	pauseCh    <-chan struct{}
	cp         *taskCheckpointStore
	secrets    *secrets.ResolvedSecrets
	events     *scrubbingEventSink
	archive    TaskEventArchiver
	proxy      *llmproxy.Attempt
	hostHelper *hostHelperState
	blobStore  blob.Store
}

func newTaskRuntime(w *TaskWorker, act *activeTask) *taskRuntime {
	var archive TaskEventArchiver
	store := w.opts.BlobStore
	if store == nil && w.opts.TaskBlobStoreForTask != nil {
		ctx := act.ctx
		if ctx == nil {
			ctx = context.Background()
		}
		resolveCtx := contextWithTaskAssignmentScope(ctx, act.assign.Generation, act.assign.Attempt, act.assign.LeaseID)
		resolved, err := w.opts.TaskBlobStoreForTask(resolveCtx, act.assign)
		if err != nil {
			w.warnf("resolve task blob store: %v", err)
		} else {
			store = resolved
		}
	}
	if w.opts.TaskEventArchiverFactory != nil && store != nil {
		archive = w.opts.TaskEventArchiverFactory(store, w.opts.Clock, act.assign)
	}
	rt := &taskRuntime{
		worker:  w,
		active:  act,
		assign:  act.assign,
		pauseCh: act.pauseCh,
		secrets: act.secrets,
		events: newScrubbingEventSinkWithOptions(
			newTaskRuntimeEventSink(w, act, archive),
			act.secrets,
			w.opts.OutcomeEventType,
			w.opts.EventPayloadScrubber,
			w.opts.EventTypeAllowlist...,
		),
		archive:    archive,
		proxy:      act.proxy,
		hostHelper: newHostHelperState(),
		blobStore:  store,
	}
	rt.cp = &taskCheckpointStore{
		worker:  w,
		act:     act,
		assign:  act.assign,
		store:   store,
		lastSeq: act.assign.CheckpointSeq,
		secrets: act.secrets,
	}
	return rt
}

func (r *taskRuntime) Sandboxes() executor.SandboxManager {
	if r == nil || r.active == nil || r.active.sandboxes == nil {
		return nil
	}
	return r.active.sandboxes
}

func (r *taskRuntime) LLMProxy() executor.LLMProxyManager {
	if r.proxy == nil {
		return nil
	}
	return r.proxy
}

func (r *taskRuntime) Decisions() executor.DecisionClient {
	if r == nil || r.worker == nil {
		return nil
	}
	return &taskDecisionRuntime{worker: r.worker, active: r.active, assign: r.assign}
}
func (r *taskRuntime) PauseRequested() <-chan struct{}       { return r.pauseCh }
func (r *taskRuntime) Checkpoints() executor.CheckpointStore { return r.cp }

type taskDecisionRuntime struct {
	worker *TaskWorker
	active *activeTask
	assign executor.AssignedTask
}

func (r *taskDecisionRuntime) Answer(ctx context.Context, decision executor.Decision) error {
	if r == nil || r.worker == nil || r.worker.opts.Tasks == nil {
		return errors.New("nib worker: task client is unavailable")
	}
	if strings.TrimSpace(decision.ID) == "" {
		return errors.New("nib worker: decision_id is required")
	}
	resp, err := r.worker.opts.Tasks.SubmitDecision(ctx, &task.SubmitDecisionReq{
		TaskID:     r.assign.TaskID,
		Generation: r.assign.Generation,
		DecisionID: decision.ID,
		Answer:     append(json.RawMessage(nil), decision.Answer...),
		AnsweredAt: r.worker.opts.Clock().UTC(),
	})
	if err != nil {
		return err
	}
	if resp == nil || !resp.Accepted {
		reason := "decision rejected"
		if resp != nil && strings.TrimSpace(resp.Reason) != "" {
			reason = resp.Reason
		}
		return errors.New(reason)
	}
	return nil
}

func (r *taskDecisionRuntime) DrainDecisions(ctx context.Context) ([]executor.Decision, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r == nil || r.active == nil {
		return nil, nil
	}
	return r.active.drainDecisions(), nil
}

// EnqueueDecision queues one runtime decision/interjection for an active task.
// It reports false when no execution or more than one attempt of taskID is
// active, so a task-only lookup can never route a decision across attempts.
func (w *TaskWorker) EnqueueDecision(taskID string, decision executor.Decision) bool {
	if w == nil || strings.TrimSpace(taskID) == "" {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stateMachine == nil {
		return false
	}
	resp, err := w.stateMachine.OnCheckDecisionTarget(context.Background(), &domain.DecisionTargetReq{ //nolint:tmgocheck // in-memory actor serialized atomically with w.active under w.mu
		TaskID: strings.TrimSpace(taskID),
	})
	if err != nil || resp == nil || resp.Outcome != domain.ControlMatched {
		return false
	}
	act := w.active[resp.MatchedKey]
	if act == nil {
		return false
	}
	act.enqueueDecision(decision)
	return true
}

func (r *taskRuntime) Events() executor.EventSink {
	if r.events == nil {
		return nil
	}
	return r.events
}

func (r *taskRuntime) finalizeEvents() {
	if r.events == nil && r.archive == nil {
		return
	}
	ctx, cancel := protocol.NewStepContext(context.Background(), protocol.DefaultStepRPCTimeout)
	defer cancel()
	if r.events != nil {
		_ = r.events.Finalize(ctx)
	}
	if r.archive != nil {
		if err := r.archive.Finalize(ctx); err != nil {
			r.worker.warnf("node log archive failed: %v", err)
		}
	}
}

func (r *taskRuntime) Secrets() executor.SecretAccess {
	if r.secrets == nil {
		return nil
	}
	return r.secrets
}

func (r *taskRuntime) Artifacts() executor.ArtifactStore {
	if r == nil {
		return nil
	}
	hasPresigner := r.worker != nil && !executor.IsNilCapability(r.worker.opts.BlobPresigner)
	if r.blobStore == nil && !hasPresigner {
		return nil
	}
	return newScopedArtifactStore(r)
}

var _ executor.ReadinessRuntime = (*taskRuntime)(nil)

// ReportReadiness forwards a scrubbed readiness observation to the TaskActor
// through the optional TaskReadinessClient capability.
func (r *taskRuntime) ReportReadiness(ctx context.Context, ready bool, message string, annotations map[string]string) error {
	if r == nil || r.worker == nil || r.worker.opts.Tasks == nil {
		return nil
	}
	client, ok := r.worker.opts.Tasks.(TaskReadinessClient)
	if !ok || executor.IsNilCapability(client) {
		return nil
	}
	if r.active != nil && r.worker.stopRequested(r.active) {
		return errors.New("nib worker: readiness report rejected for a stopped attempt")
	}
	scrubbed, err := r.scrubReadinessAnnotations(annotations)
	if err != nil {
		return err
	}
	resp, err := client.ReportReadiness(ctx, &task.ReportReadinessReq{
		TaskID:      r.assign.TaskID,
		Generation:  r.assign.Generation,
		Attempt:     r.assign.Attempt,
		LeaseID:     r.assign.LeaseID,
		Ready:       ready,
		Message:     r.scrubReadinessMessage(message),
		Annotations: scrubbed,
		ReportedAt:  r.readinessReportedAt(),
	})
	if err != nil {
		return fmt.Errorf("nib worker: report readiness: %w", err)
	}
	if resp == nil {
		return errors.New("nib worker: report readiness returned no response")
	}
	if !resp.Accepted {
		if reason := strings.TrimSpace(resp.Reason); reason != "" {
			return fmt.Errorf("nib worker: report readiness rejected: %s", reason)
		}
		return errors.New("nib worker: report readiness rejected")
	}
	return nil
}

func (r *taskRuntime) scrubReadinessMessage(message string) string {
	msg := strings.ToValidUTF8(message, "\uFFFD")
	if r.secrets != nil {
		msg = r.secrets.ScrubStrict(msg)
	}
	return msg
}

func (r *taskRuntime) scrubReadinessAnnotations(annotations map[string]string) (map[string]string, error) {
	if len(annotations) == 0 {
		return nil, nil
	}
	scrubbed := make(map[string]string, len(annotations))
	for key, value := range annotations {
		if !utf8.ValidString(key) || (r.secrets != nil && r.secrets.Scrub(key) != key) {
			return nil, errors.New("nib worker: readiness annotation key is invalid or contains a secret")
		}
		scrubbed[key] = r.scrubReadinessMessage(value)
	}
	return scrubbed, nil
}

func (r *taskRuntime) readinessReportedAt() time.Time {
	if r.worker != nil && r.worker.opts.Clock != nil {
		return r.worker.opts.Clock().UTC()
	}
	return time.Now().UTC()
}

type taskCheckpointStore struct {
	worker      *TaskWorker
	act         *activeTask
	assign      executor.AssignedTask
	store       blob.Store
	mu          sync.Mutex
	lastSeq     uint64
	lastBlobKey string
	secrets     *secrets.ResolvedSecrets
}

func (s *taskCheckpointStore) Save(ctx context.Context, cp executor.Checkpoint) (uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	epoch := s.worker.pauseEpochFor(s.act)
	seq, err := s.saveLocked(ctx, cp)
	s.worker.recordPauseCheckpoint(s.act, epoch, err)
	return seq, err
}

func (s *taskCheckpointStore) saveLocked(ctx context.Context, cp executor.Checkpoint) (uint64, error) {
	if s.worker != nil && s.act != nil && s.worker.stopRequested(s.act) {
		return 0, fmt.Errorf("%w: task is fenced or aborted", ErrCheckpointRejected)
	}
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
	if s.worker != nil && s.act != nil && s.worker.stopRequested(s.act) {
		return 0, fmt.Errorf("%w: task is fenced or aborted", ErrCheckpointRejected)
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
	s.lastBlobKey = key
	return nextSeq, nil
}

// AdvanceCheckpointSeq raises the next-sequence floor so the next mirrored
// checkpoint is strictly above every sequence already known to the task actor.
func (s *taskCheckpointStore) AdvanceCheckpointSeq(floor uint64) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if floor > s.lastSeq {
		s.lastSeq = floor
	}
}

// TaskCheckpointWatermark returns the durable checkpoint sequence recorded on
// the task actor when it still matches this assignment's active fence. A
// resumed attempt uses it to raise its mirror floor above checkpoints accepted
// on an earlier attempt even when the assigned checkpoint tuple is stale.
func (s *taskCheckpointStore) TaskCheckpointWatermark(ctx context.Context) (uint64, bool) {
	if s == nil || s.worker == nil || s.worker.opts.Tasks == nil {
		return 0, false
	}
	resp, err := s.worker.opts.Tasks.GetTask(ctx, &task.GetTaskReq{
		TaskID:     s.assign.TaskID,
		Generation: s.assign.Generation,
	})
	if err != nil || resp == nil || !resp.Found {
		return 0, false
	}
	if resp.Generation != s.assign.Generation || resp.Attempt != s.assign.Attempt || resp.LeaseID != s.assign.LeaseID {
		return 0, false
	}
	return resp.CheckpointSeq, true
}

// LastCheckpointBlobKey returns the object key of the most recently accepted checkpoint blob.
func (s *taskCheckpointStore) LastCheckpointBlobKey() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastBlobKey
}

// maxCheckpointMarkerBytes caps sidecar checkpoint markers before any custom
// validator runs so a hostile payload cannot exhaust memory.
const maxCheckpointMarkerBytes = 64 << 10

// PutMarker persists a small sidecar blob bound to the task attempt without allocating a checkpoint
// sequence number or invoking the task actor.
func (s *taskCheckpointStore) PutMarker(ctx context.Context, key string, data []byte) error {
	if s == nil || strings.TrimSpace(key) == "" || blob.ValidateKey(key) != nil ||
		len(data) == 0 || len(data) > maxCheckpointMarkerBytes {
		return fmt.Errorf("%w: invalid checkpoint marker", ErrCheckpointRejected)
	}
	if s.worker != nil && s.worker.opts.CheckpointMarkerValidator != nil {
		if err := s.worker.opts.CheckpointMarkerValidator(key, data); err != nil {
			return fmt.Errorf("%w: invalid checkpoint marker: %w", ErrCheckpointRejected, err)
		}
	}
	s.mu.Lock()
	if s.worker != nil && s.act != nil && s.worker.stopRequested(s.act) {
		s.mu.Unlock()
		return fmt.Errorf("%w: task is fenced or aborted", ErrCheckpointRejected)
	}
	store := s.store
	if store == nil && s.worker != nil {
		store = s.worker.opts.BlobStore
	}
	s.mu.Unlock()
	if store == nil {
		return ErrNoBlobStore
	}
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	meta, err := store.Put(ctx, key, bytes.NewReader(data), digest)
	if err != nil {
		return err
	}
	if strings.TrimSpace(meta.Key) == "" {
		return fmt.Errorf("%w: invalid checkpoint marker", ErrCheckpointRejected)
	}
	return nil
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
	store := s.store
	if store == nil && s.worker != nil {
		store = s.worker.opts.BlobStore
	}
	if store == nil {
		return "", "", ErrNoBlobStore
	}
	if key == "" {
		if s.worker != nil && s.worker.opts.CheckpointKeyFunc != nil {
			key = strings.TrimSpace(s.worker.opts.CheckpointKeyFunc(s.assign, seq))
		}
		if key == "" {
			key = fmt.Sprintf("%s/g%d-a%d/checkpoints/%d.json", s.assign.TaskID, s.assign.Generation, s.assign.Attempt, seq)
		}
	}
	sum := sha256.Sum256(cp.Data)
	digest := hex.EncodeToString(sum[:])
	meta, err := store.Put(ctx, key, bytes.NewReader(cp.Data), digest)
	if err != nil {
		return "", "", err
	}
	return meta.Key, meta.SHA256, nil
}
