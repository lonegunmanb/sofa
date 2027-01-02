package pgmigrate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"slices"
	"strings"
	"testing"
	"time"
)

const testSchema = "nib_app"

func syntheticMigrations() []Migration {
	return []Migration{
		{Version: 1, Name: "initial_schema", SQL: "CREATE TABLE nib_decisions (id TEXT PRIMARY KEY);"},
		{Version: 2, Name: "add_extra", SQL: "ALTER TABLE nib_decisions ADD COLUMN extra TEXT;"},
	}
}

func syntheticApplied(t *testing.T, migrations []Migration) []appliedMigration {
	t.Helper()
	out := make([]appliedMigration, 0, len(migrations))
	for _, migration := range migrations {
		checksum := migration.ChecksumSHA256
		if checksum == "" {
			checksum = checksumMigrationSQL(migration.SQL)
		}
		out = append(out, appliedMigration{Version: migration.Version, Name: migration.Name, Checksum: checksum})
	}
	return out
}

type recordedExec struct {
	sql  string
	args []any
}

type fakeExec struct {
	conn         *fakeConn
	acquireErr   error
	acquireCalls int
}

func (e *fakeExec) Acquire(context.Context) (migrationConn, error) {
	e.acquireCalls++
	if e.acquireErr != nil {
		return nil, e.acquireErr
	}
	return e.conn, nil
}

type fakeConn struct {
	tableExists bool
	rows        []appliedMigration
	rawRows     [][]any

	execs []recordedExec
	txs   []*fakeTx

	lockTimeout    string
	lockKey        int64
	lockHeld       bool
	unlockResult   bool
	released       int
	closed         int
	createSchema   bool
	resetCalled    bool
	unlockCalled   bool
	createSchemaOp string

	setConfigErr    error
	lockErr         error
	unlockErr       error
	unlockNoRows    bool
	unlockNonBool   bool
	resetErr        error
	createSchemaErr error
	queryRowErr     error
	queryErr        error
	beginErr        error
	commitErr       error
	closeErr        error
	failSQL         string
	cancelOnLock    context.CancelFunc
	rejectCancelCtx bool
	queryRowEmpty   bool
	lockHasDeadline bool
}

func newFakeConn() *fakeConn {
	return &fakeConn{unlockResult: true}
}

func (c *fakeConn) Exec(ctx context.Context, sql string, args ...any) (int64, error) {
	c.execs = append(c.execs, recordedExec{sql: sql, args: append([]any(nil), args...)})
	switch {
	case strings.HasPrefix(sql, "SELECT set_config('lock_timeout'"):
		if c.setConfigErr != nil {
			return 0, c.setConfigErr
		}
		if len(args) > 0 {
			c.lockTimeout, _ = args[0].(string)
		}
		return 1, nil
	case strings.HasPrefix(sql, "SELECT pg_advisory_lock"):
		if _, ok := ctx.Deadline(); ok {
			c.lockHasDeadline = true
		}
		if c.cancelOnLock != nil {
			c.cancelOnLock()
		}
		if c.lockErr != nil {
			return 0, c.lockErr
		}
		if len(args) > 0 {
			c.lockKey, _ = args[0].(int64)
		}
		c.lockHeld = true
		return 1, nil
	case sql == "RESET lock_timeout":
		if c.rejectCancelCtx && ctx.Err() != nil {
			return 0, errors.New("cleanup ctx canceled")
		}
		c.resetCalled = true
		if c.resetErr != nil {
			return 0, c.resetErr
		}
		c.lockTimeout = ""
		return 1, nil
	case strings.HasPrefix(sql, "CREATE SCHEMA IF NOT EXISTS"):
		if c.createSchemaErr != nil {
			return 0, c.createSchemaErr
		}
		c.createSchema = true
		c.createSchemaOp = sql
		return 1, nil
	}
	if c.failSQL != "" && strings.Contains(sql, c.failSQL) {
		return 0, errors.New("injected exec failure")
	}
	return 1, nil
}

func (c *fakeConn) Query(_ context.Context, sql string, _ ...any) ([][]any, error) {
	if c.queryErr != nil {
		return nil, c.queryErr
	}
	if !strings.HasPrefix(sql, "SELECT version, name, checksum_sha256 FROM") {
		return nil, fmt.Errorf("unexpected query: %s", sql)
	}
	if c.rawRows != nil {
		return c.rawRows, nil
	}
	out := make([][]any, 0, len(c.rows))
	for _, row := range c.rows {
		out = append(out, []any{int64(row.Version), row.Name, row.Checksum})
	}
	return out, nil
}

func (c *fakeConn) QueryRow(ctx context.Context, sql string, _ ...any) ([]any, error) {
	switch {
	case strings.Contains(sql, "to_regclass"):
		if c.queryRowErr != nil {
			return nil, c.queryRowErr
		}
		if c.queryRowEmpty {
			return nil, nil
		}
		if !c.tableExists {
			return []any{nil}, nil
		}
		return []any{"nib_schema_migrations"}, nil
	case strings.Contains(sql, "pg_advisory_unlock"):
		c.unlockCalled = true
		if c.rejectCancelCtx && ctx.Err() != nil {
			return nil, errors.New("cleanup ctx canceled")
		}
		if c.unlockErr != nil {
			return nil, c.unlockErr
		}
		if c.unlockNoRows {
			return nil, nil
		}
		if c.unlockNonBool {
			return []any{"true"}, nil
		}
		if c.unlockResult {
			c.lockHeld = false
		}
		return []any{c.unlockResult}, nil
	default:
		return nil, fmt.Errorf("unexpected query row: %s", sql)
	}
}

func (c *fakeConn) Begin(context.Context) (migrationTx, error) {
	if c.beginErr != nil {
		return nil, c.beginErr
	}
	tx := &fakeTx{conn: c, commitErr: c.commitErr}
	c.txs = append(c.txs, tx)
	return tx, nil
}

func (c *fakeConn) Close(context.Context) error {
	c.closed++
	return c.closeErr
}

func (c *fakeConn) Release() {
	c.released++
}

type fakeTx struct {
	conn           *fakeConn
	commitErr      error
	execs          []recordedExec
	inserts        []appliedMigration
	createMetadata bool
	committed      bool
	rolledBack     bool
}

func (t *fakeTx) Exec(_ context.Context, sql string, args ...any) (int64, error) {
	t.execs = append(t.execs, recordedExec{sql: sql, args: append([]any(nil), args...)})
	switch {
	case strings.HasPrefix(sql, "SET LOCAL search_path TO "):
		return 1, nil
	case strings.HasPrefix(sql, "CREATE TABLE IF NOT EXISTS nib_schema_migrations"):
		if t.conn.failSQL != "" && strings.Contains(sql, t.conn.failSQL) {
			return 0, errors.New("injected exec failure")
		}
		t.createMetadata = true
		return 1, nil
	case strings.HasPrefix(sql, "INSERT INTO nib_schema_migrations"):
		if len(args) != 3 {
			return 0, fmt.Errorf("unexpected insert arg count %d", len(args))
		}
		version, ok := args[0].(int)
		if !ok {
			return 0, fmt.Errorf("unexpected version arg type %T", args[0])
		}
		name, _ := args[1].(string)
		checksum, _ := args[2].(string)
		t.inserts = append(t.inserts, appliedMigration{Version: version, Name: name, Checksum: checksum})
		return 1, nil
	}
	if t.conn.failSQL != "" && strings.Contains(sql, t.conn.failSQL) {
		return 0, errors.New("injected exec failure")
	}
	return 1, nil
}

func (t *fakeTx) Commit(context.Context) error {
	if t.commitErr != nil {
		return t.commitErr
	}
	t.committed = true
	if t.createMetadata {
		t.conn.tableExists = true
	}
	t.conn.rows = append(t.conn.rows, t.inserts...)
	return nil
}

