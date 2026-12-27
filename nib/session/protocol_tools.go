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

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	toolruntime "github.com/lonegunmanb/sofa/nib/tool/runtime"
)

// ProtocolToolNames names the protocol control tools exposed by a session phase.
// Empty fields are normalized to neutral defaults by WithDefaults so a zero value
// never matches an empty tool name.
type ProtocolToolNames struct {
	Checkpoint      string // default "checkpoint"
	Pause           string // default "pause"
	Complete        string // default "complete"
	RequestDecision string // default "request_decision"
	PauseForHuman   string // default "pause_for_human"
	Escalate        string // default "escalate"
	PostMessage     string // default "post_message"
}

// DefaultProtocolToolNames returns the neutral default protocol tool names.
func DefaultProtocolToolNames() ProtocolToolNames {
	return ProtocolToolNames{
		Checkpoint:      "checkpoint",
		Pause:           "pause",
		Complete:        "complete",
		RequestDecision: "request_decision",
		PauseForHuman:   "pause_for_human",
		Escalate:        "escalate",
		PostMessage:     "post_message",
	}
}

// WithDefaults returns a copy with every empty or whitespace-only field replaced by
// its neutral default so blank tool names can never escape.
func (n ProtocolToolNames) WithDefaults() ProtocolToolNames {
	defaults := DefaultProtocolToolNames()
	n.Checkpoint = protocolToolNameOrDefault(n.Checkpoint, defaults.Checkpoint)
	n.Pause = protocolToolNameOrDefault(n.Pause, defaults.Pause)
	n.Complete = protocolToolNameOrDefault(n.Complete, defaults.Complete)
	n.RequestDecision = protocolToolNameOrDefault(n.RequestDecision, defaults.RequestDecision)
	n.PauseForHuman = protocolToolNameOrDefault(n.PauseForHuman, defaults.PauseForHuman)
	n.Escalate = protocolToolNameOrDefault(n.Escalate, defaults.Escalate)
	n.PostMessage = protocolToolNameOrDefault(n.PostMessage, defaults.PostMessage)
	return n
}

func protocolToolNameOrDefault(value, fallback string) string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return fallback
	}
	return trimmed
}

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

func protocolToolDescription(description, fallback string) string {
	if strings.TrimSpace(description) != "" {
		return description
	}
	return fallback
}

func wrapNewProtocolTool(gates *GateController, spec runtime.HostToolSpec, kind HostToolKind, handler runtime.ToolHandler) runtime.ToolHandler {
	return wrapNewProtocolToolAs(gates, spec, spec.Name, kind, handler)
}

// wrapNewProtocolToolAs wraps a protocol tool while registering its advertised spec under
// spec.Name. gateIdentity lets a renamed tool bind to an existing gate role (for example the
// cooperative-pause role) without broadening the legacy gate policy. The advertised spec name
// stays separate so barrier-policy lookup follows the tool's own registered drain policy.
func wrapNewProtocolToolAs(
	gates *GateController,
	spec runtime.HostToolSpec,
	gateIdentity string,
	kind HostToolKind,
	handler runtime.ToolHandler,
) runtime.ToolHandler {
	if gates == nil {
		return handler
	}
	gates.RegisterHostToolSpec(spec)
	return gates.wrapHostTool(gateIdentity, spec.Name, kind, "", handler)
}

// NewCheckpointTool builds a parameterized progress-diary checkpoint host tool.
func NewCheckpointTool(name, description string, gates *GateController, writablePaths []string) (runtime.HostToolSpec, runtime.ToolHandler) {
	spec := runtime.HostToolSpec{
		Name:                 name,
		Description:          protocolToolDescription(description, "Persist a structured progress diary and workspace checkpoint before continuing or handing off."),
		ParametersJSONSchema: checkpointSchemaJSON(),
		RequiresNonHostDrain: true,
	}
	handler := checkpointHandler(gates, name, writablePaths)
	return spec, wrapNewProtocolTool(gates, spec, HostToolCheckpoint, handler)
}

