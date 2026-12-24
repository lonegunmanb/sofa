package server

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/mcpjournal"
	"github.com/lonegunmanb/sofa/internal/mcpserver"
	runnerpkg "github.com/lonegunmanb/sofa/internal/worker/runner"
)

func newQCVerdictHubRig(t *testing.T, at time.Time) (*WSHub, *mcpserver.EventIngestor, *mcpjournal.MemoryJournal, chan error) {
	t.Helper()
	journal := mcpjournal.NewMemoryJournal()
	clock := func() time.Time { return at }
	journal.SetClock(clock)
	ing := mcpserver.NewEventIngestor(mcpserver.EventIngestorOptions{Journal: journal, Now: clock})
	hub := NewWSHub(8)
	t.Cleanup(hub.Close)
	processed := make(chan error, 32)
	hub.SetOnQCVerdict(func(ctx context.Context, ev mcpserver.QCVerdictEventInput) {
		processed <- ing.RecordQCVerdict(ctx, ev)
	})
	return hub, ing, journal, processed
}

func waitQCVerdictProcessing(t *testing.T, processed chan error, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		select {
		case err := <-processed:
			require.NoError(t, err)
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for QC verdict observer call %d/%d", i+1, n)
		}
	}
}

func qcVerdictLogBytes(
	t *testing.T,
	summary runnerpkg.QCRoundVerdictSummary,
	logEventID string,
	ts time.Time,
) []byte {
	t.Helper()
	text, err := json.Marshal(summary)
	require.NoError(t, err)
	raw, err := json.Marshal(runnerpkg.LogEvent{
		Timestamp:   ts,
		RunID:       "run-1",
		NodeAddr:    "worker.qc",
		Epoch:       1,
		EventID:     logEventID,
		Kind:        runnerpkg.QCVerdictSummaryKind,
		Text:        string(text),
		SessionRole: "qc",
		Round:       summary.Round,
	})
	require.NoError(t, err)
	return raw
}

func pollQCVerdictEvents(t *testing.T, ing *mcpserver.EventIngestor, journal *mcpjournal.MemoryJournal) []mcpserver.EventOccurrence {
	t.Helper()
	cursor := qcPollCursor(t, journal)
	result, err := ing.Poll(context.Background(), mcpserver.PollRequest{
		Name:      mcpserver.EventQCVerdict,
		Cursor:    cursor,
		MaxEvents: 100,
	})
	require.NoError(t, err)
	return result.Events
}

func TestIssue136_QCVerdictRedeliveryAfterNamespaceDiscoveryDeduplicates(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)

	t.Run("producer identified frame", func(t *testing.T) {
		hub, ing, journal, processed := newQCVerdictHubRig(t, at)
		raw := qcVerdictLogBytes(t, runnerpkg.QCRoundVerdictSummary{
			VerdictID:                 "verdict-trip-1",
			Round:                     1,
			Decision:                  "pass",
			Summary:                   "circuit breaker tripped",
			Issues:                    []runnerpkg.QCRoundVerdictIssueSummary{},
			Timestamp:                 at,
			QCCircuitBroken:           true,
			ConsecutivePedanticRounds: 1,
		}, "trip-event-1", at)

		require.NoError(t, hub.HandlePubSubEvent(context.Background(), runnerpkg.EventsTopic, raw))
		waitQCVerdictProcessing(t, processed, 1)
		require.NoError(t, ing.ObserveRun(context.Background(), mcpserver.RunObservation{
			RunID:     "run-1",
			Namespace: "team",
			Status:    "RUNNING",
		}))
		require.NoError(t, hub.HandlePubSubEvent(context.Background(), runnerpkg.EventsTopic, raw))
		waitQCVerdictProcessing(t, processed, 1)

		events := pollQCVerdictEvents(t, ing, journal)
		require.Len(t, events, 1)
		assert.Contains(t, events[0].EventID, "evt_qcverdict_run-1_worker.qc_e1_r1_")
	})

	t.Run("legacy frame without producer identity", func(t *testing.T) {
		hub, ing, journal, processed := newQCVerdictHubRig(t, at)
		raw := qcVerdictLogBytes(t, runnerpkg.QCRoundVerdictSummary{
			Round:     1,
			Decision:  "pass",
			Summary:   "clean round-1 pass",
			Issues:    []runnerpkg.QCRoundVerdictIssueSummary{},
			Timestamp: at,
		}, "", at)

		require.NoError(t, hub.HandlePubSubEvent(context.Background(), runnerpkg.EventsTopic, raw))
		waitQCVerdictProcessing(t, processed, 1)
		require.NoError(t, ing.ObserveRun(context.Background(), mcpserver.RunObservation{
			RunID:     "run-1",
			Namespace: "team",
			Status:    "RUNNING",
		}))
		require.NoError(t, hub.HandlePubSubEvent(context.Background(), runnerpkg.EventsTopic, raw))
		waitQCVerdictProcessing(t, processed, 1)

		events := pollQCVerdictEvents(t, ing, journal)
		require.Len(t, events, 1)
		assert.Equal(t, "evt_qcverdict_run-1_worker.qc_e1_r1", events[0].EventID)
	})
}

