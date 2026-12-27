package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	daprclient "github.com/dapr/go-sdk/client"
	"github.com/lonegunmanb/sofa/nib/client"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TestEventJournalAdversarial covers the five probes across the real store entrypoints.
// Probe 1: Memory subscription saturation and close; File append after replacement.
// Probe 2: EventID release after eviction and Dapr payload quota.
// Probe 3: JSONL restart with numbered cursors and Dapr visibility after ETag changes.
// Probe 4: Torn/corrupt JSONL and Dapr stale writes, cancellation, and rollback.
// Probe 5: File bytes and request arguments through the SDK provider constructor.
func TestEventJournalAdversarial(t *testing.T) {
	t.Run("gap", testJournalGapBoundaries)
	t.Run("restore", testJournalRestore)
	t.Run("append", testJournalAppendContract)
	t.Run("filters", testJournalFilters)
	t.Run("limits", testJournalPageLimits)
	t.Run("subscribe", testMemoryJournalSubscription)
	t.Run("file restart", testFileJournalRestart)
	t.Run("file compaction", testFileJournalCompaction)
	t.Run("file recovery", testFileJournalRecovery)
	t.Run("dapr provider", testDaprJournalProvider)
	t.Run("dapr retries", testDaprJournalRetryBudget)
	t.Run("dapr interleaving", testDaprJournalInterleaving)
	t.Run("dapr visibility", testDaprJournalVisibility)
	t.Run("dapr payload", testDaprJournalPayload)
}

func journalTestNow() time.Time {
	return time.Date(2026, 12, 27, 0, 0, 0, 0, time.FixedZone("fixture", 3600))
}

func journalTestConfig() EventJournalConfig {
	return EventJournalConfig{Clock: journalTestNow}
}

func journalTestEvent(id string) client.JournalEvent {
	return client.JournalEvent{EventID: id, Type: "task.status_changed", Payload: json.RawMessage(`{"status":"ready"}`)}
}

type journalAppendResult struct {
	event    client.JournalEvent
	inserted bool
	err      error
}

func journalAppend(ctx context.Context, s EventJournalStore, ev client.JournalEvent) journalAppendResult {
	stored, inserted, err := s.Append(ctx, ev)
	return journalAppendResult{stored, inserted, err}
}

func requireJournalInsert(t *testing.T, got journalAppendResult, cursor uint64, id string) {
	t.Helper()
	require.NoError(t, got.err)
	require.True(t, got.inserted)
	require.Equal(t, cursor, got.event.Cursor)
	require.Equal(t, id, got.event.EventID)
}

func requireJournalReplay(t *testing.T, got journalAppendResult, original client.JournalEvent) {
	t.Helper()
	require.NoError(t, got.err)
	require.False(t, got.inserted)
	require.Equal(t, original, got.event)
}

func requireJournalPage(t *testing.T, page client.EventPage, earliest, next uint64, gap bool, cursors ...uint64) {
	t.Helper()
	require.Equal(t, earliest, page.EarliestCursor)
	require.Equal(t, next, page.NextCursor)
	require.Equal(t, gap, page.Gap)
	require.NotNil(t, page.Events)
	require.Len(t, page.Events, len(cursors))
	for i, cursor := range cursors {
		require.Equal(t, cursor, page.Events[i].Cursor, "event at index %d", i)
	}
}

func requireJournalRecord(t *testing.T, ev client.JournalEvent, cursor uint64, id string) {
	t.Helper()
	require.Equal(t, cursor, ev.Cursor)
	require.Equal(t, id, ev.EventID)
}

func journalList(t *testing.T, s EventJournalStore, query EventJournalQuery) client.EventPage {
	t.Helper()
	page, err := s.ListAfter(t.Context(), query)
	require.NoError(t, err)
	return page
}

func testJournalGapBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		capacity, seed        int
		expire                bool
		after, earliest, next uint64
		gap                   bool
		cursors               []uint64
	}{
		{"fresh", 3, 0, false, 1, 0, 1, false, nil},
		{"unpruned", 3, 3, false, 1, 1, 3, false, []uint64{2, 3}},
		{"pruned adjacent", 2, 4, false, 2, 3, 4, false, []uint64{3, 4}},
		{"pruned gap", 2, 4, false, 1, 3, 4, true, []uint64{3, 4}},
		{"pruned zero", 2, 4, false, 0, 3, 4, false, []uint64{3, 4}},
		{"expired adjacent", 3, 3, true, 3, 4, 3, false, nil},
		{"expired gap", 3, 3, true, 2, 4, 3, true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := journalTestNow()
			ring := newJournalRing(EventJournalConfig{MaxEvents: tc.capacity, MaxAge: time.Hour, Clock: func() time.Time { return now }})
			seeds := make([]journalAppendResult, tc.seed)
			for i := range seeds {
				ev, inserted, err := ring.append(journalTestEvent(fmt.Sprintf("seed-%d", i+1)))
				seeds[i] = journalAppendResult{ev, inserted, err}
			}
			if tc.expire {
				now = now.Add(2 * time.Hour)
			}
			page := ring.listAfter(EventJournalQuery{Filter: client.EventFilter{AfterCursor: tc.after}})
			for i, seed := range seeds {
				requireJournalInsert(t, seed, uint64(i+1), fmt.Sprintf("seed-%d", i+1))
			}
			requireJournalPage(t, page, tc.earliest, tc.next, tc.gap, tc.cursors...)
		})
	}
}

func testJournalRestore(t *testing.T) {
	ring := newJournalRing(journalTestConfig())
	persisted := journalNumberedEvent("restored", 7)
	ring.restore(persisted)
	page := ring.listAfter(EventJournalQuery{})
	requireJournalPage(t, page, 7, 7, false, 7)
	require.Equal(t, persisted, page.Events[0])
	ev, inserted, err := ring.append(journalTestEvent("restored"))
	requireJournalReplay(t, journalAppendResult{ev, inserted, err}, persisted)
	ev, inserted, err = ring.append(journalTestEvent("new"))
	requireJournalInsert(t, journalAppendResult{ev, inserted, err}, 8, "new")
}

func testJournalAppendContract(t *testing.T) {
	now := journalTestNow()
	store := NewMemoryEventJournalStore(EventJournalConfig{MaxEvents: 1, MaxAge: time.Hour, Clock: func() time.Time { return now }})
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	ev := journalTestEvent(" same ")
	ev.Type, ev.Namespace = " task.status_changed ", " ops "
	ev.Timestamp = now.Add(-2 * time.Hour)
	first := journalAppend(t.Context(), store, ev)
	requireJournalInsert(t, first, 1, "same")
	require.Equal(t, "task.status_changed", first.event.Type)
	require.Equal(t, "ops", first.event.Namespace)
	require.True(t, first.event.Timestamp.Equal(ev.Timestamp))
	requireJournalReplay(t, journalAppend(t.Context(), store, journalTestEvent("same")), first.event)
	other := journalAppend(t.Context(), store, journalTestEvent("other"))
	requireJournalInsert(t, other, 2, "other")
	require.Same(t, time.UTC, other.event.Timestamp.Location())
	require.Equal(t, now.UTC(), other.event.Timestamp)
	requireJournalInsert(t, journalAppend(t.Context(), store, journalTestEvent("same")), 3, "same")

	now = now.Add(2 * time.Hour)
	requireJournalPage(t, journalList(t, store, EventJournalQuery{}), 4, 3, false)
	blankType := journalTestEvent("invalid-type")
	blankType.Type = " \t"
	for _, invalid := range []client.JournalEvent{journalTestEvent(" \t"), blankType} {
		rejected := journalAppend(t.Context(), store, invalid)
		require.Error(t, rejected.err)
		require.False(t, rejected.inserted)
	}
	requireJournalInsert(t, journalAppend(t.Context(), store, journalTestEvent("same")), 4, "same")
	// "other" was still fresh when the third append evicted it on capacity.
	requireJournalInsert(t, journalAppend(t.Context(), store, journalTestEvent("other")), 5, "other")
}

