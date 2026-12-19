package turngate

import (
	"slices"

	"github.com/lonegunmanb/sofa/nib/session/gen/turngate/domain"
)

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

type ObserveModelStepRequest struct{}

type ObserveModelStepResponse struct {
	ModelStepSeq int64 `json:"model_step_seq"`
}

type TurnResultRequest struct{}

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

type FlushHostBarrierRequest struct{}

type FlushHostBarrierResponse struct {
	Ready  bool   `json:"ready"`
	Reason string `json:"reason,omitempty"`
}

type RunHostToolRequest struct{}

type RunHostToolResponse struct {
	Executed bool `json:"executed"`
}

// TurnGateDomain is the persisted decision state of the generated actor. It
// embeds the slice-235 pure configuration plus the correlated slots and the
// last decision so the hand-written logic never carries hidden state.
type TurnGateDomain struct {
	Config          domain.TurnGateDomain        `json:"config"`
	Slots           []domain.InFlightSlot        `json:"slots,omitempty"`
	LastDecision    domain.ReadOnlyDecision      `json:"last_decision,omitempty"`
	BarrierPolicy   domain.HostToolBarrierPolicy `json:"barrier_policy,omitempty"`
	PendingAdvisory string                       `json:"pending_advisory,omitempty"`
}

// Clone deep-copies every reference-bearing field so one turn can never alias
// the committed snapshot.
func (d TurnGateDomain) Clone() TurnGateDomain {
	out := d
	out.Config = cloneConfig(d.Config)
	out.Slots = cloneSlots(d.Slots)
	return out
}

func cloneConfig(in domain.TurnGateDomain) domain.TurnGateDomain {
	out := in
	out.Manifest.Builtins = cloneBuiltins(in.Manifest.Builtins)
	out.Manifest.HostTools = cloneHostTools(in.Manifest.HostTools)
	out.Manifest.MCPReadOnlyWhitelist = slices.Clone(in.Manifest.MCPReadOnlyWhitelist)
	return out
}

func cloneBuiltins(in []domain.BuiltinToolSpec) []domain.BuiltinToolSpec {
	if in == nil {
		return nil
	}
	out := make([]domain.BuiltinToolSpec, len(in))
	for i, spec := range in {
		spec.PathArgKeys = slices.Clone(spec.PathArgKeys)
		out[i] = spec
	}
	return out
}

func cloneHostTools(in []domain.HostToolSpec) []domain.HostToolSpec {
	if in == nil {
		return nil
	}
	out := make([]domain.HostToolSpec, len(in))
	for i, spec := range in {
		spec.PathArgKeys = slices.Clone(spec.PathArgKeys)
		out[i] = spec
	}
	return out
}

func cloneSlots(in []domain.InFlightSlot) []domain.InFlightSlot {
	if in == nil {
		return nil
	}
	out := make([]domain.InFlightSlot, len(in))
	for i, slot := range in {
		slot.SubjectKeys = slices.Clone(slot.SubjectKeys)
		slot.ArgumentHashes = slices.Clone(slot.ArgumentHashes)
		slot.BoundIDs = slices.Clone(slot.BoundIDs)
		out[i] = slot
	}
	return out
}

// TurnGateLogic is the production decision boundary wired to the slice-235
// pure domain helpers. The optional configuration seeds the persisted domain
// configuration when the actor starts from a zero domain snapshot.
type TurnGateLogic struct {
	cfg domain.TurnGateDomain
}

var _ TurnGateDomainLogic = (*TurnGateLogic)(nil)

// NewTurnGateLogic returns logic that starts with an empty failure-closed
// domain configuration (read-only mode disabled, empty manifest).
func NewTurnGateLogic() *TurnGateLogic {
	return &TurnGateLogic{}
}

// NewTurnGateLogicWithConfig returns logic seeded with a manifest and
// read-only configuration. It is the test/production seam for configured turns.
func NewTurnGateLogicWithConfig(cfg domain.TurnGateDomain) *TurnGateLogic {
	return &TurnGateLogic{cfg: cloneConfig(cfg)}
}

// IsActorDomainLogic marks the type as generated-actor domain logic.
func (*TurnGateLogic) IsActorDomainLogic() {}

func (l *TurnGateLogic) effectiveConfig(dom TurnGateDomain) domain.TurnGateDomain {
	if hasDomainConfig(dom.Config) {
		return dom.Config
	}
	return l.cfg
}

func hasDomainConfig(cfg domain.TurnGateDomain) bool {
	return cfg.ReadOnly ||
		cfg.PauseRequested ||
		cfg.Paused ||
		cfg.ReadOnlyExecMode != "" ||
		cfg.WorkDir != "" ||
		len(cfg.Manifest.Builtins) > 0 ||
		len(cfg.Manifest.HostTools) > 0 ||
		len(cfg.Manifest.MCPReadOnlyWhitelist) > 0
}

