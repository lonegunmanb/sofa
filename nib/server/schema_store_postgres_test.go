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
)

type fakeSchemaPostgresRow struct {
	service    string
	executor   string
	updatedAt  time.Time
	schemaJSON []byte
}

type fakeSchemaPostgresState struct {
	rows map[string]fakeSchemaPostgresRow
}

func newFakeSchemaPostgresState() *fakeSchemaPostgresState {
	return &fakeSchemaPostgresState{rows: make(map[string]fakeSchemaPostgresRow)}
}

func fakeSchemaPostgresKey(service, executor string) string {
	return service + "\x00" + executor
}

func (s *fakeSchemaPostgresState) clone() *fakeSchemaPostgresState {
	out := newFakeSchemaPostgresState()
	for key, row := range s.rows {
		out.rows[key] = fakeSchemaPostgresRow{
			service:    row.service,
			executor:   row.executor,
			updatedAt:  row.updatedAt,
			schemaJSON: append([]byte(nil), row.schemaJSON...),
		}
	}
	return out
}

type fakeSchemaPostgresTxLog struct {
	committed bool
	sqls      []string
}

type fakeSchemaPostgresDB struct {
	mu    sync.Mutex
	state *fakeSchemaPostgresState

	beginCalls    int
	commitCalls   int
	rollbackCalls int
	execCalls     int
	lockCalls     int
	upsertCalls   int
	evictCalls    int
	countCalls    int
	queryCalls    int
	queryRowCalls int

	beginErr    error
	lockErr     error
	upsertErr   error
	countErr    error
	evictErr    error
	commitErr   error
	rollbackErr error
	getErr      error
	listErr     error
	rowsErr     error

	listOrder []string

	lastSQL        string
	lastArgs       []any
	lockKeys       []int64
	lastUpsertSQL  string
	lastUpsertArgs []any
	lastEvictSQL   string
	lastEvictArgs  []any
	lastCountSQL   string
	txLogs         []fakeSchemaPostgresTxLog
}

func newFakeSchemaPostgresDB() *fakeSchemaPostgresDB {
	return &fakeSchemaPostgresDB{state: newFakeSchemaPostgresState()}
}

func (d *fakeSchemaPostgresDB) Begin(ctx context.Context) (schemaStoreTx, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.beginCalls++
	if d.beginErr != nil {
		return nil, d.beginErr
	}
	return &fakeSchemaPostgresTx{db: d, state: d.state.clone()}, nil
}

func (d *fakeSchemaPostgresDB) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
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
	if !strings.Contains(sql, "SELECT schema_json") || strings.Contains(sql, "WHERE") {
		return nil, fmt.Errorf("unexpected schema list sql: %s", sql)
	}
	order := d.listOrder
	if order == nil {
		for key := range d.state.rows {
			order = append(order, key)
		}
		sort.Strings(order)
	}
	rows := make([]fakeSchemaPostgresScanner, 0, len(order))
	for _, key := range order {
		row, ok := d.state.rows[key]
		if !ok {
			continue
		}
		rows = append(rows, fakeSchemaPostgresScanner{
			found:  true,
			values: []any{append([]byte(nil), row.schemaJSON...)},
		})
	}
	return &fakeSchemaPostgresRows{rows: rows, err: d.rowsErr}, nil
}

func (d *fakeSchemaPostgresDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if err := ctx.Err(); err != nil {
		return fakeSchemaPostgresScanner{err: err}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.queryRowCalls++
	d.lastSQL = sql
	d.lastArgs = append([]any(nil), args...)
	if d.getErr != nil {
		return fakeSchemaPostgresScanner{err: d.getErr}
	}
	if !strings.Contains(sql, "SELECT schema_json") || !strings.Contains(sql, "WHERE service = $1 AND executor = $2") {
		return fakeSchemaPostgresScanner{err: fmt.Errorf("unexpected schema get sql: %s", sql)}
	}
	service, _ := args[0].(string)
	executor, _ := args[1].(string)
	row, ok := d.state.rows[fakeSchemaPostgresKey(service, executor)]
	if !ok {
		return fakeSchemaPostgresScanner{}
	}
	return fakeSchemaPostgresScanner{
		found:  true,
		values: []any{append([]byte(nil), row.schemaJSON...)},
	}
}

type fakeSchemaPostgresTx struct {
	db    *fakeSchemaPostgresDB
	state *fakeSchemaPostgresState
	sqls  []string
}

func (t *fakeSchemaPostgresTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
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
	case strings.Contains(sql, "pg_advisory_xact_lock"):
		return t.execLockLocked(args)
	case strings.Contains(sql, "INSERT INTO") && strings.Contains(sql, "ON CONFLICT (service, executor) DO UPDATE"):
		return t.execUpsertLocked(sql, args)
	case strings.Contains(sql, "DELETE FROM") && strings.Contains(sql, "ORDER BY (service = $3) ASC"):
		return t.execEvictLocked(sql, args)
	default:
		return pgconn.CommandTag{}, fmt.Errorf("unexpected schema store exec sql: %s", sql)
	}
}

