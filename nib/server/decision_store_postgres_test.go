package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
)

func postgresTimestamptzRoundTrip(t time.Time) (time.Time, error) {
	m := pgtype.NewMap()
	buf, err := m.Encode(pgtype.TimestamptzOID, pgtype.BinaryFormatCode, t, nil)
	if err != nil {
		return time.Time{}, fmt.Errorf("encode timestamptz: %w", err)
	}
	var decoded time.Time
	if err := m.Scan(pgtype.TimestamptzOID, pgtype.BinaryFormatCode, buf, &decoded); err != nil {
		return time.Time{}, fmt.Errorf("scan timestamptz: %w", err)
	}
	return decoded.UTC(), nil
}

type fakeStoredDecision struct {
	id          string
	ownerNS     string
	ownerKind   string
	ownerID     string
	ownerSubID  string
	taskID      string
	status      string
	createdAt   time.Time
	answeredAt  *time.Time
	payloadJSON string
}

func (r fakeStoredDecision) values() []any {
	return []any{r.id, r.ownerNS, r.ownerKind, r.ownerID, r.ownerSubID, r.taskID, r.status, r.createdAt, r.answeredAt, r.payloadJSON}
}

type fakeDecisionDB struct {
	rows          map[string]fakeStoredDecision
	listOrder     []string
	execCalls     int
	queryCalls    int
	queryRowCalls int
	lastSQL       string
	lastArgs      []any
	execErr       error
	queryErr      error
	queryRowErr   error
	rowsErr       error
}

func newFakeDecisionDB() *fakeDecisionDB {
	return &fakeDecisionDB{rows: make(map[string]fakeStoredDecision)}
}

func (d *fakeDecisionDB) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if err := ctx.Err(); err != nil {
		return pgconn.CommandTag{}, err
	}
	d.execCalls++
	d.lastSQL = sql
	d.lastArgs = append([]any(nil), args...)
	if d.execErr != nil {
		return pgconn.CommandTag{}, d.execErr
	}
	row, err := decodeFakeDecisionExecArgs(args)
	if err != nil {
		return pgconn.CommandTag{}, err
	}
	d.rows[row.id] = row
	return pgconn.CommandTag{}, nil
}

func decodeFakeDecisionExecArgs(args []any) (fakeStoredDecision, error) {
	if len(args) != 10 {
		return fakeStoredDecision{}, fmt.Errorf("decision upsert args = %d, want 10", len(args))
	}
	text := make([]string, 7)
	for i := range text {
		value, ok := args[i].(string)
		if !ok {
			return fakeStoredDecision{}, fmt.Errorf("arg %d type = %T, want string", i, args[i])
		}
		text[i] = value
	}
	createdAt, ok := args[7].(time.Time)
	if !ok {
		return fakeStoredDecision{}, fmt.Errorf("created_at arg type = %T", args[7])
	}
	createdAt, err := postgresTimestamptzRoundTrip(createdAt)
	if err != nil {
		return fakeStoredDecision{}, err
	}
	var answeredAt *time.Time
	if args[8] != nil {
		value, ok := args[8].(*time.Time)
		if !ok {
			return fakeStoredDecision{}, fmt.Errorf("answered_at arg type = %T", args[8])
		}
		if value != nil {
			copied, err := postgresTimestamptzRoundTrip(*value)
			if err != nil {
				return fakeStoredDecision{}, err
			}
			answeredAt = &copied
		}
	}
	payload, ok := args[9].(string)
	if !ok {
		return fakeStoredDecision{}, fmt.Errorf("payload_json arg type = %T", args[9])
	}
	return fakeStoredDecision{
		id: text[0], ownerNS: text[1], ownerKind: text[2], ownerID: text[3], ownerSubID: text[4],
		taskID: text[5], status: text[6], createdAt: createdAt, answeredAt: answeredAt, payloadJSON: payload,
	}, nil
}

func (d *fakeDecisionDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	d.queryRowCalls++
	d.lastSQL = sql
	d.lastArgs = append([]any(nil), args...)
	if d.queryRowErr != nil {
		return fakeDecisionRow{err: d.queryRowErr}
	}
	if err := ctx.Err(); err != nil {
		return fakeDecisionRow{err: err}
	}
	id, _ := args[0].(string)
	row, ok := d.rows[id]
	if !ok {
		return fakeDecisionRow{}
	}
	return fakeDecisionRow{found: true, values: row.values()}
}

