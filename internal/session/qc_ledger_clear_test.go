package session_test

import (
	"encoding/json"
	"testing"

	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestClearQCLedgerArbitrationStatePreservesHistoryAndNextSeq proves a same-base rework rewinds
// only the one-shot arbitration bits: the ledger history and the next deterministic issue ID stay
// intact so a fresh QC round keeps auditing prior blockers instead of losing them.
func TestClearQCLedgerArbitrationStatePreservesHistoryAndNextSeq(t *testing.T) {
	ledger, err := session.NewQCLedger(map[string]string{
		"quality": "Implementation quality",
		"docs":    "Documentation quality",
	})
	require.NoError(t, err)
	ledger.SetCurrentRound(2)
	opened, err := ledger.OpenIssues([]session.QCIssueInput{{
		Criterion:        "quality",
		Code:             "missing_guard",
		Message:          "The empty-input path is unguarded.",
		Severity:         session.QCSeverityBlocker,
		RealisticTrigger: "A production request with an empty payload reaches the unguarded path.",
		ReproSnippet:     "handle(Request{Payload: nil})",
		RepairHint:       "Return a validation error for a nil payload before handle dereferences it.",
	}})
	require.NoError(t, err)
	require.Len(t, opened, 1)
	ledger.MarkArbitrationExecuted(true)

	snapshot, err := ledger.Snapshot()
	require.NoError(t, err)

	cleared, err := session.ClearQCLedgerArbitrationState(snapshot)
	require.NoError(t, err)

	var raw struct {
		Criteria            map[string]string `json:"criteria"`
		NextSeq             int               `json:"next_seq"`
		History             []session.QCIssue `json:"history"`
		ArbitrationExecuted bool              `json:"arbitration_executed"`
		PendingFreshQC      bool              `json:"pending_fresh_qc"`
	}
	require.NoError(t, json.Unmarshal(cleared, &raw))
	assert.Equal(t, session.QCSeverityBlocker, raw.History[0].Severity)
	assert.Len(t, raw.History, 1)
	assert.Equal(t, 2, raw.NextSeq, "next_seq must survive the arbitration reset")
	assert.False(t, raw.ArbitrationExecuted)
	assert.False(t, raw.PendingFreshQC)

	var restored session.QCLedger
	require.NoError(t, restored.Restore(cleared))
	assert.False(t, restored.ArbitrationExecuted())
	assert.False(t, restored.PendingFreshQC())
	all := restored.AllIssues()
	require.Len(t, all, 1)
	assert.Equal(t, opened[0].ID, all[0].ID)

	next, err := restored.OpenIssues([]session.QCIssueInput{{
		Criterion: "docs",
		Code:      "wording",
		Message:   "Document the new guard.",
		Severity:  session.QCSeveritySuggestion,
	}})
	require.NoError(t, err)
	assert.Equal(t, "QC-002", next[0].ID, "the preserved next_seq must continue the issue sequence")
}

// TestClearQCLedgerArbitrationStateRejectsInvalidSnapshots proves validation errors surface so the
// caller can keep the original bytes instead of persisting a partially parsed ledger.
func TestClearQCLedgerArbitrationStateRejectsInvalidSnapshots(t *testing.T) {
	_, err := session.ClearQCLedgerArbitrationState([]byte(`{"criteria":`))
	require.Error(t, err)

	duplicate := []byte(`{
		"criteria": {"quality": "Implementation quality"},
		"next_seq": 3,
		"history": [
			{"id": "QC-001", "criterion": "quality", "code": "one", "message": "first", "severity": "blocker"},
			{"id": "QC-001", "criterion": "quality", "code": "two", "message": "duplicate", "severity": "blocker"}
		]
	}`)
	_, err = session.ClearQCLedgerArbitrationState(duplicate)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "duplicate issue id")
}
