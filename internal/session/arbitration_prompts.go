package session

import (
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
)

// defaultFreshQCDiffLimitBytes bounds the final BaseSHA..HEAD diff injected into a stateless
// fresh-QC prompt.
const defaultFreshQCDiffLimitBytes = 64 * 1024

// ArbitratorExpertPromptInput carries everything one independent expert may see.
type ArbitratorExpertPromptInput struct {
	ExpertRole        string
	Round             int
	SpecPrompt        string
	Criteria          map[string]string
	GatekeeperSummary string
	QCIssues          []QCIssue
}

// ArbitrationReworkPromptInput configures the arbitration-driven rework prompt. RepairHint is
// never rendered: only the unmet criteria and the arbitration guidance reach the Worker.
type ArbitrationReworkPromptInput struct {
	SpecPrompt         string
	Criteria           map[string]string
	UnmetIssues        []QCIssue
	Expert1            *ArbitratorOpinion
	Expert2            *ArbitratorOpinion
	HumanDecision      string
	HumanClarification string
	// QCReprosRoot overrides the read-only repro directory prefix rendered for UnmetIssues with
	// ReproFile set (host mode passes the host qc-repros directory; empty defaults to /.sofa/rw/qc-repros).
	QCReprosRoot string
}

// FreshQCArbitrationInput configures the stateless fresh-QC prompt for the post-arbitration e3.
type FreshQCArbitrationInput struct {
	SpecPrompt        string
	Criteria          map[string]string
	GatekeeperSummary string
	BaseSHA           string
	HeadSHA           string
	Diff              string
	MaxDiffBytes      int
	HumanDecision     string
	HumanPlan         string
}

// FormatArbitratorExpertPrompt builds the deterministic prompt for one read-only expert. The
// sibling expert is never mentioned so both diagnoses stay independent.
func FormatArbitratorExpertPrompt(in ArbitratorExpertPromptInput) string {
	var b strings.Builder
	role := strings.TrimSpace(in.ExpertRole)
	if role == "" {
		role = "expert"
	}
	round := in.Round
	if round <= 0 {
		round = 1
	}

	fmt.Fprintf(&b, "# Duo-Review Independent Expert Diagnosis (%s)\n\n", role)
	fmt.Fprintf(&b, "You are the independent read-only arbitration expert %q for QC round %d. ", role, round)
	b.WriteString("Diagnose the disputed QC verdict on your own; never assume another opinion exists.\n\n")

	writeSpecSection(&b, in.SpecPrompt)
	writeCriteriaSection(&b, in.Criteria)

	b.WriteString("## Latest Gatekeeper Pass Summary\n\n")
	if summary := strings.TrimSpace(in.GatekeeperSummary); summary != "" {
		b.WriteString(summary)
		b.WriteString("\n\n")
	} else {
		b.WriteString("(no Gatekeeper summary provided)\n\n")
	}

	b.WriteString("## Original QC Rejection Ledger\n\n")
	if len(in.QCIssues) == 0 {
		b.WriteString("No QC issues have been recorded.\n\n")
	} else {
		for _, issue := range cloneQCIssues(in.QCIssues) {
			fmt.Fprintf(&b, "### %s [%s]\n", issue.ID, issue.Criterion)
			fmt.Fprintf(&b, "- Severity: %s\n", issueSeverity(issue))
			fmt.Fprintf(&b, "- Code: %s\n", issue.Code)
			fmt.Fprintf(&b, "- Message: %s\n", issue.Message)
			if issue.Path != "" {
				fmt.Fprintf(&b, "- Path: %s\n", issue.Path)
			}
			if issue.Evidence != "" {
				fmt.Fprintf(&b, "- Evidence: %s\n", issue.Evidence)
			}
			if trigger := strings.TrimSpace(issue.RealisticTrigger); trigger != "" {
				fmt.Fprintf(&b, "- Realistic trigger: %s\n", trigger)
			}
			if reproFile := strings.TrimSpace(issue.ReproFile); reproFile != "" {
				fmt.Fprintf(&b, "- Repro file: %s\n", reproFile)
			}
			if issue.RepairHint != "" {
				fmt.Fprintf(&b, "- Repair hint: %s\n", issue.RepairHint)
			}
			b.WriteString("\n")
		}
	}

	b.WriteString("## Read-Only Contract\n\n")
	b.WriteString("- This session is strictly read-only: never modify, create, or delete workspace files and never commit.\n")
	b.WriteString("- You may run read-only inspection commands (such as git diff, git log, git show) and read-only registered tools.\n")
	b.WriteString("- Your only write action is the protocol tool call described below.\n\n")

	b.WriteString("## Pragmatic Overrule Standard\n\n")
	b.WriteString("- Evaluate whether QC's rejection reflects a REAL defect under realistic caller/protocol contracts.\n")
	b.WriteString("- Scrutinize QC's constructed counterexample or reproduction for realism: verify the claimed realistic_trigger and evidence describe a plausible production/caller/protocol path. If QC's case depends on an extreme or artificial mock that violates real upstream/protocol guarantees (for example permanently hanging an active RPC stream or callback while concurrently queuing new calls and closing, or forcibly reusing random temp socket paths), vote `" + ArbitratorVerdictOverruleQC + "` and approve the work.\n")
	b.WriteString("- If all assigned specification requirements and Gatekeepers pass, you SHOULD vote `" + ArbitratorVerdictOverruleQC + "` (approve/ignore the objection) when QC's remaining issue(s) rely only on:\n")
	b.WriteString("  1. Artificially contrived extreme edge cases that violate fundamental upstream/protocol guarantees (e.g., synthetic mocks that hang an active RPC stream or callback forever while concurrently queuing new calls and closing, or forcibly reusing random temp socket paths);\n")
	b.WriteString("  2. Out-of-scope non-blocking nits (e.g., minor non-hanging shutdown latency jitter, ephemeral container temp/PID files, or cosmetic/style preferences).\n")
	b.WriteString("- Reserve `" + ArbitratorVerdictUpholdQC + "` for genuine specification violations, crashes, permanent deadlocks under realistic usage, data corruption, isolation/boundary breaches, or security flaws.\n\n")

	b.WriteString("## Required Protocol\n\n")
	fmt.Fprintf(&b, "Finish by calling `%s` exactly once with your structured opinion.\n", ArbitratorOpinionToolName)
	fmt.Fprintf(&b, "- Use verdict %q only when the original QC verdict was wrong: include at least one real file:line evidence entry and leave failed_criteria empty.\n", ArbitratorVerdictOverruleQC)
	fmt.Fprintf(&b, "- Use verdict %q when the original QC verdict was right: list every unmet criterion key and provide a concrete remediation_plan.\n", ArbitratorVerdictUpholdQC)
	b.WriteString("- A session that never submits a valid opinion fails the arbitration phase.\n")

	return strings.TrimSpace(b.String())
}