func testJournalFilters(t *testing.T) {
	match := journalTestEvent("visible")
	match.Namespace, match.Service = "ops", "queue"
	match.OwnerKind, match.OwnerID, match.RunID, match.TaskID = "team", "owner", "run", "task"
	t.Run("field and ACL before limit", func(t *testing.T) {
		store := NewMemoryEventJournalStore(journalTestConfig())
		t.Cleanup(func() { require.NoError(t, store.Close()) })
		rows := []client.JournalEvent{match, match, match, match}
		rows[0].EventID, rows[0].Namespace = "wrong-filter", "other"
		rows[1].EventID, rows[3].EventID = "denied-first", "denied-last"
		seeds := make([]journalAppendResult, len(rows))
		for i, row := range rows {
			seeds[i] = journalAppend(t.Context(), store, row)
		}
		query := EventJournalQuery{Filter: client.EventFilter{Namespace: "ops", Limit: 1}, Allow: func(ev client.JournalEvent) bool {
			return ev.EventID == "visible" || ev.EventID == "wrong-filter"
		}}
		page, err := store.ListAfter(t.Context(), query)
		for i, seed := range seeds {
			requireJournalInsert(t, seed, uint64(i+1), rows[i].EventID)
		}
		require.NoError(t, err)
		requireJournalPage(t, page, 1, 3, false, 3)
		require.Equal(t, "visible", page.Events[0].EventID)
		query.Filter.AfterCursor = page.NextCursor
		requireJournalPage(t, journalList(t, store, query), 1, 4, false)
	})
	t.Run("each dimension", func(t *testing.T) { testJournalFilterDimensions(t, match) })
}

func testJournalFilterDimensions(t *testing.T, match client.JournalEvent) {
	filter := client.EventFilter{Namespace: match.Namespace, Service: match.Service, OwnerKind: match.OwnerKind,
		OwnerID: match.OwnerID, RunID: match.RunID, TaskID: match.TaskID, Types: []string{"different.type", match.Type}}
	for _, tc := range []struct {
		name   string
		change func(*client.JournalEvent)
	}{
		{"namespace", func(ev *client.JournalEvent) { ev.Namespace = "other" }},
		{"service", func(ev *client.JournalEvent) { ev.Service = "other" }},
		{"owner kind", func(ev *client.JournalEvent) { ev.OwnerKind = "other" }},
		{"owner ID", func(ev *client.JournalEvent) { ev.OwnerID = "other" }},
		{"run ID", func(ev *client.JournalEvent) { ev.RunID = "other" }},
		{"task ID", func(ev *client.JournalEvent) { ev.TaskID = "other" }},
		{"types", func(ev *client.JournalEvent) { ev.Type = "other" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := NewMemoryEventJournalStore(journalTestConfig())
			t.Cleanup(func() { require.NoError(t, store.Close()) })
			nonmatch := match
			nonmatch.EventID = "wrong-dimension"
			tc.change(&nonmatch)
			rejected := journalAppend(t.Context(), store, nonmatch)
			accepted := journalAppend(t.Context(), store, match)
			page, err := store.ListAfter(t.Context(), EventJournalQuery{Filter: filter})
			requireJournalInsert(t, rejected, 1, nonmatch.EventID)
			requireJournalInsert(t, accepted, 2, match.EventID)
			require.NoError(t, err)
			requireJournalPage(t, page, 1, 2, false, 2)
			require.Equal(t, match.EventID, page.Events[0].EventID)
		})
	}
}

func testJournalPageLimits(t *testing.T) {
	store := NewMemoryEventJournalStore(journalTestConfig())
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	seeds := make([]journalAppendResult, 501)
	for i := range seeds {
		seeds[i] = journalAppend(t.Context(), store, journalTestEvent(fmt.Sprintf("seed-%d", i+1)))
	}
	defaults, defaultErr := store.ListAfter(t.Context(), EventJournalQuery{})
	capped, cappedErr := store.ListAfter(t.Context(), EventJournalQuery{Filter: client.EventFilter{Limit: 501}})
	for i, seed := range seeds {
		requireJournalInsert(t, seed, uint64(i+1), fmt.Sprintf("seed-%d", i+1))
	}
	require.NoError(t, defaultErr)
	require.NoError(t, cappedErr)
	for _, tc := range []struct {
		page client.EventPage
		want int
	}{{defaults, 100}, {capped, 500}} {
		cursors := make([]uint64, tc.want)
		for i := range cursors {
			cursors[i] = uint64(i + 1)
		}
		requireJournalPage(t, tc.page, 1, uint64(tc.want), false, cursors...)
		for i, ev := range tc.page.Events {
			require.Equal(t, seeds[i].event.EventID, ev.EventID)
		}
	}
}

const journalHangGuard = 5 * time.Second

func journalBoundedAppend(t *testing.T, s EventJournalStore, ev client.JournalEvent) journalAppendResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), journalHangGuard)
	defer cancel()
	done := make(chan journalAppendResult, 1)
	go func() { done <- journalAppend(ctx, s, ev) }()
	select {
	case outcome := <-done:
		return outcome
	case <-ctx.Done():
		t.Fatalf("append of %q did not complete: %v", ev.EventID, ctx.Err())
		return journalAppendResult{}
	}
}

func requireJournalWake(t *testing.T, wake <-chan struct{}) {
	t.Helper()
	select {
	case _, open := <-wake:
		require.True(t, open, "subscription closed instead of waking")
	case <-time.After(journalHangGuard):
		t.Fatal("missing subscription wakeup")
	}
}

func requireClosedJournalSubscription(t *testing.T, wake <-chan struct{}) {
	t.Helper()
	deadline := time.After(journalHangGuard)
	for {
		select {
		case _, open := <-wake:
			if !open {
				return
			}
		case <-deadline:
			t.Fatal("subscription still open after draining buffered wakeups")
		}
	}
}

func drainJournalWakeups(wake <-chan struct{}) {
	for {
		select {
		case _, open := <-wake:
			if !open {
				return
			}
		default:
			return
		}
	}
}

