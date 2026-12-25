package session_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newRepairHintTestLedger(t *testing.T) *session.QCLedger {
	t.Helper()
	ledger, err := session.NewQCLedger(map[string]string{
		"quality": "Implementation quality",
		"docs":    "Documentation quality",
	})
	require.NoError(t, err)
	ledger.SetCurrentRound(2)
	return ledger
}

func validBlockerIssueInput(hint string) session.QCIssueInput {
	return session.QCIssueInput{
		Criterion:        "quality",
		Code:             "missing_guard",
		Message:          "The payload guard is missing.",
		Path:             "internal/session/qc_ledger.go:150",
		Severity:         session.QCSeverityBlocker,
		RealisticTrigger: "A production request omits the required payload field.",
		ReproSnippet:     "handle(Request{Payload: nil})",
		RepairHint:       hint,
	}
}

func TestQCLedgerBlockerRequiresActionableRepairHint(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		hint string
	}{
		{name: "missing", hint: ""},
		{name: "whitespace", hint: "  \n\t "},
		{name: "todo", hint: "TODO"},
		{name: "n/a", hint: "N/A"},
		{name: "not applicable spelled out", hint: "Not applicable."},
		{name: "not applicable lowercase", hint: "  not applicable  "},
		{name: "to be determined spelled out", hint: "To be determined."},
		{name: "to be determined lowercase", hint: "to be determined"},
		{name: "to be decided spelled out", hint: "To be decided."},
		{name: "to be confirmed spelled out", hint: "To be confirmed."},
		{name: "not specified", hint: "Not specified."},
		{name: "tba", hint: "TBA"},
		{name: "tbc", hint: "TBC"},
		{name: "not determined", hint: "Not determined."},
		{name: "pending", hint: "Pending."},
		{name: "none needed", hint: "None needed."},
		{name: "needs investigation", hint: "Needs investigation."},
		{name: "ellipsis", hint: "..."},
		{name: "none", hint: " None. "},
		{name: "unknown", hint: "unknown"},
		{name: "backticked placeholder", hint: "`placeholder`"},
		{name: "fix it", hint: "fix it"},
		{name: "fix this", hint: "Fix this."},
		{name: "see above", hint: "see above"},
		{name: "as above", hint: "As above."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ledger := newRepairHintTestLedger(t)
			_, err := ledger.OpenIssues([]session.QCIssueInput{validBlockerIssueInput(tc.hint)})
			require.ErrorContains(t, err, "repair_hint is required")
			require.ErrorContains(t, err, "verifiable closure condition")
			require.ErrorContains(t, err, "one minimal viable fix")
			require.ErrorContains(t, err, "without locking out equivalent or better implementations")
			require.Empty(t, ledger.AllIssues(), "rejected blocker must not persist")
		})
	}
}

func TestQCLedgerBlockerOmittedSeverityRequiresRepairHint(t *testing.T) {
	t.Parallel()
	ledger := newRepairHintTestLedger(t)
	issue := validBlockerIssueInput("")
	issue.Severity = ""
	_, err := ledger.OpenIssues([]session.QCIssueInput{issue})
	require.ErrorContains(t, err, "repair_hint is required")
	require.Empty(t, ledger.AllIssues())
}

func TestQCLedgerRepairHintBounds(t *testing.T) {
	t.Parallel()
	maxHint := strings.Repeat("a", 1000)
	ledger := newRepairHintTestLedger(t)
	opened, err := ledger.OpenIssues([]session.QCIssueInput{validBlockerIssueInput(maxHint)})
	require.NoError(t, err)
	require.Len(t, opened, 1)
	require.Equal(t, maxHint, opened[0].RepairHint)

	ledger = newRepairHintTestLedger(t)
	oversized := strings.Repeat("a", 1001)
	_, err = ledger.OpenIssues([]session.QCIssueInput{validBlockerIssueInput(oversized)})
	require.ErrorContains(t, err, "at most 1000 bytes")
	require.ErrorContains(t, err, "state (a) the verifiable closure condition")
	require.Empty(t, ledger.AllIssues())

	ledger = newRepairHintTestLedger(t)
	nit := validBlockerIssueInput(oversized)
	nit.Severity = session.QCSeverityNit
	_, err = ledger.OpenIssues([]session.QCIssueInput{nit})
	require.ErrorContains(t, err, "at most 1000 bytes")
	require.Empty(t, ledger.AllIssues())
}

