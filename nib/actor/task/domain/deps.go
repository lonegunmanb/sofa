package domain

import (
	"strings"
	"time"

	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/model"
)

const defaultDependencyFailureReason = "upstream dependency failed"

// DependenciesSatisfied releases a WAITING_DEPS task into QUEUED exactly once.
// Replays after the task has left WAITING_DEPS are accepted without mutation.
func DependenciesSatisfied(
	st *State,
	req *tasktypes.DependenciesSatisfiedReq,
	now time.Time,
) (DepsSatisfiedVerdict, *tasktypes.DependenciesSatisfiedResp) {
	if st == nil || req == nil || st.Task == nil {
		return DepsSatisfiedRejected, &tasktypes.DependenciesSatisfiedResp{Reason: "task does not exist"}
	}
	rec := st.Task
	if rec.TaskID != req.TaskID || rec.Generation != req.Generation {
		return DepsSatisfiedRejected, &tasktypes.DependenciesSatisfiedResp{
			Status: rec.Status, Reason: "task identity mismatch",
		}
	}
	if rec.Status != model.TaskStatusWaitingDeps {
		return DepsSatisfiedAlreadyPast, &tasktypes.DependenciesSatisfiedResp{
			Accepted: true, AlreadyReleased: true, Status: rec.Status,
		}
	}
	rec.Status = model.TaskStatusQueued
	rec.UpdatedAt = now.UTC()
	return DepsSatisfiedReleased, &tasktypes.DependenciesSatisfiedResp{Accepted: true, Status: rec.Status}
}

// DependencyFailed settles a WAITING_DEPS task whose upstream condition cannot
// be met. At-least-once replays are idempotent and never emit a second outbox
// event; any task that already left WAITING_DEPS is never reclassified.
func DependencyFailed(
	st *State,
	req *tasktypes.DependencyFailedReq,
	now time.Time,
) (DepsFailedVerdict, *tasktypes.DependencyFailedResp, error) {
	if st == nil || req == nil || st.Task == nil {
		return DepsFailedRejected, &tasktypes.DependencyFailedResp{Reason: "task does not exist"}, nil
	}
	rec := st.Task
	if rec.TaskID != req.TaskID || rec.Generation != req.Generation {
		return DepsFailedRejected, &tasktypes.DependencyFailedResp{
			Status: rec.Status, Reason: "task identity mismatch",
		}, nil
	}
	policy, ok := normalizeDependencyFailurePolicy(req.Policy)
	if !ok {
		return DepsFailedRejected, &tasktypes.DependencyFailedResp{
			Status: rec.Status, Reason: "unsupported upstream failure policy",
		}, nil
	}
	if isDependencyFailureReplay(st, rec) {
		return DepsFailedDuplicate, &tasktypes.DependencyFailedResp{
			Accepted: true, Duplicate: true, Status: rec.Status,
		}, nil
	}
	if rec.Status != model.TaskStatusWaitingDeps {
		return DepsFailedRejected, &tasktypes.DependencyFailedResp{
			Status: rec.Status, Reason: "task is not waiting on dependencies",
		}, nil
	}
	return settleDependencyFailure(st, rec, req, policy, now)
}

func normalizeDependencyFailurePolicy(policy model.UpstreamFailurePolicy) (model.UpstreamFailurePolicy, bool) {
	switch policy {
	case "", model.UpstreamFailCancel:
		return model.UpstreamFailCancel, true
	case model.UpstreamFailFail:
		return model.UpstreamFailFail, true
	default:
		return "", false
	}
}

func isDependencyFailureReplay(st *State, rec *TaskRecord) bool {
	return rec.Status.IsTerminal() && st.Terminal != nil &&
		st.Terminal.TerminationReason == model.TerminationReasonDependencyFailed
}

func settleDependencyFailure(
	st *State,
	rec *TaskRecord,
	req *tasktypes.DependencyFailedReq,
	policy model.UpstreamFailurePolicy,
	now time.Time,
) (DepsFailedVerdict, *tasktypes.DependencyFailedResp, error) {
	status, verdict := dependencyFailureOutcome(policy)
	reason := strings.TrimSpace(req.Reason)
	if reason == "" {
		reason = defaultDependencyFailureReason
	}
	finishedAt := req.FailedAt
	if finishedAt.IsZero() {
		finishedAt = now
	}
	originalStatus := rec.Status
	snapshot := st.Clone()
	if _, err := finalizeTerminal(st, status, "", nil, reason,
		model.TerminationReasonDependencyFailed, finishedAt, now); err != nil {
		*st = snapshot
		return DepsFailedRejected, &tasktypes.DependencyFailedResp{
			Status: originalStatus, Reason: err.Error(),
		}, err
	}
	if status == model.TaskStatusCanceled {
		rec.TerminalFromCancel = true
	}
	return verdict, &tasktypes.DependencyFailedResp{Accepted: true, Status: status}, nil
}

func dependencyFailureOutcome(policy model.UpstreamFailurePolicy) (model.TaskStatus, DepsFailedVerdict) {
	if policy == model.UpstreamFailFail {
		return model.TaskStatusFailed, DepsFailedFailed
	}
	return model.TaskStatusCanceled, DepsFailedCanceled
}
