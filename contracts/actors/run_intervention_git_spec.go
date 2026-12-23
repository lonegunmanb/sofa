// Package actors holds the model-driven actor specifications consumed by
// `sofa-spec-gen`. This file is TLA-only: RunInterventionGit models the
// RunActor manual intervention actions (ResumeFailed, ForceSucceed, Rerun)
// interacting with async Git promotion, covering Issue #157 and Issue #158.
package actors

import (
	"time"

	"github.com/lonegunmanb/sofa/nib/actorspec"
)

//sofa:actor name=RunInterventionGit type=RunInterventionGitActor package=runinterventiongit domain_type=RunInterventionGitDomain constructor=manual
//tla:model_set Nodes = {w1, w2, w3}
//tla:bound MaxNodeGen = 2
//tla:bound MaxResumeGen = 1
//tla:bound MaxNodeInputGen = 1
//tla:bound MaxEpoch = 5

// RunInterventionGitCtrl is the finite control projection of the RunActor
// manual intervention x async Git promotion model. Nodes form the DAG
// w1 -> w2 with unrelated sibling w3.
type RunInterventionGitCtrl struct {
	RunStatus                    string            `tla:"kind=Scalar, values={RUNNING,FAILED,PAUSED}, desc=Run lifecycle status"`
	GlobalPaused                 bool              `tla:"kind=Scalar, desc=Global pause flag blocking manual revival"`
	PauseUsed                    bool              `tla:"kind=Scalar, desc=Bounded one-shot global pause cycle marker"`
	NodeStatus                   map[string]string `tla:"kind=Map, elem=Nodes, values={PENDING,QUEUED_SLOT,RUNNING,SUCCEEDED,FAILED,PROMOTING}, desc=Node lifecycle status"`
	NodeGen                      map[string]uint64 `tla:"kind=Map, elem=Nodes, desc=Fenced node generation"`
	ForceAccepted                map[string]bool   `tla:"kind=Map, elem=Nodes, desc=Force-succeed acceptance flag"`
	ForceAttempted               map[string]bool   `tla:"kind=Map, elem=Nodes, desc=One-shot bounded force promotion attempt marker"`
	PendingGitOp                 map[string]string `tla:"kind=Map, elem=Nodes, values={NONE,PROMOTE_IN_FLIGHT}, desc=Async Git promotion operation"`
	GitConfirmed                 map[string]bool   `tla:"kind=Map, elem=Nodes, desc=Positive Git promotion confirmation marker"`
	ResumeState                  map[string]string `tla:"kind=Map, elem=Nodes, values={IDLE,PENDING,DISPATCHED,CANCELLED}, desc=Accepted resume obligation sticky dispatch witness or genuine supersession cancellation"`
	ResumeGen                    map[string]uint64 `tla:"kind=Map, elem=Nodes, desc=Generation accepted by ResumeFailed"`
	NodeInputGen                 map[string]uint64 `tla:"kind=Map, elem=Nodes, desc=Upstream input generation consumed by node work"`
	DispatchSincePromotion       bool              `tla:"kind=Scalar, desc=Fresh unrelated dispatch marker reset by force acceptance and run failure"`
	PromotionAcceptedWhilePaused bool              `tla:"kind=Scalar, desc=Fresh force acceptance observed under global pause"`
	ParkedConfirmation           bool              `tla:"kind=Scalar, desc=Git confirmation received while globally paused"`
}

// ResumeFailedRequest asks to resume a failed node from its checkpoint.
type ResumeFailedRequest struct {
	Node string
}

// ResumeFailedResponse is an empty ack.
type ResumeFailedResponse struct{}

// ForceSucceedRequest asks to force-succeed a failed node via async Git promotion.
type ForceSucceedRequest struct {
	Node string
}

// ForceSucceedResponse is an empty ack.
type ForceSucceedResponse struct{}

// RerunRequest asks to rerun a node with a fresh generation.
type RerunRequest struct {
	Node string
}

// RerunResponse is an empty ack.
type RerunResponse struct{}

