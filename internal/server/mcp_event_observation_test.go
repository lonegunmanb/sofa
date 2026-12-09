package server

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/mcpjournal"
	"github.com/lonegunmanb/sofa/internal/actor/node"
	"github.com/lonegunmanb/sofa/internal/actor/registry"
	"github.com/lonegunmanb/sofa/internal/actor/run"
	"github.com/lonegunmanb/sofa/internal/mcpserver"
)

// observationBackend is the smallest Backend that can answer the two reads the event projection
// performs, with a switchable failure on the decision read.
type observationBackend struct {
	Backend
	state       *run.GetRunStateResp
	cards       []node.DecisionCard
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
		cards: []node.DecisionCard{{
			CardID:   "card_1",
			RunID:    "run_1",
			NodeAddr: "worker.alpha",
			Kind:     node.DecisionKindRequestDecision,
			Status:   node.DecisionStatusPending,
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
	backend.cards = []node.DecisionCard{{
		CardID:   "card_1",
		RunID:    "run_1",
		NodeAddr: "worker.alpha",
		Kind:     node.DecisionKindRequestDecision,
		Status:   node.DecisionStatusAnswered,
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
				Status:           node.StatusFailed,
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
		Status:       string(node.StatusFailed),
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
