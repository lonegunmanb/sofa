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
	input.QCCircuitBroken = true
	input.ConsecutivePedanticRounds = 2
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
	assert.Equal(t, true, data["qc_circuit_broken"])
	assert.Equal(t, float64(2), data["consecutive_pedantic_rounds"])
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
	assert.Contains(t, aggregatePayload, `"qc_circuit_broken":true`)
	assert.Contains(t, aggregatePayload, `"consecutive_pedantic_rounds":2`)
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
	assert.NotContains(t, data, "qc_circuit_broken")
	assert.NotContains(t, data, "consecutive_pedantic_rounds")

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
	assert.NotContains(t, data, "qc_circuit_broken")
	assert.NotContains(t, data, "consecutive_pedantic_rounds")
}

func TestIssue136_QCVerdictSameEpochRoundDistinctAttemptsBothJournaled(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ing := newIngestorOver(newSwitchableJournal(func() time.Time { return ingestorClock }))

	clean := qcVerdictInput()
	clean.Decision = "pass"
	clean.Summary = "clean round-1 pass"
	clean.BlockerCount = 0
	clean.NitCount = 1
	clean.Issues = []QCVerdictIssueInput{
		{ID: "qc-1", Criterion: "style", Code: "NIT", Severity: "suggestion", Message: "cosmetic"},
	}
	require.NoError(t, ing.RecordQCVerdict(ctx, clean))
	require.NoError(t, ing.RecordQCVerdict(ctx, clean), "identical redelivery must still dedup")

	tripped := qcVerdictInput()
	tripped.Decision = "pass"
	tripped.Summary = "circuit breaker tripped on replacement attempt"
	tripped.OriginalDecision = "revise"
	tripped.TriagedDowngrades = 2
	tripped.TriageDowngradedIDs = []string{"qc-1", "qc-2"}
	tripped.BlockerCount = 0
	tripped.NitCount = 2
	tripped.QCCircuitBroken = true
	tripped.ConsecutivePedanticRounds = 1
	require.NoError(t, ing.RecordQCVerdict(ctx, tripped), "distinct same-epoch round verdict must not collapse onto the clean pass")
	require.NoError(t, ing.RecordQCVerdict(ctx, tripped), "identical breaker redelivery must still dedup")

	events := pollQCVerdicts(t, ing, nil)
	require.Len(t, events, 2)
	const baseID = "evt_qcverdict_run-qc_worker.verify_e2_r1"
	assert.Equal(t, baseID, events[0].EventID)
	assert.NotEqual(t, baseID, events[1].EventID)
	assert.Equal(t, baseID+"_", events[1].EventID[:len(baseID)+1])

	cleanData := decodeData(events[0].Data)
	assert.Equal(t, "clean round-1 pass", asString(cleanData["summary"]))
	assert.NotContains(t, cleanData, "qc_circuit_broken")

	breakerData := decodeData(events[1].Data)
	assert.Equal(t, "circuit breaker tripped on replacement attempt", asString(breakerData["summary"]))
	assert.Equal(t, true, breakerData["qc_circuit_broken"])
	assert.Equal(t, float64(1), breakerData["consecutive_pedantic_rounds"])
	assert.Equal(t, "revise", asString(breakerData["original_decision"]))
	assert.Equal(t, float64(2), breakerData["triaged_downgrades"])

	passes := pollQCVerdicts(t, ing, map[string]any{"decision": "pass"})
	require.Len(t, passes, 2)
}
