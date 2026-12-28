// Package actors holds the model-driven actor specifications consumed by
// `sofa-spec-gen`. This file is TLA-only: RunDispatchLiveness locks the
// RunActor ready-node dispatch and reminder self-healing sweep for Issue #191.
package actors

import (
	"time"

	"github.com/lonegunmanb/sofa/nib/actorspec"
)

//sofa:actor name=RunDispatchLiveness type=RunDispatchLivenessActor package=rundispatchliveness domain_type=RunDispatchLivenessDomain constructor=manual

// RunDispatchLivenessCtrl is the finite control projection of the RunActor
// ready-node dispatch liveness model. The DAG is upstream -> ready, where a
// PENDING ready node becomes dispatchable once its upstream has SUCCEEDED.
type RunDispatchLivenessCtrl struct {
	RunStatus      string `tla:"kind=Scalar, values={RUNNING,PAUSING,PAUSED,SUCCEEDED,FAILED}, desc=Run lifecycle status"`
	GlobalPaused   bool   `tla:"kind=Scalar, desc=Durable global pause gate blocking dispatch"`
	UpstreamStatus string `tla:"kind=Scalar, values={PENDING,SUCCEEDED}, desc=Upstream DAG dependency status"`
	ReadyStatus    string `tla:"kind=Scalar, values={PENDING,RUNNING,SUCCEEDED}, desc=Ready node lifecycle status"`
	ReminderArmed  bool   `tla:"kind=Scalar, desc=Reconcile reminder is armed for the active run"`
}

// LivenessDropInitialDispatchRequest models StartRun losing the ready-node dispatch
// after its upstream has completed but before task admission.
type LivenessDropInitialDispatchRequest struct{}

// LivenessDropInitialDispatchResponse is an empty ack.
type LivenessDropInitialDispatchResponse struct{}

// LivenessReconcileRequest is the internal reconciler wake.
type LivenessReconcileRequest struct{}

// LivenessReconcileResponse is an empty ack.
type LivenessReconcileResponse struct{}

// LivenessPauseRunRequest asks the run to enter PAUSING.
type LivenessPauseRunRequest struct{}

// LivenessPauseRunResponse is an empty ack.
type LivenessPauseRunResponse struct{}

// LivenessSettlePauseRequest settles PAUSING into PAUSED.
type LivenessSettlePauseRequest struct{}

// LivenessSettlePauseResponse is an empty ack.
type LivenessSettlePauseResponse struct{}

// LivenessResumeRunRequest resumes a manually paused run.
type LivenessResumeRunRequest struct{}

// LivenessResumeRunResponse is an empty ack.
type LivenessResumeRunResponse struct{}

// LivenessGlobalPauseRequest enables the durable global pause gate.
type LivenessGlobalPauseRequest struct{}

// LivenessGlobalPauseResponse is an empty ack.
type LivenessGlobalPauseResponse struct{}

// LivenessSystemResumeRequest releases the durable global pause gate.
type LivenessSystemResumeRequest struct{}

// LivenessSystemResumeResponse is an empty ack.
type LivenessSystemResumeResponse struct{}

// LivenessSiblingFailRequest reports a sibling node failure that makes the run terminal.
type LivenessSiblingFailRequest struct{}

// LivenessSiblingFailResponse is an empty ack.
type LivenessSiblingFailResponse struct{}

// RunDispatchLivenessDomain is the pure decision interface of this TLA-only
// model; every transition is specified directly in the control projection.
type RunDispatchLivenessDomain interface {
	actorspec.Domain
}

