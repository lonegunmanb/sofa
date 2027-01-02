// Package pgmigrate implements versioned PostgreSQL schema migrations with an
// advisory lock, embedded SQL scripts, checksum verification, and a read-only
// startup verification gate.
package pgmigrate

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lonegunmanb/sofa/nib/pgstore"
)

const (
	StateUninitialized    = "uninitialized"
	StateOutdated         = "outdated"
	StateUpToDate         = "up_to_date"
	StateTooNew           = "too_new"
	StateChecksumMismatch = "checksum_mismatch"
	StateCorrupted        = "corrupted"

	ActionInitialized = "initialized"
	ActionUpgraded    = "upgraded"
	ActionUpToDate    = "up_to_date"
	ActionDryRun      = "dry_run"

	defaultLockTimeout = 30 * time.Second
	lockReleaseTimeout = 5 * time.Second
)

var (
	// ErrSchemaNotInitialized reports that the migration metadata table is
	// missing or has no applied migrations.
	ErrSchemaNotInitialized = errors.New("postgres schema is not initialized")
	// ErrSchemaOutdated reports that applied migrations are older than the
	// migrations embedded in this binary.
	ErrSchemaOutdated = errors.New("postgres schema is outdated")
	// ErrSchemaTooNew reports that the database has migrations newer than this
	// binary supports.
	ErrSchemaTooNew = errors.New("postgres schema is too new")
	// ErrChecksumMismatch reports that an applied migration checksum does not
	// match the embedded script.
	ErrChecksumMismatch = errors.New("postgres schema checksum mismatch")
	// ErrSchemaCorrupted reports that applied migration versions are not
	// strictly consecutive starting at 1.
	ErrSchemaCorrupted = errors.New("postgres schema migration history is corrupted")
)

// SchemaStatus describes the migration state of one PostgreSQL schema.
type SchemaStatus struct {
	Schema            string `json:"schema"`
	Initialized       bool   `json:"initialized"`
	State             string `json:"state"`
	CurrentVersion    int    `json:"current_version"`
	TargetVersion     int    `json:"target_version"`
	PendingVersions   []int  `json:"pending_versions"`
	ChecksumOK        bool   `json:"checksum_ok"`
	MismatchedVersion int    `json:"mismatched_version,omitempty"`
}

// MigrateOptions controls a single migration run.
type MigrateOptions struct {
	CreateSchema bool
	DryRun       bool
	LockTimeout  time.Duration
}

// MigrateResult reports what a migration run did or would do.
type MigrateResult struct {
	Schema          string `json:"schema"`
	Action          string `json:"action"`
	DryRun          bool   `json:"dry_run"`
	PreviousVersion int    `json:"previous_version"`
	CurrentVersion  int    `json:"current_version"`
	TargetVersion   int    `json:"target_version"`
	AppliedVersions []int  `json:"applied_versions"`
	PendingVersions []int  `json:"pending_versions"`
}

// Runner executes migrations for one schema using embedded scripts.
type Runner struct {
	exec       migrationExec
	schema     string
	migrations []Migration
}

type migrationExec interface {
	Acquire(ctx context.Context) (migrationConn, error)
}

type migrationConn interface {
	Exec(ctx context.Context, sql string, args ...any) (int64, error)
	Query(ctx context.Context, sql string, args ...any) ([][]any, error)
	QueryRow(ctx context.Context, sql string, args ...any) ([]any, error)
	Begin(ctx context.Context) (migrationTx, error)
	Close(ctx context.Context) error
	Release()
}

type migrationTx interface {
	Exec(ctx context.Context, sql string, args ...any) (int64, error)
	Commit(ctx context.Context) error
	Rollback(ctx context.Context) error
}

type appliedMigration struct {
	Version  int
	Name     string
	Checksum string
}

// NewRunner loads the embedded migrations and builds a Runner for schema.
func NewRunner(pool *pgxpool.Pool, schema string) (*Runner, error) {
	if pool == nil {
		return nil, errors.New("postgres pool is required")
	}
	migrations, err := loadMigrations()
	if err != nil {
		return nil, err
	}
	return newRunner(&pgxPoolExec{pool: pool}, schema, migrations)
}

