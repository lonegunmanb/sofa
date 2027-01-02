package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/pgmigrate"
	"github.com/lonegunmanb/sofa/nib/pgstore"
)

const (
	serverStoreBackendFile     = "file"
	serverStoreBackendPostgres = "postgres"
)

// serverPostgresConfig is the resolved PostgreSQL configuration for a distributed `sofa server`.
// StoreBackend is always normalized to either "file" or "postgres".
type serverPostgresConfig struct {
	StoreBackend string
	DSN          string
	Schema       string
}

// ResolveServerPostgresConfig resolves and validates the distributed `sofa server` storage backend
// flags and environment variables. The DSN resolves from --postgres-dsn, then SOFA_POSTGRES_DSN,
// then NIB_POSTGRES_DSN; the schema resolves from --postgres-schema, then SOFA_POSTGRES_SCHEMA,
// then NIB_POSTGRES_SCHEMA, then "public". File mode (and --dev) ignores any ambient PostgreSQL
// environment so legacy single-node behavior is preserved verbatim. Every failure is a *usageError
// (exit code 2) and never leaks a plaintext password.
func ResolveServerPostgresConfig(
	storeBackend, dsnFlag, schemaFlag string,
	dev bool,
	lookup func(string) (string, bool),
) (serverPostgresConfig, error) {
	normalized := strings.ToLower(strings.TrimSpace(storeBackend))
	if normalized == "" {
		normalized = serverStoreBackendFile
	}
	switch normalized {
	case serverStoreBackendFile:
		return serverPostgresConfig{StoreBackend: serverStoreBackendFile}, nil
	case serverStoreBackendPostgres:
	case "dapr":
		return serverPostgresConfig{}, &usageError{err: errors.New(
			`--store-backend=dapr is not supported by sofa server; use "file" or "postgres"`,
		)}
	default:
		return serverPostgresConfig{}, &usageError{err: fmt.Errorf(
			`--store-backend must be "file" or "postgres", got %q`, storeBackend,
		)}
	}
	if dev {
		return serverPostgresConfig{}, &usageError{err: errors.New(
			"--store-backend=postgres cannot be combined with --dev; --dev uses embedded SQLite/local storage",
		)}
	}
	dsn := resolvePostgresEnvValue(lookup, dsnFlag, envSofaPostgresDSN, envNibPostgresDSN)
	if dsn == "" {
		return serverPostgresConfig{}, &usageError{err: fmt.Errorf(
			"--store-backend=postgres requires a PostgreSQL DSN: pass --postgres-dsn or set %s/%s",
			envSofaPostgresDSN,
			envNibPostgresDSN,
		)}
	}
	if err := pgstore.ValidateDSN(dsn); err != nil {
		return serverPostgresConfig{}, &usageError{err: redactSofaDBError(
			fmt.Errorf("invalid --postgres-dsn (%s): %w", pgstore.RedactDSN(dsn), err),
			dsn,
		)}
	}
	schema := resolvePostgresEnvValue(lookup, schemaFlag, envSofaPostgresSchema, envNibPostgresSchema)
	if schema == "" {
		schema = defaultSofaPostgresSchema
	}
	if err := pgstore.ValidateSchemaName(schema); err != nil {
		return serverPostgresConfig{}, &usageError{err: err}
	}
	return serverPostgresConfig{StoreBackend: serverStoreBackendPostgres, DSN: dsn, Schema: schema}, nil
}

// distributedPostgresResources owns the shared PostgreSQL pool and its Postgres-backed artifact
// pin store. Close is idempotent and always closes the pin store before the pool.
type distributedPostgresResources struct {
	pool     *pgxpool.Pool
	pinStore artifact.PinStore
	once     sync.Once
	err      error
}

func (r *distributedPostgresResources) close() error {
	if r == nil {
		return nil
	}
	r.once.Do(func() {
		var errs []error
		if closer, ok := r.pinStore.(io.Closer); ok && closer != nil {
			if err := closer.Close(); err != nil {
				errs = append(errs, fmt.Errorf("close postgres artifact pin store: %w", err))
			}
		}
		if r.pool != nil {
			closeDistributedPostgresPoolFn(r.pool)
		}
		r.err = errors.Join(errs...)
	})
	return r.err
}

// Close idempotently releases the distributed environment's PostgreSQL resources. File-backed
// environments have no PostgreSQL resources and Close is a no-op.
func (e *distributedEnvironment) Close() error {
	if e == nil || e.postgres == nil {
		return nil
	}
	return e.postgres.close()
}

// Test seams so Tier 1 tests can observe the read-only schema gate and count pool closes without a
// real PostgreSQL server.
var (
	openDistributedPostgresFn         = openDistributedPostgres
	openDistributedPostgresPoolFn     = pgstore.OpenPool
	verifyDistributedPostgresSchemaFn = pgmigrate.VerifySchema
	newDistributedPostgresPinStoreFn  = func(pool *pgxpool.Pool, schema string) (artifact.PinStore, error) {
		return artifact.NewPostgresPinStore(pool, schema)
	}
	closeDistributedPostgresPoolFn = func(pool *pgxpool.Pool) {
		if pool != nil {
			pool.Close()
		}
	}
)

func closeDistributedPostgresPool(pool *pgxpool.Pool) {
	if pool != nil {
		closeDistributedPostgresPoolFn(pool)
	}
}

// openDistributedPostgres opens the shared pgxpool, enforces the read-only schema readiness gate,
// and constructs the Postgres-backed artifact pin store. Any failure closes the pool before
// returning a DSN-redacted error that guides the operator to `sofa db migrate`.
func openDistributedPostgres(
	ctx context.Context,
	cfg serverPostgresConfig,
) (*pgxpool.Pool, artifact.PinStore, error) {
	pool, err := openDistributedPostgresPoolFn(ctx, pgstore.Config{DSN: cfg.DSN, Schema: cfg.Schema})
	if err != nil {
		closeDistributedPostgresPool(pool)
		return nil, nil, redactSofaDBError(fmt.Errorf("open postgres pool: %w", err), cfg.DSN)
	}
	if pool == nil {
		return nil, nil, errors.New("open postgres pool: pool factory returned nil")
	}
	if err := verifyDistributedPostgresSchemaFn(ctx, pool, cfg.Schema); err != nil {
		closeDistributedPostgresPool(pool)
		return nil, nil, redactSofaDBError(distributedPostgresSchemaError(cfg.Schema, err), cfg.DSN)
	}
	pinStore, err := newDistributedPostgresPinStoreFn(pool, cfg.Schema)
	if err != nil {
		closeDistributedPostgresPool(pool)
		return nil, nil, redactSofaDBError(fmt.Errorf("initialize postgres artifact pin store: %w", err), cfg.DSN)
	}
	if pinStore == nil {
		closeDistributedPostgresPool(pool)
		return nil, nil, errors.New("initialize postgres artifact pin store: factory returned nil")
	}
	return pool, pinStore, nil
}

func distributedPostgresSchemaError(schema string, err error) error {
	guidance := "run `sofa db migrate` to initialize or upgrade the PostgreSQL schema"
	switch {
	case errors.Is(err, pgmigrate.ErrSchemaTooNew):
		guidance = "run `sofa db migrate` with a newer server binary after verifying PostgreSQL schema compatibility"
	case errors.Is(err, pgmigrate.ErrChecksumMismatch), errors.Is(err, pgmigrate.ErrSchemaCorrupted):
		guidance = "inspect `sofa db status` and run `sofa db migrate` after remediation"
	}
	return fmt.Errorf("postgres schema readiness check failed for schema %q: %s: %w", schema, guidance, err)
}
