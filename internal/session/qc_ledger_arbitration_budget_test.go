package session_test

import (
	"encoding/json"
	"testing"

	"github.com/lonegunmanb/sofa/internal/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQCLedgerPersistsArbitrationBudgetAndRestoresLegacySnapshots(t *testing.T) {
	ledger, err := session.NewQCLedger(map[string]string{"quality": "must be correct"})
	require.NoError(t, err)

	ledger.RecordArbitrationRun(false)
	assert.Equal(t, 1, ledger.ArbitrationsUsed())
	assert.True(t, ledger.ArbitrationExecuted())
	assert.False(t, ledger.PendingFreshQC())

	ledger.RecordArbitrationRun(true)
	assert.Equal(t, 2, ledger.ArbitrationsUsed())
	assert.True(t, ledger.PendingFreshQC())

	snapshot, err := ledger.Snapshot()
	require.NoError(t, err)
	restored, err := session.NewQCLedger(map[string]string{"quality": "placeholder"})
	require.NoError(t, err)
	require.NoError(t, restored.Restore(snapshot))
	assert.Equal(t, 2, restored.ArbitrationsUsed())
	assert.True(t, restored.ArbitrationExecuted())
	assert.True(t, restored.PendingFreshQC())

	restored.MarkArbitrationExecuted(false)
	assert.Equal(t, 2, restored.ArbitrationsUsed(), "legacy mark helper must not reset a modern budget")

	legacy, err := json.Marshal(map[string]any{
		"criteria":             map[string]string{"quality": "must be correct"},
		"next_seq":             1,
		"history":              []session.QCIssue{},
		"arbitration_executed": true,
		"pending_fresh_qc":     false,
	})
	require.NoError(t, err)
	legacyLedger, err := session.NewQCLedger(map[string]string{"quality": "placeholder"})
	require.NoError(t, err)
	require.NoError(t, legacyLedger.Restore(legacy))
	assert.Equal(t, 1, legacyLedger.ArbitrationsUsed(), "legacy single-shot snapshots count as one consumed arbitration")
	assert.True(t, legacyLedger.ArbitrationExecuted())

	counterOnly := []byte(`{"criteria":{"quality":"ok"},"next_seq":1,"history":[],"arbitrations_used":2}`)
	counterLedger, err := session.NewQCLedger(map[string]string{"quality": "placeholder"})
	require.NoError(t, err)
	require.NoError(t, counterLedger.Restore(counterOnly))
	assert.Equal(t, 2, counterLedger.ArbitrationsUsed())
	assert.True(t, counterLedger.ArbitrationExecuted(), "a positive budget counter implies arbitration executed")

	negative := []byte(`{"criteria":{"quality":"ok"},"next_seq":1,"history":[],"arbitrations_used":-1}`)
	require.ErrorContains(t, legacyLedger.Restore(negative), "negative arbitrations_used")
}
