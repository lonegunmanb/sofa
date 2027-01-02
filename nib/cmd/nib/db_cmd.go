package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/spf13/cobra"

	"github.com/lonegunmanb/sofa/nib/pgmigrate"
	"github.com/lonegunmanb/sofa/nib/pgstore"
)

const (
	envPostgresDSN          = "NIB_POSTGRES_DSN"
	envPostgresSchema       = "NIB_POSTGRES_SCHEMA"
	defaultPostgresSchema   = "public"
	defaultDBConnectTimeout = 10 * time.Second
	defaultDBLockTimeout    = 30 * time.Second
)

type dbPoolCloser interface {
	Close()
}

type dbMigrationRunner interface {
	Status(ctx context.Context) (pgmigrate.SchemaStatus, error)
	Migrate(ctx context.Context, opts pgmigrate.MigrateOptions) (pgmigrate.MigrateResult, error)
}

var (
	postgresURLInError    = regexp.MustCompile("(?i)postgres(?:ql)?://[^\\s\"'`]+")
	passwordAssignInError = regexp.MustCompile(`(?i)(password\s*=\s*)('(?:[^'\\]|\\.)*'|[^\s]+)`)
	openPostgresPool      = func(ctx context.Context, cfg pgstore.Config) (dbPoolCloser, error) {
		return pgstore.OpenPool(ctx, cfg)
	}
	newPostgresMigrationRunner = func(pool dbPoolCloser, schema string) (dbMigrationRunner, error) {
		pgxPool, ok := pool.(*pgxpool.Pool)
		if !ok {
			return nil, errors.New("postgres pool has unexpected concrete type")
		}
		return pgmigrate.NewRunner(pgxPool, schema)
	}
)

type dbSharedFlags struct {
	postgresDSN    string
	postgresSchema string
	connectTimeout time.Duration
	jsonOutput     bool
}

type dbMigrateFlags struct {
	createSchema bool
	lockTimeout  time.Duration
	dryRun       bool
}

type dbConnectionOptions struct {
	dsn            string
	schema         string
	connectTimeout time.Duration
}

type redactedDBError struct {
	message string
	err     error
}

func (e *redactedDBError) Error() string { return e.message }

func (e *redactedDBError) Unwrap() error { return e.err }

func newDBCommand() *cobra.Command {
	shared := &dbSharedFlags{}
	command := &cobra.Command{
		Use:   "db",
		Short: "Inspect and migrate the PostgreSQL schema used by external Dapr mode",
		Args:  unknownCommandUsage,
		RunE:  showCommandGroupHelp,
	}
	command.SetFlagErrorFunc(func(_ *cobra.Command, err error) error {
		return &usageError{err: redactDBError(err, "")}
	})
	command.PersistentFlags().StringVar(
		&shared.postgresDSN,
		"postgres-dsn",
		"",
		"PostgreSQL connection string (recommended via env "+envPostgresDSN+" to avoid ps exposure)",
	)
	command.PersistentFlags().StringVar(
		&shared.postgresSchema,
		"postgres-schema",
		"",
		"PostgreSQL schema (env: "+envPostgresSchema+", default "+defaultPostgresSchema+")",
	)
	command.PersistentFlags().DurationVar(
		&shared.connectTimeout,
		"connect-timeout",
		defaultDBConnectTimeout,
		"PostgreSQL connection timeout (must be greater than 0)",
	)
	command.PersistentFlags().BoolVar(&shared.jsonOutput, "json", false, "emit machine-readable JSON output")
	command.AddCommand(newDBMigrateCommand(shared), newDBStatusCommand(shared))
	return command
}

func newDBMigrateCommand(shared *dbSharedFlags) *cobra.Command {
	flags := &dbMigrateFlags{}
	command := &cobra.Command{
		Use:   "migrate",
		Short: "Initialize or upgrade the PostgreSQL schema as a one-shot migration job",
		Args:  noArgsUsage,
		RunE: func(command *cobra.Command, _ []string) error {
			return runDBMigrate(command.Context(), command.OutOrStdout(), shared, flags)
		},
	}
	command.Flags().BoolVar(&flags.createSchema, "create-schema", false, "create the target schema when it does not exist")
	command.Flags().DurationVar(&flags.lockTimeout, "lock-timeout", defaultDBLockTimeout, "advisory lock acquisition timeout (must be greater than 0)")
	command.Flags().BoolVar(&flags.dryRun, "dry-run", false, "report pending migrations without executing any DDL")
	return command
}

