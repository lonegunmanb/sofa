package turngate

import "github.com/lonegunmanb/sofa/nib/actorspec"

//sofa:actor name=TurnGate type=TurnGateActor package=turngate domain_type=TurnGateDomain runtime=memory
//tla:model_set ToolCalls = {call-par-a, call-par-b}
//tla:model_set Decisions = {ALLOW, DENY}
//tla:bound MaxModelStepSeq = 2
//tla:bound MaxPendingHostTools = 2
//tla:bound MaxSlots = 4
//tla:bound MaxApprovedSteps = 2
//tla:bound MaxActiveReservations = 2
//tla:bound MaxQuotaCharges = 2
//tla:bound MaxInFlightNonHost = 2

// TurnGateCtrl captures the verified turn-gate control state. The model keeps
// at most two concurrent tool calls so the full TLA+ state graph stays finite.
type TurnGateCtrl struct {
	ModelStepSeq           int64            `json:"model_step_seq" tla:"kind=Scalar, desc=model steps observed"`
	HostPhase              string           `json:"host_phase" tla:"kind=Scalar, values={IDLE,NEED_FLUSH,READY_TO_EXEC}, desc=host pipeline phase"`
	PendingHostTools       []string         `json:"pending_host_tools" tla:"kind=Seq, elem=ToolCalls, desc=FIFO host tool queue"`
	DrainRequired          map[string]bool  `json:"drain_required" tla:"kind=Map, elem=ToolCalls, desc=whether a queued host call requires a flush barrier"`
	Slots                  map[string]int   `json:"slots" tla:"kind=Map, elem=ToolCalls, desc=in-flight slot status 0 empty 1 open 2 approved 3 streaming 4 done"`
	Accounted              map[string]bool  `json:"accounted" tla:"kind=Map, elem=ToolCalls, desc=whether the call is currently counted in InFlightNonHost"`
	ApprovedSteps          map[string]int64 `json:"approved_steps" tla:"kind=Map, elem=ToolCalls, desc=model step when the call was approved"`
	ExpectsStream          map[string]bool  `json:"expects_stream" tla:"kind=Map, elem=ToolCalls, desc=whether the approved call expects a stream start"`
	StreamStarted          map[string]bool  `json:"stream_started" tla:"kind=Map, elem=ToolCalls, desc=whether the call stream already started"`
	Decision               string           `json:"decision" tla:"kind=Scalar, values={ALLOW,DENY}, desc=merged dual-observer decision"`
	DenySeen               bool             `json:"deny_seen" tla:"kind=Scalar, desc=strict deny observed by either observer"`
	ActiveReservations     int64            `json:"active_reservations" tla:"kind=Scalar, desc=held read-only reservations"`
	QuotaCharges           int64            `json:"quota_charges" tla:"kind=Scalar, desc=quota charges applied to observations"`
	Flushed                bool             `json:"flushed" tla:"kind=Scalar, desc=host flush barrier acknowledged"`
	HostExecuted           bool             `json:"host_executed" tla:"kind=Scalar, desc=host tool executed after barrier"`
	HandoffCheckpointReady bool             `json:"handoff_checkpoint_ready" tla:"kind=Scalar, desc=checkpoint ready for handoff"`
	HandoffPreempted       bool             `json:"handoff_preempted" tla:"kind=Scalar, desc=handoff preemption flag set"`
	InFlightNonHost        int64            `json:"in_flight_non_host" tla:"kind=Scalar, desc=real non-host tool calls still in flight"`
}

// ObservePreRequest merges HOOK and PERMISSION observations for a tool call.
type ObservePreRequest struct {
	ToolCall string `json:"tool_call"`
	Decision string `json:"decision"`
}

type ObservePreResponse struct {
	Decision string `json:"decision"`
}

type ObserveStreamStartRequest struct {
	ToolCall string `json:"tool_call"`
}

type ObserveStreamStartResponse struct {
	Accepted bool `json:"accepted"`
}

type ObserveStreamCompleteRequest struct {
	ToolCall string `json:"tool_call"`
}

type ObserveStreamCompleteResponse struct {
	Completed bool `json:"completed"`
}

type ObservePostRequest struct {
	ToolCall string `json:"tool_call"`
}

type ObservePostResponse struct {
	Recorded bool `json:"recorded"`
}

type ObserveModelStepRequest struct {
}

type ObserveModelStepResponse struct {
	ModelStepSeq int64 `json:"model_step_seq"`
}

type TurnResultRequest struct {
}

type TurnResultResponse struct {
	Completed bool `json:"completed"`
}