func (t *fakeSchemaPostgresTx) execLockLocked(args []any) (pgconn.CommandTag, error) {
	t.db.lockCalls++
	if len(args) != 1 {
		return pgconn.CommandTag{}, fmt.Errorf("advisory lock args = %d, want 1", len(args))
	}
	key, ok := args[0].(int64)
	if !ok {
		return pgconn.CommandTag{}, fmt.Errorf("advisory lock key type = %T, want int64", args[0])
	}
	t.db.lockKeys = append(t.db.lockKeys, key)
	if t.db.lockErr != nil {
		return pgconn.CommandTag{}, t.db.lockErr
	}
	return pgconn.NewCommandTag("SELECT 1"), nil
}

func (t *fakeSchemaPostgresTx) execUpsertLocked(sql string, args []any) (pgconn.CommandTag, error) {
	t.db.upsertCalls++
	t.db.lastUpsertSQL = sql
	t.db.lastUpsertArgs = append([]any(nil), args...)
	if t.db.upsertErr != nil {
		return pgconn.CommandTag{}, t.db.upsertErr
	}
	row, err := decodeFakeSchemaMutationArgs(args)
	if err != nil {
		return pgconn.CommandTag{}, err
	}
	t.state.rows[fakeSchemaPostgresKey(row.service, row.executor)] = row
	return pgconn.NewCommandTag("INSERT 0 1"), nil
}

func (t *fakeSchemaPostgresTx) execEvictLocked(sql string, args []any) (pgconn.CommandTag, error) {
	t.db.evictCalls++
	t.db.lastEvictSQL = sql
	t.db.lastEvictArgs = append([]any(nil), args...)
	if t.db.evictErr != nil {
		return pgconn.CommandTag{}, t.db.evictErr
	}
	if len(args) != 4 {
		return pgconn.CommandTag{}, fmt.Errorf("evict args = %d, want 4", len(args))
	}
	currentService, ok := args[0].(string)
	if !ok {
		return pgconn.CommandTag{}, fmt.Errorf("evict service arg type = %T", args[0])
	}
	currentExecutor, ok := args[1].(string)
	if !ok {
		return pgconn.CommandTag{}, fmt.Errorf("evict executor arg type = %T", args[1])
	}
	builtinService, ok := args[2].(string)
	if !ok {
		return pgconn.CommandTag{}, fmt.Errorf("evict builtin arg type = %T", args[2])
	}
	limit, ok := args[3].(int64)
	if !ok {
		return pgconn.CommandTag{}, fmt.Errorf("evict limit arg type = %T, want int64", args[3])
	}
	victims := make([]fakeSchemaPostgresRow, 0, len(t.state.rows))
	for _, row := range t.state.rows {
		if row.service == currentService && row.executor == currentExecutor {
			continue
		}
		victims = append(victims, row)
	}
	sort.Slice(victims, func(i, j int) bool {
		leftBuiltin := victims[i].service == builtinService
		rightBuiltin := victims[j].service == builtinService
		if leftBuiltin != rightBuiltin {
			return !leftBuiltin
		}
		if !victims[i].updatedAt.Equal(victims[j].updatedAt) {
			return victims[i].updatedAt.Before(victims[j].updatedAt)
		}
		if victims[i].service != victims[j].service {
			return victims[i].service < victims[j].service
		}
		return victims[i].executor < victims[j].executor
	})
	deleted := int64(0)
	for index := 0; index < len(victims) && int64(index) < limit; index++ {
		delete(t.state.rows, fakeSchemaPostgresKey(victims[index].service, victims[index].executor))
		deleted++
	}
	return pgconn.NewCommandTag(fmt.Sprintf("DELETE %d", deleted)), nil
}

