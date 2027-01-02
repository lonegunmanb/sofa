package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/pgstore"
)

const (
	runStorePostgresMaxAttempts     = 8
	runStorePostgresRollbackTimeout = 5 * time.Second
)

// runStorePool is the narrow PostgreSQL seam used by PostgresRunStore.
// *pgxpool.Pool satisfies it through pgxRunStorePool in production.
type runStorePool interface {
	Begin(ctx context.Context) (runStoreTx, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

type runStoreTx interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Commit(ctx context.Context) error
	Rollback(ctx context.Context) error
}

type pgxRunStorePool struct {
	pool *pgxpool.Pool
}

func (p *pgxRunStorePool) Begin(ctx context.Context) (runStoreTx, error) {
	return p.pool.Begin(ctx)
}

func (p *pgxRunStorePool) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	return p.pool.Query(ctx, sql, args...)
}

func (p *pgxRunStorePool) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return p.pool.QueryRow(ctx, sql, args...)
}

type postgresRunStoreSQL struct {
	selectForUpdate string
	update          string
	insert          string
	get             string
	list            string
}

// PostgresRunStore is a RunStore backed by the nib_runs table. Unlike the Dapr
// backend it does not evict rows based on MaxRuns or MaxPayloadBytes.
type PostgresRunStore struct {
	pool   runStorePool
	sql    postgresRunStoreSQL
	clock  func() time.Time
	closed atomic.Bool
}

// NewPostgresRunStore creates a RunStore backed by pool and schema.
func NewPostgresRunStore(pool *pgxpool.Pool, schema string, cfg RunStoreConfig) (RunStore, error) {
	if pool == nil {
		return nil, errors.New("postgres run store pool is required")
	}
	return newPostgresRunStore(&pgxRunStorePool{pool: pool}, schema, cfg)
}

func newPostgresRunStore(pool runStorePool, schema string, cfg RunStoreConfig) (*PostgresRunStore, error) {
	if pool == nil {
		return nil, errors.New("postgres run store database is required")
	}
	table, err := pgstore.QualifyTable(schema, "nib_runs")
	if err != nil {
		return nil, err
	}
	cfg = normalizeRunStoreConfig(cfg)
	return &PostgresRunStore{
		pool:  pool,
		sql:   buildPostgresRunStoreSQL(table),
		clock: cfg.Clock,
	}, nil
}

func buildPostgresRunStoreSQL(table string) postgresRunStoreSQL {
	return postgresRunStoreSQL{
		selectForUpdate: fmt.Sprintf(`SELECT record_json FROM %s WHERE run_id = $1 FOR UPDATE`, table),
		update:          fmt.Sprintf(`UPDATE %s SET namespace = $2, updated_at = $3, record_json = $4 WHERE run_id = $1`, table),
		insert:          fmt.Sprintf(`INSERT INTO %s (run_id, namespace, updated_at, record_json) VALUES ($1, $2, $3, $4) ON CONFLICT (run_id) DO NOTHING`, table),
		get:             fmt.Sprintf(`SELECT record_json FROM %s WHERE run_id = $1`, table),
		list:            fmt.Sprintf(`SELECT record_json FROM %s`, table),
	}
}

type runStoreMutation func(existing *client.RunRecord, now time.Time) (client.RunRecord, bool, error)

// Upsert implements RunStore.
func (s *PostgresRunStore) Upsert(ctx context.Context, req client.UpsertRunRequest, replacePlanned bool) (client.RunRecord, error) {
	if s == nil {
		return client.RunRecord{}, errors.New("run store is nil")
	}
	if s.closed.Load() {
		return client.RunRecord{}, errors.New("run store is closed")
	}
	if err := checkRunStoreContext(ctx); err != nil {
		return client.RunRecord{}, err
	}
	if err := validateUpsertRunRequest(req); err != nil {
		return client.RunRecord{}, err
	}
	return s.mutateRun(ctx, req.RunID, func(existing *client.RunRecord, now time.Time) (client.RunRecord, bool, error) {
		record, err := buildUpsertRunRecord(runRecordLookup(existing, req.RunID), req, replacePlanned, now)
		if err != nil {
			return client.RunRecord{}, false, err
		}
		return record, true, nil
	})
}

