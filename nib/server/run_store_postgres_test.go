package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
)

type fakeRunPostgresRow struct {
	runID      string
	namespace  string
	updatedAt  time.Time
	recordJSON []byte
}

type fakeRunPostgresState struct {
	rows map[string]fakeRunPostgresRow
}

func newFakeRunPostgresState() *fakeRunPostgresState {
	return &fakeRunPostgresState{rows: make(map[string]fakeRunPostgresRow)}
}

func (s *fakeRunPostgresState) clone() *fakeRunPostgresState {
	out := newFakeRunPostgresState()
	for runID, row := range s.rows {
		out.rows[runID] = fakeRunPostgresRow{
			runID:      row.runID,
			namespace:  row.namespace,
			updatedAt:  row.updatedAt,
			recordJSON: append([]byte(nil), row.recordJSON...),
		}
	}
	return out
}

type fakeRunPostgresTxLog struct {
	committed bool
	sqls      []string
}

type fakeRunPostgresDB struct {
	mu    sync.Mutex
	state *fakeRunPostgresState

	beginCalls    int
	commitCalls   int
	rollbackCalls int
	execCalls     int
	insertCalls   int
	updateCalls   int
	queryCalls    int
	queryRowCalls int

	beginErr    error
	selectErr   error
	insertErr   error
	updateErr   error
	commitErr   error
	rollbackErr error
	getErr      error
	listErr     error
	rowsErr     error

	listOrder []string

	alwaysConflict  bool
	raceInsertOnce  func(*fakeRunPostgresState)
	raceInsertFired bool

	lastSQL        string
	lastArgs       []any
	lastInsertSQL  string
	lastInsertArgs []any
	lastUpdateSQL  string
	lastUpdateArgs []any
	txLogs         []fakeRunPostgresTxLog
}

func newFakeRunPostgresDB() *fakeRunPostgresDB {
	return &fakeRunPostgresDB{state: newFakeRunPostgresState()}
}

func (d *fakeRunPostgresDB) Begin(ctx context.Context) (runStoreTx, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.beginCalls++
	if d.beginErr != nil {
		return nil, d.beginErr
	}
	return &fakeRunPostgresTx{db: d, state: d.state.clone()}, nil
}

func (d *fakeRunPostgresDB) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.queryCalls++
	d.lastSQL = sql
	d.lastArgs = append([]any(nil), args...)
	if d.listErr != nil {
		return nil, d.listErr
	}
	order := d.listOrder
	if order == nil {
		for runID := range d.state.rows {
			order = append(order, runID)
		}
		sort.Strings(order)
	}
	rows := make([]fakeRunPostgresRowScanner, 0, len(order))
	for _, runID := range order {
		row, ok := d.state.rows[runID]
		if !ok {
			continue
		}
		rows = append(rows, fakeRunPostgresRowScanner{
			found:  true,
			values: []any{append([]byte(nil), row.recordJSON...)},
		})
	}
	return &fakeRunPostgresRows{rows: rows, err: d.rowsErr}, nil
}

