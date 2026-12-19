package mcpserver

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/mcpjournal"
)

func qcVerdictInput() QCVerdictEventInput {
	return QCVerdictEventInput{
		RunID:        "run-qc",
		NodeAddr:     "worker.verify",
		Epoch:        2,
		Round:        1,
		Decision:     "revise",
		Summary:      "one blocker",
		BlockerCount: 1,
		NitCount:     1,
		Issues: []QCVerdictIssueInput{
			{ID: "qc-1", Criterion: "correctness", Code: "BUG", Severity: "blocker", Message: "fix"},
			{ID: "qc-2", Criterion: "style", Code: "NIT", Severity: "suggestion", Message: "cleanup"},
		},
		Timestamp: ingestorClock,
	}
}

func pollQCVerdicts(t *testing.T, ing *EventIngestor, args map[string]any) []EventOccurrence {
	t.Helper()
	_, parts := tailCursor(t, ing)
	cursor := cursorAt(parts.Epoch, 0)
	result, err := ing.Poll(context.Background(), PollRequest{
		Name:      EventQCVerdict,
		Arguments: args,
		Cursor:    &cursor,
		MaxEvents: mcpjournal.MaxPollEvents,
	})
	require.NoError(t, err)
	return result.Events
}

func TestRecordQCVerdictIsIdempotentAndFilterable(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ing := newIngestorOver(newSwitchableJournal(func() time.Time { return ingestorClock }))

	require.NoError(t, ing.RecordQCVerdict(ctx, qcVerdictInput()))
	require.NoError(t, ing.RecordQCVerdict(ctx, qcVerdictInput()), "duplicate observation must dedup")

	events := pollQCVerdicts(t, ing, nil)
	require.Len(t, events, 1)
	assert.Equal(t, "evt_qcverdict_run-qc_worker.verify_e2_r1", events[0].EventID)
	data := decodeData(events[0].Data)
	assert.Equal(t, "run-qc", asString(data["run_id"]))
	assert.Equal(t, "worker.verify", asString(data["node_addr"]))
	assert.Equal(t, "revise", asString(data["decision"]))
	assert.Equal(t, float64(1), data["blocker_count"])
	assert.Equal(t, float64(1), data["nit_count"])
	assert.Equal(t, float64(2), data["epoch"])
	assert.Equal(t, float64(1), data["round"])
	issues, ok := data["issues"].([]any)
	require.True(t, ok)
	require.Len(t, issues, 2)

	assert.Len(t, pollQCVerdicts(t, ing, map[string]any{
		"run_id": "run-qc", "node_addr": "worker.verify", "decision": "revise",
	}), 1)
	assert.Empty(t, pollQCVerdicts(t, ing, map[string]any{"decision": "pass"}))

	_, parts := tailCursor(t, ing)
	cursor := cursorAt(parts.Epoch, 0)
	aggregate, err := ing.Poll(ctx, PollRequest{
		Name:      EventControlAggregate,
		Cursor:    &cursor,
		MaxEvents: mcpjournal.MaxPollEvents,
	})
	require.NoError(t, err)
	require.Len(t, aggregate.Events, 1)
	assert.Equal(t, EventQCVerdict, aggregate.Events[0].Name)
}

func TestEventsCatalogAdvertisesQCVerdict(t *testing.T) {
	t.Parallel()
	descriptor, ok := eventsCatalogDescriptor(EventQCVerdict)
	require.True(t, ok)
	assert.Equal(t, EventQCVerdict, descriptor.Name)
	properties, ok := descriptor.InputSchema["properties"].(map[string]any)
	require.True(t, ok)
	assert.Contains(t, properties, "run_id")
	assert.Contains(t, properties, "node_addr")
	assert.Contains(t, properties, "decision")
	assert.Equal(t, []string{"poll", "push", "webhook"}, descriptor.Delivery)
}

func eventsCatalogDescriptor(name string) (eventDescriptor, bool) {
	for _, descriptor := range eventsCatalog() {
		if descriptor.Name == name {
			return descriptor, true
		}
	}
	return eventDescriptor{}, false
}

