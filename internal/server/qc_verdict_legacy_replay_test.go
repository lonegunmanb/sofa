package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/mcpjournal"
	"github.com/lonegunmanb/sofa/internal/mcpserver"
	runnerpkg "github.com/lonegunmanb/sofa/internal/worker/runner"
)

// legacyQCVerdictEventPayload reproduces the journal payload written before QC-003: the
// namespace was resolved from the observation cache and therefore could be enriched after
// the first observation of a run.
func legacyQCVerdictEventPayload(
	runID, nodeAddr, namespace string,
	epoch uint64,
	summary runnerpkg.QCRoundVerdictSummary,
) []byte {
	issues := summary.Issues
	if issues == nil {
		issues = []runnerpkg.QCRoundVerdictIssueSummary{}
	}
	data := map[string]any{
		"run_id":        runID,
		"namespace":     namespace,
		"node_addr":     nodeAddr,
		"epoch":         epoch,
		"round":         summary.Round,
		"decision":      strings.ToLower(strings.TrimSpace(summary.Decision)),
		"summary":       summary.Summary,
		"blocker_count": summary.BlockerCount,
		"nit_count":     summary.NitCount,
		"issues":        issues,
	}
	if original := strings.ToLower(strings.TrimSpace(summary.OriginalDecision)); original != "" {
		data["original_decision"] = original
	}
	if summary.TriagedDowngrades > 0 {
		data["triaged_downgrades"] = summary.TriagedDowngrades
	}
	if len(summary.TriageDowngradedIDs) > 0 {
		data["triage_downgraded_ids"] = append([]string(nil), summary.TriageDowngradedIDs...)
	}
	if summary.QCCircuitBroken {
		data["qc_circuit_broken"] = true
	}
	if summary.ConsecutivePedanticRounds > 0 {
		data["consecutive_pedantic_rounds"] = summary.ConsecutivePedanticRounds
	}
	raw, err := json.Marshal(data)
	if err != nil {
		panic(err)
	}
	return raw
}

// TestIssue136_QCVerdictLegacyJournalReplayWithOuterEventIDDoesNotAdvanceJournal covers QC-006:
// a pre-upgrade journal holds a base verdict entry plus a content-hash-suffixed breaker trip
// whose suffix was derived from a namespace-enriched payload. Replaying the real nib task-log
// envelope (which carries an outer task event_id) must ignore that transport id, reconcile the
// legacy entries semantically, and leave the journal sequence untouched.
func TestIssue136_QCVerdictLegacyJournalReplayWithOuterEventIDDoesNotAdvanceJournal(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	at := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)

	hub, ing, journal, processed := newQCVerdictHubRig(t)
	journal.SetClock(func() time.Time { return at })

	// The namespace cache is populated after the first observation, matching the pre-upgrade
	// legacy write path.
	require.NoError(t, ing.ObserveRun(ctx, mcpserver.RunObservation{
		RunID:     "run-1",
		Namespace: "team",
		Status:    "RUNNING",
	}))

	clean := runnerpkg.QCRoundVerdictSummary{
		Round:     1,
		Decision:  "pass",
		Summary:   "clean round-1 pass",
		Issues:    []runnerpkg.QCRoundVerdictIssueSummary{},
		Timestamp: at,
	}
	trip := runnerpkg.QCRoundVerdictSummary{
		Round:                     1,
		Decision:                  "pass",
		Summary:                   "circuit breaker tripped",
		Issues:                    []runnerpkg.QCRoundVerdictIssueSummary{},
		Timestamp:                 at,
		OriginalDecision:          "revise",
		TriagedDowngrades:         1,
		TriageDowngradedIDs:       []string{"qc-1"},
		QCCircuitBroken:           true,
		ConsecutivePedanticRounds: 2,
	}

	const (
		runID    = "run-1"
		nodeAddr = "worker.qc"
		epoch    = uint64(1)
		baseID   = "evt_qcverdict_run-1_worker.qc_e1_r1"
	)
	cleanPayload := legacyQCVerdictEventPayload(runID, nodeAddr, "team", epoch, clean)
	tripPayload := legacyQCVerdictEventPayload(runID, nodeAddr, "team", epoch, trip)
	tripHash := sha256.Sum256(tripPayload)
	legacyTripID := baseID + "_" + hex.EncodeToString(tripHash[:8])

	_, err := journal.Append(ctx, &mcpjournal.AppendReq{Entries: []mcpjournal.AppendEntry{
		{
			EventID:   baseID,
			Name:      mcpserver.EventQCVerdict,
			Namespace: "team",
			RunID:     runID,
			NodeAddr:  nodeAddr,
			Timestamp: at,
			Data:      cleanPayload,
		},
		{
			EventID:   legacyTripID,
			Name:      mcpserver.EventQCVerdict,
			Namespace: "team",
			RunID:     runID,
			NodeAddr:  nodeAddr,
			Timestamp: at,
			Data:      tripPayload,
		},
	}})
	require.NoError(t, err)
	before, err := journal.Query(ctx, &mcpjournal.QueryReq{})
	require.NoError(t, err)

	for index, summary := range []runnerpkg.QCRoundVerdictSummary{clean, trip} {
		outerID := fmt.Sprintf("task-1:g1:a1:harness.qc_verdict_summary:legacy-%d", index)
		summaryRaw, marshalErr := json.Marshal(summary)
		require.NoError(t, marshalErr)
		event := nibTaskEventFixture(
			outerID, "task-1", 1, 1, "lease-1", runID, nodeAddr, epoch,
			"harness."+runnerpkg.QCVerdictSummaryKind,
			harnessQCVerdictPayload(t, summary.Round, string(summaryRaw)),
			at,
		)
		logEvent := taskEventToDaemonLog(event)
		require.Equal(t, outerID, logEvent.EventID)
		raw, marshalErr := json.Marshal(logEvent)
		require.NoError(t, marshalErr)
		require.Contains(t, string(raw), `"event_id":"`+outerID+`"`)

		require.NoError(t, hub.HandlePubSubEvent(ctx, runnerpkg.EventsTopic, raw))
		waitQCVerdictProcessing(t, processed, 1)
	}

	after, err := journal.Query(ctx, &mcpjournal.QueryReq{})
	require.NoError(t, err)
	assert.Equal(t, before.Cursor, after.Cursor, "legacy replay must not advance the journal sequence")

	events := pollQCVerdictEvents(t, ing, journal)
	require.Len(t, events, 2)
	assert.Equal(t, baseID, events[0].EventID)
	assert.Equal(t, legacyTripID, events[1].EventID)
}
