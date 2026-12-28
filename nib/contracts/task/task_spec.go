// Package actors holds the model-driven actor specifications consumed by
// `sofa-spec-gen`. This file is the single source of truth for
// nib/actor/gen/task and the TLA+ TaskActor model.
//
// The generated TaskActor owns the distributed protocol surface: the
// (Generation, Attempt, LeaseID, CheckpointSeq) fence, the twelve-state task
// lifecycle, the (ControlVersion, DecisionID) two-key resume handshake, the
// terminal ArtifactPin/TerminalReceipt adoption protocol and the durable
// PendingReleases obligation. The rich transitions live in
// nib/actor/task/domain; every control projection below is total so a domain
// verdict that disagrees can never fail a production turn.
package task

import (
	tasktypes "github.com/lonegunmanb/sofa/nib/actor/task"
	"github.com/lonegunmanb/sofa/nib/actorspec"
)

//sofa:actor name=Task type=TaskActor package=task domain_type=TaskDomain constructor=manual
//tla:model_set Leases = {l1, l2}
//tla:model_set DecisionIDs = {none, d1}
//tla:bound MaxAttempt = 2
//tla:bound MaxCheckpointSeq = 2
//tla:bound MaxControlVersion = 2

// SubmitOutcome is the total submission verdict.
type SubmitOutcome string

const (
	SubmitAccepted                     SubmitOutcome = "accepted"
	SubmitAcceptedNoRequeue            SubmitOutcome = "accepted_no_requeue"
	SubmitAcceptedWaitingDeps          SubmitOutcome = "accepted_waiting_deps"
	SubmitAcceptedWaitingDepsNoRequeue SubmitOutcome = "accepted_waiting_deps_no_requeue"
	SubmitDuplicate                    SubmitOutcome = "duplicate"
	SubmitRejected                     SubmitOutcome = "rejected"
)

// DepsSatisfiedOutcome is the total dependency-release verdict.
type DepsSatisfiedOutcome string

const (
	DepsSatisfiedReleased    DepsSatisfiedOutcome = "released"
	DepsSatisfiedAlreadyPast DepsSatisfiedOutcome = "already_past"
	DepsSatisfiedRejected    DepsSatisfiedOutcome = "rejected"
)

// DepsFailedOutcome is the total upstream-failure verdict.
type DepsFailedOutcome string

const (
	DepsFailedCanceled  DepsFailedOutcome = "canceled"
	DepsFailedFailed    DepsFailedOutcome = "failed"
	DepsFailedDuplicate DepsFailedOutcome = "duplicate"
	DepsFailedRejected  DepsFailedOutcome = "rejected"
)

// CheckpointOutcome is the total checkpoint fence verdict.
type CheckpointOutcome string

const (
	CheckpointAccepted CheckpointOutcome = "accepted"
	CheckpointStale    CheckpointOutcome = "stale"
	CheckpointRejected CheckpointOutcome = "rejected"
)

// StartExecutionOutcome is the total execution-start fence verdict.
type StartExecutionOutcome string

const (
	StartExecutionAccepted StartExecutionOutcome = "accepted"
	StartExecutionStale    StartExecutionOutcome = "stale"
	StartExecutionRejected StartExecutionOutcome = "rejected"
)

// CompleteOutcome is the total terminal settlement verdict.
type CompleteOutcome string

const (
	CompleteAccepted  CompleteOutcome = "accepted"
	CompleteDuplicate CompleteOutcome = "duplicate"
	CompleteStale     CompleteOutcome = "stale"
	CompleteRejected  CompleteOutcome = "rejected"
)

// BindOutcome is the lease-binding verdict.
type BindOutcome string

const (
	BindAccepted  BindOutcome = "accepted"
	BindDuplicate BindOutcome = "duplicate"
	BindRejected  BindOutcome = "rejected"
)

// RecordPendingClaimOutcome is the pending-claim recording verdict.
type RecordPendingClaimOutcome string

const (
	RecordPendingClaimAccepted RecordPendingClaimOutcome = "accepted"
	RecordPendingClaimRejected RecordPendingClaimOutcome = "rejected"
)

// ClearPendingClaimOutcome is the pending-claim clearing verdict.
type ClearPendingClaimOutcome string

const (
	ClearPendingClaimCleared  ClearPendingClaimOutcome = "cleared"
	ClearPendingClaimRejected ClearPendingClaimOutcome = "rejected"
)

// WorkerDeadOutcome is the dead-worker notice verdict.
type WorkerDeadOutcome string

const (
	WorkerDeadRequeued WorkerDeadOutcome = "requeued"
	WorkerDeadFailed   WorkerDeadOutcome = "failed"
	WorkerDeadIgnored  WorkerDeadOutcome = "ignored"
)

// ReportReadinessOutcome is the readiness report verdict.
type ReportReadinessOutcome string

const (
	ReportReadinessAccepted ReportReadinessOutcome = "accepted"
	ReportReadinessStale    ReportReadinessOutcome = "stale"
	ReportReadinessRejected ReportReadinessOutcome = "rejected"
)

// DecisionOutcome is the human-answer verdict.
type DecisionOutcome string

const (
	DecisionAccepted DecisionOutcome = "accepted"
	DecisionRejected DecisionOutcome = "rejected"
)

// ResumeOutcome is the two-key resume verdict.
type ResumeOutcome string

const (
	ResumeAccepted ResumeOutcome = "accepted"
	ResumeStale    ResumeOutcome = "stale"
	ResumeRejected ResumeOutcome = "rejected"
)

// PauseOutcome is the pause convergence verdict.
type PauseOutcome string

const (
	PauseAccepted PauseOutcome = "accepted"
	PausePaused   PauseOutcome = "paused"
	PauseRejected PauseOutcome = "rejected"
)

// WaitHumanOutcome is the human-wait handoff verdict.
type WaitHumanOutcome string

const (
	WaitHumanAccepted  WaitHumanOutcome = "accepted"
	WaitHumanDuplicate WaitHumanOutcome = "duplicate"
	WaitHumanRejected  WaitHumanOutcome = "rejected"
)

// CancelOutcome is the cancellation verdict.
type CancelOutcome string

const (
	CancelAccepted CancelOutcome = "accepted"
	CancelTerminal CancelOutcome = "already_terminal"
	CancelRejected CancelOutcome = "rejected"
)

// TaskAckOutcome is the terminal adoption verdict.
type TaskAckOutcome string

const (
	TaskAckAccepted TaskAckOutcome = "accepted"
	TaskAckDeduped  TaskAckOutcome = "deduped"
	TaskAckRejected TaskAckOutcome = "rejected"
)