func (t *fakeTx) Rollback(context.Context) error {
	t.rolledBack = true
	return nil
}

func newTestRunner(t *testing.T, conn *fakeConn) (*Runner, *fakeExec) {
	t.Helper()
	return newTestRunnerWith(t, conn, testSchema, syntheticMigrations())
}

func newTestRunnerWith(t *testing.T, conn *fakeConn, schema string, migrations []Migration) (*Runner, *fakeExec) {
	t.Helper()
	exec := &fakeExec{conn: conn}
	runner, err := newRunner(exec, schema, migrations)
	if err != nil {
		t.Fatalf("newRunner() error = %v", err)
	}
	return runner, exec
}

func assertInts(t *testing.T, label string, got, want []int) {
	t.Helper()
	if got == nil {
		t.Fatalf("%s is nil, want non-nil %v", label, want)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("%s = %v, want %v", label, got, want)
	}
}

func findExec(t *testing.T, execs []recordedExec, prefix string) recordedExec {
	t.Helper()
	for _, exec := range execs {
		if strings.HasPrefix(exec.sql, prefix) {
			return exec
		}
	}
	t.Fatalf("exec with prefix %q not found in %#v", prefix, execs)
	return recordedExec{}
}

func assertNoWrites(t *testing.T, conn *fakeConn) {
	t.Helper()
	if len(conn.txs) != 0 {
		t.Fatalf("unexpected transactions: %d", len(conn.txs))
	}
	for _, exec := range conn.execs {
		upper := strings.ToUpper(exec.sql)
		if strings.HasPrefix(upper, "CREATE ") || strings.HasPrefix(upper, "INSERT ") || strings.HasPrefix(upper, "ALTER ") {
			t.Fatalf("unexpected write exec in dry run: %s", exec.sql)
		}
	}
}

func fnv64a(s string) uint64 {
	hasher := fnv.New64a()
	_, _ = hasher.Write([]byte(s))
	return hasher.Sum64()
}

func TestLoadEmbeddedMigrations(t *testing.T) {
	t.Parallel()
	migrations, err := loadMigrations()
	if err != nil {
		t.Fatalf("loadMigrations() error = %v", err)
	}
	if len(migrations) != 1 {
		t.Fatalf("len(migrations) = %d, want 1", len(migrations))
	}
	migration := migrations[0]
	if migration.Version != 1 || migration.Name != "initial_schema" {
		t.Fatalf("unexpected migration identity: %+v", migration)
	}
	if len(migration.ChecksumSHA256) != 64 {
		t.Fatalf("checksum length = %d, want 64", len(migration.ChecksumSHA256))
	}
	if migration.ChecksumSHA256 != checksumMigrationSQL(migration.SQL) {
		t.Fatal("embedded migration checksum does not match its SQL")
	}
	rawSum := sha256.Sum256([]byte(migration.SQL))
	if migration.ChecksumSHA256 != hex.EncodeToString(rawSum[:]) {
		t.Fatal("checksum is not the SHA-256 hex digest of the normalized SQL")
	}
	if strings.HasPrefix(migration.SQL, "\uFEFF") || strings.Contains(migration.SQL, "\r\n") {
		t.Fatal("embedded migration SQL must be BOM-free with LF endings")
	}
	upper := strings.ToUpper(migration.SQL)
	for _, forbidden := range []string{"BEGIN", "COMMIT", "CONCURRENTLY"} {
		if strings.Contains(upper, forbidden) {
			t.Fatalf("embedded migration SQL contains forbidden token %q", forbidden)
		}
	}
	if strings.Contains(migration.SQL, "public.") {
		t.Fatal("embedded migration SQL must not carry a schema prefix")
	}
	for _, want := range []string{
		"CREATE TABLE nib_decisions",
		"payload_json TEXT NOT NULL",
		"CREATE TABLE nib_artifact_pins",
		"task_id TEXT NOT NULL DEFAULT ''",
		"CREATE TABLE nib_artifact_pin_keys",
		"idx_nib_artifact_pin_keys_blob_key",
		"CREATE TABLE nib_runs",
		"record_json JSONB NOT NULL",
		"idx_nib_runs_namespace_updated_at",
		"CREATE TABLE nib_executor_schemas",
		"idx_nib_executor_schemas_updated_at",
		"CREATE TABLE nib_event_journal_meta",
		"INSERT INTO nib_event_journal_meta",
		"VALUES (1, 0, 0)",
		"ON CONFLICT DO NOTHING",
		"CREATE TABLE nib_event_journal",
		"event_type TEXT NOT NULL",
		"idx_nib_event_journal_event_id",
		"WHERE event_id <> ''",
		"idx_nib_event_journal_namespace_cursor",
		"idx_nib_event_journal_created_at",
	} {
		if !strings.Contains(migration.SQL, want) {
			t.Errorf("embedded migration SQL missing %q", want)
		}
	}
}

func TestNormalizeMigrationSQLAndChecksum(t *testing.T) {
	t.Parallel()
	plain := "CREATE TABLE t (id TEXT);\nSELECT 1;\n"
	bomCRLF := "\uFEFFCREATE TABLE t (id TEXT);\r\nSELECT 1;\r\n"
	if got := normalizeMigrationSQL(bomCRLF); got != plain {
		t.Fatalf("normalizeMigrationSQL() = %q, want %q", got, plain)
	}
	if checksumMigrationSQL(bomCRLF) != checksumMigrationSQL(plain) {
		t.Fatal("checksum must ignore UTF-8 BOM and CRLF line endings")
	}
	changed := "CREATE TABLE t (id TEXT);\nSELECT 2;\n"
	if checksumMigrationSQL(changed) == checksumMigrationSQL(plain) {
		t.Fatal("checksum changed SQL produced identical digest")
	}
}

func TestValidateMigrations(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		migrations []Migration
		wantErr    bool
	}{
		{name: "empty", migrations: nil, wantErr: true},
		{name: "consecutive", migrations: []Migration{{Version: 1}, {Version: 2}, {Version: 3}}},
		{name: "starts at two", migrations: []Migration{{Version: 2}}, wantErr: true},
		{name: "gap", migrations: []Migration{{Version: 1}, {Version: 3}}, wantErr: true},
		{name: "duplicate", migrations: []Migration{{Version: 1}, {Version: 1}}, wantErr: true},
		{name: "zero", migrations: []Migration{{Version: 0}}, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := validateMigrations(tc.migrations)
			if tc.wantErr && err == nil {
				t.Fatal("validateMigrations() = nil, want error")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("validateMigrations() error = %v", err)
			}
		})
	}
}

func TestLoadMigrationFileErrors(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"bad.sql", "0000_zero.sql", "0001_missing.sql", "abc_name.sql"} {
		if _, err := loadMigrationFile(name); err == nil {
			t.Fatalf("loadMigrationFile(%q) = nil error, want error", name)
		}
	}
}

func TestAdvisoryLockKey(t *testing.T) {
	t.Parallel()
	if got, want := AdvisoryLockKey("public"), int64(fnv64a("public")); got != want {
		t.Fatalf("AdvisoryLockKey(public) = %d, want %d", got, want)
	}
	first := AdvisoryLockKey("public")
	second := AdvisoryLockKey("public")
	if first != second {
		t.Fatal("AdvisoryLockKey is not deterministic")
	}
	if AdvisoryLockKey("public") == AdvisoryLockKey(testSchema) {
		t.Fatal("AdvisoryLockKey collided for distinct schemas")
	}
}

