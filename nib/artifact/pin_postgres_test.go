package artifact

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/blob"
)

type fakePinRecord struct {
	holder     string
	scope      string
	taskID     string
	generation int64
	createdAt  time.Time
}

type fakePinState struct {
	pins map[string]fakePinRecord
	keys map[string]map[string]struct{}
}

func newFakePinState() *fakePinState {
	return &fakePinState{
		pins: make(map[string]fakePinRecord),
		keys: make(map[string]map[string]struct{}),
	}
}

func (s *fakePinState) clone() *fakePinState {
	out := newFakePinState()
	for holder, pin := range s.pins {
		out.pins[holder] = pin
	}
	for holder, keys := range s.keys {
		out.keys[holder] = make(map[string]struct{}, len(keys))
		for key := range keys {
			out.keys[holder][key] = struct{}{}
		}
	}
	return out
}

func (s *fakePinState) sortedHolders() []string {
	holders := make([]string, 0, len(s.pins))
	for holder := range s.pins {
		holders = append(holders, holder)
	}
	sort.Strings(holders)
	return holders
}

func (s *fakePinState) sortedKeys(holder string) []string {
	keys := make([]string, 0, len(s.keys[holder]))
	for key := range s.keys[holder] {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func (s *fakePinState) allKeysSorted() []string {
	seen := make(map[string]struct{})
	for _, keys := range s.keys {
		for key := range keys {
			seen[key] = struct{}{}
		}
	}
	out := make([]string, 0, len(seen))
	for key := range seen {
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}

func (s *fakePinState) applyExec(sql string, args []any, failInsertKey string) error {
	switch {
	case strings.Contains(sql, "INSERT INTO") && strings.Contains(sql, "ON CONFLICT (holder) DO UPDATE"):
		return s.applyUpsert(args)
	case strings.Contains(sql, "DELETE FROM") && strings.Contains(sql, "nib_artifact_pin_keys"):
		holder, _ := args[0].(string)
		delete(s.keys, holder)
		return nil
	case strings.Contains(sql, "INSERT INTO") && strings.Contains(sql, "nib_artifact_pin_keys"):
		holder, _ := args[0].(string)
		key, _ := args[1].(string)
		if failInsertKey != "" && key == failInsertKey {
			return fmt.Errorf("injected insert key failure for %q", key)
		}
		if s.keys[holder] == nil {
			s.keys[holder] = make(map[string]struct{})
		}
		s.keys[holder][key] = struct{}{}
		return nil
	case strings.Contains(sql, "DELETE FROM") && strings.Contains(sql, "nib_artifact_pins"):
		holder, _ := args[0].(string)
		delete(s.pins, holder)
		delete(s.keys, holder)
		return nil
	default:
		return fmt.Errorf("unexpected fake pin exec sql: %s", sql)
	}
}

func (s *fakePinState) applyUpsert(args []any) error {
	if len(args) != 6 {
		return fmt.Errorf("upsert args = %d, want 6", len(args))
	}
	holder, _ := args[0].(string)
	scope, _ := args[1].(string)
	taskID, _ := args[2].(string)
	generation, ok := args[3].(int64)
	if !ok {
		return fmt.Errorf("generation arg type = %T", args[3])
	}
	createdAt, ok := args[4].(time.Time)
	if !ok {
		return fmt.Errorf("created_at arg type = %T", args[4])
	}
	explicit, ok := args[5].(bool)
	if !ok {
		return fmt.Errorf("explicit created_at arg type = %T", args[5])
	}
	existing, exists := s.pins[holder]
	if exists && !explicit {
		createdAt = existing.createdAt
	}
	s.pins[holder] = fakePinRecord{
		holder: holder, scope: scope, taskID: taskID, generation: generation, createdAt: createdAt,
	}
	return nil
}

type fakePinStoreDB struct {
	mu               sync.Mutex
	state            *fakePinState
	beginCalls       int
	commitCalls      int
	rollbackCalls    int
	execCalls        int
	queryCalls       int
	queryRowCalls    int
	lastSQL          string
	lastArgs         []any
	lastTxSQL        string
	lastTxArgs       []any
	lastUpsertSQL    string
	lastUpsertArgs   []any
	beginErr         error
	execErr          error
	queryErr         error
	queryRowErr      error
	rowsErr          error
	failInsertKey    string
	blockBegin       chan struct{}
	beginEntered     chan struct{}
	blockCommit      chan struct{}
	commitEntered    chan struct{}
	blockQueryRow    bool
	blockQuery       bool
	hasDeadline      bool
	deadline         time.Time
	hasQueryDeadline bool
	queryDeadline    time.Time
}

func newFakePinStoreDB() *fakePinStoreDB {
	return &fakePinStoreDB{state: newFakePinState()}
}

func (d *fakePinStoreDB) Begin(ctx context.Context) (pinStoreTx, error) {
	d.mu.Lock()
	d.beginCalls++
	block := d.blockBegin
	entered := d.beginEntered
	err := d.beginErr
	d.mu.Unlock()
	if entered != nil {
		select {
		case entered <- struct{}{}:
		default:
		}
	}
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	snapshot := d.state.clone()
	d.mu.Unlock()
	return &fakePinTx{db: d, state: snapshot}, nil
}

func (d *fakePinStoreDB) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if err := ctx.Err(); err != nil {
		return pgconn.CommandTag{}, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.execCalls++
	d.lastSQL = sql
	d.lastArgs = append([]any(nil), args...)
	if d.execErr != nil {
		return pgconn.CommandTag{}, d.execErr
	}
	return pgconn.CommandTag{}, d.state.applyExec(sql, args, d.failInsertKey)
}

func (d *fakePinStoreDB) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	d.mu.Lock()
	d.queryCalls++
	d.lastSQL = sql
	d.lastArgs = append([]any(nil), args...)
	deadline, hasDeadline := ctx.Deadline()
	d.hasQueryDeadline = hasDeadline
	d.queryDeadline = deadline
	block := d.blockQuery
	queryErr := d.queryErr
	d.mu.Unlock()
	if block {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if queryErr != nil {
		return nil, queryErr
	}
	d.mu.Lock()
	rows, err := d.buildQueryRowsLocked(sql, args)
	d.mu.Unlock()
	return rows, err
}

func (d *fakePinStoreDB) buildQueryRowsLocked(sql string, args []any) (pgx.Rows, error) {
	switch {
	case strings.Contains(sql, "LEFT JOIN"):
		filterSet := strings.Contains(sql, "WHERE p.holder = $1")
		holderFilter := ""
		if filterSet && len(args) > 0 {
			holderFilter, _ = args[0].(string)
		}
		return &fakePinRows{rows: buildFakePinJoinRows(d.state, filterSet, holderFilter), err: d.rowsErr}, nil
	case strings.Contains(sql, "SELECT DISTINCT blob_key"):
		keys := d.state.allKeysSorted()
		rows := make([]fakePinRow, 0, len(keys))
		for _, key := range keys {
			rows = append(rows, fakePinRow{values: []any{key}})
		}
		return &fakePinRows{rows: rows, err: d.rowsErr}, nil
	default:
		return nil, fmt.Errorf("unexpected fake pin query sql: %s", sql)
	}
}

func (d *fakePinStoreDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	d.mu.Lock()
	d.queryRowCalls++
	d.lastSQL = sql
	d.lastArgs = append([]any(nil), args...)
	block := d.blockQueryRow
	err := d.queryRowErr
	deadline, hasDeadline := ctx.Deadline()
	d.hasDeadline = hasDeadline
	d.deadline = deadline
	d.mu.Unlock()
	if block {
		<-ctx.Done()
		return fakePinRow{err: ctx.Err()}
	}
	if err != nil {
		return fakePinRow{err: err}
	}
	if !strings.Contains(sql, "EXISTS") {
		return fakePinRow{err: fmt.Errorf("unexpected fake pin queryrow sql: %s", sql)}
	}
	key, _ := args[0].(string)
	d.mu.Lock()
	exists := false
	for _, keys := range d.state.keys {
		if _, ok := keys[key]; ok {
			exists = true
			break
		}
	}
	d.mu.Unlock()
	return fakePinRow{values: []any{exists}}
}

func buildFakePinJoinRows(state *fakePinState, filterSet bool, holderFilter string) []fakePinRow {
	holders := state.sortedHolders()
	rows := make([]fakePinRow, 0)
	for _, holder := range holders {
		if filterSet && holder != holderFilter {
			continue
		}
		pin := state.pins[holder]
		keys := state.sortedKeys(holder)
		if len(keys) == 0 {
			rows = append(rows, fakePinRow{values: []any{pin.holder, pin.scope, pin.taskID, pin.generation, pin.createdAt, pgtype.Text{}}})
			continue
		}
		for _, key := range keys {
			rows = append(rows, fakePinRow{values: []any{
				pin.holder, pin.scope, pin.taskID, pin.generation, pin.createdAt, pgtype.Text{String: key, Valid: true},
			}})
		}
	}
	return rows
}

type fakePinTx struct {
	db    *fakePinStoreDB
	mu    sync.Mutex
	state *fakePinState
	done  bool
}

func (t *fakePinTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if err := ctx.Err(); err != nil {
		return pgconn.CommandTag{}, err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.done {
		return pgconn.CommandTag{}, errors.New("fake pin transaction is closed")
	}
	t.db.mu.Lock()
	t.db.lastTxSQL = sql
	t.db.lastTxArgs = append([]any(nil), args...)
	if strings.Contains(sql, "ON CONFLICT (holder) DO UPDATE") {
		t.db.lastUpsertSQL = sql
		t.db.lastUpsertArgs = append([]any(nil), args...)
	}
	failKey := t.db.failInsertKey
	err := t.db.execErr
	t.db.mu.Unlock()
	if err != nil {
		return pgconn.CommandTag{}, err
	}
	return pgconn.CommandTag{}, t.state.applyExec(sql, args, failKey)
}

func (t *fakePinTx) Commit(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	t.db.mu.Lock()
	block := t.db.blockCommit
	entered := t.db.commitEntered
	t.db.mu.Unlock()
	if entered != nil {
		select {
		case entered <- struct{}{}:
		default:
		}
	}
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.done {
		return errors.New("fake pin transaction is closed")
	}
	t.done = true
	t.db.mu.Lock()
	t.db.commitCalls++
	t.db.state = t.state.clone()
	t.db.mu.Unlock()
	return nil
}

func (t *fakePinTx) Rollback(context.Context) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.done = true
	t.db.mu.Lock()
	t.db.rollbackCalls++
	t.db.mu.Unlock()
	return nil
}

type fakePinRow struct {
	values []any
	err    error
}

func (r fakePinRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	if len(dest) != len(r.values) {
		return fmt.Errorf("scan destinations = %d, values = %d", len(dest), len(r.values))
	}
	for i := range dest {
		switch target := dest[i].(type) {
		case *string:
			value, ok := r.values[i].(string)
			if !ok {
				return fmt.Errorf("scan[%d] type = %T, want string", i, r.values[i])
			}
			*target = value
		case *int64:
			value, ok := r.values[i].(int64)
			if !ok {
				return fmt.Errorf("scan[%d] type = %T, want int64", i, r.values[i])
			}
			*target = value
		case *time.Time:
			value, ok := r.values[i].(time.Time)
			if !ok {
				return fmt.Errorf("scan[%d] type = %T, want time.Time", i, r.values[i])
			}
			*target = value
		case *bool:
			value, ok := r.values[i].(bool)
			if !ok {
				return fmt.Errorf("scan[%d] type = %T, want bool", i, r.values[i])
			}
			*target = value
		case *pgtype.Text:
			value, ok := r.values[i].(pgtype.Text)
			if !ok {
				return fmt.Errorf("scan[%d] type = %T, want pgtype.Text", i, r.values[i])
			}
			*target = value
		default:
			return fmt.Errorf("unsupported scan destination %T", dest[i])
		}
	}
	return nil
}

type fakePinRows struct {
	pgx.Rows
	rows []fakePinRow
	idx  int
	err  error
}

func (r *fakePinRows) Next() bool {
	if r.idx >= len(r.rows) {
		return false
	}
	r.idx++
	return true
}

func (r *fakePinRows) Scan(dest ...any) error { return r.rows[r.idx-1].Scan(dest...) }
func (r *fakePinRows) Err() error             { return r.err }
func (r *fakePinRows) Close()                 {}

func TestPostgresPinStoreConstructorsValidatePoolAndSchema(t *testing.T) {
	t.Parallel()

	_, err := NewPostgresPinStore(nil, "public")
	require.Error(t, err)
	_, err = newPostgresPinStore(nil, "public")
	require.Error(t, err)
	_, err = newPostgresPinStore(newFakePinStoreDB(), "Bad-Schema")
	require.Error(t, err)

	db := newFakePinStoreDB()
	store, err := newPostgresPinStore(db, "nib_app")
	require.NoError(t, err)
	assert.Contains(t, store.sql.upsert, `"nib_app"."nib_artifact_pins"`)
	assert.Contains(t, store.sql.upsert, "ON CONFLICT (holder) DO UPDATE")
	assert.Contains(t, store.sql.upsert, "CASE WHEN $6 THEN EXCLUDED.created_at ELSE nib_artifact_pins.created_at END")
	assert.Contains(t, store.sql.get, `"nib_app"."nib_artifact_pins"`)
	assert.Contains(t, store.sql.get, `LEFT JOIN "nib_app"."nib_artifact_pin_keys"`)
	assert.Contains(t, store.sql.get, "ORDER BY p.holder ASC, k.blob_key ASC")
	assert.Contains(t, store.sql.list, "ORDER BY p.holder ASC, k.blob_key ASC")
	assert.Contains(t, store.sql.deletePin, `DELETE FROM "nib_app"."nib_artifact_pins" WHERE holder = $1`)
	assert.Contains(t, store.sql.isProtected, "SELECT EXISTS(SELECT 1 FROM")
	assert.Contains(t, store.sql.isProtected, "WHERE blob_key = $1")
	require.NotNil(t, store.KeyGuard())
	assert.Equal(t, postgresPinReadTimeout, store.queryTimeout)
	var _ blob.KeyGuardProvider = store
}

func TestPostgresPinStorePinGetListUnpinAndZeroKeyPin(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := newFakePinStoreDB()
	store, err := newPostgresPinStore(db, "public")
	require.NoError(t, err)

	created := time.Date(2026, 7, 1, 9, 30, 0, 0, time.UTC)
	require.NoError(t, store.Pin(ctx, Pin{
		Holder: "sofa.run:run-1", Generation: 4, CreatedAt: created,
		BlobKeys: []string{"runs/r1/b.zip", "runs/r1/a.zip", "runs/r1/a.zip"},
	}))
	require.NoError(t, store.Pin(ctx, Pin{
		Holder: SystemPinHolder("task-1"), BlobKeys: []string{"runs/r1/a.zip"},
	}))
	require.NoError(t, store.Pin(ctx, Pin{Holder: "sofa.run:empty"}))

	business, ok, err := store.Get(ctx, "  sofa.run:run-1  ")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "sofa.run:run-1", business.Holder)
	assert.Equal(t, PinScopeBusiness, business.Scope)
	assert.Equal(t, uint64(4), business.Generation)
	assert.Equal(t, []string{"runs/r1/a.zip", "runs/r1/b.zip"}, business.BlobKeys, "LEFT JOIN orders blob keys")
	assert.Equal(t, created, business.CreatedAt)
	assert.Equal(t, time.UTC, business.CreatedAt.Location())

	system, ok, err := store.Get(ctx, SystemPinHolder("task-1"))
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, PinScopeSystem, system.Scope)
	assert.Equal(t, "task-1", system.TaskID)
	assert.False(t, system.CreatedAt.IsZero(), "zero CreatedAt is resolved on insert")
	assert.Equal(t, time.UTC, system.CreatedAt.Location())

	empty, ok, err := store.Get(ctx, "sofa.run:empty")
	require.NoError(t, err)
	require.True(t, ok, "zero-key pin must survive LEFT JOIN")
	assert.Empty(t, empty.BlobKeys)

	list, err := store.List(ctx)
	require.NoError(t, err)
	require.Len(t, list, 3)
	assert.Equal(t, SystemPinHolder("task-1"), list[0].Holder)
	assert.Equal(t, "sofa.run:empty", list[1].Holder)
	assert.Equal(t, "sofa.run:run-1", list[2].Holder)
	assert.Empty(t, list[1].BlobKeys)

	assert.True(t, store.IsProtected("runs/r1/a.zip"))
	assert.True(t, store.IsProtected("runs/r1/b.zip"))
	assert.False(t, store.IsProtected("runs/r1/missing.zip"))
	assert.Equal(t, map[string]struct{}{
		"runs/r1/a.zip": {}, "runs/r1/b.zip": {},
	}, store.ProtectedBlobKeys())

	require.NoError(t, store.Unpin(ctx, "  sofa.run:run-1  "))
	assert.False(t, store.IsProtected("runs/r1/b.zip"))
	assert.True(t, store.IsProtected("runs/r1/a.zip"), "system pin still references shared key")
	_, ok, err = store.Get(ctx, "sofa.run:run-1")
	require.NoError(t, err)
	assert.False(t, ok)

	require.NoError(t, store.Unpin(ctx, SystemPinHolder("task-1")))
	assert.False(t, store.IsProtected("runs/r1/a.zip"))
	assert.Empty(t, store.ProtectedBlobKeys())
	require.NoError(t, store.Unpin(ctx, "does-not-exist"), "Unpin is idempotent")
	require.NoError(t, store.Unpin(ctx, "sofa.run:empty"))
	_, ok, err = store.Get(ctx, "sofa.run:empty")
	require.NoError(t, err)
	assert.False(t, ok)

	require.EqualError(t, store.Unpin(ctx, "   "), "artifact pin holder is required")
	require.Equal(t, 3, db.beginCalls)
	assert.GreaterOrEqual(t, db.commitCalls, 1)
}

func TestPostgresPinStoreResolvePinCreatedAtOnReplace(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := newFakePinStoreDB()
	store, err := newPostgresPinStore(db, "public")
	require.NoError(t, err)

	first := time.Date(2026, 8, 1, 10, 0, 0, 0, time.UTC)
	require.NoError(t, store.Pin(ctx, Pin{Holder: "holder", CreatedAt: first, BlobKeys: []string{"a.zip"}}))
	assert.Equal(t, true, db.lastUpsertArgs[5], "explicit created_at flag is true")

	require.NoError(t, store.Pin(ctx, Pin{Holder: "holder", BlobKeys: []string{"b.zip"}}))
	assert.Equal(t, false, db.lastUpsertArgs[5], "implicit created_at flag is false")
	got, ok, err := store.Get(ctx, "holder")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, first, got.CreatedAt, "implicit replace preserves existing created_at")
	assert.Equal(t, []string{"b.zip"}, got.BlobKeys)

	secondZone := time.FixedZone("explicit", 3600)
	second := time.Date(2026, 8, 2, 12, 0, 0, 0, secondZone)
	require.NoError(t, store.Pin(ctx, Pin{Holder: "holder", CreatedAt: second, BlobKeys: []string{"c.zip"}}))
	assert.Equal(t, true, db.lastUpsertArgs[5])
	got, ok, err = store.Get(ctx, "holder")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, second.UTC(), got.CreatedAt, "explicit replace updates created_at in UTC")
	assert.Equal(t, time.UTC, got.CreatedAt.Location())

	require.NoError(t, store.Pin(ctx, Pin{Holder: "fresh", BlobKeys: []string{"fresh.zip"}}))
	fresh, ok, err := store.Get(ctx, "fresh")
	require.NoError(t, err)
	require.True(t, ok)
	assert.False(t, fresh.CreatedAt.IsZero(), "new implicit pin gets current time")
	assert.Equal(t, time.UTC, fresh.CreatedAt.Location())
}

