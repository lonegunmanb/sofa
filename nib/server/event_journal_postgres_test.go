package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/client"
)

type fakeJournalPGRow struct {
	cursor    int64
	eventID   string
	namespace string
	eventType string
	createdAt time.Time
	eventJSON []byte
}

type fakeJournalPGState struct {
	metaExists bool
	earliest   int64
	last       int64
	rows       map[int64]fakeJournalPGRow
}

func newFakeJournalPGState() *fakeJournalPGState {
	return &fakeJournalPGState{rows: make(map[int64]fakeJournalPGRow)}
}

func (s *fakeJournalPGState) clone() *fakeJournalPGState {
	out := &fakeJournalPGState{
		metaExists: s.metaExists,
		earliest:   s.earliest,
		last:       s.last,
		rows:       make(map[int64]fakeJournalPGRow, len(s.rows)),
	}
	for cursor, row := range s.rows {
		row.eventJSON = append([]byte(nil), row.eventJSON...)
		out.rows[cursor] = row
	}
	return out
}

type fakeJournalPGTxLog struct {
	committed bool
	sqls      []string
}

type fakeJournalPGNotify struct {
	channel       string
	payload       string
	commitsAtCall int
}

type fakeJournalSQLError struct {
	substr string
	err    error
}

type fakeJournalPGDB struct {
	txMu  sync.Mutex
	mu    sync.Mutex
	state *fakeJournalPGState

	beginCalls    int
	commitCalls   int
	rollbackCalls int
	execCalls     int
	queryCalls    int
	queryRowCalls int

	beginErr    error
	commitErr   error
	rollbackErr error
	queryErr    error
	rowsErr     error
	scanErr     error

	execErrs     []fakeJournalSQLError
	queryRowErrs []fakeJournalSQLError

	lastSQL   string
	lastArgs  []any
	txLogs    []fakeJournalPGTxLog
	notifies  []fakeJournalPGNotify
	querySQLs []string
}

func newFakeJournalPGDB() *fakeJournalPGDB {
	return &fakeJournalPGDB{state: newFakeJournalPGState()}
}

func (d *fakeJournalPGDB) addExecError(substr string, err error) {
	d.execErrs = append(d.execErrs, fakeJournalSQLError{substr: substr, err: err})
}

func (d *fakeJournalPGDB) addQueryRowError(substr string, err error) {
	d.queryRowErrs = append(d.queryRowErrs, fakeJournalSQLError{substr: substr, err: err})
}

func (d *fakeJournalPGDB) Begin(ctx context.Context) (eventJournalPostgresTx, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	d.txMu.Lock()
	d.mu.Lock()
	defer d.mu.Unlock()
	d.beginCalls++
	if d.beginErr != nil {
		d.txMu.Unlock()
		return nil, d.beginErr
	}
	return &fakeJournalPGTx{db: d, state: d.state.clone()}, nil
}

func (d *fakeJournalPGDB) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.queryCalls++
	d.lastSQL = sql
	d.lastArgs = append([]any(nil), args...)
	d.querySQLs = append(d.querySQLs, sql)
	if d.queryErr != nil {
		return nil, d.queryErr
	}
	rows, err := d.listRowsLocked(sql, args)
	if err != nil {
		return nil, err
	}
	return &fakeJournalPGRows{rows: rows, err: d.rowsErr, scanErr: d.scanErr}, nil
}

