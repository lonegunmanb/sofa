package session_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newReproSnippetTestLedger(t *testing.T) *session.QCLedger {
	t.Helper()
	ledger, err := session.NewQCLedger(map[string]string{
		"quality": "Implementation quality",
		"docs":    "Documentation quality",
	})
	require.NoError(t, err)
	ledger.SetCurrentRound(2)
	return ledger
}

func TestQCLedgerBlockerRequiresReproSnippet(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		snippet string
	}{
		{name: "missing", snippet: ""},
		{name: "whitespace only", snippet: "   \t\n  "},
		{name: "todo placeholder", snippet: "TODO"},
		{name: "n/a placeholder", snippet: "N/A"},
		{name: "ellipsis placeholder", snippet: "..."},
		{name: "none placeholder", snippet: " None. "},
		{name: "unknown placeholder", snippet: "unknown"},
		{name: "placeholder word", snippet: "`placeholder`"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ledger := newReproSnippetTestLedger(t)
			_, err := ledger.OpenIssues([]session.QCIssueInput{{
				Criterion:        "quality",
				Code:             "missing_guard",
				Message:          "The guard is missing.",
				Severity:         session.QCSeverityBlocker,
				RealisticTrigger: "A production request reaches the handler.",
				ReproSnippet:     tc.snippet,
			}})
			require.ErrorContains(t, err, "repro_snippet is required")
			require.ErrorContains(t, err, "missing POST /api/v1/... handler")
			require.Empty(t, ledger.AllIssues(), "rejected blocker must not persist")
		})
	}
}