type AdmitHostToolRequest struct {
	ToolCall      string `json:"tool_call"`
	RequiresDrain bool   `json:"requires_drain"`
}

type AdmitHostToolResponse struct {
	Queued bool `json:"queued"`
}

type FlushHostBarrierRequest struct {
}

type FlushHostBarrierResponse struct {
	Ready  bool   `json:"ready"`
	Reason string `json:"reason,omitempty"`
}

type RunHostToolRequest struct {
}

type RunHostToolResponse struct {
	Executed bool `json:"executed"`
}

// ObservePreOutcome is the total policy verdict returned by the domain for one
// pre-tool observation. The generated transition is driven exclusively by this
// outcome so a read-only or escalated denial can never return ALLOW.
type ObservePreOutcome string

// ObservePreOutcome values. Every value must be handled by the Eval switch.
const (
	ObservePreAllow ObservePreOutcome = "ALLOW"
	ObservePreDeny  ObservePreOutcome = "DENY"
)

// TurnGateDomain exposes the pure slice-235 turn-gate operations without any
// reference to sofa_* control-plane concepts.
type TurnGateDomain interface {
	actorspec.Domain
	Clone() TurnGateDomain
	ObservePre(ctrl *TurnGateCtrl, req ObservePreRequest) ObservePreOutcome
	ObserveStreamStart(ctrl *TurnGateCtrl, req ObserveStreamStartRequest)
	ObserveStreamComplete(ctrl *TurnGateCtrl, req ObserveStreamCompleteRequest)
	ObservePost(ctrl *TurnGateCtrl, req ObservePostRequest)
	ObserveModelStep(ctrl *TurnGateCtrl, req ObserveModelStepRequest)
	TurnResult(ctrl *TurnGateCtrl, req TurnResultRequest)
	AdmitHostTool(ctrl *TurnGateCtrl, req AdmitHostToolRequest)
	FlushHostBarrier(ctrl *TurnGateCtrl, req FlushHostBarrierRequest)
	RunHostTool(ctrl *TurnGateCtrl, req RunHostToolRequest)
}

// TurnGateEffects is the only external boundary for the TurnGate actor.
type TurnGateEffects interface {
	actorspec.Effects
	//tla:rpc target=PluginHost.Flush
	Flush()
	//tla:rpc target=PluginHost.ExecuteHostTool
	ExecuteHostTool(toolCall string)
}

//sofa:rpc method=OnObservePre req=ObservePreRequest resp=ObservePreResponse
func OnObservePre(s *actorspec.Ctx, ctrl *TurnGateCtrl, dom TurnGateDomain, req ObservePreRequest) ObservePreResponse {
	outcome := actorspec.Eval[ObservePreOutcome](dom.ObservePre(ctrl, req))
	switch outcome {
	case ObservePreAllow:
		slot := actorspec.MapGet(ctrl.Slots, req.ToolCall)
		if slot == 0 {
			actorspec.MapSet(&ctrl.Slots, req.ToolCall, 1)
			actorspec.MapSet(&ctrl.Accounted, req.ToolCall, true)
			ctrl.InFlightNonHost = ctrl.InFlightNonHost + 1 //nolint:gocritic // actorspec TLA+ backend only lowers binary addition, not ++/--
		}
		if ctrl.Decision != "DENY" {
			ctrl.Decision = "ALLOW"
		}
		if actorspec.MapGet(ctrl.Slots, req.ToolCall) == 1 && ctrl.Decision == "ALLOW" {
			actorspec.MapSet(&ctrl.Slots, req.ToolCall, 2)
			actorspec.MapSet(&ctrl.ApprovedSteps, req.ToolCall, ctrl.ModelStepSeq)
			actorspec.MapSet(&ctrl.ExpectsStream, req.ToolCall, true)
			if ctrl.ActiveReservations == 0 {
				ctrl.ActiveReservations = ctrl.ActiveReservations + 1 //nolint:gocritic // actorspec TLA+ backend only lowers binary addition, not ++/--
			}
			if ctrl.QuotaCharges == 0 {
				ctrl.QuotaCharges = ctrl.QuotaCharges + 1 //nolint:gocritic // actorspec TLA+ backend only lowers binary addition, not ++/--
			}
		}
		return ObservePreResponse{Decision: ctrl.Decision}
	case ObservePreDeny:
		ctrl.Decision = "DENY"
		ctrl.DenySeen = true
		ctrl.ActiveReservations = 0
		ctrl.QuotaCharges = 0
		actorspec.MapSet(&ctrl.Slots, req.ToolCall, 4)
		if actorspec.MapGet(ctrl.Accounted, req.ToolCall) {
			actorspec.MapSet(&ctrl.Accounted, req.ToolCall, false)
			if ctrl.InFlightNonHost > 0 {
				ctrl.InFlightNonHost = ctrl.InFlightNonHost - 1 //nolint:gocritic // actorspec TLA+ backend only lowers binary addition, not ++/--
			}
		}
		return ObservePreResponse{Decision: "DENY"}
	}
	return ObservePreResponse{Decision: "DENY"}
}

