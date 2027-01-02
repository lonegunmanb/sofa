package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/pgmigrate"
	"github.com/lonegunmanb/sofa/nib/pgstore"
)

const testSofaPostgresDSN = "postgres://sofa_user:sofa-secret-pass@127.0.0.1:5432/sofa_test?sslmode=disable"

type fakeSofaDBPool struct {
	closed bool
}

func (p *fakeSofaDBPool) Close() { p.closed = true }

type fakeSofaDBRunner struct {
	status     pgmigrate.SchemaStatus
	statusErr  error
	migrateRes pgmigrate.MigrateResult
	migrateErr error
	gotOpts    pgmigrate.MigrateOptions
}

func (r *fakeSofaDBRunner) Status(context.Context) (pgmigrate.SchemaStatus, error) {
	return r.status, r.statusErr
}

func (r *fakeSofaDBRunner) Migrate(_ context.Context, opts pgmigrate.MigrateOptions) (pgmigrate.MigrateResult, error) {
	r.gotOpts = opts
	return r.migrateRes, r.migrateErr
}

type sofaDBHookCapture struct {
	pool       *fakeSofaDBPool
	runner     *fakeSofaDBRunner
	openCalls  int
	lastConfig pgstore.Config
	lastSchema string
	openErr    error
	runnerErr  error
}

func installSofaDBTestHooks(t *testing.T, capture *sofaDBHookCapture) {
	t.Helper()
	originalOpen := openSofaPostgresPool
	originalRunner := newSofaPostgresMigrationRunner
	t.Cleanup(func() {
		openSofaPostgresPool = originalOpen
		newSofaPostgresMigrationRunner = originalRunner
	})
	openSofaPostgresPool = func(_ context.Context, cfg pgstore.Config) (sofaDBPoolCloser, error) {
		capture.openCalls++
		capture.lastConfig = cfg
		if capture.openErr != nil {
			return nil, capture.openErr
		}
		if capture.pool == nil {
			capture.pool = &fakeSofaDBPool{}
		}
		return capture.pool, nil
	}
	newSofaPostgresMigrationRunner = func(_ sofaDBPoolCloser, schema string) (sofaDBMigrationRunner, error) {
		capture.lastSchema = schema
		if capture.runnerErr != nil {
			return nil, capture.runnerErr
		}
		if capture.runner == nil {
			capture.runner = &fakeSofaDBRunner{}
		}
		return capture.runner, nil
	}
}

func runSofaCLI(t *testing.T, opts Options, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), args, nil, &stdout, &stderr, opts)
	return code, stdout.String(), stderr.String()
}

func TestSofaDBCommandRegisteredWithFlags(t *testing.T) {
	root := NewCommand(Options{})
	dbCommand, _, err := root.Find([]string{"db"})
	require.NoError(t, err)
	assert.Equal(t, "db", dbCommand.Name())

	dsnFlag := dbCommand.PersistentFlags().Lookup("postgres-dsn")
	require.NotNil(t, dsnFlag)
	assert.Equal(t, "", dsnFlag.DefValue)
	schemaFlag := dbCommand.PersistentFlags().Lookup("postgres-schema")
	require.NotNil(t, schemaFlag)
	assert.Equal(t, "", schemaFlag.DefValue)
	timeoutFlag := dbCommand.PersistentFlags().Lookup("connect-timeout")
	require.NotNil(t, timeoutFlag)
	assert.Equal(t, "10s", timeoutFlag.DefValue)
	jsonFlag := dbCommand.PersistentFlags().Lookup("json")
	require.NotNil(t, jsonFlag)
	assert.Equal(t, "false", jsonFlag.DefValue)

	migrateCommand, _, err := root.Find([]string{"db", "migrate"})
	require.NoError(t, err)
	createSchemaFlag := migrateCommand.Flags().Lookup("create-schema")
	require.NotNil(t, createSchemaFlag)
	assert.Equal(t, "false", createSchemaFlag.DefValue)
	lockTimeoutFlag := migrateCommand.Flags().Lookup("lock-timeout")
	require.NotNil(t, lockTimeoutFlag)
	assert.Equal(t, "30s", lockTimeoutFlag.DefValue)
	dryRunFlag := migrateCommand.Flags().Lookup("dry-run")
	require.NotNil(t, dryRunFlag)
	assert.Equal(t, "false", dryRunFlag.DefValue)

	statusCommand, _, err := root.Find([]string{"db", "status"})
	require.NoError(t, err)
	assert.Nil(t, statusCommand.Flags().Lookup("dry-run"))
	assert.Nil(t, statusCommand.Flags().Lookup("create-schema"))
	assert.Nil(t, statusCommand.Flags().Lookup("lock-timeout"))
}