func (d *fakeJournalPGDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if err := ctx.Err(); err != nil {
		return fakeJournalPGRowScanner{err: err}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.queryRowCalls++
	d.lastSQL = sql
	d.lastArgs = append([]any(nil), args...)
	for _, entry := range d.queryRowErrs {
		if strings.Contains(sql, entry.substr) {
			return fakeJournalPGRowScanner{err: entry.err}
		}
	}
	return d.queryRowLocked(sql, args)
}

func (d *fakeJournalPGDB) queryRowLocked(sql string, args []any) pgx.Row {
	switch {
	case strings.Contains(sql, "nib_event_journal_meta"):
		if !d.state.metaExists {
			return fakeJournalPGRowScanner{}
		}
		return fakeJournalPGRowScanner{found: true, values: []any{d.state.earliest, d.state.last}}
	case strings.Contains(sql, "WHERE event_id = $1"):
		eventID, _ := args[0].(string)
		for _, row := range d.state.rows {
			if row.eventID == eventID {
				return fakeJournalPGRowScanner{found: true, values: []any{append([]byte(nil), row.eventJSON...)}}
			}
		}
		return fakeJournalPGRowScanner{}
	case strings.Contains(sql, "SELECT MIN(cursor)"):
		return d.minCursorRowLocked(sql, args)
	case strings.Contains(sql, "SELECT EXISTS"):
		cursor, _ := args[0].(int64)
		cutoff, _ := args[1].(time.Time)
		exists := false
		for _, row := range d.state.rows {
			if row.cursor > cursor && !row.createdAt.Before(cutoff) {
				exists = true
				break
			}
		}
		return fakeJournalPGRowScanner{found: true, values: []any{exists}}
	default:
		return fakeJournalPGRowScanner{err: fmt.Errorf("unexpected fake journal QueryRow sql: %s", sql)}
	}
}

func (d *fakeJournalPGDB) minCursorRowLocked(sql string, args []any) pgx.Row {
	var cutoff time.Time
	liveOnly := strings.Contains(sql, "created_at >= $1")
	if liveOnly {
		cutoff, _ = args[0].(time.Time)
	}
	var minCursor int64
	found := false
	for _, row := range d.state.rows {
		if liveOnly && row.createdAt.Before(cutoff) {
			continue
		}
		if !found || row.cursor < minCursor {
			found = true
			minCursor = row.cursor
		}
	}
	if !found {
		return fakeJournalPGRowScanner{found: true, values: []any{nil}}
	}
	return fakeJournalPGRowScanner{found: true, values: []any{minCursor}}
}

func (d *fakeJournalPGDB) listRowsLocked(sql string, args []any) ([]fakeJournalPGRowScanner, error) {
	batchCursor, ok := args[0].(int64)
	if !ok {
		return nil, fmt.Errorf("list arg 0 type = %T, want int64", args[0])
	}
	cutoff, ok := args[1].(time.Time)
	if !ok {
		return nil, fmt.Errorf("list arg 1 type = %T, want time.Time", args[1])
	}
	argIdx := 2
	namespace := ""
	if strings.Contains(sql, "namespace = $3") {
		namespace, _ = args[argIdx].(string)
		argIdx++
	}
	var types []string
	if strings.Contains(sql, "event_type = ANY(") {
		types, _ = args[argIdx].([]string)
	}
	limit, ok := args[len(args)-1].(int)
	if !ok {
		return nil, fmt.Errorf("list limit arg type = %T, want int", args[len(args)-1])
	}
	cursors := make([]int64, 0, len(d.state.rows))
	for cursor := range d.state.rows {
		cursors = append(cursors, cursor)
	}
	sort.Slice(cursors, func(i, j int) bool { return cursors[i] < cursors[j] })
	rows := make([]fakeJournalPGRowScanner, 0, limit)
	for _, cursor := range cursors {
		if len(rows) == limit {
			break
		}
		row := d.state.rows[cursor]
		if row.cursor <= batchCursor || row.createdAt.Before(cutoff) {
			continue
		}
		if namespace != "" && row.namespace != namespace {
			continue
		}
		if len(types) > 0 && !fakeJournalContains(types, row.eventType) {
			continue
		}
		rows = append(rows, fakeJournalPGRowScanner{
			found:  true,
			values: []any{row.cursor, append([]byte(nil), row.eventJSON...)},
		})
	}
	return rows, nil
}

func fakeJournalContains(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

type fakeJournalPGTx struct {
	db       *fakeJournalPGDB
	state    *fakeJournalPGState
	sqls     []string
	released bool
}

func (t *fakeJournalPGTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if err := ctx.Err(); err != nil {
		return pgconn.CommandTag{}, err
	}
	t.db.mu.Lock()
	defer t.db.mu.Unlock()
	t.db.execCalls++
	t.db.lastSQL = sql
	t.db.lastArgs = append([]any(nil), args...)
	t.sqls = append(t.sqls, sql)
	for _, entry := range t.db.execErrs {
		if strings.Contains(sql, entry.substr) {
			return pgconn.CommandTag{}, entry.err
		}
	}
	return t.execLocked(sql, args)
}

func (t *fakeJournalPGTx) execLocked(sql string, args []any) (pgconn.CommandTag, error) {
	switch {
	case strings.Contains(sql, "INSERT INTO") && strings.Contains(sql, "nib_event_journal_meta"):
		if t.state.metaExists {
			return pgconn.NewCommandTag("INSERT 0 0"), nil
		}
		t.state.metaExists = true
		t.state.earliest = 0
		t.state.last = 0
		return pgconn.NewCommandTag("INSERT 0 1"), nil
	case strings.Contains(sql, "INSERT INTO") && strings.Contains(sql, "nib_event_journal"):
		return t.insertRowLocked(args)
	case strings.Contains(sql, "UPDATE") && strings.Contains(sql, "nib_event_journal_meta"):
		earliest, _ := args[0].(int64)
		last, _ := args[1].(int64)
		t.state.earliest = earliest
		t.state.last = last
		return pgconn.NewCommandTag("UPDATE 1"), nil
	case strings.Contains(sql, "DELETE FROM") && strings.Contains(sql, "created_at <"):
		cutoff, _ := args[0].(time.Time)
		deleted := 0
		for cursor, row := range t.state.rows {
			if row.createdAt.Before(cutoff) {
				delete(t.state.rows, cursor)
				deleted++
			}
		}
		return pgconn.NewCommandTag(fmt.Sprintf("DELETE %d", deleted)), nil
	case strings.Contains(sql, "DELETE FROM") && strings.Contains(sql, "OFFSET"):
		maxEvents, _ := args[0].(int)
		deleted := t.pruneOverflowLocked(maxEvents)
		return pgconn.NewCommandTag(fmt.Sprintf("DELETE %d", deleted)), nil
	case strings.Contains(sql, "SELECT pg_notify"):
		channel, _ := args[0].(string)
		payload, _ := args[1].(string)
		t.db.notifies = append(t.db.notifies, fakeJournalPGNotify{
			channel:       channel,
			payload:       payload,
			commitsAtCall: t.db.commitCalls,
		})
		return pgconn.NewCommandTag("SELECT 1"), nil
	default:
		return pgconn.CommandTag{}, fmt.Errorf("unexpected fake journal Exec sql: %s", sql)
	}
}

func (t *fakeJournalPGTx) insertRowLocked(args []any) (pgconn.CommandTag, error) {
	if len(args) != 6 {
		return pgconn.CommandTag{}, fmt.Errorf("journal insert args = %d, want 6", len(args))
	}
	cursor, ok := args[0].(int64)
	if !ok {
		return pgconn.CommandTag{}, fmt.Errorf("cursor arg type = %T, want int64", args[0])
	}
	eventID, _ := args[1].(string)
	namespace, _ := args[2].(string)
	eventType, _ := args[3].(string)
	createdAt, ok := args[4].(time.Time)
	if !ok {
		return pgconn.CommandTag{}, fmt.Errorf("created_at arg type = %T, want time.Time", args[4])
	}
	raw, ok := args[5].([]byte)
	if !ok {
		return pgconn.CommandTag{}, fmt.Errorf("event_json arg type = %T, want []byte", args[5])
	}
	if _, exists := t.state.rows[cursor]; exists {
		return pgconn.CommandTag{}, fmt.Errorf("duplicate cursor %d", cursor)
	}
	t.state.rows[cursor] = fakeJournalPGRow{
		cursor:    cursor,
		eventID:   eventID,
		namespace: namespace,
		eventType: eventType,
		createdAt: createdAt.UTC(),
		eventJSON: append([]byte(nil), raw...),
	}
	return pgconn.NewCommandTag("INSERT 0 1"), nil
}

func (t *fakeJournalPGTx) pruneOverflowLocked(maxEvents int) int {
	cursors := make([]int64, 0, len(t.state.rows))
	for cursor := range t.state.rows {
		cursors = append(cursors, cursor)
	}
	sort.Slice(cursors, func(i, j int) bool { return cursors[i] > cursors[j] })
	if len(cursors) <= maxEvents || maxEvents < 0 {
		return 0
	}
	threshold := cursors[maxEvents]
	deleted := 0
	for cursor := range t.state.rows {
		if cursor <= threshold {
			delete(t.state.rows, cursor)
			deleted++
		}
	}
	return deleted
}

func (t *fakeJournalPGTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if err := ctx.Err(); err != nil {
		return fakeJournalPGRowScanner{err: err}
	}
	t.db.mu.Lock()
	defer t.db.mu.Unlock()
	t.db.queryRowCalls++
	t.db.lastSQL = sql
	t.db.lastArgs = append([]any(nil), args...)
	t.sqls = append(t.sqls, sql)
	for _, entry := range t.db.queryRowErrs {
		if strings.Contains(sql, entry.substr) {
			return fakeJournalPGRowScanner{err: entry.err}
		}
	}
	return t.queryRowLocked(sql, args)
}

func (t *fakeJournalPGTx) queryRowLocked(sql string, args []any) pgx.Row {
	switch {
	case strings.Contains(sql, "nib_event_journal_meta"):
		if !t.state.metaExists {
			return fakeJournalPGRowScanner{}
		}
		return fakeJournalPGRowScanner{found: true, values: []any{t.state.earliest, t.state.last}}
	case strings.Contains(sql, "WHERE event_id = $1"):
		eventID, _ := args[0].(string)
		for _, row := range t.state.rows {
			if row.eventID == eventID {
				return fakeJournalPGRowScanner{found: true, values: []any{append([]byte(nil), row.eventJSON...)}}
			}
		}
		return fakeJournalPGRowScanner{}
	case strings.Contains(sql, "SELECT MIN(cursor)"):
		var minCursor int64
		found := false
		for _, row := range t.state.rows {
			if !found || row.cursor < minCursor {
				found = true
				minCursor = row.cursor
			}
		}
		if !found {
			return fakeJournalPGRowScanner{found: true, values: []any{nil}}
		}
		return fakeJournalPGRowScanner{found: true, values: []any{minCursor}}
	default:
		return fakeJournalPGRowScanner{err: fmt.Errorf("unexpected fake journal tx QueryRow sql: %s", sql)}
	}
}

func (t *fakeJournalPGTx) Commit(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	t.db.mu.Lock()
	if t.released {
		err := errors.New("tx already closed")
		t.db.mu.Unlock()
		return err
	}
	t.released = true
	t.db.commitCalls++
	err := t.db.commitErr
	if err == nil {
		t.db.state = t.state
	}
	t.db.txLogs = append(t.db.txLogs, fakeJournalPGTxLog{
		committed: err == nil,
		sqls:      append([]string(nil), t.sqls...),
	})
	t.db.mu.Unlock()
	t.db.txMu.Unlock()
	return err
}

func (t *fakeJournalPGTx) Rollback(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	t.db.mu.Lock()
	if t.released {
		t.db.rollbackCalls++
		t.db.mu.Unlock()
		return nil
	}
	t.released = true
	t.db.rollbackCalls++
	err := t.db.rollbackErr
	t.db.txLogs = append(t.db.txLogs, fakeJournalPGTxLog{
		committed: false,
		sqls:      append([]string(nil), t.sqls...),
	})
	t.db.mu.Unlock()
	t.db.txMu.Unlock()
	return err
}

type fakeJournalPGRowScanner struct {
	found  bool
	values []any
	err    error
}

func (r fakeJournalPGRowScanner) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	if !r.found {
		return pgx.ErrNoRows
	}
	if len(dest) != len(r.values) {
		return fmt.Errorf("scan destinations = %d, values = %d", len(dest), len(r.values))
	}
	for i := range dest {
		if r.values[i] == nil {
			switch target := dest[i].(type) {
			case **int64:
				*target = nil
			case *[]byte:
				*target = nil
			case *string:
				*target = ""
			default:
				return fmt.Errorf("scan[%d] cannot assign NULL to %T", i, dest[i])
			}
			continue
		}
		switch target := dest[i].(type) {
		case *int64:
			value, ok := r.values[i].(int64)
			if !ok {
				return fmt.Errorf("scan[%d] type = %T, want int64", i, r.values[i])
			}
			*target = value
		case **int64:
			value, ok := r.values[i].(int64)
			if !ok {
				return fmt.Errorf("scan[%d] type = %T, want int64", i, r.values[i])
			}
			copied := value
			*target = &copied
		case *[]byte:
			value, ok := r.values[i].([]byte)
			if !ok {
				return fmt.Errorf("scan[%d] type = %T, want []byte", i, r.values[i])
			}
			*target = append((*target)[:0], value...)
		case *string:
			value, ok := r.values[i].(string)
			if !ok {
				return fmt.Errorf("scan[%d] type = %T, want string", i, r.values[i])
			}
			*target = value
		case *bool:
			value, ok := r.values[i].(bool)
			if !ok {
				return fmt.Errorf("scan[%d] type = %T, want bool", i, r.values[i])
			}
			*target = value
		default:
			return fmt.Errorf("scan[%d] unsupported destination %T", i, dest[i])
		}
	}
	return nil
}

type fakeJournalPGRows struct {
	pgx.Rows
	rows    []fakeJournalPGRowScanner
	idx     int
	err     error
	scanErr error
}

func (r *fakeJournalPGRows) Next() bool {
	if r.idx >= len(r.rows) {
		return false
	}
	r.idx++
	return true
}

func (r *fakeJournalPGRows) Scan(dest ...any) error {
	if r.scanErr != nil {
		return r.scanErr
	}
	return r.rows[r.idx-1].Scan(dest...)
}

func (r *fakeJournalPGRows) Close() {}

func (r *fakeJournalPGRows) Err() error { return r.err }

func (d *fakeJournalPGDB) snapshotCommitCalls() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.commitCalls
}