func newDBStatusCommand(shared *dbSharedFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Inspect the PostgreSQL schema migration state (read-only)",
		Args:  noArgsUsage,
		RunE: func(command *cobra.Command, _ []string) error {
			return runDBStatus(command.Context(), command.OutOrStdout(), shared)
		},
	}
}

func noArgsUsage(_ *cobra.Command, args []string) error {
	if len(args) > 0 {
		return &usageError{err: fmt.Errorf(
			"accepts 0 arg(s), received %d; pass the PostgreSQL connection string via --postgres-dsn or %s",
			len(args),
			envPostgresDSN,
		)}
	}
	return nil
}

func resolveDBConnection(shared *dbSharedFlags) (dbConnectionOptions, error) {
	dsn := strings.TrimSpace(shared.postgresDSN)
	if dsn == "" {
		dsn = envDefault(envPostgresDSN)
	}
	if dsn == "" {
		return dbConnectionOptions{}, &usageError{err: fmt.Errorf(
			"postgres dsn is required: pass --postgres-dsn or set %s",
			envPostgresDSN,
		)}
	}
	if err := pgstore.ValidateDSN(dsn); err != nil {
		return dbConnectionOptions{}, &usageError{err: errors.New(
			"invalid --postgres-dsn: must be a valid PostgreSQL connection string",
		)}
	}
	schema := strings.TrimSpace(shared.postgresSchema)
	if schema == "" {
		schema = envDefault(envPostgresSchema)
	}
	if schema == "" {
		schema = defaultPostgresSchema
	}
	if err := pgstore.ValidateSchemaName(schema); err != nil {
		return dbConnectionOptions{}, &usageError{err: err}
	}
	if shared.connectTimeout <= 0 {
		return dbConnectionOptions{}, &usageError{err: errors.New("--connect-timeout must be greater than 0")}
	}
	return dbConnectionOptions{
		dsn:            dsn,
		schema:         schema,
		connectTimeout: shared.connectTimeout,
	}, nil
}

func runDBMigrate(ctx context.Context, stdout io.Writer, shared *dbSharedFlags, flags *dbMigrateFlags) error {
	opts, err := resolveDBConnection(shared)
	if err != nil {
		return err
	}
	if flags.lockTimeout <= 0 {
		return &usageError{err: errors.New("--lock-timeout must be greater than 0")}
	}
	result, err := executeDBMigrate(ctx, opts, flags)
	if err != nil {
		return redactDBError(err, opts.dsn)
	}
	if shared.jsonOutput {
		return writeDBJSON(stdout, result)
	}
	return writeDBMigrateText(stdout, result)
}

func runDBStatus(ctx context.Context, stdout io.Writer, shared *dbSharedFlags) error {
	opts, err := resolveDBConnection(shared)
	if err != nil {
		return err
	}
	status, err := executeDBStatus(ctx, opts)
	if err != nil {
		return redactDBError(err, opts.dsn)
	}
	if err := writeDBStatusOutput(stdout, status, shared.jsonOutput); err != nil {
		return err
	}
	return dbStatusError(status)
}

func executeDBMigrate(ctx context.Context, opts dbConnectionOptions, flags *dbMigrateFlags) (pgmigrate.MigrateResult, error) {
	pool, err := openPostgresPool(ctx, pgstore.Config{
		DSN:            opts.dsn,
		Schema:         opts.schema,
		ConnectTimeout: opts.connectTimeout,
	})
	if err != nil {
		return pgmigrate.MigrateResult{}, err
	}
	defer pool.Close()
	runner, err := newPostgresMigrationRunner(pool, opts.schema)
	if err != nil {
		return pgmigrate.MigrateResult{}, err
	}
	return runner.Migrate(ctx, pgmigrate.MigrateOptions{
		CreateSchema: flags.createSchema,
		DryRun:       flags.dryRun,
		LockTimeout:  flags.lockTimeout,
	})
}

