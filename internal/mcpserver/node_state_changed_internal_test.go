package mcpserver

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/mcpjournal"
)

// nodeStateObservation builds one RunObservation with a single node so a test can drive exactly one
// node status transition at a time.
func nodeStateObservation(runID, nodeAddr, status string, epoch uint64) RunObservation {
	return RunObservation{
		RunID:     runID,
		Namespace: "ns",
		Status:    "RUNNING",
		PlanSHA:   "sha",
		Nodes: []NodeObservation{{
			NodeAddr: nodeAddr,
			Status:   status,
			Epoch:    epoch,
		}},
	}
}

// nodeStateEvents replays every retained sofa.node.state_changed occurrence in ledger order. A nil
// cursor means "start at the tail", so the helper bootstraps first and replays from sequence 0.
func nodeStateEvents(t *testing.T, ing *EventIngestor) []EventOccurrence {
	t.Helper()
	_, parts := tailCursor(t, ing)
	cursor := cursorAt(parts.Epoch, 0)
	result, err := ing.Poll(context.Background(), PollRequest{
		Name:      EventNodeStateChanged,
		Cursor:    &cursor,
		MaxEvents: mcpjournal.MaxPollEvents,
	})
	require.NoError(t, err)
	return result.Events
}

// TestNodeStateChangedEmitsEveryStatusTransition drives the ingestor through every node status the
// control plane can report and asserts one event per transition with a stable, ordered id.
func TestNodeStateChangedEmitsEveryStatusTransition(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ing := newIngestorOver(newSwitchableJournal(func() time.Time { return ingestorClock }))

	require.NoError(t, ing.ObserveRun(ctx, nodeStateObservation("run_s", "worker.alpha", "RUNNING", 1)))
	assert.Empty(t, nodeStateEvents(t, ing), "the first observation seeds the baseline and must not replay it")

	statuses := []string{
		"PENDING", "QUEUED_SLOT", "RUNNING", "WAITING_HUMAN", "PAUSED",
		"SUCCEEDED", "FAILED", "FALLBACK_TRIGGERED", "ARMED",
	}
	prev := "RUNNING"
	for _, status := range statuses {
		require.NoError(t, ing.ObserveRun(ctx, nodeStateObservation("run_s", "worker.alpha", status, 1)))
		events := nodeStateEvents(t, ing)
		latest := events[len(events)-1]
		payload := decodeData(latest.Data)
		assert.Equal(t, prev, payload["prev_status"], "prev_status must be the status the caller last observed")
		assert.Equal(t, status, payload["status"])
		prev = status
	}

	events := nodeStateEvents(t, ing)
	require.Len(t, events, len(statuses), "one event per observed transition")
	for index, event := range events {
		assert.Equal(t, EventNodeStateChanged, event.Name)
		assert.Equal(t, []string{
			"run_s", "worker.alpha", statuses[index],
		}, []string{
			asString(decodeData(event.Data)["run_id"]),
			asString(decodeData(event.Data)["node_addr"]),
			asString(decodeData(event.Data)["status"]),
		})
		assert.Equal(t,
			"evt_node_run_s_worker.alpha_"+statuses[index]+"_1",
			event.EventID,
			"the ordinal counts occurrences of that status, so each appears once here")
	}
}

// TestNodeStateChangedBaselineAndNewNodeAppearance pins the two seeding rules: the first observation
// is silent, and a node that only appears later is a transition whose prev_status is empty.
func TestNodeStateChangedBaselineAndNewNodeAppearance(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ing := newIngestorOver(newSwitchableJournal(func() time.Time { return ingestorClock }))

	baseline := nodeStateObservation("run_b", "worker.alpha", "RUNNING", 1)
	require.NoError(t, ing.ObserveRun(ctx, baseline))
	require.Empty(t, nodeStateEvents(t, ing))

	grown := baseline
	grown.Nodes = append(grown.Nodes, NodeObservation{NodeAddr: "worker.beta", Status: "PENDING", Epoch: 1})
	require.NoError(t, ing.ObserveRun(ctx, grown))

	events := nodeStateEvents(t, ing)
	require.Len(t, events, 1, "a post-baseline node birth is one transition")
	payload := decodeData(events[0].Data)
	assert.Equal(t, "worker.beta", payload["node_addr"])
	assert.Equal(t, "", payload["prev_status"], "a new node has no previous status")
	assert.Equal(t, "PENDING", payload["status"])
	assert.Equal(t, "evt_node_run_b_worker.beta_PENDING_1", events[0].EventID)

	require.NoError(t, ing.ObserveRun(ctx, grown), "an unchanged snapshot emits nothing")
	assert.Len(t, nodeStateEvents(t, ing), 1)
}

