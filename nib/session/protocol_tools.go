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

	ToolSofaQCOpenIssues      = "sofa_qc_open_issues"
	ToolSofaQCListIssues      = "sofa_qc_list_issues"
	ToolSofaQCUpdateIssueHint = "sofa_qc_update_issue_hint"
	ToolSofaQCResolveIssues   = "sofa_qc_resolve_issues"
	ToolSofaQCSubmitVerdict   = "sofa_qc_submit_verdict"
	ToolSofaQCHandoff         = "sofa_qc_handoff"
	ToolSofaQCRespondReview   = "sofa_qc_respond_review"
	ToolSofaQCResolveDisputes = "sofa_qc_resolve_disputes"
)

// NegotiationTurnState records the accepted/disputed/upheld IDs produced by one
// negotiation protocol call. It is shared with the turn runner as the authoritative
// result for that turn.
type NegotiationTurnState struct {
	mu            sync.Mutex
	acceptedIDs   []string
	disputedIDs   []string
	upheldIDs     []string
	withdrawnIDs  []string
	downgradedIDs []string
	turnDone      bool
}

// AcceptedIDs returns a defensive copy of accepted Worker decision IDs.
func (s *NegotiationTurnState) AcceptedIDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.acceptedIDs)
}

// DisputedIDs returns a defensive copy of disputed Worker decision IDs.
func (s *NegotiationTurnState) DisputedIDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.disputedIDs)
}

// UpheldIDs returns a defensive copy of QC-upheld blocker IDs.
func (s *NegotiationTurnState) UpheldIDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.upheldIDs)
}

// WithdrawnIDs returns a defensive copy of QC-withdrawn issue IDs.
func (s *NegotiationTurnState) WithdrawnIDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.withdrawnIDs)
}

// DowngradedIDs returns a defensive copy of QC-downgraded issue IDs.
func (s *NegotiationTurnState) DowngradedIDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.downgradedIDs)
}

// TurnDone reports whether the negotiation tool accepted a complete response.
func (s *NegotiationTurnState) TurnDone() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.turnDone
}

// QCProtocolOptions configures the QC protocol host tools.
type QCProtocolOptions struct {
	// WritablePaths is the Worker's configured workspace-relative writable allowlist. When it
	// is narrower than universal ["**"] (including an explicitly empty list), sofa_qc_open_issues
	// rejects any blocker whose path lies outside the allowlist so QC does not demand edits the
	// Worker is forbidden to make.
	WritablePaths []string
	// WorkspaceRoot is the absolute workspace root reported QC paths may reference (for example
	// "/workspace" in containers or the host workspace directory). Empty falls back to
	// "/workspace"; both roots are always recognized.
	WorkspaceRoot string
	// ArtifactsRoot is the absolute worker-writable artifacts root (for example
	// "/.sofa/artifacts" in containers or the host artifacts directory). Empty falls back to
	// "/.sofa/artifacts"; declared artifacts are worker-writable regardless of WritablePaths.
	ArtifactsRoot string
	// QCReprosDir is the host directory backing /.sofa/qc-repros where QC saves runnable repro
	// files. When a tool call supplies repro_file, ValidateQCReproFile checks it against this root.
	QCReprosDir string
}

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
	// Ledger mounts the read-only sofa_qc_list_issues host tool when non-nil.
	Ledger QCLedger
	// StripRepairHints omits repair_hint from sofa_qc_list_issues output during post-arbitration rework.
	StripRepairHints bool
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

	if opts.Ledger != nil {
		specs = append(specs, qcListIssuesToolSpec())
		handlers[ToolSofaQCListIssues] = wrapReadOnlyHostTool(
			gates,
			ToolSofaQCListIssues,
			qcListIssuesHandler(opts.Ledger, opts.StripRepairHints),
		)
	}
	if gates != nil {
		gates.SetQCListIssuesAvailable(opts.Ledger != nil)
		gates.RegisterHostToolSpecs(specs)
	}

	return specs, handlers
}

// QCProtocolTools builds HostToolSpecs and gated ToolHandlers for a QC audit session.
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

func QCProtocolTools(gates *GateController, ledger QCLedger) ([]runtime.HostToolSpec, map[string]runtime.ToolHandler) {
	return QCProtocolToolsWithOptions(gates, ledger, QCProtocolOptions{})
}

