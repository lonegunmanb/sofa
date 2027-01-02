package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lonegunmanb/sofa/nib/pgmigrate"
	"github.com/lonegunmanb/sofa/nib/pgstore"
)

const testNibPostgresDSN = "postgres://nib_user:super-secret-pass@127.0.0.1:5432/nib_test?sslmode=disable"

type fakeNibDBPool struct {
	closed bool
}

func (p *fakeNibDBPool) Close() { p.closed = true }

type fakeNibDBRunner struct {
	status     pgmigrate.SchemaStatus
	statusErr  error
	migrateRes pgmigrate.MigrateResult
	migrateErr error
	gotOpts    pgmigrate.MigrateOptions
}

func (r *fakeNibDBRunner) Status(context.Context) (pgmigrate.SchemaStatus, error) {
	return r.status, r.statusErr
}

func (r *fakeNibDBRunner) Migrate(_ context.Context, opts pgmigrate.MigrateOptions) (pgmigrate.MigrateResult, error) {
	r.gotOpts = opts
	return r.migrateRes, r.migrateErr
}

type nibDBHookCapture struct {
	pool       *fakeNibDBPool
	runner     *fakeNibDBRunner
	openCalls  int
	lastConfig pgstore.Config
	lastSchema string
	openErr    error
	runnerErr  error
}

func installNibDBTestHooks(t *testing.T, capture *nibDBHookCapture) {
	t.Helper()
	originalOpen := openPostgresPool
	originalRunner := newPostgresMigrationRunner
	t.Cleanup(func() {
		openPostgresPool = originalOpen
		newPostgresMigrationRunner = originalRunner
	})
	openPostgresPool = func(_ context.Context, cfg pgstore.Config) (dbPoolCloser, error) {
		capture.openCalls++
		capture.lastConfig = cfg
		if capture.openErr != nil {
			return nil, capture.openErr
		}
		if capture.pool == nil {
			capture.pool = &fakeNibDBPool{}
		}
		return capture.pool, nil
	}
	newPostgresMigrationRunner = func(_ dbPoolCloser, schema string) (dbMigrationRunner, error) {
		capture.lastSchema = schema
		if capture.runnerErr != nil {
			return nil, capture.runnerErr
		}
		if capture.runner == nil {
			capture.runner = &fakeNibDBRunner{}
		}
		return capture.runner, nil
	}
}

func clearNibPostgresEnv(t *testing.T) {
	t.Helper()
	t.Setenv(envPostgresDSN, "")
	t.Setenv(envPostgresSchema, "")
}