func (l *TurnGateLogic) ObservePre(ctrl TurnGateCtrl, dom TurnGateDomain, req ObservePreRequest) (TurnGateDomain, ObservePreOutcome, ObservePreResponse, error) {
	cfg := l.effectiveConfig(dom)
	decision := evaluatePreDecision(cfg, ctrl, req)
	dom.LastDecision = decision
	dom = observe(dom, cfg, ctrl, domain.ObservationKindPreTool, domain.ObservationChannelHook, req.ToolCall)
	if !decision.Allowed {
		return dom, ObservePreDeny, ObservePreResponse{Decision: "DENY"}, nil
	}
	return dom, ObservePreAllow, ObservePreResponse{Decision: "ALLOW"}, nil
}

func evaluatePreDecision(cfg domain.TurnGateDomain, ctrl TurnGateCtrl, req ObservePreRequest) domain.ReadOnlyDecision {
	strictDeny := req.Decision == "DENY" || ctrl.DenySeen || ctrl.Decision == "DENY"
	if !cfg.ReadOnly {
		if strictDeny {
			return domain.ReadOnlyDecision{Allowed: false, Code: "STRICT_DENY"}
		}
		return domain.ReadOnlyDecision{Allowed: true, Code: "NOT_READ_ONLY"}
	}
	spec := domain.LookupTool(cfg.Manifest, req.ToolCall)
	decision := domain.EvaluateReadOnlyPolicy(cfg.Manifest, domain.ReadOnlyRequest{
		ToolName:                req.ToolCall,
		Category:                spec.Category,
		ReadOnlyExecMode:        cfg.ReadOnlyExecMode,
		PauseRequested:          cfg.PauseRequested,
		Paused:                  cfg.Paused,
		ReadOnlyReservationHeld: ctrl.ActiveReservations > 0,
	})
	if strictDeny {
		decision.Allowed = false
		decision = domain.ApplyReadOnlyQuotaRollback(decision, ctrl.ActiveReservations > 0)
	}
	return decision
}

func observe(dom TurnGateDomain, cfg domain.TurnGateDomain, ctrl TurnGateCtrl, kind domain.ObservationKind, channel domain.ObservationChannel, toolCall string) TurnGateDomain {
	slots, _ := domain.CorrelateObservation(cfg, dom.Slots, domain.ToolObservation{
		Kind:         kind,
		Channel:      channel,
		ToolCallID:   toolCall,
		ToolName:     toolCall,
		ApprovedStep: ctrl.ModelStepSeq,
		ModelStepSeq: ctrl.ModelStepSeq,
	})
	dom.Slots = slots
	return dom
}

func (l *TurnGateLogic) ObserveStreamStart(ctrl TurnGateCtrl, dom TurnGateDomain, req ObserveStreamStartRequest) (TurnGateDomain, ObserveStreamStartResponse, error) {
	dom = observe(dom, l.effectiveConfig(dom), ctrl, domain.ObservationKindStreamStart, domain.ObservationChannelStream, req.ToolCall)
	return dom, ObserveStreamStartResponse{Accepted: ctrl.Slots[req.ToolCall] == 2}, nil
}

func (l *TurnGateLogic) ObserveStreamComplete(ctrl TurnGateCtrl, dom TurnGateDomain, req ObserveStreamCompleteRequest) (TurnGateDomain, ObserveStreamCompleteResponse, error) {
	dom = observe(dom, l.effectiveConfig(dom), ctrl, domain.ObservationKindStreamComplete, domain.ObservationChannelStream, req.ToolCall)
	return dom, ObserveStreamCompleteResponse{Completed: ctrl.Slots[req.ToolCall] == 3}, nil
}

func (l *TurnGateLogic) ObservePost(ctrl TurnGateCtrl, dom TurnGateDomain, req ObservePostRequest) (TurnGateDomain, ObservePostResponse, error) {
	dom = observe(dom, l.effectiveConfig(dom), ctrl, domain.ObservationKindStreamComplete, domain.ObservationChannelHook, req.ToolCall)
	return dom, ObservePostResponse{Recorded: ctrl.Slots[req.ToolCall] != 0}, nil
}

func (l *TurnGateLogic) ObserveModelStep(ctrl TurnGateCtrl, dom TurnGateDomain, _ ObserveModelStepRequest) (TurnGateDomain, ObserveModelStepResponse, error) {
	return dom, ObserveModelStepResponse{ModelStepSeq: ctrl.ModelStepSeq + 1}, nil
}

func (l *TurnGateLogic) TurnResult(_ TurnGateCtrl, dom TurnGateDomain, _ TurnResultRequest) (TurnGateDomain, TurnResultResponse, error) {
	dom.Slots = nil
	return dom, TurnResultResponse{Completed: true}, nil
}

func (l *TurnGateLogic) AdmitHostTool(_ TurnGateCtrl, dom TurnGateDomain, req AdmitHostToolRequest) (TurnGateDomain, AdmitHostToolResponse, error) {
	dom.BarrierPolicy = domain.HostToolBarrierPolicyFor(l.effectiveConfig(dom).Manifest, req.ToolCall)
	return dom, AdmitHostToolResponse{Queued: true}, nil
}