func (d *fakeRunPostgresDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if err := ctx.Err(); err != nil {
		return fakeRunPostgresRowScanner{err: err}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.queryRowCalls++
	d.lastSQL = sql
	d.lastArgs = append([]any(nil), args...)
	if d.getErr != nil {
		return fakeRunPostgresRowScanner{err: d.getErr}
	}
	runID, _ := args[0].(string)
	row, ok := d.state.rows[runID]
	if !ok {
		return fakeRunPostgresRowScanner{}
	}
	return fakeRunPostgresRowScanner{
		found:  true,
		values: []any{append([]byte(nil), row.recordJSON...)},
	}
}

type fakeRunPostgresTx struct {
	db    *fakeRunPostgresDB
	state *fakeRunPostgresState
	sqls  []string
}

func (t *fakeRunPostgresTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if err := ctx.Err(); err != nil {
		return pgconn.CommandTag{}, err
	}
	t.db.mu.Lock()
	defer t.db.mu.Unlock()
	t.db.execCalls++
	t.db.lastSQL = sql
	t.db.lastArgs = append([]any(nil), args...)
	t.sqls = append(t.sqls, sql)
	switch {
	case strings.Contains(sql, "INSERT INTO"):
		return t.execInsertLocked(sql, args)
	case strings.Contains(sql, "UPDATE "):
		return t.execUpdateLocked(sql, args)
	default:
		return pgconn.CommandTag{}, fmt.Errorf("unexpected run store exec sql: %s", sql)
	}
}

func (t *fakeRunPostgresTx) execInsertLocked(sql string, args []any) (pgconn.CommandTag, error) {
	t.db.insertCalls++
	t.db.lastInsertSQL = sql
	t.db.lastInsertArgs = append([]any(nil), args...)
	if t.db.insertErr != nil {
		return pgconn.CommandTag{}, t.db.insertErr
	}
	row, err := decodeFakeRunMutationArgs(args)
	if err != nil {
		return pgconn.CommandTag{}, err
	}
	if t.db.alwaysConflict {
		return pgconn.NewCommandTag("INSERT 0 0"), nil
	}
	if t.db.raceInsertOnce != nil && !t.db.raceInsertFired {
		t.db.raceInsertFired = true
		t.db.raceInsertOnce(t.db.state)
		return pgconn.NewCommandTag("INSERT 0 0"), nil
	}
	t.state.rows[row.runID] = row
	return pgconn.NewCommandTag("INSERT 0 1"), nil
}

func (t *fakeRunPostgresTx) execUpdateLocked(sql string, args []any) (pgconn.CommandTag, error) {
	t.db.updateCalls++
	t.db.lastUpdateSQL = sql
	t.db.lastUpdateArgs = append([]any(nil), args...)
	if t.db.updateErr != nil {
		return pgconn.CommandTag{}, t.db.updateErr
	}
	row, err := decodeFakeRunMutationArgs(args)
	if err != nil {
		return pgconn.CommandTag{}, err
	}
	if _, ok := t.state.rows[row.runID]; !ok {
		return pgconn.CommandTag{}, fmt.Errorf("update target row %q does not exist", row.runID)
	}
	t.state.rows[row.runID] = row
	return pgconn.NewCommandTag("UPDATE 1"), nil
}

func decodeFakeRunMutationArgs(args []any) (fakeRunPostgresRow, error) {
	if len(args) != 4 {
		return fakeRunPostgresRow{}, fmt.Errorf("run mutation args = %d, want 4", len(args))
	}
	runID, ok := args[0].(string)
	if !ok {
		return fakeRunPostgresRow{}, fmt.Errorf("run_id arg type = %T, want string", args[0])
	}
	namespace, ok := args[1].(string)
	if !ok {
		return fakeRunPostgresRow{}, fmt.Errorf("namespace arg type = %T, want string", args[1])
	}
	updatedAt, ok := args[2].(time.Time)
	if !ok {
		return fakeRunPostgresRow{}, fmt.Errorf("updated_at arg type = %T, want time.Time", args[2])
	}
	raw, ok := args[3].([]byte)
	if !ok {
		return fakeRunPostgresRow{}, fmt.Errorf("record_json arg type = %T, want []byte", args[3])
	}
	return fakeRunPostgresRow{
		runID:      runID,
		namespace:  namespace,
		updatedAt:  updatedAt,
		recordJSON: append([]byte(nil), raw...),
	}, nil
}

func (t *fakeRunPostgresTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if err := ctx.Err(); err != nil {
		return fakeRunPostgresRowScanner{err: err}
	}
	t.db.mu.Lock()
	defer t.db.mu.Unlock()
	t.db.queryRowCalls++
	t.db.lastSQL = sql
	t.db.lastArgs = append([]any(nil), args...)
	t.sqls = append(t.sqls, sql)
	if t.db.selectErr != nil {
		return fakeRunPostgresRowScanner{err: t.db.selectErr}
	}
	runID, _ := args[0].(string)
	row, ok := t.state.rows[runID]
	if !ok {
		return fakeRunPostgresRowScanner{}
	}
	return fakeRunPostgresRowScanner{
		found:  true,
		values: []any{append([]byte(nil), row.recordJSON...)},
	}
}

func (t *fakeRunPostgresTx) Commit(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	t.db.mu.Lock()
	defer t.db.mu.Unlock()
	t.db.commitCalls++
	if t.db.commitErr != nil {
		return t.db.commitErr
	}
	t.db.state = t.state
	t.db.txLogs = append(t.db.txLogs, fakeRunPostgresTxLog{
		committed: true,
		sqls:      append([]string(nil), t.sqls...),
	})
	return nil
}

func (t *fakeRunPostgresTx) Rollback(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	t.db.mu.Lock()
	defer t.db.mu.Unlock()
	t.db.rollbackCalls++
	if t.db.rollbackErr != nil {
		return t.db.rollbackErr
	}
	t.db.txLogs = append(t.db.txLogs, fakeRunPostgresTxLog{
		committed: false,
		sqls:      append([]string(nil), t.sqls...),
	})
	return nil
}

type fakeRunPostgresRowScanner struct {
	found  bool
	values []any
	err    error
}

func (r fakeRunPostgresRowScanner) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	if !r.found {
		return pgx.ErrNoRows
	}
	if len(dest) != 1 {
		return fmt.Errorf("scan dest count = %d, want 1", len(dest))
	}
	target, ok := dest[0].(*[]byte)
	if !ok {
		return fmt.Errorf("scan dest type = %T, want *[]byte", dest[0])
	}
	raw, ok := r.values[0].([]byte)
	if !ok {
		return fmt.Errorf("row value type = %T, want []byte", r.values[0])
	}
	*target = append((*target)[:0], raw...)
	return nil
}

