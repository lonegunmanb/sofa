package runner

import (
	"encoding/json"
	"fmt"
	"path"
	"sort"
	"strings"

	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/internal/session"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/lonegunmanb/sofa/nib/artifact"
	sandboxruntime "github.com/lonegunmanb/sofa/nib/sandbox/runtime"
	toolruntime "github.com/lonegunmanb/sofa/nib/tool/runtime"
)

// HostSandboxRuntime is the sandbox runtime name that runs agent sessions directly
// on the host instead of inside a container.
const HostSandboxRuntime = "host"

const (
	hostArtifactsRoot = ".sofa/artifacts"
	hostImportsRoot   = ".sofa/imports"

	agentEscalatedTrigger = "agent_escalated"

	// nestedEngineSocketPath is the isolated nested container engine endpoint the
	// isolation sidecar pre-connects before a Work or QC session starts.
	nestedEngineSocketPath = "unix:///.sofa/engine/engine.sock"
	// nestedEngineTCPPort mirrors runtime.ContainerNestingTCPPort, the mutual-TLS
	// port served by the dedicated isolated-kernel DinD sidecar.
	nestedEngineTCPPort = 2376
)

// qcAuditSystemPrompt is the domain-level QC instruction rendered against the
// resolved path layout; the host-owned read-only runtime contract is appended
// after it.
func qcAuditSystemPrompt(layout promptPathLayout) string {
	return fmt.Sprintf(
		"Perform an independent, read-only quality control audit of %s and %s against all declared criteria.",
		layout.workingDir, layout.artifactsRoot,
	)
}

// promptPathLayout resolves the workspace-relative layout an agent observes: the
// container mount layout (absolute /workspace, /.sofa/...) or the host layout
// (host workspace directory with .sofa/... relative to it).
type promptPathLayout struct {
	workingDir    string
	artifactsRoot string
	importsRoot   string
	qcReprosRoot  string
}

func newPromptPathLayout(sandboxRuntime, hostWorkingDir string) promptPathLayout {
	return newPromptPathLayoutWithQCRepros(sandboxRuntime, hostWorkingDir, "", false)
}

func newPromptPathLayoutWithQCRepros(sandboxRuntime, hostWorkingDir, hostQCReprosDir string, dualRoot bool) promptPathLayout {
	if strings.EqualFold(strings.TrimSpace(sandboxRuntime), HostSandboxRuntime) {
		workingDir := strings.TrimSpace(hostWorkingDir)
		if workingDir == "" {
			workingDir = "."
		}
		qcReprosRoot := strings.TrimSpace(hostQCReprosDir)
		if qcReprosRoot == "" {
			qcReprosRoot = "$" + QCReprosEnvVar
		}
		return promptPathLayout{
			workingDir:    workingDir,
			artifactsRoot: hostArtifactsRoot,
			importsRoot:   hostImportsRoot,
			qcReprosRoot:  qcReprosRoot,
		}
	}
	qcReprosRoot := ContainerQCReprosDir
	if dualRoot {
		qcReprosRoot = sandboxruntime.ContainerRWQCReprosDir
	}
	return promptPathLayout{
		workingDir:    sandboxruntime.DefaultContainerWorkingDir,
		artifactsRoot: workerspec.ContainerArtifactsRoot,
		importsRoot:   workerspec.ContainerImportsRoot,
		qcReprosRoot:  qcReprosRoot,
	}
}

// isHost reports whether the layout targets the host filesystem rather than a
// container mount.
func (l promptPathLayout) isHost() bool {
	return l.artifactsRoot == hostArtifactsRoot
}

// terminateToolName resolves the tool that ends a Work turn: the configured
// terminate binding when present, otherwise the default protocol tool.
func terminateToolName(bindings []toolruntime.ToolBinding) string {
	for _, b := range bindings {
		if !b.Terminate {
			continue
		}
		if name := strings.TrimSpace(b.EffectiveName()); name != "" {
			return name
		}
	}
	return session.ToolSofaCompleteWork
}

func (l promptPathLayout) artifactPath(art workerspec.Artifact) string {
	rel := strings.TrimSpace(art.Path)
	if rel == "" {
		rel = art.Name
	}
	return path.Join(l.artifactsRoot, rel)
}

func (l promptPathLayout) importPath(imported workerspec.ImportArtifact) string {
	return path.Join(l.importsRoot, workerspec.EffectiveImportRelPath(imported))
}

// workRuntimeContractInput captures the host-owned runtime facts rendered into
// each Work session's system prompt.
type workRuntimeContractInput struct {
	SandboxRuntime   string
	WorkingDir       string
	WritablePaths    []string
	Artifacts        map[string]workerspec.Artifact
	Imports          map[string]workerspec.ImportArtifact
	TerminateTool    string
	Fallbacks        []workerspec.FallbackConfig
	ContainerNesting *sandboxspec.ContainerNestingSpec
	QCLedger         *session.QCLedger
	// StripRepairHints omits QC repair hints during post-arbitration rework prompts.
	StripRepairHints bool
	// BoardConversation is the node board conversation rendered read-only so an audit cannot
	// contradict a decision the human already made.
	BoardConversation []session.ConversationEntry
	// QCReprosDir is the host qc-repros directory path (used in host mode to advertise the exact
	// read-only repro handoff path; container mode always uses /.sofa/qc-repros).
	QCReprosDir string
	// DualRoot selects the canonical /.sofa/rw/qc-repros path of a shared dual-root node container.
	DualRoot bool
}

