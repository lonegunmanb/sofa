package session_test

import (
	"encoding/json"
	"testing"

	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQCLedgerNitSeverityIsNonBlockingAndCannotDriveRevise(t *testing.T) {
	ledger, err := session.NewQCLedger(map[string]string{
		"quality": "Implementation quality",
		"docs":    "Documentation quality",
	})
	require.NoError(t, err)
	ledger.SetCurrentRound(2)

	opened, err := ledger.OpenIssues([]session.QCIssueInput{
		{
			Criterion: "quality",
			Code:      "minor_nit",
			Message:   "Shutdown latency jitter is slightly noisy.",
			Severity:  session.QCSeverityNit,
		},
		{
			Criterion: "docs",
			Code:      "wording",
			Message:   "Could tighten a sentence.",
			Severity:  session.QCSeveritySuggestion,
		},
	})
	require.NoError(t, err)
	require.Len(t, opened, 2)
	require.Equal(t, session.QCSeverityNit, opened[0].Severity)
	require.Empty(t, opened[0].RealisticTrigger)
	require.Empty(t, ledger.OpenBlockerIssuesSnapshot())
	require.Len(t, ledger.OpenIssuesSnapshot(), 2)

	_, err = ledger.SubmitVerdict("revise", "only non-blocking observations")
	require.ErrorContains(t, err, "open blocker")
	_, err = ledger.SubmitVerdict("pass", "nit and suggestion are non-blocking")
	require.NoError(t, err)

	history := ledger.FormatHistoryForPrompt()
	require.Contains(t, history, "### QC-001 [NIT] [OPEN]")
	require.NotContains(t, history, "- Realistic trigger:")
}

func TestQCLedgerBlockerRequiresRealisticTriggerAtomically(t *testing.T) {
	cases := []struct {
		name    string
		inputs  []session.QCIssueInput
		wantErr string
	}{
		{
			name: "explicit blocker missing trigger",
			inputs: []session.QCIssueInput{{
				Criterion: "quality",
				Code:      "missing_guard",
				Message:   "The guard is missing.",
				Severity:  session.QCSeverityBlocker,
			}},
			wantErr: "realistic_trigger",
		},
		{
			name: "omitted severity defaults to blocker and requires trigger",
			inputs: []session.QCIssueInput{{
				Criterion: "quality",
				Code:      "legacy_default",
				Message:   "Omitted severity still needs a trigger.",
			}},
			wantErr: "realistic_trigger",
		},
		{
			name: "whitespace-only trigger is rejected",
			inputs: []session.QCIssueInput{{
				Criterion:        "quality",
				Code:             "blank_trigger",
				Message:          "Whitespace is not a realistic trigger.",
				Severity:         session.QCSeverityBlocker,
				RealisticTrigger: "   \t\n ",
			}},
			wantErr: "realistic_trigger",
		},
		{
			name: "valid suggestion before invalid blocker still rejects whole batch",
			inputs: []session.QCIssueInput{
				{
					Criterion: "docs",
					Code:      "minor",
					Message:   "Non-blocking wording note.",
					Severity:  session.QCSeveritySuggestion,
				},
				{
					Criterion: "quality",
					Code:      "invalid_blocker",
					Message:   "Missing realistic trigger rejects the batch.",
					Severity:  session.QCSeverityBlocker,
				},
			},
			wantErr: "realistic_trigger",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ledger, err := session.NewQCLedger(map[string]string{
				"quality": "Implementation quality",
				"docs":    "Documentation quality",
			})
			require.NoError(t, err)

			_, err = ledger.OpenIssues(tc.inputs)
			require.ErrorContains(t, err, tc.wantErr)
			require.ErrorContains(t, err, "nit")
			require.ErrorContains(t, err, "suggestion")
			require.Empty(t, ledger.AllIssues(), "rejected batch must not persist any issue")

			opened, err := ledger.OpenIssues([]session.QCIssueInput{{
				Criterion:        "quality",
				Code:             "after_rejection",
				Message:          "Sequence must not advance on rejection.",
				RealisticTrigger: "A production caller reaches the unguarded branch.",
				ReproSnippet:     "callUnguarded()",
				RepairHint:       "Guard the unguarded branch so callUnguarded() returns an error instead of panicking.",
			}})
			require.NoError(t, err)
			require.Len(t, opened, 1)
			require.Equal(t, "QC-001", opened[0].ID, "atomic rejection must not consume the next issue sequence")
		})
	}
}

