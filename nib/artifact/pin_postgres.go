package artifact

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lonegunmanb/sofa/nib/blob"
	"github.com/lonegunmanb/sofa/nib/pgstore"
)

const (
	postgresPinReadTimeout = 5 * time.Second
	pinRollbackTimeout     = 5 * time.Second
)

// pinStoreDB is the narrow PostgreSQL seam used by PostgresPinStore.
// *pgxpool.Pool satisfies it through pgxPinStoreDB in production.
type pinStoreDB interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Begin(ctx context.Context) (pinStoreTx, error)
}

type pinStoreTx interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Commit(ctx context.Context) error
	Rollback(ctx context.Context) error
}

type pinRowScanner interface {
	Scan(dest ...any) error
}

type pgxPinStoreDB struct {
	pool *pgxpool.Pool
}

func (d *pgxPinStoreDB) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	return d.pool.Exec(ctx, sql, args...)
}

func (d *pgxPinStoreDB) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	return d.pool.Query(ctx, sql, args...)
}

func (d *pgxPinStoreDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return d.pool.QueryRow(ctx, sql, args...)
}

func (d *pgxPinStoreDB) Begin(ctx context.Context) (pinStoreTx, error) {
	return d.pool.Begin(ctx)
}

type pinStoreSQL struct {
	upsert        string
	deleteKeys    string
	insertKey     string
	deletePin     string
	get           string
	list          string
	isProtected   string
	protectedKeys string
}

// PostgresPinStore is a PinStore backed by nib_artifact_pins and
// nib_artifact_pin_keys. Its KeyGuard serializes Pin publication with GC in a
// single process; multi-replica GC requires single-leader coordination.
type PostgresPinStore struct {
	db           pinStoreDB
	sql          pinStoreSQL
	guard        blob.KeyGuard
	closed       atomic.Bool
	queryTimeout time.Duration
}

// NewPostgresPinStore creates a PinStore backed by pool and schema.
func NewPostgresPinStore(pool *pgxpool.Pool, schema string) (*PostgresPinStore, error) {
	if pool == nil {
		return nil, errors.New("postgres pin store pool is required")
	}
	return newPostgresPinStore(&pgxPinStoreDB{pool: pool}, schema)
}

func newPostgresPinStore(db pinStoreDB, schema string) (*PostgresPinStore, error) {
	if db == nil {
		return nil, errors.New("postgres pin store database is required")
	}
	pinsTable, err := pgstore.QualifyTable(schema, "nib_artifact_pins")
	if err != nil {
		return nil, err
	}
	keysTable, err := pgstore.QualifyTable(schema, "nib_artifact_pin_keys")
	if err != nil {
		return nil, err
	}
	return &PostgresPinStore{
		db:           db,
		sql:          buildPinStoreSQL(pinsTable, keysTable),
		queryTimeout: postgresPinReadTimeout,
	}, nil
}

func buildPinStoreSQL(pinsTable, keysTable string) pinStoreSQL {
	selectPins := fmt.Sprintf(`SELECT p.holder, p.scope, p.task_id, p.generation, p.created_at, k.blob_key
FROM %s p
LEFT JOIN %s k ON k.holder = p.holder`, pinsTable, keysTable)
	return pinStoreSQL{
		upsert: fmt.Sprintf(`INSERT INTO %s (holder, scope, task_id, generation, created_at)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (holder) DO UPDATE SET
	scope = EXCLUDED.scope,
	task_id = EXCLUDED.task_id,
	generation = EXCLUDED.generation,
	created_at = CASE WHEN $6 THEN EXCLUDED.created_at ELSE nib_artifact_pins.created_at END`, pinsTable),
		deleteKeys:    fmt.Sprintf(`DELETE FROM %s WHERE holder = $1`, keysTable),
		insertKey:     fmt.Sprintf(`INSERT INTO %s (holder, blob_key) VALUES ($1, $2)`, keysTable),
		deletePin:     fmt.Sprintf(`DELETE FROM %s WHERE holder = $1`, pinsTable),
		get:           selectPins + ` WHERE p.holder = $1 ORDER BY p.holder ASC, k.blob_key ASC`,
		list:          selectPins + ` ORDER BY p.holder ASC, k.blob_key ASC`,
		isProtected:   fmt.Sprintf(`SELECT EXISTS(SELECT 1 FROM %s WHERE blob_key = $1)`, keysTable),
		protectedKeys: fmt.Sprintf(`SELECT DISTINCT blob_key FROM %s ORDER BY blob_key ASC`, keysTable),
	}
}