// TestNodeStateChangedPayloadAndEpochOnlyChange asserts the exact payload contract and that an
// epoch bump alone belongs to sofa.node.attention_needed, not to a status transition.
func TestNodeStateChangedPayloadAndEpochOnlyChange(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ing := newIngestorOver(newSwitchableJournal(func() time.Time { return ingestorClock }))

	base := nodeStateObservation("run_p", "worker.alpha", "RUNNING", 1)
	require.NoError(t, ing.ObserveRun(ctx, base))
	require.Empty(t, nodeStateEvents(t, ing))

	reworked := nodeStateObservation("run_p", "worker.alpha", "RUNNING", 2)
	require.NoError(t, ing.ObserveRun(ctx, reworked))
	assert.Empty(t, nodeStateEvents(t, ing), "an epoch-only change is attention, not a status transition")

	failed := nodeStateObservation("run_p", "worker.alpha", "FAILED", 3)
	failed.Nodes[0].NodeKind = "worker"
	failed.Nodes[0].WorkBranch = "sofa/work/worker.alpha"
	failed.Nodes[0].ErrorMessage = "qc rejected"
	require.NoError(t, ing.ObserveRun(ctx, failed))

	events := nodeStateEvents(t, ing)
	require.Len(t, events, 1)
	payload := decodeData(events[0].Data)
	assert.Equal(t, map[string]any{
		"run_id":        "run_p",
		"namespace":     "ns",
		"node_addr":     "worker.alpha",
		"node_kind":     "worker",
		"prev_status":   "RUNNING",
		"status":        "FAILED",
		"epoch":         float64(3),
		"work_branch":   "sofa/work/worker.alpha",
		"error_message": "qc rejected",
	}, payload, "the payload carries exactly the documented projection")

	raw := string(events[0].Data)
	for _, forbidden := range []string{"question", "context", "widget", "priority"} {
		assert.NotContains(t, raw, forbidden, "a node state payload must never leak card data")
	}
}

// TestNodeStateChangedIdentitySurvivesRestartAndFailedAppend pins the ordinal: a failed append must
// be replayed with the same id, and a restarted process must continue above the durable maximum.
func TestNodeStateChangedIdentitySurvivesRestartAndFailedAppend(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	journal := newSwitchableJournal(func() time.Time { return ingestorClock })
	first := newIngestorOver(journal)

	require.NoError(t, first.ObserveRun(ctx, nodeStateObservation("run_i", "worker.alpha", "RUNNING", 1)))
	require.NoError(t, first.ObserveRun(ctx, nodeStateObservation("run_i", "worker.alpha", "WAITING_HUMAN", 1)))
	require.Equal(t, []string{"evt_node_run_i_worker.alpha_WAITING_HUMAN_1"}, nodeStateEventIDs(t, first))

	journal.setFailNext(true)
	require.Error(t, first.ObserveRun(ctx, nodeStateObservation("run_i", "worker.alpha", "RUNNING", 1)),
		"a failed append must surface so the caller can retry")
	require.NoError(t, first.ObserveRun(ctx, nodeStateObservation("run_i", "worker.alpha", "RUNNING", 1)))
	assert.Equal(t, []string{
		"evt_node_run_i_worker.alpha_WAITING_HUMAN_1",
		"evt_node_run_i_worker.alpha_RUNNING_1",
	}, nodeStateEventIDs(t, first), "a retried append must reuse the same transition, not duplicate it")

	restarted := newIngestorOver(journal)
	require.NoError(t, restarted.ObserveRun(ctx, nodeStateObservation("run_i", "worker.alpha", "RUNNING", 1)))
	require.NoError(t, restarted.ObserveRun(ctx, nodeStateObservation("run_i", "worker.alpha", "SUCCEEDED", 1)))
	assert.Equal(t, []string{
		"evt_node_run_i_worker.alpha_WAITING_HUMAN_1",
		"evt_node_run_i_worker.alpha_RUNNING_1",
		"evt_node_run_i_worker.alpha_SUCCEEDED_1",
	}, nodeStateEventIDs(t, restarted), "a restart must continue the durable ordinal")
}