func decodeFakeSchemaMutationArgs(args []any) (fakeSchemaPostgresRow, error) {
	if len(args) != 4 {
		return fakeSchemaPostgresRow{}, fmt.Errorf("schema mutation args = %d, want 4", len(args))
	}
	service, ok := args[0].(string)
	if !ok {
		return fakeSchemaPostgresRow{}, fmt.Errorf("service arg type = %T, want string", args[0])
	}
	executor, ok := args[1].(string)
	if !ok {
		return fakeSchemaPostgresRow{}, fmt.Errorf("executor arg type = %T, want string", args[1])
	}
	updatedAt, ok := args[2].(time.Time)
	if !ok {
		return fakeSchemaPostgresRow{}, fmt.Errorf("updated_at arg type = %T, want time.Time", args[2])
	}
	raw, ok := args[3].([]byte)
	if !ok {
		return fakeSchemaPostgresRow{}, fmt.Errorf("schema_json arg type = %T, want []byte", args[3])
	}
	return fakeSchemaPostgresRow{
		service:    service,
		executor:   executor,
		updatedAt:  updatedAt,
		schemaJSON: append([]byte(nil), raw...),
	}, nil
}

func (t *fakeSchemaPostgresTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if err := ctx.Err(); err != nil {
		return fakeSchemaPostgresScanner{err: err}
	}
	t.db.mu.Lock()
	defer t.db.mu.Unlock()
	t.db.queryRowCalls++
	t.db.lastSQL = sql
	t.db.lastArgs = append([]any(nil), args...)
	t.sqls = append(t.sqls, sql)
	if t.db.countErr != nil {
		return fakeSchemaPostgresScanner{err: t.db.countErr}
	}
	if !strings.Contains(sql, "SELECT COUNT(*)") {
		return fakeSchemaPostgresScanner{err: fmt.Errorf("unexpected schema tx query: %s", sql)}
	}
	t.db.countCalls++
	t.db.lastCountSQL = sql
	return fakeSchemaPostgresScanner{found: true, values: []any{int64(len(t.state.rows))}}
}

func (t *fakeSchemaPostgresTx) Commit(ctx context.Context) error {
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
	t.db.txLogs = append(t.db.txLogs, fakeSchemaPostgresTxLog{
		committed: true,
		sqls:      append([]string(nil), t.sqls...),
	})
	return nil
}

func (t *fakeSchemaPostgresTx) Rollback(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	t.db.mu.Lock()
	defer t.db.mu.Unlock()
	t.db.rollbackCalls++
	if t.db.rollbackErr != nil {
		return t.db.rollbackErr
	}
	t.db.txLogs = append(t.db.txLogs, fakeSchemaPostgresTxLog{
		committed: false,
		sqls:      append([]string(nil), t.sqls...),
	})
	return nil
}

type fakeSchemaPostgresScanner struct {
	found  bool
	values []any
	err    error
}

func (r fakeSchemaPostgresScanner) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	if !r.found {
		return pgx.ErrNoRows
	}
	if len(dest) != 1 {
		return fmt.Errorf("scan dest count = %d, want 1", len(dest))
	}
	if target, ok := dest[0].(*[]byte); ok {
		raw, ok := r.values[0].([]byte)
		if !ok {
			return fmt.Errorf("row value type = %T, want []byte", r.values[0])
		}
		*target = append((*target)[:0], raw...)
		return nil
	}
	if target, ok := dest[0].(*int64); ok {
		count, ok := r.values[0].(int64)
		if !ok {
			return fmt.Errorf("row value type = %T, want int64", r.values[0])
		}
		*target = count
		return nil
	}
	return fmt.Errorf("unsupported scan dest type %T", dest[0])
}

type fakeSchemaPostgresRows struct {
	pgx.Rows
	rows []fakeSchemaPostgresScanner
	idx  int
	err  error
}

