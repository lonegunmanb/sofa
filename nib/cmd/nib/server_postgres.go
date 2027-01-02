package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/spf13/cobra"

	"github.com/lonegunmanb/sofa/nib/artifact"
	"github.com/lonegunmanb/sofa/nib/pgmigrate"
	"github.com/lonegunmanb/sofa/nib/pgstore"
	"github.com/lonegunmanb/sofa/nib/server"
)

type storeBackends struct {
	eventJournal string
	run          string
	schema       string
	decision     string
	pin          string
}

func (b storeBackends) anyPostgres() bool {
	return b.eventJournal == "postgres" ||
		b.run == "postgres" ||
		b.schema == "postgres" ||
		b.decision == "postgres" ||
		b.pin == "postgres"
}

func (b storeBackends) applyTo(cfg serverConfig) serverConfig {
	cfg.eventJournalBackend = b.eventJournal
	cfg.runStoreBackend = b.run
	cfg.schemaStoreBackend = b.schema
	cfg.decisionStoreBackend = b.decision
	cfg.pinStoreBackend = b.pin
	return cfg
}

func normalizeStoreBackend(value string) string {
	return strings.ToLower(strings.TrimSpace(value))
}

func (cfg serverConfig) effectiveStoreBackend(explicit string) string {
	if value := normalizeStoreBackend(explicit); value != "" {
		return value
	}
	if value := normalizeStoreBackend(cfg.storeBackend); value != "" {
		return value
	}
	return "file"
}

func (cfg serverConfig) hasPostgresStore() bool {
	return cfg.effectiveStoreBackend(cfg.eventJournalBackend) == "postgres" ||
		cfg.effectiveStoreBackend(cfg.runStoreBackend) == "postgres" ||
		cfg.effectiveStoreBackend(cfg.schemaStoreBackend) == "postgres" ||
		cfg.effectiveStoreBackend(cfg.decisionStoreBackend) == "postgres" ||
		cfg.effectiveStoreBackend(cfg.pinStoreBackend) == "postgres"
}

func (cfg serverConfig) hasFileStore() bool {
	return cfg.effectiveStoreBackend(cfg.eventJournalBackend) == "file" ||
		cfg.effectiveStoreBackend(cfg.runStoreBackend) == "file" ||
		cfg.effectiveStoreBackend(cfg.schemaStoreBackend) == "file" ||
		cfg.effectiveStoreBackend(cfg.decisionStoreBackend) == "file" ||
		cfg.effectiveStoreBackend(cfg.pinStoreBackend) == "file"
}

// needsStateDir reports whether startup must create and use a local state
// directory. External Dapr deployments with non-file stores and an explicit
// blob destination can run with a read-only root filesystem and no state dir.
func needsStateDir(cfg serverConfig) bool {
	if strings.TrimSpace(cfg.daprGRPCPort) == "" {
		return true
	}
	if strings.TrimSpace(cfg.blob.bucket) == "" && strings.TrimSpace(cfg.blob.dir) == "" {
		return true
	}
	return cfg.hasFileStore()
}

// resolveStoreBackends deterministically resolves the five store backends.
// Explicitly changed CLI flags win, then --store-backend, then "file".
func resolveStoreBackends(cmd *cobra.Command, cfg serverConfig) (storeBackends, error) {
	global := normalizeStoreBackend(cfg.storeBackend)
	if global != "" && global != "file" && global != "dapr" && global != "postgres" {
		return storeBackends{}, fmt.Errorf(`store-backend must be "file", "dapr", or "postgres", got %q`, cfg.storeBackend)
	}

	eventJournal, _ := resolveBackendFlag(cmd, "event-journal-backend", cfg.eventJournalBackend, global, "file")
	runStore, _ := resolveBackendFlag(cmd, "run-store-backend", cfg.runStoreBackend, global, "file")
	schemaStore, _ := resolveBackendFlag(cmd, "schema-store-backend", cfg.schemaStoreBackend, global, "file")
	decision, decisionExplicit := resolveBackendFlag(cmd, "decision-store-backend", cfg.decisionStoreBackend, global, "file")
	pin, pinExplicit := resolveBackendFlag(cmd, "pin-store-backend", cfg.pinStoreBackend, global, "file")

	if global == "dapr" {
		decisionSupported := decision == "file" || decision == "postgres"
		pinSupported := pin == "file" || pin == "postgres"
		if !decisionExplicit || !pinExplicit || !decisionSupported || !pinSupported {
			return storeBackends{}, errors.New(`decision-store-backend and pin-store-backend do not support "dapr"; explicitly set each to "file" or "postgres"`)
		}
	}

	if err := validateBackendValue("event-journal-backend", eventJournal, cfg.eventJournalBackend, "file", "dapr", "postgres"); err != nil {
		return storeBackends{}, err
	}
	if err := validateBackendValue("run-store-backend", runStore, cfg.runStoreBackend, "file", "dapr", "postgres"); err != nil {
		return storeBackends{}, err
	}
	if err := validateBackendValue("schema-store-backend", schemaStore, cfg.schemaStoreBackend, "file", "dapr", "postgres"); err != nil {
		return storeBackends{}, err
	}
	if err := validateBackendValue("decision-store-backend", decision, cfg.decisionStoreBackend, "file", "postgres"); err != nil {
		return storeBackends{}, err
	}
	if err := validateBackendValue("pin-store-backend", pin, cfg.pinStoreBackend, "file", "postgres"); err != nil {
		return storeBackends{}, err
	}

	backends := storeBackends{
		eventJournal: eventJournal,
		run:          runStore,
		schema:       schemaStore,
		decision:     decision,
		pin:          pin,
	}
	if err := validateServerPostgresConfig(cfg, backends); err != nil {
		return storeBackends{}, err
	}
	return backends, nil
}

