package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/pgstore"
)

const schemaStorePostgresRollbackTimeout = 5 * time.Second

// schemaStorePool is the narrow PostgreSQL seam used by PostgresSchemaStore.
// *pgxpool.Pool satisfies it through pgxSchemaStorePool in production.
type schemaStorePool interface {
	Begin(ctx context.Context) (schemaStoreTx, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

type schemaStoreTx interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Commit(ctx context.Context) error
	Rollback(ctx context.Context) error
}

type pgxSchemaStorePool struct {
	pool *pgxpool.Pool
}

func (p *pgxSchemaStorePool) Begin(ctx context.Context) (schemaStoreTx, error) {
	return p.pool.Begin(ctx)
}

func (p *pgxSchemaStorePool) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	return p.pool.Query(ctx, sql, args...)
}

func (p *pgxSchemaStorePool) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return p.pool.QueryRow(ctx, sql, args...)
}

type postgresSchemaStoreSQL struct {
	lock   string
	upsert string
	count  string
	evict  string
	get    string
	list   string
}

// PostgresSchemaStore is a SchemaStore backed by the nib_executor_schemas table.
type PostgresSchemaStore struct {
	pool    schemaStorePool
	sql     postgresSchemaStoreSQL
	cfg     SchemaStoreConfig
	lockKey int64
	closed  atomic.Bool
}

// NewPostgresSchemaStore creates a SchemaStore backed by pool and schema.
func NewPostgresSchemaStore(pool *pgxpool.Pool, schema string, cfg SchemaStoreConfig) (SchemaStore, error) {
	if pool == nil {
		return nil, errors.New("postgres schema store pool is required")
	}
	return newPostgresSchemaStore(&pgxSchemaStorePool{pool: pool}, schema, cfg)
}

func newPostgresSchemaStore(pool schemaStorePool, schema string, cfg SchemaStoreConfig) (*PostgresSchemaStore, error) {
	if pool == nil {
		return nil, errors.New("postgres schema store database is required")
	}
	table, err := pgstore.QualifyTable(schema, "nib_executor_schemas")
	if err != nil {
		return nil, err
	}
	return &PostgresSchemaStore{
		pool:    pool,
		sql:     buildPostgresSchemaStoreSQL(table),
		cfg:     normalizeSchemaStoreConfig(cfg),
		lockKey: schemaStoreAdvisoryLockKey(schema),
	}, nil
}

func buildPostgresSchemaStoreSQL(table string) postgresSchemaStoreSQL {
	return postgresSchemaStoreSQL{
		lock: `SELECT pg_advisory_xact_lock($1)`,
		upsert: fmt.Sprintf(`INSERT INTO %s (service, executor, updated_at, schema_json)
VALUES ($1, $2, $3, $4)
ON CONFLICT (service, executor) DO UPDATE SET
	updated_at = EXCLUDED.updated_at,
	schema_json = EXCLUDED.schema_json`, table),
		count: fmt.Sprintf(`SELECT COUNT(*) FROM %s`, table),
		evict: fmt.Sprintf(`DELETE FROM %s
WHERE (service, executor) IN (
	SELECT service, executor FROM %s
	WHERE NOT (service = $1 AND executor = $2)
	ORDER BY (service = $3) ASC, updated_at ASC, service ASC, executor ASC
	LIMIT $4
)`, table, table),
		get:  fmt.Sprintf(`SELECT schema_json FROM %s WHERE service = $1 AND executor = $2`, table),
		list: fmt.Sprintf(`SELECT schema_json FROM %s`, table),
	}
}

func schemaStoreAdvisoryLockKey(schema string) int64 {
	hasher := fnv.New64a()
	_, _ = hasher.Write([]byte(schema))
	_, _ = hasher.Write([]byte{0})
	_, _ = hasher.Write([]byte("nib_executor_schemas"))
	return int64(hasher.Sum64()) //nolint:gosec // G115: advisory lock keys reinterpret the full 64-bit FNV-1a bit pattern as a signed bigint.
}

// Put implements SchemaStore.
func (s *PostgresSchemaStore) Put(ctx context.Context, schema client.ExecutorSchema) (client.ExecutorSchema, error) {
	if s == nil {
		return client.ExecutorSchema{}, errors.New("schema store is nil")
	}
	if s.closed.Load() {
		return client.ExecutorSchema{}, errors.New("schema store is closed")
	}
	if err := checkSchemaStoreContext(ctx); err != nil {
		return client.ExecutorSchema{}, err
	}
	prepared, err := prepareSchemaForPut(schema, s.cfg.Clock())
	if err != nil {
		return client.ExecutorSchema{}, err
	}
	raw, err := json.Marshal(prepared)
	if err != nil {
		return client.ExecutorSchema{}, fmt.Errorf("schema store: encode schema %q: %w", schemaStoreKey(prepared), err)
	}
	if err := s.putTx(schemaStoreContext(ctx), prepared, raw); err != nil {
		return client.ExecutorSchema{}, err
	}
	return cloneExecutorSchema(prepared), nil
}