// qcRuntimeContractInput captures the host-owned runtime facts rendered into
// each QC session's system prompt.
type qcRuntimeContractInput struct {
	SandboxRuntime   string
	WorkingDir       string
	WritablePaths    []string
	Artifacts        map[string]workerspec.Artifact
	ContainerNesting *sandboxspec.ContainerNestingSpec
	QCLedger         *session.QCLedger
	// BoardConversation is the node board conversation rendered read-only so an audit cannot
	// contradict a decision the human already made.
	BoardConversation []session.ConversationEntry
	// QCReprosDir is the host qc-repros directory path (used in host mode to advertise the exact
	// writable repro handoff path; container mode always uses /.sofa/qc-repros).
	QCReprosDir string
	// DualRoot selects the canonical /.sofa/rw/qc-repros path of a shared dual-root node container.
	DualRoot bool
	// Frozen narrows the QC system prompt to verification-only mode for relRound > F.
	Frozen bool
	// PriorTriageCalibration injects prior revise_triage downgrade rulings into Round 2..F system prompts.
	PriorTriageCalibration string
}

// buildWorkRuntimeContractPrompt renders the host-owned runtime environment and
// protocol tool contract appended to the Work system prompt.
func buildWorkRuntimeContractPrompt(in workRuntimeContractInput) string {
	layout := newPromptPathLayoutWithQCRepros(in.SandboxRuntime, in.WorkingDir, in.QCReprosDir, in.DualRoot)
	terminateTool := strings.TrimSpace(in.TerminateTool)
	if terminateTool == "" {
		terminateTool = session.ToolSofaCompleteWork
	}

	var b strings.Builder
	b.WriteString("## Runtime & Protocol Constraints\n\n")
	b.WriteString("### Working directory and Git ownership\n")
	fmt.Fprintf(&b, "- Working directory: %s\n", layout.workingDir)
	b.WriteString("- NEVER run git add, git commit, git push, git checkout, git reset, or git clean. " +
		"The sofa host manages Git checkpoints, branch creation, and pushes automatically; " +
		"only write ordinary files and let the host capture them.\n")

	b.WriteString("\n### Write boundaries\n")
	switch {
	case in.WritablePaths == nil:
		b.WriteString("- You may create or modify ordinary workspace files, but you MUST NOT touch " +
			"`.git/` or `.sofa/` internal control files.\n")
	case len(compactStrings(in.WritablePaths)) == 0:
		b.WriteString("- Workspace writes are forbidden: `writable_paths` is explicitly empty, so " +
			"do NOT create, modify, or delete any workspace file. Only declared output artifacts " +
			"may be written. Never touch `.git/` or `.sofa/` control files.\n")
	default:
		b.WriteString("- Allowed writable paths (workspace-relative globs; modify nothing else):\n")
		for _, p := range compactStrings(in.WritablePaths) {
			fmt.Fprintf(&b, "  - `%s`\n", p)
		}
		b.WriteString("- You MUST NOT touch `.git/` or `.sofa/` control files even when they " +
			"appear to match an allowed glob.\n")
	}

	if section := renderContainerNestingSection(in.SandboxRuntime, layout, in.ContainerNesting); section != "" {
		b.WriteString("\n")
		b.WriteString(section)
	}

	if imports := sortedImports(in.Imports); len(imports) > 0 {
		b.WriteString("\n### Imported artifacts (read-only)\n")
		for _, imported := range imports {
			line := fmt.Sprintf("- %s: %s", imported.Name, layout.importPath(imported))
			if desc := strings.TrimSpace(imported.Desc); desc != "" {
				line += " — " + desc
			}
			b.WriteString(line + "\n")
		}
	}

	if arts := sortedArtifacts(in.Artifacts); len(arts) > 0 {
		b.WriteString("\n### Declared output artifacts\n")
		for _, art := range arts {
			b.WriteString(renderArtifactLine(art, layout.artifactPath(art)))
		}
	}

	if section := criticalQCReworkContractWithReprosRoot(in.QCLedger, in.StripRepairHints, layout.qcReprosRoot); section != "" {
		b.WriteString("\n")
		b.WriteString(section)
	}

	b.WriteString("\n### Protocol tools\n")
	fmt.Fprintf(&b, "- At key milestones call `%s` with a structured progress diary (`completed`, `next_steps`).\n",
		session.ToolSofaCheckpoint)
	fmt.Fprintf(&b, "- Once all work and declared artifacts are written and self-verified, you MUST call `%s` "+
		"to end the turn. Never stop with plain text only.\n", terminateTool)
	fmt.Fprintf(&b, "- Call `%s` only when blocked on requirement ambiguity or human sign-off.\n",
		session.ToolSofaRequestDecision)
	fmt.Fprintf(&b, "- When blocked on scope, `%s` may include `requested_writable_paths` (workspace-relative paths) "+
		"to ask the operator for temporary write access; you cannot grant paths yourself.\n", session.ToolSofaRequestDecision)
	if in.QCLedger != nil {
		fmt.Fprintf(&b, "- Call `%s` at any time to re-fetch the current QC issues read-only after context compaction or session resume.\n",
			toolSofaQCListIssues)
	}
	if fallbacks := agentEscalatedFallbackNames(in.Fallbacks); len(fallbacks) > 0 {
		fmt.Fprintf(&b, "- Escalation fallbacks: %s. Call `%s` with the chosen fallback name when the task exceeds your scope.\n",
			formatQuotedList(fallbacks), session.ToolSofaEscalate)
	}

	return strings.TrimRight(b.String(), "\n")
}

