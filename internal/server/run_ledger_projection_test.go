package server

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/stretchr/testify/require"
)

func TestRunDetailProjectsLegacyLedgerCollectionsAsArrays(t *testing.T) {
	t.Parallel()
	const runID = "run-legacy-ledger-rest"
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	var legacyState run.GetRunStateResp
	require.NoError(t, json.Unmarshal([]byte(`{
		"run_id":"run-legacy-ledger-rest",
		"namespace":"default",
		"status":"RUNNING",
		"created_at":"2026-01-02T03:04:05Z",
		"updated_at":"2026-01-02T03:04:05Z",
		"ledger":{"protected_sources":[{"url":"https://github.com/example/sofa.git","branch":"main"}]}
	}`), &legacyState))
	require.Equal(t, now, legacyState.CreatedAt)
	require.Len(t, legacyState.Ledger.ProtectedSources, 1)
	require.Nil(t, legacyState.Ledger.Entries)

	backend := &nibTestStateBackend{
		runStates: map[string]*run.GetRunStateResp{runID: &legacyState},
	}
	srv, err := New(Config{
		PublicAddr: "127.0.0.1:0",
		DevMode:    true,
		Backend:    backend,
	})
	require.NoError(t, err)

	rec := doNibProxyRequest(t, srv, http.MethodGet, "/api/v1/runs/"+runID, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var detail struct {
		Ledger struct {
			ProtectedSources []json.RawMessage `json:"protected_sources"`
			Entries          []json.RawMessage `json:"entries"`
		} `json:"ledger"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &detail))
	require.Len(t, detail.Ledger.ProtectedSources, 1)
	require.NotNil(t, detail.Ledger.Entries, "GET /api/v1/runs/{run_id} must serialize legacy omitted entries as []")
	require.Empty(t, detail.Ledger.Entries)
}
