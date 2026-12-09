package mcpserver

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/internal/actor/mcpjournal"
	"github.com/lonegunmanb/sofa/internal/actor/registry"
)

// switchableJournal is one shared ledger with two failure modes a real Actor deployment has: an
// append that fails transiently, and an epoch rotation that starts a fresh retained window.
type switchableJournal struct {
	clock    func() time.Time
	mu       sync.Mutex
	journal  *mcpjournal.MemoryJournal
	failNext bool
	appends  int
	queries  int
}

// newSwitchableJournal binds the journal to the same clock as the ingestors: retention is 72h, so a
// journal on the wall clock and an ingestor on a fixed clock would disagree about every record.
func newSwitchableJournal(clock func() time.Time) *switchableJournal {
	journal := mcpjournal.NewMemoryJournal()
	journal.SetClock(clock)
	return &switchableJournal{clock: clock, journal: journal}
}

func (j *switchableJournal) Append(ctx context.Context, req *mcpjournal.AppendReq) (*mcpjournal.AppendResp, error) {
	j.mu.Lock()
	if j.failNext {
		j.failNext = false
		j.mu.Unlock()
		return nil, errors.New("journal: transient append failure")
	}
	target := j.journal
	j.appends++
	j.mu.Unlock()
	return target.Append(ctx, req)
}

func (j *switchableJournal) Query(ctx context.Context, req *mcpjournal.QueryReq) (*mcpjournal.QueryResp, error) {
	j.mu.Lock()
	target := j.journal
	j.queries++
	j.mu.Unlock()
	return target.Query(ctx, req)
}

func (j *switchableJournal) setFailNext(fail bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.failNext = fail
}

func (j *switchableJournal) rotateEpoch() {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.journal = mcpjournal.NewMemoryJournal()
	j.journal.SetClock(j.clock)
}

var ingestorClock = time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

// mutableClock lets a test cross the mirror trust window without touching the journal clock.
type mutableClock struct {
	mu sync.Mutex
	at time.Time
}

func (c *mutableClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *mutableClock) Advance(delta time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(delta)
}

func newIngestorOver(journal JournalPort) *EventIngestor {
	return newIngestorClocked(journal, &mutableClock{at: ingestorClock})
}

func newIngestorClocked(journal JournalPort, clock *mutableClock) *EventIngestor {
	return NewEventIngestor(EventIngestorOptions{Journal: journal, Now: clock.Now})
}

// observeStatus drives one run to status through the real ObserveRun diff, with no nodes, so each
// status change produces exactly one sofa.run.state_changed event.
func observeStatus(t *testing.T, ing *EventIngestor, runID, status string) error {
	t.Helper()
	return ing.ObserveRun(context.Background(), RunObservation{RunID: runID, Namespace: "ns", Status: status})
}

// tailCursor bootstraps at the tail and returns the encoded cursor plus its parts.
func tailCursor(t *testing.T, ing *EventIngestor) (string, mcpjournal.CursorParts) {
	t.Helper()
	result, err := ing.Poll(context.Background(), PollRequest{Name: EventControlAggregate})
	require.NoError(t, err)
	parts, err := mcpjournal.DecodeCursor(result.Cursor)
	require.NoError(t, err)
	return result.Cursor, parts
}

func cursorAt(epoch string, seq uint64) string {
	return mcpjournal.EncodeCursor(epoch, seq)
}

func runStateEventIDs(t *testing.T, ing *EventIngestor) []string {
	t.Helper()
	_, parts := tailCursor(t, ing)
	cursor := cursorAt(parts.Epoch, 0)
	result, err := ing.Poll(context.Background(), PollRequest{
		Name:      EventControlAggregate,
		Cursor:    &cursor,
		MaxEvents: mcpjournal.MaxPollEvents,
	})
	require.NoError(t, err)
	ids := make([]string, 0, len(result.Events))
	for _, event := range result.Events {
		if event.Name == EventRunStateChanged {
			ids = append(ids, event.EventID)
		}
	}
	return ids
}

