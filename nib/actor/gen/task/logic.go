package task

import (
	"fmt"

	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	taskdomain "github.com/lonegunmanb/sofa/nib/actor/task/domain"
	"github.com/lonegunmanb/sofa/nib/model"
)

// TaskDomain is the rich persisted decision document of the generated actor.
type TaskDomain = taskdomain.State

// ActorType is the Dapr actor type served by the generated state machine.
const ActorType = tasktypes.ActorType

// NewTaskDomain returns an empty task domain.
func NewTaskDomain() TaskDomain { return taskdomain.NewState() }

var _ TaskDomainLogic = (*TaskLogic)(nil)

// NewTaskLogic returns logic using the wall clock.
func NewTaskLogic() *TaskLogic {
	return NewTaskLogicWithClock(nil)
}

// IsActorDomainLogic marks the type as generated-actor domain logic.
func (l *TaskLogic) IsActorDomainLogic() {}

// SubmitTask delegates to the pure submission decision.
func (l *TaskLogic) SubmitTask(_ TaskCtrl, dom TaskDomain, req *tasktypes.SubmitTaskReq) (TaskDomain, SubmitOutcome, *tasktypes.SubmitTaskResp, error) {
	verdict, resp := taskdomain.Submit(&dom, req, l.clock())
	switch verdict {
	case taskdomain.SubmitAccepted:
		if len(req.Spec.DependsOn) > 0 {
			if !req.Spec.EffectiveRequeueOnWorkerLoss() {
				return dom, SubmitAcceptedWaitingDepsNoRequeue, resp, nil
			}
			return dom, SubmitAcceptedWaitingDeps, resp, nil
		}
		if !req.Spec.EffectiveRequeueOnWorkerLoss() {
			return dom, SubmitAcceptedNoRequeue, resp, nil
		}
		return dom, SubmitAccepted, resp, nil
	case taskdomain.SubmitDuplicate:
		return dom, SubmitDuplicate, resp, nil
	default:
		return dom, SubmitRejected, resp, nil
	}
}

// DependenciesSatisfied releases a waiting task after all upstream conditions hold.
func (l *TaskLogic) DependenciesSatisfied(_ TaskCtrl, dom TaskDomain, req *tasktypes.DependenciesSatisfiedReq) (TaskDomain, DepsSatisfiedOutcome, *tasktypes.DependenciesSatisfiedResp, error) {
	verdict, resp := taskdomain.DependenciesSatisfied(&dom, req, l.clock())
	switch verdict {
	case taskdomain.DepsSatisfiedReleased:
		return dom, DepsSatisfiedReleased, resp, nil
	case taskdomain.DepsSatisfiedAlreadyPast:
		return dom, DepsSatisfiedAlreadyPast, resp, nil
	default:
		return dom, DepsSatisfiedRejected, resp, nil
	}
}

// DependencyFailed settles a waiting task whose upstream condition cannot hold.
func (l *TaskLogic) DependencyFailed(_ TaskCtrl, dom TaskDomain, req *tasktypes.DependencyFailedReq) (TaskDomain, DepsFailedOutcome, *tasktypes.DependencyFailedResp, error) {
	verdict, resp, err := taskdomain.DependencyFailed(&dom, req, l.clock())
	if err != nil {
		return dom, DepsFailedRejected, resp, err
	}
	switch verdict {
	case taskdomain.DepsFailedCanceled:
		return dom, DepsFailedCanceled, resp, nil
	case taskdomain.DepsFailedFailed:
		return dom, DepsFailedFailed, resp, nil
	case taskdomain.DepsFailedDuplicate:
		return dom, DepsFailedDuplicate, resp, nil
	default:
		return dom, DepsFailedRejected, resp, nil
	}
}

// Checkpoint delegates to the fenced checkpoint decision.
func (l *TaskLogic) Checkpoint(_ TaskCtrl, dom TaskDomain, req *tasktypes.CheckpointReq) (TaskDomain, CheckpointOutcome, *tasktypes.CheckpointResp, error) {
	verdict, resp := taskdomain.Checkpoint(&dom, req, l.clock())
	switch verdict {
	case taskdomain.CheckpointAccepted:
		return dom, CheckpointAccepted, resp, nil
	case taskdomain.CheckpointStale:
		return dom, CheckpointStale, resp, nil
	default:
		return dom, CheckpointRejected, resp, nil
	}
}

