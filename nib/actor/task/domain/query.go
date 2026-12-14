package domain

import (
	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
)

// Project returns the durable task snapshot. A task is NOT_FOUND once its
// unacked 7-day window or its short acked tail has been swept.
func Project(st State, req tasktypes.GetTaskReq) *tasktypes.GetTaskResp {
	rec := st.Task
	if rec == nil || rec.TaskID != req.TaskID {
		return &tasktypes.GetTaskResp{Found: false, Reason: "NOT_FOUND"}
	}
	if req.Generation != 0 && rec.Generation != req.Generation {
		return &tasktypes.GetTaskResp{Found: false, Reason: "NOT_FOUND"}
	}
	resp := &tasktypes.GetTaskResp{
		Found: true, Status: rec.Status, Generation: rec.Generation,
		Attempt: rec.Attempt, CheckpointSeq: rec.CheckpointSeq,
	}
	if st.Terminal != nil {
		receipt := *st.Terminal
		resp.Terminal = &receipt
	}
	if rec.TerminalStatus != "" {
		resp.Status = rec.TerminalStatus
	}
	return resp
}