// KeyGuard exposes the per-key guard shared with blob GC.
func (s *PostgresPinStore) KeyGuard() *blob.KeyGuard {
	if s == nil {
		return nil
	}
	return &s.guard
}

// Close marks the store closed without closing the externally shared pool. It is idempotent.
func (s *PostgresPinStore) Close() error {
	if s == nil {
		return errors.New("artifact pin store is nil")
	}
	s.closed.Store(true)
	return nil
}

// Pin atomically upserts pin and replaces its blob keys while holding the key guard.
func (s *PostgresPinStore) Pin(ctx context.Context, pin Pin) error {
	if s == nil {
		return errors.New("artifact pin store is nil")
	}
	if s.closed.Load() {
		return errors.New("postgres artifact pin store is closed")
	}
	if err := checkPinContext(ctx); err != nil {
		return err
	}
	normalized, err := normalizePin(pin)
	if err != nil {
		return err
	}
	if normalized.Generation > math.MaxInt64 {
		return fmt.Errorf("artifact pin generation %d exceeds max int64", normalized.Generation)
	}
	ctx = pinContext(ctx)
	hasExplicitCreatedAt := !normalized.CreatedAt.IsZero()
	normalized = resolvePinCreatedAt(normalized, Pin{}, false)
	return s.guard.Protect(ctx, normalized.BlobKeys, func() error {
		if s.closed.Load() {
			return errors.New("postgres artifact pin store is closed")
		}
		return s.pinTx(ctx, normalized, hasExplicitCreatedAt)
	})
}

func (s *PostgresPinStore) pinTx(ctx context.Context, pin Pin, hasExplicitCreatedAt bool) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin artifact pin transaction: %w", err)
	}
	defer func() {
		rollbackCtx, cancelRollback := context.WithTimeout(context.WithoutCancel(ctx), pinRollbackTimeout)
		defer cancelRollback()
		_ = tx.Rollback(rollbackCtx)
	}()
	generation := int64(pin.Generation) //nolint:gosec // Generation was validated against math.MaxInt64 in Pin.
	if _, err := tx.Exec(ctx, s.sql.upsert, pin.Holder, string(pin.Scope), pin.TaskID, generation, pin.CreatedAt, hasExplicitCreatedAt); err != nil {
		return fmt.Errorf("upsert artifact pin %q: %w", pin.Holder, err)
	}
	if _, err := tx.Exec(ctx, s.sql.deleteKeys, pin.Holder); err != nil {
		return fmt.Errorf("clear artifact pin keys %q: %w", pin.Holder, err)
	}
	for _, key := range pin.BlobKeys {
		if _, err := tx.Exec(ctx, s.sql.insertKey, pin.Holder, key); err != nil {
			return fmt.Errorf("insert artifact pin key %q: %w", key, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit artifact pin %q: %w", pin.Holder, err)
	}
	return nil
}

// Unpin removes holder and its blob keys through the ON DELETE CASCADE foreign key.
func (s *PostgresPinStore) Unpin(ctx context.Context, holder string) error {
	if s == nil {
		return errors.New("artifact pin store is nil")
	}
	if s.closed.Load() {
		return errors.New("postgres artifact pin store is closed")
	}
	if err := checkPinContext(ctx); err != nil {
		return err
	}
	holder = strings.TrimSpace(holder)
	if holder == "" {
		return errors.New("artifact pin holder is required")
	}
	if _, err := s.db.Exec(pinContext(ctx), s.sql.deletePin, holder); err != nil {
		return fmt.Errorf("delete artifact pin %q: %w", holder, err)
	}
	return nil
}

// Get returns the active pin for holder using one LEFT JOIN query.
func (s *PostgresPinStore) Get(ctx context.Context, holder string) (Pin, bool, error) {
	if s == nil {
		return Pin{}, false, errors.New("artifact pin store is nil")
	}
	if s.closed.Load() {
		return Pin{}, false, errors.New("postgres artifact pin store is closed")
	}
	if err := checkPinContext(ctx); err != nil {
		return Pin{}, false, err
	}
	pins, err := s.queryPins(pinContext(ctx), s.sql.get, strings.TrimSpace(holder))
	if err != nil {
		return Pin{}, false, err
	}
	if len(pins) == 0 {
		return Pin{}, false, nil
	}
	return pins[0], true, nil
}

// List returns every active pin sorted by holder and blob key using one LEFT JOIN query.
func (s *PostgresPinStore) List(ctx context.Context) ([]Pin, error) {
	if s == nil {
		return nil, errors.New("artifact pin store is nil")
	}
	if s.closed.Load() {
		return nil, errors.New("postgres artifact pin store is closed")
	}
	if err := checkPinContext(ctx); err != nil {
		return nil, err
	}
	return s.queryPins(pinContext(ctx), s.sql.list)
}

func (s *PostgresPinStore) queryPins(ctx context.Context, query string, args ...any) ([]Pin, error) {
	rows, err := s.db.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query artifact pins: %w", err)
	}
	defer rows.Close()
	out := make([]Pin, 0)
	for rows.Next() {
		pin, err := scanPostgresPin(rows)
		if err != nil {
			return nil, err
		}
		out = appendPinRow(out, pin)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate artifact pins: %w", err)
	}
	return out, nil
}