func newRunner(executor migrationExec, schema string, migrations []Migration) (*Runner, error) {
	if executor == nil {
		return nil, errors.New("migration executor is required")
	}
	if err := pgstore.ValidateSchemaName(schema); err != nil {
		return nil, err
	}
	copied := make([]Migration, len(migrations))
	copy(copied, migrations)
	for i := range copied {
		if copied[i].ChecksumSHA256 == "" {
			copied[i].ChecksumSHA256 = checksumMigrationSQL(copied[i].SQL)
		}
	}
	if err := validateMigrations(copied); err != nil {
		return nil, err
	}
	return &Runner{exec: executor, schema: schema, migrations: copied}, nil
}

func (r *Runner) targetVersion() int {
	return len(r.migrations)
}

// Status performs read-only inspection of the schema migration state.
func (r *Runner) Status(ctx context.Context) (SchemaStatus, error) {
	conn, err := r.exec.Acquire(ctx)
	if err != nil {
		return SchemaStatus{}, fmt.Errorf("acquire postgres connection: %w", err)
	}
	defer conn.Release()
	return r.inspect(ctx, conn)
}

// VerifySchema is the read-only startup gate. It returns an exact sentinel
// error when the schema is missing, outdated, too new, corrupted, or tampered.
func (r *Runner) VerifySchema(ctx context.Context) error {
	status, err := r.Status(ctx)
	if err != nil {
		return err
	}
	return verifyStatus(status)
}

// VerifySchema opens no pool and performs only read-only queries against pool.
func VerifySchema(ctx context.Context, pool *pgxpool.Pool, schema string) error {
	runner, err := NewRunner(pool, schema)
	if err != nil {
		return err
	}
	return runner.VerifySchema(ctx)
}

func verifyStatus(status SchemaStatus) error {
	switch status.State {
	case StateUpToDate:
		return nil
	case StateUninitialized:
		return ErrSchemaNotInitialized
	case StateOutdated:
		return fmt.Errorf("%w: current version %d, target version %d", ErrSchemaOutdated, status.CurrentVersion, status.TargetVersion)
	case StateTooNew:
		return fmt.Errorf("%w: current version %d, target version %d", ErrSchemaTooNew, status.CurrentVersion, status.TargetVersion)
	case StateChecksumMismatch:
		return fmt.Errorf("%w: version %d", ErrChecksumMismatch, status.MismatchedVersion)
	case StateCorrupted:
		return ErrSchemaCorrupted
	default:
		return fmt.Errorf("unknown postgres schema state %q", status.State)
	}
}

// Migrate initializes or upgrades the schema while holding a session advisory
// lock on a single pooled connection.
func (r *Runner) Migrate(ctx context.Context, opts MigrateOptions) (result MigrateResult, err error) {
	if opts.LockTimeout <= 0 {
		opts.LockTimeout = defaultLockTimeout
	}
	conn, err := r.exec.Acquire(ctx)
	if err != nil {
		return MigrateResult{}, fmt.Errorf("acquire postgres connection: %w", err)
	}
	key := AdvisoryLockKey(r.schema)
	locked := false
	timeoutSet := false
	defer func() {
		cleanupBase := context.WithoutCancel(ctx)
		if cleanupErr := releaseMigrationConn(cleanupBase, conn, key, locked, timeoutSet); cleanupErr != nil {
			err = errors.Join(err, cleanupErr)
		}
	}()
	lockCtx, cancelLock := context.WithTimeout(ctx, opts.LockTimeout)
	defer cancelLock()
	if err := setLockTimeout(lockCtx, conn, opts.LockTimeout); err != nil {
		return MigrateResult{}, err
	}
	timeoutSet = true
	if err := acquireAdvisoryLock(lockCtx, conn, key); err != nil {
		return MigrateResult{}, err
	}
	cancelLock()
	locked = true
	status, err := r.inspect(ctx, conn)
	if err != nil {
		return MigrateResult{}, err
	}
	return r.applyPlan(ctx, conn, status, opts)
}

func (r *Runner) inspect(ctx context.Context, conn migrationConn) (SchemaStatus, error) {
	exists, err := r.metadataTableExists(ctx, conn)
	if err != nil {
		return SchemaStatus{}, err
	}
	if !exists {
		return r.uninitializedStatus(), nil
	}
	rows, err := r.appliedMigrations(ctx, conn)
	if err != nil {
		return SchemaStatus{}, err
	}
	if len(rows) == 0 {
		return r.uninitializedStatus(), nil
	}
	return r.statusFromRows(rows), nil
}

