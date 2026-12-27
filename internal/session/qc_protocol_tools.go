package session

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/lonegunmanb/sofa/nib/harness/runtime"
	nibsession "github.com/lonegunmanb/sofa/nib/session"
)

const (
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
	// Frozen marks a frozen verification round (relRound > F): omits sofa_qc_update_issue_hint,
	// restricts sofa_qc_open_issues severity enum to ["nit", "suggestion"], and lets the ledger
	// silently downgrade any blocker to nit without path-scope rejection errors.
	Frozen bool
	// DeltaSpans is the incremental diff window for Round 2..F; blockers outside DeltaSpans are
	// passed to the ledger for silent downgrade to nit instead of path-scope rejection.
	DeltaSpans DeltaLineSet
}

// QCListIssuesWorkExtraTools builds the WorkSessionConfig.ExtraTools callback that mounts
// read-only sofa_qc_list_issues when ledger is non-nil.
func QCListIssuesWorkExtraTools(ledger QCLedgerStore, stripRepairHints bool) func(gates *GateController) ([]runtime.HostToolSpec, map[string]runtime.ToolHandler) {
	return func(gates *GateController) ([]runtime.HostToolSpec, map[string]runtime.ToolHandler) {
		if gates != nil {
			if ledger != nil {
				gates.SetNoChangeExtraGuidance(qcNoChangeExtraGuidance)
			} else {
				gates.SetNoChangeExtraGuidance("")
			}
		}
		if ledger == nil {
			return nil, nil
		}
		specs := []runtime.HostToolSpec{qcListIssuesToolSpec()}
		handlers := map[string]runtime.ToolHandler{
			ToolSofaQCListIssues: gates.WrapReadOnlyHostTool(ToolSofaQCListIssues, qcListIssuesHandler(ledger, stripRepairHints)),
		}
		return specs, handlers
	}
}

// QCProtocolTools builds HostToolSpecs and gated ToolHandlers for a QC audit session.
func QCProtocolTools(gates *GateController, ledger QCLedgerStore) ([]runtime.HostToolSpec, map[string]runtime.ToolHandler) {
	return QCProtocolToolsWithOptions(gates, ledger, QCProtocolOptions{})
}

