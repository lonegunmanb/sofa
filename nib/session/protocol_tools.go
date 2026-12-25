package session

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	nibspec "github.com/lonegunmanb/sofa/nib/spec"
	toolruntime "github.com/lonegunmanb/sofa/nib/tool/runtime"
)

const (
	ToolSofaCheckpoint      = "sofa_checkpoint"
	ToolSofaPause           = "sofa_pause"
	ToolSofaCompleteWork    = "sofa_complete_work"
	ToolSofaRequestDecision = "sofa_request_decision"
	ToolSofaPauseForHuman   = "sofa_pause_for_human"
	ToolSofaEscalate        = "sofa_escalate"
	ToolSofaPostMessage     = "sofa_post_message"
)

// WorkProtocolOptions configures which Work protocol tools are mounted and how they validate.
type WorkProtocolOptions struct {
	HasCustomTerminate      bool
	AgentEscalatedFallbacks []string
	WritablePaths           []string
	// HostWorkspaceDir is the host-side Git workspace root. It is non-empty only for host-mode
	// sessions, where the Windows-only sofa_git_chmod tool can stage index modes.
	HostWorkspaceDir string
	// SessionRole is the phase role ("worker" for Work, "qc" for read-only QC). The executable-mode
	// tool refuses to mount in a QC role.
	SessionRole string
	// HostOS overrides runtime.GOOS so host-platform gating is deterministic in unit tests.
	HostOS func() string
	// GitExecutableMode records executable bits in the host Git index. Nil disables sofa_git_chmod.
	GitExecutableMode GitExecutableModeSetter
	// GitignoreHost edits the workspace .gitignore on the host side. Nil disables sofa_gitignore.
	GitignoreHost GitignoreHost
	// GitignoreWorkspaceDir is the host-side workspace whose .gitignore the tool may read or edit.
	GitignoreWorkspaceDir string
	// PreviousEpoch is the read-only previous-baseline descriptor. The sofa host extension mounts
	// the inspection tools when it is non-nil; the substrate itself stays Git-agnostic.
	PreviousEpoch *PreviousEpochReference
	// ExtraTools optionally mounts domain-specific host tools (for example sofa_qc_list_issues)
	// into the Work session.
	ExtraTools func(gates *GateController) ([]runtime.HostToolSpec, map[string]runtime.ToolHandler)
}

// GitExecutableModeSetter records a Git executable bit without touching `.git`
// from the Agent side. *git.CLIAdapter implements it; tests inject a fake.
type GitExecutableModeSetter interface {
	SetExecutableMode(ctx context.Context, workspaceDir string, paths []string, executable bool) error
}

// GitignoreHost reads and edits the workspace `.gitignore` on the host side.
// *git.CLIAdapter implements it; tests inject a fake.
type GitignoreHost interface {
	ReadGitignore(ctx context.Context, workspaceDir string) (nibspec.GitignoreReadResult, error)
	UpdateGitignore(ctx context.Context, workspaceDir, action string, patterns []string) (nibspec.GitignoreUpdateResult, error)
}

// WorkProtocolExtension contributes domain-specific host tools to Work sessions.
// sofa registers git_chmod and gitignore; r42 can register its own tools.
type WorkProtocolExtension interface {
	ContributeWorkProtocolTools(gates *GateController, opts WorkProtocolOptions) ([]runtime.HostToolSpec, map[string]runtime.ToolHandler)
}

var (
	workProtocolExtensionMu sync.RWMutex
	workProtocolExtensions  []WorkProtocolExtension
)

// RegisterWorkProtocolExtension appends ext to the Work-session tool extensions.
// Registration is intended for init-time wiring; it is safe for concurrent use.
func RegisterWorkProtocolExtension(ext WorkProtocolExtension) {
	if ext == nil {
		return
	}
	workProtocolExtensionMu.Lock()
	workProtocolExtensions = append(workProtocolExtensions, ext)
	workProtocolExtensionMu.Unlock()
}

func registeredWorkProtocolExtensions() []WorkProtocolExtension {
	workProtocolExtensionMu.RLock()
	defer workProtocolExtensionMu.RUnlock()
	return append([]WorkProtocolExtension(nil), workProtocolExtensions...)
}

// IsReadOnlyQCSessionRole reports whether role denotes the read-only QC phase.
func IsReadOnlyQCSessionRole(role string) bool { return isReadOnlyQCSessionRole(role) }