func (r *Runner) metadataTableExists(ctx context.Context, conn migrationConn) (bool, error) {
	values, err := conn.QueryRow(ctx,
		"SELECT to_regclass(format('%I.%I', $1::text, 'nib_schema_migrations'))::text",
		r.schema)
	if err != nil {
		return false, fmt.Errorf("check postgres migration metadata table: %w", err)
	}
	if len(values) == 0 {
		return false, nil
	}
	return values[0] != nil, nil
}

func (r *Runner) appliedMigrations(ctx context.Context, conn migrationConn) ([]appliedMigration, error) {
	table, err := pgstore.QualifyTable(r.schema, "nib_schema_migrations")
	if err != nil {
		return nil, err
	}
	rows, err := conn.Query(ctx,
		fmt.Sprintf("SELECT version, name, checksum_sha256 FROM %s ORDER BY version ASC", table))
	if err != nil {
		return nil, fmt.Errorf("query postgres schema migrations: %w", err)
	}
	out := make([]appliedMigration, 0, len(rows))
	for _, row := range rows {
		applied, err := decodeAppliedMigration(row)
		if err != nil {
			return nil, err
		}
		out = append(out, applied)
	}
	return out, nil
}

func decodeAppliedMigration(row []any) (appliedMigration, error) {
	if len(row) < 3 {
		return appliedMigration{}, errors.New("postgres migration row has fewer than 3 columns")
	}
	version, err := valueAsInt(row[0])
	if err != nil {
		return appliedMigration{}, fmt.Errorf("decode postgres migration version: %w", err)
	}
	name, err := valueAsString(row[1])
	if err != nil {
		return appliedMigration{}, fmt.Errorf("decode postgres migration name: %w", err)
	}
	checksum, err := valueAsString(row[2])
	if err != nil {
		return appliedMigration{}, fmt.Errorf("decode postgres migration checksum: %w", err)
	}
	return appliedMigration{Version: version, Name: name, Checksum: strings.TrimSpace(checksum)}, nil
}

func valueAsInt(value any) (int, error) {
	switch typed := value.(type) {
	case int:
		return typed, nil
	case int8:
		return int(typed), nil
	case int16:
		return int(typed), nil
	case int32:
		return int(typed), nil
	case int64:
		return int(typed), nil
	default:
		return 0, fmt.Errorf("unsupported integer value %T", value)
	}
}

func valueAsString(value any) (string, error) {
	switch typed := value.(type) {
	case string:
		return typed, nil
	case []byte:
		return string(typed), nil
	case fmt.Stringer:
		return typed.String(), nil
	default:
		return "", fmt.Errorf("unsupported string value %T", value)
	}
}

func (r *Runner) uninitializedStatus() SchemaStatus {
	target := r.targetVersion()
	return SchemaStatus{
		Schema:          r.schema,
		Initialized:     false,
		State:           StateUninitialized,
		CurrentVersion:  0,
		TargetVersion:   target,
		PendingVersions: versionRange(1, target),
		ChecksumOK:      false,
	}
}

func (r *Runner) statusFromRows(rows []appliedMigration) SchemaStatus {
	target := r.targetVersion()
	dbVersion := rows[len(rows)-1].Version
	status := SchemaStatus{
		Schema:          r.schema,
		Initialized:     true,
		CurrentVersion:  dbVersion,
		TargetVersion:   target,
		PendingVersions: []int{},
		ChecksumOK:      true,
	}
	if !migrationsConsecutive(rows) {
		status.State = StateCorrupted
		status.ChecksumOK = false
		return status
	}
	if mismatch := r.checksumMismatch(rows); mismatch != 0 {
		status.State = StateChecksumMismatch
		status.ChecksumOK = false
		status.MismatchedVersion = mismatch
		return status
	}
	switch {
	case dbVersion > target:
		status.State = StateTooNew
	case dbVersion < target:
		status.State = StateOutdated
		status.PendingVersions = versionRange(dbVersion+1, target)
	default:
		status.State = StateUpToDate
	}
	return status
}

func migrationsConsecutive(rows []appliedMigration) bool {
	for i, row := range rows {
		if row.Version != i+1 {
			return false
		}
	}
	return len(rows) > 0
}