func scanPostgresPin(scanner pinRowScanner) (Pin, error) {
	var holder, scope, taskID string
	var generation int64
	var createdAt time.Time
	var key pgtype.Text
	if err := scanner.Scan(&holder, &scope, &taskID, &generation, &createdAt, &key); err != nil {
		return Pin{}, fmt.Errorf("scan artifact pin: %w", err)
	}
	if generation < 0 {
		return Pin{}, fmt.Errorf("artifact pin %q has negative generation %d", holder, generation)
	}
	pin := Pin{
		Holder:     holder,
		Scope:      PinScope(scope),
		TaskID:     taskID,
		Generation: uint64(generation),
		CreatedAt:  createdAt.UTC(),
	}
	if key.Valid {
		pin.BlobKeys = append(pin.BlobKeys, key.String)
	}
	return pin, nil
}

func appendPinRow(out []Pin, pin Pin) []Pin {
	if n := len(out); n > 0 && out[n-1].Holder == pin.Holder {
		out[n-1].BlobKeys = append(out[n-1].BlobKeys, pin.BlobKeys...)
		return out
	}
	return append(out, pin)
}

// IsProtected reports whether any active pin references key. It is fail-closed:
// a closed store, database error, or timeout returns true so GC cannot delete.
func (s *PostgresPinStore) IsProtected(key string) bool {
	if s == nil || s.closed.Load() || s.db == nil {
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), s.readTimeout())
	defer cancel()
	var exists bool
	if err := s.db.QueryRow(ctx, s.sql.isProtected, key).Scan(&exists); err != nil {
		return true
	}
	return exists
}

// ProtectedBlobKeys returns a best-effort snapshot of blob keys referenced by
// pins. It is intended only for observability and display. Never use it to
// authorize GC deletion; GC must call the fail-closed IsProtected.
func (s *PostgresPinStore) ProtectedBlobKeys() map[string]struct{} {
	out := make(map[string]struct{})
	if s == nil || s.closed.Load() || s.db == nil {
		return out
	}
	ctx, cancel := context.WithTimeout(context.Background(), s.readTimeout())
	defer cancel()
	rows, err := s.db.Query(ctx, s.sql.protectedKeys)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return make(map[string]struct{})
		}
		out[key] = struct{}{}
	}
	if rows.Err() != nil {
		return make(map[string]struct{})
	}
	return out
}

func (s *PostgresPinStore) readTimeout() time.Duration {
	if s.queryTimeout > 0 {
		return s.queryTimeout
	}
	return postgresPinReadTimeout
}

func pinContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

var _ PinStore = (*PostgresPinStore)(nil)
var _ blob.KeyGuardProvider = (*PostgresPinStore)(nil)
var _ blob.Protector = (*PostgresPinStore)(nil)