func TestQCLedgerNonBlockerRepairHintOptional(t *testing.T) {
	t.Parallel()
	ledger := newRepairHintTestLedger(t)
	opened, err := ledger.OpenIssues([]session.QCIssueInput{
		{
			Criterion: "quality",
			Code:      "minor_nit",
			Message:   "Minor wording observation.",
			Severity:  session.QCSeverityNit,
		},
		{
			Criterion: "docs",
			Code:      "minor_suggestion",
			Message:   "Could clarify the comment.",
			Severity:  session.QCSeveritySuggestion,
		},
	})
	require.NoError(t, err)
	require.Len(t, opened, 2)
	assert.Empty(t, opened[0].RepairHint)
	assert.Empty(t, opened[1].RepairHint)
}

func TestQCLedgerRepairHintPersistsAcrossSnapshot(t *testing.T) {
	t.Parallel()
	ledger := newRepairHintTestLedger(t)
	const hint = "Return an explicit validation error when Payload is nil; a regression test covering a nil payload closes the issue."
	opened, err := ledger.OpenIssues([]session.QCIssueInput{validBlockerIssueInput("  " + hint + "  ")})
	require.NoError(t, err)
	require.Equal(t, hint, opened[0].RepairHint)

	snap, err := ledger.Snapshot()
	require.NoError(t, err)
	require.Contains(t, string(snap), `"repair_hint":"`+hint+`"`)

	restored := newRepairHintTestLedger(t)
	require.NoError(t, restored.Restore(snap))
	issues := restored.AllIssues()
	require.Len(t, issues, 1)
	require.Equal(t, hint, issues[0].RepairHint)
	require.Contains(t, restored.FormatHistoryForPrompt(), "- Repair hint: "+hint)
}

func TestQCLedgerRestoreLegacySnapshotWithoutRepairHint(t *testing.T) {
	t.Parallel()
	legacy := `{
		"criteria": {"quality": "Implementation quality"},
		"current_round": 2,
		"next_seq": 2,
		"history": [{
			"id": "QC-001",
			"criterion": "quality",
			"code": "legacy_blocker",
			"message": "Opened before repair_hint was required.",
			"severity": "blocker",
			"realistic_trigger": "A production request reaches the branch.",
			"repro_snippet": "handle(Request{Payload: nil})",
			"opened_round": 1
		}]
	}`
	ledger := newRepairHintTestLedger(t)
	require.NoError(t, ledger.Restore([]byte(legacy)))
	issues := ledger.AllIssues()
	require.Len(t, issues, 1)
	require.Empty(t, issues[0].RepairHint)
	require.False(t, issues[0].Resolved)
}

func TestQCLedgerUpdateIssueHintPersistsRoundTwoResidualGap(t *testing.T) {
	t.Parallel()
	ledger := newRepairHintTestLedger(t)
	opened, err := ledger.OpenIssues([]session.QCIssueInput{
		validBlockerIssueInput("Guard nil payload; a regression test proves nil requests return an error."),
		{
			Criterion: "docs",
			Code:      "optional_nit",
			Message:   "Optional style note.",
			Severity:  session.QCSeverityNit,
		},
	})
	require.NoError(t, err)
	require.Len(t, opened, 2)

	const residual = "Residual gap: nil payload still reaches the dereference at line 160; return an explicit validation error before line 160 and add a nil-payload regression test."
	updated, err := ledger.UpdateIssueHint("QC-001", "  "+residual+"  ")
	require.NoError(t, err)
	require.Equal(t, residual, updated.RepairHint)
	require.False(t, updated.Resolved)
	require.Equal(t, session.QCSeverityBlocker, updated.Severity)
	require.Len(t, updated.NegotiationHistory, 1)
	require.Equal(t, session.QCNegotiationEntry{
		Round:     2,
		Actor:     "qc",
		Action:    "update_hint",
		Rationale: residual,
	}, updated.NegotiationHistory[0])

	// Returned issue must be a defensive clone independent of ledger state.
	updated.RepairHint = "mutated by caller"
	issues := ledger.AllIssues()
	require.Equal(t, residual, issues[0].RepairHint)
	require.Contains(t, ledger.FormatHistoryForPrompt(), "- Repair hint: "+residual)
	require.Contains(t, ledger.FormatHistoryForPrompt(), "round 2 qc update_hint: "+residual)

	snap, err := ledger.Snapshot()
	require.NoError(t, err)
	restored := newRepairHintTestLedger(t)
	require.NoError(t, restored.Restore(snap))
	restoredIssues := restored.AllIssues()
	require.Len(t, restoredIssues, 2)
	require.Equal(t, residual, restoredIssues[0].RepairHint)
	require.Len(t, restoredIssues[0].NegotiationHistory, 1)
	require.Equal(t, "update_hint", restoredIssues[0].NegotiationHistory[0].Action)
}