// StartExecution promotes a bound lease to RUNNING at execution start.
func (l *TaskLogic) StartExecution(_ TaskCtrl, dom TaskDomain, req *tasktypes.StartExecutionReq) (TaskDomain, StartExecutionOutcome, *tasktypes.StartExecutionResp, error) {
	verdict, resp := taskdomain.StartExecution(&dom, req, l.clock())
	switch verdict {
	case taskdomain.StartExecutionAccepted:
		return dom, StartExecutionAccepted, resp, nil
	case taskdomain.StartExecutionStale:
		return dom, StartExecutionStale, resp, nil
	default:
		return dom, StartExecutionRejected, resp, nil
	}
}

// BindLease binds a registry-granted lease to the task's next attempt.
func (l *TaskLogic) BindLease(_ TaskCtrl, dom TaskDomain, req *tasktypes.BindLeaseReq) (TaskDomain, BindOutcome, *tasktypes.BindLeaseResp, error) {
	verdict, resp := taskdomain.BindLease(&dom, req, l.clock())
	switch verdict {
	case taskdomain.BindAccepted:
		return dom, BindAccepted, resp, nil
	case taskdomain.BindDuplicate:
		return dom, BindDuplicate, resp, nil
	default:
		return dom, BindRejected, resp, nil
	}
}

// RecordPendingClaim stores the queued registry claim key before any lease is
// granted so a pause or cancel can release it.
func (l *TaskLogic) RecordPendingClaim(_ TaskCtrl, dom TaskDomain, req *tasktypes.RecordPendingClaimReq) (TaskDomain, RecordPendingClaimOutcome, *tasktypes.RecordPendingClaimResp, error) {
	verdict, resp := taskdomain.RecordPendingClaim(&dom, req, l.clock())
	if verdict == taskdomain.RecordPendingClaimAccepted {
		return dom, RecordPendingClaimAccepted, resp, nil
	}
	return dom, RecordPendingClaimRejected, resp, nil
}

// ClearPendingClaim drops a recorded pending claim key that was never admitted
// to the registry queue.
func (l *TaskLogic) ClearPendingClaim(_ TaskCtrl, dom TaskDomain, req *tasktypes.ClearPendingClaimReq) (TaskDomain, ClearPendingClaimOutcome, *tasktypes.ClearPendingClaimResp, error) {
	verdict, resp := taskdomain.ClearPendingClaim(&dom, req, l.clock())
	if verdict == taskdomain.ClearPendingClaimCleared {
		return dom, ClearPendingClaimCleared, resp, nil
	}
	return dom, ClearPendingClaimRejected, resp, nil
}

// WorkerDead requeues a LAUNCHING or replayable task whose active worker lease
// was declared DEAD, and fails a RUNNING non-replayable task with WORKER_LOST.
func (l *TaskLogic) WorkerDead(_ TaskCtrl, dom TaskDomain, req *tasktypes.WorkerDeadReq) (TaskDomain, WorkerDeadOutcome, *tasktypes.WorkerDeadResp, error) {
	verdict, resp, err := taskdomain.WorkerDead(&dom, req, l.clock())
	if err != nil {
		return dom, WorkerDeadIgnored, resp, err
	}
	switch verdict {
	case taskdomain.WorkerDeadRequeued:
		return dom, WorkerDeadRequeued, resp, nil
	case taskdomain.WorkerDeadFailed:
		return dom, WorkerDeadFailed, resp, nil
	default:
		return dom, WorkerDeadIgnored, resp, nil
	}
}