// TaskReleaseOutcome is the ClosedClaims confirmation verdict.
type TaskReleaseOutcome string

const (
	TaskReleaseCleared      TaskReleaseOutcome = "cleared"
	TaskReleasePaused       TaskReleaseOutcome = "paused"
	TaskReleaseRequeued     TaskReleaseOutcome = "requeued"
	TaskReleaseWaitingHuman TaskReleaseOutcome = "waiting_human"
	TaskReleaseUnknown      TaskReleaseOutcome = "unknown"
	TaskReleaseRejected     TaskReleaseOutcome = "rejected"
)

// TaskSweepOutcome is the retry reminder verdict.
type TaskSweepOutcome string

const (
	TaskSweepApplied TaskSweepOutcome = "applied"
	TaskSweepIdle    TaskSweepOutcome = "skipped"
)

// TaskCtrl is the finite control projection. It keeps only the shape TLC can
// exhaust; the rich receipt, tombstone and release records stay in TaskDomain.
type TaskCtrl struct {
	Status                   string   `tla:"kind=Scalar, values={QUEUED,WAITING_DEPS,CLAIMING,LAUNCHING,RUNNING,WAITING_HUMAN,DECISION_ANSWERED,PAUSING,PAUSED,SUCCEEDED,FAILED,CANCELED}, desc=Closed task lifecycle" json:"status,omitempty"`
	DepsPending              bool     `tla:"kind=Scalar, desc=Whether the task is waiting for upstream dependencies" json:"deps_pending,omitempty"`
	Attempt                  uint64   `tla:"kind=Scalar, desc=Monotonic attempt generation" json:"attempt,omitempty"`
	LeaseHeld                bool     `tla:"kind=Scalar, desc=Whether the active attempt holds a lease" json:"lease_held,omitempty"`
	ClaimPending             bool     `tla:"kind=Scalar, desc=Whether a queued registry claim awaits a lease grant" json:"claim_pending,omitempty"`
	CheckpointSeq            uint64   `tla:"kind=Scalar, desc=Monotonic checkpoint sequence" json:"checkpoint_seq,omitempty"`
	ControlVersion           uint64   `tla:"kind=Scalar, desc=Applied upper-layer control version" json:"control_version,omitempty"`
	DecisionID               string   `tla:"kind=Scalar, values={none,d1}, desc=Pending human decision binding" json:"decision_id,omitempty"`
	DecisionPresent          bool     `tla:"kind=Scalar, desc=Whether a concrete decision binding is present" json:"decision_present,omitempty"`
	DecisionAnswered         bool     `tla:"kind=Scalar, desc=Whether the bound human decision has been answered" json:"decision_answered,omitempty"`
	TerminalStatus           string   `tla:"kind=Scalar, values={none,SUCCEEDED,FAILED,CANCELED}, desc=Durable terminal receipt status" json:"terminal_status,omitempty"`
	TerminalAcked            bool     `tla:"kind=Scalar, desc=Whether the terminal receipt was acknowledged" json:"terminal_acked,omitempty"`
	ArtifactPinned           bool     `tla:"kind=Scalar, desc=Whether the nib.terminal artifact pin is held" json:"artifact_pinned,omitempty"`
	PendingReleases          []string `tla:"kind=Set, elem=Leases, desc=Lease releases awaiting ClosedClaims confirmation" json:"pending_releases,omitempty"`
	RequeueAfterRelease      bool     `tla:"kind=Scalar, desc=Whether a dead-worker release requeues the task" json:"requeue_after_release,omitempty"`
	WaitForHumanAfterRelease bool     `tla:"kind=Scalar, desc=Whether a confirmed release parks the task in WAITING_HUMAN" json:"wait_for_human_after_release,omitempty"`
	RequeueOnWorkerLoss      bool     `tla:"kind=Scalar, desc=Whether a started attempt may be replayed after worker loss" json:"requeue_on_worker_loss,omitempty"`
	AttemptStarted           bool     `tla:"kind=Scalar, desc=Whether the current attempt started execution" json:"attempt_started,omitempty"`
	Ready                    bool     `tla:"kind=Scalar, desc=Whether the active running attempt reports ready" json:"ready,omitempty"`
}

// TaskDomain is the pure decision core owned by nib/actor/task/domain.
type TaskDomain interface {
	actorspec.Domain
	SubmitTask(req *tasktypes.SubmitTaskReq) SubmitOutcome
	Checkpoint(req *tasktypes.CheckpointReq) CheckpointOutcome
	StartExecution(req *tasktypes.StartExecutionReq) StartExecutionOutcome
	BindLease(req *tasktypes.BindLeaseReq) BindOutcome
	RecordPendingClaim(req *tasktypes.RecordPendingClaimReq) RecordPendingClaimOutcome
	ClearPendingClaim(req *tasktypes.ClearPendingClaimReq) ClearPendingClaimOutcome
	WorkerDead(req *tasktypes.WorkerDeadReq) WorkerDeadOutcome
	ReportReadiness(req *tasktypes.ReportReadinessReq) ReportReadinessOutcome
	CompleteTask(req *tasktypes.CompleteTaskReq) CompleteOutcome
	SubmitDecision(req *tasktypes.SubmitDecisionReq) DecisionOutcome
	ResumeTask(req *tasktypes.ResumeTaskReq) ResumeOutcome
	WaitForHuman(req *tasktypes.WaitForHumanReq) WaitHumanOutcome
	WaitHuman(req *tasktypes.WaitHumanReq) WaitHumanOutcome
	PauseTask(req *tasktypes.PauseTaskReq) PauseOutcome
	CancelTask(req *tasktypes.CancelTaskReq) CancelOutcome
	AckTaskTerminal(req *tasktypes.AckTaskTerminalReq) TaskAckOutcome
	ConfirmRelease(req *tasktypes.ConfirmReleaseReq) TaskReleaseOutcome
	RetryQueues(req *tasktypes.RetryQueuesReq) TaskSweepOutcome
	DependenciesSatisfied(req *tasktypes.DependenciesSatisfiedReq) DepsSatisfiedOutcome
	DependencyFailed(req *tasktypes.DependencyFailedReq) DepsFailedOutcome
	ProjectTask(req *tasktypes.GetTaskReq) *tasktypes.GetTaskResp
}