func testMemoryJournalSubscription(t *testing.T) {
	store := NewMemoryEventJournalStore(journalTestConfig())
	a, unsubscribeA := store.Subscribe()
	b, _ := store.Subscribe()
	first := journalBoundedAppend(t, store, journalTestEvent("first"))
	requireJournalInsert(t, first, 1, "first")
	requireJournalWake(t, a)
	requireJournalWake(t, b)
	requireJournalInsert(t, journalBoundedAppend(t, store, journalTestEvent("second")), 2, "second")
	requireJournalWake(t, b)
	requireJournalInsert(t, journalBoundedAppend(t, store, journalTestEvent("third")), 3, "third")
	requireJournalWake(t, b)
	unsubscribeA()
	drainJournalWakeups(a)
	requireJournalInsert(t, journalBoundedAppend(t, store, journalTestEvent("fourth")), 4, "fourth")
	requireJournalWake(t, b)
	select {
	case _, open := <-a:
		require.False(t, open, "unsubscribed reader received a new wake")
	default:
	}
	requireJournalInsert(t, journalBoundedAppend(t, store, journalTestEvent("fifth")), 5, "fifth")
	require.NoError(t, store.Close())
	require.NoError(t, store.Close())
	requireClosedJournalSubscription(t, b)
}

func journalOpenFile(t *testing.T, path string, cfg EventJournalConfig) *FileEventJournalStore {
	t.Helper()
	store, err := NewFileEventJournalStore(path, cfg)
	require.NoError(t, err)
	require.NotNil(t, store)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	return store
}

func journalReadFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return data
}

func journalEventLine(t *testing.T, ev client.JournalEvent) []byte {
	t.Helper()
	raw, err := json.Marshal(ev)
	require.NoError(t, err)
	return append(raw, '\n')
}

func journalNumberedEvent(id string, cursor uint64) client.JournalEvent {
	ev := journalTestEvent(id)
	ev.Cursor, ev.Timestamp = cursor, journalTestNow().UTC()
	return ev
}

func journalJSONLLines(t *testing.T, data []byte) [][]byte {
	t.Helper()
	require.True(t, bytes.HasSuffix(data, []byte("\n")), "JSONL must end with a newline")
	return bytes.Split(data[:len(data)-1], []byte("\n"))
}

func requireJournalEventLine(t *testing.T, line []byte, cursor uint64, id string) {
	t.Helper()
	var ev client.JournalEvent
	require.NoError(t, json.Unmarshal(line, &ev))
	requireJournalRecord(t, ev, cursor, id)
	require.Equal(t, "task.status_changed", ev.Type)
	require.Equal(t, journalTestNow().UTC(), ev.Timestamp)
	require.JSONEq(t, `{"status":"ready"}`, string(ev.Payload))
}

func testFileJournalRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	cfg := journalTestConfig()
	cfg.MaxEvents = 2
	store := journalOpenFile(t, path, cfg)
	wake, _ := store.Subscribe()
	one := journalAppend(t.Context(), store, journalTestEvent("one"))
	requireJournalInsert(t, one, 1, "one")
	two := journalAppend(t.Context(), store, journalTestEvent("two"))
	requireJournalInsert(t, two, 2, "two")
	requireJournalInsert(t, journalAppend(t.Context(), store, journalTestEvent("three")), 3, "three")
	lines := journalJSONLLines(t, journalReadFile(t, path))
	require.Len(t, lines, 3)
	for i, id := range []string{"one", "two", "three"} {
		requireJournalEventLine(t, lines[i], uint64(i+1), id)
	}
	info, err := os.Stat(path)
	require.NoError(t, err)
	if runtime.GOOS != "windows" {
		require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}
	old := store.file
	require.NotNil(t, old)
	_, err = old.Stat()
	require.NoError(t, err)
	require.NoError(t, store.Close())
	require.NoError(t, store.Close())
	// Sync checks the Go descriptor state; Stat can return an invalid handle on Windows.
	require.ErrorIs(t, old.Sync(), os.ErrClosed, "append descriptor after Close")
	requireClosedJournalSubscription(t, wake)

	reopened := journalOpenFile(t, path, cfg)
	page := journalList(t, reopened, EventJournalQuery{})
	requireJournalPage(t, page, 2, 3, false, 2, 3)
	requireJournalRecord(t, page.Events[0], 2, "two")
	requireJournalRecord(t, page.Events[1], 3, "three")
	requireJournalReplay(t, journalAppend(t.Context(), reopened, journalTestEvent("two")), two.event)
	requireJournalInsert(t, journalAppend(t.Context(), reopened, journalTestEvent("four")), 4, "four")
}

func requireJournalFileMeta(t *testing.T, line []byte, earliest, last uint64) {
	t.Helper()
	var meta struct {
		Marker   bool   `json:"_meta"`
		Version  int    `json:"version"`
		Earliest uint64 `json:"earliest_cursor"`
		Last     uint64 `json:"last_cursor"`
	}
	require.NoError(t, json.Unmarshal(line, &meta))
	require.True(t, meta.Marker)
	require.Equal(t, 1, meta.Version)
	require.Equal(t, earliest, meta.Earliest)
	require.Equal(t, last, meta.Last)
}

func testFileJournalCompaction(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	cfg := journalTestConfig()
	cfg.MaxEvents = 1
	fixture := journalEventLine(t, journalNumberedEvent("retained", 999))
	require.NoError(t, os.WriteFile(path, fixture, 0o600))
	store := journalOpenFile(t, path, cfg)
	store.droppedLines = 998 // Prime the threshold without 998 additional writes and fsyncs.
	attempts := 0
	var old *os.File
	store.renameFile = func(from, to string) error {
		attempts++
		require.NotNil(t, old, "replacement started before the 1,000th drop")
		require.ErrorIs(t, old.Sync(), os.ErrClosed, "append descriptor at replace attempt %d", attempts)
		require.Nil(t, store.file)
		require.Equal(t, path, to)
		require.Equal(t, filepath.Dir(path), filepath.Dir(from))
		if attempts == 1 {
			return &os.LinkError{Op: "rename", Old: from, New: to, Err: os.ErrPermission}
		}
		return os.Rename(from, to)
	}
	below := journalAppend(t.Context(), store, journalTestEvent("below"))
	requireJournalInsert(t, below, 1000, "below")
	require.Zero(t, attempts)
	require.Equal(t, 999, store.droppedLines)
	lines := journalJSONLLines(t, journalReadFile(t, path))
	require.Len(t, lines, 2)
	require.Equal(t, fixture[:len(fixture)-1], lines[0])
	requireJournalEventLine(t, lines[1], 1000, "below")
	old = store.file
	require.NotNil(t, old)
	requireJournalInsert(t, journalAppend(t.Context(), store, journalTestEvent("at")), 1001, "at")
	require.Equal(t, 2, attempts, "one transient failure and one successful retry")
	require.NotNil(t, store.file)
	require.NotSame(t, old, store.file)
	lines = journalJSONLLines(t, journalReadFile(t, path))
	require.Len(t, lines, 2)
	requireJournalFileMeta(t, lines[0], 1001, 1001)
	requireJournalEventLine(t, lines[1], 1001, "at")

	requireJournalInsert(t, journalAppend(t.Context(), store, journalTestEvent("after")), 1002, "after")
	require.NoError(t, store.Close())
	reopened := journalOpenFile(t, path, cfg)
	page := journalList(t, reopened, EventJournalQuery{})
	requireJournalPage(t, page, 1002, 1002, false, 1002)
	requireJournalRecord(t, page.Events[0], 1002, "after")
	lines = journalJSONLLines(t, journalReadFile(t, path))
	require.Len(t, lines, 3)
	requireJournalFileMeta(t, lines[0], 1001, 1001)
	requireJournalEventLine(t, lines[2], 1002, "after")
}