// OnDropInitialDispatch models StartRun completing the upstream dependency while
// dropping the ready node's initial dispatch before admission. The run remains
// RUNNING with the ready node PENDING and the reconcile reminder armed, so only
// a later reconciler wake can move the node out of PENDING.
//
//sofa:rpc method=DropInitialDispatch req=LivenessDropInitialDispatchRequest resp=*LivenessDropInitialDispatchResponse
func OnLivenessDropInitialDispatch(s *actorspec.Ctx, ctrl *RunDispatchLivenessCtrl, dom RunDispatchLivenessDomain, req LivenessDropInitialDispatchRequest) *LivenessDropInitialDispatchResponse {
	s.Require(ctrl.RunStatus == "RUNNING")
	s.Require(ctrl.GlobalPaused == false)
	s.Require(ctrl.UpstreamStatus == "PENDING")
	s.Require(ctrl.ReadyStatus == "PENDING")
	s.Require(ctrl.ReminderArmed == false)
	ctrl.UpstreamStatus = "SUCCEEDED"
	ctrl.ReminderArmed = true
	s.ScheduleReminder("run-reconcile", time.Minute, 0)
	return &LivenessDropInitialDispatchResponse{}
}

// OnReconcile is the weakly-fair self-healing sweep. It dispatches a ready
// PENDING node only while the run is eligible, and a repeated tick cannot
// re-dispatch an already-admitted node because ReadyStatus is no longer PENDING.
//
//sofa:rpc method=Reconcile req=LivenessReconcileRequest resp=*LivenessReconcileResponse reminder=run-reconcile
func OnLivenessReconcile(s *actorspec.Ctx, ctrl *RunDispatchLivenessCtrl, dom RunDispatchLivenessDomain, req LivenessReconcileRequest) *LivenessReconcileResponse {
	s.Require(ctrl.RunStatus == "RUNNING")
	s.Require(ctrl.GlobalPaused == false)
	s.Require(ctrl.UpstreamStatus == "SUCCEEDED")
	s.Require(ctrl.ReadyStatus == "PENDING")
	s.Require(ctrl.ReminderArmed == true)
	ctrl.ReadyStatus = "RUNNING"
	s.ScheduleReminder("run-reconcile", time.Minute, 0)
	return &LivenessReconcileResponse{}
}

// OnPauseRun moves an eligible running run into PAUSING without dispatching.
//
//sofa:rpc method=PauseRun req=LivenessPauseRunRequest resp=*LivenessPauseRunResponse
func OnLivenessPauseRun(s *actorspec.Ctx, ctrl *RunDispatchLivenessCtrl, dom RunDispatchLivenessDomain, req LivenessPauseRunRequest) *LivenessPauseRunResponse {
	s.Require(ctrl.RunStatus == "RUNNING")
	s.Require(ctrl.GlobalPaused == false)
	s.Require(ctrl.ReadyStatus == "PENDING")
	ctrl.RunStatus = "PAUSING"
	return &LivenessPauseRunResponse{}
}

// OnSettlePause settles a cooperative pause into PAUSED.
//
//sofa:rpc method=SettlePause req=LivenessSettlePauseRequest resp=*LivenessSettlePauseResponse
func OnLivenessSettlePause(s *actorspec.Ctx, ctrl *RunDispatchLivenessCtrl, dom RunDispatchLivenessDomain, req LivenessSettlePauseRequest) *LivenessSettlePauseResponse {
	s.Require(ctrl.RunStatus == "PAUSING")
	ctrl.RunStatus = "PAUSED"
	return &LivenessSettlePauseResponse{}
}

// OnResumeRun resumes a paused run and re-arms its reconcile reminder.
//
//sofa:rpc method=ResumeRun req=LivenessResumeRunRequest resp=*LivenessResumeRunResponse
func OnLivenessResumeRun(s *actorspec.Ctx, ctrl *RunDispatchLivenessCtrl, dom RunDispatchLivenessDomain, req LivenessResumeRunRequest) *LivenessResumeRunResponse {
	s.Require(ctrl.RunStatus == "PAUSED")
	s.Require(ctrl.GlobalPaused == false)
	ctrl.RunStatus = "RUNNING"
	ctrl.ReminderArmed = true
	s.ScheduleReminder("run-reconcile", time.Minute, 0)
	return &LivenessResumeRunResponse{}
}