func (d *fakeDecisionDB) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	d.queryCalls++
	d.lastSQL = sql
	d.lastArgs = append([]any(nil), args...)
	if d.queryErr != nil {
		return nil, d.queryErr
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	order := d.listOrder
	if order == nil {
		for id := range d.rows {
			order = append(order, id)
		}
	}
	rows := make([]fakeDecisionRow, 0, len(order))
	for _, id := range order {
		if row, ok := d.rows[id]; ok {
			rows = append(rows, fakeDecisionRow{found: true, values: row.values()})
		}
	}
	return &fakeDecisionRows{rows: rows, err: d.rowsErr}, nil
}

type fakeDecisionRow struct {
	found  bool
	values []any
	err    error
}

func (r fakeDecisionRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	if !r.found {
		return pgx.ErrNoRows
	}
	return assignFakeDecisionValues(dest, r.values)
}

type fakeDecisionRows struct {
	pgx.Rows
	rows []fakeDecisionRow
	idx  int
	err  error
}

func (r *fakeDecisionRows) Next() bool {
	if r.idx >= len(r.rows) {
		return false
	}
	r.idx++
	return true
}

func (r *fakeDecisionRows) Scan(dest ...any) error {
	return r.rows[r.idx-1].Scan(dest...)
}

func (r *fakeDecisionRows) Err() error { return r.err }

func (r *fakeDecisionRows) Close() {}

func assignFakeDecisionValues(dest, values []any) error {
	if len(dest) != len(values) {
		return fmt.Errorf("scan destinations = %d, values = %d", len(dest), len(values))
	}
	for i := range dest {
		switch target := dest[i].(type) {
		case *string:
			value, ok := values[i].(string)
			if !ok {
				return fmt.Errorf("scan[%d] type = %T, want string", i, values[i])
			}
			*target = value
		case *time.Time:
			value, ok := values[i].(time.Time)
			if !ok {
				return fmt.Errorf("scan[%d] type = %T, want time.Time", i, values[i])
			}
			*target = value
		case **time.Time:
			if values[i] == nil {
				*target = nil
				continue
			}
			value, ok := values[i].(*time.Time)
			if !ok {
				return fmt.Errorf("scan[%d] type = %T, want *time.Time", i, values[i])
			}
			if value == nil {
				*target = nil
				continue
			}
			copied := *value
			*target = &copied
		default:
			return fmt.Errorf("unsupported scan destination %T", dest[i])
		}
	}
	return nil
}

func TestPostgresDecisionStoreConstructorsValidatePoolAndSchema(t *testing.T) {
	t.Parallel()

	_, err := NewPostgresDecisionStore(nil, "public")
	require.Error(t, err)
	_, err = NewPostgresDecisionStoreWithClock(nil, "public", nil)
	require.Error(t, err)
	_, err = NewPostgresDecisionStore(&pgxpool.Pool{}, "Bad-Schema")
	require.Error(t, err)
	_, err = newPostgresDecisionStore(nil, "public", nil)
	require.Error(t, err)

	db := newFakeDecisionDB()
	store, err := newPostgresDecisionStore(db, "nib_app", nil)
	require.NoError(t, err)
	assert.Contains(t, store.upsertSQL, `"nib_app"."nib_decisions"`)
	assert.Contains(t, store.upsertSQL, "ON CONFLICT (id) DO UPDATE")
	assert.Contains(t, store.upsertSQL, "payload_json = EXCLUDED.payload_json")
	assert.NotContains(t, store.upsertSQL, "JSONB")
	assert.Contains(t, store.getSQL, `"nib_app"."nib_decisions"`)
	assert.Contains(t, store.listSQL, `"nib_app"."nib_decisions"`)
}