// FormatArbitrationReworkPrompt builds the e3 Work prompt after arbitration. It renders only the
// unmet criteria (ID, criterion, message, path, evidence) and the arbitration guidance; every
// QCIssue.RepairHint is physically dropped so stale QC advice can never steer the rework.
func FormatArbitrationReworkPrompt(in ArbitrationReworkPromptInput) string {
	var b strings.Builder
	b.WriteString("# Arbitration Rework Directive\n\n")

	writeSpecSection(&b, in.SpecPrompt)
	writeCriteriaSection(&b, in.Criteria)

	b.WriteString("## Unmet Criteria\n\n")
	if len(in.UnmetIssues) == 0 {
		b.WriteString("No unmet criteria were carried over.\n\n")
	} else {
		for _, issue := range in.UnmetIssues {
			fmt.Fprintf(&b, "### %s [%s]\n", issue.ID, issue.Criterion)
			fmt.Fprintf(&b, "- Message: %s\n", issue.Message)
			if issue.Path != "" {
				fmt.Fprintf(&b, "- Path: %s\n", issue.Path)
			}
			if issue.Evidence != "" {
				fmt.Fprintf(&b, "- Evidence: %s\n", issue.Evidence)
			}
			if reproFile := strings.TrimSpace(issue.ReproFile); reproFile != "" {
				reprosRoot := strings.TrimRight(strings.TrimSpace(in.QCReprosRoot), `/\`)
				if reprosRoot == "" {
					reprosRoot = "/.sofa/rw/qc-repros"
				}
				fmt.Fprintf(&b, "- Repro test file (read-only): %s/%s\n", reprosRoot, strings.TrimLeft(reproFile, "/"))
			}
			b.WriteString("\n")
		}
	}

	b.WriteString("## Arbitration Guidance\n\n")
	writeArbitrationExpertPlan(&b, "expert1", in.Expert1)
	writeArbitrationExpertPlan(&b, "expert2", in.Expert2)

	decision := strings.TrimSpace(in.HumanDecision)
	clarification := strings.TrimSpace(in.HumanClarification)
	if decision != "" || clarification != "" {
		b.WriteString("### Human Decision (authoritative)\n\n")
		b.WriteString("The human operator has made the final decision on this arbitration. Follow it exactly.\n")
		if decision != "" {
			fmt.Fprintf(&b, "- Decision: %s\n", decision)
		}
		if clarification != "" {
			fmt.Fprintf(&b, "- Human guidance: %s\n", clarification)
		}
		b.WriteString("\n")
	}

	b.WriteString("## Required Execution\n\n")
	b.WriteString("Address every unmet criterion above. The original QC remediation suggestions are intentionally withheld: rely only on the unmet criteria and the arbitration guidance in this prompt.\n")

	return strings.TrimSpace(b.String())
}

// FormatFreshQCArbitrationNotice builds the stateless fresh-QC prompt for the post-arbitration e3.
// It carries only the Spec, criteria, the latest passing Gatekeeper summary and the truncated
// BaseSHA..HEAD diff, plus an authoritative human decision when one exists.
func FormatFreshQCArbitrationNotice(in FreshQCArbitrationInput) string {
	var b strings.Builder
	b.WriteString("# Fresh QC Audit After Arbitration\n\n")
	b.WriteString("This is a new, stateless QC session with no memory of earlier rounds. Audit only the final frozen state described below.\n\n")

	writeSpecSection(&b, in.SpecPrompt)
	writeCriteriaSection(&b, in.Criteria)

	b.WriteString("## Latest Gatekeeper Pass Summary\n\n")
	if summary := strings.TrimSpace(in.GatekeeperSummary); summary != "" {
		b.WriteString(summary)
		b.WriteString("\n\n")
	} else {
		b.WriteString("(no Gatekeeper summary provided)\n\n")
	}

	b.WriteString("## Final Git Diff (BaseSHA..HEAD)\n\n")
	fmt.Fprintf(&b, "- Base: %s\n", strings.TrimSpace(in.BaseSHA))
	fmt.Fprintf(&b, "- Head: %s\n\n", strings.TrimSpace(in.HeadSHA))
	limit := in.MaxDiffBytes
	if limit <= 0 {
		limit = defaultFreshQCDiffLimitBytes
	}
	diff, truncated := truncateUTF8(in.Diff, limit)
	if strings.TrimSpace(diff) == "" {
		b.WriteString("(the final diff is empty)\n\n")
	} else {
		b.WriteString("```diff\n")
		b.WriteString(diff)
		if !strings.HasSuffix(diff, "\n") {
			b.WriteString("\n")
		}
		b.WriteString("```\n\n")
		if truncated {
			fmt.Fprintf(&b, "The diff was truncated at %d bytes of %d bytes.\n\n", limit, len(in.Diff))
		}
	}

	decision := strings.TrimSpace(in.HumanDecision)
	plan := strings.TrimSpace(in.HumanPlan)
	if decision != "" || plan != "" {
		b.WriteString("## Human Decision (authoritative)\n\n")
		b.WriteString("The human operator has made the final decision on this arbitration. You must accept the work strictly according to the human-approved plan below; do not reject the work because it omits something the human-approved plan intentionally excludes.\n\n")
		if decision != "" {
			fmt.Fprintf(&b, "- Decision: %s\n", decision)
		}
		if plan != "" {
			fmt.Fprintf(&b, "- Human-approved plan: %s\n", plan)
		}
		b.WriteString("\n")
	}

	b.WriteString("## Required Protocol\n\n")
	b.WriteString("Inspect the frozen workspace and artifacts against the criteria, then finish with sofa_qc_submit_verdict.\n")

	return strings.TrimSpace(b.String())
}

func writeSpecSection(b *strings.Builder, specPrompt string) {
	b.WriteString("## Workflow Specification\n\n")
	if spec := strings.TrimSpace(specPrompt); spec != "" {
		b.WriteString(spec)
		b.WriteString("\n\n")
		return
	}
	b.WriteString("(no workflow specification provided)\n\n")
}

func writeCriteriaSection(b *strings.Builder, criteria map[string]string) {
	b.WriteString("## QC Criteria\n\n")
	if len(criteria) == 0 {
		b.WriteString("(no QC criteria configured)\n\n")
		return
	}
	keys := make([]string, 0, len(criteria))
	for key := range criteria {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		fmt.Fprintf(b, "- %s: %s\n", key, criteria[key])
	}
	b.WriteString("\n")
}

func writeArbitrationExpertPlan(b *strings.Builder, role string, opinion *ArbitratorOpinion) {
	if opinion == nil {
		return
	}
	plan := strings.TrimSpace(opinion.RemediationPlan)
	if plan == "" {
		plan = strings.TrimSpace(opinion.RootCause)
	}
	if plan == "" {
		return
	}
	fmt.Fprintf(b, "### %s Remediation Plan\n\n%s\n\n", role, plan)
}

func truncateUTF8(s string, limit int) (string, bool) {
	clean := strings.ToValidUTF8(s, "\uFFFD")
	if limit <= 0 || len(clean) <= limit {
		return clean, false
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(clean[cut]) {
		cut--
	}
	return clean[:cut], true
}