// InterventionGlobalPauseRequest enables the global pause gate.
type InterventionGlobalPauseRequest struct{}

// InterventionGlobalPauseResponse is an empty ack.
type InterventionGlobalPauseResponse struct{}

// KickRequest asks the internal loop to seed the reconcile reminder.
type KickRequest struct{}

// KickResponse is an empty ack.
type KickResponse struct{}

// InterventionReconcileResponse is an empty ack.
type InterventionReconcileResponse struct{}

// GitPromotionCallbackResponse is an empty ack.
type GitPromotionCallbackResponse struct{}

// SystemResumeRequest releases the durable global pause gate.
type SystemResumeRequest struct{}

// SystemResumeResponse is an empty ack.
type SystemResumeResponse struct{}

// NodeFailRequest reports a running node failure.
type NodeFailRequest struct {
	Node string
}

// NodeFailResponse is an empty ack.
type NodeFailResponse struct{}

// RunInterventionGitDomain is the pure decision interface of this TLA-only
// model; every transition is specified directly in the control projection.
type RunInterventionGitDomain interface {
	actorspec.Domain
}

// OnKick seeds the internal reconcile reminder.
//
//sofa:rpc method=Kick req=KickRequest resp=*KickResponse
func OnKick(s *actorspec.Ctx, ctrl *RunInterventionGitCtrl, dom RunInterventionGitDomain, req KickRequest) *KickResponse {
	s.ScheduleReminder("run-reconcile", time.Minute, 0)
	s.ScheduleReminder("run-reconcile", time.Minute, 1)
	s.ScheduleReminder("run-reconcile", time.Minute, 2)
	return &KickResponse{}
}

// OnInterventionReconcile dispatches one ready PENDING node. Both fresh work
// and an already-accepted resume obligation require an eligible RUNNING run;
// a sibling failure that makes the run terminal retains the pending resume
// generation until an explicit recovery makes the run RUNNING again. Every
// dispatch records the post-acceptance dispatch witness. It is the internal
// dispatch transition and carries weak fairness.
//
//sofa:rpc method=Reconcile req=ReminderRequest resp=*InterventionReconcileResponse reminder=run-reconcile
func OnInterventionReconcile(s *actorspec.Ctx, ctrl *RunInterventionGitCtrl, dom RunInterventionGitDomain, req ReminderRequest) *InterventionReconcileResponse {
	switch req.Epoch {
	case 0:
		s.BranchRequire(req.Epoch == 0 && ctrl.NodeStatus["w1"] == "PENDING")
		if ctrl.ResumeState["w1"] == "PENDING" && ctrl.ResumeGen["w1"] == ctrl.NodeGen["w1"] && ctrl.NodeGen["w1"] > 0 && ctrl.RunStatus == "RUNNING" && ctrl.GlobalPaused == false {
			actorspec.MapSet(&ctrl.NodeStatus, "w1", "RUNNING")
			actorspec.MapSet(&ctrl.GitConfirmed, "w1", false)
			actorspec.MapSet(&ctrl.ResumeState, "w1", "DISPATCHED")
			ctrl.DispatchSincePromotion = true
		} else if ctrl.RunStatus == "RUNNING" && ctrl.GlobalPaused == false {
			actorspec.MapSet(&ctrl.NodeStatus, "w1", "RUNNING")
			actorspec.MapSet(&ctrl.GitConfirmed, "w1", false)
			ctrl.DispatchSincePromotion = true
		}
	case 1:
		s.BranchRequire(req.Epoch == 1 && ctrl.NodeStatus["w2"] == "PENDING" && ctrl.NodeStatus["w1"] == "SUCCEEDED")
		if ctrl.ResumeState["w2"] == "PENDING" && ctrl.ResumeGen["w2"] == ctrl.NodeGen["w2"] && ctrl.NodeGen["w2"] > 0 && ctrl.RunStatus == "RUNNING" && ctrl.GlobalPaused == false {
			actorspec.MapSet(&ctrl.NodeStatus, "w2", "RUNNING")
			actorspec.MapSet(&ctrl.GitConfirmed, "w2", false)
			actorspec.MapSet(&ctrl.NodeInputGen, "w2", ctrl.NodeGen["w1"])
			actorspec.MapSet(&ctrl.ResumeState, "w2", "DISPATCHED")
			ctrl.DispatchSincePromotion = true
		} else if ctrl.RunStatus == "RUNNING" && ctrl.GlobalPaused == false {
			actorspec.MapSet(&ctrl.NodeStatus, "w2", "RUNNING")
			actorspec.MapSet(&ctrl.GitConfirmed, "w2", false)
			actorspec.MapSet(&ctrl.NodeInputGen, "w2", ctrl.NodeGen["w1"])
			ctrl.DispatchSincePromotion = true
		}
	case 2:
		s.BranchRequire(req.Epoch == 2 && ctrl.NodeStatus["w3"] == "PENDING")
		if ctrl.ResumeState["w3"] == "PENDING" && ctrl.ResumeGen["w3"] == ctrl.NodeGen["w3"] && ctrl.NodeGen["w3"] > 0 && ctrl.RunStatus == "RUNNING" && ctrl.GlobalPaused == false {
			actorspec.MapSet(&ctrl.NodeStatus, "w3", "RUNNING")
			actorspec.MapSet(&ctrl.GitConfirmed, "w3", false)
			actorspec.MapSet(&ctrl.ResumeState, "w3", "DISPATCHED")
			ctrl.DispatchSincePromotion = true
		} else if ctrl.RunStatus == "RUNNING" && ctrl.GlobalPaused == false {
			actorspec.MapSet(&ctrl.NodeStatus, "w3", "RUNNING")
			actorspec.MapSet(&ctrl.GitConfirmed, "w3", false)
			ctrl.DispatchSincePromotion = true
		}
	}
	s.ScheduleReminder("run-reconcile", time.Minute, 0)
	s.ScheduleReminder("run-reconcile", time.Minute, 1)
	s.ScheduleReminder("run-reconcile", time.Minute, 2)
	return &InterventionReconcileResponse{}
}