func TestNewRunnerValidation(t *testing.T) {
	t.Parallel()
	if _, err := newRunner(nil, testSchema, syntheticMigrations()); err == nil {
		t.Fatal("newRunner(nil executor) = nil error, want error")
	}
	exec := &fakeExec{conn: newFakeConn()}
	if _, err := newRunner(exec, "Bad-Schema", syntheticMigrations()); err == nil {
		t.Fatal("newRunner(invalid schema) = nil error, want error")
	}
	if _, err := newRunner(exec, testSchema, []Migration{{Version: 2}}); err == nil {
		t.Fatal("newRunner(non-consecutive migrations) = nil error, want error")
	}
	if _, err := NewRunner(nil, testSchema); err == nil {
		t.Fatal("NewRunner(nil pool) = nil error, want error")
	}
	input := []Migration{{Version: 1, Name: "v1", SQL: "SELECT 1;"}}
	runner, err := newRunner(exec, testSchema, input)
	if err != nil {
		t.Fatalf("newRunner() error = %v", err)
	}
	if runner.migrations[0].ChecksumSHA256 != checksumMigrationSQL("SELECT 1;") {
		t.Fatalf("checksum not derived: %q", runner.migrations[0].ChecksumSHA256)
	}
	if input[0].ChecksumSHA256 != "" {
		t.Fatal("newRunner mutated caller-provided migrations slice")
	}
}

func TestStatusStates(t *testing.T) {
	t.Parallel()
	migrations := syntheticMigrations()
	checksummed, err := newRunner(&fakeExec{conn: newFakeConn()}, testSchema, migrations)
	if err != nil {
		t.Fatalf("newRunner() error = %v", err)
	}
	all := syntheticApplied(t, checksummed.migrations)
	badV1 := []appliedMigration{{Version: 1, Name: "initial_schema", Checksum: "deadbeef"}}
	badV2 := []appliedMigration{all[0], {Version: 2, Name: "add_extra", Checksum: "deadbeef"}}
	tooNew := append(append([]appliedMigration{}, all...), appliedMigration{Version: 3, Name: "future", Checksum: "future"})

	cases := []struct {
		name        string
		tableExists bool
		rows        []appliedMigration
		want        SchemaStatus
	}{
		{
			name:        "uninitialized missing table",
			tableExists: false,
			want: SchemaStatus{
				Schema: testSchema, Initialized: false, State: StateUninitialized,
				CurrentVersion: 0, TargetVersion: 2, PendingVersions: []int{1, 2}, ChecksumOK: false,
			},
		},
		{
			name:        "uninitialized empty table",
			tableExists: true,
			want: SchemaStatus{
				Schema: testSchema, Initialized: false, State: StateUninitialized,
				CurrentVersion: 0, TargetVersion: 2, PendingVersions: []int{1, 2}, ChecksumOK: false,
			},
		},
		{
			name:        "up to date",
			tableExists: true,
			rows:        all,
			want: SchemaStatus{
				Schema: testSchema, Initialized: true, State: StateUpToDate,
				CurrentVersion: 2, TargetVersion: 2, PendingVersions: []int{}, ChecksumOK: true,
			},
		},
		{
			name:        "outdated",
			tableExists: true,
			rows:        all[:1],
			want: SchemaStatus{
				Schema: testSchema, Initialized: true, State: StateOutdated,
				CurrentVersion: 1, TargetVersion: 2, PendingVersions: []int{2}, ChecksumOK: true,
			},
		},
		{
			name:        "too new",
			tableExists: true,
			rows:        tooNew,
			want: SchemaStatus{
				Schema: testSchema, Initialized: true, State: StateTooNew,
				CurrentVersion: 3, TargetVersion: 2, PendingVersions: []int{}, ChecksumOK: true,
			},
		},
		{
			name:        "checksum mismatch first",
			tableExists: true,
			rows:        badV1,
			want: SchemaStatus{
				Schema: testSchema, Initialized: true, State: StateChecksumMismatch,
				CurrentVersion: 1, TargetVersion: 2, PendingVersions: []int{}, ChecksumOK: false,
				MismatchedVersion: 1,
			},
		},
		{
			name:        "checksum mismatch second",
			tableExists: true,
			rows:        badV2,
			want: SchemaStatus{
				Schema: testSchema, Initialized: true, State: StateChecksumMismatch,
				CurrentVersion: 2, TargetVersion: 2, PendingVersions: []int{}, ChecksumOK: false,
				MismatchedVersion: 2,
			},
		},
		{
			name:        "corrupted gap",
			tableExists: true,
			rows:        []appliedMigration{all[0], {Version: 3, Name: "future", Checksum: "future"}},
			want: SchemaStatus{
				Schema: testSchema, Initialized: true, State: StateCorrupted,
				CurrentVersion: 3, TargetVersion: 2, PendingVersions: []int{}, ChecksumOK: false,
			},
		},
		{
			name:        "corrupted missing v1",
			tableExists: true,
			rows:        []appliedMigration{{Version: 2, Name: "add_extra", Checksum: all[1].Checksum}},
			want: SchemaStatus{
				Schema: testSchema, Initialized: true, State: StateCorrupted,
				CurrentVersion: 2, TargetVersion: 2, PendingVersions: []int{}, ChecksumOK: false,
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			conn := newFakeConn()
			conn.tableExists = tc.tableExists
			conn.rows = tc.rows
			runner, exec := newTestRunner(t, conn)
			got, err := runner.Status(context.Background())
			if err != nil {
				t.Fatalf("Status() error = %v", err)
			}
			if exec.acquireCalls != 1 {
				t.Fatalf("acquireCalls = %d, want 1", exec.acquireCalls)
			}
			if conn.released != 1 || conn.closed != 0 {
				t.Fatalf("released=%d closed=%d, want 1/0", conn.released, conn.closed)
			}
			if conn.unlockCalled || len(conn.txs) != 0 {
				t.Fatal("Status must be a read-only unlock-free inspection")
			}
			if got.Schema != tc.want.Schema ||
				got.Initialized != tc.want.Initialized ||
				got.State != tc.want.State ||
				got.CurrentVersion != tc.want.CurrentVersion ||
				got.TargetVersion != tc.want.TargetVersion ||
				got.ChecksumOK != tc.want.ChecksumOK ||
				got.MismatchedVersion != tc.want.MismatchedVersion {
				t.Fatalf("Status() = %+v, want %+v", got, tc.want)
			}
			assertInts(t, "PendingVersions", got.PendingVersions, tc.want.PendingVersions)
		})
	}
}

func TestStatusErrors(t *testing.T) {
	t.Parallel()
	t.Run("acquire error", func(t *testing.T) {
		t.Parallel()
		runner, exec := newTestRunner(t, newFakeConn())
		exec.acquireErr = errors.New("pool exhausted")
		if _, err := runner.Status(context.Background()); err == nil || !strings.Contains(err.Error(), "acquire postgres connection") {
			t.Fatalf("Status() error = %v, want acquire error", err)
		}
	})
	t.Run("to_regclass error", func(t *testing.T) {
		t.Parallel()
		conn := newFakeConn()
		conn.queryRowErr = errors.New("to_regclass boom")
		runner, _ := newTestRunner(t, conn)
		if _, err := runner.Status(context.Background()); err == nil {
			t.Fatal("Status() = nil error, want query row error")
		}
	})
	t.Run("migration query error", func(t *testing.T) {
		t.Parallel()
		conn := newFakeConn()
		conn.tableExists = true
		conn.queryErr = errors.New("select boom")
		runner, _ := newTestRunner(t, conn)
		if _, err := runner.Status(context.Background()); err == nil {
			t.Fatal("Status() = nil error, want query error")
		}
	})
	t.Run("short row", func(t *testing.T) {
		t.Parallel()
		conn := newFakeConn()
		conn.tableExists = true
		conn.rawRows = [][]any{{int64(1), "name"}}
		runner, _ := newTestRunner(t, conn)
		if _, err := runner.Status(context.Background()); err == nil {
			t.Fatal("Status() = nil error, want decode error")
		}
	})
	t.Run("unsupported version type", func(t *testing.T) {
		t.Parallel()
		conn := newFakeConn()
		conn.tableExists = true
		conn.rawRows = [][]any{{"not-an-int", "name", "sum"}}
		runner, _ := newTestRunner(t, conn)
		if _, err := runner.Status(context.Background()); err == nil {
			t.Fatal("Status() = nil error, want decode error")
		}
	})
	t.Run("unsupported name type", func(t *testing.T) {
		t.Parallel()
		conn := newFakeConn()
		conn.tableExists = true
		conn.rawRows = [][]any{{int64(1), 42, "sum"}}
		runner, _ := newTestRunner(t, conn)
		if _, err := runner.Status(context.Background()); err == nil {
			t.Fatal("Status() = nil error, want decode error")
		}
	})
}

