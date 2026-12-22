package session_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/stretchr/testify/require"
)

func TestQCLedgerSeverityControlsVerdictsAndDowngrade(t *testing.T) {
	ledger, err := session.NewQCLedger(map[string]string{
		"quality": "Implementation quality",
		"docs":    "Documentation quality",
	})
	require.NoError(t, err)
	ledger.SetCurrentRound(3)

	opened, err := ledger.OpenIssues([]session.QCIssueInput{
		{
			Criterion:        "quality",
			Code:             "missing_test",
			Message:          "The edge case has no test.",
			Severity:         session.QCSeverityBlocker,
			RealisticTrigger: "A production request with an empty payload reaches this handler without the new unit test.",
			ReproSnippet:     "handle(Request{Payload: nil})",
			RepairHint:       "Add the missing nil-payload regression test so handle(Request{Payload: nil}) is covered and fails before the fix.",
		},
		{
			Criterion: "docs",
			Code:      "wording",
			Message:   "Consider tighter wording.",
			Severity:  session.QCSeveritySuggestion,
		},
	})
	require.NoError(t, err)
	require.Len(t, opened, 2)
	require.Equal(t, session.QCSeverityBlocker, opened[0].Severity)
	require.Equal(t, 3, opened[0].OpenedRound)
	require.Equal(t, session.QCSeveritySuggestion, opened[1].Severity)
	require.Equal(t, 3, opened[1].OpenedRound)

	require.Len(t, ledger.OpenIssuesSnapshot(), 2)
	require.Len(t, ledger.OpenBlockerIssuesSnapshot(), 1)
	require.Equal(t, "QC-001", ledger.OpenBlockerIssuesSnapshot()[0].ID)

	_, err = ledger.SubmitVerdict("pass", "looks good")
	require.ErrorContains(t, err, "open blocker")
	_, err = ledger.SubmitVerdict("revise", "one blocker")
	require.NoError(t, err)

	downgraded, err := ledger.DowngradeIssue("QC-001", "Historical contract requires the branch, not a new test.")
	require.NoError(t, err)
	require.Equal(t, session.QCSeveritySuggestion, downgraded.Severity)
	require.Equal(t, []session.QCNegotiationEntry{{
		Round:     3,
		Actor:     "qc",
		Action:    "downgrade",
		Rationale: "Historical contract requires the branch, not a new test.",
	}}, downgraded.NegotiationHistory)
	require.Empty(t, ledger.OpenBlockerIssuesSnapshot())

	_, err = ledger.SubmitVerdict("revise", "suggestions only")
	require.ErrorContains(t, err, "open blocker")
	_, err = ledger.SubmitVerdict("pass", "suggestions may remain open")
	require.NoError(t, err)
}

func TestQCLedgerOmittedSeverityIsBlockerAndSuggestionOnlyPasses(t *testing.T) {
	ledger, err := session.NewQCLedger(map[string]string{"quality": "quality"})
	require.NoError(t, err)

	opened, err := ledger.OpenIssues([]session.QCIssueInput{{
		Criterion:        "quality",
		Code:             "legacy",
		Message:          "legacy omitted severity",
		RealisticTrigger: "A caller omitting the optional field reaches this branch.",
		ReproSnippet:     "legacy()",
		RepairHint:       "Make legacy() reject nil input and return a typed error.",
	}})
	require.NoError(t, err)
	require.Equal(t, session.QCSeverityBlocker, opened[0].Severity)
	_, err = ledger.SubmitVerdict("pass", "blocked")
	require.Error(t, err)

	suggestionLedger, err := session.NewQCLedger(map[string]string{"docs": "docs"})
	require.NoError(t, err)
	_, err = suggestionLedger.OpenIssues([]session.QCIssueInput{{
		Criterion: "docs",
		Code:      "style",
		Message:   "style suggestion",
		Severity:  session.QCSeveritySuggestion,
	}})
	require.NoError(t, err)
	_, err = suggestionLedger.SubmitVerdict("revise", "do not rework for style")
	require.ErrorContains(t, err, "open blocker")
	_, err = suggestionLedger.SubmitVerdict("pass", "suggestion is non-blocking")
	require.NoError(t, err)
}