// QCProtocolToolsWithOptions builds HostToolSpecs and gated ToolHandlers for a QC audit
// session, applying the configured writable_paths scope and convergence mode.
func QCProtocolToolsWithOptions(gates *GateController, ledger QCLedgerStore, opts QCProtocolOptions) ([]runtime.HostToolSpec, map[string]runtime.ToolHandler) {
	specs := []runtime.HostToolSpec{
		{
			Name:                 ToolSofaQCOpenIssues,
			Description:          qcOpenIssuesDescription(opts.Frozen),
			ParametersJSONSchema: qcOpenIssuesSchemaJSON(opts.Frozen),
		},
	}
	handlers := map[string]runtime.ToolHandler{
		ToolSofaQCOpenIssues: gates.WrapHostTool(ToolSofaQCOpenIssues, HostToolBusiness, "", qcOpenIssuesHandler(ledger, opts)),
	}
	if !opts.Frozen {
		specs = append(specs, runtime.HostToolSpec{
			Name:                 ToolSofaQCUpdateIssueHint,
			Description:          "Update the actionable repair_hint on an existing open blocker (typically in Round 2+) to record the exact per-issue residual gap the Worker must close next round. The new repair_hint must state (a) the verifiable closure condition, (b) one minimal viable fix without locking out equivalent or better implementations, and (c) a concise 'Regression test:' block specifying concrete regression test case(s) (exact setup, input, boundary/interaction condition, and expected assertion) the Worker must add or update; placeholder values are rejected. Once a repro_file is attached to an issue_id, it is locked and cannot be replaced with a different file (if the original repro passes, resolve the issue via sofa_qc_resolve_issues and open a new issue_id via sofa_qc_open_issues for any new failure). Does not resolve the issue or change its severity.",
			ParametersJSONSchema: qcUpdateIssueHintSchemaJSON(),
		})
		handlers[ToolSofaQCUpdateIssueHint] = gates.WrapHostTool(ToolSofaQCUpdateIssueHint, HostToolBusiness, "", qcUpdateIssueHintHandler(ledger, opts))
	}
	specs = append(specs,
		runtime.HostToolSpec{
			Name:                 ToolSofaQCResolveIssues,
			Description:          "Resolve previously opened QC issues after verifying fixes in the frozen workspace/artifacts.",
			ParametersJSONSchema: qcResolveIssuesSchemaJSON(),
		},
		runtime.HostToolSpec{
			Name:                 ToolSofaQCSubmitVerdict,
			Description:          "Submit final QC verdict ('pass' when 0 open blocker issues remain; open suggestions and nits do not block pass, or 'revise' when >=1 open blocker issues exist).",
			ParametersJSONSchema: qcSubmitVerdictSchemaJSON(),
			RequiresNonHostDrain: true,
		},
		runtime.HostToolSpec{
			Name:                 ToolSofaQCHandoff,
			Description:          "Record a structured QC handoff when context pressure reaches the 80% watermark. The host closes this saturated QC session and opens a fresh read-only QC session in the same QC round with your audited files, verified findings, open issue IDs, overlay test design/status, and remaining checks. Does not mutate the workspace or submit a verdict.",
			ParametersJSONSchema: qcHandoffSchemaJSON(),
		},
	)
	handlers[ToolSofaQCResolveIssues] = gates.WrapHostTool(ToolSofaQCResolveIssues, HostToolBusiness, "", qcResolveIssuesHandler(ledger))
	handlers[ToolSofaQCSubmitVerdict] = gates.WrapHostTool(ToolSofaQCSubmitVerdict, HostToolHandoff, "", qcSubmitVerdictHandler(gates, ledger))
	handlers[ToolSofaQCHandoff] = gates.WrapHostTool(ToolSofaQCHandoff, HostToolCheckpoint, "", qcHandoffHandler(gates))
	if ledger != nil {
		specs = append(specs, qcListIssuesToolSpec())
		handlers[ToolSofaQCListIssues] = gates.WrapReadOnlyHostTool(ToolSofaQCListIssues, qcListIssuesHandler(ledger, false))
	}
	if gates != nil {
		gates.RegisterHostToolSpecs(specs)
	}
	return specs, handlers
}

func qcOpenIssuesDescription(frozen bool) string {
	if frozen {
		return "Record non-blocking nit or suggestion observations during a frozen verification round. Blockers cannot be opened in frozen rounds; any blocker submission is silently downgraded to nit."
	}
	return "Open one or more concrete QC issues tied to declared criteria. Use blocker only for real engineering defects with a realistic production trigger; every blocker REQUIRES a non-empty repro_snippet (minimal repro code/input, or a 1-line factual evidence string for non-code blockers) AND an actionable repair_hint stating (a) the verifiable closure condition, (b) one minimal viable fix without locking out equivalent or better implementations, and (c) a concise 'Regression test:' block specifying concrete regression test case(s) (exact setup, input, boundary/interaction condition, and expected assertion) that the Worker must add to lock in the fix and prevent follow-up regressions. When the worker has a non-universal writable_paths scope, any blocker whose path is outside writable_paths is rejected—file a nit or suggestion instead. Report paths as workspace-relative, absolute under the workspace root (resolved to workspace-relative before matching writable_paths), or under the worker-writable artifacts root (.sofa/artifacts or /.sofa/rw/artifacts, always accepted); absolute paths outside those known roots are rejected. A blocker without path is accepted only for findings not tied to a single file (for file-backed findings include the repair target path and anchor_line so scope enforcement can check it). Documentation, style, or minor non-blocking observations must use nit or suggestion. The host assigns sequential QC-xxx IDs."
}