type fakeRunPostgresRows struct {
	pgx.Rows
	rows []fakeRunPostgresRowScanner
	idx  int
	err  error
}

func (r *fakeRunPostgresRows) Next() bool {
	if r.idx >= len(r.rows) {
		return false
	}
	r.idx++
	return true
}

func (r *fakeRunPostgresRows) Scan(dest ...any) error {
	return r.rows[r.idx-1].Scan(dest...)
}

func (r *fakeRunPostgresRows) Close() {}

func (r *fakeRunPostgresRows) Err() error { return r.err }

func seedFakeRunPostgres(t *testing.T, db *fakeRunPostgresDB, record client.RunRecord) {
	t.Helper()
	raw, err := json.Marshal(record)
	require.NoError(t, err)
	db.mu.Lock()
	db.state.rows[record.RunID] = fakeRunPostgresRow{
		runID:      record.RunID,
		namespace:  record.Namespace,
		updatedAt:  record.UpdatedAt,
		recordJSON: raw,
	}
	db.mu.Unlock()
}

func readFakeRunPostgres(t *testing.T, db *fakeRunPostgresDB, runID string) fakeRunPostgresRow {
	t.Helper()
	db.mu.Lock()
	defer db.mu.Unlock()
	row, ok := db.state.rows[runID]
	require.True(t, ok, "missing fake run row %q", runID)
	row.recordJSON = append([]byte(nil), row.recordJSON...)
	return row
}

func decodeFakeRunRecord(t *testing.T, raw []byte) client.RunRecord {
	t.Helper()
	var record client.RunRecord
	require.NoError(t, json.Unmarshal(raw, &record))
	return record
}

func TestPostgresRunStoreConstructorValidation(t *testing.T) {
	t.Parallel()
	_, err := NewPostgresRunStore(nil, "public", RunStoreConfig{})
	require.ErrorContains(t, err, "pool is required")

	_, err = NewPostgresRunStore(new(pgxpool.Pool), "Bad-Schema", RunStoreConfig{})
	require.Error(t, err)

	_, err = newPostgresRunStore(nil, "public", RunStoreConfig{})
	require.ErrorContains(t, err, "database is required")

	db := newFakeRunPostgresDB()
	store, err := newPostgresRunStore(db, "tenant_a", RunStoreConfig{})
	require.NoError(t, err)
	assert.Contains(t, store.sql.selectForUpdate, `"tenant_a"."nib_runs"`)
	assert.Contains(t, store.sql.selectForUpdate, "FOR UPDATE")
	assert.Contains(t, store.sql.insert, "ON CONFLICT (run_id) DO NOTHING")
	assert.NotNil(t, store.clock)
}

