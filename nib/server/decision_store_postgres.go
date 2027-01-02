package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lonegunmanb/sofa/nib/client"
	"github.com/lonegunmanb/sofa/nib/model"
	"github.com/lonegunmanb/sofa/nib/pgstore"
)

// decisionStoreDB is the narrow PostgreSQL seam used by PostgresDecisionStore.
// *pgxpool.Pool satisfies it in production; unit tests inject an in-memory fake.
type decisionStoreDB interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

type decisionRowScanner interface {
	Scan(dest ...any) error
}

// postgresDecisionPayload stores the non-indexed Decision fields. Metadata and
// Answer are kept as exact raw JSON text strings so encoding/json cannot compact
// whitespace or reorder keys; the column itself is TEXT rather than JSONB.
type postgresDecisionPayload struct {
	Generation                 uint64  `json:"generation,omitempty"`
	Prompt                     string  `json:"prompt,omitempty"`
	Metadata                   *string `json:"metadata,omitempty"`
	Answer                     *string `json:"answer,omitempty"`
	OwnerCorrelationID         string  `json:"owner_correlation_id,omitempty"`
	CreatedAtSubMicrosecondNS  int     `json:"created_at_submicro_ns,omitempty"`
	AnsweredAtSubMicrosecondNS int     `json:"answered_at_submicro_ns,omitempty"`
}

const (
	postgresTimestampNanosecondsPerMicrosecond = 1000
	postgresTimestampMaxSubMicrosecondNS       = postgresTimestampNanosecondsPerMicrosecond - 1
)

// PostgresDecisionStore is a DecisionStore backed by the nib_decisions table.
type PostgresDecisionStore struct {
	db        decisionStoreDB
	upsertSQL string
	getSQL    string
	listSQL   string
	clock     func() time.Time
	mu        sync.RWMutex
	closed    bool
}

// NewPostgresDecisionStore creates a DecisionStore backed by pool and schema.
func NewPostgresDecisionStore(pool *pgxpool.Pool, schema string) (*PostgresDecisionStore, error) {
	return NewPostgresDecisionStoreWithClock(pool, schema, nil)
}

// NewPostgresDecisionStoreWithClock creates a DecisionStore backed by pool and
// schema, using clock to stamp decisions whose CreatedAt is zero.
func NewPostgresDecisionStoreWithClock(pool *pgxpool.Pool, schema string, clock func() time.Time) (*PostgresDecisionStore, error) {
	if pool == nil {
		return nil, errors.New("postgres decision store pool is required")
	}
	return newPostgresDecisionStore(pool, schema, clock)
}

func newPostgresDecisionStore(db decisionStoreDB, schema string, clock func() time.Time) (*PostgresDecisionStore, error) {
	if db == nil {
		return nil, errors.New("postgres decision store database is required")
	}
	table, err := pgstore.QualifyTable(schema, "nib_decisions")
	if err != nil {
		return nil, err
	}
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	return &PostgresDecisionStore{
		db:        db,
		clock:     clock,
		upsertSQL: postgresDecisionUpsertSQL(table),
		getSQL:    postgresDecisionSelectSQL(table) + " WHERE id = $1",
		listSQL:   postgresDecisionSelectSQL(table) + " ORDER BY id ASC",
	}, nil
}

func postgresDecisionSelectSQL(table string) string {
	return fmt.Sprintf(`SELECT id, owner_namespace, owner_kind, owner_id, owner_sub_id, task_id, status, created_at, answered_at, payload_json FROM %s`, table)
}

func postgresDecisionUpsertSQL(table string) string {
	return fmt.Sprintf(`INSERT INTO %s (id, owner_namespace, owner_kind, owner_id, owner_sub_id, task_id, status, created_at, answered_at, payload_json)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
ON CONFLICT (id) DO UPDATE SET
	owner_namespace = EXCLUDED.owner_namespace,
	owner_kind = EXCLUDED.owner_kind,
	owner_id = EXCLUDED.owner_id,
	owner_sub_id = EXCLUDED.owner_sub_id,
	task_id = EXCLUDED.task_id,
	status = EXCLUDED.status,
	created_at = EXCLUDED.created_at,
	answered_at = EXCLUDED.answered_at,
	payload_json = EXCLUDED.payload_json`, table)
}

