package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/pgstore"
)

const (
	eventJournalPostgresRollbackTimeout = 5 * time.Second
	postgresEventJournalMinBatchSize    = 128
)

// eventJournalPostgresDB is the narrow PostgreSQL seam used by
// PostgresEventJournalStore. *pgxpool.Pool satisfies it through
// pgxEventJournalPostgresDB in production; unit tests inject an in-memory fake.
type eventJournalPostgresDB interface {
	Begin(ctx context.Context) (eventJournalPostgresTx, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

type eventJournalPostgresTx interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Commit(ctx context.Context) error
	Rollback(ctx context.Context) error
}

type pgxEventJournalPostgresDB struct {
	pool *pgxpool.Pool
}

func (p *pgxEventJournalPostgresDB) Begin(ctx context.Context) (eventJournalPostgresTx, error) {
	return p.pool.Begin(ctx)
}

func (p *pgxEventJournalPostgresDB) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	return p.pool.Query(ctx, sql, args...)
}

func (p *pgxEventJournalPostgresDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return p.pool.QueryRow(ctx, sql, args...)
}

type postgresEventJournalSQL struct {
	journalTable        string
	bootstrapMeta       string
	selectMetaForUpdate string
	selectMeta          string
	selectByEventID     string
	insertEvent         string
	updateMeta          string
	deleteExpired       string
	deleteOverflow      string
	selectMinCursor     string
	selectMinLiveCursor string
	existsAfter         string
	notify              string
}

func buildPostgresEventJournalSQL(journalTable, metaTable string) postgresEventJournalSQL {
	return postgresEventJournalSQL{
		journalTable: journalTable,
		bootstrapMeta: fmt.Sprintf(
			`INSERT INTO %s (id, earliest_cursor, last_cursor) VALUES (1, 0, 0) ON CONFLICT (id) DO NOTHING`,
			metaTable,
		),
		selectMetaForUpdate: fmt.Sprintf(
			`SELECT earliest_cursor, last_cursor FROM %s WHERE id = 1 FOR UPDATE`,
			metaTable,
		),
		selectMeta: fmt.Sprintf(
			`SELECT earliest_cursor, last_cursor FROM %s WHERE id = 1`,
			metaTable,
		),
		selectByEventID: fmt.Sprintf(
			`SELECT event_json FROM %s WHERE event_id = $1`,
			journalTable,
		),
		insertEvent: fmt.Sprintf(
			`INSERT INTO %s (cursor, event_id, namespace, event_type, created_at, event_json) VALUES ($1, $2, $3, $4, $5, $6)`,
			journalTable,
		),
		updateMeta: fmt.Sprintf(
			`UPDATE %s SET earliest_cursor = $1, last_cursor = $2 WHERE id = 1`,
			metaTable,
		),
		deleteExpired: fmt.Sprintf(
			`DELETE FROM %s WHERE created_at < $1`,
			journalTable,
		),
		deleteOverflow: fmt.Sprintf(
			`DELETE FROM %s WHERE cursor <= (SELECT cursor FROM %s ORDER BY cursor DESC OFFSET $1 LIMIT 1)`,
			journalTable, journalTable,
		),
		selectMinCursor: fmt.Sprintf(
			`SELECT MIN(cursor) FROM %s`,
			journalTable,
		),
		selectMinLiveCursor: fmt.Sprintf(
			`SELECT MIN(cursor) FROM %s WHERE created_at >= $1`,
			journalTable,
		),
		existsAfter: fmt.Sprintf(
			`SELECT EXISTS (SELECT 1 FROM %s WHERE cursor > $1 AND created_at >= $2)`,
			journalTable,
		),
		notify: `SELECT pg_notify($1, $2)`,
	}
}

// PostgresEventJournalStore is an EventJournalStore backed by the
// nib_event_journal and nib_event_journal_meta tables. Cursors are allocated
// under a row lock on the singleton metadata row, EventID inserts are
// idempotent, and a dedicated LISTEN connection fans out wakeups across
// replicas without occupying a pgxpool slot.
type PostgresEventJournalStore struct {
	db      eventJournalPostgresDB
	cfg     EventJournalConfig
	channel string
	sql     postgresEventJournalSQL
	subs    *journalSubscribers
	closed  atomic.Bool

	dialListener         func(context.Context) (eventJournalListenerConn, error)
	listenInitialBackoff time.Duration
	listenMaxBackoff     time.Duration
	listenerMu           sync.Mutex
	listenerCancel       context.CancelFunc
	listenerDone         chan struct{}
	listenerStarted      bool
}