func runNibMain(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := runMain(args, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func TestDBCommandRegisteredWithFlags(t *testing.T) {
	root := newRootCommand()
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

func TestDBHelpDoesNotLeakEnvironmentSecrets(t *testing.T) {
	clearNibPostgresEnv(t)
	t.Setenv(envPostgresDSN, "postgres://nib_user:help-secret-password@localhost:5432/nib")
	t.Setenv(envPostgresSchema, "env_secret_schema")

	for _, args := range [][]string{
		{"db", "--help"},
		{"db", "migrate", "--help"},
		{"db", "status", "--help"},
	} {
		code, stdout, stderr := runNibMain(t, args...)
		assert.Equal(t, 0, code, "args: %v", args)
		combined := stdout + stderr
		assert.NotContains(t, combined, "help-secret-password")
		assert.NotContains(t, combined, "env_secret_schema")
		assert.Contains(t, combined, "NIB_POSTGRES_DSN")
	}
}

func TestDBRejectsInvalidArgumentsWithoutConnecting(t *testing.T) {
	clearNibPostgresEnv(t)
	cases := []struct {
		name       string
		args       []string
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
			name:       "invalid dsn is redacted",
			args:       []string{"db", "status", "--postgres-dsn=postgres://user:topsecret-value@%zz/db"},
			wantStderr: "invalid --postgres-dsn",
			secret:     "topsecret-value",
		},
		{
			name: "invalid schema",
			args: []string{
				"db", "status",
				"--postgres-dsn=" + testNibPostgresDSN,
				"--postgres-schema=Bad-Schema",
			},
			wantStderr: "invalid postgres schema name",
		},
		{
			name: "zero connect timeout",
			args: []string{
				"db", "status",
				"--postgres-dsn=" + testNibPostgresDSN,
				"--connect-timeout=0s",
			},
			wantStderr: "--connect-timeout",
		},
		{
			name: "negative connect timeout",
			args: []string{
				"db", "status",
				"--postgres-dsn=" + testNibPostgresDSN,
				"--connect-timeout=-1s",
			},
			wantStderr: "--connect-timeout",
		},
		{
			name: "zero lock timeout",
			args: []string{
				"db", "migrate",
				"--postgres-dsn=" + testNibPostgresDSN,
				"--lock-timeout=0s",
			},
			wantStderr: "--lock-timeout",
		},
		{
			name:       "extra positional argument",
			args:       []string{"db", "migrate", "postgres://user:positional-secret@host/db"},
			wantStderr: "accepts 0 arg(s)",
			secret:     "positional-secret",
		},
		{
			name: "invalid flag value",
			args: []string{
				"db", "status",
				"--postgres-dsn=" + testNibPostgresDSN,
				"--connect-timeout=soon",
			},
			wantStderr: "invalid argument",
		},
		{
			name: "invalid flag value containing dsn is redacted",
			args: []string{
				"db", "status",
				"--postgres-dsn=" + testNibPostgresDSN,
				"--connect-timeout=postgres://flag-user:flag-parse-secret@host/db",
			},
			wantStderr: "invalid argument",
			secret:     "flag-parse-secret",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			capture := &nibDBHookCapture{}
			installNibDBTestHooks(t, capture)
			code, stdout, stderr := runNibMain(t, tc.args...)
			assert.Equal(t, 2, code, "stderr: %s", stderr)
			assert.Empty(t, stdout)
			assert.Equal(t, 0, capture.openCalls, "validation must not open a connection")
			assert.Contains(t, stderr, tc.wantStderr)
			if tc.secret != "" {
				assert.NotContains(t, stderr, tc.secret)
			}
		})
	}
}

func TestDBInvalidDSNEscapedPasswordIsNotEchoed(t *testing.T) {
	const escapedDSN = `host=localhost port=wrong password=prefix\ fixture-dsn-tail`
	cases := []struct {
		name       string
		subcommand string
		useEnv     bool
	}{
		{name: "env status", subcommand: "status", useEnv: true},
		{name: "env migrate", subcommand: "migrate", useEnv: true},
		{name: "flag status", subcommand: "status", useEnv: false},
		{name: "flag migrate", subcommand: "migrate", useEnv: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearNibPostgresEnv(t)
			capture := &nibDBHookCapture{}
			installNibDBTestHooks(t, capture)
			args := []string{"db", tc.subcommand}
			if tc.useEnv {
				t.Setenv(envPostgresDSN, escapedDSN)
			} else {
				args = append(args, "--postgres-dsn", escapedDSN)
			}
			code, stdout, stderr := runNibMain(t, args...)
			assert.Equal(t, 2, code)
			assert.Empty(t, stdout)
			assert.Contains(t, stderr, "invalid --postgres-dsn")
			assert.NotContains(t, stderr, "prefix")
			assert.NotContains(t, stderr, "fixture-dsn-tail")
			assert.Equal(t, 0, capture.openCalls)
		})
	}
}

func TestDBUnknownSubcommandRejectsAndHelpSucceeds(t *testing.T) {
	clearNibPostgresEnv(t)
	capture := &nibDBHookCapture{}
	installNibDBTestHooks(t, capture)
	t.Run("unknown subcommand", func(t *testing.T) {
		code, stdout, stderr := runNibMain(t, "db", "stauts", "--json")
		assert.Equal(t, 2, code)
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
			code, stdout, stderr := runNibMain(t, tc.args...)
			assert.Equal(t, 0, code, "stderr: %s", stderr)
			assert.Contains(t, stdout, "migrate")
			assert.Contains(t, stdout, "status")
			assert.Equal(t, 0, capture.openCalls)
		})
	}
}

