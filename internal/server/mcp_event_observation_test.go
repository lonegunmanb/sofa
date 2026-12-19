package server

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/mcpjournal"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/mcpserver"
	"github.com/lonegunmanb/sofa/nib/actor/registry"
)

// observationBackend is the smallest Backend that can answer the two reads the event projection
// performs, with a switchable failure on the decision read.
type observationBackend struct {
	Backend
	state       *run.GetRunStateResp
	cards       []run.DecisionCard
	decisionErr error
}

func (b *observationBackend) GetRunState(ctx context.Context, runID string) (*run.GetRunStateResp, error) {
	if b.state == nil {
		return nil, run.ErrRunNotFound
	}
	return b.state, nil
}

func (b *observationBackend) ListDecisions(ctx context.Context, runID string, req *run.ListDecisionsReq) (*run.ListDecisionsResp, error) {
	if b.decisionErr != nil {
		return nil, b.decisionErr
	}
	return &run.ListDecisionsResp{RunID: runID, Decisions: b.cards}, nil
}

// TestRunObservationKeepsPendingCardsAcrossDecisionReadFailure covers QC-005: a transient
// ListDecisions failure must never be projected as "this run has no cards". If it were, the pending
// card this process already knew about would be forgotten and its later answer would emit nothing.
func TestRunObservationKeepsPendingCardsAcrossDecisionReadFailure(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	journal := mcpjournal.NewMemoryJournal()
	journal.SetClock(func() time.Time { return now })
	ingestor := mcpserver.NewEventIngestor(mcpserver.EventIngestorOptions{
		Journal: journal,
		Now:     func() time.Time { return now },
	})

	backend := &observationBackend{
		state: &run.GetRunStateResp{RunID: "run_1", Namespace: "ns", Status: run.RunStatusRunning},
		cards: []run.DecisionCard{{
			CardID:   "card_1",
			RunID:    "run_1",
			NodeAddr: "worker.alpha",
			Kind:     run.DecisionKindRequestDecision,
			Status:   run.DecisionStatusPending,
		}},
	}
	srv := &Server{cfg: Config{Backend: backend}, mcpEvents: ingestor}
	payload := []byte(`{"run_id":"run_1"}`)

	pending, err := srv.runObservation(ctx, payload)
	require.NoError(t, err)
	require.Len(t, pending.Decisions, 1)
	require.NoError(t, ingestor.ObserveRun(ctx, pending))

	// A failed decision read is an error, not an empty page.
	backend.decisionErr = errors.New("dapr: transient timeout")
	_, err = srv.runObservation(ctx, payload)
	require.ErrorIs(t, err, errRunObservationUnavailable)
	backend.decisionErr = nil

	// The card is answered later. The resolution is only observable if the pending baseline survived.
	backend.cards = []run.DecisionCard{{
		CardID:   "card_1",
		RunID:    "run_1",
		NodeAddr: "worker.alpha",
		Kind:     run.DecisionKindRequestDecision,
		Status:   run.DecisionStatusAnswered,
	}}
	resolved, err := srv.runObservation(ctx, payload)
	require.NoError(t, err)
	require.NoError(t, ingestor.ObserveRun(ctx, resolved))

	bootstrap, err := ingestor.Poll(ctx, mcpserver.PollRequest{Name: mcpserver.EventDecisionResolved})
	require.NoError(t, err)
	parts, err := mcpjournal.DecodeCursor(bootstrap.Cursor)
	require.NoError(t, err)
	fromStart := mcpjournal.EncodeCursor(parts.Epoch, 0)
	page, err := ingestor.Poll(ctx, mcpserver.PollRequest{
		Name:   mcpserver.EventDecisionResolved,
		Cursor: &fromStart,
	})
	require.NoError(t, err)
	require.Len(t, page.Events, 1, "the answered card must produce exactly one resolution event")
	assert.Equal(t, "evt_decres_run_1_card_1_answered", page.Events[0].EventID)
}

// TestRunObservationProjectsNodeTransitionFields covers Issue #23: the node projection must carry
// the kind, work branch and error message so sofa.node.state_changed is actionable, while the
// decision card's question/context/widget text stays out of the projection entirely.
func TestRunObservationProjectsNodeTransitionFields(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	backend := &observationBackend{
		state: &run.GetRunStateResp{
			RunID:     "run_1",
			Namespace: "ns",
			Status:    run.RunStatusRunning,
			Nodes: []run.NodeRunSummary{{
				Address:          "worker.alpha",
				CanonicalAddress: "worker.alpha",
				Kind:             "worker",
				Status:           run.StatusFailed,
				CurrentEpoch:     2,
				WorkBranch:       "sofa/work/worker.alpha",
				ErrorMessage:     "qc rejected",
			}},
		},
	}
	srv := &Server{cfg: Config{Backend: backend}}

	obs, err := srv.runObservation(ctx, []byte(`{"run_id":"run_1"}`))
	require.NoError(t, err)
	require.Len(t, obs.Nodes, 1)
	assert.Equal(t, mcpserver.NodeObservation{
		NodeAddr:     "worker.alpha",
		Status:       string(run.StatusFailed),
		Epoch:        2,
		ReworkCount:  1,
		NodeKind:     "worker",
		WorkBranch:   "sofa/work/worker.alpha",
		ErrorMessage: "qc rejected",
	}, obs.Nodes[0], "the node projection must carry the transition payload fields")
}

