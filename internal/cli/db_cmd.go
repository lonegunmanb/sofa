package cli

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
	envSofaPostgresDSN        = "SOFA_POSTGRES_DSN"
	envNibPostgresDSN         = "NIB_POSTGRES_DSN"
	envSofaPostgresSchema     = "SOFA_POSTGRES_SCHEMA"
	envNibPostgresSchema      = "NIB_POSTGRES_SCHEMA"
	defaultSofaPostgresSchema = "public"
	defaultSofaConnectTimeout = 10 * time.Second
	defaultSofaLockTimeout    = 30 * time.Second
)

type sofaDBPoolCloser interface {
	Close()
}

type sofaDBMigrationRunner interface {
	Status(ctx context.Context) (pgmigrate.SchemaStatus, error)
	Migrate(ctx context.Context, opts pgmigrate.MigrateOptions) (pgmigrate.MigrateResult, error)
}

var (
	sofaPostgresURLInError    = regexp.MustCompile("(?i)postgres(?:ql)?://[^\\s\"'`]+")
	sofaPasswordAssignInError = regexp.MustCompile(`(?i)(password\s*=\s*)('(?:[^'\\]|\\.)*'|[^\s]+)`)
	openSofaPostgresPool      = func(ctx context.Context, cfg pgstore.Config) (sofaDBPoolCloser, error) {
		return pgstore.OpenPool(ctx, cfg)
	}
	newSofaPostgresMigrationRunner = func(pool sofaDBPoolCloser, schema string) (sofaDBMigrationRunner, error) {
		pgxPool, ok := pool.(*pgxpool.Pool)
		if !ok {
			return nil, errors.New("postgres pool has unexpected concrete type")
		}
		return pgmigrate.NewRunner(pgxPool, schema)
	}
)

type sofaDBSharedFlags struct {
	postgresDSN    string
	postgresSchema string
	connectTimeout time.Duration
	jsonOutput     bool
}

type sofaDBMigrateFlags struct {
	createSchema bool
	lockTimeout  time.Duration
	dryRun       bool
}

type sofaDBConnectionOptions struct {
	dsn            string
	schema         string
	connectTimeout time.Duration
}

type redactedSofaDBError struct {
	message string
	err     error
}

func (e *redactedSofaDBError) Error() string { return e.message }

func (e *redactedSofaDBError) Unwrap() error { return e.err }

func newDBCommand(opts Options) *cobra.Command {
	shared := &sofaDBSharedFlags{}
	command := &cobra.Command{
		Use:   "db",
		Short: "Inspect and migrate the PostgreSQL schema used by external Dapr mode",
		Args:  sofaDBGroupUsageArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			return command.Help()
		},
	}
	command.SetFlagErrorFunc(func(_ *cobra.Command, err error) error {
		return &usageError{err: redactSofaDBError(err, "")}
	})
	command.PersistentFlags().StringVar(
		&shared.postgresDSN,
		"postgres-dsn",
		"",
		"PostgreSQL connection string (recommended via env "+envSofaPostgresDSN+" to avoid ps exposure)",
	)
	command.PersistentFlags().StringVar(
		&shared.postgresSchema,
		"postgres-schema",
		"",
		"PostgreSQL schema (env: "+envSofaPostgresSchema+", "+envNibPostgresSchema+"; default "+defaultSofaPostgresSchema+")",
	)
	command.PersistentFlags().DurationVar(
		&shared.connectTimeout,
		"connect-timeout",
		defaultSofaConnectTimeout,
		"PostgreSQL connection timeout (must be greater than 0)",
	)
	command.PersistentFlags().BoolVar(&shared.jsonOutput, "json", false, "emit machine-readable JSON output")
	command.AddCommand(newDBMigrateCommand(opts, shared), newDBStatusCommand(opts, shared))
	return command
}