func TestDBStatusExitCodeTruthTableAndJSON(t *testing.T) {
	clearNibPostgresEnv(t)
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
			wantExit: 0,
		},
		{
			name: "uninitialized",
			status: pgmigrate.SchemaStatus{
				Schema: "public", Initialized: false, State: pgmigrate.StateUninitialized,
				CurrentVersion: 0, TargetVersion: 1, PendingVersions: []int{1}, ChecksumOK: false,
			},
			wantExit: 0,
		},
		{
			name: "outdated",
			status: pgmigrate.SchemaStatus{
				Schema: "public", Initialized: true, State: pgmigrate.StateOutdated,
				CurrentVersion: 0, TargetVersion: 2, PendingVersions: []int{1, 2}, ChecksumOK: true,
			},
			wantExit: 0,
		},
		{
			name: "too_new",
			status: pgmigrate.SchemaStatus{
				Schema: "public", Initialized: true, State: pgmigrate.StateTooNew,
				CurrentVersion: 3, TargetVersion: 1, PendingVersions: []int{}, ChecksumOK: true,
			},
			wantExit: 1,
			wantErr:  true,
		},
		{
			name: "checksum_mismatch",
			status: pgmigrate.SchemaStatus{
				Schema: "public", Initialized: true, State: pgmigrate.StateChecksumMismatch,
				CurrentVersion: 1, TargetVersion: 1, PendingVersions: []int{},
				ChecksumOK: false, MismatchedVersion: 1,
			},
			wantExit: 1,
			wantErr:  true,
		},
		{
			name: "corrupted",
			status: pgmigrate.SchemaStatus{
				Schema: "public", Initialized: true, State: pgmigrate.StateCorrupted,
				CurrentVersion: 2, TargetVersion: 2, PendingVersions: []int{}, ChecksumOK: false,
			},
			wantExit: 1,
			wantErr:  true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			capture := &nibDBHookCapture{runner: &fakeNibDBRunner{status: tc.status}}
			installNibDBTestHooks(t, capture)
			code, stdout, stderr := runNibMain(t, "db", "status", "--postgres-dsn", testNibPostgresDSN, "--json")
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
			assert.Equal(t, testNibPostgresDSN, capture.lastConfig.DSN)
			assert.Equal(t, "public", capture.lastConfig.Schema)
			assert.Equal(t, 10*time.Second, capture.lastConfig.ConnectTimeout)
			assert.Equal(t, "public", capture.lastSchema)
		})
	}
}

func TestDBStatusReadFailureRedactsAndKeepsStdoutEmpty(t *testing.T) {
	clearNibPostgresEnv(t)
	cases := []struct {
		name     string
		err      error
		secret   string
		wantText string
	}{
		{
			name:     "raw dsn in error",
			err:      fmt.Errorf("query failed for %s", testNibPostgresDSN),
			secret:   "super-secret-pass",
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
			capture := &nibDBHookCapture{runner: &fakeNibDBRunner{statusErr: tc.err}}
			installNibDBTestHooks(t, capture)
			code, stdout, stderr := runNibMain(t, "db", "status", "--postgres-dsn", testNibPostgresDSN)
			assert.Equal(t, 1, code)
			assert.Empty(t, stdout)
			assert.NotContains(t, stderr, tc.secret)
			assert.Contains(t, stderr, tc.wantText)
			require.NotNil(t, capture.pool)
			assert.True(t, capture.pool.closed)
		})
	}
}

func TestDBStatusTextOutput(t *testing.T) {
	clearNibPostgresEnv(t)
	status := pgmigrate.SchemaStatus{
		Schema: "public", Initialized: true, State: pgmigrate.StateOutdated,
		CurrentVersion: 1, TargetVersion: 2, PendingVersions: []int{2}, ChecksumOK: true,
	}
	capture := &nibDBHookCapture{runner: &fakeNibDBRunner{status: status}}
	installNibDBTestHooks(t, capture)
	code, stdout, stderr := runNibMain(t, "db", "status", "--postgres-dsn", testNibPostgresDSN)
	assert.Equal(t, 0, code)
	assert.Empty(t, stderr)
	assert.Contains(t, stdout, "state: outdated")
	assert.Contains(t, stdout, "pending_versions: [2]")
}

