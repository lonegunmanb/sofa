package runner

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	sandboxspec "github.com/lonegunmanb/sofa/internal/sandbox/spec"
	"github.com/lonegunmanb/sofa/internal/session"
	workerspec "github.com/lonegunmanb/sofa/internal/worker/spec"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIssue182AdversarialFrozenQCPrompts(t *testing.T) {
	// Probe 1: N/A (synchronous prompt assembly; no background lifecycle).
	// Probe 2: mixed ledger checks that the locked path belongs only to its blocker.
	// Probe 3: assert both actual prompts against independent fixture values.
	// Probe 4: N/A (prompt assembly has no persistence writes or async operations).
	// Probe 5: restore a real round-one ledger snapshot and render both production prompts.
	t.Parallel()
	static := session.QCIssueInput{
		Criterion: "correctness", Code: "DROPPED_LIMIT", Severity: session.QCSeverityBlocker,
		Message: "decoder drops the input limit", RealisticTrigger: "decode a bounded request",
		ReproSnippet: "the decoder ignores the configured limit",
		RepairHint:   "Preserve the configured limit. Regression test: go test ./parser -run '^TestDecodeLimit$'.",
	}
	locked := session.QCIssueInput{
		Criterion: "correctness", Code: "EOF_ERROR", Severity: session.QCSeverityBlocker,
		Message: "decoder reports EOF for a complete value", RealisticTrigger: "decode the last complete value",
		ReproSnippet: "Decode(completeValue)", ReproFile: "r1_decode_eof_test.go",
		RepairHint: "Return the final complete value. Regression test: decode one complete value and check its result.",
	}
	for _, tc := range []struct {
		name       string
		inputs     []session.QCIssueInput
		hasStatic  bool
		lockedFile string
	}{
		{name: "empty_repro_directory", inputs: []session.QCIssueInput{static}, hasStatic: true},
		{name: "locked_repro", inputs: []session.QCIssueInput{locked}, lockedFile: locked.ReproFile},
		{name: "mixed_ledger", inputs: []session.QCIssueInput{locked, static}, hasStatic: true, lockedFile: locked.ReproFile},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := issue182FrozenRound(t, tc.inputs, tc.lockedFile)
			system := qcRoundBaseSession(NodeExecutionRequest{}, p, &workerspec.QCConfig{}, qcRoundSettings{}, qcMaterializedSettings{}, preparedSessionSkills{}).SystemPrompt
			turn := buildQCPromptForRound(nil, "", p)
			assertIssue182BlockerRows(t, turn, p.Ledger.OpenBlockerIssuesSnapshot(), "/.sofa/rw/qc-repros")
			for _, prompt := range []struct{ name, text string }{{"system", system}, {"turn", turn}} {
				t.Run(prompt.name, func(t *testing.T) {
					assertIssue182FrozenDiscipline(t, prompt.text)
					lead := issue182FrozenLead(prompt.text)
					if tc.lockedFile != "" {
						t.Skip("PENDING_IMPL: require execution of the attached locked repro for its blocker")
						assertIssue182LockedExecution(t, lead)
					}
					if !tc.hasStatic {
						return
					}
					if !issue182NoReproCondition.MatchString(lead) {
						require.Regexp(t, issue182LegacyReproOnly, lead,
							"the pre-fix prompt limits verification to locked repros even for blockers without files")
					}
					t.Skip("PENDING_IMPL: verify a blocker without a repro_file using its repair_hint and resolve it if satisfied")
					assertIssue182HintClosure(t, prompt.text, lead)
				})
			}
		})
	}
}

func TestIssue182HostLockedReproRow(t *testing.T) {
	t.Parallel()
	locked := session.QCIssueInput{
		Criterion: "correctness", Code: "EOF_ERROR", Severity: session.QCSeverityBlocker,
		Message: "decoder reports EOF for a complete value", RealisticTrigger: "decode the last complete value",
		ReproSnippet: "Decode(completeValue)", ReproFile: "r1_decode_eof_test.go",
		RepairHint: "Return the final complete value. Regression test: decode one complete value and check its result.",
	}
	p := issue182FrozenRound(t, []session.QCIssueInput{locked}, locked.ReproFile)
	p.QCSandbox.Runtime = HostSandboxRuntime
	system := qcRoundBaseSession(NodeExecutionRequest{}, p, &workerspec.QCConfig{}, qcRoundSettings{}, qcMaterializedSettings{}, preparedSessionSkills{}).SystemPrompt
	turn := buildQCPromptForRound(nil, "", p)
	assertIssue182BlockerRows(t, turn, p.Ledger.OpenBlockerIssuesSnapshot(), p.QCReprosDir)
	for _, prompt := range []struct{ name, text string }{{"system", system}, {"turn", turn}} {
		t.Run(prompt.name, func(t *testing.T) {
			require.Contains(t, prompt.text, p.QCReprosDir+"/*")
		})
	}
}