func newDBMigrateCommand(opts Options, shared *sofaDBSharedFlags) *cobra.Command {
	flags := &sofaDBMigrateFlags{}
	command := &cobra.Command{
		Use:   "migrate",
		Short: "Initialize or upgrade the PostgreSQL schema as a one-shot migration job",
		Args:  sofaDBUsageArgs(cobra.NoArgs),
		RunE: func(command *cobra.Command, _ []string) error {
			return runSofaDBMigrate(command.Context(), command.OutOrStdout(), opts, shared, flags)
		},
	}
	command.Flags().BoolVar(&flags.createSchema, "create-schema", false, "create the target schema when it does not exist")
	command.Flags().DurationVar(&flags.lockTimeout, "lock-timeout", defaultSofaLockTimeout, "advisory lock acquisition timeout (must be greater than 0)")
	command.Flags().BoolVar(&flags.dryRun, "dry-run", false, "report pending migrations without executing any DDL")
	return command
}

func newDBStatusCommand(opts Options, shared *sofaDBSharedFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Inspect the PostgreSQL schema migration state (read-only)",
		Args:  sofaDBUsageArgs(cobra.NoArgs),
		RunE: func(command *cobra.Command, _ []string) error {
			return runSofaDBStatus(command.Context(), command.OutOrStdout(), opts, shared)
		},
	}
}

func sofaDBUsageArgs(validate cobra.PositionalArgs) cobra.PositionalArgs {
	wrapped := usageArgs(validate)
	return func(command *cobra.Command, args []string) error {
		err := wrapped(command, args)
		if err == nil {
			return nil
		}
		var usage *usageError
		if errors.As(err, &usage) && usage.err != nil {
			return &usageError{err: redactSofaDBError(usage.err, "")}
		}
		return &usageError{err: redactSofaDBError(err, "")}
	}
}

func sofaDBGroupUsageArgs(command *cobra.Command, args []string) error {
	if len(args) > 0 {
		return &usageError{err: fmt.Errorf(
			"unknown command for %q; run %q for available commands",
			command.CommandPath(),
			command.CommandPath()+" --help",
		)}
	}
	return nil
}