func (r *fakeSchemaPostgresRows) Next() bool {
	if r.idx >= len(r.rows) {
		return false
	}
	r.idx++
	return true
}

func (r *fakeSchemaPostgresRows) Scan(dest ...any) error {
	return r.rows[r.idx-1].Scan(dest...)
}

func (r *fakeSchemaPostgresRows) Close() {}

func (r *fakeSchemaPostgresRows) Err() error { return r.err }

func seedFakeSchemaPostgres(t *testing.T, db *fakeSchemaPostgresDB, schema client.ExecutorSchema) {
	t.Helper()
	raw, err := json.Marshal(schema)
	require.NoError(t, err)
	db.mu.Lock()
	db.state.rows[fakeSchemaPostgresKey(schema.Service, schema.Executor)] = fakeSchemaPostgresRow{
		service:    schema.Service,
		executor:   schema.Executor,
		updatedAt:  schema.UpdatedAt,
		schemaJSON: raw,
	}
	db.mu.Unlock()
}

func readFakeSchemaPostgres(t *testing.T, db *fakeSchemaPostgresDB, service, executor string) (fakeSchemaPostgresRow, bool) {
	t.Helper()
	db.mu.Lock()
	defer db.mu.Unlock()
	row, ok := db.state.rows[fakeSchemaPostgresKey(service, executor)]
	if !ok {
		return fakeSchemaPostgresRow{}, false
	}
	row.schemaJSON = append([]byte(nil), row.schemaJSON...)
	return row, true
}

func fakeSchemaPostgresKeys(t *testing.T, db *fakeSchemaPostgresDB) []string {
	t.Helper()
	db.mu.Lock()
	defer db.mu.Unlock()
	keys := make([]string, 0, len(db.state.rows))
	for _, row := range db.state.rows {
		keys = append(keys, row.service+"/"+row.executor)
	}
	sort.Strings(keys)
	return keys
}

func decodeFakeSchema(t *testing.T, raw []byte) client.ExecutorSchema {
	t.Helper()
	var schema client.ExecutorSchema
	require.NoError(t, json.Unmarshal(raw, &schema))
	return schema
}

func TestPostgresSchemaStoreConstructorValidation(t *testing.T) {
	t.Parallel()
	_, err := NewPostgresSchemaStore(nil, "public", SchemaStoreConfig{})
	require.ErrorContains(t, err, "pool is required")

	_, err = NewPostgresSchemaStore(new(pgxpool.Pool), "Bad-Schema", SchemaStoreConfig{})
	require.Error(t, err)

	_, err = newPostgresSchemaStore(nil, "public", SchemaStoreConfig{})
	require.ErrorContains(t, err, "database is required")

	db := newFakeSchemaPostgresDB()
	store, err := newPostgresSchemaStore(db, "tenant_a", SchemaStoreConfig{})
	require.NoError(t, err)
	assert.Contains(t, store.sql.upsert, `"tenant_a"."nib_executor_schemas"`)
	assert.Equal(t, "SELECT pg_advisory_xact_lock($1)", store.sql.lock)
	assert.Equal(t, schemaStoreAdvisoryLockKey("tenant_a"), store.lockKey)
	assert.Equal(t, defaultSchemaStoreMaxSchemas, store.cfg.MaxSchemas)

	other, err := newPostgresSchemaStore(db, "tenant_b", SchemaStoreConfig{})
	require.NoError(t, err)
	assert.NotEqual(t, store.lockKey, other.lockKey)
	same, err := newPostgresSchemaStore(db, "tenant_a", SchemaStoreConfig{})
	require.NoError(t, err)
	assert.Equal(t, store.lockKey, same.lockKey)
}