// ReportReadiness applies a fenced readiness update to the active attempt.
func (l *TaskLogic) ReportReadiness(_ TaskCtrl, dom TaskDomain, req *tasktypes.ReportReadinessReq) (TaskDomain, ReportReadinessOutcome, *tasktypes.ReportReadinessResp, error) {
	verdict, resp, err := taskdomain.ReportReadiness(&dom, req, l.clock())
	if err != nil {
		return dom, ReportReadinessRejected, resp, err
	}
	switch verdict {
	case taskdomain.ReadinessAccepted:
		return dom, ReportReadinessAccepted, resp, nil
	case taskdomain.ReadinessStale:
		return dom, ReportReadinessStale, resp, nil
	default:
		return dom, ReportReadinessRejected, resp, nil
	}
}

// CompleteTask delegates to the terminal settlement decision.
func (l *TaskLogic) CompleteTask(_ TaskCtrl, dom TaskDomain, req *tasktypes.CompleteTaskReq) (TaskDomain, CompleteOutcome, *tasktypes.CompleteTaskResp, error) {
	verdict, resp, err := taskdomain.Complete(&dom, req, l.clock())
	if err != nil {
		return dom, CompleteRejected, resp, err
	}
	switch verdict {
	case taskdomain.CompleteAccepted:
		return dom, CompleteAccepted, resp, nil
	case taskdomain.CompleteDuplicate:
		return dom, CompleteDuplicate, resp, nil
	case taskdomain.CompleteStale:
		return dom, CompleteStale, resp, nil
	default:
		return dom, CompleteRejected, resp, nil
	}
}

// SubmitDecision records a human answer without queueing.
func (l *TaskLogic) SubmitDecision(_ TaskCtrl, dom TaskDomain, req *tasktypes.SubmitDecisionReq) (TaskDomain, DecisionOutcome, *tasktypes.SubmitDecisionResp, error) {
	verdict, resp := taskdomain.SubmitDecision(&dom, req, l.clock())
	if verdict == taskdomain.DecisionAccepted {
		return dom, DecisionAccepted, resp, nil
	}
	return dom, DecisionRejected, resp, nil
}

// ResumeTask applies the two-key recovery fence.
func (l *TaskLogic) ResumeTask(_ TaskCtrl, dom TaskDomain, req *tasktypes.ResumeTaskReq) (TaskDomain, ResumeOutcome, *tasktypes.ResumeTaskResp, error) {
	verdict, resp := taskdomain.Resume(&dom, req, l.clock())
	switch verdict {
	case taskdomain.ResumeAccepted:
		return dom, ResumeAccepted, resp, nil
	case taskdomain.ResumeStale:
		return dom, ResumeStale, resp, nil
	default:
		return dom, ResumeRejected, resp, nil
	}
}

// WaitForHuman parks an active attempt for a human decision.
func (l *TaskLogic) WaitForHuman(_ TaskCtrl, dom TaskDomain, req *tasktypes.WaitForHumanReq) (TaskDomain, WaitHumanOutcome, *tasktypes.WaitForHumanResp, error) {
	verdict, resp := taskdomain.WaitForHuman(&dom, req, l.clock())
	switch verdict {
	case taskdomain.WaitHumanAccepted:
		return dom, WaitHumanAccepted, resp, nil
	case taskdomain.WaitHumanDuplicate:
		return dom, WaitHumanDuplicate, resp, nil
	default:
		return dom, WaitHumanRejected, resp, nil
	}
}

// WaitHuman parks a task directly into WAITING_HUMAN bound to a decision id.
func (l *TaskLogic) WaitHuman(_ TaskCtrl, dom TaskDomain, req *tasktypes.WaitHumanReq) (TaskDomain, WaitHumanOutcome, *tasktypes.WaitHumanResp, error) {
	verdict, resp := taskdomain.WaitHuman(&dom, req, l.clock())
	switch verdict {
	case taskdomain.WaitHumanAccepted:
		return dom, WaitHumanAccepted, resp, nil
	case taskdomain.WaitHumanDuplicate:
		return dom, WaitHumanDuplicate, resp, nil
	default:
		return dom, WaitHumanRejected, resp, nil
	}
}