func testFileJournalRecovery(t *testing.T) {
	good := journalEventLine(t, journalNumberedEvent("完了-é", 7))
	next := journalEventLine(t, journalNumberedEvent("next", 8))
	t.Run("torn tails", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			tail []byte
		}{
			{"partial JSON", []byte(`{"cursor":8,"event_id":"truncated`)},
			{"complete JSON without newline", bytes.TrimSuffix(next, []byte("\n"))},
		} {
			t.Run(tc.name, func(t *testing.T) { testFileJournalTornTail(t, good, tc.tail) })
		}
	})
	t.Run("terminated bad records", func(t *testing.T) {
		t.Run("interior corruption", func(t *testing.T) {
			middle := []byte("{bad json}\n")
			testFileJournalRejectedFile(t, bytes.Join([][]byte{good, middle, next}, nil))
		})
		t.Run("record exceeds 4 MiB", func(t *testing.T) {
			ev := journalNumberedEvent("oversized", 7)
			ev.Payload = journalStringPayload(4 << 20)
			oversized := journalEventLine(t, ev)
			require.Greater(t, len(oversized)-1, 4<<20)
			require.True(t, json.Valid(oversized))
			testFileJournalRejectedFile(t, bytes.Join([][]byte{oversized, next}, nil))
		})
	})
}

func testFileJournalTornTail(t *testing.T, good, tail []byte) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	require.False(t, bytes.HasSuffix(tail, []byte("\n")))
	require.NoError(t, os.WriteFile(path, bytes.Join([][]byte{good, tail}, nil), 0o600))
	cfg := journalTestConfig()
	recovered, err := NewFileEventJournalStore(path, cfg)
	if recovered != nil {
		t.Cleanup(func() { require.NoError(t, recovered.Close()) })
	}
	require.NoError(t, err)
	require.NotNil(t, recovered)
	require.Equal(t, good, journalReadFile(t, path))
	page := journalList(t, recovered, EventJournalQuery{})
	requireJournalPage(t, page, 7, 7, false, 7)
	requireJournalRecord(t, page.Events[0], 7, "完了-é")
	requireJournalInsert(t, journalAppend(t.Context(), recovered, journalTestEvent("continued")), 8, "continued")
	require.NoError(t, recovered.Close())
	reopened := journalOpenFile(t, path, cfg)
	page = journalList(t, reopened, EventJournalQuery{})
	requireJournalPage(t, page, 7, 8, false, 7, 8)
	requireJournalRecord(t, page.Events[0], 7, "完了-é")
	requireJournalRecord(t, page.Events[1], 8, "continued")
}

func testFileJournalRejectedFile(t *testing.T, fixture []byte) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "corrupt.jsonl")
	require.NoError(t, os.WriteFile(path, fixture, 0o600))
	store, err := NewFileEventJournalStore(path, journalTestConfig())
	if store != nil {
		t.Cleanup(func() { require.NoError(t, store.Close()) })
	}
	require.Error(t, err)
	require.Equal(t, fixture, journalReadFile(t, path))
}

const (
	journalTestStateStore = "sofa-statestore"
	journalTestStateKey   = "nib:event-journal:v1"
)

// Two clients can share one committed snapshot. A beforeSave callback interleaves
// another store's complete Append between the first store's Get and Save, on the
// calling goroutine, without sleeps or mutation of the serialized snapshot.
type journalVersionedState struct {
	item     daprclient.StateItem
	revision int
}

type journalStateWrite struct {
	store string
	item  daprclient.SetStateItem
}

type journalStateFake struct {
	state      *journalVersionedState
	reads      []string
	writes     []journalStateWrite
	conflicts  int
	beforeSave func()
	onConflict func()
}

func (f *journalStateFake) GetState(ctx context.Context, store, key string) (*daprclient.StateItem, error) {
	snapshot := f.state.item
	f.reads = append(f.reads, snapshot.Etag)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if store != journalTestStateStore || key != journalTestStateKey {
		return nil, fmt.Errorf("unexpected GetState destination %q/%q", store, key)
	}
	snapshot.Value = bytes.Clone(snapshot.Value)
	return &snapshot, nil
}

func (f *journalStateFake) SaveBulkState(ctx context.Context, store string, items ...*daprclient.SetStateItem) error {
	if len(items) != 1 || items[0] == nil {
		return fmt.Errorf("expected one state item, got %d", len(items))
	}
	item := *items[0]
	item.Value = bytes.Clone(item.Value)
	if item.Etag != nil {
		tag := *item.Etag
		item.Etag = &tag
	}
	if item.Options != nil {
		options := *item.Options
		item.Options = &options
	}
	f.writes = append(f.writes, journalStateWrite{store, item})
	if err := ctx.Err(); err != nil {
		return err
	}
	if store != journalTestStateStore || item.Key != journalTestStateKey {
		return fmt.Errorf("unexpected SaveBulkState destination %q/%q", store, item.Key)
	}
	if f.beforeSave != nil {
		f.beforeSave()
	}
	current := f.state.item.Etag
	if (current == "" && item.Etag != nil) || (current != "" && (item.Etag == nil || item.Etag.Value != current)) {
		f.conflicts++
		if f.onConflict != nil {
			f.onConflict()
		}
		return fmt.Errorf("error saving state: %w", status.Error(codes.Aborted, "etag mismatch"))
	}
	f.state.revision++
	f.state.item = daprclient.StateItem{Key: item.Key, Value: bytes.Clone(item.Value), Etag: fmt.Sprintf("rev-%d", f.state.revision)}
	return nil
}

type journalSDKSpy struct {
	daprclient.Client
	state *journalStateFake
}

func (s *journalSDKSpy) GetState(ctx context.Context, store, key string, _ map[string]string) (*daprclient.StateItem, error) {
	return s.state.GetState(ctx, store, key)
}

func (s *journalSDKSpy) SaveBulkState(ctx context.Context, store string, items ...*daprclient.SetStateItem) error {
	return s.state.SaveBulkState(ctx, store, items...)
}

func testDaprJournalProvider(t *testing.T) {
	var ready daprclient.Client
	calls := 0
	store := NewDaprEventJournalStoreWithProvider(func() daprclient.Client { calls++; return ready }, journalTestConfig())
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	require.Zero(t, calls, "construction must not resolve an unavailable client")
	fake := &journalStateFake{state: &journalVersionedState{}}
	ready = &journalSDKSpy{state: fake}
	first := journalAppend(t.Context(), store, journalTestEvent("first"))
	require.Positive(t, calls)
	requireJournalInsert(t, first, 1, "first")
	require.Equal(t, []string{""}, fake.reads)
	require.Len(t, fake.writes, 1)
	write := fake.writes[0]
	require.Equal(t, journalTestStateStore, write.store)
	require.Equal(t, journalTestStateKey, write.item.Key)
	require.Nil(t, write.item.Etag)
	require.NotNil(t, write.item.Options)
	require.Equal(t, daprclient.StateConcurrencyFirstWrite, write.item.Options.Concurrency)
	require.Equal(t, daprclient.StateConsistencyStrong, write.item.Options.Consistency)

	tag := fake.state.item.Etag
	require.NotEmpty(t, tag)
	requireJournalInsert(t, journalAppend(t.Context(), store, journalTestEvent("second")), 2, "second")
	require.Equal(t, []string{"", tag}, fake.reads)
	require.Len(t, fake.writes, 2)
	require.Equal(t, &daprclient.ETag{Value: tag}, fake.writes[1].item.Etag)
}