// DecodeStrictJSONObject forwards to the protocol decoder for domain extensions.
func DecodeStrictJSONObject(raw []byte, dst any) error { return decodeStrictJSONObject(raw, dst) }

// ModelProtocolRejection renders the shared model-facing rejection envelope.
func ModelProtocolRejection(message string) runtime.ToolOutput {
	return modelProtocolRejection(message)
}

// ModelAcceptedJSON renders the shared model-facing acceptance envelope.
func ModelAcceptedJSON(payload any) runtime.ToolOutput { return modelAcceptedJSON(payload) }

// MustMarshalSchema marshals a tool JSON schema, matching the built-in tools.
func MustMarshalSchema(schema map[string]any) []byte { return mustMarshalSchema(schema) }

func isRemediableWorkspaceFailure(err error) bool {
	var remediable interface{ RemediableWorkspaceFailure() bool }
	if !errors.As(err, &remediable) {
		return false
	}
	return remediable.RemediableWorkspaceFailure()
}

// WorkProtocolTools builds HostToolSpecs and gated ToolHandlers for a Work session.
func WorkProtocolTools(gates *GateController, opts WorkProtocolOptions) ([]runtime.HostToolSpec, map[string]runtime.ToolHandler) {
	if gates != nil && strings.TrimSpace(opts.SessionRole) != "" {
		gates.SetSessionRole(opts.SessionRole)
	}
	specs, handlers := baseWorkProtocolTools(gates, opts)

	if len(opts.AgentEscalatedFallbacks) > 0 {
		specs = append(specs, runtime.HostToolSpec{
			Name:                 ToolSofaEscalate,
			Description:          "Escalate to a declared upstream fallback worker when the current task cannot proceed without upstream changes.",
			ParametersJSONSchema: escalateSchemaJSON(),
			RequiresNonHostDrain: true,
		})
		handlers[ToolSofaEscalate] = gates.WrapHostTool(ToolSofaEscalate, HostToolHandoff, "", escalateHandler(gates, opts.AgentEscalatedFallbacks))
	}

	for _, ext := range registeredWorkProtocolExtensions() {
		extSpecs, extHandlers := ext.ContributeWorkProtocolTools(gates, opts)
		specs = append(specs, extSpecs...)
		for name, handler := range extHandlers {
			handlers[name] = handler
		}
	}

	if opts.ExtraTools != nil {
		extraSpecs, extraHandlers := opts.ExtraTools(gates)
		specs = append(specs, extraSpecs...)
		for name, handler := range extraHandlers {
			handlers[name] = handler
		}
	}
	if gates != nil {
		gates.RegisterHostToolSpecs(specs)
	}

	return specs, handlers
}

func baseWorkProtocolTools(gates *GateController, opts WorkProtocolOptions) ([]runtime.HostToolSpec, map[string]runtime.ToolHandler) {
	specs := make([]runtime.HostToolSpec, 0, 10)
	handlers := make(map[string]runtime.ToolHandler, 10)

	specs = append(specs, runtime.HostToolSpec{
		Name:                 ToolSofaCheckpoint,
		Description:          "Persist a structured progress diary and workspace checkpoint before continuing or handing off.",
		ParametersJSONSchema: checkpointSchemaJSON(),
		RequiresNonHostDrain: true,
	})
	handlers[ToolSofaCheckpoint] = gates.WrapHostTool(ToolSofaCheckpoint, HostToolCheckpoint, "", checkpointHandler(gates, opts.WritablePaths))

	specs = append(specs, runtime.HostToolSpec{
		Name:                 ToolSofaPause,
		Description:          "Hand control back to the run controller after it requested a pause: persist a structured progress diary and workspace checkpoint, then stop.",
		ParametersJSONSchema: checkpointSchemaJSON(),
		RequiresNonHostDrain: true,
	})
	handlers[ToolSofaPause] = gates.WrapHostTool(ToolSofaPause, HostToolHandoff, "", pauseHandler(gates, opts.WritablePaths))

	if !opts.HasCustomTerminate {
		specs = append(specs, runtime.HostToolSpec{
			Name:                 ToolSofaCompleteWork,
			Description:          "Signal that all requested work is complete and ready for gatekeeper/QC verification.",
			ParametersJSONSchema: completeWorkSchemaJSON(),
			RequiresNonHostDrain: true,
		})
		handlers[ToolSofaCompleteWork] = gates.WrapHostTool(ToolSofaCompleteWork, HostToolCompleteWork, "", completeWorkHandler(gates, opts.WritablePaths))
	}

	specs = append(specs, runtime.HostToolSpec{
		Name:                 ToolSofaRequestDecision,
		Description:          "Pause execution to ask the human operator a structured decision question.",
		ParametersJSONSchema: requestDecisionSchemaJSON(),
		RequiresNonHostDrain: true,
	})
	handlers[ToolSofaRequestDecision] = gates.WrapHostTool(ToolSofaRequestDecision, HostToolHandoff, "", requestDecisionHandler(gates))

	specs = append(specs, runtime.HostToolSpec{
		Name:                 ToolSofaPauseForHuman,
		Description:          "Pause execution and hand control back to the human operator after addressing their interjection.",
		ParametersJSONSchema: pauseForHumanSchemaJSON(),
		RequiresNonHostDrain: true,
	})
	handlers[ToolSofaPauseForHuman] = gates.WrapHostTool(ToolSofaPauseForHuman, HostToolHandoff, "", pauseForHumanHandler(gates))

	specs = append(specs, runtime.HostToolSpec{
		Name:                 ToolSofaPostMessage,
		Description:          "Reply to the human operator on the node board without ending the turn. Use this to answer human messages before completing work.",
		ParametersJSONSchema: postMessageSchemaJSON(),
	})
	handlers[ToolSofaPostMessage] = gates.WrapHostTool(ToolSofaPostMessage, HostToolBoardReply, "", postMessageHandler(gates))

	return specs, handlers
}