// OnSubmitTask creates a task or idempotently re-confirms it.
//
//sofa:rpc method=SubmitTask req=*tasktypes.SubmitTaskReq resp=*tasktypes.SubmitTaskResp
func OnSubmitTask(s *actorspec.Ctx, ctrl *TaskCtrl, dom TaskDomain, req *tasktypes.SubmitTaskReq) *tasktypes.SubmitTaskResp {
	outcome := actorspec.Eval[SubmitOutcome](dom.SubmitTask(req))
	switch outcome {
	case SubmitAccepted:
		ctrl.Status = "QUEUED"
		ctrl.DepsPending = false
		ctrl.Attempt = 0
		ctrl.LeaseHeld = false
		ctrl.ClaimPending = false
		ctrl.CheckpointSeq = 0
		ctrl.ControlVersion = 0
		ctrl.DecisionID = "none"
		ctrl.DecisionPresent = false
		ctrl.DecisionAnswered = false
		ctrl.TerminalStatus = "none"
		ctrl.TerminalAcked = false
		ctrl.ArtifactPinned = false
		ctrl.RequeueAfterRelease = false
		ctrl.WaitForHumanAfterRelease = false
		ctrl.RequeueOnWorkerLoss = true
		ctrl.AttemptStarted = false
		ctrl.Ready = false
		actorspec.SetDel(&ctrl.PendingReleases, "l1")
		actorspec.SetDel(&ctrl.PendingReleases, "l2")
	case SubmitAcceptedNoRequeue:
		ctrl.Status = "QUEUED"
		ctrl.DepsPending = false
		ctrl.Attempt = 0
		ctrl.LeaseHeld = false
		ctrl.ClaimPending = false
		ctrl.CheckpointSeq = 0
		ctrl.ControlVersion = 0
		ctrl.DecisionID = "none"
		ctrl.DecisionPresent = false
		ctrl.DecisionAnswered = false
		ctrl.TerminalStatus = "none"
		ctrl.TerminalAcked = false
		ctrl.ArtifactPinned = false
		ctrl.RequeueAfterRelease = false
		ctrl.WaitForHumanAfterRelease = false
		ctrl.RequeueOnWorkerLoss = false
		ctrl.AttemptStarted = false
		ctrl.Ready = false
		actorspec.SetDel(&ctrl.PendingReleases, "l1")
		actorspec.SetDel(&ctrl.PendingReleases, "l2")
	case SubmitAcceptedWaitingDeps:
		ctrl.Status = "WAITING_DEPS"
		ctrl.DepsPending = true
		ctrl.Attempt = 0
		ctrl.LeaseHeld = false
		ctrl.ClaimPending = false
		ctrl.CheckpointSeq = 0
		ctrl.ControlVersion = 0
		ctrl.DecisionID = "none"
		ctrl.DecisionPresent = false
		ctrl.DecisionAnswered = false
		ctrl.TerminalStatus = "none"
		ctrl.TerminalAcked = false
		ctrl.ArtifactPinned = false
		ctrl.RequeueAfterRelease = false
		ctrl.WaitForHumanAfterRelease = false
		ctrl.RequeueOnWorkerLoss = true
		ctrl.AttemptStarted = false
		ctrl.Ready = false
		actorspec.SetDel(&ctrl.PendingReleases, "l1")
		actorspec.SetDel(&ctrl.PendingReleases, "l2")
	case SubmitAcceptedWaitingDepsNoRequeue:
		ctrl.Status = "WAITING_DEPS"
		ctrl.DepsPending = true
		ctrl.Attempt = 0
		ctrl.LeaseHeld = false
		ctrl.ClaimPending = false
		ctrl.CheckpointSeq = 0
		ctrl.ControlVersion = 0
		ctrl.DecisionID = "none"
		ctrl.DecisionPresent = false
		ctrl.DecisionAnswered = false
		ctrl.TerminalStatus = "none"
		ctrl.TerminalAcked = false
		ctrl.ArtifactPinned = false
		ctrl.RequeueAfterRelease = false
		ctrl.WaitForHumanAfterRelease = false
		ctrl.RequeueOnWorkerLoss = false
		ctrl.AttemptStarted = false
		ctrl.Ready = false
		actorspec.SetDel(&ctrl.PendingReleases, "l1")
		actorspec.SetDel(&ctrl.PendingReleases, "l2")
	case SubmitDuplicate:
	case SubmitRejected:
	}
	return actorspec.DomainResp[*tasktypes.SubmitTaskResp]()
}

// OnCheckpoint commits one fenced checkpoint.
//
//sofa:rpc method=Checkpoint req=*tasktypes.CheckpointReq resp=*tasktypes.CheckpointResp
func OnCheckpoint(s *actorspec.Ctx, ctrl *TaskCtrl, dom TaskDomain, req *tasktypes.CheckpointReq) *tasktypes.CheckpointResp {
	outcome := actorspec.Eval[CheckpointOutcome](dom.Checkpoint(req))
	switch outcome {
	case CheckpointAccepted:
		if ctrl.TerminalStatus == "none" && ctrl.LeaseHeld && ctrl.Status != "PAUSING" && ctrl.Status != "PAUSED" &&
			ctrl.Status != "WAITING_HUMAN" && ctrl.Status != "DECISION_ANSWERED" && ctrl.Status != "WAITING_DEPS" {
			ctrl.Status = "RUNNING"
			ctrl.LeaseHeld = true
			ctrl.CheckpointSeq = ctrl.CheckpointSeq + 1
			ctrl.AttemptStarted = true
		}
	case CheckpointStale:
	case CheckpointRejected:
	}
	return actorspec.DomainResp[*tasktypes.CheckpointResp]()
}

// OnStartExecution promotes a bound lease to RUNNING as soon as the worker begins execution.
//
//sofa:rpc method=StartExecution req=*tasktypes.StartExecutionReq resp=*tasktypes.StartExecutionResp
func OnStartExecution(s *actorspec.Ctx, ctrl *TaskCtrl, dom TaskDomain, req *tasktypes.StartExecutionReq) *tasktypes.StartExecutionResp {
	outcome := actorspec.Eval[StartExecutionOutcome](dom.StartExecution(req))
	switch outcome {
	case StartExecutionAccepted:
		if ctrl.TerminalStatus == "none" && ctrl.LeaseHeld &&
			(ctrl.Status == "LAUNCHING" || ctrl.Status == "RUNNING") {
			ctrl.Status = "RUNNING"
			ctrl.LeaseHeld = true
			ctrl.AttemptStarted = true
		}
	case StartExecutionStale:
	case StartExecutionRejected:
	}
	return actorspec.DomainResp[*tasktypes.StartExecutionResp]()
}