func TestSofaDBHelpDoesNotLeakEnvironmentSecrets(t *testing.T) {
	opts := Options{LookupEnv: mapLookupEnv(map[string]string{
		envSofaPostgresDSN:    "postgres://sofa_user:sofa-help-secret@localhost:5432/sofa",
		envNibPostgresDSN:     "postgres://nib_user:nib-help-secret@localhost:5432/nib",
		envSofaPostgresSchema: "sofa_secret_schema",
		envNibPostgresSchema:  "nib_secret_schema",
	})}
	for _, args := range [][]string{
		{"db", "--help"},
		{"db", "migrate", "--help"},
		{"db", "status", "--help"},
	} {
		code, stdout, stderr := runSofaCLI(t, opts, args...)
		assert.Equal(t, ExitSuccess, code, "args: %v", args)
		combined := stdout + stderr
		assert.NotContains(t, combined, "sofa-help-secret")
		assert.NotContains(t, combined, "nib-help-secret")
		assert.NotContains(t, combined, "sofa_secret_schema")
		assert.NotContains(t, combined, "nib_secret_schema")
		assert.Contains(t, combined, envSofaPostgresDSN)
	}
}

func TestSofaDBRejectsInvalidArgumentsWithoutConnecting(t *testing.T) {
	opts := Options{LookupEnv: mapLookupEnv(map[string]string{})}
	cases := []struct {
		name       string
		args       []string
		lookup     map[string]string
		wantStderr string
		secret     string
	}{
		{
			name:       "missing dsn for status",
			args:       []string{"db", "status"},
			wantStderr: "postgres dsn is required",
		},
		{
			name:       "missing dsn for migrate",
			args:       []string{"db", "migrate"},
			wantStderr: "postgres dsn is required",
		},
		{
			name:       "invalid dsn flag is redacted",
			args:       []string{"db", "status", "--postgres-dsn=postgres://user:topsecret-value@%zz/db"},
			wantStderr: "invalid --postgres-dsn",
			secret:     "topsecret-value",
		},
		{
			name:       "invalid dsn env is redacted",
			args:       []string{"db", "status"},
			lookup:     map[string]string{envSofaPostgresDSN: "postgres://user:env-topsecret@%zz/db"},
			wantStderr: "invalid --postgres-dsn",
			secret:     "env-topsecret",
		},
		{
			name: "invalid schema flag",
			args: []string{
				"db", "status",
				"--postgres-dsn=" + testSofaPostgresDSN,
				"--postgres-schema=Bad-Schema",
			},
			wantStderr: "invalid postgres schema name",
		},
		{
			name:       "invalid schema env",
			args:       []string{"db", "status", "--postgres-dsn=" + testSofaPostgresDSN},
			lookup:     map[string]string{envSofaPostgresSchema: "Bad-Env-Schema"},
			wantStderr: "invalid postgres schema name",
		},
		{
			name: "zero connect timeout",
			args: []string{
				"db", "status",
				"--postgres-dsn=" + testSofaPostgresDSN,
				"--connect-timeout=0s",
			},
			wantStderr: "--connect-timeout",
		},
		{
			name: "negative connect timeout",
			args: []string{
				"db", "status",
				"--postgres-dsn=" + testSofaPostgresDSN,
				"--connect-timeout=-1s",
			},
			wantStderr: "--connect-timeout",
		},
		{
			name: "zero lock timeout",
			args: []string{
				"db", "migrate",
				"--postgres-dsn=" + testSofaPostgresDSN,
				"--lock-timeout=0s",
			},
			wantStderr: "--lock-timeout",
		},
		{
			name:       "extra positional argument on migrate",
			args:       []string{"db", "migrate", "unexpected-arg"},
			wantStderr: "unknown command",
		},
		{
			name:       "extra positional dsn on migrate is redacted",
			args:       []string{"db", "migrate", "postgres://user:positional-secret@host/db"},
			wantStderr: "unknown command",
			secret:     "positional-secret",
		},
		{
			name:       "extra positional argument on status",
			args:       []string{"db", "status", "unexpected-arg"},
			wantStderr: "unknown command",
		},
		{
			name: "invalid flag value",
			args: []string{
				"db", "status",
				"--postgres-dsn=" + testSofaPostgresDSN,
				"--connect-timeout=soon",
			},
			wantStderr: "invalid argument",
		},
		{
			name: "invalid flag value containing dsn is redacted",
			args: []string{
				"db", "status",
				"--postgres-dsn=" + testSofaPostgresDSN,
				"--connect-timeout=postgres://flag-user:flag-parse-secret@host/db",
			},
			wantStderr: "invalid argument",
			secret:     "flag-parse-secret",
		},
		{
			name:       "unknown flag",
			args:       []string{"db", "status", "--bogus-flag"},
			wantStderr: "unknown flag",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			caseOpts := opts
			if tc.lookup != nil {
				caseOpts = Options{LookupEnv: mapLookupEnv(tc.lookup)}
			}
			capture := &sofaDBHookCapture{}
			installSofaDBTestHooks(t, capture)
			code, stdout, stderr := runSofaCLI(t, caseOpts, tc.args...)
			assert.Equal(t, ExitUsage, code, "stderr: %s", stderr)
			assert.Empty(t, stdout)
			assert.Equal(t, 0, capture.openCalls, "validation must not open a connection")
			assert.Contains(t, stderr, tc.wantStderr)
			if tc.secret != "" {
				assert.NotContains(t, stderr, tc.secret)
			}
		})
	}
}