func (d *fakeJournalPGDB) snapshotMeta() (int64, int64, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.state.earliest, d.state.last, d.state.metaExists
}

func (d *fakeJournalPGDB) snapshotRows() []fakeJournalPGRow {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]fakeJournalPGRow, 0, len(d.state.rows))
	for _, row := range d.state.rows {
		row.eventJSON = append([]byte(nil), row.eventJSON...)
		out = append(out, row)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].cursor < out[j].cursor })
	return out
}

func (d *fakeJournalPGDB) snapshotNotifies() []fakeJournalPGNotify {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]fakeJournalPGNotify(nil), d.notifies...)
}

func (d *fakeJournalPGDB) snapshotTxLogs() []fakeJournalPGTxLog {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]fakeJournalPGTxLog, len(d.txLogs))
	for i, log := range d.txLogs {
		out[i] = fakeJournalPGTxLog{committed: log.committed, sqls: append([]string(nil), log.sqls...)}
	}
	return out
}

func (d *fakeJournalPGDB) seedRawRow(row fakeJournalPGRow) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if row.createdAt.IsZero() {
		row.createdAt = time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)
	}
	row.eventJSON = append([]byte(nil), row.eventJSON...)
	d.state.rows[row.cursor] = row
}

func newFakePostgresEventJournalStore(
	t *testing.T,
	db *fakeJournalPGDB,
	schema string,
	cfg EventJournalConfig,
) *PostgresEventJournalStore {
	t.Helper()
	store, err := newPostgresEventJournalStore(db, schema, cfg)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	return store
}

func pgJournalNow() time.Time {
	return time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)
}

func waitForJournalCondition(t *testing.T, description string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", description)
}

func TestPostgresEventJournalStoreConstructorsAndChannelName(t *testing.T) {
	_, err := NewPostgresEventJournalStore(nil, "public", EventJournalConfig{})
	require.ErrorContains(t, err, "pool is required")

	_, err = NewPostgresEventJournalStore(new(pgxpool.Pool), "Bad-Schema", EventJournalConfig{})
	require.Error(t, err)

	_, err = newPostgresEventJournalStore(nil, "public", EventJournalConfig{})
	require.ErrorContains(t, err, "database is required")

	db := newFakeJournalPGDB()
	store, err := newPostgresEventJournalStore(db, "tenant_a", EventJournalConfig{})
	require.NoError(t, err)

	assert.Equal(t, fmt.Sprintf("nib_ej_%016x", fnv64a("tenant_a")), store.channel)
	assert.Equal(t, store.channel, eventJournalNotifyChannel("tenant_a"))
	assert.NotEqual(t, store.channel, eventJournalNotifyChannel("tenant_b"))
	assert.Equal(t, 23, len(store.channel))
	assert.LessOrEqual(t, len(store.channel), 63)
	assert.True(t, strings.HasPrefix(store.channel, "nib_ej_"))
	assert.Contains(t, store.sql.insertEvent, `"tenant_a"."nib_event_journal"`)
	assert.Contains(t, store.sql.selectMeta, `"tenant_a"."nib_event_journal_meta"`)
	assert.Contains(t, store.sql.deleteOverflow, `OFFSET $1 LIMIT 1`)

	for _, schema := range []string{"a", "public", "nib_app", strings.Repeat("a", 63)} {
		channel := eventJournalNotifyChannel(schema)
		assert.Len(t, channel, 23, "schema %q", schema)
		assert.LessOrEqual(t, len(channel), 63)
	}
}