// AttachTasks implements RunStore.
func (s *PostgresRunStore) AttachTasks(ctx context.Context, runRef model.RunRef, namespace string, taskIDs []string) (client.RunRecord, error) {
	if s == nil {
		return client.RunRecord{}, errors.New("run store is nil")
	}
	if s.closed.Load() {
		return client.RunRecord{}, errors.New("run store is closed")
	}
	if err := checkRunStoreContext(ctx); err != nil {
		return client.RunRecord{}, err
	}
	if err := validateRunAttachment(runRef, namespace, taskIDs); err != nil {
		return client.RunRecord{}, err
	}
	return s.mutateRun(ctx, runRef.RunID, func(existing *client.RunRecord, now time.Time) (client.RunRecord, bool, error) {
		return buildAttachRunRecord(runRecordLookup(existing, runRef.RunID), runRef, namespace, taskIDs, now)
	})
}

func runRecordLookup(existing *client.RunRecord, runID string) map[string]client.RunRecord {
	items := make(map[string]client.RunRecord, 1)
	if existing != nil {
		items[runID] = *existing
	}
	return items
}

func (s *PostgresRunStore) mutateRun(ctx context.Context, runID string, mutate runStoreMutation) (client.RunRecord, error) {
	for attempt := 0; attempt < runStorePostgresMaxAttempts; attempt++ {
		if s.closed.Load() {
			return client.RunRecord{}, errors.New("run store is closed")
		}
		if err := checkRunStoreContext(ctx); err != nil {
			return client.RunRecord{}, err
		}
		record, retry, err := s.mutateRunAttempt(ctx, runID, mutate)
		if err != nil {
			return client.RunRecord{}, err
		}
		if !retry {
			return record, nil
		}
	}
	return client.RunRecord{}, fmt.Errorf("run store: update %q retries exhausted after %d concurrent conflicts", runID, runStorePostgresMaxAttempts)
}

func (s *PostgresRunStore) mutateRunAttempt(
	ctx context.Context,
	runID string,
	mutate runStoreMutation,
) (client.RunRecord, bool, error) {
	dbCtx := runStoreContext(ctx)
	tx, err := s.pool.Begin(dbCtx)
	if err != nil {
		return client.RunRecord{}, false, fmt.Errorf("run store: begin transaction: %w", err)
	}
	settled := false
	defer func() {
		if !settled {
			_ = rollbackRunStoreTx(context.WithoutCancel(dbCtx), tx)
		}
	}()

	existing, err := s.selectRunForMutation(dbCtx, tx, runID)
	if err != nil {
		return client.RunRecord{}, false, err
	}
	record, changed, err := mutate(existing, s.clock().UTC())
	if err != nil {
		return client.RunRecord{}, false, err
	}
	if existing == nil {
		retry, err := s.insertRunAttempt(dbCtx, tx, record)
		if err != nil {
			return client.RunRecord{}, false, err
		}
		if retry {
			settled = true
			return client.RunRecord{}, true, nil
		}
	} else if changed {
		if err := s.updateRunRecord(dbCtx, tx, record); err != nil {
			return client.RunRecord{}, false, err
		}
	}
	if err := tx.Commit(dbCtx); err != nil {
		return client.RunRecord{}, false, fmt.Errorf("run store: commit run %q: %w", runID, err)
	}
	settled = true
	return cloneRunRecord(record), false, nil
}

func (s *PostgresRunStore) selectRunForMutation(ctx context.Context, tx runStoreTx, runID string) (*client.RunRecord, error) {
	var raw []byte
	err := tx.QueryRow(ctx, s.sql.selectForUpdate, runID).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("run store: select run %q: %w", runID, err)
	}
	record, err := decodePostgresRunRecord(raw)
	if err != nil {
		return nil, fmt.Errorf("run store: decode run %q: %w", runID, err)
	}
	return &record, nil
}