func TestQCLedgerInvalidSeverityRejectsWholeBatchWithoutConsumingSequence(t *testing.T) {
	ledger, err := session.NewQCLedger(map[string]string{"quality": "quality"})
	require.NoError(t, err)

	_, err = ledger.OpenIssues([]session.QCIssueInput{
		{
			Criterion:        "quality",
			Code:             "valid_first",
			Message:          "This input is valid.",
			Severity:         session.QCSeverityBlocker,
			RealisticTrigger: "A production request reaches the unguarded branch.",
			ReproSnippet:     "callUnguarded()",
			RepairHint:       "Guard callUnguarded() so it returns an error instead of panicking.",
		},
		{
			Criterion: "quality",
			Code:      "invalid_second",
			Message:   "This input must reject the batch.",
			Severity:  "warning",
		},
	})
	require.ErrorContains(t, err, `severity must be "blocker", "nit", or "suggestion"`)
	require.Empty(t, ledger.AllIssues())

	opened, err := ledger.OpenIssues([]session.QCIssueInput{{
		Criterion:        "quality",
		Code:             "after_rejection",
		Message:          "The first committed issue must be QC-001.",
		RealisticTrigger: "A production request reaches the unguarded branch.",
		ReproSnippet:     "callUnguarded()",
		RepairHint:       "Guard the unguarded branch so callUnguarded() returns an error instead of panicking.",
	}})
	require.NoError(t, err)
	require.Equal(t, "QC-001", opened[0].ID)
}

func TestQCLedgerSnapshotRestoreAndHistoryAreStable(t *testing.T) {
	ledger, err := session.NewQCLedger(map[string]string{
		"quality": "Implementation quality",
		"docs":    "Documentation quality",
	})
	require.NoError(t, err)
	ledger.SetCurrentRound(2)
	_, err = ledger.OpenIssues([]session.QCIssueInput{{
		Criterion:        "quality",
		Code:             "missing_edge_case",
		Message:          "The empty-input path is unhandled.",
		Path:             "internal/example.go",
		Evidence:         "go test ./...: panic on empty input",
		RepairHint:       "Add an empty-input guard and a regression test.",
		Severity:         session.QCSeverityBlocker,
		RealisticTrigger: "A production request with an empty payload reaches the handler and panics.",
		ReproSnippet:     "handle(Request{Payload: nil})",
	}})
	require.NoError(t, err)
	ledger.SetCurrentRound(4)
	_, err = ledger.OpenIssues([]session.QCIssueInput{{
		Criterion: "docs",
		Code:      "wording",
		Message:   "The README sentence is awkward.",
		Severity:  session.QCSeveritySuggestion,
	}})
	require.NoError(t, err)

	require.NoError(t, ledger.AppendNegotiation("QC-001", session.QCNegotiationEntry{
		Round:     2,
		Actor:     "worker",
		Action:    "dispute",
		Rationale: "The nil path is already covered by TestNil.",
	}))
	require.NoError(t, ledger.AppendNegotiation("QC-001", session.QCNegotiationEntry{
		Round:     2,
		Actor:     "qc",
		Action:    "uphold",
		Rationale: "TestNil calls a different entry point.",
	}))

	snap, err := ledger.Snapshot()
	require.NoError(t, err)
	var restored session.QCLedger
	require.NoError(t, restored.Restore(snap))

	all := restored.AllIssues()
	require.Len(t, all, 2)
	require.Equal(t, 2, all[0].OpenedRound)
	require.Equal(t, session.QCSeverityBlocker, all[0].Severity)
	require.Equal(t, 4, all[1].OpenedRound)
	require.Equal(t, session.QCSeveritySuggestion, all[1].Severity)
	require.Len(t, all[0].NegotiationHistory, 2)
	require.Len(t, restored.OpenBlockerIssuesSnapshot(), 1)

	snapshotCopy := restored.OpenIssuesSnapshot()
	require.NotEmpty(t, snapshotCopy)
	snapshotCopy[0].NegotiationHistory[0].Rationale = "mutated by caller"
	require.Equal(t, "The nil path is already covered by TestNil.", restored.AllIssues()[0].NegotiationHistory[0].Rationale)

	history := restored.FormatHistoryForPrompt()
	require.Contains(t, history, "## QC Review Ledger")
	require.Contains(t, history, "### QC-001 [BLOCKER] [OPEN]")
	require.Contains(t, history, "- Opened round: 2")
	require.Contains(t, history, "- Criterion: quality")
	require.Contains(t, history, "- Code: missing_edge_case")
	require.Contains(t, history, "- Path: internal/example.go")
	require.Contains(t, history, "- Evidence: go test ./...: panic on empty input")
	require.Contains(t, history, "- Realistic trigger: A production request with an empty payload reaches the handler and panics.")
	require.Contains(t, history, "- Repair hint: Add an empty-input guard and a regression test.")
	require.Contains(t, history, "  - round 2 worker dispute: The nil path is already covered by TestNil.")
	require.Contains(t, history, "  - round 2 qc uphold: TestNil calls a different entry point.")
	require.Contains(t, history, "### QC-002 [SUGGESTION] [OPEN]")
	require.Less(t, strings.Index(history, "QC-001"), strings.Index(history, "QC-002"))
}