// QCProtocolToolsWithOptions builds HostToolSpecs and gated ToolHandlers for a QC audit
// session, applying the configured writable_paths scope to blocker validation.
func QCProtocolToolsWithOptions(gates *GateController, ledger QCLedger, opts QCProtocolOptions) ([]runtime.HostToolSpec, map[string]runtime.ToolHandler) {
	specs := []runtime.HostToolSpec{
		{
			Name:                 ToolSofaQCOpenIssues,
			Description:          "Open one or more concrete QC issues tied to declared criteria. Use blocker only for real engineering defects with a realistic production trigger; every blocker REQUIRES a non-empty repro_snippet (minimal repro code/input, or a 1-line factual evidence string for non-code blockers) AND an actionable repair_hint stating (a) the verifiable closure condition, (b) one minimal viable fix without locking out equivalent or better implementations, and (c) a concise 'Regression test:' block specifying concrete regression test case(s) (exact setup, input, boundary/interaction condition, and expected assertion) that the Worker must add to lock in the fix and prevent follow-up regressions. When the worker has a non-universal writable_paths scope, any blocker whose path is outside writable_paths is rejected—file a nit or suggestion instead. Report paths as workspace-relative, absolute under the workspace root (resolved to workspace-relative before matching writable_paths), or under the worker-writable artifacts root (.sofa/artifacts or /.sofa/artifacts, always accepted); absolute paths outside those known roots are rejected. A blocker without path is accepted only for findings not tied to a single file (for file-backed findings include the repair target path so scope enforcement can check it). Documentation, style, or minor non-blocking observations must use nit or suggestion. The host assigns sequential QC-xxx IDs.",
			ParametersJSONSchema: qcOpenIssuesSchemaJSON(),
		},
		{
			Name:                 ToolSofaQCUpdateIssueHint,
			Description:          "Update the actionable repair_hint on an existing open blocker (typically in Round 2+) to record the exact per-issue residual gap the Worker must close next round. The new repair_hint must state (a) the verifiable closure condition, (b) one minimal viable fix without locking out equivalent or better implementations, and (c) a concise 'Regression test:' block specifying concrete regression test case(s) (exact setup, input, boundary/interaction condition, and expected assertion) the Worker must add or update; placeholder values are rejected. Once a repro_file is attached to an issue_id, it is locked and cannot be replaced with a different file (if the original repro passes, resolve the issue via sofa_qc_resolve_issues and open a new issue_id via sofa_qc_open_issues for any new failure). Does not resolve the issue or change its severity.",
			ParametersJSONSchema: qcUpdateIssueHintSchemaJSON(),
		},
		{
			Name:                 ToolSofaQCResolveIssues,
			Description:          "Resolve previously opened QC issues after verifying fixes in the frozen workspace/artifacts.",
			ParametersJSONSchema: qcResolveIssuesSchemaJSON(),
		},
		{
			Name:                 ToolSofaQCSubmitVerdict,
			Description:          "Submit final QC verdict ('pass' when 0 open blocker issues remain; open suggestions and nits do not block pass, or 'revise' when >=1 open blocker issues exist).",
			ParametersJSONSchema: qcSubmitVerdictSchemaJSON(),
			RequiresNonHostDrain: true,
		},
		{
			Name:                 ToolSofaQCHandoff,
			Description:          "Record a structured QC handoff when context pressure reaches the 80% watermark. The host closes this saturated QC session and opens a fresh read-only QC session in the same QC round with your audited files, verified findings, open issue IDs, overlay test design/status, and remaining checks. Does not mutate the workspace or submit a verdict.",
			ParametersJSONSchema: qcHandoffSchemaJSON(),
		},
	}
	handlers := map[string]runtime.ToolHandler{
		ToolSofaQCOpenIssues:      gates.WrapHostTool(ToolSofaQCOpenIssues, HostToolBusiness, "", qcOpenIssuesHandler(ledger, opts)),
		ToolSofaQCUpdateIssueHint: gates.WrapHostTool(ToolSofaQCUpdateIssueHint, HostToolBusiness, "", qcUpdateIssueHintHandler(ledger, opts)),
		ToolSofaQCResolveIssues:   gates.WrapHostTool(ToolSofaQCResolveIssues, HostToolBusiness, "", qcResolveIssuesHandler(ledger)),
		ToolSofaQCSubmitVerdict:   gates.WrapHostTool(ToolSofaQCSubmitVerdict, HostToolHandoff, "", qcSubmitVerdictHandler(gates, ledger)),
		ToolSofaQCHandoff:         gates.WrapHostTool(ToolSofaQCHandoff, HostToolCheckpoint, "", qcHandoffHandler(gates)),
	}
	if ledger != nil {
		specs = append(specs, qcListIssuesToolSpec())
		handlers[ToolSofaQCListIssues] = wrapReadOnlyHostTool(gates, ToolSofaQCListIssues, qcListIssuesHandler(ledger, false))
	}
	if gates != nil {
		gates.RegisterHostToolSpecs(specs)
	}
	return specs, handlers
}

// WorkNegotiationProtocolTools mounts the only host tool available in a negotiation-only
// Worker session.
func WorkNegotiationProtocolTools(
	gates *GateController,
	ledger QCLedger,
	pendingIDs []string,
	round int,
) ([]runtime.HostToolSpec, map[string]runtime.ToolHandler, *NegotiationTurnState) {
	state := &NegotiationTurnState{}
	specs := []runtime.HostToolSpec{
		{
			Name:                 ToolSofaQCRespondReview,
			Description:          "Respond to every pending open QC blocker with accept or dispute and a concrete rationale. Workspace and shell tools are locked during this negotiation turn.",
			ParametersJSONSchema: qcRespondReviewSchemaJSON(),
			RequiresNonHostDrain: true,
		},
		{
			Name:                 ToolSofaRequestDecision,
			Description:          "Pause execution to ask the human operator a structured decision question, for example scope approval when a QC blocker cannot be soundly repaired inside the frozen scope.",
			ParametersJSONSchema: requestDecisionSchemaJSON(),
			RequiresNonHostDrain: true,
		},
	}
	handlers := map[string]runtime.ToolHandler{
		ToolSofaQCRespondReview: gates.WrapHostTool(
			ToolSofaQCRespondReview,
			HostToolNegotiation,
			"",
			qcRespondReviewHandler(gates, ledger, pendingIDs, round, state),
		),
		ToolSofaRequestDecision: gates.WrapHostTool(
			ToolSofaRequestDecision,
			HostToolHandoff,
			"",
			requestDecisionHandler(gates),
		),
	}
	if gates != nil {
		gates.RegisterHostToolSpecs(specs)
	}
	return specs, handlers, state
}

