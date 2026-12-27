// Package depgate holds the TLA-only DependencyGate protocol specification
// consumed by `sofa-spec-gen`. It models the Namespace-serialized dependency
// gate that registers cross-batch reverse edges, probes known upstreams with
// Subscribe-Before-Snapshot, latches DepOnReady edges monotonically, and
// propagates failures and cascades without premature dispatch.
package depgate

import "github.com/lonegunmanb/sofa/nib/actorspec"

//sofa:actor name=DependencyGate type=DependencyGateActor package=depgate domain_type=DepGateDomain constructor=manual

// DepGateCtrl is the finite monotonic control projection of the DependencyGate
// protocol. The bounded graph is u1 --(on_ready)--> m1 --(on_succeeded)--> d1
// with a second root u2 --(on_succeeded)--> m1.
type DepGateCtrl struct {
	Registered     bool   `tla:"kind=Scalar, desc=Whether m1 and d1 were batch-registered"`
	U1Status       string `tla:"kind=Scalar, values={QUEUED,RUNNING,SUCCEEDED,FAILED,CANCELED}, desc=Upstream u1 lifecycle status"`
	U1Ready        bool   `tla:"kind=Scalar, desc=Whether u1 currently reports ready"`
	U1EverReady    bool   `tla:"kind=Scalar, desc=Monotonic witness that u1 was observed ready while running"`
	U1Latched      bool   `tla:"kind=Scalar, desc=Whether the DepOnReady edge u1->m1 is latched"`
	U1EverLatched  bool   `tla:"kind=Scalar, desc=Monotonic witness that the DepOnReady edge was ever latched"`
	U2Status       string `tla:"kind=Scalar, values={QUEUED,RUNNING,SUCCEEDED,FAILED,CANCELED}, desc=Upstream u2 lifecycle status"`
	M1Gate         string `tla:"kind=Scalar, values={unregistered,waiting,released,failed}, desc=Dependency gate state for m1"`
	M1EverReleased bool   `tla:"kind=Scalar, desc=Monotonic witness that the m1 gate was ever released"`
	M1Status       string `tla:"kind=Scalar, values={WAITING_DEPS,QUEUED,SUCCEEDED,FAILED,CANCELED}, desc=Downstream m1 lifecycle status"`
	D1Gate         string `tla:"kind=Scalar, values={unregistered,waiting,released,failed}, desc=Dependency gate state for d1 depending on m1"`
}

// DepGateDomain is the marker domain type required by the TLA-only directive.
type DepGateDomain interface {
	actorspec.Domain
}

// DepGateRequest is the shared empty request used by the TLA-only actions.
type DepGateRequest struct{}

// DepGateResponse is the shared empty response used by the TLA-only actions.
type DepGateResponse struct{}

//sofa:rpc method=RegisterBatch req=DepGateRequest resp=DepGateResponse
func OnRegisterBatch(s *actorspec.Ctx, ctrl *DepGateCtrl, req DepGateRequest) DepGateResponse {
	s.Require(!ctrl.Registered)
	ctrl.Registered = true
	ctrl.M1Gate = "waiting"
	ctrl.M1Status = "WAITING_DEPS"
	ctrl.D1Gate = "waiting"
	return DepGateResponse{}
}

//sofa:rpc method=U1Ready req=DepGateRequest resp=DepGateResponse
func OnU1Ready(s *actorspec.Ctx, ctrl *DepGateCtrl, req DepGateRequest) DepGateResponse {
	s.Require(ctrl.U1Status == "QUEUED" || ctrl.U1Status == "RUNNING")
	s.Require(!ctrl.U1Ready)
	ctrl.U1Status = "RUNNING"
	ctrl.U1Ready = true
	ctrl.U1EverReady = true
	ctrl.U1Latched = true
	ctrl.U1EverLatched = true
	return DepGateResponse{}
}

