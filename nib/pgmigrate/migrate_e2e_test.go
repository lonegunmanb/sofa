//go:build postgres_e2e

package pgmigrate_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lonegunmanb/sofa/nib/pgmigrate"
	"github.com/lonegunmanb/sofa/nib/pgstore"
)

const (
	migrationE2EDSNEnv           = "NIB_TEST_POSTGRES_DSN"
	migrationE2ERequireEnv       = "NIB_REQUIRE_POSTGRES_E2E"
	migrationE2ESchemaPrefix     = "nib_e2e_"
	migrationE2ECleanupTimeout   = 15 * time.Second
	migrationE2ELockTimeout      = 30 * time.Second
	migrationE2ELockWaitTimeout  = 10 * time.Second
	migrationE2EConnectTimeout   = 10 * time.Second
	migrationE2EExpectedVersion  = 1
	migrationE2EPoolDSNHelperEnv = "NIB_MIGRATION_E2E_POOL_DSN_HELPER"
	migrationE2EMalformedURIDSN  = "postgres://postgres:qc-round2-synth-secret@127.0.0.1:notaport/test?sslmode=disable"

	migrationE2EMalformedDSN = "host=127.0.0.1 user=postgres dbname=test password='firstword nib-fixture-test-secret"
)

type migrationE2EEnv struct {
	dsn    string
	schema string
	admin  *pgx.Conn
	pool   *pgxpool.Pool
}

func requireMigrationPostgresDSN(t *testing.T) string {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv(migrationE2EDSNEnv))
	if dsn == "" {
		if os.Getenv(migrationE2ERequireEnv) == "1" {
			t.Fatalf("%s is required when %s=1", migrationE2EDSNEnv, migrationE2ERequireEnv)
		}
		t.Skipf("%s is not set; skipping PostgreSQL migration Tier 2 E2E", migrationE2EDSNEnv)
	}
	return dsn
}

func uniqueMigrationE2ESchema(t *testing.T) string {
	t.Helper()
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		t.Fatalf("generate random schema suffix: %v", err)
	}
	schema := migrationE2ESchemaPrefix + hex.EncodeToString(raw[:])
	if err := pgstore.ValidateSchemaName(schema); err != nil {
		t.Fatalf("generated invalid schema %q: %v", schema, err)
	}
	return schema
}

func newMigrationE2EEnv(t *testing.T, maxConns int32) *migrationE2EEnv {
	t.Helper()
	dsn := requireMigrationPostgresDSN(t)
	schema := uniqueMigrationE2ESchema(t)
	env, err := startMigrationE2EEnv(t, dsn, schema, maxConns)
	if err != nil {
		t.Fatalf("%v", err)
	}
	return env
}

func startMigrationE2EEnv(t *testing.T, dsn, schema string, maxConns int32) (*migrationE2EEnv, error) {
	t.Helper()
	ctx := t.Context()
	pool, err := pgstore.OpenPool(ctx, pgstore.Config{
		DSN:            dsn,
		Schema:         schema,
		MaxConns:       maxConns,
		MinConns:       1,
		ConnectTimeout: migrationE2EConnectTimeout,
	})
	if err != nil {
		return nil, fmt.Errorf("open postgres pool for schema %s: %s", schema, redactMigrationDSNError(err, dsn))
	}
	adminCfg := pool.Config().ConnConfig.Copy()
	adminCfg.RuntimeParams = maps.Clone(adminCfg.RuntimeParams)
	delete(adminCfg.RuntimeParams, "search_path")
	admin, err := pgx.ConnectConfig(ctx, adminCfg)
	if err != nil {
		pool.Close()
		return nil, fmt.Errorf("connect admin postgres for schema %s: %s", schema, redactMigrationDSNError(err, dsn, adminCfg.Password))
	}
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), migrationE2ECleanupTimeout)
		defer cancel()
		if _, dropErr := admin.Exec(cleanupCtx, "DROP SCHEMA IF EXISTS "+pgx.Identifier{schema}.Sanitize()+" CASCADE"); dropErr != nil {
			t.Errorf("drop temporary schema %s: %v", schema, dropErr)
		}
		if closeErr := admin.Close(cleanupCtx); closeErr != nil {
			t.Errorf("close admin postgres connection for schema %s: %v", schema, closeErr)
		}
	})
	t.Cleanup(pool.Close)
	return &migrationE2EEnv{dsn: dsn, schema: schema, admin: admin, pool: pool}, nil
}