func TestDBMigrateJSONFlagsAndPoolClose(t *testing.T) {
	clearNibPostgresEnv(t)
	result := pgmigrate.MigrateResult{
		Schema: "nib_schema", Action: pgmigrate.ActionDryRun, DryRun: true,
		PreviousVersion: 0, CurrentVersion: 0, TargetVersion: 2,
		AppliedVersions: []int{}, PendingVersions: []int{1, 2},
	}
	runner := &fakeNibDBRunner{migrateRes: result}
	capture := &nibDBHookCapture{runner: runner}
	installNibDBTestHooks(t, capture)
	code, stdout, stderr := runNibMain(
		t,
		"db", "migrate",
		"--postgres-dsn", testNibPostgresDSN,
		"--postgres-schema", "nib_schema",
		"--create-schema",
		"--dry-run",
		"--lock-timeout", "45s",
		"--json",
	)
	assert.Equal(t, 0, code, "stderr: %s", stderr)
	assert.Empty(t, stderr)
	var got pgmigrate.MigrateResult
	require.NoError(t, json.Unmarshal([]byte(stdout), &got), "stdout: %s", stdout)
	assert.Equal(t, result, got)
	assert.True(t, runner.gotOpts.DryRun)
	assert.True(t, runner.gotOpts.CreateSchema)
	assert.Equal(t, 45*time.Second, runner.gotOpts.LockTimeout)
	assert.Equal(t, "nib_schema", capture.lastConfig.Schema)
	assert.Equal(t, "nib_schema", capture.lastSchema)
	require.NotNil(t, capture.pool)
	assert.True(t, capture.pool.closed, "migrate must close the connection pool")
}

func TestDBMigrateTextOutput(t *testing.T) {
	clearNibPostgresEnv(t)
	result := pgmigrate.MigrateResult{
		Schema: "public", Action: pgmigrate.ActionInitialized, DryRun: false,
		PreviousVersion: 0, CurrentVersion: 1, TargetVersion: 1,
		AppliedVersions: []int{1}, PendingVersions: []int{},
	}
	capture := &nibDBHookCapture{runner: &fakeNibDBRunner{migrateRes: result}}
	installNibDBTestHooks(t, capture)
	code, stdout, stderr := runNibMain(t, "db", "migrate", "--postgres-dsn", testNibPostgresDSN)
	assert.Equal(t, 0, code)
	assert.Empty(t, stderr)
	assert.Contains(t, stdout, "action: initialized")
	assert.Contains(t, stdout, "applied_versions: [1]")
}

func TestDBMigrateFailureRedactsAndClosesPool(t *testing.T) {
	clearNibPostgresEnv(t)
	runner := &fakeNibDBRunner{migrateErr: fmt.Errorf(
		"create postgres schema \"nib_schema\": %s: permission denied",
		testNibPostgresDSN,
	)}
	capture := &nibDBHookCapture{runner: runner}
	installNibDBTestHooks(t, capture)
	code, stdout, stderr := runNibMain(
		t,
		"db", "migrate",
		"--postgres-dsn", testNibPostgresDSN,
		"--postgres-schema", "nib_schema",
		"--create-schema",
	)
	assert.Equal(t, 1, code)
	assert.Empty(t, stdout)
	assert.Contains(t, stderr, "permission denied")
	assert.NotContains(t, stderr, "super-secret-pass")
	require.NotNil(t, capture.pool)
	assert.True(t, capture.pool.closed)
}

func TestDBRunnerFactoryFailureClosesPool(t *testing.T) {
	clearNibPostgresEnv(t)
	capture := &nibDBHookCapture{runnerErr: errors.New("runner construction failed")}
	installNibDBTestHooks(t, capture)
	code, stdout, stderr := runNibMain(t, "db", "status", "--postgres-dsn", testNibPostgresDSN)
	assert.Equal(t, 1, code)
	assert.Empty(t, stdout)
	assert.Contains(t, stderr, "runner construction failed")
	require.NotNil(t, capture.pool)
	assert.True(t, capture.pool.closed)
}