// PauseTask converges the task to zero leases.
func (l *TaskLogic) PauseTask(_ TaskCtrl, dom TaskDomain, req *tasktypes.PauseTaskReq) (TaskDomain, PauseOutcome, *tasktypes.PauseTaskResp, error) {
	verdict, resp := taskdomain.Pause(&dom, req, l.clock())
	switch verdict {
	case taskdomain.PauseAccepted:
		return dom, PauseAccepted, resp, nil
	case taskdomain.PausePaused:
		return dom, PausePaused, resp, nil
	default:
		return dom, PauseRejected, resp, nil
	}
}

// CancelTask cancels or pre-submit-intercepts a task.
func (l *TaskLogic) CancelTask(_ TaskCtrl, dom TaskDomain, req *tasktypes.CancelTaskReq) (TaskDomain, CancelOutcome, *tasktypes.CancelTaskResp, error) {
	verdict, resp, err := taskdomain.Cancel(&dom, req, l.clock())
	if err != nil {
		return dom, CancelRejected, resp, err
	}
	switch verdict {
	case taskdomain.CancelAccepted:
		return dom, CancelAccepted, resp, nil
	case taskdomain.CancelTerminal:
		return dom, CancelTerminal, resp, nil
	default:
		return dom, CancelRejected, resp, nil
	}
}

// AckTaskTerminal adopts the terminal receipt and releases the pin.
func (l *TaskLogic) AckTaskTerminal(_ TaskCtrl, dom TaskDomain, req *tasktypes.AckTaskTerminalReq) (TaskDomain, TaskAckOutcome, *tasktypes.AckTaskTerminalResp, error) {
	verdict, resp := taskdomain.AckTerminal(&dom, req, l.clock())
	switch verdict {
	case taskdomain.AckAccepted:
		return dom, TaskAckAccepted, resp, nil
	case taskdomain.AckDeduped:
		return dom, TaskAckDeduped, resp, nil
	default:
		return dom, TaskAckRejected, resp, nil
	}
}

// ConfirmRelease clears a release only after ClosedClaims confirmation.
func (l *TaskLogic) ConfirmRelease(_ TaskCtrl, dom TaskDomain, req *tasktypes.ConfirmReleaseReq) (TaskDomain, TaskReleaseOutcome, *tasktypes.ConfirmReleaseResp, error) {
	verdict, resp := taskdomain.ConfirmRelease(&dom, req, l.clock())
	switch verdict {
	case taskdomain.ReleaseCleared:
		return dom, TaskReleaseCleared, resp, nil
	case taskdomain.ReleasePaused:
		return dom, TaskReleasePaused, resp, nil
	case taskdomain.ReleaseRequeued:
		return dom, TaskReleaseRequeued, resp, nil
	case taskdomain.ReleaseWaitingHuman:
		return dom, TaskReleaseWaitingHuman, resp, nil
	case taskdomain.ReleaseUnknown:
		return dom, TaskReleaseUnknown, resp, nil
	default:
		return dom, TaskReleaseRejected, resp, nil
	}
}

// RetryQueues sweeps expired retention records on a reminder turn. The durable
// PendingReleases retry is driven by the post-commit hook in actor.go: every
// generated turn flushes after its commit, and AfterCommit then attempts every
// outstanding registry release outside the turn lock.
func (l *TaskLogic) RetryQueues(_ TaskCtrl, dom TaskDomain, _ *tasktypes.RetryQueuesReq) (TaskDomain, TaskSweepOutcome, *tasktypes.RetryQueuesResp, error) {
	verdict := taskdomain.Sweep(&dom, l.clock())
	resp := &tasktypes.RetryQueuesResp{Swept: verdict == taskdomain.SweepApplied}
	if verdict == taskdomain.SweepApplied {
		return dom, TaskSweepApplied, resp, nil
	}
	return dom, TaskSweepIdle, resp, nil
}

// QueryProjectTask projects the durable task snapshot.
func (l *TaskLogic) QueryProjectTask(_ TaskCtrl, dom TaskDomain, req *tasktypes.GetTaskReq) (*tasktypes.GetTaskResp, error) {
	return taskdomain.Project(dom, *req), nil
}