func TestQCLedgerUpdateIssueHintRejectionsDoNotMutate(t *testing.T) {
	t.Parallel()
	setup := func(t *testing.T) (*session.QCLedger, string) {
		t.Helper()
		ledger := newRepairHintTestLedger(t)
		opened, err := ledger.OpenIssues([]session.QCIssueInput{
			validBlockerIssueInput("Initial actionable hint for the blocker."),
			{
				Criterion: "docs",
				Code:      "optional_nit",
				Message:   "Optional style note.",
				Severity:  session.QCSeverityNit,
			},
			validBlockerIssueInput("Second blocker hint."),
		})
		require.NoError(t, err)
		require.Len(t, opened, 3)
		_, err = ledger.ResolveIssues([]string{"QC-003"}, "Fixed in round 2.")
		require.NoError(t, err)
		snap, err := ledger.Snapshot()
		require.NoError(t, err)
		return ledger, string(snap)
	}

	cases := []struct {
		name      string
		id        string
		hint      string
		wantError string
	}{
		{name: "empty id", id: "   ", hint: "Valid hint covering closure and fix.", wantError: "issue id must not be empty"},
		{name: "unknown id", id: "QC-999", hint: "Valid hint covering closure and fix.", wantError: "unknown issue id"},
		{name: "empty hint", id: "QC-001", hint: "   ", wantError: "repair_hint is required"},
		{name: "placeholder hint", id: "QC-001", hint: "TODO", wantError: "must not be a placeholder"},
		{name: "not applicable spelled out", id: "QC-001", hint: "Not applicable.", wantError: "must not be a placeholder"},
		{name: "to be determined spelled out", id: "QC-001", hint: "To be determined.", wantError: "must not be a placeholder"},
		{name: "to be decided spelled out", id: "QC-001", hint: "To be decided.", wantError: "must not be a placeholder"},
		{name: "pending", id: "QC-001", hint: "Pending.", wantError: "must not be a placeholder"},
		{name: "to be confirmed spelled out", id: "QC-001", hint: "To be confirmed.", wantError: "must not be a placeholder"},
		{name: "not specified", id: "QC-001", hint: "Not specified.", wantError: "must not be a placeholder"},
		{name: "none needed", id: "QC-001", hint: "None needed.", wantError: "must not be a placeholder"},
		{name: "oversized hint", id: "QC-001", hint: strings.Repeat("x", 1001), wantError: "at most 1000 bytes"},
		{name: "non blocker", id: "QC-002", hint: "Valid hint covering closure and fix.", wantError: "not an open blocker"},
		{name: "resolved blocker", id: "QC-003", hint: "Valid hint covering closure and fix.", wantError: "resolved issue"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ledger, before := setup(t)
			_, err := ledger.UpdateIssueHint(tc.id, tc.hint)
			require.ErrorContains(t, err, tc.wantError)
			after, err := ledger.Snapshot()
			require.NoError(t, err)
			require.JSONEq(t, before, string(after), "rejected update must not mutate ledger or history")
		})
	}
}