func TestQCLedgerBlockerAcceptsLiteralReproSnippets(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		snippet string
	}{
		{name: "empty JSON object", snippet: "{}"},
		{name: "empty JSON array", snippet: "[]"},
		{name: "JSON null", snippet: "null"},
		{name: "JSON object with null field", snippet: `{"payload": null}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ledger := newReproSnippetTestLedger(t)
			opened, err := ledger.OpenIssues([]session.QCIssueInput{{
				Criterion:        "quality",
				Code:             "missing_guard",
				Message:          "A missing property causes a handler panic.",
				Severity:         session.QCSeverityBlocker,
				RealisticTrigger: "A request body omits the required property.",
				ReproSnippet:     tc.snippet,
				RepairHint:       "Validate the required property before dereferencing and cover the missing-field request with a regression test.",
			}})
			require.NoError(t, err)
			require.Len(t, opened, 1)
			require.Equal(t, tc.snippet, opened[0].ReproSnippet)
		})
	}
}

func TestQCLedgerReproSnippetRejectsBatchAtomically(t *testing.T) {
	t.Parallel()
	ledger := newReproSnippetTestLedger(t)
	_, err := ledger.OpenIssues([]session.QCIssueInput{
		{
			Criterion: "docs",
			Code:      "minor",
			Message:   "Non-blocking wording note.",
			Severity:  session.QCSeveritySuggestion,
		},
		{
			Criterion:        "quality",
			Code:             "invalid_blocker",
			Message:          "Blocker without repro snippet rejects the batch.",
			Severity:         session.QCSeverityBlocker,
			RealisticTrigger: "A production caller reaches the branch.",
		},
	})
	require.ErrorContains(t, err, "repro_snippet is required")
	require.Empty(t, ledger.AllIssues())

	opened, err := ledger.OpenIssues([]session.QCIssueInput{{
		Criterion:        "quality",
		Code:             "after_rejection",
		Message:          "Sequence must not advance on rejection.",
		RealisticTrigger: "A production caller reaches the unguarded branch.",
		ReproSnippet:     "callUnguarded()",
		RepairHint:       "Guard the unguarded branch so callUnguarded returns an error instead of panicking.",
	}})
	require.NoError(t, err)
	require.Len(t, opened, 1)
	require.Equal(t, "QC-001", opened[0].ID)
}

func TestQCLedgerNonBlockerReproSnippetOptional(t *testing.T) {
	t.Parallel()
	ledger := newReproSnippetTestLedger(t)
	opened, err := ledger.OpenIssues([]session.QCIssueInput{
		{
			Criterion: "quality",
			Code:      "nit",
			Message:   "Shutdown latency jitter is noisy.",
			Severity:  session.QCSeverityNit,
		},
		{
			Criterion: "docs",
			Code:      "suggestion",
			Message:   "Could tighten a sentence.",
			Severity:  session.QCSeveritySuggestion,
		},
	})
	require.NoError(t, err)
	require.Len(t, opened, 2)
	assert.Empty(t, opened[0].ReproSnippet)
	assert.Empty(t, opened[1].ReproSnippet)
	assert.Empty(t, ledger.OpenBlockerIssuesSnapshot())
}

func TestQCLedgerReproSnippetBounds(t *testing.T) {
	t.Parallel()
	exactLines := strings.Repeat("x\n", 14) + "x"
	sixteenLines := strings.Repeat("x\n", 15) + "x"
	cases := []struct {
		name      string
		snippet   string
		severity  string
		wantError bool
	}{
		{name: "exactly 800 bytes", snippet: strings.Repeat("a", 800), severity: session.QCSeverityBlocker},
		{name: "801 bytes rejected", snippet: strings.Repeat("a", 801), severity: session.QCSeverityBlocker, wantError: true},
		{name: "exactly 15 lines", snippet: exactLines, severity: session.QCSeverityBlocker},
		{name: "16 lines rejected", snippet: sixteenLines, severity: session.QCSeverityBlocker, wantError: true},
		{name: "oversized nit rejected", snippet: strings.Repeat("a", 801), severity: session.QCSeverityNit, wantError: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ledger := newReproSnippetTestLedger(t)
			_, err := ledger.OpenIssues([]session.QCIssueInput{{
				Criterion:        "quality",
				Code:             "bounds",
				Message:          "Snippet bounds check.",
				Severity:         tc.severity,
				RealisticTrigger: "A production caller reaches the branch.",
				ReproSnippet:     tc.snippet,
				RepairHint:       "Reject inputs beyond the documented bound and return a typed validation error.",
			}})
			if tc.wantError {
				require.ErrorContains(t, err, "repro_snippet must be at most 800 bytes and 15 lines")
				require.Empty(t, ledger.AllIssues())
				return
			}
			require.NoError(t, err)
			require.Len(t, ledger.AllIssues(), 1)
		})
	}
}

func TestQCLedgerReproSnippetPersistsRendersAndLegacyRestores(t *testing.T) {
	t.Parallel()
	ledger := newReproSnippetTestLedger(t)
	opened, err := ledger.OpenIssues([]session.QCIssueInput{{
		Criterion:        "quality",
		Code:             "missing_guard",
		Message:          "The empty-input path is unguarded.",
		Severity:         session.QCSeverityBlocker,
		RealisticTrigger: "A production request with an empty payload reaches the handler.",
		ReproSnippet:     "  handle(Request{Payload: nil})  ",
		RepairHint:       "Return a validation error for a nil payload before calling handle's dereference.",
	}})
	require.NoError(t, err)
	require.Equal(t, "handle(Request{Payload: nil})", opened[0].ReproSnippet)

	raw, err := json.Marshal(opened[0])
	require.NoError(t, err)
	require.Contains(t, string(raw), `"repro_snippet":"handle(Request{Payload: nil})"`)

	snap, err := ledger.Snapshot()
	require.NoError(t, err)
	var restored session.QCLedger
	require.NoError(t, restored.Restore(snap))
	require.Len(t, restored.AllIssues(), 1)
	require.Equal(t, opened[0].ReproSnippet, restored.AllIssues()[0].ReproSnippet)
	history := restored.FormatHistoryForPrompt()
	require.NotContains(t, history, "- Repro snippet:")
	require.NotContains(t, history, "handle(Request{Payload: nil})")

	legacy := []byte(`{
		"criteria": {"quality": "Implementation quality"},
		"next_seq": 2,
		"history": [{
			"id": "QC-001",
			"criterion": "quality",
			"code": "legacy",
			"message": "Legacy blocker without repro_snippet",
			"severity": "blocker",
			"resolved": false
		}]
	}`)
	var legacyLedger session.QCLedger
	require.NoError(t, legacyLedger.Restore(legacy))
	require.Len(t, legacyLedger.AllIssues(), 1)
	require.Empty(t, legacyLedger.AllIssues()[0].ReproSnippet)
	require.NotContains(t, legacyLedger.FormatHistoryForPrompt(), "- Repro snippet:")
	legacyRaw, err := json.Marshal(legacyLedger.AllIssues()[0])
	require.NoError(t, err)
	require.NotContains(t, string(legacyRaw), `"repro_snippet":`)
	_, err = legacyLedger.SubmitVerdict("pass", "legacy blocker still blocks")
	require.ErrorContains(t, err, "open blocker")
}