// VerifyDomainParity confirms the generated control projection agrees with the
// domain decision record on pending/answered human decisions.
func (l *TaskLogic) VerifyDomainParity(ctrl TaskCtrl, dom TaskDomain) error {
	if dom.Task == nil {
		if ctrl.Ready {
			return fmt.Errorf("TaskActor: control ready=true disagrees with empty domain task")
		}
		if ctrl.DepsPending || ctrl.Status == "WAITING_DEPS" {
			return fmt.Errorf("TaskActor: control deps_pending=%v status=%q disagrees with empty domain task",
				ctrl.DepsPending, ctrl.Status)
		}
		if !decisionAbsent(ctrl) {
			return domainDecisionMismatch(ctrl, nil)
		}
		return nil
	}
	rec := dom.Task
	if ctrl.Ready != rec.Ready {
		return fmt.Errorf("TaskActor: control ready=%v disagrees with domain ready=%v", ctrl.Ready, rec.Ready)
	}
	if ctrl.RequeueOnWorkerLoss != rec.Spec.EffectiveRequeueOnWorkerLoss() {
		return fmt.Errorf("TaskActor: control requeue_on_worker_loss=%v disagrees with domain policy=%v",
			ctrl.RequeueOnWorkerLoss, rec.Spec.EffectiveRequeueOnWorkerLoss())
	}
	if ctrl.DepsPending != (rec.Status == model.TaskStatusWaitingDeps) {
		return fmt.Errorf("TaskActor: control deps_pending=%v disagrees with domain status=%q",
			ctrl.DepsPending, rec.Status)
	}
	switch rec.Status {
	case model.TaskStatusWaitingDeps:
		return verifyWaitingDepsParity(ctrl)
	case model.TaskStatusDecisionAnswered:
		return verifyDecisionAnsweredParity(ctrl, rec)
	case model.TaskStatusWaitingHuman:
		return verifyWaitingHumanParity(ctrl, rec)
	case model.TaskStatusPausing:
		return verifyPausingParity(ctrl, rec)
	case model.TaskStatusPaused:
		return verifyPausedParity(ctrl, rec)
	default:
		return verifyInactiveParity(ctrl, rec)
	}
}

func verifyWaitingDepsParity(ctrl TaskCtrl) error {
	if ctrl.Status != "WAITING_DEPS" || !ctrl.DepsPending || ctrl.LeaseHeld || ctrl.ClaimPending ||
		ctrl.Ready || ctrl.AttemptStarted || ctrl.Attempt != 0 || ctrl.CheckpointSeq != 0 ||
		ctrl.TerminalStatus != "none" || len(ctrl.PendingReleases) != 0 {
		return fmt.Errorf("TaskActor: waiting-deps control projection is not clean: %+v", ctrl)
	}
	return nil
}

func decisionAbsent(ctrl TaskCtrl) bool {
	return !ctrl.DecisionPresent && !ctrl.DecisionAnswered &&
		(ctrl.DecisionID == "none" || ctrl.DecisionID == "")
}

func decisionPlaceholder(ctrl TaskCtrl) bool {
	if ctrl.DecisionAnswered {
		return false
	}
	return !ctrl.DecisionPresent && (ctrl.DecisionID == "none" || ctrl.DecisionID == "d1" || ctrl.DecisionID == "")
}

func verifyDecisionAnsweredParity(ctrl TaskCtrl, rec *taskdomain.TaskRecord) error {
	if rec.PendingDecisionID == "" {
		return domainDecisionMismatch(ctrl, rec)
	}
	if ctrl.waitingForRelease() {
		if ctrl.DecisionPresent && ctrl.DecisionAnswered && ctrl.DecisionID == rec.PendingDecisionID {
			return nil
		}
		if !ctrl.DecisionPresent && !ctrl.DecisionAnswered &&
			(ctrl.DecisionID == "none" || ctrl.DecisionID == "d1" || ctrl.DecisionID == rec.PendingDecisionID) {
			return nil
		}
		return domainDecisionMismatch(ctrl, rec)
	}
	if ctrl.Status != "DECISION_ANSWERED" || !ctrl.DecisionPresent || !ctrl.DecisionAnswered ||
		ctrl.DecisionID != rec.PendingDecisionID {
		return domainDecisionMismatch(ctrl, rec)
	}
	return nil
}