func TestPostgresSchemaStorePutGetListAndCopyIsolation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	now := time.Date(2026, 5, 1, 8, 0, 0, 123456789, time.FixedZone("test-offset", 3600))
	db := newFakeSchemaPostgresDB()
	store, err := newPostgresSchemaStore(db, "public", SchemaStoreConfig{
		MaxSchemas: 10,
		Clock:      func() time.Time { return now },
	})
	require.NoError(t, err)

	empty, err := store.List(ctx)
	require.NoError(t, err)
	require.NotNil(t, empty)
	assert.Empty(t, empty)
	requireMissingTestSchema(t, store, "zeta", "shared")

	zeta := schemaFixture("zeta", "shared")
	zeta.UpdatedAt = time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)
	first, err := store.Put(ctx, zeta)
	require.NoError(t, err)
	assert.True(t, now.UTC().Equal(first.UpdatedAt))
	assert.Same(t, time.UTC, first.UpdatedAt.Location())

	stored, ok := readFakeSchemaPostgres(t, db, "zeta", "shared")
	require.True(t, ok)
	assert.Equal(t, "zeta", stored.service)
	assert.Equal(t, "shared", stored.executor)
	assert.True(t, stored.updatedAt.Equal(first.UpdatedAt))
	assert.Same(t, time.UTC, stored.updatedAt.Location())
	assert.Equal(t, first, decodeFakeSchema(t, stored.schemaJSON))

	require.Len(t, db.txLogs, 1)
	txLog := db.txLogs[0]
	require.True(t, txLog.committed)
	require.GreaterOrEqual(t, len(txLog.sqls), 3)
	assert.Equal(t, "SELECT pg_advisory_xact_lock($1)", txLog.sqls[0])
	assert.Contains(t, txLog.sqls[1], "INSERT INTO")
	assert.Contains(t, txLog.sqls[1], "ON CONFLICT (service, executor) DO UPDATE")
	assert.Contains(t, txLog.sqls[2], "SELECT COUNT(*)")
	for _, sql := range txLog.sqls {
		assert.NotContains(t, sql, "DELETE FROM")
	}
	assert.Equal(t, []int64{store.lockKey}, db.lockKeys)
	assert.Equal(t, "zeta", db.lastUpsertArgs[0])
	assert.Equal(t, "shared", db.lastUpsertArgs[1])
	assert.True(t, first.UpdatedAt.Equal(db.lastUpsertArgs[2].(time.Time)))

	alphaShared := putTestSchema(t, store, schemaFixture("alpha", "shared"))
	alphaOther := putTestSchema(t, store, schemaFixture("alpha", "other"))
	db.mu.Lock()
	db.listOrder = []string{
		fakeSchemaPostgresKey("zeta", "shared"),
		fakeSchemaPostgresKey("alpha", "other"),
		fakeSchemaPostgresKey("alpha", "shared"),
	}
	db.mu.Unlock()
	listed, err := store.List(ctx)
	require.NoError(t, err)
	assert.Equal(t, []client.ExecutorSchema{alphaOther, alphaShared, first}, listed)
	assert.Equal(t, []string{"alpha/other", "alpha/shared", "zeta/shared"}, schemaKeys(listed))

	now = now.Add(time.Minute)
	update := schemaFixture("alpha", "shared")
	update.DisplayName = "Replacement"
	update.Version = "2.0"
	update.TaskKinds[0].Kind = "replacement"
	update.UpdatedAt = now.Add(-time.Hour)
	updated, err := store.Put(ctx, update)
	require.NoError(t, err)
	assert.True(t, now.UTC().Equal(updated.UpdatedAt))
	assert.Equal(t, "Replacement", updated.DisplayName)
	assert.Len(t, fakeSchemaPostgresKeys(t, db), 3, "upsert must replace the existing (service, executor) row")
	assert.Equal(t, updated, getTestSchema(t, store, "alpha", "shared"))

	putReturned := putTestSchema(t, store, schemaFixture("team", "worker"))
	mutateSchemaFixture(t, putReturned)
	got, found, err := store.Get(ctx, "team", "worker")
	require.NoError(t, err)
	require.True(t, found)
	mutateSchemaFixture(t, got)
	again, found, err := store.Get(ctx, "team", "worker")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "Batch job", again.TaskKinds[0].DisplayName)
	assert.JSONEq(t, `{"type":"object"}`, string(again.TaskKinds[0].PayloadSchema))
	assert.Equal(t, "Starting", again.TaskKinds[0].Stages[0].Label)

	missing, found, err := store.Get(ctx, "missing", "schema")
	require.NoError(t, err)
	assert.False(t, found)
	assert.Equal(t, client.ExecutorSchema{}, missing)
	_, found, err = store.Get(ctx, "bad service", "../exec")
	require.NoError(t, err)
	assert.False(t, found, "Get must not impose identifier validation")

	weird := schemaFixture("not valid!", "../exec")
	weird.UpdatedAt = now.UTC()
	seedFakeSchemaPostgres(t, db, weird)
	gotWeird, found, err := store.Get(ctx, "not valid!", "../exec")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "not valid!", gotWeird.Service)
	assert.Equal(t, "../exec", gotWeird.Executor)
}