// OnGlobalPause freezes scheduling across the run.
//
//sofa:rpc method=GlobalPause req=LivenessGlobalPauseRequest resp=*LivenessGlobalPauseResponse
func OnLivenessGlobalPause(s *actorspec.Ctx, ctrl *RunDispatchLivenessCtrl, dom RunDispatchLivenessDomain, req LivenessGlobalPauseRequest) *LivenessGlobalPauseResponse {
	s.Require(ctrl.RunStatus == "RUNNING")
	s.Require(ctrl.GlobalPaused == false)
	s.Require(ctrl.ReadyStatus == "PENDING")
	ctrl.RunStatus = "PAUSED"
	ctrl.GlobalPaused = true
	return &LivenessGlobalPauseResponse{}
}

// OnSystemResume releases the durable global pause gate and re-arms reconcile.
//
//sofa:rpc method=SystemResume req=LivenessSystemResumeRequest resp=*LivenessSystemResumeResponse
func OnLivenessSystemResume(s *actorspec.Ctx, ctrl *RunDispatchLivenessCtrl, dom RunDispatchLivenessDomain, req LivenessSystemResumeRequest) *LivenessSystemResumeResponse {
	s.Require(ctrl.RunStatus == "PAUSED")
	s.Require(ctrl.GlobalPaused == true)
	ctrl.RunStatus = "RUNNING"
	ctrl.GlobalPaused = false
	ctrl.ReminderArmed = true
	s.ScheduleReminder("run-reconcile", time.Minute, 0)
	return &LivenessSystemResumeResponse{}
}

// OnSiblingFail marks the run terminal while the ready node stays PENDING.
//
//sofa:rpc method=SiblingFail req=LivenessSiblingFailRequest resp=*LivenessSiblingFailResponse
func OnLivenessSiblingFail(s *actorspec.Ctx, ctrl *RunDispatchLivenessCtrl, dom RunDispatchLivenessDomain, req LivenessSiblingFailRequest) *LivenessSiblingFailResponse {
	s.Require(ctrl.RunStatus == "RUNNING")
	s.Require(ctrl.ReadyStatus == "PENDING")
	ctrl.RunStatus = "FAILED"
	return &LivenessSiblingFailResponse{}
}

//sofa:invariant
func Inv_DispatchOnlyWhileRunning(ctrl *RunDispatchLivenessCtrl) bool {
	return actorspec.Implies(
		ctrl.ReadyStatus == "RUNNING",
		ctrl.RunStatus == "RUNNING" && ctrl.GlobalPaused == false,
	)
}

//sofa:invariant
func Inv_ReadyNodeHasReconcileReminder(ctrl *RunDispatchLivenessCtrl) bool {
	return actorspec.Implies(
		ctrl.RunStatus == "RUNNING" &&
			ctrl.GlobalPaused == false &&
			ctrl.UpstreamStatus == "SUCCEEDED" &&
			ctrl.ReadyStatus == "PENDING",
		ctrl.ReminderArmed,
	)
}

//sofa:liveness
func Live_ReadyNodeDispatch(ctrl *RunDispatchLivenessCtrl) bool {
	// Ready-Node Dispatch Liveness: if an eligible RUNNING run persistently has
	// a PENDING node whose upstream dependency is SUCCEEDED, the weakly-fair
	// reconciler reminder sweep must eventually move the node off PENDING.
	return actorspec.Always(actorspec.Implies(
		actorspec.Always(
			ctrl.RunStatus == "RUNNING" &&
				ctrl.GlobalPaused == false &&
				ctrl.UpstreamStatus == "SUCCEEDED" &&
				ctrl.ReadyStatus == "PENDING",
		),
		actorspec.Eventually(ctrl.ReadyStatus != "PENDING"),
	))
}