// RequestDecisionToolSpec returns the HostToolSpec for sofa_request_decision so domain
// negotiation or custom phases can mount it alongside their own protocol tools.
func RequestDecisionToolSpec() runtime.HostToolSpec {
	return runtime.HostToolSpec{
		Name:                 ToolSofaRequestDecision,
		Description:          "Pause execution to ask the human operator a structured decision question.",
		ParametersJSONSchema: requestDecisionSchemaJSON(),
		RequiresNonHostDrain: true,
	}
}

// RequestDecisionHandler returns the ungated handler for sofa_request_decision.
func RequestDecisionHandler(gates *GateController) runtime.ToolHandler {
	return requestDecisionHandler(gates)
}

// ArbitratorOpinionState records the single normalized opinion accepted in an arbitration turn.
type ArbitratorOpinionState struct {
	mu         sync.Mutex
	opinion    ArbitratorOpinion
	hasOpinion bool
	turnDone   bool
}

// Opinion returns a defensive copy of the accepted expert opinion.
func (s *ArbitratorOpinionState) Opinion() (ArbitratorOpinion, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.hasOpinion {
		return ArbitratorOpinion{}, false
	}
	op := s.opinion
	op.FailedCriteria = slices.Clone(s.opinion.FailedCriteria)
	op.Evidence = slices.Clone(s.opinion.Evidence)
	return op, true
}

// TurnDone reports whether a valid opinion was accepted.
func (s *ArbitratorOpinionState) TurnDone() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.turnDone
}

// ArbitratorProtocolTools mounts the single read-only expert opinion tool. The host-assigned
// expertRole always overrides whatever the model reports for expert_role.
func ArbitratorProtocolTools(
	gates *GateController,
	criteria map[string]string,
	expertRole string,
) ([]runtime.HostToolSpec, map[string]runtime.ToolHandler, *ArbitratorOpinionState) {
	state := &ArbitratorOpinionState{}
	specs := []runtime.HostToolSpec{{
		Name:                 ArbitratorOpinionToolName,
		Description:          "Submit your structured, read-only expert opinion on the disputed QC verdict. verdict must be overrule_qc (with file:line evidence and no failed_criteria) or uphold_qc (with failed_criteria and a remediation_plan).",
		ParametersJSONSchema: arbitratorOpinionSchemaJSON(),
		RequiresNonHostDrain: true,
	}}
	handlers := map[string]runtime.ToolHandler{
		ArbitratorOpinionToolName: gates.WrapHostTool(
			ArbitratorOpinionToolName,
			HostToolHandoff,
			"",
			arbitratorOpinionHandler(gates, criteria, expertRole, state),
		),
	}
	if gates != nil {
		gates.RegisterHostToolSpecs(specs)
	}
	return specs, handlers, state
}