func verifyWaitingHumanParity(ctrl TaskCtrl, rec *taskdomain.TaskRecord) error {
	if ctrl.DecisionAnswered {
		return domainDecisionMismatch(ctrl, rec)
	}
	if ctrl.Status != "WAITING_HUMAN" && (ctrl.Status != "PAUSING" || !ctrl.WaitForHumanAfterRelease) {
		return domainDecisionMismatch(ctrl, rec)
	}
	if rec.PendingDecisionID != "" {
		if !ctrl.DecisionPresent || ctrl.DecisionID != rec.PendingDecisionID {
			return domainDecisionMismatch(ctrl, rec)
		}
		return nil
	}
	if decisionAbsent(ctrl) || decisionPlaceholder(ctrl) {
		return nil
	}
	if ctrl.DecisionPresent && (ctrl.DecisionID == "d1" || ctrl.DecisionID == "none") {
		return nil
	}
	return domainDecisionMismatch(ctrl, rec)
}

func verifyPausingParity(ctrl TaskCtrl, rec *taskdomain.TaskRecord) error {
	if ctrl.Status != "PAUSING" || ctrl.DecisionAnswered {
		return domainDecisionMismatch(ctrl, rec)
	}
	if !rec.WaitForHumanAfterRelease {
		if !decisionAbsent(ctrl) {
			return domainDecisionMismatch(ctrl, rec)
		}
		return nil
	}
	if rec.PendingDecisionID != "" {
		if !ctrl.DecisionPresent || ctrl.DecisionID != rec.PendingDecisionID {
			return domainDecisionMismatch(ctrl, rec)
		}
		return nil
	}
	if decisionAbsent(ctrl) || decisionPlaceholder(ctrl) {
		return nil
	}
	if ctrl.DecisionPresent && (ctrl.DecisionID == "d1" || ctrl.DecisionID == "none") {
		return nil
	}
	return domainDecisionMismatch(ctrl, rec)
}

func verifyPausedParity(ctrl TaskCtrl, rec *taskdomain.TaskRecord) error {
	if rec.PendingDecisionID != "" {
		if len(rec.DecisionAnswer) == 0 {
			return domainDecisionMismatch(ctrl, rec)
		}
		if ctrl.Status != "PAUSED" || !ctrl.DecisionPresent || !ctrl.DecisionAnswered ||
			ctrl.DecisionID != rec.PendingDecisionID {
			return domainDecisionMismatch(ctrl, rec)
		}
		return nil
	}
	if ctrl.Status == "PAUSED" && decisionAbsent(ctrl) {
		return nil
	}
	if ctrl.waitingForRelease() && !ctrl.WaitForHumanAfterRelease && decisionAbsent(ctrl) {
		return nil
	}
	return domainDecisionMismatch(ctrl, rec)
}

func verifyInactiveParity(ctrl TaskCtrl, rec *taskdomain.TaskRecord) error {
	if ctrl.waitingForRelease() && ctrl.RequeueAfterRelease && !ctrl.WaitForHumanAfterRelease &&
		decisionAbsent(ctrl) {
		return nil
	}
	if !decisionAbsent(ctrl) {
		return domainDecisionMismatch(ctrl, rec)
	}
	return nil
}

func (c TaskCtrl) waitingForRelease() bool {
	return c.Status == "PAUSING" && len(c.PendingReleases) > 0
}

func domainDecisionMismatch(ctrl TaskCtrl, rec *taskdomain.TaskRecord) error {
	if rec == nil {
		return fmt.Errorf("TaskActor: control decision (status=%q id=%q present=%v answered=%v) disagrees with empty domain task",
			ctrl.Status, ctrl.DecisionID, ctrl.DecisionPresent, ctrl.DecisionAnswered)
	}
	return fmt.Errorf("TaskActor: control decision (status=%q id=%q present=%v answered=%v) disagrees with domain (status=%q pending=%q answer=%d)",
		ctrl.Status, ctrl.DecisionID, ctrl.DecisionPresent, ctrl.DecisionAnswered,
		rec.Status, rec.PendingDecisionID, len(rec.DecisionAnswer))
}