func TestPostgresEventJournalStoreAppendIdempotencyAndMonotonicCursors(t *testing.T) {
	now := pgJournalNow()
	db := newFakeJournalPGDB()
	store := newFakePostgresEventJournalStore(t, db, "public", EventJournalConfig{
		MaxEvents: 10,
		MaxAge:    time.Hour,
		Clock:     func() time.Time { return now },
	})
	wake, unsubscribe := store.Subscribe()
	defer unsubscribe()

	ev := journalTestEvent(" same ")
	ev.Type, ev.Namespace = " task.status_changed ", " ops "
	first := journalAppend(t.Context(), store, ev)
	requireJournalInsert(t, first, 1, "same")
	assert.Equal(t, "task.status_changed", first.event.Type)
	assert.Equal(t, "ops", first.event.Namespace)
	assert.True(t, first.event.Timestamp.Equal(now))
	requireJournalWake(t, wake)
	drainJournalWakeups(wake)

	duplicate := client.JournalEvent{
		EventID:   "same",
		Type:      "different.type",
		Namespace: "other",
		Timestamp: now.Add(time.Hour),
		Payload:   json.RawMessage(`{"status":"changed"}`),
	}
	requireJournalReplay(t, journalAppend(t.Context(), store, duplicate), first.event)
	assert.Len(t, db.snapshotRows(), 1)
	earliest, last, exists := db.snapshotMeta()
	assert.True(t, exists)
	assert.Equal(t, int64(1), earliest)
	assert.Equal(t, int64(1), last)
	assert.Len(t, db.snapshotNotifies(), 1, "duplicate append must not notify")
	txLogs := db.snapshotTxLogs()
	require.Len(t, txLogs, 2)
	assert.False(t, txLogs[1].committed, "duplicate append rolls back")
	select {
	case <-wake:
		t.Fatal("duplicate append must not notify local subscribers")
	case <-time.After(50 * time.Millisecond):
	}

	commitsBeforeSecond := db.snapshotCommitCalls()
	second := journalAppend(t.Context(), store, journalTestEvent("second"))
	requireJournalInsert(t, second, 2, "second")
	requireJournalWake(t, wake)
	earliest, last, _ = db.snapshotMeta()
	assert.Equal(t, int64(1), earliest)
	assert.Equal(t, int64(2), last)

	notifies := db.snapshotNotifies()
	require.Len(t, notifies, 2)
	assert.Equal(t, store.channel, notifies[1].channel)
	assert.Len(t, notifies[1].channel, 23)
	assert.Equal(t, "2", notifies[1].payload)
	assert.Equal(t, commitsBeforeSecond, notifies[1].commitsAtCall, "pg_notify must run before tx.Commit")
	assert.Equal(t, commitsBeforeSecond+1, db.snapshotCommitCalls())
	txLogs = db.snapshotTxLogs()
	commitLog := txLogs[len(txLogs)-1]
	require.True(t, commitLog.committed)
	insertIdx := indexContainingJournalSQL(commitLog.sqls, "(cursor, event_id")
	deleteIdx := indexContainingJournalSQL(commitLog.sqls, "created_at <")
	metaIdx := indexContainingJournalSQL(commitLog.sqls, "SET earliest_cursor")
	notifyIdx := indexContainingJournalSQL(commitLog.sqls, "SELECT pg_notify")
	require.NotEqual(t, -1, insertIdx)
	require.NotEqual(t, -1, deleteIdx)
	require.NotEqual(t, -1, metaIdx)
	require.NotEqual(t, -1, notifyIdx)
	assert.Less(t, insertIdx, deleteIdx)
	assert.Less(t, deleteIdx, metaIdx)
	assert.Less(t, metaIdx, notifyIdx)

	beginsBeforeInvalid := db.beginCalls
	blankID := journalTestEvent(" \t")
	blankType := journalTestEvent("invalid-type")
	blankType.Type = " \t"
	for _, invalid := range []client.JournalEvent{blankID, blankType} {
		_, inserted, err := store.Append(t.Context(), invalid)
		require.Error(t, err)
		assert.False(t, inserted)
	}
	var err error
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	_, _, err = store.Append(canceledCtx, journalTestEvent("canceled"))
	require.ErrorIs(t, err, context.Canceled)
	_, err = store.ListAfter(canceledCtx, EventJournalQuery{})
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, beginsBeforeInvalid, db.beginCalls, "pre-transaction validation must not open a transaction")

	smallDB := newFakeJournalPGDB()
	smallStore := newFakePostgresEventJournalStore(t, smallDB, "public", EventJournalConfig{
		MaxPayloadBytes: 8,
		Clock:           func() time.Time { return now },
	})
	_, inserted, err := smallStore.Append(t.Context(), journalTestEvent("too-big"))
	require.ErrorIs(t, err, ErrEventPayloadTooLarge)
	assert.False(t, inserted)
	assert.Zero(t, smallDB.beginCalls)

	require.NoError(t, store.Close())
	_, _, err = store.Append(t.Context(), journalTestEvent("closed"))
	require.EqualError(t, err, "event journal store is closed")
	_, err = store.ListAfter(t.Context(), EventJournalQuery{})
	require.EqualError(t, err, "event journal store is closed")
	require.NoError(t, store.Close())

	requireClosedJournalSubscription(t, wake)
	closedWake, closedUnsub := store.Subscribe()
	requireClosedJournalSubscription(t, closedWake)
	closedUnsub()

	var nilStore *PostgresEventJournalStore
	_, _, err = nilStore.Append(t.Context(), journalTestEvent("nil"))
	require.ErrorContains(t, err, "store is nil")
	_, err = nilStore.ListAfter(t.Context(), EventJournalQuery{})
	require.ErrorContains(t, err, "store is nil")
	require.ErrorContains(t, nilStore.Close(), "store is nil")
	nilWake, nilUnsub := nilStore.Subscribe()
	requireClosedJournalSubscription(t, nilWake)
	nilUnsub()
}

func indexContainingJournalSQL(sqls []string, substr string) int {
	for i, sql := range sqls {
		if strings.Contains(sql, substr) {
			return i
		}
	}
	return -1
}