// TestReadMirrorNeverSkipsRemoteAppends covers QC-002: with two ingestors on one journal, a
// sequence committed by another replica must never be stepped over, and an epoch rotation must
// never be served from the pre-rotation window.
func TestReadMirrorNeverSkipsRemoteAppends(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	journal := newSwitchableJournal(func() time.Time { return ingestorClock })
	clock := &mutableClock{at: ingestorClock}
	local := newIngestorClocked(journal, clock)
	remote := newIngestorClocked(journal, clock)

	// seq 1 committed by this replica.
	require.NoError(t, observeStatus(t, local, "run_a", "RUNNING"))
	require.NoError(t, observeStatus(t, local, "run_a", "WAITING_HUMAN"))

	// seq 2 committed by another replica: this process never sees the append response.
	require.NoError(t, observeStatus(t, remote, "run_b", "RUNNING"))
	require.NoError(t, observeStatus(t, remote, "run_b", "SUCCEEDED"))

	// seq 3 committed by this replica, one past the local tail: a hole the mirror must not serve.
	require.NoError(t, observeStatus(t, local, "run_a", "RUNNING"))

	_, parts := tailCursor(t, local)
	require.EqualValues(t, 3, parts.Seq, "three events must have been sequenced")

	cursor := cursorAt(parts.Epoch, 1)
	page, err := local.Poll(ctx, PollRequest{Name: EventControlAggregate, Cursor: &cursor, MaxEvents: 100})
	require.NoError(t, err)
	ids := make([]string, 0, len(page.Events))
	for _, event := range page.Events {
		ids = append(ids, event.EventID)
	}
	assert.Equal(t, []string{"evt_run_run_b_1", "evt_run_run_a_2"}, ids,
		"a cursor between the local tail and the remote commit must not skip sequence 2")
	assert.False(t, page.Truncated, "nothing was evicted, so the poll is complete")
	assert.Equal(t, 3, local.MirrorSize(), "the hole must trigger a ledger catch-up")

	// A remote-only append must be visible even to a caller parked exactly at the tail it last saw.
	tail, tailParts := tailCursor(t, local)
	require.EqualValues(t, 3, tailParts.Seq)
	require.NoError(t, observeStatus(t, remote, "run_b", "RUNNING"))
	page, err = local.Poll(ctx, PollRequest{Name: EventControlAggregate, Cursor: &tail, MaxEvents: 100})
	require.NoError(t, err)
	require.Len(t, page.Events, 1, "a remote-only append must not leave the caller parked at the old tail")
	assert.Equal(t, "evt_run_run_b_2", page.Events[0].EventID)

	// Epoch rotation: the previous window is gone, so a stale-epoch cursor is reported as
	// truncated instead of replaying pre-rotation events under the new epoch.
	staleCursor := cursorAt(parts.Epoch, tailParts.Seq)
	journal.rotateEpoch()
	require.NoError(t, observeStatus(t, remote, "run_c", "RUNNING"))
	require.NoError(t, observeStatus(t, remote, "run_c", "SUCCEEDED"))

	// A rotation is only observable through the ledger, so the mirror stops answering once its
	// epoch stamp lapses instead of serving the pre-rotation window forever.
	clock.Advance(mirrorTrustWindow + time.Second)
	page, err = local.Poll(ctx, PollRequest{Name: EventControlAggregate, Cursor: &staleCursor, MaxEvents: 100})
	require.NoError(t, err)
	assert.True(t, page.Truncated, "a rotated epoch must be reported as truncation")
	for _, event := range page.Events {
		assert.NotEqual(t, "evt_run_run_a_1", event.EventID, "pre-rotation events must never be served")
	}
}

// TestReadMirrorServesContiguousSuffixWithoutActorReads pins the point of the mirror: a poll whose
// cursor is covered by the local snapshot must not reach the ledger at all.
func TestReadMirrorServesContiguousSuffixWithoutActorReads(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	journal := newSwitchableJournal(func() time.Time { return ingestorClock })
	ing := newIngestorOver(journal)

	require.NoError(t, observeStatus(t, ing, "run_m", "RUNNING"))
	require.NoError(t, observeStatus(t, ing, "run_m", "WAITING_HUMAN"))
	require.NoError(t, observeStatus(t, ing, "run_m", "RUNNING"))

	_, parts := tailCursor(t, ing)
	journal.mu.Lock()
	queriesBefore := journal.queries
	journal.mu.Unlock()

	cursor := cursorAt(parts.Epoch, 1)
	page, err := ing.Poll(ctx, PollRequest{Name: EventControlAggregate, Cursor: &cursor, MaxEvents: 100})
	require.NoError(t, err)
	require.Len(t, page.Events, 1, "only the transition past the cursor is delivered")

	journal.mu.Lock()
	queriesAfter := journal.queries
	journal.mu.Unlock()
	assert.Equal(t, queriesBefore, queriesAfter, "a covered cursor must be answered from the mirror")
}