// QCNegotiationProtocolTools mounts the single dispute-adjudication host tool for a
// read-only QC negotiation turn.
func QCNegotiationProtocolTools(
	gates *GateController,
	ledger QCLedger,
	disputedIDs []string,
	round int,
) ([]runtime.HostToolSpec, map[string]runtime.ToolHandler, *NegotiationTurnState) {
	state := &NegotiationTurnState{}
	specs := []runtime.HostToolSpec{{
		Name:                 ToolSofaQCResolveDisputes,
		Description:          "Adjudicate every disputed QC blocker by withdraw, downgrade, or uphold with a concrete rationale.",
		ParametersJSONSchema: qcResolveDisputesSchemaJSON(),
		RequiresNonHostDrain: true,
	}}
	handlers := map[string]runtime.ToolHandler{
		ToolSofaQCResolveDisputes: gates.WrapHostTool(
			ToolSofaQCResolveDisputes,
			HostToolNegotiation,
			"",
			qcResolveDisputesHandler(gates, ledger, disputedIDs, round, state),
		),
	}
	if gates != nil {
		gates.RegisterHostToolSpecs(specs)
	}
	return specs, handlers, state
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

func qcOpenIssuesHandler(ledger QCLedger, opts QCProtocolOptions) runtime.ToolHandler {
	return func(_ context.Context, call runtime.ToolInvocation) (runtime.ToolOutput, error) {
		if ledger == nil {
			msg := "qc ledger is not configured"
			return runtime.ToolOutput{ResultType: runtime.HostToolResultFailure, TextResultForLLM: msg, HandlerError: msg}, nil
		}
		var req struct {
			Issues []QCIssueInput `json:"issues"`
		}
		if err := decodeStrictJSONObject(call.ArgumentsJSON, &req); err != nil {
			return modelProtocolRejection(fmt.Sprintf("invalid %s arguments: %v", ToolSofaQCOpenIssues, err)), nil
		}
		if err := validateQCBlockerPathScope(req.Issues, opts); err != nil {
			return modelProtocolRejection(err.Error()), nil
		}
		for i := range req.Issues {
			reproFile, reproErr := ValidateQCReproFile(opts.QCReprosDir, req.Issues[i].ReproFile)
			if reproErr != nil {
				return modelProtocolRejection(fmt.Sprintf("issues[%d]: %v", i, reproErr)), nil
			}
			req.Issues[i].ReproFile = reproFile
		}
		roots := PathScopeRoots{WorkspaceRoot: opts.WorkspaceRoot, ArtifactsRoot: opts.ArtifactsRoot}
		for i := range req.Issues {
			if canonical, ok := CanonicalQCPath(req.Issues[i].Path, roots); ok {
				req.Issues[i].CanonicalPath = canonical
			}
		}
		opened, err := ledger.OpenIssues(req.Issues)
		if err != nil {
			return modelProtocolRejection(err.Error()), nil
		}
		return modelAcceptedJSON(map[string]any{
			"accepted": true,
			"issues":   opened,
		}), nil
	}
}

func validateQCBlockerPathScope(issues []QCIssueInput, opts QCProtocolOptions) error {
	if WritablePathsUnrestricted(opts.WritablePaths) {
		return nil
	}
	compacted := CompactWritablePaths(opts.WritablePaths)
	roots := PathScopeRoots{WorkspaceRoot: opts.WorkspaceRoot, ArtifactsRoot: opts.ArtifactsRoot}
	for i, issue := range issues {
		severity := strings.TrimSpace(issue.Severity)
		if severity != "" && severity != QCSeverityBlocker {
			continue
		}
		rawPath := TrimPathLineSuffix(issue.Path)
		if rawPath == "" {
			continue
		}
		relPath, artifact, ok := ResolveQCPathScope(rawPath, roots)
		if artifact {
			continue
		}
		if ok && relPath != "" && PathWithinWritablePaths(compacted, relPath) {
			continue
		}
		scope := strings.Join(compacted, ", ")
		if scope == "" {
			scope = "read-only (writable_paths is explicitly empty)"
		}
		if !ok {
			return fmt.Errorf("issues[%d]: blocker path %q is outside the known workspace/artifact roots, so it cannot be matched against the Worker's writable_paths [%s]. Report the path as workspace-relative, under the absolute workspace root, or under the declared artifacts root; otherwise file a blocker only for a finding with an in-scope repair target and explain in repair_hint how to resolve it strictly within writable_paths (or file severity %q or %q)", i, rawPath, scope, QCSeverityNit, QCSeveritySuggestion)
		}
		return fmt.Errorf("issues[%d]: blocker path %q is outside the Worker's writable_paths [%s]. The Worker cannot modify files outside writable_paths, so a blocker that requires such edits is not actionable; file it as severity %q or %q instead (or point the blocker at an in-scope path and explain in repair_hint how to resolve it strictly within writable_paths). Declared artifacts under .sofa/artifacts or /.sofa/artifacts are always worker-writable", i, rawPath, scope, QCSeverityNit, QCSeveritySuggestion)
	}
	return nil
}

func qcUpdateIssueHintHandler(ledger QCLedger, opts QCProtocolOptions) runtime.ToolHandler {
	return func(_ context.Context, call runtime.ToolInvocation) (runtime.ToolOutput, error) {
		if ledger == nil {
			msg := "qc ledger is not configured"
			return runtime.ToolOutput{ResultType: runtime.HostToolResultFailure, TextResultForLLM: msg, HandlerError: msg}, nil
		}
		var req struct {
			IssueID    string `json:"issue_id"`
			RepairHint string `json:"repair_hint"`
			ReproFile  string `json:"repro_file,omitempty"`
		}
		if err := decodeStrictJSONObject(call.ArgumentsJSON, &req); err != nil {
			return modelProtocolRejection(fmt.Sprintf("invalid %s arguments: %v", ToolSofaQCUpdateIssueHint, err)), nil
		}
		reproFile, reproErr := ValidateQCReproFile(opts.QCReprosDir, req.ReproFile)
		if reproErr != nil {
			return modelProtocolRejection(reproErr.Error()), nil
		}
		var (
			updated QCIssue
			err     error
		)
		if reproFile != "" {
			if existing, found := findOpenIssueReproFile(ledger, req.IssueID); found && existing != "" && existing != reproFile {
				issueID := strings.TrimSpace(req.IssueID)
				return modelProtocolRejection(fmt.Sprintf(
					"cannot replace locked repro_file %q on issue %q with %q: the original repro_file is locked to prevent goalpost-moving; if the original repro now passes, call %s on %q and open a new issue_id via %s for any new failure",
					existing, issueID, reproFile, ToolSofaQCResolveIssues, issueID, ToolSofaQCOpenIssues,
				)), nil
			}
			updater, ok := ledger.(QCLedgerReproFileUpdater)
			if !ok {
				return modelProtocolRejection("qc ledger does not support updating repro_file"), nil
			}
			updated, err = updater.UpdateIssueHintWithReproFile(req.IssueID, req.RepairHint, reproFile)
		} else {
			updated, err = ledger.UpdateIssueHint(req.IssueID, req.RepairHint)
		}
		if err != nil {
			return modelProtocolRejection(err.Error()), nil
		}
		return modelAcceptedJSON(map[string]any{
			"accepted": true,
			"issue":    updated,
		}), nil
	}
}

func findOpenIssueReproFile(ledger QCLedger, rawID string) (string, bool) {
	id := strings.TrimSpace(rawID)
	if ledger == nil || id == "" {
		return "", false
	}
	for _, iss := range ledger.OpenIssuesSnapshot() {
		if iss.ID == id {
			return strings.TrimSpace(iss.ReproFile), true
		}
	}
	return "", false
}

type qcListIssuesPayload struct {
	OpenCount int                 `json:"open_count"`
	Issues    []qcListIssuesEntry `json:"issues"`
}

type qcListIssuesEntry struct {
	ID               string  `json:"id"`
	Criterion        string  `json:"criterion"`
	Code             string  `json:"code"`
	Severity         string  `json:"severity"`
	Status           string  `json:"status"`
	Path             string  `json:"path"`
	Message          string  `json:"message"`
	Evidence         string  `json:"evidence"`
	RealisticTrigger string  `json:"realistic_trigger,omitempty"`
	ReproFile        string  `json:"repro_file,omitempty"`
	RepairHint       *string `json:"repair_hint,omitempty"`
	OpenedRound      int     `json:"opened_round"`
	ResolvedRound    int     `json:"resolved_round"`
}

func wrapReadOnlyHostTool(gates *GateController, toolName string, handler runtime.ToolHandler) runtime.ToolHandler {
	if gates == nil {
		return handler
	}
	return gates.WrapHostTool(toolName, HostToolReadOnly, "", handler)
}

func qcListIssuesToolSpec() runtime.HostToolSpec {
	return runtime.HostToolSpec{
		Name:                 ToolSofaQCListIssues,
		Description:          "Read-only query of the host-owned QC issue ledger. status defaults to \"open\" (unresolved issues); use \"all\" to include resolved issues. Returns open_count and the current issues without modifying the ledger or workspace.",
		ParametersJSONSchema: qcListIssuesSchemaJSON(),
		RequiresNonHostDrain: false,
	}
}

func qcListIssuesHandler(ledger QCLedger, stripRepairHints bool) runtime.ToolHandler {
	return func(_ context.Context, call runtime.ToolInvocation) (runtime.ToolOutput, error) {
		if ledger == nil {
			msg := "qc ledger is not configured"
			return runtime.ToolOutput{ResultType: runtime.HostToolResultFailure, TextResultForLLM: msg, HandlerError: msg}, nil
		}
		statusFilter, rejection := parseQCListIssuesStatus(call.ArgumentsJSON)
		if rejection != nil {
			return *rejection, nil
		}
		source, openCount := qcListIssuesSource(ledger, statusFilter)
		issues := make([]qcListIssuesEntry, 0, len(source))
		for _, issue := range source {
			issues = append(issues, projectQCListIssue(issue, stripRepairHints))
		}
		return modelAcceptedJSON(qcListIssuesPayload{OpenCount: openCount, Issues: issues}), nil
	}
}

func parseQCListIssuesStatus(raw []byte) (string, *runtime.ToolOutput) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "open", nil
	}
	var fields map[string]json.RawMessage
	if err := decodeStrictJSONObject(trimmed, &fields); err != nil {
		out := qcListIssuesArgumentRejection(err.Error())
		return "", &out
	}
	statusRaw, hasStatus := fields["status"]
	if len(fields) > 1 || (len(fields) == 1 && !hasStatus) {
		out := qcListIssuesArgumentRejection(`unknown field: only the exact property "status" is allowed`)
		return "", &out
	}
	if !hasStatus {
		return "open", nil
	}
	status, rejection := parseQCListIssuesStatusValue(statusRaw)
	if rejection != nil {
		return "", rejection
	}
	return status, nil
}