func TestPostgresEventJournalStoreConcurrentCursors(t *testing.T) {
	now := pgJournalNow()
	db := newFakeJournalPGDB()
	store := newFakePostgresEventJournalStore(t, db, "public", EventJournalConfig{
		MaxEvents: 100,
		MaxAge:    time.Hour,
		Clock:     func() time.Time { return now },
	})
	const count = 24
	type appendOutcome struct {
		cursor   uint64
		inserted bool
		err      error
	}
	outcomes := make(chan appendOutcome, count)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			<-start
			ev, inserted, err := store.Append(context.Background(), client.JournalEvent{
				EventID: fmt.Sprintf("concurrent-%d", index),
				Type:    "task.status_changed",
				Payload: json.RawMessage(`{"status":"ready"}`),
			})
			outcomes <- appendOutcome{cursor: ev.Cursor, inserted: inserted, err: err}
		}(i)
	}
	close(start)
	wg.Wait()
	close(outcomes)
	seen := make(map[uint64]struct{}, count)
	for outcome := range outcomes {
		require.NoError(t, outcome.err)
		require.True(t, outcome.inserted)
		_, duplicate := seen[outcome.cursor]
		require.False(t, duplicate, "cursor %d allocated twice", outcome.cursor)
		seen[outcome.cursor] = struct{}{}
	}
	assert.Len(t, seen, count)
	for cursor := uint64(1); cursor <= count; cursor++ {
		_, ok := seen[cursor]
		assert.True(t, ok, "missing cursor %d", cursor)
	}

	dupDB := newFakeJournalPGDB()
	dupStore := newFakePostgresEventJournalStore(t, dupDB, "public", EventJournalConfig{
		MaxEvents: 100,
		MaxAge:    time.Hour,
		Clock:     func() time.Time { return now },
	})
	dupOutcomes := make(chan appendOutcome, count)
	var dupWG sync.WaitGroup
	dupStart := make(chan struct{})
	for i := 0; i < count; i++ {
		dupWG.Add(1)
		go func() {
			defer dupWG.Done()
			<-dupStart
			ev, inserted, err := dupStore.Append(context.Background(), journalTestEvent("same-id"))
			dupOutcomes <- appendOutcome{cursor: ev.Cursor, inserted: inserted, err: err}
		}()
	}
	close(dupStart)
	dupWG.Wait()
	close(dupOutcomes)
	insertedCount := 0
	for outcome := range dupOutcomes {
		require.NoError(t, outcome.err)
		assert.Equal(t, uint64(1), outcome.cursor)
		if outcome.inserted {
			insertedCount++
		}
	}
	assert.Equal(t, 1, insertedCount)
	assert.Len(t, dupDB.snapshotRows(), 1)
	assert.Len(t, dupDB.snapshotNotifies(), 1)
}

func TestPostgresEventJournalStoreGapAndWatermarkBoundaries(t *testing.T) {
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
			now := pgJournalNow()
			db := newFakeJournalPGDB()
			store := newFakePostgresEventJournalStore(t, db, "public", EventJournalConfig{
				MaxEvents: tc.capacity,
				MaxAge:    time.Hour,
				Clock:     func() time.Time { return now },
			})
			seeds := make([]journalAppendResult, tc.seed)
			for i := range seeds {
				seeds[i] = journalAppend(t.Context(), store, journalTestEvent(fmt.Sprintf("seed-%d", i+1)))
			}
			if tc.expire {
				now = now.Add(2 * time.Hour)
			}
			page := journalList(t, store, EventJournalQuery{Filter: client.EventFilter{AfterCursor: tc.after}})
			for i, seed := range seeds {
				requireJournalInsert(t, seed, uint64(i+1), fmt.Sprintf("seed-%d", i+1))
			}
			requireJournalPage(t, page, tc.earliest, tc.next, tc.gap, tc.cursors...)
		})
	}

	t.Run("full prune advances earliest past last", func(t *testing.T) {
		now := pgJournalNow()
		db := newFakeJournalPGDB()
		store := newFakePostgresEventJournalStore(t, db, "public", EventJournalConfig{
			MaxEvents: 2,
			MaxAge:    time.Hour,
			Clock:     func() time.Time { return now },
		})
		expired := journalTestEvent("expired")
		expired.Timestamp = now.Add(-2 * time.Hour)
		inserted := journalAppend(t.Context(), store, expired)
		requireJournalInsert(t, inserted, 1, "expired")
		earliest, last, _ := db.snapshotMeta()
		assert.Equal(t, int64(2), earliest)
		assert.Equal(t, int64(1), last)
		assert.Empty(t, db.snapshotRows())
		page := journalList(t, store, EventJournalQuery{})
		requireJournalPage(t, page, 2, 1, false)
		assert.Equal(t, page.NextCursor+1, page.EarliestCursor)
	})

	t.Run("read time max age partial and full expiry", func(t *testing.T) {
		now := pgJournalNow()
		db := newFakeJournalPGDB()
		store := newFakePostgresEventJournalStore(t, db, "public", EventJournalConfig{
			MaxEvents: 10,
			MaxAge:    time.Hour,
			Clock:     func() time.Time { return now },
		})
		requireJournalInsert(t, journalAppend(t.Context(), store, journalTestEvent("first")), 1, "first")
		now = now.Add(30 * time.Minute)
		requireJournalInsert(t, journalAppend(t.Context(), store, journalTestEvent("second")), 2, "second")
		now = now.Add(45 * time.Minute)
		requireJournalPage(t, journalList(t, store, EventJournalQuery{}), 2, 2, false, 2)
		requireJournalPage(t, journalList(t, store, EventJournalQuery{Filter: client.EventFilter{AfterCursor: 1}}), 2, 2, false, 2)

		now = now.Add(2 * time.Hour)
		requireJournalPage(t, journalList(t, store, EventJournalQuery{}), 3, 2, false)
		requireJournalPage(t, journalList(t, store, EventJournalQuery{Filter: client.EventFilter{AfterCursor: 2}}), 3, 2, false)
	})
}