// OnNodeFail reports a running node failure and fails the owning run. It never
// clears an outstanding resume obligation.
//
//sofa:rpc method=NodeFail req=NodeFailRequest resp=*NodeFailResponse
func OnNodeFail(s *actorspec.Ctx, ctrl *RunInterventionGitCtrl, dom RunInterventionGitDomain, req NodeFailRequest) *NodeFailResponse {
	s.Require(ctrl.NodeStatus[req.Node] == "RUNNING")
	actorspec.MapSet(&ctrl.NodeStatus, req.Node, "FAILED")
	actorspec.MapSet(&ctrl.GitConfirmed, req.Node, false)
	ctrl.RunStatus = "FAILED"
	ctrl.DispatchSincePromotion = false
	return &NodeFailResponse{}
}

// OnResumeFailed accepts a failed node resume, moving it to PENDING with a new
// fenced generation for the internal reconcile loop to dispatch.
//
//sofa:rpc method=ResumeFailed req=ResumeFailedRequest resp=*ResumeFailedResponse
func OnResumeFailed(s *actorspec.Ctx, ctrl *RunInterventionGitCtrl, dom RunInterventionGitDomain, req ResumeFailedRequest) *ResumeFailedResponse {
	s.Require(ctrl.RunStatus == "FAILED")
	s.Require(ctrl.GlobalPaused == false)
	s.Require(ctrl.NodeStatus[req.Node] == "FAILED")
	s.Require(ctrl.PendingGitOp[req.Node] == "NONE")
	s.Require(ctrl.NodeStatus["w1"] != "PROMOTING" && ctrl.NodeStatus["w2"] != "PROMOTING" && ctrl.NodeStatus["w3"] != "PROMOTING")
	s.Require(ctrl.NodeGen[req.Node] == 0)
	actorspec.MapSet(&ctrl.NodeStatus, req.Node, "PENDING")
	actorspec.MapSet(&ctrl.GitConfirmed, req.Node, false)
	actorspec.MapSet(&ctrl.ResumeState, req.Node, "PENDING")
	actorspec.MapSet(&ctrl.ResumeGen, req.Node, ctrl.NodeGen[req.Node]+1)
	actorspec.MapSet(&ctrl.NodeGen, req.Node, ctrl.NodeGen[req.Node]+1)
	actorspec.MapSet(&ctrl.ForceAccepted, req.Node, false)
	actorspec.MapSet(&ctrl.ForceAttempted, req.Node, false)
	ctrl.RunStatus = "RUNNING"
	ctrl.DispatchSincePromotion = false
	s.ScheduleReminder("run-reconcile", time.Minute, 0)
	s.ScheduleReminder("run-reconcile", time.Minute, 1)
	s.ScheduleReminder("run-reconcile", time.Minute, 2)
	return &ResumeFailedResponse{}
}