//sofa:rpc method=U1NotReady req=DepGateRequest resp=DepGateResponse
func OnU1NotReady(s *actorspec.Ctx, ctrl *DepGateCtrl, req DepGateRequest) DepGateResponse {
	s.Require(ctrl.U1Ready)
	ctrl.U1Ready = false
	return DepGateResponse{}
}

//sofa:rpc method=U1Succeeds req=DepGateRequest resp=DepGateResponse
func OnU1Succeeds(s *actorspec.Ctx, ctrl *DepGateCtrl, req DepGateRequest) DepGateResponse {
	s.Require(ctrl.U1Status == "QUEUED" || ctrl.U1Status == "RUNNING")
	ctrl.U1Status = "SUCCEEDED"
	ctrl.U1Ready = false
	return DepGateResponse{}
}

//sofa:rpc method=U1Fails req=DepGateRequest resp=DepGateResponse
func OnU1Fails(s *actorspec.Ctx, ctrl *DepGateCtrl, req DepGateRequest) DepGateResponse {
	s.Require(ctrl.U1Status == "QUEUED" || ctrl.U1Status == "RUNNING")
	ctrl.U1Status = "FAILED"
	ctrl.U1Ready = false
	return DepGateResponse{}
}

//sofa:rpc method=U1Canceled req=DepGateRequest resp=DepGateResponse
func OnU1Canceled(s *actorspec.Ctx, ctrl *DepGateCtrl, req DepGateRequest) DepGateResponse {
	s.Require(ctrl.U1Status == "QUEUED" || ctrl.U1Status == "RUNNING")
	ctrl.U1Status = "CANCELED"
	ctrl.U1Ready = false
	return DepGateResponse{}
}

//sofa:rpc method=U2Starts req=DepGateRequest resp=DepGateResponse
func OnU2Starts(s *actorspec.Ctx, ctrl *DepGateCtrl, req DepGateRequest) DepGateResponse {
	s.Require(ctrl.U2Status == "QUEUED")
	ctrl.U2Status = "RUNNING"
	return DepGateResponse{}
}

//sofa:rpc method=U2Succeeds req=DepGateRequest resp=DepGateResponse
func OnU2Succeeds(s *actorspec.Ctx, ctrl *DepGateCtrl, req DepGateRequest) DepGateResponse {
	s.Require(ctrl.U2Status == "QUEUED" || ctrl.U2Status == "RUNNING")
	ctrl.U2Status = "SUCCEEDED"
	return DepGateResponse{}
}

//sofa:rpc method=U2Fails req=DepGateRequest resp=DepGateResponse
func OnU2Fails(s *actorspec.Ctx, ctrl *DepGateCtrl, req DepGateRequest) DepGateResponse {
	s.Require(ctrl.U2Status == "QUEUED" || ctrl.U2Status == "RUNNING")
	ctrl.U2Status = "FAILED"
	return DepGateResponse{}
}

//sofa:rpc method=U2Canceled req=DepGateRequest resp=DepGateResponse
func OnU2Canceled(s *actorspec.Ctx, ctrl *DepGateCtrl, req DepGateRequest) DepGateResponse {
	s.Require(ctrl.U2Status == "QUEUED" || ctrl.U2Status == "RUNNING")
	ctrl.U2Status = "CANCELED"
	return DepGateResponse{}
}