func TestValueDecoders(t *testing.T) {
	t.Parallel()
	for _, value := range []any{int(1), int8(1), int16(1), int32(1), int64(1)} {
		got, err := valueAsInt(value)
		if err != nil || got != 1 {
			t.Fatalf("valueAsInt(%T) = (%d, %v), want (1, nil)", value, got, err)
		}
	}
	if _, err := valueAsInt("1"); err == nil {
		t.Fatal("valueAsInt(string) = nil error, want error")
	}
	for _, value := range []any{"name", []byte("name"), stringerValue("name")} {
		got, err := valueAsString(value)
		if err != nil || got != "name" {
			t.Fatalf("valueAsString(%T) = (%q, %v), want (name, nil)", value, got, err)
		}
	}
	if _, err := valueAsString(42); err == nil {
		t.Fatal("valueAsString(int) = nil error, want error")
	}
}

type stringerValue string

func (s stringerValue) String() string { return string(s) }

func TestVerifySchemaSentinelErrors(t *testing.T) {
	t.Parallel()
	migrations := syntheticMigrations()
	runnerFor := func(t *testing.T) *Runner {
		runner, err := newRunner(&fakeExec{conn: newFakeConn()}, testSchema, migrations)
		if err != nil {
			t.Fatalf("newRunner() error = %v", err)
		}
		return runner
	}
	all := syntheticApplied(t, runnerFor(t).migrations)
	cases := []struct {
		name        string
		tableExists bool
		rows        []appliedMigration
		wantErr     error
	}{
		{name: "up to date", tableExists: true, rows: all, wantErr: nil},
		{name: "uninitialized", tableExists: false, wantErr: ErrSchemaNotInitialized},
		{name: "outdated", tableExists: true, rows: all[:1], wantErr: ErrSchemaOutdated},
		{name: "too new", tableExists: true, rows: append(append([]appliedMigration{}, all...), appliedMigration{Version: 3, Name: "future", Checksum: "future"}), wantErr: ErrSchemaTooNew},
		{name: "checksum mismatch", tableExists: true, rows: []appliedMigration{{Version: 1, Name: "initial_schema", Checksum: "deadbeef"}}, wantErr: ErrChecksumMismatch},
		{name: "corrupted", tableExists: true, rows: []appliedMigration{all[0], {Version: 3, Name: "future", Checksum: "future"}}, wantErr: ErrSchemaCorrupted},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			conn := newFakeConn()
			conn.tableExists = tc.tableExists
			conn.rows = tc.rows
			runner, _ := newTestRunner(t, conn)
			err := runner.VerifySchema(context.Background())
			if tc.wantErr == nil {
				if err != nil {
					t.Fatalf("VerifySchema() error = %v, want nil", err)
				}
			} else if !errors.Is(err, tc.wantErr) {
				t.Fatalf("VerifySchema() error = %v, want %v", err, tc.wantErr)
			}
			assertNoWrites(t, conn)
			if conn.createSchema || conn.unlockCalled {
				t.Fatal("VerifySchema must not create schemas or take advisory locks")
			}
			if conn.released != 1 {
				t.Fatalf("released = %d, want 1", conn.released)
			}
		})
	}
	if err := verifyStatus(SchemaStatus{State: "bogus"}); err == nil {
		t.Fatal("verifyStatus(unknown) = nil error, want error")
	}
	if err := VerifySchema(context.Background(), nil, testSchema); err == nil {
		t.Fatal("VerifySchema(nil pool) = nil error, want error")
	}
}

func TestMigrateUninitializedFreshSchema(t *testing.T) {
	t.Parallel()
	conn := newFakeConn()
	runner, exec := newTestRunner(t, conn)
	result, err := runner.Migrate(context.Background(), MigrateOptions{
		CreateSchema: true,
		LockTimeout:  5 * time.Second,
	})
	if err != nil {
		t.Fatalf("Migrate() error = %v", err)
	}
	if result.Schema != testSchema || result.Action != ActionInitialized || result.DryRun ||
		result.PreviousVersion != 0 || result.CurrentVersion != 2 || result.TargetVersion != 2 {
		t.Fatalf("Migrate() result = %+v", result)
	}
	assertInts(t, "AppliedVersions", result.AppliedVersions, []int{1, 2})
	assertInts(t, "PendingVersions", result.PendingVersions, []int{})
	if exec.acquireCalls != 1 {
		t.Fatalf("acquireCalls = %d, want 1 (single connection critical section)", exec.acquireCalls)
	}
	if !conn.createSchema || conn.createSchemaOp != `CREATE SCHEMA IF NOT EXISTS "nib_app"` {
		t.Fatalf("create schema op = %q (called=%v)", conn.createSchemaOp, conn.createSchema)
	}
	lockTimeout := findExec(t, conn.execs, "SELECT set_config('lock_timeout'")
	if len(lockTimeout.args) != 1 || lockTimeout.args[0] != "5000" {
		t.Fatalf("lock_timeout arg = %#v, want 5000", lockTimeout.args)
	}
	lockExec := findExec(t, conn.execs, "SELECT pg_advisory_lock")
	if len(lockExec.args) != 1 || lockExec.args[0] != AdvisoryLockKey(testSchema) {
		t.Fatalf("advisory lock args = %#v, want key %d", lockExec.args, AdvisoryLockKey(testSchema))
	}
	if !conn.lockHasDeadline {
		t.Fatal("advisory lock acquisition must carry the LockTimeout context deadline")
	}
	lockIndex, createIndex := -1, -1
	for i, recorded := range conn.execs {
		switch {
		case strings.HasPrefix(recorded.sql, "SELECT pg_advisory_lock"):
			lockIndex = i
		case strings.HasPrefix(recorded.sql, "CREATE SCHEMA IF NOT EXISTS"):
			createIndex = i
		}
	}
	if lockIndex < 0 || createIndex < 0 || createIndex < lockIndex {
		t.Fatalf("expected create schema after advisory lock, lock=%d create=%d", lockIndex, createIndex)
	}
	if len(conn.txs) != 2 {
		t.Fatalf("len(txs) = %d, want 2", len(conn.txs))
	}
	first, second := conn.txs[0], conn.txs[1]
	if !first.committed || first.rolledBack || !first.createMetadata {
		t.Fatalf("v1 tx state = %+v", first)
	}
	if len(first.inserts) != 1 || first.inserts[0].Version != 1 {
		t.Fatalf("v1 tx inserts = %+v", first.inserts)
	}
	findExec(t, first.execs, `SET LOCAL search_path TO "nib_app"`)
	findExec(t, first.execs, "CREATE TABLE IF NOT EXISTS nib_schema_migrations")
	findExec(t, first.execs, "CREATE TABLE nib_decisions")
	if !second.committed || second.rolledBack || second.createMetadata {
		t.Fatalf("v2 tx state = %+v", second)
	}
	if len(second.inserts) != 1 || second.inserts[0].Version != 2 {
		t.Fatalf("v2 tx inserts = %+v", second.inserts)
	}
	findExec(t, second.execs, "ALTER TABLE nib_decisions")
	if len(conn.rows) != 2 || conn.rows[0].Version != 1 || conn.rows[1].Version != 2 {
		t.Fatalf("applied rows = %+v", conn.rows)
	}
	if conn.lockHeld || conn.released != 1 || conn.closed != 0 {
		t.Fatalf("lockHeld=%v released=%d closed=%d, want false/1/0", conn.lockHeld, conn.released, conn.closed)
	}
	if !conn.resetCalled || conn.lockTimeout != "" {
		t.Fatalf("resetCalled=%v lockTimeout=%q, want true and empty", conn.resetCalled, conn.lockTimeout)
	}
	status, err := runner.Status(context.Background())
	if err != nil {
		t.Fatalf("Status() after migrate error = %v", err)
	}
	if status.State != StateUpToDate || status.CurrentVersion != 2 {
		t.Fatalf("Status() after migrate = %+v, want up_to_date v2", status)
	}
}