func TestPostgresPinStoreGenerationOverflowAndNegativeScanRejected(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := newFakePinStoreDB()
	store, err := newPostgresPinStore(db, "public")
	require.NoError(t, err)

	err = store.Pin(ctx, Pin{Holder: "overflow", Generation: math.MaxUint64})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "exceeds max int64")
	assert.Zero(t, db.beginCalls, "overflow must be rejected before opening a transaction")

	require.NoError(t, store.Pin(ctx, Pin{Holder: "max", Generation: math.MaxInt64, BlobKeys: []string{"max.zip"}}))
	got, ok, err := store.Get(ctx, "max")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, uint64(math.MaxInt64), got.Generation)

	db.mu.Lock()
	db.state.pins["negative"] = fakePinRecord{holder: "negative", scope: string(PinScopeBusiness), generation: -1, createdAt: time.Now().UTC()}
	db.mu.Unlock()
	_, _, err = store.Get(ctx, "negative")
	require.ErrorContains(t, err, "negative generation")
	_, err = store.List(ctx)
	require.ErrorContains(t, err, "negative generation")
}

func TestPostgresPinStorePinRunsInsideKeyGuardAndReleasesOnError(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := newFakePinStoreDB()
	store, err := newPostgresPinStore(db, "public")
	require.NoError(t, err)

	key := "runs/guard/a.zip"
	block := make(chan struct{})
	entered := make(chan struct{}, 1)
	db.mu.Lock()
	db.blockBegin = block
	db.beginEntered = entered
	db.mu.Unlock()

	pinDone := make(chan error, 1)
	go func() {
		pinDone <- store.Pin(ctx, Pin{Holder: "guarded", BlobKeys: []string{key}})
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("Pin did not enter transaction")
	}

	guardEntered := make(chan struct{})
	guardDone := make(chan error, 1)
	go func() {
		guardDone <- store.KeyGuard().Protect(ctx, []string{key}, func() error {
			close(guardEntered)
			return nil
		})
	}()
	select {
	case <-guardEntered:
		t.Fatal("KeyGuard.Protect entered while Pin transaction was still active")
	case <-time.After(50 * time.Millisecond):
	}
	close(block)
	require.NoError(t, <-pinDone)
	select {
	case <-guardEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("KeyGuard.Protect did not run after Pin completed")
	}
	require.NoError(t, <-guardDone)

	db.mu.Lock()
	db.blockBegin = nil
	db.beginEntered = nil
	db.beginErr = errors.New("db unavailable")
	db.mu.Unlock()
	require.Error(t, store.Pin(ctx, Pin{Holder: "failing", BlobKeys: []string{key}}))
	released := make(chan struct{})
	require.NoError(t, store.KeyGuard().Protect(ctx, []string{key}, func() error {
		close(released)
		return nil
	}))
	select {
	case <-released:
	default:
		t.Fatal("guard was not released after Pin error")
	}
	db.mu.Lock()
	db.beginErr = nil
	db.mu.Unlock()

	require.NoError(t, store.Pin(ctx, Pin{Holder: "atomic", BlobKeys: []string{"runs/atomic/a.zip", "runs/atomic/b.zip"}}))
	db.mu.Lock()
	db.failInsertKey = "runs/atomic/c.zip"
	rollbacksBefore := db.rollbackCalls
	db.mu.Unlock()
	require.Error(t, store.Pin(ctx, Pin{Holder: "atomic", BlobKeys: []string{"runs/atomic/a.zip", "runs/atomic/c.zip"}}))
	got, ok, err := store.Get(ctx, "atomic")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, []string{"runs/atomic/a.zip", "runs/atomic/b.zip"}, got.BlobKeys, "failed replace rolls back atomically")
	assert.True(t, store.IsProtected("runs/atomic/a.zip"))
	assert.False(t, store.IsProtected("runs/atomic/c.zip"))
	assert.Greater(t, db.rollbackCalls, rollbacksBefore)
}

