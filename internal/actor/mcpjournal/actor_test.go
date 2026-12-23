package mcpjournal

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/dapr/go-sdk/actor"
	"github.com/stretchr/testify/require"
)

// memoryStateManager is an in-memory actor.StateManagerContext used to exercise the persisted
// journal across "actor restarts": every Save copies the staged state into the persisted map, so a
// second actor bound to the same manager loads exactly what the first one wrote.
type memoryStateManager struct {
	mu        sync.Mutex
	persisted map[string][]byte
	staged    map[string]stagedEntry
}

type stagedEntry struct {
	remove bool
	data   []byte
}

func newMemoryStateManager() *memoryStateManager {
	return &memoryStateManager{
		persisted: make(map[string][]byte),
		staged:    make(map[string]stagedEntry),
	}
}

func (m *memoryStateManager) Add(_ context.Context, stateName string, value any) error {
	return m.Set(context.Background(), stateName, value)
}

func (m *memoryStateManager) Get(_ context.Context, stateName string, reply any) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if entry, ok := m.staged[stateName]; ok {
		if entry.remove {
			return fmt.Errorf("state %q marked for removal", stateName)
		}
		return json.Unmarshal(entry.data, reply)
	}
	raw, ok := m.persisted[stateName]
	if !ok {
		return fmt.Errorf("state %q not found", stateName)
	}
	return json.Unmarshal(raw, reply)
}

func (m *memoryStateManager) Set(_ context.Context, stateName string, value any) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	m.staged[stateName] = stagedEntry{data: raw}
	return nil
}

func (m *memoryStateManager) SetWithTTL(ctx context.Context, stateName string, value any, _ time.Duration) error {
	return m.Set(ctx, stateName, value)
}

func (m *memoryStateManager) Remove(_ context.Context, stateName string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.staged[stateName] = stagedEntry{remove: true}
	return nil
}

func (m *memoryStateManager) Contains(_ context.Context, stateName string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if entry, ok := m.staged[stateName]; ok {
		return !entry.remove, nil
	}
	_, ok := m.persisted[stateName]
	return ok, nil
}

func (m *memoryStateManager) Save(_ context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, entry := range m.staged {
		if entry.remove {
			delete(m.persisted, k)
		} else {
			m.persisted[k] = append([]byte(nil), entry.data...)
		}
	}
	m.staged = make(map[string]stagedEntry)
	return nil
}

func (m *memoryStateManager) Flush(_ context.Context) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.staged = make(map[string]stagedEntry)
}

var _ actor.StateManagerContext = (*memoryStateManager)(nil)

func newTestJournalActor(sm *memoryStateManager, now func() time.Time) *JournalActor {
	a := NewJournalActor(nil)
	a.SetID(GlobalActorID)
	a.SetStateManager(sm)
	if now != nil {
		a.now = now
	}
	return a
}

func appendOne(t *testing.T, a *JournalActor, eventID, name string, ts time.Time) *AppendResp {
	t.Helper()
	resp, err := a.Append(context.Background(), &AppendReq{Entries: []AppendEntry{{
		EventID:   eventID,
		Name:      name,
		Namespace: "default",
		RunID:     "run_1",
		Timestamp: ts,
		Data:      json.RawMessage(`{"run_id":"run_1"}`),
	}}})
	require.NoError(t, err)
	require.Len(t, resp.Entries, 1)
	return resp
}