// OnBindLease binds a registry-granted lease to the next attempt.
//
//sofa:rpc method=BindLease req=*tasktypes.BindLeaseReq resp=*tasktypes.BindLeaseResp
func OnBindLease(s *actorspec.Ctx, ctrl *TaskCtrl, dom TaskDomain, req *tasktypes.BindLeaseReq) *tasktypes.BindLeaseResp {
	outcome := actorspec.Eval[BindOutcome](dom.BindLease(req))
	switch outcome {
	case BindAccepted:
		if ctrl.TerminalStatus == "none" && (ctrl.Status == "QUEUED" || ctrl.Status == "LAUNCHING") {
			ctrl.Status = "LAUNCHING"
			ctrl.LeaseHeld = true
			ctrl.ClaimPending = false
			if ctrl.Attempt == 0 {
				ctrl.Attempt = 1
			}
			ctrl.RequeueAfterRelease = false
			ctrl.WaitForHumanAfterRelease = false
			ctrl.AttemptStarted = false
			ctrl.Ready = false
		}
	case BindDuplicate:
	case BindRejected:
	}
	return actorspec.DomainResp[*tasktypes.BindLeaseResp]()
}

// OnRecordPendingClaim records a queued registry claim key before any lease is
// granted so a later pause or cancel can release it.
//
//sofa:rpc method=RecordPendingClaim req=*tasktypes.RecordPendingClaimReq resp=*tasktypes.RecordPendingClaimResp
func OnRecordPendingClaim(s *actorspec.Ctx, ctrl *TaskCtrl, dom TaskDomain, req *tasktypes.RecordPendingClaimReq) *tasktypes.RecordPendingClaimResp {
	outcome := actorspec.Eval[RecordPendingClaimOutcome](dom.RecordPendingClaim(req))
	switch outcome {
	case RecordPendingClaimAccepted:
		if ctrl.TerminalStatus == "none" && !ctrl.LeaseHeld &&
			(ctrl.Status == "QUEUED" || ctrl.Status == "CLAIMING") {
			ctrl.ClaimPending = true
		}
	case RecordPendingClaimRejected:
	}
	return actorspec.DomainResp[*tasktypes.RecordPendingClaimResp]()
}

// OnClearPendingClaim drops a recorded pending claim key the dispatcher has
// definitively established was never admitted to the registry queue.
//
//sofa:rpc method=ClearPendingClaim req=*tasktypes.ClearPendingClaimReq resp=*tasktypes.ClearPendingClaimResp
func OnClearPendingClaim(s *actorspec.Ctx, ctrl *TaskCtrl, dom TaskDomain, req *tasktypes.ClearPendingClaimReq) *tasktypes.ClearPendingClaimResp {
	outcome := actorspec.Eval[ClearPendingClaimOutcome](dom.ClearPendingClaim(req))
	switch outcome {
	case ClearPendingClaimCleared:
		if ctrl.TerminalStatus == "none" && !ctrl.LeaseHeld &&
			(ctrl.Status == "QUEUED" || ctrl.Status == "CLAIMING") {
			ctrl.ClaimPending = false
		}
	case ClearPendingClaimRejected:
	}
	return actorspec.DomainResp[*tasktypes.ClearPendingClaimResp]()
}

// HandleWorkerDead requeues a task whose worker lease was declared DEAD.
//
//sofa:rpc method=OnWorkerDead req=*tasktypes.WorkerDeadReq resp=*tasktypes.WorkerDeadResp
func HandleWorkerDead(s *actorspec.Ctx, ctrl *TaskCtrl, dom TaskDomain, req *tasktypes.WorkerDeadReq) *tasktypes.WorkerDeadResp {
	outcome := actorspec.Eval[WorkerDeadOutcome](dom.WorkerDead(req))
	switch outcome {
	case WorkerDeadRequeued:
		if ctrl.TerminalStatus == "none" && ctrl.LeaseHeld &&
			(ctrl.RequeueOnWorkerLoss || ctrl.Status != "RUNNING") {
			ctrl.Status = "PAUSING"
			ctrl.LeaseHeld = false
			ctrl.ClaimPending = false
			ctrl.Attempt = ctrl.Attempt + 1
			actorspec.SetAdd(&ctrl.PendingReleases, "l1")
			ctrl.RequeueAfterRelease = true
			ctrl.WaitForHumanAfterRelease = false
			ctrl.Ready = false
			ctrl.DecisionID = "none"
			ctrl.DecisionPresent = false
			ctrl.DecisionAnswered = false
		}
	case WorkerDeadFailed:
		if ctrl.TerminalStatus == "none" && ctrl.LeaseHeld &&
			ctrl.Status == "RUNNING" && !ctrl.RequeueOnWorkerLoss {
			ctrl.Status = "FAILED"
			ctrl.TerminalStatus = "FAILED"
			ctrl.TerminalAcked = false
			ctrl.LeaseHeld = false
			ctrl.ClaimPending = false
			ctrl.Ready = false
			ctrl.AttemptStarted = false
			ctrl.ArtifactPinned = true
			ctrl.RequeueAfterRelease = false
			ctrl.WaitForHumanAfterRelease = false
			actorspec.SetAdd(&ctrl.PendingReleases, "l1")
		}
	case WorkerDeadIgnored:
	}
	return actorspec.DomainResp[*tasktypes.WorkerDeadResp]()
}

// OnReportReadiness records a fenced readiness update for the active attempt.
//
//sofa:rpc method=ReportReadiness req=*tasktypes.ReportReadinessReq resp=*tasktypes.ReportReadinessResp
func OnReportReadiness(s *actorspec.Ctx, ctrl *TaskCtrl, dom TaskDomain, req *tasktypes.ReportReadinessReq) *tasktypes.ReportReadinessResp {
	outcome := actorspec.Eval[ReportReadinessOutcome](dom.ReportReadiness(req))
	switch outcome {
	case ReportReadinessAccepted:
		if ctrl.Status == "RUNNING" && ctrl.LeaseHeld && ctrl.TerminalStatus == "none" {
			ctrl.Ready = req.Ready
		}
	case ReportReadinessStale:
	case ReportReadinessRejected:
	}
	return actorspec.DomainResp[*tasktypes.ReportReadinessResp]()
}

