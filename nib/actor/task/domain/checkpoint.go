package domain

import (
	"time"

	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
)

// Checkpoint persists one two-phase progress marker. Every write is fenced by
// the active (Generation, Attempt, LeaseID) quadruple and a strictly increasing
// CheckpointSeq.
func Checkpoint(st *State, req *tasktypes.CheckpointReq, now time.Time) (CheckpointVerdict, *tasktypes.CheckpointResp) {
	if st == nil || req == nil || st.Task == nil {
		return CheckpointRejected, &tasktypes.CheckpointResp{Reason: "task does not exist"}
	}
	rec := st.Task
	if verdict, resp := requireActiveFence(rec, req.Generation, req.Attempt, req.LeaseID); verdict != "" {
		return CheckpointStale, &tasktypes.CheckpointResp{Reason: resp}
	}
	if rec.EstopGeneration > 0 {
		return CheckpointStale, &tasktypes.CheckpointResp{Reason: "attempt fenced by global emergency stop"}
	}
	if !rec.Status.Valid() || rec.Status.IsTerminal() || rec.Status == model.TaskStatusPausing ||
		rec.Status == model.TaskStatusPaused || isWaiting(rec.Status) {
		return CheckpointRejected, &tasktypes.CheckpointResp{Reason: "task is not actively executing"}
	}
	if req.CheckpointSeq <= rec.CheckpointSeq {
		return CheckpointStale, &tasktypes.CheckpointResp{Reason: "checkpoint sequence is not monotonic"}
	}
	rec.CheckpointSeq = req.CheckpointSeq
	rec.CheckpointDigest = req.OutcomeDigest
	rec.CheckpointBlobKey = req.BlobKey
	rec.CheckpointHistory = append(rec.CheckpointHistory, tasktypes.CheckpointRef{
		Seq:           req.CheckpointSeq,
		Generation:    req.Generation,
		Attempt:       req.Attempt,
		BlobKey:       req.BlobKey,
		OutcomeDigest: req.OutcomeDigest,
		SavedAt:       req.SavedAt,
	})
	rec.Status = model.TaskStatusRunning
	rec.AttemptStarted = true
	rec.UpdatedAt = now.UTC()
	return CheckpointAccepted, &tasktypes.CheckpointResp{Accepted: true}
}

// requireActiveFence returns a non-empty reason unless the request names the
// exact active quadruple.
func requireActiveFence(rec *TaskRecord, generation, attempt uint64, leaseID string) (CheckpointVerdict, string) {
	switch {
	case rec == nil:
		return CheckpointRejected, "task does not exist"
	case rec.Generation != generation:
		return CheckpointStale, "generation is not active"
	case rec.Attempt != attempt:
		return CheckpointStale, "attempt is not active"
	case rec.LeaseID == "" || rec.LeaseID != leaseID:
		return CheckpointStale, "lease is not active"
	case !rec.Status.Valid():
		return CheckpointRejected, "task status is invalid"
	default:
		return "", ""
	}
}

func isWaiting(status model.TaskStatus) bool {
	return status == model.TaskStatusWaitingDeps ||
		status == model.TaskStatusWaitingHuman || status == model.TaskStatusDecisionAnswered
}