func TestPostgresPinStoreKeyGuardHeldThroughCommit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := newFakePinStoreDB()
	store, err := newPostgresPinStore(db, "public")
	require.NoError(t, err)

	key := "runs/guard/commit.zip"
	commitGate := make(chan struct{})
	commitEntered := make(chan struct{}, 1)
	db.mu.Lock()
	db.blockCommit = commitGate
	db.commitEntered = commitEntered
	db.mu.Unlock()

	pinDone := make(chan error, 1)
	go func() {
		pinDone <- store.Pin(ctx, Pin{Holder: "commit-guard", BlobKeys: []string{key}})
	}()
	select {
	case <-commitEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("Pin did not reach commit")
	}

	sweepCtx, cancelSweep := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancelSweep()
	sweepStarted := make(chan struct{})
	sweepEntered := make(chan bool, 1)
	sweepDone := make(chan error, 1)
	go func() {
		close(sweepStarted)
		sweepDone <- store.KeyGuard().Protect(sweepCtx, []string{key}, func() error {
			sweepEntered <- store.IsProtected(key)
			return nil
		})
	}()
	<-sweepStarted
	require.ErrorIs(t, <-sweepDone, context.DeadlineExceeded,
		"same-key GC must remain excluded while Pin commit is outstanding")
	select {
	case <-sweepEntered:
		t.Fatal("same-key GC entered while Pin commit was outstanding")
	default:
	}

	close(commitGate)
	require.NoError(t, <-pinDone)

	protected := false
	require.NoError(t, store.KeyGuard().Protect(ctx, []string{key}, func() error {
		protected = store.IsProtected(key)
		return nil
	}))
	assert.True(t, protected, "GC sweep after commit must observe the committed pin")
	assert.True(t, store.IsProtected(key))
}