//sofa:rpc method=OnObserveStreamStart req=ObserveStreamStartRequest resp=ObserveStreamStartResponse
func OnObserveStreamStart(s *actorspec.Ctx, ctrl *TurnGateCtrl, dom TurnGateDomain, req ObserveStreamStartRequest) ObserveStreamStartResponse {
	dom.ObserveStreamStart(ctrl, req)
	slot := actorspec.MapGet(ctrl.Slots, req.ToolCall)
	if slot == 2 {
		actorspec.MapSet(&ctrl.Slots, req.ToolCall, 3)
		actorspec.MapSet(&ctrl.StreamStarted, req.ToolCall, true)
		return ObserveStreamStartResponse{Accepted: true}
	}
	return ObserveStreamStartResponse{Accepted: false}
}

//sofa:rpc method=OnObserveStreamComplete req=ObserveStreamCompleteRequest resp=ObserveStreamCompleteResponse
func OnObserveStreamComplete(s *actorspec.Ctx, ctrl *TurnGateCtrl, dom TurnGateDomain, req ObserveStreamCompleteRequest) ObserveStreamCompleteResponse {
	dom.ObserveStreamComplete(ctrl, req)
	slot := actorspec.MapGet(ctrl.Slots, req.ToolCall)
	if slot == 3 {
		actorspec.MapSet(&ctrl.Slots, req.ToolCall, 4)
		return ObserveStreamCompleteResponse{Completed: true}
	}
	return ObserveStreamCompleteResponse{Completed: false}
}

//sofa:rpc method=OnObservePost req=ObservePostRequest resp=ObservePostResponse
func OnObservePost(s *actorspec.Ctx, ctrl *TurnGateCtrl, dom TurnGateDomain, req ObservePostRequest) ObservePostResponse {
	dom.ObservePost(ctrl, req)
	slot := actorspec.MapGet(ctrl.Slots, req.ToolCall)
	if slot == 3 {
		actorspec.MapSet(&ctrl.Slots, req.ToolCall, 4)
	}
	if actorspec.MapGet(ctrl.Accounted, req.ToolCall) {
		actorspec.MapSet(&ctrl.Accounted, req.ToolCall, false)
		if ctrl.InFlightNonHost > 0 {
			ctrl.InFlightNonHost = ctrl.InFlightNonHost - 1 //nolint:gocritic // actorspec TLA+ backend only lowers binary addition, not ++/--
		}
	}
	return ObservePostResponse{Recorded: slot != 0}
}

//sofa:rpc method=OnObserveModelStep req=ObserveModelStepRequest resp=ObserveModelStepResponse
func OnObserveModelStep(s *actorspec.Ctx, ctrl *TurnGateCtrl, dom TurnGateDomain, req ObserveModelStepRequest) ObserveModelStepResponse {
	s.Require(ctrl.ModelStepSeq < 2)
	dom.ObserveModelStep(ctrl, req)
	ctrl.ModelStepSeq = ctrl.ModelStepSeq + 1 //nolint:gocritic // actorspec TLA+ backend only lowers binary addition, not ++/--
	if ctrl.ModelStepSeq >= 1 {
		ctrl.HandoffCheckpointReady = true
	}
	return ObserveModelStepResponse{ModelStepSeq: ctrl.ModelStepSeq}
}

//sofa:rpc method=OnTurnResult req=TurnResultRequest resp=TurnResultResponse
func OnTurnResult(s *actorspec.Ctx, ctrl *TurnGateCtrl, dom TurnGateDomain, req TurnResultRequest) TurnResultResponse {
	s.Require(len(ctrl.PendingHostTools) == 0)
	dom.TurnResult(ctrl, req)
	for call := range ctrl.Slots {
		if actorspec.MapGet(ctrl.Slots, call) != 0 {
			actorspec.MapSet(&ctrl.Slots, call, 4)
		}
	}
	for call := range ctrl.Accounted {
		if actorspec.MapGet(ctrl.Accounted, call) {
			actorspec.MapSet(&ctrl.Accounted, call, false)
		}
	}
	ctrl.HostPhase = "IDLE"
	ctrl.ActiveReservations = 0
	ctrl.InFlightNonHost = 0
	return TurnResultResponse{Completed: true}
}