// NewPauseTool builds a parameterized cooperative-pause host tool.
func NewPauseTool(name, description string, gates *GateController, writablePaths []string) (runtime.HostToolSpec, runtime.ToolHandler) {
	spec := runtime.HostToolSpec{
		Name:                 name,
		Description:          protocolToolDescription(description, "Hand control back to the run controller after it requested a pause: persist a structured progress diary and workspace checkpoint, then stop."),
		ParametersJSONSchema: checkpointSchemaJSON(),
		RequiresNonHostDrain: true,
	}
	handler := pauseHandler(gates, name, writablePaths)
	return spec, wrapNewProtocolToolAs(gates, spec, gates.ToolNames().Pause, HostToolHandoff, handler)
}

// NewCompleteTool builds a parameterized terminal completion host tool.
func NewCompleteTool(name, description string, gates *GateController, writablePaths []string) (runtime.HostToolSpec, runtime.ToolHandler) {
	spec := runtime.HostToolSpec{
		Name:                 name,
		Description:          protocolToolDescription(description, "Signal that all requested work is complete and ready for host verification."),
		ParametersJSONSchema: completeWorkSchemaJSON(),
		RequiresNonHostDrain: true,
	}
	handler := completeWorkHandler(gates, name, writablePaths)
	return spec, wrapNewProtocolTool(gates, spec, HostToolCompleteWork, handler)
}

// NewRequestDecisionTool builds a parameterized structured human-decision host tool.
func NewRequestDecisionTool(name, description string, gates *GateController) (runtime.HostToolSpec, runtime.ToolHandler) {
	spec := runtime.HostToolSpec{
		Name:                 name,
		Description:          protocolToolDescription(description, "Pause execution to ask the human operator a structured decision question."),
		ParametersJSONSchema: requestDecisionSchemaJSON(),
		RequiresNonHostDrain: true,
	}
	handler := requestDecisionHandler(gates, name)
	return spec, wrapNewProtocolTool(gates, spec, HostToolHandoff, handler)
}

// NewPauseForHumanTool builds a parameterized human-handoff pause host tool.
func NewPauseForHumanTool(name, description string, gates *GateController) (runtime.HostToolSpec, runtime.ToolHandler) {
	spec := runtime.HostToolSpec{
		Name:                 name,
		Description:          protocolToolDescription(description, "Pause execution and hand control back to the human operator after addressing their interjection."),
		ParametersJSONSchema: pauseForHumanSchemaJSON(),
		RequiresNonHostDrain: true,
	}
	handler := pauseForHumanHandler(gates, name)
	return spec, wrapNewProtocolTool(gates, spec, HostToolHandoff, handler)
}

// NewPostMessageTool builds a parameterized node-board reply host tool.
func NewPostMessageTool(name, description string, gates *GateController) (runtime.HostToolSpec, runtime.ToolHandler) {
	spec := runtime.HostToolSpec{
		Name:                 name,
		Description:          protocolToolDescription(description, "Reply to the human operator on the node board without ending the turn. Use this to answer human messages before completing work."),
		ParametersJSONSchema: postMessageSchemaJSON(),
	}
	handler := postMessageHandler(gates, name)
	return spec, wrapNewProtocolTool(gates, spec, HostToolBoardReply, handler)
}