func TestPostgresRunStoreUpsertGetListAndNoEviction(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	now := time.Date(2026, 5, 1, 8, 0, 0, 123456789, time.FixedZone("test-offset", 3600))
	db := newFakeRunPostgresDB()
	store, err := newPostgresRunStore(db, "public", RunStoreConfig{
		MaxRuns:         1,
		MaxPayloadBytes: 1,
		Clock:           func() time.Time { return now },
	})
	require.NoError(t, err)

	first, err := store.Upsert(ctx, richRunRequest("run-1"), false)
	require.NoError(t, err)
	assert.Equal(t, now.UTC(), first.CreatedAt)
	assert.Equal(t, now.UTC(), first.UpdatedAt)
	assert.Same(t, time.UTC, first.UpdatedAt.Location())
	stored := readFakeRunPostgres(t, db, "run-1")
	assert.Equal(t, "team-a", stored.namespace)
	assert.True(t, stored.updatedAt.Equal(first.UpdatedAt))
	assert.Same(t, time.UTC, stored.updatedAt.Location())
	decoded := decodeFakeRunRecord(t, stored.recordJSON)
	assert.Equal(t, first, decoded)
	assert.True(t, decoded.UpdatedAt.Equal(stored.updatedAt), "column and JSON timestamps must be strictly consistent")
	assert.Equal(t, 1, db.insertCalls)
	assert.Zero(t, db.updateCalls)

	now = now.Add(time.Minute)
	attached, err := store.AttachTasks(ctx, model.RunRef{RunID: "run-1"}, "team-a", []string{"task-1", "task-2", "task-1"})
	require.NoError(t, err)
	assert.Equal(t, []string{"task-1", "task-2"}, attached.TaskIDs)
	assert.Equal(t, 1, db.updateCalls)
	assert.Contains(t, db.lastUpdateSQL, "UPDATE ")
	assert.Equal(t, "run-1", db.lastUpdateArgs[0])
	assert.Equal(t, "team-a", db.lastUpdateArgs[1])

	update := client.UpsertRunRequest{RunID: "run-1", Namespace: "team-a", RunKind: "replay"}
	merged, err := store.Upsert(ctx, update, false)
	require.NoError(t, err)
	assert.Equal(t, "replay", merged.RunKind)
	assert.Equal(t, first.Service, merged.Service)
	assert.Equal(t, first.DisplayName, merged.DisplayName)
	assert.Equal(t, first.Labels, merged.Labels)
	assert.Equal(t, first.PlannedNodes, merged.PlannedNodes)
	assert.Equal(t, []string{"task-1", "task-2"}, merged.TaskIDs)
	assert.True(t, first.CreatedAt.Equal(merged.CreatedAt))
	assert.True(t, now.UTC().Equal(merged.UpdatedAt))

	_, err = store.Upsert(ctx, client.UpsertRunRequest{RunID: "run-1", Namespace: "other-team"}, false)
	require.ErrorIs(t, err, ErrRunNamespaceConflict)
	storedAfterConflict := readFakeRunPostgres(t, db, "run-1")
	assert.Equal(t, "team-a", storedAfterConflict.namespace)
	assert.True(t, merged.UpdatedAt.Equal(decodeFakeRunRecord(t, storedAfterConflict.recordJSON).UpdatedAt))

	run2 := richRunRequest("run-2")
	now = now.Add(time.Minute)
	_, err = store.Upsert(ctx, run2, false)
	require.NoError(t, err)
	run3 := richRunRequest("run-3")
	now = now.Add(time.Minute)
	_, err = store.Upsert(ctx, run3, false)
	require.NoError(t, err)
	run4 := richRunRequest("run-4")
	now = now.Add(-time.Minute)
	_, err = store.Upsert(ctx, run4, false)
	require.NoError(t, err)

	db.mu.Lock()
	db.listOrder = []string{"run-1", "run-2", "run-4", "run-3"}
	db.mu.Unlock()
	listed, err := store.List(ctx)
	require.NoError(t, err)
	assert.Len(t, listed, 4, "PostgresRunStore must not evict by MaxRuns")
	assert.Equal(t, []string{"run-3", "run-2", "run-4", "run-1"}, listedRunIDs(listed))
	assert.Equal(t, 1, db.queryCalls)

	got, found, err := store.Get(ctx, "run-1")
	require.NoError(t, err)
	require.True(t, found)
	got.Labels["tier"] = "mutated"
	got.PlannedNodes[0].DependsOn[0] = "mutated"
	got.TaskIDs[0] = "mutated"
	again, found, err := store.Get(ctx, "run-1")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "gold", again.Labels["tier"])
	assert.Equal(t, []string{"upstream"}, again.PlannedNodes[0].DependsOn)
	assert.Equal(t, []string{"task-1", "task-2"}, again.TaskIDs)

	missing, found, err := store.Get(ctx, "missing")
	require.NoError(t, err)
	assert.False(t, found)
	assert.Equal(t, client.RunRecord{}, missing)
	_, found, err = store.Get(ctx, "   ")
	require.NoError(t, err)
	assert.False(t, found, "Get must not impose extra run_id validation")
}