func issue182FrozenRound(t *testing.T, inputs []session.QCIssueInput, lockedFile string) qcRoundParams {
	t.Helper()
	ledger, err := session.NewQCLedger(map[string]string{"correctness": "decoder behavior"})
	require.NoError(t, err)
	ledger.SetCurrentRound(1)
	_, err = ledger.OpenIssues(inputs)
	require.NoError(t, err)
	snapshot, err := ledger.Snapshot()
	require.NoError(t, err)

	restored, err := session.NewQCLedger(ledger.Criteria())
	require.NoError(t, err)
	require.NoError(t, restored.Restore(snapshot))
	open := restored.OpenBlockerIssuesSnapshot()
	require.Len(t, open, len(inputs))
	for i, input := range inputs {
		require.Equal(t, input.Code, open[i].Code)
		require.Equal(t, input.ReproFile, open[i].ReproFile)
		require.Equal(t, input.RepairHint, open[i].RepairHint)
	}
	restored.SetCurrentRound(2)

	repros := t.TempDir()
	if lockedFile == "" {
		files, err := os.ReadDir(repros)
		require.NoError(t, err)
		require.Empty(t, files)
	} else {
		require.NoError(t, os.WriteFile(filepath.Join(repros, lockedFile), []byte("package parser\n"), 0o600))
	}
	policy := session.ConvergencePolicy{MaxQCRounds: 2, FreezeAfterRound: 1}
	return qcRoundParams{
		Round: 2, RelRound: 2, Frozen: policy.IsFrozenRelRound(2), ConvergencePolicy: policy,
		Ledger: restored, QCSandbox: sandboxspec.SandboxConfig{Runtime: "podman"}, QCReprosDir: repros,
	}
}

func assertIssue182BlockerRows(t *testing.T, turn string, issues []session.QCIssue, reproRoot string) {
	t.Helper()
	assert.Contains(t, turn, "QC Audit Round 2 (Frozen Verification Round)")
	require.Contains(t, turn, "Open blockers to verify and resolve:")
	for _, issue := range issues {
		_, row, found := strings.Cut(turn, "- "+issue.ID+" ["+issue.Criterion+"/"+issue.Code+"]:")
		require.True(t, found, "missing row for %s", issue.ID)
		row, _, _ = strings.Cut(row, "\n")
		assert.Contains(t, row, issue.RepairHint)
		if issue.ReproFile == "" {
			assert.NotContains(t, row, "locked repro_file:")
		} else {
			assert.Contains(t, row, "locked repro_file: "+reproRoot+"/"+issue.ReproFile)
		}
	}
}

func assertIssue182FrozenDiscipline(t *testing.T, prompt string) {
	t.Helper()
	assert.Contains(t, prompt, "hardcoded test-literal cheating")
	assert.Contains(t, prompt, "do NOT resolve that blocker")
	assert.Contains(t, prompt, "submit a `revise` verdict")
	assert.Contains(t, prompt, "Opening new blockers and updating repair_hint are disabled")
	assert.NotContains(t, prompt, session.ToolSofaQCUpdateIssueHint)
	assert.Contains(t, prompt, session.ToolSofaQCResolveIssues)
}

var issue182NoReproCondition = regexp.MustCompile(`(?i)\b(?:without|no|empty|missing|absent|unset)\b[^\n.]{0,24}\brepro[_ ]file\b|\brepro_file\b[^\n.]{0,20}(?:\b(?:empty|missing|absent|unset)\b|== *"")`)
var issue182LegacyReproOnly = regexp.MustCompile(`(?i)only run the locked [^\n]+ repros to verify whether existing open blockers are fixed`)

func issue182FrozenLead(prompt string) string {
	if strings.HasPrefix(prompt, "QC Audit Round ") {
		_, prompt, _ = strings.Cut(prompt, "\n\n")
	}
	lead, _, _ := strings.Cut(prompt, "\n\n")
	return lead
}

func assertIssue182LockedExecution(t *testing.T, lead string) {
	t.Helper()
	directive := regexp.MustCompile(`(?i)for an open blocker with a repro_file,[^.]*\.`).FindString(lead)
	require.NotEmpty(t, directive, "missing directive scoped to blockers with repro files")
	assert.Regexp(t, `(?i)\brun its locked repro\b`, directive,
		"the repro_file blocker must have an affirmative attached-repro execution directive")
	assert.NotRegexp(t, `(?i)(?:need not|do not|don't|optional|may skip|latest diff|instead of)`, directive,
		"latest diff inspection cannot substitute for executing an attached repro")
}

func assertIssue182HintClosure(t *testing.T, prompt, lead string) {
	t.Helper()
	assert.NotRegexp(t, issue182LegacyReproOnly, lead,
		"the repro-only rule must not apply to every open blocker")
	assert.NotRegexp(t, `(?im)^- verify previously opened blockers against their locked repro files under [^\n]+ and close fixed ones with `+session.ToolSofaQCResolveIssues+`[.]?$`, strings.ReplaceAll(prompt, "`", ""),
		"the system tool instructions must not contradict the no-repro verification path")
	assert.NotRegexp(t, `(?i)(?:resolve|close)[^\n.]{0,100}(?:only after|once)[^\n.]{0,60}(?:locked repro|repro_file)`, prompt,
		"closure for a no-repro blocker cannot depend on a locked repro")
	condition := issue182NoReproCondition.FindStringIndex(lead)
	require.NotNil(t, condition, "missing explicit instructions for an open blocker without a repro_file")
	guidance := lead[condition[0]:]
	assert.Regexp(t, `(?i)\brepair_hint\b`, guidance)
	assert.Regexp(t, `(?i)\bclosure (condition|criterion|criteria)\b`, guidance)
	assert.Regexp(t, `(?i)\b(latest|current)\b[^.]{0,24}\bdiff\b`, guidance)
	assert.Regexp(t, `(?i)\b(?:exact|targeted|specific)\b[^.]{0,40}\b(?:test|selector)\b|\b(?:test|selector)\b[^.]{0,35}\b(?:named|specified)\b`, guidance)
	assert.Regexp(t, `(?i)\b(?:once|if|when) the condition is (?:satisfied|verified|met),?\s*(?:resolve|close) the blocker\.`, guidance)
	assert.Regexp(t, `(?is)\b(?:if|once|when|only after)\b[^.]{0,100}\b(?:satisfied|verified|fixed|met|passes|holds)\b`, guidance,
		"closure must depend on verified evidence")
}