func redactMigrationDSNError(err error, dsn string, extraSecrets ...string) string {
	msg := err.Error()
	if dsn != "" {
		msg = strings.ReplaceAll(msg, dsn, pgstore.RedactDSN(dsn))
		for _, secret := range fixtureDSNSecrets(dsn) {
			msg = scrubFixtureSecret(msg, secret)
		}
	}
	for _, secret := range extraSecrets {
		msg = scrubFixtureSecret(msg, secret)
	}
	return msg
}

func scrubFixtureSecret(msg, secret string) string {
	if secret == "" {
		return msg
	}
	msg = strings.ReplaceAll(msg, secret, "REDACTED")
	if encoded := url.QueryEscape(secret); encoded != secret {
		msg = strings.ReplaceAll(msg, encoded, "REDACTED")
	}
	if encoded := strings.TrimPrefix(url.UserPassword("", secret).String(), ":"); encoded != secret {
		msg = strings.ReplaceAll(msg, encoded, "REDACTED")
	}
	return msg
}

func fixtureDSNSecrets(dsn string) []string {
	var secrets []string
	add := func(value string) {
		if value == "" {
			return
		}
		secrets = append(secrets, value)
		if strings.ContainsAny(value, " \t") {
			for _, field := range strings.Fields(value) {
				if field != "" {
					secrets = append(secrets, field)
				}
			}
		}
	}
	if strings.Contains(dsn, "://") {
		authority := dsn[strings.Index(dsn, "://")+3:]
		if at := strings.LastIndex(authority, "@"); at >= 0 {
			userinfo := authority[:at]
			if colon := strings.Index(userinfo, ":"); colon >= 0 {
				rawPassword := userinfo[colon+1:]
				add(rawPassword)
				if decoded, err := url.PathUnescape(rawPassword); err == nil {
					add(decoded)
				}
			}
		}
		parsed, err := url.Parse(dsn)
		if err != nil {
			return secrets
		}
		if parsed.User != nil {
			if password, ok := parsed.User.Password(); ok {
				add(password)
			}
		}
		for key, values := range parsed.Query() {
			if strings.EqualFold(key, "password") {
				for _, value := range values {
					add(value)
				}
			}
		}
		return secrets
	}
	lower := strings.ToLower(dsn)
	for search := 0; search < len(dsn); {
		index := strings.Index(lower[search:], "password")
		if index < 0 {
			break
		}
		start := search + index
		pos := start + len("password")
		for pos < len(dsn) && (dsn[pos] == ' ' || dsn[pos] == '\t') {
			pos++
		}
		if pos >= len(dsn) || dsn[pos] != '=' {
			search = start + len("password")
			continue
		}
		pos++
		for pos < len(dsn) && (dsn[pos] == ' ' || dsn[pos] == '\t') {
			pos++
		}
		if pos >= len(dsn) {
			break
		}
		if dsn[pos] == '\'' {
			pos++
			valueStart := pos
			escaped := false
			closed := false
			for pos < len(dsn) {
				ch := dsn[pos]
				if escaped {
					escaped = false
					pos++
					continue
				}
				if ch == '\\' {
					escaped = true
					pos++
					continue
				}
				if ch == '\'' {
					closed = true
					break
				}
				pos++
			}
			if closed {
				add(dsn[valueStart:pos])
				pos++
			} else {
				add(dsn[valueStart:])
				pos = len(dsn)
			}
		} else {
			valueStart := pos
			for pos < len(dsn) && dsn[pos] != ' ' && dsn[pos] != '\t' {
				pos++
			}
			add(dsn[valueStart:pos])
		}
		search = pos
		if search >= len(dsn) {
			break
		}
	}
	return secrets
}