func TestPostgresSchemaStoreEvictionProtectsBuiltinAndCurrent(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	t0 := time.Date(2026, 5, 1, 8, 0, 0, 0, time.UTC)

	t.Run("builtin survives older timestamp", func(t *testing.T) {
		t.Parallel()
		db := newFakeSchemaPostgresDB()
		builtin := schemaFixture(client.BuiltinSchemaService, "old-builtin")
		builtin.UpdatedAt = t0
		svcA := schemaFixture("svc", "a")
		svcA.UpdatedAt = t0.Add(time.Minute)
		svcB := schemaFixture("svc", "b")
		svcB.UpdatedAt = t0.Add(2 * time.Minute)
		seedFakeSchemaPostgres(t, db, builtin)
		seedFakeSchemaPostgres(t, db, svcA)
		seedFakeSchemaPostgres(t, db, svcB)

		clock := t0.Add(3 * time.Minute)
		store, err := newPostgresSchemaStore(db, "public", SchemaStoreConfig{
			MaxSchemas: 3, Clock: func() time.Time { return clock },
		})
		require.NoError(t, err)
		_, err = store.Put(ctx, schemaFixture("svc", "c"))
		require.NoError(t, err)
		assert.Equal(t, []string{
			client.BuiltinSchemaService + "/old-builtin",
			"svc/b",
			"svc/c",
		}, fakeSchemaPostgresKeys(t, db))
		assert.Equal(t, []any{"svc", "c", client.BuiltinSchemaService, int64(1)}, db.lastEvictArgs)
		assert.Equal(t, 1, db.evictCalls)
		require.Len(t, db.txLogs, 1)
		txLog := db.txLogs[0]
		require.True(t, txLog.committed)
		require.Len(t, txLog.sqls, 4)
		assert.Equal(t, "SELECT pg_advisory_xact_lock($1)", txLog.sqls[0])
		assert.Contains(t, txLog.sqls[1], "INSERT INTO")
		assert.Contains(t, txLog.sqls[2], "SELECT COUNT(*)")
		assert.Contains(t, txLog.sqls[3], "DELETE FROM")
		assert.Contains(t, txLog.sqls[3], "ORDER BY (service = $3) ASC, updated_at ASC, service ASC, executor ASC")
	})

	t.Run("same timestamp deterministic tie break", func(t *testing.T) {
		t.Parallel()
		db := newFakeSchemaPostgresDB()
		builtin := schemaFixture(client.BuiltinSchemaService, "builtin")
		builtin.UpdatedAt = t0
		svcA := schemaFixture("svc", "a")
		svcA.UpdatedAt = t0.Add(time.Minute)
		svcB := schemaFixture("svc", "b")
		svcB.UpdatedAt = t0.Add(time.Minute)
		seedFakeSchemaPostgres(t, db, builtin)
		seedFakeSchemaPostgres(t, db, svcA)
		seedFakeSchemaPostgres(t, db, svcB)

		clock := t0.Add(time.Minute)
		store, err := newPostgresSchemaStore(db, "public", SchemaStoreConfig{
			MaxSchemas: 3, Clock: func() time.Time { return clock },
		})
		require.NoError(t, err)
		_, err = store.Put(ctx, schemaFixture("svc", "current"))
		require.NoError(t, err)
		assert.Equal(t, []string{
			client.BuiltinSchemaService + "/builtin",
			"svc/b",
			"svc/current",
		}, fakeSchemaPostgresKeys(t, db), "non-builtin entries evict before builtin and tie-break by service/executor")
		assert.Equal(t, 1, db.evictCalls)
	})

	t.Run("current is never evicted even when oldest", func(t *testing.T) {
		t.Parallel()
		db := newFakeSchemaPostgresDB()
		other := schemaFixture("svc", "other")
		other.UpdatedAt = t0.Add(5 * time.Minute)
		seedFakeSchemaPostgres(t, db, other)

		clock := t0
		store, err := newPostgresSchemaStore(db, "public", SchemaStoreConfig{
			MaxSchemas: 1, Clock: func() time.Time { return clock },
		})
		require.NoError(t, err)
		_, err = store.Put(ctx, schemaFixture("svc", "current"))
		require.NoError(t, err)
		assert.Equal(t, []string{"svc/current"}, fakeSchemaPostgresKeys(t, db))
		assert.Equal(t, []any{"svc", "current", client.BuiltinSchemaService, int64(1)}, db.lastEvictArgs)
	})

	t.Run("current protection overrides newer builtin", func(t *testing.T) {
		t.Parallel()
		db := newFakeSchemaPostgresDB()
		builtin := schemaFixture(client.BuiltinSchemaService, "only")
		builtin.UpdatedAt = t0.Add(5 * time.Minute)
		seedFakeSchemaPostgres(t, db, builtin)

		clock := t0
		store, err := newPostgresSchemaStore(db, "public", SchemaStoreConfig{
			MaxSchemas: 1, Clock: func() time.Time { return clock },
		})
		require.NoError(t, err)
		_, err = store.Put(ctx, schemaFixture("svc", "current"))
		require.NoError(t, err)
		assert.Equal(t, []string{"svc/current"}, fakeSchemaPostgresKeys(t, db))
		assert.Equal(t, []any{"svc", "current", client.BuiltinSchemaService, int64(1)}, db.lastEvictArgs)
	})

	t.Run("upsert within limit does not evict", func(t *testing.T) {
		t.Parallel()
		db := newFakeSchemaPostgresDB()
		clock := t0
		store, err := newPostgresSchemaStore(db, "public", SchemaStoreConfig{
			MaxSchemas: 2, Clock: func() time.Time { return clock },
		})
		require.NoError(t, err)
		putTestSchema(t, store, schemaFixture("svc", "a"))
		putTestSchema(t, store, schemaFixture("svc", "b"))
		assert.Zero(t, db.evictCalls)
		clock = clock.Add(time.Minute)
		putTestSchema(t, store, schemaFixture("svc", "a"))
		assert.Equal(t, 3, db.upsertCalls)
		assert.Zero(t, db.evictCalls)
		assert.Equal(t, []string{"svc/a", "svc/b"}, fakeSchemaPostgresKeys(t, db))
	})
}