func TestSofaDBInvalidDSNEscapedPasswordIsNotEchoed(t *testing.T) {
	const escapedDSN = `host=localhost port=wrong password=prefix\ fixture-dsn-tail`
	cases := []struct {
		name       string
		subcommand string
		env        map[string]string
		args       []string
	}{
		{
			name:       "sofa env status",
			subcommand: "status",
			env:        map[string]string{envSofaPostgresDSN: escapedDSN},
		},
		{
			name:       "sofa env migrate",
			subcommand: "migrate",
			env:        map[string]string{envSofaPostgresDSN: escapedDSN},
		},
		{
			name:       "nib env status",
			subcommand: "status",
			env:        map[string]string{envNibPostgresDSN: escapedDSN},
		},
		{
			name:       "nib env migrate",
			subcommand: "migrate",
			env:        map[string]string{envNibPostgresDSN: escapedDSN},
		},
		{
			name:       "flag status",
			subcommand: "status",
			args:       []string{"--postgres-dsn", escapedDSN},
		},
		{
			name:       "flag migrate",
			subcommand: "migrate",
			args:       []string{"--postgres-dsn", escapedDSN},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opts := Options{LookupEnv: mapLookupEnv(tc.env)}
			capture := &sofaDBHookCapture{}
			installSofaDBTestHooks(t, capture)
			args := append([]string{"db", tc.subcommand}, tc.args...)
			code, stdout, stderr := runSofaCLI(t, opts, args...)
			assert.Equal(t, ExitUsage, code)
			assert.Empty(t, stdout)
			assert.Contains(t, stderr, "invalid --postgres-dsn")
			assert.NotContains(t, stderr, "prefix")
			assert.NotContains(t, stderr, "fixture-dsn-tail")
			assert.Equal(t, 0, capture.openCalls)
		})
	}
}