func resolvePostgresEnvValue(lookup func(string) (string, bool), flagValue string, keys ...string) string {
	if trimmed := strings.TrimSpace(flagValue); trimmed != "" {
		return trimmed
	}
	for _, key := range keys {
		if lookup == nil {
			continue
		}
		value, ok := lookup(key)
		if !ok {
			continue
		}
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func resolveSofaDBConnection(opts Options, shared *sofaDBSharedFlags) (sofaDBConnectionOptions, error) {
	lookup := lookupEnvFunc(opts)
	dsn := resolvePostgresEnvValue(lookup, shared.postgresDSN, envSofaPostgresDSN, envNibPostgresDSN)
	if dsn == "" {
		return sofaDBConnectionOptions{}, &usageError{err: fmt.Errorf(
			"postgres dsn is required: pass --postgres-dsn or set %s/%s",
			envSofaPostgresDSN,
			envNibPostgresDSN,
		)}
	}
	if err := pgstore.ValidateDSN(dsn); err != nil {
		return sofaDBConnectionOptions{}, &usageError{err: errors.New(
			"invalid --postgres-dsn: must be a valid PostgreSQL connection string",
		)}
	}
	schema := resolvePostgresEnvValue(lookup, shared.postgresSchema, envSofaPostgresSchema, envNibPostgresSchema)
	if schema == "" {
		schema = defaultSofaPostgresSchema
	}
	if err := pgstore.ValidateSchemaName(schema); err != nil {
		return sofaDBConnectionOptions{}, &usageError{err: err}
	}
	if shared.connectTimeout <= 0 {
		return sofaDBConnectionOptions{}, &usageError{err: errors.New("--connect-timeout must be greater than 0")}
	}
	return sofaDBConnectionOptions{
		dsn:            dsn,
		schema:         schema,
		connectTimeout: shared.connectTimeout,
	}, nil
}

func runSofaDBMigrate(
	ctx context.Context,
	stdout io.Writer,
	opts Options,
	shared *sofaDBSharedFlags,
	flags *sofaDBMigrateFlags,
) error {
	conn, err := resolveSofaDBConnection(opts, shared)
	if err != nil {
		return err
	}
	if flags.lockTimeout <= 0 {
		return &usageError{err: errors.New("--lock-timeout must be greater than 0")}
	}
	result, err := executeSofaDBMigrate(ctx, conn, flags)
	if err != nil {
		return redactSofaDBError(err, conn.dsn)
	}
	if shared.jsonOutput {
		return writeSofaDBJSON(stdout, result)
	}
	return writeSofaDBMigrateText(stdout, result)
}

func runSofaDBStatus(ctx context.Context, stdout io.Writer, opts Options, shared *sofaDBSharedFlags) error {
	conn, err := resolveSofaDBConnection(opts, shared)
	if err != nil {
		return err
	}
	status, err := executeSofaDBStatus(ctx, conn)
	if err != nil {
		return redactSofaDBError(err, conn.dsn)
	}
	if err := writeSofaDBStatusOutput(stdout, status, shared.jsonOutput); err != nil {
		return err
	}
	return sofaDBStatusError(status)
}

func executeSofaDBMigrate(
	ctx context.Context,
	conn sofaDBConnectionOptions,
	flags *sofaDBMigrateFlags,
) (pgmigrate.MigrateResult, error) {
	pool, err := openSofaPostgresPool(ctx, pgstore.Config{
		DSN:            conn.dsn,
		Schema:         conn.schema,
		ConnectTimeout: conn.connectTimeout,
	})
	if err != nil {
		return pgmigrate.MigrateResult{}, err
	}
	defer pool.Close()
	runner, err := newSofaPostgresMigrationRunner(pool, conn.schema)
	if err != nil {
		return pgmigrate.MigrateResult{}, err
	}
	return runner.Migrate(ctx, pgmigrate.MigrateOptions{
		CreateSchema: flags.createSchema,
		DryRun:       flags.dryRun,
		LockTimeout:  flags.lockTimeout,
	})
}

func executeSofaDBStatus(ctx context.Context, conn sofaDBConnectionOptions) (pgmigrate.SchemaStatus, error) {
	pool, err := openSofaPostgresPool(ctx, pgstore.Config{
		DSN:            conn.dsn,
		Schema:         conn.schema,
		ConnectTimeout: conn.connectTimeout,
	})
	if err != nil {
		return pgmigrate.SchemaStatus{}, err
	}
	defer pool.Close()
	runner, err := newSofaPostgresMigrationRunner(pool, conn.schema)
	if err != nil {
		return pgmigrate.SchemaStatus{}, err
	}
	return runner.Status(ctx)
}

func writeSofaDBStatusOutput(stdout io.Writer, status pgmigrate.SchemaStatus, jsonOutput bool) error {
	if jsonOutput {
		return writeSofaDBJSON(stdout, status)
	}
	return writeSofaDBStatusText(stdout, status)
}

func writeSofaDBJSON(stdout io.Writer, value any) error {
	encoder := json.NewEncoder(stdout)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(value); err != nil {
		return fmt.Errorf("encode json output: %w", err)
	}
	return nil
}

func writeSofaDBStatusText(stdout io.Writer, status pgmigrate.SchemaStatus) error {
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

func writeSofaDBMigrateText(stdout io.Writer, result pgmigrate.MigrateResult) error {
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

func sofaDBStatusError(status pgmigrate.SchemaStatus) error {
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

func redactSofaDBError(err error, dsn string) error {
	if err == nil {
		return nil
	}
	original := err.Error()
	message := original
	if trimmed := strings.TrimSpace(dsn); trimmed != "" {
		message = strings.ReplaceAll(message, trimmed, pgstore.RedactDSN(trimmed))
	}
	message = sofaPostgresURLInError.ReplaceAllStringFunc(message, pgstore.RedactDSN)
	message = sofaPasswordAssignInError.ReplaceAllString(message, "${1}REDACTED")
	if message == original {
		return err
	}
	return &redactedSofaDBError{message: message, err: err}
}