// List implements DecisionStore.
func (s *PostgresDecisionStore) List(ctx context.Context) ([]client.Decision, error) {
	if s == nil {
		return nil, errors.New("decision store is nil")
	}
	if s.isClosed() {
		return nil, errors.New("postgres decision store is closed")
	}
	if err := checkDecisionStoreContext(ctx); err != nil {
		return nil, err
	}
	rows, err := s.db.Query(decisionStoreContext(ctx), s.listSQL)
	if err != nil {
		return nil, fmt.Errorf("list decisions: %w", err)
	}
	defer rows.Close()
	out := make([]client.Decision, 0)
	for rows.Next() {
		decision, err := scanPostgresDecision(rows)
		if err != nil {
			return nil, fmt.Errorf("scan decision: %w", err)
		}
		out = append(out, cloneDecision(decision))
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate decisions: %w", err)
	}
	sortDecisions(out)
	return out, nil
}

// Get implements DecisionStore.
func (s *PostgresDecisionStore) Get(ctx context.Context, id string) (client.Decision, bool, error) {
	if s == nil {
		return client.Decision{}, false, errors.New("decision store is nil")
	}
	if s.isClosed() {
		return client.Decision{}, false, errors.New("postgres decision store is closed")
	}
	if err := checkDecisionStoreContext(ctx); err != nil {
		return client.Decision{}, false, err
	}
	decision, err := scanPostgresDecision(s.db.QueryRow(decisionStoreContext(ctx), s.getSQL, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return client.Decision{}, false, nil
	}
	if err != nil {
		return client.Decision{}, false, fmt.Errorf("get decision %q: %w", id, err)
	}
	return cloneDecision(decision), true, nil
}

// Save implements DecisionStore and atomically upserts one decision row.
func (s *PostgresDecisionStore) Save(ctx context.Context, decision client.Decision) error {
	if s == nil {
		return errors.New("decision store is nil")
	}
	if s.isClosed() {
		return errors.New("postgres decision store is closed")
	}
	if err := checkDecisionStoreContext(ctx); err != nil {
		return err
	}
	if strings.TrimSpace(decision.ID) == "" {
		return errors.New("decision id is required")
	}
	if decision.CreatedAt.IsZero() {
		decision.CreatedAt = s.clock().UTC()
	} else {
		decision.CreatedAt = decision.CreatedAt.UTC()
	}
	decision = cloneDecision(decision)
	createdAtColumn, createdAtRemainder := splitPostgresTimestamp(decision.CreatedAt)
	var answeredAtArg any
	answeredAtRemainder := 0
	if !decision.AnsweredAt.IsZero() {
		answeredAtColumn, remainder := splitPostgresTimestamp(decision.AnsweredAt.UTC())
		answeredAtArg = &answeredAtColumn
		answeredAtRemainder = remainder
	}
	payloadJSON, err := encodePostgresDecisionPayload(decision, createdAtRemainder, answeredAtRemainder)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(
		decisionStoreContext(ctx),
		s.upsertSQL,
		decision.ID,
		decision.OwnerRef.Namespace,
		decision.OwnerRef.Kind,
		decision.OwnerRef.ID,
		decision.OwnerRef.SubID,
		decision.TaskID,
		decision.Status,
		createdAtColumn,
		answeredAtArg,
		payloadJSON,
	)
	if err != nil {
		return fmt.Errorf("save decision %q: %w", decision.ID, err)
	}
	return nil
}

// Close marks the store closed without closing the externally shared pool. It is idempotent.
func (s *PostgresDecisionStore) Close() error {
	if s == nil {
		return errors.New("decision store is nil")
	}
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	return nil
}

func (s *PostgresDecisionStore) isClosed() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.closed
}

