package domain

import (
	"time"

	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
)

// BindLease binds a registry-granted lease to the task's next attempt. The
// TaskActor is authoritative for Attempt: an initial QUEUED task advances to
// attempt 1, while a re-queued task adopts the attempt already incremented by
// failover or resume. A retried bind for the same LAUNCHING lease is
// idempotent; a different active lease is rejected.
func BindLease(st *State, req *tasktypes.BindLeaseReq, now time.Time) (BindVerdict, *tasktypes.BindLeaseResp) {
	if st == nil || req == nil || st.Task == nil {
		return BindRejected, &tasktypes.BindLeaseResp{Reason: "task does not exist"}
	}
	rec := st.Task
	if rec.Generation != req.Generation || rec.TaskID != req.TaskID {
		return BindRejected, &tasktypes.BindLeaseResp{Reason: "task identity mismatch"}
	}
	if req.LeaseID == "" || req.LeaseKey == "" {
		return BindRejected, &tasktypes.BindLeaseResp{Reason: "lease_id and lease_key are required"}
	}
	if verdict, resp := bindStatusCheck(rec, req); verdict != "" {
		return verdict, resp
	}
	expected := nextAttempt(rec)
	if req.Attempt != 0 && req.Attempt != expected {
		return BindRejected, &tasktypes.BindLeaseResp{Reason: "attempt does not match the next task attempt"}
	}
	rec.Attempt = expected
	rec.LeaseID = req.LeaseID
	rec.LeaseKey = req.LeaseKey
	rec.ProcessID = req.ProcessID
	rec.AppID = req.AppID
	rec.Status = model.TaskStatusLaunching
	rec.RequeueAfterRelease = false
	rec.WaitForHumanAfterRelease = false
	rec.ManualPaused = false
	rec.UpdatedAt = now.UTC()
	return BindAccepted, &tasktypes.BindLeaseResp{Accepted: true, Attempt: expected}
}

func bindStatusCheck(rec *TaskRecord, req *tasktypes.BindLeaseReq) (BindVerdict, *tasktypes.BindLeaseResp) {
	activeLease := rec.LeaseID != "" || rec.LeaseKey != ""
	if rec.Status == model.TaskStatusLaunching && rec.LeaseID == req.LeaseID && rec.LeaseKey == req.LeaseKey {
		return BindDuplicate, &tasktypes.BindLeaseResp{Accepted: true, Attempt: rec.Attempt, Reason: "lease already bound"}
	}
	if activeLease && (rec.LeaseID != req.LeaseID || rec.LeaseKey != req.LeaseKey) {
		return BindRejected, &tasktypes.BindLeaseResp{Reason: "task already holds a different active lease"}
	}
	if rec.Status != model.TaskStatusQueued && rec.Status != model.TaskStatusClaiming {
		return BindRejected, &tasktypes.BindLeaseResp{Reason: "task is not bindable in its current status"}
	}
	return "", nil
}

func nextAttempt(rec *TaskRecord) uint64 {
	if rec.Attempt == 0 {
		return 1
	}
	return rec.Attempt
}

// WorkerDead requeues a task whose active worker lease was declared DEAD. It
// records a durable PendingRelease before the task can be re-claimed, so the
// attempt only returns to QUEUED after ProcessRegistryActor confirms
// ClosedClaims. Stale or unrelated notices are accepted and ignored.
func WorkerDead(st *State, req *tasktypes.WorkerDeadReq, now time.Time) (WorkerDeadVerdict, *tasktypes.WorkerDeadResp) {
	if st == nil || req == nil || st.Task == nil {
		return WorkerDeadIgnored, &tasktypes.WorkerDeadResp{Accepted: true, Reason: "task does not exist"}
	}
	rec := st.Task
	if rec.Status.IsTerminal() || (rec.LeaseID == "" && rec.LeaseKey == "") {
		return WorkerDeadIgnored, &tasktypes.WorkerDeadResp{Accepted: true, Reason: "task holds no active lease"}
	}
	if !deadNoticeMatches(rec, req) {
		return WorkerDeadIgnored, &tasktypes.WorkerDeadResp{Accepted: true, Reason: "dead notice does not match the active lease"}
	}
	st.PendingReleases = append(st.PendingReleases, tasktypes.PendingRelease{
		LeaseID: rec.LeaseID, LeaseKey: rec.LeaseKey, RequestedAt: now.UTC(),
	})
	clearTaskLease(rec)
	rec.Status = model.TaskStatusPausing
	rec.Attempt++
	rec.RequeueAfterRelease = true
	rec.WaitForHumanAfterRelease = false
	rec.ManualPaused = false
	rec.UpdatedAt = now.UTC()
	return WorkerDeadRequeued, &tasktypes.WorkerDeadResp{Accepted: true, Requeued: true, Reason: req.Reason}
}

func deadNoticeMatches(rec *TaskRecord, req *tasktypes.WorkerDeadReq) bool {
	if req.LeaseID == "" && req.LeaseKey == "" {
		return false
	}
	if req.LeaseID != "" && rec.LeaseID != req.LeaseID {
		return false
	}
	if req.LeaseKey != "" && rec.LeaseKey != req.LeaseKey {
		return false
	}
	return true
}