func arbitratorOpinionHandler(
	gates *GateController,
	criteria map[string]string,
	expertRole string,
	state *ArbitratorOpinionState,
) runtime.ToolHandler {
	return func(_ context.Context, call runtime.ToolInvocation) (runtime.ToolOutput, error) {
		var req ArbitratorOpinion
		if err := decodeStrictJSONObject(call.ArgumentsJSON, &req); err != nil {
			gates.recordRejectedHandoff()
			return modelProtocolRejection(fmt.Sprintf("invalid %s arguments: %v", ArbitratorOpinionToolName, err)), nil
		}
		req.ExpertRole = expertRole
		op, err := ValidateArbitratorOpinion(req, criteria)
		if err != nil {
			gates.recordRejectedHandoff()
			return modelProtocolRejection(err.Error()), nil
		}
		op.ExpertRole = expertRole

		state.mu.Lock()
		state.opinion = op
		state.hasOpinion = true
		state.turnDone = true
		state.mu.Unlock()

		gates.completeRound(PhaseOutcome{
			Status:  OutcomeSucceeded,
			Summary: op.Summary,
		})
		return modelAcceptedJSON(map[string]any{
			"accepted":        true,
			"expert_role":     op.ExpertRole,
			"verdict":         op.Verdict,
			"failed_criteria": op.FailedCriteria,
		}), nil
	}
}

// WrapCustomTerminateHandler wraps a custom terminate tool binding so Executor.Invoke's
// Accepted flag and ValidateWorkspaceForHandoff are checked before setting roundComplete.
func WrapCustomTerminateHandler(gates *GateController, exec *toolruntime.Executor, binding toolruntime.ToolBinding, quotaKey string, writablePaths []string) runtime.ToolHandler {
	if gates != nil {
		gates.RegisterHostToolSpec(runtime.HostToolSpec{
			Name:                 binding.EffectiveName(),
			RequiresNonHostDrain: true,
		})
	}
	return gates.WrapHostTool(binding.EffectiveName(), HostToolCustomTerminate, quotaKey, func(ctx context.Context, call runtime.ToolInvocation) (runtime.ToolOutput, error) {
		if exec == nil {
			msg := fmt.Sprintf("tool executor is not configured for terminate tool %q", binding.EffectiveName())
			return runtime.ToolOutput{
				ResultType:       runtime.HostToolResultFailure,
				TextResultForLLM: msg,
				HandlerError:     msg,
			}, nil
		}
		obsCtx := toolruntime.WithToolOutputObserver(ctx, call.ToolCallID, func(chunk toolruntime.ToolOutputChunk) {
			gates.EmitToolOutput(chunk.CallID, chunk.ToolName, chunk.Text)
		})
		res, err := exec.Invoke(obsCtx, binding, call.ArgumentsJSON)
		if err != nil {
			return res.ToolOutput, err
		}
		if res.ToolOutput.HandlerError != "" {
			return res.ToolOutput, nil
		}
		if !res.Accepted {
			gates.recordRejectedHandoff()
			return res.ToolOutput, nil
		}

		unauth, valErr := gates.hooks.ValidateWorkspaceForHandoff(ctx)
		if valErr != nil {
			guidance := gates.RecordRemediableWorkspaceFailure(isRemediableWorkspaceFailure(valErr)).Guidance()
			return runtime.ToolOutput{
				ResultType:       runtime.HostToolResultFailure,
				TextResultForLLM: appendRemediationGuidance(valErr.Error(), guidance),
				HandlerError:     valErr.Error(),
			}, nil
		}
		if len(unauth) > 0 {
			gates.recordRejectedHandoff()
			guidance := gates.RecordRemediableWorkspaceFailure(true).Guidance()
			return modelProtocolRejection(appendRemediationGuidance(formatUnauthorizedPathsMsg(unauth, writablePaths), guidance)), nil
		}

		gates.completeRound(PhaseOutcome{
			Status:     OutcomeSucceeded,
			Summary:    string(res.OutputJSON),
			ResultJSON: append([]byte(nil), res.OutputJSON...),
		})
		return res.ToolOutput, nil
	})
}