func TestMCPEventJournal_IdempotentDedupEvictionAndTruncatedCursor(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	sm := newMemoryStateManager()
	now := time.Date(2026, 7, 28, 10, 0, 0, 0, time.UTC)
	a := newTestJournalActor(sm, func() time.Time { return now })

	require.Equal(t, ActorType, a.Type())
	require.Equal(t, GlobalActorID, a.ID())

	first := appendOne(t, a, "evt-1", "sofa.run.state_changed", now)
	require.EqualValues(t, 1, first.Entries[0].Seq)
	require.Equal(t, EncodeCursor(first.JournalEpoch, 1), first.Cursor)

	// Idempotency: the same EventID must return the very same Seq and never grow the ledger.
	duplicate := appendOne(t, a, "evt-1", "sofa.run.state_changed", now.Add(time.Minute))
	require.EqualValues(t, 1, duplicate.Entries[0].Seq)
	require.Equal(t, first.Cursor, duplicate.Cursor)

	// Fill past the 2048-entry window with distinct event ids in one batch.
	bulkEntries := make([]AppendEntry, MaxJournalEntries+7)
	for i := range bulkEntries {
		bulkEntries[i] = AppendEntry{
			EventID:   fmt.Sprintf("evt-bulk-%04d", i),
			Name:      "sofa.decision.requested",
			Namespace: "default",
			RunID:     "run_1",
			Timestamp: now.Add(time.Duration(i) * time.Millisecond),
			Data:      json.RawMessage(`{"run_id":"run_1"}`),
		}
	}
	bulkResp, err := a.Append(ctx, &AppendReq{Entries: bulkEntries})
	require.NoError(t, err)
	require.Len(t, bulkResp.Entries, len(bulkEntries))

	tail := appendOne(t, a, "evt-tail", "sofa.run.state_changed", now)
	tailCursor, err := DecodeCursor(tail.Cursor)
	require.NoError(t, err)
	require.EqualValues(t, MaxJournalEntries+9, tailCursor.Seq)

	// The retained window starts at seq 8: seqs 1..7 were evicted by the count bound.
	stale := EncodeCursor(tail.JournalEpoch, 1)
	page, err := a.Query(ctx, &QueryReq{Cursor: stale, MaxEvents: 100})
	require.NoError(t, err)
	require.True(t, page.Truncated, "a cursor older than the retained window must report truncation")
	require.NotEmpty(t, page.Entries)
	require.EqualValues(t, tailCursor.Seq-MaxJournalEntries+1, page.Entries[0].Seq)
	require.Equal(t, "evt-bulk-0008", page.Entries[0].EventID)
	require.True(t, page.HasMore, "100 of 2048 retained entries leaves more to page")
	require.Equal(t, EncodeCursor(page.JournalEpoch, page.Entries[len(page.Entries)-1].Seq), page.Cursor)

	page2, err := a.Query(ctx, &QueryReq{Cursor: page.Cursor, MaxEvents: 100})
	require.NoError(t, err)
	require.False(t, page2.Truncated)
	require.EqualValues(t, page.Entries[len(page.Entries)-1].Seq+1, page2.Entries[0].Seq)

	tailPage, err := a.Query(ctx, &QueryReq{Cursor: EncodeCursor(tail.JournalEpoch, tailCursor.Seq-1), MaxEvents: 100})
	require.NoError(t, err)
	require.Len(t, tailPage.Entries, 1)
	require.Equal(t, "evt-tail", tailPage.Entries[0].EventID)
	require.False(t, tailPage.HasMore)

	// Unknown epoch / malformed cursor handling.
	_, err = a.Query(ctx, &QueryReq{Cursor: "not-a-cursor", MaxEvents: 10})
	require.Error(t, err)
	otherEpoch, err := a.Query(ctx, &QueryReq{Cursor: EncodeCursor("deadbeef", 3), MaxEvents: 10})
	require.NoError(t, err)
	require.True(t, otherEpoch.Truncated)

	// Restart: a fresh actor over the same persisted state keeps epoch and sequence continuity.
	restarted := newTestJournalActor(sm, func() time.Time { return now })
	afterRestart, err := restarted.Query(ctx, &QueryReq{MaxEvents: 10})
	require.NoError(t, err)
	require.Empty(t, afterRestart.Entries, "a null cursor bootstraps from the tail with no events")
	require.Equal(t, tail.JournalEpoch, afterRestart.JournalEpoch)
	require.Equal(t, EncodeCursor(tail.JournalEpoch, tailCursor.Seq), afterRestart.Cursor)

	next := appendOne(t, restarted, "evt-after-restart", "sofa.run.state_changed", now)
	require.EqualValues(t, tailCursor.Seq+1, next.Entries[0].Seq)

	// Age eviction: a 73h-old entry is dropped on the next append.
	aged := newTestJournalActor(newMemoryStateManager(), func() time.Time { return now })
	appendOne(t, aged, "evt-ancient", "sofa.run.state_changed", now.Add(-MaxJournalAge-time.Hour))
	fresh := appendOne(t, aged, "evt-fresh", "sofa.run.state_changed", now)
	agedTail, err := DecodeCursor(fresh.Cursor)
	require.NoError(t, err)
	require.EqualValues(t, 2, agedTail.Seq)
	agedPage, err := aged.Query(ctx, &QueryReq{Cursor: EncodeCursor(fresh.JournalEpoch, 0), MaxEvents: 10})
	require.NoError(t, err)
	require.True(t, agedPage.Truncated)
	require.Len(t, agedPage.Entries, 1)
	require.Equal(t, "evt-fresh", agedPage.Entries[0].EventID)
}

