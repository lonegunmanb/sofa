package domain

import (
	"fmt"
	"time"

	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
)

// Submit creates a task or idempotently re-confirms an already-created task.
// IssuedAt/SubmitDeadline are fixed on first persistence and never extended.
func Submit(st *State, req *tasktypes.SubmitTaskReq, now time.Time) (SubmitVerdict, *tasktypes.SubmitTaskResp) {
	if st == nil || req == nil {
		return SubmitRejected, &tasktypes.SubmitTaskResp{Reason: "nil request or state"}
	}
	spec := req.Spec
	if err := spec.Validate(); err != nil {
		return SubmitRejected, &tasktypes.SubmitTaskResp{Reason: err.Error()}
	}
	if spec.TaskID != model.TaskID(spec.Owner, spec.Generation) {
		return SubmitRejected, &tasktypes.SubmitTaskResp{Reason: "task_id does not match deterministic identity"}
	}
	if verdict, resp := validateSubmitWindow(req, now); verdict != SubmitAccepted {
		return verdict, resp
	}
	if st.Task != nil {
		return submitExisting(st.Task, spec)
	}
	if blockedByTombstone(st, spec.TaskID, spec.Generation, now) {
		return SubmitRejected, &tasktypes.SubmitTaskResp{TaskID: spec.TaskID, Generation: spec.Generation, Reason: "pre-submit cancel or pause intercepted"}
	}
	st.Task = newRecord(spec, req, now)
	return SubmitAccepted, &tasktypes.SubmitTaskResp{
		Accepted: true, TaskID: spec.TaskID, Generation: spec.Generation, Status: st.Task.Status,
	}
}

func validateSubmitWindow(req *tasktypes.SubmitTaskReq, now time.Time) (SubmitVerdict, *tasktypes.SubmitTaskResp) {
	if req.IssuedAt.IsZero() || req.SubmitDeadline.IsZero() {
		return SubmitRejected, &tasktypes.SubmitTaskResp{Reason: "issued_at and submit_deadline are required"}
	}
	if !req.SubmitDeadline.After(req.IssuedAt) {
		return SubmitRejected, &tasktypes.SubmitTaskResp{Reason: "submit_deadline must be after issued_at"}
	}
	if req.SubmitDeadline.Sub(req.IssuedAt) > tasktypes.MaxSubmitLifetime {
		return SubmitRejected, &tasktypes.SubmitTaskResp{Reason: "submit_deadline exceeds MaxSubmitLifetime"}
	}
	if req.IssuedAt.After(now.Add(tasktypes.MaxClockSkew)) {
		return SubmitRejected, &tasktypes.SubmitTaskResp{Reason: "issued_at is beyond the clock-skew window"}
	}
	if now.After(req.SubmitDeadline.Add(tasktypes.MaxClockSkew)) {
		return SubmitRejected, &tasktypes.SubmitTaskResp{Reason: "submit_deadline expired"}
	}
	return SubmitAccepted, nil
}

func submitExisting(existing *TaskRecord, spec model.TaskSpec) (SubmitVerdict, *tasktypes.SubmitTaskResp) {
	if existing.Generation != spec.Generation || existing.TaskID != spec.TaskID {
		return SubmitRejected, &tasktypes.SubmitTaskResp{
			TaskID: spec.TaskID, Generation: spec.Generation, Reason: "a different generation already owns this identity",
		}
	}
	return SubmitDuplicate, &tasktypes.SubmitTaskResp{
		Accepted: true, TaskID: existing.TaskID, Generation: existing.Generation,
		Status: existing.Status, Reason: "idempotent duplicate submission",
	}
}

func blockedByTombstone(st *State, taskID string, generation uint64, now time.Time) bool {
	tomb := st.Tombstone
	if tomb == nil {
		return false
	}
	if !now.Before(tomb.ExpiresAt) {
		st.Tombstone = nil
		return false
	}
	return tomb.TaskID == taskID && tomb.Generation == generation
}

func newRecord(spec model.TaskSpec, req *tasktypes.SubmitTaskReq, now time.Time) *TaskRecord {
	return &TaskRecord{
		TaskID:         spec.TaskID,
		Spec:           spec,
		Generation:     spec.Generation,
		Status:         model.TaskStatusQueued,
		IssuedAt:       req.IssuedAt.UTC(),
		SubmitDeadline: req.SubmitDeadline.UTC(),
		UpdatedAt:      now.UTC(),
	}
}

// WriteTombstone intercepts a Cancel or Pause that arrived before Submit.
func WriteTombstone(st *State, taskID string, generation uint64, action, reason string, now time.Time) {
	if st == nil || taskID == "" {
		return
	}
	st.Tombstone = &tasktypes.Tombstone{
		TaskID: taskID, Generation: generation, Action: action, Reason: reason,
		IssuedAt: now.UTC(), ExpiresAt: now.Add(tasktypes.TombstoneTTL).UTC(),
	}
}

// ErrTaskIdentity formats a stable identity mismatch reason.
func ErrTaskIdentity(taskID string, generation uint64) string {
	return fmt.Sprintf("task identity mismatch for %s generation %d", taskID, generation)
}