func (s *PostgresSchemaStore) putTx(ctx context.Context, prepared client.ExecutorSchema, raw []byte) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("schema store: begin transaction: %w", err)
	}
	settled := false
	defer func() {
		if !settled {
			_ = rollbackSchemaStoreTx(context.WithoutCancel(ctx), tx)
		}
	}()
	if _, err := tx.Exec(ctx, s.sql.lock, s.lockKey); err != nil {
		return fmt.Errorf("schema store: acquire advisory lock: %w", err)
	}
	if _, err := tx.Exec(ctx, s.sql.upsert, prepared.Service, prepared.Executor, prepared.UpdatedAt.UTC(), raw); err != nil {
		return fmt.Errorf("schema store: upsert schema %q: %w", schemaStoreKey(prepared), err)
	}
	if err := s.evictSchemaOverflowTx(ctx, tx, prepared); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("schema store: commit schema %q: %w", schemaStoreKey(prepared), err)
	}
	settled = true
	return nil
}

func (s *PostgresSchemaStore) evictSchemaOverflowTx(
	ctx context.Context,
	tx schemaStoreTx,
	current client.ExecutorSchema,
) error {
	var count int64
	if err := tx.QueryRow(ctx, s.sql.count).Scan(&count); err != nil {
		return fmt.Errorf("schema store: count schemas: %w", err)
	}
	maxSchemas := int64(s.cfg.MaxSchemas)
	if maxSchemas < 1 {
		maxSchemas = 1
	}
	excess := count - maxSchemas
	if excess <= 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, s.sql.evict, current.Service, current.Executor, client.BuiltinSchemaService, excess); err != nil {
		return fmt.Errorf("schema store: evict schemas: %w", err)
	}
	return nil
}

// Get implements SchemaStore.
func (s *PostgresSchemaStore) Get(ctx context.Context, service, executor string) (client.ExecutorSchema, bool, error) {
	if s == nil {
		return client.ExecutorSchema{}, false, errors.New("schema store is nil")
	}
	if err := checkSchemaStoreContext(ctx); err != nil {
		return client.ExecutorSchema{}, false, err
	}
	if s.closed.Load() {
		return client.ExecutorSchema{}, false, errors.New("schema store is closed")
	}
	var raw []byte
	err := s.pool.QueryRow(schemaStoreContext(ctx), s.sql.get, service, executor).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return client.ExecutorSchema{}, false, nil
	}
	if err != nil {
		return client.ExecutorSchema{}, false, fmt.Errorf("schema store: get schema %q: %w", service+"/"+executor, err)
	}
	schema, err := decodePostgresExecutorSchema(raw)
	if err != nil {
		return client.ExecutorSchema{}, false, fmt.Errorf("schema store: decode schema %q: %w", service+"/"+executor, err)
	}
	return cloneExecutorSchema(schema), true, nil
}

// List implements SchemaStore.
func (s *PostgresSchemaStore) List(ctx context.Context) ([]client.ExecutorSchema, error) {
	if s == nil {
		return nil, errors.New("schema store is nil")
	}
	if err := checkSchemaStoreContext(ctx); err != nil {
		return nil, err
	}
	if s.closed.Load() {
		return nil, errors.New("schema store is closed")
	}
	rows, err := s.pool.Query(schemaStoreContext(ctx), s.sql.list)
	if err != nil {
		return nil, fmt.Errorf("schema store: list schemas: %w", err)
	}
	defer rows.Close()
	out := make([]client.ExecutorSchema, 0)
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, fmt.Errorf("schema store: scan schema: %w", err)
		}
		schema, err := decodePostgresExecutorSchema(raw)
		if err != nil {
			return nil, err
		}
		out = append(out, cloneExecutorSchema(schema))
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("schema store: iterate schemas: %w", err)
	}
	sortSchemaSlice(out)
	return out, nil
}

// Close marks the store closed without closing the externally shared pool. It is idempotent.
func (s *PostgresSchemaStore) Close() error {
	if s == nil {
		return errors.New("schema store is nil")
	}
	s.closed.Store(true)
	return nil
}

func rollbackSchemaStoreTx(ctx context.Context, tx schemaStoreTx) error {
	rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), schemaStorePostgresRollbackTimeout)
	defer cancel()
	if err := tx.Rollback(rollbackCtx); err != nil {
		return fmt.Errorf("schema store: rollback transaction: %w", err)
	}
	return nil
}

func decodePostgresExecutorSchema(raw []byte) (client.ExecutorSchema, error) {
	var schema client.ExecutorSchema
	if err := json.Unmarshal(raw, &schema); err != nil {
		return client.ExecutorSchema{}, fmt.Errorf("decode executor schema: %w", err)
	}
	return schema, nil
}

func schemaStoreContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

var _ SchemaStore = (*PostgresSchemaStore)(nil)