// OnCompleteTask settles one active attempt into a terminal receipt.
//
//sofa:rpc method=CompleteTask req=*tasktypes.CompleteTaskReq resp=*tasktypes.CompleteTaskResp
func OnCompleteTask(s *actorspec.Ctx, ctrl *TaskCtrl, dom TaskDomain, req *tasktypes.CompleteTaskReq) *tasktypes.CompleteTaskResp {
	outcome := actorspec.Eval[CompleteOutcome](dom.CompleteTask(req))
	switch outcome {
	case CompleteAccepted:
		if ctrl.TerminalStatus == "none" && ctrl.Status != "WAITING_DEPS" {
			ctrl.Status = "SUCCEEDED"
			ctrl.TerminalStatus = "SUCCEEDED"
			ctrl.TerminalAcked = false
			ctrl.ArtifactPinned = true
			ctrl.LeaseHeld = false
			ctrl.ClaimPending = false
			ctrl.Ready = false
			ctrl.AttemptStarted = false
			ctrl.RequeueAfterRelease = false
			ctrl.WaitForHumanAfterRelease = false
			actorspec.SetAdd(&ctrl.PendingReleases, "l1")
		}
	case CompleteDuplicate:
	case CompleteStale:
	case CompleteRejected:
	}
	return actorspec.DomainResp[*tasktypes.CompleteTaskResp]()
}

// OnSubmitDecision records a human answer without enqueueing the task.
//
//sofa:rpc method=SubmitDecision req=*tasktypes.SubmitDecisionReq resp=*tasktypes.SubmitDecisionResp
func OnSubmitDecision(s *actorspec.Ctx, ctrl *TaskCtrl, dom TaskDomain, req *tasktypes.SubmitDecisionReq) *tasktypes.SubmitDecisionResp {
	outcome := actorspec.Eval[DecisionOutcome](dom.SubmitDecision(req))
	switch outcome {
	case DecisionAccepted:
		if ctrl.TerminalStatus == "none" &&
			(ctrl.Status == "WAITING_HUMAN" ||
				(ctrl.Status == "PAUSING" && ctrl.WaitForHumanAfterRelease && !ctrl.DecisionAnswered)) {
			if ctrl.Status == "WAITING_HUMAN" {
				ctrl.Status = "DECISION_ANSWERED"
			}
			ctrl.DecisionID = req.DecisionID
			ctrl.DecisionPresent = true
			ctrl.DecisionAnswered = true
			ctrl.LeaseHeld = false
			ctrl.WaitForHumanAfterRelease = false
			ctrl.RequeueAfterRelease = false
			ctrl.Ready = false
			ctrl.AttemptStarted = false
		}
	case DecisionRejected:
	}
	return actorspec.DomainResp[*tasktypes.SubmitDecisionResp]()
}

// OnResumeTask applies the two-key recovery fence and re-queues the task.
//
//sofa:rpc method=ResumeTask req=*tasktypes.ResumeTaskReq resp=*tasktypes.ResumeTaskResp
func OnResumeTask(s *actorspec.Ctx, ctrl *TaskCtrl, dom TaskDomain, req *tasktypes.ResumeTaskReq) *tasktypes.ResumeTaskResp {
	outcome := actorspec.Eval[ResumeOutcome](dom.ResumeTask(req))
	switch outcome {
	case ResumeAccepted:
		if ctrl.TerminalStatus == "none" &&
			(ctrl.Status == "DECISION_ANSWERED" || ctrl.Status == "PAUSED" ||
				(ctrl.Status == "PAUSING" && ctrl.DecisionAnswered && ctrl.DecisionPresent) ||
				(ctrl.Status == "PAUSING" && !ctrl.WaitForHumanAfterRelease && !ctrl.DecisionAnswered)) &&
			(!(ctrl.Status == "DECISION_ANSWERED" || (ctrl.DecisionPresent && ctrl.DecisionAnswered)) || req.DecisionID == ctrl.DecisionID) { //nolint:staticcheck // QF1001: TLA+ guard keeps explicit negated disjunction for specgen lowering
			if ctrl.Status == "PAUSING" {
				ctrl.RequeueAfterRelease = true
			} else {
				ctrl.Status = "QUEUED"
				ctrl.RequeueAfterRelease = false
			}
			ctrl.Attempt = ctrl.Attempt + 1
			ctrl.ControlVersion = ctrl.ControlVersion + 1
			ctrl.DecisionID = "none"
			ctrl.DecisionPresent = false
			ctrl.DecisionAnswered = false
			ctrl.LeaseHeld = false
			ctrl.ClaimPending = false
			ctrl.WaitForHumanAfterRelease = false
			ctrl.Ready = false
			ctrl.AttemptStarted = false
		}
	case ResumeStale:
	case ResumeRejected:
	}
	return actorspec.DomainResp[*tasktypes.ResumeTaskResp]()
}

// OnWaitForHuman parks an active attempt for a human decision.
//
//sofa:rpc method=WaitForHuman req=*tasktypes.WaitForHumanReq resp=*tasktypes.WaitForHumanResp
func OnWaitForHuman(s *actorspec.Ctx, ctrl *TaskCtrl, dom TaskDomain, req *tasktypes.WaitForHumanReq) *tasktypes.WaitForHumanResp {
	outcome := actorspec.Eval[WaitHumanOutcome](dom.WaitForHuman(req))
	switch outcome {
	case WaitHumanAccepted:
		if ctrl.TerminalStatus == "none" && (ctrl.LeaseHeld || ctrl.ClaimPending) &&
			ctrl.Status != "PAUSING" && ctrl.Status != "WAITING_HUMAN" && ctrl.Status != "PAUSED" &&
			ctrl.Status != "WAITING_DEPS" {
			ctrl.Status = "PAUSING"
			actorspec.SetAdd(&ctrl.PendingReleases, "l1")
			ctrl.LeaseHeld = false
			ctrl.ClaimPending = false
			ctrl.WaitForHumanAfterRelease = true
			ctrl.RequeueAfterRelease = false
			ctrl.Ready = false
			ctrl.AttemptStarted = false
			ctrl.DecisionID = "none"
			ctrl.DecisionPresent = false
			ctrl.DecisionAnswered = false
		}
	case WaitHumanDuplicate:
	case WaitHumanRejected:
	}
	return actorspec.DomainResp[*tasktypes.WaitForHumanResp]()
}

