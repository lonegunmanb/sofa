package mcpserver

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/mcpjournal"
)

// nodeAttentionEvents replays every retained sofa.node.attention_needed occurrence in ledger order.
func nodeAttentionEvents(t *testing.T, ing *EventIngestor) []EventOccurrence {
	t.Helper()
	_, parts := tailCursor(t, ing)
	cursor := cursorAt(parts.Epoch, 0)
	result, err := ing.Poll(context.Background(), PollRequest{
		Name:      EventNodeAttention,
		Cursor:    &cursor,
		MaxEvents: mcpjournal.MaxPollEvents,
	})
	require.NoError(t, err)
	return result.Events
}

// TestNodeStateChangedReplicaOrdinalDrift drives two ingestors over one shared journal through
// different observation paths: one sees QUEUED_SLOT, the other skips it. A transition identity may
// not depend on how many intermediate snapshots a replica happened to observe, so the shared
// RUNNING->FAILED transition must land in the journal exactly once.
func TestNodeStateChangedReplicaOrdinalDrift(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	journal := newSwitchableJournal(func() time.Time { return ingestorClock })
	replicaA := newIngestorOver(journal)
	replicaB := newIngestorOver(journal)

	pending := nodeStateObservation("run_o", "worker.alpha", "PENDING", 1)
	require.NoError(t, replicaA.ObserveRun(ctx, pending))
	require.NoError(t, replicaB.ObserveRun(ctx, pending))

	// A observes the whole path; B never sees QUEUED_SLOT.
	require.NoError(t, replicaA.ObserveRun(ctx, nodeStateObservation("run_o", "worker.alpha", "QUEUED_SLOT", 1)))
	require.NoError(t, replicaA.ObserveRun(ctx, nodeStateObservation("run_o", "worker.alpha", "RUNNING", 1)))
	require.NoError(t, replicaB.ObserveRun(ctx, nodeStateObservation("run_o", "worker.alpha", "RUNNING", 1)))

	require.NoError(t, replicaA.ObserveRun(ctx, nodeStateObservation("run_o", "worker.alpha", "FAILED", 1)))
	require.NoError(t, replicaB.ObserveRun(ctx, nodeStateObservation("run_o", "worker.alpha", "FAILED", 1)))

	var failed []string
	for _, event := range nodeStateEvents(t, replicaA) {
		if asString(decodeData(event.Data)["status"]) == "FAILED" {
			failed = append(failed, event.EventID)
		}
	}
	assert.Len(t, failed, 1, "the same logical transition must not be journaled twice: %v", failed)
	assert.Equal(t, "evt_node_run_o_worker.alpha_FAILED_1", failed[0],
		"the transition ordinal must be the occurrence index of the status, not a per-replica step count")
}

// TestNodeStateChangedRestartAfterEvictionMintsNewID covers a restarted ingestor whose ledger no
// longer retains the address: with no per-status history left for it, the ordinal floor is the
// highest ordinal still retained anywhere in the run, so a rebirth continues above it instead of
// reusing the evicted id. The same floor applies to an address the run has never journaled, because
// an evicted address and a brand-new one are indistinguishable from the retained ledger alone.
func TestNodeStateChangedRestartAfterEvictionMintsNewID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	clock := &mutableClock{at: ingestorClock}
	journal := newSwitchableJournal(clock.Now)
	first := newIngestorClocked(journal, clock)

	require.NoError(t, first.ObserveRun(ctx, RunObservation{RunID: "run_ev", Namespace: "ns", Status: "RUNNING"}))
	require.NoError(t, first.ObserveRun(ctx, nodeStateObservation("run_ev", "worker.alpha", "PENDING", 1)))
	require.Equal(t, []string{"evt_node_run_ev_worker.alpha_PENDING_1"}, nodeStateEventIDs(t, first))

	// Cross the retention window, then let a second node append: the append evicts the expired
	// worker.alpha birth while worker.beta stays inside the window.
	clock.Advance(mcpjournal.MaxJournalAge + time.Hour)
	require.NoError(t, first.ObserveRun(ctx, nodeStateObservation("run_ev", "worker.beta", "PENDING", 1)))
	require.Equal(t, []string{
		"evt_node_run_ev_worker.beta_PENDING_2",
	}, nodeStateEventIDs(t, first),
		"the append that mints beta evicts the expired alpha birth, and a brand-new address continues above the retained high-water mark")

	restarted := newIngestorClocked(journal, clock)
	absent := RunObservation{
		RunID: "run_ev", Namespace: "ns", Status: "RUNNING",
		Nodes: []NodeObservation{{NodeAddr: "worker.beta", Status: "PENDING", Epoch: 1}},
	}
	require.NoError(t, restarted.ObserveRun(ctx, absent))
	require.NoError(t, restarted.ObserveRun(ctx, nodeStateObservation("run_ev", "worker.alpha", "PENDING", 1)))

	ids := nodeStateEventIDs(t, restarted)
	require.Equal(t, []string{
		"evt_node_run_ev_worker.beta_PENDING_2",
		"evt_node_run_ev_worker.alpha_PENDING_3",
	}, ids, "a rebirth after eviction must not reuse an evicted id")
	events := nodeStateEvents(t, restarted)
	require.Len(t, events, 2)
	assert.Equal(t, "", decodeData(events[1].Data)["prev_status"])
}

