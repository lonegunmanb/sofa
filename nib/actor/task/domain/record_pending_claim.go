package domain

import (
	"strings"
	"time"

	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
)

// RecordPendingClaim stores the registry claim key queued by the dispatcher
// before BindLease. Pause, Cancel and WaitHuman use it to enqueue a durable
// ReleaseSlot obligation even while no lease has been granted yet.
func RecordPendingClaim(st *State, req *tasktypes.RecordPendingClaimReq, now time.Time) (RecordPendingClaimVerdict, *tasktypes.RecordPendingClaimResp) {
	if st == nil || req == nil || st.Task == nil {
		return RecordPendingClaimRejected, &tasktypes.RecordPendingClaimResp{Reason: "task does not exist"}
	}
	rec := st.Task
	if rec.TaskID != req.TaskID || rec.Generation != req.Generation {
		return RecordPendingClaimRejected, &tasktypes.RecordPendingClaimResp{Reason: "task identity mismatch"}
	}
	key := strings.TrimSpace(req.LeaseKey)
	if key == "" {
		return RecordPendingClaimRejected, &tasktypes.RecordPendingClaimResp{Reason: "lease_key is required"}
	}
	if rec.Status != model.TaskStatusQueued && rec.Status != model.TaskStatusClaiming {
		return RecordPendingClaimRejected, &tasktypes.RecordPendingClaimResp{
			Reason: "task is not waiting for a slot claim",
		}
	}
	if rec.LeaseID != "" || rec.LeaseKey != "" {
		return RecordPendingClaimRejected, &tasktypes.RecordPendingClaimResp{Reason: "task already holds an active lease"}
	}
	if rec.PendingClaimKey != "" && rec.PendingClaimKey != key {
		return RecordPendingClaimRejected, &tasktypes.RecordPendingClaimResp{Reason: "task already holds a different pending claim key"}
	}
	rec.PendingClaimKey = key
	rec.UpdatedAt = now.UTC()
	return RecordPendingClaimAccepted, &tasktypes.RecordPendingClaimResp{Accepted: true}
}

// ClearPendingClaim removes a recorded pending claim key that was definitively
// never admitted to the registry queue. It is idempotent when the key is
// already absent and rejects when the task holds a different key, an active
// lease, or is no longer in a queued/claiming state.
func ClearPendingClaim(st *State, req *tasktypes.ClearPendingClaimReq, now time.Time) (ClearPendingClaimVerdict, *tasktypes.ClearPendingClaimResp) {
	if st == nil || req == nil || st.Task == nil {
		return ClearPendingClaimRejected, &tasktypes.ClearPendingClaimResp{Reason: "task does not exist"}
	}
	rec := st.Task
	if rec.TaskID != req.TaskID || rec.Generation != req.Generation {
		return ClearPendingClaimRejected, &tasktypes.ClearPendingClaimResp{Reason: "task identity mismatch"}
	}
	key := strings.TrimSpace(req.LeaseKey)
	if key == "" {
		return ClearPendingClaimRejected, &tasktypes.ClearPendingClaimResp{Reason: "lease_key is required"}
	}
	if rec.LeaseID != "" || rec.LeaseKey != "" {
		return ClearPendingClaimRejected, &tasktypes.ClearPendingClaimResp{Reason: "task already holds an active lease"}
	}
	if rec.PendingClaimKey == key {
		if rec.Status != model.TaskStatusQueued && rec.Status != model.TaskStatusClaiming {
			return ClearPendingClaimRejected, &tasktypes.ClearPendingClaimResp{Reason: "task is not waiting for a slot claim"}
		}
		rec.PendingClaimKey = ""
		rec.UpdatedAt = now.UTC()
		return ClearPendingClaimCleared, &tasktypes.ClearPendingClaimResp{Accepted: true}
	}
	if rec.PendingClaimKey != "" {
		return ClearPendingClaimRejected, &tasktypes.ClearPendingClaimResp{Reason: "task holds a different pending claim key"}
	}
	return ClearPendingClaimCleared, &tasktypes.ClearPendingClaimResp{Accepted: true}
}