// NewPostgresEventJournalStore creates an EventJournalStore backed by pool and
// schema and starts the cross-replica LISTEN/NOTIFY listener.
func NewPostgresEventJournalStore(pool *pgxpool.Pool, schema string, cfg EventJournalConfig) (*PostgresEventJournalStore, error) {
	if pool == nil {
		return nil, errors.New("postgres event journal store pool is required")
	}
	store, err := newPostgresEventJournalStore(&pgxEventJournalPostgresDB{pool: pool}, schema, cfg)
	if err != nil {
		return nil, err
	}
	store.dialListener = func(ctx context.Context) (eventJournalListenerConn, error) {
		poolCfg := pool.Config()
		if poolCfg == nil || poolCfg.ConnConfig == nil {
			return nil, errors.New("postgres event journal store pool config is unavailable")
		}
		return pgx.ConnectConfig(ctx, poolCfg.ConnConfig.Copy())
	}
	store.startListener()
	return store, nil
}

func newPostgresEventJournalStore(db eventJournalPostgresDB, schema string, cfg EventJournalConfig) (*PostgresEventJournalStore, error) {
	if db == nil {
		return nil, errors.New("postgres event journal store database is required")
	}
	journalTable, err := pgstore.QualifyTable(schema, "nib_event_journal")
	if err != nil {
		return nil, err
	}
	metaTable, err := pgstore.QualifyTable(schema, "nib_event_journal_meta")
	if err != nil {
		return nil, err
	}
	return &PostgresEventJournalStore{
		db:                   db,
		cfg:                  normalizeEventJournalConfig(cfg),
		channel:              eventJournalNotifyChannel(schema),
		sql:                  buildPostgresEventJournalSQL(journalTable, metaTable),
		subs:                 newJournalSubscribers(),
		listenInitialBackoff: defaultEventJournalListenInitialBackoff,
		listenMaxBackoff:     defaultEventJournalListenMaxBackoff,
	}, nil
}

// Append implements EventJournalStore.
func (s *PostgresEventJournalStore) Append(ctx context.Context, ev client.JournalEvent) (client.JournalEvent, bool, error) {
	if s == nil {
		return client.JournalEvent{}, false, errors.New("event journal store is nil")
	}
	if s.closed.Load() {
		return client.JournalEvent{}, false, errors.New("event journal store is closed")
	}
	if err := checkEventJournalContext(ctx); err != nil {
		return client.JournalEvent{}, false, err
	}
	dbCtx := eventJournalStoreContext(ctx)
	normalized, err := normalizeJournalEvent(ev, s.cfg.Clock().UTC())
	if err != nil {
		return client.JournalEvent{}, false, err
	}
	raw, err := json.Marshal(normalized)
	if err != nil {
		return client.JournalEvent{}, false, fmt.Errorf("event journal: encode event: %w", err)
	}
	if len(raw) > s.cfg.MaxPayloadBytes {
		return client.JournalEvent{}, false, ErrEventPayloadTooLarge
	}
	stored, inserted, err := s.appendTransaction(dbCtx, normalized)
	if err != nil {
		return client.JournalEvent{}, false, err
	}
	if inserted {
		s.subs.notify()
	}
	return stored, inserted, nil
}

func (s *PostgresEventJournalStore) appendTransaction(ctx context.Context, ev client.JournalEvent) (client.JournalEvent, bool, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return client.JournalEvent{}, false, fmt.Errorf("event journal: begin transaction: %w", err)
	}
	settled := false
	defer func() {
		if !settled {
			_ = rollbackEventJournalPostgresTx(context.WithoutCancel(ctx), tx)
		}
	}()
	earliest, last, err := s.lockEventJournalMeta(ctx, tx)
	if err != nil {
		return client.JournalEvent{}, false, err
	}
	existing, found, err := s.selectEventByIDTx(ctx, tx, ev.EventID)
	if err != nil {
		return client.JournalEvent{}, false, err
	}
	if found {
		if err := rollbackEventJournalPostgresTx(ctx, tx); err != nil {
			return client.JournalEvent{}, false, err
		}
		settled = true
		return cloneJournalEvent(existing), false, nil
	}
	if last == uint64(math.MaxInt64) {
		return client.JournalEvent{}, false, errors.New("event journal: cursor space exhausted")
	}
	nextCursor := last + 1
	ev.Cursor = nextCursor
	if earliest == 0 {
		earliest = nextCursor
	}
	if err := s.insertEventJournalRowTx(ctx, tx, ev); err != nil {
		return client.JournalEvent{}, false, err
	}
	earliest, err = s.pruneEventJournalTx(ctx, tx, earliest, nextCursor)
	if err != nil {
		return client.JournalEvent{}, false, err
	}
	if _, err := tx.Exec(ctx, s.sql.updateMeta, int64(earliest), int64(nextCursor)); err != nil { //nolint:gosec // G115: cursors are bounded by math.MaxInt64 before allocation.
		return client.JournalEvent{}, false, fmt.Errorf("event journal: update metadata: %w", err)
	}
	if _, err := tx.Exec(ctx, s.sql.notify, s.channel, strconv.FormatUint(nextCursor, 10)); err != nil {
		return client.JournalEvent{}, false, fmt.Errorf("event journal: notify: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return client.JournalEvent{}, false, fmt.Errorf("event journal: commit append: %w", err)
	}
	settled = true
	return cloneJournalEvent(ev), true, nil
}