func TestPostgresDecisionStoreSaveGetListPreservesRawJSONBytes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	clockZone := time.FixedZone("clock", 3600)
	clockTime := time.Date(2026, 5, 1, 12, 30, 0, 0, clockZone)
	db := newFakeDecisionDB()
	store, err := newPostgresDecisionStore(db, "public", func() time.Time { return clockTime })
	require.NoError(t, err)

	metadata := json.RawMessage(`{"z": 1, "a": [2, 3], "nested": {"b": 2, "a": 1}}`)
	answer := json.RawMessage(`{ "choice" : "approve", "note": "LGTM" }`)
	answeredZone := time.FixedZone("answered", -1800)
	answeredAt := time.Date(2026, 5, 1, 11, 45, 0, 0, answeredZone)
	explicitCreated := time.Date(2026, 5, 1, 8, 0, 0, 0, time.FixedZone("explicit", 7200))

	answered := client.Decision{
		ID: "dec-b",
		OwnerRef: model.OwnerRef{
			Namespace: "prod",
			Kind:      "run",
			ID:        "run-2",
			SubID:     "trap.gate",
		},
		TaskID:     "task-b",
		Generation: 9,
		Status:     DecisionStatusAnswered,
		Prompt:     "Approve release?",
		Metadata:   metadata,
		Answer:     answer,
		CreatedAt:  explicitCreated,
		AnsweredAt: answeredAt,
	}
	pending := client.Decision{
		ID: "dec-a",
		OwnerRef: model.OwnerRef{
			Namespace: "default",
			Kind:      "run",
			ID:        "run-1",
			SubID:     "worker.alpha",
		},
		TaskID:     "task-a",
		Generation: 3,
		Status:     DecisionStatusPending,
		Prompt:     "Pick a strategy",
		Metadata:   json.RawMessage(`{"options":["canary", "blue-green"], "severity": "high"}`),
	}

	require.NoError(t, store.Save(ctx, answered))
	require.NoError(t, store.Save(ctx, pending))
	assert.Equal(t, 2, db.execCalls)

	gotAnswered, ok, err := store.Get(ctx, answered.ID)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, answered.ID, gotAnswered.ID)
	assert.Equal(t, answered.OwnerRef, gotAnswered.OwnerRef)
	assert.Equal(t, answered.TaskID, gotAnswered.TaskID)
	assert.Equal(t, answered.Generation, gotAnswered.Generation)
	assert.Equal(t, answered.Status, gotAnswered.Status)
	assert.Equal(t, answered.Prompt, gotAnswered.Prompt)
	assert.True(t, bytes.Equal(metadata, gotAnswered.Metadata), "metadata bytes = %q", gotAnswered.Metadata)
	assert.True(t, bytes.Equal(answer, gotAnswered.Answer), "answer bytes = %q", gotAnswered.Answer)
	assert.Equal(t, explicitCreated.UTC(), gotAnswered.CreatedAt)
	assert.Equal(t, answeredAt.UTC(), gotAnswered.AnsweredAt)
	assert.Equal(t, time.UTC, gotAnswered.CreatedAt.Location())
	assert.Equal(t, time.UTC, gotAnswered.AnsweredAt.Location())

	gotPending, ok, err := store.Get(ctx, pending.ID)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, clockTime.UTC(), gotPending.CreatedAt)
	assert.True(t, gotPending.AnsweredAt.IsZero())
	storedPending := db.rows[pending.ID]
	assert.Nil(t, storedPending.answeredAt, "zero AnsweredAt must map to SQL NULL")
	storedAnswered := db.rows[answered.ID]
	require.NotNil(t, storedAnswered.answeredAt)
	assert.Equal(t, answeredAt.UTC(), *storedAnswered.answeredAt)

	db.listOrder = []string{answered.ID, pending.ID}
	list, err := store.List(ctx)
	require.NoError(t, err)
	require.Len(t, list, 2)
	assert.Equal(t, answered.ID, list[0].ID, "List uses sortDecisions by UTC CreatedAt")
	assert.Equal(t, pending.ID, list[1].ID)
	assert.True(t, bytes.Equal(metadata, list[0].Metadata))
	assert.True(t, bytes.Equal(answer, list[0].Answer))

	// Get and List must return deep copies.
	gotAnswered.Metadata[0] = 'X'
	gotAnswered.Answer[0] = 'X'
	list[0].Metadata[0] = 'Y'
	again, ok, err := store.Get(ctx, answered.ID)
	require.NoError(t, err)
	require.True(t, ok)
	assert.True(t, bytes.Equal(metadata, again.Metadata))
	assert.True(t, bytes.Equal(answer, again.Answer))
}

func TestPostgresDecisionStoreRejectsInvalidInputAndClosedState(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := newFakeDecisionDB()
	store, err := newPostgresDecisionStore(db, "public", nil)
	require.NoError(t, err)

	require.Error(t, store.Save(ctx, client.Decision{ID: "   "}))
	assert.Zero(t, db.execCalls, "empty id must be rejected before SQL")

	require.Error(t, store.Save(ctx, client.Decision{
		ID:       "dec-invalid",
		Metadata: json.RawMessage(`{"broken":`),
	}))
	assert.Zero(t, db.execCalls, "invalid raw JSON must be rejected before SQL")

	missing, ok, err := store.Get(ctx, "missing")
	require.NoError(t, err)
	assert.False(t, ok)
	assert.Equal(t, client.Decision{}, missing)

	empty, err := store.List(ctx)
	require.NoError(t, err)
	assert.NotNil(t, empty)
	assert.Empty(t, empty)

	require.NoError(t, store.Close())
	require.NoError(t, store.Close(), "Close is idempotent")
	require.ErrorContains(t, store.Save(ctx, client.Decision{ID: "dec-closed"}), "closed")
	_, _, err = store.Get(ctx, "dec-closed")
	require.ErrorContains(t, err, "closed")
	_, err = store.List(ctx)
	require.ErrorContains(t, err, "closed")
}