func (s *PostgresRunStore) insertRunAttempt(ctx context.Context, tx runStoreTx, record client.RunRecord) (bool, error) {
	raw, err := json.Marshal(record)
	if err != nil {
		return false, fmt.Errorf("run store: encode run %q: %w", record.RunID, err)
	}
	tag, err := tx.Exec(ctx, s.sql.insert, record.RunID, record.Namespace, record.UpdatedAt.UTC(), raw)
	if err != nil {
		return false, fmt.Errorf("run store: insert run %q: %w", record.RunID, err)
	}
	if tag.RowsAffected() != 0 {
		return false, nil
	}
	if err := rollbackRunStoreTx(ctx, tx); err != nil {
		return false, err
	}
	return true, nil
}

func (s *PostgresRunStore) updateRunRecord(ctx context.Context, tx runStoreTx, record client.RunRecord) error {
	raw, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("run store: encode run %q: %w", record.RunID, err)
	}
	if _, err := tx.Exec(ctx, s.sql.update, record.RunID, record.Namespace, record.UpdatedAt.UTC(), raw); err != nil {
		return fmt.Errorf("run store: update run %q: %w", record.RunID, err)
	}
	return nil
}

// Get implements RunStore.
func (s *PostgresRunStore) Get(ctx context.Context, runID string) (client.RunRecord, bool, error) {
	if s == nil {
		return client.RunRecord{}, false, errors.New("run store is nil")
	}
	if err := checkRunStoreContext(ctx); err != nil {
		return client.RunRecord{}, false, err
	}
	if s.closed.Load() {
		return client.RunRecord{}, false, errors.New("run store is closed")
	}
	var raw []byte
	err := s.pool.QueryRow(runStoreContext(ctx), s.sql.get, runID).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return client.RunRecord{}, false, nil
	}
	if err != nil {
		return client.RunRecord{}, false, fmt.Errorf("run store: get run %q: %w", runID, err)
	}
	record, err := decodePostgresRunRecord(raw)
	if err != nil {
		return client.RunRecord{}, false, fmt.Errorf("run store: decode run %q: %w", runID, err)
	}
	return cloneRunRecord(record), true, nil
}

// List implements RunStore.
func (s *PostgresRunStore) List(ctx context.Context) ([]client.RunRecord, error) {
	if s == nil {
		return nil, errors.New("run store is nil")
	}
	if err := checkRunStoreContext(ctx); err != nil {
		return nil, err
	}
	if s.closed.Load() {
		return nil, errors.New("run store is closed")
	}
	rows, err := s.pool.Query(runStoreContext(ctx), s.sql.list)
	if err != nil {
		return nil, fmt.Errorf("run store: list runs: %w", err)
	}
	defer rows.Close()
	out := make([]client.RunRecord, 0)
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, fmt.Errorf("run store: scan run: %w", err)
		}
		record, err := decodePostgresRunRecord(raw)
		if err != nil {
			return nil, err
		}
		out = append(out, cloneRunRecord(record))
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("run store: iterate runs: %w", err)
	}
	sortRunRecords(out)
	return out, nil
}

// Close marks the store closed without closing the externally shared pool. It is idempotent.
func (s *PostgresRunStore) Close() error {
	if s == nil {
		return errors.New("run store is nil")
	}
	s.closed.Store(true)
	return nil
}

func rollbackRunStoreTx(ctx context.Context, tx runStoreTx) error {
	rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), runStorePostgresRollbackTimeout)
	defer cancel()
	if err := tx.Rollback(rollbackCtx); err != nil {
		return fmt.Errorf("run store: rollback transaction: %w", err)
	}
	return nil
}

func decodePostgresRunRecord(raw []byte) (client.RunRecord, error) {
	var record client.RunRecord
	if err := json.Unmarshal(raw, &record); err != nil {
		return client.RunRecord{}, fmt.Errorf("decode run record: %w", err)
	}
	return record, nil
}

func runStoreContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

var _ RunStore = (*PostgresRunStore)(nil)