// OnWaitHuman parks a task directly into WAITING_HUMAN bound to a decision id.
//
//sofa:rpc method=WaitHuman req=*tasktypes.WaitHumanReq resp=*tasktypes.WaitHumanResp
func OnWaitHuman(s *actorspec.Ctx, ctrl *TaskCtrl, dom TaskDomain, req *tasktypes.WaitHumanReq) *tasktypes.WaitHumanResp {
	outcome := actorspec.Eval[WaitHumanOutcome](dom.WaitHuman(req))
	switch outcome {
	case WaitHumanAccepted:
		if ctrl.TerminalStatus == "none" &&
			ctrl.Status != "PAUSED" && ctrl.Status != "DECISION_ANSWERED" &&
			ctrl.Status != "SUCCEEDED" && ctrl.Status != "FAILED" && ctrl.Status != "CANCELED" &&
			ctrl.Status != "WAITING_DEPS" &&
			(ctrl.Status != "PAUSING" || ctrl.WaitForHumanAfterRelease || ctrl.RequeueAfterRelease) &&
			(ctrl.Status != "WAITING_HUMAN" || !ctrl.DecisionPresent) {
			if ctrl.LeaseHeld || ctrl.ClaimPending || ctrl.Status == "PAUSING" {
				ctrl.Status = "PAUSING"
				actorspec.SetAdd(&ctrl.PendingReleases, "l1")
				ctrl.WaitForHumanAfterRelease = true
			} else {
				ctrl.Status = "WAITING_HUMAN"
				ctrl.WaitForHumanAfterRelease = false
			}
			ctrl.DecisionID = req.DecisionID
			ctrl.DecisionPresent = true
			ctrl.DecisionAnswered = false
			ctrl.LeaseHeld = false
			ctrl.ClaimPending = false
			ctrl.RequeueAfterRelease = false
			ctrl.Ready = false
			ctrl.AttemptStarted = false
		}
	case WaitHumanDuplicate:
	case WaitHumanRejected:
	}
	return actorspec.DomainResp[*tasktypes.WaitHumanResp]()
}

// OnPauseTask converges the task to zero leases.
//
//sofa:rpc method=PauseTask req=*tasktypes.PauseTaskReq resp=*tasktypes.PauseTaskResp
func OnPauseTask(s *actorspec.Ctx, ctrl *TaskCtrl, dom TaskDomain, req *tasktypes.PauseTaskReq) *tasktypes.PauseTaskResp {
	outcome := actorspec.Eval[PauseOutcome](dom.PauseTask(req))
	switch outcome {
	case PauseAccepted:
		if ctrl.TerminalStatus == "none" &&
			ctrl.Status != "PAUSED" && ctrl.Status != "DECISION_ANSWERED" &&
			ctrl.Status != "SUCCEEDED" && ctrl.Status != "FAILED" && ctrl.Status != "CANCELED" &&
			ctrl.Status != "WAITING_DEPS" &&
			!ctrl.DecisionAnswered {
			if ctrl.LeaseHeld || ctrl.ClaimPending {
				ctrl.Status = "PAUSING"
				actorspec.SetAdd(&ctrl.PendingReleases, "l1")
				ctrl.LeaseHeld = false
				ctrl.ClaimPending = false
			} else if ctrl.Status != "PAUSING" {
				ctrl.Status = "PAUSED"
				ctrl.ClaimPending = false
			}
			ctrl.RequeueAfterRelease = false
			ctrl.WaitForHumanAfterRelease = false
			ctrl.Ready = false
			ctrl.AttemptStarted = false
			ctrl.DecisionID = "none"
			ctrl.DecisionPresent = false
			ctrl.DecisionAnswered = false
		}
	case PausePaused:
		if (ctrl.Status == "PAUSING" || ctrl.Status == "PAUSED") && !ctrl.DecisionAnswered {
			ctrl.LeaseHeld = false
			ctrl.ClaimPending = false
			ctrl.RequeueAfterRelease = false
			ctrl.WaitForHumanAfterRelease = false
			ctrl.Ready = false
			ctrl.AttemptStarted = false
			ctrl.DecisionID = "none"
			ctrl.DecisionPresent = false
			ctrl.DecisionAnswered = false
			if actorspec.SetLen(ctrl.PendingReleases) == 0 {
				ctrl.Status = "PAUSED"
			}
		}
	case PauseRejected:
	}
	return actorspec.DomainResp[*tasktypes.PauseTaskResp]()
}

// OnCancelTask cancels an active task or intercepts a pre-submit one.
//
//sofa:rpc method=CancelTask req=*tasktypes.CancelTaskReq resp=*tasktypes.CancelTaskResp
func OnCancelTask(s *actorspec.Ctx, ctrl *TaskCtrl, dom TaskDomain, req *tasktypes.CancelTaskReq) *tasktypes.CancelTaskResp {
	outcome := actorspec.Eval[CancelOutcome](dom.CancelTask(req))
	switch outcome {
	case CancelAccepted:
		if ctrl.TerminalStatus == "none" {
			ctrl.Status = "CANCELED"
			ctrl.TerminalStatus = "CANCELED"
			ctrl.TerminalAcked = false
			ctrl.ArtifactPinned = true
			if ctrl.LeaseHeld || ctrl.ClaimPending {
				actorspec.SetAdd(&ctrl.PendingReleases, "l1")
			}
			ctrl.LeaseHeld = false
			ctrl.ClaimPending = false
			ctrl.RequeueAfterRelease = false
			ctrl.WaitForHumanAfterRelease = false
			ctrl.Ready = false
			ctrl.AttemptStarted = false
			ctrl.DecisionID = "none"
			ctrl.DecisionPresent = false
			ctrl.DecisionAnswered = false
			ctrl.DepsPending = false
		}
	case CancelTerminal:
	case CancelRejected:
	}
	return actorspec.DomainResp[*tasktypes.CancelTaskResp]()
}

// OnAckTaskTerminal adopts the terminal receipt and releases the pin.
//
//sofa:rpc method=AckTaskTerminal req=*tasktypes.AckTaskTerminalReq resp=*tasktypes.AckTaskTerminalResp
func OnAckTaskTerminal(s *actorspec.Ctx, ctrl *TaskCtrl, dom TaskDomain, req *tasktypes.AckTaskTerminalReq) *tasktypes.AckTaskTerminalResp {
	outcome := actorspec.Eval[TaskAckOutcome](dom.AckTaskTerminal(req))
	switch outcome {
	case TaskAckAccepted:
		if ctrl.TerminalStatus != "none" {
			ctrl.TerminalAcked = true
			ctrl.ArtifactPinned = false
			ctrl.Ready = false
		}
	case TaskAckDeduped:
		if ctrl.TerminalStatus != "none" {
			ctrl.TerminalAcked = true
			ctrl.ArtifactPinned = false
			ctrl.Ready = false
		}
	case TaskAckRejected:
	}
	return actorspec.DomainResp[*tasktypes.AckTaskTerminalResp]()
}