func testDaprJournalRetryBudget(t *testing.T) {
	for _, tc := range []struct {
		name                string
		conflicts, attempts int
		cancel              bool
	}{
		{"success on attempt eight", 7, 8, false},
		{"exhausted after attempt eight", 8, 8, false},
		{"cancel after first stale save", 1, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := &journalVersionedState{}
			fake := &journalStateFake{state: state}
			rivalFake := &journalStateFake{state: state}
			store := NewDaprEventJournalStore(fake, journalTestConfig())
			rival := NewDaprEventJournalStore(rivalFake, journalTestConfig())
			t.Cleanup(func() { require.NoError(t, store.Close()); require.NoError(t, rival.Close()) })
			seed := journalAppend(t.Context(), rival, journalTestEvent("existing"))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.cancel {
				fake.onConflict = cancel
			}
			var competingAppends []journalAppendResult
			fake.beforeSave = func() {
				attempt := len(fake.writes)
				if attempt <= tc.conflicts {
					id := fmt.Sprintf("competitor-%d", attempt)
					competingAppends = append(competingAppends, journalAppend(t.Context(), rival, journalTestEvent(id)))
				}
			}
			outcome := journalAppend(ctx, store, journalTestEvent("retry"))
			requireJournalInsert(t, seed, 1, "existing")
			require.Len(t, competingAppends, tc.conflicts)
			for i, appendResult := range competingAppends {
				requireJournalInsert(t, appendResult, uint64(i+2), fmt.Sprintf("competitor-%d", i+1))
			}
			require.Equal(t, tc.conflicts, fake.conflicts)
			requireJournalAttemptETags(t, fake, tc.attempts)
			require.Len(t, rivalFake.writes, 1+tc.conflicts)
			switch {
			case tc.cancel:
				require.ErrorIs(t, outcome.err, context.Canceled)
				require.False(t, outcome.inserted)
			case tc.attempts == tc.conflicts:
				require.Error(t, outcome.err)
				require.False(t, outcome.inserted)
			default:
				requireJournalInsert(t, outcome, 9, "retry")
			}
		})
	}
}

func requireJournalAttemptETags(t *testing.T, fake *journalStateFake, attempts int) {
	t.Helper()
	require.Len(t, fake.reads, attempts)
	require.Len(t, fake.writes, attempts)
	for i, tag := range fake.reads {
		require.NotEmpty(t, tag)
		require.Equal(t, &daprclient.ETag{Value: tag}, fake.writes[i].item.Etag)
		if i > 0 {
			require.NotEqual(t, fake.reads[i-1], tag, "retry %d must read a new version", i+1)
		}
	}
}

func testDaprJournalInterleaving(t *testing.T) {
	for _, tc := range []struct {
		name, id  string
		duplicate bool
	}{
		{"same ID converges", "winner", true},
		{"distinct ID preserves winner", "retry", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := &journalVersionedState{}
			firstFake, winnerFake := &journalStateFake{state: state}, &journalStateFake{state: state}
			first := NewDaprEventJournalStore(firstFake, journalTestConfig())
			winner := NewDaprEventJournalStore(winnerFake, journalTestConfig())
			t.Cleanup(func() { require.NoError(t, first.Close()); require.NoError(t, winner.Close()) })
			seed := journalAppend(t.Context(), winner, journalTestEvent("existing"))
			var won journalAppendResult
			firstFake.beforeSave = func() {
				firstFake.beforeSave = nil
				won = journalAppend(t.Context(), winner, journalTestEvent("winner"))
			}
			got := journalAppend(t.Context(), first, journalTestEvent(tc.id))
			requireJournalInsert(t, seed, 1, "existing")
			requireJournalInsert(t, won, 2, "winner")
			require.Equal(t, 1, firstFake.conflicts)
			require.Len(t, firstFake.reads, 2)
			require.NotEqual(t, firstFake.reads[0], firstFake.reads[1])
			reader := NewDaprEventJournalStore(&journalStateFake{state: state}, journalTestConfig())
			t.Cleanup(func() { require.NoError(t, reader.Close()) })
			page := journalList(t, reader, EventJournalQuery{})
			if tc.duplicate {
				requireJournalReplay(t, got, won.event)
				require.Len(t, firstFake.writes, 1)
				requireJournalPage(t, page, 1, 2, false, 1, 2)
			} else {
				requireJournalInsert(t, got, 3, tc.id)
				requireJournalAttemptETags(t, firstFake, 2)
				requireJournalPage(t, page, 1, 3, false, 1, 2, 3)
				requireJournalRecord(t, page.Events[2], 3, tc.id)
			}
			requireJournalRecord(t, page.Events[0], 1, "existing")
			requireJournalRecord(t, page.Events[1], 2, "winner")
		})
	}
}

func testDaprJournalVisibility(t *testing.T) {
	state := &journalVersionedState{}
	readerFake, writerFake := &journalStateFake{state: state}, &journalStateFake{state: state}
	reader := NewDaprEventJournalStore(readerFake, journalTestConfig())
	writer := NewDaprEventJournalStore(writerFake, journalTestConfig())
	t.Cleanup(func() { require.NoError(t, reader.Close()); require.NoError(t, writer.Close()) })
	decodes := 0
	reader.onSnapshotDecode = func() { decodes++ }
	local := journalAppend(t.Context(), reader, journalTestEvent("local"))
	initialTag := state.item.Etag
	getsBeforeList, decodesBeforeList := len(readerFake.reads), decodes
	first, firstErr := reader.ListAfter(t.Context(), EventJournalQuery{})
	getsAfterFirst, decodesAfterFirst := len(readerFake.reads), decodes
	second, secondErr := reader.ListAfter(t.Context(), EventJournalQuery{})
	requireJournalInsert(t, local, 1, "local")
	require.NotEmpty(t, initialTag)
	require.NoError(t, firstErr)
	require.NoError(t, secondErr)
	require.Equal(t, getsBeforeList+1, getsAfterFirst)
	require.Equal(t, getsAfterFirst+1, len(readerFake.reads))
	require.Equal(t, []string{initialTag, initialTag}, readerFake.reads[getsBeforeList:])
	require.LessOrEqual(t, decodesAfterFirst-decodesBeforeList, 1, "append may already have primed the cache")
	require.Equal(t, decodesAfterFirst, decodes)
	for _, page := range []client.EventPage{first, second} {
		requireJournalPage(t, page, 1, 1, false, 1)
		requireJournalRecord(t, page.Events[0], 1, "local")
	}

	requireJournalInsert(t, journalAppend(t.Context(), writer, journalTestEvent("remote")), 2, "remote")
	remoteTag := state.item.Etag
	require.NotEqual(t, initialTag, remoteTag)
	delta := journalList(t, reader, EventJournalQuery{Filter: client.EventFilter{AfterCursor: 1}})
	require.Equal(t, decodesAfterFirst+1, decodes)
	requireJournalPage(t, delta, 1, 2, false, 2)
	requireJournalRecord(t, delta.Events[0], 2, "remote")
	all := journalList(t, reader, EventJournalQuery{})
	require.Equal(t, []string{remoteTag, remoteTag}, readerFake.reads[getsAfterFirst+1:])
	require.Equal(t, decodesAfterFirst+1, decodes)
	requireJournalPage(t, all, 1, 2, false, 1, 2)
	requireJournalRecord(t, all.Events[0], 1, "local")
	requireJournalRecord(t, all.Events[1], 2, "remote")
}