func TestMigrateUninitializedEmptyMetadataTable(t *testing.T) {
	t.Parallel()
	conn := newFakeConn()
	conn.tableExists = true
	conn.rows = nil
	runner, _ := newTestRunner(t, conn)
	result, err := runner.Migrate(context.Background(), MigrateOptions{})
	if err != nil {
		t.Fatalf("Migrate() error = %v", err)
	}
	if result.Action != ActionInitialized || result.CurrentVersion != 2 {
		t.Fatalf("Migrate() result = %+v", result)
	}
	if len(conn.txs) != 2 || !conn.txs[0].createMetadata {
		t.Fatalf("expected metadata creation in v1 tx, txs=%d", len(conn.txs))
	}
	if len(conn.rows) != 2 {
		t.Fatalf("applied rows = %+v", conn.rows)
	}
}

func TestMigrateCreateSchemaGuards(t *testing.T) {
	t.Parallel()
	t.Run("public schema never created", func(t *testing.T) {
		t.Parallel()
		conn := newFakeConn()
		runner, _ := newTestRunnerWith(t, conn, "public", syntheticMigrations())
		if _, err := runner.Migrate(context.Background(), MigrateOptions{CreateSchema: true}); err != nil {
			t.Fatalf("Migrate() error = %v", err)
		}
		if conn.createSchema {
			t.Fatal("CREATE SCHEMA executed for public schema")
		}
		findExec(t, conn.txs[0].execs, `SET LOCAL search_path TO "public"`)
	})
	t.Run("flag disabled skips create schema", func(t *testing.T) {
		t.Parallel()
		conn := newFakeConn()
		runner, _ := newTestRunner(t, conn)
		if _, err := runner.Migrate(context.Background(), MigrateOptions{CreateSchema: false}); err != nil {
			t.Fatalf("Migrate() error = %v", err)
		}
		if conn.createSchema {
			t.Fatal("CREATE SCHEMA executed with CreateSchema=false")
		}
	})
}

func TestMigrateUninitializedV1FailureRollsBack(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		failSQL string
	}{
		{name: "v1 sql failure", failSQL: "CREATE TABLE nib_decisions"},
		{name: "metadata table failure", failSQL: "CREATE TABLE IF NOT EXISTS nib_schema_migrations"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			conn := newFakeConn()
			conn.failSQL = tc.failSQL
			runner, _ := newTestRunner(t, conn)
			_, err := runner.Migrate(context.Background(), MigrateOptions{CreateSchema: true})
			if err == nil {
				t.Fatal("Migrate() = nil error, want failure")
			}
			if len(conn.txs) != 1 {
				t.Fatalf("len(txs) = %d, want 1", len(conn.txs))
			}
			if !conn.txs[0].rolledBack || conn.txs[0].committed {
				t.Fatalf("v1 tx state = %+v, want rolled back", conn.txs[0])
			}
			if conn.tableExists || len(conn.rows) != 0 {
				t.Fatalf("partial initialization leaked: tableExists=%v rows=%+v", conn.tableExists, conn.rows)
			}
			if conn.lockHeld || conn.released != 1 || conn.closed != 0 || !conn.resetCalled {
				t.Fatalf("cleanup state lockHeld=%v released=%d closed=%d reset=%v", conn.lockHeld, conn.released, conn.closed, conn.resetCalled)
			}
		})
	}
}

func TestMigratePartialUpgradeThenResume(t *testing.T) {
	t.Parallel()
	conn := newFakeConn()
	conn.failSQL = "ALTER TABLE"
	runner, _ := newTestRunner(t, conn)
	if _, err := runner.Migrate(context.Background(), MigrateOptions{}); err == nil {
		t.Fatal("Migrate() = nil error, want v2 failure")
	}
	if len(conn.txs) != 2 || !conn.txs[0].committed || !conn.txs[1].rolledBack {
		t.Fatalf("tx states = %+v", conn.txs)
	}
	if len(conn.rows) != 1 || conn.rows[0].Version != 1 {
		t.Fatalf("rows after partial failure = %+v, want only v1", conn.rows)
	}
	conn.failSQL = ""
	result, err := runner.Migrate(context.Background(), MigrateOptions{})
	if err != nil {
		t.Fatalf("resume Migrate() error = %v", err)
	}
	if result.Action != ActionUpgraded || result.PreviousVersion != 1 || result.CurrentVersion != 2 {
		t.Fatalf("resume result = %+v", result)
	}
	assertInts(t, "AppliedVersions", result.AppliedVersions, []int{2})
	assertInts(t, "PendingVersions", result.PendingVersions, []int{})
}

func TestMigrateOutdatedUpgrade(t *testing.T) {
	t.Parallel()
	runner, _ := newTestRunner(t, newFakeConn())
	applied := syntheticApplied(t, runner.migrations)
	conn := newFakeConn()
	conn.tableExists = true
	conn.rows = applied[:1]
	runner, exec := newTestRunner(t, conn)
	result, err := runner.Migrate(context.Background(), MigrateOptions{})
	if err != nil {
		t.Fatalf("Migrate() error = %v", err)
	}
	if result.Action != ActionUpgraded || result.PreviousVersion != 1 || result.CurrentVersion != 2 || result.TargetVersion != 2 {
		t.Fatalf("Migrate() result = %+v", result)
	}
	assertInts(t, "AppliedVersions", result.AppliedVersions, []int{2})
	assertInts(t, "PendingVersions", result.PendingVersions, []int{})
	if exec.acquireCalls != 1 {
		t.Fatalf("acquireCalls = %d, want 1", exec.acquireCalls)
	}
	if len(conn.txs) != 1 {
		t.Fatalf("len(txs) = %d, want 1", len(conn.txs))
	}
	tx := conn.txs[0]
	if tx.createMetadata || !tx.committed || len(tx.inserts) != 1 || tx.inserts[0].Version != 2 {
		t.Fatalf("upgrade tx = %+v", tx)
	}
	for _, recorded := range tx.execs {
		if strings.Contains(recorded.sql, "CREATE TABLE nib_decisions") {
			t.Fatal("v1 SQL was re-executed during upgrade")
		}
	}
	if len(conn.rows) != 2 || conn.rows[1].Version != 2 {
		t.Fatalf("rows = %+v, want v1 and v2", conn.rows)
	}
}