// NewEscalateTool builds a parameterized upstream-escalation host tool.
func NewEscalateTool(name, description string, gates *GateController, allowedFallbacks []string) (runtime.HostToolSpec, runtime.ToolHandler) {
	spec := runtime.HostToolSpec{
		Name:                 name,
		Description:          protocolToolDescription(description, "Escalate to a declared upstream fallback worker when the current task cannot proceed without upstream changes."),
		ParametersJSONSchema: escalateSchemaJSON(),
		RequiresNonHostDrain: true,
	}
	handler := escalateHandler(gates, name, allowedFallbacks)
	return spec, wrapNewProtocolTool(gates, spec, HostToolHandoff, handler)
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

func recordProtocolRejection(gates *GateController) {
	if gates != nil {
		gates.recordRejectedHandoff()
	}
}

func namedProtocolRejection(name, reason string) runtime.ToolOutput {
	return modelProtocolRejection(fmt.Sprintf("%s: %s", name, reason))
}

func protocolUnavailable(name string) runtime.ToolOutput {
	msg := fmt.Sprintf("%s is unavailable: no gate controller is configured", name)
	return runtime.ToolOutput{
		ResultType:       runtime.HostToolResultFailure,
		TextResultForLLM: msg,
		HandlerError:     msg,
	}
}

func checkpointHandler(gates *GateController, name string, writablePaths []string) runtime.ToolHandler {
	return func(ctx context.Context, call runtime.ToolInvocation) (runtime.ToolOutput, error) {
		var diary DiaryInput
		if err := decodeStrictJSONObject(call.ArgumentsJSON, &diary); err != nil {
			return modelProtocolRejection(fmt.Sprintf("invalid %s arguments: %v", name, err)), nil
		}
		if diary.Completed == nil || diary.NextSteps == nil {
			return modelProtocolRejection(fmt.Sprintf("%s requires both completed and next_steps arrays", name)), nil
		}
		if err := diary.Validate(); err != nil {
			return namedProtocolRejection(name, err.Error()), nil
		}
		if gates == nil {
			return protocolUnavailable(name), nil
		}

		unauth, err := gates.hooks.ValidateWorkspaceForHandoff(ctx)
		if err != nil {
			// Only workspace-limit rejections are Agent-fixable; a host-side failure (for example a
			// rejected git push) must escalate to the human operator instead of granting grace calls.
			guidance := gates.RecordRemediableWorkspaceFailure(isRemediableWorkspaceFailure(err)).Guidance()
			return runtime.ToolOutput{
				ResultType:       runtime.HostToolResultFailure,
				TextResultForLLM: appendRemediationGuidance(fmt.Sprintf("%s: workspace validation error: %v", name, err), guidance),
				HandlerError:     fmt.Sprintf("%s: %v", name, err),
			}, nil
		}
		if len(unauth) > 0 {
			guidance := gates.RecordRemediableWorkspaceFailure(true).Guidance()
			return modelProtocolRejection(appendRemediationGuidance(fmt.Sprintf("%s: %s", name, formatUnauthorizedPathsMsg(unauth, writablePaths)), guidance)), nil
		}

		result, err := requestCheckpoint(ctx, gates.hooks, diary)
		if err != nil {
			// A push/repository failure is not fixable from inside the workspace, so only a typed
			// workspace-limit rejection raised through this path earns the remediation budget.
			guidance := gates.RecordRemediableWorkspaceFailure(isRemediableWorkspaceFailure(err)).Guidance()
			return runtime.ToolOutput{
				ResultType:       runtime.HostToolResultFailure,
				TextResultForLLM: appendRemediationGuidance(fmt.Sprintf("%s: checkpoint failed: %v", name, err), guidance),
				HandlerError:     fmt.Sprintf("%s: %v", name, err),
			}, nil
		}

		report := gates.completeCheckpoint(diary, result)
		gates.OnCheckpointPersisted()
		return modelAcceptedJSON(checkpointAcceptedPayload(report)), nil
	}
}

// pauseHandler implements the cooperative pause hand-off. It is the pause-gate escape hatch, so it
// must persist exactly what the checkpoint tool would (the same workspace validation, the same diary
// accounting) but it only runs while the controller is actually waiting for the pause; otherwise it
// would let the Agent abandon a run it was never asked to abandon.
func pauseHandler(gates *GateController, name string, writablePaths []string) runtime.ToolHandler {
	return func(ctx context.Context, call runtime.ToolInvocation) (runtime.ToolOutput, error) {
		var diary DiaryInput
		if err := decodeStrictJSONObject(call.ArgumentsJSON, &diary); err != nil {
			return modelProtocolRejection(fmt.Sprintf("invalid %s arguments: %v", name, err)), nil
		}
		if diary.Completed == nil || diary.NextSteps == nil {
			return modelProtocolRejection(fmt.Sprintf("%s requires both completed and next_steps arrays", name)), nil
		}
		if err := diary.Validate(); err != nil {
			return namedProtocolRejection(name, err.Error()), nil
		}
		if gates == nil {
			return protocolUnavailable(name), nil
		}
		if !gates.PauseRequested() {
			return namedProtocolRejection(name, "only available after the controller requested a pause"), nil
		}

		unauth, err := gates.hooks.ValidateWorkspaceForHandoff(ctx)
		if err != nil {
			// The pause gate grants the same bounded repair budget as Gate 2, so a workspace-limit
			// rejection stays Agent-fixable while a host-side failure escalates to the human operator.
			guidance := gates.RecordRemediableWorkspaceFailure(isRemediableWorkspaceFailure(err)).Guidance()
			return runtime.ToolOutput{
				ResultType:       runtime.HostToolResultFailure,
				TextResultForLLM: appendRemediationGuidance(fmt.Sprintf("%s: workspace validation error: %v", name, err), guidance),
				HandlerError:     fmt.Sprintf("%s: %v", name, err),
			}, nil
		}
		if len(unauth) > 0 {
			guidance := gates.RecordRemediableWorkspaceFailure(true).Guidance()
			return modelProtocolRejection(appendRemediationGuidance(fmt.Sprintf("%s: %s", name, formatUnauthorizedPathsMsg(unauth, writablePaths)), guidance)), nil
		}

		if _, err := requestCheckpoint(ctx, gates.hooks, diary); err != nil {
			guidance := gates.RecordRemediableWorkspaceFailure(isRemediableWorkspaceFailure(err)).Guidance()
			return runtime.ToolOutput{
				ResultType:       runtime.HostToolResultFailure,
				TextResultForLLM: appendRemediationGuidance(fmt.Sprintf("%s: checkpoint failed: %v", name, err), guidance),
				HandlerError:     fmt.Sprintf("%s: %v", name, err),
			}, nil
		}

		gates.completePause(diary)
		return modelAcceptedJSON(map[string]any{"accepted": true}), nil
	}
}

func completeWorkHandler(gates *GateController, name string, writablePaths []string) runtime.ToolHandler {
	return func(ctx context.Context, call runtime.ToolInvocation) (runtime.ToolOutput, error) {
		var req struct {
			Summary string `json:"summary"`
		}
		if err := decodeStrictJSONObject(call.ArgumentsJSON, &req); err != nil {
			recordProtocolRejection(gates)
			return modelProtocolRejection(fmt.Sprintf("invalid %s arguments: %v", name, err)), nil
		}
		if strings.TrimSpace(req.Summary) == "" {
			recordProtocolRejection(gates)
			return namedProtocolRejection(name, "summary is required"), nil
		}
		if gates == nil {
			return protocolUnavailable(name), nil
		}

		unauth, err := gates.hooks.ValidateWorkspaceForHandoff(ctx)
		if err != nil {
			guidance := gates.RecordRemediableWorkspaceFailure(isRemediableWorkspaceFailure(err)).Guidance()
			return runtime.ToolOutput{
				ResultType:       runtime.HostToolResultFailure,
				TextResultForLLM: appendRemediationGuidance(fmt.Sprintf("%s: workspace validation error: %v", name, err), guidance),
				HandlerError:     fmt.Sprintf("%s: %v", name, err),
			}, nil
		}
		if len(unauth) > 0 {
			recordProtocolRejection(gates)
			guidance := gates.RecordRemediableWorkspaceFailure(true).Guidance()
			return modelProtocolRejection(appendRemediationGuidance(fmt.Sprintf("%s: %s", name, formatUnauthorizedPathsMsg(unauth, writablePaths)), guidance)), nil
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

func requestDecisionHandler(gates *GateController, name string) runtime.ToolHandler {
	return func(_ context.Context, call runtime.ToolInvocation) (runtime.ToolOutput, error) {
		var req DecisionRequest
		if err := decodeStrictJSONObject(call.ArgumentsJSON, &req); err != nil {
			recordProtocolRejection(gates)
			return modelProtocolRejection(fmt.Sprintf("invalid %s arguments: %v", name, err)), nil
		}
		forbiddenControlDirs := []string(nil)
		if gates != nil {
			forbiddenControlDirs = gates.ForbiddenControlDirs()
		}
		if err := req.NormalizeAndValidateWithControlDirs(false, false, forbiddenControlDirs); err != nil {
			recordProtocolRejection(gates)
			return namedProtocolRejection(name, err.Error()), nil
		}
		if gates == nil {
			return protocolUnavailable(name), nil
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

func pauseForHumanHandler(gates *GateController, name string) runtime.ToolHandler {
	return func(_ context.Context, call runtime.ToolInvocation) (runtime.ToolOutput, error) {
		var req struct {
			Reason string `json:"reason"`
		}
		if err := decodeStrictJSONObject(call.ArgumentsJSON, &req); err != nil {
			recordProtocolRejection(gates)
			return modelProtocolRejection(fmt.Sprintf("invalid %s arguments: %v", name, err)), nil
		}
		reason := strings.TrimSpace(req.Reason)
		if reason == "" {
			recordProtocolRejection(gates)
			return namedProtocolRejection(name, "reason is required"), nil
		}
		if gates == nil {
			return protocolUnavailable(name), nil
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
func postMessageHandler(gates *GateController, name string) runtime.ToolHandler {
	return func(ctx context.Context, call runtime.ToolInvocation) (runtime.ToolOutput, error) {
		var req struct {
			Message string `json:"message"`
		}
		if err := decodeStrictJSONObject(call.ArgumentsJSON, &req); err != nil {
			return modelProtocolRejection(fmt.Sprintf("invalid %s arguments: %v", name, err)), nil
		}
		message := strings.TrimSpace(req.Message)
		if message == "" {
			return namedProtocolRejection(name, "message is required"), nil
		}
		if gates == nil {
			return protocolUnavailable(name), nil
		}
		// Snapshot the acknowledgement boundary before persistence: concurrent drains may deliver a
		// newer human message while the board hook is in flight, and this reply cannot answer it.
		ack := gates.boardReplyBoundary()
		if err := gates.boardHooks.PostBoardMessage(ctx, message); err != nil {
			return runtime.ToolOutput{
				ResultType:       runtime.HostToolResultFailure,
				TextResultForLLM: fmt.Sprintf("%s: board reply failed: %v", name, err),
				HandlerError:     fmt.Sprintf("%s: %v", name, err),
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

func escalateHandler(gates *GateController, name string, allowedFallbacks []string) runtime.ToolHandler {
	return func(_ context.Context, call runtime.ToolInvocation) (runtime.ToolOutput, error) {
		var req EscalationRequest
		if err := decodeStrictJSONObject(call.ArgumentsJSON, &req); err != nil {
			recordProtocolRejection(gates)
			return modelProtocolRejection(fmt.Sprintf("invalid %s arguments: %v", name, err)), nil
		}
		if err := req.Validate(); err != nil {
			recordProtocolRejection(gates)
			return namedProtocolRejection(name, err.Error()), nil
		}
		req.FallbackName = strings.TrimSpace(req.FallbackName)
		req.Summary = strings.TrimSpace(req.Summary)

		if req.FallbackName == "" {
			if len(allowedFallbacks) == 1 {
				req.FallbackName = allowedFallbacks[0]
			} else {
				recordProtocolRejection(gates)
				return namedProtocolRejection(name, fmt.Sprintf("fallback name is required when multiple agent_escalated fallbacks exist (%s)", strings.Join(allowedFallbacks, ", "))), nil
			}
		} else if !slices.Contains(allowedFallbacks, req.FallbackName) {
			recordProtocolRejection(gates)
			return namedProtocolRejection(name, fmt.Sprintf("unknown agent_escalated fallback %q (allowed: %s)", req.FallbackName, strings.Join(allowedFallbacks, ", "))), nil
		}
		if gates == nil {
			return protocolUnavailable(name), nil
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