func resolveBackendFlag(cmd *cobra.Command, flagName, cfgValue, global, fallback string) (string, bool) {
	normalized := normalizeStoreBackend(cfgValue)
	present, changed := backendFlagState(cmd, flagName)
	if cmd != nil {
		if present && changed {
			return normalized, true
		}
		if global != "" {
			return global, false
		}
		if normalized != "" {
			return normalized, false
		}
		return fallback, false
	}
	if normalized != "" {
		return normalized, true
	}
	if global != "" {
		return global, false
	}
	return fallback, false
}

func backendFlagState(cmd *cobra.Command, flagName string) (bool, bool) {
	if cmd == nil {
		return false, false
	}
	flag := cmd.Flags().Lookup(flagName)
	if flag == nil {
		return false, false
	}
	return true, flag.Changed
}

func validateBackendValue(flagName, value, raw string, allowed ...string) error {
	for _, candidate := range allowed {
		if value == candidate {
			return nil
		}
	}
	quoted := make([]string, len(allowed))
	for i, candidate := range allowed {
		quoted[i] = fmt.Sprintf("%q", candidate)
	}
	message := quoted[0]
	for i := 1; i < len(quoted); i++ {
		if i == len(quoted)-1 {
			message += ", or " + quoted[i]
			continue
		}
		message += ", " + quoted[i]
	}
	return fmt.Errorf("%s must be %s, got %q", flagName, message, raw)
}

func resolveServerPostgresConnection(cfg serverConfig) (string, string) {
	dsn := strings.TrimSpace(cfg.postgresDSN)
	if dsn == "" {
		dsn = envDefault(envPostgresDSN)
	}
	schema := strings.TrimSpace(cfg.postgresSchema)
	if schema == "" {
		schema = envDefault(envPostgresSchema)
	}
	if schema == "" {
		schema = defaultPostgresSchema
	}
	return dsn, schema
}

func validateServerPostgresConfig(cfg serverConfig, backends storeBackends) error {
	if !backends.anyPostgres() {
		return nil
	}
	if strings.TrimSpace(cfg.daprGRPCPort) == "" {
		return errors.New("postgres store backends require external Dapr mode (--dapr-grpc-port or DAPR_GRPC_PORT)")
	}
	dsn, schema := resolveServerPostgresConnection(cfg)
	if strings.TrimSpace(dsn) == "" {
		return fmt.Errorf("postgres dsn is required for postgres store backends: set --postgres-dsn or %s", envPostgresDSN)
	}
	if err := pgstore.ValidateDSN(dsn); err != nil {
		return redactServerPostgresError(fmt.Errorf("invalid postgres dsn: %w", err), dsn)
	}
	if err := pgstore.ValidateSchemaName(schema); err != nil {
		return err
	}
	return nil
}

func redactServerPostgresError(err error, dsn string) error {
	if err == nil {
		return nil
	}
	return redactDBError(err, dsn)
}

var (
	openServerPostgresPool            = pgstore.OpenPool
	verifyServerPostgresSchema        = pgmigrate.VerifySchema
	newPostgresDecisionStoreForBundle = func(pool *pgxpool.Pool, schema string, clock func() time.Time) (server.DecisionStore, error) {
		if clock == nil {
			return server.NewPostgresDecisionStore(pool, schema)
		}
		return server.NewPostgresDecisionStoreWithClock(pool, schema, clock)
	}
	newPostgresPinStoreForBundle = func(pool *pgxpool.Pool, schema string) (artifact.PinStore, error) {
		return artifact.NewPostgresPinStore(pool, schema)
	}
	newPostgresRunStoreForBundle          = server.NewPostgresRunStore
	newPostgresSchemaStoreForBundle       = server.NewPostgresSchemaStore
	newPostgresEventJournalStoreForBundle = func(pool *pgxpool.Pool, schema string, cfg server.EventJournalConfig) (server.EventJournalStore, error) {
		return server.NewPostgresEventJournalStore(pool, schema, cfg)
	}
	startServerInternal = (*server.Server).StartInternal
)