func TestQCLedgerRealisticTriggerPersistsRendersAndRestores(t *testing.T) {
	ledger, err := session.NewQCLedger(map[string]string{"quality": "Implementation quality"})
	require.NoError(t, err)
	ledger.SetCurrentRound(2)

	opened, err := ledger.OpenIssues([]session.QCIssueInput{{
		Criterion:        "quality",
		Code:             "missing_guard",
		Message:          "The empty-input path is unguarded.",
		Severity:         session.QCSeverityBlocker,
		RealisticTrigger: "  A production request with an empty payload reaches the handler and panics.  ",
		ReproSnippet:     "  handle(Request{Payload: nil})  ",
		RepairHint:       "Return an explicit validation error when Payload is nil and add a nil-payload regression test.",
	}})
	require.NoError(t, err)
	require.Equal(t, "A production request with an empty payload reaches the handler and panics.", opened[0].RealisticTrigger)

	raw, err := json.Marshal(opened[0])
	require.NoError(t, err)
	require.Contains(t, string(raw), `"realistic_trigger":"A production request with an empty payload reaches the handler and panics."`)

	snap, err := ledger.Snapshot()
	require.NoError(t, err)
	var restored session.QCLedger
	require.NoError(t, restored.Restore(snap))
	require.Len(t, restored.AllIssues(), 1)
	require.Equal(t, opened[0].RealisticTrigger, restored.AllIssues()[0].RealisticTrigger)
	require.Contains(t, restored.FormatHistoryForPrompt(), "- Realistic trigger: A production request with an empty payload reaches the handler and panics.")

	legacyBlocker := []byte(`{
		"criteria": {"quality": "Implementation quality"},
		"next_seq": 2,
		"history": [{
			"id": "QC-001",
			"criterion": "quality",
			"code": "legacy",
			"message": "Legacy blocker without realistic_trigger",
			"severity": "blocker",
			"resolved": false
		}]
	}`)
	var legacy session.QCLedger
	require.NoError(t, legacy.Restore(legacyBlocker))
	_, err = legacy.SubmitVerdict("pass", "legacy blocker still blocks")
	require.ErrorContains(t, err, "open blocker")
	require.NotContains(t, legacy.FormatHistoryForPrompt(), "- Realistic trigger:")

	legacyNit := []byte(`{
		"criteria": {"quality": "Implementation quality"},
		"next_seq": 2,
		"history": [{
			"id": "QC-001",
			"criterion": "quality",
			"code": "minor",
			"message": "Legacy nit restores as non-blocking",
			"severity": "nit",
			"resolved": false
		}]
	}`)
	var nitLedger session.QCLedger
	require.NoError(t, nitLedger.Restore(legacyNit))
	require.Empty(t, nitLedger.OpenBlockerIssuesSnapshot())
	_, err = nitLedger.SubmitVerdict("pass", "nit is non-blocking")
	require.NoError(t, err)
}

func newDowngradeToNitLedger(t *testing.T) *session.QCLedger {
	t.Helper()
	ledger, err := session.NewQCLedger(map[string]string{"quality": "Implementation quality"})
	require.NoError(t, err)
	ledger.SetCurrentRound(4)
	_, err = ledger.OpenIssues([]session.QCIssueInput{
		{
			Criterion:        "quality",
			Code:             "BUG",
			Message:          "missing guard",
			Severity:         session.QCSeverityBlocker,
			RealisticTrigger: "a production request reaches the handler without the guard",
			ReproSnippet:     "handle(Request{})",
			RepairHint:       "Reject an empty Request before entering the handler and cover it with a unit test.",
		},
		{Criterion: "quality", Code: "NIT", Message: "rename variable", Severity: session.QCSeverityNit},
		{Criterion: "quality", Code: "STYLE", Message: "tidy comment", Severity: session.QCSeveritySuggestion},
	})
	require.NoError(t, err)
	return ledger
}