func TestPostgresRunStoreAttachTasksMergeAndSkipUnchanged(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	now := time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)
	db := newFakeRunPostgresDB()
	store, err := newPostgresRunStore(db, "public", RunStoreConfig{Clock: func() time.Time { return now }})
	require.NoError(t, err)

	created, err := store.AttachTasks(ctx, model.RunRef{
		RunID: "r1", Service: "compute", RunKind: "batch", DisplayName: "Batch",
	}, "team-a", []string{"t1", "t2", "t1"})
	require.NoError(t, err)
	assert.Equal(t, []string{"t1", "t2"}, created.TaskIDs)
	assert.Equal(t, "compute", created.Service)
	assert.Equal(t, "Batch", created.DisplayName)
	assert.True(t, now.Equal(created.CreatedAt))
	assert.True(t, now.Equal(created.UpdatedAt))
	assert.Equal(t, 1, db.insertCalls)

	_, err = store.Upsert(ctx, client.UpsertRunRequest{RunID: "r2", Namespace: "team-a"}, false)
	require.NoError(t, err)
	beforeFill := readFakeRunPostgres(t, db, "r2")
	now = now.Add(time.Minute)
	filled, err := store.AttachTasks(ctx, model.RunRef{
		RunID: "r2", Service: "compute", RunKind: "batch", DisplayName: "Filled",
	}, "team-a", []string{"t1"})
	require.NoError(t, err)
	assert.Equal(t, "compute", filled.Service)
	assert.Equal(t, "batch", filled.RunKind)
	assert.Equal(t, "Filled", filled.DisplayName)
	assert.Equal(t, []string{"t1"}, filled.TaskIDs)
	assert.False(t, beforeFill.updatedAt.Equal(filled.UpdatedAt))
	updatesAfterFill := db.updateCalls
	commitsAfterFill := db.commitCalls

	now = now.Add(time.Minute)
	unchanged, err := store.AttachTasks(ctx, model.RunRef{
		RunID: "r2", Service: "compute", RunKind: "batch", DisplayName: "Filled",
	}, "team-a", []string{"t1"})
	require.NoError(t, err)
	assert.Equal(t, filled, unchanged)
	assert.Equal(t, updatesAfterFill, db.updateCalls, "idempotent AttachTasks must skip UPDATE")
	assert.True(t, filled.UpdatedAt.Equal(unchanged.UpdatedAt))
	assert.Equal(t, commitsAfterFill+1, db.commitCalls)

	now = now.Add(time.Minute)
	appended, err := store.AttachTasks(ctx, model.RunRef{
		RunID: "r2", Service: "compute", RunKind: "batch", DisplayName: "Filled",
	}, "team-a", []string{"t2", "t3"})
	require.NoError(t, err)
	assert.Equal(t, []string{"t1", "t2", "t3"}, appended.TaskIDs)
	assert.Equal(t, updatesAfterFill+1, db.updateCalls)
	assert.True(t, now.UTC().Equal(appended.UpdatedAt))

	_, err = store.AttachTasks(ctx, model.RunRef{RunID: "r2"}, "other-team", []string{"t4"})
	require.ErrorIs(t, err, ErrRunNamespaceConflict)

	beginBeforeInvalid := db.beginCalls
	_, err = store.AttachTasks(ctx, model.RunRef{RunID: "bad"}, "", []string{"t1"})
	require.Error(t, err)
	assert.Equal(t, beginBeforeInvalid, db.beginCalls, "invalid attachment must fail before opening a transaction")
}