func TestPostgresDecisionStoreContextAndDatabaseErrors(t *testing.T) {
	t.Parallel()
	db := newFakeDecisionDB()
	store, err := newPostgresDecisionStore(db, "public", nil)
	require.NoError(t, err)

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, store.Save(canceled, client.Decision{ID: "dec-canceled"}), context.Canceled)
	_, _, err = store.Get(canceled, "dec-canceled")
	require.ErrorIs(t, err, context.Canceled)
	_, err = store.List(canceled)
	require.ErrorIs(t, err, context.Canceled)
	assert.Zero(t, db.execCalls+db.queryCalls+db.queryRowCalls)

	db.execErr = errors.New("exec failed")
	require.ErrorContains(t, store.Save(context.Background(), client.Decision{ID: "dec-err"}), "exec failed")
	db.queryRowErr = errors.New("query row failed")
	_, _, err = store.Get(context.Background(), "dec-err")
	require.ErrorContains(t, err, "query row failed")
	db.queryErr = errors.New("query failed")
	_, err = store.List(context.Background())
	require.ErrorContains(t, err, "query failed")

	db.queryErr = nil
	db.rowsErr = errors.New("rows failed")
	_, err = store.List(context.Background())
	require.ErrorContains(t, err, "rows failed")

	db.rowsErr = nil
	db.queryRowErr = nil
	db.rows["dec-corrupt"] = fakeStoredDecision{id: "dec-corrupt", payloadJSON: "{not-json"}
	_, _, err = store.Get(context.Background(), "dec-corrupt")
	require.ErrorContains(t, err, "decode decision payload")
}

func TestPostgresDecisionStoreUpsertReplacesExistingAndNormalizesClock(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	clockZone := time.FixedZone("clock", 3600)
	clockTime := time.Date(2026, 6, 1, 10, 0, 0, 0, clockZone)
	db := newFakeDecisionDB()
	store, err := newPostgresDecisionStore(db, "public", func() time.Time { return clockTime })
	require.NoError(t, err)

	require.NoError(t, store.Save(ctx, client.Decision{
		ID: "dec-upsert", Status: DecisionStatusPending, Prompt: "first",
		Metadata: json.RawMessage(`{"v": 1}`),
	}))
	require.NoError(t, store.Save(ctx, client.Decision{
		ID: "dec-upsert", Status: DecisionStatusAnswered, Prompt: "second",
		Metadata: json.RawMessage(`{"v": 2}`), Answer: json.RawMessage(`{"ok": true}`),
	}))
	assert.Equal(t, 2, db.execCalls)
	list, err := store.List(ctx)
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, DecisionStatusAnswered, list[0].Status)
	assert.Equal(t, "second", list[0].Prompt)
	assert.Equal(t, clockTime.UTC(), list[0].CreatedAt)
	assert.True(t, bytes.Equal(json.RawMessage(`{"v": 2}`), list[0].Metadata))
}

func TestPostgresDecisionStoreNilReceiver(t *testing.T) {
	t.Parallel()
	var store *PostgresDecisionStore
	_, _, err := store.Get(context.Background(), "id")
	require.Error(t, err)
	_, err = store.List(context.Background())
	require.Error(t, err)
	require.Error(t, store.Save(context.Background(), client.Decision{ID: "id"}))
	require.Error(t, store.Close())
}