func parseQCListIssuesStatusValue(raw json.RawMessage) (string, *runtime.ToolOutput) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '"' {
		out := qcListIssuesArgumentRejection("status must be a JSON string")
		return "", &out
	}
	var status string
	if err := json.Unmarshal(trimmed, &status); err != nil {
		out := qcListIssuesArgumentRejection("status must be a JSON string")
		return "", &out
	}
	switch status {
	case "open":
		return "open", nil
	case "all":
		return "all", nil
	default:
		out := modelProtocolRejection(fmt.Sprintf("invalid %s status %q: must be \"open\" or \"all\"", ToolSofaQCListIssues, status))
		return "", &out
	}
}

func qcListIssuesArgumentRejection(reason string) runtime.ToolOutput {
	return modelProtocolRejection(fmt.Sprintf("invalid %s arguments: %s", ToolSofaQCListIssues, reason))
}

func qcListIssuesSource(ledger QCLedger, statusFilter string) ([]QCIssue, int) {
	if statusFilter != "all" {
		open := ledger.OpenIssuesSnapshot()
		return open, len(open)
	}
	all := ledger.AllIssues()
	openCount := 0
	for _, issue := range all {
		if !issue.Resolved {
			openCount++
		}
	}
	return all, openCount
}

func projectQCListIssue(issue QCIssue, stripRepairHints bool) qcListIssuesEntry {
	status := "open"
	if issue.Resolved {
		status = "resolved"
	}
	// Repro snippets stay out of model-facing list responses; they are only
	// forwarded to revise_triage after redaction and closing-tag escaping.
	entry := qcListIssuesEntry{
		ID:               issue.ID,
		Criterion:        issue.Criterion,
		Code:             issue.Code,
		Severity:         issue.Severity,
		Status:           status,
		Path:             issue.Path,
		Message:          issue.Message,
		Evidence:         issue.Evidence,
		RealisticTrigger: issue.RealisticTrigger,
		ReproFile:        issue.ReproFile,
		OpenedRound:      issue.OpenedRound,
	}
	if !stripRepairHints && issue.ResolutionEvidence != QCSupersededByArbitrationReason {
		hint := issue.RepairHint
		entry.RepairHint = &hint
	}
	return entry
}