func journalStringPayload(size int) json.RawMessage {
	return json.RawMessage(`"` + strings.Repeat("x", size) + `"`)
}

func testDaprJournalPayload(t *testing.T) {
	t.Run("zero config uses 3 MiB and preserves state on rejection", testDaprJournalDefaultPayloadLimit)
	t.Run("prune old rows to fit new row", testDaprJournalPayloadPruning)
}

func testDaprJournalDefaultPayloadLimit(t *testing.T) {
	state := &journalVersionedState{}
	fake := &journalStateFake{state: state}
	store := NewDaprEventJournalStore(fake, journalTestConfig())
	large := journalTestEvent("large")
	large.Payload = journalStringPayload(3 << 20)
	require.Greater(t, len(large.Payload), 3<<20)
	require.True(t, json.Valid(large.Payload))
	empty := journalBoundedAppend(t, store, large)
	require.ErrorIs(t, empty.err, ErrEventPayloadTooLarge)
	require.False(t, empty.inserted)
	require.Empty(t, fake.writes)
	require.Empty(t, state.item.Etag)
	requireJournalInsert(t, journalAppend(t.Context(), store, journalTestEvent("small")), 1, "small")
	require.Len(t, fake.writes, 1)
	previous := bytes.Clone(state.item.Value)
	tag := state.item.Etag
	populated := journalBoundedAppend(t, store, large)
	require.ErrorIs(t, populated.err, ErrEventPayloadTooLarge)
	require.False(t, populated.inserted)
	require.Len(t, fake.writes, 1)
	require.Equal(t, previous, state.item.Value)
	require.Equal(t, tag, state.item.Etag)
	requireJournalInsert(t, journalAppend(t.Context(), store, journalTestEvent("next")), 2, "next")
	require.NoError(t, store.Close())
}

func testDaprJournalPayloadPruning(t *testing.T) {
	cfg := journalTestConfig()
	cfg.MaxPayloadBytes = 1024
	state := &journalVersionedState{}
	fake := &journalStateFake{state: state}
	store := NewDaprEventJournalStore(fake, cfg)
	old, newEvent := journalTestEvent("old"), journalTestEvent("new")
	old.Payload, newEvent.Payload = journalStringPayload(640), journalStringPayload(640)
	require.Greater(t, len(old.Payload)+len(newEvent.Payload), cfg.MaxPayloadBytes)
	first := journalBoundedAppend(t, store, old)
	requireJournalInsert(t, first, 1, "old")
	require.Len(t, fake.writes, 1)
	require.LessOrEqual(t, len(state.item.Value), cfg.MaxPayloadBytes)
	requireJournalInsert(t, journalBoundedAppend(t, store, newEvent), 2, "new")
	require.Len(t, fake.writes, 2)
	require.LessOrEqual(t, len(state.item.Value), cfg.MaxPayloadBytes)
	reader := NewDaprEventJournalStore(&journalStateFake{state: state}, cfg)
	t.Cleanup(func() { require.NoError(t, reader.Close()) })
	page := journalList(t, reader, EventJournalQuery{})
	requireJournalPage(t, page, 2, 2, false, 2)
	requireJournalRecord(t, page.Events[0], 2, "new")
	require.Equal(t, newEvent.Payload, page.Events[0].Payload)
	require.NoError(t, store.Close())
}

func TestEventJournalRegressionFileRestartRetention(t *testing.T) {
	t.Run("reaccepted event id", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "events.jsonl")
		cfg := journalTestConfig()
		cfg.MaxEvents = 1
		store := journalOpenFile(t, path, cfg)
		for i, id := range []string{"A", "B", "A"} {
			requireJournalInsert(t, journalAppend(t.Context(), store, journalTestEvent(id)), uint64(i+1), id)
		}
		expected := journalList(t, store, EventJournalQuery{}).Events[0]
		require.Equal(t, uint64(3), expected.Cursor)
		require.NoError(t, store.Close())
		reopened := journalOpenFile(t, path, cfg)
		requireJournalPage(t, journalList(t, reopened, EventJournalQuery{}), 3, 3, false, 3)
		requireJournalReplay(t, journalAppend(t.Context(), reopened, journalTestEvent("A")), expected)
	})
	t.Run("no resurrection and monotonic gap", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "events.jsonl")
		now := journalTestNow()
		cfg := EventJournalConfig{MaxEvents: 2, MaxAge: time.Hour, Clock: func() time.Time { return now }}
		store := journalOpenFile(t, path, cfg)
		delayed := journalTestEvent("B")
		delayed.Timestamp = now.Add(-30 * time.Minute)
		for i, ev := range []client.JournalEvent{journalTestEvent("A"), delayed, journalTestEvent("C")} {
			requireJournalInsert(t, journalAppend(t.Context(), store, ev), uint64(i+1), ev.EventID)
		}
		now = now.Add(45 * time.Minute)
		query := EventJournalQuery{Filter: client.EventFilter{AfterCursor: 1}}
		requireJournalPage(t, journalList(t, store, query), 3, 3, true, 3)
		require.NoError(t, store.Close())
		reopened := journalOpenFile(t, path, cfg)
		requireJournalPage(t, journalList(t, reopened, query), 3, 3, true, 3)
		requireJournalPage(t, journalList(t, reopened, EventJournalQuery{}), 3, 3, false, 3)
	})
}

func TestEventJournalRegressionFileFailedAppendAtomicity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	cfg := journalTestConfig()
	cfg.MaxEvents = 1
	store := journalOpenFile(t, path, cfg)
	wake, _ := store.Subscribe()
	requireJournalInsert(t, journalAppend(t.Context(), store, journalTestEvent("A")), 1, "A")
	drainJournalWakeups(wake)
	invalid := journalTestEvent("B")
	invalid.Payload = json.RawMessage(`{`)
	failed := journalAppend(t.Context(), store, invalid)
	require.Error(t, failed.err)
	require.False(t, failed.inserted)
	requireJournalPage(t, journalList(t, store, EventJournalQuery{}), 1, 1, false, 1)
	requireNoJournalWake(t, wake)
	before := journalReadFile(t, path)
	store.writeRecord = func(file *os.File, line []byte) (int, error) {
		written, err := file.Write(line[:len(line)/2])
		if err != nil {
			return written, err
		}
		return written, fmt.Errorf("injected partial write")
	}
	partial := journalAppend(t.Context(), store, journalTestEvent("B"))
	require.Error(t, partial.err)
	require.False(t, partial.inserted)
	store.writeRecord = nil
	require.Equal(t, before, journalReadFile(t, path))
	requireJournalPage(t, journalList(t, store, EventJournalQuery{}), 1, 1, false, 1)
	requireNoJournalWake(t, wake)
	requireJournalInsert(t, journalAppend(t.Context(), store, journalTestEvent("B")), 2, "B")
	requireJournalWake(t, wake)
	require.NoError(t, store.Close())
	reopened := journalOpenFile(t, path, cfg)
	requireJournalPage(t, journalList(t, reopened, EventJournalQuery{}), 2, 2, false, 2)
}

