package worker

import (
	"context"
	"log/slog"
	"time"

	"github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/protocol"
)

const (
	markRunningMaxAttempts = 3
	markRunningRetryDelay  = 20 * time.Millisecond
)

func (w *TaskWorker) markTaskRunning(act *activeTask) {
	if w == nil || act == nil || w.opts.Tasks == nil {
		return
	}
	marker, ok := w.opts.Tasks.(TaskRunningMarker)
	if !ok {
		return
	}
	req := &task.MarkRunningReq{
		TaskID:     act.assign.TaskID,
		Generation: act.assign.Generation,
		Attempt:    act.assign.Attempt,
		LeaseID:    act.assign.LeaseID,
	}
	for attempt := 0; attempt < markRunningMaxAttempts; attempt++ {
		if act.ctx.Err() != nil {
			return
		}
		ctx, cancel := context.WithTimeout(act.ctx, protocol.DefaultStepRPCTimeout)
		resp, err := marker.MarkRunning(ctx, req)
		cancel()
		if err == nil {
			if resp != nil && !resp.Accepted {
				slog.Debug("nib worker: execution-start transition rejected",
					"task_id", req.TaskID, "reason", resp.Reason, "status", resp.Status)
			}
			return
		}
		if act.ctx.Err() != nil || attempt+1 == markRunningMaxAttempts {
			slog.Warn("nib worker: execution-start transition failed",
				"task_id", req.TaskID, "generation", req.Generation,
				"attempt", req.Attempt, "error", err.Error())
			return
		}
		timer := time.NewTimer(markRunningRetryDelay * time.Duration(attempt+1))
		select {
		case <-act.ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}