func openAndVerifyServerPostgres(ctx context.Context, cfg serverConfig) (*pgxpool.Pool, error) {
	dsn, schema := resolveServerPostgresConnection(cfg)
	pool, err := openServerPostgresPool(ctx, pgstore.Config{DSN: dsn, Schema: schema})
	if err != nil {
		if pool != nil {
			pool.Close()
		}
		return nil, redactServerPostgresError(fmt.Errorf("open postgres pool: %w", err), dsn)
	}
	if pool == nil {
		return nil, errors.New("open postgres pool: pool factory returned nil")
	}
	if err := verifyServerPostgresSchema(ctx, pool, schema); err != nil {
		pool.Close()
		return nil, redactServerPostgresError(pgSchemaGateError(schema, err), dsn)
	}
	return pool, nil
}

func pgSchemaGateError(schema string, err error) error {
	guidance := "run `nib db migrate` to initialize or upgrade the PostgreSQL schema"
	switch {
	case errors.Is(err, pgmigrate.ErrSchemaTooNew):
		guidance = "run `nib db migrate` with a newer server binary after verifying PostgreSQL schema compatibility"
	case errors.Is(err, pgmigrate.ErrChecksumMismatch), errors.Is(err, pgmigrate.ErrSchemaCorrupted):
		guidance = "inspect pgmigrate status and run `nib db migrate` after remediation"
	}
	return fmt.Errorf("postgres schema readiness check failed for schema %q: %s: %w", schema, guidance, err)
}

func newPinStoreForBundle(cfg serverConfig, base serverBase) (artifact.PinStore, error) {
	switch backend := cfg.effectiveStoreBackend(cfg.pinStoreBackend); backend {
	case "file":
		if strings.TrimSpace(base.stateDir) == "" {
			return artifact.NewMemoryPinStore(), nil
		}
		return artifact.NewFilePinStore(filepath.Join(base.stateDir, "artifact-pins.json"))
	case "postgres":
		if base.postgresPool == nil {
			return nil, errors.New("postgres pin store requires a shared postgres pool")
		}
		return newPostgresPinStoreForBundle(base.postgresPool, cfg.postgresSchema)
	default:
		return nil, fmt.Errorf("unsupported pin store backend %q", backend)
	}
}

func newDecisionStoreForBundle(cfg serverConfig, base serverBase) (server.DecisionStore, error) {
	switch backend := cfg.effectiveStoreBackend(cfg.decisionStoreBackend); backend {
	case "file":
		if strings.TrimSpace(base.stateDir) == "" {
			return server.NewMemoryDecisionStore(base.clock), nil
		}
		return server.NewFileDecisionStoreWithClock(filepath.Join(base.stateDir, "nib-decisions.json"), base.clock)
	case "postgres":
		if base.postgresPool == nil {
			return nil, errors.New("postgres decision store requires a shared postgres pool")
		}
		return newPostgresDecisionStoreForBundle(base.postgresPool, cfg.postgresSchema, base.clock)
	default:
		return nil, fmt.Errorf("unsupported decision store backend %q", backend)
	}
}

func newPostgresRunStoreFromBase(base serverBase, cfg serverConfig, storeCfg server.RunStoreConfig) (server.RunStore, error) {
	if base.postgresPool == nil {
		return nil, errors.New("postgres run store requires a shared postgres pool")
	}
	return newPostgresRunStoreForBundle(base.postgresPool, cfg.postgresSchema, storeCfg)
}

func newPostgresSchemaStoreFromBase(base serverBase, cfg serverConfig, storeCfg server.SchemaStoreConfig) (server.SchemaStore, error) {
	if base.postgresPool == nil {
		return nil, errors.New("postgres schema store requires a shared postgres pool")
	}
	return newPostgresSchemaStoreForBundle(base.postgresPool, cfg.postgresSchema, storeCfg)
}

func newPostgresEventJournalStoreFromBase(base serverBase, cfg serverConfig, journalCfg server.EventJournalConfig) (server.EventJournalStore, error) {
	if base.postgresPool == nil {
		return nil, errors.New("postgres event journal store requires a shared postgres pool")
	}
	return newPostgresEventJournalStoreForBundle(base.postgresPool, cfg.postgresSchema, journalCfg)
}

type serverStoreClosers struct {
	mu    sync.Mutex
	items []io.Closer
}

func (c *serverStoreClosers) add(closer io.Closer) {
	if c == nil || closer == nil {
		return
	}
	c.mu.Lock()
	c.items = append(c.items, closer)
	c.mu.Unlock()
}

func (c *serverStoreClosers) closeAll() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	items := c.items
	c.items = nil
	c.mu.Unlock()
	return closeStoreClosersReverse(items)
}

func closeStoreClosersReverse(items []io.Closer) error {
	var errs []error
	for i := len(items) - 1; i >= 0; i-- {
		if items[i] == nil {
			continue
		}
		if err := items[i].Close(); err != nil {
			errs = append(errs, fmt.Errorf("close store: %w", err))
		}
	}
	return errors.Join(errs...)
}