func TestPostgresPinStoreFailClosedOnDatabaseFailureTimeoutAndClose(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := newFakePinStoreDB()
	store, err := newPostgresPinStore(db, "public")
	require.NoError(t, err)
	require.NoError(t, store.Pin(ctx, Pin{Holder: "holder", BlobKeys: []string{"runs/closed/a.zip"}}))

	db.mu.Lock()
	db.queryRowErr = errors.New("db down")
	db.mu.Unlock()
	assert.True(t, store.IsProtected("anything"), "DB error must fail closed")

	db.mu.Lock()
	db.queryRowErr = nil
	db.blockQueryRow = true
	db.mu.Unlock()
	store.queryTimeout = 25 * time.Millisecond
	start := time.Now()
	assert.True(t, store.IsProtected("anything"), "timeout must fail closed")
	assert.GreaterOrEqual(t, time.Since(start), 20*time.Millisecond)
	db.mu.Lock()
	assert.True(t, db.hasDeadline, "IsProtected query must carry a bounded deadline")
	assert.False(t, db.deadline.IsZero())
	db.blockQueryRow = false
	db.mu.Unlock()

	assert.True(t, store.IsProtected("runs/closed/a.zip"))
	assert.False(t, store.IsProtected("runs/closed/missing.zip"))

	db.mu.Lock()
	db.queryErr = errors.New("query down")
	db.mu.Unlock()
	got := store.ProtectedBlobKeys()
	assert.NotNil(t, got)
	assert.Empty(t, got)

	db.mu.Lock()
	db.queryErr = nil
	db.rowsErr = errors.New("rows down")
	db.mu.Unlock()
	got = store.ProtectedBlobKeys()
	assert.NotNil(t, got)
	assert.Empty(t, got)

	db.mu.Lock()
	db.rowsErr = nil
	db.mu.Unlock()
	db.mu.Lock()
	db.blockQuery = true
	db.mu.Unlock()
	store.queryTimeout = 25 * time.Millisecond
	start = time.Now()
	got = store.ProtectedBlobKeys()
	assert.NotNil(t, got)
	assert.Empty(t, got)
	assert.GreaterOrEqual(t, time.Since(start), 20*time.Millisecond)
	db.mu.Lock()
	assert.True(t, db.hasQueryDeadline, "ProtectedBlobKeys query must carry a bounded deadline")
	assert.False(t, db.queryDeadline.IsZero())
	db.blockQuery = false
	db.mu.Unlock()

	db.mu.Lock()
	db.rowsErr = nil
	db.mu.Unlock()
	assert.Equal(t, map[string]struct{}{"runs/closed/a.zip": {}}, store.ProtectedBlobKeys())

	require.NoError(t, store.Close())
	require.NoError(t, store.Close(), "Close is idempotent")
	db.mu.Lock()
	queriesBefore := db.queryCalls + db.queryRowCalls + db.execCalls
	db.mu.Unlock()
	require.ErrorContains(t, store.Pin(ctx, Pin{Holder: "after-close", BlobKeys: []string{"x.zip"}}), "closed")
	require.ErrorContains(t, store.Unpin(ctx, "holder"), "closed")
	_, _, err = store.Get(ctx, "holder")
	require.ErrorContains(t, err, "closed")
	_, err = store.List(ctx)
	require.ErrorContains(t, err, "closed")
	assert.True(t, store.IsProtected("runs/closed/missing.zip"), "closed store must fail closed for every key")
	closedKeys := store.ProtectedBlobKeys()
	assert.NotNil(t, closedKeys)
	assert.Empty(t, closedKeys)
	db.mu.Lock()
	assert.Equal(t, queriesBefore, db.queryCalls+db.queryRowCalls+db.execCalls, "closed operations must not touch the database")
	db.mu.Unlock()
}

