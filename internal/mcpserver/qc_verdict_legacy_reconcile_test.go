package mcpserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/mcpjournal"
)

type legacyVerdictRaceJournal struct {
	*mcpjournal.MemoryJournal
	mu       sync.Mutex
	appends  int
	fireOn   int
	onAppend func() error
	fired    bool
}

func (j *legacyVerdictRaceJournal) Append(ctx context.Context, req *mcpjournal.AppendReq) (*mcpjournal.AppendResp, error) {
	j.mu.Lock()
	j.appends++
	target := j.fireOn
	if target <= 0 {
		target = 1
	}
	var hook func() error
	if !j.fired && j.appends == target && j.onAppend != nil {
		j.fired = true
		hook = j.onAppend
	}
	j.mu.Unlock()
	if hook != nil {
		if err := hook(); err != nil {
			return nil, err
		}
	}
	return j.MemoryJournal.Append(ctx, req)
}

func legacyVerdictEntry(input QCVerdictEventInput, namespace string) mcpjournal.AppendEntry {
	legacy := input
	legacy.Namespace = namespace
	issues := legacy.Issues
	if issues == nil {
		issues = []QCVerdictIssueInput{}
	}
	data := mustJSON(qcVerdictEventData(legacy.RunID, legacy.NodeAddr, legacy, issues))
	baseID := fmt.Sprintf("evt_qcverdict_%s_%s_e%d_r%d", legacy.RunID, legacy.NodeAddr, legacy.Epoch, legacy.Round)
	return mcpjournal.AppendEntry{
		EventID:   baseID,
		Name:      EventQCVerdict,
		Namespace: namespace,
		RunID:     legacy.RunID,
		NodeAddr:  legacy.NodeAddr,
		Timestamp: legacy.Timestamp.UTC(),
		Data:      data,
	}
}

func legacyVerdictBaseID(input QCVerdictEventInput) string {
	return fmt.Sprintf("evt_qcverdict_%s_%s_e%d_r%d", input.RunID, input.NodeAddr, input.Epoch, input.Round)
}

func TestIssue136_LegacyQCVerdictAppendReconcilesRacedBaseEntry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	input := qcVerdictInput()
	input.Namespace = "source-ns"
	baseID := legacyVerdictBaseID(input)
	memory := mcpjournal.NewMemoryJournal()
	memory.SetClock(func() time.Time { return ingestorClock })
	journal := &legacyVerdictRaceJournal{
		MemoryJournal: memory,
		onAppend: func() error {
			entry := legacyVerdictEntry(input, "cached-ns")
			_, err := memory.Append(ctx, &mcpjournal.AppendReq{Entries: []mcpjournal.AppendEntry{entry}})
			return err
		},
	}

	ing := newIngestorOver(journal)
	require.NoError(t, ing.RecordQCVerdict(ctx, input))

	events := pollQCVerdicts(t, ing, nil)
	require.Len(t, events, 1, "semantic replay of raced legacy base entry must not publish a second event")
	assert.Equal(t, baseID, events[0].EventID)
	assert.Equal(t, 1, journal.appends, "reconciled raced base entry must not append a content-suffixed duplicate")
}

func TestIssue136_LegacyQCVerdictAppendReconcilesRacedSuffixEntry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	input := qcVerdictInput()
	input.Namespace = "source-ns"
	baseID := legacyVerdictBaseID(input)
	other := input
	other.Summary = "older distinct legacy observation"
	other.BlockerCount = 0
	other.Issues = []QCVerdictIssueInput{}
	otherEntry := legacyVerdictEntry(other, "cached-ns")
	candidateEntry := legacyVerdictEntry(input, "cached-ns")
	suffixSum := sha256.Sum256(candidateEntry.Data)
	candidateEntry.EventID = baseID + "_" + hex.EncodeToString(suffixSum[:8])

	memory := mcpjournal.NewMemoryJournal()
	memory.SetClock(func() time.Time { return ingestorClock })
	journal := &legacyVerdictRaceJournal{
		MemoryJournal: memory,
		onAppend: func() error {
			_, err := memory.Append(ctx, &mcpjournal.AppendReq{Entries: []mcpjournal.AppendEntry{otherEntry, candidateEntry}})
			return err
		},
	}

	ing := newIngestorOver(journal)
	require.NoError(t, ing.RecordQCVerdict(ctx, input))

	events := pollQCVerdicts(t, ing, nil)
	require.Len(t, events, 2, "base and legacy suffix entries inserted after the lookup must absorb the observation")
	assert.Equal(t, baseID, events[0].EventID)
	assert.Equal(t, candidateEntry.EventID, events[1].EventID)
	assert.Equal(t, 1, journal.appends, "existing legacy suffix must be reconciled without allocating a new suffix")
}