func TestSofaDBUnknownSubcommandRejectsAndHelpSucceeds(t *testing.T) {
	opts := Options{LookupEnv: mapLookupEnv(map[string]string{})}
	capture := &sofaDBHookCapture{}
	installSofaDBTestHooks(t, capture)
	t.Run("unknown subcommand", func(t *testing.T) {
		code, stdout, stderr := runSofaCLI(t, opts, "db", "stauts", "--json")
		assert.Equal(t, ExitUsage, code)
		assert.Empty(t, stdout)
		assert.Contains(t, stderr, "unknown command")
		assert.Equal(t, 0, capture.openCalls)
	})
	for _, tc := range []struct {
		name string
		args []string
	}{
		{name: "explicit help", args: []string{"db", "--help"}},
		{name: "bare db", args: []string{"db"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, stdout, stderr := runSofaCLI(t, opts, tc.args...)
			assert.Equal(t, ExitSuccess, code, "stderr: %s", stderr)
			assert.Contains(t, stdout, "migrate")
			assert.Contains(t, stdout, "status")
			assert.Equal(t, 0, capture.openCalls)
		})
	}
}

func TestSofaDBStatusExitCodeTruthTableAndJSON(t *testing.T) {
	opts := Options{LookupEnv: mapLookupEnv(map[string]string{envSofaPostgresDSN: testSofaPostgresDSN})}
	cases := []struct {
		name     string
		status   pgmigrate.SchemaStatus
		wantExit int
		wantErr  bool
	}{
		{
			name: "up_to_date",
			status: pgmigrate.SchemaStatus{
				Schema: "public", Initialized: true, State: pgmigrate.StateUpToDate,
				CurrentVersion: 1, TargetVersion: 1, PendingVersions: []int{}, ChecksumOK: true,
			},
			wantExit: ExitSuccess,
		},
		{
			name: "uninitialized",
			status: pgmigrate.SchemaStatus{
				Schema: "public", Initialized: false, State: pgmigrate.StateUninitialized,
				CurrentVersion: 0, TargetVersion: 1, PendingVersions: []int{1}, ChecksumOK: false,
			},
			wantExit: ExitSuccess,
		},
		{
			name: "outdated",
			status: pgmigrate.SchemaStatus{
				Schema: "public", Initialized: true, State: pgmigrate.StateOutdated,
				CurrentVersion: 0, TargetVersion: 2, PendingVersions: []int{1, 2}, ChecksumOK: true,
			},
			wantExit: ExitSuccess,
		},
		{
			name: "too_new",
			status: pgmigrate.SchemaStatus{
				Schema: "public", Initialized: true, State: pgmigrate.StateTooNew,
				CurrentVersion: 3, TargetVersion: 1, PendingVersions: []int{}, ChecksumOK: true,
			},
			wantExit: ExitFailure,
			wantErr:  true,
		},
		{
			name: "checksum_mismatch",
			status: pgmigrate.SchemaStatus{
				Schema: "public", Initialized: true, State: pgmigrate.StateChecksumMismatch,
				CurrentVersion: 1, TargetVersion: 1, PendingVersions: []int{},
				ChecksumOK: false, MismatchedVersion: 1,
			},
			wantExit: ExitFailure,
			wantErr:  true,
		},
		{
			name: "corrupted",
			status: pgmigrate.SchemaStatus{
				Schema: "public", Initialized: true, State: pgmigrate.StateCorrupted,
				CurrentVersion: 2, TargetVersion: 2, PendingVersions: []int{}, ChecksumOK: false,
			},
			wantExit: ExitFailure,
			wantErr:  true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			capture := &sofaDBHookCapture{runner: &fakeSofaDBRunner{status: tc.status}}
			installSofaDBTestHooks(t, capture)
			code, stdout, stderr := runSofaCLI(t, opts, "db", "status", "--json")
			assert.Equal(t, tc.wantExit, code, "stderr: %s", stderr)
			if tc.wantErr {
				assert.NotEmpty(t, stderr)
			} else {
				assert.Empty(t, stderr)
			}
			var got pgmigrate.SchemaStatus
			require.NoError(t, json.Unmarshal([]byte(stdout), &got), "stdout: %s", stdout)
			assert.Equal(t, tc.status, got)
			require.NotNil(t, capture.pool)
			assert.True(t, capture.pool.closed, "status must close the connection pool")
			assert.Equal(t, testSofaPostgresDSN, capture.lastConfig.DSN)
			assert.Equal(t, "public", capture.lastConfig.Schema)
			assert.Equal(t, 10*time.Second, capture.lastConfig.ConnectTimeout)
			assert.Equal(t, "public", capture.lastSchema)
		})
	}
}