// boardDecisionReadOnlyMarker makes the authority of human board decisions explicit and states
// that the rendered conversation is context only: an agent may never answer itself on the board.
const boardDecisionReadOnlyMarker = "Treat this as read-only context: human decisions are authoritative and win " +
	"over your own reasoning, and you must never post a board message to answer a human. " +
	"Never flag a choice the human already made as a blocker."

// boardConversationKinds are the entry kinds a board decision summary renders. Agent replies are
// omitted because they are the machine's own output, not human authority.
func isBoardDecisionEntry(kind session.ConversationKind) bool {
	switch kind {
	case session.ConversationKindHumanMessage, session.ConversationKindDecisionResponse, session.ConversationKindRerunDivider:
		return true
	default:
		return false
	}
}

// formatBoardDecisionContext renders the still-open board conversation oldest first, so every
// downstream prompt shares the same human decisions instead of re-deriving them.
func formatBoardDecisionContext(entries []session.ConversationEntry) string {
	ordered := make([]session.ConversationEntry, 0, len(entries))
	for _, entry := range entries {
		if entry.Archived || !isBoardDecisionEntry(entry.Kind) {
			continue
		}
		ordered = append(ordered, entry)
	}
	if len(ordered) == 0 {
		return ""
	}
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].TimelineSeq < ordered[j].TimelineSeq })

	var b strings.Builder
	b.WriteString("## Human Board Decisions\n\n")
	b.WriteString(boardDecisionReadOnlyMarker)
	b.WriteString("\n\n")
	for _, entry := range ordered {
		switch entry.Kind {
		case session.ConversationKindHumanMessage:
			text := strings.TrimSpace(entry.Text)
			if text == "" {
				continue
			}
			fmt.Fprintf(&b, "- [seq %d, epoch %d] human message: %s\n", entry.TimelineSeq, entry.Epoch, text)
		case session.ConversationKindDecisionResponse:
			// A mixed card (top-level option + structured questions) carries the structured answers
			// digest in Text, so the option must never shadow it.
			answer := strings.TrimSpace(entry.SelectedOption)
			text := strings.TrimSpace(entry.Text)
			switch {
			case answer == "":
				answer = text
			case text != "" && text != answer:
				answer = answer + " — " + text
			}
			fmt.Fprintf(&b, "- [seq %d, epoch %d] human decision", entry.TimelineSeq, entry.Epoch)
			if question := strings.TrimSpace(entry.Question); question != "" {
				fmt.Fprintf(&b, " on %q", question)
			}
			fmt.Fprintf(&b, ": %s\n", answer)
		case session.ConversationKindRerunDivider:
			reason := strings.TrimSpace(entry.Text)
			if reason == "" {
				reason = "operator rerun"
			}
			fmt.Fprintf(&b, "- [seq %d, epoch %d] operator rerun: %s\n", entry.TimelineSeq, entry.Epoch, reason)
		}
	}
	return strings.TrimSpace(b.String())
}

// buildWorkNegotiationSystemPrompt adds the Worker-only critical review contract and

// complete historical ledger to the resumed Work session's system prompt.
func buildWorkNegotiationSystemPrompt(base string, ledger *session.QCLedger) string {
	var b strings.Builder
	b.WriteString("## QC Negotiation Phase\n\n")
	b.WriteString("Workspace, shell, MCP, edit, create, and all ordinary host tools are physically locked. ")
	b.WriteString("The only available host tools are `sofa_qc_respond_review` and `sofa_request_decision`.\n\n")
	b.WriteString("- Do not blindly comply with QC. Re-check every open blocker against the original blueprint, frozen contracts, source evidence, and the complete review ledger.\n")
	b.WriteString("- You must cross-check historical review records for duplicate findings and self-contradictory QC requirements across rounds.\n")
	b.WriteString("- If a finding is factually wrong, contradicts an earlier QC requirement, duplicates an already settled point, or is only a non-blocking documentation/style detail, mark it `dispute` and cite concrete evidence.\n")
	b.WriteString("- Mark `accept` only when the finding is a genuine engineering defect that requires a code or test change.\n")
	b.WriteString("- If a finding cannot be soundly repaired inside the frozen scope, or QC flags a scope-boundary blocker alongside a functional blocker, call `" + session.ToolSofaRequestDecision + "` immediately to request operator scope approval instead of accepting, disputing, or attempting edits. The negotiation edit lock stays active and the run pauses for the human decision.\n")
	if ledger != nil {
		b.WriteString("\n")
		b.WriteString(formatQCLedgerHistoryForPrompt(ledger, false))
		b.WriteString("\n")
	}
	return appendPromptSection(base, strings.TrimSpace(b.String()))
}