// TestNodeStateChangedRetentionBoundaryIsDocumented pins the documented boundary of the ordinal
// guarantee: once every node occurrence of the run has aged out of the journal there is no durable
// ordinal left to continue from, so the rebirth reuses the ordinal. Delivery still happens - the
// journal sequences the new record at a fresh cursor - which is what FR-004 documents, and the
// durable per-address high-water mark that would close the gap is scoped to a follow-up slice.
func TestNodeStateChangedRetentionBoundaryIsDocumented(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	clock := &mutableClock{at: ingestorClock}
	journal := newSwitchableJournal(clock.Now)
	first := newIngestorClocked(journal, clock)

	require.NoError(t, first.ObserveRun(ctx, RunObservation{RunID: "run_gone", Namespace: "ns", Status: "RUNNING"}))
	require.NoError(t, first.ObserveRun(ctx, nodeStateObservation("run_gone", "worker.alpha", "PENDING", 1)))
	require.Equal(t, []string{"evt_node_run_gone_worker.alpha_PENDING_1"}, nodeStateEventIDs(t, first))
	_, before := tailCursor(t, first)

	// Every node occurrence ages out before the restart.
	clock.Advance(2*mcpjournal.MaxJournalAge + time.Hour)

	restarted := newIngestorClocked(journal, clock)
	require.NoError(t, restarted.ObserveRun(ctx, RunObservation{RunID: "run_gone", Namespace: "ns", Status: "RUNNING"}))
	require.NoError(t, restarted.ObserveRun(ctx, nodeStateObservation("run_gone", "worker.alpha", "PENDING", 1)))

	// Nothing durable survived the window, so there is no high-water mark to continue from and the
	// rebirth reuses the evicted ordinal. The journal still holds the dedup record for that id until
	// eviction prunes it, so the reused record is not sequenced again. This is the boundary FR-004
	// documents; the durable per-(run_id, node_addr) high-water mark that closes it belongs to the
	// follow-up slice.
	_, after := tailCursor(t, restarted)
	assert.Equal(t, before.Seq, after.Seq, "a reused id is not sequenced a second time")
	assert.Empty(t, nodeStateEventIDs(t, restarted),
		"the documented retention boundary: the evicted id cannot be re-sequenced")
}

// TestNodeStateChangedSuppressedTransitionKeepsAttention covers the one-replica-committed case: the
// state transition is already in the ledger, so it must not be minted again, but the rework
// attention is an independent judgement the committing replica never made and must still be
// journaled.
func TestNodeStateChangedSuppressedTransitionKeepsAttention(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	journal := newSwitchableJournal(func() time.Time { return ingestorClock })

	// B baselines before the transition is committed, which is what makes its later observation a
	// provable catch-up rather than an unprovable replay.
	stale := newIngestorOver(journal)
	require.NoError(t, stale.ObserveRun(ctx, nodeStateObservation("run_n", "worker.alpha", "RUNNING", 1)))

	// A seeds the already-bumped epoch, so it sees no epoch change and emits no attention.
	committer := newIngestorOver(journal)
	require.NoError(t, committer.ObserveRun(ctx, nodeStateObservation("run_n", "worker.alpha", "RUNNING", 2)))
	require.NoError(t, committer.ObserveRun(ctx, nodeStateObservation("run_n", "worker.alpha", "PAUSED", 2)))
	require.Empty(t, nodeAttentionEvents(t, committer))

	// B observes RUNNING/e1 -> PAUSED/e2: the state transition is committed after its baseline, so the
	// append is skipped, while the epoch bump is not, so the attention still runs.
	require.NoError(t, stale.ObserveRun(ctx, nodeStateObservation("run_n", "worker.alpha", "PAUSED", 2)))

	assert.Equal(t, []string{
		"evt_node_run_n_worker.alpha_PAUSED_1",
	}, nodeStateEventIDs(t, stale), "the already committed state transition must not be minted twice")
	attention := nodeAttentionEvents(t, stale)
	require.Len(t, attention, 1, "a suppressed state transition must not suppress rework attention")
	payload := decodeData(attention[0].Data)
	assert.Equal(t, "rework", asString(payload["reason"]))
	assert.EqualValues(t, 2, payload["epoch"])
}

// TestNodeStateChangedRebirthAfterRestartIsNeverSuppressed covers a dynamic instance that is born,
// runs, and disappears before the restarted ingestor's baseline: the rebirth repeats the original
// birth identity (empty prev_status) at a new occurrence and must be published with a fresh id.
func TestNodeStateChangedRebirthAfterRestartIsNeverSuppressed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	journal := newSwitchableJournal(func() time.Time { return ingestorClock })
	first := newIngestorOver(journal)

	require.NoError(t, first.ObserveRun(ctx, RunObservation{RunID: "run_y", Namespace: "ns", Status: "RUNNING"}))
	require.NoError(t, first.ObserveRun(ctx, nodeStateObservation("run_y", "worker.dyn", "PENDING", 1)))
	require.NoError(t, first.ObserveRun(ctx, nodeStateObservation("run_y", "worker.dyn", "RUNNING", 1)))
	require.Equal(t, []string{
		"evt_node_run_y_worker.dyn_PENDING_1",
		"evt_node_run_y_worker.dyn_RUNNING_1",
	}, nodeStateEventIDs(t, first))

	restarted := newIngestorOver(journal)
	require.NoError(t, restarted.ObserveRun(ctx, RunObservation{RunID: "run_y", Namespace: "ns", Status: "RUNNING"}))
	require.NoError(t, restarted.ObserveRun(ctx, nodeStateObservation("run_y", "worker.dyn", "PENDING", 1)))

	ids := nodeStateEventIDs(t, restarted)
	require.Equal(t, []string{
		"evt_node_run_y_worker.dyn_PENDING_1",
		"evt_node_run_y_worker.dyn_RUNNING_1",
		"evt_node_run_y_worker.dyn_PENDING_2",
	}, ids, "a rebirth repeats the birth identity but is a new occurrence")
	events := nodeStateEvents(t, restarted)
	require.Len(t, events, 3)
	assert.Equal(t, "", decodeData(events[2].Data)["prev_status"])
}