func checkpointHandler(gates *GateController, writablePaths []string) runtime.ToolHandler {
	return func(ctx context.Context, call runtime.ToolInvocation) (runtime.ToolOutput, error) {
		var diary DiaryInput
		if err := decodeStrictJSONObject(call.ArgumentsJSON, &diary); err != nil {
			return modelProtocolRejection(fmt.Sprintf("invalid %s arguments: %v", ToolSofaCheckpoint, err)), nil
		}
		if diary.Completed == nil || diary.NextSteps == nil {
			return modelProtocolRejection(fmt.Sprintf("%s requires both completed and next_steps arrays", ToolSofaCheckpoint)), nil
		}
		if err := diary.Validate(); err != nil {
			return modelProtocolRejection(err.Error()), nil
		}

		unauth, err := gates.hooks.ValidateWorkspaceForHandoff(ctx)
		if err != nil {
			// Only workspace-limit rejections are Agent-fixable; a host-side failure (for example a
			// rejected git push) must escalate to the human operator instead of granting grace calls.
			guidance := gates.RecordRemediableWorkspaceFailure(isRemediableWorkspaceFailure(err)).Guidance()
			return runtime.ToolOutput{
				ResultType:       runtime.HostToolResultFailure,
				TextResultForLLM: appendRemediationGuidance(fmt.Sprintf("workspace validation error: %v", err), guidance),
				HandlerError:     err.Error(),
			}, nil
		}
		if len(unauth) > 0 {
			guidance := gates.RecordRemediableWorkspaceFailure(true).Guidance()
			return modelProtocolRejection(appendRemediationGuidance(formatUnauthorizedPathsMsg(unauth, writablePaths), guidance)), nil
		}

		result, err := requestCheckpoint(ctx, gates.hooks, diary)
		if err != nil {
			// A push/repository failure is not fixable from inside the workspace, so only a typed
			// workspace-limit rejection raised through this path earns the remediation budget.
			guidance := gates.RecordRemediableWorkspaceFailure(isRemediableWorkspaceFailure(err)).Guidance()
			return runtime.ToolOutput{
				ResultType:       runtime.HostToolResultFailure,
				TextResultForLLM: appendRemediationGuidance(fmt.Sprintf("checkpoint failed: %v", err), guidance),
				HandlerError:     err.Error(),
			}, nil
		}

		report := gates.completeCheckpoint(diary, result)
		gates.OnCheckpointPersisted()
		return modelAcceptedJSON(checkpointAcceptedPayload(report)), nil
	}
}

// pauseHandler implements the cooperative pause hand-off. It is the pause-gate escape hatch, so it
// must persist exactly what sofa_checkpoint would (the same workspace validation, the same diary
// accounting) but it only runs while the controller is actually waiting for the pause; otherwise it
// would let the Agent abandon a run it was never asked to abandon.
func pauseHandler(gates *GateController, writablePaths []string) runtime.ToolHandler {
	return func(ctx context.Context, call runtime.ToolInvocation) (runtime.ToolOutput, error) {
		if !gates.PauseRequested() {
			return modelProtocolRejection(fmt.Sprintf("%s is only available after the controller requested a pause", ToolSofaPause)), nil
		}

		var diary DiaryInput
		if err := decodeStrictJSONObject(call.ArgumentsJSON, &diary); err != nil {
			return modelProtocolRejection(fmt.Sprintf("invalid %s arguments: %v", ToolSofaPause, err)), nil
		}
		if diary.Completed == nil || diary.NextSteps == nil {
			return modelProtocolRejection(fmt.Sprintf("%s requires both completed and next_steps arrays", ToolSofaPause)), nil
		}
		if err := diary.Validate(); err != nil {
			return modelProtocolRejection(err.Error()), nil
		}

		unauth, err := gates.hooks.ValidateWorkspaceForHandoff(ctx)
		if err != nil {
			// The pause gate grants the same bounded repair budget as Gate 2, so a workspace-limit
			// rejection stays Agent-fixable while a host-side failure escalates to the human operator.
			guidance := gates.RecordRemediableWorkspaceFailure(isRemediableWorkspaceFailure(err)).Guidance()
			return runtime.ToolOutput{
				ResultType:       runtime.HostToolResultFailure,
				TextResultForLLM: appendRemediationGuidance(fmt.Sprintf("workspace validation error: %v", err), guidance),
				HandlerError:     err.Error(),
			}, nil
		}
		if len(unauth) > 0 {
			guidance := gates.RecordRemediableWorkspaceFailure(true).Guidance()
			return modelProtocolRejection(appendRemediationGuidance(formatUnauthorizedPathsMsg(unauth, writablePaths), guidance)), nil
		}

		if _, err := requestCheckpoint(ctx, gates.hooks, diary); err != nil {
			guidance := gates.RecordRemediableWorkspaceFailure(isRemediableWorkspaceFailure(err)).Guidance()
			return runtime.ToolOutput{
				ResultType:       runtime.HostToolResultFailure,
				TextResultForLLM: appendRemediationGuidance(fmt.Sprintf("checkpoint failed: %v", err), guidance),
				HandlerError:     err.Error(),
			}, nil
		}

		gates.completePause(diary)
		return modelAcceptedJSON(map[string]any{"accepted": true}), nil
	}
}