// TestNodeStateChangedFilters covers the server-side filters: fine-grained name, node_addr,
// target_states, and the sofa.control.event umbrella event_names selection.
func TestNodeStateChangedFilters(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ing := newIngestorOver(newSwitchableJournal(func() time.Time { return ingestorClock }))

	multi := RunObservation{
		RunID:     "run_f",
		Namespace: "ns",
		Status:    "RUNNING",
		Nodes: []NodeObservation{
			{NodeAddr: "worker.alpha", Status: "PENDING", Epoch: 1},
			{NodeAddr: "worker.beta", Status: "PENDING", Epoch: 1},
		},
	}
	require.NoError(t, ing.ObserveRun(ctx, multi))
	multi.Nodes[0].Status = "SUCCEEDED"
	multi.Nodes[1].Status = "FAILED"
	require.NoError(t, ing.ObserveRun(ctx, multi))

	poll := func(name string, args map[string]any) []EventOccurrence {
		t.Helper()
		_, parts := tailCursor(t, ing)
		cursor := cursorAt(parts.Epoch, 0)
		result, err := ing.Poll(context.Background(), PollRequest{
			Name: name, Arguments: args, Cursor: &cursor, MaxEvents: mcpjournal.MaxPollEvents,
		})
		require.NoError(t, err)
		return result.Events
	}

	assert.Len(t, poll(EventNodeStateChanged, nil), 2)
	assert.Len(t, poll(EventNodeStateChanged, map[string]any{"node_addr": "worker.alpha"}), 1)
	assert.Len(t, poll(EventNodeStateChanged, map[string]any{"target_states": []any{"FAILED"}}), 1)
	assert.Len(t, poll(EventRunStateChanged, map[string]any{"target_states": []any{"FAILED"}}), 0,
		"a run-status target filter must not match node statuses")
	assert.Len(t, poll(EventControlAggregate, map[string]any{
		"event_names": []any{EventNodeStateChanged},
	}), 2)
	assert.Len(t, poll(EventControlAggregate, map[string]any{"node_addr": "worker.alpha"}), 1,
		"the aggregate scoped only by node_addr is the satisfiable form of an --event aggregate --node watch")
	assert.Len(t, poll(EventControlAggregate, map[string]any{
		"node_addr":   "worker.alpha",
		"event_names": []any{EventRunStateChanged},
	}), 0,
		"an aggregate narrowed to a run event cannot match with a node_addr, so the CLI must not send it")

	umbrella := poll(EventControlAggregate, map[string]any{"event_names": []any{EventNodeStateChanged}})
	for _, event := range umbrella {
		assert.Equal(t, EventNodeStateChanged, asString(decodeData(event.Data)["event_name"]))
	}
}

// nodeStateEventIDs returns every node state event id in ledger order.
func nodeStateEventIDs(t *testing.T, ing *EventIngestor) []string {
	t.Helper()
	events := nodeStateEvents(t, ing)
	ids := make([]string, 0, len(events))
	for _, event := range events {
		ids = append(ids, event.EventID)
	}
	return ids
}

// TestNodeStateChangedIgnoresUnnamedNodes pins the empty-address guard: a node a consumer cannot
// address must never be journaled.
func TestNodeStateChangedIgnoresUnnamedNodes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ing := newIngestorOver(newSwitchableJournal(func() time.Time { return ingestorClock }))

	obs := RunObservation{
		RunID: "run_u", Namespace: "ns", Status: "RUNNING",
		Nodes: []NodeObservation{{Status: "RUNNING", Epoch: 1}},
	}
	require.NoError(t, ing.ObserveRun(ctx, obs))
	obs.Nodes[0].Status = "SUCCEEDED"
	require.NoError(t, ing.ObserveRun(ctx, obs))

	assert.Empty(t, nodeStateEvents(t, ing), "an unnamed node must never be journaled")
}

// lostAckJournal commits an append and then reports a failure, which is what a Dapr Actor
// invocation timeout looks like from the caller's side: the batch may have landed even though the
// caller was told it did not.
type lostAckJournal struct {
	*mcpjournal.MemoryJournal
	mu      sync.Mutex
	loseAck bool
}

func (j *lostAckJournal) Append(ctx context.Context, req *mcpjournal.AppendReq) (*mcpjournal.AppendResp, error) {
	resp, err := j.MemoryJournal.Append(ctx, req)
	j.mu.Lock()
	lose := j.loseAck
	j.loseAck = false
	j.mu.Unlock()
	if lose && err == nil {
		return nil, errors.New("journal: append acknowledgement lost")
	}
	return resp, err
}

func (j *lostAckJournal) loseNextAck() {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.loseAck = true
}