func TestPostgresRunStoreConcurrentInsertRaceRetries(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	base := time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC)

	t.Run("different namespace becomes conflict", func(t *testing.T) {
		t.Parallel()
		db := newFakeRunPostgresDB()
		db.raceInsertOnce = func(state *fakeRunPostgresState) {
			raw, err := json.Marshal(client.RunRecord{
				RunID: "race-run", Namespace: "other-team", CreatedAt: base, UpdatedAt: base,
			})
			if err != nil {
				t.Fatalf("marshal racing run: %v", err)
			}
			state.rows["race-run"] = fakeRunPostgresRow{
				runID: "race-run", namespace: "other-team", updatedAt: base, recordJSON: raw,
			}
		}
		store, err := newPostgresRunStore(db, "public", RunStoreConfig{Clock: func() time.Time { return base }})
		require.NoError(t, err)

		_, err = store.Upsert(ctx, richRunRequest("race-run"), false)
		require.ErrorIs(t, err, ErrRunNamespaceConflict)
		assert.Equal(t, 2, db.beginCalls, "INSERT conflict must retry with a fresh SELECT FOR UPDATE")
		assert.Equal(t, 1, db.insertCalls, "retry must observe the committed row and not insert again")
		assert.Zero(t, db.updateCalls)
		assert.Zero(t, db.commitCalls)
		assert.Equal(t, "other-team", readFakeRunPostgres(t, db, "race-run").namespace)
	})

	t.Run("same namespace merges after retry", func(t *testing.T) {
		t.Parallel()
		db := newFakeRunPostgresDB()
		db.raceInsertOnce = func(state *fakeRunPostgresState) {
			raw, err := json.Marshal(client.RunRecord{
				RunID: "merge-run", Namespace: "team-a", TaskIDs: []string{"existing"}, CreatedAt: base, UpdatedAt: base,
			})
			if err != nil {
				t.Fatalf("marshal racing run: %v", err)
			}
			state.rows["merge-run"] = fakeRunPostgresRow{
				runID: "merge-run", namespace: "team-a", updatedAt: base, recordJSON: raw,
			}
		}
		clock := base
		store, err := newPostgresRunStore(db, "public", RunStoreConfig{Clock: func() time.Time { return clock }})
		require.NoError(t, err)

		clock = base.Add(time.Minute)
		got, err := store.AttachTasks(ctx, model.RunRef{RunID: "merge-run", Service: "compute"}, "team-a", []string{"new"})
		require.NoError(t, err)
		assert.Equal(t, []string{"existing", "new"}, got.TaskIDs)
		assert.Equal(t, "compute", got.Service)
		assert.Equal(t, 2, db.beginCalls)
		assert.Equal(t, 1, db.rollbackCalls)
		assert.Equal(t, 1, db.updateCalls)
		assert.Equal(t, 1, db.commitCalls)
	})

	t.Run("retry budget exhausted", func(t *testing.T) {
		t.Parallel()
		db := newFakeRunPostgresDB()
		db.alwaysConflict = true
		store, err := newPostgresRunStore(db, "public", RunStoreConfig{Clock: func() time.Time { return base }})
		require.NoError(t, err)

		_, err = store.Upsert(ctx, richRunRequest("exhausted"), false)
		require.ErrorContains(t, err, "retries exhausted")
		assert.Equal(t, runStorePostgresMaxAttempts, db.beginCalls)
		assert.Equal(t, runStorePostgresMaxAttempts, db.insertCalls)
		assert.Equal(t, runStorePostgresMaxAttempts, db.rollbackCalls)
		assert.Zero(t, db.commitCalls)
	})
}

func TestPostgresRunStoreValidationClosedContextAndNil(t *testing.T) {
	t.Parallel()

	var nilStore *PostgresRunStore
	_, err := nilStore.Upsert(t.Context(), richRunRequest("r"), false)
	require.Error(t, err)
	_, err = nilStore.AttachTasks(t.Context(), model.RunRef{RunID: "r"}, "ns", []string{"t"})
	require.Error(t, err)
	_, _, err = nilStore.Get(t.Context(), "r")
	require.Error(t, err)
	_, err = nilStore.List(t.Context())
	require.Error(t, err)
	require.Error(t, nilStore.Close())

	db := newFakeRunPostgresDB()
	store, err := newPostgresRunStore(db, "public", RunStoreConfig{})
	require.NoError(t, err)

	_, err = store.Upsert(t.Context(), client.UpsertRunRequest{}, false)
	require.ErrorIs(t, err, ErrInvalidRunRecord)
	_, err = store.AttachTasks(t.Context(), model.RunRef{}, "", nil)
	require.Error(t, err)
	assert.Zero(t, db.beginCalls, "request validation must run before SQL")

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = store.Upsert(canceled, client.UpsertRunRequest{}, false)
	require.ErrorIs(t, err, context.Canceled)
	_, err = store.AttachTasks(canceled, model.RunRef{}, "", nil)
	require.ErrorIs(t, err, context.Canceled)
	_, _, err = store.Get(canceled, "r")
	require.ErrorIs(t, err, context.Canceled)
	_, err = store.List(canceled)
	require.ErrorIs(t, err, context.Canceled)
	assert.Zero(t, db.beginCalls)

	require.NoError(t, store.Close())
	require.NoError(t, store.Close(), "Close must be idempotent")
	_, err = store.Upsert(t.Context(), client.UpsertRunRequest{}, false)
	require.ErrorContains(t, err, "run store is closed")
	_, err = store.AttachTasks(t.Context(), model.RunRef{}, "", nil)
	require.ErrorContains(t, err, "run store is closed")
	_, _, err = store.Get(t.Context(), "r")
	require.ErrorContains(t, err, "run store is closed")
	_, err = store.List(t.Context())
	require.ErrorContains(t, err, "run store is closed")
}