// buildWorkNegotiationPrompt renders the exact blocker set the Worker must answer.
func buildWorkNegotiationPrompt(pending []session.QCIssue, ledger *session.QCLedger, conversation []session.ConversationEntry, round, maxRounds int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "QC Negotiation Round %d of at most %d\n\n", round, maxRounds)
	b.WriteString("Respond to every pending open blocker exactly once using `sofa_qc_respond_review`:\n")
	for _, issue := range pending {
		fmt.Fprintf(&b, "- %s [%s/%s]: %s", issue.ID, issue.Criterion, issue.Code, issue.Message)
		if issue.Evidence != "" {
			fmt.Fprintf(&b, " — evidence: %s", issue.Evidence)
		}
		if issue.RepairHint != "" {
			fmt.Fprintf(&b, " — hint: %s", issue.RepairHint)
		}
		if issue.ReproFile != "" {
			fmt.Fprintf(&b, " — repro_file: %s", issue.ReproFile)
		}
		b.WriteByte('\n')
	}
	b.WriteString("\nDispute with concrete historical or source evidence when the finding is not a real blocker. Accept only genuine defects.")
	b.WriteString("\n\nIf a blocker cannot be soundly repaired inside the frozen scope, or QC flags a scope-boundary blocker, call `" + session.ToolSofaRequestDecision + "` now to request operator scope approval instead of accepting or disputing; workspace and edit tools remain locked during negotiation.")
	if board := formatBoardDecisionContext(conversation); board != "" {
		b.WriteString("\n\n")
		b.WriteString(board)
	}
	if ledger != nil {
		b.WriteString("\n\n")
		b.WriteString(formatQCLedgerHistoryForPrompt(ledger, false))
	}
	return strings.TrimSpace(b.String())
}

// buildQCNegotiationSystemPrompt adds the read-only adjudication contract and complete
// historical ledger to the resumed QC session.
func buildQCNegotiationSystemPrompt(base string, ledger *session.QCLedger) string {
	var b strings.Builder
	b.WriteString("## QC Dispute Adjudication\n\n")
	b.WriteString("Review only the disputed blockers below in the read-only frozen workspace. ")
	b.WriteString("Call `sofa_qc_resolve_disputes` exactly once and rule every disputed ID:\n\n")
	b.WriteString("- `withdraw`: the Worker's evidence disproves the finding or it is outside the frozen contract scope.\n")
	b.WriteString("- `downgrade`: the concern is a non-blocking suggestion, including documentation/style/wording notes.\n")
	b.WriteString("- `uphold`: a real engineering defect remains; cite concrete source or contract evidence.\n")
	b.WriteString("- Cross-check the complete review history and avoid contradictory or newly invented requirements.\n")
	if ledger != nil {
		b.WriteString("\n")
		b.WriteString(ledger.FormatHistoryForPrompt())
		b.WriteString("\n")
	}
	return appendPromptSection(base, strings.TrimSpace(b.String()))
}

// buildQCNegotiationPrompt injects the disputed set and Worker rebuttals.
func buildQCNegotiationPrompt(disputed []session.QCIssue, ledger *session.QCLedger, conversation []session.ConversationEntry, round int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "QC Negotiation Adjudication Round %d\n\n", round)
	b.WriteString("Adjudicate every disputed blocker exactly once with `sofa_qc_resolve_disputes`:\n")
	for _, issue := range disputed {
		fmt.Fprintf(&b, "- %s [%s/%s]: %s", issue.ID, issue.Criterion, issue.Code, issue.Message)
		if issue.NegotiationHistory != nil {
			for i := len(issue.NegotiationHistory) - 1; i >= 0; i-- {
				entry := issue.NegotiationHistory[i]
				if entry.Actor == "worker" && entry.Action == "dispute" {
					fmt.Fprintf(&b, "\n  Worker dispute: %s", entry.Rationale)
					break
				}
			}
		}
		b.WriteByte('\n')
	}
	b.WriteString("\nInspect the frozen source as needed before ruling. Use the complete ledger below to detect duplicates and contradictions.")
	if board := formatBoardDecisionContext(conversation); board != "" {
		b.WriteString("\n\n")
		b.WriteString(board)
	}
	if ledger != nil {
		b.WriteString("\n\n")
		b.WriteString(ledger.FormatHistoryForPrompt())
	}
	return strings.TrimSpace(b.String())
}

func criticalQCReworkContract(ledger *session.QCLedger, stripRepairHints bool) string {
	return criticalQCReworkContractWithReprosRoot(ledger, stripRepairHints, ContainerQCReprosDir)
}