func qcResolveIssuesHandler(ledger QCLedger) runtime.ToolHandler {
	return func(_ context.Context, call runtime.ToolInvocation) (runtime.ToolOutput, error) {
		if ledger == nil {
			msg := "qc ledger is not configured"
			return runtime.ToolOutput{ResultType: runtime.HostToolResultFailure, TextResultForLLM: msg, HandlerError: msg}, nil
		}
		var req struct {
			IDs                []string `json:"ids"`
			ResolutionEvidence string   `json:"resolution_evidence"`
		}
		if err := decodeStrictJSONObject(call.ArgumentsJSON, &req); err != nil {
			return modelProtocolRejection(fmt.Sprintf("invalid %s arguments: %v", ToolSofaQCResolveIssues, err)), nil
		}
		resolved, err := ledger.ResolveIssues(req.IDs, req.ResolutionEvidence)
		if err != nil {
			return modelProtocolRejection(err.Error()), nil
		}
		return modelAcceptedJSON(map[string]any{
			"accepted": true,
			"resolved": resolved,
		}), nil
	}
}

func qcSubmitVerdictHandler(gates *GateController, ledger QCLedger) runtime.ToolHandler {
	return func(_ context.Context, call runtime.ToolInvocation) (runtime.ToolOutput, error) {
		if ledger == nil {
			msg := "qc ledger is not configured"
			return runtime.ToolOutput{ResultType: runtime.HostToolResultFailure, TextResultForLLM: msg, HandlerError: msg}, nil
		}
		var req struct {
			Decision string `json:"decision"`
			Summary  string `json:"summary"`
		}
		if err := decodeStrictJSONObject(call.ArgumentsJSON, &req); err != nil {
			gates.recordRejectedHandoff()
			return modelProtocolRejection(fmt.Sprintf("invalid %s arguments: %v", ToolSofaQCSubmitVerdict, err)), nil
		}
		verdict, err := ledger.SubmitVerdict(req.Decision, req.Summary)
		if err != nil {
			gates.recordRejectedHandoff()
			return modelProtocolRejection(err.Error()), nil
		}
		copied := verdict
		gates.completeRound(PhaseOutcome{
			Status:    OutcomeQCCompleted,
			Summary:   verdict.Summary,
			QCVerdict: &copied,
		})
		return modelAcceptedJSON(map[string]any{
			"accepted": true,
			"decision": verdict.Decision,
			"summary":  verdict.Summary,
		}), nil
	}
}

type qcWorkerDecision struct {
	IssueID   string `json:"issue_id"`
	Action    string `json:"action"`
	Rationale string `json:"rationale"`
}

type qcDisputeRuling struct {
	IssueID   string `json:"issue_id"`
	Ruling    string `json:"ruling"`
	Rationale string `json:"rationale"`
}

func qcRespondReviewHandler(
	gates *GateController,
	ledger QCLedger,
	pendingIDs []string,
	round int,
	state *NegotiationTurnState,
) runtime.ToolHandler {
	return func(_ context.Context, call runtime.ToolInvocation) (runtime.ToolOutput, error) {
		if ledger == nil {
			msg := "qc ledger is not configured"
			return runtime.ToolOutput{ResultType: runtime.HostToolResultFailure, TextResultForLLM: msg, HandlerError: msg}, nil
		}
		if round <= 0 {
			return modelProtocolRejection("negotiation round must be positive"), nil
		}
		var req struct {
			Decisions []qcWorkerDecision `json:"decisions"`
		}
		if err := decodeStrictJSONObject(call.ArgumentsJSON, &req); err != nil {
			return modelProtocolRejection(fmt.Sprintf("invalid %s arguments: %v", ToolSofaQCRespondReview, err)), nil
		}
		if err := validateWorkerNegotiationDecisions(ledger, pendingIDs, req.Decisions); err != nil {
			return modelProtocolRejection(err.Error()), nil
		}

		snapshot, err := ledger.Snapshot()
		if err != nil {
			return runtime.ToolOutput{ResultType: runtime.HostToolResultFailure, TextResultForLLM: err.Error(), HandlerError: err.Error()}, nil //nolint:nilerr // ledger failure is surfaced to the model as a tool result, not an RPC error
		}
		accepted := make([]string, 0, len(req.Decisions))
		disputed := make([]string, 0, len(req.Decisions))
		for _, decision := range req.Decisions {
			id := strings.TrimSpace(decision.IssueID)
			action := strings.TrimSpace(decision.Action)
			rationale := strings.TrimSpace(decision.Rationale)
			if err := ledger.AppendNegotiation(id, QCNegotiationEntry{
				Round:     round,
				Actor:     "worker",
				Action:    action,
				Rationale: rationale,
			}); err != nil {
				_ = ledger.Restore(snapshot)
				return runtime.ToolOutput{ResultType: runtime.HostToolResultFailure, TextResultForLLM: err.Error(), HandlerError: err.Error()}, nil //nolint:nilerr // ledger failure is surfaced to the model as a tool result, not an RPC error
			}
			switch action {
			case "accept":
				accepted = append(accepted, id)
			case "dispute":
				disputed = append(disputed, id)
			}
		}
		slices.Sort(accepted)
		slices.Sort(disputed)
		state.mu.Lock()
		state.acceptedIDs = slices.Clone(accepted)
		state.disputedIDs = slices.Clone(disputed)
		state.turnDone = true
		state.mu.Unlock()

		gates.completeRound(PhaseOutcome{
			Status:  OutcomeSucceeded,
			Summary: fmt.Sprintf("worker negotiated %d QC blocker(s)", len(req.Decisions)),
		})
		return modelAcceptedJSON(map[string]any{
			"accepted":     true,
			"accepted_ids": accepted,
			"disputed_ids": disputed,
		}), nil
	}
}

