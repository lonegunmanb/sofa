package server

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/mcpjournal"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/mcpserver"
)

// deleteTransitionBackend serves a cached DELETING projection until it is invalidated, at which
// point it exposes the fresher DELETED state — exactly what a 2s TTL cache does while an async
// deletion completes.
type deleteTransitionBackend struct {
	Backend
	mu          sync.Mutex
	cached      run.RunStatus
	fresh       run.RunStatus
	invalidated bool
}

func (b *deleteTransitionBackend) GetRunState(_ context.Context, runID string) (*run.GetRunStateResp, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	status := b.cached
	if b.invalidated {
		status = b.fresh
	}
	return &run.GetRunStateResp{RunID: runID, Namespace: "default", Status: status}, nil
}

func (b *deleteTransitionBackend) ListDecisions(context.Context, string, *run.ListDecisionsReq) (*run.ListDecisionsResp, error) {
	return &run.ListDecisionsResp{}, nil
}

func (b *deleteTransitionBackend) InvalidateRun(string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.invalidated = true
}

// TestRunObservationIngestsDeletedTransition pins the DELETING → DELETED observation path: the raw
// frame's status must invalidate the stale run cache before the read, and the ingested transition
// must reach the SEP-3415 journal as `sofa.run.state_changed`.
func TestRunObservationIngestsDeletedTransition(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	journal := mcpjournal.NewMemoryJournal()
	journal.SetClock(func() time.Time { return now })
	ingestor := mcpserver.NewEventIngestor(mcpserver.EventIngestorOptions{
		Journal: journal,
		Now:     func() time.Time { return now },
	})

	backend := &deleteTransitionBackend{
		cached: run.RunStatusRunning,
		fresh:  run.RunStatusRunning,
	}
	srv := &Server{cfg: Config{Backend: backend}, mcpEvents: ingestor}

	baseline, err := srv.runObservation(ctx, []byte(`{"run_id":"run_delete_1"}`))
	require.NoError(t, err)
	require.Equal(t, string(run.RunStatusRunning), baseline.Status)
	require.NoError(t, ingestor.ObserveRun(ctx, baseline))

	// The deletion progressed: the actor published DELETED but the cache still answers DELETING.
	backend.mu.Lock()
	backend.cached = run.RunStatusDeleting
	backend.fresh = run.RunStatusDeleted
	backend.invalidated = false
	backend.mu.Unlock()

	obs, err := srv.runObservation(ctx, []byte(`{"run_id":"run_delete_1","status":"DELETED"}`))
	require.NoError(t, err)
	assert.Equal(t, string(run.RunStatusDeleted), obs.Status,
		"a delete transition frame must invalidate the stale run cache before reading state")
	require.NoError(t, ingestor.ObserveRun(ctx, obs))

	bootstrap, err := ingestor.Poll(ctx, mcpserver.PollRequest{Name: mcpserver.EventRunStateChanged})
	require.NoError(t, err)
	parts, err := mcpjournal.DecodeCursor(bootstrap.Cursor)
	require.NoError(t, err)
	fromStart := mcpjournal.EncodeCursor(parts.Epoch, 0)
	page, err := ingestor.Poll(ctx, mcpserver.PollRequest{
		Name:   mcpserver.EventRunStateChanged,
		Cursor: &fromStart,
	})
	require.NoError(t, err)
	require.Len(t, page.Events, 1)
	var payload map[string]any
	require.NoError(t, json.Unmarshal(page.Events[0].Data, &payload))
	assert.Equal(t, string(run.RunStatusDeleted), payload["status"])
	assert.Equal(t, string(run.RunStatusRunning), payload["prev_status"])
}