func splitPostgresTimestamp(t time.Time) (time.Time, int) {
	utc := t.UTC()
	remainder := utc.Nanosecond() % postgresTimestampNanosecondsPerMicrosecond
	if remainder == 0 {
		return utc, 0
	}
	return utc.Add(-time.Duration(remainder)), remainder
}

func restorePostgresTimestamp(column time.Time, remainder int) time.Time {
	restored := column.UTC()
	if remainder <= 0 || remainder > postgresTimestampMaxSubMicrosecondNS {
		return restored
	}
	return restored.Add(time.Duration(remainder))
}

func encodePostgresDecisionPayload(decision client.Decision, createdAtRemainder, answeredAtRemainder int) (string, error) {
	payload := postgresDecisionPayload{
		Generation:                 decision.Generation,
		Prompt:                     decision.Prompt,
		OwnerCorrelationID:         decision.OwnerRef.CorrelationID,
		CreatedAtSubMicrosecondNS:  createdAtRemainder,
		AnsweredAtSubMicrosecondNS: answeredAtRemainder,
	}
	var err error
	if payload.Metadata, err = rawJSONText(decision.Metadata); err != nil {
		return "", fmt.Errorf("encode decision metadata: %w", err)
	}
	if payload.Answer, err = rawJSONText(decision.Answer); err != nil {
		return "", fmt.Errorf("encode decision answer: %w", err)
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("encode decision payload: %w", err)
	}
	return string(raw), nil
}

func decodePostgresDecisionPayload(raw string) (postgresDecisionPayload, error) {
	var payload postgresDecisionPayload
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return postgresDecisionPayload{}, fmt.Errorf("decode decision payload: %w", err)
	}
	return payload, nil
}

func rawJSONText(raw json.RawMessage) (*string, error) {
	if raw == nil {
		return nil, nil
	}
	if len(raw) > 0 && (!json.Valid(raw) || !utf8.Valid(raw)) {
		return nil, errors.New("raw json is not valid UTF-8 JSON")
	}
	text := string(raw)
	return &text, nil
}

func rawJSONFromText(text *string) json.RawMessage {
	if text == nil {
		return nil
	}
	return json.RawMessage(*text)
}

func scanPostgresDecision(scanner decisionRowScanner) (client.Decision, error) {
	var id, ownerNamespace, ownerKind, ownerID, ownerSubID, taskID, status, payloadJSON string
	var createdAt time.Time
	var answeredAt *time.Time
	if err := scanner.Scan(&id, &ownerNamespace, &ownerKind, &ownerID, &ownerSubID, &taskID, &status, &createdAt, &answeredAt, &payloadJSON); err != nil {
		return client.Decision{}, err
	}
	payload, err := decodePostgresDecisionPayload(payloadJSON)
	if err != nil {
		return client.Decision{}, fmt.Errorf("decision %q: %w", id, err)
	}
	decision := client.Decision{
		ID: id,
		OwnerRef: model.OwnerRef{
			Namespace:     ownerNamespace,
			Kind:          ownerKind,
			ID:            ownerID,
			SubID:         ownerSubID,
			CorrelationID: payload.OwnerCorrelationID,
		},
		TaskID:     taskID,
		Generation: payload.Generation,
		Status:     status,
		Prompt:     payload.Prompt,
		Metadata:   rawJSONFromText(payload.Metadata),
		Answer:     rawJSONFromText(payload.Answer),
		CreatedAt:  restorePostgresTimestamp(createdAt, payload.CreatedAtSubMicrosecondNS),
	}
	if answeredAt != nil {
		decision.AnsweredAt = restorePostgresTimestamp(*answeredAt, payload.AnsweredAtSubMicrosecondNS)
	}
	return decision, nil
}

func checkDecisionStoreContext(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	return ctx.Err()
}

func decisionStoreContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

var _ DecisionStore = (*PostgresDecisionStore)(nil)