func requireNoJournalWake(t *testing.T, wake <-chan struct{}) {
	t.Helper()
	select {
	case _, open := <-wake:
		require.False(t, open, "unexpected subscription close")
		t.Fatal("unexpected subscription wakeup")
	default:
	}
}

func journalSizedEvent(t *testing.T, id string, lineBytes int) (client.JournalEvent, []byte) {
	t.Helper()
	ev := journalTestEvent(id)
	ev.Payload = json.RawMessage(`""`)
	base := journalEventLine(t, ev)
	require.GreaterOrEqual(t, lineBytes, len(base))
	ev.Payload = journalStringPayload(lineBytes - len(base))
	line := journalEventLine(t, ev)
	require.Len(t, line, lineBytes)
	return ev, line
}

func TestEventJournalRegressionFileRecordBoundary(t *testing.T) {
	t.Run("exact limit appends and reopens", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "events.jsonl")
		cfg := journalTestConfig()
		store := journalOpenFile(t, path, cfg)
		exact, exactLine := journalSizedEvent(t, "exact", maxJournalFileLineBytes)
		require.Len(t, exactLine, maxJournalFileLineBytes)
		requireJournalInsert(t, journalAppend(t.Context(), store, exact), 1, "exact")
		require.NoError(t, store.Close())
		reopened := journalOpenFile(t, path, cfg)
		page := journalList(t, reopened, EventJournalQuery{})
		requireJournalPage(t, page, 1, 1, false, 1)
		require.Equal(t, exact.Payload, page.Events[0].Payload)
	})
	t.Run("over limit rejected without mutation", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "events.jsonl")
		cfg := journalTestConfig()
		store := journalOpenFile(t, path, cfg)
		requireJournalInsert(t, journalAppend(t.Context(), store, journalTestEvent("seed")), 1, "seed")
		before := journalReadFile(t, path)
		over, overLine := journalSizedEvent(t, "over", maxJournalFileLineBytes+1)
		require.Len(t, overLine, maxJournalFileLineBytes+1)
		got := journalAppend(t.Context(), store, over)
		require.Error(t, got.err)
		require.False(t, got.inserted)
		require.Equal(t, before, journalReadFile(t, path))
		requireJournalPage(t, journalList(t, store, EventJournalQuery{}), 1, 1, false, 1)
		requireJournalInsert(t, journalAppend(t.Context(), store, journalTestEvent("next")), 2, "next")
	})
	t.Run("preexisting overlong terminated row rejected", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "events.jsonl")
		_, overLine := journalSizedEvent(t, "over", maxJournalFileLineBytes+1)
		_, nextLine := journalSizedEvent(t, "next", 1024)
		fixture := append(append([]byte{}, overLine...), nextLine...)
		require.NoError(t, os.WriteFile(path, fixture, 0o600))
		store, err := NewFileEventJournalStore(path, journalTestConfig())
		if store != nil {
			t.Cleanup(func() { _ = store.Close() })
		}
		require.Error(t, err)
		require.Equal(t, fixture, journalReadFile(t, path))
	})
}

func TestEventJournalRegressionDaprReplayDedupBeforePrune(t *testing.T) {
	now := journalTestNow()
	cfg := EventJournalConfig{MaxAge: time.Hour, Clock: func() time.Time { return now }}
	state := &journalVersionedState{}
	first := NewDaprEventJournalStore(&journalStateFake{state: state}, cfg)
	ev := journalTestEvent("outbox")
	original := journalAppend(t.Context(), first, ev)
	requireJournalInsert(t, original, 1, "outbox")
	require.NoError(t, first.Close())
	now = now.Add(2 * time.Hour)
	fake := &journalStateFake{state: state}
	replica := NewDaprEventJournalStore(fake, cfg)
	t.Cleanup(func() { require.NoError(t, replica.Close()) })
	requireJournalReplay(t, journalAppend(t.Context(), replica, ev), original.event)
	require.Empty(t, fake.writes)
	requireJournalInsert(t, journalAppend(t.Context(), replica, journalTestEvent("distinct")), 2, "distinct")
	require.Len(t, fake.writes, 1)
	requireJournalInsert(t, journalAppend(t.Context(), replica, ev), 3, "outbox")
	require.Len(t, fake.writes, 2)
}

func TestEventJournalRegressionPayloadOwnership(t *testing.T) {
	t.Run("memory clones input and all outputs", func(t *testing.T) {
		store := NewMemoryEventJournalStore(journalTestConfig())
		t.Cleanup(func() { require.NoError(t, store.Close()) })
		input := journalTestEvent("first")
		input.Payload = json.RawMessage(`"A"`)
		first := journalAppend(t.Context(), store, input)
		requireJournalInsert(t, first, 1, "first")
		input.Payload[1] = 'B'
		first.event.Payload[1] = 'B'
		require.JSONEq(t, `"A"`, string(journalList(t, store, EventJournalQuery{}).Events[0].Payload))
		duplicate := journalAppend(t.Context(), store, journalTestEvent("first"))
		require.False(t, duplicate.inserted)
		duplicate.event.Payload[1] = 'B'
		page := journalList(t, store, EventJournalQuery{})
		page.Events[0].Payload[1] = 'B'
		require.JSONEq(t, `"A"`, string(journalList(t, store, EventJournalQuery{}).Events[0].Payload))
	})
	t.Run("dapr page mutation does not alter persisted event", func(t *testing.T) {
		state := &journalVersionedState{}
		store := NewDaprEventJournalStore(&journalStateFake{state: state}, journalTestConfig())
		t.Cleanup(func() { require.NoError(t, store.Close()) })
		ev := journalTestEvent("first")
		ev.Payload = json.RawMessage(`"A"`)
		requireJournalInsert(t, journalAppend(t.Context(), store, ev), 1, "first")
		page := journalList(t, store, EventJournalQuery{})
		page.Events[0].Payload[1] = 'B'
		requireJournalInsert(t, journalAppend(t.Context(), store, journalTestEvent("second")), 2, "second")
		fresh := NewDaprEventJournalStore(&journalStateFake{state: state}, journalTestConfig())
		t.Cleanup(func() { require.NoError(t, fresh.Close()) })
		require.JSONEq(t, `"A"`, string(journalList(t, fresh, EventJournalQuery{}).Events[0].Payload))
	})
}

type journalRedisBootstrapState struct {
	*journalStateFake
	firstWriteConflicts int
}

func (s *journalRedisBootstrapState) SaveBulkState(ctx context.Context, store string, items ...*daprclient.SetStateItem) error {
	if s.state.item.Etag == "" && len(items) == 1 && items[0] != nil && items[0].Etag == nil && s.beforeSave != nil {
		s.beforeSave()
		s.beforeSave = nil
		if s.state.item.Etag != "" {
			s.firstWriteConflicts++
			return status.Error(codes.Internal, "failed to set key nib:event-journal:v1")
		}
	}
	return s.journalStateFake.SaveBulkState(ctx, store, items...)
}

type journalFailingFirstWriteState struct {
	*journalStateFake
	attempts int
}

func (s *journalFailingFirstWriteState) SaveBulkState(context.Context, string, ...*daprclient.SetStateItem) error {
	s.attempts++
	return status.Error(codes.Internal, "backend unavailable")
}