func TestPostgresEventJournalStoreFiltersAllowAndKeysetPagination(t *testing.T) {
	t.Run("each filter dimension", func(t *testing.T) {
		match := journalTestEvent("visible")
		match.Namespace, match.Service = "ops", "queue"
		match.OwnerKind, match.OwnerID, match.RunID, match.TaskID = "team", "owner", "run", "task"
		filter := client.EventFilter{
			Namespace: match.Namespace,
			Service:   match.Service,
			OwnerKind: match.OwnerKind,
			OwnerID:   match.OwnerID,
			RunID:     match.RunID,
			TaskID:    match.TaskID,
			Types:     []string{"different.type", match.Type},
		}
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
				db := newFakeJournalPGDB()
				store := newFakePostgresEventJournalStore(t, db, "public", EventJournalConfig{
					MaxEvents: 10,
					MaxAge:    time.Hour,
					Clock:     pgJournalNow,
				})
				nonmatch := match
				nonmatch.EventID = "wrong-dimension"
				tc.change(&nonmatch)
				requireJournalInsert(t, journalAppend(t.Context(), store, nonmatch), 1, "wrong-dimension")
				requireJournalInsert(t, journalAppend(t.Context(), store, match), 2, "visible")
				page := journalList(t, store, EventJournalQuery{Filter: filter})
				requireJournalPage(t, page, 1, 2, false, 2)
				assert.Equal(t, "visible", page.Events[0].EventID)
				db.mu.Lock()
				lastQuerySQL := db.querySQLs[len(db.querySQLs)-1]
				db.mu.Unlock()
				assert.Contains(t, lastQuerySQL, "namespace = $3")
				assert.Contains(t, lastQuerySQL, "event_type = ANY($4)")
			})
		}
	})

	t.Run("allow scans across batches without losing events", func(t *testing.T) {
		db := newFakeJournalPGDB()
		store := newFakePostgresEventJournalStore(t, db, "public", EventJournalConfig{
			MaxEvents: 1000,
			MaxAge:    time.Hour,
			Clock:     pgJournalNow,
		})
		const total = 300
		for i := 1; i <= total; i++ {
			id := fmt.Sprintf("e-%03d", i)
			requireJournalInsert(t, journalAppend(t.Context(), store, journalTestEvent(id)), uint64(i), id)
		}
		query := EventJournalQuery{
			Filter: client.EventFilter{Limit: 2},
			Allow: func(ev client.JournalEvent) bool {
				return ev.EventID == "e-130" || ev.EventID == "e-290"
			},
		}
		page := journalList(t, store, query)
		requireJournalPage(t, page, 1, 290, false, 130, 290)
		query.Filter.AfterCursor = page.NextCursor
		page2 := journalList(t, store, query)
		requireJournalPage(t, page2, 1, 300, false)
	})

	t.Run("truncation tracks retained rows outside pushed down filters", func(t *testing.T) {
		store := newFakePostgresEventJournalStore(t, newFakeJournalPGDB(), "public", EventJournalConfig{
			MaxEvents: 10,
			MaxAge:    time.Hour,
			Clock:     pgJournalNow,
		})
		matching := journalTestEvent("matching")
		matching.Namespace = "ops"
		other := journalTestEvent("other-namespace")
		other.Namespace = "other"
		requireJournalInsert(t, journalAppend(t.Context(), store, matching), 1, "matching")
		requireJournalInsert(t, journalAppend(t.Context(), store, other), 2, "other-namespace")
		page := journalList(t, store, EventJournalQuery{Filter: client.EventFilter{
			Namespace: "ops",
			Limit:     1,
		}})
		requireJournalPage(t, page, 1, 1, false, 1)
	})

	t.Run("allow receives cloned events", func(t *testing.T) {
		store := newFakePostgresEventJournalStore(t, newFakeJournalPGDB(), "public", EventJournalConfig{
			MaxEvents: 10,
			MaxAge:    time.Hour,
			Clock:     pgJournalNow,
		})
		requireJournalInsert(t, journalAppend(t.Context(), store, journalTestEvent("original")), 1, "original")
		page := journalList(t, store, EventJournalQuery{
			Filter: client.EventFilter{Limit: 1},
			Allow: func(ev client.JournalEvent) bool {
				ev.EventID = "mutated"
				ev.Payload[0] = 'X'
				return true
			},
		})
		require.Len(t, page.Events, 1)
		assert.Equal(t, "original", page.Events[0].EventID)
		assert.JSONEq(t, `{"status":"ready"}`, string(page.Events[0].Payload))
	})
}

func TestPostgresEventJournalStorePageLimitsAndCursorOverflow(t *testing.T) {
	db := newFakeJournalPGDB()
	store := newFakePostgresEventJournalStore(t, db, "public", EventJournalConfig{
		MaxEvents: 1000,
		MaxAge:    time.Hour,
		Clock:     pgJournalNow,
	})
	const total = 501
	for i := 1; i <= total; i++ {
		id := fmt.Sprintf("seed-%d", i)
		requireJournalInsert(t, journalAppend(t.Context(), store, journalTestEvent(id)), uint64(i), id)
	}
	defaults := journalList(t, store, EventJournalQuery{})
	capped := journalList(t, store, EventJournalQuery{Filter: client.EventFilter{Limit: 501}})
	assert.Equal(t, uint64(1), defaults.EarliestCursor)
	assert.Equal(t, uint64(100), defaults.NextCursor)
	assert.False(t, defaults.Gap)
	assert.Equal(t, uint64(1), capped.EarliestCursor)
	assert.Equal(t, uint64(500), capped.NextCursor)
	assert.False(t, capped.Gap)
	assert.Len(t, defaults.Events, 100)
	assert.Len(t, capped.Events, 500)
	assert.Equal(t, "seed-1", defaults.Events[0].EventID)
	assert.Equal(t, "seed-500", capped.Events[499].EventID)

	db.mu.Lock()
	queriesBefore := db.queryCalls
	db.mu.Unlock()
	overflowCursor := uint64(math.MaxInt64) + 10
	page := journalList(t, store, EventJournalQuery{Filter: client.EventFilter{AfterCursor: overflowCursor}})
	requireJournalPage(t, page, 1, overflowCursor, false)
	assert.NotNil(t, page.Events)
	assert.Empty(t, page.Events)
	db.mu.Lock()
	assert.Equal(t, queriesBefore, db.queryCalls, "overflow guard must skip event scan")
	db.mu.Unlock()
}