// OnConfirmRelease clears a release obligation only after ClosedClaims.
//
//sofa:rpc method=ConfirmRelease req=*tasktypes.ConfirmReleaseReq resp=*tasktypes.ConfirmReleaseResp
func OnConfirmRelease(s *actorspec.Ctx, ctrl *TaskCtrl, dom TaskDomain, req *tasktypes.ConfirmReleaseReq) *tasktypes.ConfirmReleaseResp {
	outcome := actorspec.Eval[TaskReleaseOutcome](dom.ConfirmRelease(req))
	switch outcome {
	case TaskReleaseCleared:
		if actorspec.SetLen(ctrl.PendingReleases) <= 1 {
			actorspec.SetDel(&ctrl.PendingReleases, "l1")
			if ctrl.Status == "PAUSING" {
				if ctrl.RequeueAfterRelease {
					ctrl.Status = "QUEUED"
					ctrl.DecisionID = "none"
					ctrl.DecisionPresent = false
					ctrl.DecisionAnswered = false
				} else if ctrl.DecisionAnswered {
					ctrl.Status = "DECISION_ANSWERED"
				} else if ctrl.WaitForHumanAfterRelease {
					ctrl.Status = "WAITING_HUMAN"
				} else {
					ctrl.Status = "PAUSED"
					ctrl.DecisionID = "none"
					ctrl.DecisionPresent = false
					ctrl.DecisionAnswered = false
				}
				ctrl.RequeueAfterRelease = false
				ctrl.WaitForHumanAfterRelease = false
				ctrl.LeaseHeld = false
				ctrl.ClaimPending = false
				ctrl.Ready = false
				ctrl.AttemptStarted = false
			}
		} else {
			actorspec.SetDel(&ctrl.PendingReleases, "l1")
		}
	case TaskReleaseWaitingHuman:
		s.BranchRequire(ctrl.Status == "PAUSING" && ctrl.WaitForHumanAfterRelease && !ctrl.DecisionAnswered && actorspec.SetLen(ctrl.PendingReleases) == 1 && actorspec.SetHas(ctrl.PendingReleases, "l1"))
		actorspec.SetDel(&ctrl.PendingReleases, "l1")
		if ctrl.Status == "PAUSING" {
			ctrl.Status = "WAITING_HUMAN"
		}
		ctrl.WaitForHumanAfterRelease = false
		ctrl.RequeueAfterRelease = false
		ctrl.DecisionAnswered = false
		ctrl.Ready = false
		ctrl.AttemptStarted = false
	case TaskReleasePaused:
		s.BranchRequire(ctrl.Status == "PAUSING" && !ctrl.RequeueAfterRelease && !ctrl.WaitForHumanAfterRelease && !ctrl.DecisionAnswered && actorspec.SetLen(ctrl.PendingReleases) == 1 && actorspec.SetHas(ctrl.PendingReleases, "l1"))
		actorspec.SetDel(&ctrl.PendingReleases, "l1")
		if ctrl.Status == "PAUSING" {
			ctrl.Status = "PAUSED"
		}
		ctrl.RequeueAfterRelease = false
		ctrl.WaitForHumanAfterRelease = false
		ctrl.DecisionID = "none"
		ctrl.DecisionPresent = false
		ctrl.DecisionAnswered = false
		ctrl.Ready = false
		ctrl.AttemptStarted = false
	case TaskReleaseRequeued:
		s.BranchRequire(ctrl.Status == "PAUSING" && ctrl.RequeueAfterRelease && !ctrl.WaitForHumanAfterRelease && !ctrl.DecisionAnswered && actorspec.SetLen(ctrl.PendingReleases) == 1 && actorspec.SetHas(ctrl.PendingReleases, "l1"))
		actorspec.SetDel(&ctrl.PendingReleases, "l1")
		ctrl.Status = "QUEUED"
		ctrl.RequeueAfterRelease = false
		ctrl.WaitForHumanAfterRelease = false
		ctrl.DecisionID = "none"
		ctrl.DecisionPresent = false
		ctrl.DecisionAnswered = false
		ctrl.Ready = false
		ctrl.AttemptStarted = false
	case TaskReleaseUnknown:
	case TaskReleaseRejected:
	}
	return actorspec.DomainResp[*tasktypes.ConfirmReleaseResp]()
}

// OnRetryQueues is the durable reminder-driven flush turn.
//
//sofa:rpc method=RetryQueues req=*tasktypes.RetryQueuesReq resp=*tasktypes.RetryQueuesResp reminder=task-pending-retry
func OnRetryQueues(s *actorspec.Ctx, ctrl *TaskCtrl, dom TaskDomain, req *tasktypes.RetryQueuesReq) *tasktypes.RetryQueuesResp {
	outcome := actorspec.Eval[TaskSweepOutcome](dom.RetryQueues(req))
	switch outcome {
	case TaskSweepApplied:
	case TaskSweepIdle:
	}
	return actorspec.DomainResp[*tasktypes.RetryQueuesResp]()
}

// OnDependenciesSatisfied releases a WAITING_DEPS task into the dispatch queue.
//
//sofa:rpc method=DependenciesSatisfied req=*tasktypes.DependenciesSatisfiedReq resp=*tasktypes.DependenciesSatisfiedResp
func OnDependenciesSatisfied(s *actorspec.Ctx, ctrl *TaskCtrl, dom TaskDomain, req *tasktypes.DependenciesSatisfiedReq) *tasktypes.DependenciesSatisfiedResp {
	outcome := actorspec.Eval[DepsSatisfiedOutcome](dom.DependenciesSatisfied(req))
	switch outcome {
	case DepsSatisfiedReleased:
		if ctrl.Status == "WAITING_DEPS" && ctrl.TerminalStatus == "none" {
			ctrl.Status = "QUEUED"
			ctrl.DepsPending = false
		}
	case DepsSatisfiedAlreadyPast:
	case DepsSatisfiedRejected:
	}
	return actorspec.DomainResp[*tasktypes.DependenciesSatisfiedResp]()
}