func qcResolveDisputesHandler(
	gates *GateController,
	ledger QCLedger,
	disputedIDs []string,
	round int,
	state *NegotiationTurnState,
) runtime.ToolHandler {
	return func(_ context.Context, call runtime.ToolInvocation) (runtime.ToolOutput, error) {
		if ledger == nil {
			msg := "qc ledger is not configured"
			return runtime.ToolOutput{ResultType: runtime.HostToolResultFailure, TextResultForLLM: msg, HandlerError: msg}, nil
		}
		if round <= 0 {
			return modelProtocolRejection("negotiation round must be positive"), nil
		}
		var req struct {
			Rulings []qcDisputeRuling `json:"rulings"`
		}
		if err := decodeStrictJSONObject(call.ArgumentsJSON, &req); err != nil {
			return modelProtocolRejection(fmt.Sprintf("invalid %s arguments: %v", ToolSofaQCResolveDisputes, err)), nil
		}
		if err := validateQCDisputeRulings(ledger, disputedIDs, req.Rulings); err != nil {
			return modelProtocolRejection(err.Error()), nil
		}

		snapshot, err := ledger.Snapshot()
		if err != nil {
			return runtime.ToolOutput{ResultType: runtime.HostToolResultFailure, TextResultForLLM: err.Error(), HandlerError: err.Error()}, nil //nolint:nilerr // ledger failure is surfaced to the model as a tool result, not an RPC error
		}
		ledger.SetCurrentRound(round)
		upheld, withdrawn, downgraded, failure := applyQCDisputeRulings(ledger, round, snapshot, req.Rulings)
		if failure != nil {
			return *failure, nil
		}
		slices.Sort(upheld)
		slices.Sort(withdrawn)
		slices.Sort(downgraded)
		state.mu.Lock()
		state.upheldIDs = slices.Clone(upheld)
		state.withdrawnIDs = slices.Clone(withdrawn)
		state.downgradedIDs = slices.Clone(downgraded)
		state.turnDone = true
		state.mu.Unlock()

		gates.completeRound(PhaseOutcome{
			Status:  OutcomeSucceeded,
			Summary: fmt.Sprintf("qc adjudicated %d disputed blocker(s)", len(req.Rulings)),
		})
		return modelAcceptedJSON(map[string]any{
			"accepted":       true,
			"upheld_ids":     upheld,
			"withdrawn_ids":  withdrawn,
			"downgraded_ids": downgraded,
		}), nil
	}
}

func applyQCDisputeRulings(
	ledger QCLedger,
	round int,
	snapshot []byte,
	rulings []qcDisputeRuling,
) ([]string, []string, []string, *runtime.ToolOutput) {
	upheld := make([]string, 0, len(rulings))
	withdrawn := make([]string, 0, len(rulings))
	downgraded := make([]string, 0, len(rulings))
	for _, ruling := range rulings {
		id := strings.TrimSpace(ruling.IssueID)
		action := strings.TrimSpace(ruling.Ruling)
		rationale := strings.TrimSpace(ruling.Rationale)
		var err error
		switch action {
		case "withdraw":
			err = withdrawQCDispute(ledger, id, round, rationale)
			if err == nil {
				withdrawn = append(withdrawn, id)
			}
		case "downgrade":
			_, err = ledger.DowngradeIssue(id, rationale)
			if err == nil {
				downgraded = append(downgraded, id)
			}
		case "uphold":
			err = ledger.AppendNegotiation(id, QCNegotiationEntry{
				Round:     round,
				Actor:     "qc",
				Action:    "uphold",
				Rationale: rationale,
			})
			if err == nil {
				upheld = append(upheld, id)
			}
		}
		if err != nil {
			_ = ledger.Restore(snapshot)
			out := runtime.ToolOutput{ResultType: runtime.HostToolResultFailure, TextResultForLLM: err.Error(), HandlerError: err.Error()}
			return nil, nil, nil, &out
		}
	}
	return upheld, withdrawn, downgraded, nil
}

func withdrawQCDispute(ledger QCLedger, id string, round int, rationale string) error {
	if _, err := ledger.ResolveIssues([]string{id}, "withdrawn during negotiation: "+rationale); err != nil {
		return err
	}
	return ledger.AppendNegotiation(id, QCNegotiationEntry{
		Round:     round,
		Actor:     "qc",
		Action:    "withdraw",
		Rationale: rationale,
	})
}

func validateWorkerNegotiationDecisions(ledger QCLedger, pendingIDs []string, decisions []qcWorkerDecision) error {
	expected, err := negotiationIDSet(pendingIDs)
	if err != nil {
		return err
	}
	openBlockers := openBlockerIDSet(ledger)
	if len(decisions) == 0 {
		return fmt.Errorf("decisions must contain at least one item")
	}
	seen := make(map[string]struct{}, len(decisions))
	for i, decision := range decisions {
		id := strings.TrimSpace(decision.IssueID)
		action := strings.TrimSpace(decision.Action)
		rationale := strings.TrimSpace(decision.Rationale)
		if id == "" {
			return fmt.Errorf("decisions[%d]: issue_id is required", i)
		}
		if _, dup := seen[id]; dup {
			return fmt.Errorf("decisions[%d]: duplicate issue_id %q", i, id)
		}
		seen[id] = struct{}{}
		if _, ok := expected[id]; !ok {
			return fmt.Errorf("decisions[%d]: issue_id %q is not pending for this negotiation turn", i, id)
		}
		if _, ok := openBlockers[id]; !ok {
			return fmt.Errorf("decisions[%d]: issue_id %q does not reference an open blocker", i, id)
		}
		switch action {
		case "accept", "dispute":
		default:
			return fmt.Errorf("decisions[%d]: action must be \"accept\" or \"dispute\", got %q", i, decision.Action)
		}
		if rationale == "" {
			return fmt.Errorf("decisions[%d]: rationale must not be blank", i)
		}
	}
	if missing := missingNegotiationIDs(expected, seen); len(missing) > 0 {
		return fmt.Errorf("decisions missing pending blocker issue ids: %s", strings.Join(missing, ", "))
	}
	return nil
}

