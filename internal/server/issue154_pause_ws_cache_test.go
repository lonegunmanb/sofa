package server

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/stretchr/testify/require"
)

// issue154RecordingCache observes InvalidateRun calls while preserving real cache eviction.
type issue154RecordingCache struct {
	*CachingBackend
	mu          sync.Mutex
	invalidated []string
}

func (c *issue154RecordingCache) InvalidateRun(runID string) {
	c.mu.Lock()
	c.invalidated = append(c.invalidated, runID)
	c.mu.Unlock()
	c.CachingBackend.InvalidateRun(runID)
}

func (c *issue154RecordingCache) invalidatedRuns() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.invalidated...)
}

// TestIssue154_PausedRunEventInvalidatesCacheAndBroadcastsWS reproduces the control-plane half of
// Issue #154: once RunActor settles PAUSING -> PAUSED it publishes a run projection on
// sofa.run.events. The server must evict the cached PAUSING run detail returned by GetRunState
// and fan the PAUSED frame out to WebSocket subscribers; list freshness on GET /api/v1/runs comes
// separately from RunActor's OperatorActor index upsert.
func TestIssue154_PausedRunEventInvalidatesCacheAndBroadcastsWS(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fixed := time.Date(2026, 12, 22, 4, 0, 0, 0, time.UTC)
	hub := NewWSHub(defaultWSClientBuffer)
	t.Cleanup(hub.Close)
	_, ch, ok := hub.subscribe("run-1", map[string]struct{}{run.DefaultRunEventsTopic: {}}, nil)
	require.True(t, ok)

	inner := &nibTestStateBackend{runStates: map[string]*run.GetRunStateResp{
		"run-1": {RunID: "run-1", Namespace: "default", Status: run.RunStatusPausing},
	}}
	cache := &issue154RecordingCache{CachingBackend: NewCachingBackend(inner, StateCacheOptions{
		ActiveTTL: time.Hour,
		Clock:     func() time.Time { return fixed },
	})}
	srv := &Server{cfg: Config{Backend: cache}, hub: hub}

	cached, err := srv.cfg.Backend.GetRunState(ctx, "run-1")
	require.NoError(t, err)
	require.Equal(t, run.RunStatusPausing, cached.Status)

	inner.mu.Lock()
	inner.runStates["run-1"].Status = run.RunStatusPaused
	inner.getStateCalls = 0
	inner.mu.Unlock()

	payload, err := json.Marshal(map[string]any{
		"run_id":     "run-1",
		"namespace":  "default",
		"status":     run.RunStatusPaused,
		"updated_at": fixed,
	})
	require.NoError(t, err)
	require.NoError(t, srv.HandlePubSubEvent(ctx, run.DefaultRunEventsTopic, payload))

	require.Contains(t, cache.invalidatedRuns(), "run-1")

	refetched, err := srv.cfg.Backend.GetRunState(ctx, "run-1")
	require.NoError(t, err)
	require.Equal(t, run.RunStatusPaused, refetched.Status,
		"cached PAUSING projection must be evicted on the PAUSED run event")
	inner.mu.Lock()
	require.Equal(t, 1, inner.getStateCalls, "refetch must reach the backend after invalidation")
	inner.mu.Unlock()

	select {
	case raw := <-ch:
		var frame WSEvent
		require.NoError(t, json.Unmarshal(raw, &frame))
		require.Equal(t, run.DefaultRunEventsTopic, frame.Topic)
		require.Equal(t, "run_status:PAUSED", frame.Type)
		require.Equal(t, "run-1", frame.RunID)
		var body runStateEventPayload
		require.NoError(t, json.Unmarshal(frame.Payload, &body))
		require.Equal(t, "run-1", body.RunID)
		require.Equal(t, run.RunStatusPaused, body.Status)
	case <-time.After(2 * time.Second):
		t.Fatal("expected PAUSED run_status frame on sofa.run.events")
	}
}

type runStateEventPayload struct {
	RunID  string        `json:"run_id"`
	Status run.RunStatus `json:"status"`
}