// TestObserveRunTransitionIdentitySurvivesRestartAndFailedAppend covers QC-005: a restarted
// ingestor must not reuse evt_run_<run>_1, and a failed append must not consume the transition.
func TestObserveRunTransitionIdentitySurvivesRestartAndFailedAppend(t *testing.T) {
	t.Parallel()
	journal := newSwitchableJournal(func() time.Time { return ingestorClock })
	first := newIngestorOver(journal)
	require.NoError(t, observeStatus(t, first, "run_r", "RUNNING"))
	require.NoError(t, observeStatus(t, first, "run_r", "WAITING_HUMAN"))
	require.Equal(t, []string{"evt_run_run_r_1"}, runStateEventIDs(t, first))

	// Restart: a fresh process with no in-memory baseline for run_r.
	restarted := newIngestorOver(journal)
	require.NoError(t, observeStatus(t, restarted, "run_r", "WAITING_HUMAN"))

	// The next transition must continue the durable ordinal, not restart it and be deduplicated.
	journal.setFailNext(true)
	require.Error(t, observeStatus(t, restarted, "run_r", "RUNNING"),
		"a failed append must surface so the caller can retry")
	require.NoError(t, observeStatus(t, restarted, "run_r", "RUNNING"),
		"retrying the same observation after a failed append must emit the transition")

	assert.Equal(t, []string{"evt_run_run_r_1", "evt_run_run_r_2"}, runStateEventIDs(t, restarted))
}

// TestObserveCapacityProjectsGlobalQueueOnce covers QC-006: the registry's single global claim
// queue is projected once, and a nonempty queue with no healthy worker still alerts.
func TestObserveCapacityProjectsGlobalQueueOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ing := newIngestorOver(newSwitchableJournal(func() time.Time { return ingestorClock }))

	healthy := func(id string) registry.ProcessRecord {
		return registry.ProcessRecord{
			ProcessID:      id,
			Status:         registry.StatusHealthy,
			MaxConcurrency: 2,
			ActiveSlots:    0,
			Attributes:     map[string]string{"hostname": id + "-host"},
		}
	}
	dead := func(id string) registry.ProcessRecord {
		return registry.ProcessRecord{
			ProcessID:      id,
			Status:         registry.StatusDead,
			MaxConcurrency: 2,
			Attributes:     map[string]string{"hostname": id + "-host"},
		}
	}
	queued := []registry.PendingClaim{{LeaseKey: "claim-1"}, {LeaseKey: "claim-2"}}

	// One global claim, two healthy processes: the depth must be carried once, not per process.
	single := &registry.ListProcessesResp{
		Processes:    []registry.ProcessRecord{healthy("p1"), healthy("p2")},
		PendingQueue: queued[:1],
	}
	snapshot := capacityFromRegistry(single)
	require.Equal(t, 1, snapshot.PendingQueueDepth)
	require.Len(t, snapshot.Processes, 2)
	require.NoError(t, ing.ObserveCapacity(ctx, snapshot))
	assert.Empty(t, queueBlockedEvents(t, ing),
		"one global claim with four free slots must not be projected as two blocked claims")

	// Zero healthy workers with a nonempty queue is exactly the case an operator must hear about.
	none := &registry.ListProcessesResp{
		Processes:    []registry.ProcessRecord{dead("p1"), dead("p2")},
		PendingQueue: queued,
	}
	require.NoError(t, ing.ObserveCapacity(ctx, capacityFromRegistry(none)))
	blocked := queueBlockedEvents(t, ing)
	require.Len(t, blocked, 1, "a nonempty queue with zero healthy workers must raise queue_blocked")
	assert.EqualValues(t, 2, blocked[0]["pending_queue_depth"])
	assert.Equal(t, GlobalCapacityProcessID, blocked[0]["process_id"])

	// A repeated identical snapshot inside the cooldown stays suppressed.
	require.NoError(t, ing.ObserveCapacity(ctx, capacityFromRegistry(none)))
	assert.Len(t, queueBlockedEvents(t, ing), 1)
}