func openMigrationE2EAdmin(t *testing.T, env *migrationE2EEnv) *pgx.Conn {
	t.Helper()
	cfg := env.admin.Config().Copy()
	cfg.RuntimeParams = maps.Clone(cfg.RuntimeParams)
	delete(cfg.RuntimeParams, "search_path")
	conn, err := pgx.ConnectConfig(t.Context(), cfg)
	if err != nil {
		t.Fatalf("open observer admin postgres for schema %s: %s", env.schema, redactMigrationDSNError(err, env.dsn, cfg.Password))
	}
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), migrationE2ECleanupTimeout)
		defer cancel()
		if closeErr := conn.Close(cleanupCtx); closeErr != nil {
			t.Errorf("close observer admin postgres for schema %s: %v", env.schema, closeErr)
		}
	})
	return conn
}

func appendMigrationPoolMaxConns(t *testing.T, base string) string {
	t.Helper()
	if !strings.Contains(base, "://") {
		t.Skipf("%s must be a URI DSN to append pool_max_conns", migrationE2EDSNEnv)
	}
	parsed, err := url.Parse(base)
	if err != nil {
		t.Fatalf("parse %s: invalid URI", migrationE2EDSNEnv)
	}
	query := parsed.Query()
	query.Set("pool_max_conns", "8")
	parsed.RawQuery = query.Encode()
	return parsed.String()
}

func checkMigrationSchemaDropped(t *testing.T, dsn, schema string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), migrationE2ECleanupTimeout)
	defer cancel()
	pool, err := pgstore.OpenPool(ctx, pgstore.Config{
		DSN:            dsn,
		Schema:         "public",
		MaxConns:       2,
		MinConns:       1,
		ConnectTimeout: migrationE2EConnectTimeout,
	})
	if err != nil {
		t.Errorf("open postgres pool to verify cleanup for schema %s: %v", schema, err)
		return
	}
	defer pool.Close()
	var exists bool
	if err := pool.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM information_schema.schemata WHERE schema_name = $1)", schema).Scan(&exists); err != nil {
		t.Errorf("check schema %s cleanup: %v", schema, err)
		return
	}
	if exists {
		t.Errorf("temporary schema %s still exists after fixture cleanup", schema)
	}
}

func schemaExists(t *testing.T, conn *pgx.Conn, schema string) bool {
	t.Helper()
	var exists bool
	if err := conn.QueryRow(t.Context(),
		"SELECT EXISTS (SELECT 1 FROM information_schema.schemata WHERE schema_name = $1)",
		schema,
	).Scan(&exists); err != nil {
		t.Fatalf("check schema %s existence: %v", schema, err)
	}
	return exists
}

func migrationTableExists(t *testing.T, pool *pgxpool.Pool, table string) bool {
	t.Helper()
	var regclass *string
	if err := pool.QueryRow(t.Context(), "SELECT to_regclass($1)::text", table).Scan(&regclass); err != nil {
		t.Fatalf("check table %s existence: %v", table, err)
	}
	return regclass != nil
}

type migrationE2EMetadataRow struct {
	Version  int
	Name     string
	Checksum string
}