//sofa:rpc method=EvaluateSnapshot req=DepGateRequest resp=DepGateResponse
func OnEvaluateSnapshot(s *actorspec.Ctx, ctrl *DepGateCtrl, req DepGateRequest) DepGateResponse {
	switch {
	case ctrl.Registered && ctrl.M1Gate == "waiting" &&
		((ctrl.U2Status == "FAILED" || ctrl.U2Status == "CANCELED") ||
			(!ctrl.U1EverReady && (ctrl.U1Status == "SUCCEEDED" || ctrl.U1Status == "FAILED" || ctrl.U1Status == "CANCELED"))):
		s.BranchRequire(ctrl.Registered && ctrl.M1Gate == "waiting" &&
			((ctrl.U2Status == "FAILED" || ctrl.U2Status == "CANCELED") ||
				(!ctrl.U1EverReady && (ctrl.U1Status == "SUCCEEDED" || ctrl.U1Status == "FAILED" || ctrl.U1Status == "CANCELED"))))
		ctrl.M1Gate = "failed"
		ctrl.M1Status = "CANCELED"
	case ctrl.Registered && ctrl.M1Gate == "waiting" && ctrl.U1Latched && ctrl.U2Status == "SUCCEEDED":
		s.BranchRequire(ctrl.Registered && ctrl.M1Gate == "waiting" && ctrl.U1Latched && ctrl.U2Status == "SUCCEEDED")
		ctrl.M1Gate = "released"
		ctrl.M1EverReleased = true
		ctrl.M1Status = "SUCCEEDED"
	case ctrl.D1Gate == "waiting" && ctrl.M1Gate == "released" && ctrl.M1Status == "SUCCEEDED":
		s.BranchRequire(ctrl.D1Gate == "waiting" && ctrl.M1Gate == "released" && ctrl.M1Status == "SUCCEEDED")
		ctrl.D1Gate = "released"
	case ctrl.D1Gate == "waiting" && (ctrl.M1Gate == "failed" || ctrl.M1Status == "FAILED" || ctrl.M1Status == "CANCELED"):
		s.BranchRequire(ctrl.D1Gate == "waiting" && (ctrl.M1Gate == "failed" || ctrl.M1Status == "FAILED" || ctrl.M1Status == "CANCELED"))
		ctrl.D1Gate = "failed"
	}
	return DepGateResponse{}
}

// Inv_NoPrematureDispatch forbids releasing m1 until it is registered, the
// DepOnReady edge to u1 is latched, and u2 has succeeded.
func Inv_NoPrematureDispatch(ctrl *DepGateCtrl) bool {
	return actorspec.Implies(ctrl.M1Gate == "released", ctrl.Registered && ctrl.U1Latched && ctrl.U2Status == "SUCCEEDED")
}

// Inv_OnReadyLatchMonotonic asserts every readiness and release witness is
// monotonic across upstream NotReady and duplicate snapshots.
func Inv_OnReadyLatchMonotonic(ctrl *DepGateCtrl) bool {
	return actorspec.Implies(ctrl.U1EverLatched, ctrl.U1Latched) &&
		actorspec.Implies(ctrl.U1Latched, ctrl.U1EverReady) &&
		actorspec.Implies(ctrl.M1EverReleased, ctrl.M1Gate == "released")
}

// Inv_FailurePropagationSound forbids releasing a gate after a terminal
// upstream failure or after u1 terminated without ever being ready.
func Inv_FailurePropagationSound(ctrl *DepGateCtrl) bool {
	return actorspec.Implies(ctrl.U2Status == "FAILED" || ctrl.U2Status == "CANCELED", ctrl.M1Gate != "released") &&
		actorspec.Implies(!ctrl.U1EverReady && (ctrl.U1Status == "SUCCEEDED" || ctrl.U1Status == "FAILED" || ctrl.U1Status == "CANCELED"), ctrl.M1Gate != "released")
}

// Inv_CascadeSound asserts d1 is released only after m1 released and succeeded,
// and a failed or canceled m1 can never leave d1 released.
func Inv_CascadeSound(ctrl *DepGateCtrl) bool {
	return actorspec.Implies(ctrl.D1Gate == "released", ctrl.M1Gate == "released" && ctrl.M1Status == "SUCCEEDED") &&
		actorspec.Implies(ctrl.M1Gate == "failed" || ctrl.M1Status == "FAILED" || ctrl.M1Status == "CANCELED", ctrl.D1Gate != "released")
}
