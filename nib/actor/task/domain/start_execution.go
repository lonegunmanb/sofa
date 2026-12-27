package domain

import (
	"fmt"
	"strings"
	"time"

	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
)

// StartExecutionVerdict is the total execution-start fence verdict.
type StartExecutionVerdict string

const (
	// StartExecutionAccepted reports that the active lease is executing.
	StartExecutionAccepted StartExecutionVerdict = "accepted"
	// StartExecutionStale reports a stale generation, attempt, or lease fence.
	StartExecutionStale StartExecutionVerdict = "stale"
	// StartExecutionRejected reports a task state that cannot begin execution.
	StartExecutionRejected StartExecutionVerdict = "rejected"
)

// StartExecution promotes a bound task from LAUNCHING to RUNNING as soon as its
// worker begins executing the active lease. Repeating the transition for the
// same active lease is idempotent and never mutates a RUNNING snapshot.
func StartExecution(st *State, req *tasktypes.StartExecutionReq, now time.Time) (StartExecutionVerdict, *tasktypes.StartExecutionResp) {
	if st == nil || st.Task == nil {
		return StartExecutionRejected, &tasktypes.StartExecutionResp{Reason: "task does not exist"}
	}
	if req == nil {
		return StartExecutionRejected, &tasktypes.StartExecutionResp{Reason: "start execution request is required"}
	}
	rec := st.Task
	if rec.Generation != req.Generation {
		return StartExecutionStale, &tasktypes.StartExecutionResp{Reason: "generation mismatch"}
	}
	if rec.Attempt != req.Attempt {
		return StartExecutionStale, &tasktypes.StartExecutionResp{Reason: "attempt mismatch"}
	}
	if strings.TrimSpace(rec.LeaseID) == "" || rec.LeaseID != req.LeaseID {
		return StartExecutionStale, &tasktypes.StartExecutionResp{Reason: "lease mismatch"}
	}
	switch rec.Status {
	case model.TaskStatusLaunching:
		rec.Status = model.TaskStatusRunning
		rec.AttemptStarted = true
		rec.UpdatedAt = now.UTC()
		return StartExecutionAccepted, &tasktypes.StartExecutionResp{Accepted: true, Status: rec.Status}
	case model.TaskStatusRunning:
		rec.AttemptStarted = true
		return StartExecutionAccepted, &tasktypes.StartExecutionResp{Accepted: true, Status: rec.Status}
	default:
		return StartExecutionRejected, &tasktypes.StartExecutionResp{
			Reason: fmt.Sprintf("task status %s cannot start execution", rec.Status),
		}
	}
}
