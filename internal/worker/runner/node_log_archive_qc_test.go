package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/worker/executor"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSlice215cArchiveNilStoreRetainsNoRecords(t *testing.T) {
	sink := newNodeLogArchiveSink(nil, nil, "proc-qc", "r", "worker.a", 1)
	text := strings.Repeat("x", 1024)
	ctx := context.Background()
	for i := 0; i < 40000; i++ {
		payload := []byte(fmt.Sprintf(`{"event_id":"reason-%d","kind":"assistant_reasoning_delta","text":"%s"}`, i, text))
		err := sink.Emit(ctx, executor.Event{
			Type:      "harness.assistant_reasoning_delta",
			Payload:   payload,
			CreatedAt: time.Now().UTC(),
		})
		require.NoError(t, err)
	}
	assert.Empty(t, sink.records, "nil-store archive sink must not retain events in memory")
	assert.Zero(t, sink.primaryBytes)
	assert.Zero(t, sink.reasoningBytes)
	assert.Zero(t, sink.suppressed)
	require.NoError(t, sink.Finalize(ctx))
}

func TestReviseTriageResultArchiveUsesStructuralMetadataBudget(t *testing.T) {
	t.Parallel()
	store, err := blob.NewLocalStore(t.TempDir())
	require.NoError(t, err)
	sink := newNodeLogArchiveSink(store, nil, "proc-qc", "run-207", "worker.a", 1)
	sink.primaryBytes = nodeLogPrimaryBudgetBytes
	payload, err := json.Marshal(nodeLogArchivePayload{
		EventID:     "triage-result-1",
		Kind:        ReviseTriageResultKind,
		Text:        `{"round":2,"evaluated_count":2,"downgraded_count":0,"upheld_count":2,"all_pedantic":false,"duration_ms":1,"decisions":[]}`,
		SessionRole: reviseTriageAuditActor,
		Round:       2,
	})
	require.NoError(t, err)

	err = sink.Emit(context.Background(), executor.Event{
		Type:      ReviseTriageResultKind,
		Payload:   payload,
		CreatedAt: time.Now().UTC(),
	})
	require.NoError(t, err)
	require.Len(t, sink.records, 1)
	assert.Equal(t, ReviseTriageResultKind, sink.records[0].Kind)
	assert.Equal(t, nodeLogPrimaryBudgetBytes, sink.primaryBytes)
	assert.Greater(t, sink.metadataBytes, 0)
	assert.Zero(t, sink.suppressed)
}