func (r *Runner) checksumMismatch(rows []appliedMigration) int {
	for _, row := range rows {
		if row.Version < 1 || row.Version > len(r.migrations) {
			continue
		}
		expected := r.migrations[row.Version-1].ChecksumSHA256
		if !strings.EqualFold(row.Checksum, expected) {
			return row.Version
		}
	}
	return 0
}

func versionRange(from, to int) []int {
	if from > to {
		return []int{}
	}
	count := to - from + 1
	if count < 0 {
		return []int{}
	}
	const maxVersionRangeCapacity = 1024
	out := make([]int, 0, min(count, maxVersionRangeCapacity))
	for offset := 0; offset < count; offset++ {
		out = append(out, from+offset)
	}
	return out
}

func (r *Runner) applyPlan(ctx context.Context, conn migrationConn, status SchemaStatus, opts MigrateOptions) (MigrateResult, error) {
	switch status.State {
	case StateChecksumMismatch:
		return MigrateResult{}, fmt.Errorf("%w: version %d", ErrChecksumMismatch, status.MismatchedVersion)
	case StateCorrupted:
		return MigrateResult{}, ErrSchemaCorrupted
	case StateTooNew:
		return MigrateResult{}, fmt.Errorf("%w: current version %d, target version %d", ErrSchemaTooNew, status.CurrentVersion, status.TargetVersion)
	case StateUninitialized:
		return r.applyUninitialized(ctx, conn, opts)
	case StateOutdated:
		return r.applyOutdated(ctx, conn, status, opts)
	case StateUpToDate:
		return r.applyUpToDate(status, opts), nil
	default:
		return MigrateResult{}, fmt.Errorf("unknown postgres schema state %q", status.State)
	}
}

func (r *Runner) applyUninitialized(ctx context.Context, conn migrationConn, opts MigrateOptions) (MigrateResult, error) {
	target := r.targetVersion()
	base := MigrateResult{
		Schema:          r.schema,
		DryRun:          opts.DryRun,
		PreviousVersion: 0,
		CurrentVersion:  0,
		TargetVersion:   target,
		AppliedVersions: []int{},
		PendingVersions: versionRange(1, target),
	}
	if opts.DryRun {
		base.Action = ActionDryRun
		return base, nil
	}
	if opts.CreateSchema && r.schema != "public" {
		if _, err := conn.Exec(ctx, "CREATE SCHEMA IF NOT EXISTS "+pgx.Identifier{r.schema}.Sanitize()); err != nil {
			return MigrateResult{}, fmt.Errorf("create postgres schema %q: %w", r.schema, err)
		}
	}
	for i := range r.migrations {
		if err := applyOneMigration(ctx, conn, r.schema, r.migrations[i], i == 0); err != nil {
			return MigrateResult{}, err
		}
	}
	base.Action = ActionInitialized
	base.CurrentVersion = target
	base.AppliedVersions = versionRange(1, target)
	base.PendingVersions = []int{}
	return base, nil
}

func (r *Runner) applyOutdated(ctx context.Context, conn migrationConn, status SchemaStatus, opts MigrateOptions) (MigrateResult, error) {
	pending := status.PendingVersions
	if len(pending) == 0 {
		pending = versionRange(status.CurrentVersion+1, status.TargetVersion)
	}
	base := MigrateResult{
		Schema:          r.schema,
		DryRun:          opts.DryRun,
		PreviousVersion: status.CurrentVersion,
		CurrentVersion:  status.CurrentVersion,
		TargetVersion:   status.TargetVersion,
		AppliedVersions: []int{},
		PendingVersions: pending,
	}
	if opts.DryRun {
		base.Action = ActionDryRun
		return base, nil
	}
	for _, version := range pending {
		if version < 1 || version > len(r.migrations) {
			return MigrateResult{}, fmt.Errorf("%w: pending version %d is outside the migration set", ErrSchemaCorrupted, version)
		}
		if err := applyOneMigration(ctx, conn, r.schema, r.migrations[version-1], false); err != nil {
			return MigrateResult{}, err
		}
	}
	base.Action = ActionUpgraded
	base.CurrentVersion = status.TargetVersion
	base.AppliedVersions = append([]int{}, pending...)
	base.PendingVersions = []int{}
	return base, nil
}

