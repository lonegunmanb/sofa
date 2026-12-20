package git

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLedgerSnapshotSerializesEmptyCollections(t *testing.T) {
	t.Parallel()
	raw, err := json.Marshal(NewLedger().Snapshot())
	require.NoError(t, err)
	require.JSONEq(t, `{"protected_sources":[],"entries":[]}`, string(raw))

	var nilLedger *Ledger
	raw, err = json.Marshal(nilLedger.Snapshot())
	require.NoError(t, err)
	require.JSONEq(t, `{"protected_sources":[],"entries":[]}`, string(raw))
}

func TestLedgerSnapshotLegacyOmittedCollectionsSerializeAsArrays(t *testing.T) {
	t.Parallel()
	var snap LedgerSnapshot
	require.NoError(t, json.Unmarshal([]byte(`{"protected_sources":[{"url":"https://github.com/example/sofa.git","branch":"main"}]}`), &snap))
	require.Len(t, snap.ProtectedSources, 1)
	require.Nil(t, snap.Entries)

	raw, err := json.Marshal(snap)
	require.NoError(t, err)
	require.JSONEq(t, `{"protected_sources":[{"url":"https://github.com/example/sofa.git","branch":"main"}],"entries":[]}`, string(raw))

	var entriesOnly LedgerSnapshot
	require.NoError(t, json.Unmarshal([]byte(`{"entries":[{"repo_url":"https://github.com/example/sofa.git","branch":"sofa/work","kind":"work_branch"}]}`), &entriesOnly))
	raw, err = json.Marshal(entriesOnly)
	require.NoError(t, err)
	require.JSONEq(t, `{"protected_sources":[],"entries":[{"repo_url":"https://github.com/example/sofa.git","branch":"sofa/work","base_sha":"","kind":"work_branch","owner_node":"","epoch":0,"registered":false}]}`, string(raw))
}