// TestNodeStateChangedOrdinalSurvivesNodeRemoval pins the run-scoped ordinal ledger: a dynamic or
// serialized instance removed by a cascade reset keeps its ordinal, so a second birth at the same
// address mints a new id instead of colliding with the first birth's id.
func TestNodeStateChangedOrdinalSurvivesNodeRemoval(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ing := newIngestorOver(newSwitchableJournal(func() time.Time { return ingestorClock }))

	require.NoError(t, ing.ObserveRun(ctx, nodeStateObservation("run_d", "worker.dyn", "RUNNING", 1)))

	removed := RunObservation{RunID: "run_d", Namespace: "ns", Status: "RUNNING"}
	require.NoError(t, ing.ObserveRun(ctx, removed))
	assert.Empty(t, nodeStateEvents(t, ing), "a node leaving the snapshot is not a status transition")

	require.NoError(t, ing.ObserveRun(ctx, nodeStateObservation("run_d", "worker.dyn", "PENDING", 1)))
	events := nodeStateEvents(t, ing)
	require.Len(t, events, 1)
	payload := decodeData(events[0].Data)
	assert.Equal(t, "", payload["prev_status"], "a reappearing address is a fresh birth")
	assert.Equal(t, "PENDING", payload["status"])
	require.Equal(t, "evt_node_run_d_worker.dyn_PENDING_1", events[0].EventID)

	require.NoError(t, ing.ObserveRun(ctx, removed))
	require.NoError(t, ing.ObserveRun(ctx, nodeStateObservation("run_d", "worker.dyn", "PENDING", 1)))
	assert.Equal(t, []string{
		"evt_node_run_d_worker.dyn_PENDING_1",
		"evt_node_run_d_worker.dyn_PENDING_2",
	}, nodeStateEventIDs(t, ing), "the second birth must not be swallowed by journal dedup")
}

// TestNodeStateChangedOrdinalSurvivesRestartWithNodeAbsent covers the same reset seen by a fresh
// process: the ledger still holds the address, so the baseline seeds its ordinal even though the
// snapshot no longer contains the node.
func TestNodeStateChangedOrdinalSurvivesRestartWithNodeAbsent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	journal := newSwitchableJournal(func() time.Time { return ingestorClock })
	first := newIngestorOver(journal)

	require.NoError(t, first.ObserveRun(ctx, nodeStateObservation("run_s", "worker.dyn", "QUEUED_SLOT", 1)))
	require.NoError(t, first.ObserveRun(ctx, nodeStateObservation("run_s", "worker.dyn", "PENDING", 1)))
	require.NoError(t, first.ObserveRun(ctx, nodeStateObservation("run_s", "worker.dyn", "RUNNING", 1)))
	require.Equal(t, []string{
		"evt_node_run_s_worker.dyn_PENDING_1",
		"evt_node_run_s_worker.dyn_RUNNING_1",
	}, nodeStateEventIDs(t, first))

	restarted := newIngestorOver(journal)
	require.NoError(t, restarted.ObserveRun(ctx, RunObservation{RunID: "run_s", Namespace: "ns", Status: "RUNNING"}))
	require.NoError(t, restarted.ObserveRun(ctx, nodeStateObservation("run_s", "worker.dyn", "PENDING", 1)))
	assert.Equal(t, []string{
		"evt_node_run_s_worker.dyn_PENDING_1",
		"evt_node_run_s_worker.dyn_RUNNING_1",
		"evt_node_run_s_worker.dyn_PENDING_2",
	}, nodeStateEventIDs(t, restarted), "a restarted baseline must keep seeding absent addresses")

	events := nodeStateEvents(t, restarted)
	require.Len(t, events, 3)
	assert.Equal(t, "", decodeData(events[2].Data)["prev_status"])
}

// TestNodeStateChangedReplicaIdentityConverges drives two ingestors over one shared journal. A
// stale baseline and a replayed observation must converge on a single id per logical transition,
// because the ledger dedups by event id.
func TestNodeStateChangedReplicaIdentityConverges(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	journal := newSwitchableJournal(func() time.Time { return ingestorClock })
	replicaA := newIngestorOver(journal)
	replicaB := newIngestorOver(journal)

	running := nodeStateObservation("run_r", "worker.alpha", "RUNNING", 1)
	require.NoError(t, replicaA.ObserveRun(ctx, running))
	require.NoError(t, replicaB.ObserveRun(ctx, running), "both replicas seed the same live snapshot")
	assert.Empty(t, nodeStateEventIDs(t, replicaA))

	require.NoError(t, replicaA.ObserveRun(ctx, nodeStateObservation("run_r", "worker.alpha", "SUCCEEDED", 1)))
	require.NoError(t, replicaB.ObserveRun(ctx, nodeStateObservation("run_r", "worker.alpha", "SUCCEEDED", 1)))
	assert.Equal(t, []string{
		"evt_node_run_r_worker.alpha_SUCCEEDED_1",
	}, nodeStateEventIDs(t, replicaA), "both replicas must derive the same transition id")

	// A replica whose baseline is taken after the commit has no ordering evidence that the identical
	// triple is a replay instead of a recurrence, so it publishes the occurrence it observed rather than
	// dropping a transition it cannot prove is redundant. That is the at-least-once boundary this
	// contract shares with sofa.run.state_changed: suppressed duplicates require provable catch-up.
	replicaC := newIngestorOver(journal)
	require.NoError(t, replicaC.ObserveRun(ctx, nodeStateObservation("run_r", "worker.alpha", "RUNNING", 1)))
	require.NoError(t, replicaC.ObserveRun(ctx, nodeStateObservation("run_r", "worker.alpha", "SUCCEEDED", 1)))
	assert.Equal(t, []string{
		"evt_node_run_r_worker.alpha_SUCCEEDED_1",
		"evt_node_run_r_worker.alpha_SUCCEEDED_2",
	}, nodeStateEventIDs(t, replicaC),
		"an unprovable replay is published instead of silently dropped")

	require.NoError(t, replicaA.ObserveRun(ctx, nodeStateObservation("run_r", "worker.alpha", "FAILED", 1)))
	require.NoError(t, replicaC.ObserveRun(ctx, nodeStateObservation("run_r", "worker.alpha", "FAILED", 1)))
	assert.Equal(t, []string{
		"evt_node_run_r_worker.alpha_SUCCEEDED_1",
		"evt_node_run_r_worker.alpha_SUCCEEDED_2",
		"evt_node_run_r_worker.alpha_FAILED_1",
	}, nodeStateEventIDs(t, replicaA),
		"the replicas converge on the same id for the transition neither had already accounted for")
}