func TestQCLedgerUpdateIssueHintSnapshotShape(t *testing.T) {
	t.Parallel()
	ledger := newRepairHintTestLedger(t)
	_, err := ledger.OpenIssues([]session.QCIssueInput{validBlockerIssueInput("Initial hint with closure condition and fix.")})
	require.NoError(t, err)
	const residual = "Residual: assert ErrMissingPayload is returned and add a nil payload case."
	_, err = ledger.UpdateIssueHint("QC-001", residual)
	require.NoError(t, err)

	snap, err := ledger.Snapshot()
	require.NoError(t, err)
	var payload map[string]any
	require.NoError(t, json.Unmarshal(snap, &payload))
	history, ok := payload["history"].([]any)
	require.True(t, ok)
	require.Len(t, history, 1)
	entry, ok := history[0].(map[string]any)
	require.True(t, ok)
	require.Equal(t, residual, entry["repair_hint"])
	negotiations, ok := entry["negotiation_history"].([]any)
	require.True(t, ok)
	require.Len(t, negotiations, 1)
	negotiation, ok := negotiations[0].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "update_hint", negotiation["action"])
	require.Equal(t, "qc", negotiation["actor"])
	require.Equal(t, float64(2), negotiation["round"])
	require.Equal(t, float64(1), entry["hint_update_count"])
}

func TestQCLedgerHintUpdateCount_IncrementsRejectionsAndSnapshot(t *testing.T) {
	t.Parallel()
	ledger := newRepairHintTestLedger(t)
	in := validBlockerIssueInput("Initial actionable hint with closure condition and fix.")
	in.ReproFile = "r1_initial_test.go"
	opened, err := ledger.OpenIssues([]session.QCIssueInput{in})
	require.NoError(t, err)
	require.Len(t, opened, 1)
	require.Equal(t, 0, opened[0].HintUpdateCount)

	// Initial snapshot must omit zero hint_update_count via omitempty.
	initialSnap, err := ledger.Snapshot()
	require.NoError(t, err)
	require.NotContains(t, string(initialSnap), `"hint_update_count"`)

	// First valid UpdateIssueHint increments to 1.
	updated, err := ledger.UpdateIssueHint("QC-001", "Round 2 residual: close nil branch and add test.")
	require.NoError(t, err)
	require.Equal(t, 1, updated.HintUpdateCount)

	// Rejected calls (locked repro_file swap, empty hint, placeholder hint) MUST NOT increment.
	_, err = ledger.UpdateIssueHintWithReproFile("QC-001", "Valid hint trying to swap repro.", "r2_different_test.go")
	require.ErrorContains(t, err, "cannot replace locked repro_file")
	_, err = ledger.UpdateIssueHint("QC-001", "   ")
	require.ErrorContains(t, err, "repair_hint is required")
	_, err = ledger.UpdateIssueHint("QC-001", "TODO")
	require.ErrorContains(t, err, "must not be a placeholder")
	require.Equal(t, 1, ledger.AllIssues()[0].HintUpdateCount)

	// Second valid UpdateIssueHintWithReproFile with same locked repro_file increments to 2.
	updated2, err := ledger.UpdateIssueHintWithReproFile("QC-001", "Round 3 residual: handle empty slice too.", "r1_initial_test.go")
	require.NoError(t, err)
	require.Equal(t, 2, updated2.HintUpdateCount)

	// Survives Snapshot/Restore round-trip.
	snap, err := ledger.Snapshot()
	require.NoError(t, err)
	require.Contains(t, string(snap), `"hint_update_count":2`)

	restored := newRepairHintTestLedger(t)
	require.NoError(t, restored.Restore(snap))
	require.Equal(t, 2, restored.AllIssues()[0].HintUpdateCount)

	// Legacy snapshot without hint_update_count restores cleanly to 0.
	legacy := `{"criteria":{"quality":"Implementation quality"},"current_round":2,"next_seq":2,"history":[{"id":"QC-001","criterion":"quality","code":"legacy","message":"old","severity":"blocker","opened_round":1}]}`
	legacyLedger := newRepairHintTestLedger(t)
	require.NoError(t, legacyLedger.Restore([]byte(legacy)))
	require.Equal(t, 0, legacyLedger.AllIssues()[0].HintUpdateCount)

	// Negative hint_update_count in snapshot is rejected.
	negative := `{"criteria":{"quality":"Implementation quality"},"current_round":2,"next_seq":2,"history":[{"id":"QC-001","criterion":"quality","code":"bad","message":"neg","severity":"blocker","opened_round":1,"hint_update_count":-1}]}`
	negLedger := newRepairHintTestLedger(t)
	require.ErrorContains(t, negLedger.Restore([]byte(negative)), "negative hint_update_count")
}