func completeWorkHandler(gates *GateController, writablePaths []string) runtime.ToolHandler {
	return func(ctx context.Context, call runtime.ToolInvocation) (runtime.ToolOutput, error) {
		var req struct {
			Summary string `json:"summary"`
		}
		if err := decodeStrictJSONObject(call.ArgumentsJSON, &req); err != nil {
			gates.recordRejectedHandoff()
			return modelProtocolRejection(fmt.Sprintf("invalid %s arguments: %v", ToolSofaCompleteWork, err)), nil
		}
		if strings.TrimSpace(req.Summary) == "" {
			gates.recordRejectedHandoff()
			return modelProtocolRejection("summary is required"), nil
		}

		unauth, err := gates.hooks.ValidateWorkspaceForHandoff(ctx)
		if err != nil {
			guidance := gates.RecordRemediableWorkspaceFailure(isRemediableWorkspaceFailure(err)).Guidance()
			return runtime.ToolOutput{
				ResultType:       runtime.HostToolResultFailure,
				TextResultForLLM: appendRemediationGuidance(fmt.Sprintf("workspace validation error: %v", err), guidance),
				HandlerError:     err.Error(),
			}, nil
		}
		if len(unauth) > 0 {
			gates.recordRejectedHandoff()
			guidance := gates.RecordRemediableWorkspaceFailure(true).Guidance()
			return modelProtocolRejection(appendRemediationGuidance(formatUnauthorizedPathsMsg(unauth, writablePaths), guidance)), nil
		}

		summary := strings.TrimSpace(req.Summary)
		gates.completeRound(PhaseOutcome{
			Status:  OutcomeSucceeded,
			Summary: summary,
		})
		return modelAcceptedJSON(map[string]any{
			"accepted": true,
			"summary":  summary,
		}), nil
	}
}

func requestDecisionHandler(gates *GateController) runtime.ToolHandler {
	return func(_ context.Context, call runtime.ToolInvocation) (runtime.ToolOutput, error) {
		var req DecisionRequest
		if err := decodeStrictJSONObject(call.ArgumentsJSON, &req); err != nil {
			gates.recordRejectedHandoff()
			return modelProtocolRejection(fmt.Sprintf("invalid %s arguments: %v", ToolSofaRequestDecision, err)), nil
		}
		if err := req.NormalizeAndValidate(true, false); err != nil {
			gates.recordRejectedHandoff()
			return modelProtocolRejection(err.Error()), nil
		}
		copied := req
		gates.completeRound(PhaseOutcome{
			Status:          OutcomeWaitingHuman,
			DecisionRequest: &copied,
		})
		return modelAcceptedJSON(map[string]any{
			"accepted": true,
			"question": req.Question,
		}), nil
	}
}

func pauseForHumanHandler(gates *GateController) runtime.ToolHandler {
	return func(_ context.Context, call runtime.ToolInvocation) (runtime.ToolOutput, error) {
		var req struct {
			Reason string `json:"reason"`
		}
		if err := decodeStrictJSONObject(call.ArgumentsJSON, &req); err != nil {
			gates.recordRejectedHandoff()
			return modelProtocolRejection(fmt.Sprintf("invalid %s arguments: %v", ToolSofaPauseForHuman, err)), nil
		}
		reason := strings.TrimSpace(req.Reason)
		if reason == "" {
			gates.recordRejectedHandoff()
			return modelProtocolRejection("reason is required"), nil
		}
		gates.completeRound(PhaseOutcome{
			Status:      OutcomeWaitingHuman,
			PauseReason: reason,
		})
		return modelAcceptedJSON(map[string]any{
			"accepted": true,
			"reason":   reason,
		}), nil
	}
}