// TestNodeStateChangedLostAckReplayKeepsIdentity replays an observation whose append committed but
// whose acknowledgement was lost: the retry must reuse the id, and a restart over the same ledger
// must continue above it.
func TestNodeStateChangedLostAckReplayKeepsIdentity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	memory := mcpjournal.NewMemoryJournal()
	memory.SetClock(func() time.Time { return ingestorClock })
	journal := &lostAckJournal{MemoryJournal: memory}
	ing := newIngestorOver(journal)

	require.NoError(t, ing.ObserveRun(ctx, nodeStateObservation("run_a", "worker.alpha", "RUNNING", 1)))
	journal.loseNextAck()
	require.Error(t, ing.ObserveRun(ctx, nodeStateObservation("run_a", "worker.alpha", "SUCCEEDED", 1)),
		"a lost acknowledgement must surface so the caller can retry")
	require.NoError(t, ing.ObserveRun(ctx, nodeStateObservation("run_a", "worker.alpha", "SUCCEEDED", 1)))
	assert.Equal(t, []string{
		"evt_node_run_a_worker.alpha_SUCCEEDED_1",
	}, nodeStateEventIDs(t, ing))

	restarted := newIngestorOver(&lostAckJournal{MemoryJournal: memory})
	require.NoError(t, restarted.ObserveRun(ctx, nodeStateObservation("run_a", "worker.alpha", "SUCCEEDED", 1)))
	require.NoError(t, restarted.ObserveRun(ctx, nodeStateObservation("run_a", "worker.alpha", "FAILED", 1)))
	assert.Equal(t, []string{
		"evt_node_run_a_worker.alpha_SUCCEEDED_1",
		"evt_node_run_a_worker.alpha_FAILED_1",
	}, nodeStateEventIDs(t, restarted))
}