func TestMigrateUpToDateIsIdempotent(t *testing.T) {
	t.Parallel()
	seed, err := newRunner(&fakeExec{conn: newFakeConn()}, testSchema, syntheticMigrations())
	if err != nil {
		t.Fatalf("newRunner() error = %v", err)
	}
	conn := newFakeConn()
	conn.tableExists = true
	conn.rows = syntheticApplied(t, seed.migrations)
	runner, _ := newTestRunner(t, conn)
	for i := 0; i < 2; i++ {
		result, err := runner.Migrate(context.Background(), MigrateOptions{})
		if err != nil {
			t.Fatalf("Migrate() call %d error = %v", i, err)
		}
		if result.Action != ActionUpToDate || result.PreviousVersion != 2 || result.CurrentVersion != 2 {
			t.Fatalf("Migrate() call %d result = %+v", i, result)
		}
		assertInts(t, "AppliedVersions", result.AppliedVersions, []int{})
		assertInts(t, "PendingVersions", result.PendingVersions, []int{})
		assertNoWrites(t, conn)
	}
	if conn.lockHeld || conn.released != 2 || conn.closed != 0 {
		t.Fatalf("lockHeld=%v released=%d closed=%d", conn.lockHeld, conn.released, conn.closed)
	}
}

func TestMigrateDryRunNoWrites(t *testing.T) {
	t.Parallel()
	seed, err := newRunner(&fakeExec{conn: newFakeConn()}, testSchema, syntheticMigrations())
	if err != nil {
		t.Fatalf("newRunner() error = %v", err)
	}
	applied := syntheticApplied(t, seed.migrations)
	cases := []struct {
		name       string
		rows       []appliedMigration
		hasTable   bool
		wantResult MigrateResult
	}{
		{
			name:     "uninitialized",
			hasTable: false,
			wantResult: MigrateResult{
				Schema: testSchema, Action: ActionDryRun, DryRun: true,
				PreviousVersion: 0, CurrentVersion: 0, TargetVersion: 2,
				AppliedVersions: []int{}, PendingVersions: []int{1, 2},
			},
		},
		{
			name:     "outdated",
			hasTable: true,
			rows:     applied[:1],
			wantResult: MigrateResult{
				Schema: testSchema, Action: ActionDryRun, DryRun: true,
				PreviousVersion: 1, CurrentVersion: 1, TargetVersion: 2,
				AppliedVersions: []int{}, PendingVersions: []int{2},
			},
		},
		{
			name:     "up to date",
			hasTable: true,
			rows:     applied,
			wantResult: MigrateResult{
				Schema: testSchema, Action: ActionDryRun, DryRun: true,
				PreviousVersion: 2, CurrentVersion: 2, TargetVersion: 2,
				AppliedVersions: []int{}, PendingVersions: []int{},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			conn := newFakeConn()
			conn.tableExists = tc.hasTable
			conn.rows = tc.rows
			runner, _ := newTestRunner(t, conn)
			result, err := runner.Migrate(context.Background(), MigrateOptions{CreateSchema: true, DryRun: true})
			if err != nil {
				t.Fatalf("Migrate(DryRun) error = %v", err)
			}
			if result.Schema != tc.wantResult.Schema ||
				result.Action != tc.wantResult.Action ||
				result.DryRun != tc.wantResult.DryRun ||
				result.PreviousVersion != tc.wantResult.PreviousVersion ||
				result.CurrentVersion != tc.wantResult.CurrentVersion ||
				result.TargetVersion != tc.wantResult.TargetVersion {
				t.Fatalf("Migrate(DryRun) = %+v, want %+v", result, tc.wantResult)
			}
			assertInts(t, "AppliedVersions", result.AppliedVersions, tc.wantResult.AppliedVersions)
			assertInts(t, "PendingVersions", result.PendingVersions, tc.wantResult.PendingVersions)
			assertNoWrites(t, conn)
			if conn.createSchema {
				t.Fatal("DryRun executed CREATE SCHEMA")
			}
			if conn.lockHeld || conn.released != 1 || conn.closed != 0 || !conn.resetCalled {
				t.Fatalf("lock cleanup state lockHeld=%v released=%d closed=%d reset=%v", conn.lockHeld, conn.released, conn.closed, conn.resetCalled)
			}
		})
	}
}

func TestMigrateFailClosedStates(t *testing.T) {
	t.Parallel()
	seed, err := newRunner(&fakeExec{conn: newFakeConn()}, testSchema, syntheticMigrations())
	if err != nil {
		t.Fatalf("newRunner() error = %v", err)
	}
	applied := syntheticApplied(t, seed.migrations)
	cases := []struct {
		name    string
		rows    []appliedMigration
		wantErr error
	}{
		{name: "checksum mismatch", rows: []appliedMigration{{Version: 1, Name: "initial_schema", Checksum: "deadbeef"}}, wantErr: ErrChecksumMismatch},
		{name: "corrupted gap", rows: []appliedMigration{applied[0], {Version: 3, Name: "future", Checksum: "future"}}, wantErr: ErrSchemaCorrupted},
		{name: "too new", rows: append(append([]appliedMigration{}, applied...), appliedMigration{Version: 3, Name: "future", Checksum: "future"}), wantErr: ErrSchemaTooNew},
	}
	for _, tc := range cases {
		for _, dryRun := range []bool{false, true} {
			name := tc.name
			if dryRun {
				name += " dry run"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				conn := newFakeConn()
				conn.tableExists = true
				conn.rows = tc.rows
				runner, _ := newTestRunner(t, conn)
				_, err := runner.Migrate(context.Background(), MigrateOptions{CreateSchema: true, DryRun: dryRun})
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("Migrate() error = %v, want %v", err, tc.wantErr)
				}
				assertNoWrites(t, conn)
				if conn.createSchema {
					t.Fatal("CREATE SCHEMA executed for fail-closed state")
				}
				if conn.lockHeld || conn.released != 1 || !conn.resetCalled {
					t.Fatalf("cleanup state lockHeld=%v released=%d reset=%v", conn.lockHeld, conn.released, conn.resetCalled)
				}
			})
		}
	}
}

func TestMigrateTooNewAgainstSingleMigrationBinary(t *testing.T) {
	t.Parallel()
	conn := newFakeConn()
	conn.tableExists = true
	full, err := newRunner(&fakeExec{conn: newFakeConn()}, testSchema, syntheticMigrations())
	if err != nil {
		t.Fatalf("newRunner() error = %v", err)
	}
	conn.rows = syntheticApplied(t, full.migrations)
	runner, _ := newTestRunnerWith(t, conn, testSchema, syntheticMigrations()[:1])
	_, err = runner.Migrate(context.Background(), MigrateOptions{})
	if !errors.Is(err, ErrSchemaTooNew) {
		t.Fatalf("Migrate() error = %v, want ErrSchemaTooNew", err)
	}
	assertNoWrites(t, conn)
}