func TestQCLedgerLegacySnapshotDefaultsSeverityAndRejectsUnknownSeverity(t *testing.T) {
	legacy := []byte(`{
		"criteria": {"quality": "Implementation quality"},
		"next_seq": 2,
		"history": [{
			"id": "QC-001",
			"criterion": "quality",
			"code": "legacy",
			"message": "Legacy issue without severity",
			"resolved": false
		}]
	}`)
	var ledger session.QCLedger
	require.NoError(t, ledger.Restore(legacy))
	require.Equal(t, session.QCSeverityBlocker, ledger.AllIssues()[0].Severity)
	_, err := ledger.SubmitVerdict("pass", "legacy blocker must still block")
	require.Error(t, err)
	_, err = ledger.SubmitVerdict("revise", "legacy blocker")
	require.NoError(t, err)

	invalid := []byte(`{
		"criteria": {"quality": "Implementation quality"},
		"next_seq": 2,
		"history": [{
			"id": "QC-001",
			"criterion": "quality",
			"code": "bad",
			"message": "Invalid severity",
			"severity": "warning",
			"resolved": false
		}]
	}`)
	require.ErrorContains(t, replacedLedgerRestoreError(t, invalid), "severity must be")
}

func TestQCProtocolToolsDescribeSeverityAndBlockerOnlyVerdicts(t *testing.T) {
	ledger, err := session.NewQCLedger(map[string]string{"quality": "quality"})
	require.NoError(t, err)
	gates := newTestGateController(session.GateControllerConfig{})
	specs, _ := session.QCProtocolTools(gates, ledger)

	var openDescription, verdictDescription string
	var openSchema []byte
	for _, spec := range specs {
		switch spec.Name {
		case session.ToolSofaQCOpenIssues:
			openDescription = spec.Description
			openSchema = spec.ParametersJSONSchema
		case session.ToolSofaQCSubmitVerdict:
			verdictDescription = spec.Description
		}
	}
	require.NotEmpty(t, openDescription)
	require.NotEmpty(t, verdictDescription)
	require.Contains(t, verdictDescription, "0 open blocker")
	require.Contains(t, verdictDescription, "suggestions")
	require.Contains(t, verdictDescription, "nits")
	require.Contains(t, verdictDescription, ">=1 open blocker")
	require.Contains(t, openDescription, "nit")
	require.Contains(t, openDescription, "realistic")

	var schemaObject map[string]any
	require.NoError(t, json.Unmarshal(openSchema, &schemaObject))
	issueSchema := schemaObject["properties"].(map[string]any)["issues"].(map[string]any)["items"].(map[string]any)
	severity := issueSchema["properties"].(map[string]any)["severity"].(map[string]any)
	require.Equal(t, "string", severity["type"])
	require.ElementsMatch(t, []any{"blocker", "nit", "suggestion"}, severity["enum"].([]any))
	require.NotEmpty(t, severity["description"])
}

func replacedLedgerRestoreError(t *testing.T, snapshot []byte) error {
	t.Helper()
	var ledger session.QCLedger
	return ledger.Restore(snapshot)
}
