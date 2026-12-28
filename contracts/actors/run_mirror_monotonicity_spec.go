// Package actors holds the model-driven actor specifications consumed by
// `sofa-spec-gen`. RunMirrorMonotonicity is a TLA-only model for Issue #190:
// every out-of-lock run/node mirror publication captures its epoch and
// generation, and the single commit path must reject a write superseded by a
// rerun, cancel/delete, or same-epoch force-succeed transition.
package actors

import "github.com/lonegunmanb/sofa/nib/actorspec"

//sofa:actor name=RunMirrorMonotonicity type=RunMirrorMonotonicityActor package=runmirrormonotonicity domain_type=RunMirrorMonotonicityDomain constructor=manual
//tla:bound MaxCurrentEpoch = 2
//tla:bound MaxCurrentGeneration = 1
//tla:bound MaxPendingEpoch = 2
//tla:bound MaxPendingGeneration = 1
//tla:bound MaxMirrorEpoch = 2
//tla:bound MaxMirrorGeneration = 1

// RunMirrorMonotonicityCtrl is the finite control projection of the run/node
// mirror publication fence. A writer captures the current epoch and
// generation before leaving the actor lock; commit succeeds only while both
// still match the authoritative node and the run has not been deleted.
type RunMirrorMonotonicityCtrl struct {
	RunStatus         string `tla:"kind=Scalar, values={RUNNING,DELETED}, desc=Run lifecycle status"`
	CurrentEpoch      uint64 `tla:"kind=Scalar, desc=Authoritative execution epoch"`
	CurrentGeneration uint64 `tla:"kind=Scalar, desc=Authoritative same-epoch publication generation"`
	PendingEpoch      uint64 `tla:"kind=Scalar, desc=Execution epoch captured by an out-of-lock mirror writer"`
	PendingGeneration uint64 `tla:"kind=Scalar, desc=Generation captured by an out-of-lock mirror writer"`
	PendingWrite      bool   `tla:"kind=Scalar, desc=Whether an out-of-lock mirror write is awaiting commit"`
	MirrorEpoch       uint64 `tla:"kind=Scalar, desc=Execution epoch of the last committed mirror snapshot"`
	MirrorGeneration  uint64 `tla:"kind=Scalar, desc=Generation of the last committed mirror snapshot"`
	MirrorActive      bool   `tla:"kind=Scalar, desc=Whether the last committed mirror snapshot is live"`
}

// MirrorWriteCaptureRequest starts one out-of-lock mirror publication.
type MirrorWriteCaptureRequest struct{}

// MirrorWriteCaptureResponse is an empty ack.
type MirrorWriteCaptureResponse struct{}

// MirrorWriteCommitRequest commits the captured mirror snapshot.
type MirrorWriteCommitRequest struct{}

// MirrorWriteCommitResponse is an empty ack.
type MirrorWriteCommitResponse struct{}

// MirrorRerunNodeRequest advances the node execution epoch.
type MirrorRerunNodeRequest struct{}

// MirrorRerunNodeResponse is an empty ack.
type MirrorRerunNodeResponse struct{}

// MirrorCancelRequest deletes the run and clears its live mirror.
type MirrorCancelRequest struct{}

// MirrorCancelResponse is an empty ack.
type MirrorCancelResponse struct{}

// MirrorForceSucceedRequest supersedes a same-epoch node execution.
type MirrorForceSucceedRequest struct{}

// MirrorForceSucceedResponse is an empty ack.
type MirrorForceSucceedResponse struct{}

// RunMirrorMonotonicityDomain is the pure decision interface of this TLA-only
// model; every transition is specified directly in the control projection.
type RunMirrorMonotonicityDomain interface {
	actorspec.Domain
}

// OnMirrorCaptureWrite captures the current epoch and generation before a
// mirror writer releases the lock.
//
//sofa:rpc method=CaptureMirrorWrite req=MirrorWriteCaptureRequest resp=*MirrorWriteCaptureResponse
func OnMirrorCaptureWrite(s *actorspec.Ctx, ctrl *RunMirrorMonotonicityCtrl, dom RunMirrorMonotonicityDomain, req MirrorWriteCaptureRequest) *MirrorWriteCaptureResponse {
	s.Require(ctrl.RunStatus == "RUNNING")
	s.Require(ctrl.PendingWrite == false)
	ctrl.PendingEpoch = ctrl.CurrentEpoch
	ctrl.PendingGeneration = ctrl.CurrentGeneration
	ctrl.PendingWrite = true
	return &MirrorWriteCaptureResponse{}
}