func TestMigrateLockAndCleanupLifecycle(t *testing.T) {
	t.Parallel()
	upToDate := func(t *testing.T) (*fakeConn, *Runner) {
		t.Helper()
		seed, err := newRunner(&fakeExec{conn: newFakeConn()}, testSchema, syntheticMigrations())
		if err != nil {
			t.Fatalf("newRunner() error = %v", err)
		}
		conn := newFakeConn()
		conn.tableExists = true
		conn.rows = syntheticApplied(t, seed.migrations)
		runner, _ := newTestRunner(t, conn)
		return conn, runner
	}
	t.Run("default lock timeout", func(t *testing.T) {
		t.Parallel()
		conn, runner := upToDate(t)
		if _, err := runner.Migrate(context.Background(), MigrateOptions{}); err != nil {
			t.Fatalf("Migrate() error = %v", err)
		}
		if conn.lockTimeout != "" {
			t.Fatalf("lock_timeout not reset: %q", conn.lockTimeout)
		}
		setConfig := findExec(t, conn.execs, "SELECT set_config('lock_timeout'")
		if len(setConfig.args) != 1 || setConfig.args[0] != "30000" {
			t.Fatalf("default lock_timeout = %#v, want 30000", setConfig.args)
		}
	})
	t.Run("acquire failure resets and releases", func(t *testing.T) {
		t.Parallel()
		conn, runner := upToDate(t)
		conn.lockErr = errors.New("lock boom")
		if _, err := runner.Migrate(context.Background(), MigrateOptions{}); err == nil {
			t.Fatal("Migrate() = nil error, want acquire failure")
		}
		if !conn.resetCalled || conn.unlockCalled || conn.released != 1 || conn.closed != 0 {
			t.Fatalf("cleanup reset=%v unlock=%v released=%d closed=%d", conn.resetCalled, conn.unlockCalled, conn.released, conn.closed)
		}
	})
	t.Run("set_config failure releases without reset", func(t *testing.T) {
		t.Parallel()
		conn, runner := upToDate(t)
		conn.setConfigErr = errors.New("config boom")
		if _, err := runner.Migrate(context.Background(), MigrateOptions{}); err == nil {
			t.Fatal("Migrate() = nil error, want set_config failure")
		}
		if conn.resetCalled || conn.unlockCalled || conn.released != 1 || conn.closed != 0 {
			t.Fatalf("cleanup reset=%v unlock=%v released=%d closed=%d", conn.resetCalled, conn.unlockCalled, conn.released, conn.closed)
		}
	})
	t.Run("unlock false destroys connection", func(t *testing.T) {
		t.Parallel()
		conn, runner := upToDate(t)
		conn.unlockResult = false
		_, err := runner.Migrate(context.Background(), MigrateOptions{})
		if err == nil || !strings.Contains(err.Error(), "lock was not held") {
			t.Fatalf("Migrate() error = %v, want unlock failure", err)
		}
		if conn.closed != 1 || conn.released != 1 || conn.resetCalled {
			t.Fatalf("closed=%d released=%d reset=%v, want 1/1/false", conn.closed, conn.released, conn.resetCalled)
		}
	})
	t.Run("unlock error destroys connection", func(t *testing.T) {
		t.Parallel()
		conn, runner := upToDate(t)
		conn.unlockErr = errors.New("unlock boom")
		if _, err := runner.Migrate(context.Background(), MigrateOptions{}); err == nil {
			t.Fatal("Migrate() = nil error, want unlock error")
		}
		if conn.closed != 1 || conn.released != 1 {
			t.Fatalf("closed=%d released=%d, want 1/1", conn.closed, conn.released)
		}
	})
	t.Run("unlock no rows destroys connection", func(t *testing.T) {
		t.Parallel()
		conn, runner := upToDate(t)
		conn.unlockNoRows = true
		if _, err := runner.Migrate(context.Background(), MigrateOptions{}); err == nil {
			t.Fatal("Migrate() = nil error, want unlock error")
		}
		if conn.closed != 1 || conn.released != 1 {
			t.Fatalf("closed=%d released=%d, want 1/1", conn.closed, conn.released)
		}
	})
	t.Run("unlock non-bool destroys connection", func(t *testing.T) {
		t.Parallel()
		conn, runner := upToDate(t)
		conn.unlockNonBool = true
		if _, err := runner.Migrate(context.Background(), MigrateOptions{}); err == nil {
			t.Fatal("Migrate() = nil error, want unlock error")
		}
		if conn.closed != 1 || conn.released != 1 {
			t.Fatalf("closed=%d released=%d, want 1/1", conn.closed, conn.released)
		}
	})
	t.Run("reset failure destroys connection", func(t *testing.T) {
		t.Parallel()
		conn, runner := upToDate(t)
		conn.resetErr = errors.New("reset boom")
		if _, err := runner.Migrate(context.Background(), MigrateOptions{}); err == nil {
			t.Fatal("Migrate() = nil error, want reset error")
		}
		if conn.closed != 1 || conn.released != 1 {
			t.Fatalf("closed=%d released=%d, want 1/1", conn.closed, conn.released)
		}
	})
	t.Run("close error joined", func(t *testing.T) {
		t.Parallel()
		conn, runner := upToDate(t)
		conn.unlockResult = false
		conn.closeErr = errors.New("close boom")
		_, err := runner.Migrate(context.Background(), MigrateOptions{})
		if err == nil || !strings.Contains(err.Error(), "close boom") || !strings.Contains(err.Error(), "lock was not held") {
			t.Fatalf("Migrate() error = %v, want joined unlock and close errors", err)
		}
		if conn.closed != 1 || conn.released != 1 {
			t.Fatalf("closed=%d released=%d, want 1/1", conn.closed, conn.released)
		}
	})
}

func TestMigrateWriteErrors(t *testing.T) {
	t.Parallel()
	t.Run("acquire error", func(t *testing.T) {
		t.Parallel()
		runner, exec := newTestRunner(t, newFakeConn())
		exec.acquireErr = errors.New("pool closed")
		if _, err := runner.Migrate(context.Background(), MigrateOptions{}); err == nil || !strings.Contains(err.Error(), "acquire postgres connection") {
			t.Fatalf("Migrate() error = %v, want acquire error", err)
		}
	})
	t.Run("create schema error", func(t *testing.T) {
		t.Parallel()
		conn := newFakeConn()
		conn.createSchemaErr = errors.New("permission denied")
		runner, _ := newTestRunner(t, conn)
		if _, err := runner.Migrate(context.Background(), MigrateOptions{CreateSchema: true}); err == nil || !strings.Contains(err.Error(), "create postgres schema") {
			t.Fatalf("Migrate() error = %v, want create schema error", err)
		}
		if len(conn.txs) != 0 || conn.lockHeld || conn.released != 1 || !conn.resetCalled {
			t.Fatalf("txs=%d lockHeld=%v released=%d reset=%v", len(conn.txs), conn.lockHeld, conn.released, conn.resetCalled)
		}
	})
	t.Run("begin error", func(t *testing.T) {
		t.Parallel()
		seed, err := newRunner(&fakeExec{conn: newFakeConn()}, testSchema, syntheticMigrations())
		if err != nil {
			t.Fatalf("newRunner() error = %v", err)
		}
		conn := newFakeConn()
		conn.tableExists = true
		conn.rows = syntheticApplied(t, seed.migrations)[:1]
		conn.beginErr = errors.New("begin boom")
		runner, _ := newTestRunner(t, conn)
		if _, err := runner.Migrate(context.Background(), MigrateOptions{}); err == nil || !strings.Contains(err.Error(), "begin postgres migration transaction") {
			t.Fatalf("Migrate() error = %v, want begin error", err)
		}
		if len(conn.txs) != 0 || conn.lockHeld || conn.released != 1 || !conn.resetCalled {
			t.Fatalf("txs=%d lockHeld=%v released=%d reset=%v", len(conn.txs), conn.lockHeld, conn.released, conn.resetCalled)
		}
	})
	t.Run("commit error rolls back", func(t *testing.T) {
		t.Parallel()
		seed, err := newRunner(&fakeExec{conn: newFakeConn()}, testSchema, syntheticMigrations())
		if err != nil {
			t.Fatalf("newRunner() error = %v", err)
		}
		conn := newFakeConn()
		conn.tableExists = true
		conn.rows = syntheticApplied(t, seed.migrations)[:1]
		conn.commitErr = errors.New("commit boom")
		runner, _ := newTestRunner(t, conn)
		if _, err := runner.Migrate(context.Background(), MigrateOptions{}); err == nil || !strings.Contains(err.Error(), "commit postgres migration") {
			t.Fatalf("Migrate() error = %v, want commit error", err)
		}
		if len(conn.txs) != 1 || !conn.txs[0].rolledBack || conn.txs[0].committed {
			t.Fatalf("tx state = %+v, want rolled back", conn.txs[0])
		}
		if len(conn.rows) != 1 {
			t.Fatalf("rows = %+v, want unchanged v1", conn.rows)
		}
	})
}