// WorkNegotiationProtocolTools mounts the host tools available in a negotiation-only
// Worker session.
func WorkNegotiationProtocolTools(
	gates *GateController,
	ledger QCLedgerStore,
	pendingIDs []string,
	round int,
) ([]runtime.HostToolSpec, map[string]runtime.ToolHandler, *NegotiationTurnState) {
	state := &NegotiationTurnState{}
	reqDecisionSpec := nibsession.RequestDecisionToolSpec()
	reqDecisionSpec.Description = "Pause execution to ask the human operator a structured decision question, for example scope approval when a QC blocker cannot be soundly repaired inside the frozen scope."
	specs := []runtime.HostToolSpec{
		{
			Name:                 ToolSofaQCRespondReview,
			Description:          "Respond to every pending open QC blocker with accept or dispute and a concrete rationale. Workspace and shell tools are locked during this negotiation turn.",
			ParametersJSONSchema: qcRespondReviewSchemaJSON(),
			RequiresNonHostDrain: true,
		},
		reqDecisionSpec,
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
			nibsession.RequestDecisionHandler(gates),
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
	ledger QCLedgerStore,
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

func qcOpenIssuesHandler(ledger QCLedgerStore, opts QCProtocolOptions) runtime.ToolHandler {
	return func(_ context.Context, call runtime.ToolInvocation) (runtime.ToolOutput, error) {
		if ledger == nil {
			msg := "qc ledger is not configured"
			return runtime.ToolOutput{ResultType: runtime.HostToolResultFailure, TextResultForLLM: msg, HandlerError: msg}, nil
		}
		var req struct {
			Issues []QCIssueInput `json:"issues"`
		}
		if err := nibsession.DecodeStrictJSONObject(call.ArgumentsJSON, &req); err != nil {
			return nibsession.ModelProtocolRejection(fmt.Sprintf("invalid %s arguments: %v", ToolSofaQCOpenIssues, err)), nil
		}
		if err := validateQCBlockerPathScope(req.Issues, opts); err != nil {
			return nibsession.ModelProtocolRejection(err.Error()), nil
		}
		for i := range req.Issues {
			reproFile, reproErr := ValidateQCReproFile(opts.QCReprosDir, req.Issues[i].ReproFile)
			if reproErr != nil {
				return nibsession.ModelProtocolRejection(fmt.Sprintf("issues[%d]: %v", i, reproErr)), nil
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
			return nibsession.ModelProtocolRejection(err.Error()), nil
		}
		return nibsession.ModelAcceptedJSON(map[string]any{
			"accepted": true,
			"issues":   opened,
		}), nil
	}
}

func validateQCBlockerPathScope(issues []QCIssueInput, opts QCProtocolOptions) error {
	if opts.Frozen || WritablePathsUnrestricted(opts.WritablePaths) {
		return nil
	}
	compacted := CompactWritablePaths(opts.WritablePaths)
	roots := PathScopeRoots{WorkspaceRoot: opts.WorkspaceRoot, ArtifactsRoot: opts.ArtifactsRoot}
	for i, issue := range issues {
		severity := strings.TrimSpace(issue.Severity)
		if severity != "" && severity != QCSeverityBlocker {
			continue
		}
		// If DeltaSpans is active and this blocker is outside the delta window, let the ledger
		// silently downgrade it to nit instead of rejecting with a path-scope tool error.
		if opts.DeltaSpans != nil && !blockerWithinDeltaLocked(issue, roots, opts.DeltaSpans) {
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
		return fmt.Errorf("issues[%d]: blocker path %q is outside the Worker's writable_paths [%s]. The Worker cannot modify files outside writable_paths, so a blocker that requires such edits is not actionable; file it as severity %q or %q instead (or point the blocker at an in-scope path and explain in repair_hint how to resolve it strictly within writable_paths). Declared artifacts under .sofa/artifacts or /.sofa/rw/artifacts are always worker-writable", i, rawPath, scope, QCSeverityNit, QCSeveritySuggestion)
	}
	return nil
}

func qcUpdateIssueHintHandler(ledger QCLedgerStore, opts QCProtocolOptions) runtime.ToolHandler {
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
		if err := nibsession.DecodeStrictJSONObject(call.ArgumentsJSON, &req); err != nil {
			return nibsession.ModelProtocolRejection(fmt.Sprintf("invalid %s arguments: %v", ToolSofaQCUpdateIssueHint, err)), nil
		}
		reproFile, reproErr := ValidateQCReproFile(opts.QCReprosDir, req.ReproFile)
		if reproErr != nil {
			return nibsession.ModelProtocolRejection(reproErr.Error()), nil
		}
		var (
			updated QCIssue
			err     error
		)
		if reproFile != "" {
			if existing, found := findOpenIssueReproFile(ledger, req.IssueID); found && existing != "" && existing != reproFile {
				issueID := strings.TrimSpace(req.IssueID)
				return nibsession.ModelProtocolRejection(fmt.Sprintf(
					"cannot replace locked repro_file %q on issue %q with %q: the original repro_file is locked to prevent goalpost-moving; if the original repro now passes, call %s on %q and open a new issue_id via %s for any new failure",
					existing, issueID, reproFile, ToolSofaQCResolveIssues, issueID, ToolSofaQCOpenIssues,
				)), nil
			}
			updater, ok := ledger.(QCLedgerReproFileUpdater)
			if !ok {
				return nibsession.ModelProtocolRejection("qc ledger does not support updating repro_file"), nil
			}
			updated, err = updater.UpdateIssueHintWithReproFile(req.IssueID, req.RepairHint, reproFile)
		} else {
			updated, err = ledger.UpdateIssueHint(req.IssueID, req.RepairHint)
		}
		if err != nil {
			return nibsession.ModelProtocolRejection(err.Error()), nil
		}
		return nibsession.ModelAcceptedJSON(map[string]any{
			"accepted": true,
			"issue":    updated,
		}), nil
	}
}

func findOpenIssueReproFile(ledger QCLedgerStore, rawID string) (string, bool) {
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

func qcListIssuesToolSpec() runtime.HostToolSpec {
	return runtime.HostToolSpec{
		Name:                 ToolSofaQCListIssues,
		Description:          "Read-only query of the host-owned QC issue ledger. status defaults to \"open\" (unresolved issues); use \"all\" to include resolved issues. Returns open_count and the current issues without modifying the ledger or workspace.",
		ParametersJSONSchema: qcListIssuesSchemaJSON(),
		RequiresNonHostDrain: false,
	}
}

func qcListIssuesHandler(ledger QCLedgerStore, stripRepairHints bool) runtime.ToolHandler {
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
		return nibsession.ModelAcceptedJSON(qcListIssuesPayload{OpenCount: openCount, Issues: issues}), nil
	}
}

func parseQCListIssuesStatus(raw []byte) (string, *runtime.ToolOutput) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "open", nil
	}
	var fields map[string]json.RawMessage
	if err := nibsession.DecodeStrictJSONObject(trimmed, &fields); err != nil {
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
		out := nibsession.ModelProtocolRejection(fmt.Sprintf("invalid %s status %q: must be \"open\" or \"all\"", ToolSofaQCListIssues, status))
		return "", &out
	}
}

func qcListIssuesArgumentRejection(reason string) runtime.ToolOutput {
	return nibsession.ModelProtocolRejection(fmt.Sprintf("invalid %s arguments: %s", ToolSofaQCListIssues, reason))
}

func qcListIssuesSource(ledger QCLedgerStore, statusFilter string) ([]QCIssue, int) {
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

func qcResolveIssuesHandler(ledger QCLedgerStore) runtime.ToolHandler {
	return func(_ context.Context, call runtime.ToolInvocation) (runtime.ToolOutput, error) {
		if ledger == nil {
			msg := "qc ledger is not configured"
			return runtime.ToolOutput{ResultType: runtime.HostToolResultFailure, TextResultForLLM: msg, HandlerError: msg}, nil
		}
		var req struct {
			IDs                []string `json:"ids"`
			ResolutionEvidence string   `json:"resolution_evidence"`
		}
		if err := nibsession.DecodeStrictJSONObject(call.ArgumentsJSON, &req); err != nil {
			return nibsession.ModelProtocolRejection(fmt.Sprintf("invalid %s arguments: %v", ToolSofaQCResolveIssues, err)), nil
		}
		resolved, err := ledger.ResolveIssues(req.IDs, req.ResolutionEvidence)
		if err != nil {
			return nibsession.ModelProtocolRejection(err.Error()), nil
		}
		return nibsession.ModelAcceptedJSON(map[string]any{
			"accepted": true,
			"resolved": resolved,
		}), nil
	}
}

func qcSubmitVerdictHandler(gates *GateController, ledger QCLedgerStore) runtime.ToolHandler {
	return func(_ context.Context, call runtime.ToolInvocation) (runtime.ToolOutput, error) {
		if ledger == nil {
			msg := "qc ledger is not configured"
			return runtime.ToolOutput{ResultType: runtime.HostToolResultFailure, TextResultForLLM: msg, HandlerError: msg}, nil
		}
		var req struct {
			Decision string `json:"decision"`
			Summary  string `json:"summary"`
		}
		if err := nibsession.DecodeStrictJSONObject(call.ArgumentsJSON, &req); err != nil {
			gates.RecordRejectedHandoff()
			return nibsession.ModelProtocolRejection(fmt.Sprintf("invalid %s arguments: %v", ToolSofaQCSubmitVerdict, err)), nil
		}
		verdict, err := ledger.SubmitVerdict(req.Decision, req.Summary)
		if err != nil {
			gates.RecordRejectedHandoff()
			return nibsession.ModelProtocolRejection(err.Error()), nil
		}
		copied := verdict
		gates.CompleteRound(PhaseOutcome{
			Status:  OutcomeQCCompleted,
			Summary: verdict.Summary,
			Payload: &copied,
		})
		return nibsession.ModelAcceptedJSON(map[string]any{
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
	ledger QCLedgerStore,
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
			return nibsession.ModelProtocolRejection("negotiation round must be positive"), nil
		}
		var req struct {
			Decisions []qcWorkerDecision `json:"decisions"`
		}
		if err := nibsession.DecodeStrictJSONObject(call.ArgumentsJSON, &req); err != nil {
			return nibsession.ModelProtocolRejection(fmt.Sprintf("invalid %s arguments: %v", ToolSofaQCRespondReview, err)), nil
		}
		if err := validateWorkerNegotiationDecisions(ledger, pendingIDs, req.Decisions); err != nil {
			return nibsession.ModelProtocolRejection(err.Error()), nil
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

		gates.CompleteRound(PhaseOutcome{
			Status:  OutcomeSucceeded,
			Summary: fmt.Sprintf("worker negotiated %d QC blocker(s)", len(req.Decisions)),
		})
		return nibsession.ModelAcceptedJSON(map[string]any{
			"accepted":     true,
			"accepted_ids": accepted,
			"disputed_ids": disputed,
		}), nil
	}
}

func qcResolveDisputesHandler(
	gates *GateController,
	ledger QCLedgerStore,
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
			return nibsession.ModelProtocolRejection("negotiation round must be positive"), nil
		}
		var req struct {
			Rulings []qcDisputeRuling `json:"rulings"`
		}
		if err := nibsession.DecodeStrictJSONObject(call.ArgumentsJSON, &req); err != nil {
			return nibsession.ModelProtocolRejection(fmt.Sprintf("invalid %s arguments: %v", ToolSofaQCResolveDisputes, err)), nil
		}
		if err := validateQCDisputeRulings(ledger, disputedIDs, req.Rulings); err != nil {
			return nibsession.ModelProtocolRejection(err.Error()), nil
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

		gates.CompleteRound(PhaseOutcome{
			Status:  OutcomeSucceeded,
			Summary: fmt.Sprintf("qc adjudicated %d disputed blocker(s)", len(req.Rulings)),
		})
		return nibsession.ModelAcceptedJSON(map[string]any{
			"accepted":       true,
			"upheld_ids":     upheld,
			"withdrawn_ids":  withdrawn,
			"downgraded_ids": downgraded,
		}), nil
	}
}

func applyQCDisputeRulings(
	ledger QCLedgerStore,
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

func withdrawQCDispute(ledger QCLedgerStore, id string, round int, rationale string) error {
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

func validateWorkerNegotiationDecisions(ledger QCLedgerStore, pendingIDs []string, decisions []qcWorkerDecision) error {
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

func validateQCDisputeRulings(ledger QCLedgerStore, disputedIDs []string, rulings []qcDisputeRuling) error {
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

func openBlockerIDSet(ledger QCLedgerStore) map[string]struct{} {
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
			return nibsession.ModelProtocolRejection("sofa_qc_handoff is unavailable without a gate controller"), nil
		}
		if !gates.HandoffDraining() {
			return nibsession.ModelProtocolRejection(fmt.Sprintf("%s is only available after QC context pressure reaches the 80%% handoff watermark; keep auditing or call %s when the audit is complete", ToolSofaQCHandoff, ToolSofaQCSubmitVerdict)), nil
		}
		var summary QCHandoffSummary
		if err := nibsession.DecodeStrictJSONObject(call.ArgumentsJSON, &summary); err != nil {
			return nibsession.ModelProtocolRejection(fmt.Sprintf("invalid %s arguments: %v", ToolSofaQCHandoff, err)), nil
		}
		summary = sanitizeQCHandoffSummary(summary, gates.ScrubText)
		if err := summary.NormalizeAndValidate(); err != nil {
			return nibsession.ModelProtocolRejection(fmt.Sprintf("invalid %s summary: %v", ToolSofaQCHandoff, err)), nil
		}
		gates.RecordHandoffPayload(summary.Clone())
		gates.OnCheckpointPersisted()
		return nibsession.ModelAcceptedJSON(map[string]any{
			"accepted": true,
			"message":  "QC handoff recorded. Stop calling tools and finish your response; the host will open a fresh read-only QC session in the same QC round with this summary and the retained issue ledger.",
		}), nil
	}
}

func qcHandoffSchemaJSON() []byte {
	return nibsession.MustMarshalSchema(map[string]any{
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

func qcOpenIssuesSchemaJSON(frozen bool) []byte {
	severityEnum := []string{QCSeverityBlocker, QCSeverityNit, QCSeveritySuggestion}
	severityDesc := "Use blocker only for real engineering defects (logic or contract bugs, security/isolation invariant violations, missing tests, gate failures, or out-of-scope edits) that are reachable through a realistic production/caller/protocol contract; blocker REQUIRES a non-empty realistic_trigger, repro_snippet, and actionable repair_hint. Record non-blocking minor observations (e.g. minor shutdown latency, ephemeral temp files, style/wording) as nit or suggestion; open nits and suggestions do not block pass."
	if frozen {
		severityEnum = []string{QCSeverityNit, QCSeveritySuggestion}
		severityDesc = "Frozen verification round: only non-blocking nit or suggestion observations are permitted."
	}
	return nibsession.MustMarshalSchema(map[string]any{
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
							"description": "Repair target path (optionally with :line). Use a workspace-relative path, an absolute path under the workspace root (resolved relative before writable_paths matching), or a path under worker-writable artifacts (.sofa/artifacts or /.sofa/rw/artifacts, always accepted); absolute paths outside those known roots are rejected under restricted scope. Include a path for file-backed findings; omit only for findings not tied to a single file.",
						},
						"anchor_line": map[string]any{
							"type":        "integer",
							"minimum":     1,
							"description": "1-based line number in path where the defect is anchored (required for incremental Round 2..F blockers to fall inside the changed diff spans).",
						},
						"evidence": map[string]any{"type": "string"},
						"repair_hint": map[string]any{
							"type":        "string",
							"maxLength":   1000,
							"description": "Required when severity is blocker (including the default when severity is omitted): an actionable hint stating (a) the verifiable closure condition (what behavior or invariant closes the issue), (b) one minimal viable fix without locking out equivalent or better implementations, and (c) a concise 'Regression test:' block specifying concrete regression test case(s) (exact setup, input, boundary/interaction condition, and expected assertion) that the Worker must add to lock in the fix and prevent follow-up regressions. Optional for nit/suggestion. Placeholder-only values are rejected; values over 1000 bytes are rejected.",
						},
						"severity": map[string]any{
							"type":        "string",
							"enum":        severityEnum,
							"description": severityDesc,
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
	return nibsession.MustMarshalSchema(map[string]any{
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
	return nibsession.MustMarshalSchema(map[string]any{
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
	return nibsession.MustMarshalSchema(map[string]any{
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
	return nibsession.MustMarshalSchema(map[string]any{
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
	return nibsession.MustMarshalSchema(map[string]any{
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

func qcResolveDisputesSchemaJSON() []byte {
	return nibsession.MustMarshalSchema(map[string]any{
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