// OnForceSucceed accepts force-succeed for a failed node and starts async Git
// promotion. Sibling execution state is intentionally not checked; the only
// restriction is that terminal Reconcile refuses fresh unrelated dispatch while
// the failed run awaits promotion.
//
//sofa:rpc method=ForceSucceed req=ForceSucceedRequest resp=*ForceSucceedResponse
func OnForceSucceed(s *actorspec.Ctx, ctrl *RunInterventionGitCtrl, dom RunInterventionGitDomain, req ForceSucceedRequest) *ForceSucceedResponse {
	s.Require(ctrl.RunStatus == "FAILED")
	s.Require(ctrl.GlobalPaused == false)
	s.Require(ctrl.NodeStatus[req.Node] == "FAILED")
	s.Require(ctrl.PendingGitOp[req.Node] == "NONE")
	s.Require(ctrl.ForceAttempted[req.Node] == false)
	actorspec.MapSet(&ctrl.NodeStatus, req.Node, "PROMOTING")
	actorspec.MapSet(&ctrl.PendingGitOp, req.Node, "PROMOTE_IN_FLIGHT")
	actorspec.MapSet(&ctrl.ForceAccepted, req.Node, true)
	actorspec.MapSet(&ctrl.ForceAttempted, req.Node, true)
	actorspec.MapSet(&ctrl.GitConfirmed, req.Node, false)
	ctrl.DispatchSincePromotion = false
	ctrl.PromotionAcceptedWhilePaused = ctrl.GlobalPaused
	s.ScheduleReminder("run-reconcile", time.Minute, 0)
	s.ScheduleReminder("run-reconcile", time.Minute, 1)
	s.ScheduleReminder("run-reconcile", time.Minute, 2)
	s.ScheduleReminder("git-promotion-callback", time.Minute, 0)
	s.ScheduleReminder("git-promotion-callback", time.Minute, 1)
	s.ScheduleReminder("git-promotion-callback", time.Minute, 2)
	s.ScheduleReminder("git-promotion-callback", time.Minute, 3)
	s.ScheduleReminder("git-promotion-callback", time.Minute, 4)
	s.ScheduleReminder("git-promotion-callback", time.Minute, 5)
	return &ForceSucceedResponse{}
}

