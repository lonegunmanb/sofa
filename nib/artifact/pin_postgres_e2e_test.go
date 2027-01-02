//go:build postgres_e2e

package artifact_test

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
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/pgmigrate"
	"github.com/lonegunmanb/sofa/nib/pgstore"
)

const (
	pinE2EDSNEnv           = "NIB_TEST_POSTGRES_DSN"
	pinE2ERequireEnv       = "NIB_REQUIRE_POSTGRES_E2E"
	pinE2ESchemaPrefix     = "nib_e2e_"
	pinE2ECleanupTimeout   = 15 * time.Second
	pinE2EConnectTimeout   = 10 * time.Second
	pinE2EMigrationAction  = pgmigrate.ActionInitialized
	pinE2EPoolDSNHelperEnv = "NIB_PIN_E2E_POOL_DSN_HELPER"
	pinE2EMalformedURIDSN  = "postgres://postgres:qc-round2-synth-secret@127.0.0.1:notaport/test?sslmode=disable"

	pinE2EMalformedDSN = "host=127.0.0.1 user=postgres dbname=test password='firstword nib-fixture-test-secret"
)

type pinE2EEnv struct {
	dsn    string
	schema string
	admin  *pgx.Conn
	pool   *pgxpool.Pool
}

func requirePinPostgresDSN(t *testing.T) string {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv(pinE2EDSNEnv))
	if dsn == "" {
		if os.Getenv(pinE2ERequireEnv) == "1" {
			t.Fatalf("%s is required when %s=1", pinE2EDSNEnv, pinE2ERequireEnv)
		}
		t.Skipf("%s is not set; skipping PostgreSQL artifact pin store Tier 2 E2E", pinE2EDSNEnv)
	}
	return dsn
}

func uniquePinE2ESchema(t *testing.T) string {
	t.Helper()
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		t.Fatalf("generate random schema suffix: %v", err)
	}
	schema := pinE2ESchemaPrefix + hex.EncodeToString(raw[:])
	if err := pgstore.ValidateSchemaName(schema); err != nil {
		t.Fatalf("generated invalid schema %q: %v", schema, err)
	}
	return schema
}

func newPinE2EEnv(t *testing.T, maxConns int32) *pinE2EEnv {
	t.Helper()
	dsn := requirePinPostgresDSN(t)
	schema := uniquePinE2ESchema(t)
	env, err := startPinE2EEnv(t, dsn, schema, maxConns)
	if err != nil {
		t.Fatalf("%v", err)
	}
	runner, err := pgmigrate.NewRunner(env.pool, env.schema)
	if err != nil {
		t.Fatalf("create migration runner: %v", err)
	}
	result, err := runner.Migrate(t.Context(), pgmigrate.MigrateOptions{CreateSchema: true})
	if err != nil {
		t.Fatalf("migrate schema %s: %v", env.schema, err)
	}
	if result.Action != pinE2EMigrationAction || result.CurrentVersion != 1 || result.TargetVersion != 1 {
		t.Fatalf("unexpected initial migration result: %+v", result)
	}
	return env
}

func startPinE2EEnv(t *testing.T, dsn, schema string, maxConns int32) (*pinE2EEnv, error) {
	t.Helper()
	ctx := t.Context()
	pool, err := pgstore.OpenPool(ctx, pgstore.Config{
		DSN:            dsn,
		Schema:         schema,
		MaxConns:       maxConns,
		MinConns:       1,
		ConnectTimeout: pinE2EConnectTimeout,
	})
	if err != nil {
		return nil, fmt.Errorf("open postgres pool for schema %s: %s", schema, redactPinDSNError(err, dsn))
	}
	adminCfg := pool.Config().ConnConfig.Copy()
	adminCfg.RuntimeParams = maps.Clone(adminCfg.RuntimeParams)
	delete(adminCfg.RuntimeParams, "search_path")
	admin, err := pgx.ConnectConfig(ctx, adminCfg)
	if err != nil {
		pool.Close()
		return nil, fmt.Errorf("connect admin postgres for schema %s: %s", schema, redactPinDSNError(err, dsn, adminCfg.Password))
	}
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), pinE2ECleanupTimeout)
		defer cancel()
		if _, dropErr := admin.Exec(cleanupCtx, "DROP SCHEMA IF EXISTS "+pgx.Identifier{schema}.Sanitize()+" CASCADE"); dropErr != nil {
			t.Errorf("drop temporary schema %s: %v", schema, dropErr)
		}
		if closeErr := admin.Close(cleanupCtx); closeErr != nil {
			t.Errorf("close admin postgres connection for schema %s: %v", schema, closeErr)
		}
	})
	t.Cleanup(pool.Close)
	return &pinE2EEnv{dsn: dsn, schema: schema, admin: admin, pool: pool}, nil
}