func TestRecordQCVerdictIgnoresIncompleteScope(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ing := newIngestorOver(newSwitchableJournal(func() time.Time { return ingestorClock }))
	require.NoError(t, ing.RecordQCVerdict(ctx, QCVerdictEventInput{NodeAddr: "n"}))
	require.NoError(t, ing.RecordQCVerdict(ctx, QCVerdictEventInput{RunID: "r"}))
	assert.Empty(t, pollQCVerdicts(t, ing, nil))
}

func TestRecordQCVerdictProjectsTriageFields(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ing := newIngestorOver(newSwitchableJournal(func() time.Time { return ingestorClock }))

	input := qcVerdictInput()
	input.Decision = "pass"
	input.OriginalDecision = " REVISE "
	input.TriagedDowngrades = 2
	input.TriageDowngradedIDs = []string{"qc-1", "qc-2"}
	input.BlockerCount = 0
	input.NitCount = 2
	require.NoError(t, ing.RecordQCVerdict(ctx, input))
	require.NoError(t, ing.RecordQCVerdict(ctx, input), "triage redelivery must dedup on (run,node,epoch,round)")

	events := pollQCVerdicts(t, ing, map[string]any{"decision": "pass"})
	require.Len(t, events, 1)
	assert.Equal(t, "evt_qcverdict_run-qc_worker.verify_e2_r1", events[0].EventID)
	data := decodeData(events[0].Data)
	assert.Equal(t, "pass", asString(data["decision"]))
	assert.Equal(t, "revise", asString(data["original_decision"]))
	assert.Equal(t, float64(2), data["triaged_downgrades"])
	ids, ok := data["triage_downgraded_ids"].([]any)
	require.True(t, ok)
	assert.Equal(t, []any{"qc-1", "qc-2"}, ids)
	assert.Empty(t, pollQCVerdicts(t, ing, map[string]any{"decision": "revise"}))
	assert.Len(t, pollQCVerdicts(t, ing, map[string]any{"run_id": "run-qc", "node_addr": "worker.verify"}), 1)

	_, parts := tailCursor(t, ing)
	cursor := cursorAt(parts.Epoch, 0)
	aggregate, err := ing.Poll(ctx, PollRequest{
		Name:      EventControlAggregate,
		Cursor:    &cursor,
		MaxEvents: mcpjournal.MaxPollEvents,
	})
	require.NoError(t, err)
	require.Len(t, aggregate.Events, 1)
	assert.Equal(t, EventQCVerdict, aggregate.Events[0].Name)
	aggregatePayload := string(aggregate.Events[0].Data)
	assert.Contains(t, aggregatePayload, `"original_decision":"revise"`)
	assert.Contains(t, aggregatePayload, `"triaged_downgrades":2`)
	assert.Contains(t, aggregatePayload, `"triage_downgraded_ids":["qc-1","qc-2"]`)
}

func TestRecordQCVerdictOmitsTriageFieldsWhenAbsentOrZero(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ing := newIngestorOver(newSwitchableJournal(func() time.Time { return ingestorClock }))

	legacy := qcVerdictInput()
	legacy.TriagedDowngrades = 0
	legacy.TriageDowngradedIDs = []string{}
	require.NoError(t, ing.RecordQCVerdict(ctx, legacy))
	events := pollQCVerdicts(t, ing, nil)
	require.Len(t, events, 1)
	data := decodeData(events[0].Data)
	assert.NotContains(t, data, "original_decision")
	assert.NotContains(t, data, "triaged_downgrades")
	assert.NotContains(t, data, "triage_downgraded_ids")

	zeroSummary := qcVerdictInput()
	zeroSummary.Decision = "pass"
	zeroSummary.Round = 2
	zeroSummary.TriagedDowngrades = 0
	zeroSummary.TriageDowngradedIDs = nil
	require.NoError(t, ing.RecordQCVerdict(ctx, zeroSummary))
	events = pollQCVerdicts(t, ing, map[string]any{"decision": "pass"})
	require.Len(t, events, 1)
	data = decodeData(events[0].Data)
	assert.NotContains(t, data, "original_decision")
	assert.NotContains(t, data, "triaged_downgrades")
	assert.NotContains(t, data, "triage_downgraded_ids")
}