// OnGitPromotionCallback settles an in-flight Git promotion with OK or ERR.
// A confirmation arriving under global pause is parked without reviving the run.
//
//sofa:rpc method=GitPromotionCallback req=ReminderRequest resp=*GitPromotionCallbackResponse reminder=git-promotion-callback
func OnGitPromotionCallback(s *actorspec.Ctx, ctrl *RunInterventionGitCtrl, dom RunInterventionGitDomain, req ReminderRequest) *GitPromotionCallbackResponse {
	switch req.Epoch {
	case 0:
		s.BranchRequire(req.Epoch == 0 && ctrl.NodeStatus["w1"] == "PROMOTING" && ctrl.PendingGitOp["w1"] == "PROMOTE_IN_FLIGHT")
		actorspec.MapSet(&ctrl.NodeStatus, "w1", "SUCCEEDED")
		actorspec.MapSet(&ctrl.PendingGitOp, "w1", "NONE")
		actorspec.MapSet(&ctrl.GitConfirmed, "w1", true)
		if ctrl.GlobalPaused == false {
			ctrl.RunStatus = "RUNNING"
			ctrl.ParkedConfirmation = false
		} else {
			ctrl.ParkedConfirmation = true
		}
	case 1:
		s.BranchRequire(req.Epoch == 1 && ctrl.NodeStatus["w1"] == "PROMOTING" && ctrl.PendingGitOp["w1"] == "PROMOTE_IN_FLIGHT")
		actorspec.MapSet(&ctrl.NodeStatus, "w1", "FAILED")
		actorspec.MapSet(&ctrl.PendingGitOp, "w1", "NONE")
		actorspec.MapSet(&ctrl.ForceAccepted, "w1", false)
		actorspec.MapSet(&ctrl.GitConfirmed, "w1", false)
	case 2:
		s.BranchRequire(req.Epoch == 2 && ctrl.NodeStatus["w2"] == "PROMOTING" && ctrl.PendingGitOp["w2"] == "PROMOTE_IN_FLIGHT")
		actorspec.MapSet(&ctrl.NodeStatus, "w2", "SUCCEEDED")
		actorspec.MapSet(&ctrl.PendingGitOp, "w2", "NONE")
		actorspec.MapSet(&ctrl.GitConfirmed, "w2", true)
		if ctrl.GlobalPaused == false {
			ctrl.RunStatus = "RUNNING"
			ctrl.ParkedConfirmation = false
		} else {
			ctrl.ParkedConfirmation = true
		}
	case 3:
		s.BranchRequire(req.Epoch == 3 && ctrl.NodeStatus["w2"] == "PROMOTING" && ctrl.PendingGitOp["w2"] == "PROMOTE_IN_FLIGHT")
		actorspec.MapSet(&ctrl.NodeStatus, "w2", "FAILED")
		actorspec.MapSet(&ctrl.PendingGitOp, "w2", "NONE")
		actorspec.MapSet(&ctrl.ForceAccepted, "w2", false)
		actorspec.MapSet(&ctrl.GitConfirmed, "w2", false)
	case 4:
		s.BranchRequire(req.Epoch == 4 && ctrl.NodeStatus["w3"] == "PROMOTING" && ctrl.PendingGitOp["w3"] == "PROMOTE_IN_FLIGHT")
		actorspec.MapSet(&ctrl.NodeStatus, "w3", "SUCCEEDED")
		actorspec.MapSet(&ctrl.PendingGitOp, "w3", "NONE")
		actorspec.MapSet(&ctrl.GitConfirmed, "w3", true)
		if ctrl.GlobalPaused == false {
			ctrl.RunStatus = "RUNNING"
			ctrl.ParkedConfirmation = false
		} else {
			ctrl.ParkedConfirmation = true
		}
	case 5:
		s.BranchRequire(req.Epoch == 5 && ctrl.NodeStatus["w3"] == "PROMOTING" && ctrl.PendingGitOp["w3"] == "PROMOTE_IN_FLIGHT")
		actorspec.MapSet(&ctrl.NodeStatus, "w3", "FAILED")
		actorspec.MapSet(&ctrl.PendingGitOp, "w3", "NONE")
		actorspec.MapSet(&ctrl.ForceAccepted, "w3", false)
		actorspec.MapSet(&ctrl.GitConfirmed, "w3", false)
	}
	return &GitPromotionCallbackResponse{}
}