func readMigrationE2EMetadata(t *testing.T, pool *pgxpool.Pool) []migrationE2EMetadataRow {
	t.Helper()
	rows, err := pool.Query(t.Context(), "SELECT version, name, checksum_sha256 FROM nib_schema_migrations ORDER BY version ASC")
	if err != nil {
		t.Fatalf("query nib_schema_migrations metadata: %v", err)
	}
	defer rows.Close()
	var out []migrationE2EMetadataRow
	for rows.Next() {
		var row migrationE2EMetadataRow
		if err := rows.Scan(&row.Version, &row.Name, &row.Checksum); err != nil {
			t.Fatalf("scan nib_schema_migrations metadata: %v", err)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate nib_schema_migrations metadata: %v", err)
	}
	return out
}

func advisoryLockKeyParts(key int64) (int64, int64) {
	bits := uint64(key)
	return int64(uint32(bits >> 32)), int64(uint32(bits))
}

func waitForBlockedMigrationLocks(conn *pgx.Conn, key int64, want int, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	high, low := advisoryLockKeyParts(key)
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	observed := 0
	for {
		var count int
		err := conn.QueryRow(ctx, `
			SELECT COUNT(*)
			FROM pg_locks
			WHERE locktype = 'advisory'
			  AND database = (SELECT oid FROM pg_database WHERE datname = current_database())
			  AND classid::bigint = $1
			  AND objid::bigint = $2
			  AND objsubid = 1
			  AND NOT granted`, high, low).Scan(&count)
		if err != nil {
			return fmt.Errorf("count blocked advisory locks: %w", err)
		}
		if count >= want {
			return nil
		}
		observed = count
		select {
		case <-ctx.Done():
			return fmt.Errorf("observed %d of %d blocked contenders on advisory lock key %d before timeout", observed, want, key)
		case <-ticker.C:
		}
	}
}

func assertUninitializedStatus(t *testing.T, status pgmigrate.SchemaStatus, schema string) {
	t.Helper()
	if status.Schema != schema || status.Initialized || status.State != pgmigrate.StateUninitialized {
		t.Fatalf("uninitialized status = %+v, want schema %q uninitialized", status, schema)
	}
	if status.CurrentVersion != 0 || status.TargetVersion != migrationE2EExpectedVersion {
		t.Fatalf("uninitialized versions = %d/%d, want 0/%d", status.CurrentVersion, status.TargetVersion, migrationE2EExpectedVersion)
	}
	if !slices.Equal(status.PendingVersions, []int{1}) || status.ChecksumOK {
		t.Fatalf("uninitialized pending/checksum = %v/%v, want [1]/false", status.PendingVersions, status.ChecksumOK)
	}
}

func assertUpToDateStatus(t *testing.T, status pgmigrate.SchemaStatus, schema string) {
	t.Helper()
	if status.Schema != schema || !status.Initialized || status.State != pgmigrate.StateUpToDate {
		t.Fatalf("up-to-date status = %+v, want schema %q up_to_date", status, schema)
	}
	if status.CurrentVersion != migrationE2EExpectedVersion || status.TargetVersion != migrationE2EExpectedVersion {
		t.Fatalf("up-to-date versions = %d/%d, want %d/%d", status.CurrentVersion, status.TargetVersion, migrationE2EExpectedVersion, migrationE2EExpectedVersion)
	}
	if len(status.PendingVersions) != 0 || !status.ChecksumOK || status.MismatchedVersion != 0 {
		t.Fatalf("up-to-date pending/checksum = %v/%v/%d, want empty/true/0", status.PendingVersions, status.ChecksumOK, status.MismatchedVersion)
	}
}

func TestRunnerE2EInitializeIdempotentAndStatus(t *testing.T) {
	env := newMigrationE2EEnv(t, 4)
	ctx := t.Context()

	runner, err := pgmigrate.NewRunner(env.pool, env.schema)
	if err != nil {
		t.Fatalf("NewRunner() error = %v", err)
	}
	if err := runner.VerifySchema(ctx); !errors.Is(err, pgmigrate.ErrSchemaNotInitialized) {
		t.Fatalf("VerifySchema() on empty database = %v, want ErrSchemaNotInitialized", err)
	}
	status, err := runner.Status(ctx)
	if err != nil {
		t.Fatalf("Status() on empty database error = %v", err)
	}
	assertUninitializedStatus(t, status, env.schema)

	dryRun, err := runner.Migrate(ctx, pgmigrate.MigrateOptions{CreateSchema: true, DryRun: true})
	if err != nil {
		t.Fatalf("Migrate(DryRun) error = %v", err)
	}
	if dryRun.Action != pgmigrate.ActionDryRun || dryRun.CurrentVersion != 0 || dryRun.TargetVersion != migrationE2EExpectedVersion {
		t.Fatalf("dry-run result = %+v, want dry_run at version 0 -> 1", dryRun)
	}
	if len(dryRun.AppliedVersions) != 0 || !slices.Equal(dryRun.PendingVersions, []int{1}) {
		t.Fatalf("dry-run applied/pending = %v/%v, want empty/[1]", dryRun.AppliedVersions, dryRun.PendingVersions)
	}
	if schemaExists(t, env.admin, env.schema) {
		t.Fatal("dry-run created the temporary schema")
	}
	if err := runner.VerifySchema(ctx); !errors.Is(err, pgmigrate.ErrSchemaNotInitialized) {
		t.Fatalf("VerifySchema() after dry-run = %v, want ErrSchemaNotInitialized", err)
	}

	initialized, err := runner.Migrate(ctx, pgmigrate.MigrateOptions{CreateSchema: true})
	if err != nil {
		t.Fatalf("Migrate() initialize error = %v", err)
	}
	if initialized.Action != pgmigrate.ActionInitialized ||
		initialized.PreviousVersion != 0 || initialized.CurrentVersion != migrationE2EExpectedVersion ||
		initialized.TargetVersion != migrationE2EExpectedVersion ||
		!slices.Equal(initialized.AppliedVersions, []int{1}) || len(initialized.PendingVersions) != 0 {
		t.Fatalf("initialize result = %+v", initialized)
	}
	if !schemaExists(t, env.admin, env.schema) {
		t.Fatal("Migrate() did not create the temporary schema")
	}
	for _, table := range []string{
		"nib_schema_migrations", "nib_decisions", "nib_artifact_pins", "nib_artifact_pin_keys",
		"nib_runs", "nib_executor_schemas", "nib_event_journal_meta", "nib_event_journal",
	} {
		if !migrationTableExists(t, env.pool, table) {
			t.Fatalf("table %s was not created by v1 migration", table)
		}
	}

	second, err := runner.Migrate(ctx, pgmigrate.MigrateOptions{CreateSchema: true})
	if err != nil {
		t.Fatalf("second Migrate() error = %v", err)
	}
	if second.Action != pgmigrate.ActionUpToDate ||
		second.PreviousVersion != migrationE2EExpectedVersion ||
		second.CurrentVersion != migrationE2EExpectedVersion ||
		second.TargetVersion != migrationE2EExpectedVersion ||
		len(second.AppliedVersions) != 0 || len(second.PendingVersions) != 0 {
		t.Fatalf("second Migrate() result = %+v", second)
	}
	status, err = runner.Status(ctx)
	if err != nil {
		t.Fatalf("Status() after initialize error = %v", err)
	}
	assertUpToDateStatus(t, status, env.schema)
	if err := runner.VerifySchema(ctx); err != nil {
		t.Fatalf("VerifySchema() after initialize error = %v", err)
	}
}

func TestRunnerE2EFixtureDSNErrorsNeverLeakPassword(t *testing.T) {
	t.Setenv(migrationE2EDSNEnv, migrationE2EMalformedDSN)
	dsn := requireMigrationPostgresDSN(t)
	schema := uniqueMigrationE2ESchema(t)
	_, err := startMigrationE2EEnv(t, dsn, schema, 4)
	if err == nil {
		t.Fatal("fixture startup with malformed quoted password returned nil error")
	}
	msg := err.Error()
	if !strings.Contains(msg, "invalid postgres dsn") {
		t.Fatalf("fixture startup error = %q, want redacted DSN validation failure", msg)
	}
	for _, fragment := range []string{"firstword", "nib-fixture-test-secret"} {
		if strings.Contains(msg, fragment) {
			t.Fatalf("fixture startup diagnostic leaked %q: %q", fragment, msg)
		}
	}
}

func TestRunnerE2EPoolDSNHelperRejectsMalformedURIWithoutLeakingPassword(t *testing.T) {
	if os.Getenv(migrationE2EPoolDSNHelperEnv) == "1" {
		appendMigrationPoolMaxConns(t, migrationE2EMalformedURIDSN)
		t.Fatal("appendMigrationPoolMaxConns accepted malformed URI")
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestRunnerE2EPoolDSNHelperRejectsMalformedURIWithoutLeakingPassword$")
	cmd.Env = append(os.Environ(), migrationE2EPoolDSNHelperEnv+"=1")
	output, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
		t.Fatalf("malformed URI helper subprocess error = %v, want exit status 1", err)
	}
	diagnostic := string(output)
	if strings.Contains(diagnostic, "qc-round2-synth-secret") || strings.Contains(diagnostic, migrationE2EMalformedURIDSN) {
		t.Fatal("malformed URI helper diagnostic leaked the synthetic password or raw URI")
	}
	if !strings.Contains(diagnostic, migrationE2EDSNEnv) || !strings.Contains(diagnostic, "invalid URI") {
		t.Fatal("malformed URI helper diagnostic did not report the fixed NIB_TEST_POSTGRES_DSN parse failure")
	}
}

func TestRunnerE2EFixtureAcceptsPoolDSNParameters(t *testing.T) {
	dsn := appendMigrationPoolMaxConns(t, requireMigrationPostgresDSN(t))
	t.Setenv(migrationE2EDSNEnv, dsn)
	var schema string
	t.Cleanup(func() {
		if schema != "" {
			checkMigrationSchemaDropped(t, dsn, schema)
		}
	})

	env := newMigrationE2EEnv(t, 4)
	schema = env.schema
	runner, err := pgmigrate.NewRunner(env.pool, env.schema)
	if err != nil {
		t.Fatalf("NewRunner() error = %v", err)
	}
	if _, err := runner.Migrate(t.Context(), pgmigrate.MigrateOptions{CreateSchema: true}); err != nil {
		t.Fatalf("Migrate() with pool_max_conns DSN error = %v", err)
	}
	if !schemaExists(t, env.admin, env.schema) {
		t.Fatalf("schema %s was not initialized with pool_max_conns DSN", env.schema)
	}
}

func TestRunnerE2EUpgradeFromV1ToV2AndTooNew(t *testing.T) {
	env := newMigrationE2EEnv(t, 4)
	ctx := t.Context()

	v1Runner, err := pgmigrate.NewRunner(env.pool, env.schema)
	if err != nil {
		t.Fatalf("NewRunner() error = %v", err)
	}
	initialized, err := v1Runner.Migrate(ctx, pgmigrate.MigrateOptions{CreateSchema: true})
	if err != nil {
		t.Fatalf("v1 Migrate() error = %v", err)
	}
	if initialized.Action != pgmigrate.ActionInitialized || initialized.PreviousVersion != 0 ||
		initialized.CurrentVersion != 1 || initialized.TargetVersion != 1 ||
		!slices.Equal(initialized.AppliedVersions, []int{1}) || len(initialized.PendingVersions) != 0 {
		t.Fatalf("v1 initialize result = %+v", initialized)
	}
	v1Before := readMigrationE2EMetadata(t, env.pool)
	if len(v1Before) != 1 || v1Before[0].Version != 1 || v1Before[0].Name != "initial_schema" || len(v1Before[0].Checksum) != 64 {
		t.Fatalf("embedded v1 metadata = %+v, want initial_schema with 64-char checksum", v1Before)
	}
	if _, err := env.pool.Exec(ctx, `
		INSERT INTO nib_runs (run_id, namespace, updated_at, record_json)
		VALUES ('run-e2e-upgrade', 'team-a', '2026-05-01T00:00:00Z',
		        '{"run_id":"run-e2e-upgrade","namespace":"team-a","display_name":"preserved"}'::jsonb)`); err != nil {
		t.Fatalf("insert v1 nib_runs row: %v", err)
	}

	v2Runner, err := pgmigrate.NewRunnerWithAdditionalMigrations(env.pool, env.schema, []pgmigrate.Migration{{
		Version: 2,
		Name:    "e2e_add_run_note",
		SQL:     "ALTER TABLE nib_runs ADD COLUMN e2e_note TEXT NOT NULL DEFAULT 'from-v2';",
	}})
	if err != nil {
		t.Fatalf("NewRunnerWithAdditionalMigrations(v2) error = %v", err)
	}
	if err := v2Runner.VerifySchema(ctx); !errors.Is(err, pgmigrate.ErrSchemaOutdated) {
		t.Fatalf("v2 VerifySchema() = %v, want ErrSchemaOutdated", err)
	}
	outdated, err := v2Runner.Status(ctx)
	if err != nil {
		t.Fatalf("v2 Status() error = %v", err)
	}
	if outdated.State != pgmigrate.StateOutdated || outdated.CurrentVersion != 1 || outdated.TargetVersion != 2 ||
		!slices.Equal(outdated.PendingVersions, []int{2}) || !outdated.ChecksumOK {
		t.Fatalf("v2 outdated status = %+v", outdated)
	}
	upgraded, err := v2Runner.Migrate(ctx, pgmigrate.MigrateOptions{})
	if err != nil {
		t.Fatalf("v2 Migrate() error = %v", err)
	}
	if upgraded.Action != pgmigrate.ActionUpgraded || upgraded.PreviousVersion != 1 ||
		upgraded.CurrentVersion != 2 || upgraded.TargetVersion != 2 ||
		!slices.Equal(upgraded.AppliedVersions, []int{2}) || len(upgraded.PendingVersions) != 0 {
		t.Fatalf("v2 upgrade result = %+v", upgraded)
	}
	var namespace, displayName, note, runID string
	if err := env.pool.QueryRow(ctx, `
		SELECT namespace, record_json->>'display_name', e2e_note, record_json->>'run_id'
		FROM nib_runs WHERE run_id = 'run-e2e-upgrade'`).Scan(&namespace, &displayName, &note, &runID); err != nil {
		t.Fatalf("read preserved v1 nib_runs row: %v", err)
	}
	if namespace != "team-a" || displayName != "preserved" || note != "from-v2" || runID != "run-e2e-upgrade" {
		t.Fatalf("preserved v1 row = (%q, %q, %q, %q), want (team-a, preserved, from-v2, run-e2e-upgrade)", namespace, displayName, note, runID)
	}
	applied := readMigrationE2EMetadata(t, env.pool)
	if len(applied) != 2 || applied[0] != v1Before[0] || applied[1].Version != 2 ||
		applied[1].Name != "e2e_add_run_note" || len(applied[1].Checksum) != 64 {
		t.Fatalf("applied migration metadata after v2 = %+v, want unchanged v1 %+v plus v2", applied, v1Before[0])
	}
	if err := v2Runner.VerifySchema(ctx); err != nil {
		t.Fatalf("v2 VerifySchema() after upgrade = %v", err)
	}
	publicV1Runner, err := pgmigrate.NewRunner(env.pool, env.schema)
	if err != nil {
		t.Fatalf("public v1 NewRunner() error = %v", err)
	}
	if err := publicV1Runner.VerifySchema(ctx); !errors.Is(err, pgmigrate.ErrSchemaTooNew) {
		t.Fatalf("public v1 VerifySchema() facing v2 = %v, want ErrSchemaTooNew", err)
	}
	tooNew, err := publicV1Runner.Status(ctx)
	if err != nil {
		t.Fatalf("v1 Status() facing v2 error = %v", err)
	}
	if tooNew.State != pgmigrate.StateTooNew || tooNew.CurrentVersion != 2 || tooNew.TargetVersion != 1 {
		t.Fatalf("v1 too-new status = %+v", tooNew)
	}
	if _, err := publicV1Runner.Migrate(ctx, pgmigrate.MigrateOptions{}); !errors.Is(err, pgmigrate.ErrSchemaTooNew) {
		t.Fatalf("public v1 Migrate() facing v2 = %v, want ErrSchemaTooNew", err)
	}
}

func TestRunnerE2EChecksumTamperRejected(t *testing.T) {
	env := newMigrationE2EEnv(t, 4)
	ctx := t.Context()

	runner, err := pgmigrate.NewRunner(env.pool, env.schema)
	if err != nil {
		t.Fatalf("NewRunner() error = %v", err)
	}
	if _, err := runner.Migrate(ctx, pgmigrate.MigrateOptions{CreateSchema: true}); err != nil {
		t.Fatalf("initialize schema error = %v", err)
	}
	if _, err := env.pool.Exec(ctx, "UPDATE nib_schema_migrations SET checksum_sha256 = repeat('0', 64) WHERE version = 1"); err != nil {
		t.Fatalf("tamper migration checksum: %v", err)
	}
	if err := runner.VerifySchema(ctx); !errors.Is(err, pgmigrate.ErrChecksumMismatch) {
		t.Fatalf("VerifySchema() after tamper = %v, want ErrChecksumMismatch", err)
	}
	status, err := runner.Status(ctx)
	if err != nil {
		t.Fatalf("Status() after tamper error = %v", err)
	}
	if status.State != pgmigrate.StateChecksumMismatch || !status.Initialized || status.ChecksumOK ||
		status.MismatchedVersion != 1 || status.CurrentVersion != 1 || status.TargetVersion != 1 {
		t.Fatalf("tampered status = %+v", status)
	}
	if _, err := runner.Migrate(ctx, pgmigrate.MigrateOptions{}); !errors.Is(err, pgmigrate.ErrChecksumMismatch) {
		t.Fatalf("Migrate() after tamper = %v, want ErrChecksumMismatch", err)
	}
	var applied int
	if err := env.pool.QueryRow(ctx, "SELECT COUNT(*) FROM nib_schema_migrations").Scan(&applied); err != nil {
		t.Fatalf("count applied migrations: %v", err)
	}
	if applied != 1 {
		t.Fatalf("applied migrations = %d, want 1", applied)
	}
}

func TestRunnerE2EConcurrentAdvisoryLockSerializesMigrations(t *testing.T) {
	env := newMigrationE2EEnv(t, 8)
	ctx := t.Context()

	runner, err := pgmigrate.NewRunner(env.pool, env.schema)
	if err != nil {
		t.Fatalf("NewRunner() error = %v", err)
	}
	key := pgmigrate.AdvisoryLockKey(env.schema)
	observer := openMigrationE2EAdmin(t, env)
	if _, err := env.admin.Exec(ctx, "SELECT pg_advisory_lock($1)", key); err != nil {
		t.Fatalf("hold schema advisory lock on admin session: %v", err)
	}
	lockHeld := true
	releaseAdminLock := func() {
		if !lockHeld {
			return
		}
		lockHeld = false
		if _, unlockErr := env.admin.Exec(context.Background(), "SELECT pg_advisory_unlock($1)", key); unlockErr != nil {
			t.Errorf("release schema advisory lock on admin session: %v", unlockErr)
		}
	}
	defer releaseAdminLock()
	if schemaExists(t, env.admin, env.schema) {
		t.Fatalf("schema %s exists before contenders start", env.schema)
	}

	const workers = 4
	start := make(chan struct{})
	results := make([]pgmigrate.MigrateResult, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			<-start
			results[index], errs[index] = runner.Migrate(ctx, pgmigrate.MigrateOptions{
				CreateSchema: true,
				LockTimeout:  migrationE2ELockTimeout,
			})
		}(i)
	}
	close(start)

	waitErr := waitForBlockedMigrationLocks(observer, key, workers, migrationE2ELockWaitTimeout)
	if waitErr == nil && schemaExists(t, env.admin, env.schema) {
		waitErr = fmt.Errorf("schema %s was created while the schema advisory lock was held", env.schema)
	}
	releaseAdminLock()
	wg.Wait()
	if waitErr != nil {
		t.Fatalf("advisory lock contention proof failed: %v", waitErr)
	}

	initialized := 0
	upToDate := 0
	for i, err := range errs {
		if err != nil {
			t.Fatalf("concurrent Migrate worker %d error = %v", i, err)
		}
		result := results[i]
		if result.Schema != env.schema || result.CurrentVersion != migrationE2EExpectedVersion || result.TargetVersion != migrationE2EExpectedVersion {
			t.Fatalf("worker %d result = %+v", i, result)
		}
		switch result.Action {
		case pgmigrate.ActionInitialized:
			initialized++
			if result.PreviousVersion != 0 || !slices.Equal(result.AppliedVersions, []int{1}) || len(result.PendingVersions) != 0 {
				t.Fatalf("worker %d initialized result = %+v", i, result)
			}
		case pgmigrate.ActionUpToDate:
			upToDate++
			if result.PreviousVersion != migrationE2EExpectedVersion || len(result.AppliedVersions) != 0 {
				t.Fatalf("worker %d up_to_date result = %+v", i, result)
			}
		default:
			t.Fatalf("worker %d unexpected action %q", i, result.Action)
		}
	}
	if initialized != 1 || upToDate != workers-1 {
		t.Fatalf("concurrent actions initialized=%d up_to_date=%d, want 1/%d", initialized, upToDate, workers-1)
	}
	if err := runner.VerifySchema(ctx); err != nil {
		t.Fatalf("VerifySchema() after concurrent migrate error = %v", err)
	}
	status, err := runner.Status(ctx)
	if err != nil {
		t.Fatalf("Status() after concurrent migrate error = %v", err)
	}
	assertUpToDateStatus(t, status, env.schema)
}