func criticalQCReworkContractWithReprosRoot(ledger *session.QCLedger, stripRepairHints bool, qcReprosRoot string) string {
	if ledger == nil || len(ledger.OpenBlockerIssuesSnapshot()) == 0 {
		return ""
	}
	regressionRule := ""
	if !stripRepairHints {
		regressionRule = "\n- For every genuine blocker you fix, you MUST also implement the concrete regression test case(s) specified in QC's `repair_hint` (such as its `Regression test:` block — exact setup, input, boundary/interaction condition, and expected assertion) to lock in the fix and prevent follow-up regressions."
	}
	reproRule := ""
	for _, iss := range ledger.OpenBlockerIssuesSnapshot() {
		if strings.TrimSpace(iss.ReproFile) != "" {
			reproRule = fmt.Sprintf("\n- When a blocker includes a read-only `repro_file` under `%s`, inspect or copy it into the workspace, run it first to confirm it fails (red), then implement the fix and verify it passes (green).", qcReprosRoot)
			break
		}
	}
	contract := strings.TrimSpace(`### Critical QC rework review

- Do not blindly comply with QC. Before editing, verify each blocker against the original blueprint, frozen contracts, source, and the complete historical review ledger.
- Cross-check duplicate findings and self-contradictory QC requirements across rounds. Do not implement mutually inconsistent requests.
- Repair genuine engineering defects. If a requirement is contradictory or evidence disproves a finding, escalate the conflict through the available Work protocol instead of silently degrading the design.` + reproRule + regressionRule + `
- If QC raises a scope-boundary blocker alongside a functional blocker, do not burn extra QC rounds debating scope with QC: immediately call ` + "`" + session.ToolSofaRequestDecision + "`" + ` to request operator scope approval.
- If context compaction drops the rework list, call ` + "`" + toolSofaQCListIssues + "`" + ` to re-fetch the current QC ledger instead of re-reading files.`)
	history := formatQCLedgerHistoryForPrompt(ledger, stripRepairHints)
	if history == "" {
		return contract
	}
	return strings.TrimSpace(contract + "\n\n" + history)
}

type qcLedgerPromptSnapshot struct {
	Criteria            map[string]string `json:"criteria"`
	NextSeq             int               `json:"next_seq"`
	History             []session.QCIssue `json:"history"`
	ArbitrationExecuted bool              `json:"arbitration_executed,omitempty"`
	PendingFreshQC      bool              `json:"pending_fresh_qc,omitempty"`
}

// formatQCLedgerHistoryForPrompt renders the ledger history for a prompt while keeping withheld
// repair hints suppressed. It projects through the snapshot API so the live ledger is never mutated.
func formatQCLedgerHistoryForPrompt(ledger *session.QCLedger, stripRepairHints bool) string {
	if ledger == nil {
		return ""
	}
	if !stripRepairHints && !qcLedgerHasSupersededIssue(ledger) {
		return ledger.FormatHistoryForPrompt()
	}
	raw, err := ledger.Snapshot()
	if err != nil {
		return ""
	}
	var snap qcLedgerPromptSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return ""
	}
	for i := range snap.History {
		withheld := stripRepairHints || snap.History[i].ResolutionEvidence == session.QCSupersededByArbitrationReason
		if !withheld {
			continue
		}
		snap.History[i].RepairHint = ""
		for j := range snap.History[i].NegotiationHistory {
			if snap.History[i].NegotiationHistory[j].Action == "update_hint" {
				snap.History[i].NegotiationHistory[j].Rationale = ""
			}
		}
	}
	filtered, err := json.Marshal(snap)
	if err != nil {
		return ""
	}
	var projected session.QCLedger
	if err := projected.Restore(filtered); err != nil {
		return ""
	}
	return projected.FormatHistoryForPrompt()
}

func qcLedgerHasSupersededIssue(ledger *session.QCLedger) bool {
	for _, issue := range ledger.AllIssues() {
		if issue.ResolutionEvidence == session.QCSupersededByArbitrationReason {
			return true
		}
	}
	return false
}

// frozenQCAuditSystemPrompt is the narrowed lead instruction for frozen verification rounds (relRound > F).
const frozenQCAuditSystemPrompt = "This is a frozen verification round. Inspect the latest micro-patch for hardcoded test-literal cheating, and treat the locked repros under /.sofa/qc-repros/* as the only executable repro artifacts. For an open blocker with a repro_file, run its locked repro file and verify whether that blocker is fixed. For an open blocker without a repro_file, verify its repair_hint closure condition against the latest diff or an exact named test; once the condition is satisfied, resolve the blocker. Opening new blockers and updating repair_hint are disabled in frozen rounds: if you detect test-literal hardcoding or cheating on an open blocker, do NOT resolve that blocker—submit a `revise` verdict explaining the cheating evidence in `summary`."

// frozenQCAuditSystemPromptFor renders the frozen-round lead against the selected path layout.
// Container layouts keep the exact frozenQCAuditSystemPrompt text; host layouts advertise the
// host QC repros directory instead of the container-only /.sofa/qc-repros path.
func frozenQCAuditSystemPromptFor(layout promptPathLayout) string {
	root := strings.TrimSpace(layout.qcReprosRoot)
	if root == "" || root == ContainerQCReprosDir {
		return frozenQCAuditSystemPrompt
	}
	return strings.Replace(
		frozenQCAuditSystemPrompt,
		ContainerQCReprosDir+"/*",
		strings.TrimRight(root, "/")+"/*",
		1,
	)
}