// countingLister is the production sampler's registry seam with a call counter.
type countingLister struct {
	mu    sync.Mutex
	resp  *registry.ListProcessesResp
	calls int
}

func (l *countingLister) ListProcesses(context.Context, *registry.ListProcessesReq) (*registry.ListProcessesResp, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls++
	return l.resp, nil
}

func (l *countingLister) callCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.calls
}

// TestCapacitySamplerRaisesQueueBlockedWithNoHealthyWorkers drives the real sampler loop, not just
// the projection, so a broken seam cannot hide behind a direct ObserveCapacity call.
func TestCapacitySamplerRaisesQueueBlockedWithNoHealthyWorkers(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	journal := newSwitchableJournal(func() time.Time { return ingestorClock })
	ing := NewEventIngestor(EventIngestorOptions{
		Journal:          journal,
		Now:              func() time.Time { return ingestorClock },
		CapacityInterval: 5 * time.Millisecond,
	})
	lister := &countingLister{resp: &registry.ListProcessesResp{
		Processes: []registry.ProcessRecord{{
			ProcessID:      "p_dead",
			Status:         registry.StatusDead,
			MaxConcurrency: 1,
			Attributes:     map[string]string{"hostname": "dead-host"},
		}},
		PendingQueue: []registry.PendingClaim{{LeaseKey: "claim-1"}},
	}}
	stop := ing.StartCapacitySampler(ctx, lister)
	defer stop()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if blocked := queueBlockedEvents(t, ing); len(blocked) > 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	require.Eventually(t, func() bool { return lister.callCount() >= 3 }, 5*time.Second, 5*time.Millisecond,
		"the sampler must keep polling the registry")
	assert.Len(t, queueBlockedEvents(t, ing), 1, "one cooldown window yields one queue_blocked alert")
}

func queueBlockedEvents(t *testing.T, ing *EventIngestor) []map[string]any {
	t.Helper()
	result, err := ing.Poll(context.Background(), PollRequest{Name: EventClusterCapacity, MaxEvents: 1})
	require.NoError(t, err)
	parts, err := mcpjournal.DecodeCursor(result.Cursor)
	require.NoError(t, err)
	cursor := cursorAt(parts.Epoch, 0)
	all, err := ing.Poll(context.Background(), PollRequest{
		Name:      EventClusterCapacity,
		Cursor:    &cursor,
		MaxEvents: mcpjournal.MaxPollEvents,
	})
	require.NoError(t, err)
	out := make([]map[string]any, 0, len(all.Events))
	for _, event := range all.Events {
		data := decodeData(event.Data)
		if data["alert_kind"] == "queue_blocked" {
			out = append(out, data)
		}
	}
	return out
}

// TestObserveCapacityIgnoresTaintedFreeSlots covers the slice 149 blind spot: an idle worker that
// is HEALTHY but tainted cannot accept an untolerated task, so its 16 free slots must not mask a
// blocked global claim queue.
func TestObserveCapacityIgnoresTaintedFreeSlots(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ing := newIngestorOver(newSwitchableJournal(func() time.Time { return ingestorClock }))

	resp := &registry.ListProcessesResp{
		Processes: []registry.ProcessRecord{{
			ProcessID:      "w-maint",
			Status:         registry.StatusHealthy,
			MaxConcurrency: 16,
			ActiveSlots:    0,
			Taints:         []string{"maint"},
			Attributes:     map[string]string{"hostname": "maint-host"},
		}},
		PendingQueue: []registry.PendingClaim{{LeaseKey: "claim-1"}, {LeaseKey: "claim-2"}},
	}
	snapshot := capacityFromRegistry(resp)
	require.Equal(t, []string{"maint"}, snapshot.Processes[0].Taints, "capacityFromRegistry must carry the taint set")

	require.NoError(t, ing.ObserveCapacity(ctx, snapshot))
	blocked := queueBlockedEvents(t, ing)
	require.Len(t, blocked, 1, "a tainted idle worker must not hide the blocked queue")
	assert.EqualValues(t, 2, blocked[0]["pending_queue_depth"])
	assert.Equal(t, GlobalCapacityProcessID, blocked[0]["process_id"])
}