func redactPinDSNError(err error, dsn string, extraSecrets ...string) string {
	msg := err.Error()
	if dsn != "" {
		msg = strings.ReplaceAll(msg, dsn, pgstore.RedactDSN(dsn))
		for _, secret := range fixturePinDSNSecrets(dsn) {
			msg = scrubPinFixtureSecret(msg, secret)
		}
	}
	for _, secret := range extraSecrets {
		msg = scrubPinFixtureSecret(msg, secret)
	}
	return msg
}

func scrubPinFixtureSecret(msg, secret string) string {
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

func fixturePinDSNSecrets(dsn string) []string {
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

func appendPinPoolMaxConns(t *testing.T, base string) string {
	t.Helper()
	if !strings.Contains(base, "://") {
		t.Skipf("%s must be a URI DSN to append pool_max_conns", pinE2EDSNEnv)
	}
	parsed, err := url.Parse(base)
	if err != nil {
		t.Fatalf("parse %s: invalid URI", pinE2EDSNEnv)
	}
	query := parsed.Query()
	query.Set("pool_max_conns", "8")
	parsed.RawQuery = query.Encode()
	return parsed.String()
}

func checkPinSchemaDropped(t *testing.T, dsn, schema string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), pinE2ECleanupTimeout)
	defer cancel()
	pool, err := pgstore.OpenPool(ctx, pgstore.Config{
		DSN:            dsn,
		Schema:         "public",
		MaxConns:       2,
		MinConns:       1,
		ConnectTimeout: pinE2EConnectTimeout,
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

func qualifiedPinTable(t *testing.T, schema, table string) string {
	t.Helper()
	qualified, err := pgstore.QualifyTable(schema, table)
	if err != nil {
		t.Fatalf("qualify table %s.%s: %v", schema, table, err)
	}
	return qualified
}

func countPinRows(t *testing.T, pool *pgxpool.Pool, schema, table, holder string) int {
	t.Helper()
	qualified, err := pgstore.QualifyTable(schema, table)
	if err != nil {
		t.Fatalf("qualify table %s.%s: %v", schema, table, err)
	}
	var count int
	if err := pool.QueryRow(t.Context(), "SELECT COUNT(*) FROM "+qualified+" WHERE holder = $1", holder).Scan(&count); err != nil {
		t.Fatalf("count %s rows for holder %q: %v", table, holder, err)
	}
	return count
}

func mustPin(t *testing.T, store *artifact.PostgresPinStore, pin artifact.Pin) {
	t.Helper()
	if err := store.Pin(t.Context(), pin); err != nil {
		t.Fatalf("Pin(%q) error = %v", pin.Holder, err)
	}
}

func mustGetPin(t *testing.T, store *artifact.PostgresPinStore, holder string) artifact.Pin {
	t.Helper()
	pin, found, err := store.Get(t.Context(), holder)
	if err != nil {
		t.Fatalf("Get(%q) error = %v", holder, err)
	}
	if !found {
		t.Fatalf("Get(%q) not found", holder)
	}
	return pin
}

func TestPostgresPinStoreE2EPinGetListUnpinAndCascade(t *testing.T) {
	env := newPinE2EEnv(t, 6)
	store, err := artifact.NewPostgresPinStore(env.pool, env.schema)
	if err != nil {
		t.Fatalf("NewPostgresPinStore() error = %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if store.KeyGuard() == nil {
		t.Fatal("KeyGuard() = nil, want non-nil guard")
	}

	mustPin(t, store, artifact.Pin{
		Holder:     "holder-a",
		Scope:      artifact.PinScopeBusiness,
		TaskID:     "task-a",
		Generation: 2,
		BlobKeys:   []string{"blobs/zeta", "blobs/alpha", "blobs/zeta"},
	})
	systemHolder := artifact.SystemPinHolder("task-system")
	mustPin(t, store, artifact.Pin{
		Holder:     systemHolder,
		Scope:      artifact.PinScopeSystem,
		Generation: 4,
		BlobKeys:   []string{"blobs/shared"},
	})

	holderA := mustGetPin(t, store, "holder-a")
	if holderA.Scope != artifact.PinScopeBusiness || holderA.TaskID != "task-a" || holderA.Generation != 2 {
		t.Fatalf("holder-a metadata = %+v", holderA)
	}
	if !slices.Equal(holderA.BlobKeys, []string{"blobs/alpha", "blobs/zeta"}) {
		t.Fatalf("holder-a blob keys = %v, want sorted deduplicated keys", holderA.BlobKeys)
	}
	if holderA.CreatedAt.IsZero() || holderA.CreatedAt.Location() != time.UTC {
		t.Fatalf("holder-a CreatedAt = %v, want non-zero UTC", holderA.CreatedAt)
	}
	systemPin := mustGetPin(t, store, systemHolder)
	if systemPin.Scope != artifact.PinScopeSystem || systemPin.TaskID != "task-system" {
		t.Fatalf("system pin metadata = %+v", systemPin)
	}
	if _, found, err := store.Get(t.Context(), "holder-missing"); err != nil || found {
		t.Fatalf("Get(holder-missing) = found %v, err %v; want false, nil", found, err)
	}

	pins, err := store.List(t.Context())
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(pins) != 2 || pins[0].Holder != "holder-a" || pins[1].Holder != systemHolder {
		t.Fatalf("List() = %+v, want holder-a then %s", pins, systemHolder)
	}
	for _, key := range []string{"blobs/alpha", "blobs/zeta", "blobs/shared"} {
		if !store.IsProtected(key) {
			t.Fatalf("IsProtected(%q) = false, want true", key)
		}
	}
	if store.IsProtected("blobs/missing") {
		t.Fatal("IsProtected(blobs/missing) = true, want false")
	}
	wantProtected := map[string]struct{}{"blobs/alpha": {}, "blobs/zeta": {}, "blobs/shared": {}}
	if got := store.ProtectedBlobKeys(); !maps.Equal(got, wantProtected) {
		t.Fatalf("ProtectedBlobKeys() = %v, want %v", got, wantProtected)
	}

	if err := store.Unpin(t.Context(), "holder-a"); err != nil {
		t.Fatalf("Unpin(holder-a) error = %v", err)
	}
	if _, found, err := store.Get(t.Context(), "holder-a"); err != nil || found {
		t.Fatalf("Get(holder-a) after unpin = found %v, err %v; want false, nil", found, err)
	}
	if countPinRows(t, env.pool, env.schema, "nib_artifact_pins", "holder-a") != 0 {
		t.Fatal("Unpin left a nib_artifact_pins row")
	}
	if countPinRows(t, env.pool, env.schema, "nib_artifact_pin_keys", "holder-a") != 0 {
		t.Fatal("Unpin did not cascade delete nib_artifact_pin_keys rows")
	}
	if store.IsProtected("blobs/alpha") || store.IsProtected("blobs/zeta") {
		t.Fatal("unpinned blob keys still report protected")
	}
	if !store.IsProtected("blobs/shared") {
		t.Fatal("other holder's blob key lost protection after Unpin")
	}
	if err := store.Unpin(t.Context(), "holder-missing"); err != nil {
		t.Fatalf("Unpin(missing) must be idempotent, got %v", err)
	}
}

func TestPostgresPinStoreE2EZeroKeyReplaceAndCreatedAt(t *testing.T) {
	env := newPinE2EEnv(t, 4)
	store, err := artifact.NewPostgresPinStore(env.pool, env.schema)
	if err != nil {
		t.Fatalf("NewPostgresPinStore() error = %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	mustPin(t, store, artifact.Pin{
		Holder:     "holder-zero",
		Scope:      artifact.PinScopeBusiness,
		Generation: 1,
	})
	zero := mustGetPin(t, store, "holder-zero")
	if len(zero.BlobKeys) != 0 {
		t.Fatalf("zero-key pin returned keys %v", zero.BlobKeys)
	}
	if zero.CreatedAt.IsZero() || zero.CreatedAt.Location() != time.UTC {
		t.Fatalf("zero-key pin CreatedAt = %v, want non-zero UTC", zero.CreatedAt)
	}
	if got := store.ProtectedBlobKeys(); len(got) != 0 {
		t.Fatalf("ProtectedBlobKeys() after zero-key pin = %v, want empty", got)
	}

	firstCreatedAt := time.Date(2026, 5, 1, 12, 0, 0, 250000000, time.UTC)
	mustPin(t, store, artifact.Pin{
		Holder:     "holder-replace",
		Scope:      artifact.PinScopeBusiness,
		TaskID:     "task-1",
		Generation: 2,
		BlobKeys:   []string{"keys/one", "keys/two"},
		CreatedAt:  firstCreatedAt,
	})
	first := mustGetPin(t, store, "holder-replace")
	if !first.CreatedAt.Equal(firstCreatedAt) || first.CreatedAt.Location() != time.UTC {
		t.Fatalf("first Pin CreatedAt = %v, want %v UTC", first.CreatedAt, firstCreatedAt)
	}
	mustPin(t, store, artifact.Pin{
		Holder:     "holder-replace",
		Scope:      artifact.PinScopeBusiness,
		TaskID:     "task-2",
		Generation: 5,
		BlobKeys:   []string{"keys/three", "keys/four"},
	})
	replaced := mustGetPin(t, store, "holder-replace")
	if !replaced.CreatedAt.Equal(first.CreatedAt) {
		t.Fatalf("replaced CreatedAt = %v, want preserved %v", replaced.CreatedAt, first.CreatedAt)
	}
	if replaced.TaskID != "task-2" || replaced.Generation != 5 {
		t.Fatalf("replaced metadata = %+v", replaced)
	}
	if !slices.Equal(replaced.BlobKeys, []string{"keys/four", "keys/three"}) {
		t.Fatalf("replaced BlobKeys = %v, want [keys/four keys/three]", replaced.BlobKeys)
	}
	if store.IsProtected("keys/one") || store.IsProtected("keys/two") {
		t.Fatal("old replacement keys remain protected")
	}
	if !store.IsProtected("keys/three") || !store.IsProtected("keys/four") {
		t.Fatal("new replacement keys are not protected")
	}

	explicit := first.CreatedAt.Add(2 * time.Hour).UTC()
	mustPin(t, store, artifact.Pin{
		Holder:     "holder-replace",
		Scope:      artifact.PinScopeBusiness,
		TaskID:     "task-3",
		Generation: 6,
		BlobKeys:   []string{"keys/five"},
		CreatedAt:  explicit,
	})
	explicitPin := mustGetPin(t, store, "holder-replace")
	if !explicitPin.CreatedAt.Equal(explicit) {
		t.Fatalf("explicit CreatedAt = %v, want %v", explicitPin.CreatedAt, explicit)
	}
	wantProtected := map[string]struct{}{"keys/five": {}}
	if got := store.ProtectedBlobKeys(); !maps.Equal(got, wantProtected) {
		t.Fatalf("ProtectedBlobKeys() after replacements = %v, want %v", got, wantProtected)
	}
}

func TestPostgresPinStoreE2EFixtureDSNErrorsNeverLeakPassword(t *testing.T) {
	t.Setenv(pinE2EDSNEnv, pinE2EMalformedDSN)
	dsn := requirePinPostgresDSN(t)
	schema := uniquePinE2ESchema(t)
	_, err := startPinE2EEnv(t, dsn, schema, 4)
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

func TestPostgresPinStoreE2EPoolDSNHelperRejectsMalformedURIWithoutLeakingPassword(t *testing.T) {
	if os.Getenv(pinE2EPoolDSNHelperEnv) == "1" {
		appendPinPoolMaxConns(t, pinE2EMalformedURIDSN)
		t.Fatal("appendPinPoolMaxConns accepted malformed URI")
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestPostgresPinStoreE2EPoolDSNHelperRejectsMalformedURIWithoutLeakingPassword$")
	cmd.Env = append(os.Environ(), pinE2EPoolDSNHelperEnv+"=1")
	output, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
		t.Fatalf("malformed URI helper subprocess error = %v, want exit status 1", err)
	}
	diagnostic := string(output)
	if strings.Contains(diagnostic, "qc-round2-synth-secret") || strings.Contains(diagnostic, pinE2EMalformedURIDSN) {
		t.Fatal("malformed URI helper diagnostic leaked the synthetic password or raw URI")
	}
	if !strings.Contains(diagnostic, pinE2EDSNEnv) || !strings.Contains(diagnostic, "invalid URI") {
		t.Fatal("malformed URI helper diagnostic did not report the fixed NIB_TEST_POSTGRES_DSN parse failure")
	}
}

func TestPostgresPinStoreE2EFixtureAcceptsPoolDSNParameters(t *testing.T) {
	dsn := appendPinPoolMaxConns(t, requirePinPostgresDSN(t))
	t.Setenv(pinE2EDSNEnv, dsn)
	var schema string
	t.Cleanup(func() {
		if schema != "" {
			checkPinSchemaDropped(t, dsn, schema)
		}
	})

	env := newPinE2EEnv(t, 4)
	schema = env.schema
	store, err := artifact.NewPostgresPinStore(env.pool, env.schema)
	if err != nil {
		t.Fatalf("NewPostgresPinStore() with pool_max_conns DSN error = %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	mustPin(t, store, artifact.Pin{
		Holder:   "holder-pool-dsn",
		Scope:    artifact.PinScopeBusiness,
		BlobKeys: []string{"keys/pool-dsn"},
	})
	if !store.IsProtected("keys/pool-dsn") {
		t.Fatal("pin created with pool_max_conns DSN is not protected")
	}
}

func TestPostgresPinStoreE2EReplacementRollbackAtomicity(t *testing.T) {
	env := newPinE2EEnv(t, 6)
	ctx := t.Context()
	store, err := artifact.NewPostgresPinStore(env.pool, env.schema)
	if err != nil {
		t.Fatalf("NewPostgresPinStore() error = %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	createdAt := time.Date(2026, 5, 1, 12, 0, 0, 123456000, time.UTC)
	mustPin(t, store, artifact.Pin{
		Holder:     "holder-atomic",
		Scope:      artifact.PinScopeBusiness,
		TaskID:     "task-atomic-1",
		Generation: 2,
		BlobKeys:   []string{"keys/one", "keys/two"},
		CreatedAt:  createdAt,
	})
	keysTable := qualifiedPinTable(t, env.schema, "nib_artifact_pin_keys")
	if _, err := env.pool.Exec(ctx, "ALTER TABLE "+keysTable+" ADD CONSTRAINT nib_e2e_reject_blob_key CHECK (blob_key <> 'keys/reject')"); err != nil {
		t.Fatalf("install rejecting CHECK constraint on %s: %v", keysTable, err)
	}

	err = store.Pin(ctx, artifact.Pin{
		Holder:     "holder-atomic",
		Scope:      artifact.PinScopeBusiness,
		TaskID:     "task-atomic-2",
		Generation: 5,
		BlobKeys:   []string{"keys/new", "keys/reject"},
	})
	if err == nil {
		t.Fatal("Pin() with rejected blob key returned nil error")
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
		t.Fatalf("Pin() error = %v, want PostgreSQL check_violation (23514)", err)
	}

	freshPool, err := pgstore.OpenPool(ctx, pgstore.Config{
		DSN:            env.dsn,
		Schema:         env.schema,
		MaxConns:       2,
		MinConns:       1,
		ConnectTimeout: pinE2EConnectTimeout,
	})
	if err != nil {
		t.Fatalf("open fresh postgres pool for schema %s: %v", env.schema, err)
	}
	t.Cleanup(freshPool.Close)
	freshStore, err := artifact.NewPostgresPinStore(freshPool, env.schema)
	if err != nil {
		t.Fatalf("NewPostgresPinStore(fresh) error = %v", err)
	}
	t.Cleanup(func() { _ = freshStore.Close() })

	got := mustGetPin(t, freshStore, "holder-atomic")
	if got.Scope != artifact.PinScopeBusiness || got.TaskID != "task-atomic-1" || got.Generation != 2 {
		t.Fatalf("holder-atomic metadata after rollback = %+v, want generation 2 task-atomic-1", got)
	}
	if !got.CreatedAt.Equal(createdAt) || got.CreatedAt.Location() != time.UTC {
		t.Fatalf("holder-atomic CreatedAt after rollback = %v, want %v UTC", got.CreatedAt, createdAt)
	}
	if !slices.Equal(got.BlobKeys, []string{"keys/one", "keys/two"}) {
		t.Fatalf("holder-atomic BlobKeys after rollback = %v, want [keys/one keys/two]", got.BlobKeys)
	}
	wantProtected := map[string]struct{}{"keys/one": {}, "keys/two": {}}
	if gotKeys := freshStore.ProtectedBlobKeys(); !maps.Equal(gotKeys, wantProtected) {
		t.Fatalf("ProtectedBlobKeys() after rollback = %v, want %v", gotKeys, wantProtected)
	}
	for _, key := range []string{"keys/one", "keys/two"} {
		if !freshStore.IsProtected(key) {
			t.Fatalf("old key %q is no longer protected after rollback", key)
		}
	}
	for _, key := range []string{"keys/new", "keys/reject"} {
		if freshStore.IsProtected(key) {
			t.Fatalf("replacement key %q is protected after rollback", key)
		}
	}
}

func TestPostgresPinStoreE2EFailClosedAfterCloseAndDatabaseError(t *testing.T) {
	env := newPinE2EEnv(t, 4)
	store, err := artifact.NewPostgresPinStore(env.pool, env.schema)
	if err != nil {
		t.Fatalf("NewPostgresPinStore() error = %v", err)
	}
	mustPin(t, store, artifact.Pin{
		Holder:   "holder-protected",
		Scope:    artifact.PinScopeBusiness,
		BlobKeys: []string{"keys/protected"},
	})
	if !store.IsProtected("keys/protected") {
		t.Fatal("active pin key is not protected before Close")
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("second Close() error = %v", err)
	}
	if !store.IsProtected("keys/protected") || !store.IsProtected("keys/never-existed") {
		t.Fatal("closed store IsProtected must fail closed with true")
	}
	if got := store.ProtectedBlobKeys(); len(got) != 0 {
		t.Fatalf("closed store ProtectedBlobKeys() = %v, want empty", got)
	}
	if err := store.Pin(t.Context(), artifact.Pin{Holder: "h", Scope: artifact.PinScopeBusiness}); err == nil {
		t.Fatal("closed store Pin() returned nil error")
	}
	if _, _, err := store.Get(t.Context(), "holder-protected"); err == nil {
		t.Fatal("closed store Get() returned nil error")
	}
	if _, err := store.List(t.Context()); err == nil {
		t.Fatal("closed store List() returned nil error")
	}
	if err := store.Unpin(t.Context(), "holder-protected"); err == nil {
		t.Fatal("closed store Unpin() returned nil error")
	}

	failingStore, err := artifact.NewPostgresPinStore(env.pool, env.schema)
	if err != nil {
		t.Fatalf("second NewPostgresPinStore() error = %v", err)
	}
	env.pool.Close()
	if !failingStore.IsProtected("keys/protected") {
		t.Fatal("IsProtected() on closed pool must fail closed with true")
	}
	if got := failingStore.ProtectedBlobKeys(); len(got) != 0 {
		t.Fatalf("ProtectedBlobKeys() on closed pool = %v, want empty", got)
	}
}