func TestPostgresPinStoreContextAndNilReceiver(t *testing.T) {
	t.Parallel()
	db := newFakePinStoreDB()
	store, err := newPostgresPinStore(db, "public")
	require.NoError(t, err)

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, store.Pin(canceled, Pin{Holder: "canceled", BlobKeys: []string{"a.zip"}}), context.Canceled)
	require.ErrorIs(t, store.Unpin(canceled, "canceled"), context.Canceled)
	_, _, err = store.Get(canceled, "canceled")
	require.ErrorIs(t, err, context.Canceled)
	_, err = store.List(canceled)
	require.ErrorIs(t, err, context.Canceled)
	assert.Zero(t, db.beginCalls+db.execCalls+db.queryCalls+db.queryRowCalls)

	var nilCtx context.Context
	require.NoError(t, store.Pin(nilCtx, Pin{Holder: "nil-ctx", BlobKeys: []string{"nil.zip"}}))
	got, ok, err := store.Get(nilCtx, "nil-ctx")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, []string{"nil.zip"}, got.BlobKeys)

	var nilStore *PostgresPinStore
	assert.Nil(t, nilStore.KeyGuard())
	assert.True(t, nilStore.IsProtected("anything"))
	nilKeys := nilStore.ProtectedBlobKeys()
	assert.NotNil(t, nilKeys)
	assert.Empty(t, nilKeys)
	require.Error(t, nilStore.Pin(context.Background(), Pin{Holder: "x"}))
	require.Error(t, nilStore.Unpin(context.Background(), "x"))
	_, _, err = nilStore.Get(context.Background(), "x")
	require.Error(t, err)
	_, err = nilStore.List(context.Background())
	require.Error(t, err)
	require.Error(t, nilStore.Close())
}