func TestEventJournalRegressionDaprRedisBootstrapConflict(t *testing.T) {
	t.Run("redis first write conflict rereads and retries", func(t *testing.T) {
		state := &journalVersionedState{}
		seed := NewDaprEventJournalStore(&journalStateFake{state: state}, journalTestConfig())
		t.Cleanup(func() { require.NoError(t, seed.Close()) })
		losingFake := &journalRedisBootstrapState{journalStateFake: &journalStateFake{state: state}}
		loser := NewDaprEventJournalStore(losingFake, journalTestConfig())
		t.Cleanup(func() { require.NoError(t, loser.Close()) })
		losingFake.beforeSave = func() {
			requireJournalInsert(t, journalAppend(t.Context(), seed, journalTestEvent("first")), 1, "first")
		}
		got := journalAppend(t.Context(), loser, journalTestEvent("second"))
		require.Equal(t, 1, losingFake.firstWriteConflicts)
		requireJournalInsert(t, got, 2, "second")
		requireJournalPage(t, journalList(t, seed, EventJournalQuery{}), 1, 2, false, 1, 2)
	})
	t.Run("unrelated first write failure surfaces", func(t *testing.T) {
		state := &journalVersionedState{}
		fake := &journalFailingFirstWriteState{journalStateFake: &journalStateFake{state: state}}
		store := NewDaprEventJournalStore(fake, journalTestConfig())
		t.Cleanup(func() { require.NoError(t, store.Close()) })
		got := journalAppend(t.Context(), store, journalTestEvent("first"))
		require.Error(t, got.err)
		require.False(t, got.inserted)
		require.Equal(t, 1, fake.attempts)
		require.Empty(t, state.item.Etag)
	})
}

func TestEventJournalRegressionPageEndWatermark(t *testing.T) {
	t.Run("expired tail advances to end of log", func(t *testing.T) {
		now := journalTestNow()
		store := NewMemoryEventJournalStore(EventJournalConfig{MaxAge: time.Hour, Clock: func() time.Time { return now }})
		t.Cleanup(func() { require.NoError(t, store.Close()) })
		requireJournalInsert(t, journalAppend(t.Context(), store, journalTestEvent("current")), 1, "current")
		delayed := journalTestEvent("delayed")
		delayed.Timestamp = now.Add(-30 * time.Minute)
		requireJournalInsert(t, journalAppend(t.Context(), store, delayed), 2, "delayed")
		now = now.Add(45 * time.Minute)
		page := journalList(t, store, EventJournalQuery{Filter: client.EventFilter{Limit: 1}})
		requireJournalPage(t, page, 1, 2, false, 1)
	})
	t.Run("limit before live rows returns matched cursor", func(t *testing.T) {
		store := NewMemoryEventJournalStore(journalTestConfig())
		t.Cleanup(func() { require.NoError(t, store.Close()) })
		for i, id := range []string{"one", "two", "three"} {
			requireJournalInsert(t, journalAppend(t.Context(), store, journalTestEvent(id)), uint64(i+1), id)
		}
		page := journalList(t, store, EventJournalQuery{Filter: client.EventFilter{Limit: 1}})
		requireJournalPage(t, page, 1, 1, false, 1)
	})
}

func TestEventJournalRegressionFileAgeCompaction(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	now := journalTestNow()
	cfg := EventJournalConfig{MaxAge: time.Hour, Clock: func() time.Time { return now }}
	cfg.MaxEvents = 4
	store := journalOpenFile(t, path, cfg)
	requireJournalInsert(t, journalAppend(t.Context(), store, journalTestEvent("old")), 1, "old")
	store.droppedLines = 999
	now = now.Add(2 * time.Hour)
	requireJournalPage(t, journalList(t, store, EventJournalQuery{}), 2, 1, false)
	requireJournalPage(t, journalList(t, store, EventJournalQuery{}), 2, 1, false)
	require.Equal(t, 1000, store.droppedLines)
	requireJournalInsert(t, journalAppend(t.Context(), store, journalTestEvent("new")), 2, "new")
	lines := journalJSONLLines(t, journalReadFile(t, path))
	require.Len(t, lines, 2)
	requireJournalFileMeta(t, lines[0], 2, 2)
	var persisted client.JournalEvent
	require.NoError(t, json.Unmarshal(lines[1], &persisted))
	requireJournalRecord(t, persisted, 2, "new")
	require.Equal(t, now.UTC(), persisted.Timestamp)
	require.Zero(t, store.droppedLines)
	require.NoError(t, store.Close())
	reopened := journalOpenFile(t, path, cfg)
	requireJournalPage(t, journalList(t, reopened, EventJournalQuery{}), 2, 2, false, 2)
	require.Zero(t, reopened.droppedLines)
}

func TestEventJournalRegressionDaprReadWatermarkMonotonic(t *testing.T) {
	now := journalTestNow()
	state := &journalVersionedState{}
	fake := &journalStateFake{state: state}
	store := NewDaprEventJournalStore(fake, EventJournalConfig{
		MaxAge: time.Hour,
		Clock:  func() time.Time { return now },
	})
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	for i, id := range []string{"a", "b", "c"} {
		ev := journalTestEvent(id)
		ev.Timestamp = now
		requireJournalInsert(t, journalAppend(t.Context(), store, ev), uint64(i+1), id)
	}
	writes := len(fake.writes)
	query := EventJournalQuery{Filter: client.EventFilter{AfterCursor: 1}}
	now = now.Add(time.Hour + time.Second)
	requireJournalPage(t, journalList(t, store, query), 4, 3, true)
	now = now.Add(-2 * time.Second)
	requireJournalPage(t, journalList(t, store, query), 4, 3, true)
	require.Len(t, fake.writes, writes)
}

func TestEventJournalRegressionFileSnapshotRestoresBeforeStartupPrune(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	now := journalTestNow()
	cfg := EventJournalConfig{MaxEvents: 3, MaxAge: time.Hour, Clock: func() time.Time { return now }}
	store := journalOpenFile(t, path, cfg)
	for i := range 1000 {
		id := fmt.Sprintf("seed-%d", i)
		requireJournalInsert(t, journalAppend(t.Context(), store, journalTestEvent(id)), uint64(i+1), id)
	}
	requireJournalInsert(t, journalAppend(t.Context(), store, journalTestEvent("A")), 1001, "A")
	requireJournalInsert(t, journalAppend(t.Context(), store, journalTestEvent("B")), 1002, "B")
	delayed := journalTestEvent("C")
	delayed.Timestamp = now.Add(-30 * time.Minute)
	requireJournalInsert(t, journalAppend(t.Context(), store, delayed), 1003, "C")
	require.NoError(t, store.Close())
	lines := journalJSONLLines(t, journalReadFile(t, path))
	require.Len(t, lines, 4)
	requireJournalFileMeta(t, lines[0], 1001, 1003)
	now = now.Add(45 * time.Minute)
	cfg.MaxEvents = 2
	reopened := journalOpenFile(t, path, cfg)
	page := journalList(t, reopened, EventJournalQuery{})
	requireJournalPage(t, page, 1001, 1003, false, 1001, 1002)
	requireJournalRecord(t, page.Events[0], 1001, "A")
	requireJournalRecord(t, page.Events[1], 1002, "B")
	require.NoError(t, reopened.Close())
	again := journalOpenFile(t, path, cfg)
	requireJournalPage(t, journalList(t, again, EventJournalQuery{}), 1001, 1003, false, 1001, 1002)
}