// appendTail drives one Append and decodes the returned cursor, which every implementation must
// answer with the current log tail.
func appendTail(t *testing.T, client JournalClient, req *AppendReq) (*AppendResp, CursorParts) {
	t.Helper()
	resp, err := client.Append(context.Background(), req)
	require.NoError(t, err)
	require.NotEmpty(t, resp.Cursor, "an append response always carries a usable cursor")
	tail, err := DecodeCursor(resp.Cursor)
	require.NoError(t, err)
	require.Equal(t, resp.JournalEpoch, tail.Epoch)
	return resp, tail
}

func retainedCount(t *testing.T, client JournalClient, epoch string) int {
	t.Helper()
	page, err := client.Query(context.Background(), &QueryReq{Cursor: EncodeCursor(epoch, 0), MaxEvents: MaxPollEvents})
	require.NoError(t, err)
	require.False(t, page.Truncated)
	return len(page.Entries)
}

// TestAppend_EmptyBatchReturnsTailCursor pins the regression from QC-001: a valid append request
// with no entries must answer with the current tail instead of panicking on out[len(out)-1].
func TestAppend_EmptyBatchReturnsTailCursor(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 7, 28, 10, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	journals := map[string]func(t *testing.T) JournalClient{
		"actor": func(t *testing.T) JournalClient {
			t.Helper()
			return newTestJournalActor(newMemoryStateManager(), clock)
		},
		"memory": func(t *testing.T) JournalClient {
			t.Helper()
			m := NewMemoryJournal()
			m.SetClock(clock)
			return m
		},
	}

	for name, newJournal := range journals {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			client := newJournal(t)

			// A nil batch on a never-written journal yields sequence 0, not an underflow.
			resp, tail := appendTail(t, client, &AppendReq{})
			require.Empty(t, resp.Entries)
			require.Zero(t, tail.Seq)
			epoch := resp.JournalEpoch
			require.NotEmpty(t, epoch)

			// An empty non-nil batch is the expected shape after ingestor candidate filtering.
			resp, tail = appendTail(t, client, &AppendReq{Entries: []AppendEntry{}})
			require.Empty(t, resp.Entries)
			require.Equal(t, epoch, resp.JournalEpoch, "an empty append must not rotate the epoch")
			require.Zero(t, tail.Seq)
			require.Zero(t, retainedCount(t, client, epoch), "an empty append must not grow the journal")

			seeded := appendOneGeneric(t, client, "evt-seed", "sofa.run.state_changed", now)
			require.EqualValues(t, 1, seeded.Entries[0].Seq)

			// Empty batches on a live journal are pure reads that report the existing tail.
			for _, req := range []*AppendReq{{}, {Entries: []AppendEntry{}}} {
				resp, tail = appendTail(t, client, req)
				require.Empty(t, resp.Entries)
				require.Equal(t, epoch, resp.JournalEpoch)
				require.EqualValues(t, 1, tail.Seq)
				require.Equal(t, 1, retainedCount(t, client, epoch))
			}

			// A batch that is entirely duplicates appends nothing but still answers at the tail.
			duplicate := AppendEntry{EventID: "evt-seed", Name: "sofa.run.state_changed", Timestamp: now}
			resp, tail = appendTail(t, client, &AppendReq{Entries: []AppendEntry{duplicate, duplicate}})
			require.Len(t, resp.Entries, 2)
			require.EqualValues(t, 1, resp.Entries[0].Seq)
			require.EqualValues(t, 1, resp.Entries[1].Seq)
			require.EqualValues(t, 1, tail.Seq)
			require.Equal(t, 1, retainedCount(t, client, epoch), "duplicates must not grow the journal")

			// The tail cursor round-trips: polling after it returns nothing.
			page, err := client.Query(context.Background(), &QueryReq{Cursor: resp.Cursor, MaxEvents: 10})
			require.NoError(t, err)
			require.Empty(t, page.Entries)
			require.Equal(t, resp.Cursor, page.Cursor)
		})
	}
}