func (r *Runner) applyUpToDate(status SchemaStatus, opts MigrateOptions) MigrateResult {
	action := ActionUpToDate
	if opts.DryRun {
		action = ActionDryRun
	}
	return MigrateResult{
		Schema:          r.schema,
		Action:          action,
		DryRun:          opts.DryRun,
		PreviousVersion: status.CurrentVersion,
		CurrentVersion:  status.CurrentVersion,
		TargetVersion:   status.TargetVersion,
		AppliedVersions: []int{},
		PendingVersions: []int{},
	}
}

const createMigrationsTableSQL = `CREATE TABLE IF NOT EXISTS nib_schema_migrations (
    version          INTEGER PRIMARY KEY CHECK (version > 0),
    name             TEXT NOT NULL,
    checksum_sha256  CHAR(64) NOT NULL,
    applied_at       TIMESTAMPTZ NOT NULL DEFAULT NOW()
)`

const insertMigrationSQL = "INSERT INTO nib_schema_migrations (version, name, checksum_sha256) VALUES ($1, $2, $3)"

func applyOneMigration(ctx context.Context, conn migrationConn, schema string, migration Migration, createMetadata bool) error {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin postgres migration transaction: %w", err)
	}
	committed := false
	defer func() {
		if committed {
			return
		}
		rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), lockReleaseTimeout)
		defer cancel()
		_ = tx.Rollback(rollbackCtx)
	}()
	if _, err := tx.Exec(ctx, "SET LOCAL search_path TO "+pgx.Identifier{schema}.Sanitize()); err != nil {
		return fmt.Errorf("set postgres search_path for migration %d: %w", migration.Version, err)
	}
	if createMetadata {
		if _, err := tx.Exec(ctx, createMigrationsTableSQL); err != nil {
			return fmt.Errorf("create postgres migration metadata table: %w", err)
		}
	}
	if strings.TrimSpace(migration.SQL) != "" {
		if _, err := tx.Exec(ctx, migration.SQL); err != nil {
			return fmt.Errorf("apply postgres migration %d (%s): %w", migration.Version, migration.Name, err)
		}
	}
	if _, err := tx.Exec(ctx, insertMigrationSQL, migration.Version, migration.Name, migration.ChecksumSHA256); err != nil {
		return fmt.Errorf("record postgres migration %d: %w", migration.Version, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit postgres migration %d: %w", migration.Version, err)
	}
	committed = true
	return nil
}

type pgxPoolExec struct {
	pool *pgxpool.Pool
}

func (e *pgxPoolExec) Acquire(ctx context.Context) (migrationConn, error) {
	conn, err := e.pool.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	return &pgxPoolConn{conn: conn}, nil
}

type pgxPoolConn struct {
	conn *pgxpool.Conn
}

func (c *pgxPoolConn) Exec(ctx context.Context, sql string, args ...any) (int64, error) {
	tag, err := c.conn.Exec(ctx, sql, args...)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

func (c *pgxPoolConn) Query(ctx context.Context, sql string, args ...any) ([][]any, error) {
	rows, err := c.conn.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([][]any, 0)
	for rows.Next() {
		values, err := rows.Values()
		if err != nil {
			return nil, err
		}
		out = append(out, values)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *pgxPoolConn) QueryRow(ctx context.Context, sql string, args ...any) ([]any, error) {
	rows, err := c.conn.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return nil, pgx.ErrNoRows
	}
	return rows.Values()
}

func (c *pgxPoolConn) Begin(ctx context.Context) (migrationTx, error) {
	tx, err := c.conn.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return &pgxTx{tx: tx}, nil
}

func (c *pgxPoolConn) Close(ctx context.Context) error {
	return c.conn.Conn().Close(ctx)
}

func (c *pgxPoolConn) Release() {
	c.conn.Release()
}

type pgxTx struct {
	tx pgx.Tx
}

func (t *pgxTx) Exec(ctx context.Context, sql string, args ...any) (int64, error) {
	tag, err := t.tx.Exec(ctx, sql, args...)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

func (t *pgxTx) Commit(ctx context.Context) error {
	return t.tx.Commit(ctx)
}

func (t *pgxTx) Rollback(ctx context.Context) error {
	return t.tx.Rollback(ctx)
}