// OnDependencyFailed settles a WAITING_DEPS task from an upstream failure.
//
//sofa:rpc method=DependencyFailed req=*tasktypes.DependencyFailedReq resp=*tasktypes.DependencyFailedResp
func OnDependencyFailed(s *actorspec.Ctx, ctrl *TaskCtrl, dom TaskDomain, req *tasktypes.DependencyFailedReq) *tasktypes.DependencyFailedResp {
	outcome := actorspec.Eval[DepsFailedOutcome](dom.DependencyFailed(req))
	switch outcome {
	case DepsFailedCanceled:
		if ctrl.Status == "WAITING_DEPS" && ctrl.TerminalStatus == "none" {
			ctrl.Status = "CANCELED"
			ctrl.TerminalStatus = "CANCELED"
			ctrl.TerminalAcked = false
			ctrl.ArtifactPinned = true
			ctrl.LeaseHeld = false
			ctrl.ClaimPending = false
			ctrl.Ready = false
			ctrl.AttemptStarted = false
			ctrl.DepsPending = false
			ctrl.RequeueAfterRelease = false
			ctrl.WaitForHumanAfterRelease = false
			ctrl.DecisionID = "none"
			ctrl.DecisionPresent = false
			ctrl.DecisionAnswered = false
		}
	case DepsFailedFailed:
		if ctrl.Status == "WAITING_DEPS" && ctrl.TerminalStatus == "none" {
			ctrl.Status = "FAILED"
			ctrl.TerminalStatus = "FAILED"
			ctrl.TerminalAcked = false
			ctrl.ArtifactPinned = true
			ctrl.LeaseHeld = false
			ctrl.ClaimPending = false
			ctrl.Ready = false
			ctrl.AttemptStarted = false
			ctrl.DepsPending = false
			ctrl.RequeueAfterRelease = false
			ctrl.WaitForHumanAfterRelease = false
			ctrl.DecisionID = "none"
			ctrl.DecisionPresent = false
			ctrl.DecisionAnswered = false
		}
	case DepsFailedDuplicate:
	case DepsFailedRejected:
	}
	return actorspec.DomainResp[*tasktypes.DependencyFailedResp]()
}

// Query_GetTask projects the durable task snapshot.
//
//sofa:rpc method=GetTask req=*tasktypes.GetTaskReq resp=*tasktypes.GetTaskResp
func Query_GetTask(s *actorspec.Ctx, ctrl *TaskCtrl, dom TaskDomain, req *tasktypes.GetTaskReq) *tasktypes.GetTaskResp {
	return dom.ProjectTask(req)
}

// Inv_TerminalZeroLease asserts every terminal state holds zero leases.
func Inv_TerminalZeroLease(ctrl *TaskCtrl) bool {
	return actorspec.Implies(ctrl.TerminalStatus != "none", !ctrl.LeaseHeld)
}

// Inv_WaitingZeroLease asserts waiting and paused states hold zero leases.
func Inv_WaitingZeroLease(ctrl *TaskCtrl) bool {
	return actorspec.Implies(ctrl.Status == "WAITING_HUMAN" || ctrl.Status == "DECISION_ANSWERED" ||
		ctrl.Status == "PAUSED", !ctrl.LeaseHeld) &&
		actorspec.Implies(ctrl.Status == "WAITING_DEPS", !ctrl.LeaseHeld && !ctrl.ClaimPending &&
			actorspec.SetLen(ctrl.PendingReleases) == 0)
}

// Inv_WaitingDepsClean asserts the dependency-wait witness and zero-lease shape
// remain locked together across every transition.
func Inv_WaitingDepsClean(ctrl *TaskCtrl) bool {
	return ctrl.DepsPending == (ctrl.Status == "WAITING_DEPS") &&
		actorspec.Implies(ctrl.DepsPending, !ctrl.LeaseHeld && !ctrl.ClaimPending && !ctrl.Ready &&
			!ctrl.AttemptStarted && ctrl.Attempt == 0 && ctrl.CheckpointSeq == 0 &&
			ctrl.TerminalStatus == "none" && actorspec.SetLen(ctrl.PendingReleases) == 0)
}

// Inv_PinnedUntilAck asserts an unacknowledged terminal receipt keeps its pin.
func Inv_PinnedUntilAck(ctrl *TaskCtrl) bool {
	return actorspec.Implies(ctrl.TerminalStatus != "none" && !ctrl.TerminalAcked, ctrl.ArtifactPinned)
}

// Inv_PendingReleaseConverging asserts a release obligation is only retained by
// a convergence or terminal state.
func Inv_PendingReleaseConverging(ctrl *TaskCtrl) bool {
	return actorspec.Implies(actorspec.SetLen(ctrl.PendingReleases) > 0,
		ctrl.Status == "PAUSING" || ctrl.Status == "SUCCEEDED" || ctrl.Status == "FAILED" ||
			ctrl.Status == "CANCELED")
}

// Inv_PausingRequiresPendingRelease asserts a PAUSING task always retains a
// release obligation, so a queued pending claim cannot be dropped without a
// registry release.
func Inv_PausingRequiresPendingRelease(ctrl *TaskCtrl) bool {
	return actorspec.Implies(ctrl.Status == "PAUSING", actorspec.SetLen(ctrl.PendingReleases) > 0)
}

// Inv_PendingClaimBeforeLease asserts a tracked registry pending claim exists
// only before any lease is bound to the task.
func Inv_PendingClaimBeforeLease(ctrl *TaskCtrl) bool {
	return actorspec.Implies(ctrl.ClaimPending, !ctrl.LeaseHeld &&
		(ctrl.Status == "QUEUED" || ctrl.Status == "CLAIMING"))
}

// Inv_PausedNoUnansweredDecision asserts pausing an unanswered human wait
// clears its decision binding so a later resume can never require a stale id.
func Inv_PausedNoUnansweredDecision(ctrl *TaskCtrl) bool {
	return actorspec.Implies(ctrl.Status == "PAUSED" && !ctrl.DecisionAnswered,
		!ctrl.DecisionPresent && ctrl.DecisionID == "none")
}

// Inv_DecisionAnsweredRequiresID asserts an answered decision keeps a concrete
// decision binding (independent of the raw caller id, including "none").
func Inv_DecisionAnsweredRequiresID(ctrl *TaskCtrl) bool {
	return actorspec.Implies(ctrl.Status == "DECISION_ANSWERED", ctrl.DecisionPresent && ctrl.DecisionAnswered)
}

// Inv_ReadyOnlyWhileRunning asserts readiness is only ever set on the active
// RUNNING lease of a non-terminal task.
func Inv_ReadyOnlyWhileRunning(ctrl *TaskCtrl) bool {
	return actorspec.Implies(ctrl.Ready, ctrl.Status == "RUNNING" && ctrl.LeaseHeld && ctrl.TerminalStatus == "none")
}

// Inv_NonReplayableNeverRequeuesAfterStart asserts a non-replayable task that
// already started execution is never requeued through a release obligation.
func Inv_NonReplayableNeverRequeuesAfterStart(ctrl *TaskCtrl) bool {
	return actorspec.Implies(!ctrl.RequeueOnWorkerLoss && ctrl.RequeueAfterRelease, !ctrl.AttemptStarted)
}