func TestIssue136_QCVerdictDistinctSameEpochSkipsKeepDistinctIdentities(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	hub, ing, journal, processed := newQCVerdictHubRig(t, at)

	base := runnerpkg.QCRoundVerdictSummary{
		Round:                     1,
		Decision:                  "pass",
		Summary:                   "circuit breaker skipped QC after gatekeeper",
		Issues:                    []runnerpkg.QCRoundVerdictIssueSummary{},
		QCCircuitBroken:           true,
		ConsecutivePedanticRounds: 1,
	}
	first := base
	first.VerdictID = "skip-verdict-1"
	first.Timestamp = at
	second := base
	second.VerdictID = "skip-verdict-2"
	second.Timestamp = at.Add(time.Second)

	rawFirst := qcVerdictLogBytes(t, first, "skip-event-1", first.Timestamp)
	rawSecond := qcVerdictLogBytes(t, second, "skip-event-2", second.Timestamp)
	require.NoError(t, hub.HandlePubSubEvent(context.Background(), runnerpkg.EventsTopic, rawFirst))
	require.NoError(t, hub.HandlePubSubEvent(context.Background(), runnerpkg.EventsTopic, rawSecond))
	waitQCVerdictProcessing(t, processed, 2)

	events := pollQCVerdictEvents(t, ing, journal)
	require.Len(t, events, 2)
	assert.NotEqual(t, events[0].EventID, events[1].EventID)
	assert.Equal(t, first.Summary, second.Summary, "summaries intentionally match")

	require.NoError(t, hub.HandlePubSubEvent(context.Background(), runnerpkg.EventsTopic, rawSecond))
	waitQCVerdictProcessing(t, processed, 1)
	assert.Len(t, pollQCVerdictEvents(t, ing, journal), 2, "redelivery must deduplicate")
}

func TestIssue136_QCVerdictRedeliveryStableAfterOlderEntryEviction(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	hub, ing, journal, processed := newQCVerdictHubRig(t, at)
	ctx := context.Background()

	clean := runnerpkg.QCRoundVerdictSummary{
		VerdictID: "clean-verdict-1",
		Round:     1,
		Decision:  "pass",
		Summary:   "clean round-1 pass",
		Issues:    []runnerpkg.QCRoundVerdictIssueSummary{},
		Timestamp: at,
	}
	trip := runnerpkg.QCRoundVerdictSummary{
		VerdictID:                 "trip-verdict-2",
		Round:                     1,
		Decision:                  "pass",
		Summary:                   "distinct breaker trip",
		Issues:                    []runnerpkg.QCRoundVerdictIssueSummary{},
		Timestamp:                 at,
		OriginalDecision:          "revise",
		TriagedDowngrades:         2,
		TriageDowngradedIDs:       []string{"qc-1", "qc-2"},
		QCCircuitBroken:           true,
		ConsecutivePedanticRounds: 1,
	}
	rawClean := qcVerdictLogBytes(t, clean, "clean-event", at)
	rawTrip := qcVerdictLogBytes(t, trip, "trip-event", at)
	require.NoError(t, hub.HandlePubSubEvent(ctx, runnerpkg.EventsTopic, rawClean))
	waitQCVerdictProcessing(t, processed, 1)
	require.NoError(t, hub.HandlePubSubEvent(ctx, runnerpkg.EventsTopic, rawTrip))
	waitQCVerdictProcessing(t, processed, 1)

	initial := pollQCVerdictEvents(t, ing, journal)
	require.Len(t, initial, 2)
	tripEventID := initial[1].EventID

	fillers := make([]mcpjournal.AppendEntry, 0, mcpjournal.MaxJournalEntries-1)
	for i := 0; i < mcpjournal.MaxJournalEntries-1; i++ {
		fillers = append(fillers, mcpjournal.AppendEntry{
			EventID:   fmt.Sprintf("filler-%d", i),
			Name:      "test.filler",
			Timestamp: at,
		})
	}
	_, err := journal.Append(ctx, &mcpjournal.AppendReq{Entries: fillers})
	require.NoError(t, err)
	before, err := journal.Query(ctx, &mcpjournal.QueryReq{})
	require.NoError(t, err)

	require.NoError(t, hub.HandlePubSubEvent(ctx, runnerpkg.EventsTopic, rawTrip))
	waitQCVerdictProcessing(t, processed, 1)

	after, err := journal.Query(ctx, &mcpjournal.QueryReq{})
	require.NoError(t, err)
	assert.Equal(t, before.Cursor, after.Cursor, "retained verdict redelivery must not advance the journal")
	events := pollQCVerdictEvents(t, ing, journal)
	require.Len(t, events, 2)
	assert.Equal(t, tripEventID, events[1].EventID)
}
