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
	rec.PendingClaimKey = ""
	rec.ProcessID = req.ProcessID
	rec.AppID = req.AppID
	rec.Status = model.TaskStatusLaunching
	rec.RequeueAfterRelease = false
	rec.WaitForHumanAfterRelease = false
	rec.ManualPaused = false
	rec.AttemptStarted = false
	rec.Ready = false
	rec.ReadinessMessage = ""
	rec.StatusAnnotations = nil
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

// WorkerDead handles a dead-worker notice for the active lease. A LAUNCHING
// task (executor not yet started) or any task whose spec permits replay is
// requeued through a durable PendingRelease. A RUNNING non-replayable task is
// terminalized as FAILED(WORKER_LOST) while preserving the artifact pin and
// terminal outbox. Stale or unrelated notices are accepted and ignored.
func WorkerDead(st *State, req *tasktypes.WorkerDeadReq, now time.Time) (WorkerDeadVerdict, *tasktypes.WorkerDeadResp, error) {
	if st == nil || req == nil || st.Task == nil {
		return WorkerDeadIgnored, &tasktypes.WorkerDeadResp{Accepted: true, Reason: "task does not exist"}, nil
	}
	rec := st.Task
	if rec.Status.IsTerminal() || (rec.LeaseID == "" && rec.LeaseKey == "") {
		return WorkerDeadIgnored, &tasktypes.WorkerDeadResp{Accepted: true, Reason: "task holds no active lease"}, nil
	}
	if !deadNoticeMatches(rec, req) {
		return WorkerDeadIgnored, &tasktypes.WorkerDeadResp{Accepted: true, Reason: "dead notice does not match the active lease"}, nil
	}
	if rec.Status == model.TaskStatusRunning && !rec.Spec.EffectiveRequeueOnWorkerLoss() {
		return failWorkerDead(st, rec, req, now)
	}
	releaseActiveClaim(st, rec, now)
	rec.Status = model.TaskStatusPausing
	rec.Attempt++
	rec.RequeueAfterRelease = true
	rec.WaitForHumanAfterRelease = false
	rec.ManualPaused = false
	rec.LastAttemptReason = workerLossAttemptReason(req.Reason)
	rec.UpdatedAt = now.UTC()
	return WorkerDeadRequeued, &tasktypes.WorkerDeadResp{Accepted: true, Requeued: true, Reason: req.Reason}, nil
}

func workerLossAttemptReason(reason string) string {
	if reason == model.AttemptReasonEvacuated {
		return model.AttemptReasonEvacuated
	}
	return model.AttemptReasonWorkerLost
}

func failWorkerDead(st *State, rec *TaskRecord, req *tasktypes.WorkerDeadReq, now time.Time) (WorkerDeadVerdict, *tasktypes.WorkerDeadResp, error) {
	snapshot := st.Clone()
	if _, err := finalizeTerminal(st, model.TaskStatusFailed, "", nil,
		"worker lost (requeue_on_worker_loss=false)", model.TerminationReasonWorkerLost, now, now); err != nil {
		*st = snapshot
		return WorkerDeadIgnored, &tasktypes.WorkerDeadResp{Reason: err.Error()}, err
	}
	return WorkerDeadFailed, &tasktypes.WorkerDeadResp{
		Accepted:          true,
		Failed:            true,
		TerminationReason: model.TerminationReasonWorkerLost,
		Reason:            req.Reason,
	}, nil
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
	if req.ProcessID != "" && rec.ProcessID != "" && rec.ProcessID != req.ProcessID {
		return false
	}
	return true
}