func TestQCLedgerDowngradeIssueToNit(t *testing.T) {
	t.Parallel()
	ledger := newDowngradeToNitLedger(t)
	require.Len(t, ledger.OpenBlockerIssuesSnapshot(), 1)

	require.NoError(t, ledger.DowngradeIssueToNit(" QC-001 ", " revise_triage ", "  not a functional defect  "))
	require.Empty(t, ledger.OpenBlockerIssuesSnapshot())

	var downgraded *session.QCIssue
	for _, issue := range ledger.OpenIssuesSnapshot() {
		if issue.ID == "QC-001" {
			copied := issue
			downgraded = &copied
		}
	}
	require.NotNil(t, downgraded)
	assert.False(t, downgraded.Resolved)
	assert.Equal(t, session.QCSeverityNit, downgraded.Severity)
	require.Len(t, downgraded.NegotiationHistory, 1)
	assert.Equal(t, session.QCNegotiationEntry{
		Round:     4,
		Actor:     "revise_triage",
		Action:    "downgrade_to_nit",
		Rationale: "not a functional defect",
	}, downgraded.NegotiationHistory[0])

	snap, err := ledger.Snapshot()
	require.NoError(t, err)
	restored, err := session.NewQCLedger(ledger.Criteria())
	require.NoError(t, err)
	require.NoError(t, restored.Restore(snap))
	assert.Empty(t, restored.OpenBlockerIssuesSnapshot())
	found := false
	for _, issue := range restored.OpenIssuesSnapshot() {
		if issue.ID != "QC-001" {
			continue
		}
		found = true
		assert.Equal(t, session.QCSeverityNit, issue.Severity)
		assert.False(t, issue.Resolved)
		require.Len(t, issue.NegotiationHistory, 1)
		assert.Equal(t, "downgrade_to_nit", issue.NegotiationHistory[0].Action)
	}
	require.True(t, found)
}

func TestQCLedgerDowngradeIssueToNitRejectsInvalidRequests(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		id        string
		actor     string
		rationale string
		prep      func(*testing.T, *session.QCLedger)
		wantErr   string
	}{
		{name: "empty id", id: "  ", actor: "revise_triage", rationale: "why", wantErr: "issue id must not be empty"},
		{name: "empty actor", id: "QC-001", actor: " ", rationale: "why", wantErr: "downgrade actor is required"},
		{name: "empty rationale", id: "QC-001", actor: "revise_triage", rationale: " ", wantErr: "downgrade rationale is required"},
		{name: "unknown id", id: "QC-999", actor: "revise_triage", rationale: "why", wantErr: "unknown issue id"},
		{name: "already nit", id: "QC-002", actor: "revise_triage", rationale: "why", wantErr: "not an open blocker"},
		{name: "suggestion", id: "QC-003", actor: "revise_triage", rationale: "why", wantErr: "not an open blocker"},
		{
			name: "resolved blocker", id: "QC-001", actor: "revise_triage", rationale: "why",
			prep: func(t *testing.T, ledger *session.QCLedger) {
				t.Helper()
				_, err := ledger.ResolveIssues([]string{"QC-001"}, "fixed in follow-up")
				require.NoError(t, err)
			},
			wantErr: "cannot downgrade resolved issue",
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ledger := newDowngradeToNitLedger(t)
			if tc.prep != nil {
				tc.prep(t, ledger)
			}
			before := ledger.OpenIssuesSnapshot()
			err := ledger.DowngradeIssueToNit(tc.id, tc.actor, tc.rationale)
			require.ErrorContains(t, err, tc.wantErr)
			assert.Equal(t, before, ledger.OpenIssuesSnapshot(), "failed downgrade must not mutate the ledger")
		})
	}
}

func TestQCLedgerDowngradeIssueLegacyParity(t *testing.T) {
	t.Parallel()
	ledger := newDowngradeToNitLedger(t)
	issue, err := ledger.DowngradeIssue("QC-001", "legacy negotiation")
	require.NoError(t, err)
	assert.Equal(t, session.QCSeveritySuggestion, issue.Severity, "legacy DowngradeIssue still targets suggestion")
	require.Len(t, issue.NegotiationHistory, 1)
	assert.Equal(t, "qc", issue.NegotiationHistory[0].Actor)
	assert.Equal(t, "downgrade", issue.NegotiationHistory[0].Action)
	require.Empty(t, ledger.OpenBlockerIssuesSnapshot())
}