func TestPostgresRunStoreDatabaseAndDecodeErrors(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	now := time.Date(2026, 8, 1, 11, 0, 0, 0, time.UTC)
	seedRecord := client.RunRecord{
		RunID: "r1", Namespace: "team-a", CreatedAt: now.Add(-time.Hour), UpdatedAt: now.Add(-time.Hour),
	}

	t.Run("begin error", func(t *testing.T) {
		db := newFakeRunPostgresDB()
		db.beginErr = errors.New("begin boom")
		store, err := newPostgresRunStore(db, "public", RunStoreConfig{Clock: func() time.Time { return now }})
		require.NoError(t, err)
		_, err = store.Upsert(ctx, richRunRequest("r1"), false)
		require.ErrorContains(t, err, "begin boom")
	})

	t.Run("select error and malformed existing row", func(t *testing.T) {
		db := newFakeRunPostgresDB()
		db.selectErr = errors.New("select boom")
		store, err := newPostgresRunStore(db, "public", RunStoreConfig{Clock: func() time.Time { return now }})
		require.NoError(t, err)
		_, err = store.Upsert(ctx, richRunRequest("r1"), false)
		require.ErrorContains(t, err, "select boom")
		assert.Equal(t, 1, db.rollbackCalls)

		db.selectErr = nil
		db.state.rows["r1"] = fakeRunPostgresRow{runID: "r1", recordJSON: []byte("{broken")}
		_, err = store.Upsert(ctx, richRunRequest("r1"), false)
		require.Error(t, err)
		assert.Equal(t, 2, db.rollbackCalls)
	})

	t.Run("insert update and commit errors", func(t *testing.T) {
		db := newFakeRunPostgresDB()
		db.insertErr = errors.New("insert boom")
		store, err := newPostgresRunStore(db, "public", RunStoreConfig{Clock: func() time.Time { return now }})
		require.NoError(t, err)
		_, err = store.Upsert(ctx, richRunRequest("r1"), false)
		require.ErrorContains(t, err, "insert boom")
		assert.Equal(t, 1, db.rollbackCalls)

		db.insertErr = nil
		seedFakeRunPostgres(t, db, seedRecord)
		db.updateErr = errors.New("update boom")
		_, err = store.Upsert(ctx, richRunRequest("r1"), false)
		require.ErrorContains(t, err, "update boom")
		assert.Equal(t, 2, db.rollbackCalls)

		db.updateErr = nil
		db.commitErr = errors.New("commit boom")
		_, err = store.Upsert(ctx, richRunRequest("r1"), false)
		require.ErrorContains(t, err, "commit boom")
		assert.Equal(t, seedRecord.UpdatedAt, readFakeRunPostgres(t, db, "r1").updatedAt)
	})

	t.Run("get and list errors", func(t *testing.T) {
		db := newFakeRunPostgresDB()
		store, err := newPostgresRunStore(db, "public", RunStoreConfig{Clock: func() time.Time { return now }})
		require.NoError(t, err)
		db.getErr = errors.New("get boom")
		_, _, err = store.Get(ctx, "r1")
		require.ErrorContains(t, err, "get boom")

		db.getErr = nil
		db.state.rows["r1"] = fakeRunPostgresRow{runID: "r1", recordJSON: []byte("not-json")}
		_, _, err = store.Get(ctx, "r1")
		require.Error(t, err)

		db.listErr = errors.New("list boom")
		_, err = store.List(ctx)
		require.ErrorContains(t, err, "list boom")

		db.listErr = nil
		db.rowsErr = errors.New("rows boom")
		db.state.rows["r1"] = fakeRunPostgresRow{runID: "r1", recordJSON: []byte(`{"run_id":"r1","namespace":"team-a"}`)}
		_, err = store.List(ctx)
		require.ErrorContains(t, err, "rows boom")
	})
}