// OnRerun resets the addressed node and its DAG downstream cascade (w1 -> w2)
// to PENDING, advancing generations and clearing prior force acceptance,
// Git state, resume obligations, and input-generation snapshots. Unrelated w3
// is untouched.
//
//sofa:rpc method=Rerun req=RerunRequest resp=*RerunResponse
func OnRerun(s *actorspec.Ctx, ctrl *RunInterventionGitCtrl, dom RunInterventionGitDomain, req RerunRequest) *RerunResponse {
	s.Require(ctrl.GlobalPaused == false)
	s.Require(ctrl.NodeStatus[req.Node] != "PENDING")
	s.Require(ctrl.NodeStatus[req.Node] != "PROMOTING")
	s.Require(ctrl.PendingGitOp[req.Node] == "NONE")
	s.Require(ctrl.NodeGen[req.Node] == 0)
	for k := range ctrl.NodeStatus {
		if k == req.Node || (req.Node == "w1" && k == "w2") {
			actorspec.MapSet(&ctrl.NodeStatus, k, "PENDING")
		}
	}
	for k := range ctrl.NodeGen {
		if k == req.Node || (req.Node == "w1" && k == "w2") {
			actorspec.MapSet(&ctrl.NodeGen, k, ctrl.NodeGen[k]+1)
		}
	}
	for k := range ctrl.ForceAccepted {
		if k == req.Node || (req.Node == "w1" && k == "w2") {
			actorspec.MapSet(&ctrl.ForceAccepted, k, false)
		}
	}
	for k := range ctrl.ForceAttempted {
		if k == req.Node || (req.Node == "w1" && k == "w2") {
			actorspec.MapSet(&ctrl.ForceAttempted, k, false)
		}
	}
	for k := range ctrl.PendingGitOp {
		if k == req.Node || (req.Node == "w1" && k == "w2") {
			actorspec.MapSet(&ctrl.PendingGitOp, k, "NONE")
		}
	}
	for k := range ctrl.GitConfirmed {
		if k == req.Node || (req.Node == "w1" && k == "w2") {
			actorspec.MapSet(&ctrl.GitConfirmed, k, false)
		}
	}
	// Reset ResumeGen before rewriting ResumeState so a PENDING obligation that
	// becomes CANCELLED retains the generation it was accepted at and the
	// cancellation remains provably superseded by the advanced NodeGen.
	for k := range ctrl.ResumeGen {
		if (k == req.Node || (req.Node == "w1" && k == "w2")) && ctrl.ResumeState[k] != "PENDING" {
			actorspec.MapSet(&ctrl.ResumeGen, k, 0)
		}
	}
	for k := range ctrl.ResumeState {
		if (k == req.Node || (req.Node == "w1" && k == "w2")) && ctrl.ResumeState[k] == "PENDING" {
			actorspec.MapSet(&ctrl.ResumeState, k, "CANCELLED")
		} else if (k == req.Node || (req.Node == "w1" && k == "w2")) && ctrl.ResumeState[k] == "DISPATCHED" {
			actorspec.MapSet(&ctrl.ResumeState, k, "IDLE")
		}
	}
	for k := range ctrl.NodeInputGen {
		if k == req.Node || (req.Node == "w1" && k == "w2") {
			actorspec.MapSet(&ctrl.NodeInputGen, k, 0)
		}
	}
	ctrl.RunStatus = "RUNNING"
	ctrl.DispatchSincePromotion = false
	return &RerunResponse{}
}

// OnInterventionGlobalPause enables global pause, including while a Git
// promotion is already in flight. Fresh manual revival and run revival are
// fenced; the single bounded pause cycle keeps liveness provable.
//
//sofa:rpc method=GlobalPause req=InterventionGlobalPauseRequest resp=*InterventionGlobalPauseResponse
func OnInterventionGlobalPause(s *actorspec.Ctx, ctrl *RunInterventionGitCtrl, dom RunInterventionGitDomain, req InterventionGlobalPauseRequest) *InterventionGlobalPauseResponse {
	s.Require(ctrl.GlobalPaused == false)
	s.Require(ctrl.PauseUsed == false)
	ctrl.GlobalPaused = true
	ctrl.PauseUsed = true
	if ctrl.RunStatus == "RUNNING" {
		ctrl.RunStatus = "PAUSED"
	}
	return &InterventionGlobalPauseResponse{}
}

// OnSystemResume releases the durable global pause and revives parked work.
//
//sofa:rpc method=SystemResume req=SystemResumeRequest resp=*SystemResumeResponse
func OnSystemResume(s *actorspec.Ctx, ctrl *RunInterventionGitCtrl, dom RunInterventionGitDomain, req SystemResumeRequest) *SystemResumeResponse {
	s.Require(ctrl.GlobalPaused == true)
	ctrl.GlobalPaused = false
	if ctrl.RunStatus == "PAUSED" || ctrl.ParkedConfirmation {
		ctrl.RunStatus = "RUNNING"
	}
	ctrl.ParkedConfirmation = false
	return &SystemResumeResponse{}
}