// postMessageHandler replies to the human operator on the node board. It persists through the board
// hooks, clears the unreplied-message hard gate, and returns a normal success output so the turn
// keeps going.
func postMessageHandler(gates *GateController) runtime.ToolHandler {
	return func(ctx context.Context, call runtime.ToolInvocation) (runtime.ToolOutput, error) {
		var req struct {
			Message string `json:"message"`
		}
		if err := decodeStrictJSONObject(call.ArgumentsJSON, &req); err != nil {
			return modelProtocolRejection(fmt.Sprintf("invalid %s arguments: %v", ToolSofaPostMessage, err)), nil
		}
		message := strings.TrimSpace(req.Message)
		if message == "" {
			return modelProtocolRejection("message is required"), nil
		}
		// Snapshot the acknowledgement boundary before persistence: concurrent drains may deliver a
		// newer human message while the board hook is in flight, and this reply cannot answer it.
		ack := gates.boardReplyBoundary()
		if err := gates.boardHooks.PostBoardMessage(ctx, message); err != nil {
			return runtime.ToolOutput{
				ResultType:       runtime.HostToolResultFailure,
				TextResultForLLM: fmt.Sprintf("board reply failed: %v", err),
				HandlerError:     err.Error(),
			}, nil
		}
		gates.acceptBoardReply(ack)
		gates.emitEvents([]runtime.Event{{Kind: runtime.EventBoardMessage, Text: message}})
		return modelAcceptedJSON(map[string]any{
			"accepted": true,
			"message":  message,
		}), nil
	}
}

func escalateHandler(gates *GateController, allowedFallbacks []string) runtime.ToolHandler {
	return func(_ context.Context, call runtime.ToolInvocation) (runtime.ToolOutput, error) {
		var req EscalationRequest
		if err := decodeStrictJSONObject(call.ArgumentsJSON, &req); err != nil {
			gates.recordRejectedHandoff()
			return modelProtocolRejection(fmt.Sprintf("invalid %s arguments: %v", ToolSofaEscalate, err)), nil
		}
		if err := req.Validate(); err != nil {
			gates.recordRejectedHandoff()
			return modelProtocolRejection(err.Error()), nil
		}
		req.FallbackName = strings.TrimSpace(req.FallbackName)
		req.Summary = strings.TrimSpace(req.Summary)

		if req.FallbackName == "" {
			if len(allowedFallbacks) == 1 {
				req.FallbackName = allowedFallbacks[0]
			} else {
				gates.recordRejectedHandoff()
				return modelProtocolRejection(fmt.Sprintf("fallback name is required when multiple agent_escalated fallbacks exist (%s)", strings.Join(allowedFallbacks, ", "))), nil
			}
		} else if !slices.Contains(allowedFallbacks, req.FallbackName) {
			gates.recordRejectedHandoff()
			return modelProtocolRejection(fmt.Sprintf("unknown agent_escalated fallback %q (allowed: %s)", req.FallbackName, strings.Join(allowedFallbacks, ", "))), nil
		}

		copied := req
		gates.completeRound(PhaseOutcome{
			Status:     OutcomeAgentEscalated,
			Summary:    req.Summary,
			Escalation: &copied,
		})
		return modelAcceptedJSON(map[string]any{
			"accepted": true,
			"fallback": req.FallbackName,
			"summary":  req.Summary,
		}), nil
	}
}

func decodeStrictJSONObject(raw []byte, dst any) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return fmt.Errorf("expected a JSON object")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return fmt.Errorf("unexpected trailing tokens after JSON object")
	}
	return nil
}

func formatUnauthorizedPathsMsg(unauthorized, writablePaths []string) string {
	allowed := "(none)"
	if len(writablePaths) > 0 {
		allowed = strings.Join(writablePaths, ", ")
	}
	return fmt.Sprintf(
		"workspace contains modified or untracked files outside writable_paths: [%s]; allowed writable_paths: [%s]. Move or remove unauthorized files before retrying.",
		strings.Join(unauthorized, ", "),
		allowed,
	)
}

func modelProtocolRejection(message string) runtime.ToolOutput {
	raw, _ := json.Marshal(struct {
		Accepted bool     `json:"accepted"`
		Issues   []string `json:"issues"`
	}{
		Accepted: false,
		Issues:   []string{message},
	})
	return runtime.ToolOutput{
		ResultType:       runtime.HostToolResultSuccess,
		TextResultForLLM: string(raw),
	}
}

func modelAcceptedJSON(payload any) runtime.ToolOutput {
	raw, _ := json.Marshal(payload)
	return runtime.ToolOutput{
		ResultType:       runtime.HostToolResultSuccess,
		TextResultForLLM: string(raw),
	}
}

func mustMarshalSchema(schema map[string]any) []byte {
	b, _ := json.Marshal(schema)
	return b
}

func checkpointSchemaJSON() []byte {
	return mustMarshalSchema(map[string]any{
		"type": "object",
		"properties": map[string]any{
			"completed":      map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"hypotheses":     map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"decisions":      map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"test_evidence":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"open_questions": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"next_steps":     map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
		},
		"required":             []string{"completed", "next_steps"},
		"additionalProperties": false,
	})
}