// qcReprosDisplayRoot returns the layout's QC repros root, falling back to the advertised
// environment variable when the layout has no concrete directory.
func qcReprosDisplayRoot(layout promptPathLayout) string {
	root := strings.TrimSpace(layout.qcReprosRoot)
	if root == "" {
		root = "$" + QCReprosEnvVar
	}
	return strings.TrimRight(root, "/")
}

// buildQCSystemPrompt composes the full QC system prompt: the layout-aware lead
// audit sentence followed by the host-owned read-only environment contract.
func buildQCSystemPrompt(in qcRuntimeContractInput) string {
	layout := newPromptPathLayoutWithQCRepros(in.SandboxRuntime, in.WorkingDir, in.QCReprosDir, in.DualRoot)
	lead := qcAuditSystemPrompt(layout)
	if in.Frozen {
		lead = frozenQCAuditSystemPromptFor(layout)
	}
	return appendPromptSection(lead, buildQCRuntimeContractPrompt(in))
}

// buildQCRuntimeContractPrompt renders the host-owned read-only audit environment
// and QC protocol tool contract appended to the QC system prompt.
func buildQCRuntimeContractPrompt(in qcRuntimeContractInput) string {
	layout := newPromptPathLayoutWithQCRepros(in.SandboxRuntime, in.WorkingDir, in.QCReprosDir, in.DualRoot)
	readOnlySuffix := "(mounted read-only)"
	if layout.isHost() {
		readOnlySuffix = "(read-only)"
	}

	var b strings.Builder
	b.WriteString("## Read-Only Audit Environment\n\n")
	fmt.Fprintf(&b, "- Working directory: %s %s\n", layout.workingDir, readOnlySuffix)
	fmt.Fprintf(&b, "- Artifacts root: %s (read-only)\n", layout.artifactsRoot)
	if layout.qcReprosRoot != "" {
		fmt.Fprintf(&b, "- QC repros directory: %s (writable for QC, read-only for the Worker; also exposed as `%s`)\n", layout.qcReprosRoot, QCReprosEnvVar)
	}
	b.WriteString("- Do not modify any workspace or artifact file and never run Git write commands. " +
		"Use `git status` and `git diff` to inspect the delivered changes.\n")
	if !in.Frozen && layout.qcReprosRoot != "" {
		fmt.Fprintf(&b, "- Whenever you write and run a temporary failing test or repro script to verify a blocker, save that minimal runnable repro file under `%s` (for example `%s/r<round>_<code>_test.go`, at most 32 KiB) and pass its relative filename in `repro_file` when calling `%s` or `%s`. Keep `%s` untouched.\n",
			layout.qcReprosRoot, layout.qcReprosRoot, session.ToolSofaQCOpenIssues, session.ToolSofaQCUpdateIssueHint, layout.workingDir)
	}

	if section := renderContainerNestingSection(in.SandboxRuntime, layout, in.ContainerNesting); section != "" {
		b.WriteString("\n")
		b.WriteString(section)
	}

	if !in.Frozen {
		if section := renderQCWritablePathsSection(in.WritablePaths); section != "" {
			b.WriteString("\n")
			b.WriteString(section)
		}
	}

	if arts := sortedArtifacts(in.Artifacts); len(arts) > 0 {
		b.WriteString("\n### Artifacts under review\n")
		for _, art := range arts {
			b.WriteString(renderArtifactLine(art, layout.artifactPath(art)))
		}
	}

	if board := formatBoardDecisionContext(in.BoardConversation); board != "" {
		b.WriteString("\n")
		b.WriteString(board)
		b.WriteByte('\n')
	}

	if !in.Frozen && strings.TrimSpace(in.PriorTriageCalibration) != "" {
		b.WriteString("\n### Prior Triage Calibration Rulings\n")
		b.WriteString("Previous `revise_triage` rulings downgraded the following issues as over-engineering or pedantic. ")
		b.WriteString("Do NOT raise similar or rephrased findings as `blocker`; record them only as `nit` (or omit them):\n")
		b.WriteString(strings.TrimSpace(in.PriorTriageCalibration))
		b.WriteByte('\n')
	}

	b.WriteString("\n### QC protocol tools\n")
	if in.Frozen {
		fmt.Fprintf(&b, "- Verify previously opened blockers: when a blocker has a `repro_file`, run the locked repro under `%s`; when a blocker has no `repro_file`, verify its `repair_hint` closure condition against the latest diff or an exact named test. Close each verified blocker with `%s`.\n", layout.qcReprosRoot, session.ToolSofaQCResolveIssues)
		fmt.Fprintf(&b, "- You may only record non-blocking `nit` or `suggestion` observations with `%s` (blockers are forbidden in frozen verification rounds).\n", session.ToolSofaQCOpenIssues)
		fmt.Fprintf(&b, "- You MUST call `%s` to end the round: `pass` requires zero open `blocker` issues (`nit`/`suggestion` issues may remain open); `revise` requires at least one open `blocker` issue.\n", session.ToolSofaQCSubmitVerdict)
	} else {
		fmt.Fprintf(&b, "- Record every problem you find with `%s`. Every `blocker` issue REQUIRES a concrete `realistic_trigger`, a non-empty `repro_snippet` (minimal repro code/input, or a 1-line factual evidence string for non-code blockers; at most 800 bytes and 15 lines), and an actionable `repair_hint` (at most 1000 bytes) that MUST state (a) the verifiable closure condition (what behavior or invariant closes the issue), (b) one minimal viable fix without locking out equivalent or better implementations, and (c) a concise `Regression test:` block specifying concrete regression test case(s) (exact setup, input, boundary/interaction condition, and expected assertion) that the Worker MUST add to lock in the fix and prevent follow-up regressions; `nit`/`suggestion` issues do not require them.\n", session.ToolSofaQCOpenIssues)
		fmt.Fprintf(&b, "- In Round 2+, when a `blocker` remains open, call `%s` to update its `repair_hint` with the exact per-issue residual gap and any needed `Regression test:` case(s) the Worker must close next round (it is rendered per-issue into the next Work prompt).\n", session.ToolSofaQCUpdateIssueHint)
		fmt.Fprintf(&b, "- Re-check repaired problems with `%s`.\n", session.ToolSofaQCResolveIssues)
		fmt.Fprintf(&b, "- You MUST call `%s` to end the round: `pass` requires zero open `blocker` issues (`nit`/`suggestion` issues may remain open); "+
			"`revise` requires at least one open `blocker` issue with a concrete `realistic_trigger`.\n", session.ToolSofaQCSubmitVerdict)
	}
	if in.QCLedger != nil {
		fmt.Fprintf(&b, "- Inspect the current QC issue ledger read-only with `%s` (`status` defaults to `open`; use `all` to include resolved issues).\n",
			toolSofaQCListIssues)
	}

	return strings.TrimRight(b.String(), "\n")
}