func (s *PostgresEventJournalStore) lockEventJournalMeta(ctx context.Context, tx eventJournalPostgresTx) (uint64, uint64, error) {
	if _, err := tx.Exec(ctx, s.sql.bootstrapMeta); err != nil {
		return 0, 0, fmt.Errorf("event journal: bootstrap metadata: %w", err)
	}
	earliest, last, err := scanEventJournalMeta(tx.QueryRow(ctx, s.sql.selectMetaForUpdate))
	if err != nil {
		return 0, 0, fmt.Errorf("event journal: lock metadata: %w", err)
	}
	return earliest, last, nil
}

func (s *PostgresEventJournalStore) selectEventByIDTx(ctx context.Context, tx eventJournalPostgresTx, eventID string) (client.JournalEvent, bool, error) {
	var raw []byte
	err := tx.QueryRow(ctx, s.sql.selectByEventID, eventID).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return client.JournalEvent{}, false, nil
	}
	if err != nil {
		return client.JournalEvent{}, false, fmt.Errorf("event journal: select event %q: %w", eventID, err)
	}
	existing, err := decodePostgresJournalEvent(raw)
	if err != nil {
		return client.JournalEvent{}, false, err
	}
	return existing, true, nil
}

func (s *PostgresEventJournalStore) insertEventJournalRowTx(ctx context.Context, tx eventJournalPostgresTx, ev client.JournalEvent) error {
	raw, err := json.Marshal(ev)
	if err != nil {
		return fmt.Errorf("event journal: encode event %q: %w", ev.EventID, err)
	}
	if len(raw) > s.cfg.MaxPayloadBytes {
		return ErrEventPayloadTooLarge
	}
	_, err = tx.Exec(
		ctx,
		s.sql.insertEvent,
		int64(ev.Cursor), //nolint:gosec // G115: cursors are bounded by math.MaxInt64 before allocation.
		ev.EventID,
		ev.Namespace,
		ev.Type,
		ev.Timestamp.UTC(),
		raw,
	)
	if err != nil {
		return fmt.Errorf("event journal: insert event %q: %w", ev.EventID, err)
	}
	return nil
}

func (s *PostgresEventJournalStore) pruneEventJournalTx(ctx context.Context, tx eventJournalPostgresTx, earliest, nextCursor uint64) (uint64, error) {
	cutoff := s.cfg.Clock().UTC().Add(-s.cfg.MaxAge)
	tag, err := tx.Exec(ctx, s.sql.deleteExpired, cutoff)
	if err != nil {
		return 0, fmt.Errorf("event journal: prune expired events: %w", err)
	}
	deleted := tag.RowsAffected()
	if nextCursor >= earliest && nextCursor-earliest >= uint64(s.cfg.MaxEvents) { //nolint:gosec // G115: MaxEvents is normalized positive by normalizeEventJournalConfig.
		tag, err = tx.Exec(ctx, s.sql.deleteOverflow, s.cfg.MaxEvents)
		if err != nil {
			return 0, fmt.Errorf("event journal: prune overflow events: %w", err)
		}
		deleted += tag.RowsAffected()
	}
	if deleted == 0 {
		return earliest, nil
	}
	var minCursor *int64
	if err := tx.QueryRow(ctx, s.sql.selectMinCursor).Scan(&minCursor); err != nil {
		return 0, fmt.Errorf("event journal: select minimum cursor: %w", err)
	}
	if minCursor == nil {
		if nextCursor+1 > earliest {
			earliest = nextCursor + 1
		}
		return earliest, nil
	}
	if *minCursor < 0 {
		return 0, errors.New("event journal: negative cursor in journal")
	}
	if uint64(*minCursor) > earliest {
		earliest = uint64(*minCursor)
	}
	return earliest, nil
}

