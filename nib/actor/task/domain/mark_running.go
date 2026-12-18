package domain

import (
	"time"

	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
)

// MarkRunning transitions a claimed lease from LAUNCHING to RUNNING as soon as
// the worker starts executing it. The exact active fence is required, and an
// already-RUNNING task with the same fence is idempotent.
func MarkRunning(st *State, req *tasktypes.MarkRunningReq, now time.Time) (MarkRunningVerdict, *tasktypes.MarkRunningResp) {
	if st == nil || req == nil || st.Task == nil {
		return MarkRunningRejected, &tasktypes.MarkRunningResp{Reason: "task does not exist"}
	}
	rec := st.Task
	if rec.TaskID != req.TaskID {
		return MarkRunningStale, &tasktypes.MarkRunningResp{Status: rec.Status, Reason: "task identity mismatch"}
	}
	if rec.Generation != req.Generation || rec.Attempt != req.Attempt ||
		rec.LeaseID == "" || rec.LeaseID != req.LeaseID {
		return MarkRunningStale, &tasktypes.MarkRunningResp{Status: rec.Status, Reason: "execution fence is not active"}
	}
	switch rec.Status {
	case model.TaskStatusRunning:
		return MarkRunningDuplicate, &tasktypes.MarkRunningResp{
			Accepted: true, Duplicate: true, Status: rec.Status,
		}
	case model.TaskStatusLaunching:
		rec.Status = model.TaskStatusRunning
		rec.UpdatedAt = now.UTC()
		return MarkRunningAccepted, &tasktypes.MarkRunningResp{Accepted: true, Status: rec.Status}
	default:
		return MarkRunningRejected, &tasktypes.MarkRunningResp{
			Status: rec.Status, Reason: "task is not actively launching",
		}
	}
}