// renderQCWritablePathsSection injects the Worker's configured writable_paths scope into the
// QC system prompt and warns when blockers demand edits outside that scope.
func renderQCWritablePathsSection(writablePaths []string) string {
	var b strings.Builder
	b.WriteString("### Worker writable_paths scope\n")
	if session.WritablePathsUnrestricted(writablePaths) {
		b.WriteString("- The Worker `writable_paths` is unrestricted (`**` or unset): the Worker may create or modify any ordinary workspace file, but never `.git/` or `.sofa/` control files.\n")
		return b.String()
	}
	compacted := session.CompactWritablePaths(writablePaths)
	if len(compacted) == 0 {
		b.WriteString("- The Worker `writable_paths` is explicitly empty (read-only workspace): the Worker is FORBIDDEN from creating, modifying, or deleting any workspace file.\n")
	} else {
		b.WriteString("- The Worker may ONLY create or modify workspace files matching these `writable_paths` globs (modify nothing else):\n")
		for _, p := range compacted {
			fmt.Fprintf(&b, "  - `%s`\n", p)
		}
	}
	b.WriteString("- A `blocker` MUST be fixable strictly inside the Worker's `writable_paths`. If a defect requires editing files outside `writable_paths` and cannot be fixed within it, do NOT open a blocker: file it as a `nit` or `suggestion` instead. With a non-universal scope, `sofa_qc_open_issues` rejects any blocker whose `path` lies outside `writable_paths`.\n")
	b.WriteString("- Report blocker `path` values as workspace-relative paths, absolute paths under the workspace root (for example `/workspace/...` or the host working directory), or paths under the worker-writable artifacts root (`.sofa/artifacts/...` or `/.sofa/rw/artifacts/...`). Absolute workspace paths are resolved relative to the workspace before matching `writable_paths`, and declared artifacts under `.sofa/artifacts/` are always worker-writable regardless of narrower globs. Absolute paths outside the known workspace/artifact roots are rejected as out of scope.\n")
	b.WriteString("- A `blocker` without `path` is accepted only for findings that are not tied to a single file (missing behavior, cross-cutting invariant, or whole-tree verification). For any file-backed finding include the repair target `path` (optionally with `:line`) so scope enforcement and the Worker can locate it.\n")
	return b.String()
}