func completeWorkSchemaJSON() []byte {
	return mustMarshalSchema(map[string]any{
		"type": "object",
		"properties": map[string]any{
			"summary": map[string]any{"type": "string"},
		},
		"required":             []string{"summary"},
		"additionalProperties": false,
	})
}

func requestDecisionSchemaJSON() []byte {
	categories := make([]string, 0, len(DecisionModelCategories))
	for _, category := range DecisionModelCategories {
		categories = append(categories, string(category))
	}
	return mustMarshalSchema(map[string]any{
		"type": "object",
		"properties": map[string]any{
			"question": map[string]any{"type": "string"},
			"context": map[string]any{
				"type":        "string",
				"description": "Why this decision is needed now and what constrains it. Required, at least 8 characters.",
			},
			"category": map[string]any{
				"type":        "string",
				"enum":        categories,
				"description": "Machine-triageable classification. Use architecture when unsure.",
			},
			"tags": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"maxItems":    MaxDecisionTags,
				"description": "Up to 3 lowercase kebab-case labels, e.g. s3-zero-cred.",
			},
			"options":     map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "maxItems": MaxDecisionOptions},
			"recommended": map[string]any{"type": "string"},
			"recommended_reason": map[string]any{
				"type":        "string",
				"description": "One sentence explaining the recommendation so the operator can judge it.",
			},
			"option_hints": map[string]any{
				"type":                 "object",
				"additionalProperties": map[string]any{"type": "string"},
			},
			"widget_html": map[string]any{
				"type":        "string",
				"description": "Optional self-contained HTML preview; it is offloaded to the blob store before persistence.",
			},
			"requested_writable_paths": map[string]any{
				"type":     "array",
				"items":    map[string]any{"type": "string"},
				"maxItems": MaxWritablePathGrants,
				"description": "Optional workspace-relative paths you request temporary write access to. " +
					"The operator decides; you cannot grant paths yourself.",
			},
			"questions": map[string]any{
				"type":     "array",
				"maxItems": MaxDecisionQuestions,
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"id":           map[string]any{"type": "string"},
						"question":     map[string]any{"type": "string"},
						"options":      map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "maxItems": MaxDecisionOptions},
						"option_hints": map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}},
						"multi_select": map[string]any{"type": "boolean"},
					},
					"required":             []string{"id", "question"},
					"additionalProperties": false,
				},
			},
		},
		"required":             []string{"question", "context", "category"},
		"additionalProperties": false,
	})
}

func pauseForHumanSchemaJSON() []byte {
	return mustMarshalSchema(map[string]any{
		"type": "object",
		"properties": map[string]any{
			"reason": map[string]any{"type": "string"},
		},
		"required":             []string{"reason"},
		"additionalProperties": false,
	})
}

func postMessageSchemaJSON() []byte {
	return mustMarshalSchema(map[string]any{
		"type": "object",
		"properties": map[string]any{
			"message": map[string]any{
				"type":        "string",
				"description": "Reply text for the human operator. Markdown is allowed.",
			},
		},
		"required":             []string{"message"},
		"additionalProperties": false,
	})
}

func escalateSchemaJSON() []byte {
	return mustMarshalSchema(map[string]any{
		"type": "object",
		"properties": map[string]any{
			"fallback": map[string]any{"type": "string"},
			"summary":  map[string]any{"type": "string"},
		},
		"required":             []string{"summary"},
		"additionalProperties": false,
	})
}

func arbitratorOpinionSchemaJSON() []byte {
	return mustMarshalSchema(map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []string{"verdict", "summary"},
		"properties": map[string]any{
			"verdict": map[string]any{
				"type": "string",
				"enum": []string{ArbitratorVerdictOverruleQC, ArbitratorVerdictUpholdQC},
			},
			"failed_criteria": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"description": "Required for uphold_qc, forbidden for overrule_qc. Every key must exist in qc.criteria.",
			},
			"evidence": map[string]any{
				"type":        "array",
				"description": "Required for overrule_qc: at least one real file:line entry.",
				"items": map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"required":             []string{"file", "line"},
					"properties": map[string]any{
						"file":  map[string]any{"type": "string"},
						"line":  map[string]any{"type": "integer", "minimum": 1},
						"quote": map[string]any{"type": "string"},
					},
				},
			},
			"root_cause": map[string]any{"type": "string"},
			"remediation_plan": map[string]any{
				"type":        "string",
				"description": "Required for uphold_qc: a concrete plan for the Worker.",
			},
			"summary": map[string]any{"type": "string"},
		},
	})
}