func TestIssue136_LegacyQCVerdictDoesNotReconcileAgainstProducerDerivedEntry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ing := newIngestorOver(newSwitchableJournal(func() time.Time { return ingestorClock }))

	producer := qcVerdictInput()
	producer.Decision = "pass"
	producer.Summary = "clean round-1 pass"
	producer.BlockerCount = 0
	producer.Issues = []QCVerdictIssueInput{}
	producer.VerdictID = "producer-attempt-1"
	require.NoError(t, ing.RecordQCVerdict(ctx, producer))

	legacy := producer
	legacy.VerdictID = ""
	require.NoError(t, ing.RecordQCVerdict(ctx, legacy))

	events := pollQCVerdicts(t, ing, nil)
	require.Len(t, events, 2, "producer-derived entry must not absorb an independent legacy observation")
	baseID := legacyVerdictBaseID(producer)
	assert.Equal(t, baseID, events[1].EventID)
	assert.NotEqual(t, baseID, events[0].EventID)
	assert.Len(t, events[0].EventID, len(baseID)+1+32)
}

func TestIssue136_LegacyQCVerdictReplayRaceAfterFinalScanDeduplicatesSuffix(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	input := qcVerdictInput()
	baseID := legacyVerdictBaseID(input)

	other := input
	other.Summary = "older distinct legacy observation"
	other.BlockerCount = 0
	other.Issues = []QCVerdictIssueInput{}
	otherEntry := legacyVerdictEntry(other, "team")
	require.Equal(t, baseID, legacyVerdictBaseID(other))
	otherEntry.EventID = baseID

	legacySuffix := legacyVerdictEntry(input, "team")
	suffixSum := sha256.Sum256(legacySuffix.Data)
	legacySuffix.EventID = baseID + "_" + hex.EncodeToString(suffixSum[:8])

	memory := mcpjournal.NewMemoryJournal()
	memory.SetClock(func() time.Time { return ingestorClock })
	_, err := memory.Append(ctx, &mcpjournal.AppendReq{Entries: []mcpjournal.AppendEntry{otherEntry}})
	require.NoError(t, err)

	journal := &legacyVerdictRaceJournal{
		MemoryJournal: memory,
		// Append #1 is the base identity attempt; the hook fires on Append #2, after the ingestor's
		// final legacy rescan has already completed but before its suffix append commits.
		fireOn: 2,
		onAppend: func() error {
			_, appendErr := memory.Append(ctx, &mcpjournal.AppendReq{Entries: []mcpjournal.AppendEntry{legacySuffix}})
			return appendErr
		},
	}

	ing := newIngestorOver(journal)
	require.NoError(t, ing.ObserveRun(ctx, RunObservation{RunID: input.RunID, Namespace: "team"}))
	require.NoError(t, ing.RecordQCVerdict(ctx, input))

	events := pollQCVerdicts(t, ing, nil)
	require.Len(t, events, 2, "namespace-compatible suffix identity must deduplicate the raced legacy write instead of appending a third record")
	assert.Equal(t, baseID, events[0].EventID)
	assert.Equal(t, legacySuffix.EventID, events[1].EventID)
	assert.Equal(t, 2, journal.appends)
	for _, entry := range events {
		data := decodeData(entry.Data)
		assert.Equal(t, "team", asString(data["namespace"]), "resolved namespace must be projected into the consumer payload")
	}
}