//sofa:invariant
func Inv_NoSucceededBeforeGitConfirmed(ctrl *RunInterventionGitCtrl) bool {
	return actorspec.Implies(ctrl.NodeStatus["w1"] == "SUCCEEDED", ctrl.GitConfirmed["w1"]) &&
		actorspec.Implies(ctrl.NodeStatus["w2"] == "SUCCEEDED", ctrl.GitConfirmed["w2"]) &&
		actorspec.Implies(ctrl.NodeStatus["w3"] == "SUCCEEDED", ctrl.GitConfirmed["w3"])
}

//sofa:invariant
func Inv_NoUnrelatedDispatchWhilePromoting(ctrl *RunInterventionGitCtrl) bool {
	return actorspec.Implies(
		ctrl.RunStatus == "FAILED" && (ctrl.NodeStatus["w1"] == "PROMOTING" || ctrl.NodeStatus["w2"] == "PROMOTING" || ctrl.NodeStatus["w3"] == "PROMOTING"),
		ctrl.DispatchSincePromotion == false,
	)
}

//sofa:invariant
func Inv_NoReviveUnderGlobalPause(ctrl *RunInterventionGitCtrl) bool {
	return actorspec.Implies(
		ctrl.GlobalPaused,
		ctrl.RunStatus != "RUNNING" && ctrl.PromotionAcceptedWhilePaused == false,
	)
}

//sofa:invariant
func Inv_RerunClearsForceAccepted(ctrl *RunInterventionGitCtrl) bool {
	return actorspec.Implies(ctrl.ForceAccepted["w1"], ctrl.NodeStatus["w1"] == "PROMOTING" || ctrl.NodeStatus["w1"] == "SUCCEEDED") &&
		actorspec.Implies(ctrl.ForceAccepted["w2"], ctrl.NodeStatus["w2"] == "PROMOTING" || ctrl.NodeStatus["w2"] == "SUCCEEDED") &&
		actorspec.Implies(ctrl.ForceAccepted["w3"], ctrl.NodeStatus["w3"] == "PROMOTING" || ctrl.NodeStatus["w3"] == "SUCCEEDED")
}

//sofa:invariant
func Inv_ResumeObligationPreserved(ctrl *RunInterventionGitCtrl) bool {
	return actorspec.Implies(
		ctrl.ResumeState["w1"] == "PENDING" || ctrl.ResumeState["w1"] == "DISPATCHED",
		ctrl.ResumeGen["w1"] == ctrl.NodeGen["w1"] && ctrl.ResumeGen["w1"] > 0,
	) && actorspec.Implies(
		ctrl.ResumeState["w2"] == "PENDING" || ctrl.ResumeState["w2"] == "DISPATCHED",
		ctrl.ResumeGen["w2"] == ctrl.NodeGen["w2"] && ctrl.ResumeGen["w2"] > 0,
	) && actorspec.Implies(
		ctrl.ResumeState["w3"] == "PENDING" || ctrl.ResumeState["w3"] == "DISPATCHED",
		ctrl.ResumeGen["w3"] == ctrl.NodeGen["w3"] && ctrl.ResumeGen["w3"] > 0,
	)
}

//sofa:invariant
func Inv_ResumeObligationConserved(ctrl *RunInterventionGitCtrl) bool {
	return actorspec.Implies(
		ctrl.NodeStatus["w1"] == "PENDING" && ctrl.NodeGen["w1"] > 0 && ctrl.ResumeGen["w1"] > 0,
		ctrl.ResumeState["w1"] == "PENDING" || ctrl.ResumeState["w1"] == "CANCELLED",
	) && actorspec.Implies(
		ctrl.NodeStatus["w2"] == "PENDING" && ctrl.NodeGen["w2"] > 0 && ctrl.ResumeGen["w2"] > 0,
		ctrl.ResumeState["w2"] == "PENDING" || ctrl.ResumeState["w2"] == "CANCELLED",
	) && actorspec.Implies(
		ctrl.NodeStatus["w3"] == "PENDING" && ctrl.NodeGen["w3"] > 0 && ctrl.ResumeGen["w3"] > 0,
		ctrl.ResumeState["w3"] == "PENDING" || ctrl.ResumeState["w3"] == "CANCELLED",
	)
}