// TestNodeStateChangedProjectsSafeErrorSummary pins the projection: a gatekeeper failure reason
// embeds the failing step's raw stdout/stderr behind a short prose header, so the journal keeps the
// header and drops the diagnostics. Length is not the isolation boundary - a short stdout block or a
// stack frame near the start of the reason is excluded by structure, not by the size budget.
func TestNodeStateChangedProjectsSafeErrorSummary(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "qc rejected", nodeErrorSummary("qc rejected"))

	// The exact shape produced by formatGatekeeperFailurePrompt
	// (internal/worker/runner/worker_runner.go), well below the 200-character bound, with both
	// captured streams present.
	shortBlob := strings.Join([]string{
		`Gatekeeper "lint" failed:`,
		"- command: go vet ./...",
		"- exit_code: 1",
		"- stdout:",
		"ARTIFACT-LEAK",
		"goroutine 42 [running]:",
		"- stderr:",
		"STDERR-LEAK",
		"\t/workspace/internal/x.go:112",
	}, "\n")
	require.LessOrEqual(t, len(shortBlob), maxNodeErrorSummary,
		"the regression must exercise a reason that already fits the size bound")
	const shortBlobHeader = `Gatekeeper "lint" failed: - command: go vet ./... - exit_code: 1`
	shortSummary := nodeErrorSummary(shortBlob)
	assert.Equal(t, shortBlobHeader, shortSummary, "only the human-readable header survives")
	for _, forbidden := range []string{
		"ARTIFACT-LEAK", "goroutine", "STDERR-LEAK", "x.go:112", "\t",
	} {
		assert.NotContains(t, shortSummary, forbidden)
	}

	// A header-only reason carries no diagnostics and is returned unchanged, CRLF included.
	assert.Equal(t,
		`Gatekeeper "lint" failed: - command: go vet ./...`,
		nodeErrorSummary("Gatekeeper \"lint\" failed:\r\n- command: go vet ./...\n"))

	// A reason that is nothing but raw output has no safe prose to keep.
	assert.Equal(t, nodeErrorSummaryFallback,
		nodeErrorSummary("panic: runtime error: invalid memory address or nil pointer dereference\n\ngoroutine 42 [running]:"))

	// Oversized prose still honours the size contract with the marker counted inside the bound.
	assert.Len(t, nodeErrorSummary(strings.Repeat("x", 500)), maxNodeErrorSummary)
	exact := strings.Repeat("y", maxNodeErrorSummary)
	assert.Equal(t, exact, nodeErrorSummary(exact), "a body that already fits is returned verbatim")
	assert.Equal(t, maxNodeErrorSummary, len(nodeErrorSummary(exact+"z")))

	ctx := context.Background()
	ing := newIngestorOver(newSwitchableJournal(func() time.Time { return ingestorClock }))
	require.NoError(t, ing.ObserveRun(ctx, nodeStateObservation("run_e", "worker.alpha", "RUNNING", 1)))
	failed := nodeStateObservation("run_e", "worker.alpha", "FAILED", 1)
	failed.Nodes[0].NodeKind = "worker"
	failed.Nodes[0].ErrorMessage = shortBlob
	require.NoError(t, ing.ObserveRun(ctx, failed))

	events := nodeStateEvents(t, ing)
	require.Len(t, events, 1)
	assert.Equal(t, shortBlobHeader, decodeData(events[0].Data)["error_message"],
		"the journaled payload carries the projected summary")
	raw := string(events[0].Data)
	assert.NotContains(t, raw, "ARTIFACT-LEAK",
		"the captured stdout must never reach the journal")
	assert.NotContains(t, raw, "goroutine 42",
		"a stack frame must never reach the journal")
	assert.NotContains(t, raw, "STDERR-LEAK",
		"the captured stderr must never reach the journal")
}

// TestNodeStateChangedEmptyPayloadStringsAndDeletedRun covers the payload edge cases: work_branch
// and error_message stay present as empty strings when the node has none, and a run sliding into
// DELETING/DELETED synthesizes no node transitions and does not replay the retained baseline.
func TestNodeStateChangedEmptyPayloadStringsAndDeletedRun(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ing := newIngestorOver(newSwitchableJournal(func() time.Time { return ingestorClock }))

	base := RunObservation{
		RunID: "run_x", Namespace: "ns", Status: "RUNNING",
		Nodes: []NodeObservation{{NodeAddr: "worker.alpha", Status: "RUNNING", Epoch: 1}},
	}
	require.NoError(t, ing.ObserveRun(ctx, base))
	base.Nodes[0].Status = "WAITING_HUMAN"
	require.NoError(t, ing.ObserveRun(ctx, base))

	events := nodeStateEvents(t, ing)
	require.Len(t, events, 1)
	payload := decodeData(events[0].Data)
	workBranch, ok := payload["work_branch"]
	require.True(t, ok, "work_branch must always be present")
	assert.Equal(t, "", workBranch)
	errorMessage, ok := payload["error_message"]
	require.True(t, ok, "error_message must always be present")
	assert.Equal(t, "", errorMessage)
	assert.Equal(t, "", payload["node_kind"])

	replay := func(name string) []EventOccurrence {
		t.Helper()
		_, parts := tailCursor(t, ing)
		cursor := cursorAt(parts.Epoch, 0)
		result, err := ing.Poll(context.Background(), PollRequest{
			Name: name, Cursor: &cursor, MaxEvents: mcpjournal.MaxPollEvents,
		})
		require.NoError(t, err)
		return result.Events
	}

	// The deletion snapshots deliberately retain node summaries that would otherwise mint events: a
	// never-seen address (a birth), a status change (RUNNING->SUCCEEDED) and a FAILED node (state
	// event plus rework attention). None of them may reach the journal once the run is being deleted.
	deleting := RunObservation{
		RunID: "run_x", Namespace: "ns", Status: "DELETING",
		Nodes: []NodeObservation{
			{NodeAddr: "worker.alpha", Status: "SUCCEEDED", Epoch: 1},
			{NodeAddr: "worker.dyn", Status: "PENDING", Epoch: 1},
			{NodeAddr: "worker.gamma", Status: "FAILED", Epoch: 1},
		},
	}
	require.NoError(t, ing.ObserveRun(ctx, deleting))
	assert.Len(t, nodeStateEvents(t, ing), 1, "a deleting run must not synthesize node transitions")
	assert.Empty(t, replay(EventNodeAttention), "a deleting run must not synthesize rework attention")

	deleted := deleting
	deleted.Status = "DELETED"
	deleted.Nodes = []NodeObservation{
		{NodeAddr: "worker.alpha", Status: "SUCCEEDED", Epoch: 2},
		{NodeAddr: "worker.gamma", Status: "FAILED", Epoch: 3},
	}
	require.NoError(t, ing.ObserveRun(ctx, deleted))
	assert.Len(t, nodeStateEvents(t, ing), 1, "a deleted run must stay silent even as retained state shifts")
	assert.Empty(t, replay(EventNodeAttention))

	lifecycle := replay(EventRunStateChanged)
	require.NotEmpty(t, lifecycle, "the run-level lifecycle events must keep flowing during deletion")
	assert.Equal(t, "DELETED", asString(decodeData(lifecycle[len(lifecycle)-1].Data)["status"]))
}