// OnMirrorCommitWrite is the single mirror commit path. It rejects a capture
// superseded by an epoch rerun, a delete/cancel, or a same-epoch force-succeed
// generation advance.
//
//sofa:rpc method=CommitMirrorWrite req=MirrorWriteCommitRequest resp=*MirrorWriteCommitResponse
func OnMirrorCommitWrite(s *actorspec.Ctx, ctrl *RunMirrorMonotonicityCtrl, dom RunMirrorMonotonicityDomain, req MirrorWriteCommitRequest) *MirrorWriteCommitResponse {
	s.Require(ctrl.PendingWrite == true)
	s.Require(ctrl.PendingEpoch == ctrl.CurrentEpoch)
	s.Require(ctrl.RunStatus != "DELETED")
	s.Require(ctrl.PendingGeneration == ctrl.CurrentGeneration)
	ctrl.MirrorEpoch = ctrl.PendingEpoch
	ctrl.MirrorGeneration = ctrl.PendingGeneration
	ctrl.MirrorActive = true
	ctrl.PendingWrite = false
	ctrl.PendingEpoch = 0
	ctrl.PendingGeneration = 0
	return &MirrorWriteCommitResponse{}
}

// OnMirrorRerunNode advances the execution epoch and invalidates the live
// mirror while leaving any captured write record intact for fencing.
//
//sofa:rpc method=RerunNode req=MirrorRerunNodeRequest resp=*MirrorRerunNodeResponse
func OnMirrorRerunNode(s *actorspec.Ctx, ctrl *RunMirrorMonotonicityCtrl, dom RunMirrorMonotonicityDomain, req MirrorRerunNodeRequest) *MirrorRerunNodeResponse {
	s.Require(ctrl.RunStatus == "RUNNING")
	s.Require(ctrl.CurrentEpoch < 2)
	ctrl.CurrentEpoch = ctrl.CurrentEpoch + 1
	ctrl.MirrorEpoch = ctrl.CurrentEpoch
	ctrl.MirrorGeneration = ctrl.CurrentGeneration
	ctrl.MirrorActive = false
	return &MirrorRerunNodeResponse{}
}

// OnMirrorCancel deletes the run and clears the live mirror without changing
// the epoch or generation, so a pending stale commit must still be rejected.
//
//sofa:rpc method=Cancel req=MirrorCancelRequest resp=*MirrorCancelResponse
func OnMirrorCancel(s *actorspec.Ctx, ctrl *RunMirrorMonotonicityCtrl, dom RunMirrorMonotonicityDomain, req MirrorCancelRequest) *MirrorCancelResponse {
	s.Require(ctrl.RunStatus == "RUNNING")
	ctrl.RunStatus = "DELETED"
	ctrl.MirrorActive = false
	return &MirrorCancelResponse{}
}

// OnMirrorForceSucceed supersedes a node result in the same execution epoch by
// advancing the generation, so an older pending generation cannot overwrite it.
//
//sofa:rpc method=ForceSucceed req=MirrorForceSucceedRequest resp=*MirrorForceSucceedResponse
func OnMirrorForceSucceed(s *actorspec.Ctx, ctrl *RunMirrorMonotonicityCtrl, dom RunMirrorMonotonicityDomain, req MirrorForceSucceedRequest) *MirrorForceSucceedResponse {
	s.Require(ctrl.RunStatus == "RUNNING")
	s.Require(ctrl.CurrentGeneration < 1)
	ctrl.CurrentGeneration = ctrl.CurrentGeneration + 1
	ctrl.MirrorEpoch = ctrl.CurrentEpoch
	ctrl.MirrorGeneration = ctrl.CurrentGeneration
	ctrl.MirrorActive = true
	return &MirrorForceSucceedResponse{}
}

// Inv_MirrorEpochMonotonicity asserts that an active mirror always belongs to
// the authoritative epoch/generation and no mirror remains active after the
// run has been deleted.
//
//sofa:invariant
func Inv_MirrorEpochMonotonicity(ctrl *RunMirrorMonotonicityCtrl) bool {
	return actorspec.Implies(
		ctrl.MirrorActive,
		ctrl.MirrorEpoch == ctrl.CurrentEpoch && ctrl.MirrorGeneration == ctrl.CurrentGeneration,
	) && actorspec.Implies(
		ctrl.RunStatus == "DELETED",
		!ctrl.MirrorActive,
	)
}