// renderContainerNestingSection renders the deterministic nested-engine contract
// shared by the Work and QC prompts. A nil contract renders nothing so prompts
// stay byte-identical for sandboxes without container_nesting.
func renderContainerNestingSection(sandboxRuntime string, layout promptPathLayout, nesting *sandboxspec.ContainerNestingSpec) string {
	if nesting == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString("### Nested Container Engine (container_nesting)\n")
	fmt.Fprintf(&b, "- An isolated nested container engine (runtime `%s`, image `%s`) is pre-connected; "+
		"do NOT start a long-running background engine daemon yourself.\n",
		strings.TrimSpace(nesting.Runtime), strings.TrimSpace(nesting.Image))
	if sandboxspec.IsIsolatedKernelRuntime(strings.TrimSpace(sandboxRuntime)) {
		b.WriteString("- The nested engine runs inside a dedicated hardware/kernel-isolated sidecar and is reached " +
			"over mutual TLS; the primary sandbox never hosts the daemon and must not start one.\n")
		fmt.Fprintf(&b, "- `DOCKER_HOST=tcp://$SOFA_NESTING_HOST:%d`, `DOCKER_TLS_VERIFY=1` and "+
			"`DOCKER_CERT_PATH=/.sofa/ro/engine-tls` are pre-set; the `docker` CLI is usable.\n",
			nestedEngineTCPPort)
		b.WriteString("- `SOFA_NESTING_HOST` and `TESTCONTAINERS_HOST_OVERRIDE` point at the sidecar, so " +
			"testcontainers and direct clients resolve published nested ports there.\n")
		fmt.Fprintf(&b, "- `%s` and `/tmp` are shared with the nested engine, so paths under them resolve "+
			"identically inside nested containers.\n", layout.workingDir)
		b.WriteString("- To reach a published nested container port from the primary sandbox use " +
			"`$SOFA_NESTING_HOST:<port>`, or publish from `--network=host` inside the nested container " +
			"and dial `$SOFA_NESTING_HOST:<port>`.\n")
		return b.String()
	}
	if strings.TrimSpace(nesting.Runtime) == "docker" {
		fmt.Fprintf(&b, "- `DOCKER_HOST=%s` is pre-set; the `docker` CLI is usable.\n", nestedEngineSocketPath)
	} else {
		fmt.Fprintf(&b, "- `CONTAINER_HOST=%s` and `DOCKER_HOST=%s` are pre-set; "+
			"the `podman` and `docker` CLIs are usable.\n", nestedEngineSocketPath, nestedEngineSocketPath)
	}
	fmt.Fprintf(&b, "- `%s` and `/tmp` are shared with the nested engine, so paths under them resolve "+
		"identically inside nested containers.\n", layout.workingDir)
	b.WriteString("- Services started inside the nested engine are reachable at `127.0.0.1:<port>`.\n")
	return b.String()
}

// composeWorkSystemPrompt assembles the final Work system prompt in the frozen
// order: user prompt, then the recovery diary (when present), then the
// host-owned runtime/protocol contract. Blank sections are skipped.
func composeWorkSystemPrompt(userPrompt, diary, contract string) string {
	return appendPromptSection(appendPromptSection(userPrompt, diary), contract)
}

// renderArtifactLine renders a single artifact declaration in the frozen
// contract shape: "- <name> (<type>, required=<bool>, non_empty=<bool>): <path>"
// with an optional " — <description>" suffix.
func renderArtifactLine(art workerspec.Artifact, artifactPath string) string {
	artType := strings.TrimSpace(art.Type)
	if artType == "" {
		artType = "file"
	}
	line := fmt.Sprintf("- %s (%s, required=%t, non_empty=%t): %s",
		art.Name, artType, art.Required, art.NonEmpty, artifactPath)
	if desc := strings.TrimSpace(art.Description); desc != "" {
		line += " — " + desc
	}
	return line + "\n"
}

// mergeImportArtifacts reconciles declared Worker.Imports metadata with the
// import staging requests resolved for this execution. Declared entries win;
// staging-only requests are synthesized from Name + RelPath so imports resolved
// at execution time are still advertised to the agent.
func mergeImportArtifacts(declared map[string]workerspec.ImportArtifact, staged []artifact.ImportRequest) map[string]workerspec.ImportArtifact {
	if len(declared) == 0 && len(staged) == 0 {
		return nil
	}
	merged := make(map[string]workerspec.ImportArtifact, len(declared)+len(staged))
	covered := make(map[string]struct{}, len(declared)*2)
	for name, imported := range declared {
		if strings.TrimSpace(imported.Name) == "" {
			imported.Name = name
		}
		merged[name] = imported
		covered[name] = struct{}{}
		if n := strings.TrimSpace(imported.Name); n != "" {
			covered[n] = struct{}{}
		}
	}
	for _, req := range staged {
		name := strings.TrimSpace(req.Name)
		if name == "" {
			name = strings.TrimSpace(req.RelPath)
		}
		if name == "" {
			continue
		}
		if _, exists := covered[name]; exists {
			continue
		}
		merged[name] = workerspec.ImportArtifact{Name: name, Path: req.RelPath}
	}
	return merged
}

func sortedArtifacts(arts map[string]workerspec.Artifact) []workerspec.Artifact {
	out := make([]workerspec.Artifact, 0, len(arts))
	for name, art := range arts {
		if strings.TrimSpace(art.Name) == "" {
			art.Name = name
		}
		out = append(out, art)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func sortedImports(imports map[string]workerspec.ImportArtifact) []workerspec.ImportArtifact {
	out := make([]workerspec.ImportArtifact, 0, len(imports))
	for name, imported := range imports {
		if strings.TrimSpace(imported.Name) == "" {
			imported.Name = name
		}
		out = append(out, imported)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func agentEscalatedFallbackNames(fallbacks []workerspec.FallbackConfig) []string {
	var names []string
	seen := make(map[string]struct{}, len(fallbacks))
	for _, fb := range fallbacks {
		if !containsString(fb.On, agentEscalatedTrigger) {
			continue
		}
		name := strings.TrimSpace(fb.Name)
		if name == "" {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func formatQuotedList(targets []string) string {
	quoted := make([]string, 0, len(targets))
	for _, t := range targets {
		quoted = append(quoted, fmt.Sprintf("`%s`", t))
	}
	return strings.Join(quoted, ", ")
}

func compactStrings(values []string) []string {
	out := make([]string, 0, len(values))
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func containsString(values []string, want string) bool {
	for _, v := range values {
		if v == want {
			return true
		}
	}
	return false
}