func executeDBStatus(ctx context.Context, opts dbConnectionOptions) (pgmigrate.SchemaStatus, error) {
	pool, err := openPostgresPool(ctx, pgstore.Config{
		DSN:            opts.dsn,
		Schema:         opts.schema,
		ConnectTimeout: opts.connectTimeout,
	})
	if err != nil {
		return pgmigrate.SchemaStatus{}, err
	}
	defer pool.Close()
	runner, err := newPostgresMigrationRunner(pool, opts.schema)
	if err != nil {
		return pgmigrate.SchemaStatus{}, err
	}
	return runner.Status(ctx)
}

func writeDBStatusOutput(stdout io.Writer, status pgmigrate.SchemaStatus, jsonOutput bool) error {
	if jsonOutput {
		return writeDBJSON(stdout, status)
	}
	return writeDBStatusText(stdout, status)
}

func writeDBJSON(stdout io.Writer, value any) error {
	encoder := json.NewEncoder(stdout)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(value); err != nil {
		return fmt.Errorf("encode json output: %w", err)
	}
	return nil
}

func writeDBStatusText(stdout io.Writer, status pgmigrate.SchemaStatus) error {
	_, err := fmt.Fprintf(
		stdout,
		"schema: %s\nstate: %s\ninitialized: %t\ncurrent_version: %d\ntarget_version: %d\npending_versions: %v\nchecksum_ok: %t\n",
		status.Schema,
		status.State,
		status.Initialized,
		status.CurrentVersion,
		status.TargetVersion,
		status.PendingVersions,
		status.ChecksumOK,
	)
	if err != nil {
		return fmt.Errorf("write status output: %w", err)
	}
	if status.MismatchedVersion != 0 {
		if _, err := fmt.Fprintf(stdout, "mismatched_version: %d\n", status.MismatchedVersion); err != nil {
			return fmt.Errorf("write status output: %w", err)
		}
	}
	return nil
}

func writeDBMigrateText(stdout io.Writer, result pgmigrate.MigrateResult) error {
	_, err := fmt.Fprintf(
		stdout,
		"schema: %s\naction: %s\ndry_run: %t\nprevious_version: %d\ncurrent_version: %d\ntarget_version: %d\napplied_versions: %v\npending_versions: %v\n",
		result.Schema,
		result.Action,
		result.DryRun,
		result.PreviousVersion,
		result.CurrentVersion,
		result.TargetVersion,
		result.AppliedVersions,
		result.PendingVersions,
	)
	if err != nil {
		return fmt.Errorf("write migrate output: %w", err)
	}
	return nil
}

func dbStatusError(status pgmigrate.SchemaStatus) error {
	switch status.State {
	case pgmigrate.StateUpToDate, pgmigrate.StateUninitialized, pgmigrate.StateOutdated:
		return nil
	case pgmigrate.StateTooNew:
		return fmt.Errorf(
			"postgres schema is too new: current version %d exceeds target version %d",
			status.CurrentVersion,
			status.TargetVersion,
		)
	case pgmigrate.StateChecksumMismatch:
		return fmt.Errorf("postgres schema checksum mismatch: version %d", status.MismatchedVersion)
	case pgmigrate.StateCorrupted:
		return errors.New("postgres schema migration history is corrupted")
	default:
		return fmt.Errorf("unknown postgres schema state %q", status.State)
	}
}

func redactDBError(err error, dsn string) error {
	if err == nil {
		return nil
	}
	original := err.Error()
	message := original
	if trimmed := strings.TrimSpace(dsn); trimmed != "" {
		message = strings.ReplaceAll(message, trimmed, pgstore.RedactDSN(trimmed))
	}
	message = postgresURLInError.ReplaceAllStringFunc(message, pgstore.RedactDSN)
	message = passwordAssignInError.ReplaceAllString(message, "${1}REDACTED")
	if message == original {
		return err
	}
	return &redactedDBError{message: message, err: err}
}
