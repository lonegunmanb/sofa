package run_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type projectedLedgerJSON struct {
	ProtectedSources []json.RawMessage `json:"protected_sources"`
	Entries          []json.RawMessage `json:"entries"`
}

func decodeLedgerProjection(t *testing.T, resp *run.GetRunStateResp) projectedLedgerJSON {
	t.Helper()
	raw, err := json.Marshal(resp)
	require.NoError(t, err)
	var doc struct {
		Ledger projectedLedgerJSON `json:"ledger"`
	}
	require.NoError(t, json.Unmarshal(raw, &doc))
	return doc.Ledger
}

func TestRunActorGetRunStateNormalizesLegacyPersistedLedgerCollections(t *testing.T) {
	t.Parallel()
	const runID = "run-legacy-ledger"
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	legacy := map[string]any{
		"run_id":     runID,
		"namespace":  "default",
		"status":     string(run.RunStatusRunning),
		"created_at": now,
		"updated_at": now,
		"ledger": map[string]any{
			"protected_sources": []map[string]any{{
				"url":    "https://github.com/example/sofa.git",
				"branch": "main",
			}},
		},
	}
	raw, err := json.Marshal(legacy)
	require.NoError(t, err)

	h := newRunHarness(t, runID)
	setPersistedRunStateRaw(t, h, raw)

	check := func() {
		resp, err := h.runActor.GetRunState(context.Background(), &run.GetRunStateReq{})
		require.NoError(t, err)
		require.NotNil(t, resp.Ledger.ProtectedSources)
		require.Len(t, resp.Ledger.ProtectedSources, 1)
		require.NotNil(t, resp.Ledger.Entries, "legacy omitted entries must project as an empty slice")
		require.Empty(t, resp.Ledger.Entries)

		wire := decodeLedgerProjection(t, resp)
		require.Len(t, wire.ProtectedSources, 1)
		require.NotNil(t, wire.Entries, "REST projection must serialize entries as [] not null")
		require.Empty(t, wire.Entries)
	}

	// Cold load populates the published snapshot; the second call exercises the lock-free cache.
	check()
	check()

	// A fresh actor activation must normalize the same legacy persisted state again.
	h.rebuildColdRunActor(t)
	check()
}

func TestRunActorGetRunStatePreservesLegacyPopulatedLedgerEntries(t *testing.T) {
	t.Parallel()
	const runID = "run-legacy-ledger-populated"
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	legacy := map[string]any{
		"run_id":     runID,
		"namespace":  "default",
		"status":     string(run.RunStatusRunning),
		"created_at": now,
		"updated_at": now,
		"ledger": map[string]any{
			"entries": []map[string]any{{
				"repo_url":   "https://github.com/example/sofa.git",
				"branch":     "sofa/run/run-legacy-ledger-populated/node",
				"base_sha":   "0123456789abcdef0123456789abcdef01234567",
				"kind":       "work_branch",
				"owner_node": "worker.main",
				"epoch":      1,
				"registered": true,
			}},
		},
	}
	raw, err := json.Marshal(legacy)
	require.NoError(t, err)

	h := newRunHarness(t, runID)
	setPersistedRunStateRaw(t, h, raw)

	resp, err := h.runActor.GetRunState(context.Background(), &run.GetRunStateReq{})
	require.NoError(t, err)
	assert.NotNil(t, resp.Ledger.ProtectedSources, "legacy omitted protected_sources must project as an empty slice")
	assert.Empty(t, resp.Ledger.ProtectedSources)
	require.Len(t, resp.Ledger.Entries, 1)

	wire := decodeLedgerProjection(t, resp)
	require.NotNil(t, wire.ProtectedSources)
	require.Empty(t, wire.ProtectedSources)
	require.Len(t, wire.Entries, 1)
}