func TestPostgresSchemaStoreValidationClosedContextAndNil(t *testing.T) {
	t.Parallel()

	var nilStore *PostgresSchemaStore
	_, err := nilStore.Put(t.Context(), schemaFixture("svc", "a"))
	require.Error(t, err)
	_, _, err = nilStore.Get(t.Context(), "svc", "a")
	require.Error(t, err)
	_, err = nilStore.List(t.Context())
	require.Error(t, err)
	require.Error(t, nilStore.Close())

	db := newFakeSchemaPostgresDB()
	store, err := newPostgresSchemaStore(db, "public", SchemaStoreConfig{})
	require.NoError(t, err)

	_, err = store.Put(t.Context(), client.ExecutorSchema{})
	require.ErrorIs(t, err, ErrInvalidSchema)
	assert.Zero(t, db.beginCalls, "schema validation must run before SQL")

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = store.Put(canceled, client.ExecutorSchema{})
	require.ErrorIs(t, err, context.Canceled)
	_, _, err = store.Get(canceled, "svc", "a")
	require.ErrorIs(t, err, context.Canceled)
	_, err = store.List(canceled)
	require.ErrorIs(t, err, context.Canceled)
	assert.Zero(t, db.beginCalls)

	require.NoError(t, store.Close())
	require.NoError(t, store.Close(), "Close must be idempotent")
	_, err = store.Put(t.Context(), client.ExecutorSchema{})
	require.ErrorContains(t, err, "schema store is closed")
	_, _, err = store.Get(t.Context(), "svc", "a")
	require.ErrorContains(t, err, "schema store is closed")
	_, err = store.List(t.Context())
	require.ErrorContains(t, err, "schema store is closed")
}