func TestPostgresDecisionStorePreservesOwnerCorrelationID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := newFakeDecisionDB()
	store, err := newPostgresDecisionStore(db, "public", nil)
	require.NoError(t, err)

	owner := model.OwnerRef{
		Namespace:     "default",
		Kind:          "run",
		ID:            "r1",
		SubID:         "gate",
		CorrelationID: "trace-123",
	}
	decision := client.Decision{
		ID:       "dec-owner",
		OwnerRef: owner,
		Status:   DecisionStatusPending,
		Prompt:   "approve?",
	}
	require.NoError(t, store.Save(ctx, decision))

	got, ok, err := store.Get(ctx, decision.ID)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, owner, got.OwnerRef, "Get must round-trip the full OwnerRef")

	db.listOrder = []string{decision.ID}
	list, err := store.List(ctx)
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, owner, list[0].OwnerRef, "List must round-trip the full OwnerRef")

	echoedOwner := owner
	require.NoError(t, validateAnswerConflict(got, client.AnswerDecisionRequest{
		OwnerRef: &echoedOwner,
		Answer:   json.RawMessage(`{"choice":"approve"}`),
	}), "an answer echoing the original owner_ref with correlation_id must be accepted")

	db.rows["dec-legacy-owner"] = fakeStoredDecision{
		id:          "dec-legacy-owner",
		ownerNS:     "default",
		ownerKind:   "run",
		ownerID:     "r2",
		ownerSubID:  "gate",
		status:      DecisionStatusPending,
		payloadJSON: `{"generation":1,"prompt":"legacy"}`,
	}
	legacy, ok, err := store.Get(ctx, "dec-legacy-owner")
	require.NoError(t, err)
	require.True(t, ok, "payloads without correlation metadata must remain readable")
	assert.Equal(t, model.OwnerRef{
		Namespace: "default",
		Kind:      "run",
		ID:        "r2",
		SubID:     "gate",
	}, legacy.OwnerRef)
	assert.Empty(t, legacy.OwnerRef.CorrelationID)
}

func TestPostgresDecisionStorePreservesSubMicrosecondTimestampsAndOrder(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := newFakeDecisionDB()
	store, err := newPostgresDecisionStore(db, "public", nil)
	require.NoError(t, err)

	base := time.Date(2026, 9, 1, 12, 0, 0, 123456000, time.UTC)
	createdZ := base.Add(100 * time.Nanosecond)
	createdA := base.Add(400 * time.Nanosecond)
	answeredAt := time.Date(2026, 9, 1, 12, 5, 0, 654321900, time.UTC)

	require.NoError(t, store.Save(ctx, client.Decision{
		ID:        "z",
		Status:    DecisionStatusPending,
		CreatedAt: createdZ,
	}))
	require.NoError(t, store.Save(ctx, client.Decision{
		ID:         "a",
		Status:     DecisionStatusAnswered,
		Answer:     json.RawMessage(`{"ok":true}`),
		CreatedAt:  createdA,
		AnsweredAt: answeredAt,
	}))

	// The pgx TIMESTAMPTZ seam collapses both creation times to the same
	// microsecond, so ordering must be restored from the payload remainders.
	storedZ := db.rows["z"]
	storedA := db.rows["a"]
	assert.Equal(t, storedZ.createdAt, storedA.createdAt)

	db.listOrder = []string{"a", "z"}
	list, err := store.List(ctx)
	require.NoError(t, err)
	require.Len(t, list, 2)
	assert.Equal(t, "z", list[0].ID, "earlier submicrosecond CreatedAt sorts first despite ID tie-break")
	assert.Equal(t, "a", list[1].ID)
	assert.Equal(t, createdZ, list[0].CreatedAt)
	assert.Equal(t, createdA, list[1].CreatedAt)

	gotA, ok, err := store.Get(ctx, "a")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, createdA, gotA.CreatedAt, "Get must restore exact CreatedAt")
	assert.Equal(t, answeredAt, gotA.AnsweredAt, "Get must restore exact AnsweredAt")
	assert.Equal(t, time.UTC, gotA.CreatedAt.Location())
	assert.Equal(t, time.UTC, gotA.AnsweredAt.Location())

	gotZ, ok, err := store.Get(ctx, "z")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, createdZ, gotZ.CreatedAt)
	assert.True(t, gotZ.AnsweredAt.IsZero())
	assert.Nil(t, db.rows["z"].answeredAt, "unanswered row keeps SQL NULL AnsweredAt")

	db.rows["sql-null-answer"] = fakeStoredDecision{
		id:          "sql-null-answer",
		status:      DecisionStatusPending,
		createdAt:   base,
		answeredAt:  nil,
		payloadJSON: `{"answered_at_submicro_ns":777}`,
	}
	sqlNull, ok, err := store.Get(ctx, "sql-null-answer")
	require.NoError(t, err)
	require.True(t, ok)
	assert.True(t, sqlNull.AnsweredAt.IsZero(), "SQL NULL AnsweredAt remains authoritative")

	db.rows["legacy-timestamp"] = fakeStoredDecision{
		id:          "legacy-timestamp",
		status:      DecisionStatusPending,
		createdAt:   base,
		payloadJSON: `{}`,
	}
	legacy, ok, err := store.Get(ctx, "legacy-timestamp")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, base, legacy.CreatedAt, "absent timestamp remainders decode as zero")
}