// ListAfter implements EventJournalStore.
func (s *PostgresEventJournalStore) ListAfter(ctx context.Context, query EventJournalQuery) (client.EventPage, error) {
	if s == nil {
		return client.EventPage{}, errors.New("event journal store is nil")
	}
	if s.closed.Load() {
		return client.EventPage{}, errors.New("event journal store is closed")
	}
	if err := checkEventJournalContext(ctx); err != nil {
		return client.EventPage{}, err
	}
	dbCtx := eventJournalStoreContext(ctx)
	cutoff := s.cfg.Clock().UTC().Add(-s.cfg.MaxAge)
	metaEarliest, lastCursor, err := s.readEventJournalMeta(dbCtx)
	if err != nil {
		return client.EventPage{}, err
	}
	liveMin, err := s.readMinLiveCursor(dbCtx, cutoff)
	if err != nil {
		return client.EventPage{}, err
	}
	effectiveEarliest := effectiveEventJournalEarliest(metaEarliest, lastCursor, liveMin)
	after := query.Filter.AfterCursor
	gap := effectiveEarliest > 1 && after > 0 && after < effectiveEarliest-1
	if after > math.MaxInt64 {
		return client.EventPage{
			Events:         []client.JournalEvent{},
			NextCursor:     after,
			EarliestCursor: effectiveEarliest,
			Gap:            false,
		}, nil
	}
	limit := normalizedEventPageLimit(query.Filter.Limit)
	batchSize := max(limit*2, postgresEventJournalMinBatchSize)
	matched, truncated, err := s.scanEventJournalPage(dbCtx, query, cutoff, after, limit, batchSize)
	if err != nil {
		return client.EventPage{}, err
	}
	nextCursor := lastCursor
	if after > nextCursor {
		nextCursor = after
	}
	if truncated {
		nextCursor = matched[len(matched)-1].Cursor
	}
	return client.EventPage{
		Events:         matched,
		NextCursor:     nextCursor,
		EarliestCursor: effectiveEarliest,
		Gap:            gap,
	}, nil
}

func (s *PostgresEventJournalStore) readEventJournalMeta(ctx context.Context) (uint64, uint64, error) {
	earliest, last, err := scanEventJournalMeta(s.db.QueryRow(ctx, s.sql.selectMeta))
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, fmt.Errorf("event journal: read metadata: %w", err)
	}
	return earliest, last, nil
}

func (s *PostgresEventJournalStore) readMinLiveCursor(ctx context.Context, cutoff time.Time) (*uint64, error) {
	var minCursor *int64
	if err := s.db.QueryRow(ctx, s.sql.selectMinLiveCursor, cutoff).Scan(&minCursor); err != nil {
		return nil, fmt.Errorf("event journal: read minimum live cursor: %w", err)
	}
	if minCursor == nil {
		return nil, nil
	}
	if *minCursor < 0 {
		return nil, errors.New("event journal: negative cursor in journal")
	}
	value := uint64(*minCursor)
	return &value, nil
}

func effectiveEventJournalEarliest(metaEarliest, lastCursor uint64, liveMin *uint64) uint64 {
	effective := metaEarliest
	if liveMin != nil {
		if *liveMin > effective {
			effective = *liveMin
		}
		return effective
	}
	if lastCursor > 0 && lastCursor+1 > effective {
		effective = lastCursor + 1
	}
	return effective
}

func (s *PostgresEventJournalStore) scanEventJournalPage(
	ctx context.Context,
	query EventJournalQuery,
	cutoff time.Time,
	after uint64,
	limit, batchSize int,
) ([]client.JournalEvent, bool, error) {
	matched := make([]client.JournalEvent, 0, min(limit, MaxEventPageLimit))
	batchCursor := int64(after) //nolint:gosec // G115: after is guarded against math.MaxInt64 before scanning.
	for {
		sqlText, args := buildPostgresJournalPageSQL(s.sql, query.Filter, cutoff, batchCursor, batchSize)
		rows, err := s.db.Query(ctx, sqlText, args...)
		if err != nil {
			return nil, false, fmt.Errorf("event journal: list events: %w", err)
		}
		rowCount, lastCursor, limitHit, hasMore, scanErr := consumeEventJournalBatch(rows, query, limit, &matched)
		rows.Close()
		if scanErr != nil {
			return nil, false, scanErr
		}
		if err := rows.Err(); err != nil {
			return nil, false, fmt.Errorf("event journal: iterate events: %w", err)
		}
		if limitHit {
			if hasMore {
				return matched, true, nil
			}
			exists, err := s.hasEventAfterCursor(ctx, cutoff, lastCursor)
			if err != nil {
				return nil, false, err
			}
			return matched, exists, nil
		}
		if rowCount < batchSize || lastCursor <= batchCursor {
			return matched, false, nil
		}
		batchCursor = lastCursor
	}
}