func TestPostgresEventJournalStoreDatabaseAndDecodeErrors(t *testing.T) {
	now := pgJournalNow()
	newStore := func(t *testing.T, cfg EventJournalConfig) (*fakeJournalPGDB, *PostgresEventJournalStore) {
		t.Helper()
		db := newFakeJournalPGDB()
		if cfg.Clock == nil {
			cfg.Clock = func() time.Time { return now }
		}
		return db, newFakePostgresEventJournalStore(t, db, "public", cfg)
	}

	t.Run("missing meta reads as fresh", func(t *testing.T) {
		_, store := newStore(t, EventJournalConfig{})
		requireJournalPage(t, journalList(t, store, EventJournalQuery{}), 0, 0, false)
	})

	t.Run("begin error", func(t *testing.T) {
		db, store := newStore(t, EventJournalConfig{})
		db.beginErr = errors.New("begin boom")
		_, _, err := store.Append(t.Context(), journalTestEvent("ev"))
		require.ErrorContains(t, err, "begin boom")
		assert.Empty(t, db.snapshotNotifies())
	})

	t.Run("commit error rolls back and suppresses wake", func(t *testing.T) {
		db, store := newStore(t, EventJournalConfig{})
		db.commitErr = errors.New("commit boom")
		wake, unsubscribe := store.Subscribe()
		defer unsubscribe()
		_, _, err := store.Append(t.Context(), journalTestEvent("ev"))
		require.ErrorContains(t, err, "commit boom")
		select {
		case <-wake:
			t.Fatal("failed commit must not notify subscribers")
		case <-time.After(50 * time.Millisecond):
		}
		assert.GreaterOrEqual(t, db.rollbackCalls, 1)
		assert.Empty(t, db.snapshotRows())
		_, _, exists := db.snapshotMeta()
		assert.False(t, exists, "failed commit must roll back bootstrapped meta")
	})

	for _, tc := range []struct {
		name   string
		setup  func(*fakeJournalPGDB)
		target string
	}{
		{"bootstrap error", func(db *fakeJournalPGDB) { db.addExecError("INSERT INTO", errors.New("bootstrap boom")) }, "bootstrap boom"},
		{"lock meta error", func(db *fakeJournalPGDB) { db.addQueryRowError("FOR UPDATE", errors.New("lock boom")) }, "lock boom"},
		{"select event error", func(db *fakeJournalPGDB) { db.addQueryRowError("WHERE event_id = $1", errors.New("select boom")) }, "select boom"},
		{"insert error", func(db *fakeJournalPGDB) { db.addExecError("(cursor, event_id", errors.New("insert boom")) }, "insert boom"},
		{"delete expired error", func(db *fakeJournalPGDB) { db.addExecError("created_at <", errors.New("expire boom")) }, "expire boom"},
		{"update meta error", func(db *fakeJournalPGDB) { db.addExecError("UPDATE", errors.New("update boom")) }, "update boom"},
		{"notify error", func(db *fakeJournalPGDB) { db.addExecError("SELECT pg_notify", errors.New("notify boom")) }, "notify boom"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, store := newStore(t, EventJournalConfig{})
			tc.setup(db)
			_, _, err := store.Append(t.Context(), journalTestEvent("ev"))
			require.ErrorContains(t, err, tc.target)
			assert.Empty(t, db.snapshotRows())
			assert.Empty(t, db.snapshotNotifies())
		})
	}

	t.Run("delete overflow error", func(t *testing.T) {
		db, store := newStore(t, EventJournalConfig{MaxEvents: 1})
		requireJournalInsert(t, journalAppend(t.Context(), store, journalTestEvent("first")), 1, "first")
		db.mu.Lock()
		db.addExecError("ORDER BY cursor DESC", errors.New("overflow boom"))
		db.mu.Unlock()
		_, _, err := store.Append(t.Context(), journalTestEvent("second"))
		require.ErrorContains(t, err, "overflow boom")
		rows := db.snapshotRows()
		require.Len(t, rows, 1)
		assert.Equal(t, "first", rows[0].eventID)
	})

	t.Run("corrupt stored event on duplicate append", func(t *testing.T) {
		db, store := newStore(t, EventJournalConfig{})
		db.seedRawRow(fakeJournalPGRow{cursor: 1, eventID: "corrupt", eventJSON: []byte("{bad")})
		_, _, err := store.Append(t.Context(), journalTestEvent("corrupt"))
		require.ErrorContains(t, err, "decode event")
	})

	t.Run("list errors", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			setup func(*fakeJournalPGDB)
		}{
			{"meta error", func(db *fakeJournalPGDB) { db.addQueryRowError("SELECT earliest_cursor", errors.New("meta boom")) }},
			{"live min error", func(db *fakeJournalPGDB) { db.addQueryRowError("SELECT MIN(cursor)", errors.New("min boom")) }},
			{"query error", func(db *fakeJournalPGDB) { db.queryErr = errors.New("query boom") }},
			{"rows err", func(db *fakeJournalPGDB) { db.rowsErr = errors.New("rows boom") }},
			{"scan error", func(db *fakeJournalPGDB) { db.scanErr = errors.New("scan boom") }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				db, store := newStore(t, EventJournalConfig{})
				requireJournalInsert(t, journalAppend(t.Context(), store, journalTestEvent("visible")), 1, "visible")
				db.mu.Lock()
				tc.setup(db)
				db.mu.Unlock()
				_, err := store.ListAfter(t.Context(), EventJournalQuery{})
				require.Error(t, err)
			})
		}
	})

	t.Run("corrupt stored event on list", func(t *testing.T) {
		db, store := newStore(t, EventJournalConfig{})
		db.seedRawRow(fakeJournalPGRow{
			cursor:    1,
			eventID:   "bad",
			namespace: "public",
			eventType: "t",
			createdAt: now,
			eventJSON: []byte("{bad"),
		})
		_, err := store.ListAfter(t.Context(), EventJournalQuery{})
		require.ErrorContains(t, err, "decode event")
	})

	t.Run("negative metadata cursor", func(t *testing.T) {
		db, store := newStore(t, EventJournalConfig{})
		db.mu.Lock()
		db.state.metaExists = true
		db.state.earliest = -1
		db.mu.Unlock()
		_, err := store.ListAfter(t.Context(), EventJournalQuery{})
		require.ErrorContains(t, err, "negative cursor in metadata")
	})
}

func TestPostgresEventJournalStoreNotifyBeforeCommitAndSubscribeLifecycle(t *testing.T) {
	db := newFakeJournalPGDB()
	store := newFakePostgresEventJournalStore(t, db, "public", EventJournalConfig{
		MaxEvents: 10,
		MaxAge:    time.Hour,
		Clock:     pgJournalNow,
	})
	a, unsubscribeA := store.Subscribe()
	b, _ := store.Subscribe()
	first := journalAppend(t.Context(), store, journalTestEvent("first"))
	requireJournalInsert(t, first, 1, "first")
	requireJournalWake(t, a)
	requireJournalWake(t, b)
	notifies := db.snapshotNotifies()
	require.Len(t, notifies, 1)
	assert.Equal(t, store.channel, notifies[0].channel)
	assert.Len(t, notifies[0].channel, 23)
	assert.Zero(t, notifies[0].commitsAtCall)
	txLogs := db.snapshotTxLogs()
	require.Len(t, txLogs, 1)
	assert.True(t, txLogs[0].committed)
	assert.Greater(t, indexContainingJournalSQL(txLogs[0].sqls, "SELECT pg_notify"), indexContainingJournalSQL(txLogs[0].sqls, "SET earliest_cursor"))

	unsubscribeA()
	drainJournalWakeups(a)
	requireJournalInsert(t, journalAppend(t.Context(), store, journalTestEvent("second")), 2, "second")
	requireJournalWake(t, b)
	select {
	case _, open := <-a:
		require.False(t, open, "unsubscribed reader received a new wake")
	default:
	}
	require.NoError(t, store.Close())
	requireClosedJournalSubscription(t, b)
	require.NoError(t, store.Close())
}

type fakeJournalListenerConn struct {
	mu            sync.Mutex
	execSQLs      []string
	execErr       error
	notifications chan *pgconn.Notification
	waitErr       chan error
	closed        atomic.Bool
	waitReturned  chan struct{}
	waitOnce      sync.Once
}

func newFakeJournalListenerConn() *fakeJournalListenerConn {
	return &fakeJournalListenerConn{
		notifications: make(chan *pgconn.Notification, 8),
		waitErr:       make(chan error, 1),
		waitReturned:  make(chan struct{}),
	}
}

func (c *fakeJournalListenerConn) Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error) {
	if err := ctx.Err(); err != nil {
		return pgconn.CommandTag{}, err
	}
	c.mu.Lock()
	c.execSQLs = append(c.execSQLs, sql)
	c.mu.Unlock()
	if c.execErr != nil {
		return pgconn.CommandTag{}, c.execErr
	}
	return pgconn.NewCommandTag("LISTEN"), nil
}

