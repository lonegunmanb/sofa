package worker

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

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
	require.NoError(t, sink.finalize(ctx))
}