func validateQCDisputeRulings(ledger QCLedger, disputedIDs []string, rulings []qcDisputeRuling) error {
	expected, err := negotiationIDSet(disputedIDs)
	if err != nil {
		return err
	}
	openBlockers := openBlockerIDSet(ledger)
	if len(rulings) == 0 {
		return fmt.Errorf("rulings must contain at least one item")
	}
	seen := make(map[string]struct{}, len(rulings))
	for i, ruling := range rulings {
		id := strings.TrimSpace(ruling.IssueID)
		action := strings.TrimSpace(ruling.Ruling)
		rationale := strings.TrimSpace(ruling.Rationale)
		if id == "" {
			return fmt.Errorf("rulings[%d]: issue_id is required", i)
		}
		if _, dup := seen[id]; dup {
			return fmt.Errorf("rulings[%d]: duplicate issue_id %q", i, id)
		}
		seen[id] = struct{}{}
		if _, ok := expected[id]; !ok {
			return fmt.Errorf("rulings[%d]: issue_id %q was not disputed in this negotiation round", i, id)
		}
		if _, ok := openBlockers[id]; !ok {
			return fmt.Errorf("rulings[%d]: issue_id %q does not reference an open blocker", i, id)
		}
		switch action {
		case "withdraw", "downgrade", "uphold":
		default:
			return fmt.Errorf("rulings[%d]: ruling must be \"withdraw\", \"downgrade\", or \"uphold\", got %q", i, ruling.Ruling)
		}
		if rationale == "" {
			return fmt.Errorf("rulings[%d]: rationale must not be blank", i)
		}
	}
	if missing := missingNegotiationIDs(expected, seen); len(missing) > 0 {
		return fmt.Errorf("rulings missing disputed blocker issue ids: %s", strings.Join(missing, ", "))
	}
	return nil
}

func negotiationIDSet(ids []string) (map[string]struct{}, error) {
	if len(ids) == 0 {
		return nil, fmt.Errorf("at least one negotiation issue id is required")
	}
	out := make(map[string]struct{}, len(ids))
	for i, raw := range ids {
		id := strings.TrimSpace(raw)
		if id == "" {
			return nil, fmt.Errorf("issue_ids[%d] must not be empty", i)
		}
		if _, dup := out[id]; dup {
			return nil, fmt.Errorf("duplicate negotiation issue id %q", id)
		}
		out[id] = struct{}{}
	}
	return out, nil
}

func openBlockerIDSet(ledger QCLedger) map[string]struct{} {
	open := ledger.OpenBlockerIssuesSnapshot()
	out := make(map[string]struct{}, len(open))
	for _, issue := range open {
		out[issue.ID] = struct{}{}
	}
	return out
}

func missingNegotiationIDs(expected, seen map[string]struct{}) []string {
	missing := make([]string, 0)
	for id := range expected {
		if _, ok := seen[id]; !ok {
			missing = append(missing, id)
		}
	}
	slices.Sort(missing)
	return missing
}

func qcHandoffHandler(gates *GateController) runtime.ToolHandler {
	return func(_ context.Context, call runtime.ToolInvocation) (runtime.ToolOutput, error) {
		if gates == nil {
			return modelProtocolRejection("sofa_qc_handoff is unavailable without a gate controller"), nil
		}
		if !gates.HandoffDraining() {
			return modelProtocolRejection(fmt.Sprintf("%s is only available after QC context pressure reaches the 80%% handoff watermark; keep auditing or call %s when the audit is complete", ToolSofaQCHandoff, ToolSofaQCSubmitVerdict)), nil
		}
		var summary QCHandoffSummary
		if err := decodeStrictJSONObject(call.ArgumentsJSON, &summary); err != nil {
			return modelProtocolRejection(fmt.Sprintf("invalid %s arguments: %v", ToolSofaQCHandoff, err)), nil
		}
		// Scrub the complete user-supplied strings before bounds/truncation so a secret crossing a
		// presentation limit cannot leave an unmatched fragment for the replacement QC session.
		summary = gates.SanitizeQCHandoffSummary(summary)
		if err := summary.NormalizeAndValidate(); err != nil {
			return modelProtocolRejection(fmt.Sprintf("invalid %s summary: %v", ToolSofaQCHandoff, err)), nil
		}
		gates.RecordQCHandoffSummary(summary)
		gates.OnCheckpointPersisted()
		return modelAcceptedJSON(map[string]any{
			"accepted": true,
			"message":  "QC handoff recorded. Stop calling tools and finish your response; the host will open a fresh read-only QC session in the same QC round with this summary and the retained issue ledger.",
		}), nil
	}
}

func qcHandoffSchemaJSON() []byte {
	return mustMarshalSchema(map[string]any{
		"type": "object",
		"properties": map[string]any{
			"audited_files": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"description": "Files already audited in this QC round.",
			},
			"verified_findings": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"description": "Verified findings and draft QC issues, including whether each is already in the ledger.",
			},
			"open_issue_ids": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"description": "QC issue IDs already opened in the retained ledger.",
			},
			"overlay_test_design": map[string]any{
				"type":        "string",
				"description": "Design of the overlay test the QC agent planned or is running.",
			},
			"overlay_test_status": map[string]any{
				"type":        "string",
				"description": "Current status of the overlay test (not started, running, passed, or failed).",
			},
			"remaining_checks": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"description": "Remaining checks to complete after the fresh QC session resumes.",
			},
		},
		"required": []string{
			"audited_files", "verified_findings", "open_issue_ids",
			"overlay_test_design", "overlay_test_status", "remaining_checks",
		},
		"additionalProperties": false,
	})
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