//sofa:rpc method=OnAdmitHostTool req=AdmitHostToolRequest resp=AdmitHostToolResponse
func OnAdmitHostTool(s *actorspec.Ctx, ctrl *TurnGateCtrl, dom TurnGateDomain, req AdmitHostToolRequest) AdmitHostToolResponse {
	s.Require(len(ctrl.PendingHostTools) < 2)
	s.Require(actorspec.MapGet(ctrl.Slots, req.ToolCall) == 0)
	dom.AdmitHostTool(ctrl, req)
	ctrl.PendingHostTools = actorspec.SeqAppend(ctrl.PendingHostTools, req.ToolCall)
	actorspec.MapSet(&ctrl.DrainRequired, req.ToolCall, req.RequiresDrain)
	actorspec.MapSet(&ctrl.Slots, req.ToolCall, 1)
	if len(ctrl.PendingHostTools) == 1 {
		if req.RequiresDrain {
			ctrl.HostPhase = "NEED_FLUSH"
			s.WakeSelf("FlushHostBarrier", "host tool requires flush barrier")
		} else {
			ctrl.Flushed = true
			ctrl.HostPhase = "READY_TO_EXEC"
			s.WakeSelf("RunHostTool", "host tool head ready")
		}
	}
	return AdmitHostToolResponse{Queued: true}
}

//sofa:rpc method=OnFlushHostBarrier req=FlushHostBarrierRequest resp=FlushHostBarrierResponse
func OnFlushHostBarrier(s *actorspec.Ctx, ctrl *TurnGateCtrl, dom TurnGateDomain, eff TurnGateEffects, req FlushHostBarrierRequest) FlushHostBarrierResponse {
	s.SingleFlight()
	s.Require(ctrl.HostPhase == "NEED_FLUSH")
	s.Require(len(ctrl.PendingHostTools) > 0)
	eff.Flush()
	ctrl.Flushed = true
	head := actorspec.SeqHead(ctrl.PendingHostTools)
	for call := range ctrl.Accounted {
		if actorspec.MapGet(ctrl.Accounted, call) &&
			actorspec.MapGet(ctrl.Slots, call) == 2 &&
			actorspec.MapGet(ctrl.ExpectsStream, call) &&
			!actorspec.MapGet(ctrl.StreamStarted, call) &&
			actorspec.MapGet(ctrl.ApprovedSteps, call) < ctrl.ModelStepSeq {
			actorspec.MapSet(&ctrl.Accounted, call, false)
		}
	}
	for call := range ctrl.Slots {
		if actorspec.MapGet(ctrl.Slots, call) == 2 &&
			actorspec.MapGet(ctrl.ExpectsStream, call) &&
			!actorspec.MapGet(ctrl.StreamStarted, call) &&
			actorspec.MapGet(ctrl.ApprovedSteps, call) < ctrl.ModelStepSeq &&
			head != call {
			actorspec.MapSet(&ctrl.Slots, call, 0)
		}
	}
	ctrl.InFlightNonHost = actorspec.MapTrueCount(ctrl.Accounted)
	if ctrl.InFlightNonHost > 0 {
		ctrl.PendingHostTools = actorspec.SeqRemove(ctrl.PendingHostTools, head)
		if len(ctrl.PendingHostTools) > 0 {
			next := actorspec.SeqHead(ctrl.PendingHostTools)
			if actorspec.MapGet(ctrl.DrainRequired, next) {
				ctrl.HostPhase = "NEED_FLUSH"
				s.WakeSelf("FlushHostBarrier", "next host tool requires flush")
			} else {
				ctrl.HostPhase = "READY_TO_EXEC"
				s.WakeSelf("RunHostTool", "next host tool ready")
			}
		} else {
			ctrl.HostPhase = "IDLE"
		}
		return FlushHostBarrierResponse{Ready: false, Reason: "other tool calls are still in flight"}
	} else {
		ctrl.HostPhase = "READY_TO_EXEC"
		s.WakeSelf("RunHostTool", "host barrier ready")
		return FlushHostBarrierResponse{Ready: true}
	}
}