//sofa:invariant
func Inv_CancelledResumeSuperseded(ctrl *RunInterventionGitCtrl) bool {
	return actorspec.Implies(
		ctrl.ResumeState["w1"] == "CANCELLED",
		ctrl.ResumeGen["w1"] > 0 && ctrl.NodeGen["w1"] > ctrl.ResumeGen["w1"],
	) && actorspec.Implies(
		ctrl.ResumeState["w2"] == "CANCELLED",
		ctrl.ResumeGen["w2"] > 0 && ctrl.NodeGen["w2"] > ctrl.ResumeGen["w2"],
	) && actorspec.Implies(
		ctrl.ResumeState["w3"] == "CANCELLED",
		ctrl.ResumeGen["w3"] > 0 && ctrl.NodeGen["w3"] > ctrl.ResumeGen["w3"],
	)
}

//sofa:invariant
func Inv_DownstreamInputGenerationFresh(ctrl *RunInterventionGitCtrl) bool {
	return actorspec.Implies(
		ctrl.NodeStatus["w2"] != "PENDING",
		ctrl.NodeInputGen["w2"] == ctrl.NodeGen["w1"],
	)
}

//sofa:invariant
func Inv_ParkedConfirmationRequiresPause(ctrl *RunInterventionGitCtrl) bool {
	return actorspec.Implies(ctrl.ParkedConfirmation, ctrl.GlobalPaused)
}

//sofa:liveness
func Live_ResumeFailedDispatches(ctrl *RunInterventionGitCtrl) bool {
	// Scheduling condition: an accepted resume generation must reach a sticky
	// DISPATCHED witness or genuine supersession once the run persistently
	// recovers to an eligible RUNNING state. A run that stays permanently
	// blocked (FAILED or globally paused) need not dispatch, and temporary
	// sibling failure never discharges an undelivered obligation by itself.
	return actorspec.Always(actorspec.Implies(
		ctrl.ResumeState["w1"] == "PENDING",
		actorspec.Eventually(ctrl.ResumeState["w1"] == "DISPATCHED" || ctrl.ResumeState["w1"] == "CANCELLED" || actorspec.Always(ctrl.RunStatus != "RUNNING" || ctrl.GlobalPaused)),
	)) && actorspec.Always(actorspec.Implies(
		ctrl.ResumeState["w2"] == "PENDING",
		actorspec.Eventually(ctrl.ResumeState["w2"] == "DISPATCHED" || ctrl.ResumeState["w2"] == "CANCELLED" || actorspec.Always(ctrl.RunStatus != "RUNNING" || ctrl.GlobalPaused)),
	)) && actorspec.Always(actorspec.Implies(
		ctrl.ResumeState["w3"] == "PENDING",
		actorspec.Eventually(ctrl.ResumeState["w3"] == "DISPATCHED" || ctrl.ResumeState["w3"] == "CANCELLED" || actorspec.Always(ctrl.RunStatus != "RUNNING" || ctrl.GlobalPaused)),
	))
}

//sofa:liveness
func Live_PromotionEventuallySettles(ctrl *RunInterventionGitCtrl) bool {
	return actorspec.LeadsTo(
		ctrl.PendingGitOp["w1"] == "PROMOTE_IN_FLIGHT" ||
			ctrl.PendingGitOp["w2"] == "PROMOTE_IN_FLIGHT" ||
			ctrl.PendingGitOp["w3"] == "PROMOTE_IN_FLIGHT",
		ctrl.PendingGitOp["w1"] == "NONE" &&
			ctrl.PendingGitOp["w2"] == "NONE" &&
			ctrl.PendingGitOp["w3"] == "NONE",
	)
}