// TestObserveForEventsProjectsWorkerLifecycleEvent proves the Dapr sofa.worker.events topic is
// bridged into the SEP-3415 journal, and that an unknown kind is a no-op instead of a failure: the
// journal is an observability sidecar, never a control-plane dependency.
func TestObserveForEventsProjectsWorkerLifecycleEvent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	journal := mcpjournal.NewMemoryJournal()
	journal.SetClock(func() time.Time { return now })
	ingestor := mcpserver.NewEventIngestor(mcpserver.EventIngestorOptions{
		Journal: journal,
		Now:     func() time.Time { return now },
	})
	srv := &Server{cfg: Config{}, mcpEvents: ingestor}

	raw := []byte(`{"event_id":"evt_wdrain_w1_7","seq":7,"kind":"drained","process_id":"w1",` +
		`"hostname":"w1-host","timestamp":"2026-12-06T12:00:00Z","active_slots":0,"max_concurrency":16,` +
		`"taints":["maint"],"tainted":true,"reason":"tainted_while_idle"}`)
	srv.observeForEvents(ctx, registry.DefaultWorkerEventsTopic, raw)

	res := pollWorkerEvents(t, ingestor, mcpserver.EventWorkerDrained)
	require.Len(t, res.Events, 1, "the worker topic must reach the journal")
	assert.Equal(t, "evt_wdrain_w1_7", res.Events[0].EventID)
	assert.Contains(t, string(res.Events[0].Data), `"reason":"tainted_while_idle"`)

	srv.observeForEvents(ctx, registry.DefaultWorkerEventsTopic, []byte(`{"kind":"who_knows","process_id":"w1","seq":8}`))
	assert.Equal(t, 1, ingestor.MirrorSize(), "an unknown kind must never append a journal entry")
}

// pollWorkerEvents replays every retained occurrence of one worker lifecycle event.
func pollWorkerEvents(t *testing.T, ingestor *mcpserver.EventIngestor, name string) *mcpserver.PollResult {
	t.Helper()
	ctx := context.Background()
	boot, err := ingestor.Poll(ctx, mcpserver.PollRequest{Name: name, MaxEvents: 50})
	require.NoError(t, err)
	parts, err := mcpjournal.DecodeCursor(boot.Cursor)
	require.NoError(t, err)
	cursor := mcpjournal.EncodeCursor(parts.Epoch, 0)
	res, err := ingestor.Poll(ctx, mcpserver.PollRequest{Name: name, Cursor: &cursor, MaxEvents: 50})
	require.NoError(t, err)
	return res
}

type blockingRunObservationBackend struct {
	Backend
	mu           sync.Mutex
	state        *run.GetRunStateResp
	getEntered   chan struct{}
	releaseGet   chan struct{}
	invalidated  atomic.Int32
	enterOnce    sync.Once
}

func (b *blockingRunObservationBackend) InvalidateRun(_ string) {
	b.invalidated.Add(1)
}

func (b *blockingRunObservationBackend) GetRunState(ctx context.Context, _ string) (*run.GetRunStateResp, error) {
	b.enterOnce.Do(func() { close(b.getEntered) })
	select {
	case <-b.releaseGet:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.state, nil
}

func (b *blockingRunObservationBackend) ListDecisions(_ context.Context, runID string, _ *run.ListDecisionsReq) (*run.ListDecisionsResp, error) {
	return &run.ListDecisionsResp{RunID: runID}, nil
}

// TestHandlePubSubEventRunEventsDoesNotBlockOnGetRunState is the Issue #119 regression test:
// HandlePubSubEvent on sofa.run.events must invalidate the cache synchronously and return
// immediately without blocking on Backend.GetRunState, preventing Dapr non-reentrant RunActor
// turn-lock deadlocks when RunActor publishes node/run events.
func TestHandlePubSubEventRunEventsDoesNotBlockOnGetRunState(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 12, 19, 8, 23, 34, 0, time.UTC)
	journal := mcpjournal.NewMemoryJournal()
	journal.SetClock(func() time.Time { return now })
	ingestor := mcpserver.NewEventIngestor(mcpserver.EventIngestorOptions{
		Journal: journal,
		Now:     func() time.Time { return now },
	})
	backend := &blockingRunObservationBackend{
		state: &run.GetRunStateResp{
			RunID:     "run-119",
			Namespace: "default",
			Status:    run.RunStatusRunning,
		},
		getEntered: make(chan struct{}),
		releaseGet: make(chan struct{}),
	}
	srv := &Server{
		cfg:       Config{Backend: backend},
		hub:       NewWSHub(16),
		mcpEvents: ingestor,
	}
	t.Cleanup(func() {
		require.NoError(t, srv.Stop(context.Background()))
	})

	done := make(chan error, 1)
	go func() {
		done <- srv.HandlePubSubEvent(ctx, run.DefaultRunEventsTopic, []byte(`{"run_id":"run-119","kind":"node_status","status":"SUCCEEDED"}`))
	}()

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(500 * time.Millisecond):
		close(backend.releaseGet)
		t.Fatal("HandlePubSubEvent blocked on Backend.GetRunState — would deadlock RunActor")
	}

	assert.Equal(t, int32(1), backend.invalidated.Load(), "run cache must still be invalidated synchronously")

	// The async observer should enter GetRunState in the background.
	select {
	case <-backend.getEntered:
	case <-time.After(2 * time.Second):
		close(backend.releaseGet)
		t.Fatal("async run observer never started GetRunState")
	}

	// Stopping the server while GetRunState is still blocked must cancel and drain cleanly.
	stopDone := make(chan error, 1)
	go func() {
		stopDone <- srv.Stop(context.Background())
	}()
	select {
	case err := <-stopDone:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		close(backend.releaseGet)
		t.Fatal("Server.Stop blocked waiting for async run observer")
	}
}