func TestLockHelpers(t *testing.T) {
	t.Parallel()
	conn := newFakeConn()
	if err := setLockTimeout(context.Background(), conn, 0); err != nil {
		t.Fatalf("setLockTimeout() error = %v", err)
	}
	if conn.lockTimeout != "1" {
		t.Fatalf("zero lock timeout = %q, want 1ms floor", conn.lockTimeout)
	}
	if err := acquireAdvisoryLock(context.Background(), conn, 42); err != nil {
		t.Fatalf("acquireAdvisoryLock() error = %v", err)
	}
	if conn.lockKey != 42 || !conn.lockHeld {
		t.Fatalf("lock key=%d held=%v", conn.lockKey, conn.lockHeld)
	}
	if err := releaseMigrationConn(context.Background(), conn, 42, true, true); err != nil {
		t.Fatalf("releaseMigrationConn() error = %v", err)
	}
	if conn.lockHeld || conn.resetCalled != true || conn.released != 1 || conn.closed != 0 {
		t.Fatalf("after release lockHeld=%v reset=%v released=%d closed=%d", conn.lockHeld, conn.resetCalled, conn.released, conn.closed)
	}
	noOp := newFakeConn()
	if err := releaseMigrationConn(context.Background(), noOp, 42, false, false); err != nil {
		t.Fatalf("releaseMigrationConn(no lock) error = %v", err)
	}
	if noOp.unlockCalled || noOp.resetCalled || noOp.released != 1 {
		t.Fatalf("no-lock release unlock=%v reset=%v released=%d", noOp.unlockCalled, noOp.resetCalled, noOp.released)
	}
}

func TestUninitializedStatusNonNilSlicesAndJSONContract(t *testing.T) {
	t.Parallel()
	status := SchemaStatus{
		Schema:            testSchema,
		Initialized:       false,
		State:             StateUninitialized,
		CurrentVersion:    0,
		TargetVersion:     1,
		PendingVersions:   []int{1},
		ChecksumOK:        false,
		MismatchedVersion: 0,
	}
	raw, err := json.Marshal(status)
	if err != nil {
		t.Fatalf("json.Marshal(status) error = %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("json.Unmarshal(status) error = %v", err)
	}
	for _, key := range []string{"schema", "initialized", "state", "current_version", "target_version", "pending_versions", "checksum_ok"} {
		if _, ok := decoded[key]; !ok {
			t.Fatalf("SchemaStatus JSON missing key %q: %s", key, raw)
		}
	}
	if _, ok := decoded["mismatched_version"]; ok {
		t.Fatalf("SchemaStatus JSON must omit zero mismatched_version: %s", raw)
	}
	result := MigrateResult{
		Schema:          testSchema,
		Action:          ActionUpToDate,
		DryRun:          false,
		PreviousVersion: 1,
		CurrentVersion:  1,
		TargetVersion:   1,
		AppliedVersions: []int{},
		PendingVersions: []int{},
	}
	raw, err = json.Marshal(result)
	if err != nil {
		t.Fatalf("json.Marshal(result) error = %v", err)
	}
	text := string(raw)
	for _, key := range []string{
		`"schema"`, `"action"`, `"dry_run"`, `"previous_version"`, `"current_version"`,
		`"target_version"`, `"applied_versions":[]`, `"pending_versions":[]`,
	} {
		if !strings.Contains(text, key) {
			t.Fatalf("MigrateResult JSON missing %s: %s", key, text)
		}
	}
}

func TestMetadataTableEmptyQueryRowIsUninitialized(t *testing.T) {
	t.Parallel()
	conn := newFakeConn()
	conn.queryRowEmpty = true
	runner, _ := newTestRunner(t, conn)
	status, err := runner.Status(context.Background())
	if err != nil {
		t.Fatalf("Status() error = %v", err)
	}
	if status.State != StateUninitialized || status.Initialized {
		t.Fatalf("Status() = %+v, want uninitialized", status)
	}
}

func TestApplyPlanAndOutdatedEdgeCases(t *testing.T) {
	t.Parallel()
	t.Run("unknown state", func(t *testing.T) {
		t.Parallel()
		conn := newFakeConn()
		runner, _ := newTestRunner(t, conn)
		if _, err := runner.applyPlan(context.Background(), conn, SchemaStatus{State: "mystery"}, MigrateOptions{}); err == nil {
			t.Fatal("applyPlan(unknown) = nil error, want error")
		}
	})
	t.Run("outdated pending fallback", func(t *testing.T) {
		t.Parallel()
		conn := newFakeConn()
		runner, _ := newTestRunner(t, conn)
		status := SchemaStatus{
			Schema:          testSchema,
			Initialized:     true,
			State:           StateOutdated,
			CurrentVersion:  1,
			TargetVersion:   2,
			PendingVersions: nil,
			ChecksumOK:      true,
		}
		result, err := runner.applyPlan(context.Background(), conn, status, MigrateOptions{})
		if err != nil {
			t.Fatalf("applyPlan(outdated fallback) error = %v", err)
		}
		if result.Action != ActionUpgraded {
			t.Fatalf("applyPlan(outdated fallback) = %+v", result)
		}
		assertInts(t, "AppliedVersions", result.AppliedVersions, []int{2})
	})
	t.Run("outdated invalid pending version", func(t *testing.T) {
		t.Parallel()
		conn := newFakeConn()
		runner, _ := newTestRunner(t, conn)
		status := SchemaStatus{
			Schema:          testSchema,
			Initialized:     true,
			State:           StateOutdated,
			CurrentVersion:  1,
			TargetVersion:   2,
			PendingVersions: []int{9},
			ChecksumOK:      true,
		}
		if _, err := runner.applyPlan(context.Background(), conn, status, MigrateOptions{}); !errors.Is(err, ErrSchemaCorrupted) {
			t.Fatalf("applyPlan(invalid pending) error = %v, want ErrSchemaCorrupted", err)
		}
		if len(conn.txs) != 0 {
			t.Fatalf("txs = %d, want 0", len(conn.txs))
		}
	})
}

func TestVersionRangeBounds(t *testing.T) {
	t.Parallel()
	assertInts(t, "versionRange(3,1)", versionRange(3, 1), []int{})
	assertInts(t, "versionRange(1,3)", versionRange(1, 3), []int{1, 2, 3})
	large := versionRange(1, 2000)
	if len(large) != 2000 || large[0] != 1 || large[1999] != 2000 {
		t.Fatalf("versionRange(1,2000) len=%d first=%d last=%d", len(large), large[0], large[len(large)-1])
	}
}

func TestMigrateCleanupIgnoresCanceledContext(t *testing.T) {
	t.Parallel()
	conn := newFakeConn()
	conn.tableExists = true
	seed, err := newRunner(&fakeExec{conn: newFakeConn()}, testSchema, syntheticMigrations())
	if err != nil {
		t.Fatalf("newRunner() error = %v", err)
	}
	conn.rows = syntheticApplied(t, seed.migrations)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	conn.cancelOnLock = cancel
	conn.lockErr = context.Canceled
	conn.rejectCancelCtx = true
	runner, _ := newTestRunner(t, conn)
	_, err = runner.Migrate(ctx, MigrateOptions{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Migrate() error = %v, want context.Canceled", err)
	}
	if strings.Contains(err.Error(), "cleanup ctx canceled") {
		t.Fatalf("cleanup reused the canceled context: %v", err)
	}
	if !conn.resetCalled || conn.released != 1 || conn.closed != 0 {
		t.Fatalf("reset=%v released=%d closed=%d, want true/1/0", conn.resetCalled, conn.released, conn.closed)
	}
}