func qcOpenIssuesSchemaJSON() []byte {
	return mustMarshalSchema(map[string]any{
		"type": "object",
		"properties": map[string]any{
			"issues": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"criterion": map[string]any{"type": "string"},
						"code":      map[string]any{"type": "string"},
						"message":   map[string]any{"type": "string"},
						"path": map[string]any{
							"type":        "string",
							"description": "Repair target path (optionally with :line). Use a workspace-relative path, an absolute path under the workspace root (resolved relative before writable_paths matching), or a path under worker-writable artifacts (.sofa/artifacts or /.sofa/artifacts, always accepted); absolute paths outside those known roots are rejected under restricted scope. Include a path for file-backed findings; omit only for findings not tied to a single file.",
						},
						"evidence": map[string]any{"type": "string"},
						"repair_hint": map[string]any{
							"type":        "string",
							"maxLength":   1000,
							"description": "Required when severity is blocker (including the default when severity is omitted): an actionable hint stating (a) the verifiable closure condition (what behavior or invariant closes the issue), (b) one minimal viable fix without locking out equivalent or better implementations, and (c) a concise 'Regression test:' block specifying concrete regression test case(s) (exact setup, input, boundary/interaction condition, and expected assertion) that the Worker must add to lock in the fix and prevent follow-up regressions. Optional for nit/suggestion. Placeholder-only values are rejected; values over 1000 bytes are rejected.",
						},
						"severity": map[string]any{
							"type":        "string",
							"enum":        []string{QCSeverityBlocker, QCSeverityNit, QCSeveritySuggestion},
							"description": "Use blocker only for real engineering defects (logic or contract bugs, security/isolation invariant violations, missing tests, gate failures, or out-of-scope edits) that are reachable through a realistic production/caller/protocol contract; blocker REQUIRES a non-empty realistic_trigger, repro_snippet, and actionable repair_hint. Record non-blocking minor observations (e.g. minor shutdown latency, ephemeral temp files, style/wording) as nit or suggestion; open nits and suggestions do not block pass.",
						},
						"realistic_trigger": map[string]any{
							"type":        "string",
							"description": "Required when severity is blocker (including the default when severity is omitted): describe how a realistic production caller or protocol contract triggers the defect. Artificially contrived extreme mocks that violate upstream contract guarantees (for example permanently blocking an RPC stream while concurrently queueing/closing, or forcing random temp socket reuse) are invalid triggers; record such observations as nit or suggestion instead.",
						},
						"repro_snippet": map[string]any{
							"type":        "string",
							"maxLength":   800,
							"description": "Required when severity is blocker (including the default when severity is omitted): include the minimal reproducible code/input snippet (at most 800 bytes and 15 lines), or a 1-line factual evidence string for non-code blockers (for example \"missing POST /api/v1/... handler\"). Optional for nit/suggestion. Placeholder-only values such as TODO, TBD, N/A, or ... are rejected; oversized snippets are rejected.",
						},
						"repro_file": map[string]any{
							"type":        "string",
							"description": "Optional relative path to a minimal runnable repro test or script saved under the node's qc-repros directory (for example \"r1_nil_deref_test.go\" or \"QC-001_repro_test.go\"). Must be a non-empty regular file at most 32 KiB with no leading '/' or '..' segments.",
						},
					},
					"required":             []string{"criterion", "code", "message"},
					"additionalProperties": false,
				},
			},
		},
		"required":             []string{"issues"},
		"additionalProperties": false,
	})
}

func qcListIssuesSchemaJSON() []byte {
	return mustMarshalSchema(map[string]any{
		"type": "object",
		"properties": map[string]any{
			"status": map[string]any{
				"type":        "string",
				"enum":        []string{"open", "all"},
				"default":     "open",
				"description": "Filter issues by status: \"open\" (default) returns unresolved issues only; \"all\" returns both open and resolved issues.",
			},
		},
		"additionalProperties": false,
	})
}

func qcUpdateIssueHintSchemaJSON() []byte {
	return mustMarshalSchema(map[string]any{
		"type": "object",
		"properties": map[string]any{
			"issue_id": map[string]any{
				"type":        "string",
				"description": "ID of the open blocker issue to update (for example QC-001).",
			},
			"repair_hint": map[string]any{
				"type":        "string",
				"maxLength":   1000,
				"description": "Required: updated actionable repair hint stating (a) the verifiable closure condition, (b) one minimal viable fix without locking out equivalent or better implementations, and (c) a concise 'Regression test:' block specifying concrete regression test case(s) (exact setup, input, boundary/interaction condition, and expected assertion) the Worker must add or update. Placeholder values are rejected; values over 1000 bytes are rejected.",
			},
			"repro_file": map[string]any{
				"type":        "string",
				"description": "Optional relative path to a minimal runnable repro test or script saved under the node's qc-repros directory. Must be a non-empty regular file at most 32 KiB with no leading '/' or '..' segments. Omitting (or repeating the same path) preserves any previously attached repro_file; once set on an issue_id, repro_file is locked and cannot be swapped to a different file.",
			},
		},
		"required":             []string{"issue_id", "repair_hint"},
		"additionalProperties": false,
	})
}

func qcResolveIssuesSchemaJSON() []byte {
	return mustMarshalSchema(map[string]any{
		"type": "object",
		"properties": map[string]any{
			"ids":                 map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"resolution_evidence": map[string]any{"type": "string"},
		},
		"required":             []string{"ids", "resolution_evidence"},
		"additionalProperties": false,
	})
}

func qcSubmitVerdictSchemaJSON() []byte {
	return mustMarshalSchema(map[string]any{
		"type": "object",
		"properties": map[string]any{
			"decision": map[string]any{"type": "string", "enum": []string{"pass", "revise"}},
			"summary":  map[string]any{"type": "string"},
		},
		"required":             []string{"decision", "summary"},
		"additionalProperties": false,
	})
}

func qcRespondReviewSchemaJSON() []byte {
	return mustMarshalSchema(map[string]any{
		"type": "object",
		"properties": map[string]any{
			"decisions": map[string]any{
				"type":     "array",
				"minItems": 1,
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"issue_id": map[string]any{"type": "string"},
						"action":   map[string]any{"type": "string", "enum": []string{"accept", "dispute"}},
						"rationale": map[string]any{
							"type":      "string",
							"minLength": 1,
						},
					},
					"required":             []string{"issue_id", "action", "rationale"},
					"additionalProperties": false,
				},
			},
		},
		"required":             []string{"decisions"},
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

func qcResolveDisputesSchemaJSON() []byte {
	return mustMarshalSchema(map[string]any{
		"type": "object",
		"properties": map[string]any{
			"rulings": map[string]any{
				"type":     "array",
				"minItems": 1,
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"issue_id": map[string]any{"type": "string"},
						"ruling": map[string]any{
							"type": "string",
							"enum": []string{"withdraw", "downgrade", "uphold"},
						},
						"rationale": map[string]any{
							"type":      "string",
							"minLength": 1,
						},
					},
					"required":             []string{"issue_id", "ruling", "rationale"},
					"additionalProperties": false,
				},
			},
		},
		"required":             []string{"rulings"},
		"additionalProperties": false,
	})
}