// TestNodeStateChangedColdBaselineHasNoPhantomTransition covers a fresh ingestor whose first
// snapshot is genuinely newer than the ledger because the node advanced while no ingestor observed
// it. The observed status is the baseline verbatim, so repeating it emits nothing and a real return
// to the previously committed status is still published.
func TestNodeStateChangedColdBaselineHasNoPhantomTransition(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	journal := newSwitchableJournal(func() time.Time { return ingestorClock })
	replicaA := newIngestorOver(journal)

	require.NoError(t, replicaA.ObserveRun(ctx, nodeStateObservation("run_c", "worker.alpha", "PENDING", 1)))
	require.NoError(t, replicaA.ObserveRun(ctx, nodeStateObservation("run_c", "worker.alpha", "RUNNING", 1)))
	require.Equal(t, []string{
		"evt_node_run_c_worker.alpha_RUNNING_1",
	}, nodeStateEventIDs(t, replicaA), "the ledger now ends at RUNNING")

	// The cold process's first snapshot is PAUSED: the node advanced while nobody was watching, so
	// the snapshot is strictly newer than the ledger's committed status.
	cold := newIngestorOver(journal)
	require.NoError(t, cold.ObserveRun(ctx, nodeStateObservation("run_c", "worker.alpha", "PAUSED", 1)))
	assert.Len(t, nodeStateEventIDs(t, cold), 1, "the first observation only seeds the baseline")

	require.NoError(t, cold.ObserveRun(ctx, nodeStateObservation("run_c", "worker.alpha", "PAUSED", 1)))
	assert.Equal(t, []string{
		"evt_node_run_c_worker.alpha_RUNNING_1",
	}, nodeStateEventIDs(t, cold),
		"repeating the newer cold baseline must not mint a phantom RUNNING->PAUSED transition")

	require.NoError(t, cold.ObserveRun(ctx, nodeStateObservation("run_c", "worker.alpha", "RUNNING", 1)))
	assert.Equal(t, []string{
		"evt_node_run_c_worker.alpha_RUNNING_1",
		"evt_node_run_c_worker.alpha_RUNNING_2",
	}, nodeStateEventIDs(t, cold),
		"a legitimate return to the previously committed status is a real transition")

	// The return repeated the ledger's committed status but not its transition identity, so a later
	// recurrence of the same status must still be published as a new occurrence.
	require.NoError(t, cold.ObserveRun(ctx, nodeStateObservation("run_c", "worker.alpha", "PAUSED", 1)))
	assert.Equal(t, []string{
		"evt_node_run_c_worker.alpha_RUNNING_1",
		"evt_node_run_c_worker.alpha_RUNNING_2",
		"evt_node_run_c_worker.alpha_PAUSED_1",
	}, nodeStateEventIDs(t, cold),
		"a recurrence is a new occurrence even when it repeats a committed identity")
}