func TestSofaDBStatusReadFailureRedactsAndKeepsStdoutEmpty(t *testing.T) {
	opts := Options{LookupEnv: mapLookupEnv(map[string]string{envSofaPostgresDSN: testSofaPostgresDSN})}
	cases := []struct {
		name     string
		err      error
		secret   string
		wantText string
	}{
		{
			name:     "raw dsn in error",
			err:      fmt.Errorf("query failed for %s", testSofaPostgresDSN),
			secret:   "sofa-secret-pass",
			wantText: "query failed",
		},
		{
			name:     "url in error",
			err:      errors.New("dial postgres://other:url-secret@db.internal:5432/app failed"),
			secret:   "url-secret",
			wantText: "dial",
		},
		{
			name:     "kv password in error",
			err:      errors.New("connect failed host=db.internal password=kv-secret-value"),
			secret:   "kv-secret-value",
			wantText: "connect failed",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			capture := &sofaDBHookCapture{runner: &fakeSofaDBRunner{statusErr: tc.err}}
			installSofaDBTestHooks(t, capture)
			code, stdout, stderr := runSofaCLI(t, opts, "db", "status")
			assert.Equal(t, ExitFailure, code)
			assert.Empty(t, stdout)
			assert.NotContains(t, stderr, tc.secret)
			assert.Contains(t, stderr, tc.wantText)
			require.NotNil(t, capture.pool)
			assert.True(t, capture.pool.closed)
		})
	}
}

func TestSofaDBStatusTextOutput(t *testing.T) {
	opts := Options{LookupEnv: mapLookupEnv(map[string]string{envSofaPostgresDSN: testSofaPostgresDSN})}
	status := pgmigrate.SchemaStatus{
		Schema: "public", Initialized: true, State: pgmigrate.StateOutdated,
		CurrentVersion: 1, TargetVersion: 2, PendingVersions: []int{2}, ChecksumOK: true,
	}
	capture := &sofaDBHookCapture{runner: &fakeSofaDBRunner{status: status}}
	installSofaDBTestHooks(t, capture)
	code, stdout, stderr := runSofaCLI(t, opts, "db", "status")
	assert.Equal(t, ExitSuccess, code)
	assert.Empty(t, stderr)
	assert.Contains(t, stdout, "state: outdated")
	assert.Contains(t, stdout, "pending_versions: [2]")
}

func TestSofaDBMigrateJSONFlagsAndPoolClose(t *testing.T) {
	opts := Options{LookupEnv: mapLookupEnv(map[string]string{
		envSofaPostgresDSN:    testSofaPostgresDSN,
		envSofaPostgresSchema: "sofa_schema",
	})}
	result := pgmigrate.MigrateResult{
		Schema: "sofa_schema", Action: pgmigrate.ActionDryRun, DryRun: true,
		PreviousVersion: 0, CurrentVersion: 0, TargetVersion: 2,
		AppliedVersions: []int{}, PendingVersions: []int{1, 2},
	}
	runner := &fakeSofaDBRunner{migrateRes: result}
	capture := &sofaDBHookCapture{runner: runner}
	installSofaDBTestHooks(t, capture)
	code, stdout, stderr := runSofaCLI(
		t,
		opts,
		"db", "migrate",
		"--create-schema",
		"--dry-run",
		"--lock-timeout", "45s",
		"--json",
	)
	assert.Equal(t, ExitSuccess, code, "stderr: %s", stderr)
	assert.Empty(t, stderr)
	var got pgmigrate.MigrateResult
	require.NoError(t, json.Unmarshal([]byte(stdout), &got), "stdout: %s", stdout)
	assert.Equal(t, result, got)
	assert.True(t, runner.gotOpts.DryRun)
	assert.True(t, runner.gotOpts.CreateSchema)
	assert.Equal(t, 45*time.Second, runner.gotOpts.LockTimeout)
	assert.Equal(t, "sofa_schema", capture.lastConfig.Schema)
	assert.Equal(t, "sofa_schema", capture.lastSchema)
	require.NotNil(t, capture.pool)
	assert.True(t, capture.pool.closed, "migrate must close the connection pool")
}