func (c *fakeJournalListenerConn) WaitForNotification(ctx context.Context) (*pgconn.Notification, error) {
	defer c.waitOnce.Do(func() { close(c.waitReturned) })
	select {
	case notification := <-c.notifications:
		if notification == nil {
			return nil, errors.New("notifications closed")
		}
		return notification, nil
	case err := <-c.waitErr:
		if err == nil {
			err = errors.New("listener disconnected")
		}
		return nil, err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *fakeJournalListenerConn) Close(ctx context.Context) error {
	c.closed.Store(true)
	return nil
}

func (c *fakeJournalListenerConn) execCalls() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.execSQLs...)
}

type fakeJournalListenerDialer struct {
	mu    sync.Mutex
	calls int
	dial  func(ctx context.Context, call int) (eventJournalListenerConn, error)
}

func (d *fakeJournalListenerDialer) Dial(ctx context.Context) (eventJournalListenerConn, error) {
	d.mu.Lock()
	d.calls++
	call := d.calls
	dial := d.dial
	d.mu.Unlock()
	return dial(ctx, call)
}

func (d *fakeJournalListenerDialer) Calls() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.calls
}

func attachFakeJournalListener(
	t *testing.T,
	store *PostgresEventJournalStore,
	dial func(ctx context.Context, call int) (eventJournalListenerConn, error),
) *fakeJournalListenerDialer {
	t.Helper()
	dialer := &fakeJournalListenerDialer{dial: dial}
	store.dialListener = dialer.Dial
	store.listenInitialBackoff = time.Millisecond
	store.listenMaxBackoff = 4 * time.Millisecond
	store.startListener()
	return dialer
}

func TestPostgresEventJournalStoreListenerFanOutReconnectAndClose(t *testing.T) {
	db := newFakeJournalPGDB()
	store := newFakePostgresEventJournalStore(t, db, "tenant_a", EventJournalConfig{
		MaxEvents: 10,
		MaxAge:    time.Hour,
		Clock:     pgJournalNow,
	})
	var connsMu sync.Mutex
	var conns []*fakeJournalListenerConn
	connAt := func(index int) *fakeJournalListenerConn {
		connsMu.Lock()
		defer connsMu.Unlock()
		if index < len(conns) {
			return conns[index]
		}
		return nil
	}
	dialer := attachFakeJournalListener(t, store, func(ctx context.Context, call int) (eventJournalListenerConn, error) {
		conn := newFakeJournalListenerConn()
		connsMu.Lock()
		conns = append(conns, conn)
		connsMu.Unlock()
		return conn, nil
	})
	store.startListener()
	waitForJournalCondition(t, "initial LISTEN", func() bool {
		conn := connAt(0)
		return dialer.Calls() == 1 && conn != nil && len(conn.execCalls()) == 1
	})
	conn1 := connAt(0)
	require.NotNil(t, conn1)
	assert.Equal(t, []string{"LISTEN " + store.channel}, conn1.execCalls())

	wake, unsubscribe := store.Subscribe()
	defer unsubscribe()
	conn1.notifications <- &pgconn.Notification{Channel: store.channel, Payload: "1"}
	requireJournalWake(t, wake)
	drainJournalWakeups(wake)

	conn1.notifications <- &pgconn.Notification{Channel: "other_channel", Payload: "x"}
	select {
	case <-wake:
		t.Fatal("notification for a different channel woke the subscriber")
	case <-time.After(30 * time.Millisecond):
	}

	conn1.waitErr <- errors.New("connection reset")
	waitForJournalCondition(t, "reconnect LISTEN", func() bool {
		conn := connAt(1)
		return dialer.Calls() >= 2 && conn != nil && len(conn.execCalls()) >= 1
	})
	conn2 := connAt(1)
	require.NotNil(t, conn2)
	assert.Equal(t, []string{"LISTEN " + store.channel}, conn2.execCalls())
	requireJournalWake(t, wake)
	assert.True(t, conn1.closed.Load(), "disconnected listener connection must be closed")

	closedErr := make(chan error, 1)
	go func() { closedErr <- store.Close() }()
	select {
	case err := <-closedErr:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("Close hung while waiting for listener goroutine")
	}
	store.listenerMu.Lock()
	done := store.listenerDone
	store.listenerMu.Unlock()
	require.NotNil(t, done)
	select {
	case <-done:
	default:
		t.Fatal("listener goroutine still running after Close")
	}
	assert.True(t, conn2.closed.Load(), "listener connection must be closed on Close")
	closedWake, closedUnsub := store.Subscribe()
	requireClosedJournalSubscription(t, closedWake)
	closedUnsub()
}

func TestPostgresEventJournalStoreListenerRetriesAndBackoff(t *testing.T) {
	initialDefault, maxDefault := (&PostgresEventJournalStore{}).listenBackoffs()
	assert.Equal(t, defaultEventJournalListenInitialBackoff, initialDefault)
	assert.Equal(t, defaultEventJournalListenMaxBackoff, maxDefault)
	assert.Equal(t, 200*time.Millisecond, nextEventJournalBackoff(100*time.Millisecond, time.Second))
	assert.Equal(t, time.Second, nextEventJournalBackoff(600*time.Millisecond, time.Second))
	assert.Equal(t, time.Second, nextEventJournalBackoff(0, time.Second))

	db := newFakeJournalPGDB()
	store := newFakePostgresEventJournalStore(t, db, "public", EventJournalConfig{
		MaxEvents: 10,
		MaxAge:    time.Hour,
		Clock:     pgJournalNow,
	})
	var mu sync.Mutex
	var conn3 *fakeJournalListenerConn
	dialer := attachFakeJournalListener(t, store, func(ctx context.Context, call int) (eventJournalListenerConn, error) {
		switch call {
		case 1:
			return nil, errors.New("dial boom")
		case 2:
			conn := newFakeJournalListenerConn()
			conn.execErr = errors.New("listen boom")
			return conn, nil
		default:
			conn := newFakeJournalListenerConn()
			mu.Lock()
			if conn3 == nil {
				conn3 = conn
			}
			mu.Unlock()
			return conn, nil
		}
	})
	waitForJournalCondition(t, "listener recovery after dial and LISTEN errors", func() bool {
		mu.Lock()
		conn := conn3
		mu.Unlock()
		return dialer.Calls() >= 3 && conn != nil && len(conn.execCalls()) >= 1
	})
	require.NoError(t, store.Close())

	blockedStore := newFakePostgresEventJournalStore(t, newFakeJournalPGDB(), "public", EventJournalConfig{})
	blockedDialer := attachFakeJournalListener(t, blockedStore, func(ctx context.Context, call int) (eventJournalListenerConn, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})
	waitForJournalCondition(t, "blocked dial started", func() bool { return blockedDialer.Calls() >= 1 })
	closeDone := make(chan error, 1)
	go func() { closeDone <- blockedStore.Close() }()
	select {
	case err := <-closeDone:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("Close hung while dialer was blocked on context cancellation")
	}
}