func TestPostgresSchemaStoreDatabaseAndDecodeErrors(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	now := time.Date(2026, 8, 1, 11, 0, 0, 0, time.UTC)

	t.Run("transaction errors roll back", func(t *testing.T) {
		cases := []struct {
			name   string
			setup  func(*fakeSchemaPostgresDB)
			want   string
			rolls  int
			upsert int
		}{
			{
				name:   "begin",
				setup:  func(db *fakeSchemaPostgresDB) { db.beginErr = errors.New("begin boom") },
				want:   "begin boom",
				rolls:  0,
				upsert: 0,
			},
			{
				name:   "lock",
				setup:  func(db *fakeSchemaPostgresDB) { db.lockErr = errors.New("lock boom") },
				want:   "lock boom",
				rolls:  1,
				upsert: 0,
			},
			{
				name:   "upsert",
				setup:  func(db *fakeSchemaPostgresDB) { db.upsertErr = errors.New("upsert boom") },
				want:   "upsert boom",
				rolls:  1,
				upsert: 1,
			},
			{
				name:   "count",
				setup:  func(db *fakeSchemaPostgresDB) { db.countErr = errors.New("count boom") },
				want:   "count boom",
				rolls:  1,
				upsert: 1,
			},
			{
				name:   "commit",
				setup:  func(db *fakeSchemaPostgresDB) { db.commitErr = errors.New("commit boom") },
				want:   "commit boom",
				rolls:  1,
				upsert: 1,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				db := newFakeSchemaPostgresDB()
				tc.setup(db)
				store, err := newPostgresSchemaStore(db, "public", SchemaStoreConfig{
					Clock: func() time.Time { return now },
				})
				require.NoError(t, err)
				_, err = store.Put(ctx, schemaFixture("svc", "a"))
				require.ErrorContains(t, err, tc.want)
				assert.Equal(t, tc.rolls, db.rollbackCalls)
				assert.Equal(t, tc.upsert, db.upsertCalls)
				if tc.name == "commit" {
					assert.Empty(t, fakeSchemaPostgresKeys(t, db))
				}
			})
		}
	})

	t.Run("evict error rolls back", func(t *testing.T) {
		db := newFakeSchemaPostgresDB()
		seedFakeSchemaPostgres(t, db, schemaFixture("svc", "existing"))
		db.evictErr = errors.New("evict boom")
		store, err := newPostgresSchemaStore(db, "public", SchemaStoreConfig{
			MaxSchemas: 1, Clock: func() time.Time { return now },
		})
		require.NoError(t, err)
		_, err = store.Put(ctx, schemaFixture("svc", "current"))
		require.ErrorContains(t, err, "evict boom")
		assert.Equal(t, 1, db.rollbackCalls)
		assert.Equal(t, []string{"svc/existing"}, fakeSchemaPostgresKeys(t, db))
	})

	t.Run("get and list errors", func(t *testing.T) {
		db := newFakeSchemaPostgresDB()
		store, err := newPostgresSchemaStore(db, "public", SchemaStoreConfig{
			Clock: func() time.Time { return now },
		})
		require.NoError(t, err)
		db.getErr = errors.New("get boom")
		_, _, err = store.Get(ctx, "svc", "a")
		require.ErrorContains(t, err, "get boom")

		db.getErr = nil
		db.state.rows[fakeSchemaPostgresKey("svc", "a")] = fakeSchemaPostgresRow{
			service: "svc", executor: "a", schemaJSON: []byte("not-json"),
		}
		_, _, err = store.Get(ctx, "svc", "a")
		require.Error(t, err)
		_, err = store.List(ctx)
		require.Error(t, err)

		db.state.rows[fakeSchemaPostgresKey("svc", "a")] = fakeSchemaPostgresRow{
			service: "svc", executor: "a", schemaJSON: []byte(`{}`),
		}
		db.listErr = errors.New("list boom")
		_, err = store.List(ctx)
		require.ErrorContains(t, err, "list boom")

		db.listErr = nil
		db.rowsErr = errors.New("rows boom")
		_, err = store.List(ctx)
		require.ErrorContains(t, err, "rows boom")
	})
}