// TestNodeStateChangedStaleBaselineNotDuplicated drives a replica whose first snapshot predates a
// commit that happens after its baseline. That is the only case it can prove: the ledger holds a
// transition committed after the replica seeded, so the observation is a catch-up and the append is
// skipped. A repeated stale snapshot stays silent, and the retained ledger state never suppresses a
// later genuine occurrence.
func TestNodeStateChangedStaleBaselineNotDuplicated(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	journal := newSwitchableJournal(func() time.Time { return ingestorClock })

	// The stale replica seeds BEFORE the transition is committed, which is what makes suppression
	// provable from ordering evidence instead of inferred from status inequality.
	stale := newIngestorOver(journal)
	require.NoError(t, stale.ObserveRun(ctx, nodeStateObservation("run_d", "worker.alpha", "RUNNING", 1)))
	require.NoError(t, stale.ObserveRun(ctx, nodeStateObservation("run_d", "worker.alpha", "RUNNING", 1)))
	assert.Empty(t, nodeStateEventIDs(t, stale), "an unchanged snapshot never emits a transition")

	replicaA := newIngestorOver(journal)
	require.NoError(t, replicaA.ObserveRun(ctx, nodeStateObservation("run_d", "worker.alpha", "RUNNING", 1)))
	require.NoError(t, replicaA.ObserveRun(ctx, nodeStateObservation("run_d", "worker.alpha", "PAUSED", 1)))
	require.Equal(t, []string{
		"evt_node_run_d_worker.alpha_PAUSED_1",
	}, nodeStateEventIDs(t, replicaA))

	// The snapshot finally catches up with the commit: the entry was committed after this replica
	// baselined, so it is a provable catch-up and must not be minted again at the next ordinal.
	require.NoError(t, stale.ObserveRun(ctx, nodeStateObservation("run_d", "worker.alpha", "PAUSED", 1)))
	assert.Equal(t, []string{
		"evt_node_run_d_worker.alpha_PAUSED_1",
	}, nodeStateEventIDs(t, stale), "a provable catch-up must not be minted twice")

	require.NoError(t, stale.ObserveRun(ctx, nodeStateObservation("run_d", "worker.alpha", "PAUSED", 1)))
	assert.Equal(t, []string{
		"evt_node_run_d_worker.alpha_PAUSED_1",
	}, nodeStateEventIDs(t, stale), "an unchanged snapshot stays silent")

	require.NoError(t, stale.ObserveRun(ctx, nodeStateObservation("run_d", "worker.alpha", "RUNNING", 1)))
	assert.Equal(t, []string{
		"evt_node_run_d_worker.alpha_PAUSED_1",
		"evt_node_run_d_worker.alpha_RUNNING_1",
	}, nodeStateEventIDs(t, stale), "a real observed change after the baseline is published")

	// The ledger comparison tracks the last commit rather than consuming it once: a later genuine
	// RUNNING->PAUSED occurrence repeats a committed triple but is a new occurrence, so it is published
	// at the next ordinal for that status.
	require.NoError(t, stale.ObserveRun(ctx, nodeStateObservation("run_d", "worker.alpha", "PAUSED", 1)))
	assert.Equal(t, []string{
		"evt_node_run_d_worker.alpha_PAUSED_1",
		"evt_node_run_d_worker.alpha_RUNNING_1",
		"evt_node_run_d_worker.alpha_PAUSED_2",
	}, nodeStateEventIDs(t, stale), "a recurring transition must never be suppressed by stale ledger state")
}

// TestNodeStateChangedRecurrenceSurvivesOrderingEvidence covers the suppression defect the identity
// tuple alone cannot avoid: with RUNNING->PAUSED/e1 as the newest commit, a node that returns to
// RUNNING unobserved and then goes PAUSED again produces the very same tuple. A replica that
// baselined after that commit has the entry inside its own watermark, so the occurrence cannot be
// proven redundant and must be delivered with a new ordinal instead of being dropped.
func TestNodeStateChangedRecurrenceSurvivesOrderingEvidence(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	journal := newSwitchableJournal(func() time.Time { return ingestorClock })

	author := newIngestorOver(journal)
	require.NoError(t, author.ObserveRun(ctx, nodeStateObservation("run_q", "worker.alpha", "RUNNING", 1)))
	require.NoError(t, author.ObserveRun(ctx, nodeStateObservation("run_q", "worker.alpha", "PAUSED", 1)))
	require.Equal(t, []string{
		"evt_node_run_q_worker.alpha_PAUSED_1",
	}, nodeStateEventIDs(t, author), "the ledger now ends at RUNNING->PAUSED/e1")

	// The node returned to RUNNING while nobody was watching, so this replica's first snapshot is the
	// newer RUNNING. The newest commit is already inside its watermark.
	recurring := newIngestorOver(journal)
	require.NoError(t, recurring.ObserveRun(ctx, nodeStateObservation("run_q", "worker.alpha", "RUNNING", 1)))
	require.NoError(t, recurring.ObserveRun(ctx, nodeStateObservation("run_q", "worker.alpha", "PAUSED", 1)))

	ids := nodeStateEventIDs(t, recurring)
	require.Equal(t, []string{
		"evt_node_run_q_worker.alpha_PAUSED_1",
		"evt_node_run_q_worker.alpha_PAUSED_2",
	}, ids, "a recurrence whose identity matches an older commit must still be delivered")
	events := nodeStateEvents(t, recurring)
	require.Len(t, events, 2)
	assert.Equal(t, "RUNNING", asString(decodeData(events[1].Data)["prev_status"]))
	assert.Equal(t, "PAUSED", asString(decodeData(events[1].Data)["status"]))
}