func TestDBEnvironmentResolutionAndFlagPrecedence(t *testing.T) {
	t.Run("environment values are trimmed and passed through", func(t *testing.T) {
		t.Setenv(envPostgresDSN, "  postgres://env_user:env-pass@db.internal:5432/nib  ")
		t.Setenv(envPostgresSchema, "  env_schema  ")
		status := pgmigrate.SchemaStatus{
			Schema: "env_schema", Initialized: true, State: pgmigrate.StateUpToDate,
			CurrentVersion: 1, TargetVersion: 1, PendingVersions: []int{}, ChecksumOK: true,
		}
		capture := &nibDBHookCapture{runner: &fakeNibDBRunner{status: status}}
		installNibDBTestHooks(t, capture)
		code, _, stderr := runNibMain(t, "db", "status", "--json")
		assert.Equal(t, 0, code, "stderr: %s", stderr)
		assert.Equal(t, "postgres://env_user:env-pass@db.internal:5432/nib", capture.lastConfig.DSN)
		assert.Equal(t, "env_schema", capture.lastConfig.Schema)
		assert.Equal(t, "env_schema", capture.lastSchema)
	})

	t.Run("flags override environment values", func(t *testing.T) {
		t.Setenv(envPostgresDSN, "postgres://env_user:env-pass@db.internal:5432/nib")
		t.Setenv(envPostgresSchema, "env_schema")
		status := pgmigrate.SchemaStatus{
			Schema: "flag_schema", Initialized: true, State: pgmigrate.StateUpToDate,
			CurrentVersion: 1, TargetVersion: 1, PendingVersions: []int{}, ChecksumOK: true,
		}
		capture := &nibDBHookCapture{runner: &fakeNibDBRunner{status: status}}
		installNibDBTestHooks(t, capture)
		code, _, stderr := runNibMain(
			t,
			"db", "status",
			"--postgres-dsn", "  postgres://flag_user:flag-pass@db.internal:5432/nib  ",
			"--postgres-schema", "  flag_schema  ",
			"--json",
		)
		assert.Equal(t, 0, code, "stderr: %s", stderr)
		assert.Equal(t, "postgres://flag_user:flag-pass@db.internal:5432/nib", capture.lastConfig.DSN)
		assert.Equal(t, "flag_schema", capture.lastConfig.Schema)
	})

	t.Run("schema defaults to public", func(t *testing.T) {
		clearNibPostgresEnv(t)
		status := pgmigrate.SchemaStatus{
			Schema: "public", Initialized: true, State: pgmigrate.StateUpToDate,
			CurrentVersion: 1, TargetVersion: 1, PendingVersions: []int{}, ChecksumOK: true,
		}
		capture := &nibDBHookCapture{runner: &fakeNibDBRunner{status: status}}
		installNibDBTestHooks(t, capture)
		code, _, stderr := runNibMain(t, "db", "status", "--postgres-dsn", testNibPostgresDSN, "--json")
		assert.Equal(t, 0, code, "stderr: %s", stderr)
		assert.Equal(t, "public", capture.lastConfig.Schema)
		assert.Equal(t, "public", capture.lastSchema)
	})
}

func TestDBStatusUnknownStateFailsClosedAfterOutput(t *testing.T) {
	clearNibPostgresEnv(t)
	status := pgmigrate.SchemaStatus{Schema: "public", State: "mystery"}
	capture := &nibDBHookCapture{runner: &fakeNibDBRunner{status: status}}
	installNibDBTestHooks(t, capture)
	code, stdout, stderr := runNibMain(t, "db", "status", "--postgres-dsn", testNibPostgresDSN, "--json")
	assert.Equal(t, 1, code)
	assert.Contains(t, stderr, "unknown postgres schema state")
	assert.True(t, strings.Contains(stdout, `"state": "mystery"`), "stdout: %s", stdout)
}