func appendOneGeneric(t *testing.T, client JournalClient, eventID, name string, ts time.Time) *AppendResp {
	t.Helper()
	resp, err := client.Append(context.Background(), &AppendReq{Entries: []AppendEntry{{
		EventID:   eventID,
		Name:      name,
		Namespace: "default",
		RunID:     "run_1",
		Timestamp: ts,
		Data:      json.RawMessage(`{"run_id":"run_1"}`),
	}}})
	require.NoError(t, err)
	require.Len(t, resp.Entries, 1)
	return resp
}

// TestAppend_RejectedBatchIsAtomic pins the QC-004 parity rule: a batch containing one invalid
// candidate is rejected as a whole, so neither implementation may keep the valid prefix, burn a
// sequence number or bypass the trailing eviction.
func TestAppend_RejectedBatchIsAtomic(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 7, 28, 11, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	cases := []struct {
		name   string
		client JournalClient
	}{
		{"actor", newTestJournalActor(newMemoryStateManager(), clock)},
		{"memory", NewMemoryJournal()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if memory, ok := tc.client.(*MemoryJournal); ok {
				memory.SetClock(clock)
			}
			first, firstTail := appendTail(t, tc.client, &AppendReq{Entries: []AppendEntry{{
				EventID: "evt-valid", Name: "sofa.run.state_changed", Timestamp: now,
			}}})
			require.Len(t, first.Entries, 1)
			before := retainedCount(t, tc.client, first.JournalEpoch)

			// A valid item followed by a candidate missing EventID must not commit the prefix.
			_, err := tc.client.Append(ctx, &AppendReq{Entries: []AppendEntry{
				{EventID: "evt-partial", Name: "sofa.run.state_changed", Timestamp: now},
				{EventID: "", Name: "sofa.run.state_changed", Timestamp: now},
			}})
			require.Error(t, err)

			page, err := tc.client.Query(ctx, &QueryReq{Cursor: EncodeCursor(first.JournalEpoch, 0), MaxEvents: MaxPollEvents})
			require.NoError(t, err)
			require.Len(t, page.Entries, before, "a rejected batch must not add entries")
			for _, entry := range page.Entries {
				require.NotEqual(t, "evt-partial", entry.EventID, "a rejected batch must not commit its valid prefix")
			}

			// The failed candidate must not have consumed a sequence number either.
			after, afterTail := appendTail(t, tc.client, &AppendReq{Entries: []AppendEntry{{
				EventID: "evt-after-reject", Name: "sofa.run.state_changed", Timestamp: now,
			}}})
			require.Len(t, after.Entries, 1)
			require.Equal(t, firstTail.Seq+1, afterTail.Seq, "a rejected batch must not burn a sequence")
			require.Equal(t, "evt-after-reject", after.Entries[0].EventID)
		})
	}
}