//sofa:rpc method=OnRunHostTool req=RunHostToolRequest resp=RunHostToolResponse
func OnRunHostTool(s *actorspec.Ctx, ctrl *TurnGateCtrl, dom TurnGateDomain, eff TurnGateEffects, req RunHostToolRequest) RunHostToolResponse {
	s.SingleFlight()
	s.Require(ctrl.HostPhase == "READY_TO_EXEC")
	s.Require(len(ctrl.PendingHostTools) > 0)
	eff.ExecuteHostTool(actorspec.SeqHead(ctrl.PendingHostTools))
	ctrl.HostExecuted = true
	if ctrl.HandoffCheckpointReady && ctrl.InFlightNonHost == 0 {
		ctrl.HandoffPreempted = true
	}
	head := actorspec.SeqHead(ctrl.PendingHostTools)
	actorspec.MapSet(&ctrl.Slots, head, 4)
	ctrl.PendingHostTools = actorspec.SeqRemove(ctrl.PendingHostTools, head)
	if len(ctrl.PendingHostTools) > 0 {
		next := actorspec.SeqHead(ctrl.PendingHostTools)
		if actorspec.MapGet(ctrl.DrainRequired, next) {
			ctrl.HostPhase = "NEED_FLUSH"
			s.WakeSelf("FlushHostBarrier", "next host tool requires flush")
		} else {
			ctrl.HostPhase = "READY_TO_EXEC"
			s.WakeSelf("RunHostTool", "next host tool ready")
		}
	} else {
		ctrl.HostPhase = "IDLE"
	}
	return RunHostToolResponse{Executed: true}
}

func Inv_NoReservationStealing(ctrl *TurnGateCtrl) bool {
	return ctrl.ActiveReservations <= 1
}

func Inv_InFlightAccounting(ctrl *TurnGateCtrl) bool {
	return actorspec.Implies(ctrl.Accounted["call-par-a"] && ctrl.Accounted["call-par-b"], ctrl.InFlightNonHost == 2) &&
		actorspec.Implies(ctrl.Accounted["call-par-a"] && !ctrl.Accounted["call-par-b"], ctrl.InFlightNonHost == 1) &&
		actorspec.Implies(!ctrl.Accounted["call-par-a"] && ctrl.Accounted["call-par-b"], ctrl.InFlightNonHost == 1) &&
		actorspec.Implies(!ctrl.Accounted["call-par-a"] && !ctrl.Accounted["call-par-b"], ctrl.InFlightNonHost == 0)
}

func Inv_DualObserverMonotonicDeny(ctrl *TurnGateCtrl) bool {
	return actorspec.Implies(ctrl.DenySeen, ctrl.Decision == "DENY")
}

func Inv_AtMostOnceQuotaCharge(ctrl *TurnGateCtrl) bool {
	return ctrl.QuotaCharges <= 1
}

func Inv_HostToolCausalBarrier(ctrl *TurnGateCtrl) bool {
	return actorspec.Implies(ctrl.HostExecuted, ctrl.Flushed)
}

func Live_OrphanReclaimAndHandoffProgress(ctrl *TurnGateCtrl) bool {
	return actorspec.Always(actorspec.Implies(
		ctrl.HandoffCheckpointReady && ctrl.InFlightNonHost == 0 && ctrl.HostPhase == "READY_TO_EXEC" && len(ctrl.PendingHostTools) > 0,
		actorspec.Eventually(ctrl.HandoffPreempted || ctrl.InFlightNonHost != 0))) &&
		actorspec.Always(actorspec.Implies(
			ctrl.HostPhase == "NEED_FLUSH" && len(ctrl.PendingHostTools) > 0 &&
				ctrl.Slots["call-par-a"] == 2 && ctrl.ExpectsStream["call-par-a"] && !ctrl.StreamStarted["call-par-a"] && ctrl.ApprovedSteps["call-par-a"] < ctrl.ModelStepSeq && actorspec.SeqHead(ctrl.PendingHostTools) != "call-par-a",
			actorspec.Eventually(ctrl.Slots["call-par-a"] != 2))) &&
		actorspec.Always(actorspec.Implies(
			ctrl.HostPhase == "NEED_FLUSH" && len(ctrl.PendingHostTools) > 0 &&
				ctrl.Slots["call-par-b"] == 2 && ctrl.ExpectsStream["call-par-b"] && !ctrl.StreamStarted["call-par-b"] && ctrl.ApprovedSteps["call-par-b"] < ctrl.ModelStepSeq && actorspec.SeqHead(ctrl.PendingHostTools) != "call-par-b",
			actorspec.Eventually(ctrl.Slots["call-par-b"] != 2)))
}