func TestSofaDBMigrateTextOutput(t *testing.T) {
	opts := Options{LookupEnv: mapLookupEnv(map[string]string{envSofaPostgresDSN: testSofaPostgresDSN})}
	result := pgmigrate.MigrateResult{
		Schema: "public", Action: pgmigrate.ActionInitialized, DryRun: false,
		PreviousVersion: 0, CurrentVersion: 1, TargetVersion: 1,
		AppliedVersions: []int{1}, PendingVersions: []int{},
	}
	capture := &sofaDBHookCapture{runner: &fakeSofaDBRunner{migrateRes: result}}
	installSofaDBTestHooks(t, capture)
	code, stdout, stderr := runSofaCLI(t, opts, "db", "migrate")
	assert.Equal(t, ExitSuccess, code)
	assert.Empty(t, stderr)
	assert.Contains(t, stdout, "action: initialized")
	assert.Contains(t, stdout, "applied_versions: [1]")
}

func TestSofaDBMigrateFailureRedactsAndClosesPool(t *testing.T) {
	opts := Options{LookupEnv: mapLookupEnv(map[string]string{envSofaPostgresDSN: testSofaPostgresDSN})}
	runner := &fakeSofaDBRunner{migrateErr: fmt.Errorf(
		"create postgres schema \"sofa_schema\": %s: permission denied",
		testSofaPostgresDSN,
	)}
	capture := &sofaDBHookCapture{runner: runner}
	installSofaDBTestHooks(t, capture)
	code, stdout, stderr := runSofaCLI(t, opts, "db", "migrate", "--postgres-schema", "sofa_schema", "--create-schema")
	assert.Equal(t, ExitFailure, code)
	assert.Empty(t, stdout)
	assert.Contains(t, stderr, "permission denied")
	assert.NotContains(t, stderr, "sofa-secret-pass")
	require.NotNil(t, capture.pool)
	assert.True(t, capture.pool.closed)
}

func TestSofaDBRunnerFactoryFailureClosesPool(t *testing.T) {
	opts := Options{LookupEnv: mapLookupEnv(map[string]string{envSofaPostgresDSN: testSofaPostgresDSN})}
	capture := &sofaDBHookCapture{runnerErr: errors.New("runner construction failed")}
	installSofaDBTestHooks(t, capture)
	code, stdout, stderr := runSofaCLI(t, opts, "db", "status")
	assert.Equal(t, ExitFailure, code)
	assert.Empty(t, stdout)
	assert.Contains(t, stderr, "runner construction failed")
	require.NotNil(t, capture.pool)
	assert.True(t, capture.pool.closed)
}