func consumeEventJournalBatch(
	rows pgx.Rows,
	query EventJournalQuery,
	limit int,
	matched *[]client.JournalEvent,
) (int, int64, bool, bool, error) {
	rowsSeen := 0
	var lastCursor int64
	for rows.Next() {
		var cursor int64
		var raw []byte
		if err := rows.Scan(&cursor, &raw); err != nil {
			return rowsSeen, lastCursor, false, false, fmt.Errorf("event journal: scan event: %w", err)
		}
		if cursor < 0 {
			return rowsSeen, lastCursor, false, false, errors.New("event journal: negative cursor in journal")
		}
		rowsSeen++
		lastCursor = cursor
		ev, err := decodePostgresJournalEvent(raw)
		if err != nil {
			return rowsSeen, lastCursor, false, false, err
		}
		ev.Cursor = uint64(cursor)
		if !journalEventMatches(ev, query.Filter) {
			continue
		}
		if query.Allow != nil && !query.Allow(cloneJournalEvent(ev)) {
			continue
		}
		*matched = append(*matched, cloneJournalEvent(ev))
		if len(*matched) == limit {
			return rowsSeen, lastCursor, true, rows.Next(), nil
		}
	}
	return rowsSeen, lastCursor, false, false, nil
}

func (s *PostgresEventJournalStore) hasEventAfterCursor(ctx context.Context, cutoff time.Time, cursor int64) (bool, error) {
	var exists bool
	if err := s.db.QueryRow(ctx, s.sql.existsAfter, cursor, cutoff).Scan(&exists); err != nil {
		return false, fmt.Errorf("event journal: probe remaining events: %w", err)
	}
	return exists, nil
}

func buildPostgresJournalPageSQL(
	sqlText postgresEventJournalSQL,
	filter client.EventFilter,
	cutoff time.Time,
	batchCursor int64,
	batchSize int,
) (string, []any) {
	query := fmt.Sprintf(
		`SELECT cursor, event_json FROM %s WHERE cursor > $1 AND created_at >= $2`,
		sqlText.journalTable,
	)
	args := make([]any, 0, 5)
	args = append(args, batchCursor, cutoff)
	nextArg := 3
	if filter.Namespace != "" {
		query += fmt.Sprintf(` AND namespace = $%d`, nextArg)
		args = append(args, filter.Namespace)
		nextArg++
	}
	if len(filter.Types) > 0 {
		query += fmt.Sprintf(` AND event_type = ANY($%d)`, nextArg)
		args = append(args, filter.Types)
		nextArg++
	}
	query += fmt.Sprintf(` ORDER BY cursor ASC LIMIT $%d`, nextArg)
	args = append(args, batchSize)
	return query, args
}

func decodePostgresJournalEvent(raw []byte) (client.JournalEvent, error) {
	var ev client.JournalEvent
	if err := json.Unmarshal(raw, &ev); err != nil {
		return client.JournalEvent{}, fmt.Errorf("event journal: decode event: %w", err)
	}
	return ev, nil
}

func scanEventJournalMeta(scanner pgx.Row) (uint64, uint64, error) {
	var earliest, last int64
	if err := scanner.Scan(&earliest, &last); err != nil {
		return 0, 0, err
	}
	if earliest < 0 || last < 0 {
		return 0, 0, errors.New("event journal: negative cursor in metadata")
	}
	return uint64(earliest), uint64(last), nil
}

func rollbackEventJournalPostgresTx(ctx context.Context, tx eventJournalPostgresTx) error {
	rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), eventJournalPostgresRollbackTimeout)
	defer cancel()
	if err := tx.Rollback(rollbackCtx); err != nil {
		return fmt.Errorf("event journal: rollback transaction: %w", err)
	}
	return nil
}

func checkEventJournalContext(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	return ctx.Err()
}

func eventJournalStoreContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

// Subscribe implements EventJournalStore.
func (s *PostgresEventJournalStore) Subscribe() (<-chan struct{}, func()) {
	if s == nil {
		closed := make(chan struct{})
		close(closed)
		return closed, func() {}
	}
	return s.subs.subscribe()
}

// Close implements EventJournalStore. It stops the LISTEN goroutine, closes
// subscribers, and never closes the externally shared pgxpool.Pool.
func (s *PostgresEventJournalStore) Close() error {
	if s == nil {
		return errors.New("event journal store is nil")
	}
	s.closed.Store(true)
	s.subs.close()
	s.closeListener()
	return nil
}

var _ EventJournalStore = (*PostgresEventJournalStore)(nil)