func TestSofaDBEnvironmentPriorityAndTrimming(t *testing.T) {
	upToDate := func(schema string) pgmigrate.SchemaStatus {
		return pgmigrate.SchemaStatus{
			Schema: schema, Initialized: true, State: pgmigrate.StateUpToDate,
			CurrentVersion: 1, TargetVersion: 1, PendingVersions: []int{}, ChecksumOK: true,
		}
	}
	cases := []struct {
		name       string
		env        map[string]string
		args       []string
		wantDSN    string
		wantSchema string
	}{
		{
			name: "sofa dsn wins over nib dsn",
			env: map[string]string{
				envSofaPostgresDSN: "  postgres://sofa_user:sofa-pass@db.internal:5432/sofa  ",
				envNibPostgresDSN:  "postgres://nib_user:nib-pass@db.internal:5432/nib",
			},
			args:       []string{"db", "status", "--json"},
			wantDSN:    "postgres://sofa_user:sofa-pass@db.internal:5432/sofa",
			wantSchema: "public",
		},
		{
			name: "nib dsn fallback",
			env: map[string]string{
				envNibPostgresDSN: "  postgres://nib_user:nib-pass@db.internal:5432/nib  ",
			},
			args:       []string{"db", "status", "--json"},
			wantDSN:    "postgres://nib_user:nib-pass@db.internal:5432/nib",
			wantSchema: "public",
		},
		{
			name: "flag dsn wins over environment",
			env: map[string]string{
				envSofaPostgresDSN: "postgres://sofa_user:sofa-pass@db.internal:5432/sofa",
			},
			args: []string{
				"db", "status",
				"--postgres-dsn", "  postgres://flag_user:flag-pass@db.internal:5432/flag  ",
				"--json",
			},
			wantDSN:    "postgres://flag_user:flag-pass@db.internal:5432/flag",
			wantSchema: "public",
		},
		{
			name: "sofa schema wins over nib schema",
			env: map[string]string{
				envSofaPostgresDSN:    testSofaPostgresDSN,
				envSofaPostgresSchema: "  sofa_schema  ",
				envNibPostgresSchema:  "nib_schema",
			},
			args:       []string{"db", "status", "--json"},
			wantDSN:    testSofaPostgresDSN,
			wantSchema: "sofa_schema",
		},
		{
			name: "nib schema fallback and flag schema precedence",
			env: map[string]string{
				envSofaPostgresDSN:   testSofaPostgresDSN,
				envNibPostgresSchema: "  nib_schema  ",
			},
			args:       []string{"db", "status", "--postgres-schema", "  flag_schema  ", "--json"},
			wantDSN:    testSofaPostgresDSN,
			wantSchema: "flag_schema",
		},
		{
			name: "empty sofa env falls back to nib schema",
			env: map[string]string{
				envSofaPostgresDSN:    testSofaPostgresDSN,
				envSofaPostgresSchema: "   ",
				envNibPostgresSchema:  "  nib_schema  ",
			},
			args:       []string{"db", "status", "--json"},
			wantDSN:    testSofaPostgresDSN,
			wantSchema: "nib_schema",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opts := Options{LookupEnv: mapLookupEnv(tc.env)}
			status := upToDate(tc.wantSchema)
			capture := &sofaDBHookCapture{runner: &fakeSofaDBRunner{status: status}}
			installSofaDBTestHooks(t, capture)
			code, _, stderr := runSofaCLI(t, opts, tc.args...)
			assert.Equal(t, ExitSuccess, code, "stderr: %s", stderr)
			assert.Equal(t, tc.wantDSN, capture.lastConfig.DSN)
			assert.Equal(t, tc.wantSchema, capture.lastConfig.Schema)
			assert.Equal(t, tc.wantSchema, capture.lastSchema)
		})
	}
}

func TestSofaDBStatusUnknownStateFailsClosedAfterOutput(t *testing.T) {
	opts := Options{LookupEnv: mapLookupEnv(map[string]string{envSofaPostgresDSN: testSofaPostgresDSN})}
	status := pgmigrate.SchemaStatus{Schema: "public", State: "mystery"}
	capture := &sofaDBHookCapture{runner: &fakeSofaDBRunner{status: status}}
	installSofaDBTestHooks(t, capture)
	code, stdout, stderr := runSofaCLI(t, opts, "db", "status", "--json")
	assert.Equal(t, ExitFailure, code)
	assert.Contains(t, stderr, "unknown postgres schema state")
	assert.Contains(t, stdout, `"state": "mystery"`)
}
